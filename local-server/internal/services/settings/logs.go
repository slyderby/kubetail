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

	"github.com/kubetail-org/kubetail/local-server/internal/appdb"
)

// LogSuggestionModel is the model that suggests a mark for each new pattern of a watched
// log, by the ids the catalog names it with.
type LogSuggestionModel struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
	Effort     string `json:"effort,omitempty"`
}

// logSuggestionModel is unset until the user picks a model, so no model reads a watched
// log unasked. Unset is the strictest too.
var logSuggestionModel = Entry[LogSuggestionModel]{
	Key:       "logs.suggestions.model",
	Strictest: new(LogSuggestionModel{}),
	Check: func(m LogSuggestionModel) error {
		if m.ProviderID == "" || m.ModelID == "" {
			return errors.New("a suggestion model names its provider and its model")
		}
		return nil
	},
}

// GetLogSuggestionModel is the model that suggests marks, nil while it is unset.
func (s *Store) GetLogSuggestionModel(ctx context.Context) (*LogSuggestionModel, error) {
	m, _, err := readSetting(ctx, s.stmts.Stmts(), logSuggestionModel, "")
	if err != nil || m == (LogSuggestionModel{}) {
		return nil, err
	}
	return &m, nil
}

// SetLogSuggestionModel picks the model that suggests marks, nil for none: a
// SettingRefusal for one with no provider or no model id.
func (s *Store) SetLogSuggestionModel(ctx context.Context, m *LogSuggestionModel) error {
	return s.write(ctx, appdb.KeyLogSuggestionModel, func(st stmts) error {
		at := s.now().UnixMilli()
		if m == nil {
			return resetSetting(ctx, st, logSuggestionModel, "", at)
		}
		return writeSetting(ctx, st, logSuggestionModel, "", *m, at)
	})
}

// ListenForLogSuggestionModelChanges notifies after each write of the model. Listen
// before the first read.
func (s *Store) ListenForLogSuggestionModelChanges() ChangeNotifications {
	return s.db.ListenForChanges(appdb.KeyLogSuggestionModel)
}
