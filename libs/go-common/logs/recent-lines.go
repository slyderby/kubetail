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
	"slices"
	"time"
)

// recentLines keeps the last lines sent from a container's log, to tell a line
// that is read again from a new one.
type recentLines struct {
	newest time.Time
	lines  []recentLine
}

type recentLine struct {
	timestamp time.Time
	message   string
}

func newRecentLine(record LogRecord) recentLine {
	return recentLine{record.Timestamp, record.Message}
}

func (l recentLine) equal(other recentLine) bool {
	return l.timestamp.Equal(other.timestamp) && l.message == other.message
}

// add keeps a line that was sent, and drops the first ones if there are more
// than limit.
func (l *recentLines) add(record LogRecord, limit int) {
	l.lines = append(l.lines, newRecentLine(record))
	l.lines = l.lines[max(0, len(l.lines)-limit):]

	if record.Timestamp.After(l.newest) {
		l.newest = record.Timestamp
	}
}

// index returns the position of the first line kept that has the record's
// timestamp and message, or -1.
func (l *recentLines) index(record LogRecord) int {
	if record.Timestamp.After(l.newest) {
		return -1
	}
	return slices.IndexFunc(l.lines, newRecentLine(record).equal)
}

// take reports whether a line that is read again was already sent, and drops it
// with the lines sent before it: a log is read in the order it was written, so
// they won't come after it.
func (l *recentLines) take(record LogRecord) bool {
	i := l.index(record)
	if i < 0 {
		return false
	}
	l.lines = l.lines[i+1:]
	return true
}
