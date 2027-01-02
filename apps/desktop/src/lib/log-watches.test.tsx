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

// The seams: each watch's frames, folded by the hook's own reducer, and each mutation.
const { frames, subscribed, mutations } = vi.hoisted(() => ({
  frames: {} as Record<string, unknown[] | undefined>,
  subscribed: vi.fn(),
  mutations: {} as Record<string, Mock<(variables: unknown, context: unknown) => Promise<unknown>>>,
}));
vi.mock('@/gql', () => ({ graphql: (source: string) => /(?:subscription|mutation) (\w+)/.exec(source)![1] }));
vi.mock('urql', () => ({ useMutation: (name: string) => [{}, mutations[name]] }));
vi.mock('@/lib/graphql/use-folded-subscription', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/graphql/use-folded-subscription')>()),
  useFoldedSubscription: (
    args: { query: string; variables?: unknown },
    reduce: (prev: unknown, batch: unknown[]) => unknown,
    options: unknown,
  ) => {
    subscribed(args.query, args.variables, options);
    const batch = frames[args.query];
    return { data: batch && reduce(undefined, batch), phase: batch ? 'live' : 'connecting' };
  },
}));

const {
  useLogSuggestionModelSet,
  useLogSuggestions,
  useLogWatchAdd,
  useLogWatches,
  useLogWatchPatternMarkSet,
  useLogWatchPatterns,
  useLogWatchRemove,
} = await import('./log-watches');

const refused = (message: string) => ({ error: { message, graphQLErrors: [{ message, extensions: {} }] } });

beforeEach(() => {
  vi.clearAllMocks();
  for (const name of Object.keys(frames)) delete frames[name];
  for (const name of ['LogWatchAdd', 'LogWatchRemove', 'LogWatchPatternMarkSet', 'LogSuggestionModelSet']) {
    mutations[name] = vi.fn(async () => ({}));
  }
});

describe('the log watching reads', () => {
  it('hold the latest frame, each on a stream of its own', () => {
    const watches = renderHook(() => useLogWatches());
    expect(watches.result.current).toEqual({ watches: undefined, phase: 'connecting' });
    frames.LogWatchesStateWatch = [{ logWatchesStateWatch: [] }, { logWatchesStateWatch: [{ id: 'w1' }] }];
    watches.rerender();
    expect(watches.result.current).toEqual({ watches: [{ id: 'w1' }], phase: 'live' });

    frames.LogWatchPatternsStateWatch = [{ logWatchPatternsStateWatch: [{ id: 1 }] }];
    expect(renderHook(() => useLogWatchPatterns('w1')).result.current.patterns).toEqual([{ id: 1 }]);
    expect(subscribed).toHaveBeenLastCalledWith('LogWatchPatternsStateWatch', { watchID: 'w1' }, { unshared: true });

    const suggestions = renderHook(() => useLogSuggestions());
    expect(suggestions.result.current).toEqual({ suggestions: undefined, live: false });
    frames.LogSuggestionsStateWatch = [{ logSuggestionsStateWatch: { model: null, trouble: null } }];
    suggestions.rerender();
    expect(suggestions.result.current).toEqual({ suggestions: { model: null, trouble: null }, live: true });
  });
});

describe('the log watching writes', () => {
  it('add a service and say why one was refused', async () => {
    const { result } = renderHook(() => useLogWatchAdd());
    const source = { clusterID: 'c1', kind: 'Deployment', namespace: 'shop', name: 'web' } as const;
    await act(() => result.current.add(source));
    expect(mutations.LogWatchAdd).toHaveBeenCalledWith(source, expect.anything());
    expect(result.current.error).toBeNull();

    mutations.LogWatchAdd.mockResolvedValueOnce(refused('Conflict'));
    await act(() => result.current.add(source));
    expect(result.current.error).toBe('Conflict');
  });

  it('stop watching a service by its id', async () => {
    const { result } = renderHook(() => useLogWatchRemove());
    mutations.LogWatchRemove.mockResolvedValueOnce(refused('Not found'));
    await act(() => result.current.remove('w1'));
    expect(mutations.LogWatchRemove).toHaveBeenCalledWith({ id: 'w1' }, expect.anything());
    expect(result.current.errors.get('w1')).toBe('Not found');
  });

  it('mark a pattern, and hold it while the write is in flight', async () => {
    const { result } = renderHook(() => useLogWatchPatternMarkSet('w1'));
    let answer!: (result: unknown) => void;
    mutations.LogWatchPatternMarkSet.mockReturnValueOnce(
      new Promise((resolve) => {
        answer = resolve;
      }),
    );
    let sent: Promise<void>;
    act(() => {
      sent = result.current.mark(7, 'Important');
    });
    expect(mutations.LogWatchPatternMarkSet).toHaveBeenCalledWith(
      { watchID: 'w1', patternID: 7, mark: 'Important' },
      expect.anything(),
    );
    expect(result.current.marking(7)).toBe(true);
    expect(result.current.marking(8)).toBe(false);
    await act(async () => {
      answer(refused('Not found'));
      await sent;
    });
    expect(result.current.marking(7)).toBe(false);
    expect(result.current.error(7)).toBe('Not found');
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
