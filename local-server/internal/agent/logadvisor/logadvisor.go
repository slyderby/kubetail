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

// Package logadvisor asks the model the user picked what rule each new pattern of a
// service's log deserves: a mark, or steps for how often it comes. It suggests and never
// decides, and asks nothing while no model is picked.
package logadvisor

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/amorey/gochan/watch"

	"github.com/kubetail-org/kubetail/local-server/internal/agent/monitor"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/drain"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/fencejson"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/llm"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logwatch"
	"github.com/kubetail-org/kubetail/local-server/internal/services/settings"
)

//go:embed prompts/suggest.md
var systemPrompt string

const (
	// maxAsksPerHour caps the model calls, which nobody watches. Settings' Logs tab
	// states it (MAX_SUGGESTIONS_PER_HOUR in src/lib/log-watch.tsx).
	maxAsksPerHour = 120
	// minOrdinary is how many entries of a pattern below a warning make it worth a question.
	minOrdinary = 10
	// maxExamples is the most of the user's rules a question carries.
	maxExamples = 20
	// maxExampleJSON and maxSampleJSON are what a question keeps of a text, in bytes.
	maxExampleJSON = 300
	maxSampleJSON  = 4 << 10
	// maxReasonJSON is what is kept of the model's reason.
	maxReasonJSON = 300
	// askTimeout bounds one question; a local model may have to load first.
	askTimeout = 3 * time.Minute
	// ripe is how old a pattern is before it is asked of: a young one may still fold into
	// another.
	ripe = time.Minute
)

// Watches is the services whose logs are read as the advisor sees them: the logwatch
// service.
type Watches interface {
	List() []logwatch.Watch
	Patterns(id string) ([]logwatch.Pattern, error)
	Suggest(id string, pattern int64, s logwatch.Suggestion) error
	Changes() (<-chan struct{}, func())
}

// Models resolves the model the user picked, as the catalog offers it now.
type Models interface {
	Resolve(providerID, modelID, effort string) (llm.Target, error)
}

// Settings is where the model is kept: the settings store.
type Settings interface {
	GetLogSuggestionModel(ctx context.Context) (*settings.LogSuggestionModel, error)
	ListenForLogSuggestionModelChanges() settings.ChangeNotifications
}

// State is the advisor as it is served.
type State struct {
	// Model is the model that suggests, nil for none.
	Model *settings.LogSuggestionModel
	// Trouble is why it suggests nothing now, for people; "" while it does.
	Trouble string
}

// pace is how the advisor measures time, which a test shortens.
type pace struct {
	now   func() time.Time
	retry time.Duration // the first wait after a failed question, doubled up to retryCap
}

const retryCap = 30 * time.Minute

// Advisor asks one question at a time.
type Advisor struct {
	watches  Watches
	models   Models
	settings Settings
	pace     pace

	state *watch.Hub[State]

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// The rest is the loop's alone.
	served   State            // what state holds
	asked    []time.Time      // the questions of the last hour
	skipped  map[subject]bool // what the model gave no usable answer on
	failures int              // the questions that failed in a row
	notUntil time.Time        // when the next may be asked after one failed
}

// subject is one pattern of one service.
type subject struct {
	watch   string
	pattern int64
}

// New is the advisor over the services, the models and the settings.
func New(watches Watches, models Models, store Settings) *Advisor {
	return newAdvisor(watches, models, store, pace{now: time.Now, retry: time.Minute})
}

func newAdvisor(watches Watches, models Models, store Settings, p pace) *Advisor {
	a := &Advisor{watches: watches, models: models, settings: store, pace: p, state: watch.New(State{}), skipped: map[subject]bool{}}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	return a
}

// Start asks until the stop func it returns.
func (a *Advisor) Start(ctx context.Context) (func(context.Context) error, error) {
	// Listen before the first read, so a write between the two is not missed.
	picked := a.settings.ListenForLogSuggestionModelChanges()
	a.load(ctx)
	a.wg.Go(func() {
		defer picked.Close()
		changes, done := a.watches.Changes()
		defer done()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-picked.Chan():
				a.load(a.ctx)
			case <-changes:
			}
			a.round()
		}
	})
	return func(ctx context.Context) error {
		a.cancel()
		return drain.WithContext(ctx, a.wg.Wait)
	}, nil
}

// Close ends what an advisor that never started holds.
func (a *Advisor) Close() error {
	a.cancel()
	return nil
}

// WatchState is a state watch of the advisor.
func (a *Advisor) WatchState() (<-chan State, func()) {
	rx := a.state.Receiver()
	return rx.Chan(), rx.Close
}

// load reads the model the user picked, with which everything is asked anew.
func (a *Advisor) load(ctx context.Context) {
	m, err := a.settings.GetLogSuggestionModel(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("logadvisor: the suggestion model could not be read", "err", err)
		}
		return
	}
	a.skipped, a.failures, a.notUntil = map[subject]bool{}, 0, time.Time{}
	a.serve(State{Model: m})
}

func (a *Advisor) serve(s State) {
	if a.served == s {
		return
	}
	a.served = s
	a.state.Sender().Send(s) //nolint:errcheck // Send never blocks, and the hub is never closed
}

// round asks of each pattern that wants a suggestion, until none does, a question fails
// or the hour's are spent. The logs change all the time, and so bring the next.
func (a *Advisor) round() {
	model := a.served.Model
	if model == nil {
		return
	}
	for a.ctx.Err() == nil && a.mayAsk() {
		next, question, ok := a.next()
		if !ok {
			return
		}
		a.asked = append(a.asked, a.pace.now())
		suggestion, err := a.ask(*model, question)
		switch {
		case a.ctx.Err() != nil:
			return
		case errors.Is(err, errNoAnswer):
			a.skipped[next] = true
			continue
		case err != nil:
			a.fail(model, err)
			return
		}
		a.failures = 0
		a.serve(State{Model: model})
		if err := a.watches.Suggest(next.watch, next.pattern, suggestion); err != nil {
			// Folded into another or forgotten since; if neither, asked no more.
			a.skipped[next] = true
		}
	}
}

// mayAsk is whether a question may be asked now.
func (a *Advisor) mayAsk() bool {
	now := a.pace.now()
	for len(a.asked) > 0 && now.Sub(a.asked[0]) >= time.Hour {
		a.asked = a.asked[1:]
	}
	return len(a.asked) < maxAsksPerHour && !now.Before(a.notUntil)
}

// fail waits longer after each question that failed in a row.
func (a *Advisor) fail(model *settings.LogSuggestionModel, err error) {
	slog.Warn("logadvisor: the model answered nothing", "provider", model.ProviderID, "model", model.ModelID, "err", err)
	wait := min(a.pace.retry<<min(a.failures, 10), retryCap)
	a.failures++
	a.notUntil = a.pace.now().Add(wait)
	trouble := "The model did not answer. Kubetail will ask it again."
	if errors.Is(err, llm.ErrUnknownModel) || errors.Is(err, llm.ErrProviderHasNoModels) || errors.Is(err, llm.ErrBadEffort) {
		trouble = "The model is not available now."
	}
	a.serve(State{Model: model, Trouble: trouble})
}

// question is what the model is asked of one pattern.
type question struct {
	Text      string    `json:"text"`
	Sample    string    `json:"sample"`
	Level     string    `json:"level"`
	Entries   int       `json:"entries"`
	FirstSeen string    `json:"first_seen"`
	LastSeen  string    `json:"last_seen"`
	Fields    []string  `json:"fields"`
	Marked    []example `json:"marked"`
}

// example is a pattern the user gave a rule.
type example struct {
	Text string         `json:"text"`
	Mark logdetect.Mark `json:"mark"`
}

// repeats is the mark of a pattern that matters once it comes often: the model's word for a
// rule with steps.
const repeats logdetect.Mark = "repeats"

// next is the pattern to ask of: an error before a warning and that before the rest, then the
// one written most.
func (a *Advisor) next() (subject, question, bool) {
	now := a.pace.now()
	var best logwatch.Pattern
	var among []logwatch.Pattern // the patterns of its service; nil while there is none
	for _, w := range a.watches.List() {
		patterns, err := a.watches.Patterns(w.ID)
		if err != nil {
			continue // forgotten since
		}
		for _, p := range patterns {
			wants := p.Rule.Empty() && p.Suggestion == nil && !a.skipped[subject{w.ID, p.ID}] && now.Sub(p.First) >= ripe &&
				(p.Level >= logdetect.LevelWarn || p.Count >= minOrdinary)
			if wants && (among == nil || sooner(p, best)) {
				best, among = p, patterns
			}
		}
	}
	if among == nil {
		return subject{}, question{}, false
	}
	return subject{best.WatchID, best.ID}, questionOf(best, among), true
}

// sooner is whether p is asked of before q.
func sooner(p, q logwatch.Pattern) bool {
	if a, b := levelOf(p), levelOf(q); a != b {
		return a > b
	}
	return p.Count > q.Count
}

// levelOf is p's level, one for all below a warning.
func levelOf(p logwatch.Pattern) logdetect.Level { return max(p.Level, logdetect.LevelInfo) }

var levelNames = map[logdetect.Level]string{logdetect.LevelError: "error", logdetect.LevelWarn: "warning", logdetect.LevelInfo: "info"}

func questionOf(p logwatch.Pattern, patterns []logwatch.Pattern) question {
	q := question{
		Text: monitor.CutJSON(p.Text, maxSampleJSON), Sample: monitor.CutJSON(p.Sample, maxSampleJSON), Level: levelNames[levelOf(p)], Entries: p.Count,
		FirstSeen: p.First.UTC().Format(time.RFC3339), LastSeen: p.Last.UTC().Format(time.RFC3339), Fields: slices.Concat([]string{}, p.Fields), Marked: []example{},
	}
	for _, m := range patterns {
		if m.Rule.Empty() || len(q.Marked) == maxExamples {
			continue
		}
		mark := m.Rule.Mark
		if len(m.Rule.Steps) > 0 {
			mark = repeats
		}
		q.Marked = append(q.Marked, example{Text: monitor.CutJSON(m.Text, maxExampleJSON), Mark: mark})
	}
	return q
}

// errNoAnswer is a reply that names no mark.
var errNoAnswer = errors.New("logadvisor: the reply names no mark")

func (a *Advisor) ask(model settings.LogSuggestionModel, q question) (logwatch.Suggestion, error) {
	target, err := a.models.Resolve(model.ProviderID, model.ModelID, model.Effort)
	if err != nil {
		return logwatch.Suggestion{}, err
	}
	ctx, cancel := context.WithTimeout(a.ctx, askTimeout)
	defer cancel()
	body, _ := fencejson.Marshal(q) // strings and ints always marshal
	message := llm.Message{Role: "user", Blocks: []llm.Block{llm.TextBlock(string(body))}}
	resp, err := target.Stream(ctx, systemPrompt, []llm.Message{message}, "log-suggestions", nil, nil, func(llm.Chunk) {})
	if err != nil {
		return logwatch.Suggestion{}, err
	}
	return read(llm.Text(resp.Blocks), q.Fields)
}

// answer is the model's reply.
type answer struct {
	Mark    logdetect.Mark `json:"mark"`
	CountBy string         `json:"count_by"`
	Reason  string         `json:"reason"`
}

// read is the suggestion in a model's reply: its last JSON object that names a mark,
// since a small model writes around it. A field to count by is one of fields.
func read(reply string, fields []string) (logwatch.Suggestion, error) {
	for at := strings.LastIndex(reply, "{"); at >= 0; at = strings.LastIndex(reply[:at], "{") {
		var got answer
		if json.NewDecoder(strings.NewReader(reply[at:])).Decode(&got) != nil {
			continue
		}
		s := logwatch.Suggestion{Mark: got.Mark, Reason: monitor.CutJSON(strings.Join(strings.Fields(got.Reason), " "), maxReasonJSON)}
		switch got.Mark {
		case logdetect.MarkImportant, logdetect.MarkUnimportant:
			return s, nil
		case repeats:
			s.Mark, s.Repeats = logdetect.MarkUnimportant, true
			if slices.Contains(fields, got.CountBy) {
				s.CountBy = got.CountBy
			}
			return s, nil
		}
	}
	return logwatch.Suggestion{}, errNoAnswer
}
