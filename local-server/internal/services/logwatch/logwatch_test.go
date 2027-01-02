// Copyright 2024 The Kubetail Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package logwatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/appdb"
	"github.com/kubetail-org/kubetail/local-server/internal/appdb/appdbtest"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/testutil"
	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/logline"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/refusal"
)

var t0 = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

var web = Source{ClusterID: "c1", Kind: logs.SourceDeployment, Namespace: "shop", Name: "web"}

// clock is a time a test moves.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = at
}

// fakeClusters is the cluster service as the watches read it: the clusters it has, and
// whether they answer.
type fakeClusters struct {
	cluster.Service
	mu     sync.Mutex
	held   map[cluster.ClusterID]*cluster.Cluster
	getErr error
	failed int // the gets answered with getErr
	down   error
}

func (f *fakeClusters) Clusters() cluster.Clusters     { return clustersOf{f: f} }
func (f *fakeClusters) CachedData() cluster.CachedData { return dataOf{f: f} }

func (f *fakeClusters) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

type clustersOf struct {
	cluster.Clusters
	f *fakeClusters
}

func (c clustersOf) Get(_ context.Context, id cluster.ClusterID) (*cluster.Cluster, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if c.f.getErr != nil {
		c.f.failed++
	}
	return c.f.held[id], c.f.getErr
}

type dataOf struct {
	cluster.CachedData
	f *fakeClusters
}

func (d dataOf) ReadActive(_ context.Context, _ cluster.ClusterID, _ string, _, _ int, read func(cluster.CacheReading, cluster.ActiveCluster) error) error {
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	if d.f.down != nil {
		return d.f.down
	}
	return read(cluster.CacheReading{}, cluster.ActiveCluster{})
}

// opened is a tail a watch opened: what it asked, and the way to send it frames.
type opened struct {
	q      logs.TailRequest
	frames chan logs.TailFrame
	end    chan error // ends the tail
	done   <-chan struct{}
}

// lineOf is a line of the container of pod.
func lineOf(pod string, at time.Time, text string) logline.Record {
	return logline.Record{Timestamp: at, Message: text, ContainerID: "containerd://1", Stream: logline.StreamKey{Namespace: "shop", PodName: pod, ContainerName: "app"}}
}

func (o opened) line(t *testing.T, pod string, at time.Time, text string) {
	t.Helper()
	r := lineOf(pod, at, text)
	select {
	case o.frames <- logs.TailFrame{Record: &r}:
	case <-o.done:
		require.Fail(t, "the tail ended")
	}
}

// taken returns once the watch has taken every line sent. A frame is handed on only
// when the one before it was, and one waits in the stream's buffer, so three more
// frames mean that what went before them is done with.
func (o opened) taken() {
	for range 3 {
		o.frames <- logs.TailFrame{Notice: &logs.Notice{}}
	}
}

// fakeTails hands each tail a watch opens to the test, or refuses it.
type fakeTails struct {
	opens chan opened
	mu    sync.Mutex
	err   error
}

func (f *fakeTails) TailFromCursor(ctx context.Context, _ cluster.ClusterID, q logs.TailRequest) (logs.TailResponse, error) {
	f.mu.Lock()
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return logs.TailResponse{}, err
	}
	o := opened{q: q, frames: make(chan logs.TailFrame), end: make(chan error, 1), done: ctx.Done()}
	frames := cluster.NewStream(ctx, func(ctx context.Context, out chan<- logs.TailFrame) error {
		for {
			select {
			case <-ctx.Done():
				return nil
			case err := <-o.end:
				return err
			case f := <-o.frames:
				out <- f
			}
		}
	})
	f.opens <- o
	return logs.TailResponse{Request: q, Frames: frames}, nil
}

// world is a service over fakes, and what a restart of it needs.
type world struct {
	t        *testing.T
	dir      string
	db       *appdb.DB
	clock    *clock
	clusters *fakeClusters
	tails    *fakeTails
	*Service
	stop func()
}

func newWorld(t *testing.T) *world {
	w := &world{
		t: t, dir: filepath.Join(t.TempDir(), "log-watch"), db: appdbtest.Open(t), clock: &clock{at: t0},
		clusters: &fakeClusters{held: map[cluster.ClusterID]*cluster.Cluster{"c1": {ID: "c1"}}},
		tails:    &fakeTails{opens: make(chan opened, 100)},
	}
	w.start()
	t.Cleanup(func() { w.stop() })
	return w
}

// start builds the service over the files of the last one and starts it.
func (w *world) start() {
	w.t.Helper()
	s, err := newService(w.dir, w.db, w.clusters, w.tails, pace{now: w.clock.now, beat: time.Millisecond, save: time.Minute, retry: time.Millisecond})
	require.NoError(w.t, err)
	stop, err := s.Start(w.t.Context())
	require.NoError(w.t, err)
	w.Service = s
	w.stop = sync.OnceFunc(func() {
		assert.NoError(w.t, stop(context.Background()))
		assert.NoError(w.t, s.Close())
	})
}

func (w *world) add() (Watch, opened) {
	w.t.Helper()
	watch, err := w.Add(w.t.Context(), web)
	require.NoError(w.t, err)
	return watch, testutil.Recv(w.t, w.tails.opens, "the tail")
}

// until waits for ok on what the service serves, which each beat shows anew.
func (w *world) until(what string, ok func() bool) {
	w.t.Helper()
	require.Eventually(w.t, ok, 5*time.Second, time.Millisecond, what)
}

func (w *world) pattern(id, text string) Pattern {
	w.t.Helper()
	var found Pattern
	w.until("the pattern "+text, func() bool {
		patterns, err := w.Patterns(id)
		require.NoError(w.t, err)
		for _, p := range patterns {
			if p.Text == text {
				found = p
				return true
			}
		}
		return false
	})
	return found
}

func (w *world) watch(id string) Watch {
	w.t.Helper()
	for _, watch := range w.List() {
		if watch.ID == id {
			return watch
		}
	}
	require.Fail(w.t, "not watched")
	return Watch{}
}

func TestAWatchReadsTheWholeWorkloadsPastRedacted(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	assert.Equal(t, web, watch.Source)
	assert.True(t, tail.q.ForModel)
	assert.Equal(t, t0.Add(-lookBack), *tail.q.Since)
	assert.Equal(t, []logs.ScopeSource{{Namespace: "shop", Kind: logs.SourceDeployment, Name: "web", AllContainers: true}}, tail.q.Sources)

	again, err := w.Add(t.Context(), web)
	require.NoError(t, err)
	assert.Equal(t, watch.ID, again.ID, "one watch a service")
}

func TestLearningStartsAtTheLogsFirstLine(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	tail.line(t, "web-1", t0.Add(-20*time.Minute), "INFO started")
	tail.line(t, "web-1", t0.Add(-19*time.Minute), "INFO ready")
	w.until("the norm is learnt from the first line", func() bool {
		return w.watch(watch.ID).LearnUntil.Equal(t0.Add(-20*time.Minute + config.Learn))
	})
	assert.True(t, w.watch(watch.ID).Learning)
	assert.Zero(t, w.watch(watch.ID).PatternCount)
}

func TestARestartGoesOnWhereTheLogWasRead(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.line(t, "web-2", t0, "WARN card declined")
	tail.taken()
	w.clock.set(t0.Add(settle))
	lost := w.pattern(watch.ID, "ERROR payment lost")
	w.pattern(watch.ID, "WARN card declined")
	assert.Equal(t, "ERROR payment lost", lost.Sample)
	assert.False(t, lost.Warning)
	assert.True(t, w.pattern(watch.ID, "WARN card declined").Warning)
	require.NoError(t, w.SetMark(watch.ID, lost.ID, logdetect.MarkImportant))
	require.NoError(t, w.Suggest(watch.ID, lost.ID, Suggestion{Mark: logdetect.MarkImportant, Reason: "money"}))
	w.until("it is read", func() bool { return w.watch(watch.ID).Trouble == "" })
	w.stop()

	w.clock.set(t0.Add(time.Minute))
	w.start()
	tail = testutil.Recv(t, w.tails.opens, "the tail after the restart")
	assert.Equal(t, t0.Add(time.Minute-lookBack), *tail.q.Since)
	assert.Len(t, tail.q.Seen, 2, "the last line of each container")
	back := w.pattern(watch.ID, "ERROR payment lost")
	assert.Equal(t, logdetect.MarkImportant, back.Mark)
	assert.Equal(t, &Suggestion{Mark: logdetect.MarkImportant, Reason: "money"}, back.Suggestion)
	assert.Equal(t, 1, w.watch(watch.ID).UnmarkedCount)
	w.until("it is read again", func() bool { return w.watch(watch.ID).Trouble == "" })

	signs, trouble, err := w.Signs(watch.ID)
	require.NoError(t, err)
	assert.Empty(t, trouble)
	require.Len(t, signs, 1)
	assert.Equal(t, logdetect.SignImportant, signs[0].Kind)
	assert.Equal(t, back, signs[0].Pattern)
}

func TestATailCutInThePastLeavesNoLineUnread(t *testing.T) {
	for name, cut := range map[string]func(*world, opened){
		"a drop":    func(_ *world, tail opened) { tail.end <- errors.New("dropped") },
		"a restart": func(w *world, _ opened) { w.stop(); w.start() },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			watch, tail := w.add()
			past := t0.Add(-lookBack)
			read := lineOf("web-1", past.Add(20*time.Minute), "ERROR payment lost")
			tail.line(t, "web-1", past.Add(10*time.Minute), "ERROR payment lost")
			tail.line(t, "web-1", read.Timestamp, read.Message)
			tail.taken()
			w.clock.set(t0.Add(settle))
			w.until("beats while the rest is on its way", func() bool {
				held, err := w.watched(watch.ID)
				require.NoError(t, err)
				held.mu.Lock()
				defer held.mu.Unlock()
				return held.upTo.Equal(t0.Add(settle))
			})
			cut(w, tail)

			tail = testutil.Recv(t, w.tails.opens, "the next tail")
			unread := past.Add(5 * time.Minute)
			assert.False(t, tail.q.Since.After(unread), "the container not heard of yet is read from the start")
			assert.Equal(t, []string{read.Cursor()}, tail.q.Seen, "the other from its last line")
			tail.line(t, "web-2", unread, "WARN card declined")
			tail.line(t, "web-1", past.Add(30*time.Minute), "ERROR payment lost")
			tail.taken()
			w.clock.set(t0.Add(2 * settle))
			w.pattern(watch.ID, "WARN card declined")
			w.until("every line counted once", func() bool { return w.pattern(watch.ID, "ERROR payment lost").Count == 3 })
		})
	}
}

func TestAQuietContainersPlaceIsKeptAsFarBackAsATailStarts(t *testing.T) {
	w := newWorld(t)
	_, tail := w.add()
	tail.line(t, "web-1", t0.Add(-5*time.Hour), "INFO ready")
	tail.taken()
	w.stop()
	w.start()
	tail = testutil.Recv(t, w.tails.opens, "the tail after a restart")
	assert.Len(t, tail.q.Seen, 1)

	w.stop()
	w.clock.set(t0.Add(lookBack))
	w.start()
	testutil.Recv(t, w.tails.opens, "the tail a day later")
	w.stop()
	w.start()
	tail = testutil.Recv(t, w.tails.opens, "the tail once that day was saved")
	assert.Empty(t, tail.q.Seen)
}

func TestTimeNotReadIsMissedOnce(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	tail.line(t, "web-1", t0, "INFO started")
	w.until("it is read", func() bool { return w.watch(watch.ID).LearnUntil.Equal(t0.Add(config.Learn)) })
	w.stop()

	w.clock.set(t0.Add(10 * time.Hour))
	w.start()
	tail = testutil.Recv(t, w.tails.opens, "the tail after ten hours")
	assert.Equal(t, t0.Add(10*time.Hour-lookBack), *tail.q.Since)
	assert.Equal(t, t0.Add(config.Learn+10*time.Hour), w.watch(watch.ID).LearnUntil)
	tail.end <- errors.New("dropped")
	tail = testutil.Recv(t, w.tails.opens, "the tail opened again")
	assert.Equal(t, t0.Add(config.Learn+10*time.Hour), w.watch(watch.ID).LearnUntil, "counted once")

	// A cluster that does not answer is not read, however long its tail stays open.
	w.clusters.set(func() { w.clusters.down = errors.New("no route") })
	w.until("the cluster is down", func() bool { return w.watch(watch.ID).Trouble == troubleUnreachable })
	w.clock.set(t0.Add(12 * time.Hour))
	w.clusters.set(func() { w.clusters.down = nil })
	w.until("it is read again", func() bool {
		return w.watch(watch.ID).LearnUntil.Equal(t0.Add(config.Learn + 12*time.Hour))
	})
}

func TestAWatchSaysWhyItReadsNothing(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	w.tails.mu.Lock()
	w.tails.err = refusal.New(refusal.CodeSyncing, "the cluster is still loading")
	w.tails.mu.Unlock()
	ended := refusal.New(refusal.CodeFinished, "every container has stopped")
	tail.frames <- logs.TailFrame{Notice: &logs.Notice{Code: refusal.CodeStreamSkipped}}
	tail.frames <- logs.TailFrame{Ended: &ended}
	w.until("a refusal's own words", func() bool { return w.watch(watch.ID).Trouble == "the cluster is still loading" })
	_, trouble, err := w.Signs(watch.ID)
	require.NoError(t, err)
	assert.Equal(t, "the cluster is still loading", trouble)

	w.tails.mu.Lock()
	w.tails.err = errors.New("a name of theirs")
	w.tails.mu.Unlock()
	w.until("no text of an error", func() bool { return w.watch(watch.ID).Trouble == troubleFailed })

	w.tails.mu.Lock()
	w.tails.err = nil
	w.tails.mu.Unlock()
	tail = testutil.Recv(t, w.tails.opens, "the tail opened again")
	w.until("it is read again", func() bool { return w.watch(watch.ID).Trouble == "" })
	tail.end <- nil
	testutil.Recv(t, w.tails.opens, "a tail that ended without a word is opened again")
}

func TestAStopEndsTheWaitForTheNextTail(t *testing.T) {
	w := newWorld(t)
	w.stop()
	w.tails.err = errors.New("refused")
	s, err := newService(w.dir, w.db, w.clusters, w.tails, pace{now: w.clock.now, beat: time.Millisecond, save: time.Minute, retry: time.Hour})
	require.NoError(t, err)
	stop, err := s.Start(t.Context())
	require.NoError(t, err)
	_, err = s.Add(t.Context(), web)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.List()[0].Trouble == troubleFailed }, 5*time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, stop(ctx))
}

func TestABurstNamesWhatIsWrittenMost(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	tail.line(t, "web-1", t0.Add(-lookBack), "INFO started")
	tail.line(t, "web-1", t0.Add(-lookBack), "ERROR queue is full")
	tail.line(t, "web-1", t0.Add(-lookBack), "ERROR disk is slow")
	for i := range 40 {
		tail.line(t, "web-1", t0.Add(time.Duration(i)*time.Second), "ERROR queue is full")
	}
	tail.line(t, "web-1", t0.Add(41*time.Second), "ERROR disk is slow")
	tail.taken()
	w.clock.set(t0.Add(time.Minute))
	var signs []Sign
	w.until("the burst", func() bool {
		var err error
		signs, _, err = w.Signs(watch.ID)
		require.NoError(t, err)
		return len(signs) == 1 && len(signs[0].Top) == 2
	})
	assert.Equal(t, logdetect.SignBurst, signs[0].Kind)
	assert.Equal(t, 2, signs[0].Usual)
	assert.Equal(t, config.SpikeFloor, signs[0].Limit)
	assert.Equal(t, "ERROR queue is full", signs[0].Top[0].Text)
}

func TestRemoveForgetsTheService(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	held, err := w.watched(watch.ID)
	require.NoError(t, err)
	require.NoError(t, w.Remove(watch.ID))
	testutil.WaitClosed(t, tail.done, "the tail")
	assert.Empty(t, w.List())
	require.NoError(t, held.save(), "a save under way writes nothing")
	files, err := os.ReadDir(w.dir)
	require.NoError(t, err)
	assert.Empty(t, files)
	assert.ErrorIs(t, w.Remove(watch.ID), ErrNotFound)
}

func TestAWatchGoesWithItsCluster(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.add()
	w.clusters.set(func() { w.clusters.getErr = errors.New("busy") })
	w.db.Notify(appdb.KeyClusters)
	w.until("the cluster could not be read", func() bool {
		w.clusters.mu.Lock()
		defer w.clusters.mu.Unlock()
		return w.clusters.failed > 0
	})
	assert.Equal(t, watch.ID, w.watch(watch.ID).ID)
	w.clusters.set(func() {
		w.clusters.held["c1"], w.clusters.getErr = &cluster.Cluster{ID: "c1", DeletionRequestedAt: &t0}, nil
	})
	w.db.Notify(appdb.KeyClusters)
	w.until("the watch is gone", func() bool { return len(w.List()) == 0 })
}

func TestWhatCannotBeWatchedIsRefused(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	for name, src := range map[string]Source{
		"no name":      {ClusterID: "c1", Kind: logs.SourceDeployment, Namespace: "shop"},
		"no namespace": {ClusterID: "c1", Kind: logs.SourceDeployment, Name: "web"},
		"a job":        {ClusterID: "c1", Kind: logs.SourceJob, Namespace: "shop", Name: "web"},
		"no cluster":   {ClusterID: "c2", Kind: logs.SourceDeployment, Namespace: "shop", Name: "web"},
	} {
		_, err := w.Add(ctx, src)
		assert.ErrorIs(t, err, ErrInvalid, name)
	}
	for i := range MaxWatches {
		src := web
		src.Name = fmt.Sprint("web-", i)
		_, err := w.Add(ctx, src)
		require.NoError(t, err)
	}
	_, err := w.Add(ctx, web)
	require.ErrorIs(t, err, ErrTooMany)

	w.clusters.set(func() { w.clusters.getErr = errors.New("busy") })
	_, err = w.Add(ctx, web)
	assert.ErrorContains(t, err, "busy")
}

func TestAMarkNamesAPatternTheServiceHas(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.add()
	assert.ErrorIs(t, w.SetMark(watch.ID, 1, "loud"), ErrInvalid)
	assert.ErrorIs(t, w.SetMark(watch.ID, 1, logdetect.MarkImportant), ErrNotFound)
	assert.ErrorIs(t, w.SetMark("none", 1, logdetect.MarkImportant), ErrNotFound)
	assert.ErrorIs(t, w.Suggest(watch.ID, 1, Suggestion{}), ErrNotFound)
	assert.ErrorIs(t, w.Suggest("none", 1, Suggestion{}), ErrNotFound)
	_, err := w.Patterns("none")
	require.ErrorIs(t, err, ErrNotFound)
	_, _, err = w.Signs("none")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestTheStateWatchesFollowWhatIsServed(t *testing.T) {
	w := newWorld(t)
	list, err := w.WatchListState(t.Context())
	require.NoError(t, err)
	assert.Empty(t, testutil.Recv(t, list.Frames, "the empty list"))
	watch, tail := w.add()
	for len(testutil.Recv(t, list.Frames, "the watch")) == 0 { //nolint:revive // each frame is the whole list
	}

	_, err = w.WatchPatternsState(t.Context(), "none")
	require.ErrorIs(t, err, ErrNotFound)
	patterns, err := w.WatchPatternsState(t.Context(), watch.ID)
	require.NoError(t, err)
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	for len(testutil.Recv(t, patterns.Frames, "the pattern")) == 0 { //nolint:revive // each frame is the whole list
	}
	require.NoError(t, w.Remove(watch.ID))
	testutil.WaitClosed(t, patterns.Frames, "the patterns of a service not watched")
	require.ErrorIs(t, patterns.Err(), ErrNotFound)

	w.stop()
	testutil.WaitClosed(t, list.Frames, "the list once stopped")
	require.NoError(t, list.Err())
	_, err = w.WatchListState(t.Context())
	require.ErrorIs(t, err, ErrStopping)
	_, err = w.Add(t.Context(), web)
	require.ErrorIs(t, err, ErrStopping)
}

func TestAFileThatCannotBeReadIsLeftAlone(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.add()
	w.stop()
	broken := map[string]string{
		appdb.NewID() + ".json": `{`,
		appdb.NewID() + ".json": `{"schemaVersion":2}`,
		appdb.NewID() + ".json": `{"schemaVersion":1,"detector":{"odd":[[0,9]]}}`,
		"notes.json":            `{}`,
		"readme.txt":            ``,
	}
	for name, body := range broken {
		require.NoError(t, os.WriteFile(filepath.Join(w.dir, name), []byte(body), 0o600))
	}
	w.start()
	require.Len(t, w.List(), 1)
	assert.Equal(t, watch.ID, w.List()[0].ID)
	files, err := os.ReadDir(w.dir)
	require.NoError(t, err)
	assert.Len(t, files, len(broken)+1)

	// No system opens this name. A file in the folder's place is a missing folder on Windows.
	_, err = New(filepath.Join(w.dir, "a\x00b"), w.db, w.clusters, w.tails)
	require.Error(t, err, "a folder that cannot be read")
}

func TestAWatchThatCannotBeSavedIsNotAdded(t *testing.T) {
	w := newWorld(t)
	require.NoError(t, os.WriteFile(w.dir, nil, 0o600))
	_, err := w.Add(t.Context(), web)
	require.Error(t, err)
	assert.Empty(t, w.List())
}

func TestWhatWasLearntIsSavedEveryMinute(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.add()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(time.Minute))
	w.pattern(watch.ID, "ERROR payment lost")
	w.until("the file holds it", func() bool {
		w.clock.set(w.clock.now().Add(time.Minute))
		back, err := loadWatched(w.dir, watch.ID)
		return err == nil && len(back.patterns()) == 1
	})
}

func TestAServiceNotStartedHoldsItsWatches(t *testing.T) {
	w := newWorld(t)
	s, err := New(filepath.Join(t.TempDir(), "log-watch"), w.db, w.clusters, w.tails)
	require.NoError(t, err)
	first, err := s.Add(t.Context(), web)
	require.NoError(t, err)
	api := web
	api.Name = "api"
	second, err := s.Add(t.Context(), api)
	require.NoError(t, err)
	assert.Equal(t, []Watch{first, second}, s.List())
	assert.Equal(t, TroubleOpening, first.Trouble)
	require.NoError(t, s.Remove(first.ID))
	assert.Equal(t, []Watch{second}, s.List())
	require.NoError(t, s.Close())
}

func TestAFolderInTheWayOfAFileLosesNoWatch(t *testing.T) {
	logged := testutil.CaptureLogs(t)
	w := newWorld(t)
	watch, tail := w.add()
	path := filepath.Join(w.dir, watch.ID+".json")
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.MkdirAll(filepath.Join(path, "held"), 0o700))
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(time.Minute))
	w.until("the failed save is logged", func() bool { return strings.Contains(logged.String(), "was not saved") })
	w.pattern(watch.ID, "ERROR payment lost")

	w.clusters.set(func() { delete(w.clusters.held, "c1") })
	w.db.Notify(appdb.KeyClusters)
	w.until("the failed removal is logged", func() bool { return strings.Contains(logged.String(), "was not removed") })
	assert.Empty(t, w.List())
}

func TestNothingReadIsNothingToSave(t *testing.T) {
	w := newWorld(t)
	w.clusters.set(func() { w.clusters.down = errors.New("no route") })
	watch, tail := w.add()
	path := filepath.Join(w.dir, watch.ID+".json")
	before, err := os.Stat(path)
	require.NoError(t, err)
	tail.end <- nil
	testutil.Recv(t, w.tails.opens, "the tail opened again")
	after, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "a save makes a new file")
}

func TestASubscriberThatLeavesUnreadFramesEndsItsStream(t *testing.T) {
	w := newWorld(t)
	w.add()
	ctx, leave := context.WithCancel(t.Context())
	list, err := w.WatchListState(ctx)
	require.NoError(t, err)
	// Each beat is a frame, and no one reads the second.
	w.until("a frame waits", func() bool { return len(list.Frames) == 1 })
	leave()
	testutil.WaitClosed(t, list.Frames, "the stream")
	require.NoError(t, list.Err())
}
