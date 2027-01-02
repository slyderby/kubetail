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

// Package logwatch reads the logs of the services the user chose for as long as
// Kubetail runs, learns what each usually writes and says what is unusual now. What it
// learns stays on the machine, in an owner-only file per service, since it holds
// samples of the service's log.
package logwatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/amorey/gochan/watch"

	"github.com/kubetail-org/kubetail/local-server/internal/appdb"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/drain"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
)

// MaxWatches is the most services watched at once: each is a tail of its own.
const MaxWatches = 20

var (
	// ErrNotFound is a watch or a pattern the service does not hold.
	ErrNotFound = errors.New("logwatch: not found")
	// ErrInvalid is a source that names no service, a cluster Kubetail does not
	// have, or a mark that is none of logdetect's.
	ErrInvalid = errors.New("logwatch: invalid")
	// ErrTooMany is a watch past MaxWatches.
	ErrTooMany = errors.New("logwatch: too many services are watched")
	// ErrStopping is a call made as the service stops.
	ErrStopping = errors.New("logwatch: stopping")
)

// Kinds is the workloads whose logs can be watched: those that run until stopped, so
// their logs have a norm.
var Kinds = []logs.SourceKind{logs.SourceDeployment, logs.SourceStatefulSet, logs.SourceDaemonSet}

// Source names a service: one workload of a cluster.
type Source struct {
	ClusterID cluster.ClusterID `json:"clusterID"`
	Kind      logs.SourceKind   `json:"kind"`
	Namespace string            `json:"namespace"`
	Name      string            `json:"name"`
}

// Watch is one service whose logs are read.
type Watch struct {
	ID string
	Source
	// LearnUntil is when the service's norm is learnt. Until then only a pattern
	// marked important is a sign.
	LearnUntil time.Time
	Learning   bool
	// Trouble is why the logs are not read now, for people; "" while they are.
	Trouble string
	// PatternCount is how many kinds of errors and warnings the service wrote, and
	// UnmarkedCount how many of them nobody marked.
	PatternCount, UnmarkedCount int
}

// Pattern is one kind of error or warning a service writes.
type Pattern struct {
	ID          int64
	Text        string // its words, logdetect's wildcard where they vary
	Sample      string // its first entry, redacted as a model reads it
	Warning     bool   // whether no entry of it was worse than a warning
	Count       int
	First, Last time.Time
	Mark        logdetect.Mark
	Suggestion  *Suggestion // nil until a model made one
}

// Suggestion is the mark a model would give a pattern. It changes nothing.
type Suggestion struct {
	Mark   logdetect.Mark `json:"mark"`
	Reason string         `json:"reason"`
}

// Sign is one thing unusual in a service's log now.
type Sign struct {
	Kind    logdetect.SignKind
	Pattern Pattern // zero for a burst
	Usual   int     // for a burst, the most errors a window held before it
	Limit   int     // for a burst, the errors a window holds at least
	// Top is, for a burst, what the service wrote most while it lasted.
	Top []Pattern
}

// Tailer opens a tail of a service's log: the log service.
type Tailer interface {
	TailFromCursor(ctx context.Context, id cluster.ClusterID, q logs.TailRequest) (logs.TailResponse, error)
}

// pace is how the service measures time, which a test shortens.
type pace struct {
	now   func() time.Time
	beat  time.Duration // how often a watch notes how far it has read and shows it
	save  time.Duration // how often what was learnt is written
	retry time.Duration // how long a tail that ended waits before it is opened again
}

// wallClock is the time with no monotonic reading, which does not advance while the
// machine sleeps.
func wallClock() time.Time { return time.Now().Round(0) }

var defaultPace = pace{now: wallClock, beat: 5 * time.Second, save: time.Minute, retry: 30 * time.Second}

// Service holds every watch.
type Service struct {
	dir      string
	db       *appdb.DB
	clusters cluster.Service
	tails    Tailer
	pace     pace

	// ctx ends every reader and subscription, which wg joins.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// changed says that what List or Patterns answers may differ.
	changed *watch.Hub[struct{}]

	mu      sync.Mutex
	started bool
	watches map[string]*watched
}

// New is the service over the files in dir. A file it cannot read is left alone and
// its service is not watched.
func New(dir string, db *appdb.DB, clusters cluster.Service, tails Tailer) (*Service, error) {
	return newService(dir, db, clusters, tails, defaultPace)
}

func newService(dir string, db *appdb.DB, clusters cluster.Service, tails Tailer, p pace) (*Service, error) {
	s := &Service{dir: dir, db: db, clusters: clusters, tails: tails, pace: p, changed: watch.New(struct{}{}), watches: map[string]*watched{}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, s.load()
}

// Start reads the logs of every watch until the stop func it returns.
func (s *Service) Start(context.Context) (func(context.Context) error, error) {
	// Listen before the first look at the clusters, so one that goes between the two
	// is not missed.
	gone := s.db.ListenForChanges(appdb.KeyClusters)
	s.mu.Lock()
	s.started = true
	for _, w := range s.watches {
		s.run_UNSAFE(w)
	}
	s.mu.Unlock()
	s.wg.Go(func() {
		defer gone.Close()
		for {
			s.dropOrphans()
			select {
			case <-s.ctx.Done():
				return
			case <-gone.Chan():
			}
		}
	})
	return func(ctx context.Context) error {
		s.halt()
		return drain.WithContext(ctx, s.wg.Wait)
	}, nil
}

// Close ends what a service that never started holds.
func (s *Service) Close() error {
	s.halt()
	return nil
}

func (s *Service) halt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel()
}

// run_UNSAFE starts w's reader; s.mu is held, which orders it against the stop.
func (s *Service) run_UNSAFE(w *watched) {
	ctx, cancel := context.WithCancel(s.ctx)
	w.stop, w.done = cancel, make(chan struct{})
	s.wg.Go(func() {
		defer close(w.done)
		defer cancel()
		s.read(ctx, w)
	})
}

// notify says that what the service serves changed.
func (s *Service) notify() {
	s.changed.Sender().Send(struct{}{}) //nolint:errcheck // Send never blocks, and the hub is never closed
}

// dropOrphans removes each watch whose cluster is gone or going. A cluster that cannot
// be read keeps its watches.
func (s *Service) dropOrphans() {
	for _, w := range s.List() {
		c, err := s.clusters.Clusters().Get(s.ctx, w.ClusterID)
		if err != nil || (c != nil && c.DeletionRequestedAt == nil) {
			continue
		}
		if err := s.Remove(w.ID); err != nil && !errors.Is(err, ErrNotFound) {
			slog.Warn("logwatch: a watch of a cluster that is gone was not removed", "err", err)
		}
	}
}

// List is every watch, in the order they were added.
func (s *Service) List() []Watch {
	s.mu.Lock()
	held := make([]*watched, 0, len(s.watches))
	for _, w := range s.watches {
		held = append(held, w)
	}
	s.mu.Unlock()
	out := make([]Watch, 0, len(held))
	for _, w := range held {
		out = append(out, w.served(s.pace.now()))
	}
	// An id is a UUIDv7, which sorts by when it was made.
	slices.SortFunc(out, func(a, b Watch) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

func (s *Service) watched(id string) (*watched, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.watches[id]
	if w == nil {
		return nil, ErrNotFound
	}
	return w, nil
}

// Add watches src, and answers the watch it has when it is watched already.
func (s *Service) Add(ctx context.Context, src Source) (Watch, error) {
	if src.Namespace == "" || src.Name == "" || !slices.Contains(Kinds, src.Kind) {
		return Watch{}, fmt.Errorf("%w: a source names a workload", ErrInvalid)
	}
	c, err := s.clusters.Clusters().Get(ctx, src.ClusterID)
	switch {
	case err != nil:
		return Watch{}, err
	case c == nil || c.DeletionRequestedAt != nil:
		return Watch{}, fmt.Errorf("%w: no such cluster", ErrInvalid)
	}
	w, err := s.add(src)
	if err != nil {
		return Watch{}, err
	}
	s.notify()
	return w.served(s.pace.now()), nil
}

func (s *Service) add(src Source) (*watched, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, ErrStopping
	}
	for _, w := range s.watches {
		if w.src == src {
			return w, nil
		}
	}
	if len(s.watches) >= MaxWatches {
		return nil, ErrTooMany
	}
	w := newWatched(s.dir, appdb.NewID(), src, s.pace.now())
	if err := w.save(); err != nil {
		return nil, err
	}
	s.watches[w.id] = w
	if s.started {
		s.run_UNSAFE(w)
	}
	return w, nil
}

// Remove stops a watch and deletes what it learnt.
func (s *Service) Remove(id string) error {
	s.mu.Lock()
	w := s.watches[id]
	delete(s.watches, id)
	s.mu.Unlock()
	if w == nil {
		return ErrNotFound
	}
	if w.stop != nil {
		w.stop()
		<-w.done
	}
	defer s.notify()
	return w.remove()
}

// Patterns is every kind of error and warning a service wrote, most entries first.
func (s *Service) Patterns(id string) ([]Pattern, error) {
	w, err := s.watched(id)
	if err != nil {
		return nil, err
	}
	return w.patterns(), nil
}

// SetMark marks a pattern of a service, and is saved when it returns.
func (s *Service) SetMark(id string, pattern int64, mark logdetect.Mark) error {
	if mark != logdetect.MarkNone && mark != logdetect.MarkImportant && mark != logdetect.MarkUnimportant {
		return fmt.Errorf("%w: a mark is important, unimportant or none", ErrInvalid)
	}
	w, err := s.watched(id)
	if err != nil {
		return err
	}
	defer s.notify()
	return w.change(func() bool { return w.det.SetMark(pattern, mark) })
}

// Suggest keeps the mark a model would give a pattern.
func (s *Service) Suggest(id string, pattern int64, suggestion Suggestion) error {
	w, err := s.watched(id)
	if err != nil {
		return err
	}
	defer s.notify()
	return w.change(func() bool {
		if !slices.ContainsFunc(w.det.Patterns(), func(p *logdetect.Pattern) bool { return p.ID() == pattern }) {
			return false
		}
		w.suggestions[pattern] = suggestion
		return true
	})
}

// Signs is what is unusual in a service's log now, and why it cannot be told: "" while
// the log is read.
func (s *Service) Signs(id string) (signs []Sign, trouble string, err error) {
	w, err := s.watched(id)
	if err != nil {
		return nil, "", err
	}
	signs, trouble = w.signs(s.pace.now())
	return signs, trouble, nil
}

// WatchListState is a state watch of List.
func (s *Service) WatchListState(ctx context.Context) (*cluster.Stream[[]Watch], error) {
	return state(ctx, s, func() ([]Watch, error) { return s.List(), nil })
}

// WatchPatternsState is a state watch of a service's patterns. It ends with ErrNotFound
// once the service is not watched.
func (s *Service) WatchPatternsState(ctx context.Context, id string) (*cluster.Stream[[]Pattern], error) {
	if _, err := s.watched(id); err != nil {
		return nil, err
	}
	return state(ctx, s, func() ([]Pattern, error) { return s.Patterns(id) })
}

// Changes receives now and after each change to what the service serves, until the
// func it returns is called. Notices coalesce.
func (s *Service) Changes() (<-chan struct{}, func()) {
	rx := s.changed.Receiver()
	return rx.Chan(), rx.Close
}

// state streams what read answers, at once and after each change.
func state[T any](ctx context.Context, s *Service, read func() (T, error)) (*cluster.Stream[T], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, ErrStopping
	}
	s.wg.Add(1)
	return cluster.NewStream(ctx, func(ctx context.Context, out chan<- T) error {
		defer s.wg.Done()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(s.ctx, cancel)()
		changes, done := s.Changes()
		defer done()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-changes:
			}
			v, err := read()
			if err != nil {
				return err
			}
			select {
			case <-ctx.Done(): // coverage:ignore a subscriber that leaves while a frame waits unread; no test can order its leaving after the read
				return nil
			case out <- v:
			}
		}
	}), nil
}
