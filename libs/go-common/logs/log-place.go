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
	"strings"
	"time"
)

// maxPlaceLines is how many lines mark a place in a log. One line can be equal
// to another one elsewhere, but hardly this many in a row.
const maxPlaceLines = 5

// logLine is what tells a container's log lines apart.
type logLine struct {
	timestamp time.Time
	message   string
}

func newLogLine(record LogRecord) logLine {
	return logLine{record.Timestamp, record.Message}
}

func (l logLine) equal(other logLine) bool {
	return l.timestamp.Equal(other.timestamp) && l.message == other.message
}

// logPlace is a place in a container's log, marked by the last lines before it.
// It is found by their order alone: a line logged after it can be stamped before
// them, or be equal to one of them.
type logPlace struct {
	lines []logLine // oldest first
}

// advance moves the place past the next line of the log.
func (p *logPlace) advance(record LogRecord) {
	p.lines = append(p.lines, newLogLine(record))
	p.lines = p.lines[max(0, len(p.lines)-maxPlaceLines):]
}

// isUnique reports whether the place is known by enough lines to be told from any
// later one. If not, only a search from before it is sure to find it first.
func (p *logPlace) isUnique() bool {
	return len(p.lines) == maxPlaceLines
}

// placeFinder looks for a place in a log's lines, given to it in order.
type placeFinder struct {
	place []logLine
	read  []logLine // the last lines given, as many as the place has at most
}

// isAt reports whether the place is found at the next line of the log. If isCut,
// the place's last line had been read before it was written to its end, and
// record is the whole line.
func (f *placeFinder) isAt(record LogRecord) (isFound, isCut bool) {
	f.read = append(f.read, newLogLine(record))
	f.read = f.read[max(0, len(f.read)-len(f.place)):]

	last := len(f.place) - 1
	if len(f.read) <= last || !slices.EqualFunc(f.read[:last], f.place[:last], logLine.equal) {
		return false, false
	}

	line, placeLine := f.read[last], f.place[last]
	isFound = line.timestamp.Equal(placeLine.timestamp) && strings.HasPrefix(line.message, placeLine.message)
	return isFound, isFound && line.message != placeLine.message
}
