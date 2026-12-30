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
	"context"
	"math"
	"sync/atomic"
	"time"
)

// joinTail is how many of a log's last lines are read first to find a followed
// line. One that was just logged is among them.
const joinTail = 100

// joinPast forwards a container's followed records to futureCh, except those that
// are not after the past. The new ones that arrive while the past is read go to
// the forwarder together, to be sorted.
func (s *stream) joinPast(source *atomic.Pointer[LogSource], opts FetcherOptions, followed <-chan LogRecord) {
	ctx := s.rootCtx

	var early []LogRecord
	for isPastSent := false; !isPastSent; {
		select {
		case <-ctx.Done():
			return
		case <-s.pastSent:
			isPastSent = true
		case record, ok := <-followed:
			if !ok {
				followed = nil // wait for the past alone
				continue
			}
			early = append(early, record)
		}
	}

	join := pastJoin{
		past:       s.pastEnds[newContainerKey(*source.Load())],
		source:     source,
		opts:       opts,
		tails:      []int64{joinTail, s.resumeTail, 0},
		logFetcher: s.logFetcher,
	}

	var fresh []LogRecord
	for _, record := range early {
		if join.isNew(ctx, record) {
			fresh = append(fresh, record)
		}
	}
	select {
	case <-ctx.Done():
		return
	case s.joinedCh <- fresh:
	case <-s.joinsClosed:
		for _, record := range fresh {
			sendRecord(ctx, s.futureCh, record)
		}
	}

	if followed == nil {
		return
	}
	for record := range followed {
		if join.isNew(ctx, record) {
			sendRecord(ctx, s.futureCh, record)
		}
	}
}

// pastJoin finds the new lines of one container's follow. The follow is opened
// before the past is read, so it can start with lines that the past had or that
// a tail left out. Only a line's place in the log tells whether it is old, not
// its timestamp or the time it arrives.
type pastJoin struct {
	past   recentLines // the last lines of the past that the follow can still have
	source *atomic.Pointer[LogSource]
	opts   FetcherOptions
	tails  []int64 // how many of the last lines to search, 0 for the whole log

	logFetcher LogFetcher
}

// isNew reports whether the next followed line comes after the past.
func (j *pastJoin) isNew(ctx context.Context, record LogRecord) bool {
	if len(j.past.lines) == 0 {
		return true
	}
	if j.past.take(record) {
		return false
	}

	isOld := false
	for _, tailLines := range j.tails {
		found, err := j.search(ctx, record, tailLines)
		if err != nil {
			break // an extra line is better than a lost one
		}

		switch {
		case found.isAfterPast:
			j.past = recentLines{}
			return true
		case found.record && found.pastEnd:
			j.past = found.between
			return false
		case found.record:
			j.tails = nil // the past ended before the lines searched
			return true
		}

		// Lines after the past's end are among those searched if the end is
		isOld = isOld || found.pastEnd
		if tailLines == 0 && !isOld {
			j.tails = nil // the end was rotated away, so no search can find it
		}
	}
	return !isOld
}

// searchResult is what the searched lines have of a followed record and of the
// past's last line.
type searchResult struct {
	record      bool
	pastEnd     bool
	isAfterPast bool        // the record comes after the past's last line
	between     recentLines // the lines after the record, up to the past's last one
}

// search looks for a followed record among the last lines of the log.
func (j *pastJoin) search(ctx context.Context, record LogRecord, tailLines int64) (searchResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	opts := j.opts
	opts.FollowFrom = FollowFromNoop
	opts.StopTime = time.Time{}
	opts.TailLines = tailLines

	lines, err := j.logFetcher.StreamForward(ctx, *j.source.Load(), opts)
	if err != nil {
		return searchResult{}, err
	}

	var found searchResult
	pastEnd := j.past.lines[len(j.past.lines)-1]
	for line := range lines {
		if line.err != nil {
			return searchResult{}, line.err
		}

		if newRecentLine(line).equal(newRecentLine(record)) {
			found.record = true
			found.isAfterPast = found.pastEnd
			found.between = recentLines{}
		} else if found.record && !found.pastEnd {
			found.between.add(line, math.MaxInt)
		}
		found.pastEnd = found.pastEnd || newRecentLine(line).equal(pastEnd)
	}
	return found, nil
}
