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

// The Settings dialog's Logs tab: the model that suggests which entries of the logs matter.
// It is off until the user turns it on, since the model's provider then reads the entries.
// While on, a pick writes the setting at once.
import { Button } from '@kubetail/ui/elements/button';
import { useState } from 'react';

import { ModelPicker } from '@/components/primitives/model-picker';
import { VisibleText } from '@/components/primitives/visible-text';
import { MAX_SUGGESTIONS_PER_HOUR, useLogSuggestionModelSet, useLogSuggestions } from '@/lib/log-watch';
import { modelOf, NO_MODELS_TEXT, seedPick, useModels } from '@/lib/models';
import type { ModelPick } from '@/lib/models';
import { useSelectSettingsTab } from '@/lib/settings-tab';

import { Intro } from './group';

export function LogsSettings() {
  const { suggestions, live } = useLogSuggestions();
  const { models, snapshotComplete } = useModels();
  const { sending, error, pick: write } = useLogSuggestionModelSet();
  const selectTab = useSelectSettingsTab();
  const [chosen, setChosen] = useState<ModelPick>();
  if (!suggestions) return null;

  const { model, trouble } = suggestions;
  const pick = model
    ? {
        model: { providerID: model.providerID, id: model.modelID },
        effort: model.effort ?? '',
      }
    : (chosen ?? seedPick(models));
  return (
    <Intro
      lede={`A model can suggest which entries on a cluster's Logs page matter, and which matter once they repeat. It reads one example of each new kind, from every service whose logs Kubetail reads, with what you said of others. It changes nothing itself. The examples go to the model's provider, with the secrets Kubetail recognizes blanked. At most ${MAX_SUGGESTIONS_PER_HOUR} questions an hour.`}
    >
      <div className="flex flex-wrap items-center gap-2">
        {pick && (
          <ModelPicker
            models={models}
            pick={pick}
            picked={modelOf(models, pick.model)}
            onPick={(next) => (model ? void write(next) : setChosen(next))}
            onManageProviders={() => selectTab('Providers')}
          />
        )}
        {model ? (
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={sending || !live}
            onClick={() => void write(null)}
          >
            Turn off
          </Button>
        ) : (
          <Button type="button" size="sm" disabled={sending || !live || !pick} onClick={() => pick && void write(pick)}>
            Suggest rules
          </Button>
        )}
      </div>
      {!pick && snapshotComplete && <p className="text-xs text-muted-foreground">{NO_MODELS_TEXT}</p>}
      {trouble && (
        <p className="text-xs text-muted-foreground">
          <VisibleText text={trouble} />
        </p>
      )}
      {error && (
        <p role="alert" className="text-xs text-destructive">
          <VisibleText text={error} />
        </p>
      )}
    </Intro>
  );
}
