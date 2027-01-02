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

var web = logwatch.Watch{ID: "w1", ClusterID: "c1", Kind: logs.SourceDeployment, Namespace: "shop", Name: "web"}

// fakeLogs is the logs that are read: those of c1, with one service.
type fakeLogs struct {
	hub  *watch.Hub[struct{}]
	left chan struct{} // receives when a listener to the changes leaves

	mu       sync.Mutex
	clusters []cluster.ClusterID
	signs    []logwatch.Sign
	trouble  string // the cluster's
	service  string // the service's trouble
	err      error
}

func newLogs(signs ...logwatch.Sign) *fakeLogs {
	return &fakeLogs{hub: watch.New(struct{}{}), left: make(chan struct{}, 1), clusters: []cluster.ClusterID{"c1"}, signs: signs}
}

func (f *fakeLogs) Clusters() []cluster.ClusterID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clusters
}

func (f *fakeLogs) Signs(cluster.ClusterID) ([]logwatch.ServiceSigns, string, error) {
	w := web
	w.Trouble = f.service
	return []logwatch.ServiceSigns{{Watch: w, Signs: f.signs}}, f.trouble, f.err
}

func (f *fakeLogs) Changes() (<-chan struct{}, func()) {
	rx := f.hub.Receiver()
	return rx.Chan(), func() {
		rx.Close()
		f.left <- struct{}{}
	}
}

func (f *fakeLogs) set(t *testing.T, clusters ...cluster.ClusterID) {
	f.mu.Lock()
	f.clusters = clusters
	f.mu.Unlock()
	require.NoError(t, f.hub.Sender().Send(struct{}{}))
}

// fakeClusters is a cluster service with the cluster c1, called prod, whose active cache
// mirrors server-1, or cannot be read.
type fakeClusters struct {
	cluster.Service
	err error
}

func (f fakeClusters) Clusters() cluster.Clusters { return fakeRecords{err: f.err} }

type fakeRecords struct {
	cluster.Clusters
	err error
}

func (f fakeRecords) Get(_ context.Context, id cluster.ClusterID) (*cluster.Cluster, error) {
	if f.err != nil || id != "c1" {
		return nil, f.err
	}
	return &cluster.Cluster{ID: id, Spec: cluster.ClusterSpec{Name: new("prod")}}, nil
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

func TestAClusterWhoseLogsAreReadIsATarget(t *testing.T) {
	read := newLogs()
	r := Register(read, fakeClusters{})
	assert.Equal(t, monitor.Target{Key: "c1", Label: "Logs of prod"}, target(t, r.Integration))
	assert.Equal(t, apimeta.ClusterID("c1"), r.ClusterOf("c1"))
	read.clusters = append(read.clusters, "gone")
	target(t, r.Integration)
	_, err := Register(read, fakeClusters{err: errors.New("busy")}).Integration.ListTargets(t.Context())
	require.ErrorContains(t, err, "busy")

	db := appdbtest.Open(t)
	notes, err := notifications.New(db, time.Hour)
	require.NoError(t, err)
	defer notes.Close()
	m, err := monitor.New(db, notes, r)
	require.NoError(t, err, "the core takes the registration")
	require.NoError(t, m.Close())
}

func TestTheTargetsChangeWithTheClustersAlone(t *testing.T) {
	read := newLogs()
	ctx, stop := context.WithCancel(t.Context())
	changed := Register(read, fakeClusters{}).Integration.ListenForTargetChanges(ctx)
	testutil.Recv(t, changed, "the first listing")
	read.set(t, "c1")
	read.set(t, "c1", "c2")
	testutil.Recv(t, changed, "another cluster")
	read.set(t, "c1", "c2")
	// A negative assertion: what the service learns is no change of targets.
	testutil.NoRecv(t, changed, 20*time.Millisecond, "the same clusters")
	stop()
	testutil.Recv(t, read.left, "the listener's end")
}

func TestEachSignIsItsSignal(t *testing.T) {
	signs := []logwatch.Sign{
		{Kind: logdetect.SignImportant, Pattern: logwatch.Pattern{ID: 7, Text: "payment lost", Sample: "payment lost: no funds", Count: 3, First: t0, Rule: logdetect.Rule{Mark: logdetect.MarkImportant}}},
		{Kind: logdetect.SignNew, Pattern: logwatch.Pattern{ID: 8, Text: "disk is full", Count: 5, First: t0}},
		{Kind: logdetect.SignBurst, Usual: 10, Limit: 30, Top: []logwatch.Pattern{{Text: "timeout"}, {Text: "refused"}}},
	}
	read := newLogs(signs...)
	i := Register(read, fakeClusters{}).Integration
	r, err := i.Read(t.Context(), target(t, i))
	require.NoError(t, err)
	workload := map[string]string{"apiGroup": "apps", "kind": "Deployment", "namespace": "shop", "name": "web"}
	marked := maps.Clone(workload)
	marked["marked by the user"] = "important"
	assert.Equal(t, monitor.Reading{UID: "server-1", Observations: []monitor.Observation{
		{
			Signal:  SignalImportant,
			Subject: monitor.Subject{Key: "w1/7", Label: "shop/web: payment lost", Attributes: marked},
			Detail:  map[string]string{"sample": "payment lost: no funds", "entries": "3", "first seen": "2026-12-30T12:00:00Z"},
		},
		{
			Signal:  SignalNewPattern,
			Subject: monitor.Subject{Key: "w1/8", Label: "shop/web: disk is full", Attributes: workload},
			Detail:  map[string]string{"sample": "", "entries": "5", "first seen": "2026-12-30T12:00:00Z"},
		},
		{
			Signal:  SignalErrorBurst,
			Subject: monitor.Subject{Key: "w1/errors", Label: "shop/web: errors", Attributes: workload},
			Detail: map[string]string{
				"most errors before, in 10 minutes": "10", "errors now, in 10 minutes": "30 or more",
				"written most, 1": "timeout", "written most, 2": "refused",
			},
		},
	}}, r)

	// Nothing says that it stopped while the service's log is not read.
	read.service = "access denied"
	r, err = i.Read(t.Context(), target(t, i))
	require.NoError(t, err)
	assert.Equal(t, monitor.Reading{UID: "server-1", Recovering: []monitor.Recovery{
		{Signal: SignalImportant, SubjectKey: "w1/7"}, {Signal: SignalNewPattern, SubjectKey: "w1/8"}, {Signal: SignalErrorBurst, SubjectKey: "w1/errors"},
	}}, r)
}

// An entry that repeats is a warning, and critical at its rule's highest step.
func TestAnEntryThatRepeatsIsAsLoudAsTheStepItCameTo(t *testing.T) {
	rule := logdetect.Rule{
		Mark: logdetect.MarkUnimportant, CountBy: "user",
		Steps: []logdetect.Step{{Importance: logdetect.ImportanceWarning, Count: 20, Seconds: 300}, {Importance: logdetect.ImportanceImportant, Count: 50, Seconds: 5400}},
	}
	at := func(step logdetect.Importance, rule logdetect.Rule) monitor.Observation {
		t.Helper()
		i := Register(newLogs(logwatch.Sign{
			Kind:    logdetect.SignRepeats,
			Pattern: logwatch.Pattern{ID: 7, Text: "code is invalid", Sample: "code is invalid", Count: 60, First: t0, Rule: rule},
			Reached: &logdetect.Reach{Importance: step, At: t0, Value: "u-1", Count: 23},
		}), fakeClusters{}).Integration
		r, err := i.Read(t.Context(), target(t, i))
		require.NoError(t, err)
		require.Len(t, r.Observations, 1)
		return r.Observations[0]
	}
	warning := at(logdetect.ImportanceWarning, rule)
	assert.Equal(t, SignalRepeats, warning.Signal)
	assert.Equal(t, "w1/7", warning.Subject.Key)
	assert.Empty(t, warning.Severity, "its signal's")
	assert.Equal(t, map[string]string{
		"sample": "code is invalid", "entries": "60", "first seen": "2026-12-30T12:00:00Z",
		"the user's step": "warning at 20 entries in 5m0s", "counted for": "user u-1",
	}, warning.Detail)
	important := at(logdetect.ImportanceImportant, logdetect.Rule{Steps: rule.Steps})
	assert.Equal(t, monitor.SeverityCritical, important.Severity)
	assert.Equal(t, "important at 50 entries in 1h30m0s", important.Detail["the user's step"])
	assert.NotContains(t, important.Detail, "counted for")
}

func TestALogsTextFitsAReading(t *testing.T) {
	hostile := strings.Repeat("\x01\xff", 4<<10)
	i := Register(newLogs(
		logwatch.Sign{Kind: logdetect.SignNew, Pattern: logwatch.Pattern{Text: hostile, Sample: hostile}},
		logwatch.Sign{Kind: logdetect.SignBurst, Top: []logwatch.Pattern{{Text: hostile}, {Text: hostile}, {Text: hostile}}},
	), fakeClusters{}).Integration
	r, err := i.Read(t.Context(), target(t, i))
	require.NoError(t, err)
	for _, o := range r.Observations {
		assert.LessOrEqual(t, len(o.Subject.Label), monitor.MaxLabelBytes)
		detail, err := json.Marshal(o.Detail)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(detail), 16<<10)
	}
}

func TestAClusterNotReadIsJudgedByNothing(t *testing.T) {
	for name, c := range map[string]struct {
		trouble  string
		err      error
		clusters fakeClusters
		want     monitor.ReadErrorCode
	}{
		"opening":      {trouble: logwatch.TroubleOpening, want: monitor.CodeNotReady},
		"no answer":    {trouble: "the cluster does not answer", want: monitor.CodeUnavailable},
		"read no more": {err: logwatch.ErrNotFound, want: monitor.CodeNotReady},
		"cluster down": {clusters: fakeClusters{err: errors.New("no route")}, want: monitor.CodeUnavailable},
	} {
		read := newLogs()
		read.trouble, read.err = c.trouble, c.err
		_, err := Register(read, c.clusters).Integration.Read(t.Context(), monitor.Target{Key: "c1"})
		re, ok := errors.AsType[*monitor.ReadError](err)
		require.True(t, ok, name)
		assert.Equal(t, c.want, re.Code, name)
	}
}
