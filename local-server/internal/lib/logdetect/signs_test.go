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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// write has d observe n entries of text a second apart from at.
func write(d *Detector, at time.Duration, n int, text string) {
	for i := range n {
		d.Observe(entry(at+time.Duration(i)*time.Second, LevelError, text))
	}
}

func named(t *testing.T, d *Detector, text string) *Pattern {
	t.Helper()
	for _, p := range d.Patterns() {
		if p.Text() == text {
			return p
		}
	}
	require.Fail(t, "no pattern", text)
	return nil
}

// mark gives the pattern id names a mark alone, and answers whether there is one.
func mark(d *Detector, id int64, m Mark) bool {
	return d.SetRule(id, Rule{Mark: m})
}

func TestAnImportantPatternIsASignWhileLearning(t *testing.T) {
	d := New(DefaultConfig, t0)
	write(d, 0, 1, "payment lost")
	write(d, 0, 1, "card declined")
	assert.Empty(t, d.Signs(t0.Add(time.Minute)), "the norm is being learnt")

	lost := named(t, d, "payment lost")
	require.True(t, mark(d, lost.ID(), MarkImportant))
	signs := d.Signs(t0.Add(time.Minute))
	require.Len(t, signs, 1)
	assert.Equal(t, SignImportant, signs[0].Kind)
	assert.Same(t, lost, signs[0].Pattern)
	assert.Empty(t, d.Signs(t0.Add(DefaultConfig.Window)), "nobody wrote it for a window")

	write(d, time.Hour, 1, "payment lost")
	assert.Len(t, d.Signs(t0.Add(time.Hour)), 1, "once is enough")
	require.Len(t, d.Findings(), 1)
	assert.Len(t, d.Findings()[0].New, 1)
}

func TestAnUnimportantPatternIsNoSignAndNoPartOfABurst(t *testing.T) {
	d := usualDay(1)
	write(d, day, 5, "cache is cold")
	now := t0.Add(day + 10*time.Second)
	require.Len(t, d.Signs(now), 1)
	assert.Equal(t, SignNew, d.Signs(now)[0].Kind)

	require.True(t, mark(d, named(t, d, "cache is cold").ID(), MarkUnimportant))
	assert.Empty(t, d.Signs(now))
	write(d, day+time.Minute, 200, "cache is cold")
	assert.Empty(t, d.Signs(now.Add(time.Minute)))

	require.True(t, mark(d, named(t, d, "cache is cold").ID(), MarkNone))
	assert.Len(t, d.Signs(now.Add(time.Minute)), 1, "taking the mark back shows it again")
	assert.False(t, mark(d, 99, MarkImportant))
}

func TestAMarkHoldsForWhatTheUserSawAlone(t *testing.T) {
	d := New(DefaultConfig, t0)
	write(d, 0, 1, "failed to reach postgres")
	require.True(t, mark(d, 1, MarkUnimportant))
	for _, s := range []string{"redis", "kafka", "nats"} {
		write(d, time.Minute, 1, "failed to reach "+s)
	}
	assert.Equal(t, MarkUnimportant, named(t, d, "failed to reach postgres").Rule().Mark)
	rest := named(t, d, "failed to reach <*>")
	assert.Equal(t, MarkNone, rest.Rule().Mark)
	assert.Equal(t, int64(2), rest.ID(), "the oldest id of those folded")
	assert.Equal(t, "failed to reach redis", rest.Sample())
	assert.Equal(t, t0.Add(time.Minute), rest.First())
	assert.Equal(t, t0.Add(time.Minute), rest.Last())
	write(d, 2*time.Minute, 3, "failed to reach postgres")
	assert.Equal(t, 4, named(t, d, "failed to reach postgres").Count())
}

func TestAFoldedPatternStaysReported(t *testing.T) {
	d := usualDay(1)
	for i, s := range []string{"ann", "bob", "cid"} {
		write(d, day+time.Duration(i)*time.Minute, 5, "user "+s+" was refused")
	}
	signs := d.Signs(t0.Add(day + 5*time.Minute))
	require.Len(t, signs, 1)
	assert.Equal(t, "user <*> was refused", signs[0].Pattern.Text())
}

func TestALateEntryMovesNoTimeBack(t *testing.T) {
	d := New(DefaultConfig, t0)
	write(d, 2*time.Minute, 1, "user ann was refused")
	write(d, 2*time.Minute, 1, "user bob was refused")
	write(d, time.Minute, 1, "user cid was refused")
	p := named(t, d, "user <*> was refused")
	assert.Equal(t, t0.Add(time.Minute), p.First())
	assert.Equal(t, "user cid was refused", p.Sample())
	assert.Equal(t, t0.Add(2*time.Minute), p.Last())
}

func TestAReportedPatternIsTheNormAfterAsLongAsLearning(t *testing.T) {
	d := usualDay(1)
	for at := day; at <= 2*day; at += time.Minute {
		write(d, at, 1, "certificate expires soon")
	}
	assert.Len(t, d.Signs(t0.Add(day+time.Hour)), 1)
	assert.Empty(t, d.Signs(t0.Add(2*day+5*time.Minute)))
}

func TestABurstIsASignWhileItLasts(t *testing.T) {
	d := usualDay(10)
	write(d, day, 60, "failed to reach redis")
	signs := d.Signs(t0.Add(day + time.Minute))
	require.Len(t, signs, 1)
	assert.Equal(t, Sign{Kind: SignBurst, Usual: 10, Limit: 30}, signs[0])
	assert.Empty(t, d.Signs(t0.Add(day+time.Minute+DefaultConfig.Window)))
}

func TestLearningTakesAsMuchLongerAsWasMissed(t *testing.T) {
	d := New(DefaultConfig, t0)
	d.Missed(t0.Add(time.Hour), t0.Add(3*time.Hour))
	assert.Equal(t, t0.Add(day+2*time.Hour), d.LearnUntil())
	write(d, day+time.Hour, 10, "still learning")
	assert.Empty(t, d.Signs(t0.Add(day+time.Hour)))
	d.Missed(t0.Add(3*day), t0.Add(4*day))
	assert.Equal(t, t0.Add(day+2*time.Hour), d.LearnUntil(), "the norm was learnt by then")
}

func TestKeepLastHoldsOneFinding(t *testing.T) {
	cfg := DefaultConfig
	cfg.Learn, cfg.KeepLast = 0, true
	d := New(cfg, t0)
	write(d, 0, 5, "disk is full")
	write(d, 2*time.Hour, 5, "disk is gone away")
	require.Len(t, d.Findings(), 1)
	assert.Equal(t, t0.Add(2*time.Hour), d.Findings()[0].Start)
}
