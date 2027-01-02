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
import { describe, expect, it } from 'vitest';

import type { LogWatchRule } from '@/lib/log-watch';

import { EMPTY_DRAFT, STARTING_STEPS, draftOf, inputOf, says, withStep } from './rule-draft';
import type { DraftStep } from './rule-draft';

const rule: LogWatchRule = {
  mark: 'Unimportant',
  steps: [
    { importance: 'Suspicious', count: 5, seconds: 45 },
    { importance: 'Warning', count: 20, seconds: 300 },
    { importance: 'Important', count: 50, seconds: 7200 },
  ],
  countBy: 'user',
  shared: true,
};

const step = (over: Partial<DraftStep> = {}): DraftStep => ({
  importance: 'Warning',
  count: '20',
  time: '5',
  unit: 'minutes',
  ...over,
});

describe('a rule as the user writes it', () => {
  it('reads each time in the longest unit it is whole in, and says the same rule', () => {
    expect(draftOf(rule).steps.map(({ time, unit }) => `${time} ${unit}`)).toEqual([
      '45 seconds',
      '5 minutes',
      '2 hours',
    ]);
    expect(inputOf(draftOf(rule))).toEqual(rule);
    const marked: LogWatchRule = { mark: 'Important', steps: [], countBy: null, shared: false };
    expect(inputOf(draftOf(marked))).toEqual(marked);
  });

  it('is none while it says nothing, and counts by no field without a step', () => {
    expect(draftOf(null)).toBe(EMPTY_DRAFT);
    expect(inputOf(EMPTY_DRAFT)).toBeNull();
    expect(inputOf({ ...EMPTY_DRAFT, mark: 'Unimportant', countBy: 'user' })).toMatchObject({ countBy: null });
    expect(inputOf({ ...EMPTY_DRAFT, steps: [step()] })).toMatchObject({ mark: null });
  });

  it.each([
    { count: '' },
    { count: '0' },
    { count: '10001' },
    { count: '1.5' },
    { count: '-3' },
    { count: 'many' },
    { time: '25', unit: 'hours' as const },
    { time: '1441' },
  ])('cannot be used with $count entries in $time $unit', (over) => {
    expect(inputOf({ ...EMPTY_DRAFT, steps: [step(over)] })).toBeUndefined();
  });

  it('takes a day at most, and spaces around a number', () => {
    expect(inputOf({ ...EMPTY_DRAFT, steps: [step({ count: ' 7 ', time: '24', unit: 'hours' })] })).toMatchObject({
      steps: [{ count: 7, seconds: 86_400 }],
    });
  });

  it('says what a rule says however the time is written', () => {
    expect(says(draftOf(rule), rule)).toBe(true);
    expect(says({ ...draftOf(rule), shared: false }, rule)).toBe(false);
    const [warning] = [step({ time: '300', unit: 'seconds' })];
    expect(
      says(
        { ...EMPTY_DRAFT, steps: [warning] },
        { ...rule, mark: null, countBy: null, shared: false, steps: [rule.steps[1]] },
      ),
    ).toBe(true);
    expect(says(EMPTY_DRAFT, null)).toBe(true);
  });
});

describe('withStep', () => {
  it('adds the lowest step that is missing, above the one before it', () => {
    expect(withStep([])).toEqual([STARTING_STEPS[0]]);
    expect(withStep([step()])).toEqual([STARTING_STEPS[0], step()]);
    const suspicious = step({ importance: 'Suspicious', count: '6000' });
    expect(withStep([suspicious])).toEqual([suspicious, { ...suspicious, importance: 'Warning', count: '10000' }]);
    const unread = step({ importance: 'Suspicious', count: 'x' });
    expect(withStep([unread])).toEqual([unread, STARTING_STEPS[1]]);
    expect(withStep(STARTING_STEPS)).toBe(STARTING_STEPS);
  });
});
