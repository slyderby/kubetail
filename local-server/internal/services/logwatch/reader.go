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
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/logline"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs/refusal"
)

const (
	// lookBack is how far back every tail starts, past the last line read of each
	// container: a new watch learns a quiet service's norm at once, and a tail that
	// was cut short leaves no line unread.
	lookBack = 24 * time.Hour
	// maxSilence is how long between two beats nothing counts as missed.
	maxSilence = 5 * time.Minute
	// settle is how long an entry waits for the rest of its stack trace.
	settle = 5 * time.Second
	// maxMessage is the most of a line read, in bytes: a pattern is made of less.
	maxMessage = 8 << 10
)

// TroubleOpening is the trouble of a service, and of a cluster, until it is first read.
const TroubleOpening = "Kubetail is connecting to the logs"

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

// startReader keeps w's log read until w's stop or the loop's end.
func (s *Service) startReader(ctx context.Context, l *loop, w *watched) {
	ctx, cancel := context.WithCancel(ctx)
	w.stop, w.done = cancel, make(chan struct{})
	done := w.done
	s.wg.Go(func() {
		defer close(done)
		defer cancel()
		s.read(ctx, l, w)
	})
}

// read tails w's log until ctx ends, opening it again each time it ends. While the cluster
// does not answer it opens none.
func (s *Service) read(ctx context.Context, l *loop, w *watched) {
	defer s.saved(w)
	for {
		if !s.answers(l) {
			w.setTrouble(troubleUnreachable)
		} else if err := s.tail(ctx, l, w); ctx.Err() == nil {
			w.setTrouble(troubleOf(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.pace.retry):
		}
	}
}

// troubleOf is why a tail ended, for people.
func troubleOf(err error) string {
	if r, ok := refusal.As(err); ok {
		return r.Reason
	}
	slog.Warn("logwatch: a tail ended; opening it again", "err", err)
	return troubleFailed
}

// errEnded is a tail that ended without saying why.
var errEnded = errors.New("the tail ended")

// tail follows w's log past what was read of it until the tail ends, and answers why.
func (s *Service) tail(ctx context.Context, l *loop, w *watched) error {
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
	s.beat(l, w)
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
			s.beat(l, w)
			if now.Sub(lastSave) >= s.pace.save {
				lastSave = now
				s.saved(w)
			}
		}
	}
}

// containerOf names the container a line came from.
func containerOf(r *logline.Record) string { return r.Stream.PodName + "/" + r.Stream.ContainerName }

// beat notes that w's log is being read, when its cluster answers.
func (s *Service) beat(l *loop, w *watched) {
	if s.answers(l) {
		w.reading(s.pace.now())
	} else {
		w.setTrouble(troubleUnreachable)
	}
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
