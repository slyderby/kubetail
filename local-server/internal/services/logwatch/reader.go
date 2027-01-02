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
	"log/slog"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/logline"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/refusal"
)

const (
	// lookBack is how much of a new watch's past is read, so that a quiet service's
	// norm is learnt at once.
	lookBack = 24 * time.Hour
	// catchUp is the most of the log written while Kubetail was not reading that is
	// read after; what is older counts as missed.
	catchUp = time.Hour
	// overlap is how far before the last beat a tail starts, for lines on their way
	// when it ended.
	overlap = time.Minute
	// maxSilence is how long between two beats nothing counts as missed.
	maxSilence = 5 * time.Minute
	// settle is how long an entry waits for the rest of its stack trace.
	settle = 5 * time.Second
	// maxMessage is the most of a line read, in bytes: a pattern is made of less.
	maxMessage = 8 << 10
)

// TroubleOpening is a watch's trouble until its log is first read.
const TroubleOpening = "Kubetail is connecting to the service's logs"

// The words for a log that is not read for a reason no refusal words.
const (
	troubleUnreachable = "the cluster does not answer"
	troubleFailed      = "the service's logs could not be read"
)

// stream is one container's log as its entries are put together.
type stream struct {
	logdetect.Assembler
	touched time.Time // when its last line came, by the service's clock
}

// read tails w's log until ctx ends, opening it again each time it ends.
func (s *Service) read(ctx context.Context, w *watched) {
	for {
		err := s.tail(ctx, w)
		if ctx.Err() != nil {
			s.saved(w)
			return
		}
		trouble := troubleFailed
		if r, ok := refusal.As(err); ok {
			trouble = r.Reason
		} else {
			slog.Warn("logwatch: a tail ended; opening it again", "err", err)
		}
		w.setTrouble(trouble)
		s.notify()
		select {
		case <-ctx.Done():
		case <-time.After(s.pace.retry):
		}
	}
}

// errEnded is a tail that ended without saying why.
var errEnded = errors.New("the tail ended")

// tail follows w's log from where it was last read until the tail ends, and answers why.
func (s *Service) tail(ctx context.Context, w *watched) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	q := w.request(s.pace.now())
	resp, err := s.tails.TailFromCursor(ctx, w.src.ClusterID, q)
	if err != nil {
		return err
	}
	streams := map[string]*stream{}
	defer func() {
		for _, st := range streams {
			w.finish(st)
		}
		s.saved(w)
	}()
	beat := time.NewTicker(s.pace.beat)
	defer beat.Stop()
	s.beat(ctx, w)
	lastSave := s.pace.now()
	for {
		select {
		case f, ok := <-resp.Frames.Frames:
			switch {
			case !ok && resp.Frames.Err() != nil:
				return resp.Frames.Err()
			case !ok:
				return errEnded
			case f.Ended != nil:
				return *f.Ended
			case f.Record != nil:
				name := containerOf(f.Record)
				st := streams[name]
				if st == nil {
					st = &stream{}
					streams[name] = st
				}
				st.touched = s.pace.now()
				w.take(name, st, *f.Record)
			}
		case <-beat.C:
			now := s.pace.now()
			for name, st := range streams {
				if now.Sub(st.touched) >= settle {
					w.finish(st)
					delete(streams, name)
				}
			}
			s.beat(ctx, w)
			if now.Sub(lastSave) >= s.pace.save {
				lastSave = now
				s.saved(w)
			}
		}
	}
}

// containerOf names the container a line came from.
func containerOf(r *logline.Record) string { return r.Stream.PodName + "/" + r.Stream.ContainerName }

// beat notes that w's log is read up to now, when its cluster answers, and shows what
// changed since the last one.
func (s *Service) beat(ctx context.Context, w *watched) {
	err := s.clusters.CachedData().ReadActive(ctx, w.src.ClusterID, "", 1, 1, func(cluster.CacheReading, cluster.ActiveCluster) error { return nil })
	if err != nil {
		w.setTrouble(troubleUnreachable)
	} else {
		w.readTo(s.pace.now())
	}
	s.notify()
}

// saved writes what w learnt. A write that fails is tried again at the next.
func (s *Service) saved(w *watched) {
	if err := w.saveIfChanged(); err != nil {
		slog.Warn("logwatch: what was learnt was not saved", "err", err)
	}
}

// scopeOf is src as the log service reads it: every container of the workload.
func scopeOf(src Source) logs.Scope {
	return logs.Scope{Sources: []logs.ScopeSource{{Namespace: src.Namespace, Kind: src.Kind, Name: src.Name, AllContainers: true}}}
}
