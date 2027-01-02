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
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restart is d after a restart: its state through JSON and back.
func restart(t *testing.T, d *Detector) *Detector {
	t.Helper()
	b, err := json.Marshal(d.State())
	require.NoError(t, err)
	var s State
	require.NoError(t, json.Unmarshal(b, &s))
	back, err := Restore(d.cfg, s)
	require.NoError(t, err)
	return back
}

func TestARestartForgetsNothing(t *testing.T) {
	d := usualDay(10)
	for _, s := range []string{"ann", "bob", "cid"} {
		write(d, time.Hour, 1, "user "+s+" was refused")
	}
	write(d, day, 60, "failed to reach redis")
	write(d, day+time.Hour, 5, "disk is full")
	require.True(t, mark(d, named(t, d, "disk is full").ID(), MarkImportant))

	back := restart(t, d)
	assert.Equal(t, d.State(), back.State())
	now := t0.Add(day + time.Hour + time.Minute)
	require.Len(t, back.Signs(now), 1)
	assert.Equal(t, MarkImportant, back.Signs(now)[0].Pattern.Rule().Mark)

	before := len(back.Patterns())
	write(back, day+2*time.Hour, 5, "user dan was refused")
	assert.Len(t, back.Patterns(), before, "a folded pattern still matches")
	write(back, day+3*time.Hour, 5, "mail is stuck")
	assert.Greater(t, named(t, back, "mail is stuck").ID(), named(t, back, "disk is full").ID(), "no id twice")

	write(back, day+4*time.Hour, 60, "failed to reach redis")
	signs := back.Signs(t0.Add(day + 4*time.Hour + time.Minute))
	require.Len(t, signs, 1)
	assert.Equal(t, 13, signs[0].Usual, "the burst before the restart is no part of the norm")
}

func TestStateHoldsNoMoreThanTheNormReachesBack(t *testing.T) {
	d := usualDay(1)
	write(d, 20*day, 1, "failed to reach redis")
	s := d.State()
	assert.Len(t, s.Errors, keepMinutes)
	assert.Equal(t, t0.Add(20*day+time.Minute-keep), s.Start)
	assert.Equal(t, 1, s.Errors[len(s.Errors)-1])
}

func TestASampleIsCut(t *testing.T) {
	d := New(DefaultConfig, t0)
	write(d, 0, 1, strings.Repeat("long ", 1000))
	assert.Len(t, d.Patterns()[0].Sample(), maxSample)
}

func TestRestoreRefusesABrokenState(t *testing.T) {
	for name, s := range map[string]State{
		"minutes past the end": {Errors: []int{1}, Odd: [][2]int{{0, 2}}},
		"no words":             {Patterns: []PatternState{{ID: 1}}},
		"a rule not its own":   {Patterns: []PatternState{{ID: 1, Words: []string{"lost"}, Mark: "loud"}}},
		"too many words":       {Patterns: []PatternState{{ID: 1, Words: make([]string, maxTokens+1)}}},
	} {
		_, err := Restore(DefaultConfig, s)
		assert.Error(t, err, name)
	}
}
