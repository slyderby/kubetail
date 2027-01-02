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

// Package logwatch reads the logs of every service of the clusters the user looks at, for
// as long as Kubetail runs, learns what each service usually writes and says what is
// unusual now. What it learns stays on the machine, in an owner-only file per service,
// since it holds samples of the service's log.
package logwatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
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

// MaxPatterns is the most patterns a State holds.
const MaxPatterns = 1000

var (
	// ErrNotFound is a service, a pattern or a cluster whose logs are not read.
	ErrNotFound = errors.New("logwatch: not found")
	// ErrInvalid is a cluster Kubetail does not have, or a mark that is none of
	// logdetect's.
	ErrInvalid = errors.New("logwatch: invalid")
	// ErrStopping is a call made as the service stops.
	ErrStopping = errors.New("logwatch: stopping")
)

// Source names a service: one workload of a cluster.
type Source struct {
	ClusterID cluster.ClusterID `json:"clusterID"`
	Kind      logs.SourceKind   `json:"kind"`
	Namespace string            `json:"namespace"`
	Name      string            `json:"name"`
}

// Watch is one service whose logs are read, or were.
type Watch struct {
	ID string
	Source
	// UID is the service's object in the cluster; "" until it is found and once it is gone.
	UID string
	// Gone is whether the cluster has no pod of the service now, so there is no log to
	// read.
	Gone bool
	// LearnUntil is when the service's norm is learnt. Until then only a pattern
	// marked important is a sign.
	LearnUntil time.Time
	Learning   bool
	// Trouble is why the log is not read now, for people; "" while it is.
	Trouble string
}

// State is what the logs of one cluster say.
type State struct {
	// Reading is whether its logs are read; nil until the user decides.
	Reading *bool
	// Trouble is why none of them is read now, for people; "" while they are, and while
	// Reading is not true.
	Trouble string
	// Services is every service whose logs are read or were, by namespace and name.
	Services []Watch
	// Skipped is how many of the cluster's services are past the most that are read.
	Skipped int
	// Patterns is what the services wrote: those marked important, then the last
	// written, up to MaxPatterns of the PatternCount there are.
	Patterns     []Pattern
	PatternCount int
}

// Pattern is one kind of error or warning a service writes.
type Pattern struct {
	WatchID     string // the service's
	ID          int64  // unique within its service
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

// ServiceSigns is what is unusual in a service's log now; while its log is not read, what
// was when it last was.
type ServiceSigns struct {
	Watch
	Signs []Sign
}

// Sign is one thing unusual in a service's log.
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
	now func() time.Time
	// beat is how often a cluster's services are looked for and shown, and a reader
	// notes that it reads.
	beat  time.Duration
	save  time.Duration // how often what was learnt is written
	retry time.Duration // how long a tail that ended waits before it is opened again
}

// wallClock is the time with no monotonic reading, which does not advance while the
// machine sleeps.
func wallClock() time.Time { return time.Now().Round(0) }

var defaultPace = pace{now: wallClock, beat: 5 * time.Second, save: 10 * time.Minute, retry: 30 * time.Second}

// Service reads the logs of each cluster the user has it read.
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

	// changed says that what the service serves may differ.
	changed *watch.Hub[struct{}]

	// choosing orders the changes to choices, each of which waits for a loop's end.
	choosing sync.Mutex

	mu      sync.Mutex
	started bool
	choices map[cluster.ClusterID]bool  // whether the user has a cluster's logs read
	loops   map[cluster.ClusterID]*loop // of the clusters being read
	watches map[string]*watched
}

// New is the service over the files in dir. A file it cannot read is left alone and what
// it holds is learnt anew.
func New(dir string, db *appdb.DB, clusters cluster.Service, tails Tailer) (*Service, error) {
	return newService(dir, db, clusters, tails, defaultPace)
}

func newService(dir string, db *appdb.DB, clusters cluster.Service, tails Tailer, p pace) (*Service, error) {
	s := &Service{
		dir: dir, db: db, clusters: clusters, tails: tails, pace: p, changed: watch.New(struct{}{}),
		loops: map[cluster.ClusterID]*loop{}, watches: map[string]*watched{},
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.choices = loadChoices(dir)
	return s, s.load()
}

// Start reads the logs of every cluster the user has read until the stop func it returns.
func (s *Service) Start(context.Context) (func(context.Context) error, error) {
	// Listen before the first look at the clusters, so one that goes between the two
	// is not missed.
	gone := s.db.ListenForChanges(appdb.KeyClusters)
	s.mu.Lock()
	s.started = true
	for id, on := range s.choices {
		if on {
			s.run_UNSAFE(id)
		}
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

// notify says that what the service serves changed.
func (s *Service) notify() {
	s.changed.Sender().Send(struct{}{}) //nolint:errcheck // Send never blocks, and the hub is never closed
}

// SetReading has a cluster's logs read, or read no more. What was learnt of them is kept.
func (s *Service) SetReading(ctx context.Context, id cluster.ClusterID, on bool) error {
	c, err := s.clusters.Clusters().Get(ctx, id)
	switch {
	case err != nil:
		return err
	case c == nil || c.DeletionRequestedAt != nil:
		return fmt.Errorf("%w: no such cluster", ErrInvalid)
	}
	s.choosing.Lock()
	defer s.choosing.Unlock()
	ended, err := s.choose(id, on)
	if err != nil {
		return err
	}
	ended.wait()
	s.notify()
	return nil
}

// choose keeps the user's choice and starts or stops the cluster's loop by it. It answers
// the loop it stopped, if any.
func (s *Service) choose(id cluster.ClusterID, on bool) (*loop, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, ErrStopping
	}
	if was, decided := s.choices[id]; decided && was == on {
		return nil, nil
	}
	choices := maps.Clone(s.choices)
	choices[id] = on
	if err := saveChoices(s.dir, choices); err != nil {
		return nil, err
	}
	s.choices = choices
	if !on {
		return s.stop_UNSAFE(id), nil
	}
	if s.started {
		s.run_UNSAFE(id)
	}
	return nil, nil
}

// dropOrphans forgets each cluster that is gone or going. One that cannot be read is kept.
func (s *Service) dropOrphans() {
	s.mu.Lock()
	held := maps.Clone(s.choices)
	for _, w := range s.watches {
		held[w.src.ClusterID] = false
	}
	s.mu.Unlock()
	for id := range held {
		c, err := s.clusters.Clusters().Get(s.ctx, id)
		if err != nil || (c != nil && c.DeletionRequestedAt == nil) {
			continue
		}
		s.drop(id)
	}
}

// drop stops the reading of a cluster and deletes what was learnt of it.
func (s *Service) drop(id cluster.ClusterID) {
	s.choosing.Lock()
	defer s.choosing.Unlock()
	s.mu.Lock()
	ended := s.stop_UNSAFE(id)
	if _, decided := s.choices[id]; decided {
		delete(s.choices, id)
		if err := saveChoices(s.dir, s.choices); err != nil {
			slog.Warn("logwatch: the choice for a cluster that is gone was not removed", "err", err)
		}
	}
	s.mu.Unlock()
	ended.wait()
	for _, w := range s.watchesOf(id) {
		s.forget(w)
	}
	s.notify()
}

// forget deletes what was learnt of a service that has no reader.
func (s *Service) forget(w *watched) {
	s.mu.Lock()
	delete(s.watches, w.id)
	s.mu.Unlock()
	if err := w.remove(); err != nil {
		slog.Warn("logwatch: what was learnt of a service that is gone was not removed", "err", err)
	}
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

// watchesOf is every service held of a cluster, by namespace, name and kind.
func (s *Service) watchesOf(id cluster.ClusterID) []*watched {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*watched
	for _, w := range s.watches {
		if w.src.ClusterID == id {
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b *watched) int { return compareSources(a.src, b.src) })
	return out
}

func compareSources(a, b Source) int {
	return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Kind, b.Kind))
}

// Clusters is every cluster whose logs are read, by id.
func (s *Service) Clusters() []cluster.ClusterID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.loops))
}

// List is every service whose logs are read now, cluster by cluster.
func (s *Service) List() []Watch {
	var out []Watch
	now := s.pace.now()
	for _, id := range s.Clusters() {
		for _, w := range s.watchesOf(id) {
			if served := w.served(now); !served.Gone {
				out = append(out, served)
			}
		}
	}
	return out
}

// Patterns is every kind of error and warning a service wrote, most entries first.
func (s *Service) Patterns(id string) ([]Pattern, error) {
	w, err := s.watched(id)
	if err != nil {
		return nil, err
	}
	return w.patterns(), nil
}

// State is what the logs of a cluster say.
func (s *Service) State(id cluster.ClusterID) State {
	var out State
	s.mu.Lock()
	if on, decided := s.choices[id]; decided {
		out.Reading = &on
	}
	if l := s.loops[id]; l != nil {
		out.Trouble, out.Skipped = l.trouble, l.skipped
	}
	s.mu.Unlock()
	now := s.pace.now()
	for _, w := range s.watchesOf(id) {
		out.Services = append(out.Services, w.served(now))
		out.Patterns = append(out.Patterns, w.patterns()...)
	}
	out.PatternCount = len(out.Patterns)
	slices.SortFunc(out.Patterns, compareShown)
	out.Patterns = out.Patterns[:min(len(out.Patterns), MaxPatterns)]
	return out
}

// compareShown orders patterns as a State holds them.
func compareShown(a, b Pattern) int {
	first := func(p Pattern) int {
		if p.Mark == logdetect.MarkImportant {
			return 0
		}
		return 1
	}
	return cmp.Or(cmp.Compare(first(a), first(b)), b.Last.Compare(a.Last), cmp.Compare(a.WatchID, b.WatchID), cmp.Compare(a.ID, b.ID))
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

// Signs is what is unusual in the log of each service of a cluster, and why it cannot be
// told: "" while the cluster answers. ErrNotFound when the cluster's logs are not read.
func (s *Service) Signs(id cluster.ClusterID) (signs []ServiceSigns, trouble string, err error) {
	s.mu.Lock()
	l := s.loops[id]
	if l != nil {
		trouble = l.trouble
	}
	s.mu.Unlock()
	switch {
	case l == nil:
		return nil, "", ErrNotFound
	case trouble != "":
		return nil, trouble, nil
	}
	now := s.pace.now()
	for _, w := range s.watchesOf(id) {
		if served := w.served(now); !served.Gone {
			signs = append(signs, ServiceSigns{Watch: served, Signs: w.signs(now)})
		}
	}
	return signs, "", nil
}

// Changes receives now and after each change to what the service serves, until the
// func it returns is called. Notices coalesce.
func (s *Service) Changes() (<-chan struct{}, func()) {
	rx := s.changed.Receiver()
	return rx.Chan(), rx.Close
}

// WatchState is a state watch of State.
func (s *Service) WatchState(ctx context.Context, id cluster.ClusterID) (*cluster.Stream[State], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, ErrStopping
	}
	s.wg.Add(1)
	return cluster.NewStream(ctx, func(ctx context.Context, out chan<- State) error {
		defer s.wg.Done()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(s.ctx, cancel)()
		changes, done := s.Changes()
		defer done()
		var sent *State
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-changes:
			}
			next := s.State(id)
			if sent != nil && reflect.DeepEqual(*sent, next) {
				continue
			}
			select {
			case <-ctx.Done(): // coverage:ignore a subscriber that leaves while a frame waits unread; no test can order its leaving after the read
				return nil
			case out <- next:
				sent = &next
			}
		}
	}), nil
}
