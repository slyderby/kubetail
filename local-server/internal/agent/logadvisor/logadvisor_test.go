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

package logadvisor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/amorey/gochan/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/appdb"
	"github.com/kubetail-org/kubetail/local-server/internal/appdb/appdbtest"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/testutil"
	"github.com/kubetail-org/kubetail/local-server/internal/llm"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logwatch"
	"github.com/kubetail-org/kubetail/local-server/internal/services/settings"
)

var start = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

// fakeWatches is the services w1 and w2 a test holds the patterns of, which keeps each
// suggestion as the log watch service does.
type fakeWatches struct {
	patterns  []logwatch.Pattern
	gone      bool  // whether its patterns are refused, as of a service forgotten since
	refuse    error // what Suggest answers
	changed   *watch.Hub[struct{}]
	suggested *testutil.Probe[logwatch.Suggestion]
}

func (f *fakeWatches) List() []logwatch.Watch { return []logwatch.Watch{{ID: "w1"}, {ID: "w2"}} }

func (f *fakeWatches) Patterns(id string) ([]logwatch.Pattern, error) {
	if f.gone {
		return nil, logwatch.ErrNotFound
	}
	return slices.DeleteFunc(slices.Clone(f.patterns), func(p logwatch.Pattern) bool { return p.WatchID != id }), nil
}

func (f *fakeWatches) Suggest(_ string, pattern int64, s logwatch.Suggestion) error {
	if f.refuse != nil {
		return f.refuse
	}
	for i := range f.patterns {
		if f.patterns[i].ID == pattern {
			f.patterns[i].Suggestion = &s
		}
	}
	f.suggested.Fire(s)
	return nil
}

func (f *fakeWatches) Changes() (<-chan struct{}, func()) {
	rx := f.changed.Receiver()
	return rx.Chan(), rx.Close
}

type rig struct {
	*Advisor
	watches *fakeWatches
	model   *llm.Fake
	db      *appdb.DB
	store   *settings.Store
	now     time.Time
}

// open is an advisor over one service with the patterns, on the fake model.
func open(t *testing.T, patterns ...logwatch.Pattern) *rig {
	t.Helper()
	db := appdbtest.Open(t)
	store, err := settings.Open(db)
	require.NoError(t, err)
	r := &rig{
		watches: &fakeWatches{patterns: patterns, changed: watch.New(struct{}{}), suggested: testutil.NewProbe[logwatch.Suggestion](8)},
		model:   llm.NewFake(0), db: db, store: store, now: start.Add(time.Hour),
	}
	r.Advisor = newAdvisor(r.watches, llm.New(llm.FakeProvider(r.model)), store, pace{now: func() time.Time { return r.now }, retry: time.Minute})
	t.Cleanup(func() {
		require.NoError(t, r.Close())
		require.NoError(t, store.Close())
	})
	return r
}

// pick picks the fake model and has the advisor read it.
func (r *rig) pick(t *testing.T) *rig {
	t.Helper()
	require.NoError(t, r.store.SetLogSuggestionModel(t.Context(), &settings.LogSuggestionModel{ProviderID: "fake", ModelID: "fake", Effort: "low"}))
	r.load(t.Context())
	return r
}

func (r *rig) reply(text string) { r.model.SetReply(llm.Chunk{Kind: llm.ChunkText, Text: text}) }

func pattern(id int64, text string) logwatch.Pattern {
	return logwatch.Pattern{WatchID: "w1", ID: id, Level: logdetect.LevelError, Text: text, Sample: text, Count: 3, First: start, Last: start.Add(time.Minute)}
}

const important = `{"mark":"important","reason":"The disk is full."}`

func TestNoModelIsAskedUntilOneIsPicked(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full"))
	r.load(t.Context())
	r.round()
	assert.Zero(t, r.model.Asked())
	assert.Nil(t, r.watches.patterns[0].Suggestion)
}

func TestEachNewPatternGetsOneSuggestion(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full")).pick(t)
	r.reply("Here it is:\n" + important)
	r.round()
	r.round()
	assert.Equal(t, &logwatch.Suggestion{Mark: logdetect.MarkImportant, Reason: "The disk is full."}, r.watches.patterns[0].Suggestion)
	assert.Equal(t, 1, r.model.Asked())
	assert.Equal(t, logdetect.MarkNone, r.watches.patterns[0].Rule.Mark, "only the user marks")
}

func TestAMarkedOrYoungPatternIsNotAskedOf(t *testing.T) {
	t.Parallel()
	marked, young := pattern(1, "disk full"), pattern(2, "no route")
	marked.Rule.Mark = logdetect.MarkUnimportant
	r := open(t, marked, young).pick(t)
	r.now = young.First.Add(ripe - time.Second)
	r.round()
	assert.Zero(t, r.model.Asked())

	r.now = young.First.Add(ripe)
	r.reply(important)
	r.round()
	assert.Equal(t, 1, r.model.Asked())
	assert.NotNil(t, r.watches.patterns[1].Suggestion)
}

func TestErrorsAreAskedOfFirstThenWhatIsWrittenMost(t *testing.T) {
	t.Parallel()
	warning, rare, often := pattern(1, "slow query"), pattern(2, "no route"), pattern(3, "disk full")
	warning.Level, warning.Count = logdetect.LevelWarn, 100
	often.WatchID, often.Count = "w2", 9
	r := open(t, warning, rare, often).pick(t)
	var asked []string
	for range 3 {
		next, q, ok := r.next()
		require.True(t, ok)
		asked = append(asked, q.Text)
		require.NoError(t, r.watches.Suggest(next.watch, next.pattern, logwatch.Suggestion{Mark: logdetect.MarkImportant}))
	}
	assert.Equal(t, []string{"disk full", "no route", "slow query"}, asked)
}

// What an application writes by the million is asked of last, and only once it came often.
func TestAnEntryBelowAWarningIsAskedOfOnceItComesOften(t *testing.T) {
	t.Parallel()
	rare, often, unleveled := pattern(1, "order taken"), pattern(2, "code is invalid"), pattern(3, "cache hit")
	rare.Level, rare.Count = logdetect.LevelInfo, minOrdinary-1
	often.Level, often.Count = logdetect.LevelInfo, minOrdinary
	unleveled.Level, unleveled.Count = 0, minOrdinary+1
	warning := pattern(4, "slow query")
	warning.Level = logdetect.LevelWarn
	r := open(t, rare, often, unleveled, warning).pick(t)
	r.reply(`{"mark":"repeats","count_by":"user","reason":"Many look like guessing."}`)
	var asked, levels []string
	for {
		next, q, ok := r.next()
		if !ok {
			break
		}
		asked, levels = append(asked, q.Text), append(levels, q.Level)
		require.NoError(t, r.watches.Suggest(next.watch, next.pattern, logwatch.Suggestion{Mark: logdetect.MarkImportant}))
	}
	assert.Equal(t, []string{"slow query", "cache hit", "code is invalid"}, asked)
	assert.Equal(t, []string{"warning", "info", "info"}, levels)
}

// The model reads the entry, its fields' names and the user's marks, and not which service
// wrote it.
func TestAQuestionHoldsTheEntryAndTheUsersMarks(t *testing.T) {
	t.Parallel()
	asked := pattern(1, "disk <*> full")
	asked.Level, asked.Fields = logdetect.LevelWarn, []string{"user", "ip"}
	stepped := pattern(9, "code is invalid")
	stepped.Rule = logdetect.Rule{Mark: logdetect.MarkUnimportant, Steps: []logdetect.Step{{Importance: logdetect.ImportanceWarning, Count: 20, Seconds: 300}}}
	patterns := []logwatch.Pattern{asked, stepped}
	for i := range int64(maxExamples + 1) {
		m := pattern(10+i, fmt.Sprintf("marked %d", i))
		m.Rule.Mark = logdetect.MarkUnimportant
		patterns = append(patterns, m)
	}
	r := open(t, patterns...).pick(t)
	r.reply(important)
	r.round()

	req := r.model.LastRequest()
	assert.Equal(t, systemPrompt, req.SystemPrompt)
	require.Len(t, req.Messages, 1)
	body := llm.Text(req.Messages[0].Blocks)
	assert.Contains(t, body, `"level":"warning"`)
	assert.Contains(t, body, `"entries":3`)
	assert.Contains(t, body, `"first_seen":"2030-01-01T00:00:00Z"`)
	assert.Contains(t, body, `"fields":["user","ip"]`)
	assert.Contains(t, body, `{"text":"code is invalid","mark":"repeats"}`)
	assert.Contains(t, body, `{"text":"marked 18","mark":"unimportant"}`)
	assert.NotContains(t, body, "marked 19", "past the most examples")
	assert.NotContains(t, body, "w1")
}

func TestAReplyThatNamesNoMarkIsNotAskedForAgain(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full")).pick(t)
	r.reply("I cannot tell.")
	r.round()
	r.round()
	assert.Equal(t, 1, r.model.Asked())
	assert.Equal(t, State{Model: r.served.Model}, r.served, "the model works")

	// Another choice of model asks anew.
	r.pick(t)
	r.reply(important)
	r.round()
	assert.Equal(t, 2, r.model.Asked())
}

func TestASuggestionNobodyKeepsIsNotAskedForAgain(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full")).pick(t)
	r.watches.refuse = logwatch.ErrNotFound
	r.reply(important)
	r.round()
	r.round()
	assert.Equal(t, 1, r.model.Asked())
}

func TestAServiceWatchedNoMoreIsPassedOver(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full")).pick(t)
	r.watches.gone = true
	r.round()
	assert.Zero(t, r.model.Asked())
}

func TestAFailedQuestionWaitsLongerEachTimeAndSaysSo(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full")).pick(t)
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute} {
		r.model.FailAfter(0, errors.New("connection refused"))
		r.round()
		assert.Equal(t, i+1, r.model.Asked())
		assert.Equal(t, "The model did not answer. Kubetail will ask it again.", r.served.Trouble)
		r.now = r.now.Add(wait - time.Second)
		r.round()
		assert.Equal(t, i+1, r.model.Asked(), "it waits")
		r.now = r.now.Add(time.Second)
	}
	r.reply(important)
	r.round()
	assert.Equal(t, 3, r.model.Asked())
	assert.Empty(t, r.served.Trouble)
}

func TestAModelThatIsGoneIsNamedAsUnavailable(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full"))
	require.NoError(t, r.store.SetLogSuggestionModel(t.Context(), &settings.LogSuggestionModel{ProviderID: "fake", ModelID: "removed", Effort: "low"}))
	r.load(t.Context())
	r.round()
	assert.Equal(t, "The model is not available now.", r.served.Trouble)
	assert.Zero(t, r.model.Asked())
}

func TestAnHourHoldsSoManyQuestions(t *testing.T) {
	t.Parallel()
	var patterns []logwatch.Pattern
	for i := range int64(maxAsksPerHour + 1) {
		patterns = append(patterns, pattern(i, "no mark for it"))
	}
	r := open(t, patterns...).pick(t)
	r.round() // the fake's own replies name no mark, so each pattern is asked of once
	assert.Equal(t, maxAsksPerHour, r.model.Asked())
	r.now = r.now.Add(time.Hour)
	r.round()
	assert.Equal(t, maxAsksPerHour+1, r.model.Asked())
}

func TestASettingThatCannotBeReadChangesNothing(t *testing.T) { // serial: captures the logs
	r := open(t, pattern(1, "disk full")).pick(t)
	logs := testutil.CaptureLogs(t)
	held := r.served
	require.NoError(t, r.db.Close())
	r.load(t.Context())
	assert.Equal(t, held, r.served)
	assert.Contains(t, logs.String(), "the suggestion model could not be read")
}

func TestTheReplyIsReadWhateverIsAroundIt(t *testing.T) {
	t.Parallel()
	unimportant := logwatch.Suggestion{Mark: logdetect.MarkUnimportant, Reason: "It retried."}
	repeated := logwatch.Suggestion{Mark: logdetect.MarkUnimportant, Repeats: true, CountBy: "user", Reason: "It retried."}
	for name, tc := range map[string]struct {
		reply string
		want  logwatch.Suggestion
		err   error
	}{
		"alone":                {reply: `{"mark":"unimportant","reason":"It retried."}`, want: unimportant},
		"fenced":               {reply: "```json\n{\"mark\":\"unimportant\",\"reason\":\"It\\n retried.\"}\n```", want: unimportant},
		"after an example":     {reply: `{"mark":"important"} or rather {"mark":"unimportant","reason":"It retried."} {`, want: unimportant},
		"a mark of its own":    {reply: `{"mark":"urgent"}`, err: errNoAnswer},
		"cut short":            {reply: `{"mark":"unimpor`, err: errNoAnswer},
		"nothing":              {err: errNoAnswer},
		"once it repeats":      {reply: `{"mark":"repeats","count_by":"user","reason":"It retried."}`, want: repeated},
		"by no field it has":   {reply: `{"mark":"repeats","count_by":"cart","reason":"It retried."}`, want: logwatch.Suggestion{Mark: logdetect.MarkUnimportant, Repeats: true, Reason: "It retried."}},
		"a long reason is cut": {reply: `{"mark":"important","reason":"` + strings.Repeat("a", 396) + `"}`, want: logwatch.Suggestion{Mark: logdetect.MarkImportant, Reason: strings.Repeat("a", 297)}},
	} {
		got, err := read(tc.reply, []string{"user"})
		require.ErrorIs(t, err, tc.err, name)
		assert.Equal(t, tc.want, got, name)
	}
}

func TestAStartedAdvisorFollowsTheModelAndTheLogs(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full"))
	r.reply(important)
	states, done := r.WatchState()
	defer done()
	assert.Equal(t, State{}, testutil.Recv(t, states, "the state at once"))
	stop, err := r.Start(t.Context())
	require.NoError(t, err)

	m := &settings.LogSuggestionModel{ProviderID: "fake", ModelID: "fake", Effort: "low"}
	require.NoError(t, r.store.SetLogSuggestionModel(t.Context(), m))
	assert.Equal(t, State{Model: m}, testutil.Recv(t, states, "the picked model"))
	assert.Equal(t, logdetect.MarkImportant, r.watches.suggested.Await(t, "the suggestion").Mark)

	require.NoError(t, stop(t.Context()))
}

// A stop ends the question on its way.
func TestAStopEndsAQuestion(t *testing.T) {
	t.Parallel()
	r := open(t, pattern(1, "disk full")).pick(t)
	r.model.SetGate(make(chan struct{}))
	stop, err := r.Start(t.Context())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return r.model.Asked() == 1 }, 5*time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, stop(ctx))
	assert.Empty(t, r.served.Trouble)
}
