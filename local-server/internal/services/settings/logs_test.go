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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/testutil"
)

func TestTheLogSuggestionModelRoundTrips(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	changes := s.ListenForLogSuggestionModelChanges()
	defer changes.Close()
	read := func() *LogSuggestionModel {
		m, err := s.GetLogSuggestionModel(t.Context())
		require.NoError(t, err)
		return m
	}
	assert.Nil(t, read(), "no model reads a log unasked")

	m := &LogSuggestionModel{ProviderID: "ollama", ModelID: "small", Effort: "low"}
	require.NoError(t, s.SetLogSuggestionModel(t.Context(), m))
	testutil.Recv(t, changes.Chan(), "the write")
	assert.Equal(t, m, read())

	require.ErrorAs(t, s.SetLogSuggestionModel(t.Context(), &LogSuggestionModel{ProviderID: "ollama"}), new(SettingRefusal))
	assert.Equal(t, m, read(), "a refused write changes nothing")

	require.NoError(t, s.SetLogSuggestionModel(t.Context(), nil))
	assert.Nil(t, read())

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.GetLogSuggestionModel(gone)
	require.Error(t, err)
}
