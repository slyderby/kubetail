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

package logreplay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var now = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

type testPod struct {
	namespace, name, owner, ownerKind, hash string
	started                                 time.Time
	containers                              []string
}

func podJSON(t *testing.T, pods ...testPod) []byte {
	t.Helper()
	items := []any{}
	for _, p := range pods {
		statuses := []any{}
		for _, c := range p.containers {
			statuses = append(statuses, map[string]any{"name": c, "state": map[string]any{"running": map[string]any{"startedAt": p.started}}})
		}
		meta := map[string]any{"namespace": p.namespace, "name": p.name, "labels": map[string]string{"pod-template-hash": p.hash}}
		if p.owner != "" {
			meta["ownerReferences"] = []any{map[string]any{"kind": p.ownerKind, "name": p.owner, "controller": true}}
		}
		items = append(items, map[string]any{"metadata": meta, "status": map[string]any{"containerStatuses": statuses}})
	}
	b, err := json.Marshal(map[string]any{"items": items})
	require.NoError(t, err)
	return b
}

// stream writes a log line every step from start to now, as line says; an empty
// one is left out.
func stream(start time.Time, step time.Duration, line func(i int, at time.Time) string) []byte {
	var b bytes.Buffer
	for i, at := 0, start; at.Before(now); i, at = i+1, at.Add(step) {
		if s := line(i, at); s != "" {
			fmt.Fprintf(&b, "%s %s\n", at.Format(time.RFC3339Nano), s)
		}
	}
	return b.Bytes()
}

type cluster struct {
	mu    sync.Mutex
	pods  []byte
	logs  map[string][]byte // by pod/container
	calls [][]string
}

func (c *cluster) kubectl(_ context.Context, args ...string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, args)
	if args[0] == "get" {
		return c.pods, nil
	}
	log, ok := c.logs[args[3]+"/"+args[5]]
	if !ok {
		return nil, errors.New("no log of " + args[3])
	}
	for _, a := range args {
		if a == fmt.Sprintf("--tail=%d", sampleLines) {
			lines := bytes.SplitAfter(log, []byte("\n"))
			return bytes.Join(lines[max(0, len(lines)-1-sampleLines):], nil), nil
		}
	}
	return log, nil
}

// shop is a cluster with one noisy service that fails at 09:00, one whose few
// errors name no level, one that is too young and one in a skipped namespace.
func shop(t *testing.T) *cluster {
	t.Helper()
	day := now.Add(-24 * time.Hour)
	pay := func(i int, at time.Time) string {
		switch {
		case at.Hour() == 9 && at.Minute() < 5:
			return fmt.Sprintf(`{"level":"error","msg":"connect to secret-db:5432 refused after %dms"}`, i)
		case i%120 == 0:
			return fmt.Sprintf(`{"level":"error","msg":"card %d declined"}`, i)
		}
		return fmt.Sprintf(`{"level":"info","msg":"order %d paid"}`, i)
	}
	calm := func(i int, _ time.Time) string {
		if i%100 == 0 {
			return "could not reach the queue: connection refused"
		}
		return "INFO tick"
	}
	return &cluster{
		pods: podJSON(t,
			testPod{"shop", "pay-abc-1", "pay-abc", "ReplicaSet", "abc", day, []string{"app"}},
			testPod{"shop", "pay-abc-2", "pay-abc", "ReplicaSet", "abc", day, []string{"app"}},
			testPod{"shop", "calm-0", "calm", "StatefulSet", "", day, []string{"app"}},
			testPod{"shop", "young-0", "young", "StatefulSet", "", now.Add(-time.Hour), []string{"app"}},
			testPod{"shop", "job-1", "job", "Job", "", day, []string{"app"}},
			testPod{"shop", "alone", "", "", "", day, []string{"app"}},
			testPod{"kube-system", "dns-1", "dns", "DaemonSet", "", day, []string{"app"}},
		),
		logs: map[string][]byte{
			"pay-abc-1/app": stream(day, 10*time.Second, pay),
			"pay-abc-2/app": stream(day, 10*time.Second, pay),
			"calm-0/app":    stream(day, time.Minute, calm),
			"young-0/app":   stream(now.Add(-time.Hour), 10*time.Second, func(int, time.Time) string { return "ERROR no" }),
		},
	}
}

func fetch(t *testing.T, c *cluster, o FetchOptions) (Saved, Fetched) {
	t.Helper()
	o.Dir = t.TempDir()
	o.Services = 5
	saved, n, err := Fetch(t.Context(), c.kubectl, o, func() time.Time { return now })
	require.NoError(t, err)
	return saved, n
}

func TestFetchPicksTheWorkloadsWithErrorsAndALongLog(t *testing.T) {
	c := shop(t)
	saved, n := fetch(t, c, FetchOptions{SkipNamespaces: []string{"kube-system"}, MinSpan: 6 * time.Hour})

	assert.Equal(t, Fetched{Workloads: 3, WithError: 3, TooShort: 1,
		Sampled: 2000 + 1440 + 360, NoLevel: 15, Suspects: 15, Silent: 1}, n)
	require.Len(t, saved.Services, 2)
	assert.Equal(t, "calm", saved.Services[1].Name, "its errors name no level")
	pay := saved.Services[0]
	assert.Equal(t, "Deployment shop/pay", pay.Kind+" "+pay.Namespace+"/"+pay.Name)
	assert.Equal(t, 2, pay.pods())
	for _, call := range c.calls {
		assert.Contains(t, []string{"get", "logs"}, call[0], "it only reads")
	}
}

func TestFetchReadsTheWorkloadsNamed(t *testing.T) {
	saved, _ := fetch(t, shop(t), FetchOptions{Only: []string{"shop/calm", "shop/young"}, MinSpan: 6 * time.Hour})
	var names []string
	for _, s := range saved.Services {
		names = append(names, s.Name)
	}
	assert.ElementsMatch(t, []string{"calm", "young"}, names, "whatever their errors and span")
}

func TestFetchLeavesOutWhatAnEarlierOneSaved(t *testing.T) {
	c := shop(t)
	first, _ := fetch(t, c, FetchOptions{SkipNamespaces: []string{"kube-system"}, MinSpan: 6 * time.Hour})
	saved, n := fetch(t, c, FetchOptions{SkipNamespaces: []string{"kube-system"}, Except: first.Services})
	assert.Equal(t, 1, n.Workloads)
	require.Len(t, saved.Services, 1)
	assert.Equal(t, "young", saved.Services[0].Name)
}

func TestFetchKeepsAQuietLogThatIsWhole(t *testing.T) {
	day := now.Add(-24 * time.Hour)
	c := &cluster{
		pods: podJSON(t, testPod{"shop", "quiet-0", "quiet", "StatefulSet", "", day, []string{"app"}}),
		logs: map[string][]byte{"quiet-0/app": []byte(day.Format(time.RFC3339Nano) + " ERROR no config, using defaults\n" +
			day.Add(time.Millisecond).Format(time.RFC3339Nano) + " INFO started\n")},
	}
	saved, n := fetch(t, c, FetchOptions{MinSpan: 6 * time.Hour})
	assert.Len(t, saved.Services, 1)
	assert.Zero(t, n.TooShort)
}

func TestFetchGoesOnPastALogItCannotRead(t *testing.T) {
	c := shop(t)
	delete(c.logs, "pay-abc-2/app")
	o := FetchOptions{Dir: t.TempDir(), Services: 5, SkipNamespaces: []string{"kube-system"}, MinSpan: 6 * time.Hour}
	saved, n, err := Fetch(t.Context(), c.kubectl, o, func() time.Time { return now })
	require.NoError(t, err)
	assert.Equal(t, 1, n.Failed)
	assert.Equal(t, 1, saved.Services[0].pods())
	why, err := os.ReadFile(filepath.Join(o.Dir, "errors.txt"))
	require.NoError(t, err)
	assert.Contains(t, string(why), "pay-abc-2")
}
