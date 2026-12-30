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

package logs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func newRecentLines(records ...LogRecord) *recentLines {
	recent := &recentLines{}
	for _, record := range records {
		recent.add(record, 4)
	}
	return recent
}

func TestRecentLines_Take(t *testing.T) {
	same := followRecord(0, "same")
	last := followRecord(time.Second, "last")
	early := followRecord(-time.Hour, "stamped before last")

	t.Run("each line sent is taken once", func(t *testing.T) {
		recent := newRecentLines(same, same, last, early)
		assert.True(t, recent.take(same))
		assert.True(t, recent.take(same))
		assert.False(t, recent.take(same))
		assert.True(t, recent.take(last))
		assert.True(t, recent.take(early))
	})

	t.Run("a line is new unless both its timestamp and its message match", func(t *testing.T) {
		recent := newRecentLines(same, last)
		assert.False(t, recent.take(followRecord(time.Second, "new")))
		assert.False(t, recent.take(followRecord(0, "last")))
		assert.False(t, recent.take(followRecord(time.Minute, "last")))
		assert.True(t, recent.take(last))
	})

	t.Run("the lines before a repeat are dropped", func(t *testing.T) {
		recent := newRecentLines(same, last)
		assert.True(t, recent.take(last))
		assert.False(t, recent.take(same))
	})
}

func TestRecentLines_Add(t *testing.T) {
	recent := newRecentLines(
		followRecord(time.Hour, "first"),
		followRecord(1, "1"), followRecord(2, "2"), followRecord(3, "3"), followRecord(4, "4"),
	)
	assert.Len(t, recent.lines, 4)
	assert.Equal(t, "1", recent.lines[0].message)
}
