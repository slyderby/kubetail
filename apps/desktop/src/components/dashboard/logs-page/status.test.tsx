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
import { describe, expect, it, vi } from 'vitest';

import type { LogWatchService, LogWatchState } from '@/lib/log-watch';

import { LogsStatus } from './status';

vi.mock('@/lib/timestamp-settings', () => ({
  useTimestampStyle: () => ({ zone: 'UTC', locale: 'en-US' }),
}));
vi.mock('@/components/primitives/absolute-time', () => ({
  AbsoluteTime: ({ timestamp }: { timestamp: string }) => timestamp,
}));

const services = (n: number, over: Partial<LogWatchService> = {}): LogWatchService[] =>
  Array.from({ length: n }, (_, i) => ({
    id: `${over.trouble ?? 'read'}-${i}`,
    kind: 'Deployment',
    namespace: 'shop',
    name: `web-${i}`,
    uid: 'uid',
    gone: false,
    learnUntil: '2030-01-02T00:00:00Z',
    learning: false,
    trouble: null,
    ...over,
  }));

// The status's lines over services, and nothing else of the state.
function lines(over: Partial<LogWatchState>): string[] {
  cleanup();
  const state = {
    reading: true,
    trouble: null,
    services: [],
    skippedCount: 0,
    patterns: [],
    patternCount: 0,
    otherCount: 0,
    ...over,
  };
  const { container } = render(<LogsStatus state={state} sending={false} error={null} onReading={() => {}} />);
  return [...container.querySelectorAll('p')].map((p) => p.textContent);
}

describe('LogsStatus', () => {
  it('counts the services it reads, without those that are gone', () => {
    expect(
      lines({
        services: [...services(2), ...services(1, { gone: true, trouble: 'gone' })],
      }),
    ).toEqual(['Reading the logs of 2 services, also while this page is closed.']);
    expect(screen.getByRole('button', { name: 'Pause' })).toBeEnabled();
  });

  it('says what is still learnt, until the last of them', () => {
    const all = services(1, { learning: true });
    const later = services(1, {
      id: 'later',
      learning: true,
      learnUntil: '2030-01-03T00:00:00Z',
    });
    const until = 'Until then only an entry with a rule opens an incident.';
    expect(lines({ services: [...all, ...later] })[1]).toBe(
      `Learning what they usually write until 2030-01-03T00:00:00Z. ${until}`,
    );
    expect(lines({ services: [...all, ...later, ...services(3)] })[1]).toMatch(
      /^Learning what 2 services usually write until/,
    );
    expect(lines({ services: [...all, ...services(3)] })[1]).toBe(
      `Learning what 1 service usually writes until 2030-01-02T00:00:00Z. ${until}`,
    );
  });

  it('names the services that are not read, or counts many', () => {
    const list = [...services(1), ...services(2, { trouble: 'access denied' }), ...services(4, { trouble: 'opening' })];
    expect(lines({ services: list, skippedCount: 5 })).toEqual([
      'Reading the logs of 1 of 7 services, also while this page is closed.',
      '5 more services not read: this is the most Kubetail reads in one cluster.',
      'Not read now: shop/web-0, shop/web-1 (access denied)',
      'Not read now: 4 services (opening)',
    ]);
  });

  it('says why the cluster is not read, or that it is paused', () => {
    expect(lines({ trouble: 'the cluster does not answer', services: services(2) })).toEqual([
      'Not read now: the cluster does not answer',
    ]);
    expect(lines({ reading: false })).toEqual([
      "Kubetail is not reading this cluster's logs. What they taught it is kept.",
    ]);
  });
});
