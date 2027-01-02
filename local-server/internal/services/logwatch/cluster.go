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

package logwatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/appdb"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/atomicjson"
	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
)

const (
	// maxServices is the most services of a cluster read at once: each is a tail of its
	// own.
	maxServices = 300
	// maxStarts is how many of a cluster's readers start in one look, since each reads a
	// day's log first.
	maxStarts = 10
	// forgetAfter is how long after its last pod went what a service taught is kept.
	forgetAfter = 7 * 24 * time.Hour
)

// The bounds of the read that finds a cluster's services.
const (
	maxFound      = 20_000
	maxFoundBytes = 8 << 20
)

// servicesSQL is every workload that runs until stopped and has a pod: a Deployment's pods
// are its ReplicaSets'.
const servicesSQL = `SELECT DISTINCT w.kind, w.namespace, w.name, w.uid
FROM objects p
JOIN objects c ON c.uid = p.owner_uid
JOIN objects w ON w.uid = CASE c.kind WHEN 'ReplicaSet' THEN c.owner_uid ELSE c.uid END
WHERE p.api_version = 'v1' AND p.kind = 'Pod'
AND w.api_version = 'apps/v1' AND w.kind IN ('Deployment', 'StatefulSet', 'DaemonSet')
ORDER BY w.namespace, w.name, w.kind`

var kindOf = map[string]logs.SourceKind{
	"Deployment": logs.SourceDeployment, "StatefulSet": logs.SourceStatefulSet, "DaemonSet": logs.SourceDaemonSet,
}

// loop finds the services of one cluster and keeps a reader on each.
type loop struct {
	id cluster.ClusterID
	// stop ends it and its readers, which closes done.
	stop context.CancelFunc
	done chan struct{}

	// The service's mu guards the rest.
	trouble string
	skipped int // the services past maxServices
}

// wait returns once a loop that was stopped has ended; at once for no loop.
func (l *loop) wait() {
	if l != nil {
		<-l.done
	}
}

// run_UNSAFE starts the loop of a cluster; s.mu is held, which orders it against the stop.
func (s *Service) run_UNSAFE(id cluster.ClusterID) {
	ctx, cancel := context.WithCancel(s.ctx)
	l := &loop{id: id, stop: cancel, done: make(chan struct{}), trouble: TroubleOpening}
	s.loops[id] = l
	s.wg.Go(func() {
		defer close(l.done)
		defer cancel()
		s.follow(ctx, l)
	})
}

// stop_UNSAFE stops the loop of a cluster, if it has one, and answers it to wait for.
func (s *Service) stop_UNSAFE(id cluster.ClusterID) *loop {
	l := s.loops[id]
	if l != nil {
		l.stop()
		delete(s.loops, id)
	}
	return l
}

// follow looks at the cluster each beat until ctx ends, then waits for its readers.
func (s *Service) follow(ctx context.Context, l *loop) {
	beat := time.NewTicker(s.pace.beat)
	defer beat.Stop()
	for {
		s.look(ctx, l)
		s.notify()
		select {
		case <-ctx.Done():
			for _, w := range s.watchesOf(l.id) {
				w.stopReader()
			}
			return
		case <-beat.C:
		}
	}
}

// look reads which services the cluster has now, starts a reader on each that has none
// and stops those of the services that are gone.
func (s *Service) look(ctx context.Context, l *loop) {
	found, err := s.find(ctx, l.id)
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	switch {
	case err == nil:
		l.trouble = ""
	case l.trouble != TroubleOpening || !errors.Is(err, cluster.ErrSyncing):
		l.trouble = troubleUnreachable
	}
	s.mu.Unlock()
	if err != nil {
		return
	}
	held := map[Source]*watched{}
	for _, w := range s.watchesOf(l.id) {
		held[w.src] = w
	}
	// Those held come first: a new one takes no place of a service whose norm is learnt.
	var known, fresh []service
	for _, f := range found {
		if held[f.Source] != nil {
			known = append(known, f)
		} else {
			fresh = append(fresh, f)
		}
	}
	read := slices.Concat(known, fresh)[:min(len(found), maxServices)]
	now, starts := s.pace.now(), 0
	for _, f := range read {
		w := held[f.Source]
		if w == nil {
			w = newWatched(s.dir, appdb.NewID(), f.Source, now)
			s.sharing.Lock()
			s.mu.Lock()
			s.watches[w.id] = w
			s.mu.Unlock()
			w.share(s.sharedOf(l.id))
			s.sharing.Unlock()
		}
		delete(held, f.Source)
		w.found(f.uid)
		if w.stop == nil && starts < maxStarts {
			starts++
			s.startReader(ctx, l, w)
		}
	}
	for _, w := range held {
		w.stopReader()
		gone := now.Sub(w.lost(now))
		s.saved(w)
		if gone >= forgetAfter {
			s.forget(w)
		}
	}
	s.mu.Lock()
	l.skipped = len(found) - len(read)
	s.mu.Unlock()
}

// service is a service as the cluster has it now.
type service struct {
	Source
	uid string
}

// find is every service the cluster's cache has a pod of.
func (s *Service) find(ctx context.Context, id cluster.ClusterID) ([]service, error) {
	var found []service
	err := s.clusters.CachedData().ReadActive(ctx, id, "", maxFound, maxFoundBytes, func(r cluster.CacheReading, _ cluster.ActiveCluster) error {
		res, err := r.Query(servicesSQL)
		for _, row := range res.Rows {
			src := Source{ClusterID: id, Kind: kindOf[cluster.CellText(row[0])], Namespace: cluster.CellText(row[1]), Name: cluster.CellText(row[2])}
			found = append(found, service{Source: src, uid: cluster.CellText(row[3])})
		}
		return err
	})
	return found, err
}

// answers is whether the cluster answered its loop's last look.
func (s *Service) answers(l *loop) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return l.trouble == ""
}

// choicesFile holds the user's choices, in the format choicesVersion. Its name is no
// service's, whose is a UUID.
const (
	choicesFile    = "clusters.json"
	choicesVersion = 1
)

// choices is the user's choices as they are stored.
type choices struct {
	SchemaVersion int                        `json:"schemaVersion"`
	Reading       map[cluster.ClusterID]bool `json:"reading"`
}

// loadChoices is the user's choices. Those that cannot be read are asked for anew.
func loadChoices(dir string) map[cluster.ClusterID]bool {
	f, err := atomicjson.Load[choices](filepath.Join(dir, choicesFile))
	if err == nil && f.Reading != nil && f.SchemaVersion != choicesVersion {
		err = fmt.Errorf("version %d of its file", f.SchemaVersion)
	}
	if err != nil {
		slog.Warn("logwatch: which clusters' logs are read could not be read; none is", "err", err)
	}
	if err != nil || f.Reading == nil {
		return map[cluster.ClusterID]bool{}
	}
	return f.Reading
}

func saveChoices(dir string, reading map[cluster.ClusterID]bool) error {
	return atomicjson.Save(filepath.Join(dir, choicesFile), choices{SchemaVersion: choicesVersion, Reading: reading})
}
