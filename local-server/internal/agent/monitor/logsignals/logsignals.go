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

// Package logsignals is the monitor's integration over the logs: a target per cluster whose
// logs are read, and a signal for each thing unusual in the log of one of its services.
// What is unusual is services/logwatch's to say.
package logsignals

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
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

// cadence is how often a cluster is read.
const cadence = 30 * time.Second

// The signals, each named with the integration.
const (
	SignalImportant  = Name + ".important"
	SignalNewPattern = Name + ".new_pattern"
	SignalErrorBurst = Name + ".error_burst"
	SignalRepeats    = Name + ".repeats"
)

// resolveAfter is every signal's resolve-after window, past the detector's own.
const resolveAfter = 5 * time.Minute

// Signals is each signal the integration can find. Each opens at once: the detector has
// counted already.
var Signals = []monitor.Signal{
	{Name: SignalImportant, Label: "Important log entry", ResolveAfter: resolveAfter, Severity: monitor.SeverityCritical},
	{Name: SignalNewPattern, Label: "New kind of log entry", ResolveAfter: resolveAfter, Severity: monitor.SeverityWarning},
	{Name: SignalErrorBurst, Label: "Burst of log errors", ResolveAfter: resolveAfter, Severity: monitor.SeverityWarning},
	// Critical once the entry comes to its rule's important step.
	{Name: SignalRepeats, Label: "Log entry repeats often", ResolveAfter: resolveAfter, Severity: monitor.SeverityWarning},
}

var signalOf = map[logdetect.SignKind]string{
	logdetect.SignImportant: SignalImportant,
	logdetect.SignNew:       SignalNewPattern,
	logdetect.SignBurst:     SignalErrorBurst,
	logdetect.SignRepeats:   SignalRepeats,
}

// The bytes a value may take as JSON, which keep a reading inside the monitor's bounds.
const (
	maxAttributeJSON = 900
	maxSampleJSON    = 8 << 10
	maxTextJSON      = 1 << 10
)

// Logs is the logs that are read as the integration sees them: the logwatch service.
type Logs interface {
	Clusters() []cluster.ClusterID
	Signs(id cluster.ClusterID) ([]logwatch.ServiceSigns, string, error)
	Changes() (<-chan struct{}, func())
}

// Register is the integration's registration, over the logs and the cluster service that
// says how a cluster is called and which server it is on.
func Register(read Logs, clusters cluster.Service) monitor.Registration {
	return monitor.Registration{Name: Name, Cadence: cadence, Signals: Signals, Integration: &integration{logs: read, clusters: clusters}, ClusterOf: ClusterOf}
}

// ClusterOf is the cluster a target's key names: the key itself.
func ClusterOf(key string) apimeta.ClusterID { return apimeta.ClusterID(key) }

type integration struct {
	logs     Logs
	clusters cluster.Service
}

// ListTargets lists every cluster whose logs are read.
func (i *integration) ListTargets(ctx context.Context) ([]monitor.Target, error) {
	var targets []monitor.Target
	for _, id := range i.logs.Clusters() {
		c, err := i.clusters.Clusters().Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if c != nil {
			targets = append(targets, monitor.Target{Key: string(id), Label: monitor.CutLabel("Logs of " + c.DisplayName())})
		}
	}
	return targets, nil
}

// ListenForTargetChanges receives when a cluster's logs are read, or read no more. The
// service tells of what it learns too, which changes no target.
func (i *integration) ListenForTargetChanges(ctx context.Context) <-chan struct{} {
	changes, done := i.logs.Changes()
	out := make(chan struct{}, 1)
	go func() {
		defer done()
		var held []cluster.ClusterID
		for {
			select {
			case <-ctx.Done():
				return
			case <-changes:
			}
			read := i.logs.Clusters()
			if slices.Equal(read, held) {
				continue
			}
			held = read
			select {
			case out <- struct{}{}:
			default: // coverage:ignore a notice still unread already says the listing may differ, and no test can hold the send
			}
		}
	}()
	return out
}

// Read takes one reading of the cluster t names: what is unusual in the log of each of its
// services now, on the server its cache mirrors. What was unusual in a log that is not read
// now is recovering, since nothing says that it stopped.
func (i *integration) Read(ctx context.Context, t monitor.Target) (monitor.Reading, error) {
	services, trouble, err := i.logs.Signs(ClusterOf(t.Key))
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
	for _, service := range services {
		for _, s := range service.Signs {
			subject := subjectOf(s, service.Watch)
			if service.Trouble != "" {
				r.Recovering = append(r.Recovering, monitor.Recovery{Signal: signalOf[s.Kind], SubjectKey: subject.Key})
			} else {
				r.Observations = append(r.Observations, monitor.Observation{Signal: signalOf[s.Kind], Subject: subject, Detail: detailOf(s), Severity: severityOf(s)})
			}
		}
	}
	return r, nil
}

var kindNames = map[logs.SourceKind]string{
	logs.SourceDeployment: "Deployment", logs.SourceStatefulSet: "StatefulSet", logs.SourceDaemonSet: "DaemonSet",
}

// subjectOf is the pattern a sign is of, or the service's errors for a burst. Its
// attributes name the workload as kubesignals names one, which the Dashboard marks the
// object by.
func subjectOf(s logwatch.Sign, w logwatch.Watch) monitor.Subject {
	attributes := map[string]string{
		"apiGroup": "apps", "kind": kindNames[w.Kind],
		"namespace": monitor.CutJSON(w.Namespace, maxAttributeJSON), "name": monitor.CutJSON(w.Name, maxAttributeJSON),
	}
	key, text := "errors", "errors"
	if s.Kind != logdetect.SignBurst {
		key, text = strconv.FormatInt(s.Pattern.ID, 10), s.Pattern.Text
		if mark := s.Pattern.Rule.Mark; mark != logdetect.MarkNone {
			attributes["marked by the user"] = string(mark)
		}
	}
	return monitor.Subject{Key: w.ID + "/" + key, Label: monitor.CutLabel(w.Namespace + "/" + w.Name + ": " + text), Attributes: attributes}
}

// severityOf is how loud a sign is when that is not its signal's: an entry that came to its
// rule's highest step.
func severityOf(s logwatch.Sign) monitor.Severity {
	if s.Kind == logdetect.SignRepeats && s.Reached.Importance == logdetect.ImportanceImportant {
		return monitor.SeverityCritical
	}
	return ""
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
	d := map[string]string{
		"sample":     monitor.CutJSON(s.Pattern.Sample, maxSampleJSON),
		"entries":    strconv.Itoa(s.Pattern.Count),
		"first seen": s.Pattern.First.UTC().Format(time.RFC3339),
	}
	if s.Kind == logdetect.SignRepeats {
		rule := s.Pattern.Rule
		i := slices.IndexFunc(rule.Steps, func(step logdetect.Step) bool { return step.Importance == s.Reached.Importance })
		d["the user's step"] = fmt.Sprintf("%s at %d entries in %s", s.Reached.Importance, rule.Steps[i].Count, time.Duration(rule.Steps[i].Seconds)*time.Second)
		if rule.CountBy != "" {
			d["counted for"] = monitor.CutJSON(rule.CountBy+" "+s.Reached.Value, maxTextJSON)
		}
	}
	return d
}
