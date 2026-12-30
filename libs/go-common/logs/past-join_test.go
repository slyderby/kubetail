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
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// overlapLog is a container's log that has all its lines by the time the past is
// read. Its follow starts at the first line and delivers what the test sends to
// conn.
type overlapLog struct {
	past    []LogRecord // the lines logged before the past was read
	lines   []LogRecord // the lines logged by the time of any later read
	conn    chan LogRecord
	readErr error // of a later read

	readable <-chan struct{} // if set, a later read waits until it is closed

	mu    sync.Mutex
	reads []int64 // the TailLines of each later read
}

func (l *overlapLog) StreamForward(_ context.Context, _ LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	if opts.FollowFrom != FollowFromNoop {
		return l.conn, nil
	}

	if l.readable != nil {
		<-l.readable
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads = append(l.reads, opts.TailLines)
	if l.readErr != nil {
		return nil, l.readErr
	}
	first := 0
	if opts.TailLines > 0 {
		first = max(0, len(l.lines)-int(opts.TailLines))
	}
	return closedConn(l.lines[first:]...), nil
}

// StreamBackward reads the past. It takes a second of fake time, so that what is
// in conn by then arrives meanwhile.
func (l *overlapLog) StreamBackward(context.Context, LogSource, FetcherOptions) (<-chan LogRecord, error) {
	ch := make(chan LogRecord, len(l.past))
	time.AfterFunc(time.Second, func() {
		defer close(ch)
		for _, record := range slices.Backward(l.past) {
			ch <- record
		}
	})
	return ch, nil
}

// The follow can deliver the lines that the tail had, or left out, at any time
// after the tail was sent. Neither the delay nor the lines' timestamps tell that
// they are old: only their place in the log does.
func TestStreamFollow_JoinsTailAndLateFollow(t *testing.T) {
	record := func(source LogSource, offset time.Duration, message string) LogRecord {
		record := followRecord(offset, message)
		record.Source = source
		return record
	}

	clocks := []struct {
		name string
		step time.Duration
	}{
		{"the clock goes on", time.Second},
		{"the clock is set back before each line", -time.Second},
	}
	tails := []struct {
		name     string
		tail     int64
		wantPast []string
	}{
		{"the tail has all of the overlap", 4, []string{"a1", "a2", "a3", "b1"}},
		{"the tail has some of the overlap", 2, []string{"a3", "b1"}},
		{"the tail has none of the container's lines", 1, []string{"b1"}},
	}

	for _, clock := range clocks {
		for _, tail := range tails {
			for _, delay := range []time.Duration{0, 2 * time.Second, 2 * time.Minute} {
				t.Run(fmt.Sprintf("%s, %s, a line each %v", clock.name, tail.name, delay), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						a1 := record(followSourceA, 1*clock.step, "a1")
						a2 := record(followSourceA, 2*clock.step, "a2")
						a3 := record(followSourceA, 3*clock.step, "a3")
						a4 := record(followSourceA, 4*clock.step, "a4")
						b1 := record(followSourceB, time.Minute, "b1")
						logA := &overlapLog{past: []LogRecord{a1, a2, a3}, lines: []LogRecord{a1, a2, a3, a4}, conn: make(chan LogRecord)}
						logB := &overlapLog{past: []LogRecord{b1}, lines: []LogRecord{b1}}

						stream := newFollowStream(t, fetcherBySource{followSourceA: logA, followSourceB: logB}, &runningState, followSourceA, followSourceB)
						stream.mode, stream.maxNum = streamModeTail, tail.tail
						require.NoError(t, stream.Start(t.Context()))
						assert.ElementsMatch(t, tail.wantPast, nextMessages(t, stream, len(tail.wantPast)))

						go func() {
							for _, record := range []LogRecord{a1, a2, a3, a4} {
								time.Sleep(delay) // in fake time
								logA.conn <- record
							}
						}()
						assert.Equal(t, "a4", (<-stream.Records()).Message)
					})
				})
			}
		}
	}
}

func TestStreamFollow_KeepsLinesOfContainerThatFinishedBeforePastWasRead(t *testing.T) {
	last := followRecord(0, "last")
	last.Source = followSourceA

	synctest.Test(t, func(t *testing.T) {
		past := make(chan LogRecord)
		fetcher := &pastFetcher{&scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return closedConn(last), nil }}, past}
		stream := newFollowStream(t, fetcher, &terminatedState, followSourceA)
		require.NoError(t, stream.Start(t.Context()))
		time.Sleep(time.Minute) // in fake time, until the follow has ended
		synctest.Wait()

		close(past)
		assert.Equal(t, []string{"last"}, nextMessages(t, stream, 1))
		waitForFollowers(t, stream)
	})
}

// A container whose log can't be read now must not hold up the others.
func TestStreamFollow_SlowJoinLeavesOtherContainersStreaming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pastA, newA := followRecord(0, "past a"), followRecord(time.Second, "new a")
		pastB, newB := followRecord(0, "past b"), followRecord(2*time.Second, "new b")
		pastA.Source, newA.Source = followSourceA, followSourceA
		pastB.Source, newB.Source = followSourceB, followSourceB

		release := make(chan struct{})
		logA := &overlapLog{past: []LogRecord{pastA}, lines: []LogRecord{pastA, newA}, conn: make(chan LogRecord, 1), readable: release}
		logB := &overlapLog{past: []LogRecord{pastB}, lines: []LogRecord{pastB, newB}, conn: make(chan LogRecord, 1)}
		logA.conn <- newA
		logB.conn <- newB

		stream := newFollowStream(t, fetcherBySource{followSourceA: logA, followSourceB: logB}, &runningState, followSourceA, followSourceB)
		stream.mode, stream.maxNum = streamModeTail, 10
		require.NoError(t, stream.Start(t.Context()))
		assert.ElementsMatch(t, []string{"past a", "past b"}, nextMessages(t, stream, 2))

		assert.Equal(t, []string{"new b"}, nextMessages(t, stream, 1))
		close(release)
		assert.Equal(t, []string{"new a"}, nextMessages(t, stream, 1))
	})
}

func TestStreamFollow_CloseEndsSlowJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		past, next := followRecord(0, "past"), followRecord(time.Second, "next")
		past.Source, next.Source = followSourceA, followSourceA
		release := make(chan struct{})
		log := &overlapLog{past: []LogRecord{past}, conn: make(chan LogRecord, 1), readable: release}
		log.conn <- next

		stream := newFollowStream(t, log, &runningState, followSourceA)
		stream.mode, stream.maxNum = streamModeTail, 10
		require.NoError(t, stream.Start(t.Context()))
		assert.Equal(t, []string{"past"}, nextMessages(t, stream, 1))
		synctest.Wait() // until the log is read to find the next line

		// The forwarder waits for the line and ends first
		stream.Close()
		assert.Empty(t, drainRecords(t, stream.Records()))
		close(release)
		waitForFollowers(t, stream)
	})
}

func TestPastJoin(t *testing.T) {
	// A log of 300 lines, each stamped before the last one
	lines := []LogRecord{}
	for i := range 300 {
		lines = append(lines, followRecord(-time.Duration(i)*time.Second, fmt.Sprint(i)))
	}

	// newJoin returns a join for a past that ended with the lines given
	newJoin := func(log *overlapLog, past ...LogRecord) *pastJoin {
		source := &atomic.Pointer[LogSource]{}
		source.Store(&followSourceA)
		join := &pastJoin{source: source, tails: []int64{joinTail, 200, 0}, logFetcher: log}
		for _, line := range past {
			join.past.add(line, maxPastLines)
		}
		return join
	}

	t.Run("without a past each line is new", func(t *testing.T) {
		log := &overlapLog{lines: lines}
		assert.True(t, newJoin(log).isNew(t.Context(), lines[0]))
		assert.Empty(t, log.reads)
	})

	t.Run("one read finds the first new line", func(t *testing.T) {
		log := &overlapLog{lines: lines}
		join := newJoin(log, lines[10])
		assert.True(t, join.isNew(t.Context(), lines[298]))
		assert.True(t, join.isNew(t.Context(), lines[299]))
		assert.Equal(t, []int64{joinTail}, log.reads)
	})

	t.Run("a repeated line is old even if the past's end is not found", func(t *testing.T) {
		log := &overlapLog{lines: lines}
		join := newJoin(log, lines[299], followRecord(time.Hour, "half-written"))
		assert.True(t, join.isNew(t.Context(), lines[298]))
		assert.False(t, join.isNew(t.Context(), lines[299]))
		assert.Equal(t, []int64{joinTail}, log.reads)
	})

	t.Run("one search finds the rest of the old lines", func(t *testing.T) {
		log := &overlapLog{lines: lines}
		join := newJoin(log, lines[250])
		for _, line := range lines[150:251] {
			assert.False(t, join.isNew(t.Context(), line), line.Message)
		}
		assert.Equal(t, []int64{joinTail, 200}, log.reads)
		assert.True(t, join.isNew(t.Context(), lines[251]))
		assert.Equal(t, []int64{joinTail, 200}, log.reads)
	})

	t.Run("a line that was rotated away is old if the past's end was not", func(t *testing.T) {
		log := &overlapLog{lines: lines}
		join := newJoin(log, lines[250])
		assert.False(t, join.isNew(t.Context(), followRecord(time.Hour, "rotated away")))
		assert.Equal(t, []int64{joinTail, 200, 0}, log.reads)
	})

	t.Run("each line is new if the past's end was rotated away", func(t *testing.T) {
		had := followRecord(time.Hour, "in the past")
		log := &overlapLog{lines: lines}
		join := newJoin(log, had, followRecord(time.Hour, "past's end"))
		assert.True(t, join.isNew(t.Context(), followRecord(time.Hour, "rotated away")))
		assert.True(t, join.isNew(t.Context(), followRecord(time.Hour, "rotated away too")))
		assert.False(t, join.isNew(t.Context(), had))
		assert.Equal(t, []int64{joinTail, 200, 0}, log.reads)
	})

	t.Run("a line equal to one before the past's end is new if it is after it too", func(t *testing.T) {
		same := followRecord(0, "same")
		log := &overlapLog{lines: []LogRecord{same, lines[1], same}}
		assert.True(t, newJoin(log, lines[1]).isNew(t.Context(), same))
	})

	t.Run("a line is new if the log can't be read", func(t *testing.T) {
		for _, log := range []*overlapLog{
			{readErr: io.ErrUnexpectedEOF},
			{lines: []LogRecord{lines[0], {err: io.ErrUnexpectedEOF}}},
		} {
			join := newJoin(log, lines[1], lines[2])
			assert.True(t, join.isNew(t.Context(), lines[0]))
			assert.False(t, join.isNew(t.Context(), lines[1]), "the past had it")
		}
	})
}
