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

import { act, renderHook } from '@testing-library/react';
import { beforeEach, describe, expect, it, type Mock, vi } from 'vitest';

import type { LogWatchPattern, LogWatchService, LogWatchState } from './log-watch';

// The seams: each watch's frames, folded by the hook's own reducer, the query's answer and each
// mutation.
const { frames, subscribed, queried, answer, mutations } = vi.hoisted(() => ({
  frames: {} as Record<string, unknown[] | undefined>,
  subscribed: vi.fn(),
  queried: vi.fn(),
  answer: { data: undefined, error: undefined, fetching: false } as Record<string, unknown>,
  mutations: {} as Record<string, Mock<(variables: unknown, context: unknown) => Promise<unknown>>>,
}));
vi.mock('@/gql', () => ({
  graphql: (source: string) => /(?:subscription|mutation|query) (\w+)/.exec(source)![1],
}));
vi.mock('urql', () => ({
  useMutation: (name: string) => [{}, mutations[name]],
  useQuery: (args: unknown) => {
    queried(args);
    return [answer];
  },
}));
vi.mock('@/lib/graphql/use-folded-subscription', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/graphql/use-folded-subscription')>()),
  useFoldedSubscription: (
    args: { query: string; variables?: unknown },
    reduce: (prev: unknown, batch: unknown[]) => unknown,
    options: unknown,
  ) => {
    subscribed(args.query, args.variables, options);
    const batch = frames[args.query];
    return {
      data: batch && reduce(undefined, batch),
      phase: batch ? 'live' : 'connecting',
    };
  },
}));

const {
  logEntriesOf,
  useLogEntryRuleSet,
  useLogRulePreview,
  useLogSuggestionModelSet,
  useLogSuggestions,
  useLogWatchReadingSet,
  useLogWatchState,
} = await import('./log-watch');

const refused = (message: string) => ({
  error: { message, graphQLErrors: [{ message, extensions: {} }] },
});

beforeEach(() => {
  vi.clearAllMocks();
  for (const name of Object.keys(frames)) delete frames[name];
  for (const name of ['LogWatchReadingSet', 'LogWatchRuleSet', 'LogSuggestionModelSet']) {
    mutations[name] = vi.fn(async () => ({}));
  }
});

const service: LogWatchService = {
  id: 'w1',
  kind: 'Deployment',
  namespace: 'shop',
  name: 'web',
  uid: 'uid-1',
  gone: false,
  learnUntil: '2030-01-02T00:00:00Z',
  learning: false,
  trouble: null,
};
const pattern = (id: number, serviceID = 'w1'): LogWatchPattern => ({
  serviceID,
  id,
  text: 'disk full',
  sample: 'disk full',
  level: 'Error',
  count: 1,
  firstSeenAt: '2030-01-01T00:00:00Z',
  lastSeenAt: '2030-01-01T00:00:00Z',
  fields: [],
  rule: null,
  now: null,
  reached: null,
  suggestion: null,
});
const stateOf = (over: Partial<LogWatchState> = {}): LogWatchState => ({
  reading: true,
  trouble: null,
  services: [service],
  skippedCount: 0,
  patterns: [pattern(7), pattern(8)],
  patternCount: 2,
  otherCount: 0,
  ...over,
});

describe('the log watching reads', () => {
  it('hold the latest frame, each on a stream of its own', () => {
    const logs = renderHook(() => useLogWatchState('c1'));
    expect(logs.result.current).toEqual({
      state: undefined,
      phase: 'connecting',
    });
    frames.LogWatchStateWatch = [{ logWatchStateWatch: stateOf({ reading: null }) }, { logWatchStateWatch: stateOf() }];
    logs.rerender();
    expect(logs.result.current).toEqual({ state: stateOf(), phase: 'live' });
    expect(subscribed).toHaveBeenLastCalledWith('LogWatchStateWatch', { clusterID: 'c1' }, { unshared: true });

    const suggestions = renderHook(() => useLogSuggestions());
    expect(suggestions.result.current).toEqual({
      suggestions: undefined,
      live: false,
    });
    frames.LogSuggestionsStateWatch = [{ logSuggestionsStateWatch: { model: null, trouble: null } }];
    suggestions.rerender();
    expect(suggestions.result.current).toEqual({
      suggestions: { model: null, trouble: null },
      live: true,
    });
  });
});

describe('logEntriesOf', () => {
  it('joins each pattern to its service, and keys it by both', () => {
    const entries = logEntriesOf(stateOf({ patterns: [pattern(7), pattern(7, 'forgotten')] }));
    expect(entries).toEqual([{ ...pattern(7), key: 'w1/7', service }]);
  });
});

const rule = {
  mark: 'Unimportant' as const,
  steps: [{ importance: 'Warning' as const, count: 20, seconds: 300 }],
  countBy: 'user',
  shared: false,
};

describe('useLogRulePreview', () => {
  it('asks about a rule once there is one, and keeps the last answer until the next', () => {
    const [seven] = logEntriesOf(stateOf());
    const { result, rerender } = renderHook(
      ({ tried }: { tried: typeof rule | undefined }) => useLogRulePreview(seven, tried),
      { initialProps: { tried: undefined as typeof rule | undefined } },
    );
    expect(queried).toHaveBeenLastCalledWith(expect.objectContaining({ pause: true }));
    expect(result.current).toEqual({ preview: undefined, settled: true, error: null });

    Object.assign(answer, { data: { logWatchRulePreviewGet: 'found' }, fetching: true });
    rerender({ tried: rule });
    expect(queried).toHaveBeenLastCalledWith(
      expect.objectContaining({
        query: 'LogWatchRulePreviewGet',
        variables: { serviceID: 'w1', patternID: 7, rule },
        pause: false,
      }),
    );
    expect(result.current).toEqual({ preview: 'found', settled: false, error: null });

    Object.assign(answer, { data: undefined, fetching: false }, refused('access denied'));
    rerender({ tried: rule });
    expect(result.current).toEqual({ preview: undefined, settled: true, error: 'access denied' });
  });
});

describe('the log watching writes', () => {
  it('have a cluster read, and say why not', async () => {
    const { result } = renderHook(() => useLogWatchReadingSet('c1'));
    await act(() => result.current.setReading(true));
    expect(mutations.LogWatchReadingSet).toHaveBeenCalledWith({ clusterID: 'c1', reading: true }, expect.anything());
    expect(result.current.error).toBeNull();

    mutations.LogWatchReadingSet.mockResolvedValueOnce(refused('Validation error'));
    await act(() => result.current.setReading(false));
    expect(result.current.error).toBe('Validation error');
  });

  it('give an entry a rule, and hold it while the write is in flight', async () => {
    const [seven, eight] = logEntriesOf(stateOf());
    const { result } = renderHook(() => useLogEntryRuleSet());
    let settle!: (result: unknown) => void;
    mutations.LogWatchRuleSet.mockReturnValueOnce(
      new Promise((resolve) => {
        settle = resolve;
      }),
    );
    let sent: Promise<void>;
    act(() => {
      sent = result.current.setRule(seven, rule);
    });
    expect(mutations.LogWatchRuleSet).toHaveBeenCalledWith({ serviceID: 'w1', patternID: 7, rule }, expect.anything());
    expect(result.current.saving(seven)).toBe(true);
    expect(result.current.saving(eight)).toBe(false);
    await act(async () => {
      settle(refused('Not found'));
      await sent;
    });
    expect(result.current.saving(seven)).toBe(false);
    expect(result.current.error(seven)).toBe('Not found');
  });

  it('pick the model that suggests, its empty effort as null, or none', async () => {
    const { result } = renderHook(() => useLogSuggestionModelSet());
    await act(() => result.current.pick({ model: { providerID: 'p', id: 'm' }, effort: '' }));
    expect(mutations.LogSuggestionModelSet).toHaveBeenLastCalledWith(
      { model: { providerID: 'p', modelID: 'm', effort: null } },
      expect.anything(),
    );
    await act(() => result.current.pick(null));
    expect(mutations.LogSuggestionModelSet).toHaveBeenLastCalledWith({ model: null }, expect.anything());
  });
});
