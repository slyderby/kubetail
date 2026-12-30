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

import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';

import type {
  EndpointDraft,
  ModelProviderCredentialState,
  SaveEndpointResult,
  SaveKeyResult,
} from '@/lib/provider-credentials';
import { expectCodeText, mockTauriCore } from '@/test-utils';

const { factory } = mockTauriCore();
vi.mock('@tauri-apps/api/core', () => factory());

const { SelectSettingsTab } = await import('@/lib/settings-tab');
const { ProviderSetupForm } = await import('./provider-setup-form');

const KEY = 'sk-typed-0123456789abcdef';

function credential(c: Partial<ModelProviderCredentialState> = {}): ModelProviderCredentialState {
  return {
    id: 'openai',
    label: 'OpenAI',
    keyVariable: 'OPENAI_API_KEY',
    host: null,
    takesEndpoint: false,
    endpoint: null,
    source: 'None',
    hasEnvironmentKey: false,
    hasSavedKey: false,
    failure: null,
    enabled: true,
    ...c,
  };
}

describe('ProviderSetupForm', () => {
  it("switches Bedrock's fields with its credential source", async () => {
    const user = userEvent.setup();
    render(<ProviderSetupForm sources={['aws-connector', 'access-key']} onClose={vi.fn()} />);

    expect(screen.getByRole('radiogroup', { name: 'Credentials' })).toBeInTheDocument();
    expect(screen.getByRole('radio', { name: 'AWS connector' })).toBeChecked();
    expect(screen.getByRole('radio', { name: 'AWS connector' })).toHaveAccessibleDescription(
      'Sign in through an AWS connector.',
    );
    expect(screen.getByRole('combobox', { name: 'Connector' })).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Region' })).toHaveTextContent('us-east-1');

    await user.click(screen.getByRole('radio', { name: 'Access key' }));

    expect(screen.getByRole('radio', { name: 'Access key' })).toBeChecked();
    expect(screen.queryByRole('combobox')).toBeNull();
  });

  it('marks each source that awaits its design as coming soon', () => {
    render(<ProviderSetupForm sources={['environment', 'api-key', 'azure-connector']} onClose={vi.fn()} />);

    expect(screen.getAllByText('Coming soon')).toHaveLength(1);
    expect(screen.getByRole('radio', { name: 'Azure connector' })).toHaveAccessibleDescription(
      'Sign in with your Azure account.',
    );
  });

  it('draws a lone source with no choice, by its note, and no fields for one that awaits its design', () => {
    render(<ProviderSetupForm sources={['azure-connector']} onClose={vi.fn()} />);

    expect(screen.queryByRole('radiogroup')).toBeNull();
    expect(screen.queryByRole('radio')).toBeNull();
    expect(screen.getByText('Sign in with your Azure account. Coming soon.')).toBeInTheDocument();
    expect(screen.queryByRole('textbox')).toBeNull();
  });

  // The host is Local-Server's, read from OLLAMA_HOST, so the form shows it and
  // has nothing to save.
  it('names the host a provider sends chats to, with nothing to save', async () => {
    const user = userEvent.setup();
    const onClose = vi.fn();
    render(
      <ProviderSetupForm
        sources={['host']}
        credential={credential({ id: 'ollama', label: 'Ollama', keyVariable: null, host: 'http://gpu.lan:11434' })}
        onClose={onClose}
      />,
    );

    expect(screen.getByText('Kubetail sends your chats to http://gpu.lan:11434.')).toBeInTheDocument();
    expect(screen.queryByText('Coming soon')).toBeNull();
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Close' }));
    expect(onClose).toHaveBeenCalledOnce();
  });

  // Local-Server picks the credential by a fixed order, so there is no choice to save.
  it.each(['None', 'EnvironmentKey', 'SavedKey', 'Connector'] as const)(
    'offers no Save for the environment variable while the credential is %s',
    async (source) => {
      const user = userEvent.setup();
      const onClose = vi.fn();
      render(
        <ProviderSetupForm
          sources={['environment', 'api-key', 'openrouter-connector']}
          credential={credential({ hasEnvironmentKey: true, source })}
          onSaveKey={vi.fn()}
          onClose={onClose}
        />,
      );
      await user.click(screen.getByRole('radio', { name: 'Environment variable' }));

      expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
      expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull();
      await user.click(screen.getByRole('button', { name: 'Close' }));
      expect(onClose).toHaveBeenCalledOnce();
    },
  );

  it('brings back Save and Cancel on leaving the environment variable for a saved key', async () => {
    const user = userEvent.setup();
    render(
      <ProviderSetupForm
        sources={['environment', 'api-key']}
        credential={credential()}
        onSaveKey={vi.fn()}
        onClose={vi.fn()}
      />,
    );
    await user.click(screen.getByRole('radio', { name: 'Saved key' }));

    expect(screen.getByRole('button', { name: 'Save' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Close' })).toBeNull();
  });

  it("draws a lone saved key's box alone, saying so once a key is saved", () => {
    const { rerender } = render(
      <ProviderSetupForm sources={['api-key']} credential={credential()} onSaveKey={vi.fn()} onClose={vi.fn()} />,
    );
    expect(screen.queryByRole('radio')).toBeNull();
    expect(screen.getByLabelText('API key', { selector: 'input' })).toBeEnabled();
    expect(screen.queryByText("A key Kubetail keeps in your system's password store.")).toBeNull();
    // No placeholder and no help: no line under the box.
    expect(screen.queryByText('Saved in your keychain')).toBeNull();

    rerender(
      <ProviderSetupForm
        sources={['api-key']}
        credential={credential({ hasSavedKey: true, source: 'SavedKey' })}
        onSaveKey={vi.fn()}
        onClose={vi.fn()}
      />,
    );
    expect(screen.getByText('A key is saved. Saving another replaces it.')).toBeInTheDocument();
  });

  it('says where the key is kept under the box, given a placeholder', () => {
    render(
      <ProviderSetupForm
        sources={['api-key']}
        credential={credential()}
        onSaveKey={vi.fn()}
        keyPlaceholder="sk-ant-…"
        onClose={vi.fn()}
      />,
    );
    expect(screen.getByLabelText('API key', { selector: 'input' })).toHaveAttribute('placeholder', 'sk-ant-…');
    expect(screen.getByText('Saved in your keychain')).toBeInTheDocument();
  });

  it('says where the key is kept under the box, beside its help', () => {
    render(
      <ProviderSetupForm
        sources={['api-key']}
        credential={credential()}
        onSaveKey={vi.fn()}
        keyHelp={<button type="button">Get a key</button>}
        onClose={vi.fn()}
      />,
    );
    expect(screen.getByLabelText('API key', { selector: 'input' })).not.toHaveAttribute('placeholder');
    expect(screen.getByRole('button', { name: 'Get a key' })).toBeInTheDocument();
    expect(screen.getByText('Saved in your keychain')).toBeInTheDocument();
  });

  it.each([
    ['SavedKey', 'Saved key'],
    ['EnvironmentKey', 'Environment variable'],
    ['Connector', 'OpenRouter connector'],
    ['None', 'Environment variable'],
    ['Restoring', 'Environment variable'],
  ] as const)('opens on the source that signs, %s', (source, name) => {
    render(
      <ProviderSetupForm
        sources={['environment', 'api-key', 'openrouter-connector']}
        credential={credential({ source })}
        onClose={vi.fn()}
      />,
    );
    expect(screen.getByRole('radio', { name })).toBeChecked();
  });

  it('saves a key through the hook, then clears the box and closes', async () => {
    const user = userEvent.setup();
    const onSaveKey = vi.fn((_key: string) => Promise.resolve<SaveKeyResult>('saved'));
    const onClose = vi.fn();
    render(
      <ProviderSetupForm
        sources={['environment', 'api-key']}
        credential={credential()}
        onSaveKey={onSaveKey}
        onClose={onClose}
      />,
    );
    await user.click(screen.getByRole('radio', { name: 'Saved key' }));

    const key = screen.getByLabelText('API key', { selector: 'input' });
    expect(key).toHaveAttribute('type', 'password');
    expect(key).toHaveAttribute('autocomplete', 'off');
    expect(key).toHaveAttribute('spellcheck', 'false');
    expectCodeText(key);
    const save = screen.getByRole('button', { name: 'Save' });
    expect(save).toBeDisabled();
    await user.type(key, '   ');
    expect(save).toBeDisabled();

    await user.clear(key);
    await user.type(key, KEY);
    await user.click(save);

    expect(onSaveKey).toHaveBeenCalledExactlyOnceWith(KEY);
    expect(key).toHaveValue('');
    expect(onClose).toHaveBeenCalledOnce();
    expect(document.body).not.toHaveTextContent(KEY);
  });

  it.each([
    ['bad-key', 'That does not look like an API key.'],
    ['not-saved', "Your system's password store refused the key. Nothing was saved."],
    ['failed', 'Kubetail could not save the key.'],
  ] as const)('keeps the key and says why on %s', async (result, line) => {
    const user = userEvent.setup();
    const onClose = vi.fn();
    render(
      <ProviderSetupForm
        sources={['api-key']}
        credential={credential()}
        onSaveKey={() => Promise.resolve(result)}
        onClose={onClose}
      />,
    );
    const key = screen.getByLabelText('API key', { selector: 'input' });
    await user.type(key, KEY);
    await user.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('alert')).toHaveTextContent(line);
    expect(key).toHaveValue(KEY);
    expect(onClose).not.toHaveBeenCalled();
  });

  it("clears a failed save's line once the key is edited", async () => {
    const user = userEvent.setup();
    render(
      <ProviderSetupForm
        sources={['api-key']}
        credential={credential()}
        onSaveKey={() => Promise.resolve('bad-key')}
        onClose={vi.fn()}
      />,
    );
    const key = screen.getByLabelText('API key', { selector: 'input' });
    await user.type(key, KEY);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByRole('alert')).toBeInTheDocument();

    await user.type(key, 'x');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  // Placeholder sources: nothing saves them yet, so Save is drawn disabled.
  it('holds Save disabled on a source nothing saves yet', async () => {
    const user = userEvent.setup();
    render(<ProviderSetupForm sources={['aws-connector', 'openrouter-connector']} onClose={vi.fn()} />);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();

    await user.click(screen.getByRole('radio', { name: 'OpenRouter connector' }));
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Open Connectors' })).toBeInTheDocument();
  });

  it('holds Save down while a save is in flight', async () => {
    const user = userEvent.setup();
    let finish: (r: SaveKeyResult) => void = () => {};
    const onSaveKey = vi.fn(
      () =>
        new Promise<SaveKeyResult>((resolve) => {
          finish = resolve;
        }),
    );
    render(
      <ProviderSetupForm sources={['api-key']} credential={credential()} onSaveKey={onSaveKey} onClose={vi.fn()} />,
    );
    await user.type(screen.getByLabelText('API key', { selector: 'input' }), KEY);
    await user.click(screen.getByRole('button', { name: 'Save' }));

    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    finish('failed');
    expect(await screen.findByRole('alert')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled();
  });

  // With no way to save, as on a placeholder row, no secret is typed into the webview.
  it('draws the saved key box disabled without a save', async () => {
    const user = userEvent.setup();
    render(<ProviderSetupForm sources={['azure-connector', 'api-key']} onClose={vi.fn()} />);

    await user.click(screen.getByRole('radio', { name: 'Saved key' }));

    expect(screen.getByLabelText('API key', { selector: 'input' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    expect(screen.getByRole('radio', { name: 'Saved key' })).toHaveAccessibleDescription(
      "A key Kubetail keeps in your system's password store.",
    );
  });

  it('says whether the key variable is set, when it signs, and how to use it over a saved key', () => {
    const { rerender } = render(
      <ProviderSetupForm sources={['environment', 'api-key']} credential={credential()} onClose={vi.fn()} />,
    );
    const env = () => screen.getByRole('radio', { name: 'Environment variable' });
    expect(env()).toHaveAccessibleDescription(
      'OPENAI_API_KEY is not set. Kubetail reads it from your login shell when it starts, and uses it while no key is saved and no connector is connected.',
    );

    rerender(
      <ProviderSetupForm
        sources={['environment', 'api-key']}
        credential={credential({ hasEnvironmentKey: true, source: 'EnvironmentKey' })}
        onClose={vi.fn()}
      />,
    );
    const whenItSigns =
      'Kubetail uses OPENAI_API_KEY from your environment while no key is saved and no connector is connected.';
    expect(env()).toHaveAccessibleDescription(whenItSigns);

    rerender(
      <ProviderSetupForm
        sources={['environment', 'api-key']}
        credential={credential({ hasEnvironmentKey: true, hasSavedKey: true, source: 'SavedKey' })}
        onClose={vi.fn()}
      />,
    );
    expect(env()).toHaveAccessibleDescription(
      `${whenItSigns} To use it now, choose Remove key… in the provider’s menu.`,
    );
    expect(screen.getByRole('radio', { name: 'Saved key' })).toHaveAccessibleDescription(
      'A key is saved. Saving another replaces it.',
    );

    // Removing the saved key would leave the connector signing.
    rerender(
      <ProviderSetupForm
        sources={['environment', 'api-key']}
        credential={credential({ hasEnvironmentKey: true, hasSavedKey: true, source: 'Connector' })}
        onClose={vi.fn()}
      />,
    );
    expect(env()).toHaveAccessibleDescription(whenItSigns);
  });

  it.each([
    ['openrouter-connector', 'OpenRouter connector', 'Sign in with your OpenRouter account.'],
    ['google-connector', 'Google connector', 'Sign in with your Google account.'],
  ] as const)('sends %s to the Connectors tab, closing the form', async (connector, name, description) => {
    const user = userEvent.setup();
    const selectTab = vi.fn();
    const onClose = vi.fn();
    render(
      <SelectSettingsTab value={selectTab}>
        <ProviderSetupForm sources={['environment', connector]} onClose={onClose} />
      </SelectSettingsTab>,
    );

    const source = screen.getByRole('radio', { name });
    expect(source).toHaveAccessibleDescription(description);
    expect(screen.queryByText('Coming soon')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Open Connectors' })).toBeNull();

    await user.click(source);
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Open Connectors' }));

    expect(onClose).toHaveBeenCalledOnce();
    expect(selectTab).toHaveBeenCalledExactlyOnceWith('Connectors');
  });

  it.each([['aws-connector'], ['api-key']] as const)('collapses on a ghost Cancel (%s)', async (source) => {
    const user = userEvent.setup();
    const onClose = vi.fn();
    render(<ProviderSetupForm sources={[source]} credential={credential()} onSaveKey={vi.fn()} onClose={onClose} />);

    const cancel = screen.getByRole('button', { name: 'Cancel' });
    // Ghost: no outline's fill.
    expect(cancel).not.toHaveClass('bg-background');
    await user.click(cancel);

    expect(onClose).toHaveBeenCalledOnce();
  });

  describe('an endpoint', () => {
    const own = (c: Partial<ModelProviderCredentialState> = {}) =>
      credential({ id: 'openai-compatible', label: 'Own server', keyVariable: null, takesEndpoint: true, ...c });
    const address = () => screen.getByRole('textbox', { name: 'Address' });
    const key = () => screen.getByLabelText('API key (optional)');
    const tools = () => screen.getByRole('checkbox', { name: 'Let its models use tools' });
    const save = () => screen.getByRole('button', { name: 'Save' });

    function show(c: ModelProviderCredentialState, result: SaveEndpointResult = 'saved') {
      const onSaveEndpoint = vi.fn((_endpoint: EndpointDraft) => Promise.resolve(result));
      const onClose = vi.fn();
      const view = render(
        <ProviderSetupForm sources={['endpoint']} credential={c} onSaveEndpoint={onSaveEndpoint} onClose={onClose} />,
      );
      return { ...view, onSaveEndpoint, onClose };
    }

    it('saves an address with no key, its models offered tools, then closes', async () => {
      const user = userEvent.setup();
      const { onSaveEndpoint, onClose } = show(own());

      expect(screen.queryByRole('radio')).toBeNull();
      expect(
        screen.getByText(
          'Kubetail sends your chats to this address. Over http to another machine, they travel unencrypted.',
        ),
      ).toBeInTheDocument();
      expect(address()).toHaveAttribute('placeholder', 'http://127.0.0.1:8000/v1');
      expectCodeText(address());
      expect(key()).toHaveAccessibleDescription(
        "Leave this blank if the server asks for none. A key is kept in your system's password store.",
      );
      expect(tools()).toBeChecked();
      expect(save()).toBeDisabled();

      await user.type(address(), '  127.0.0.1:8000 ');
      await user.click(save());

      expect(onSaveEndpoint).toHaveBeenCalledExactlyOnceWith({ baseURL: '127.0.0.1:8000', tools: true, key: '' });
      expect(onClose).toHaveBeenCalledOnce();
    });

    it('starts on the saved address and tools, and says a saved key is kept', async () => {
      const user = userEvent.setup();
      const { onSaveEndpoint } = show(
        own({ endpoint: { baseURL: 'http://gpu.lan:8000/v1', tools: false }, hasSavedKey: true, source: 'SavedKey' }),
      );

      expect(address()).toHaveValue('http://gpu.lan:8000/v1');
      expect(tools()).not.toBeChecked();
      expect(key()).toHaveValue('');
      expect(key()).toHaveAccessibleDescription(
        'A key is saved for this server. Leave this blank to keep it. Another server needs its own key.',
      );

      await user.click(tools());
      await user.click(save());
      expect(onSaveEndpoint).toHaveBeenCalledExactlyOnceWith({
        baseURL: 'http://gpu.lan:8000/v1',
        tools: true,
        key: '',
      });
    });

    it('sends the key once, clears its box and calls onEndpointSaved in place of onClose', async () => {
      const user = userEvent.setup();
      const onSaveEndpoint = vi.fn((_endpoint: EndpointDraft) => Promise.resolve<SaveEndpointResult>('saved'));
      const onEndpointSaved = vi.fn();
      const onClose = vi.fn();
      render(
        <ProviderSetupForm
          sources={['endpoint']}
          credential={own()}
          onSaveEndpoint={onSaveEndpoint}
          onEndpointSaved={onEndpointSaved}
          onClose={onClose}
        />,
      );
      expect(key()).toHaveAttribute('type', 'password');
      expect(key()).toHaveAttribute('autocomplete', 'off');
      expectCodeText(key());

      await user.type(address(), 'localhost:1234');
      await user.type(key(), ' omlx ');
      await user.click(save());

      expect(onSaveEndpoint).toHaveBeenCalledExactlyOnceWith({ baseURL: 'localhost:1234', tools: true, key: 'omlx' });
      expect(key()).toHaveValue('');
      expect(onEndpointSaved).toHaveBeenCalledOnce();
      expect(onClose).not.toHaveBeenCalled();
      await user.click(screen.getByRole('button', { name: 'Cancel' }));
      expect(onClose).toHaveBeenCalledOnce();
    });

    it.each([
      ['bad-endpoint', 'That does not look like a server’s address. Leave out any user name, password or query.'],
      ['bad-key', 'That does not look like an API key.'],
      ['not-saved', "Your system's password store refused the key. Nothing was saved."],
      ['failed', 'Kubetail could not save the server.'],
    ] as const)('keeps what was typed and says why on %s, until an edit', async (result, line) => {
      const user = userEvent.setup();
      const { onClose } = show(own(), result);
      await user.type(address(), 'nope');
      await user.type(key(), KEY);
      await user.click(save());

      expect(await screen.findByRole('alert')).toHaveTextContent(line);
      expect(address()).toHaveValue('nope');
      expect(key()).toHaveValue(KEY);
      expect(onClose).not.toHaveBeenCalled();

      await user.type(address(), 'x');
      expect(screen.queryByRole('alert')).toBeNull();
      await user.click(save());
      expect(await screen.findByRole('alert')).toBeInTheDocument();
      await user.type(key(), 'x');
      expect(screen.queryByRole('alert')).toBeNull();
    });

    it('draws every box disabled without a save', () => {
      render(
        <ProviderSetupForm
          sources={['endpoint']}
          credential={own({ endpoint: { baseURL: 'http://h/v1', tools: true } })}
          onClose={vi.fn()}
        />,
      );
      expect(address()).toBeDisabled();
      expect(key()).toBeDisabled();
      expect(tools()).toHaveAttribute('aria-disabled', 'true');
      expect(save()).toBeDisabled();
    });
  });
});
