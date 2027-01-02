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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokensMaskWhatVaries(t *testing.T) {
	for in, want := range map[string]string{
		"timeout to 10.0.3.7:5432 after 3012 ms":                       "timeout to <ip> after <n> ms",
		"took 3012ms, 1.5s":                                            "took <n>ms, <n>s",
		"2026-12-31T10:00:00.123Z at 10:00:00,5 boom":                  "<time> at <time> boom",
		"user a.b@example.com gone":                                    "user <email> gone",
		"id 550e8400-e29b-41d4-a716-446655440000":                      "id <uuid>",
		"trace 4bf92f3577b34da6 and 12345678 and 123":                  "trace <id> and <n> and <n>",
		"GET https://api.example.com/v1/users/7?q=1 failed":            "GET https://api.example.com/<path> failed",
		"pod checkout-7d9f8c6b5d-x2k4j evicted":                        "pod checkout-<pod> evicted",
		"request req_9f8a7b6c5d4e3f2a1b0c lost":                        "request <id> lost",
		"peer fe80:0:0:0:1:2:3:4 and connection_pool and node2_worker": "peer <ip> and connection_pool and node<n>_worker",
	} {
		assert.Equal(t, want, strings.Join(tokens(in), " "), in)
	}
	assert.Len(t, tokens(strings.Repeat("a ", 100)), maxTokens)
}

func emptyMiner() *miner { return new(newMiner(new(int64))) }

func mine(m *miner, text string) *Pattern {
	p := m.add(tokens(text), time.Unix(0, 0))
	if p != nil {
		p.count++
	}
	return p
}

func TestAPlaceVariesOnlyAfterSeveralWords(t *testing.T) {
	m := emptyMiner()
	a := mine(m, "failed to reach postgres")
	b := mine(m, "failed to reach redis")
	assert.NotSame(t, a, b)
	c := mine(m, "failed to reach kafka")
	assert.Equal(t, "failed to reach <*>", c.Text())
	assert.Equal(t, 3, c.Count())
	assert.Same(t, c, a.stands())
	assert.Same(t, c, b.stands())
	assert.Same(t, c, mine(m, "failed to reach nats"))
	assert.Equal(t, 1, m.n)
}

func TestAFoldKeepsThePlacesThatVaried(t *testing.T) {
	m := emptyMiner()
	for _, s := range []string{"ann", "bob", "cid"} {
		mine(m, "user "+s+" was refused by billing now")
	}
	mine(m, "user ann was refused by search now")
	p := mine(m, "user ann was refused by orders now")
	assert.Equal(t, "user <*> was refused by <*> now", p.Text())
}

func TestUnlikeEntriesStayApart(t *testing.T) {
	m := emptyMiner()
	for _, s := range []string{"cannot open file now", "cannot close socket yet", "cannot send mail today", "other words in line"} {
		mine(m, s)
	}
	assert.Equal(t, 4, m.n)
}

func TestTheNarrowestPatternTakesAnEntry(t *testing.T) {
	m := emptyMiner()
	wide := &Pattern{words: []string{"a", wild, wild}}
	narrow := &Pattern{words: []string{"a", "b", wild}}
	m.leaves[leaf{3, "a"}] = []*Pattern{wide, narrow}
	assert.Same(t, narrow, m.add([]string{"a", "b", "c"}, time.Time{}))
}

func TestTheMinerIsBounded(t *testing.T) {
	m := emptyMiner()
	m.n = maxPatterns
	assert.Nil(t, mine(m, "one more"))
	assert.Nil(t, mine(m, "  "))
}

var t0 = time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)

func entry(at time.Duration, level Level, text string) Entry {
	return Entry{Time: t0.Add(at), Level: level, Text: text, Raw: text}
}

// usualDay is a detector that has seen a day of n errors every ten minutes.
func usualDay(n int) *Detector {
	d := New(DefaultConfig, t0)
	for at := time.Duration(0); at < 24*time.Hour; at += 10 * time.Minute {
		for range n {
			d.Observe(entry(at, LevelError, "failed to reach redis"))
		}
	}
	return d
}

const day = 24 * time.Hour

func TestTheUsualErrorsAreNoFinding(t *testing.T) {
	d := usualDay(30)
	for at := day; at < 2*day; at += 10 * time.Minute {
		for range 40 {
			d.Observe(entry(at, LevelError, "failed to reach redis"))
		}
	}
	assert.Empty(t, d.Findings())
	require.Len(t, d.Norm(), 1)
	assert.Equal(t, "failed to reach redis", d.Norm()[0].Text())
	assert.Equal(t, LevelError, d.Norm()[0].Level())
}

func TestANewPatternIsReportedOnceItRepeats(t *testing.T) {
	d := usualDay(1)
	for i := range 4 {
		d.Observe(entry(day+time.Duration(i)*time.Minute, LevelError, fmt.Sprintf("relation %d is missing", i)))
	}
	assert.Empty(t, d.Findings())
	d.Observe(entry(day+4*time.Minute, LevelError, "relation 9 is missing"))
	require.Len(t, d.Findings(), 1)
	f := d.Findings()[0]
	assert.False(t, f.Spike)
	assert.Equal(t, t0.Add(day), f.Start)
	require.Len(t, f.New, 1)
	assert.Equal(t, "relation <n> is missing", f.New[0].Text())

	for i := range 50 {
		d.Observe(entry(2*day+time.Duration(i)*time.Hour, LevelError, "relation 9 is missing"))
	}
	assert.Len(t, d.Findings(), 1, "a pattern is new once")
}

func TestASlowNewPatternIsNotReported(t *testing.T) {
	d := usualDay(1)
	for i := range 20 {
		d.Observe(entry(day+time.Duration(i)*3*time.Minute, LevelError, "relation is missing"))
	}
	assert.Empty(t, d.Findings())
}

func TestNewWarningsAreReportedOnlyWhenAsked(t *testing.T) {
	for _, on := range []bool{true, false} {
		cfg := DefaultConfig
		cfg.NewWarnings = on
		d := New(cfg, t0)
		for i := range 6 {
			d.Observe(entry(day+time.Duration(i)*time.Second, LevelWarn, "slow query"))
			d.Observe(entry(day+time.Duration(i)*time.Second, LevelInfo, "served"))
		}
		assert.Equal(t, on, len(d.Findings()) == 1)
	}
}

func TestABurstIsReportedOnceAndLeavesTheNormAlone(t *testing.T) {
	d := usualDay(10)
	burst := func(from time.Duration, n int) {
		for i := range n {
			d.Observe(entry(from+time.Duration(i)*time.Second, LevelError, "failed to reach redis"))
		}
	}
	burst(day, 29)
	assert.Empty(t, d.Findings(), "short of three times the usual ten")
	burst(day+20*time.Minute, 200)
	require.Len(t, d.Findings(), 1)
	f := d.Findings()[0]
	assert.True(t, f.Spike)
	assert.Equal(t, 29, f.Usual)
	assert.Equal(t, 200, f.Peak)
	require.Len(t, f.Patterns(), 1)
	assert.Equal(t, "failed to reach redis", f.Patterns()[0].Sample)

	burst(day+3*time.Hour, 200)
	assert.Len(t, d.Findings(), 2, "the first burst did not become the norm")
}

func TestABurstThatLastsIsTheNorm(t *testing.T) {
	d := usualDay(10)
	for at := day; at < 3*day; at += time.Minute {
		for range 5 {
			d.Observe(entry(at, LevelError, "failed to reach redis"))
		}
	}
	assert.Len(t, d.Findings(), 1)
}

func TestSignsCloseTogetherAreOneFinding(t *testing.T) {
	d := usualDay(1)
	for i := range 40 {
		at := day + time.Duration(i)*10*time.Second
		d.Observe(entry(at, LevelError, "relation is missing"))
		d.Observe(entry(at, LevelError, "cannot save the order"))
		d.Observe(entry(at, LevelWarn, "retrying"))
	}
	require.Len(t, d.Findings(), 1)
	f := d.Findings()[0]
	assert.True(t, f.Spike)
	assert.Len(t, f.New, 3)
	assert.Len(t, f.Patterns(), 3)
}

func TestAFindingCountsAFoldedPatternOnce(t *testing.T) {
	d := usualDay(1)
	for i, s := range []string{"ann", "ann", "ann", "ann", "ann", "bob", "cid", "dan"} {
		d.Observe(entry(day+time.Duration(i)*time.Second, LevelError, "user "+s+" was refused"))
	}
	require.Len(t, d.Findings(), 1)
	seen := d.Findings()[0].Patterns()
	require.Len(t, seen, 1)
	assert.Equal(t, "user <*> was refused", seen[0].Pattern.Text())
	assert.Equal(t, 4, seen[0].Count)
}

func TestEntriesBeforeTheStartAreLeftOut(t *testing.T) {
	d := New(DefaultConfig, t0)
	d.Observe(entry(-time.Hour, LevelError, "old"))
	assert.Empty(t, d.Norm())
}

func TestAFoldLeavesUnlikePatternsAlone(t *testing.T) {
	m := emptyMiner()
	other := mine(m, "failed to write postgres")
	for _, s := range []string{"postgres", "redis", "kafka"} {
		mine(m, "failed to reach "+s)
	}
	assert.Same(t, other, mine(m, "failed to write postgres"))
	assert.Equal(t, 2, m.n)
}

func TestTheNormIsListedMostFirst(t *testing.T) {
	d := New(DefaultConfig, t0)
	for i, s := range []string{"disk is slow", "cannot send mail", "no route", "cannot send mail"} {
		d.Observe(entry(time.Duration(i)*time.Second, LevelWarn, s))
	}
	for i := range 5 {
		d.Observe(entry(day+time.Duration(i)*time.Second, LevelError, "a failure that came later"))
	}
	var texts []string
	for _, p := range d.Norm() {
		texts = append(texts, p.Text())
	}
	assert.Equal(t, []string{"cannot send mail", "disk is slow", "no route"}, texts)
}

func TestASuspectCountsAsAnErrorOnlyWhenAsked(t *testing.T) {
	for _, suspects := range []bool{true, false} {
		cfg := DefaultConfig
		cfg.Suspects = suspects
		d := New(cfg, t0)
		for i := range 5 {
			d.Observe(entry(day+time.Duration(i)*time.Second, LevelNone, "connection refused"))
			d.Observe(entry(day+time.Duration(i)*time.Second, LevelNone, "order paid"))
			d.Observe(entry(day+time.Duration(i)*time.Second, LevelInfo, "0 errors"))
		}
		if !suspects {
			assert.Empty(t, d.Findings())
			continue
		}
		require.Len(t, d.Findings(), 1)
		require.Len(t, d.Findings()[0].New, 1)
		assert.Equal(t, "connection refused", d.Findings()[0].New[0].Text())
		assert.Equal(t, LevelError, d.Findings()[0].New[0].Level())
	}
}

func TestABurstNeedsAWindowToCompareWith(t *testing.T) {
	cfg := DefaultConfig
	cfg.Learn = 8 * time.Minute
	d := New(cfg, t0)
	for at := time.Duration(0); at < 2*time.Hour; at += 2 * time.Second {
		d.Observe(entry(at, LevelError, "failed to reach redis"))
	}
	assert.Empty(t, d.Findings(), "a steady flow of errors")
}

func TestTheMinutesHeldAreBounded(t *testing.T) {
	d := usualDay(1)
	held := func(at time.Duration) {
		t.Helper()
		write(d, at, 1, "failed to reach redis")
		assert.LessOrEqual(t, len(d.errors), keepMinutes)
		assert.Less(t, cap(d.errors), 2*keepMinutes)
		assert.Less(t, cap(d.odd), 2*keepMinutes)
		assert.Len(t, d.odd, len(d.errors))
		assert.Equal(t, 1, d.errors[len(d.errors)-1])
	}
	for at := day; at < 30*day; at += time.Hour {
		held(at)
	}
	held(200 * day) // after months with no error
	assert.Len(t, d.errors, keepMinutes)
}

func TestABurstIsFoundPastTheMinutesHeld(t *testing.T) {
	d := usualDay(40)
	steady := func(from, to time.Duration) {
		for at := from; at < to; at += 10 * time.Minute {
			write(d, at, 10, "failed to reach redis")
		}
	}
	steady(day, 10*day)
	require.Empty(t, d.Findings())
	require.True(t, d.start.After(t0.Add(day)), "the first day is dropped")

	// Each minute of the burst drops one from the front.
	burst := func(from time.Duration) {
		for i := range 20 {
			write(d, from+time.Duration(i)*time.Minute, 10, "failed to reach redis")
		}
	}
	burst(10 * day)
	require.Len(t, d.Findings(), 1)
	f := d.Findings()[0]
	assert.True(t, f.Spike)
	assert.Equal(t, 10, f.Usual, "the first day's forty are forgotten")
	assert.Equal(t, 100, f.Peak)
	assert.Equal(t, d.State(), restart(t, d).State())

	steady(10*day+30*time.Minute, 13*day)
	burst(13 * day)
	require.Len(t, d.Findings(), 2)
	assert.Equal(t, 10, d.Findings()[1].Usual, "the minutes of the first burst are still told from the norm")
}

func TestABurstThatLastsIsTheNormPastTheMinutesHeld(t *testing.T) {
	d := usualDay(10)
	for at := 8 * day; at < 9*day+2*time.Hour; at += time.Minute {
		write(d, at, 5, "failed to reach redis")
	}
	require.True(t, d.start.After(t0.Add(2*day)), "minutes were dropped while it lasted")
	assert.Len(t, d.Findings(), 1)
}
