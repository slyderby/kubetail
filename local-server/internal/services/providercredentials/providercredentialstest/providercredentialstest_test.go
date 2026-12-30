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

package providercredentialstest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/services/settings"
)

func TestSettingsKeepEachSwitch(t *testing.T) {
	t.Parallel()
	s := NewSettings("b")
	require.NoError(t, s.SetProviderEnabled(t.Context(), "a", false))
	require.NoError(t, s.SetProviderEnabled(t.Context(), "b", true))
	off, err := s.OffProviders(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, off)
}

// A provider that starts off is off until it is turned on.
func TestSettingsStartAProviderOff(t *testing.T) {
	t.Parallel()
	s := NewSettings()
	off, err := s.OffProviders(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, off)
	require.NoError(t, s.SetProviderEnabled(t.Context(), "a", true))
	off, err = s.OffProviders(t.Context(), "a")
	require.NoError(t, err)
	assert.Empty(t, off)
}

func TestSettingsKeepEachEndpoint(t *testing.T) {
	t.Parallel()
	s := NewSettings()
	want := settings.ProviderEndpoint{BaseURL: "http://127.0.0.1:8000/v1", Tools: true}
	require.NoError(t, s.SetProviderEndpoint(t.Context(), "a", want))
	got, err := s.ProviderEndpoint(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	none, err := s.ProviderEndpoint(t.Context(), "b")
	require.NoError(t, err)
	assert.Zero(t, none)
}

func TestFailFailsEveryCall(t *testing.T) {
	t.Parallel()
	errFail := errors.New("fail")
	s := NewSettings()
	s.Fail(errFail)
	_, err := s.OffProviders(t.Context())
	assert.ErrorIs(t, err, errFail)
	assert.ErrorIs(t, s.SetProviderEnabled(t.Context(), "a", false), errFail)
	_, err = s.ProviderEndpoint(t.Context(), "a")
	assert.ErrorIs(t, err, errFail)
	assert.ErrorIs(t, s.SetProviderEndpoint(t.Context(), "a", settings.ProviderEndpoint{}), errFail)
}
