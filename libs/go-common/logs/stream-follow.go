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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
)

// defaultFollowBackoff paces the attempts to reopen a container's log. The
// first delay outlasts the usual lag between a container's exit and its status
// update, so a container that finished is rarely asked for its log again.
var defaultFollowBackoff = wait.Backoff{
	Duration: 1 * time.Second,
	Factor:   2,
	Jitter:   0.2,
	Steps:    math.MaxInt,
	Cap:      10 * time.Second,
}

// defaultResumeTail is how many of a log's last lines are searched for the last
// ones sent, before the whole log is.
const defaultResumeTail = 1000

// maxSentLines is how many of the last lines sent a follow keeps, to find its
// place in the log when it resumes.
const maxSentLines = 100

// followSource forwards a container's records to outCh, starting with those
// of an open connection, or with the error that opening it returned. When a
// connection ends before the container does, it opens another and resumes after
// the records sent, or where the past ended if it has sent none. It returns once
// the container has finished, ctx is done or an error that a retry can't fix has
// ended the whole stream. The node details in source can change meanwhile.
func (s *stream) followSource(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, records <-chan LogRecord, err error, outCh chan<- LogRecord) {
	var recent recentLines
	var sent bool
	if err == nil {
		sent, err = s.forwardRecords(ctx, source, records, &recent, false, outCh)
	}
	backoff := s.followBackoff

	for {
		if sent {
			backoff = s.followBackoff
		}

		if ctx.Err() != nil {
			return
		}

		if isPermanentError(err) {
			s.setError_SAFE(err)
			s.rootCtxCancel() // Kill the entire stream
			return
		}

		// A fetcher closes cleanly at the first record past untilTime
		if err == nil && !s.untilTime.IsZero() && time.Now().After(s.untilTime) {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff.Step()):
		}

		// After a clean close, a container that isn't running has no more to
		// send. After an error, the rest of its log is still to be read.
		state, exists := s.sw.ContainerState(*source.Load())
		if !exists || (err == nil && state.Running == nil) {
			return
		}

		// Reopening at the end would skip what was logged while disconnected
		if opts.FollowFrom == FollowFromEnd {
			opts.FollowFrom = FollowFromDefault

			// A follow that has sent nothing resumes from where the past ended
			if len(recent.lines) == 0 {
				select {
				case <-ctx.Done():
					return
				case <-s.pastSent:
					recent = s.pastEnds[newContainerKey(*source.Load())]
					opts.StartTime = s.sinceTime
				}
			}
		}

		sent, err = s.resume(ctx, source, opts, &recent, outCh)
	}
}

// resume opens a container's log again and forwards the records after the ones
// in recent, or all from where opts start if there are none. It goes by their
// place in the log, since a new line can have an older timestamp.
func (s *stream) resume(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, recent *recentLines, outCh chan<- LogRecord) (sent bool, err error) {
	if len(recent.lines) > 0 {
		opts.StartTime = time.Time{}
		for _, tailLines := range []int64{s.resumeTail, 0} {
			isFound, sent, err := s.resumeAfter(ctx, source, opts, tailLines, recent, outCh)
			if isFound || err != nil {
				return sent, err
			}
		}
		// The whole log doesn't have them, so it was rotated and all of it is new
	}

	records, err := s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	if err != nil {
		return false, err
	}
	return s.forwardRecords(ctx, source, records, recent, false, outCh)
}

// resumeAfter opens the last tailLines lines of a container's log, or all if it
// is 0, and forwards the records after the ones in recent. If they are not among
// those lines, it forwards none and isFound is false.
func (s *stream) resumeAfter(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, tailLines int64, recent *recentLines, outCh chan<- LogRecord) (isFound, sent bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // close the follow if the lines are not found

	opts.TailLines = tailLines
	records, err := s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	if err != nil {
		return false, false, err
	}

	// A follow doesn't show where the lines logged before it end, so a read does
	// the search. It is opened later, so the follow has each old line it finds.
	isFound, err = s.hasRecent(ctx, source, opts, recent)
	if err != nil || !isFound {
		return false, false, err
	}

	sent, err = s.forwardRecords(ctx, source, records, recent, true, outCh)
	return true, sent, err
}

// hasRecent reports whether the log that opts select has a line of recent.
func (s *stream) hasRecent(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, recent *recentLines) (bool, error) {
	opts.FollowFrom = FollowFromNoop
	opts.StopTime = time.Time{}

	records, err := s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	if err != nil {
		return false, err
	}

	isFound := false
	for record := range records {
		if record.err != nil {
			return false, record.err
		}
		isFound = isFound || recent.index(record) >= 0
	}
	return isFound, nil
}

// forwardRecords forwards one connection's records to outCh, without those
// already in recent and with the node details now in source. If isBehind, it
// starts after the first one in recent. It reports whether it sent any, and the
// error that ended the connection, nil for a clean close.
func (s *stream) forwardRecords(ctx context.Context, source *atomic.Pointer[LogSource], records <-chan LogRecord, recent *recentLines, isBehind bool, outCh chan<- LogRecord) (sent bool, err error) {
	repeats := *recent

	for {
		select {
		case <-ctx.Done():
			return sent, nil
		case record, ok := <-records:
			if !ok {
				return sent, nil
			}

			if record.err != nil {
				return sent, record.err
			}

			if repeats.take(record) {
				isBehind = false
				continue
			}
			if isBehind {
				continue
			}

			record.Source = *source.Load()

			select {
			case <-ctx.Done():
				return sent, nil
			case outCh <- record:
				recent.add(record, maxSentLines)
				sent = true
			}
		}
	}
}

// isPermanentError reports whether err is one that a retry can't fix. Any other
// error is taken for a lost connection, since HTTP/2 reports one with errors
// that have no exported type.
func isPermanentError(err error) bool {
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
		return true
	}

	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated, codes.InvalidArgument, codes.Unimplemented:
		return true
	default:
		return false
	}
}
