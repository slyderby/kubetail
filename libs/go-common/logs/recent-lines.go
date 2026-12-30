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

// maxStampLag is how much older than the line before it a line's timestamp can
// be. Stdout and stderr are stamped before they are written to one log.
const maxStampLag = time.Second

// recentLines holds the last lines sent from a container's log, to tell a line
// that is read again from a new one.
type recentLines struct {
	newest time.Time
	since  time.Time // lines stamped before it are no longer held
	lines  []recentLine
}

type recentLine struct {
	timestamp time.Time
	message   string
}

// add holds a line that was sent, and drops those stamped more than window
// before the newest.
func (l *recentLines) add(record LogRecord, window time.Duration) {
	l.lines = append(l.lines, recentLine{record.Timestamp, record.Message})

	if record.Timestamp.After(l.newest) {
		l.newest = record.Timestamp
	}
	if since := l.newest.Add(-window); since.After(l.since) {
		l.since = since
	}
	for l.lines[0].timestamp.Before(l.since) {
		l.lines = l.lines[1:]
	}
}

// take reports whether a line was already sent. It matches each line sent once,
// since a container can log a message twice with one timestamp.
func (l *recentLines) take(record LogRecord) bool {
	if record.Timestamp.After(l.newest) {
		// A log is read in the order it was written, so once a line is newer by
		// more than the lag, the rest are new too
		if record.Timestamp.Sub(l.newest) > maxStampLag {
			*l = recentLines{}
		}
		return false
	}

	if record.Timestamp.Before(l.since) {
		return true
	}

	for i, line := range slices.Backward(l.lines) {
		if line.timestamp.Equal(record.Timestamp) && line.message == record.Message {
			l.lines = slices.Delete(l.lines, i, i+1)
			return true
		}
	}
	return false
}
