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

import type { LogEntry } from '@/lib/log-watch';

import { LogEntryDialog } from './entry-dialog';

const entry = (over: Partial<LogEntry> = {}): LogEntry => ({
  key: 'w1/7',
  serviceID: 'w1',
  id: 7,
  text: 'disk <*> full',
  sample: 'disk a full',
  warning: false,
  count: 1203,
  firstSeenAt: '2030-01-01T00:00:00Z',
  lastSeenAt: '2030-01-01T01:00:00Z',
  mark: null,
  suggestion: null,
  service: {
    id: 'w1',
    kind: 'StatefulSet',
    namespace: 'shop',
    name: 'db',
    uid: 'uid-1',
    gone: false,
    learnUntil: '2030-01-02T00:00:00Z',
    learning: false,
    trouble: null,
  },
  ...over,
});

const onMark = vi.fn();
const onViewLogs = vi.fn();

function draw(opened: LogEntry, over: Partial<Parameters<typeof LogEntryDialog>[0]> = {}) {
  cleanup();
  const props = {
    entries: [opened],
    settled: true,
    marking: () => false,
    error: () => undefined,
    onMark,
    onViewLogs,
    onClose: () => {},
    ...over,
  };
  render(<LogEntryDialog opened={opened} {...props} />);
}

beforeEach(() => vi.clearAllMocks());

describe('LogEntryDialog', () => {
  it('shows an example, what its entries share where they differ, and where it comes from', () => {
    draw(entry());
    expect(screen.getByRole('heading', { name: 'disk <*> full' })).toBeInTheDocument();
    expect(screen.getByText('disk a full')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'What its entries share' })).toBeInTheDocument();
    expect(screen.getByText('1,203')).toBeInTheDocument();
    expect(screen.getByText('db')).toBeInTheDocument();
    draw(entry({ sample: 'disk <*> full' }));
    expect(screen.queryByRole('heading', { name: 'What its entries share' })).not.toBeInTheDocument();
  });

  it('marks by a press, and takes the mark back by another', async () => {
    const user = userEvent.setup();
    draw(entry());
    await user.click(screen.getByRole('button', { name: 'Important' }));
    expect(onMark).toHaveBeenLastCalledWith(expect.objectContaining({ key: 'w1/7' }), 'Important');
    const marked = entry({
      mark: 'Important',
      suggestion: { mark: 'Unimportant', reason: 'It retried.' },
    });
    draw(marked, { error: () => 'Not found' });
    expect(screen.getByRole('button', { name: 'Important' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.queryByText(/The model suggests/)).not.toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('Not found');
    await user.click(screen.getByRole('button', { name: 'Important' }));
    expect(onMark).toHaveBeenLastCalledWith(marked, null);
  });

  it('spells out a hidden character of the entry and of the reason', () => {
    draw(
      entry({
        sample: 'a\u200bb',
        suggestion: { mark: 'Important', reason: 'c\u200bd' },
      }),
    );
    expect(screen.getByText('a', { exact: false, selector: 'p.font-mono' })).toHaveTextContent('a\\u{200B}b');
    expect(screen.getByText(/The model suggests/)).toHaveTextContent('c\\u{200B}d');
    draw(entry({ suggestion: { mark: 'Important', reason: '' } }));
    expect(screen.getByText(/The model suggests/)).toHaveTextContent(/Important$/);
  });

  it('opens no log of a service that is gone, or while none can open', () => {
    draw(entry({ service: { ...entry().service, uid: null } }));
    expect(screen.getByRole('button', { name: 'View logs' })).toBeDisabled();
    draw(entry(), { onViewLogs: undefined });
    expect(screen.getByRole('button', { name: 'View logs' })).toBeDisabled();
  });
});
