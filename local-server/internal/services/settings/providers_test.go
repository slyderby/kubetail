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

package settings

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/appdb/appdbtest"
)

func TestEveryProviderStartsOn(t *testing.T) {
	t.Parallel()
	off, err := newStore(t).OffProviders(t.Context())
	require.NoError(t, err)
	assert.Empty(t, off)
}

// A provider named to start off is off until a row turns it on: with no row,
// and with a NULL, which is the default.
func TestAProviderCanStartOff(t *testing.T) {
	t.Parallel()
	db := appdbtest.Open(t)
	s := openStore(t, db)
	ctx := t.Context()
	exec(t, db, `INSERT INTO settings (key, value, created_at, updated_at) VALUES ('model_providers.lmstudio.enabled', NULL, 0, 0)`)

	off, err := s.OffProviders(ctx, "ollama", "lmstudio")
	require.NoError(t, err)
	assert.Equal(t, []string{"lmstudio", "ollama"}, off)

	require.NoError(t, s.SetProviderEnabled(ctx, "ollama", true))
	off, err = s.OffProviders(ctx, "ollama", "lmstudio")
	require.NoError(t, err)
	assert.Equal(t, []string{"lmstudio"}, off)
}

// A write turns one provider off or back on; turning it on keeps its row.
func TestSetProviderEnabledWritesOneProvider(t *testing.T) {
	t.Parallel()
	db := appdbtest.Open(t)
	s := openStore(t, db)
	ctx := t.Context()
	require.NoError(t, s.SetProviderEnabled(ctx, "openai", false))
	require.NoError(t, s.SetProviderEnabled(ctx, "anthropic", false))
	require.NoError(t, s.SetProviderEnabled(ctx, "anthropic", true))

	off, err := s.OffProviders(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"openai"}, off)
	var n int
	require.NoError(t, db.Read.QueryRow(`SELECT count(*) FROM settings WHERE key = 'model_providers.anthropic.enabled' AND value = 1`).Scan(&n))
	assert.Equal(t, 1, n)
}

// A value Kubetail cannot use turns its provider off. A NULL is the default,
// on; a cluster's row and a key outside the providers are not a provider's
// switch.
func TestAProviderValueKubetailCannotUseIsOff(t *testing.T) {
	t.Parallel()
	db := appdbtest.Open(t)
	s := openStore(t, db)
	seedCluster(t, db, "dev", "dev-eks")
	exec(t, db, `INSERT INTO settings (key, cluster_id, value, created_at, updated_at) VALUES
		('model_providers.groq.enabled', NULL, 'yes', 0, 0),
		('model_providers.xai.enabled', NULL, NULL, 0, 0),
		('model_providers.mistral.enabled', 'dev', 0, 0, 0),
		('model_providers.openai.extra', NULL, 0, 0, 0),
		('tools.Bash.enabled', NULL, 0, 0, 0)`)

	off, err := s.OffProviders(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"groq"}, off)
}

// A read that fails is an error, never a default.
func TestAProviderSwitchReadThatFailsIsAnError(t *testing.T) {
	t.Parallel()
	db := appdbtest.Open(t)
	s := openStore(t, db)
	exec(t, db, `DROP TABLE settings`)

	_, err := s.OffProviders(t.Context())
	assert.Error(t, err)
	assert.Error(t, s.SetProviderEnabled(t.Context(), "openai", false))
}

// The providers' read takes the index.
func TestTheProviderSwitchesReadUsesTheIndex(t *testing.T) {
	t.Parallel()
	assert.Contains(t, queryPlan(t, appdbtest.Open(t), statements[stmtSelectProviderSwitches].Text), "USING INDEX settings_cluster_key")
}

func TestEndpointBaseURL(t *testing.T) {
	t.Parallel()
	for address, want := range map[string]string{
		"http://127.0.0.1:8000/v1":           "http://127.0.0.1:8000/v1",
		"  http://127.0.0.1:8000/v1/\n":      "http://127.0.0.1:8000/v1",
		"127.0.0.1:8000":                     "http://127.0.0.1:8000/v1",
		"localhost:1234/v1":                  "http://localhost:1234/v1",
		"LocalHost:1234":                     "http://localhost:1234/v1",
		"HTTPS://models.example":             "https://models.example/v1",
		"https://gateway.example/llm/openai": "https://gateway.example/llm/openai",
		"[::1]:8000":                         "http://[::1]:8000/v1",
		"https://[2001:db8::1]":              "https://[2001:db8::1]/v1",
		"2001:db8::1":                        "http://[2001:db8::1]/v1",
		// A server prints the wildcard it binds; dialed, it means nothing.
		"http://0.0.0.0:8000": "http://127.0.0.1:8000/v1",
		"[::]:8000":           "http://[::1]:8000/v1",
	} {
		got, ok := EndpointBaseURL(address)
		assert.True(t, ok, address)
		assert.Equal(t, want, got, address)
		again, ok := EndpointBaseURL(got)
		assert.True(t, ok, got)
		assert.Equal(t, got, again, "its own spelling stands")
	}
}

// Only http or https, a host, a port and a path are used; any other address
// is refused whole, so a credential in it is never stored, dialed or shown.
func TestEndpointBaseURLRefusesWhatIsNoAddress(t *testing.T) {
	t.Parallel()
	for _, address := range []string{
		"",
		" ",
		"http://",
		"http://:8000",
		"ftp://example.com",
		"file:///etc/passwd",
		"http://user:secret@example.com",
		"http://@example.com",
		"https://gateway.example/v1?token=abc",
		"http://example.com/v1?",
		"http://example.com/v1#token",
		"example.com:0",
		"example.com:99999",
		"example.com:abc",
		"example.com:",
		"http://[::1",
		"http://exa mple.com",
		"http://example.com/\x00",
		"http://example.com/" + strings.Repeat("a", maxEndpointLen),
	} {
		got, ok := EndpointBaseURL(address)
		assert.False(t, ok, address)
		assert.Empty(t, got, address)
	}
}

func TestSetProviderEndpointWritesOneProvider(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	none, err := s.ProviderEndpoint(ctx, "local")
	require.NoError(t, err)
	assert.Zero(t, none, "no endpoint until one is set")

	want := ProviderEndpoint{BaseURL: "http://127.0.0.1:8000/v1", Tools: true}
	require.NoError(t, s.SetProviderEndpoint(ctx, "local", want))
	got, err := s.ProviderEndpoint(ctx, "local")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	other, err := s.ProviderEndpoint(ctx, "other")
	require.NoError(t, err)
	assert.Zero(t, other)
	off, err := s.OffProviders(ctx)
	require.NoError(t, err)
	assert.Empty(t, off, "an endpoint is no switch")

	var refusal SettingRefusal
	for _, address := range []string{"", "127.0.0.1:8000", "http://user:secret@127.0.0.1/v1"} {
		err := s.SetProviderEndpoint(ctx, "local", ProviderEndpoint{BaseURL: address})
		require.ErrorAs(t, err, &refusal, address)
		assert.NotContains(t, err.Error(), "secret")
	}
	got, err = s.ProviderEndpoint(ctx, "local")
	require.NoError(t, err)
	assert.Equal(t, want, got, "a refused write changes nothing")
}

// A value Kubetail cannot use is no endpoint, so nothing is dialed.
func TestAnEndpointKubetailCannotUseIsNone(t *testing.T) {
	t.Parallel()
	for _, value := range []string{
		`1`,
		`'http://127.0.0.1:8000/v1'`,
		`'{"baseURL":"http://user:secret@127.0.0.1/v1","tools":true}'`,
		`'{"baseURL":"127.0.0.1:8000","tools":true}'`,
		`'{"baseURL":"http://127.0.0.1:8000/v1","tools":true,"key":"k"}'`,
		`NULL`,
	} {
		db := appdbtest.Open(t)
		s := openStore(t, db)
		exec(t, db, `INSERT INTO settings (key, value, created_at, updated_at) VALUES ('model_providers.local.endpoint', `+value+`, 0, 0)`)
		got, err := s.ProviderEndpoint(t.Context(), "local")
		require.NoError(t, err, value)
		assert.Zero(t, got, value)
	}
}

// A read that fails is an error, never no endpoint.
func TestAnEndpointReadThatFailsIsAnError(t *testing.T) {
	t.Parallel()
	db := appdbtest.Open(t)
	s := openStore(t, db)
	exec(t, db, `DROP TABLE settings`)

	_, err := s.ProviderEndpoint(t.Context(), "local")
	assert.Error(t, err)
	assert.Error(t, s.SetProviderEndpoint(t.Context(), "local", ProviderEndpoint{BaseURL: "http://127.0.0.1:8000/v1"}))
}
