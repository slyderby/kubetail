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
	"slices"
	"strings"
	"sync"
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
// with its nth logConn, and any other log request with an empty log.
type fakeLogServer struct {
	conns map[string][]logConn // by pod name

	mu       sync.Mutex
	requests map[string][]url.Values
}

func (f *fakeLogServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("follow") != "true" {
		return
	}

	// The path is /api/v1/namespaces/<namespace>/pods/<pod>/log
	pod := strings.Split(r.URL.Path, "/")[6]

	f.mu.Lock()
	n := len(f.requests[pod])
	f.requests[pod] = append(f.requests[pod], query)
	f.mu.Unlock()

	if n >= len(f.conns[pod]) {
		http.Error(w, "unexpected follow request", http.StatusInternalServerError)
		return
	}

	conn := f.conns[pod][n]
	for _, record := range conn.records {
		fmt.Fprintf(w, "%s %s\n", record.Timestamp.Format(time.RFC3339Nano), record.Message)
	}
	w.(http.Flusher).Flush()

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
// number of the request, from 1. Past logs are empty.
type scriptedFetcher struct {
	follow func(n int) (<-chan LogRecord, error)

	mu   sync.Mutex
	opts []FetcherOptions
}

func (f *scriptedFetcher) StreamForward(_ context.Context, _ LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	if opts.FollowFrom == FollowFromNoop {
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
	early := followRecord(200*time.Millisecond-time.Microsecond, "stamped before second")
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
					// The log is read again from ten seconds before the last line
					{records: []LogRecord{before, first, second, early, missed, live}},
				},
			})

			stream := newFollowStream(t, fetcher, &runningState, followSourceA)
			require.NoError(t, stream.Start(t.Context()))

			assert.Equal(t, []string{"first", "second", early.Message, "missed", "live"}, nextMessages(t, stream, 5))
			assert.NoError(t, stream.Err())

			requests := server.followRequests("pod-a")
			require.Len(t, requests, 2)
			assert.Equal(t, "0", requests[0].Get("tailLines"))
			assert.False(t, requests[1].Has("tailLines"))
			assert.Equal(t, "2025-03-13T11:45:51Z", requests[1].Get("sinceTime"))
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
	last := followRecord(0, "last of the past")
	last.Source = followSourceA
	other := followRecord(0, "from another container")
	other.Source = followSourceB
	since := followRecord(-time.Second, "").Timestamp

	tests := []struct {
		name  string
		mode  streamMode
		since time.Time
		past  []LogRecord
		want  time.Time
	}{
		{"its last line", streamModeAll, time.Time{}, []LogRecord{last}, last.Timestamp.Add(-maxStampLag)},
		{"the start of the log, as the past had no line", streamModeAll, time.Time{}, nil, time.Time{}},
		{"the time asked for, as the past had no line", streamModeAll, since, nil, since},
		{"the first line of a tail that left it out", streamModeTail, time.Time{}, []LogRecord{other}, other.Timestamp.Add(-maxStampLag)},
		{"the time asked for, as it is later than the tail", streamModeTail, since, []LogRecord{other}, since},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fetcher := &pastFetcher{&scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
					if n == 1 {
						return closedConn(), nil
					}
					return openConn(followRecord(time.Second, "logged while disconnected")), nil
				}}, closedConn(tt.past...)}
				stream := newFollowStream(t, fetcher, &runningState, followSourceA)
				stream.mode, stream.maxNum, stream.sinceTime = tt.mode, 1, tt.since
				require.NoError(t, stream.Start(t.Context()))
				nextMessages(t, stream, len(tt.past)+1)

				opts := fetcher.followOpts()
				require.Len(t, opts, 2)
				assert.Equal(t, FollowFromEnd, opts[0].FollowFrom)
				assert.Equal(t, FollowFromDefault, opts[1].FollowFrom)
				assert.Equal(t, tt.want, opts[1].StartTime)
			})
		})
	}
}

// growingLog is a container's log that is written while it is read. It answers
// as the kubelet does: a past read ends where the log ends, and a start time
// leaves out each line stamped before it. Opening it takes a while, so that
// lines are written meanwhile.
type growingLog struct {
	lines     []LogRecord
	written   []time.Time
	lifetimes []time.Duration // of the first follow connections, the next stays open

	follows int
	pastLen int
}

// newGrowingLog returns a log with a line each 40ms, from a second before now.
// Every fifth line is stamped five seconds early. skew is how far the node's
// clock is ahead.
func newGrowingLog(skew time.Duration, lifetimes []time.Duration) *growingLog {
	l := &growingLog{lifetimes: lifetimes}
	for i := range 100 {
		written := time.Now().Add(-time.Second + time.Duration(i)*40*time.Millisecond)
		stamped := written.Add(skew)
		if i%5 == 4 {
			stamped = stamped.Add(-5 * time.Second)
		}
		l.written = append(l.written, written)
		l.lines = append(l.lines, LogRecord{Timestamp: stamped, Message: fmt.Sprint("line ", i), Source: followSourceA})
	}
	return l
}

func (l *growingLog) open() (length int) {
	time.Sleep(100 * time.Millisecond)
	for length < len(l.lines) && !l.written[length].After(time.Now()) {
		length++
	}
	return length
}

func (l *growingLog) StreamForward(ctx context.Context, _ LogSource, opts FetcherOptions) (<-chan LogRecord, error) {
	length := l.open()
	if opts.FollowFrom == FollowFromNoop {
		l.pastLen = length
		return closedConn(l.lines[:length]...), nil
	}

	pos := 0
	if opts.FollowFrom == FollowFromEnd {
		pos = length
	}

	l.follows++
	var end <-chan time.Time
	if l.follows <= len(l.lifetimes) {
		end = time.After(l.lifetimes[l.follows-1])
	}

	ch := make(chan LogRecord)
	go func() {
		defer close(ch)
		for ; pos < len(l.lines); pos++ {
			select {
			case <-time.After(time.Until(l.written[pos])):
			case <-end:
				return
			}
			if l.lines[pos].Timestamp.Before(opts.StartTime) {
				continue
			}
			select {
			case ch <- l.lines[pos]:
			case <-end:
				return
			}
		}
		<-ctx.Done()
	}()
	return ch, nil
}

func (l *growingLog) StreamBackward(context.Context, LogSource, FetcherOptions) (<-chan LogRecord, error) {
	l.pastLen = l.open()
	past := slices.Clone(l.lines[:l.pastLen])
	slices.Reverse(past)
	return closedConn(past...), nil
}

func TestStreamFollow_SendsEachLineOfGrowingLogOnce(t *testing.T) {
	connections := []struct {
		name      string
		lifetimes []time.Duration
	}{
		{"stays open", nil},
		{"is lost before a line", []time.Duration{0}},
		{"is lost after a few lines", []time.Duration{200 * time.Millisecond}},
		{"is lost again and again", []time.Duration{0, 0, 100 * time.Millisecond, 0, 300 * time.Millisecond}},
	}
	modes := []struct {
		name string
		mode streamMode
		tail int
	}{
		{"all", streamModeAll, 0},
		{"tail", streamModeTail, 10},
	}

	for _, conn := range connections {
		for _, mode := range modes {
			for _, skew := range []time.Duration{0, -time.Hour, time.Hour} {
				t.Run(fmt.Sprintf("%s, connection %s, node clock off by %v", mode.name, conn.name, skew), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						log := newGrowingLog(skew, conn.lifetimes)
						stream := newFollowStream(t, log, &runningState, followSourceA)
						stream.mode, stream.maxNum = mode.mode, int64(mode.tail)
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
					})
				})
			}
		}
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
	fetcher := &scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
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

// The log was rotated while disconnected, so nothing in it is a repeat.
func TestStreamFollow_KeepsEarlyStampedLineOfRotatedLog(t *testing.T) {
	first := followRecord(0, "first")
	early := followRecord(-time.Microsecond, "stamped before first")
	next := followRecord(time.Second, "next")

	tests := []struct {
		name  string
		open  func(...LogRecord) <-chan LogRecord
		lines []LogRecord
		state corev1.ContainerState
	}{
		{"a newer line follows", openConn, []LogRecord{early, next}, runningState},
		{"nothing follows", openConn, []LogRecord{early}, runningState},
		{"the log ends", closedConn, []LogRecord{early}, terminatedState},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fetcher := &scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
					if n == 1 {
						return brokenConn(io.ErrUnexpectedEOF, first), nil
					}
					return tt.open(tt.lines...), nil
				}}
				stream := newFollowStream(t, fetcher, &tt.state, followSourceA)
				require.NoError(t, stream.Start(t.Context()))

				want := []string{"first"}
				for _, line := range tt.lines {
					want = append(want, line.Message)
				}
				assert.Equal(t, want, nextMessages(t, stream, len(want)))
			})
		})
	}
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
	fetcher := &scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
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

func TestStreamFollow_CloseEndsBlockedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fetcher := &scriptedFetcher{follow: func(int) (<-chan LogRecord, error) {
			return openConn(followRecord(0, "first"), followRecord(1, "second")), nil
		}}

		stream := newFollowStream(t, fetcher, &runningState)
		require.NoError(t, stream.Start(t.Context()))
		synctest.Wait() // until past records are read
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
		fetcher := &scriptedFetcher{follow: func(n int) (<-chan LogRecord, error) {
			attempts = append(attempts, time.Now())
			switch n {
			case 7:
				return closedConn(followRecord(0, "back")), nil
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
