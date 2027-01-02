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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/appdb"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/testutil"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/logline"
)

const wrongCode = `{"level":"info","msg":"the code is invalid","user":"%s"}`

// steps is a rule under which two entries in a minute are a warning.
var steps = logdetect.Rule{
	Mark:  logdetect.MarkUnimportant,
	Steps: []logdetect.Step{{Importance: logdetect.ImportanceWarning, Count: 2, Seconds: 60}},
}

func with(change func(*logdetect.Rule)) logdetect.Rule {
	r := steps
	change(&r)
	return r
}

// two has the logs of c1 read, which has two services.
func (w *world) two() (webID, apiID string, tails map[string]opened) {
	w.t.Helper()
	api := web
	api.Name = "api"
	w.clusters.set(func() { w.clusters.services["c1"] = []Source{api, web} })
	require.NoError(w.t, w.SetReading(w.t.Context(), "c1", true))
	tails = map[string]opened{}
	for range 2 {
		o := testutil.Recv(w.t, w.tails.opens, "a tail")
		tails[o.q.Scope.Sources[0].Name] = o
	}
	for _, s := range w.List() {
		if s.Name == "web" {
			webID = s.ID
		} else {
			apiID = s.ID
		}
	}
	return webID, apiID, tails
}

func TestAnEntryThatRepeatsRisesByItsRuleAndIsASign(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, fmt.Sprintf(wrongCode, "ann"))
	tail.taken()
	w.clock.set(t0.Add(settle))
	p := w.pattern(watch.ID, "the code is invalid")
	assert.Equal(t, logdetect.LevelInfo, p.Level)
	assert.Equal(t, []string{"user"}, p.Fields)
	assert.Equal(t, 1, w.State("c1").OrdinaryCount)
	assert.Empty(t, w.signs(watch.ID), "one entry is nothing")

	byUser := with(func(r *logdetect.Rule) { r.CountBy = "user" })
	require.NoError(t, w.SetRule(watch.ID, p.ID, byUser))
	tail.line(t, "web-1", t0.Add(time.Second), fmt.Sprintf(wrongCode, "bob"))
	tail.line(t, "web-1", t0.Add(2*time.Second), fmt.Sprintf(wrongCode, "bob"))
	tail.taken()
	w.clock.set(t0.Add(2 * settle))
	want := &logdetect.Reach{Importance: logdetect.ImportanceWarning, At: t0.Add(2 * time.Second), Count: 2, Value: "bob"}
	w.until("it rises", func() bool { return w.pattern(watch.ID, "the code is invalid").Now != nil })
	p = w.pattern(watch.ID, "the code is invalid")
	assert.Equal(t, want, p.Now)
	assert.Equal(t, want, p.Reached)
	signs := w.signs(watch.ID)
	require.Len(t, signs, 1)
	assert.Equal(t, logdetect.SignRepeats, signs[0].Kind)
	assert.Equal(t, want, signs[0].Reached)

	// A restart keeps the rule and what it came to.
	w.until("it is read", func() bool { return w.watch(watch.ID).Trouble == "" })
	w.stop()
	w.start()
	back := w.pattern(watch.ID, "the code is invalid")
	assert.Equal(t, byUser, back.Rule)
	assert.Equal(t, want, back.Now)

	w.clock.set(t0.Add(time.Hour))
	back = w.pattern(watch.ID, "the code is invalid")
	assert.Nil(t, back.Now, "it ended")
	assert.Equal(t, want, back.Reached)
}

func TestASharedRuleHoldsInEveryServiceWithoutOneOfItsOwn(t *testing.T) {
	w := newWorld(t)
	webID, apiID, tails := w.two()
	for _, tail := range tails {
		tail.line(t, "pod", t0, fmt.Sprintf(wrongCode, "ann"))
		tail.taken()
	}
	w.clock.set(t0.Add(settle))
	rule := func(id string) logdetect.Rule { return w.pattern(id, "the code is invalid").Rule }
	set := func(id string, r logdetect.Rule) {
		t.Helper()
		require.NoError(t, w.SetRule(id, w.pattern(id, "the code is invalid").ID, r))
	}
	shared := with(func(r *logdetect.Rule) { r.Shared = true })
	set(webID, shared)
	assert.Equal(t, shared, rule(webID))
	assert.Equal(t, shared, rule(apiID))

	// One of its own outranks it, and leaves it to the others.
	own := logdetect.Rule{Mark: logdetect.MarkImportant}
	set(apiID, own)
	assert.Equal(t, own, rule(apiID))

	// Shared again, and then taken away, from either.
	set(apiID, shared)
	set(apiID, logdetect.Rule{})
	assert.Equal(t, logdetect.Rule{}, rule(webID))
	assert.Equal(t, logdetect.Rule{}, rule(apiID))

	// A service that comes later has it from its first entry on.
	set(webID, shared)
	later := web
	later.Name = "later"
	w.clusters.set(func() { w.clusters.services["c1"] = append(w.clusters.services["c1"], later) })
	tail := testutil.Recv(t, w.tails.opens, "the tail of the new service")
	tail.line(t, "pod", t0, fmt.Sprintf(wrongCode, "ann"))
	tail.taken()
	w.clock.set(t0.Add(2 * settle))
	for _, s := range w.List() {
		assert.Equal(t, shared, rule(s.ID), s.Name)
	}
}

func TestASharedRuleGoneFromTheirFileHoldsNoMore(t *testing.T) {
	w := newWorld(t)
	webID, _, tails := w.two()
	tails["web"].line(t, "pod", t0, fmt.Sprintf(wrongCode, "ann"))
	tails["web"].taken()
	w.clock.set(t0.Add(settle))
	require.NoError(t, w.SetRule(webID, w.pattern(webID, "the code is invalid").ID, with(func(r *logdetect.Rule) { r.Shared = true })))
	w.stop()
	require.NoError(t, os.Remove(filepath.Join(w.dir, sharedFile)))
	w.start()
	assert.True(t, w.pattern(webID, "the code is invalid").Rule.Empty())
}

func TestSharedRulesThatCannotBeReadHoldNoMore(t *testing.T) {
	for name, body := range map[string]string{
		"cut short":          `{`,
		"of another version": `{"schemaVersion":2,"clusters":{"c1":[]}}`,
		"that cannot hold":   `{"schemaVersion":1,"clusters":{"c1":[{"lead":"a","words":["a"],"rule":{"steps":[{"importance":"loud","count":1,"seconds":1}]}}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, sharedFile), []byte(body), 0o600))
			assert.Empty(t, loadShared(dir))
		})
	}
}

func TestARuleThatCannotBeSavedDoesNotHold(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	p := w.pattern(watch.ID, "ERROR payment lost")
	// A folder in the file's place cannot be written over.
	require.NoError(t, os.Mkdir(filepath.Join(w.dir, sharedFile), 0o700))
	require.Error(t, w.SetRule(watch.ID, p.ID, with(func(r *logdetect.Rule) { r.Shared = true })))
	assert.True(t, w.pattern(watch.ID, "ERROR payment lost").Rule.Empty())
	require.NoError(t, w.SetRule(watch.ID, p.ID, steps), "one of its own needs no shared file")
}

// A file written before rules had steps reads as one with its marks.
func TestAFileOfMarksReadsAsOneOfRules(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	require.NoError(t, w.SetRule(watch.ID, w.pattern(watch.ID, "ERROR payment lost").ID, logdetect.Rule{Mark: logdetect.MarkImportant}))
	w.stop()

	path := filepath.Join(w.dir, watch.ID+".json")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var f map[string]any
	require.NoError(t, json.Unmarshal(body, &f))
	require.EqualValues(t, fileVersion, f["schemaVersion"])
	f["schemaVersion"] = rulelessVersion
	body, err = json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	w.start()
	assert.Equal(t, logdetect.Rule{Mark: logdetect.MarkImportant}, w.pattern(watch.ID, "ERROR payment lost").Rule)
}

// history answers what is read back of a log with pages, the newest first, each but the
// last with the cursor of the one before it.
func history(t *testing.T, pages ...[]logline.Record) (fetch func(context.Context, logs.FetchRequest) (logs.FetchResponse, error), asked *[]logs.FetchRequest) {
	asked = &[]logs.FetchRequest{}
	return func(_ context.Context, q logs.FetchRequest) (logs.FetchResponse, error) {
		n := len(*asked) % len(pages)
		*asked = append(*asked, q)
		assert.Equal(t, n > 0, q.Cursor != nil)
		resp := logs.FetchResponse{Records: pages[n]}
		if n+1 < len(pages) {
			resp.Page.Prev = new(fmt.Sprint("page ", n+1))
		}
		return resp, nil
	}, asked
}

func TestAPreviewSaysWhatARuleWouldHaveFound(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, fmt.Sprintf(wrongCode, "ann"))
	tail.taken()
	w.clock.set(t0.Add(settle))
	p := w.pattern(watch.ID, "the code is invalid")
	now := t0.Add(settle)
	at := func(ago time.Duration, user string) logline.Record {
		return lineOf("web-1", now.Add(-ago), fmt.Sprintf(wrongCode, user))
	}
	var asked *[]logs.FetchRequest
	w.tails.fetch, asked = history(t,
		[]logline.Record{at(3*time.Hour, "ann"), at(3*time.Hour-time.Second, "bob"), lineOf("web-1", now, "the code is invalid again")},
		[]logline.Record{at(9*time.Hour, "ann"), at(9*time.Hour-time.Second, "ann")},
	)

	got, err := w.PreviewRule(t.Context(), watch.ID, p.ID, with(func(r *logdetect.Rule) { r.CountBy = "user" }))
	require.NoError(t, err)
	assert.Equal(t, now, got.To)
	assert.Equal(t, now.Add(-previewSpan), got.From)
	assert.Len(t, got.Bars, previewBars)
	assert.Equal(t, map[logdetect.Importance]int{logdetect.ImportanceWarning: 1}, got.Surges)
	assert.Equal(t, &logdetect.Reach{Importance: logdetect.ImportanceWarning, At: now.Add(-9*time.Hour + time.Second), Count: 2, Value: "ann"}, got.Last)
	assert.Equal(t, 1, got.Usual)
	assert.Len(t, got.Steps, 3)
	require.Len(t, *asked, 2)
	first := (*asked)[0]
	assert.Equal(t, `the\s+code\s+is\s+invalid`, first.Scope.Grep)
	assert.Equal(t, "web", first.Scope.Sources[0].Name)
	assert.Equal(t, []*time.Time{new(now.Add(-previewSpan)), new(now)}, []*time.Time{first.Since, first.Until})
	assert.True(t, first.ForModel, "redacted as the entries are")

	// Another rule for the same pattern reads nothing again, for a while.
	got, err = w.PreviewRule(t.Context(), watch.ID, p.ID, steps)
	require.NoError(t, err)
	assert.Equal(t, map[logdetect.Importance]int{logdetect.ImportanceWarning: 2}, got.Surges)
	require.Len(t, *asked, 2)
	w.clock.set(now.Add(recallFresh))
	_, err = w.PreviewRule(t.Context(), watch.ID, p.ID, steps)
	require.NoError(t, err)
	assert.Len(t, *asked, 4)
}

func TestAPreviewOfALogThatWritesMuchSaysHowFarBackItRead(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	p := w.pattern(watch.ID, "ERROR payment lost")
	page := make([]logline.Record, maxPast)
	for i := range page {
		page[i] = lineOf("web-1", t0.Add(-time.Duration(maxPast-i)*time.Second), "ERROR payment lost")
	}
	var asked *[]logs.FetchRequest
	w.tails.fetch, asked = history(t, page, nil)
	got, err := w.PreviewRule(t.Context(), watch.ID, p.ID, steps)
	require.NoError(t, err)
	assert.Equal(t, page[0].Timestamp, got.From)
	assert.Len(t, *asked, 1)
}

func TestAPreviewThatTakesTooLongShowsWhatCame(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	p := w.pattern(watch.ID, "ERROR payment lost")
	w.pace.recall = time.Millisecond
	w.tails.fetch = func(ctx context.Context, q logs.FetchRequest) (logs.FetchResponse, error) {
		if q.Cursor != nil {
			<-ctx.Done()
			return logs.FetchResponse{}, ctx.Err()
		}
		resp := logs.FetchResponse{Records: []logline.Record{lineOf("web-1", t0.Add(-time.Hour), "ERROR payment lost")}}
		resp.Page.Prev = new("more")
		return resp, nil
	}
	got, err := w.PreviewRule(t.Context(), watch.ID, p.ID, steps)
	require.NoError(t, err)
	assert.Equal(t, t0.Add(-time.Hour), got.From)
}

func TestAPreviewSaysWhyItFoundNothing(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "ERROR payment lost")
	tail.taken()
	w.clock.set(t0.Add(settle))
	p := w.pattern(watch.ID, "ERROR payment lost")
	down := errors.New("the cluster does not answer")
	w.tails.fetch = func(context.Context, logs.FetchRequest) (logs.FetchResponse, error) {
		return logs.FetchResponse{}, down
	}

	_, err := w.PreviewRule(t.Context(), watch.ID, p.ID, steps)
	require.ErrorIs(t, err, down)
	_, err = w.PreviewRule(t.Context(), watch.ID, p.ID, logdetect.Rule{Mark: "loud"})
	require.ErrorIs(t, err, ErrInvalid)
	_, err = w.PreviewRule(t.Context(), watch.ID, 99, steps)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = w.PreviewRule(t.Context(), "none", p.ID, steps)
	require.ErrorIs(t, err, ErrNotFound)

	// One that waits for another's read ends with its caller.
	held := <-w.recalls
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = w.PreviewRule(ctx, watch.ID, p.ID, steps)
	require.ErrorIs(t, err, context.Canceled)
	w.recalls <- held
}

func TestAStateHoldsTheOtherEntriesAfterTheErrorsAndWarnings(t *testing.T) {
	w := newWorld(t)
	watch, tail := w.read()
	tail.line(t, "web-1", t0, "WARN card declined")
	tail.line(t, "web-1", t0.Add(time.Second), "INFO order taken")
	tail.taken()
	w.clock.set(t0.Add(time.Second + settle))
	w.pattern(watch.ID, "INFO order taken")
	state := w.State("c1")
	require.Len(t, state.Patterns, 2)
	assert.Equal(t, "WARN card declined", state.Patterns[0].Text)
	assert.Equal(t, 1, state.PatternCount)
	assert.Equal(t, 1, state.OrdinaryCount)
}

func TestTheSharedRulesOfAClusterGoWithIt(t *testing.T) {
	for name, blocked := range map[string]bool{"removed": false, "in the way": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			watch, tail := w.read()
			tail.line(t, "web-1", t0, "ERROR payment lost")
			tail.taken()
			w.clock.set(t0.Add(settle))
			p := w.pattern(watch.ID, "ERROR payment lost")
			require.NoError(t, w.SetRule(watch.ID, p.ID, with(func(r *logdetect.Rule) { r.Shared = true })))
			path := filepath.Join(w.dir, sharedFile)
			require.Len(t, loadShared(w.dir)["c1"], 1)
			if blocked { // a folder in the file's place is no reason to keep the services
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Mkdir(path, 0o700))
			}
			w.clusters.set(func() { delete(w.clusters.held, "c1") })
			w.db.Notify(appdb.KeyClusters)
			w.until("the service is forgotten", func() bool { return len(w.List()) == 0 })
			assert.Empty(t, loadShared(w.dir)["c1"])
		})
	}
}
