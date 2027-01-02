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
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/atomicjson"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
)

// SetRule gives a pattern of a service a rule, or takes it away with the empty one, and is
// saved when it returns. A shared rule holds in every service of the cluster that has none of
// its own for the pattern, those to come included.
func (s *Service) SetRule(id string, pattern int64, rule logdetect.Rule) error {
	if err := rule.Check(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if rule.Empty() {
		rule = logdetect.Rule{}
	}
	w, err := s.watched(id)
	if err != nil {
		return err
	}
	s.sharing.Lock()
	defer s.sharing.Unlock()
	shape, had, ok := w.look(pattern)
	if !ok {
		return ErrNotFound
	}
	shared := rule.Shared || had.Shared
	if shared {
		if err := s.keepShared(w.src.ClusterID, shape, rule); err != nil {
			return err
		}
	}
	defer s.notify()
	err = w.change(func() bool { return w.det.SetRule(pattern, rule) })
	if shared {
		for _, other := range s.watchesOf(w.src.ClusterID) {
			other.share(s.sharedOf(w.src.ClusterID))
		}
	}
	return err
}

// look is the shape and the rule of a pattern, false when there is none.
func (w *watched) look(pattern int64) (logdetect.Shape, logdetect.Rule, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.det.Patterns() {
		if p.ID() == pattern {
			return p.Shape(), p.Rule(), true
		}
	}
	return logdetect.Shape{}, logdetect.Rule{}, false
}

// keepShared saves rule as the shared one of shape in a cluster, or that it has none when rule
// is not shared.
func (s *Service) keepShared(id cluster.ClusterID, shape logdetect.Shape, rule logdetect.Rule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := maps.Clone(s.shared)
	all[id] = slices.DeleteFunc(slices.Clone(all[id]), func(r logdetect.SharedRule) bool { return r.Equal(shape) })
	if rule.Shared {
		all[id] = append(all[id], logdetect.SharedRule{Shape: shape, Rule: rule})
	}
	if err := saveShared(s.dir, all); err != nil {
		return err
	}
	s.shared = all
	return nil
}

func (s *Service) sharedOf(id cluster.ClusterID) []logdetect.SharedRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shared[id]
}

// share has the shared rules of its cluster hold for the service.
func (w *watched) share(rules []logdetect.SharedRule) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dirty = w.det.Share(rules) || w.dirty
}

// sharedFile holds the shared rules, in the format sharedVersion. Its name is no service's,
// whose is a UUID.
const (
	sharedFile    = "rules.json"
	sharedVersion = 1
)

// sharedRules is the shared rules as they are stored.
type sharedRules struct {
	SchemaVersion int                                          `json:"schemaVersion"`
	Clusters      map[cluster.ClusterID][]logdetect.SharedRule `json:"clusters"`
}

// loadShared is the shared rules. Those that cannot be read hold no more.
func loadShared(dir string) map[cluster.ClusterID][]logdetect.SharedRule {
	f, err := atomicjson.Load[sharedRules](filepath.Join(dir, sharedFile))
	if err == nil && f.Clusters != nil && f.SchemaVersion != sharedVersion {
		err = fmt.Errorf("version %d of its file", f.SchemaVersion)
	}
	for _, rules := range f.Clusters {
		for _, r := range rules {
			if err == nil {
				err = r.Rule.Check()
			}
		}
	}
	if err != nil {
		slog.Warn("logwatch: the rules for every service could not be read; none holds", "err", err)
	}
	if err != nil || f.Clusters == nil {
		return map[cluster.ClusterID][]logdetect.SharedRule{}
	}
	return f.Clusters
}

func saveShared(dir string, rules map[cluster.ClusterID][]logdetect.SharedRule) error {
	return atomicjson.Save(filepath.Join(dir, sharedFile), sharedRules{SchemaVersion: sharedVersion, Clusters: rules})
}

const (
	// previewSpan is how far back a preview looks, in previewBars stretches.
	previewSpan = 24 * time.Hour
	previewBars = 96
	// maxPast is the most entries a preview reads back.
	maxPast = 10_000
	// recallFresh is how long what was read back answers the previews that follow.
	recallFresh = 2 * time.Minute
)

// Preview is what a rule would have found in the last day of a pattern's log.
type Preview struct {
	// From is how far back the log was read, and To when it was.
	From, To time.Time
	Bars     []logdetect.Bar // equal stretches of the day before To
	Surges   map[logdetect.Importance]int
	Last     *logdetect.Reach // nil for none
	// Usual is the most entries a minute usually holds, and Steps those the rule could
	// start from, both as the rule counts.
	Usual int
	Steps []logdetect.Step
}

// PreviewRule is what rule would have found for a pattern of a service.
func (s *Service) PreviewRule(ctx context.Context, id string, pattern int64, rule logdetect.Rule) (Preview, error) {
	if err := rule.Check(); err != nil {
		return Preview{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	w, err := s.watched(id)
	if err != nil {
		return Preview{}, err
	}
	shape, _, ok := w.look(pattern)
	if !ok {
		return Preview{}, ErrNotFound
	}
	r, err := s.recall(ctx, w, shape)
	if err != nil {
		return Preview{}, err
	}
	start := r.to.Add(-previewSpan)
	found := rule.Replay(r.past, start, r.to, previewBars)
	out := Preview{From: r.from, To: r.to, Bars: found.Bars, Surges: found.Surges, Last: found.Last}
	out.Steps, out.Usual = logdetect.UsualSteps(r.past, rule.CountBy)
	return out, nil
}

// recalled is the past of one pattern, as its service's log held it at to.
type recalled struct {
	watch    string
	shape    logdetect.Shape
	from, to time.Time
	past     []logdetect.Past
}

// recall reads a pattern's last day back from its service's log, or answers what it read
// lately, one pattern at a time: a user tries one rule after another.
func (s *Service) recall(ctx context.Context, w *watched, shape logdetect.Shape) (recalled, error) {
	var held recalled
	select {
	case <-ctx.Done():
		return recalled{}, ctx.Err()
	case held = <-s.recalls:
	}
	defer func() { s.recalls <- held }()
	now := s.pace.now()
	if held.watch == w.id && held.shape.Equal(shape) && now.Sub(held.to) < recallFresh {
		return held, nil
	}
	past, from, err := s.readBack(ctx, w, shape, now)
	if err != nil {
		return recalled{}, err
	}
	held = recalled{watch: w.id, shape: shape, from: from, to: now, past: past}
	return held, nil
}

// readBack is the entries of shape in the day before now, oldest first, and how far back they
// were read: less than the day when they are more than maxPast or take too long.
func (s *Service) readBack(ctx context.Context, w *watched, shape logdetect.Shape, now time.Time) ([]logdetect.Past, time.Time, error) {
	bounded, cancel := context.WithTimeout(ctx, s.pace.recall)
	defer cancel()
	from := now.Add(-previewSpan)
	scope := scopeOf(w.src)
	scope.Grep = shape.Grep()
	q := logs.FetchRequest{
		Scope: scope, Since: &from, Until: &now, PageFrom: logs.PageFromLast,
		PageSize: logs.MaxPageSize, MaxMessageBytes: maxMessage, ForModel: true,
	}
	var past []logdetect.Past
	oldest := now
	for {
		resp, err := s.logs.Fetch(bounded, w.src.ClusterID, q)
		if err != nil {
			if ctx.Err() == nil && bounded.Err() != nil && oldest.Before(now) {
				break // what came in time is worth showing
			}
			return nil, time.Time{}, err
		}
		for _, r := range resp.Records {
			if p, ok := shape.Read(r.Timestamp, r.Message); ok {
				past = append(past, p)
			}
			if r.Timestamp.Before(oldest) {
				oldest = r.Timestamp
			}
		}
		if resp.Page.Prev == nil {
			oldest = from
			break
		}
		if len(past) >= maxPast {
			break
		}
		q = logs.FetchRequest{Cursor: resp.Page.Prev, PageSize: q.PageSize, MaxMessageBytes: q.MaxMessageBytes, ForModel: true}
	}
	slices.SortFunc(past, func(a, b logdetect.Past) int { return a.At.Compare(b.At) })
	return past, oldest, nil
}
