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
	"sort"
	"time"
)

// The most a tally holds: past either, the value written longest ago is forgotten.
const (
	maxValues = 1000
	maxTimes  = 100_000
)

// Reach is how a pattern came to a step: Count entries, those with Value in the field the
// rule counts by, by At.
type Reach struct {
	Importance Importance `json:"importance"`
	At         time.Time  `json:"at"`
	Value      string     `json:"value,omitempty"`
	Count      int        `json:"count"`
}

// tally counts a pattern's entries against the steps of its rule.
type tally struct {
	rule Rule
	span time.Duration // the longest a step counts over
	most int           // the most entries a step counts
	// times is when the entries of each value came, in milliseconds and in order, as far
	// back as a step counts.
	times map[string][]int64
	held  int // the times of every value
	// reached is the last reach of each importance.
	reached map[Importance]Reach
}

// newTally is nil for a rule with no steps.
func newTally(rule Rule) *tally {
	if len(rule.Steps) == 0 {
		return nil
	}
	t := &tally{rule: rule, times: map[string][]int64{}, reached: map[Importance]Reach{}}
	for _, s := range rule.Steps {
		t.span, t.most = max(t.span, s.within()), max(t.most, s.Count)
	}
	return t
}

// add counts an entry written at at, whose fields are its own.
func (t *tally) add(at time.Time, fields []Field) {
	value := valueOf(fields, t.rule.CountBy)
	times, ms := t.times[value], at.UnixMilli()
	t.held -= len(times)
	// Containers are read side by side, so an entry may come a little late.
	times = slices.Insert(times, after(times, ms), ms)
	newest := times[len(times)-1]
	times = times[max(after(times, newest-t.span.Milliseconds()), len(times)-t.most):]
	t.times[value] = times
	t.held += len(times)
	t.shed(value)
	for _, s := range t.rule.Steps {
		n := len(times) - after(times, newest-s.within().Milliseconds())
		if last, ok := t.reached[s.Importance]; n >= s.Count && (!ok || newest >= last.At.UnixMilli()) {
			t.reached[s.Importance] = Reach{Importance: s.Importance, At: time.UnixMilli(newest).UTC(), Value: value, Count: n}
		}
	}
}

// valueOf is the value of the field name names, "" for none.
func valueOf(fields []Field, name string) string {
	if i := slices.IndexFunc(fields, func(f Field) bool { return f.Name == name }); i >= 0 {
		return fields[i].Value
	}
	return ""
}

// after is how many of times are at most ms.
func after(times []int64, ms int64) int {
	return sort.Search(len(times), func(i int) bool { return times[i] > ms })
}

// shed forgets the values written longest ago, but not the one just written, until the rest
// are within the most a tally holds.
func (t *tally) shed(written string) {
	for len(t.times) > maxValues || (t.held > maxTimes && len(t.times) > 1) {
		oldest, at := "", int64(0)
		for v, times := range t.times {
			if last := times[len(times)-1]; v != written && (at == 0 || last < at) {
				oldest, at = v, last
			}
		}
		t.held -= len(t.times[oldest])
		delete(t.times, oldest)
	}
}

// at is the highest step reached within hold of now, nil for none.
func (t *tally) at(now time.Time, hold time.Duration) *Reach {
	if t == nil {
		return nil
	}
	for _, s := range slices.Backward(t.rule.Steps) {
		if r, ok := t.reached[s.Importance]; ok && now.Sub(r.At) < hold {
			return &r
		}
	}
	return nil
}

// last is the newest reach, the higher of two at once; nil for none.
func (t *tally) last() *Reach {
	if t == nil {
		return nil
	}
	var last *Reach
	for _, s := range t.rule.Steps {
		if r, ok := t.reached[s.Importance]; ok && (last == nil || !r.At.Before(last.At)) {
			last = &r
		}
	}
	return last
}
