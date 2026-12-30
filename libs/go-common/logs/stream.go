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
	"regexp"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	set "github.com/deckarep/golang-set/v3"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kubetail-org/kubetail/libs/go-common/k8shelpers"
)

const DEFAULT_MAX_CHUNK_SIZE = 16 * 1024 // 16 KB

// maxPastLines is how many of a container's last past lines are kept, to find
// where the follow joins them.
const maxPastLines = 1000

// maxSortWait is how long the forwarder waits for the records followed while the
// past was read, to sort them. Later ones are sent as they come.
const maxSortWait = time.Second

// Streamer interface defines the methods for consuming a stream
type Stream interface {
	Sources() []LogSource
	Records() <-chan LogRecord
	Err() error
	Close()
}

// LogRecord represents a log record
type LogRecord struct {
	Timestamp time.Time
	Message   string
	Source    LogSource
	err       error // for use internally
}

// streamMode enum type
type streamMode int

const (
	streamModeUnknown streamMode = iota
	streamModeHead
	streamModeTail
	streamModeAll
)

// containerKey identifies one run of a container. The rest of a LogSource
// describes its node, which can change while the container runs.
type containerKey struct {
	namespace     string
	podName       string
	containerName string
	containerID   string
}

func newContainerKey(source LogSource) containerKey {
	return containerKey{source.Namespace, source.PodName, source.ContainerName, source.ContainerID}
}

// stream represents a stream of log records
type stream struct {
	sinceTime time.Time
	untilTime time.Time

	//reverse bool
	follow    bool
	grep      string
	grepRegex *regexp.Regexp

	rootCtx       context.Context
	rootCtxCancel context.CancelFunc

	mode    streamMode
	maxNum  int64
	sources set.Set[LogSource]

	// Every container followed so far, with its node's current details. One
	// whose follower has returned stays: its log is read to the end.
	followed map[containerKey]*atomic.Pointer[LogSource]

	// The last records of each container's past. A tail can have left them out.
	// They are set before pastSent is closed.
	pastSent chan struct{}
	pastEnds map[containerKey]recentLines

	// Each container followed from the start sends the new records that arrived
	// while the past was read to joinedCh, or to futureCh once joinsClosed is
	// closed.
	joinCount   int
	joinedCh    chan []LogRecord
	joinsClosed chan struct{}

	maxChunkSize int

	followBackoff wait.Backoff
	resumeTail    int64

	kubeContext string
	sw          SourceWatcher
	logFetcher  LogFetcher

	isStarted bool
	futureWG  sync.WaitGroup
	pastCh    chan LogRecord
	futureCh  chan LogRecord
	outCh     chan LogRecord
	err       error
	mu        sync.Mutex

	closePastChOnce   sync.Once
	closeFutureChOnce sync.Once
	closeOutChOnce    sync.Once
	setErrorOnce      sync.Once
}

// Initialize new stream
func NewStream(ctx context.Context, cm k8shelpers.ConnectionManager, sourcePaths []string, opts ...Option) (*stream, error) {
	rootCtx, rootCtxCancel := context.WithCancel(ctx)

	// Init stream instance
	stream := &stream{
		rootCtx:       rootCtx,
		rootCtxCancel: rootCtxCancel,
		sources:       set.NewSet[LogSource](),
		followed:      make(map[containerKey]*atomic.Pointer[LogSource]),
		pastSent:      make(chan struct{}),
		pastEnds:      make(map[containerKey]recentLines),
		joinedCh:      make(chan []LogRecord),
		joinsClosed:   make(chan struct{}),
		maxChunkSize:  DEFAULT_MAX_CHUNK_SIZE,
		followBackoff: defaultFollowBackoff,
		resumeTail:    defaultResumeTail,
		pastCh:        make(chan LogRecord),
		futureCh:      make(chan LogRecord),
		outCh:         make(chan LogRecord),
	}

	// Apply options
	for _, opt := range opts {
		if err := opt(stream); err != nil {
			return nil, err
		}
	}

	// Validate options
	if stream.follow && stream.mode == streamModeHead {
		return nil, fmt.Errorf("head and follow not allowed")
	}

	if stream.follow && !stream.untilTime.IsZero() && stream.untilTime.Before(time.Now()) {
		stream.follow = false
	}

	// Init source watcher
	sw, err := NewSourceWatcher(cm, sourcePaths, opts...)
	if err != nil {
		return nil, err
	}
	stream.sw = sw

	// Init log fetcher if not already set
	if stream.logFetcher == nil {
		clientset, err := cm.GetOrCreateClientset(stream.kubeContext)
		if err != nil {
			return nil, err
		}
		stream.logFetcher = NewKubeLogFetcher(clientset)
	}

	return stream, nil
}

// Start log fetchers and other background processes
// TODO: make this idempodent
func (s *stream) Start(ctx context.Context) error {
	// Add source watcher event handlers
	s.sw.Subscribe(SourceWatcherEventAdded, s.handleSourceAdd)
	s.sw.Subscribe(SourceWatcherEventDeleted, s.handleSourceDelete)

	// Start source watcher
	if err := s.sw.Start(ctx); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Initialize log streams
	s.sources = s.sw.Set()

	// Start follow fetchers. They start before the past ones, so that a line
	// logged in between is in both and not in neither.
	if s.follow {
		if err := s.startFollow_UNSAFE(); err != nil {
			s.rootCtxCancel() // stop the follow fetchers
			return err
		}

		// Close future channel after writers have finished
		go func() {
			<-s.rootCtx.Done()
			s.futureWG.Wait()
			s.closeFutureCh()
		}()
	}

	// Start past fetchers
	switch s.mode {
	case streamModeHead, streamModeAll:
		if err := s.startHead_UNSAFE(); err != nil {
			s.rootCtxCancel() // stop the follow fetchers
			return err
		}
	default:
		if err := s.startTail_UNSAFE(); err != nil {
			s.rootCtxCancel() // stop the follow fetchers
			return err
		}
	}

	// Run forwarder in background
	go s.runForwarder()

	// Update isStarted flag
	s.isStarted = true

	return nil
}

// Sources returns the stream's sources
func (s *stream) Sources() []LogSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sources.ToSlice()
}

// Records returns the stream's output channel
func (s *stream) Records() <-chan LogRecord {
	return s.outCh
}

// Err returns any error that occurred during stream processing
func (s *stream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close stops internal data fetchers. The output channel closes once the
// forwarder has returned.
func (s *stream) Close() {
	// Remove source watcher event handlers
	s.sw.Close()

	// Stop background processes
	s.rootCtxCancel()

	// The forwarder closes the output channel, since a send on a closed one
	// panics. Close it here only if there is no forwarder.
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isStarted {
		s.closeOutCh()
	}
}

// Handle source ADDED event
func (s *stream) handleSourceAdd(source LogSource) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check isStarted flag
	if !s.isStarted {
		return
	}

	// Exit if already exists
	if s.sources.ContainsOne(source) {
		return
	}

	// A container already followed only has new node details
	if current, exists := s.followed[newContainerKey(source)]; exists {
		current.Store(&source)
		s.sources.Add(source)
		return
	}

	// Stream from beginning and keep following
	opts := FetcherOptions{
		StopTime:     s.untilTime,
		Grep:         s.grep,
		GrepRegex:    s.grepRegex,
		FollowFrom:   FollowFromDefault,
		MaxChunkSize: s.maxChunkSize,
	}

	records, err := s.logFetcher.StreamForward(s.rootCtx, source, opts)
	if err != nil && (!s.follow || isPermanentError(err)) {
		s.setError_UNSAFE(err)
		return
	}

	// Forward records in goroutine
	current := s.addFollowed_UNSAFE(source)
	s.futureWG.Go(func() {
		s.followSource(s.rootCtx, current, opts, records, err, s.futureCh)
	})

	// Add to sources
	s.sources.Add(source)
}

// Handle source DELETED event. The container's follower is left to end by
// itself: it may have last lines to send, and a change to the node's details
// also deletes the source.
func (s *stream) handleSourceDelete(source LogSource) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check isStarted flag
	if !s.isStarted {
		return
	}

	// Remove from sources
	s.sources.Remove(source)
}

// addFollowed_UNSAFE records that a container is followed. Its follower reads
// the node's current details from the returned pointer.
func (s *stream) addFollowed_UNSAFE(source LogSource) *atomic.Pointer[LogSource] {
	current := &atomic.Pointer[LogSource]{}
	current.Store(&source)
	s.followed[newContainerKey(source)] = current
	return current
}

// Start fetching log records in `head` mode
func (s *stream) startHead_UNSAFE() error {
	ctx, cancel := context.WithCancel(s.rootCtx)

	opts := FetcherOptions{
		StartTime:    s.sinceTime,
		StopTime:     s.untilTime,
		Grep:         s.grep,
		GrepRegex:    s.grepRegex,
		MaxChunkSize: s.maxChunkSize,
	}

	streams := make([]<-chan LogRecord, s.sources.Cardinality())
	for i, source := range s.sources.ToSlice() {
		stream, err := s.logFetcher.StreamForward(ctx, source, opts)
		if err != nil {
			cancel()
			return err
		}
		streams[i] = stream
	}

	// Process in goroutine
	go func() {
		defer s.closePastCh()
		defer cancel()

		N := int(s.maxNum)
		var count int

		for record := range mergeLogStreams(ctx, false, streams...) {
			// Handle errors
			if record.err != nil {
				s.setError_SAFE(record.err)
				return
			}

			// Write out
			select {
			case <-ctx.Done():
				return
			case s.pastCh <- record:
			}

			count += 1
			// Exit loop if we have enough records
			if s.mode != streamModeAll && count >= N {
				break
			}
		}
	}()

	return nil
}

// Start fetching log records in `tail` mode
func (s *stream) startTail_UNSAFE() error {
	ctx, cancel := context.WithCancel(s.rootCtx)

	// Set batch size
	batchSize := s.maxNum
	if s.sinceTime.IsZero() {
		batchSize = 300
	}

	opts := FetcherOptions{
		StartTime:     s.sinceTime,
		StopTime:      s.untilTime,
		Grep:          s.grep,
		GrepRegex:     s.grepRegex,
		BatchSizeHint: batchSize,
		MaxChunkSize:  s.maxChunkSize,
	}

	sources := s.sources.ToSlice()
	streams := make([]<-chan LogRecord, len(sources))
	newest := make([]LogRecord, len(sources)) // the first record of each stream
	for i, source := range sources {
		stream, err := s.logFetcher.StreamBackward(ctx, source, opts)
		if err != nil {
			cancel()
			return err
		}
		streams[i] = teeFirst(ctx, stream, &newest[i])
	}

	// Process in goroutine
	go func() {
		defer s.closePastCh()
		defer cancel()

		N := int(s.maxNum)
		var count int
		tailRecords := []LogRecord{}

		for record := range mergeLogStreams(ctx, true, streams...) {
			// Handle errors
			if record.err != nil {
				s.setError_SAFE(record.err)
				return
			}

			tailRecords = append(tailRecords, record)
			count += 1

			if count >= N {
				break
			}
		}

		if ctx.Err() != nil {
			return
		}

		// Every stream's first record has been read by now
		for i, source := range sources {
			if !newest[i].Timestamp.IsZero() {
				end := recentLines{}
				end.add(newest[i], maxPastLines)
				s.pastEnds[newContainerKey(source)] = end
			}
		}

		// Send the tail records in reverse order
		for _, record := range slices.Backward(tailRecords) {
			select {
			case <-ctx.Done():
				return
			case s.pastCh <- record:
			}
		}
	}()

	return nil
}

// Start following log records
func (s *stream) startFollow_UNSAFE() error {
	ctx, cancel := context.WithCancel(s.rootCtx)

	var wg sync.WaitGroup

	opts := FetcherOptions{
		StopTime:     s.untilTime,
		Grep:         s.grep,
		GrepRegex:    s.grepRegex,
		FollowFrom:   FollowFromEnd,
		MaxChunkSize: s.maxChunkSize,
	}

	for _, source := range s.sources.ToSlice() {
		records, err := s.logFetcher.StreamForward(ctx, source, opts)
		if err != nil {
			cancel() // stop all fetchers
			return err
		}

		// Forward records in goroutine
		current := s.addFollowed_UNSAFE(source)
		followed := make(chan LogRecord)
		wg.Add(1)
		s.futureWG.Go(func() {
			defer wg.Done()
			defer close(followed)
			s.followSource(ctx, current, opts, records, nil, followed)
		})
		s.joinCount++
		s.futureWG.Go(func() {
			s.joinPast(current, opts, followed)
		})
	}

	// Cancel context after goroutines exit
	go func() {
		wg.Wait()
		cancel()
	}()

	return nil
}

// runForwarder sends the past records to the output channel, then the followed
// ones that the past did not have.
func (s *stream) runForwarder() {
	defer s.closeOutCh()

	// Step 1: output the past, and keep the events that arrive meanwhile
	var buffer []LogRecord
	past := make(map[containerKey]*recentLines)
LOOP:
	for {
		select {
		case <-s.rootCtx.Done():
			return // exit
		case r, ok := <-s.pastCh:
			if !ok {
				break LOOP
			}

			// The follow can repeat a line logged since it started
			if s.follow {
				key := newContainerKey(r.Source)
				if past[key] == nil {
					past[key] = &recentLines{}
				}
				past[key].add(r, maxPastLines)
			}

			if !sendRecord(s.rootCtx, s.outCh, r) {
				return // exit
			}
		case r, ok := <-s.futureCh:
			if !ok {
				return // exit
			}
			buffer = append(buffer, r)
		}
	}

	// Tell the followers where the past ended
	for key, recent := range past {
		s.pastEnds[key] = *recent
	}
	close(s.pastSent)

	// Exit if not following
	if !s.follow {
		return
	}

	// Step 2: output the new events that arrived meanwhile, sorted
	sortEnd := time.After(maxSortWait)
JOIN:
	for range s.joinCount {
		select {
		case <-s.rootCtx.Done():
			return // exit
		case <-sortEnd:
			break JOIN
		case batch := <-s.joinedCh:
			buffer = append(buffer, batch...)
		}
	}
	close(s.joinsClosed)

	sort.SliceStable(buffer, func(i, j int) bool {
		return buffer[i].Timestamp.Before(buffer[j].Timestamp)
	})
	for _, r := range buffer {
		if !sendRecord(s.rootCtx, s.outCh, r) {
			return // exit
		}
	}
	buffer = nil // clear buffer

	// Step 3: output any new future events as they come. The channel closes
	// after the stream has ended.
	for r := range s.futureCh {
		if !sendRecord(s.rootCtx, s.outCh, r) {
			return // exit
		}
	}
}

// Set error and close channels if needed
func (s *stream) setError_SAFE(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setError_UNSAFE(err)
}

// Set error and close channels if needed
func (s *stream) setError_UNSAFE(err error) {
	s.setErrorOnce.Do(func() {
		s.err = err
	})
}

// Close past channel safely
func (s *stream) closePastCh() {
	s.closePastChOnce.Do(func() {
		close(s.pastCh)
	})
}

// Close future channel safely
func (s *stream) closeFutureCh() {
	s.closeFutureChOnce.Do(func() {
		close(s.futureCh)
	})
}

// Close output channel safely
func (s *stream) closeOutCh() {
	s.closeOutChOnce.Do(func() {
		close(s.outCh)
	})
}
