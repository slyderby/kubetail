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
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/appdb"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/atomicjson"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/logline"
)

// config is the detector's, for a log read for weeks.
var config = func() logdetect.Config {
	c := logdetect.DefaultConfig
	c.KeepLast, c.Ordinary = true, true
	return c
}()

// fileVersion is the format of a service's file, and rulelessVersion the one before it, whose
// patterns held a mark and no steps: it reads as this one. A file of another is left alone.
const (
	fileVersion     = 2
	rulelessVersion = 1
)

// topPatterns is how many of a burst's patterns are named.
const topPatterns = 3

// file is a watch as it is stored.
type file struct {
	SchemaVersion int       `json:"schemaVersion"`
	Source        Source    `json:"source"`
	AddedAt       time.Time `json:"addedAt"`
	// Begun is whether a line was ever read.
	Begun bool `json:"begun"`
	// ReadTo is when the log was last being read, whatever lines had come by then.
	ReadTo   time.Time `json:"readTo,omitzero"`
	MissedTo time.Time `json:"missedTo,omitzero"`
	// GoneFrom is when the cluster was first found without the service.
	GoneFrom time.Time           `json:"goneFrom,omitzero"`
	Seen     map[string]seenLine `json:"seen,omitempty"`
	Detector logdetect.State     `json:"detector"`
	// Suggestions is each pattern's, by its id.
	Suggestions map[int64]Suggestion `json:"suggestions,omitempty"`
}

// seenLine is the last line read of a container.
type seenLine struct {
	At     time.Time `json:"at"`
	Cursor string    `json:"cursor"`
}

// watched is one watch and what it learnt.
type watched struct {
	id      string
	src     Source
	path    string
	addedAt time.Time

	// stop ends its reader, which closes done; nil while it has none. They are the
	// cluster's loop's alone.
	stop context.CancelFunc
	done chan struct{}

	mu          sync.Mutex
	det         *logdetect.Detector
	suggestions map[int64]Suggestion
	begun       bool      // whether a line was ever read
	upTo        time.Time // when the log was last being read; zero before the first beat
	missedTo    time.Time // how far what was not read is counted as missed
	goneFrom    time.Time // when the cluster was first found without the service; zero while it has it
	seen        map[string]seenLine
	last        map[string]logline.Record // the newest line of each container, until it is in seen
	trouble     string
	uid         string // the service's object in the cluster; "" until it is found and once it is gone
	dirty       bool   // whether the file is behind
	removed     bool   // no file is written again
}

func newWatched(dir, id string, src Source, now time.Time) *watched {
	return &watched{
		id: id, src: src, path: filepath.Join(dir, id+".json"), addedAt: now, trouble: TroubleOpening,
		det: logdetect.New(config, now.Add(-lookBack)), suggestions: map[int64]Suggestion{},
		seen: map[string]seenLine{}, last: map[string]logline.Record{},
	}
}

// load reads every watch of the service's folder.
func (s *Service) load() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || appdb.ValidateUUID(id) != nil {
			continue
		}
		w, err := loadWatched(s.dir, id)
		if err != nil {
			slog.Warn("logwatch: what a service taught could not be read; it is learnt anew", "watch", id, "err", err)
			continue
		}
		// A rule shared, or shared no more, as Kubetail stopped.
		w.share(s.shared[w.src.ClusterID])
		s.watches[id] = w
	}
	return nil
}

func loadWatched(dir, id string) (*watched, error) {
	path := filepath.Join(dir, id+".json")
	f, err := atomicjson.Load[file](path)
	if err != nil {
		return nil, err
	}
	if f.SchemaVersion != fileVersion && f.SchemaVersion != rulelessVersion {
		return nil, fmt.Errorf("version %d of its file", f.SchemaVersion)
	}
	w := newWatched(dir, id, f.Source, f.AddedAt)
	if w.det, err = logdetect.Restore(config, f.Detector); err != nil {
		return nil, err
	}
	w.begun, w.upTo, w.missedTo, w.goneFrom = f.Begun, f.ReadTo, f.MissedTo, f.GoneFrom
	maps.Copy(w.seen, f.Seen)
	maps.Copy(w.suggestions, f.Suggestions)
	return w, nil
}

// save writes the watch's file.
func (w *watched) save() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.save_UNSAFE()
}

func (w *watched) saveIfChanged() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.dirty {
		return nil
	}
	return w.save_UNSAFE()
}

func (w *watched) save_UNSAFE() error {
	if w.removed {
		return nil
	}
	for name, r := range w.last {
		w.seen[name] = seenLine{At: r.Timestamp, Cursor: r.Cursor()}
	}
	clear(w.last)
	// A line older than any tail starts from can be read again by none.
	maps.DeleteFunc(w.seen, func(_ string, l seenLine) bool { return w.upTo.Sub(l.At) > lookBack })
	state := w.det.State()
	// A pattern folded into another took its suggestion's subject with it.
	held := map[int64]bool{}
	for _, p := range state.Patterns {
		held[p.ID] = true
	}
	maps.DeleteFunc(w.suggestions, func(id int64, _ Suggestion) bool { return !held[id] })
	err := atomicjson.Save(w.path, file{
		SchemaVersion: fileVersion, Source: w.src, AddedAt: w.addedAt, Begun: w.begun,
		ReadTo: w.upTo, MissedTo: w.missedTo, GoneFrom: w.goneFrom, Seen: w.seen, Detector: state, Suggestions: w.suggestions,
	})
	w.dirty = err != nil
	return err
}

// stopReader ends the service's reader, if it has one, and waits for it.
func (w *watched) stopReader() {
	if w.stop != nil {
		w.stop()
		<-w.done
		w.stop, w.done = nil, nil
		w.setTrouble(TroubleOpening)
	}
}

// found notes that the cluster has the service, as the object uid names.
func (w *watched) found(uid string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.uid = uid
	if !w.goneFrom.IsZero() {
		w.goneFrom, w.dirty = time.Time{}, true
	}
}

// lost notes that the cluster has the service no more, and answers since when.
func (w *watched) lost(now time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.goneFrom.IsZero() {
		w.uid, w.goneFrom, w.dirty = "", now, true
	}
	return w.goneFrom
}

// remove deletes the watch's file for good.
func (w *watched) remove() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.removed = true
	if err := os.Remove(w.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// change makes a change the user or a model asked for and saves it. ErrNotFound when it
// finds nothing to change.
func (w *watched) change(do func() bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.removed || !do() {
		return ErrNotFound
	}
	w.dirty = true
	return w.save_UNSAFE()
}

// request is the tail that goes on past the last line read of each container, now being
// the time. A container no line of which has come is read from the start, since a tail
// does not say how far it got.
func (w *watched) request(now time.Time) logs.TailRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	since := now.Add(-lookBack)
	if !w.upTo.IsZero() {
		// Ahead of the lines, which are judged by whether the norm is learnt.
		w.missed_UNSAFE(now)
	}
	// The end of the tail before this one saved, so no line of it is in last alone.
	var seen []string
	for _, l := range w.seen {
		seen = append(seen, l.Cursor)
	}
	return logs.TailRequest{Scope: scopeOf(w.src), Since: &since, Seen: seen, MaxMessageBytes: maxMessage, ForModel: true}
}

// missed_UNSAFE tells the detector of a stretch in which nothing was read.
func (w *watched) missed_UNSAFE(now time.Time) {
	from := w.upTo
	if w.missedTo.After(from) {
		from = w.missedTo
	}
	if now.Sub(from) > maxSilence {
		w.det.Missed(from, now)
		w.missedTo, w.dirty = now, true
	}
}

// reading notes that the log is being read at now.
func (w *watched) reading(now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.upTo.IsZero() {
		w.missed_UNSAFE(now)
	}
	w.upTo, w.trouble, w.dirty = now, "", true
}

func (w *watched) setTrouble(trouble string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.trouble = trouble
}

// take adds the next line of the container name names to its entries.
func (w *watched) take(name string, st *stream, r logline.Record) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.begun {
		// The log begins here, so the norm is learnt from here.
		w.begun = true
		w.det.Missed(w.addedAt.Add(-lookBack), r.Timestamp)
	}
	w.last[name] = r
	w.dirty = true
	if e, ok := st.Add(r.Timestamp, r.Message); ok {
		w.det.Observe(e)
	}
}

// finish ends the entry under way of a container.
func (w *watched) finish(st *stream) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if e, ok := st.Flush(); ok {
		w.det.Observe(e)
		w.dirty = true
	}
}

// served is the watch as it is served at now.
func (w *watched) served(now time.Time) Watch {
	w.mu.Lock()
	defer w.mu.Unlock()
	until := w.det.LearnUntil()
	return Watch{ID: w.id, Source: w.src, UID: w.uid, Gone: !w.goneFrom.IsZero(), LearnUntil: until, Learning: now.Before(until), Trouble: w.trouble}
}

func (w *watched) patterns(now time.Time) []Pattern {
	w.mu.Lock()
	defer w.mu.Unlock()
	held := w.det.Patterns()
	out := make([]Pattern, 0, len(held))
	for _, p := range held {
		out = append(out, w.pattern_UNSAFE(p, now))
	}
	return out
}

func (w *watched) pattern_UNSAFE(p *logdetect.Pattern, now time.Time) Pattern {
	out := Pattern{
		WatchID: w.id, ID: p.ID(), Text: p.Text(), Sample: p.Sample(), Level: p.Level(),
		Count: p.Count(), First: p.First(), Last: p.Last(),
		Fields: p.Fields(), Rule: p.Rule(), Now: w.det.Importance(p, now), Reached: p.Reached(),
	}
	if s, ok := w.suggestions[out.ID]; ok {
		out.Suggestion = &s
	}
	return out
}

// signs is what is unusual at now; while the log is not read, what was when it last was.
func (w *watched) signs(now time.Time) []Sign {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.trouble != "" {
		now = w.upTo
	}
	var out []Sign
	for _, s := range w.det.Signs(now) {
		sign := Sign{Kind: s.Kind, Reached: s.Reached, Usual: s.Usual, Limit: s.Limit}
		if s.Pattern != nil {
			sign.Pattern = w.pattern_UNSAFE(s.Pattern, now)
		} else if found := w.det.Findings(); len(found) > 0 {
			seen := found[len(found)-1].Patterns()
			for _, p := range seen[:min(len(seen), topPatterns)] {
				sign.Top = append(sign.Top, w.pattern_UNSAFE(p.Pattern, now))
			}
		}
		out = append(out, sign)
	}
	return out
}
