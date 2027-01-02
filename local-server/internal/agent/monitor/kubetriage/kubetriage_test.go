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

package kubetriage

import (
	"context"
	"database/sql"
	"errors"
	"go/build"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/agent/chat"
	"github.com/kubetail-org/kubetail/local-server/internal/agent/monitor"
	"github.com/kubetail-org/kubetail/local-server/internal/agent/monitor/kubesignals"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/apimeta"
	"github.com/kubetail-org/kubetail/local-server/internal/llm"
)

// fakeRuns is the chat service's monitor run, answering res and err and keeping
// what it was asked.
type fakeRuns struct {
	res chat.MonitorResult
	err error

	clusterID apimeta.ClusterID
	serverUID string
	target    llm.Target
	brief     string
	admitted  bool
	// noTools is what MonitorOffersTools answers false for; offersErr fails it.
	noTools   bool
	offersErr error
	// offered is the target MonitorOffersTools was last asked about.
	offered llm.Target
}

func (f *fakeRuns) MonitorOffersTools(_ context.Context, target llm.Target) (bool, error) {
	f.offered = target
	return !f.noTools, f.offersErr
}

func (f *fakeRuns) RunMonitor(ctx context.Context, clusterID apimeta.ClusterID, serverUID string, target llm.Target, brief string, admit chat.Admit) (chat.MonitorResult, error) {
	f.clusterID, f.serverUID, f.target, f.brief = clusterID, serverUID, target, brief
	if f.err != nil {
		return chat.MonitorResult{}, f.err
	}
	ok, err := admit(ctx, nil, f.res.RunID)
	if err != nil {
		return chat.MonitorResult{}, err
	}
	if !ok {
		return chat.MonitorResult{}, chat.ErrMonitoringOff
	}
	f.admitted = true
	return f.res, nil
}

// fakeModels resolves the one model fake/fake-1.
type fakeModels struct{}

func (fakeModels) Resolve(providerID, modelID, effort string) (llm.Target, error) {
	if providerID == "empty" {
		return llm.Target{}, llm.ErrProviderHasNoModels
	}
	if providerID != "fake" || modelID != "fake-1" {
		return llm.Target{}, llm.ErrUnknownModel
	}
	if effort == "max" {
		return llm.Target{}, llm.ErrBadEffort
	}
	return llm.Target{Provider: llm.Provider{ID: providerID}, Model: llm.Model{ID: modelID}, Effort: effort}, nil
}

var model = monitor.TriageModel{ProviderID: "fake", ModelID: "fake-1", Effort: "low"}

// admitAll is an admit that admits, keeping the run id it was handed.
func admitAll(seen *string) monitor.Admit {
	return func(_ context.Context, _ *sql.Tx, runID string) (bool, error) {
		*seen = runID
		return true, nil
	}
}

// A triage's model is checked as the run would take it: the catalog's own
// refusal, or ErrTriageModelHasNoTools for a model the monitor would offer no
// tool, with nothing run.
func TestCheckModelRefusesAModelATriageCannotRun(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		model   monitor.TriageModel
		noTools bool
		want    error
	}{
		"runs":             {model: model},
		"unknown model":    {model: monitor.TriageModel{ProviderID: "fake", ModelID: "gone"}, want: llm.ErrUnknownModel},
		"unlisted effort":  {model: monitor.TriageModel{ProviderID: "fake", ModelID: "fake-1", Effort: "max"}, want: llm.ErrBadEffort},
		"empty provider":   {model: monitor.TriageModel{ProviderID: "empty", ModelID: "x"}, want: llm.ErrProviderHasNoModels},
		"no tools offered": {model: model, noTools: true, want: monitor.ErrTriageModelHasNoTools},
	} {
		t.Run(name, func(t *testing.T) {
			runs := &fakeRuns{noTools: c.noTools}
			err := New(runs, fakeModels{}).For(kubesignals.ClusterOf).CheckModel(t.Context(), c.model)
			if c.want == nil {
				require.NoError(t, err)
				assert.Equal(t, "fake-1", runs.offered.Model.ID, "the tools are those of the model's target")
				return
			}
			assert.ErrorIs(t, err, c.want)
			assert.Empty(t, runs.brief, "nothing ran")
		})
	}
	errRead := errors.New("boom")
	assert.ErrorIs(t, New(&fakeRuns{offersErr: errRead}, fakeModels{}).For(kubesignals.ClusterOf).CheckModel(t.Context(), model), errRead)
}

// A triage is one monitor run on the cluster the target's key names, at the
// incident's server, over the brief on the model picked, its admit the core's.
func TestATriageIsAMonitorRunOnTheTargetsCluster(t *testing.T) {
	runs := &fakeRuns{res: chat.MonitorResult{RunID: "r1", Status: chat.RunSucceeded, Report: "DISMISS\nok"}}
	var seen string

	res, err := New(runs, fakeModels{}).For(kubesignals.ClusterOf).Triage(t.Context(), monitor.Target{Key: "7"}, "uid-1", "look", model, admitAll(&seen))

	require.NoError(t, err)
	assert.Equal(t, monitor.TriageResult{Status: monitor.TriageRunSucceeded, Report: "DISMISS\nok"}, res)
	assert.Equal(t, apimeta.ClusterID("7"), runs.clusterID)
	assert.Equal(t, "uid-1", runs.serverUID)
	assert.Equal(t, "look", runs.brief)
	assert.Equal(t, "fake-1", runs.target.Model.ID)
	assert.Equal(t, "low", runs.target.Effort)
	assert.Equal(t, "r1", seen, "the core's admit is handed the run")
}

// Each way a run ends reads as the core's status, a failed run's code with it.
func TestARunsEndIsTheCoresStatus(t *testing.T) {
	for name, c := range map[string]struct {
		res  chat.MonitorResult
		want monitor.TriageResult
	}{
		"failed":         {chat.MonitorResult{RunID: "r1", Status: chat.RunFailed, Error: "provider"}, monitor.TriageResult{Status: monitor.TriageRunFailed}},
		"cancelled":      {chat.MonitorResult{RunID: "r1", Status: chat.RunCancelled}, monitor.TriageResult{Status: monitor.TriageRunCancelled}},
		"server changed": {chat.MonitorResult{RunID: "r1", Status: chat.RunFailed, ServerChanged: true}, monitor.TriageResult{Status: monitor.TriageRunFailed, Code: monitor.TriageCodeServerChanged}},
	} {
		var seen string
		res, err := New(&fakeRuns{res: c.res}, fakeModels{}).For(kubesignals.ClusterOf).Triage(t.Context(), monitor.Target{Key: "7"}, "uid-1", "look", model, admitAll(&seen))
		require.NoError(t, err, name)
		assert.Equal(t, c.want, res, name)
	}
}

// A run that could not start is a TriageError with the core's code, whatever
// chat called it; a model no longer offered starts none.
func TestARunThatCouldNotStartCarriesItsCode(t *testing.T) {
	for err, want := range map[error]monitor.TriageErrorCode{
		chat.ErrServerChanged:   monitor.TriageCodeServerChanged,
		monitor.ErrTargetMoved:  monitor.TriageCodeServerChanged,
		chat.ErrClusterGone:     monitor.TriageCodeTargetGone,
		chat.ErrMonitoringOff:   monitor.TriageCodeMonitoringOff,
		chat.ErrNoSandbox:       monitor.TriageCodeNoSandbox,
		chat.ErrBadRequest:      monitor.TriageCodeModelUnavailable,
		chat.ErrStopping:        monitor.TriageCodeCancelled,
		context.Canceled:        monitor.TriageCodeCancelled,
		chat.ErrMonitorInFlight: monitor.TriageCodeUnavailable,
		errors.New("disk"):      monitor.TriageCodeUnavailable,
	} {
		var seen string
		_, got := New(&fakeRuns{err: err}, fakeModels{}).For(kubesignals.ClusterOf).Triage(t.Context(), monitor.Target{Key: "7"}, "uid-1", "look", model, admitAll(&seen))
		te, ok := errors.AsType[*monitor.TriageError](got)
		require.True(t, ok, err.Error())
		assert.Equal(t, want, te.Code, err.Error())
		assert.ErrorIs(t, got, err)
	}

	// A model that stopped running between the queue and the run: whatever the
	// catalog says, the triage fails as model_unavailable and asks for no run.
	for _, m := range []monitor.TriageModel{
		{ProviderID: "gone", ModelID: "x"},
		{ProviderID: "fake", ModelID: "fake-1", Effort: "max"},
		{ProviderID: "empty", ModelID: "x"},
	} {
		runs := &fakeRuns{}
		var seen string
		_, err := New(runs, fakeModels{}).For(kubesignals.ClusterOf).Triage(t.Context(), monitor.Target{Key: "7"}, "uid-1", "look", m, admitAll(&seen))
		te, ok := errors.AsType[*monitor.TriageError](err)
		require.True(t, ok, m)
		assert.Equal(t, monitor.TriageCodeModelUnavailable, te.Code, m)
		assert.Empty(t, runs.brief, "no run is asked for")
	}
}

// A triage queued before its context moved takes no run, though no fold has yet
// moved the target's UID: the run reads the server the incident opened on, which
// RunMonitor refuses to insert for once its card names another, and the triage
// fails as server_changed.
func TestATriageReadsNoOtherServer(t *testing.T) {
	runs := &fakeRuns{err: chat.ErrServerChanged}
	var seen string

	_, err := New(runs, fakeModels{}).For(kubesignals.ClusterOf).Triage(t.Context(), monitor.Target{Key: "7"}, "uid-1", "look", model, admitAll(&seen))

	assert.Equal(t, "uid-1", runs.serverUID, "the incident's UID, not the target's current one")
	te, ok := errors.AsType[*monitor.TriageError](err)
	require.True(t, ok)
	assert.Equal(t, monitor.TriageCodeServerChanged, te.Code)
	assert.Empty(t, seen, "nothing was admitted")
}

// The core's brief fits the monitor run's cap, so a brief at its bound is one
// RunMonitor takes.
func TestTheBriefFitsTheMonitorRun(t *testing.T) {
	assert.LessOrEqual(t, monitor.MaxTriageBriefLen, chat.MaxMonitorBriefLen)
}

// The core imports no chat and kubesignals imports none: kubetriage is the one
// package of the monitor that does.
func TestOnlyKubetriageImportsChat(t *testing.T) {
	const chatPkg = "github.com/kubetail-org/kubetail/local-server/internal/agent/chat"
	for _, dir := range []string{"..", "../kubesignals", "../logsignals"} {
		pkg, err := build.ImportDir(dir, 0)
		require.NoError(t, err)
		assert.False(t, slices.Contains(pkg.Imports, chatPkg), dir)
	}
}

// heldRuns is a fakeRuns whose run lasts until it is let go.
type heldRuns struct {
	fakeRuns
	began chan apimeta.ClusterID
	letGo chan struct{}
}

func (h *heldRuns) RunMonitor(_ context.Context, clusterID apimeta.ClusterID, _ string, _ llm.Target, _ string, _ chat.Admit) (chat.MonitorResult, error) {
	h.began <- clusterID
	<-h.letGo
	return chat.MonitorResult{Status: chat.RunSucceeded}, nil
}

// Chat takes one monitor run a cluster, so a triage of another integration's target on
// the same cluster waits its turn, and one on another cluster does not.
func TestTwoIntegrationsTriageOneClusterInTurn(t *testing.T) {
	runs := &heldRuns{began: make(chan apimeta.ClusterID), letGo: make(chan struct{})}
	triagers := New(runs, fakeModels{})
	kube := triagers.For(kubesignals.ClusterOf)
	other := triagers.For(func(key string) apimeta.ClusterID { return apimeta.ClusterID(key[:1]) })
	var wg sync.WaitGroup
	triage := func(ctx context.Context, tr monitor.Triager, key string, want error) {
		wg.Go(func() {
			_, err := tr.Triage(ctx, monitor.Target{Key: key}, "uid-1", "look", model, nil)
			assert.ErrorIs(t, err, want)
		})
	}
	triage(t.Context(), kube, "7", nil)
	assert.Equal(t, apimeta.ClusterID("7"), <-runs.began)
	triage(t.Context(), other, "8/web", nil)
	assert.Equal(t, apimeta.ClusterID("8"), <-runs.began)

	stopped, stop := context.WithCancel(t.Context())
	stop()
	_, err := other.Triage(stopped, monitor.Target{Key: "7/web"}, "uid-1", "look", model, nil)
	te, ok := errors.AsType[*monitor.TriageError](err)
	require.True(t, ok)
	assert.Equal(t, monitor.TriageCodeCancelled, te.Code, "it was waiting its turn")

	triage(t.Context(), other, "7/web", nil)
	runs.letGo <- struct{}{}
	runs.letGo <- struct{}{}
	assert.Equal(t, apimeta.ClusterID("7"), <-runs.began)
	runs.letGo <- struct{}{}
	wg.Wait()
}
