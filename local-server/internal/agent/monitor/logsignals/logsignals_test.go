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

package logsignals

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amorey/gochan/watch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/agent/monitor"
	"github.com/kubetail-org/kubetail/local-server/internal/appdb/appdbtest"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/apimeta"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/testutil"
	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logwatch"
	"github.com/kubetail-org/kubetail/local-server/internal/services/notifications"
)

var t0 = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

var web = logwatch.Watch{ID: "w1", Source: logwatch.Source{ClusterID: "c1", Kind: logs.SourceDeployment, Namespace: "shop", Name: "web"}}

// fakeWatches is the watched services as the integration reads them.
type fakeWatches struct {
	hub *watch.Hub[struct{}]

	mu      sync.Mutex
	watches []logwatch.Watch
	signs   []logwatch.Sign
	trouble string
	err     error
}

func newWatches() *fakeWatches {
	return &fakeWatches{hub: watch.New(struct{}{}), watches: []logwatch.Watch{web}}
}

func (f *fakeWatches) List() []logwatch.Watch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.watches
}

func (f *fakeWatches) Signs(id string) ([]logwatch.Sign, string, error) {
	if id != web.ID {
		return nil, "", logwatch.ErrNotFound
	}
	return f.signs, f.trouble, f.err
}

func (f *fakeWatches) Changes() (<-chan struct{}, func()) {
	rx := f.hub.Receiver()
	return rx.Chan(), rx.Close
}

func (f *fakeWatches) set(t *testing.T, watches ...logwatch.Watch) {
	f.mu.Lock()
	f.watches = watches
	f.mu.Unlock()
	require.NoError(t, f.hub.Sender().Send(struct{}{}))
}

// fakeClusters is a cluster service whose active cache mirrors server-1, or cannot be
// read.
type fakeClusters struct {
	cluster.Service
	err error
}

func (f fakeClusters) CachedData() cluster.CachedData { return fakeData{err: f.err} }

type fakeData struct {
	cluster.CachedData
	err error
}

func (f fakeData) ReadActive(_ context.Context, id cluster.ClusterID, _ string, _, _ int, read func(cluster.CacheReading, cluster.ActiveCluster) error) error {
	if f.err != nil {
		return f.err
	}
	return read(cluster.CacheReading{}, cluster.ActiveCluster{Cache: &cluster.ClusterCache{Spec: cluster.ClusterCacheSpec{ServerUID: "server-1", ClusterID: id}}})
}

func target(t *testing.T, i monitor.Integration) monitor.Target {
	t.Helper()
	targets, err := i.ListTargets(t.Context())
	require.NoError(t, err)
	require.Len(t, targets, 1)
	return targets[0]
}

func TestAWatchedServiceIsATargetInItsCluster(t *testing.T) {
	r := Register(newWatches(), fakeClusters{})
	assert.Equal(t, monitor.Target{Key: "c1/w1", Label: "Logs of Deployment shop/web"}, target(t, r.Integration))
	assert.Equal(t, apimeta.ClusterID("c1"), r.ClusterOf("c1/w1"))

	db := appdbtest.Open(t)
	notes, err := notifications.New(db, time.Hour)
	require.NoError(t, err)
	defer notes.Close()
	m, err := monitor.New(db, notes, r)
	require.NoError(t, err, "the core takes the registration")
	require.NoError(t, m.Close())
}

func TestTheTargetsChangeWithTheWatchesAlone(t *testing.T) {
	w := newWatches()
	ctx, stop := context.WithCancel(t.Context())
	changed := Register(w, fakeClusters{}).Integration.ListenForTargetChanges(ctx)
	testutil.Recv(t, changed, "the first listing")
	w.set(t, web)
	api := web
	api.ID = "w2"
	w.set(t, web, api)
	testutil.Recv(t, changed, "another service")
	w.set(t, web, api)
	// A negative assertion: what the service learns is no change of targets.
	testutil.NoRecv(t, changed, 20*time.Millisecond, "the same services")
	stop()
}

func TestEachSignIsItsSignal(t *testing.T) {
	w := newWatches()
	w.signs = []logwatch.Sign{
		{Kind: logdetect.SignImportant, Pattern: logwatch.Pattern{ID: 7, Text: "payment lost", Sample: "payment lost: no funds", Count: 3, First: t0, Mark: logdetect.MarkImportant}},
		{Kind: logdetect.SignNew, Pattern: logwatch.Pattern{ID: 8, Text: "disk is full", Count: 5, First: t0}},
		{Kind: logdetect.SignBurst, Usual: 10, Limit: 30, Top: []logwatch.Pattern{{Text: "timeout"}, {Text: "refused"}}},
	}
	i := Register(w, fakeClusters{}).Integration
	r, err := i.Read(t.Context(), target(t, i))
	require.NoError(t, err)
	workload := map[string]string{"apiGroup": "apps", "kind": "Deployment", "namespace": "shop", "name": "web"}
	marked := maps.Clone(workload)
	marked["marked by the user"] = "important"
	assert.Equal(t, monitor.Reading{UID: "server-1", Observations: []monitor.Observation{
		{
			Signal:  SignalImportant,
			Subject: monitor.Subject{Key: "7", Label: "payment lost", Attributes: marked},
			Detail:  map[string]string{"sample": "payment lost: no funds", "entries": "3", "first seen": "2026-12-30T12:00:00Z"},
		},
		{
			Signal:  SignalNewPattern,
			Subject: monitor.Subject{Key: "8", Label: "disk is full", Attributes: workload},
			Detail:  map[string]string{"sample": "", "entries": "5", "first seen": "2026-12-30T12:00:00Z"},
		},
		{
			Signal:  SignalErrorBurst,
			Subject: monitor.Subject{Key: "errors", Label: "Errors", Attributes: workload},
			Detail: map[string]string{
				"most errors before, in 10 minutes": "10", "errors now, in 10 minutes": "30 or more",
				"written most, 1": "timeout", "written most, 2": "refused",
			},
		},
	}}, r)
}

func TestALogsTextFitsAReading(t *testing.T) {
	hostile := strings.Repeat("\x01\xff", 4<<10)
	w := newWatches()
	w.signs = []logwatch.Sign{
		{Kind: logdetect.SignNew, Pattern: logwatch.Pattern{Text: hostile, Sample: hostile}},
		{Kind: logdetect.SignBurst, Top: []logwatch.Pattern{{Text: hostile}, {Text: hostile}, {Text: hostile}}},
	}
	i := Register(w, fakeClusters{}).Integration
	r, err := i.Read(t.Context(), target(t, i))
	require.NoError(t, err)
	for _, o := range r.Observations {
		assert.LessOrEqual(t, len(o.Subject.Label), monitor.MaxLabelBytes)
		detail, err := json.Marshal(o.Detail)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(detail), 16<<10)
	}
}

func TestALogNotReadIsJudgedByNothing(t *testing.T) {
	down := errors.New("no route")
	for name, c := range map[string]struct {
		trouble  string
		err      error
		clusters fakeClusters
		key      string
		want     monitor.ReadErrorCode
	}{
		"opening":           {trouble: logwatch.TroubleOpening, key: "c1/w1", want: monitor.CodeNotReady},
		"refused":           {trouble: "access denied", key: "c1/w1", want: monitor.CodeUnavailable},
		"watched no more":   {key: "c1/w9", want: monitor.CodeNotReady},
		"removed meanwhile": {err: logwatch.ErrNotFound, key: "c1/w1", want: monitor.CodeNotReady},
		"cluster down":      {clusters: fakeClusters{err: down}, key: "c1/w1", want: monitor.CodeUnavailable},
	} {
		w := newWatches()
		w.trouble, w.err = c.trouble, c.err
		_, err := Register(w, c.clusters).Integration.Read(t.Context(), monitor.Target{Key: c.key})
		re, ok := errors.AsType[*monitor.ReadError](err)
		require.True(t, ok, name)
		assert.Equal(t, c.want, re.Code, name)
	}
}
