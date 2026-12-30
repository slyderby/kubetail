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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/kubetail-org/kubetail/local-server/internal/llm"
)

// OpenAICompatibleID is the id of the row for a server of the user's that
// speaks OpenAI's API: oMLX, LM Studio, llama.cpp, vLLM.
const OpenAICompatibleID = "openai-compatible"

// newOpenAICompatibleProvider is that server. It has no base URL of its own:
// the user sets the address, and each model it lists is served there.
func newOpenAICompatibleProvider() llm.Provider {
	return llm.Provider{ID: OpenAICompatibleID, Label: "OpenAI-compatible server", Dialect: llm.DialectChatCompletions}
}

// ReadOpenAICompatibleModels reads the server's GET /models off p, whose base
// URL is the user's endpoint, in the server's order. A model that says it is
// of a kind that does not chat is left out; most servers name no kind. The
// context window is stated where the server states it, as oMLX and vLLM do.
// Whether a model takes tools is the user's word, which SyncCatalogs sets.
func ReadOpenAICompatibleModels(ctx context.Context, p llm.Provider) ([]llm.Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.BaseURL+"/models", nil)
	if err != nil {
		// Its error quotes the endpoint.
		return nil, errors.New("catalog: the endpoint's address makes no request")
	}
	resp, err := llm.SignedDo(p, req)
	if err != nil {
		return nil, reachError(ctx, "the endpoint", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog: the endpoint's models list answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBody))
	if err != nil {
		return nil, reachError(ctx, "the endpoint", err)
	}
	var list struct {
		Data []struct {
			ID   string `json:"id"`
			Type string `json:"model_type"`
			// ContextWindow is the most the server reads in one request.
			ContextWindow int `json:"max_model_len"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &list) != nil {
		// Its error can quote the body.
		return nil, errors.New("catalog: the endpoint's models list is of another shape")
	}
	var models []llm.Model
	for _, m := range list.Data {
		listed := slices.ContainsFunc(models, func(l llm.Model) bool { return l.ID == m.ID })
		if m.ID == "" || listed || !chats(m.Type) {
			continue
		}
		models = append(models, llm.Model{
			ID: m.ID, Label: m.ID, ContextWindow: max(0, m.ContextWindow), Cache: llm.CacheAuto,
		})
	}
	return models, nil
}

// chats says a model of oMLX's model_type kind answers a chat. A kind this
// build does not know is listed: a model that cannot chat costs a refused
// send, and one left out is lost.
func chats(kind string) bool {
	switch kind {
	case "embedding", "reranker", "decision":
		return false
	}
	return !strings.HasPrefix(kind, "audio_")
}
