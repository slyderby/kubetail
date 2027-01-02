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
// A rule as the card edits it: numbers as they are typed, a step's time as a number and a unit.
import type { LogWatchImportance, LogWatchPatternMark, LogWatchRuleInput } from '@/gql/graphql';
import { IMPORTANCES } from '@/lib/log-watch';
import type { LogWatchRule, LogWatchStep } from '@/lib/log-watch';

export type Unit = 'seconds' | 'minutes' | 'hours';
export type DraftStep = { importance: LogWatchImportance; count: string; time: string; unit: Unit };
export type Draft = {
  // '' leaves one entry to what Kubetail learnt.
  mark: LogWatchPatternMark | '';
  // In rising order.
  steps: readonly DraftStep[];
  // '' counts all entries together.
  countBy: string;
  shared: boolean;
};

// The bounds Local-Server holds a step to (`MaxStepCount` and `MaxStepSpan` in `logdetect`).
const MAX_COUNT = 10_000;
const MAX_SECONDS = 86_400;

// The longest first, so a time reads in the longest unit it is a whole number of.
const UNITS: readonly [Unit, number][] = [
  ['hours', 3600],
  ['minutes', 60],
  ['seconds', 1],
];
const SECONDS = Object.fromEntries(UNITS) as Record<Unit, number>;

export function draftStep({ importance, count, seconds }: LogWatchStep): DraftStep {
  const [unit, size] = UNITS.find(([, s]) => seconds % s === 0)!;
  return { importance, count: String(count), time: String(seconds / size), unit };
}

// The steps a rule has until the log says what is usual.
export const STARTING_STEPS: readonly DraftStep[] = [
  { importance: 'Suspicious', count: '5', time: '1', unit: 'minutes' },
  { importance: 'Warning', count: '20', time: '5', unit: 'minutes' },
  { importance: 'Important', count: '50', time: '15', unit: 'minutes' },
];

export const EMPTY_DRAFT: Draft = { mark: '', steps: [], countBy: '', shared: false };

export function draftOf(rule: LogWatchRule | null | undefined): Draft {
  if (!rule) return EMPTY_DRAFT;
  return {
    mark: rule.mark ?? '',
    steps: rule.steps.map(draftStep),
    countBy: rule.countBy ?? '',
    shared: rule.shared,
  };
}

// A whole number from 1 to max, undefined for anything else.
function whole(text: string, max: number): number | undefined {
  const n = Number(text);
  return /^\d+$/.test(text.trim()) && n >= 1 && n <= max ? n : undefined;
}

/** The rule a draft says: null for none, undefined while a number of it cannot be used. */
export function inputOf({ mark, steps, countBy, shared }: Draft): LogWatchRuleInput | null | undefined {
  if (!mark && steps.length === 0) return null;
  const read = steps.map(({ importance, count, time, unit }) => ({
    importance,
    count: whole(count, MAX_COUNT),
    seconds: whole(time, MAX_SECONDS / SECONDS[unit]),
  }));
  if (read.some((s) => s.count === undefined || s.seconds === undefined)) return undefined;
  return {
    mark: mark || null,
    steps: read.map(({ importance, count, seconds }, i) => ({
      importance,
      count: count!,
      seconds: seconds! * SECONDS[steps[i].unit],
    })),
    countBy: (steps.length > 0 && countBy) || null,
    shared,
  };
}

/** Whether a draft says what rule says already. */
export function says(draft: Draft, rule: LogWatchRule | null | undefined): boolean {
  return JSON.stringify(inputOf(draft)) === JSON.stringify(inputOf(draftOf(rule)));
}

/** A draft's steps with the lowest importance they lack, twice as many entries as the step before it, in the same time. */
export function withStep(steps: readonly DraftStep[]): readonly DraftStep[] {
  const missing = IMPORTANCES.find((i) => !steps.some((s) => s.importance === i));
  if (!missing) return steps;
  const at = IMPORTANCES.indexOf(missing);
  const before = steps[at - 1];
  const count = Math.min(2 * (Number(before?.count) || 0), MAX_COUNT);
  const step = before && count ? { ...before, importance: missing, count: String(count) } : STARTING_STEPS[at];
  return [...steps.slice(0, at), step, ...steps.slice(at)];
}
