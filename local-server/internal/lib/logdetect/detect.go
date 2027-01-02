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
	"cmp"
	"slices"
	"time"
)

// Config is what the detector counts as a failure.
type Config struct {
	// Learn is how long the service's norm is learnt before anything is reported.
	Learn time.Duration
	// Window is the stretch errors are counted over.
	Window time.Duration
	// NewCount is how many entries of a new pattern a window holds before it is
	// reported.
	NewCount int
	// NewWarnings reports a new pattern of warnings as well as of errors.
	NewWarnings bool
	// Ordinary keeps the patterns of entries below a warning too. None is a sign but by its
	// rule.
	Ordinary bool
	// Suspects takes an entry that names no level and reads like an error for one.
	Suspects bool
	// SpikeFactor is how many times the most errors a window usually holds make a
	// burst, and SpikeFloor the fewest that do.
	SpikeFactor float64
	SpikeFloor  int
	// KeepLast holds only the newest finding, for a detector that runs for weeks and
	// is read through Signs.
	KeepLast bool
	// Group is how long after a finding starts a further sign joins it.
	Group time.Duration
}

// DefaultConfig is the setting the detector starts from.
var DefaultConfig = Config{
	Learn:       24 * time.Hour,
	Window:      10 * time.Minute,
	NewCount:    5,
	NewWarnings: true,
	Suspects:    true,
	SpikeFactor: 3,
	SpikeFloor:  20,
	Group:       30 * time.Minute,
}

// maxOrdinary is the most patterns of entries below a warning a detector holds. The next one
// takes the place of those written longest ago.
const maxOrdinary = 500

// keep is how far back the norm of errors per window reaches, and keepMinutes the
// minutes a detector holds for it.
const (
	keep        = 7 * 24 * time.Hour
	keepMinutes = int(keep / time.Minute)
)

// Finding is one failure: the signs that came close together.
type Finding struct {
	Start, End time.Time
	New        []*Pattern // the patterns the service had never written, and those marked important
	Spike      bool       // whether errors passed the usual most
	Peak       int        // the most errors a window held while it lasted
	Usual      int        // the most a window held before it
	seen       map[*Pattern]*Seen
}

// Seen is a pattern's entries within a finding.
type Seen struct {
	Pattern *Pattern
	Count   int
	Sample  string // the first of them, as written
}

// Patterns is what the service wrote while the finding lasted, most first.
func (f *Finding) Patterns() []Seen {
	merged := map[*Pattern]*Seen{}
	for p, s := range f.seen {
		p = p.stands()
		if m := merged[p]; m != nil {
			m.Count += s.Count
			continue
		}
		merged[p] = &Seen{Pattern: p, Count: s.Count, Sample: s.Sample}
	}
	out := make([]Seen, 0, len(merged))
	for _, s := range merged {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b Seen) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Pattern.Text(), b.Pattern.Text()))
	})
	return out
}

// Detector watches one service. Its entries come in order of time.
type Detector struct {
	cfg        Config
	start      time.Time // the minute errors and odd begin at; an older entry is left out
	learnUntil time.Time
	miner      miner // of the errors and the warnings
	ordinary   miner // of the entries below a warning
	lastID     *int64
	errors     []int  // errors in each minute since start, keepMinutes at most
	odd        []bool // the minutes of a burst, which are no part of the norm

	judged    int // the minute usualMost was counted in
	usualMost int

	spikeFrom time.Time // zero outside a burst
	spikeLast time.Time // the last entry that found the window over the limit
	limit     float64

	findings []*Finding
	last     time.Time // the last sign of the newest finding
}

// New is a detector whose norm is learnt from start.
func New(cfg Config, start time.Time) *Detector {
	lastID := new(int64)
	return &Detector{cfg: cfg, start: start, learnUntil: start.Add(cfg.Learn), miner: newMiner(lastID), ordinary: newMiner(lastID), lastID: lastID}
}

// Findings is every failure so far, oldest first.
func (d *Detector) Findings() []*Finding { return d.findings }

// Norm is the patterns learnt before anything was reported, most first.
func (d *Detector) Norm() []*Pattern {
	var out []*Pattern
	for _, group := range d.miner.leaves {
		for _, p := range group {
			if p.first.Before(d.learnUntil) {
				out = append(out, p)
			}
		}
	}
	slices.SortFunc(out, mostFirst)
	return out
}

func mostFirst(a, b *Pattern) int {
	return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(a.id, b.id))
}

// Observe takes the service's next entry.
func (d *Detector) Observe(e Entry) {
	if d.cfg.Suspects && e.Suspect() {
		e.Level = LevelError
	}
	if e.Time.Before(d.start) {
		return
	}
	if e.Level < LevelWarn {
		if d.cfg.Ordinary {
			d.ordinary.shed(maxOrdinary)
			if p := d.ordinary.add(tokens(e.Text), e.Time); p != nil {
				p.take(e)
			}
		}
		return
	}
	learning := e.Time.Before(d.learnUntil)
	if p := d.miner.add(tokens(e.Text), e.Time); p != nil {
		p.take(e)
		p.known = p.known || learning
		switch {
		case p.rule.Mark == MarkUnimportant:
			return // no part of a burst either
		case p.rule.Mark == MarkImportant:
			d.report(p, e.Time, e.Time)
		case !p.known && (e.Level == LevelError || d.cfg.NewWarnings):
			d.sight(p, e)
		}
		defer d.record(p, e)
	}
	if e.Level == LevelError {
		d.count(e.Time, learning)
	}
}

// take counts an entry as p's.
func (p *Pattern) take(e Entry) {
	if p.sample == "" {
		p.sample = e.Raw[:min(len(e.Raw), maxSample)]
	}
	if p.count == 0 && p.first.IsZero() {
		p.first = e.Time
	}
	if e.Time.After(p.last) {
		p.last = e.Time
	}
	p.count++
	p.level = max(p.level, e.Level)
	if p.fields == nil || p.tally != nil {
		fields := fieldsOf(e.line)
		if p.fields == nil {
			p.fields = names(fields)
		}
		if p.tally != nil {
			p.tally.add(e.Time, fields)
		}
	}
}

// sight counts an entry of a pattern the norm lacks.
func (d *Detector) sight(p *Pattern, e Entry) {
	p.recent = append(p.recent, e.Time)
	p.recent = slices.DeleteFunc(p.recent, func(t time.Time) bool { return e.Time.Sub(t) >= d.cfg.Window })
	if len(p.recent) < d.cfg.NewCount {
		return
	}
	d.report(p, e.Time, slices.MinFunc(p.recent, time.Time.Compare))
	p.known, p.recent, p.reported = true, nil, e.Time
}

// report puts p in the finding its entry at at belongs to.
func (d *Detector) report(p *Pattern, at, from time.Time) {
	if f := d.sign(at, from); !slices.Contains(f.New, p) {
		f.New = append(f.New, p)
	}
}

// count adds an error to its minute and judges the window that ends there.
func (d *Detector) count(at time.Time, learning bool) {
	minute := d.reach(at)
	d.errors[minute]++
	if learning {
		return
	}
	width := int(d.cfg.Window / time.Minute)
	if minute < 2*width-1 {
		return // no whole window came before this one, so nothing says what is usual
	}
	sum := 0
	for _, n := range d.errors[max(0, minute-width+1):] {
		sum += n
	}
	if !d.spikeFrom.IsZero() && at.Sub(d.spikeLast) >= d.cfg.Window {
		d.spikeFrom = time.Time{}
	}
	if d.spikeFrom.IsZero() {
		if sum < d.cfg.SpikeFloor {
			return
		}
		if d.judged != minute {
			d.judged, d.usualMost = minute, d.usual(minute-width, width)
		}
		d.limit = max(float64(d.cfg.SpikeFloor), d.cfg.SpikeFactor*float64(d.usualMost))
		if float64(sum) < d.limit {
			return
		}
		d.spikeFrom = at
		f := d.sign(at, at)
		f.Spike, f.Usual = true, d.usualMost
	}
	if float64(sum) >= d.limit {
		d.spikeLast, d.last = at, at
		f := d.findings[len(d.findings)-1]
		f.Peak = max(f.Peak, sum)
		for i := max(0, minute-width+1); i <= minute; i++ {
			d.odd[i] = true
		}
	}
	// A burst that outlasts what the norm was learnt from is the norm.
	if at.Sub(d.spikeFrom) >= d.cfg.Learn {
		for i := max(0, int(d.spikeFrom.Sub(d.start)/time.Minute)); i <= minute; i++ {
			d.odd[i] = false
		}
		d.spikeFrom, d.judged = time.Time{}, 0
	}
}

// reach extends the minutes to at, drops those the norm no longer reaches back to, and
// answers which minute at is.
func (d *Detector) reach(at time.Time) int {
	minute := int(at.Sub(d.start) / time.Minute)
	if past := minute - keepMinutes + 1; past > 0 {
		held := min(past, len(d.errors))
		d.errors, d.odd = slices.Delete(d.errors, 0, held), slices.Delete(d.odd, 0, held)
		d.start = d.start.Add(time.Duration(past) * time.Minute)
		d.judged -= past
		minute -= past
	}
	for len(d.errors) <= minute {
		d.errors, d.odd = append(d.errors, 0), append(d.odd, false)
	}
	return minute
}

// usual is the most errors a window of width minutes held, of those that end by
// minute last and touch no burst.
func (d *Detector) usual(last, width int) int {
	most, sum, odd := 0, 0, 0
	for i := range last + 1 {
		sum += d.errors[i]
		if d.odd[i] {
			odd++
		}
		if out := i - width; out >= 0 {
			sum -= d.errors[out]
			if d.odd[out] {
				odd--
			}
		}
		if odd == 0 {
			most = max(most, sum)
		}
	}
	return most
}

// sign is the finding a sign seen at at, and begun at from, belongs to: the newest
// while it is young, else a new one.
func (d *Detector) sign(at, from time.Time) *Finding {
	d.last = at
	if n := len(d.findings); n > 0 && at.Sub(d.findings[n-1].Start) < d.cfg.Group {
		return d.findings[n-1]
	}
	f := &Finding{Start: from, End: at, seen: map[*Pattern]*Seen{}}
	if d.cfg.KeepLast {
		d.findings = d.findings[:0]
	}
	d.findings = append(d.findings, f)
	return f
}

// record keeps what is written while the newest finding lasts, and for a window
// past its last sign.
func (d *Detector) record(p *Pattern, e Entry) {
	if len(d.findings) == 0 || e.Time.Sub(d.last) >= d.cfg.Window {
		return
	}
	f := d.findings[len(d.findings)-1]
	f.End = e.Time
	s := f.seen[p]
	if s == nil {
		s = &Seen{Pattern: p, Sample: e.Raw}
		f.seen[p] = s
	}
	s.Count++
}
