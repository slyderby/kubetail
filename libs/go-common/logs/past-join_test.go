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

func TestPastJoin(t *testing.T) {
	record := func(source LogSource, offset time.Duration, message string) LogRecord {
		record := followRecord(offset, message)
		record.Source = source
		return record
	}
	left := record(followSourceA, 1*time.Second, "left out of the past")
	last := record(followSourceA, 2*time.Second, "last of the past")
	next := record(followSourceA, 3*time.Second, "next")
	otherLeft := record(followSourceB, 1*time.Second, "left out of b's past")
	otherLast := record(followSourceB, 2*time.Second, "last of b's past")

	newJoin := func() *pastJoin {
		join := &pastJoin{ends: map[containerKey]*recentLines{}}
		for _, r := range []LogRecord{last, otherLast} {
			end := &recentLines{}
			end.add(r, maxPastLines)
			join.ends[newContainerKey(r.Source)] = end
		}
		return join
	}

	t.Run("a line before one of the past is old", func(t *testing.T) {
		join := newJoin()
		assert.Empty(t, join.next(left))
		assert.Empty(t, join.next(last))
		assert.Empty(t, join.held)
		assert.Equal(t, []LogRecord{left}, join.next(left), "the past has ended")
	})

	t.Run("a line before a newer one is new", func(t *testing.T) {
		join := newJoin()
		assert.Empty(t, join.next(left))
		assert.Equal(t, []LogRecord{left, next}, join.next(next))
	})

	t.Run("containers don't affect each other", func(t *testing.T) {
		join := newJoin()
		assert.Empty(t, join.next(left))
		assert.Empty(t, join.next(otherLeft))
		assert.Empty(t, join.next(otherLast))
		assert.Equal(t, []LogRecord{left}, join.release())
		assert.Empty(t, join.held)
	})

	t.Run("a container without a past has new lines only", func(t *testing.T) {
		join := &pastJoin{}
		assert.Equal(t, []LogRecord{left}, join.next(left))
	})
}
