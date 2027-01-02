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

import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import type { Cluster } from '@/lib/clusters';
import type { SubscriptionPhase } from '@/lib/graphql/use-folded-subscription';
import type { LogSuggestions, LogWatch, LogWatchPattern } from '@/lib/log-watches';
import type { Model } from '@/lib/models';
import { clusterRecord } from '@/test-utils';

const { state, add, remove, mark, pick, cachedObjects, selectTab } = vi.hoisted(() => ({
  state: {} as {
    watches: LogWatch[] | undefined;
    watchesPhase: SubscriptionPhase;
    removeErrors: Map<string, string>;
    addError: string | null;
    patterns: LogWatchPattern[] | undefined;
    patternsPhase: SubscriptionPhase;
    markError: string | undefined;
    suggestions: LogSuggestions | undefined;
    suggestionsLive: boolean;
    pickError: string | null;
    clusters: Cluster[] | null;
    models: Model[];
    objects: { namespace: string; name: string }[];
    objectsPhase: SubscriptionPhase;
  },
  add: vi.fn(),
  remove: vi.fn(),
  mark: vi.fn(),
  pick: vi.fn(),
  cachedObjects: vi.fn(),
  selectTab: vi.fn(),
}));
vi.mock('@/lib/log-watches', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/log-watches')>()),
  useLogWatches: () => ({ watches: state.watches, phase: state.watchesPhase }),
  useLogWatchAdd: () => ({ adding: false, error: state.addError, add }),
  useLogWatchRemove: () => ({ removing: new Set(), errors: state.removeErrors, remove }),
  useLogWatchPatterns: () => ({ patterns: state.patterns, phase: state.patternsPhase }),
  useLogWatchPatternMarkSet: () => ({ marking: () => false, error: () => state.markError, mark }),
  useLogSuggestions: () => ({ suggestions: state.suggestions, live: state.suggestionsLive }),
  useLogSuggestionModelSet: () => ({ sending: false, error: state.pickError, pick }),
}));
vi.mock('@/lib/clusters', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/clusters')>()),
  useClusters: () => ({ clusters: state.clusters }),
}));
vi.mock('@/lib/cluster-cached-data-objects', () => ({
  useCachedObjectsOf: (...args: unknown[]) => {
    cachedObjects(...args);
    return { objects: state.objects, phase: state.objectsPhase };
  },
}));
vi.mock('@/lib/models', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/models')>()),
  useModels: () => ({ models: state.models, snapshotComplete: true }),
}));
vi.mock('@/lib/settings-tab', () => ({ useSelectSettingsTab: () => selectTab }));

const { LogWatchingSettings } = await import('./log-watching');

const watch = (over: Partial<LogWatch> = {}): LogWatch => ({
  id: 'w1',
  clusterID: 'id-prod',
  kind: 'Deployment',
  namespace: 'shop',
  name: 'web',
  learnUntil: '2030-01-02T00:00:00Z',
  learning: false,
  trouble: null,
  patternCount: 3,
  unmarkedCount: 2,
  ...over,
});

const pattern = (id: number, over: Partial<LogWatchPattern> = {}): LogWatchPattern => ({
  id,
  text: `pattern ${id}`,
  sample: `pattern ${id}`,
  warning: false,
  count: 1,
  lastSeenAt: new Date().toISOString(),
  mark: null,
  suggestion: null,
  ...over,
});

const model = (id: string, label: string): Model => ({
  provider: { id: 'local', label: 'Local' },
  id,
  label,
  efforts: [],
  defaultEffort: '',
  isDefault: false,
});

const prod = () => {
  const cluster = clusterRecord({ context: 'prod' });
  return { ...cluster, activeCache: cluster.activeCache && { ...cluster.activeCache, id: '7' } };
};

beforeEach(() => {
  vi.clearAllMocks();
  state.watches = [watch()];
  state.watchesPhase = 'live';
  state.removeErrors = new Map();
  state.addError = null;
  state.patterns = [];
  state.patternsPhase = 'live';
  state.markError = undefined;
  state.suggestions = { model: null, trouble: null };
  state.suggestionsLive = true;
  state.pickError = null;
  state.clusters = [prod()];
  state.models = [model('small', 'Small'), model('large', 'Large')];
  state.objects = [
    { namespace: 'shop', name: 'api' },
    { namespace: 'shop', name: 'web' },
  ];
  state.objectsPhase = 'live';
});

// Draws the tab afresh: a changed seam redraws no component that is mounted already.
function draw() {
  cleanup();
  render(<LogWatchingSettings />);
}

const services = () => screen.getByRole('list', { name: 'Watched services' });
const showEntries = async () => {
  await userEvent.click(screen.getByRole('button', { name: 'Show what shop/web writes' }));
};
const kinds = () => within(screen.getByRole('list', { name: 'Kinds of entries' })).getAllByRole('listitem');

describe('the watched services', () => {
  it('draw nothing before they are read, and say so when they cannot be', () => {
    state.watches = undefined;
    state.watchesPhase = 'connecting';
    draw();
    expect(screen.queryByRole('form')).not.toBeInTheDocument();
    expect(screen.queryByText('The watched services could not be loaded.')).not.toBeInTheDocument();

    state.watchesPhase = 'failed';
    draw();
    expect(screen.getByText('The watched services could not be loaded.')).toBeInTheDocument();
  });

  it('name their cluster, how they fare and what they wrote', () => {
    state.watches = [
      watch({ patternCount: 1, unmarkedCount: 1 }),
      watch({ id: 'w2', name: 'api', learning: true }),
      watch({ id: 'w3', name: 'db', kind: 'StatefulSet', clusterID: 'gone', trouble: 'The cluster did not answer.' }),
    ];
    draw();
    const [web, api, db] = within(services()).getAllByRole('listitem');
    expect(web).toHaveTextContent('shop/webDeployment · prod1 kind of entries, 1 not marked');
    expect(api).toHaveTextContent(/Learning until .*2030.* · 3 kinds of entries, 2 not marked/);
    expect(db).toHaveTextContent('shop/dbStatefulSetNot read now: The cluster did not answer. · 3 kinds');
  });

  it('stop after a confirm, which says why one was refused', async () => {
    const user = userEvent.setup();
    state.removeErrors = new Map([['w1', 'Not found']]);
    draw();
    await showEntries();
    await user.click(screen.getByRole('button', { name: 'Stop watching shop/web' }));
    const dialog = await screen.findByRole('dialog', { name: 'Stop watching shop/web?' });
    expect(screen.queryByText('No errors or warnings so far.')).not.toBeInTheDocument();
    expect(remove).not.toHaveBeenCalled();
    await user.click(within(dialog).getByRole('button', { name: 'Stop watching' }));
    expect(remove).toHaveBeenCalledWith('w1');
    expect(within(dialog).getByRole('alert')).toHaveTextContent('Not found');
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });
});

describe('what a service writes', () => {
  it('says that it loads, that it failed, and that there is none', async () => {
    state.patterns = undefined;
    state.patternsPhase = 'connecting';
    draw();
    await showEntries();
    expect(screen.getByText('Loading…')).toBeInTheDocument();
    state.patternsPhase = 'failed';
    draw();
    await showEntries();
    expect(screen.getByText('The entries could not be loaded.')).toBeInTheDocument();
    state.patterns = [];
    draw();
    await showEntries();
    expect(screen.getByText('No errors or warnings so far.')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Hide what shop/web writes' }));
    expect(screen.queryByText('No errors or warnings so far.')).not.toBeInTheDocument();
  });

  it('shows the kinds not marked first, and the others by their mark', async () => {
    const user = userEvent.setup();
    state.patterns = [
      pattern(1),
      pattern(2, { mark: 'Important' }),
      pattern(3, { mark: 'Unimportant', warning: true, count: 1200 }),
    ];
    draw();
    await showEntries();
    expect(kinds()).toHaveLength(1);
    expect(kinds()[0]).toHaveTextContent(/^Error · 1 entry · last .*pattern 1/);

    const show = screen.getByRole('combobox', { name: 'Show' });
    await user.selectOptions(show, 'Important');
    expect(kinds()[0]).toHaveTextContent('pattern 2');
    await user.selectOptions(show, 'Not important');
    expect(kinds()[0]).toHaveTextContent(/^Warning · 1,200 entries/);
    await user.selectOptions(show, 'All');
    expect(kinds()).toHaveLength(3);

    state.patterns = [pattern(1)];
    draw();
    await showEntries();
    await user.selectOptions(screen.getByRole('combobox', { name: 'Show' }), 'Important');
    expect(screen.getByText('None of its entries.')).toBeInTheDocument();
  });

  it('marks a kind by a press, and takes the mark back by another', async () => {
    const user = userEvent.setup();
    state.patterns = [pattern(1), pattern(2, { mark: 'Important' })];
    state.markError = 'Not found';
    draw();
    await showEntries();
    await user.selectOptions(screen.getByRole('combobox', { name: 'Show' }), 'All');
    await user.click(within(kinds()[0]).getByRole('button', { name: 'Not important' }));
    expect(mark).toHaveBeenLastCalledWith(1, 'Unimportant');
    expect(within(kinds()[0]).getByRole('alert')).toHaveTextContent('Not found');

    const marked = within(kinds()[1]).getByRole('button', { name: 'Important', pressed: true });
    await user.click(marked);
    expect(mark).toHaveBeenLastCalledWith(2, null);
  });

  it('draws the suggestion beside a kind not marked, and an example that differs', async () => {
    state.patterns = [
      pattern(1, { sample: 'pattern one', suggestion: { mark: 'Unimportant', reason: 'It retried.' } }),
      pattern(2, { suggestion: { mark: 'Important', reason: '' } }),
      pattern(3, { mark: 'Important', suggestion: { mark: 'Unimportant', reason: 'It retried.' } }),
    ];
    draw();
    await showEntries();
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Show' }), 'All');
    const [first, second, third] = kinds();
    expect(first).toHaveTextContent('The model suggests Not important: It retried.');
    expect(within(first).getByText('pattern one')).toBeInTheDocument();
    expect(second).toHaveTextContent(/The model suggests Important(?!:)/);
    expect(within(second).queryByText('Example')).not.toBeInTheDocument();
    expect(third).not.toHaveTextContent('The model suggests');
  });

  it('spells out a hidden character of an entry and of a reason', async () => {
    state.patterns = [pattern(1, { text: 'a\u202eb', suggestion: { mark: 'Important', reason: 'c\u202ed' } })];
    draw();
    await showEntries();
    expect(within(kinds()[0]).getAllByTitle('An invisible character').length).toBeGreaterThan(1);
    expect(kinds()[0].textContent).not.toContain('\u202e');
  });

  it('draws a page of a long list, and more by a press', async () => {
    state.patterns = Array.from({ length: 25 }, (_, n) => pattern(n + 1));
    draw();
    await showEntries();
    expect(kinds()).toHaveLength(20);
    await userEvent.click(screen.getByRole('button', { name: 'Show more (5)' }));
    expect(kinds()).toHaveLength(25);
    expect(screen.queryByRole('button', { name: /Show more/ })).not.toBeInTheDocument();
  });
});

describe('adding a service', () => {
  const form = () => within(screen.getByRole('form', { name: 'Add a service' }));

  it('picks one the cluster lists, of the kind chosen', async () => {
    const user = userEvent.setup();
    const staging = clusterRecord({ context: 'staging' });
    state.clusters = [prod(), staging];
    state.addError = 'Conflict';
    draw();
    expect(form().getByRole('button', { name: 'Watch' })).toBeDisabled();
    expect(form().getByRole('alert')).toHaveTextContent('Conflict');
    await user.selectOptions(form().getByRole('combobox', { name: 'Kind' }), 'StatefulSet');
    expect(cachedObjects).toHaveBeenLastCalledWith(
      { clusterID: 'id-prod', cacheID: '7' },
      { apiVersion: 'apps/v1', resource: 'statefulsets' },
      { unshared: true },
    );
    await user.selectOptions(form().getByRole('combobox', { name: 'Service' }), 'shop/api');
    await user.click(form().getByRole('button', { name: 'Watch' }));
    expect(add).toHaveBeenCalledWith({ clusterID: 'id-prod', kind: 'StatefulSet', namespace: 'shop', name: 'api' });

    await user.selectOptions(form().getByRole('combobox', { name: 'Cluster' }), 'staging');
    expect(cachedObjects.mock.lastCall![0]).toMatchObject({ clusterID: 'id-staging' });
  });

  it('says why none can be picked', () => {
    draw();
    const says = (text: string) => {
      draw();
      expect(screen.getByText(text)).toBeInTheDocument();
    };
    state.objects = [];
    says('This cluster has no Deployment.');
    state.objectsPhase = 'failed';
    says('This cluster’s services could not be loaded.');
    state.clusters = [{ ...prod(), activeCache: null }];
    says('Kubetail holds no list of this cluster’s services. Turn its sync on in Clusters.');
    state.watches = Array.from({ length: 20 }, (_, n) => watch({ id: `w${n}`, name: `s${n}` }));
    says('At most 20 services are watched. Stop one to add another.');
    state.clusters = null;
    says('No clusters to watch.');
  });
});

describe('the suggested marks', () => {
  const group = () => within(screen.getByRole('group', { name: 'Suggested marks' }));

  it('are off until a model is picked, and say where the entries go', async () => {
    const user = userEvent.setup();
    draw();
    expect(group().getByText(/The entries go to the model's provider/)).toHaveTextContent('At most 120 questions');
    await user.click(group().getByRole('button', { name: /^Model: Small/ }));
    await user.click(await screen.findByRole('menuitemradio', { name: /Large/ }));
    expect(pick).not.toHaveBeenCalled();
    await user.click(group().getByRole('button', { name: 'Suggest marks' }));
    expect(pick).toHaveBeenCalledWith({ model: { providerID: 'local', id: 'large' }, effort: '' });
  });

  it('change their model by a pick while on, and turn off', async () => {
    const user = userEvent.setup();
    state.suggestions = {
      model: { providerID: 'local', modelID: 'large', effort: null },
      trouble: 'The model is not available now.',
    };
    state.pickError = 'Validation error';
    draw();
    expect(group().getByText('The model is not available now.')).toBeInTheDocument();
    expect(group().getByRole('alert')).toHaveTextContent('Validation error');
    await user.click(group().getByRole('button', { name: /^Model: Large/ }));
    await user.click(await screen.findByRole('menuitemradio', { name: /Small/ }));
    expect(pick).toHaveBeenLastCalledWith({ model: { providerID: 'local', id: 'small' }, effort: '' });
    await user.click(group().getByRole('button', { name: 'Turn off' }));
    expect(pick).toHaveBeenLastCalledWith(null);
  });

  it('wait for a setting that is current, and for a model to pick', () => {
    state.suggestionsLive = false;
    draw();
    expect(group().getByRole('button', { name: 'Suggest marks' })).toBeDisabled();
    state.suggestionsLive = true;
    state.models = [];
    draw();
    expect(group().getByRole('button', { name: 'Suggest marks' })).toBeDisabled();
    expect(group().getByText(/No models are available right now/)).toBeInTheDocument();
    state.suggestions = undefined;
    draw();
    expect(screen.queryByRole('group', { name: 'Suggested marks' })).not.toBeInTheDocument();
  });

  it('link the picker to the providers', async () => {
    const user = userEvent.setup();
    draw();
    await user.click(group().getByRole('button', { name: /^Model: Small/ }));
    await user.click(await screen.findByRole('menuitem', { name: /providers/i }));
    expect(selectTab).toHaveBeenCalledWith('Providers');
  });
});
