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

import type { LogRulePreview } from '@/lib/log-watch';

import { RulePreview } from './rule-preview';

vi.mock('@/lib/timestamp-settings', () => ({ useTimestampStyle: () => ({}) }));
vi.mock('@/components/primitives/absolute-time', () => ({
  AbsoluteTime: ({ timestamp }: { timestamp: string }) => timestamp,
}));

const preview: LogRulePreview = {
  from: '2030-01-01T00:00:00Z',
  to: '2030-01-02T00:00:00Z',
  bars: [
    { count: 0, importance: null },
    { count: 40, importance: 'Warning' },
    { count: 1, importance: null },
  ],
  suspiciousCount: 0,
  warningCount: 2,
  importantCount: 0,
  last: { importance: 'Warning', at: '2030-01-01T10:00:00Z', count: 40, value: '' },
  usualPerMinute: 1203,
  usualSteps: [],
};

function draw(over: Partial<Parameters<typeof RulePreview>[0]> = {}) {
  cleanup();
  return render(<RulePreview preview={preview} error={null} countBy="" {...over} />).container;
}

describe('RulePreview', () => {
  it('draws the day in bars, and counts how often the entry would have risen', () => {
    const drawn = draw();
    expect(drawn).toHaveTextContent('This rule over the last 24 hours');
    expect(drawn).toHaveTextContent(/usually at most 1,203 in a minute$|usually at most 1,203 in a minute(?! for)/);
    const bars = [...screen.getByRole('img', { name: /at most 40 in/ }).children] as HTMLElement[];
    expect(bars.map((b) => b.style.height)).toEqual(['0px', '100%', '8%']);
    expect(bars.map((b) => b.title)).toEqual(['', '40 entries', '1 entry']);
    expect(drawn).toHaveTextContent('Suspicious0Warning2Important0');
    expect(drawn).toHaveTextContent('last 2030-01-01T10:00:00Z');
  });

  it('says how far back it could read, which value is usual, and that nothing rose', () => {
    const drawn = draw({
      preview: { ...preview, from: '2030-01-01T20:00:00Z', last: null },
      countBy: 'us\u200ber',
    });
    expect(drawn).toHaveTextContent('This rule since 2030-01-01T20:00:00Z');
    expect(drawn).toHaveTextContent('in a minute for one us\\u{200B}er');
    expect(drawn).toHaveTextContent('it would not have risen');
  });

  it('says that it is reading, or why it could not', () => {
    expect(draw({ preview: undefined })).toHaveTextContent('Reading the last day of the log…');
    draw({ error: 'access denied' });
    expect(screen.getByRole('alert')).toHaveTextContent('The log could not be read: access denied');
  });
});
