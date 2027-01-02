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
	"slices"
	"time"
)

// Mark is what the user said of a pattern. It outranks what the detector learnt.
type Mark string

const (
	MarkNone        Mark = ""
	MarkImportant   Mark = "important"   // every entry is a sign of a failure, while learning too
	MarkUnimportant Mark = "unimportant" // no entry is, and none counts towards a burst
)

// maxSample is the most of a pattern's first entry kept with it, in bytes.
const maxSample = 2 << 10

// SignKind is why the detector thinks the service is failing.
type SignKind int

const (
	SignNew       SignKind = iota // a pattern the norm lacks
	SignImportant                 // a pattern marked important
	SignBurst                     // more errors than usual
)

// Sign is one thing wrong with the service now.
type Sign struct {
	Kind    SignKind
	Pattern *Pattern // nil for a burst
	Usual   int      // for a burst, the most errors a window held before it
	Limit   int      // for a burst, the errors a window holds at least
}

// Signs is what is wrong at now: what was written within a window of it. A new
// pattern nobody marked is the norm once it is as old a report as the norm took to
// learn.
func (d *Detector) Signs(now time.Time) []Sign {
	var out []Sign
	for _, p := range d.Patterns() {
		switch {
		case p.mark == MarkUnimportant || now.Sub(p.last) >= d.cfg.Window:
		case p.mark == MarkImportant:
			out = append(out, Sign{Kind: SignImportant, Pattern: p})
		case !p.reported.IsZero() && now.Sub(p.reported) < d.cfg.Learn:
			out = append(out, Sign{Kind: SignNew, Pattern: p})
		}
	}
	if !d.spikeFrom.IsZero() && now.Sub(d.spikeLast) < d.cfg.Window {
		out = append(out, Sign{Kind: SignBurst, Usual: d.usualMost, Limit: int(d.limit)})
	}
	return out
}

// Patterns is every pattern seen, most entries first.
func (d *Detector) Patterns() []*Pattern {
	var out []*Pattern
	for _, group := range d.miner.leaves {
		out = append(out, group...)
	}
	slices.SortFunc(out, mostFirst)
	return out
}

// SetMark marks the pattern id names, and answers whether there is one.
func (d *Detector) SetMark(id int64, mark Mark) bool {
	for _, group := range d.miner.leaves {
		for _, p := range group {
			if p.id == id {
				p.mark = mark
				return true
			}
		}
	}
	return false
}

// LearnUntil is when the norm is learnt.
func (d *Detector) LearnUntil() time.Time { return d.learnUntil }

// Missed says that the stretch from from to to went unread: what is still being
// learnt takes that much longer.
func (d *Detector) Missed(from, to time.Time) {
	if from.Before(d.learnUntil) && to.After(from) {
		d.learnUntil = d.learnUntil.Add(to.Sub(from))
	}
}
