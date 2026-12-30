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

// pastJoin tells which followed lines are new. The follow is opened before the
// past is read, so it can start with lines that are as old as the past.
type pastJoin struct {
	ends map[containerKey]*recentLines // the last lines of the past
	held []LogRecord                   // followed lines that can be older than those
}

// isRepeat reports whether the past had a followed line.
func (j *pastJoin) isRepeat(record LogRecord) bool {
	end, exists := j.ends[newContainerKey(record.Source)]
	return exists && end.take(record)
}

// next takes the next followed line and returns the lines that are now known to
// be new. A line with an old timestamp is one that a tail left out if a line of
// the past comes after it, and a new one if a newer line does.
func (j *pastJoin) next(record LogRecord) []LogRecord {
	key := newContainerKey(record.Source)
	if j.isRepeat(record) {
		j.takeHeld(key)
		return nil
	}

	end, exists := j.ends[key]
	if exists && len(end.lines) > 0 && !record.Timestamp.After(end.newest) {
		j.held = append(j.held, record)
		return nil
	}
	return append(j.takeHeld(key), record)
}

// release returns all the lines held, as new ones.
func (j *pastJoin) release() []LogRecord {
	held := j.held
	j.held = nil
	return held
}

// takeHeld removes a container's lines from those held and returns them.
func (j *pastJoin) takeHeld(key containerKey) []LogRecord {
	var taken, rest []LogRecord
	for _, record := range j.held {
		if newContainerKey(record.Source) == key {
			taken = append(taken, record)
		} else {
			rest = append(rest, record)
		}
	}
	j.held = rest
	return taken
}
