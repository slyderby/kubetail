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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestLogPlace_AdvanceKeepsLastLines(t *testing.T) {
	var place logPlace
	for i := range maxPlaceLines + 2 {
		place.advance(followRecord(0, fmt.Sprint(i)))
	}

	assert.Len(t, place.lines, maxPlaceLines)
	assert.Equal(t, "2", place.lines[0].message)
}

func TestPlaceFinder(t *testing.T) {
	at := func(second int, message string) LogRecord {
		return followRecord(time.Duration(second)*time.Second, message)
	}

	tests := []struct {
		name    string
		place   []LogRecord
		log     []LogRecord
		wantAt  int // the line it is found at, -1 for none
		wantCut bool
	}{
		{"at the first line", []LogRecord{at(1, "a")}, []LogRecord{at(1, "a"), at(2, "b")}, 0, false},
		{"after other lines", []LogRecord{at(2, "b"), at(3, "c")}, []LogRecord{at(1, "a"), at(2, "b"), at(3, "c")}, 2, false},
		{"after a line equal to its last", []LogRecord{at(1, "a"), at(2, "b")}, []LogRecord{at(2, "b"), at(1, "a"), at(2, "b")}, 2, false},
		{"in lines stamped backward", []LogRecord{at(3, "a"), at(2, "b")}, []LogRecord{at(4, "z"), at(3, "a"), at(2, "b")}, 2, false},
		{"at the whole line that was cut short", []LogRecord{at(1, "a"), at(2, "b")}, []LogRecord{at(1, "a"), at(2, "bcd")}, 1, true},
		{"not with one line missing", []LogRecord{at(1, "a"), at(2, "b"), at(3, "c")}, []LogRecord{at(1, "a"), at(3, "c")}, -1, false},
		{"not with another timestamp", []LogRecord{at(1, "a")}, []LogRecord{at(2, "a")}, -1, false},
		{"not with another message", []LogRecord{at(1, "a")}, []LogRecord{at(1, "b")}, -1, false},
		{"not before the place is complete", []LogRecord{at(1, "a"), at(2, "b")}, []LogRecord{at(2, "b")}, -1, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var place logPlace
			for _, record := range tt.place {
				place.advance(record)
			}

			finder := placeFinder{place: place.lines}
			gotAt, gotCut := -1, false
			for i, record := range tt.log {
				isFound, isCut := finder.isAt(record)
				if isFound {
					gotAt, gotCut = i, isCut
					break
				}
			}
			assert.Equal(t, tt.wantAt, gotAt)
			assert.Equal(t, tt.wantCut, gotCut)
		})
	}
}
