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

import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import type { LogSuggestions } from '@/lib/log-watch';
import type { Model } from '@/lib/models';

const { state, pick, selectTab } = vi.hoisted(() => ({
  state: {} as {
    suggestions: LogSuggestions | undefined;
    suggestionsLive: boolean;
    pickError: string | null;
    models: Model[];
  },
  pick: vi.fn(),
  selectTab: vi.fn(),
}));
vi.mock('@/lib/log-watch', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/log-watch')>()),
  useLogSuggestions: () => ({
    suggestions: state.suggestions,
    live: state.suggestionsLive,
  }),
  useLogSuggestionModelSet: () => ({
    sending: false,
    error: state.pickError,
    pick,
  }),
}));
vi.mock('@/lib/models', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/models')>()),
  useModels: () => ({ models: state.models, snapshotComplete: true }),
}));
vi.mock('@/lib/settings-tab', () => ({
  useSelectSettingsTab: () => selectTab,
}));

const { LogsSettings } = await import('./logs');

const model = (id: string, label: string): Model => ({
  provider: { id: 'local', label: 'Local' },
  id,
  label,
  efforts: [],
  defaultEffort: '',
  isDefault: false,
});

beforeEach(() => {
  vi.clearAllMocks();
  state.suggestions = { model: null, trouble: null };
  state.suggestionsLive = true;
  state.pickError = null;
  state.models = [model('small', 'Small'), model('large', 'Large')];
});

// Draws the tab afresh: a changed seam redraws no component that is mounted already.
function draw() {
  cleanup();
  return render(<LogsSettings />);
}

describe('the suggested rules', () => {
  it('are off until a model is picked, and say where the entries go', async () => {
    const user = userEvent.setup();
    draw();
    expect(screen.getByText(/The examples go to the model's provider/)).toHaveTextContent('At most 120 questions');
    await user.click(screen.getByRole('button', { name: /^Model: Small/ }));
    await user.click(await screen.findByRole('menuitemradio', { name: /Large/ }));
    expect(pick).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'Suggest rules' }));
    expect(pick).toHaveBeenCalledWith({
      model: { providerID: 'local', id: 'large' },
      effort: '',
    });
  });

  it('change their model by a pick while on, and turn off', async () => {
    const user = userEvent.setup();
    state.suggestions = {
      model: { providerID: 'local', modelID: 'large', effort: null },
      trouble: 'The model is not available now.',
    };
    state.pickError = 'Validation error';
    draw();
    expect(screen.getByText('The model is not available now.')).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('Validation error');
    await user.click(screen.getByRole('button', { name: /^Model: Large/ }));
    await user.click(await screen.findByRole('menuitemradio', { name: /Small/ }));
    expect(pick).toHaveBeenLastCalledWith({
      model: { providerID: 'local', id: 'small' },
      effort: '',
    });
    await user.click(screen.getByRole('button', { name: 'Turn off' }));
    expect(pick).toHaveBeenLastCalledWith(null);
  });

  it('wait for a setting that is current, and for a model to pick', () => {
    state.suggestionsLive = false;
    draw();
    expect(screen.getByRole('button', { name: 'Suggest rules' })).toBeDisabled();
    state.suggestionsLive = true;
    state.models = [];
    draw();
    expect(screen.getByRole('button', { name: 'Suggest rules' })).toBeDisabled();
    expect(screen.getByText(/No models are available right now/)).toBeInTheDocument();
    state.suggestions = undefined;
    expect(draw().container).toBeEmptyDOMElement();
  });

  it('link the picker to the providers', async () => {
    const user = userEvent.setup();
    draw();
    await user.click(screen.getByRole('button', { name: /^Model: Small/ }));
    await user.click(await screen.findByRole('menuitem', { name: /providers/i }));
    expect(selectTab).toHaveBeenCalledWith('Providers');
  });
});
