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

func TestRecentLines_Take(t *testing.T) {
	newRecent := func() *recentLines {
		recent := &recentLines{}
		for _, record := range []LogRecord{
			followRecord(0, "dropped"),
			followRecord(2*time.Second, "same"),
			followRecord(2*time.Second, "same"),
			followRecord(3*time.Second, "newest"),
			followRecord(3*time.Second-time.Microsecond, "out of order"),
		} {
			recent.add(record, time.Second)
		}
		return recent
	}

	t.Run("each line sent is taken once", func(t *testing.T) {
		recent := newRecent()
		same := followRecord(2*time.Second, "same")
		assert.True(t, recent.take(same))
		assert.True(t, recent.take(same))
		assert.False(t, recent.take(same))
		assert.True(t, recent.take(followRecord(3*time.Second, "newest")))
		assert.True(t, recent.take(followRecord(3*time.Second-time.Microsecond, "out of order")))
	})

	t.Run("a line is new unless both its timestamp and its message match", func(t *testing.T) {
		recent := newRecent()
		assert.False(t, recent.take(followRecord(3*time.Second, "new")))
		assert.False(t, recent.take(followRecord(3*time.Second-time.Microsecond, "newest")))
	})

	t.Run("a line from before the window is new", func(t *testing.T) {
		recent := newRecent()
		assert.Len(t, recent.lines, 4)
		assert.False(t, recent.take(followRecord(0, "dropped")))
	})

	t.Run("a newer line within the lag can come before the lines sent", func(t *testing.T) {
		recent := newRecent()
		assert.False(t, recent.take(followRecord(3*time.Second+maxStampLag, "newer")))
		assert.True(t, recent.take(followRecord(3*time.Second, "newest")))
	})

	t.Run("every line after a much newer one is new", func(t *testing.T) {
		recent := newRecent()
		assert.False(t, recent.take(followRecord(4*time.Second+maxStampLag, "newer")))
		assert.False(t, recent.take(followRecord(3*time.Second, "newest")))
	})
}
