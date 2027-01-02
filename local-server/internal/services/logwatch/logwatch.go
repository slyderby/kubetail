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

// The most patterns a State holds: of errors and warnings, and of other entries.
const (
	MaxPatterns = 1000
	MaxOrdinary = 1000
)

var (
	// ErrNotFound is a service, a pattern or a cluster whose logs are not read.
	ErrNotFound = errors.New("logwatch: not found")
	// ErrInvalid is a cluster Kubetail does not have, or a rule that cannot hold.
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
	// Patterns is what the services wrote: the errors and the warnings, then the rest, up
	// to MaxPatterns and MaxOrdinary of the PatternCount and the OrdinaryCount there are.
	// Of each, those with a rule come first, then those written last.
	Patterns      []Pattern
	PatternCount  int
	OrdinaryCount int
}

// Pattern is one kind of entry a service writes.
type Pattern struct {
	WatchID     string          // the service's
	ID          int64           // unique within its service
	Text        string          // its words, logdetect's wildcard where they vary
	Sample      string          // its first entry, redacted as a model reads it
	Level       logdetect.Level // of its worst entry
	Count       int
	First, Last time.Time
	Fields      []string // what its entries can be counted by
	Rule        logdetect.Rule
	Now         *logdetect.Reach // the step of its rule it is at now, nil for none
	Reached     *logdetect.Reach // the last it came to, nil for none
	Suggestion  *Suggestion      // nil until a model made one
}

// Suggestion is what a model would have the user say of a pattern. It changes nothing.
type Suggestion struct {
	Mark   logdetect.Mark `json:"mark"`
	Reason string         `json:"reason"`
	// Repeats is whether many entries at once matter though one does not, and CountBy the
	// field to count them by, "" for all together.
	Repeats bool   `json:"repeats,omitempty"`
	CountBy string `json:"countBy,omitempty"`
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
	Pattern Pattern          // zero for a burst
	Reached *logdetect.Reach // for a pattern that repeats, the step it came to
	Usual   int              // for a burst, the most errors a window held before it
	Limit   int              // for a burst, the errors a window holds at least
	// Top is, for a burst, what the service wrote most while it lasted.
	Top []Pattern
}

// Logs reads a service's log: the log service.
type Logs interface {
	TailFromCursor(ctx context.Context, id cluster.ClusterID, q logs.TailRequest) (logs.TailResponse, error)
	Fetch(ctx context.Context, id cluster.ClusterID, q logs.FetchRequest) (logs.FetchResponse, error)
}

// pace is how the service measures time, which a test shortens.
type pace struct {
	now func() time.Time
	// beat is how often a cluster's services are looked for and shown, and a reader
	// notes that it reads.
	beat   time.Duration
	save   time.Duration // how often what was learnt is written
	retry  time.Duration // how long a tail that ended waits before it is opened again
	recall time.Duration // the longest a preview reads a log back
}

// wallClock is the time with no monotonic reading, which does not advance while the
// machine sleeps.
func wallClock() time.Time { return time.Now().Round(0) }

var defaultPace = pace{now: wallClock, beat: 5 * time.Second, save: 10 * time.Minute, retry: 30 * time.Second, recall: 20 * time.Second}

// Service reads the logs of each cluster the user has it read.
type Service struct {
	dir      string
	db       *appdb.DB
	clusters cluster.Service
	logs     Logs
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
	shared  map[cluster.ClusterID][]logdetect.SharedRule // the rules that hold in every service of a cluster

	// sharing orders the changes to rules, each of which may reach every service.
	sharing sync.Mutex
	// recalls holds the pattern whose past was read last; a receive takes it, and the send
	// that gives it back lets the next one read.
	recalls chan recalled
}

// New is the service over the files in dir. A file it cannot read is left alone and what
// it holds is learnt anew.
func New(dir string, db *appdb.DB, clusters cluster.Service, read Logs) (*Service, error) {
	return newService(dir, db, clusters, read, defaultPace)
}

func newService(dir string, db *appdb.DB, clusters cluster.Service, read Logs, p pace) (*Service, error) {
	s := &Service{
		dir: dir, db: db, clusters: clusters, logs: read, pace: p, changed: watch.New(struct{}{}),
		loops: map[cluster.ClusterID]*loop{}, watches: map[string]*watched{},
		recalls: make(chan recalled, 1),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.recalls <- recalled{}
	s.choices, s.shared = loadChoices(dir), loadShared(dir)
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
	for id := range s.shared {
		held[id] = false
	}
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
	if _, held := s.shared[id]; held {
		delete(s.shared, id)
		if err := saveShared(s.dir, s.shared); err != nil {
			slog.Warn("logwatch: the rules of a cluster that is gone were not removed", "err", err)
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

// Patterns is every kind of entry a service wrote, most entries first.
func (s *Service) Patterns(id string) ([]Pattern, error) {
	w, err := s.watched(id)
	if err != nil {
		return nil, err
	}
	return w.patterns(s.pace.now()), nil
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
	var ordinary []Pattern
	for _, w := range s.watchesOf(id) {
		out.Services = append(out.Services, w.served(now))
		for _, p := range w.patterns(now) {
			if p.Level < logdetect.LevelWarn {
				ordinary = append(ordinary, p)
			} else {
				out.Patterns = append(out.Patterns, p)
			}
		}
	}
	out.PatternCount, out.OrdinaryCount = len(out.Patterns), len(ordinary)
	slices.SortFunc(out.Patterns, compareShown)
	slices.SortFunc(ordinary, compareShown)
	out.Patterns = append(out.Patterns[:min(len(out.Patterns), MaxPatterns)], ordinary[:min(len(ordinary), MaxOrdinary)]...)
	return out
}

// compareShown orders patterns as a State holds them.
func compareShown(a, b Pattern) int {
	first := func(p Pattern) int {
		if !p.Rule.Empty() {
			return 0
		}
		return 1
	}
	return cmp.Or(cmp.Compare(first(a), first(b)), b.Last.Compare(a.Last), cmp.Compare(a.WatchID, b.WatchID), cmp.Compare(a.ID, b.ID))
}

// Suggest keeps what a model would have the user say of a pattern.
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
