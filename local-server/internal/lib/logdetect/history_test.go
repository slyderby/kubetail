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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAShapeFindsItsEntriesInTheLog(t *testing.T) {
	for name, c := range map[string]struct {
		line, grep string
	}{
		"json":      {byUser("ann"), `login\s+code\s+is\s+wrong`},
		"an error":  {`{"level":"error","msg":"payment failed","error":"bank timed out"}`, `payment\s+failed`},
		"masked":    {"ERROR order 42 of user-9f8e7d6c5b is lost for good", `is\s+lost\s+for\s+good`},
		"all vary":  {"10.0.0.1 2026-12-30T12:00:00Z", ``},
		"exception": {"ERROR lost", `ERROR\s+lost`},
	} {
		var a Assembler
		a.Add(t0, c.line)
		if name == "exception" {
			a.Add(t0, "java.io.IOException: gone")
		}
		e, _ := a.Flush()
		shape := Shape{Words: tokens(e.Text)}
		assert.Equal(t, c.grep, shape.Grep(), name)
		assert.Regexp(t, regexp.MustCompile(shape.Grep()), c.line, name)
		_, ok := shape.Read(t0, c.line)
		assert.True(t, ok, name)
		_, ok = shape.Read(t0, "ERROR something else entirely went on here")
		assert.False(t, ok, name)
	}
	past, _ := Shape{Words: strings.Fields("login code is wrong")}.Read(t0, byUser("ann"))
	assert.Equal(t, Past{At: t0, Fields: []Field{{"user_id", "ann"}}}, past)
}

// pastOf is n entries of user a second apart from at.
func pastOf(at time.Duration, n int, user string) []Past {
	var out []Past
	for i := range n {
		out = append(out, Past{At: t0.Add(at + time.Duration(i)*time.Second), Fields: []Field{{"user_id", user}}})
	}
	return out
}

func TestAReplayCountsTheSurges(t *testing.T) {
	past := pastOf(-time.Minute, 1, "ann") // before the stretch
	past = append(past, pastOf(time.Hour, 3, "ann")...)
	past = append(past, pastOf(5*time.Hour, 9, "ann")...)
	past = append(past, pastOf(23*time.Hour+59*time.Minute, 5, "bob")...)
	past = append(past, pastOf(25*time.Hour, 1, "ann")...) // after it
	got := codeRule.Replay(past, t0, t0.Add(day), 24)
	assert.Equal(t, map[Importance]int{ImportanceSuspicious: 1, ImportanceWarning: 1, ImportanceImportant: 1}, got.Surges)
	assert.Equal(t, Bar{3, ImportanceSuspicious}, got.Bars[1])
	assert.Equal(t, Bar{9, ImportanceImportant}, got.Bars[5])
	assert.Equal(t, Bar{5, ImportanceWarning}, got.Bars[23])
	assert.Equal(t, Bar{}, got.Bars[2])
	require.NotNil(t, got.Last)
	assert.Equal(t, ImportanceWarning, got.Last.Importance)

	none := Rule{}.Replay(past, t0, t0.Add(day), 24)
	assert.Equal(t, 9, none.Bars[5].Count)
	assert.Empty(t, none.Surges)
	assert.Nil(t, none.Last)
}

func TestTheUsualIsNoSurge(t *testing.T) {
	steps, perMinute := UsualSteps(nil, "")
	assert.Equal(t, []Step{{ImportanceSuspicious, 5, 60}, {ImportanceWarning, 20, 300}, {ImportanceImportant, 50, 900}}, steps)
	assert.Zero(t, perMinute)
	require.NoError(t, Rule{Steps: steps}.Check())

	var past []Past
	for h := range 23 {
		past = append(past, pastOf(time.Duration(h)*time.Hour, 2, "ann")...)
		past = append(past, pastOf(time.Duration(h)*time.Hour, 2, "bob")...)
	}
	past = append(past, pastOf(23*time.Hour, 55, "ann")...)
	_, perMinute = UsualSteps(past, "")
	assert.Equal(t, 4, perMinute, "the surge is left out")
	steps, perMinute = UsualSteps(past, "user_id")
	assert.Equal(t, 2, perMinute)
	assert.Equal(t, 6, steps[0].Count)
}

func TestACountIsRoundedToOneAPersonWouldPick(t *testing.T) {
	for n, want := range map[int]int{0: 0, 7: 7, 10: 10, 12: 15, 100: 100, 131: 150, 1201: 1500} {
		assert.Equal(t, want, roundUp(n), n)
	}
}
