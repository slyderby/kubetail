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
	"slices"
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

// fakeClusters is the cluster service as the log watch reads it: the clusters it has, the
// services each has a pod of, and whether they answer.
type fakeClusters struct {
	cluster.Service
	mu       sync.Mutex
	held     map[cluster.ClusterID]*cluster.Cluster
	services map[cluster.ClusterID][]Source
	getErr   error
	failed   int // the gets answered with getErr
	down     error
}

func (f *fakeClusters) Clusters() cluster.Clusters     { return clustersOf{f: f} }
func (f *fakeClusters) Caches() cluster.Caches         { return cachesOf{} }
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

func (c clustersOf) ReadActive(ctx context.Context, id cluster.ClusterID, read func(context.Context, cluster.ActiveCluster) error) error {
	return read(ctx, cluster.ActiveCluster{Cluster: &cluster.Cluster{ID: id}, Cache: &cluster.ClusterCache{ID: 1}})
}

type cachesOf struct{ cluster.Caches }

func (cachesOf) Health(context.Context, cluster.ClusterID, cluster.ClusterCacheID) (cluster.ClusterCacheHealth, bool, error) {
	return cluster.ClusterCacheHealth{Reason: "Watching"}, true, nil
}

type dataOf struct {
	cluster.CachedData
	f *fakeClusters
}

func (d dataOf) ReadActive(ctx context.Context, id cluster.ClusterID, serverUID string, maxRows, maxBytes int, read func(cluster.CacheReading, cluster.ActiveCluster) error) error {
	return cluster.ReadActiveCache(ctx, d.f, id, serverUID, maxRows, maxBytes, read)
}

func (d dataOf) ReadOwn(_ context.Context, id cluster.ClusterID, _ cluster.ClusterCacheID, read func(cluster.OwnQuery) error) (bool, error) {
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	if d.f.down != nil {
		return true, d.f.down
	}
	return true, read(func(string, int, int, ...any) (cluster.ClusterCachedDataQueryResult, error) {
		var res cluster.ClusterCachedDataQueryResult
		for _, src := range d.f.services[id] {
			_, kind := logs.MirrorKind(src.Kind)
			res.Rows = append(res.Rows, []any{kind, src.Namespace, src.Name, "uid of " + src.Name})
		}
		return res, nil
	})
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

// fakeTails hands each tail a watch opens to the test, or refuses it. What is read back of
// a log is answered by fetch.
type fakeTails struct {
	opens chan opened
	mu    sync.Mutex
	err   error
	fetch func(context.Context, logs.FetchRequest) (logs.FetchResponse, error)
}

func (f *fakeTails) Fetch(ctx context.Context, _ cluster.ClusterID, q logs.FetchRequest) (logs.FetchResponse, error) {
	return f.fetch(ctx, q)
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
		clusters: &fakeClusters{
			held:     map[cluster.ClusterID]*cluster.Cluster{"c1": {ID: "c1"}},
			services: map[cluster.ClusterID][]Source{"c1": {web}},
		},
		tails: &fakeTails{opens: make(chan opened, 2*maxServices)},
	}
	w.start()
	t.Cleanup(func() { w.stop() })
	return w
}

// start builds the service over the files of the last one and starts it.
func (w *world) start() {
	w.t.Helper()
	s, err := newService(w.dir, w.db, w.clusters, w.tails, pace{now: w.clock.now, beat: time.Millisecond, save: time.Minute, retry: time.Millisecond, recall: time.Minute})
	require.NoError(w.t, err)
	stop, err := s.Start(w.t.Context())
	require.NoError(w.t, err)
	w.Service = s
	w.stop = sync.OnceFunc(func() {
		assert.NoError(w.t, stop(context.Background()))
		assert.NoError(w.t, s.Close())
	})
}

// read has the logs of c1 read, and returns its one service and its tail.
func (w *world) read() (Watch, opened) {
	w.t.Helper()
	require.NoError(w.t, w.SetReading(w.t.Context(), "c1", true))
	tail := testutil.Recv(w.t, w.tails.opens, "the tail")
	watches := w.List()
	require.Len(w.t, watches, 1)
	assert.Equal(w.t, "uid of web", watches[0].UID)
	return watches[0], tail
}

// files is the names of the folder's files.
func (w *world) files() []string {
	w.t.Helper()
	entries, err := os.ReadDir(w.dir)
	require.NoError(w.t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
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

// signs is what is unusual in the log of the service id names, nil when it is none of c1's.
func (w *world) signs(id string) []Sign {
	w.t.Helper()
	services, _, err := w.Signs("c1")
	require.NoError(w.t, err)
	for _, s := range services {
		if s.ID == id {
			return s.Signs
		}
	}
	return nil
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

func TestAServiceIsReadWholeFromADayBackRedacted(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	assert.Equal(t, web, watch.Source)
	assert.True(t, tail.q.ForModel)
	assert.Equal(t, t0.Add(-lookBack), *tail.q.Since)
	assert.Equal(t, []logs.ScopeSource{{Namespace: "shop", Kind: logs.SourceDeployment, Name: "web", AllContainers: true}}, tail.q.Sources)
}

func TestLearningStartsAtTheLogsFirstLine(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0.Add(-20*time.Minute), "INFO started")
	tail.line(t, "web-1", t0.Add(-19*time.Minute), "INFO ready")
	w.until("the norm is learnt from the first line", func() bool {
		return w.watch(watch.ID).LearnUntil.Equal(t0.Add(-20*time.Minute + config.Learn))
	})
	assert.True(t, w.watch(watch.ID).Learning)
	assert.Zero(t, w.State("c1").PatternCount)
}

func TestARestartGoesOnWhereTheLogWasRead(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.line(t, "web-2", t0, "WARN card declined")
	tail.taken()
	w.clock.set(t0.Add(settle))
	lost := w.pattern(watch.ID, "ERROR payment lost")
	w.pattern(watch.ID, "WARN card declined")
	assert.Equal(t, "ERROR payment lost", lost.Sample)
	assert.Equal(t, logdetect.LevelError, lost.Level)
	assert.Equal(t, logdetect.LevelWarn, w.pattern(watch.ID, "WARN card declined").Level)
	require.NoError(t, w.SetRule(watch.ID, lost.ID, logdetect.Rule{Mark: logdetect.MarkImportant}))
	require.NoError(t, w.Suggest(watch.ID, lost.ID, Suggestion{Mark: logdetect.MarkImportant, Reason: "money"}))
	w.until("it is read", func() bool { return w.watch(watch.ID).Trouble == "" })
	w.stop()

	w.clock.set(t0.Add(time.Minute))
	w.start()
	tail = testutil.Recv(t, w.tails.opens, "the tail after the restart")
	assert.Equal(t, t0.Add(time.Minute-lookBack), *tail.q.Since)
	assert.Len(t, tail.q.Seen, 2, "the last line of each container")
	back := w.pattern(watch.ID, "ERROR payment lost")
	assert.Equal(t, logdetect.MarkImportant, back.Rule.Mark)
	assert.Equal(t, &Suggestion{Mark: logdetect.MarkImportant, Reason: "money"}, back.Suggestion)
	w.until("it is read again", func() bool { return w.watch(watch.ID).Trouble == "" })

	signs := w.signs(watch.ID)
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
			watch, tail := w.read()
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
	_, tail := w.read()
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
	watch, tail := w.read()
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
	watch, tail := w.read()
	w.tails.mu.Lock()
	w.tails.err = refusal.New(refusal.CodeSyncing, "the cluster is still loading")
	w.tails.mu.Unlock()
	ended := refusal.New(refusal.CodeFinished, "every container has stopped")
	tail.frames <- logs.TailFrame{Notice: &logs.Notice{Code: refusal.CodeStreamSkipped}}
	tail.frames <- logs.TailFrame{Ended: &ended}
	w.until("a refusal's own words", func() bool { return w.watch(watch.ID).Trouble == "the cluster is still loading" })
	signs, trouble, err := w.Signs("c1")
	require.NoError(t, err)
	assert.Empty(t, trouble, "the cluster answers")
	assert.Equal(t, "the cluster is still loading", signs[0].Trouble)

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

func TestNoTailIsOpenedWhileTheClusterDoesNotAnswer(t *testing.T) {
	w := newWorld(t)
	service := newWatched(w.dir, appdb.NewID(), web, t0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Service.read(ctx, &loop{id: "c1", trouble: troubleUnreachable}, service)
	}()
	w.until("why nothing is read", func() bool { return service.served(t0).Trouble == troubleUnreachable })
	cancel()
	testutil.WaitClosed(t, done, "the reader")
	assert.Empty(t, w.tails.opens)
}

func TestAStopEndsTheWaitForTheNextTail(t *testing.T) {
	w := newWorld(t)
	w.stop()
	w.tails.err = errors.New("refused")
	s, err := newService(w.dir, w.db, w.clusters, w.tails, pace{now: w.clock.now, beat: time.Millisecond, save: time.Minute, retry: time.Hour})
	require.NoError(t, err)
	stop, err := s.Start(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.SetReading(t.Context(), "c1", true))
	require.Eventually(t, func() bool { l := s.List(); return len(l) == 1 && l[0].Trouble == troubleFailed }, 5*time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, stop(ctx))
}

func TestABurstNamesWhatIsWrittenMost(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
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
		signs = w.signs(watch.ID)
		return len(signs) == 1 && len(signs[0].Top) == 2
	})
	assert.Equal(t, logdetect.SignBurst, signs[0].Kind)
	assert.Equal(t, 2, signs[0].Usual)
	assert.Equal(t, config.SpikeFloor, signs[0].Limit)
	assert.Equal(t, "ERROR queue is full", signs[0].Top[0].Text)
}

func TestAServiceThatIsGoneIsForgottenInAWeek(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	w.pattern(watch.ID, "ERROR payment lost")
	w.clusters.set(func() { w.clusters.services["c1"] = nil })
	testutil.WaitClosed(t, tail.done, "the tail")
	w.until("no service is read", func() bool { return len(w.List()) == 0 })
	assert.Empty(t, w.signs(watch.ID))
	state := w.State("c1")
	require.Len(t, state.Services, 1)
	assert.True(t, state.Services[0].Gone)
	assert.Empty(t, state.Services[0].UID)
	assert.Len(t, state.Patterns, 1, "what it wrote is kept")

	// It is back within the week, and what was learnt of it with it.
	w.stop()
	w.clock.set(t0.Add(forgetAfter - time.Hour))
	w.clusters.set(func() { w.clusters.services["c1"] = []Source{web} })
	w.start()
	testutil.Recv(t, w.tails.opens, "the tail of the service that is back")
	w.pattern(watch.ID, "ERROR payment lost")

	w.clusters.set(func() { w.clusters.services["c1"] = nil })
	w.until("it is gone again", func() bool { return len(w.List()) == 0 })
	w.stop()
	w.clock.set(t0.Add(2*forgetAfter - time.Hour))
	w.start()
	w.until("it is forgotten", func() bool { return len(w.State("c1").Services) == 0 && slices.Equal(w.files(), []string{choicesFile}) })
}

func TestASaveUnderWayBringsNoForgottenServiceBack(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.read()
	held, err := w.watched(watch.ID)
	require.NoError(t, err)
	w.stop()
	assert.Len(t, w.files(), 2)
	w.forget(held)
	require.NoError(t, held.save())
	assert.Equal(t, []string{choicesFile}, w.files())
}

func TestAWatchGoesWithItsCluster(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.read()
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
	w.until("what was learnt is gone", func() bool { return len(w.State("c1").Services) == 0 && slices.Equal(w.files(), []string{choicesFile}) })
	assert.Equal(t, State{}, w.State("c1"), "so is the choice")
}

func TestWhatWasLearntGoesThoughTheChoiceStays(t *testing.T) {
	logged := testutil.CaptureLogs(t)
	w := newWorld(t)
	w.read()
	// A folder in the file's place is not replaced.
	require.NoError(t, os.Remove(filepath.Join(w.dir, choicesFile)))
	require.NoError(t, os.Mkdir(filepath.Join(w.dir, choicesFile), 0o700))
	w.clusters.set(func() { delete(w.clusters.held, "c1") })
	w.db.Notify(appdb.KeyClusters)
	w.until("the cluster is forgotten", func() bool { return assert.ObjectsAreEqual(State{}, w.State("c1")) })
	assert.Contains(t, logged.String(), "was not removed")
}

func TestOnlyAClusterKubetailHasIsRead(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	require.ErrorIs(t, w.SetReading(ctx, "c2", true), ErrInvalid)
	w.clusters.set(func() { w.clusters.held["c2"] = &cluster.Cluster{ID: "c2", DeletionRequestedAt: &t0} })
	require.ErrorIs(t, w.SetReading(ctx, "c2", true), ErrInvalid)
	w.clusters.set(func() { w.clusters.getErr = errors.New("busy") })
	require.ErrorContains(t, w.SetReading(ctx, "c1", true), "busy")
	assert.Nil(t, w.State("c1").Reading, "nobody decided")
}

func TestNoClusterIsReadUntilTheUserHasItRead(t *testing.T) {
	w := newWorld(t)
	assert.Empty(t, w.Clusters())
	assert.Equal(t, State{}, w.State("c1"))
	w.read()
	assert.Equal(t, []cluster.ClusterID{"c1"}, w.Clusters())
}

func TestAPauseKeepsWhatWasLearnt(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	assert.Equal(t, new(true), w.State("c1").Reading)
	require.NoError(t, w.SetReading(t.Context(), "c1", true), "read already")
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	w.pattern(watch.ID, "ERROR payment lost")

	require.NoError(t, w.SetReading(t.Context(), "c1", false))
	testutil.WaitClosed(t, tail.done, "the tail")
	assert.Empty(t, w.List())
	assert.Empty(t, w.Clusters())
	_, _, err := w.Signs("c1")
	require.ErrorIs(t, err, ErrNotFound)
	w.stop()
	w.start()
	state := w.State("c1")
	assert.Equal(t, new(false), state.Reading, "kept past a restart")
	assert.Len(t, state.Patterns, 1)

	require.NoError(t, w.SetReading(t.Context(), "c1", true))
	tail = testutil.Recv(t, w.tails.opens, "the tail of a cluster read again")
	assert.Len(t, tail.q.Seen, 1)
	assert.Equal(t, watch.ID, w.List()[0].ID)
}

func TestWhatWasUnusualStaysSoWhileTheLogIsNotRead(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	require.NoError(t, w.SetRule(watch.ID, w.pattern(watch.ID, "ERROR payment lost").ID, logdetect.Rule{Mark: logdetect.MarkImportant}))
	w.until("it is read", func() bool { return w.watch(watch.ID).Trouble == "" })
	w.tails.mu.Lock()
	w.tails.err = refusal.New(refusal.CodeUnauthorized, "access denied")
	w.tails.mu.Unlock()
	tail.end <- errors.New("dropped")
	w.until("it is not read", func() bool { return w.watch(watch.ID).Trouble == "access denied" })
	w.clock.set(t0.Add(time.Hour))
	require.Len(t, w.signs(watch.ID), 1)

	w.clusters.set(func() { w.clusters.down = errors.New("no route") })
	w.until("the cluster is down", func() bool {
		_, trouble, err := w.Signs("c1")
		return err == nil && trouble == troubleUnreachable
	})
	assert.Equal(t, troubleUnreachable, w.State("c1").Trouble)
}

func TestACacheThatIsLoadingIsNoOutage(t *testing.T) {
	w := newWorld(t)
	w.clusters.set(func() { w.clusters.down = cluster.ErrSyncing })
	require.NoError(t, w.SetReading(t.Context(), "c1", true))
	changes, done := w.Changes()
	defer done()
	for range 3 {
		testutil.Recv(t, changes, "a look")
	}
	assert.Equal(t, TroubleOpening, w.State("c1").Trouble)
	w.clusters.set(func() { w.clusters.down = nil })
	testutil.Recv(t, w.tails.opens, "the tail")
	assert.Empty(t, w.State("c1").Trouble)
	w.clusters.set(func() { w.clusters.down = cluster.ErrSyncing })
	w.until("the cache of a cluster that was read is lost", func() bool { return w.State("c1").Trouble == troubleUnreachable })
}

func TestTheServicesPastTheMostAreCounted(t *testing.T) {
	w := newWorld(t)
	_, tail := w.read()
	services := []Source{web}
	for i := range maxServices + 1 {
		src := web
		src.Name = fmt.Sprintf("a-%03d", i)
		services = append([]Source{src}, services...)
	}
	w.clusters.set(func() { w.clusters.services["c1"] = services })
	for range maxServices - 1 {
		testutil.Recv(t, w.tails.opens, "a tail each")
	}
	w.until("two are left out", func() bool { return w.State("c1").Skipped == 2 })
	assert.Len(t, w.List(), maxServices)
	select {
	case <-tail.done:
		require.Fail(t, "a new service took the place of one that is read")
	default:
	}
}

func TestAMarkNamesAPatternTheServiceHas(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.read()
	assert.ErrorIs(t, w.SetRule(watch.ID, 1, logdetect.Rule{Mark: "loud"}), ErrInvalid)
	assert.ErrorIs(t, w.SetRule(watch.ID, 1, logdetect.Rule{Mark: logdetect.MarkImportant}), ErrNotFound)
	assert.ErrorIs(t, w.SetRule("none", 1, logdetect.Rule{Mark: logdetect.MarkImportant}), ErrNotFound)
	assert.ErrorIs(t, w.Suggest(watch.ID, 1, Suggestion{}), ErrNotFound)
	assert.ErrorIs(t, w.Suggest("none", 1, Suggestion{}), ErrNotFound)
	_, err := w.Patterns("none")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestTheStateWatchFollowsACluster(t *testing.T) {
	w := newWorld(t)
	states, err := w.WatchState(t.Context(), "c1")
	require.NoError(t, err)
	assert.Equal(t, State{}, testutil.Recv(t, states.Frames, "a cluster nobody decided on"))
	_, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	var state State
	for state.PatternCount == 0 || state.Services[0].Trouble != "" {
		state = testutil.Recv(t, states.Frames, "the pattern")
	}
	assert.Equal(t, web, state.Services[0].Source)
	assert.Equal(t, state.Services[0].ID, state.Patterns[0].WatchID)
	// A negative assertion: each beat is a notice, and nothing it shows has changed.
	testutil.NoRecv(t, states.Frames, 20*time.Millisecond, "the same state")

	w.stop()
	testutil.WaitClosed(t, states.Frames, "the stream once stopped")
	require.NoError(t, states.Err())
	_, err = w.WatchState(t.Context(), "c1")
	require.ErrorIs(t, err, ErrStopping)
	require.ErrorIs(t, w.SetReading(t.Context(), "c1", false), ErrStopping)
}

func TestAStateHoldsTheImportantThenTheLastWritten(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.read()
	held, err := w.watched(watch.ID)
	require.NoError(t, err)
	word := func(i int) string { return string([]rune{rune('a' + i/676), rune('a' + i/26%26), rune('a' + i%26)}) }
	held.mu.Lock()
	for i := range MaxPatterns + 1 {
		text := word(i) + "x " + word(i) + "y " + word(i) + "z"
		held.det.Observe(logdetect.Entry{Time: t0.Add(time.Duration(i) * time.Second), Level: logdetect.LevelError, Text: text, Raw: text})
	}
	oldest := slices.MinFunc(held.det.Patterns(), func(a, b *logdetect.Pattern) int { return a.Last().Compare(b.Last()) })
	held.mu.Unlock()
	require.NoError(t, w.SetRule(watch.ID, oldest.ID(), logdetect.Rule{Mark: logdetect.MarkImportant}))
	state := w.State("c1")
	assert.Equal(t, MaxPatterns+1, state.PatternCount)
	require.Len(t, state.Patterns, MaxPatterns)
	assert.Equal(t, oldest.ID(), state.Patterns[0].ID)
	assert.Equal(t, t0.Add(MaxPatterns*time.Second), state.Patterns[1].Last)
}

func TestAFileThatCannotBeReadIsLeftAlone(t *testing.T) {
	w := newWorld(t)
	watch, _ := w.read()
	w.stop()
	broken := map[string]string{
		appdb.NewID() + ".json": `{`,
		appdb.NewID() + ".json": `{"schemaVersion":3}`,
		appdb.NewID() + ".json": `{"schemaVersion":1,"detector":{"odd":[[0,9]]}}`,
		"notes.json":            `{}`,
		"readme.txt":            ``,
	}
	for name, body := range broken {
		require.NoError(t, os.WriteFile(filepath.Join(w.dir, name), []byte(body), 0o600))
	}
	w.start()
	require.Len(t, w.State("c1").Services, 1)
	assert.Equal(t, watch.ID, w.State("c1").Services[0].ID)
	files, err := os.ReadDir(w.dir)
	require.NoError(t, err)
	assert.Len(t, files, len(broken)+2, "the service's and the choices")

	// No system opens this name. A file in the folder's place is a missing folder on Windows.
	_, err = New(filepath.Join(w.dir, "a\x00b"), w.db, w.clusters, w.tails)
	require.Error(t, err, "a folder that cannot be read")
}

func TestAChoiceThatCannotBeSavedIsNotMade(t *testing.T) {
	w := newWorld(t)
	require.NoError(t, os.WriteFile(w.dir, nil, 0o600))
	require.Error(t, w.SetReading(t.Context(), "c1", true))
	assert.Equal(t, State{}, w.State("c1"))
}

func TestChoicesThatCannotBeReadAreAskedForAnew(t *testing.T) {
	for name, body := range map[string]string{"broken": `{`, "of another version": `{"schemaVersion":2,"reading":{"c1":true}}`} {
		t.Run(name, func(t *testing.T) {
			logged := testutil.CaptureLogs(t)
			w := newWorld(t)
			w.stop()
			require.NoError(t, os.MkdirAll(w.dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(w.dir, choicesFile), []byte(body), 0o600))
			w.start()
			assert.Nil(t, w.State("c1").Reading)
			assert.Contains(t, logged.String(), "could not be read")
		})
	}
}

func TestWhatWasLearntIsSavedAsItIsRead(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(time.Minute))
	w.pattern(watch.ID, "ERROR payment lost")
	w.until("the file holds it", func() bool {
		w.clock.set(w.clock.now().Add(time.Minute))
		back, err := loadWatched(w.dir, watch.ID)
		return err == nil && len(back.patterns(t0)) == 1
	})
}

func TestAServiceNotStartedKeepsTheChoice(t *testing.T) {
	w := newWorld(t)
	w.stop()
	s, err := New(w.dir, w.db, w.clusters, w.tails)
	require.NoError(t, err)
	require.NoError(t, s.SetReading(t.Context(), "c1", true))
	assert.Equal(t, new(true), s.State("c1").Reading)
	assert.Empty(t, s.Clusters())
	require.NoError(t, s.Close())
	w.start()
	testutil.Recv(t, w.tails.opens, "the tail once started")
}

func TestAFolderInTheWayOfAFileLosesNoWatch(t *testing.T) {
	logged := testutil.CaptureLogs(t)
	w := newWorld(t)
	watch, tail := w.read()
	path := filepath.Join(w.dir, watch.ID+".json")
	require.NoError(t, os.MkdirAll(filepath.Join(path, "held"), 0o700))
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(time.Minute))
	w.until("the failed save is logged", func() bool { return strings.Contains(logged.String(), "was not saved") })
	w.pattern(watch.ID, "ERROR payment lost")

	w.clusters.set(func() { delete(w.clusters.held, "c1") })
	w.db.Notify(appdb.KeyClusters)
	w.until("the failed removal is logged", func() bool { return strings.Contains(logged.String(), "was not removed") })
	w.until("it is held no more", func() bool { return len(w.State("c1").Services) == 0 })
}

func TestNothingReadIsNothingToSave(t *testing.T) {
	w := newWorld(t)
	w.clusters.set(func() { w.clusters.down = errors.New("no route") })
	require.NoError(t, w.SetReading(t.Context(), "c1", true))
	w.until("the cluster is down", func() bool { return w.State("c1").Trouble == troubleUnreachable })
	w.stop()
	assert.Equal(t, []string{choicesFile}, w.files())
}

func TestASubscriberThatLeavesUnreadFramesEndsItsStream(t *testing.T) {
	w := newWorld(t)
	ctx, leave := context.WithCancel(t.Context())
	states, err := w.WatchState(ctx, "c1")
	require.NoError(t, err)
	w.read()
	// No one reads the first frame, nor the next.
	w.until("a frame waits", func() bool { return len(states.Frames) == 1 })
	leave()
	testutil.WaitClosed(t, states.Frames, "the stream")
	require.NoError(t, states.Err())
}
