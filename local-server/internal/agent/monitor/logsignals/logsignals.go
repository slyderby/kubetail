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

// Package logsignals is the monitor's integration over the watched logs: a target per
// watched service, and a signal for each thing unusual in its log. What is unusual is
// services/logwatch's to say.
package logsignals

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kubetail-org/kubetail/local-server/internal/agent/monitor"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/apimeta"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
	"github.com/kubetail-org/kubetail/local-server/internal/services/cluster"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logs"
	"github.com/kubetail-org/kubetail/local-server/internal/services/logwatch"
)

// Name is the integration's name, as monitor_targets.integration holds it.
const Name = "logs"

// cadence is how often a watched service is read.
const cadence = 30 * time.Second

// The signals, each named with the integration.
const (
	SignalImportant  = Name + ".important"
	SignalNewPattern = Name + ".new_pattern"
	SignalErrorBurst = Name + ".error_burst"
)

// resolveAfter is every signal's resolve-after window, past the detector's own.
const resolveAfter = 5 * time.Minute

// Signals is each signal the integration can find. Each opens at once: the detector has
// counted already.
var Signals = []monitor.Signal{
	{Name: SignalImportant, Label: "Important log entry", ResolveAfter: resolveAfter, Severity: monitor.SeverityCritical},
	{Name: SignalNewPattern, Label: "New kind of log entry", ResolveAfter: resolveAfter, Severity: monitor.SeverityWarning},
	{Name: SignalErrorBurst, Label: "Burst of log errors", ResolveAfter: resolveAfter, Severity: monitor.SeverityWarning},
}

var signalOf = map[logdetect.SignKind]string{
	logdetect.SignImportant: SignalImportant,
	logdetect.SignNew:       SignalNewPattern,
	logdetect.SignBurst:     SignalErrorBurst,
}

// The bytes a value may take as JSON, which keep a reading inside the monitor's bounds.
const (
	maxAttributeJSON = 900
	maxSampleJSON    = 8 << 10
	maxTextJSON      = 1 << 10
)

// Watches is the watched services as the integration reads them: the logwatch service.
type Watches interface {
	List() []logwatch.Watch
	Signs(id string) ([]logwatch.Sign, string, error)
	Changes() (<-chan struct{}, func())
}

// Register is the integration's registration, over the watched services and the cluster
// service that says which server each is on.
func Register(watches Watches, clusters cluster.Service) monitor.Registration {
	return monitor.Registration{Name: Name, Cadence: cadence, Signals: Signals, Integration: &integration{watches: watches, clusters: clusters}, ClusterOf: ClusterOf}
}

// A target's key is its cluster's id and its watch's, so the cluster is read from the key
// of a service watched no more.

func targetKey(w logwatch.Watch) string { return string(w.ClusterID) + "/" + w.ID }

// ClusterOf is the cluster a target's key names.
func ClusterOf(key string) apimeta.ClusterID {
	id, _, _ := strings.Cut(key, "/")
	return apimeta.ClusterID(id)
}

func watchOf(key string) string {
	_, id, _ := strings.Cut(key, "/")
	return id
}

type integration struct {
	watches  Watches
	clusters cluster.Service
}

// ListTargets lists every watched service.
func (i *integration) ListTargets(context.Context) ([]monitor.Target, error) {
	var targets []monitor.Target
	for _, w := range i.watches.List() {
		targets = append(targets, monitor.Target{Key: targetKey(w), Label: monitor.CutLabel(labelOf(w.Source))})
	}
	return targets, nil
}

var kindNames = map[logs.SourceKind]string{
	logs.SourceDeployment: "Deployment", logs.SourceStatefulSet: "StatefulSet", logs.SourceDaemonSet: "DaemonSet",
}

func labelOf(s logwatch.Source) string {
	return "Logs of " + kindNames[s.Kind] + " " + s.Namespace + "/" + s.Name
}

// ListenForTargetChanges receives when a service is watched or watched no more. The
// service tells of every line it learnt from too, which changes no target.
func (i *integration) ListenForTargetChanges(ctx context.Context) <-chan struct{} {
	changes, done := i.watches.Changes()
	out := make(chan struct{}, 1)
	go func() {
		defer done()
		var held []string
		for {
			select {
			case <-ctx.Done():
				return
			case <-changes:
			}
			var keys []string
			for _, w := range i.watches.List() {
				keys = append(keys, targetKey(w))
			}
			if slices.Equal(keys, held) {
				continue
			}
			held = keys
			select {
			case out <- struct{}{}:
			default: // coverage:ignore a notice still unread already says the listing may differ, and no test can hold the send
			}
		}
	}()
	return out
}

// Read takes one reading of the service t names: what is unusual in its log now, on the
// server its cluster's cache mirrors.
func (i *integration) Read(ctx context.Context, t monitor.Target) (monitor.Reading, error) {
	id := watchOf(t.Key)
	watches := i.watches.List()
	at := slices.IndexFunc(watches, func(w logwatch.Watch) bool { return w.ID == id })
	if at < 0 {
		return monitor.Reading{}, &monitor.ReadError{Code: monitor.CodeNotReady, Err: logwatch.ErrNotFound}
	}
	signs, trouble, err := i.watches.Signs(id)
	switch {
	case err != nil:
		return monitor.Reading{}, &monitor.ReadError{Code: monitor.CodeNotReady, Err: err}
	case trouble == logwatch.TroubleOpening:
		return monitor.Reading{}, &monitor.ReadError{Code: monitor.CodeNotReady}
	case trouble != "":
		return monitor.Reading{}, &monitor.ReadError{Code: monitor.CodeUnavailable, Err: errors.New(trouble)}
	}
	var r monitor.Reading
	err = i.clusters.CachedData().ReadActive(ctx, ClusterOf(t.Key), "", 1, 1, func(_ cluster.CacheReading, active cluster.ActiveCluster) error {
		r.UID = active.Cache.Spec.ServerUID
		return nil
	})
	if err != nil {
		return monitor.Reading{}, &monitor.ReadError{Code: monitor.CodeUnavailable, Err: err}
	}
	for _, s := range signs {
		r.Observations = append(r.Observations, monitor.Observation{Signal: signalOf[s.Kind], Subject: subjectOf(s, watches[at].Source), Detail: detailOf(s)})
	}
	return r, nil
}

// subjectOf is the pattern a sign is of, or the whole log for a burst. Its attributes name
// the workload as kubesignals names one, which the Dashboard marks the object by.
func subjectOf(s logwatch.Sign, src logwatch.Source) monitor.Subject {
	attributes := map[string]string{
		"apiGroup": "apps", "kind": kindNames[src.Kind],
		"namespace": monitor.CutJSON(src.Namespace, maxAttributeJSON), "name": monitor.CutJSON(src.Name, maxAttributeJSON),
	}
	if s.Kind == logdetect.SignBurst {
		return monitor.Subject{Key: "errors", Label: "Errors", Attributes: attributes}
	}
	if s.Pattern.Mark != logdetect.MarkNone {
		attributes["marked by the user"] = string(s.Pattern.Mark)
	}
	return monitor.Subject{Key: strconv.FormatInt(s.Pattern.ID, 10), Label: monitor.CutLabel(s.Pattern.Text), Attributes: attributes}
}

func detailOf(s logwatch.Sign) map[string]string {
	if s.Kind == logdetect.SignBurst {
		window := "in " + strconv.Itoa(int(logdetect.DefaultConfig.Window/time.Minute)) + " minutes"
		d := map[string]string{"most errors before, " + window: strconv.Itoa(s.Usual), "errors now, " + window: strconv.Itoa(s.Limit) + " or more"}
		for n, p := range s.Top {
			d["written most, "+strconv.Itoa(n+1)] = monitor.CutJSON(p.Text, maxTextJSON)
		}
		return d
	}
	return map[string]string{
		"sample":     monitor.CutJSON(s.Pattern.Sample, maxSampleJSON),
		"entries":    strconv.Itoa(s.Pattern.Count),
		"first seen": s.Pattern.First.UTC().Format(time.RFC3339),
	}
}
