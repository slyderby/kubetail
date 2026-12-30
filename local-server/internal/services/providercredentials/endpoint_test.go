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

package providercredentials

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/oskeyring/oskeyringtest"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/safe"
	"github.com/kubetail-org/kubetail/local-server/internal/lib/testutil"
	"github.com/kubetail-org/kubetail/local-server/internal/llm"
	"github.com/kubetail-org/kubetail/local-server/internal/services/internal/signer"
	"github.com/kubetail-org/kubetail/local-server/internal/services/poke"
	"github.com/kubetail-org/kubetail/local-server/internal/services/providercredentials/providercredentialstest"
	"github.com/kubetail-org/kubetail/local-server/internal/services/settings"
)

// A provider at an address the user sets, and two servers it can be at.
const (
	ownID     = "own"
	ownServer = "http://127.0.0.1:8000"
	ownBase   = ownServer + "/v1"
	ownChat   = ownBase + "/chat/completions"
	farServer = "https://models.test"
	farChat   = farServer + "/v1/chat/completions"
)

var ownProvider = Provider{ID: ownID, Label: "Own", UserEndpoint: true}

// newOwn is a service holding ownProvider alone over k and st, each fresh
// when nil.
func newOwn(t *testing.T, k *oskeyringtest.Keyring, st *providercredentialstest.Settings) *Service {
	t.Helper()
	cfg := Config{Providers: []Provider{ownProvider}}
	if k != nil {
		cfg.Keyring = k
	}
	if st != nil {
		cfg.Settings = st
	}
	return newService(t, cfg)
}

// at is settings holding ownProvider's endpoint at base.
func at(t *testing.T, base string) *providercredentialstest.Settings {
	t.Helper()
	st := providercredentialstest.NewSettings()
	require.NoError(t, st.SetProviderEndpoint(t.Context(), ownID, settings.ProviderEndpoint{BaseURL: base}))
	return st
}

// Until the user sets an address there is nothing to dial: no route, no
// catalog read, no signature.
func TestAnEndpointIsDialedOnlyOnceItIsSet(t *testing.T) {
	t.Parallel()
	s := newOwn(t, nil, nil)
	assert.Equal(t, State{ID: ownID, Label: "Own", TakesEndpoint: true, Source: SourceNone, Enabled: true}, state(t, s, ownID))
	values, cancel := s.WatchCredentialGenerationState(ownID)
	defer cancel()
	awaitValue(t, values, 0)
	assert.Equal(t, signer.Ended{}, s.Signer(ownID).Bind())
	_, err := bearer(t, s.Signer(ownID), ownChat)
	assert.ErrorIs(t, err, llm.ErrSignedOut)

	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, "127.0.0.1:8000", true, ""))
	assert.Equal(t, State{
		ID: ownID, Label: "Own", TakesEndpoint: true, Source: SourceNone, Enabled: true,
		Endpoint: &settings.ProviderEndpoint{BaseURL: ownBase, Tools: true},
	}, state(t, s, ownID))
	awaitValue(t, values, 2, 0)
}

// With no key a request to the endpoint goes out as it is, and one for
// anywhere else is refused still.
func TestAnEndpointWithNoKeySignsNothing(t *testing.T) {
	t.Parallel()
	s := newOwn(t, nil, at(t, ownBase))
	for _, sg := range []llm.Signer{s.Signer(ownID), s.Signer(ownID).Bind()} {
		r := request(t, ownChat)
		require.NoError(t, sg.Sign(r))
		assert.Empty(t, r.Header)
		assert.ErrorIs(t, sg.Sign(request(t, farChat)), errOffBase)
	}
}

func TestAnEndpointsKeyIsItsBearer(t *testing.T) {
	t.Parallel()
	k := oskeyringtest.New()
	s := newOwn(t, k, nil)
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, "  "+savedKey+"\n"))
	assert.Equal(t, map[string]string{account(ownID): `{"schemaVersion":1,"key":"` + savedKey + `","origin":"` + ownServer + `"}`}, k.Entries())
	assert.Equal(t, SourceSavedKey, state(t, s, ownID).Source)
	got, err := bearer(t, s.Signer(ownID).Bind(), ownChat)
	require.NoError(t, err)
	assert.Equal(t, "Bearer "+savedKey, got)
}

// A key the user chose for a server of theirs may be shorter than any
// vendor's; it is refused only where it is no header's text.
func TestAnEndpointTakesAShortKey(t *testing.T) {
	t.Parallel()
	k := oskeyringtest.New()
	st := providercredentialstest.NewSettings()
	s := newOwn(t, k, st)
	for _, key := range []string{"a b", "k\x01", "é"} {
		assert.ErrorIs(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, key), ErrBadKey, "%q", key)
	}
	assert.Nil(t, state(t, s, ownID).Endpoint, "a refused key saves no address")
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, "omlx"))

	relaunched := newOwn(t, k, st)
	got, err := bearer(t, relaunched.Signer(ownID), ownChat)
	require.NoError(t, err)
	assert.Equal(t, "Bearer omlx", got)
}

// The key goes to the server it was saved for alone. Moving to another server
// with no key typed drops it, from memory and the keyring; moving within the
// server keeps it.
func TestAnEndpointsKeyNeverFollowsItToAnotherServer(t *testing.T) {
	t.Parallel()
	const key = "moved-key-0123456789abcdef"
	k := oskeyringtest.New()
	s := newOwn(t, k, nil)
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, key))
	entry := k.Entries()[account(ownID)]

	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer+"/api/v1", true, ""))
	got, err := bearer(t, s.Signer(ownID), ownServer+"/api/v1/models")
	require.NoError(t, err)
	assert.Equal(t, "Bearer "+key, got, "the same server")
	assert.Equal(t, entry, k.Entries()[account(ownID)])

	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, farServer, true, ""))
	r := request(t, farChat)
	require.NoError(t, s.Signer(ownID).Sign(r))
	assert.Empty(t, r.Header, "another server")
	assert.False(t, state(t, s, ownID).HasSavedKey)
	assert.Empty(t, k.Entries())
	assert.False(t, safe.HasSecret(key), "a dropped key is forgotten")
	assert.ErrorIs(t, s.Signer(ownID).Sign(request(t, ownChat)), errOffBase, "nor is the old server dialed")
}

// Another port, or http for https, is another server.
func TestAnotherPortOrSchemeIsAnotherServer(t *testing.T) {
	t.Parallel()
	for from, to := range map[string]string{
		ownServer: "http://127.0.0.1:8001",
		farServer: "http://models.test",
	} {
		s := newOwn(t, nil, nil)
		require.NoError(t, s.SaveEndpoint(t.Context(), ownID, from, false, savedKey))
		require.NoError(t, s.SaveEndpoint(t.Context(), ownID, to, false, ""))
		assert.False(t, state(t, s, ownID).HasSavedKey, to)
	}
}

// The address is a setting and the key is in the keyring. An entry saved for
// another server than the setting names, or for none, is deleted unread by any
// request: whoever can write the setting alone cannot send the key elsewhere.
func TestAKeySavedForAnotherServerIsDeletedAtLaunch(t *testing.T) {
	t.Parallel()
	for name, entry := range map[string]string{
		"another server": encode(savedKey, farServer),
		"no server":      encode(savedKey, ""),
	} {
		k := oskeyringtest.New()
		require.NoError(t, k.Set(account(ownID), entry))
		s := newOwn(t, k, at(t, ownBase))
		assert.False(t, state(t, s, ownID).HasSavedKey, name)
		assert.Empty(t, k.Entries(), name)
		r := request(t, ownChat)
		require.NoError(t, s.Signer(ownID).Sign(r))
		assert.Empty(t, r.Header, name)
	}
}

func TestAnEndpointAndItsKeyAreRestored(t *testing.T) {
	t.Parallel()
	k := oskeyringtest.New()
	require.NoError(t, k.Set(account(ownID), encode(savedKey, ownServer)))
	release := k.Hold(oskeyringtest.Get)
	t.Cleanup(release)
	s := startService(t, Config{Keyring: k, Providers: []Provider{ownProvider}, Settings: at(t, ownBase)})
	values, cancel := s.WatchCredentialGenerationState(ownID)
	defer cancel()
	// Its key is unread, so its server is not asked for its models without it.
	awaitValue(t, values, 0)
	assert.Equal(t, SourceRestoring, state(t, s, ownID).Source)
	assert.ErrorIs(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, ""), ErrRestoring)

	release()
	testutil.Wait(t, s.Restored(), "the restore")
	awaitValue(t, values, 1, 0)
	got, err := bearer(t, s.Signer(ownID), ownChat)
	require.NoError(t, err)
	assert.Equal(t, "Bearer "+savedKey, got)
}

// A binding belongs to the endpoint it was made at: every save ends it, so a
// running reply never carries on at a server the user moved away from.
func TestASavedEndpointEndsItsBindings(t *testing.T) {
	t.Parallel()
	s := newOwn(t, nil, at(t, ownBase))
	bound := s.Signer(ownID).Bind()
	require.NoError(t, bound.Sign(request(t, ownChat)))
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, farServer, false, ""))
	assert.ErrorIs(t, bound.Sign(request(t, ownChat)), llm.ErrCredentialChanged)
}

// Each save, key delete and turn-on is a new value, so the server's models are
// read again.
func TestAnEndpointsCatalogIsReadAgainOnEachChange(t *testing.T) {
	t.Parallel()
	s := newOwn(t, nil, nil)
	values, cancel := s.WatchCredentialGenerationState(ownID)
	defer cancel()
	awaitValue(t, values, 0)
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, savedKey))
	awaitValue(t, values, 2, 0)
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, true, ""))
	awaitValue(t, values, 3, 2)
	require.NoError(t, s.Delete(ownID))
	awaitValue(t, values, 4, 3)
	require.NoError(t, s.SetEnabled(t.Context(), ownID, false))
	awaitValue(t, values, 0, 4)
	require.NoError(t, s.SetEnabled(t.Context(), ownID, true))
	awaitValue(t, values, 5, 0)
	assert.NotNil(t, state(t, s, ownID).Endpoint, "a deleted key keeps the address")
}

func TestSaveEndpointRefusals(t *testing.T) {
	t.Parallel()
	s := newService(t, Config{Keyring: oskeyringtest.New(), Providers: []Provider{ownProvider, twinProvider}})
	ctx := t.Context()
	assert.ErrorIs(t, s.SaveEndpoint(ctx, "nope", ownServer, false, ""), ErrUnknownProvider)
	assert.ErrorIs(t, s.SaveEndpoint(ctx, twinID, ownServer, false, ""), ErrNoEndpoint)
	assert.ErrorIs(t, s.SaveEndpoint(ctx, ownID, "http://user:secret@127.0.0.1", false, ""), ErrBadEndpoint)
	assert.ErrorIs(t, s.Save(ownID, savedKey), ErrNoKey, "its key is saved with its endpoint")
	assert.Nil(t, state(t, s, ownID).Endpoint)
}

// A save the keyring or the settings refuse leaves the endpoint and the key
// in use as they were.
func TestARefusedEndpointSaveChangesNothing(t *testing.T) {
	t.Parallel()
	const refused = "refused-own-0123456789abcdef"
	k := oskeyringtest.New()
	st := providercredentialstest.NewSettings()
	s := newOwn(t, k, st)
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, true, savedKey))
	before := state(t, s, ownID)

	k.FailSet = errors.New("locked")
	assert.ErrorIs(t, s.SaveEndpoint(t.Context(), ownID, farServer, false, refused), ErrNotSaved)
	k.FailSet = nil
	errFull := errors.New("disk full")
	st.Fail(errFull)
	assert.ErrorIs(t, s.SaveEndpoint(t.Context(), ownID, farServer, false, refused), errFull)
	st.Fail(nil)

	assert.Equal(t, before, state(t, s, ownID))
	assert.False(t, safe.HasSecret(refused), "a refused key is forgotten")
	got, err := bearer(t, s.Signer(ownID), ownChat)
	require.NoError(t, err)
	assert.Equal(t, "Bearer "+savedKey, got)

	// The keyring took the key before the settings refused its address: it
	// names the other server, so the next launch uses it nowhere.
	assert.False(t, state(t, newOwn(t, k, st), ownID).HasSavedKey)
	assert.Empty(t, k.Entries())
}

// A keyring that keeps the last server's key costs nothing: it is out of use
// at once, and the next launch deletes it.
func TestAKeyTheKeyringKeepsOnAMoveIsNeverSent(t *testing.T) {
	t.Parallel()
	k := oskeyringtest.New()
	st := providercredentialstest.NewSettings()
	s := newOwn(t, k, st)
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, savedKey))
	k.FailDelete = errors.New("locked")
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, farServer, false, ""))
	assert.Empty(t, state(t, s, ownID).Failure)
	assert.NotEmpty(t, k.Entries())

	k.FailDelete = nil
	relaunched := newOwn(t, k, st)
	r := request(t, farChat)
	require.NoError(t, relaunched.Signer(ownID).Sign(r))
	assert.Empty(t, r.Header)
	assert.Empty(t, k.Entries())
}

// A 401 says whether the server refused the key or asks for one. A save clears
// the mark, and a refusal from before it is not counted.
func TestAnEndpoints401SaysWhatItNeeds(t *testing.T) {
	t.Parallel()
	s := newOwn(t, nil, at(t, ownBase))
	refuse := func() *http.Request {
		r := request(t, ownChat)
		require.NoError(t, s.Signer(ownID).Sign(r))
		s.Signer(ownID).Refused(r)
		return r
	}
	s.Signer(ownID).Refused(request(t, farChat))
	assert.Empty(t, state(t, s, ownID).Failure, "a refusal from elsewhere is not the endpoint's")
	keyless := refuse()
	assert.Equal(t, KeyNeeded, state(t, s, ownID).Failure)

	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, ownServer, false, savedKey))
	assert.Empty(t, state(t, s, ownID).Failure)
	s.Signer(ownID).Refused(keyless)
	assert.Empty(t, state(t, s, ownID).Failure)
	refuse()
	assert.Equal(t, KeyRejected, state(t, s, ownID).Failure)

	require.NoError(t, s.Delete(ownID))
	assert.Empty(t, state(t, s, ownID).Failure)
}

// The user's endpoint is the provider's only address and its key its only
// credential.
func TestNewRefusesAnEndpointBesideAnotherAddressOrCredential(t *testing.T) {
	t.Parallel()
	with := func(set func(*Provider)) []Provider {
		p := ownProvider
		set(&p)
		return []Provider{p}
	}
	for name, cfg := range map[string]Config{
		"a key variable": {Providers: with(func(p *Provider) { p.KeyVar = "OWN_API_KEY" })},
		"a host":         {Providers: with(func(p *Provider) { p.Host = localHost })},
		"a route":        {Providers: with(func(p *Provider) { p.Routes = routerProvider.Routes })},
		"a connector":    {Providers: []Provider{ownProvider}, Connectors: map[string]Connector{ownID: newFakeConnector()}},
		"no host":        {Providers: []Provider{ownProvider}, Settings: at(t, "http://")},
	} {
		if cfg.Settings == nil {
			cfg.Settings = providercredentialstest.NewSettings()
		}
		_, err := New(cfg)
		assert.Error(t, err, name)
	}
}

// failingEndpoints is settings whose endpoint read fails.
type failingEndpoints struct {
	*providercredentialstest.Settings
}

func (failingEndpoints) ProviderEndpoint(context.Context, string) (settings.ProviderEndpoint, error) {
	return settings.ProviderEndpoint{}, errors.New("disk error")
}

func TestNewFailsOnAnUnreadEndpoint(t *testing.T) {
	t.Parallel()
	_, err := New(Config{Providers: []Provider{ownProvider}, Settings: failingEndpoints{providercredentialstest.NewSettings()}})
	assert.ErrorContains(t, err, "disk error")
}

// The catalog is read at the user's address, signed, and each model is served
// there and takes tools on the user's word alone.
func TestAnEndpointsModelsAreServedThere(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	s := newOwn(t, nil, nil)
	models := llm.New(llm.Provider{ID: ownID, Dialect: llm.DialectChatCompletions, Signer: s.Signer(ownID)})
	stop := s.SyncCatalogs(poke.New(), models, func(_ context.Context, p llm.Provider) ([]llm.Model, error) {
		return []llm.Model{{ID: p.BaseURL}}, nil
	})
	t.Cleanup(stop)
	frames, cancel := models.WatchProvidersState()
	defer cancel()
	await := func(want llm.Model) {
		t.Helper()
		for {
			p, _ := models.Provider(ownID)
			if len(p.Catalog) == 1 && assert.ObjectsAreEqual(want, p.Catalog[0]) {
				return
			}
			testutil.Recv(t, frames, "the endpoint's model")
		}
	}

	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, srv.URL, true, ""))
	await(llm.Model{ID: srv.URL + "/v1", BaseURL: srv.URL + "/v1", Tools: true})
	require.NoError(t, s.SaveEndpoint(t.Context(), ownID, srv.URL+"/other", false, ""))
	await(llm.Model{ID: srv.URL + "/other", BaseURL: srv.URL + "/other"})
}
