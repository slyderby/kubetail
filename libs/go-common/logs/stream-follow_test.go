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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	set "github.com/deckarep/golang-set/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	k8shelpersmock "github.com/kubetail-org/kubetail/libs/go-common/k8shelpers/mock"
)

var (
	followSourceA = LogSource{Namespace: "ns", PodName: "pod-a", ContainerName: "app", ContainerID: "containerd://a"}
	followSourceB = LogSource{Namespace: "ns", PodName: "pod-b", ContainerName: "app", ContainerID: "containerd://b"}

	runningState    = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	terminatedState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
)

// followRecord returns a record logged offset into a fixed second.
func followRecord(offset time.Duration, message string) LogRecord {
	return LogRecord{Timestamp: time.Date(2025, 3, 13, 11, 46, 1, 0, time.UTC).Add(offset), Message: message}
}

// connEnd is how a fake log connection ends once it has sent its records.
type connEnd int

const (
	connStaysOpen connEnd = iota
	connCloses
	connBreaks
)

// logConn is a fake API server's answer to one follow request.
type logConn struct {
	records []LogRecord
	end     connEnd
}

// fakeLogServer is an HTTP/2 API server that answers a pod's nth follow request
// with its nth logConn. A read of the last lines has the same records as the last
// follow request, and any other read is empty.
type fakeLogServer struct {
	conns map[string][]logConn // by pod name

	mu       sync.Mutex
	requests map[string][]url.Values
}

func (f *fakeLogServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	isFollow := query.Get("follow") == "true"
	if !isFollow && !query.Has("tailLines") {
		return
	}

	// The path is /api/v1/namespaces/<namespace>/pods/<pod>/log
	pod := strings.Split(r.URL.Path, "/")[6]

	f.mu.Lock()
	if isFollow {
		f.requests[pod] = append(f.requests[pod], query)
	}
	n := len(f.requests[pod])
	f.mu.Unlock()

	if n > len(f.conns[pod]) {
		http.Error(w, "unexpected follow request", http.StatusInternalServerError)
		return
	}

	conn := f.conns[pod][n-1]
	for _, record := range conn.records {
		fmt.Fprintf(w, "%s %s\n", record.Timestamp.Format(time.RFC3339Nano), record.Message)
	}
	w.(http.Flusher).Flush()
	if !isFollow {
		return
	}

	switch conn.end {
	case connStaysOpen:
		<-r.Context().Done()
	case connBreaks:
		panic(http.ErrAbortHandler)
	}
}

func (f *fakeLogServer) followRequests(pod string) []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[pod]
}

// newFakeLogServer returns the server and a KubeLogFetcher that reads from it.
func newFakeLogServer(t *testing.T, conns map[string][]logConn) (*fakeLogServer, *KubeLogFetcher) {
	t.Helper()

	f := &fakeLogServer{conns: conns, requests: map[string][]url.Values{}}
	server := httptest.NewUnstartedServer(f)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	clientset, err := kubernetes.NewForConfig(&rest.Config{
		Host:     server.URL,
		Insecure: true,
	})
	require.NoError(t, err)

	return f, NewKubeLogFetcher(clientset)
}

// scriptedFetcher answers follow requests with follow, which is given the
// number of the request, from 1. A read of the last lines has lastLines, and any
// other read is empty.
type scriptedFetcher struct {
	follow    func(n int) (<-chan LogRecord, error)
	lastLines []LogRecord

	mu   sync.Mutex
	opts []FetcherOptions
}

func (f *scriptedFetcher) StreamForward(_ context.Context, _ LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	if opts.FollowFrom == FollowFromNoop {
		if opts.TailLines > 0 {
			return closedConn(f.lastLines...), nil
		}
		return closedConn(), nil
	}

	f.mu.Lock()
	f.opts = append(f.opts, opts)
	n := len(f.opts)
	f.mu.Unlock()

	return f.follow(n)
}

func (f *scriptedFetcher) StreamBackward(context.Context, LogSource, FetcherOptions) (<-chan LogRecord, error) {
	return closedConn(), nil
}

func (f *scriptedFetcher) followOpts() []FetcherOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opts
}

// openConn returns a connection that stays open after its records.
func openConn(records ...LogRecord) <-chan LogRecord {
	ch := make(chan LogRecord, len(records))
	for _, record := range records {
		ch <- record
	}
	return ch
}

// closedConn returns a connection that closes cleanly after its records.
func closedConn(records ...LogRecord) <-chan LogRecord {
	return newForwardChannel(records, time.Time{}, time.Time{})
}

// brokenConn returns a connection that ends with err after its records.
func brokenConn(err error, records ...LogRecord) <-chan LogRecord {
	return closedConn(append(records, LogRecord{err: err})...)
}

// newFollowStream returns a stream that follows the given sources, whose
// containers are all in the given state, or gone if it is nil.
func newFollowStream(t *testing.T, fetcher LogFetcher, state *corev1.ContainerState, sources ...LogSource) *stream {
	t.Helper()

	cm := &k8shelpersmock.MockConnectionManager{}
	cm.On("GetDefaultNamespace", mock.Anything).Return("default")

	sw := &mockSourceWatcher{}
	sw.On("Start", mock.Anything).Return(nil)
	sw.On("Set").Return(set.NewSet(sources...))
	if state != nil {
		sw.On("ContainerState", mock.Anything).Return(*state, true)
	}

	stream, err := NewStream(t.Context(), cm, nil, WithAll(), WithFollow(true), WithLogFetcher(fetcher))
	require.NoError(t, err)
	t.Cleanup(stream.Close)

	stream.sw = sw
	stream.followBackoff = wait.Backoff{Duration: time.Millisecond}
	return stream
}

// nextMessages reads n records and returns their messages.
func nextMessages(t *testing.T, stream *stream, n int) []string {
	t.Helper()

	messages := []string{}
	timeout := time.After(10 * time.Second)
	for len(messages) < n {
		select {
		case record, ok := <-stream.Records():
			require.True(t, ok, "stream ended after %q: %v", messages, stream.Err())
			messages = append(messages, record.Message)
		case <-timeout:
			require.Fail(t, "timed out waiting for a record", "got %q", messages)
		}
	}
	return messages
}

// waitForFollowers waits until no goroutine follows a source.
func waitForFollowers(t *testing.T, stream *stream) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		stream.futureWG.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.Fail(t, "a source is still followed")
	}
}

func TestStreamFollow_ResumesWhenConnectionEnds(t *testing.T) {
	before := followRecord(50*time.Millisecond, "logged before the follow")
	first := followRecord(100*time.Millisecond, "first")
	second := followRecord(200*time.Millisecond, "second")
	early := followRecord(-time.Hour, "stamped long before second")
	missed := followRecord(300*time.Millisecond, "missed")
	live := followRecord(2*time.Second, "live")

	tests := []struct {
		name string
		end  connEnd
	}{
		{"connection closes", connCloses},
		{"connection breaks", connBreaks},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, fetcher := newFakeLogServer(t, map[string][]logConn{
				"pod-a": {
					{records: []LogRecord{first, second}, end: tt.end},
					{records: []LogRecord{before, first, second, early, missed, live}},
				},
			})

			stream := newFollowStream(t, fetcher, &runningState, followSourceA)
			require.NoError(t, stream.Start(t.Context()))

			// In any order: the stream sorts what arrives right after the past
			assert.ElementsMatch(t, []string{"first", "second", early.Message, "missed", "live"}, nextMessages(t, stream, 5))
			assert.NoError(t, stream.Err())

			requests := server.followRequests("pod-a")
			require.Len(t, requests, 2)
			assert.Equal(t, "100", requests[0].Get("tailLines"))
			assert.False(t, requests[1].Has("tailLines"), "two lines are too few to search the last ones for")
			assert.False(t, requests[1].Has("sinceTime"))
		})
	}
}

func TestStreamFollow_BrokenConnectionLeavesOtherContainersStreaming(t *testing.T) {
	breakA := make(chan LogRecord, 1)
	connB := make(chan LogRecord)

	fetcherA := &scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
		if n == 1 {
			return breakA, nil
		}
		return nil, syscall.ECONNREFUSED
	}}
	fetcherB := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return connB, nil }}

	stream := newFollowStream(t, fetcherBySource{followSourceA: fetcherA, followSourceB: fetcherB}, &runningState, followSourceA, followSourceB)
	require.NoError(t, stream.Start(t.Context()))

	breakA <- LogRecord{err: io.ErrUnexpectedEOF}
	require.Eventually(t, func() bool { return len(fetcherA.followOpts()) > 2 }, 10*time.Second, time.Millisecond)

	connB <- followRecord(0, "b is still followed")
	assert.Equal(t, []string{"b is still followed"}, nextMessages(t, stream, 1))
	assert.NoError(t, stream.Err())
}

// fetcherBySource gives each source a LogFetcher of its own.
type fetcherBySource map[LogSource]LogFetcher

func (f fetcherBySource) StreamForward(ctx context.Context, source LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	return f[source].StreamForward(ctx, source, opts)
}

func (f fetcherBySource) StreamBackward(ctx context.Context, source LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	return f[source].StreamBackward(ctx, source, opts)
}

func TestStreamFollow_ResumesQuietContainerFromPastEnd(t *testing.T) {
	inA := func(offset time.Duration, message string) LogRecord {
		record := followRecord(offset, message)
		record.Source = followSourceA
		return record
	}
	last := inA(0, "last of the past")
	next := inA(-time.Hour, "logged while disconnected, stamped before the last")
	inB := followRecord(time.Second, "in another container")
	inB.Source = followSourceB

	// The first connection to pod-a is lost before it sends a line
	quiet := func(lastLines ...LogRecord) *scriptedFetcher {
		return &scriptedFetcher{lastLines: lastLines, follow: func(n int) (<-chan LogRecord, error) {
			if n == 1 {
				return closedConn(), nil
			}
			return openConn(append(lastLines, next)...), nil
		}}
	}

	t.Run("after its last line", func(t *testing.T) {
		fetcher := &pastFetcher{quiet(last), closedConn(last)}
		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		require.NoError(t, stream.Start(t.Context()))
		assert.Equal(t, []string{last.Message, next.Message}, nextMessages(t, stream, 2))
	})

	t.Run("after its last line, which the tail left out", func(t *testing.T) {
		fetcherA := &pastFetcher{quiet(last), closedConn(last)}
		fetcherB := &pastFetcher{&scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return openConn(), nil }}, closedConn(inB)}
		stream := newFollowStream(t, fetcherBySource{followSourceA: fetcherA, followSourceB: fetcherB}, &runningState, followSourceA, followSourceB)
		stream.mode, stream.maxNum = streamModeTail, 1
		require.NoError(t, stream.Start(t.Context()))
		assert.Equal(t, []string{inB.Message, next.Message}, nextMessages(t, stream, 2))
	})

	t.Run("from the time asked for if the past had no line", func(t *testing.T) {
		fetcher := quiet()
		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		stream.sinceTime = next.Timestamp
		require.NoError(t, stream.Start(t.Context()))
		assert.Equal(t, []string{next.Message}, nextMessages(t, stream, 1))

		opts := fetcher.followOpts()
		require.Len(t, opts, 2)
		assert.Equal(t, FollowFromDefault, opts[1].FollowFrom)
		assert.Equal(t, stream.sinceTime, opts[1].StartTime)
		assert.Zero(t, opts[1].TailLines)
	})
}

// growingLog is a container's log that is written while it is read. It answers
// as the kubelet does: a read ends where the log ends, and a follow goes on.
// Opening it takes a while, so that lines are written meanwhile.
type growingLog struct {
	lines     []LogRecord
	written   []time.Time
	lifetimes []time.Duration // of the first follow connections, the next stays open
	latency   time.Duration   // of each line that a follow sends
	badReads  int             // how many reads after the past one break halfway, the last as it opens
	rotated   int             // how many of the first lines are gone once the past was read

	followTails []int64 // the TailLines of each follow
	openFollows atomic.Int32
	maxFollows  int32 // the most follows that were open at once
	pastLen     int
}

// newGrowingLog returns a log with a line each 40ms, from a second before now.
// Every fifth line is stamped an hour early, and the node's clock is set back a
// minute halfway. skew is how far that clock is ahead at first.
func newGrowingLog(skew time.Duration, lifetimes []time.Duration) *growingLog {
	l := &growingLog{lifetimes: lifetimes}
	for i := range 100 {
		if i == 50 {
			skew -= time.Minute
		}
		written := time.Now().Add(-time.Second + time.Duration(i)*40*time.Millisecond)
		stamped := written.Add(skew)
		if i%5 == 4 {
			stamped = stamped.Add(-time.Hour)
		}
		l.written = append(l.written, written)
		l.lines = append(l.lines, LogRecord{Timestamp: stamped, Message: fmt.Sprint("line ", i), Source: followSourceA})
	}
	return l
}

// add writes a line after d, stamped as record is.
func (l *growingLog) add(d time.Duration, record LogRecord) {
	record.Source = followSourceA
	l.lines = append(l.lines, record)
	l.written = append(l.written, time.Now().Add(d))
}

// selects reports whether opts select a line, but for its place in the log.
func (l *growingLog) selects(opts FetcherOptions, line LogRecord) bool {
	return !line.Timestamp.Before(opts.StartTime) && (opts.GrepRegex == nil || opts.GrepRegex.MatchString(line.Message))
}

func (l *growingLog) open() (length int) {
	time.Sleep(100 * time.Millisecond) // in fake time
	for length < len(l.lines) && !l.written[length].After(time.Now()) {
		length++
	}
	return length
}

func (l *growingLog) StreamForward(ctx context.Context, _ LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	length := l.open()
	pos := 0
	if l.pastLen > 0 {
		pos = l.rotated
	}
	if opts.TailLines > 0 {
		pos = max(pos, length-int(opts.TailLines))
	}

	if opts.FollowFrom == FollowFromNoop {
		isPast := l.pastLen == 0
		if isPast {
			l.pastLen = length
		}
		var lines []LogRecord
		for _, line := range l.lines[pos:length] {
			if l.selects(opts, line) {
				lines = append(lines, line)
			}
		}
		if !isPast && l.badReads > 0 {
			l.badReads--
			if l.badReads == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return brokenConn(io.ErrUnexpectedEOF, lines[:len(lines)/2]...), nil
		}
		return closedConn(lines...), nil
	}

	var end <-chan time.Time
	if n := len(l.followTails); n < len(l.lifetimes) {
		end = time.After(l.lifetimes[n])
	}
	l.followTails = append(l.followTails, opts.TailLines)
	l.maxFollows = max(l.maxFollows, l.openFollows.Add(1))

	ch := make(chan LogRecord)
	go func() {
		defer close(ch)
		defer l.openFollows.Add(-1)
		for ; pos < len(l.lines); pos++ {
			select {
			case <-time.After(time.Until(l.written[pos]) + l.latency):
			case <-end:
				return
			case <-ctx.Done():
				return
			}
			if !l.selects(opts, l.lines[pos]) {
				continue
			}
			select {
			case ch <- l.lines[pos]:
			case <-end:
				return
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-end:
		case <-ctx.Done():
		}
	}()
	return ch, nil
}

func (l *growingLog) StreamBackward(_ context.Context, _ LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	l.pastLen = l.open()
	var past []LogRecord
	for _, line := range slices.Backward(l.lines[:l.pastLen]) {
		if l.selects(opts, line) {
			past = append(past, line)
		}
	}
	return closedConn(past...), nil
}

func TestStreamFollow_SendsEachLineOfGrowingLogOnce(t *testing.T) {
	connections := []struct {
		name      string
		lifetimes []time.Duration
		badReads  int
	}{
		{name: "stays open"},
		{name: "is lost before a line", lifetimes: []time.Duration{0}},
		{name: "is lost after a few lines", lifetimes: []time.Duration{time.Second}},
		{name: "is lost again and again", lifetimes: []time.Duration{0, 0, 500 * time.Millisecond, 0, 700 * time.Millisecond}},
		{name: "is lost, and then reads break", lifetimes: []time.Duration{time.Second, 0, 0}, badReads: 2},
	}
	modes := []struct {
		name string
		mode streamMode
		tail int
	}{
		{"all", streamModeAll, 0},
		{"tail", streamModeTail, 10},
	}
	resumeTails := []int64{defaultResumeTail, 3} // more and fewer lines than are missed

	for _, conn := range connections {
		for _, mode := range modes {
			for _, resumeTail := range resumeTails {
				for _, skew := range []time.Duration{0, -time.Hour, time.Hour} {
					name := fmt.Sprintf("%s, connection %s, resume tail %d, node clock off by %v", mode.name, conn.name, resumeTail, skew)
					t.Run(name, func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							log := newGrowingLog(skew, conn.lifetimes)
							log.badReads = conn.badReads
							stream := newFollowStream(t, log, &runningState, followSourceA)
							stream.mode, stream.maxNum = mode.mode, int64(mode.tail)
							stream.resumeTail = resumeTail
							require.NoError(t, stream.Start(t.Context()))

							first := 0
							if mode.mode == streamModeTail {
								first = log.pastLen - mode.tail
							}
							want := []string{}
							for _, line := range log.lines[first:] {
								want = append(want, line.Message)
							}
							assert.ElementsMatch(t, want, nextMessages(t, stream, len(want)))
							assert.EqualValues(t, 1, log.maxFollows, "a follow stayed open beside the next one")
						})
					})
				}
			}
		}
	}
}

// messagesUntilQuiet reads records until none has come for a day of fake time.
func messagesUntilQuiet(stream *stream) []string {
	messages := []string{}
	for {
		select {
		case record, ok := <-stream.Records():
			if !ok {
				return messages
			}
			messages = append(messages, record.Message)
		case <-time.After(24 * time.Hour):
			return messages
		}
	}
}

// Lines can be equal, in both timestamp and message, and a follow can deliver
// them at any time. Only their order in the log tells the old from the new.
func TestStreamFollow_ContinuesAfterPastWhenLinesAreEqual(t *testing.T) {
	const (
		beforeFollow = 50 * time.Millisecond // the first follow opens after 100ms
		beforePast   = 150 * time.Millisecond
		afterPast    = 250 * time.Millisecond // the past is read after 200ms
	)
	a, b, c := followRecord(0, "a"), followRecord(0, "b"), followRecord(0, "c")

	manyBetween := []LogRecord{a}
	for i := range 2 * followTail {
		manyBetween = append(manyBetween, followRecord(0, fmt.Sprint(i)))
	}
	manyBetween = append(manyBetween, b)

	logs := []struct {
		name                                string
		beforeFollow, beforePast, afterPast []LogRecord
	}{
		{"a new line equals one that the tail left out", nil, []LogRecord{a, b}, []LogRecord{a}},
		{"a new line equals one that the tail left out, many lines before", nil, manyBetween, []LogRecord{a}},
		{"the first new line equals one of the past", []LogRecord{a, b}, nil, []LogRecord{a, c}},
		{"the first new line equals the last of the past", []LogRecord{a, b}, nil, []LogRecord{b, c}},
		{"the past's last line equals one before it", nil, []LogRecord{b, a, b}, []LogRecord{c}},
		{"the lines are all equal", []LogRecord{a}, []LogRecord{a, a}, []LogRecord{a, a}},
		{"there is no past", nil, nil, []LogRecord{a, a, b}},
	}

	for _, log := range logs {
		for _, tail := range []int{1, 2, 1000} {
			for _, latency := range []time.Duration{0, 150 * time.Millisecond, 2 * time.Minute} {
				t.Run(fmt.Sprintf("%s, tail %d, a line each %v", log.name, tail, latency), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						fetcher := &growingLog{latency: latency}
						for _, line := range log.beforeFollow {
							fetcher.add(beforeFollow, line)
						}
						for _, line := range log.beforePast {
							fetcher.add(beforePast, line)
						}
						for _, line := range log.afterPast {
							fetcher.add(afterPast, line)
						}
						stream := newFollowStream(t, fetcher, &runningState, followSourceA)
						stream.mode, stream.maxNum = streamModeTail, int64(tail)
						require.NoError(t, stream.Start(t.Context()))

						past := slices.Concat(log.beforeFollow, log.beforePast)
						want := slices.Concat(past[max(0, len(past)-tail):], log.afterPast)
						assert.Equal(t, recordMessages(want), messagesUntilQuiet(stream))
					})
				})
			}
		}
	}
}

func TestStreamFollow_ContinuesAfterLineCutShort(t *testing.T) {
	// The past was read while its last line was being written
	one, cut, two, three := followRecord(0, "one"), followRecord(0, "tw"), followRecord(0, "two"), followRecord(0, "three")
	one.Source, cut.Source = followSourceA, followSourceA
	fetcher := &pastFetcher{&scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
		return openConn(one, two, three), nil
	}}, closedConn(one, cut)}

	stream := newFollowStream(t, fetcher, &runningState, followSourceA)
	require.NoError(t, stream.Start(t.Context()))
	assert.Equal(t, []string{"one", "tw", "two", "three"}, nextMessages(t, stream, 4))
}

// The first follow starts too late to have the past's last line if the grep
// leaves out all the lines since.
func TestStreamFollow_ContinuesAfterPastFarBackInGrep(t *testing.T) {
	for _, tail := range []int64{1, 10} {
		t.Run(fmt.Sprint("tail ", tail), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := &growingLog{}
				log.add(0, followRecord(0, "match 1"))
				log.add(0, followRecord(0, "match 2"))
				for range 2 * followTail {
					log.add(0, followRecord(0, "other"))
				}
				log.add(time.Minute, followRecord(0, "match 1"))
				log.add(time.Hour, followRecord(0, "match 3"))

				stream := newFollowStream(t, log, &runningState, followSourceA)
				stream.mode, stream.maxNum = streamModeTail, tail
				stream.grepRegex = regexp.MustCompile("match")
				require.NoError(t, stream.Start(t.Context()))

				want := []string{"match 1", "match 2", "match 1", "match 3"}
				assert.Equal(t, want[max(0, 2-tail):], messagesUntilQuiet(stream))
			})
		})
	}
}

// A container without a line since the time asked for has old lines all the same,
// and its clock can be set back to before that time.
func TestStreamFollow_ContinuesWithoutPastSinceTime(t *testing.T) {
	const since = 0
	for _, tt := range []struct {
		name     string
		badReads int
	}{
		{"its log can be read", 0},
		{"its log can't be read at first", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := &growingLog{badReads: tt.badReads}
				log.add(0, followRecord(since-2*time.Hour, "old"))
				log.add(0, followRecord(since-time.Hour, "old too"))
				log.add(250*time.Millisecond, followRecord(since+time.Second, "new"))
				log.add(time.Minute, followRecord(since-time.Hour, "new, after the clock was set back"))

				stream := newFollowStream(t, log, &runningState, followSourceA)
				stream.sinceTime = followRecord(since, "").Timestamp
				require.NoError(t, stream.Start(t.Context()))
				assert.Equal(t, []string{"new", "new, after the clock was set back"}, messagesUntilQuiet(stream))
				assert.EqualValues(t, 1, log.maxFollows, "a follow stayed open beside the next one")
			})
		})
	}
}

// The log is rotated between the last two lines sent, so the place after them
// can't be found. A repeated line is better than a lost one.
func TestStreamFollow_LosesNoLineIfRotationCutThePlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &growingLog{lifetimes: []time.Duration{time.Minute}, rotated: 2}
		for i, d := range []time.Duration{0, time.Second, 2 * time.Second, time.Hour} {
			log.add(d, followRecord(0, fmt.Sprint(i)))
		}

		stream := newFollowStream(t, log, &runningState, followSourceA)
		require.NoError(t, stream.Start(t.Context()))
		assert.Equal(t, []string{"0", "1", "2", "2", "3"}, messagesUntilQuiet(stream))
	})
}

func TestStreamFollow_ResumesAfterFirstConnectionBrokeBeforePlace(t *testing.T) {
	past, next := followRecord(0, "past"), followRecord(0, "next")
	past.Source = followSourceA
	fetcher := &pastFetcher{&scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
		if n == 1 {
			return brokenConn(io.ErrUnexpectedEOF), nil
		}
		return openConn(past, next), nil
	}}, closedConn(past)}

	stream := newFollowStream(t, fetcher, &runningState, followSourceA)
	require.NoError(t, stream.Start(t.Context()))
	assert.Equal(t, []string{"past", "next"}, nextMessages(t, stream, 2))
	assert.Len(t, fetcher.followOpts(), 2)
}

func TestStreamFollow_CloseEndsSearchForPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		past := followRecord(0, "past")
		past.Source = followSourceA
		fetcher := &pastFetcher{&scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return openConn(), nil }}, closedConn(past)}
		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		require.NoError(t, stream.Start(t.Context()))
		assert.Equal(t, []string{"past"}, nextMessages(t, stream, 1))
		synctest.Wait()

		stream.Close()
		waitForFollowers(t, stream)
		assert.Len(t, fetcher.followOpts(), 1)
	})
}

// A whole log can be large, so it is read again only if its last lines don't
// have the ones already sent.
func TestStreamFollow_ReadsWholeLogOnlyIfNeeded(t *testing.T) {
	for _, tt := range []struct {
		name       string
		resumeTail int64
		want       []int64
	}{
		{"the last lines have them", 50, []int64{followTail, 50}},
		{"more lines were missed", 1, []int64{followTail, 1, 0}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := newGrowingLog(0, []time.Duration{time.Second})
				stream := newFollowStream(t, log, &runningState, followSourceA)
				stream.resumeTail = tt.resumeTail
				require.NoError(t, stream.Start(t.Context()))
				nextMessages(t, stream, len(log.lines))

				assert.Equal(t, tt.want, log.followTails)
			})
		})
	}
}

func TestStreamFollow_KeepsLineLoggedWhileFirstConnectionOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var line LogRecord
		fetcher := &scriptedFetcher{}
		fetcher.follow = func(n int) (<-chan LogRecord, error) {
			if n == 1 {
				// Opening takes two seconds, and the line is logged halfway
				time.Sleep(time.Second)
				line = LogRecord{Timestamp: time.Now(), Message: "logged while opening"}
				time.Sleep(time.Second)
				return closedConn(), nil
			}
			startTime := fetcher.followOpts()[n-1].StartTime
			return newForwardChannel([]LogRecord{line}, startTime, time.Time{}), nil
		}

		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		require.NoError(t, stream.Start(t.Context()))
		time.AfterFunc(time.Minute, stream.rootCtxCancel) // ends Records if the line is lost

		record := <-stream.Records()
		assert.Equal(t, "logged while opening", record.Message)
	})
}

func TestStreamFollow_KeepsEveryRecordOfOpenConnection(t *testing.T) {
	stderr := followRecord(time.Millisecond-time.Microsecond, "stderr, stamped before stdout but written after")
	fetcher := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
		return openConn(followRecord(0, "same"), followRecord(0, "same"), followRecord(time.Millisecond, "stdout"), stderr), nil
	}}

	stream := newFollowStream(t, fetcher, &runningState)
	require.NoError(t, stream.Start(t.Context()))
	stream.handleSourceAdd(followSourceA)

	// In any order: the stream sorts what arrives before it has read past records
	assert.ElementsMatch(t, []string{"same", "same", "stdout", stderr.Message}, nextMessages(t, stream, 4))
}

func TestStreamFollow_SkipsEachReplayedRecordOnce(t *testing.T) {
	same := followRecord(0, "same")
	fetcher := &scriptedFetcher{lastLines: []LogRecord{same}, follow: func(n int) (<-chan LogRecord, error) {
		if n == 1 {
			return closedConn(same, same), nil
		}
		return openConn(same, same, same, followRecord(time.Second, "next")), nil
	}}

	stream := newFollowStream(t, fetcher, &runningState)
	require.NoError(t, stream.Start(t.Context()))
	stream.handleSourceAdd(followSourceA)

	assert.Equal(t, []string{"same", "same", "same", "next"}, nextMessages(t, stream, 4))
}

// The log was rotated while disconnected, so it has none of the lines sent and
// all of it is new.
func TestStreamFollow_KeepsEachLineOfRotatedLog(t *testing.T) {
	early := followRecord(-time.Hour, "stamped before first")
	next := followRecord(time.Second, "next")
	fetcher := &scriptedFetcher{lastLines: []LogRecord{early, next}, follow: func(n int) (<-chan LogRecord, error) {
		if n == 1 {
			return brokenConn(io.ErrUnexpectedEOF, followRecord(0, "first")), nil
		}
		return openConn(early, next), nil
	}}

	stream := newFollowStream(t, fetcher, &runningState, followSourceA)
	require.NoError(t, stream.Start(t.Context()))
	assert.Equal(t, []string{"first", early.Message, "next"}, nextMessages(t, stream, 3))
}

func TestStreamFollow_LeavesFinishedContainerClosed(t *testing.T) {
	fetcher := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
		return closedConn(followRecord(0, "last")), nil
	}}

	stream := newFollowStream(t, fetcher, &terminatedState, followSourceA)
	require.NoError(t, stream.Start(t.Context()))

	assert.Equal(t, []string{"last"}, nextMessages(t, stream, 1))
	waitForFollowers(t, stream)
	assert.Len(t, fetcher.followOpts(), 1)
	assert.NoError(t, stream.Err())
}

func TestStreamFollow_ReadsRestOfContainerThatFinishedWhileDisconnected(t *testing.T) {
	first := followRecord(0, "first")
	fetcher := &scriptedFetcher{lastLines: []LogRecord{first}, follow: func(n int) (<-chan LogRecord, error) {
		if n == 1 {
			return brokenConn(io.ErrUnexpectedEOF, first), nil
		}
		return closedConn(first, followRecord(time.Second, "last")), nil
	}}

	stream := newFollowStream(t, fetcher, &terminatedState, followSourceA)
	require.NoError(t, stream.Start(t.Context()))

	assert.Equal(t, []string{"first", "last"}, nextMessages(t, stream, 2))
	waitForFollowers(t, stream)
	assert.Len(t, fetcher.followOpts(), 2)
	assert.NoError(t, stream.Err())
}

func TestStreamFollow_StopsWhenContainerIsGone(t *testing.T) {
	fetcher := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
		return brokenConn(io.ErrUnexpectedEOF), nil
	}}

	stream := newFollowStream(t, fetcher, nil, followSourceA)
	require.NoError(t, stream.Start(t.Context()))

	waitForFollowers(t, stream)
	assert.Len(t, fetcher.followOpts(), 1)
	assert.NoError(t, stream.Err())
}

func TestStreamFollow_PermanentErrorEndsStream(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods/log"}, "pod-a", errors.New("denied"))
	fetcher := &scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
		if n == 1 {
			return closedConn(), nil
		}
		return nil, forbidden
	}}

	stream := newFollowStream(t, fetcher, &runningState, followSourceA)
	require.NoError(t, stream.Start(t.Context()))

	assert.Empty(t, drainRecords(t, stream.Records()))
	assert.Equal(t, forbidden, stream.Err())
}

func TestStreamFollow_RetriesAddedSourceThatFailedToOpen(t *testing.T) {
	fetcher := &scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
		if n == 1 {
			return nil, syscall.ECONNREFUSED
		}
		return openConn(followRecord(0, "first")), nil
	}}

	stream := newFollowStream(t, fetcher, &runningState)
	require.NoError(t, stream.Start(t.Context()))
	stream.handleSourceAdd(followSourceA)

	assert.Equal(t, []string{"first"}, nextMessages(t, stream, 1))
	assert.NoError(t, stream.Err())
}

func TestStreamFollow_CloseEndsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fetcher := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return closedConn(), nil }}

		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		stream.followBackoff = wait.Backoff{Duration: time.Hour}
		require.NoError(t, stream.Start(t.Context()))
		synctest.Wait() // until the follower waits to retry

		stream.Close()
		waitForFollowers(t, stream)
		assert.Len(t, fetcher.followOpts(), 1)
	})
}

func TestStreamFollow_CloseEndsWaitForPast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The follow is lost before the past has been read
		fetcher := &pastFetcher{&scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
			return closedConn(), nil
		}}, openConn()}
		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		require.NoError(t, stream.Start(t.Context()))

		time.Sleep(time.Minute) // in fake time, longer than the backoff
		synctest.Wait()
		assert.Len(t, fetcher.followOpts(), 1)

		stream.Close()
		waitForFollowers(t, stream)
		assert.Len(t, fetcher.followOpts(), 1)
	})
}

func TestStreamFollow_CloseEndsTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fetcher := &pastFetcher{&scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
			return openConn(), nil
		}}, openConn()}
		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		stream.mode = streamModeTail
		require.NoError(t, stream.Start(t.Context()))
		synctest.Wait() // until the tail waits for a record

		stream.Close()
		assert.Empty(t, drainRecords(t, stream.Records()))
		synctest.Wait() // until the tail has ended
		assert.Empty(t, stream.pastEnds)
	})
}

// noPastFetcher follows logs but fails to open a past one.
type noPastFetcher struct {
	*scriptedFetcher
	err error
}

func (f *noPastFetcher) StreamForward(ctx context.Context, source LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	if opts.FollowFrom == FollowFromNoop {
		return nil, f.err
	}
	return f.scriptedFetcher.StreamForward(ctx, source, opts)
}

func (f *noPastFetcher) StreamBackward(context.Context, LogSource, FetcherOptions) (<-chan LogRecord, error) {
	return nil, f.err
}

func TestStreamFollow_EndsWhenPastFailsToOpen(t *testing.T) {
	for name, mode := range map[string]streamMode{"all": streamModeAll, "tail": streamModeTail} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fetcher := &noPastFetcher{&scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
					return openConn(), nil
				}}, errors.New("no past")}
				stream := newFollowStream(t, fetcher, &runningState, followSourceA)
				stream.mode = mode

				require.ErrorIs(t, stream.Start(t.Context()), fetcher.err)
				assert.Len(t, fetcher.followOpts(), 1)
				waitForFollowers(t, stream)
			})
		})
	}
}

func TestStreamFollow_EndsWhenFollowFailsToOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fetcherA := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return openConn(), nil }}
		fetcherB := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return nil, io.ErrUnexpectedEOF }}
		stream := newFollowStream(t, fetcherBySource{followSourceA: fetcherA, followSourceB: fetcherB}, &runningState, followSourceA, followSourceB)

		assert.ErrorIs(t, stream.Start(t.Context()), io.ErrUnexpectedEOF)
		waitForFollowers(t, stream)
	})
}

func TestStreamFollow_CloseEndsBlockedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fetcher := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
			return openConn(followRecord(0, "first"), followRecord(1, "second")), nil
		}}

		stream := newFollowStream(t, fetcher, &runningState)
		require.NoError(t, stream.Start(t.Context()))
		time.Sleep(time.Minute) // in fake time, until events are sent as they come
		stream.handleSourceAdd(followSourceA)
		synctest.Wait() // until nobody takes the second record

		stream.Close()
		waitForFollowers(t, stream)
	})
}

func TestStreamFollow_BacksOffUntilRecordArrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts []time.Time
		done := make(chan struct{})
		back := followRecord(0, "back")
		fetcher := &scriptedFetcher{lastLines: []LogRecord{back}, follow: func(n int) (<-chan LogRecord, error) {
			attempts = append(attempts, time.Now())
			switch n {
			case 7:
				return closedConn(back), nil
			case 8:
				close(done)
				return openConn(), nil
			default:
				return nil, syscall.ECONNREFUSED
			}
		}}

		stream := newFollowStream(t, fetcher, &runningState)
		stream.followBackoff = defaultFollowBackoff
		stream.followBackoff.Jitter = 0
		require.NoError(t, stream.Start(t.Context()))
		stream.handleSourceAdd(followSourceA)
		assert.Equal(t, "back", (<-stream.Records()).Message)
		<-done

		var delays []time.Duration
		for i := 1; i < len(attempts); i++ {
			delays = append(delays, attempts[i].Sub(attempts[i-1])/time.Second)
		}
		assert.Equal(t, []time.Duration{1, 2, 4, 8, 10, 10, 1}, delays)
	})
}

func TestStreamFollow_StopsAtUntilTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := make(chan LogRecord)
		fetcher := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) { return conn, nil }}

		stream := newFollowStream(t, fetcher, &runningState, followSourceA)
		stream.untilTime = time.Now().Add(time.Minute)
		require.NoError(t, stream.Start(t.Context()))

		time.AfterFunc(2*time.Minute, func() { close(conn) })
		stream.futureWG.Wait()
		assert.Len(t, fetcher.followOpts(), 1)
	})
}

func TestIsPermanentError(t *testing.T) {
	pods := schema.GroupResource{Resource: "pods"}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"forbidden", apierrors.NewForbidden(pods, "pod-a", errors.New("denied")), true},
		{"unauthorized", apierrors.NewUnauthorized("token expired"), true},
		{"agent denies permission", status.Error(codes.PermissionDenied, ""), true},
		{"agent rejects the identity", status.Error(codes.Unauthenticated, ""), true},
		{"agent rejects the grep pattern", status.Error(codes.InvalidArgument, ""), true},
		{"agent lacks the method", status.Error(codes.Unimplemented, ""), true},
		{"container is waiting to start", apierrors.NewBadRequest("container is waiting to start"), false},
		{"apiserver is overloaded", apierrors.NewTooManyRequests("retry later", 1), false},
		{"agent restarts", status.Error(codes.Unavailable, ""), false},
		{"agent has no log file", status.Error(codes.NotFound, ""), false},
		{"connection is cut", io.ErrUnexpectedEOF, false},
		{"unknown error", errors.New("http2: client connection lost"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isPermanentError(tt.err))
		})
	}
}
