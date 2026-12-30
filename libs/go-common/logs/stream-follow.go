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
	"io"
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

// followTail is how many of a log's last lines a container's first follow starts
// with. It opens before the past is read, so the place where the past ends is
// among its lines, unless a grep leaves the last ones out.
const followTail = 100

// defaultResumeTail is how many of a log's last lines are searched for the place
// to resume from, before the whole log is.
const defaultResumeTail = 1000

// defaultFindWait is how long a follow may take to reach the place to resume
// from before a read checks whether it will.
const defaultFindWait = time.Second

// followPast forwards a container's records after its past. records are from a
// follow that was opened before the past was read, and cancel closes it.
func (s *stream) followPast(source *atomic.Pointer[LogSource], opts FetcherOptions, records <-chan LogRecord, cancel context.CancelFunc) {
	ctx := s.rootCtx

	select {
	case <-ctx.Done():
		return
	case <-s.pastSent:
	}

	opts.StartTime = s.sinceTime
	place := s.pastEnds[newContainerKey(*source.Load())]
	var isFound, sent bool
	err := s.findStart(ctx, source, opts, &place)

	// A grep can leave out all that the follow has from before the place. Then a
	// new line must not be taken for it.
	isPastPlace := s.grepRegex != nil && len(place.lines) > 0 && !place.isUnique()
	if err == nil && !isPastPlace {
		isFound, sent, err = s.forwardAfter(ctx, source, records, &place, func() (bool, error) { return false, nil })
	}
	cancel() // nothing reads records from here on

	if !isFound && err == nil {
		sent, err = s.resume(ctx, source, opts, &place)
	}
	s.keepFollowing(ctx, source, opts, &place, sent, err)
}

// keepFollowing reopens a container's log each time a connection ends before the
// container does, and resumes from place. sent and err tell how the last one
// ended. It returns once the container has finished, ctx is done or an error that
// a retry can't fix has ended the whole stream. The node details in source can
// change meanwhile.
func (s *stream) keepFollowing(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, place *logPlace, sent bool, err error) {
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

		sent, err = s.resume(ctx, source, opts, place)
	}
}

// resume opens a container's log again and forwards the records after place, or
// all from where opts start if place has no lines.
func (s *stream) resume(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, place *logPlace) (sent bool, err error) {
	if err := s.findStart(ctx, source, opts, place); err != nil {
		return false, err
	}

	if len(place.lines) > 0 {
		opts.StartTime = time.Time{}
		for _, tailLines := range []int64{s.resumeTail, 0} {
			if tailLines > 0 && !place.isUnique() {
				continue // they can have just a later one like it
			}
			opts.TailLines = tailLines
			isFound, sent, err := s.resumeAfter(ctx, source, opts, place)
			if isFound || err != nil {
				return sent, err
			}
		}
		// The whole log doesn't have the place, so it was rotated and is all new
	}

	records, err := s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	if err != nil {
		return false, err
	}
	return s.forwardRecords(ctx, source, records, place)
}

// resumeAfter opens a container's log where opts start and forwards the records
// after place. If the log doesn't have it from there on, isFound is false and
// none is forwarded.
func (s *stream) resumeAfter(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, place *logPlace) (isFound, sent bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // close the follow if the place is not found

	records, err := s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	if err != nil {
		return false, false, err
	}

	// A read opens later than the follow, so what it finds is in the follow too
	return s.forwardAfter(ctx, source, records, place, func() (bool, error) {
		return s.hasPlace(ctx, source, opts, *place)
	})
}

// hasPlace reports whether the log has place from where opts start.
func (s *stream) hasPlace(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, place logPlace) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	opts.FollowFrom = FollowFromNoop
	opts.StopTime = time.Time{}
	records, err := s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	if err != nil {
		return false, err
	}

	finder := placeFinder{place: place.lines}
	for record := range records {
		if record.err != nil {
			return false, record.err
		}
		if isFound, _ := finder.isAt(record); isFound {
			return true, nil
		}
	}
	return false, nil
}

// findStart sets a place without lines to the one before the first line since
// opts.StartTime. It leaves it without if none of the log's last lines is older.
func (s *stream) findStart(ctx context.Context, source *atomic.Pointer[LogSource], opts FetcherOptions, place *logPlace) error {
	startTime := opts.StartTime
	if len(place.lines) > 0 || startTime.IsZero() {
		return nil
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	opts.FollowFrom = FollowFromNoop
	opts.StartTime, opts.StopTime = time.Time{}, time.Time{}
	opts.TailLines = s.resumeTail
	records, err := s.logFetcher.StreamForward(ctx, *source.Load(), opts)
	if err != nil {
		return err
	}

	var start logPlace
	for record := range records {
		if record.err != nil {
			return record.err
		}
		if !record.Timestamp.Before(startTime) {
			break
		}
		start.advance(record)
	}
	*place = start
	return nil
}

// forwardAfter forwards one connection's records after place, or all if place
// has no lines. If they don't reach it soon, willReach tells whether they will,
// and isFound is false if not. sent and err are as from forwardRecords.
func (s *stream) forwardAfter(ctx context.Context, source *atomic.Pointer[LogSource], records <-chan LogRecord, place *logPlace, willReach func() (bool, error)) (isFound, sent bool, err error) {
	finder := placeFinder{place: place.lines}
	wait := time.After(s.findWait)

	for isFound = len(place.lines) == 0; !isFound; {
		isClosed := false
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case record, ok := <-records:
			if ok && record.err != nil {
				return false, false, record.err
			}
			if ok {
				var isCut bool
				isFound, isCut = finder.isAt(record)
				sent = isCut && s.forwardRecord(ctx, source, record, place)
				continue
			}
			isClosed = true
		case <-wait:
			wait = nil // one check is enough
		}

		if isComing, err := willReach(); err != nil || !isComing {
			return false, false, err
		}
		if isClosed {
			return false, false, io.ErrUnexpectedEOF
		}
	}

	isMoreSent, err := s.forwardRecords(ctx, source, records, place)
	return true, sent || isMoreSent, err
}

// forwardRecords forwards one connection's records, and moves place past each.
// It reports whether it sent any, and the error that ended the connection, nil
// for a clean close.
func (s *stream) forwardRecords(ctx context.Context, source *atomic.Pointer[LogSource], records <-chan LogRecord, place *logPlace) (sent bool, err error) {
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
			if !s.forwardRecord(ctx, source, record, place) {
				return sent, nil
			}
			sent = true
		}
	}
}

// forwardRecord sends a record with the node details now in source, and moves
// place past it. It reports whether it did before ctx was done.
func (s *stream) forwardRecord(ctx context.Context, source *atomic.Pointer[LogSource], record LogRecord, place *logPlace) bool {
	record.Source = *source.Load()
	if !sendRecord(ctx, s.futureCh, record) {
		return false
	}
	place.advance(record)
	return true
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
