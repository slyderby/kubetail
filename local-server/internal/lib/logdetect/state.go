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
	"fmt"
	"slices"
	"time"
)

// State is what a detector knows, to go on from after a restart. It holds a sample
// of the service's log, so it is kept as privately as the log.
type State struct {
	Start      time.Time `json:"start"` // the minute Errors begins at
	LearnUntil time.Time `json:"learnUntil"`
	Errors     []int     `json:"errors"`
	// Odd is each run of minutes that is no part of the norm, as its first and the
	// one past its last.
	Odd      [][2]int       `json:"odd,omitempty"`
	LastID   int64          `json:"lastID"`
	Patterns []PatternState `json:"patterns"`
}

// PatternState is a Pattern's part of a State.
type PatternState struct {
	ID     int64     `json:"id"`
	Lead   string    `json:"lead"`
	Words  []string  `json:"words"`
	Level  Level     `json:"level"`
	First  time.Time `json:"first"`
	Last   time.Time `json:"last"`
	Count  int       `json:"count"`
	Sample string    `json:"sample"`
	// Fields is null in a state written before entries were counted by one.
	Fields []string `json:"fields"`
	Rule
	// Times is when the entries of each value came, in milliseconds, as far back as the
	// rule's steps count, and Reached the last reach of each importance.
	Times    map[string][]int64 `json:"times,omitempty"`
	Reached  []Reach            `json:"reached,omitempty"`
	Reported time.Time          `json:"reported,omitzero"`
	Known    bool               `json:"known"`
}

// State is what d knows, to be written before d observes more. A burst under way is not in it: one that still
// lasts after a restart is found again.
func (d *Detector) State() State {
	s := State{
		Start: d.start, LearnUntil: d.learnUntil,
		Errors: slices.Clone(d.errors), LastID: *d.lastID, Patterns: []PatternState{},
	}
	for i, odd := range d.odd {
		switch n := len(s.Odd); {
		case !odd:
		case n > 0 && s.Odd[n-1][1] == i:
			s.Odd[n-1][1]++
		default:
			s.Odd = append(s.Odd, [2]int{i, i + 1})
		}
	}
	for _, p := range d.Patterns() {
		q := PatternState{
			ID: p.id, Lead: p.lead, Words: p.words, Level: p.level, First: p.first, Last: p.last,
			Count: p.count, Sample: p.sample, Fields: p.fields, Rule: p.rule, Reported: p.reported, Known: p.known,
		}
		if p.tally != nil {
			q.Times = p.tally.times
			for _, step := range p.rule.Steps {
				if r, ok := p.tally.reached[step.Importance]; ok {
					q.Reached = append(q.Reached, r)
				}
			}
		}
		s.Patterns = append(s.Patterns, q)
	}
	return s
}

// Restore is a detector that knows s.
func Restore(cfg Config, s State) (*Detector, error) {
	d := New(cfg, s.Start)
	d.learnUntil = s.LearnUntil
	d.errors, d.odd = slices.Clone(s.Errors), make([]bool, len(s.Errors))
	for _, run := range s.Odd {
		if run[0] < 0 || run[1] > len(d.odd) {
			return nil, fmt.Errorf("minutes %d to %d of %d", run[0], run[1], len(d.odd))
		}
		for i := run[0]; i < run[1]; i++ {
			d.odd[i] = true
		}
	}
	*d.lastID = s.LastID
	for _, q := range s.Patterns {
		if len(q.Words) == 0 || len(q.Words) > maxTokens {
			return nil, fmt.Errorf("pattern %d of %d words", q.ID, len(q.Words))
		}
		if err := q.Check(); err != nil {
			return nil, fmt.Errorf("the rule of pattern %d: %w", q.ID, err)
		}
		p := &Pattern{
			id: q.ID, lead: q.Lead, words: q.Words, level: q.Level, first: q.First, last: q.Last,
			count: q.Count, sample: q.Sample, fields: q.Fields, reported: q.Reported, known: q.Known,
		}
		p.govern(q.Rule)
		if p.tally != nil {
			for value, times := range q.Times {
				if len(times) > 0 {
					p.tally.times[value], p.tally.held = times, p.tally.held+len(times)
				}
			}
			for _, r := range q.Reached {
				p.tally.reached[r.Importance] = r
			}
		}
		if q.Level < LevelWarn {
			d.ordinary.put(p)
		} else {
			d.miner.put(p)
		}
	}
	return d, nil
}
