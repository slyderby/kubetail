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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/logdetect"
)

func TestReplayFindsTheFailureAlone(t *testing.T) {
	c := shop(t)
	o := FetchOptions{Dir: t.TempDir(), Services: 5, SkipNamespaces: []string{"kube-system"}, MinSpan: 6 * time.Hour}
	_, _, err := Fetch(t.Context(), c.kubectl, o, func() time.Time { return now })
	require.NoError(t, err)
	services, err := Load(o.Dir)
	require.NoError(t, err)
	require.Len(t, services, 2)
	assert.Empty(t, services[1].Detect(logdetect.DefaultConfig).Findings())

	found := services[0].Detect(logdetect.DefaultConfig).Findings()
	require.Len(t, found, 1)
	assert.Equal(t, 9, found[0].Start.Hour())
	assert.True(t, found[0].Spike)
	assert.Equal(t, 12*time.Hour, services[0].Learn(logdetect.DefaultConfig.Learn), "half of the log")

	var out bytes.Buffer
	Print(&out, services)
	for _, secret := range []string{"shop", "pay", "secret-db", "card", "refused"} {
		assert.NotContains(t, out.String(), secret, "it prints numbers alone")
	}
	assert.Equal(t, len(Variants()), strings.Count(out.String(), "a day\n"))

	out.Reset()
	require.NoError(t, Report(&out, services))
	assert.Contains(t, out.String(), "1. shop/pay")
	assert.Contains(t, out.String(), "connect to secret-db:")
	assert.Contains(t, out.String(), `name="1.1" value="+"`)
}

func TestLoadStartsWhereEveryRotatedLogBegins(t *testing.T) {
	dir := t.TempDir()
	line := func(int, time.Time) string { return "INFO tick" }
	write := func(name string, b []byte) Container {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0o600))
		return Container{Pod: name, Name: "app", File: name, StartedAt: now.Add(-48 * time.Hour)}
	}
	long := write("long", stream(now.Add(-10*time.Hour), 10*time.Second, line))
	short := write("short", stream(now.Add(-3*time.Hour), 10*time.Second, line))
	quiet := write("quiet", stream(now.Add(-time.Hour), 10*time.Minute, line))
	empty := write("empty", nil)

	r, err := load(dir, Service{Containers: []Container{long, short, quiet, empty}}, now)
	require.NoError(t, err)
	assert.Equal(t, now.Add(-3*time.Hour), r.Start, "a quiet container may just have had nothing to say")

	r, err = load(dir, Service{Containers: []Container{empty}}, now)
	require.NoError(t, err)
	assert.Zero(t, r.End.Sub(r.Start))
}

func TestReadLogLeavesOutWhatIsNotTheContainers(t *testing.T) {
	l := readLog(strings.NewReader("unable to retrieve container logs\n2026-12-31T10:00:00Z \x1b[31mERROR\x1b[0m boom\r\n2026-12-31T10:00:01.5Z ERROR cut"))
	assert.Equal(t, 2, l.lines)
	texts := []string{}
	for _, e := range l.entries {
		texts = append(texts, e.Text)
	}
	assert.True(t, slices.Equal([]string{"ERROR boom", "ERROR cut"}, texts), texts)
}

func TestReadLogCountsTheErrorsThatNameNoLevel(t *testing.T) {
	l := readLog(strings.NewReader(strings.Join([]string{
		"2026-12-31T10:00:00Z connection refused",
		`2026-12-31T10:00:01Z 10.0.0.1 - - "GET / HTTP/1.1" 502 157`,
		`2026-12-31T10:00:02Z 10.0.0.1 - - "GET / HTTP/1.1" 200 502`,
		"2026-12-31T10:00:03Z INFO 0 errors",
		"2026-12-31T10:00:04Z ERROR timeout",
	}, "\n")))
	assert.Equal(t, 3, l.count(logdetect.LevelNone))
	assert.Equal(t, 2, l.suspects)
	assert.Equal(t, 5, l.total())
}
