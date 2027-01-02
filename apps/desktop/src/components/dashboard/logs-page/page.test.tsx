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

import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useSyncExternalStore } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { SubscriptionPhase } from '@/lib/graphql/use-folded-subscription';
import type { LogWatchPattern, LogWatchRule, LogWatchService, LogWatchState } from '@/lib/log-watch';
import { stubLayout } from '@/test-utils';

const { seam, useSeam, redraw, setReading, setRule, openObject, watched } = vi.hoisted(() => ({
  seam: {} as {
    active: boolean;
    state: LogWatchState | undefined;
    phase: SubscriptionPhase;
    readingError: string | null;
    ruleError: string | undefined;
    namespace: string | undefined;
    ready: boolean;
  },
  ...(() => {
    // A hook that reads the seam draws again on `redraw`, as the real one does on a frame.
    let version = 0;
    const listeners = new Set<() => void>();
    return {
      useSeam: () =>
        useSyncExternalStore(
          (listener) => {
            listeners.add(listener);
            return () => listeners.delete(listener);
          },
          () => version,
        ),
      redraw: () => {
        version += 1;
        listeners.forEach((listener) => listener());
      },
    };
  })(),
  setReading: vi.fn(),
  setRule: vi.fn(),
  openObject: vi.fn(),
  watched: vi.fn(),
}));
vi.mock('@/lib/active-cluster', () => ({
  useActiveCluster: () => ({ clusterID: 'c1', active: seam.active }),
}));
vi.mock('@/lib/namespace-scope', () => ({
  useNamespaceScope: () => {
    useSeam();
    return { namespace: seam.namespace };
  },
}));
vi.mock('@/lib/log-windows', () => ({
  useLogWindows: () => ({ ready: seam.ready, openObject }),
}));
vi.mock('@/lib/log-watch', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/log-watch')>()),
  useLogWatchState: (clusterID: string) => {
    watched(clusterID);
    useSeam();
    return { state: seam.state, phase: seam.phase };
  },
  useLogWatchReadingSet: () => ({
    sending: false,
    error: seam.readingError,
    setReading,
  }),
  useLogEntryRuleSet: () => ({
    saving: () => false,
    error: () => seam.ruleError,
    setRule,
  }),
  useLogRulePreview: () => ({ preview: undefined, settled: false, error: null }),
}));

const { LogsPage } = await import('./page');

const NOW = Date.parse('2030-01-01T12:00:00Z');

const service = (id: string, over: Partial<LogWatchService> = {}): LogWatchService => ({
  id,
  kind: 'Deployment',
  namespace: 'shop',
  name: id,
  uid: `uid-${id}`,
  gone: false,
  learnUntil: '2030-01-02T00:00:00Z',
  learning: false,
  trouble: null,
  ...over,
});

const pattern = (serviceID: string, id: number, over: Partial<LogWatchPattern> = {}): LogWatchPattern => ({
  serviceID,
  id,
  text: `entry ${id}`,
  sample: `entry ${id}`,
  level: 'Error',
  count: id,
  firstSeenAt: '2030-01-01T09:00:00Z',
  lastSeenAt: new Date(NOW - id * 60_000).toISOString(),
  fields: [],
  rule: null,
  now: null,
  reached: null,
  suggestion: null,
  ...over,
});

const rule = (over: Partial<LogWatchRule> = {}): LogWatchRule => ({
  mark: null,
  steps: [],
  countBy: null,
  shared: false,
  ...over,
});

const logs = (over: Partial<LogWatchState> = {}): LogWatchState => ({
  reading: true,
  trouble: null,
  services: [service('api'), service('db', { kind: 'StatefulSet', namespace: 'data' })],
  skippedCount: 0,
  patterns: [
    pattern('api', 1, {
      text: 'payment <*> lost',
      sample: 'payment 7 lost',
      rule: rule({ mark: 'Important' }),
    }),
    pattern('api', 2, {
      level: 'Warning',
      suggestion: { mark: 'Unimportant', repeats: false, countBy: null, reason: 'It retried.' },
    }),
    pattern('db', 3, { rule: rule({ mark: 'Unimportant' }) }),
  ],
  patternCount: 3,
  otherCount: 0,
  ...over,
});

const bodyRows = () => screen.getAllByRole('row').filter((r) => r.closest('tbody'));
const entries = () => bodyRows().map((r) => within(r).getAllByRole('cell')[3].textContent);

// Draws the page afresh: a changed seam redraws no component that is mounted already.
function draw() {
  cleanup();
  return render(<LogsPage />);
}

// Rows render only inside a laid-out viewport (see VirtualTable).
stubLayout(400);

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'] });
  vi.setSystemTime(NOW);
  vi.clearAllMocks();
  seam.active = true;
  seam.state = logs();
  seam.phase = 'live';
  seam.readingError = null;
  seam.ruleError = undefined;
  seam.namespace = undefined;
  seam.ready = true;
});
afterEach(() => {
  vi.useRealTimers();
  localStorage.clear();
});

describe('the Logs page', () => {
  it('waits for a synced cluster, for its state, and says when that cannot be loaded', () => {
    seam.active = false;
    draw();
    expect(screen.getByText(/No synced cache/)).toBeInTheDocument();
    expect(watched).not.toHaveBeenCalled();

    seam.active = true;
    seam.state = undefined;
    seam.phase = 'connecting';
    draw();
    expect(screen.getByText('Loading logs…')).toBeInTheDocument();
    expect(watched).toHaveBeenLastCalledWith('c1');

    seam.phase = 'failed';
    draw();
    expect(screen.getByText('The logs could not be loaded.')).toBeInTheDocument();
  });

  it('has a cluster nobody decided on read, once, and leaves a paused one paused', () => {
    seam.state = logs({
      reading: null,
      services: [],
      patterns: [],
      patternCount: 0,
    });
    draw();
    act(redraw);
    expect(setReading).toHaveBeenCalledExactlyOnceWith(true);
    expect(screen.getByText('Loading logs…')).toBeInTheDocument();

    // A refusal is said, with a way to try again.
    seam.readingError = 'Validation error';
    draw();
    expect(screen.getByRole('alert')).toHaveTextContent('Validation error');
    expect(screen.getByRole('button', { name: 'Resume' })).toBeEnabled();

    setReading.mockClear();
    seam.readingError = null;
    seam.state = logs({ reading: false });
    draw();
    expect(setReading).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Resume' }));
    expect(setReading).toHaveBeenCalledWith(true);
    expect(bodyRows()).toHaveLength(3);
  });

  it('says that nothing was written so far, in the namespace picked', () => {
    seam.state = logs({ patterns: [], patternCount: 0 });
    draw();
    expect(screen.getByText('No entries so far.')).toBeInTheDocument();
    seam.namespace = 'a\u200bb';
    draw();
    expect(screen.getByText(/so far in/)).toHaveTextContent('No entries so far in a\\u{200B}b.');
  });

  it('draws the last written first, and sorts by a press', () => {
    draw();
    expect(entries()).toEqual(['payment <*> lost', 'entry 2', 'entry 3']);
    expect(bodyRows().map((r) => within(r).getAllByRole('cell')[4].textContent)).toEqual([
      'Important',
      'Suggested: not important',
      'Not important',
    ]);
    seam.state = logs({ patterns: [pattern('api', 4)] });
    act(redraw);
    expect(within(bodyRows()[0]).getAllByRole('cell')[4]).toHaveTextContent('—');
    seam.state = logs();
    act(redraw);
    fireEvent.click(screen.getByRole('button', { name: /Count/ }));
    expect(entries()).toEqual(['entry 3', 'entry 2', 'payment <*> lost']);
    fireEvent.click(screen.getByRole('button', { name: /Count/ }));
    expect(entries()[0]).toBe('payment <*> lost');
    for (const [column, first] of [
      ['Importance', 'payment <*> lost'],
      ['Entry', 'entry 2'],
      ['Service', 'entry 3'],
      ['Level', 'payment <*> lost'],
    ]) {
      fireEvent.click(screen.getByRole('button', { name: new RegExp(column) }));
      expect(entries()[0], column).toBe(first);
    }
    expect(screen.getByText('Sorted by level')).toBeInTheDocument();
  });

  it('narrows by text, level, service and importance', async () => {
    const user = userEvent.setup();
    draw();
    expect(screen.getAllByRole('tab').map((t) => t.textContent)).toEqual([
      'Notable3',
      'Errors2',
      'Warnings1',
      'Other0',
    ]);
    await user.click(screen.getByRole('tab', { name: /Warnings/ }));
    expect(entries()).toEqual(['entry 2']);
    await user.click(screen.getByRole('tab', { name: /Notable/ }));

    const search = screen.getByRole('searchbox', {
      name: 'Filter log entries',
    });
    await user.type(search, 'PAYMENT 7');
    expect(entries()).toEqual(['payment <*> lost']);
    expect(screen.getByText('Showing 1 of 3 kinds of entries')).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: /Warnings/ })).toHaveTextContent('Warnings0');
    await user.type(search, '{Escape}');
    expect(entries()).toHaveLength(3);

    await user.selectOptions(screen.getByRole('combobox', { name: 'Service' }), 'data/db');
    expect(entries()).toEqual(['entry 3']);
    await user.selectOptions(screen.getByRole('combobox', { name: 'Service' }), 'All services');
    await user.selectOptions(screen.getByRole('combobox', { name: 'Importance' }), 'No rule');
    expect(entries()).toEqual(['entry 2']);
  });

  it('keeps to the namespace scope, whose change lets go of the service and the open entry', async () => {
    const user = userEvent.setup();
    draw();
    await user.selectOptions(screen.getByRole('combobox', { name: 'Service' }), 'data/db');
    await user.click(screen.getByRole('button', { name: /entry 3/ }));
    expect(screen.getByRole('dialog', { name: 'entry 3' })).toBeInTheDocument();
    seam.namespace = 'shop';
    act(redraw);
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(entries()).toEqual(['payment <*> lost', 'entry 2']);
    expect(within(screen.getByRole('combobox', { name: 'Service' })).getAllByRole('option')).toHaveLength(2);
  });

  it('opens an entry over the table, gives it a rule, and opens its service\u2019s log', async () => {
    const user = userEvent.setup();
    draw();
    await user.click(screen.getByRole('button', { name: /payment/ }));
    const dialog = screen.getByRole('dialog', { name: 'payment <*> lost' });
    await user.selectOptions(within(dialog).getByRole('combobox', { name: 'On its own' }), 'Not important');
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(setRule).toHaveBeenLastCalledWith(expect.objectContaining({ key: 'api/1' }), rule({ mark: 'Unimportant' }));
    await user.click(within(dialog).getByRole('button', { name: 'View logs' }));
    expect(openObject).toHaveBeenCalledWith({
      apiVersion: 'apps/v1',
      resource: 'deployments',
      kind: 'Deployment',
      uid: 'uid-api',
      namespace: 'shop',
      name: 'api',
    });

    // The table, its filters and its rows stay where they are beneath it.
    expect(screen.getByRole('searchbox', { hidden: true })).toBeInTheDocument();
    expect(screen.getByRole('cell', { name: 'entry 3', hidden: true })).toBeInTheDocument();

    await user.click(within(dialog).getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    await user.click(screen.getByRole('button', { name: /entry 2/ }));
    expect(screen.getByText(/The model suggests/)).toHaveTextContent('The model suggests not important: It retried.');

    // One that is no longer listed says so, even as the last.
    seam.state = logs({ patterns: [], patternCount: 0 });
    act(redraw);
    expect(screen.getByText('This entry is no longer listed.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'View logs' })).toBeDisabled();
    await user.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(screen.getByText('No entries so far.')).toBeInTheDocument();
  });

  it('opens no log until the log windows can open, and gives the row its focus back as the entry closes', async () => {
    const user = userEvent.setup();
    seam.ready = false;
    draw();
    await user.click(screen.getByRole('button', { name: /payment/ }));
    expect(screen.getByRole('button', { name: 'View logs' })).toBeDisabled();
    await user.keyboard('{Escape}');
    await waitFor(() => expect(screen.getByRole('button', { name: /payment/ })).toHaveFocus());
  });

  it('shows what rose, and keeps an entry below a warning to its own tab until someone speaks of it', async () => {
    const user = userEvent.setup();
    const steps = [{ importance: 'Warning' as const, count: 20, seconds: 300 }];
    const reach = { importance: 'Warning' as const, at: '2030-01-01T11:59:00Z', count: 23, value: '' };
    seam.state = logs({
      patterns: [
        pattern('api', 1, { level: 'Other' }),
        pattern('api', 2, { level: 'Other', rule: rule({ steps }) }),
        pattern('api', 3, { level: 'Other', rule: rule({ steps, mark: 'Unimportant' }), now: reach, reached: reach }),
        pattern('api', 4, {
          level: 'Other',
          suggestion: { mark: 'Unimportant', repeats: true, countBy: 'user', reason: '' },
        }),
        pattern('api', 5, {
          level: 'Other',
          rule: rule({ steps: [...steps, { importance: 'Important', count: 50, seconds: 900 }] }),
        }),
      ],
      patternCount: 5,
      otherCount: 5,
    });
    draw();
    expect(entries()).toEqual(['entry 2', 'entry 3', 'entry 4', 'entry 5']);
    expect(bodyRows().map((r) => within(r).getAllByRole('cell')[4].textContent)).toEqual([
      '1 step',
      'Warning',
      'Suggested: steps',
      '2 steps',
    ]);
    fireEvent.click(screen.getByRole('button', { name: /Importance/ }));
    expect(entries()).toEqual(['entry 3', 'entry 2', 'entry 5', 'entry 4']);

    await user.click(screen.getByRole('tab', { name: /Other/ }));
    expect(entries()).toHaveLength(5);
    await user.selectOptions(screen.getByRole('combobox', { name: 'Importance' }), 'Risen now');
    expect(entries()).toEqual(['entry 3']);
    await user.selectOptions(screen.getByRole('combobox', { name: 'Importance' }), 'With steps');
    expect(entries()).toHaveLength(3);
    await user.selectOptions(screen.getByRole('combobox', { name: 'Importance' }), 'Not important');
    expect(entries()).toEqual(['entry 3']);
    await user.selectOptions(screen.getByRole('combobox', { name: 'Importance' }), 'Important');
    expect(screen.queryByText('entry 3')).not.toBeInTheDocument();

    // The model's steps are one press away from wherever the filters stand.
    expect(screen.getByText(/The model suggests steps for 1 entry/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Show' }));
    expect(entries()).toEqual(['entry 4']);
    expect(screen.queryByText(/The model suggests steps/)).not.toBeInTheDocument();
  });

  it('says how many entries are left out', () => {
    seam.state = logs({ patternCount: 1203 });
    draw();
    expect(screen.getByText(/without the 1,200 written longest ago/)).toBeInTheDocument();
  });
});
