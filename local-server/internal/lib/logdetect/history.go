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
	"regexp"
	"slices"
	"strings"
	"time"
)

// Past is an entry of a pattern as its log holds it.
type Past struct {
	At     time.Time
	Fields []Field
}

// plain is a word that an entry's line holds as its pattern does, whatever wrote the line.
var plain = regexp.MustCompile(`^[\w.,/-]+:?$`)

// maxGrep is the longest run of words a Grep holds, in bytes.
const maxGrep = 300

// Grep is a regular expression that the first line of every entry of s matches: the longest
// run of its words that do not vary. "" when it has none.
func (s Shape) Grep() string {
	var best, run []string
	size := func(words []string) int { return len(strings.Join(words, " ")) }
	end := func() {
		if size(run) > size(best) {
			best = run
		}
		run = nil
	}
	for i, w := range s.Words {
		// The last word may be the type of an exception that a later line names.
		if !plain.MatchString(w) || (i > 0 && i == len(s.Words)-1 && exception.MatchString(w)) {
			end()
			continue
		}
		name, colon := strings.CutSuffix(w, ":")
		run = append(run, regexp.QuoteMeta(name))
		if colon || size(run) > maxGrep {
			end() // what follows may be another field's
		}
	}
	end()
	return strings.Join(best, `\s+`)
}

// Read is line as an entry of s, false when it is none.
func (s Shape) Read(at time.Time, line string) (Past, bool) {
	_, text := parse(line)
	p, words := Pattern{words: s.Words}, tokens(text)
	if n := len(s.Words) - 1; len(words) == n && exception.MatchString(s.Words[n]) {
		words = append(words, s.Words[n])
	}
	if len(words) != len(s.Words) || !p.matches(words) {
		return Past{}, false
	}
	return Past{At: at, Fields: fieldsOf(line)}, true
}

// Bar is one stretch of a replay: its entries, and the highest step they came to.
type Bar struct {
	Count      int
	Importance Importance
}

// Replay is what a rule would have found in a stretch of a log.
type Replay struct {
	Bars []Bar
	// Surges is how many times the pattern rose, by the highest step it came to.
	Surges map[Importance]int
	Last   *Reach // the highest step of the last of them, nil for none
}

// Replay runs r over past, in order of time, in bars stretches between from and to.
func (r Rule) Replay(past []Past, from, to time.Time, bars int) Replay {
	out := Replay{Bars: make([]Bar, bars), Surges: map[Importance]int{}}
	t := newTally(r)
	var peak *Reach // of the surge under way
	var last time.Time
	end := func() {
		if peak != nil {
			out.Surges[peak.Importance]++
			out.Last = peak
		}
		peak = nil
	}
	for _, e := range past {
		if e.At.Before(from) || e.At.After(to) {
			continue
		}
		bar := &out.Bars[min(int(float64(e.At.Sub(from))/float64(to.Sub(from))*float64(bars)), bars-1)]
		bar.Count++
		if t == nil {
			continue
		}
		t.add(e.At, e.Fields)
		reached := t.at(e.At, time.Millisecond) // by this very entry
		if reached == nil {
			continue
		}
		if e.At.Sub(last) >= DefaultConfig.Window {
			end()
		}
		last = e.At
		if peak == nil || reached.Importance.rank() >= peak.Importance.rank() {
			peak = reached
		}
		if reached.Importance.rank() > bar.Importance.rank() {
			bar.Importance = reached.Importance
		}
	}
	end()
	return out
}

// usualSteps is the steps a rule starts from: each counts the floor, or more where the
// service usually writes that many.
var usualSteps = []struct {
	importance Importance
	within     time.Duration
	factor     int
	floor      int
}{
	{ImportanceSuspicious, time.Minute, 3, 5},
	{ImportanceWarning, 5 * time.Minute, 3, 20},
	{ImportanceImportant, 15 * time.Minute, 5, 50},
}

// UsualSteps is the steps that past, counted by the field countBy, would rarely have come
// to, and the most entries it usually holds in a minute.
func UsualSteps(past []Past, countBy string) (steps []Step, perMinute int) {
	for _, u := range usualSteps {
		count := max(u.floor, roundUp(u.factor*usualCount(past, countBy, u.within)))
		steps = append(steps, Step{Importance: u.importance, Count: min(count, MaxStepCount), Seconds: int(u.within / time.Second)})
	}
	return steps, usualCount(past, countBy, time.Minute)
}

// usualCount is the most entries of one value that nine in ten stretches of within hold, of
// those that hold any: a surge in the past is no part of the usual.
func usualCount(past []Past, countBy string, within time.Duration) int {
	type stretch struct {
		value string
		at    int64
	}
	held := map[stretch]int{}
	for _, e := range past {
		held[stretch{valueOf(e.Fields, countBy), e.At.UnixMilli() / within.Milliseconds()}]++
	}
	if len(held) == 0 {
		return 0
	}
	counts := make([]int, 0, len(held))
	for _, n := range held {
		counts = append(counts, n)
	}
	slices.Sort(counts)
	return counts[(len(counts)-1)*9/10]
}

// roundUp is n to a number a person would pick: no more than two digits that are not zero,
// the last of them 0 or 5.
func roundUp(n int) int {
	unit := 1
	for n > 10*unit {
		unit *= 10
	}
	step := max(unit/2, 1)
	return (n + step - 1) / step * step
}
