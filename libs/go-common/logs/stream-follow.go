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
	"slices"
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

// followSource forwards a container's records to futureCh, starting with those
// of an open connection, or with the error that opening it returned. When a
// connection ends before the container does, it opens another and resumes after
// the records sent, or where opts start if it has sent none. It returns once
// the container has finished, ctx is done or an error that a retry can't fix has
// ended the whole stream. The node details in source can change meanwhile.
func (s *stream) followSource(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, records <-chan LogRecord, err error) {
	var recent recentLines
	backoff := s.followBackoff

	for {
		if err == nil {
			var sent bool
			sent, err = s.forwardRecords(ctx, source, records, &recent)
			if sent {
				backoff = s.followBackoff
			}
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

		if !recent.newest.IsZero() {
			opts.StartTime = recent.since
		}
		records, err = s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	}
}

// forwardRecords forwards one connection's records to futureCh, without those
// already in recent and with the node details now in source. It reports whether it
// sent any, and the error that ended the connection, nil for a clean close.
func (s *stream) forwardRecords(ctx context.Context, source *atomic.Pointer[LogSource], records <-chan LogRecord, recent *recentLines) (sent bool, err error) {
	// A resumed connection repeats the recent lines. Any older line that comes
	// before them was logged before the follow started.
	repeats := *recent
	repeats.lines = slices.Clone(recent.lines)
	hasCaughtUp := recent.newest.IsZero()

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
				hasCaughtUp = true
				continue
			}
			if !hasCaughtUp && !record.Timestamp.After(recent.newest) {
				continue
			}
			hasCaughtUp = true

			record.Source = *source.Load()

			select {
			case <-ctx.Done():
				return sent, nil
			case s.futureCh <- record:
				recent.add(record, maxStampLag)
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
