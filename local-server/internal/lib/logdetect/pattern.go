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
	"math/bits"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// maxTokens is the most words of an entry its pattern holds.
	maxTokens = 40
	// maxPatterns bounds one service's patterns. Past it an entry gets none.
	maxPatterns = 5000
	// variants is how many different words a place holds before it reads as a
	// variable. Fewer would fold a new failure into an old one: the first
	// "failed to reach redis" is news after "failed to reach postgres".
	variants = 3
	// wild is a place that varies.
	wild = "<*>"
)

// masks replaces what varies from line to line with its kind, in order.
var masks = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`), "<uuid>"},
	{regexp.MustCompile(`\b([a-z][a-z0-9+.-]*://[^\s/"'<>)\]?]+)[^\s"'<>)\]]*`), "$1/<path>"},
	{regexp.MustCompile(`\b\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?`), "<time>"},
	{regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:[.,]\d+)?`), "<time>"},
	{regexp.MustCompile(`[\w.+-]+@[\w-]+(?:\.[\w-]+)+`), "<email>"},
	{regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`), "<ip>"},
	{regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){4,7}[0-9a-f]{1,4}\b`), "<ip>"},
}

var (
	word   = regexp.MustCompile(`[A-Za-z0-9_-]{8,}`)
	number = regexp.MustCompile(`\d+(?:\.\d+)*`)
	hash   = regexp.MustCompile(`-[a-z0-9]{8,10}-[a-z0-9]{5}$`) // a pod's name after its workload's
)

// tokens is text's words with what varies masked.
func tokens(text string) []string {
	for _, m := range masks {
		text = m.re.ReplaceAllString(text, m.with)
	}
	text = word.ReplaceAllStringFunc(text, maskWord)
	text = number.ReplaceAllString(text, "<n>")
	words := strings.Fields(text)
	return words[:min(len(words), maxTokens)]
}

// maskWord is a long word, or its kind when it is an id. A plain number is left
// to the number mask, so its length changes nothing.
func maskWord(w string) string {
	digits := 0
	for _, r := range w {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	switch {
	case digits == 0, digits == len(w):
		return w
	case hash.MatchString(w):
		return hash.ReplaceAllString(w, "-<pod>")
	case strings.Trim(w, "0123456789abcdefABCDEF") == "", len(w) >= 16 && digits >= 3:
		return "<id>"
	}
	return w
}

// Pattern is what the entries that differ only in their variable parts share.
type Pattern struct {
	id          int64
	lead        string // the word its leaf is found by
	words       []string
	level       Level
	first, last time.Time
	count       int
	sample      string // its first entry, as written
	// fields names what that entry can be counted by; nil until it is looked at.
	fields []string
	rule   Rule
	tally  *tally // nil while the rule has no steps
	// reported is when it was found to be new; zero for a pattern never reported.
	reported time.Time
	// known is a pattern of the norm, or one already reported.
	known bool
	// recent is when an unknown pattern was seen, within the detector's window.
	recent []time.Time
	// into is the pattern this one was folded into, nil while it stands.
	into *Pattern
}

// Text is the pattern's words, <*> where they vary.
func (p *Pattern) Text() string { return strings.Join(p.stands().words, " ") }

// Level is the loudest level an entry of the pattern had.
func (p *Pattern) Level() Level { return p.stands().level }

// Count is how many entries had the pattern.
func (p *Pattern) Count() int { return p.stands().count }

// ID names the pattern for as long as the detector lives, a restore included. A
// pattern that others fold into takes the oldest id among them.
func (p *Pattern) ID() int64 { return p.stands().id }

// First and Last are when its first and its newest entry came.
func (p *Pattern) First() time.Time { return p.stands().first }
func (p *Pattern) Last() time.Time  { return p.stands().last }

// Sample is its first entry as written, cut at maxSample.
func (p *Pattern) Sample() string { return p.stands().sample }

// Fields names what its entries can be counted by, those that tell who an entry is about
// first.
func (p *Pattern) Fields() []string { return p.stands().fields }

// Rule is what the user said of it.
func (p *Pattern) Rule() Rule { return p.stands().rule }

// Shape is what it shares with the same pattern of another service.
func (p *Pattern) Shape() Shape { return p.stands().shape() }

// Reached is the last step of its rule it came to, nil for none.
func (p *Pattern) Reached() *Reach { return p.stands().tally.last() }

func (p *Pattern) stands() *Pattern {
	for p.into != nil {
		p = p.into
	}
	return p
}

// matches is whether every place of p holds words' word or varies.
func (p *Pattern) matches(words []string) bool {
	for i, w := range p.words {
		if w != wild && w != words[i] {
			return false
		}
	}
	return true
}

// differs is the places where p and words hold different words, a bit each.
func (p *Pattern) differs(words []string) uint64 {
	var d uint64
	for i, w := range p.words {
		if w != wild && w != words[i] {
			d |= 1 << i
		}
	}
	return d
}

// leaf is what two entries must share to be compared: their length and first word.
type leaf struct {
	n     int
	first string
}

// miner finds the pattern of each entry, after Drain (He et al., 2017): entries of
// one length and first word are compared word by word. Unlike Drain it folds two
// patterns only once their differing places have held several words.
type miner struct {
	leaves map[leaf][]*Pattern
	n      int
	lastID *int64 // shared by a detector's miners, so an id names one pattern
}

func newMiner(lastID *int64) miner { return miner{leaves: map[leaf][]*Pattern{}, lastID: lastID} }

// put makes p one of m's patterns.
func (m *miner) put(p *Pattern) {
	key := leaf{n: len(p.words), first: p.lead}
	m.leaves[key] = append(m.leaves[key], p)
	m.n++
}

// seed is the pattern of shape, made when there is none and given the entries of those it
// covers that have no rule; nil past maxPatterns.
func (m *miner) seed(shape Shape) *Pattern {
	group := m.leaves[leaf{n: len(shape.Words), first: shape.Lead}]
	if i := slices.IndexFunc(group, func(p *Pattern) bool { return slices.Equal(p.words, shape.Words) }); i >= 0 {
		return group[i]
	}
	if m.n >= maxPatterns {
		return nil
	}
	*m.lastID++
	p := &Pattern{id: *m.lastID, lead: shape.Lead, words: slices.Clone(shape.Words), level: LevelWarn}
	if shape.Ordinary {
		p.level = LevelNone
	}
	m.leaves[leaf{n: len(shape.Words), first: shape.Lead}] = slices.DeleteFunc(group, func(q *Pattern) bool {
		if !q.rule.Empty() || !p.matches(q.words) {
			return false
		}
		p.fold(q)
		m.n--
		return true
	})
	m.put(p)
	return p
}

// shed forgets the half of m's patterns without a rule that were written longest ago, once
// there are most.
func (m *miner) shed(most int) {
	if m.n < most {
		return
	}
	var last []time.Time
	for _, group := range m.leaves {
		for _, p := range group {
			if p.rule.Empty() {
				last = append(last, p.last)
			}
		}
	}
	if len(last) == 0 {
		return
	}
	slices.SortFunc(last, time.Time.Compare)
	oldest := last[(len(last)-1)/2]
	for key, group := range m.leaves {
		m.leaves[key] = slices.DeleteFunc(group, func(p *Pattern) bool { return p.rule.Empty() && !p.last.After(oldest) })
		m.n -= len(group) - len(m.leaves[key])
		if len(m.leaves[key]) == 0 {
			delete(m.leaves, key)
		}
	}
}

// add is the pattern of an entry of words, made when it is new; nil past maxPatterns.
func (m *miner) add(words []string, at time.Time) *Pattern {
	if len(words) == 0 {
		return nil
	}
	key := leaf{n: len(words)}
	for _, w := range words {
		if !strings.Contains(w, "<") {
			key.first = w
			break
		}
	}
	group := m.leaves[key]
	var best *Pattern
	for _, p := range group {
		if p.matches(words) && (best == nil || p.varies() < best.varies()) {
			best = p
		}
	}
	if best != nil {
		return best
	}
	if m.n >= maxPatterns {
		return nil
	}
	*m.lastID++
	p := &Pattern{id: *m.lastID, lead: key.first, words: words, first: at, last: at}
	if places := variable(group, words); places != 0 {
		p.words = append([]string(nil), words...)
		for i := range p.words {
			if places&(1<<i) != 0 {
				p.words[i] = wild
			}
		}
		kept := group[:0]
		for _, q := range group {
			// A rule holds for what the user saw, so a pattern with one stays as it is.
			if !q.rule.Empty() || q.differs(words)&^places != 0 {
				kept = append(kept, q)
				continue
			}
			p.fold(q)
			for i, w := range q.words {
				if w == wild {
					p.words[i] = wild
				}
			}
			m.n--
		}
		group = kept
	}
	m.leaves[key] = append(group, p)
	m.n++
	return p
}

// variable is the fewest places, no more than half, in which words and some of group
// differ and nowhere else, once each has held variants words; zero for none.
func variable(group []*Pattern, words []string) uint64 {
	var best uint64
	for _, p := range group {
		d := p.differs(words)
		n := bits.OnesCount64(d)
		if n*2 <= len(words) && (best == 0 || n < bits.OnesCount64(best)) && varied(group, words, d) {
			best = d
		}
	}
	return best
}

// varied is whether each of places held variants words, over words and those of
// group that differ from it nowhere else.
func varied(group []*Pattern, words []string, places uint64) bool {
	held := map[int]map[string]bool{}
	for _, p := range group {
		if p.differs(words)&^places != 0 {
			continue
		}
		for i, w := range p.words {
			if places&(1<<i) == 0 {
				continue
			}
			if held[i] == nil {
				held[i] = map[string]bool{words[i]: true}
			}
			held[i][w] = true
		}
	}
	for _, h := range held {
		if len(h) < variants && !h[wild] {
			return false
		}
	}
	return len(held) > 0
}

// fold takes q's entries as p's own.
func (p *Pattern) fold(q *Pattern) {
	if q.id < p.id {
		p.id = q.id
	}
	if p.first.IsZero() || !q.first.After(p.first) {
		p.first, p.sample, p.fields = q.first, q.sample, q.fields
	}
	if q.last.After(p.last) {
		p.last = q.last
	}
	if q.reported.After(p.reported) {
		p.reported = q.reported
	}
	p.count += q.count
	p.level = max(p.level, q.level)
	p.known = p.known || q.known
	p.recent = append(p.recent, q.recent...)
	q.into, q.recent = p, nil
}

func (p *Pattern) varies() int {
	n := 0
	for _, w := range p.words {
		if w == wild {
			n++
		}
	}
	return n
}
