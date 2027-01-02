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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wrongCode = `{"level":"info","msg":"login code is wrong","user_id":"%"}`

// codeRule is steps of 3 in a minute, 5 in five minutes and 8 in fifteen.
var codeRule = Rule{Mark: MarkUnimportant, Steps: []Step{
	{ImportanceSuspicious, 3, 60}, {ImportanceWarning, 5, 300}, {ImportanceImportant, 8, 900},
}}

// ordinary is a detector that keeps every entry's pattern.
func ordinary() *Detector {
	cfg := DefaultConfig
	cfg.Ordinary = true
	return New(cfg, t0)
}

// lines has d observe each of n lines a second apart from at.
func lines(d *Detector, at time.Duration, n int, line string) {
	for i := range n {
		var a Assembler
		a.Add(t0.Add(at+time.Duration(i)*time.Second), line)
		e, _ := a.Flush()
		d.Observe(e)
	}
}

func byUser(user string) string { return strings.Replace(wrongCode, "%", user, 1) }

// rule gives the pattern of text a rule.
func rule(t *testing.T, d *Detector, text string, r Rule) *Pattern {
	t.Helper()
	p := named(t, d, text)
	require.True(t, d.SetRule(p.ID(), r))
	return p
}

func importance(d *Detector, p *Pattern, at time.Duration) Importance {
	if r := d.Importance(p, t0.Add(at)); r != nil {
		return r.Importance
	}
	return ImportanceNone
}

func TestAPatternRisesStepByStepAndFallsBack(t *testing.T) {
	d := ordinary()
	lines(d, 0, 1, byUser("ann"))
	p := rule(t, d, "login code is wrong", codeRule)

	lines(d, time.Hour, 2, byUser("ann"))
	assert.Equal(t, ImportanceNone, importance(d, p, time.Hour+2*time.Second), "a few are no matter")
	assert.Nil(t, p.Reached())

	lines(d, time.Hour+2*time.Second, 1, byUser("ann"))
	assert.Equal(t, ImportanceSuspicious, importance(d, p, time.Hour+3*time.Second))
	assert.Empty(t, d.Signs(t0.Add(time.Hour+3*time.Second)), "a suspicious one is no sign of a failure")

	lines(d, time.Hour+2*time.Minute, 2, byUser("ann"))
	now := time.Hour + 3*time.Minute
	assert.Equal(t, ImportanceWarning, importance(d, p, now))
	signs := d.Signs(t0.Add(now))
	require.Len(t, signs, 1)
	assert.Equal(t, SignRepeats, signs[0].Kind)
	assert.Equal(t, Reach{Importance: ImportanceWarning, At: t0.Add(time.Hour + 2*time.Minute + time.Second), Count: 5}, *signs[0].Reached)

	lines(d, time.Hour+4*time.Minute, 3, byUser("ann"))
	assert.Equal(t, ImportanceImportant, importance(d, p, time.Hour+5*time.Minute))
	assert.Equal(t, 8, p.Reached().Count)

	later := time.Hour + 4*time.Minute + 2*time.Second + DefaultConfig.Window
	assert.Equal(t, ImportanceNone, importance(d, p, later), "the surge is over")
	assert.Empty(t, d.Signs(t0.Add(later)))
	assert.Equal(t, ImportanceImportant, p.Reached().Importance, "what it came to is kept")
}

func TestEachValueIsCountedOnItsOwn(t *testing.T) {
	d := ordinary()
	lines(d, 0, 1, byUser("ann"))
	r := codeRule
	r.CountBy = "user_id"
	p := rule(t, d, "login code is wrong", r)
	assert.Equal(t, []string{"user_id"}, p.Fields())
	for i, user := range []string{"ann", "bob", "cid", "dan"} {
		lines(d, time.Hour+time.Duration(i)*time.Second, 2, byUser(user))
	}
	assert.Equal(t, ImportanceNone, importance(d, p, time.Hour+time.Minute), "no user has come to a step")
	lines(d, time.Hour+10*time.Second, 1, byUser("bob"))
	got := d.Importance(p, t0.Add(time.Hour+time.Minute))
	require.NotNil(t, got)
	assert.Equal(t, Reach{Importance: ImportanceSuspicious, At: t0.Add(time.Hour + 10*time.Second), Value: "bob", Count: 3}, *got)
}

func TestALateEntryIsCountedWhereItBelongs(t *testing.T) {
	d := ordinary()
	lines(d, 0, 1, byUser("ann"))
	p := rule(t, d, "login code is wrong", codeRule)
	lines(d, time.Hour, 1, byUser("ann"))
	lines(d, time.Hour+30*time.Second, 1, byUser("ann"))
	lines(d, time.Hour+10*time.Second, 1, byUser("ann"))
	assert.Equal(t, t0.Add(time.Hour+30*time.Second), p.Reached().At)
}

func TestAnUnimportantPatternWithStepsIsNoPartOfABurst(t *testing.T) {
	d := usualDay(1)
	write(d, time.Hour, 1, "cache is cold")
	rule(t, d, "cache is cold", Rule{Mark: MarkUnimportant, Steps: []Step{{ImportanceWarning, 100, 600}}})
	write(d, day+time.Hour, 60, "cache is cold")
	assert.Empty(t, d.Signs(t0.Add(day+time.Hour+time.Minute)))
	write(d, day+time.Hour+time.Minute, 40, "cache is cold")
	signs := d.Signs(t0.Add(day + time.Hour + 2*time.Minute))
	require.Len(t, signs, 1)
	assert.Equal(t, SignRepeats, signs[0].Kind)
}

func TestOrdinaryEntriesAreKeptApartAndOnlyWhenAsked(t *testing.T) {
	d := New(DefaultConfig, t0)
	lines(d, 0, 1, byUser("ann"))
	assert.Empty(t, d.Patterns())

	d = ordinary()
	lines(d, 0, 30, byUser("ann"))
	lines(d, time.Minute, 30, `{"level":"error","msg":"login code is wrong"}`)
	require.Len(t, d.Patterns(), 2)
	assert.NotEqual(t, d.Patterns()[0].ID(), d.Patterns()[1].ID())
	assert.Empty(t, d.Signs(t0.Add(2*time.Minute)), "no ordinary entry is a sign by itself")
	for _, p := range d.Patterns() {
		mark(d, p.ID(), MarkImportant)
	}
	assert.Len(t, d.Signs(t0.Add(2*time.Minute)), 2)
}

func TestTheOrdinaryPatternsAreBounded(t *testing.T) {
	d := ordinary()
	lines(d, 0, 1, byUser("ann"))
	rule(t, d, "login code is wrong", codeRule)
	// Each has a length or a first word of its own, so none folds into another.
	for i := range maxOrdinary + 20 {
		lines(d, time.Duration(i+1)*time.Minute, 1, strings.Repeat("a", i/20+1)+strings.Repeat(" b", i%20))
	}
	patterns := d.Patterns()
	assert.Less(t, len(patterns), maxOrdinary)
	assert.Equal(t, len(patterns), d.ordinary.n)
	named(t, d, "login code is wrong") // one with a rule stays, whatever its age
}

func TestNothingIsForgottenOfPatternsThatAllHaveARule(t *testing.T) {
	d := ordinary()
	lines(d, 0, 1, byUser("ann"))
	rule(t, d, "login code is wrong", codeRule)
	d.ordinary.shed(1)
	assert.Len(t, d.Patterns(), 1)
}

func TestARestartKeepsTheCount(t *testing.T) {
	d := ordinary()
	lines(d, 0, 1, byUser("ann"))
	r := codeRule
	r.CountBy = "user_id"
	rule(t, d, "login code is wrong", r)
	lines(d, time.Hour, 4, byUser("ann"))
	back := restart(t, d)
	assert.Equal(t, d.State(), back.State())
	lines(back, time.Hour+time.Minute, 1, byUser("ann"))
	assert.Equal(t, ImportanceWarning, importance(back, named(t, back, "login code is wrong"), time.Hour+2*time.Minute))
}

func TestATallyIsBounded(t *testing.T) {
	many := newTally(Rule{Steps: []Step{{ImportanceSuspicious, 2, 86400}}, CountBy: "ip"})
	for i := range maxValues + 5 {
		many.add(t0.Add(time.Duration(i)*time.Second), []Field{{"ip", strings.Repeat("x", i+1)}})
	}
	assert.Len(t, many.times, maxValues)
	assert.NotContains(t, many.times, "x", "the one written longest ago is forgotten")
	assert.Equal(t, maxValues, many.held)

	loud := newTally(Rule{Steps: []Step{{ImportanceSuspicious, MaxStepCount, 86400}}, CountBy: "ip"})
	for v := range maxTimes/MaxStepCount + 1 {
		for i := range MaxStepCount {
			loud.add(t0.Add(time.Duration(v)*time.Hour+time.Duration(i)*time.Millisecond), []Field{{"ip", strings.Repeat("x", v+1)}})
		}
	}
	assert.Equal(t, maxTimes, loud.held)
	loud.add(t0.Add(23*time.Hour), []Field{{"ip", "xx"}})
	assert.Len(t, loud.times["xx"], MaxStepCount, "no more than a step counts")
}

func TestARuleSaysWhatIsWrongWithIt(t *testing.T) {
	step := Step{ImportanceWarning, 5, 60}
	for name, r := range map[string]Rule{
		"an unknown mark":       {Mark: "loud"},
		"important with a step": {Mark: MarkImportant, Steps: []Step{step}},
		"a long field":          {CountBy: strings.Repeat("x", maxFieldName+1)},
		"an unknown step":       {Steps: []Step{{"loud", 5, 60}}},
		"a step back":           {Steps: []Step{step, {ImportanceSuspicious, 9, 60}}},
		"no entries":            {Steps: []Step{{ImportanceWarning, 0, 60}}},
		"too many entries":      {Steps: []Step{{ImportanceWarning, MaxStepCount + 1, 60}}},
		"no time":               {Steps: []Step{{ImportanceWarning, 5, 0}}},
		"too much time":         {Steps: []Step{{ImportanceWarning, 5, 86401}}},
	} {
		assert.Error(t, r.Check(), name)
	}
	assert.NoError(t, codeRule.Check())
	assert.NoError(t, Rule{}.Check())
}

func TestASharedRuleHoldsBeforeTheServiceWritesItsPattern(t *testing.T) {
	first := ordinary()
	lines(first, 0, 1, byUser("ann"))
	shared := codeRule
	shared.Shared = true
	shape := rule(t, first, "login code is wrong", shared).Shape()
	all := []SharedRule{{Shape: shape, Rule: shared}, {Lead: "failed", Words: []string{"failed", "to", "reach", wild}, Rule: shared}}

	d := ordinary()
	write(d, 0, 2, "failed to reach redis")
	write(d, time.Minute, 2, "failed to reach kafka")
	write(d, time.Minute, 1, "failed to load config")
	assert.True(t, d.Share(all))
	assert.False(t, d.Share(all), "nothing is left to change")
	require.Len(t, d.Patterns(), 2, "what nobody wrote is not listed, and the patterns it covers are one")
	p := named(t, d, "failed to reach <*>")
	assert.Equal(t, 4, p.Count())
	assert.Equal(t, t0, p.First())
	assert.Equal(t, "failed to reach redis", p.Sample())

	lines(d, time.Hour, 3, byUser("bob"))
	code := named(t, d, "login code is wrong")
	assert.Equal(t, t0.Add(time.Hour), code.First())
	assert.Equal(t, ImportanceSuspicious, importance(d, code, time.Hour+time.Minute))

	assert.True(t, d.Share(all[1:]))
	assert.Equal(t, Rule{}, code.Rule(), "a rule shared no more is taken away")
}

func TestARuleOfItsOwnOutranksASharedOne(t *testing.T) {
	d := ordinary()
	lines(d, 0, 1, byUser("ann"))
	p := rule(t, d, "login code is wrong", Rule{Mark: MarkImportant})
	assert.Nil(t, p.Reached(), "it has no step to come to")
	shared := codeRule
	shared.Shared = true
	assert.False(t, d.Share([]SharedRule{{Shape: p.Shape(), Rule: shared}}))
	assert.Equal(t, MarkImportant, p.Rule().Mark)

	assert.False(t, d.SetRule(99, codeRule))
	d.miner.n = maxPatterns
	assert.False(t, d.Share([]SharedRule{{Lead: "full", Words: []string{"full"}, Rule: shared}}), "there is no room for it")
}

func TestFieldsOfAnEntry(t *testing.T) {
	for name, c := range map[string]struct {
		line string
		want []Field
	}{
		"json": {
			`{"level":"warn","time":"now","msg":"no","service":"auth","user":{"id":42,"vip":true,"a":{"b":{"c":1}}},"clientIP":"10.0.0.7"}`,
			[]Field{{"clientIP", "10.0.0.7"}, {"user.id", "42"}, {"ip", "10.0.0.7"}, {"service", "auth"}},
		},
		"logfmt": {`level=warn msg="no luck" try=3 user="ann lee" user=bob`, []Field{{"user", "ann lee"}, {"try", "3"}}},
		"plain":  {"WARN no luck for ann@example.com from 10.0.0.7:5000", []Field{{"ip", "10.0.0.7"}, {"email", "ann@example.com"}}},
		"none":   {"WARN no luck", nil},
		"long":   {`{"level":"warn","msg":"no","user":"` + strings.Repeat("x", maxFieldValue+1) + `"}`, nil},
	} {
		assert.Equal(t, c.want, fieldsOf(c.line), name)
	}
	assert.Len(t, fieldsOf("level=warn "+strings.Repeat("a", 1)+"=1 "+manyFields()), maxFields)
}

func manyFields() string {
	var b strings.Builder
	for i := range maxFields {
		b.WriteString(strings.Repeat("b", i+1) + "=1 ")
	}
	return b.String()
}
