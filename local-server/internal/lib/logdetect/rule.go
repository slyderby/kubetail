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

package logdetect

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// Mark is what the user said of one entry of a pattern on its own.
type Mark string

const (
	MarkNone        Mark = ""
	MarkImportant   Mark = "important"   // every entry is a sign of a failure, while learning too
	MarkUnimportant Mark = "unimportant" // no entry is, and none counts towards a burst
)

// Importance is how serious a pattern is for how often it comes.
type Importance string

const (
	ImportanceNone       Importance = ""
	ImportanceSuspicious Importance = "suspicious" // to show, and no sign of a failure
	ImportanceWarning    Importance = "warning"
	ImportanceImportant  Importance = "important"
)

// Importances is every Importance a step can raise a pattern to, in rising order.
var Importances = []Importance{ImportanceSuspicious, ImportanceWarning, ImportanceImportant}

// rank orders importances; -1 for one that is none of Importances.
func (i Importance) rank() int { return slices.Index(Importances, i) }

// Step raises a pattern to Importance once Count of its entries come within Seconds.
type Step struct {
	Importance Importance `json:"importance"`
	Count      int        `json:"count"`
	Seconds    int        `json:"seconds"`
}

func (s Step) within() time.Duration { return time.Duration(s.Seconds) * time.Second }

// The most a step counts, and the longest it counts over.
const (
	MaxStepCount = 10_000
	MaxStepSpan  = 24 * time.Hour
)

// maxFieldName is the longest name of a field, in bytes.
const maxFieldName = 100

// Rule is what the user said of a pattern. It outranks what the detector learnt.
type Rule struct {
	Mark Mark `json:"mark,omitempty"`
	// Steps raise the pattern's importance by how often it comes, in rising order.
	Steps []Step `json:"steps,omitempty"`
	// CountBy is the field of an entry each value of which is counted on its own; ""
	// counts all entries together.
	CountBy string `json:"countBy,omitempty"`
	// Shared is whether the rule holds in every service that writes the pattern. Share
	// keeps it so.
	Shared bool `json:"shared,omitempty"`
}

// Empty is whether r says nothing.
func (r Rule) Empty() bool { return r.Mark == MarkNone && len(r.Steps) == 0 }

func (r Rule) equal(q Rule) bool {
	return r.Mark == q.Mark && slices.Equal(r.Steps, q.Steps) && r.CountBy == q.CountBy && r.Shared == q.Shared
}

// Check says what is wrong with r, nil for nothing.
func (r Rule) Check() error {
	switch {
	case r.Mark != MarkNone && r.Mark != MarkImportant && r.Mark != MarkUnimportant:
		return errors.New("a mark is important, unimportant or none")
	case r.Mark == MarkImportant && len(r.Steps) > 0:
		return errors.New("an important entry has no step left to rise")
	case len(r.CountBy) > maxFieldName:
		return errors.New("no field has so long a name")
	}
	last := -1
	for _, s := range r.Steps {
		rank := s.Importance.rank()
		switch {
		case rank < 0:
			return fmt.Errorf("no step raises to %q", s.Importance)
		case rank <= last:
			return errors.New("each step raises higher than the one before it")
		case s.Count < 1 || s.Count > MaxStepCount:
			return fmt.Errorf("a step counts 1 to %d entries", MaxStepCount)
		case s.Seconds < 1 || s.within() > MaxStepSpan:
			return fmt.Errorf("a step counts over 1 second to %d hours", int(MaxStepSpan/time.Hour))
		}
		last = rank
	}
	return nil
}

// Shape is what two services' patterns share when they are the same one.
type Shape struct {
	Lead     string   `json:"lead"`
	Words    []string `json:"words"`
	Ordinary bool     `json:"ordinary,omitempty"` // no entry of it was a warning or worse
}

// Equal is whether s and t are one shape.
func (s Shape) Equal(t Shape) bool {
	return s.Lead == t.Lead && slices.Equal(s.Words, t.Words) && s.Ordinary == t.Ordinary
}

// SharedRule is a rule that holds for its shape in every service.
type SharedRule struct {
	Shape
	Rule Rule `json:"rule"`
}

// SetRule gives the pattern id names a rule, and answers whether there is one.
func (d *Detector) SetRule(id int64, rule Rule) bool {
	for _, p := range d.Patterns() {
		if p.id == id {
			p.govern(rule)
			return true
		}
	}
	return false
}

// Share has the rules of shared hold, each for its pattern, whether the service wrote it
// yet or not, and takes every other shared rule away. A pattern with a rule of its own
// keeps it. It answers whether that changed anything.
func (d *Detector) Share(shared []SharedRule) bool {
	changed := false
	for _, p := range d.held() {
		holds := func(s SharedRule) bool { return s.Equal(p.shape()) }
		if p.rule.Shared && !slices.ContainsFunc(shared, holds) {
			p.govern(Rule{})
			changed = true
		}
	}
	for _, s := range shared {
		m := &d.miner
		if s.Ordinary {
			m = &d.ordinary
		}
		p := m.seed(s.Shape)
		if p == nil || (!p.rule.Empty() && !p.rule.Shared) || p.rule.equal(s.Rule) {
			continue
		}
		p.govern(s.Rule)
		changed = true
	}
	return changed
}

func (p *Pattern) shape() Shape {
	return Shape{Lead: p.lead, Words: p.words, Ordinary: p.level < LevelWarn}
}

// govern gives p a rule, whose steps count from now on.
func (p *Pattern) govern(rule Rule) {
	p.rule, p.tally = rule, newTally(rule)
}
