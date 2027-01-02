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
	ID       int64     `json:"id"`
	Lead     string    `json:"lead"`
	Words    []string  `json:"words"`
	Level    Level     `json:"level"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
	Count    int       `json:"count"`
	Sample   string    `json:"sample"`
	Mark     Mark      `json:"mark,omitempty"`
	Reported time.Time `json:"reported,omitzero"`
	Known    bool      `json:"known"`
}

// State is a copy of what d knows. A burst under way is not in it: one that still
// lasts after a restart is found again.
func (d *Detector) State() State {
	from := max(0, len(d.errors)-int(keep/time.Minute))
	s := State{
		Start: d.start.Add(time.Duration(from) * time.Minute), LearnUntil: d.learnUntil,
		Errors: slices.Clone(d.errors[from:]), LastID: d.miner.lastID, Patterns: []PatternState{},
	}
	for i, odd := range d.odd[from:] {
		switch n := len(s.Odd); {
		case !odd:
		case n > 0 && s.Odd[n-1][1] == i:
			s.Odd[n-1][1]++
		default:
			s.Odd = append(s.Odd, [2]int{i, i + 1})
		}
	}
	for _, p := range d.Patterns() {
		s.Patterns = append(s.Patterns, PatternState{
			ID: p.id, Lead: p.lead, Words: p.words, Level: p.level, First: p.first, Last: p.last,
			Count: p.count, Sample: p.sample, Mark: p.mark, Reported: p.reported, Known: p.known,
		})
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
	d.miner.lastID = s.LastID
	for _, q := range s.Patterns {
		if len(q.Words) == 0 || len(q.Words) > maxTokens {
			return nil, fmt.Errorf("pattern %d of %d words", q.ID, len(q.Words))
		}
		key := leaf{n: len(q.Words), first: q.Lead}
		d.miner.leaves[key] = append(d.miner.leaves[key], &Pattern{
			id: q.ID, lead: q.Lead, words: q.Words, level: q.Level, first: q.First, last: q.Last,
			count: q.Count, sample: q.Sample, mark: q.Mark, reported: q.Reported, known: q.Known,
		})
		d.miner.n++
	}
	return d, nil
}
