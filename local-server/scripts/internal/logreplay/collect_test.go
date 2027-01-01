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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// live is a cluster whose streams are written by the test: each call of stream
// takes the next script of its pod, and waits for ctx once they run out.
type live struct {
	mu      sync.Mutex
	lists   [][]byte // the answers of get pods; the last one stays
	scripts map[string][]string
	since   map[string][]string // the --since-time of each call, by pod
	done    func()              // called once every script was written
}

func (l *live) kubectl(context.Context, ...string) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	list := l.lists[0]
	if len(l.lists) > 1 {
		l.lists = l.lists[1:]
	}
	if list == nil {
		return nil, errors.New("no route")
	}
	return list, nil
}

func (l *live) stream(ctx context.Context, w io.Writer, args ...string) error {
	l.mu.Lock()
	pod := args[3]
	since := ""
	for _, a := range args {
		if s, ok := strings.CutPrefix(a, "--since-time="); ok {
			since = s
		}
	}
	l.since[pod] = append(l.since[pod], since)
	if len(l.scripts[pod]) == 0 {
		l.mu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	script := l.scripts[pod][0]
	l.scripts[pod] = l.scripts[pod][1:]
	left := 0
	for _, s := range l.scripts {
		left += len(s)
	}
	l.mu.Unlock()
	// In two parts, as a stream may cut a line.
	_, _ = io.WriteString(w, script[:len(script)/2])
	_, err := io.WriteString(w, script[len(script)/2:])
	if left == 0 {
		l.done()
	}
	return err
}

func TestCollectFollowsNewPodsAndReadsOnAfterADrop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	old := testPod{"shop", "pay-a-1", "pay-a", "ReplicaSet", "a", now.Add(-time.Hour), []string{"app"}}
	added := testPod{"shop", "pay-a-2", "pay-a", "ReplicaSet", "a", now, []string{"app"}}
	other := testPod{"shop", "calm-0", "calm", "StatefulSet", "", now, []string{"app"}}
	line := func(s float64, text string) string {
		return now.Add(time.Duration(s*float64(time.Second))).Format(time.RFC3339Nano) + " " + text + "\n"
	}
	l := &live{
		lists: [][]byte{podJSON(t, old, other), nil, podJSON(t, old, added, other)},
		scripts: map[string][]string{
			"pay-a-1": {line(1.2, "one") + line(1.4, "two") + "2026-12-31T12:00:02Z cut", line(1.2, "one") + line(1.4, "two") + line(2, "cut whole")},
			"pay-a-2": {line(3, "three")},
		},
		since: map[string][]string{},
		done:  cancel,
	}
	o := CollectOptions{Dir: t.TempDir(), Every: time.Millisecond, Services: []Service{{Namespace: "shop", Kind: "Deployment", Name: "pay"}}}
	n, err := Collect(ctx, l.kubectl, l.stream, o, func() time.Time { return now.Add(4 * time.Second) })
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled, "every line came before the deadline")

	first, err := os.ReadFile(filepath.Join(o.Dir, "logs", "1.log"))
	require.NoError(t, err)
	assert.Equal(t, line(1.2, "one")+line(1.4, "two")+line(2, "cut whole"), string(first), "no line twice, none cut")
	assert.Equal(t, []string{"", "2026-12-31T12:00:01Z"}, l.since["pay-a-1"][:2])
	assert.Empty(t, l.since["calm-0"])
	assert.Equal(t, 2, n.Containers)
	assert.Equal(t, 1, n.Unlisted)

	services, err := Load(o.Dir)
	require.NoError(t, err)
	require.Len(t, services, 1)
	assert.Equal(t, 4, services[0].Lines)
	assert.Equal(t, 2, services[0].Service.pods())
}

func TestCollectStopsWhenItCannotWrite(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "logs"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "logs", "1.log"), nil, 0o600))
	l := &live{lists: [][]byte{podJSON(t, testPod{"shop", "calm-0", "calm", "StatefulSet", "", now, []string{"app"}})}}
	o := CollectOptions{Dir: dir, Every: time.Hour, Services: []Service{{Namespace: "shop", Kind: "StatefulSet", Name: "calm"}}}
	_, err := Collect(t.Context(), l.kubectl, l.stream, o, time.Now)
	assert.ErrorIs(t, err, os.ErrExist)
}

func TestTheLongestSilenceIsCounted(t *testing.T) {
	c := &collection{lastLine: now}
	for _, s := range []int{1, 2, 62, 61, 63} {
		c.wrote(1, now.Add(time.Duration(s)*time.Second))
	}
	assert.Equal(t, time.Minute, c.n.Silence, fmt.Sprint(c.n))
}
