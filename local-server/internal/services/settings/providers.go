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
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// A model provider's switch is the key model_providers.<id>.enabled, on until
// the user turns it off, or off until the user turns it on for one that starts
// off. Off is the strictest: a value Kubetail cannot use lists none of the
// provider's models and signs none of its requests.
// services/providercredentials reads and writes it. stmtSelectProviderSwitches
// spells the prefix out as its bounds.

const providerKeyPrefix = "model_providers."

func providerEntry(id string) Entry[bool] {
	return Entry[bool]{Key: providerKeyPrefix + id + switchKeySuffix, Default: true, Strictest: new(false)}
}

// OffProviders is the ids of the providers turned off for every cluster,
// sorted. Each of startOff is off until a row turns it on.
func (s *Store) OffProviders(ctx context.Context, startOff ...string) ([]string, error) {
	rows, err := s.stmts.Stmts().Query(ctx, stmtSelectProviderSwitches)
	if err != nil {
		return nil, fmt.Errorf("select provider switches: %w", err)
	}
	entry := func(id string) Entry[bool] {
		e := providerEntry(id)
		e.Default = !slices.Contains(startOff, id)
		return e
	}
	return offNames(rows, providerKeyPrefix, entry, startOff)
}

// SetProviderEnabled turns the provider id on or off for every cluster.
func (s *Store) SetProviderEnabled(ctx context.Context, id string, enabled bool) error {
	if err := writeSetting(ctx, s.stmts.Stmts(), providerEntry(id), "", enabled, s.now().UnixMilli()); err != nil {
		return fmt.Errorf("write provider switch: %w", err)
	}
	return nil
}

// ProviderEndpoint is where a provider at an address of the user's runs. It
// is the zero value until the user sets one.
type ProviderEndpoint struct {
	// BaseURL is the address as EndpointBaseURL writes it.
	BaseURL string `json:"baseURL"`
	// Tools says the models served there take an offer of tools: no server of
	// this kind says so itself.
	Tools bool `json:"tools"`
}

var errNotAnEndpoint = errors.New("an endpoint is an http or https address, written in full")

// providerEndpointEntry is the key model_providers.<id>.endpoint. No row, or
// one Kubetail cannot use, is no endpoint, so nothing is dialed.
func providerEndpointEntry(id string) Entry[ProviderEndpoint] {
	return Entry[ProviderEndpoint]{
		Key: providerKeyPrefix + id + ".endpoint",
		Check: func(e ProviderEndpoint) error {
			if base, ok := EndpointBaseURL(e.BaseURL); !ok || base != e.BaseURL {
				return errNotAnEndpoint
			}
			return nil
		},
	}
}

// ProviderEndpoint is the provider id's endpoint, the zero value for none.
func (s *Store) ProviderEndpoint(ctx context.Context, id string) (ProviderEndpoint, error) {
	e, _, err := readSetting(ctx, s.stmts.Stmts(), providerEndpointEntry(id), "")
	return e, err
}

// SetProviderEndpoint sets where the provider id runs. An address
// EndpointBaseURL would write otherwise is a SettingRefusal.
func (s *Store) SetProviderEndpoint(ctx context.Context, id string, e ProviderEndpoint) error {
	if err := writeSetting(ctx, s.stmts.Stmts(), providerEndpointEntry(id), "", e, s.now().UnixMilli()); err != nil {
		return fmt.Errorf("write provider endpoint: %w", err)
	}
	return nil
}

// maxEndpointLen bounds an address: no server's is near it.
const maxEndpointLen = 2048

// EndpointBaseURL is the base URL the address names: a host, a host:port or an
// http(s) URL. No scheme is http, no path is /v1, where every OpenAI-compatible
// server puts its API, and a wildcard host, which a server prints for every
// interface, is loopback. ok is false for any other address, so a credential, a
// query or a fragment in it is never stored, dialed or shown.
func EndpointBaseURL(address string) (baseURL string, ok bool) {
	address = strings.TrimSpace(address)
	if address == "" || len(address) > maxEndpointLen {
		return "", false
	}
	if !strings.Contains(address, "://") {
		// A bare IPv6 address is a host, not a host:port.
		if ip := net.ParseIP(address); ip != nil && ip.To4() == nil {
			address = "[" + address + "]"
		}
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || strings.ContainsAny(address, "?#") {
		return "", false
	}
	name, port := strings.ToLower(u.Hostname()), u.Port()
	switch name {
	case "":
		return "", false
	case "0.0.0.0":
		name = "127.0.0.1"
	case "::":
		name = "::1"
	}
	host := name
	switch {
	case port != "":
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", false
		}
		host = net.JoinHostPort(name, port)
	case strings.HasSuffix(u.Host, ":"):
		return "", false
	case strings.Contains(name, ":"):
		host = "[" + name + "]"
	}
	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		path = "/v1"
	}
	base := url.URL{Scheme: u.Scheme, Host: host, Path: path}
	return base.String(), true
}
