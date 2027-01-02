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
import { act, cleanup, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import type { LogWatchRuleInput } from '@/gql/graphql';
import type { LogEntry, LogRulePreview, LogWatchRule } from '@/lib/log-watch';

import { RuleCard } from './rule-card';

const { seam, tried } = vi.hoisted(() => ({
  seam: {} as { preview: LogRulePreview | undefined; settled: boolean },
  tried: vi.fn(),
}));
vi.mock('@/lib/log-watch', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/log-watch')>()),
  useLogRulePreview: (_entry: LogEntry, rule: LogWatchRuleInput | undefined) => {
    tried(rule);
    return { ...seam, error: null };
  },
}));
vi.mock('./rule-preview', () => ({
  RulePreview: ({ countBy }: { countBy: string }) => <p>{`Preview by ${countBy}`}</p>,
}));
vi.mock('@/components/dashboard/age', () => ({ Age: () => '5m' }));

const entry = (over: Partial<LogEntry> = {}): LogEntry => ({
  key: 'w1/7',
  serviceID: 'w1',
  id: 7,
  text: 'code is invalid',
  sample: 'code is invalid',
  level: 'Warning',
  count: 3,
  firstSeenAt: '2030-01-01T00:00:00Z',
  lastSeenAt: '2030-01-01T01:00:00Z',
  fields: ['user', 'ip'],
  rule: null,
  now: null,
  reached: null,
  suggestion: null,
  service: {
    id: 'w1',
    kind: 'Deployment',
    namespace: 'shop',
    name: 'web',
    uid: 'uid-1',
    gone: false,
    learnUntil: '2030-01-02T00:00:00Z',
    learning: false,
    trouble: null,
  },
  ...over,
});

const steps: LogWatchRule['steps'] = [
  { importance: 'Suspicious', count: 9, seconds: 60 },
  { importance: 'Warning', count: 30, seconds: 300 },
  { importance: 'Important', count: 90, seconds: 900 },
];
const rule = (over: Partial<LogWatchRule> = {}): LogWatchRule => ({
  mark: null,
  steps: [],
  countBy: null,
  shared: false,
  ...over,
});
const usual: LogRulePreview = {
  from: '',
  to: '',
  bars: [],
  suspiciousCount: 0,
  warningCount: 0,
  importantCount: 0,
  last: null,
  usualPerMinute: 3,
  usualSteps: steps,
};

const onSave = vi.fn();

function draw(shown: LogEntry, over: Partial<Parameters<typeof RuleCard>[0]> = {}) {
  cleanup();
  const props = { entries: [shown], saving: false, error: undefined, onSave, ...over };
  return render(<RuleCard entry={shown} {...props} />);
}

const pick = (label: string) => screen.getByRole('combobox', { name: label });
const button = (name: string) => screen.getByRole('button', { name });
const written = () =>
  screen.queryAllByRole('group').map((g) => {
    const box = (name: string) => within(g).getByRole<HTMLInputElement>('textbox', { name }).value;
    return `${box('Entries')} in ${box('Time')} ${within(g).getByRole<HTMLSelectElement>('combobox').value}: ${g.ariaLabel}`;
  });

beforeEach(() => {
  vi.clearAllMocks();
  Object.assign(seam, { preview: undefined, settled: false });
});

describe('RuleCard', () => {
  it('says what one entry does on its own, and saves what the user picks', async () => {
    const user = userEvent.setup();
    draw(entry());
    expect(screen.getByText(/It opens an incident when it is new/)).toBeInTheDocument();
    expect(button('Save')).toBeDisabled();
    expect(screen.queryByRole('combobox', { name: 'Applies to' })).not.toBeInTheDocument();
    await user.selectOptions(pick('On its own'), 'Important');
    expect(screen.getByText('Each one opens a critical incident.')).toBeInTheDocument();
    expect(screen.queryByText('When it repeats')).not.toBeInTheDocument();
    await user.click(button('Save'));
    expect(onSave).toHaveBeenLastCalledWith(rule({ mark: 'Important' }));
    await user.selectOptions(pick('On its own'), 'Not important');
    expect(screen.getByText('One alone opens no incident.')).toBeInTheDocument();
    await user.selectOptions(pick('Applies to'), 'Every service that writes it');
    await user.click(button('Save'));
    expect(onSave).toHaveBeenLastCalledWith(rule({ mark: 'Unimportant', shared: true }));

    draw(entry({ level: 'Other' }));
    expect(screen.getByText(/It is below a warning/)).toBeInTheDocument();
  });

  it('starts the steps from what the log usually writes, and keeps what the user writes', async () => {
    const user = userEvent.setup();
    const { rerender } = draw(entry());
    await user.click(button('Add steps'));
    expect(written()).toEqual([
      '5 in 1 minutes: Suspicious',
      '20 in 5 minutes: Warning',
      '50 in 15 minutes: Important',
    ]);
    expect(button('Numbers from the usual')).toBeDisabled();
    expect(screen.getByText('Preview by')).toBeInTheDocument();

    Object.assign(seam, { preview: usual, settled: true });
    rerender(<RuleCard entry={entry()} entries={[]} saving={false} error={undefined} onSave={onSave} />);
    const fromLog = ['9 in 1 minutes: Suspicious', '30 in 5 minutes: Warning', '90 in 15 minutes: Important'];
    expect(written()).toEqual(fromLog);

    const warning = screen.getByRole('group', { name: 'Warning' });
    await user.clear(within(warning).getByRole('textbox', { name: 'Entries' }));
    expect(screen.getByRole('alert')).toHaveTextContent('A step takes 1 to 10,000 entries');
    expect(button('Save')).toBeDisabled();
    expect(tried).toHaveBeenLastCalledWith(undefined);
    await user.type(within(warning).getByRole('textbox', { name: 'Entries' }), '12');
    await user.clear(within(warning).getByRole('textbox', { name: 'Time' }));
    await user.type(within(warning).getByRole('textbox', { name: 'Time' }), '2');
    await user.selectOptions(within(warning).getByRole('combobox', { name: 'Unit' }), 'hours');
    await user.click(button('Remove the Important step'));
    await user.selectOptions(pick('Count'), 'Separately for each user');
    expect(screen.getByText('Preview by user')).toBeInTheDocument();
    await user.click(button('Save'));
    const saved = rule({
      mark: 'Unimportant',
      steps: [steps[0], { importance: 'Warning', count: 12, seconds: 7200 }],
      countBy: 'user',
    });
    expect(onSave).toHaveBeenLastCalledWith(saved);
    expect(tried).toHaveBeenLastCalledWith(saved);

    await user.click(button('Add a step'));
    expect(written()[2]).toBe('24 in 2 hours: Important');
    await user.click(button('Numbers from the usual'));
    expect(written()).toEqual(fromLog);
  });

  it('shows a saved rule, and takes it away', async () => {
    const user = userEvent.setup();
    const ruled = entry({ rule: rule({ steps, countBy: 'request', shared: true }) });
    draw(ruled, { error: 'Not found' });
    expect(written()).toHaveLength(3);
    // A field that the last entries lack is still the one the rule counts by.
    expect(pick('Count')).toHaveValue('request');
    expect(pick('Applies to')).toHaveValue('every');
    expect(button('Save')).toBeDisabled();
    expect(screen.getByRole('alert')).toHaveTextContent('Not found');
    await user.click(button('Remove rule'));
    expect(onSave).toHaveBeenLastCalledWith(null);
    expect(written()).toEqual([]);

    draw(ruled, { saving: true });
    expect(button('Remove rule')).toBeDisabled();
  });

  it('fills in what a model suggests, and saves nothing by itself', async () => {
    const user = userEvent.setup();
    const suggestion = { mark: 'Unimportant' as const, repeats: true, countBy: 'user', reason: 'gu\u200bessing' };
    draw(entry({ suggestion }));
    const said = () => screen.getByText(/The model suggests/);
    expect(said()).toHaveTextContent('The model suggests steps for each user: gu\\u{200B}essing');
    await user.click(button('Fill in'));
    expect(written()).toHaveLength(3);
    expect(pick('On its own')).toHaveValue('Unimportant');
    expect(pick('Count')).toHaveValue('user');
    expect(onSave).not.toHaveBeenCalled();

    draw(entry({ suggestion: { ...suggestion, countBy: null, reason: '' } }));
    expect(said()).toHaveTextContent(/^The model suggests steps$/);
    draw(entry({ suggestion: { mark: 'Important', repeats: false, countBy: null, reason: '' } }));
    expect(said()).toHaveTextContent(/^The model suggests important$/);
    await user.click(button('Fill in'));
    expect(pick('On its own')).toHaveValue('Important');
    // Its say is over once the user has theirs.
    draw(entry({ suggestion, rule: rule({ mark: 'Important' }) }));
    expect(screen.queryByText(/The model suggests/)).not.toBeInTheDocument();
  });

  it('copies another entry’s steps, and its field where this entry has it', async () => {
    const user = userEvent.setup();
    const from = (key: string, countBy: string) =>
      entry({ key, text: key, rule: rule({ mark: 'Unimportant', steps, countBy, shared: true }) });
    const marked = entry({ key: 'marked', rule: rule({ mark: 'Important' }) });
    draw(entry(), { entries: [entry(), from('login', 'ip'), from('order', 'cart'), marked] });
    const copy = () => screen.getByRole('combobox', { name: 'Copy from another rule' });
    expect(
      within(copy())
        .getAllByRole('option')
        .map((o) => o.textContent),
    ).toEqual(['Copy from another rule', 'login · shop/web', 'order · shop/web']);
    await user.selectOptions(copy(), 'login · shop/web');
    expect(written()).toHaveLength(3);
    expect(pick('Count')).toHaveValue('ip');
    expect(pick('Applies to')).toHaveValue('one');
    await user.selectOptions(copy(), 'order · shop/web');
    expect(pick('Count')).toHaveValue('');
  });

  it('says the step it is at, or the last it came to', () => {
    const reach = { importance: 'Warning' as const, at: '2030-01-01T00:00:00Z', count: 1203, value: 'u-1' };
    const { container } = draw(entry({ rule: rule({ steps, countBy: 'user' }), now: reach, reached: reach }));
    act(() => {});
    expect(container.querySelector('p')).toHaveTextContent('NowWarning1,203 entries for user u-1, 5m ago');
    const past = draw(entry({ rule: rule({ steps, countBy: 'user' }), reached: { ...reach, count: 1, value: '' } }));
    expect(past.container.querySelector('p')).toHaveTextContent('It came toWarning1 entry for user (none), 5m ago');
  });
});
