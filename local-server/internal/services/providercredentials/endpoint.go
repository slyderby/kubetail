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
	"log/slog"
	"net/url"
	"strings"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/safe"
	"github.com/kubetail-org/kubetail/local-server/internal/llm"
	"github.com/kubetail-org/kubetail/local-server/internal/services/internal/catalogsync"
	"github.com/kubetail-org/kubetail/local-server/internal/services/settings"
)

// SaveEndpoint sets the address provider id is dialed at, whether its models
// take tools, and its key. An empty key keeps the saved one while the address
// stays on its server, and deletes it on a move: a key never goes to a server
// it was not typed for. Nothing is checked against the server. Each save ends
// every binding made before it, and its catalog is read again. It is refused
// while the provider is Restoring.
func (s *Service) SaveEndpoint(ctx context.Context, id, address string, tools bool, key string) error {
	p, ok := s.byID[id]
	switch {
	case !ok:
		return ErrUnknownProvider
	case !p.UserEndpoint:
		return ErrNoEndpoint
	}
	base, ok := settings.EndpointBaseURL(address)
	if !ok {
		return ErrBadEndpoint
	}
	key = strings.TrimSpace(key)
	if key != "" && !p.isKey(key) {
		return ErrBadKey
	}
	e := settings.ProviderEndpoint{BaseURL: base, Tools: tools}

	s.writes.Lock()
	defer s.writes.Unlock()
	if s.restoring(p) {
		return ErrRestoring
	}
	// The key goes first, naming its server: when the address then fails to
	// save, the next launch finds a key for another server and deletes it.
	if key != "" {
		safe.AddSecret(key)
		if err := s.keyring.Set(account(id), encode(key, originOf(e))); err != nil {
			slog.Warn("providercredentials: could not save the key", "provider", id, "err", err)
			safe.ForgetSecret(key)
			return ErrNotSaved
		}
	}
	if err := s.settings.SetProviderEndpoint(ctx, id, e); err != nil {
		safe.ForgetSecret(key)
		return err
	}

	if s.moveEndpoint(p, e, key) {
		// Its entry names the old server, so one the keyring keeps never signs,
		// and the next launch deletes it.
		if err := s.keyring.Delete(account(id)); err != nil {
			slog.Warn("providercredentials: could not delete the key of the last server", "provider", id, "err", err)
		}
	}
	return nil
}

// moveEndpoint puts p at e with key, and says whether that dropped a saved key
// with none in its place.
func (s *Service) moveEndpoint(p *provider, e settings.ProviderEndpoint, key string) (dropped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	moved := originOf(e) != originOf(p.endpoint)
	if key != "" || moved {
		dropped = key == "" && p.saved != ""
		safe.ForgetSecret(p.saved)
		p.saved = key
		p.undeleted = false
	}
	if key != "" {
		p.newer = false
	}
	p.rejected = false
	p.keyGen++
	p.setEndpointLocked(e) //nolint:errcheck // EndpointBaseURL wrote the address
	s.publishLocked(p)
	return dropped
}

// setEndpointLocked puts p at e, its one route e's address; the zero value
// leaves it with none (s.mu held, but in New).
func (p *provider) setEndpointLocked(e settings.ProviderEndpoint) error {
	p.endpoint = e
	if e.BaseURL == "" {
		return nil
	}
	// Every server of this kind takes its key as a bearer.
	return p.setRoutesLocked([]Route{{BaseURL: e.BaseURL, Header: "Authorization", Prefix: "Bearer "}})
}

// hasEndpointLocked says the user has set p's address (s.mu held).
func (p *provider) hasEndpointLocked() bool { return p.endpoint.BaseURL != "" }

// shownEndpointLocked is p's endpoint as State carries it (s.mu held).
func (p *provider) shownEndpointLocked() *settings.ProviderEndpoint {
	if !p.hasEndpointLocked() {
		return nil
	}
	e := p.endpoint
	return &e
}

// originOf is the server e names: its scheme, host and port; "" for none.
func originOf(e settings.ProviderEndpoint) string {
	u, err := url.Parse(e.BaseURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// readAtEndpoint is read at p's endpoint: the row it is handed dials the
// address the user set, and each model it lists is served there, taking tools
// when the user says so.
func (s *Service) readAtEndpoint(p *provider, read catalogsync.Reader) catalogsync.Reader {
	return func(ctx context.Context, row llm.Provider) ([]llm.Model, error) {
		s.mu.Lock()
		e := p.endpoint
		s.mu.Unlock()
		row.BaseURL = e.BaseURL
		models, err := read(ctx, row)
		for i := range models {
			models[i].BaseURL, models[i].Tools = e.BaseURL, e.Tools
		}
		return models, err
	}
}
