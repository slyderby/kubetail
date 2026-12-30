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

package catalog

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubetail-org/kubetail/local-server/internal/lib/testutil"
	"github.com/kubetail-org/kubetail/local-server/internal/llm"
	"github.com/kubetail-org/kubetail/local-server/internal/services/poke"
	"github.com/kubetail-org/kubetail/local-server/internal/services/providercredentials"
)

// oMLXModels is GET /v1/models as oMLX's documentation gives it: every model
// it serves, whatever its kind, each with the context it is served at.
const oMLXModels = `{"object":"list","data":[
	{"id":"Qwen3.6-35B-A3B-4bit","object":"model","created":1,"owned_by":"omlx","model_type":"llm","max_model_len":262144},
	{"id":"gemma-4-vlm","object":"model","created":1,"owned_by":"omlx","model_type":"vlm","max_model_len":null},
	{"id":"bge-m3","object":"model","created":1,"owned_by":"omlx","model_type":"embedding","max_model_len":8192},
	{"id":"bge-reranker","object":"model","created":1,"owned_by":"omlx","model_type":"reranker"},
	{"id":"guard","object":"model","created":1,"owned_by":"omlx","model_type":"decision"},
	{"id":"whisper","object":"model","created":1,"owned_by":"omlx","model_type":"audio_stt"},
	{"id":"kokoro","object":"model","created":1,"owned_by":"omlx","model_type":"audio_tts"}
]}`

// compatibleRequest is one request a stub server took.
type compatibleRequest struct{ Method, Path, Authorization string }

// compatibleStub is a server of the user's at /v1: it lists models and answers
// one streamed reply. With key set it answers 401 to a request without it.
type compatibleStub struct {
	*httptest.Server
	mu       sync.Mutex
	requests []compatibleRequest
}

func newCompatibleStub(t *testing.T, models, key string) *compatibleStub {
	t.Helper()
	s := &compatibleStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, models) })
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ollamaReply)
	})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		s.mu.Lock()
		s.requests = append(s.requests, compatibleRequest{r.Method, r.URL.Path, auth})
		s.mu.Unlock()
		if key != "" && auth != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *compatibleStub) seen() []compatibleRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]compatibleRequest(nil), s.requests...)
}

// compatibleRow is the row as SyncCatalogs hands it to the reader.
func compatibleRow(baseURL string) llm.Provider {
	p := newOpenAICompatibleProvider()
	p.BaseURL = baseURL
	return p
}

// A model of a kind that does not chat is left out; the context window is what
// the server says it serves, and none where it says nothing.
func TestReadOpenAICompatibleModels(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		body string
		want []llm.Model
	}{
		"oMLX": {oMLXModels, []llm.Model{
			{ID: "Qwen3.6-35B-A3B-4bit", Label: "Qwen3.6-35B-A3B-4bit", ContextWindow: 262_144, Cache: llm.CacheAuto},
			{ID: "gemma-4-vlm", Label: "gemma-4-vlm", Cache: llm.CacheAuto},
		}},
		"a server that names no kind": {`{"data":[{"id":"a"},{"id":"b","max_model_len":-1},{"id":"a"},{"id":""}]}`, []llm.Model{
			{ID: "a", Label: "a", Cache: llm.CacheAuto},
			{ID: "b", Label: "b", Cache: llm.CacheAuto},
		}},
		"no models": {`{"object":"list","data":[]}`, nil},
	} {
		got, err := ReadOpenAICompatibleModels(t.Context(), compatibleRow(newCompatibleStub(t, tc.body, "").URL+"/v1"))
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, got, name)
	}
}

// Every failed read is an error, so the catalog is retried, and none names the
// endpoint or quotes its answer: catalogsync logs it on every retry.
func TestAnEndpointsReadErrorNamesNoEndpoint(t *testing.T) {
	t.Parallel()
	answering := func(h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	for name, tc := range map[string]struct{ base, want string }{
		"no server": {noDaemon(t), "catalog: the endpoint could not be reached"},
		"a refusal": {answering(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "private-body")
		}), "catalog: the endpoint's models list answered 404"},
		"another shape": {answering(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `<html>private-body</html>`)
		}), "catalog: the endpoint's models list is of another shape"},
		"a cut body": {answering(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			fmt.Fprint(w, `{"data":[`)
		}), "catalog: the endpoint could not be reached"},
		"no request": {"http://127.0.0.1:1\x00", "catalog: the endpoint's address makes no request"},
	} {
		_, err := ReadOpenAICompatibleModels(t.Context(), compatibleRow(tc.base+"/private-path"))
		assert.EqualError(t, err, tc.want, name)
	}
}

// compatibleApp is the catalog with every provider's own reader, synced.
func compatibleApp(t *testing.T) (*providercredentials.Service, *llm.Service) {
	t.Helper()
	creds := newCredentials(t, credentials{})
	svc := llm.New(New(Config{Credentials: creds}).Providers()...)
	stop := creds.SyncCatalogs(poke.New(), svc, Models(nil, ""))
	t.Cleanup(stop)
	return creds, svc
}

// The user's server, end to end: an address with no key is asked for its
// models and the 401 says it needs one; with the key its models are listed, and
// a turn on one completes, signed, at the address.
func TestTheUsersServerListsItsModelsAndAnswersATurn(t *testing.T) {
	t.Parallel()
	const key = "omlx-key"
	stub := newCompatibleStub(t, oMLXModels, key)
	creds, svc := compatibleApp(t)
	states, stopStates := creds.WatchCredentialsState()
	defer stopStates()
	frames, stopFrames := svc.WatchProvidersState()
	defer stopFrames()

	require.NoError(t, creds.SaveEndpoint(t.Context(), OpenAICompatibleID, stub.URL, true, ""))
	for {
		if st, _ := creds.State(OpenAICompatibleID); st.Failure == providercredentials.KeyNeeded {
			break
		}
		testutil.Recv(t, states, "the server's 401")
	}
	assert.Equal(t, []compatibleRequest{{http.MethodGet, "/v1/models", ""}}, stub.seen())

	require.NoError(t, creds.SaveEndpoint(t.Context(), OpenAICompatibleID, stub.URL, true, key))
	var listed []llm.Model
	for len(listed) == 0 {
		testutil.Recv(t, frames, "the server's models")
		p, _ := svc.Provider(OpenAICompatibleID)
		listed = p.Catalog
	}
	require.Len(t, listed, 2)
	assert.True(t, listed[0].Tools, "the user's word")

	target, err := svc.Resolve(OpenAICompatibleID, listed[0].ID, "")
	require.NoError(t, err)
	var text strings.Builder
	_, err = target.Stream(t.Context(), "", []llm.Message{{Role: "user", Blocks: []llm.Block{llm.TextBlock("hi")}}}, "", nil, nil, func(c llm.Chunk) { text.WriteString(c.Text) })
	require.NoError(t, err)
	assert.Equal(t, "hi", text.String())
	seen := stub.seen()
	assert.Equal(t, compatibleRequest{http.MethodPost, "/v1/chat/completions", "Bearer " + key}, seen[len(seen)-1])
}
