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

// The services whose logs Local-Server reads all the time: the list, what it learnt of
// one service, the marks the user gives, and the model that suggests them. Every name,
// entry and reason is text others wrote, drawn through VisibleText.
import { useCallback, useMemo } from 'react';

import { graphql } from '@/gql';
import type {
  LogsViewSourceKind,
  LogSuggestionsStateWatchSubscription,
  LogWatchesStateWatchSubscription,
  LogWatchPatternMark,
  LogWatchPatternsStateWatchSubscription,
} from '@/gql/graphql';
import { stateWatchReducer } from '@/lib/graphql/state-watch';
import { useFoldedSubscription } from '@/lib/graphql/use-folded-subscription';
import type { SubscriptionPhase } from '@/lib/graphql/use-folded-subscription';
import { useKeyedSend } from '@/lib/graphql/use-keyed-send';
import { useMutationShowingOwnError } from '@/lib/graphql/use-mutation-showing-own-error';
import { useSend } from '@/lib/graphql/use-send';
import type { GVR } from '@/lib/gvr';
import type { ModelPick } from '@/lib/models';

const LogWatchesStateWatchDocument = graphql(`
  subscription LogWatchesStateWatch {
    logWatchesStateWatch {
      id
      clusterID
      kind
      namespace
      name
      learnUntil
      learning
      trouble
      patternCount
      unmarkedCount
    }
  }
`);

const LogWatchPatternsStateWatchDocument = graphql(`
  subscription LogWatchPatternsStateWatch($watchID: LogWatchID!) {
    logWatchPatternsStateWatch(watchID: $watchID) {
      id
      text
      sample
      warning
      count
      lastSeenAt
      mark
      suggestion {
        mark
        reason
      }
    }
  }
`);

const LogSuggestionsStateWatchDocument = graphql(`
  subscription LogSuggestionsStateWatch {
    logSuggestionsStateWatch {
      model {
        providerID
        modelID
        effort
      }
      trouble
    }
  }
`);

// Each is answered through its state watch, which is what the tab draws.
const LogWatchAddDocument = graphql(`
  mutation LogWatchAdd($clusterID: ClusterID!, $kind: LogsViewSourceKind!, $namespace: String!, $name: String!) {
    logWatchAdd(clusterID: $clusterID, kind: $kind, namespace: $namespace, name: $name) {
      id
    }
  }
`);

const LogWatchRemoveDocument = graphql(`
  mutation LogWatchRemove($id: LogWatchID!) {
    logWatchRemove(id: $id)
  }
`);

const LogWatchPatternMarkSetDocument = graphql(`
  mutation LogWatchPatternMarkSet($watchID: LogWatchID!, $patternID: Int!, $mark: LogWatchPatternMark) {
    logWatchPatternMarkSet(watchID: $watchID, patternID: $patternID, mark: $mark)
  }
`);

const LogSuggestionModelSetDocument = graphql(`
  mutation LogSuggestionModelSet($model: LogSuggestionModelInput) {
    logSuggestionModelSet(model: $model) {
      providerID
    }
  }
`);

/** The most services watched at once: Local-Server's `MaxWatches` (`services/logwatch`), stated again here. */
export const MAX_LOG_WATCHES = 20;

/** The most questions the model is asked an hour: Local-Server's `maxAsksPerHour` (`agent/logadvisor`), stated again here. */
export const MAX_SUGGESTIONS_PER_HOUR = 120;

/** The kinds of workload whose logs can be watched, as `services/logwatch`'s `Kinds`, and where each is listed. */
export const WATCHED_KINDS = [
  { kind: 'Deployment', gvr: { apiVersion: 'apps/v1', resource: 'deployments' } },
  { kind: 'StatefulSet', gvr: { apiVersion: 'apps/v1', resource: 'statefulsets' } },
  { kind: 'DaemonSet', gvr: { apiVersion: 'apps/v1', resource: 'daemonsets' } },
] as const satisfies { kind: LogsViewSourceKind; gvr: GVR }[];

export type WatchedKind = (typeof WATCHED_KINDS)[number]['kind'];

/** What the user calls each mark. */
export const MARK_LABEL: Record<LogWatchPatternMark, string> = { Important: 'Important', Unimportant: 'Not important' };

export type LogWatch = LogWatchesStateWatchSubscription['logWatchesStateWatch'][number];
export type LogWatchPattern = LogWatchPatternsStateWatchSubscription['logWatchPatternsStateWatch'][number];
export type LogSuggestions = LogSuggestionsStateWatchSubscription['logSuggestionsStateWatch'];

const reduceWatches = stateWatchReducer((d: LogWatchesStateWatchSubscription) => d.logWatchesStateWatch);
const reducePatterns = stateWatchReducer((d: LogWatchPatternsStateWatchSubscription) => d.logWatchPatternsStateWatch);
const reduceSuggestions = stateWatchReducer((d: LogSuggestionsStateWatchSubscription) => d.logSuggestionsStateWatch);

/** The watched services, in the order they were added; undefined until the first frame. */
export function useLogWatches(): { watches: LogWatch[] | undefined; phase: SubscriptionPhase } {
  const { data, phase } = useFoldedSubscription({ query: LogWatchesStateWatchDocument }, reduceWatches, {
    unshared: true,
  });
  return { watches: data, phase };
}

/** What a watched service writes, most entries first; undefined until the first frame. */
export function useLogWatchPatterns(watchID: string): {
  patterns: LogWatchPattern[] | undefined;
  phase: SubscriptionPhase;
} {
  const { data, phase } = useFoldedSubscription(
    { query: LogWatchPatternsStateWatchDocument, variables: { watchID } },
    reducePatterns,
    { unshared: true },
  );
  return { patterns: data, phase };
}

/** The model that suggests marks; undefined until the first frame. A write that depends on it waits for `live`. */
export function useLogSuggestions(): { suggestions: LogSuggestions | undefined; live: boolean } {
  const { data, phase } = useFoldedSubscription({ query: LogSuggestionsStateWatchDocument }, reduceSuggestions, {
    unshared: true,
  });
  return { suggestions: data, live: phase === 'live' };
}

export type WatchedSource = { clusterID: string; kind: WatchedKind; namespace: string; name: string };

/** Starts watching a service's logs. */
export function useLogWatchAdd() {
  const [, send] = useMutationShowingOwnError(LogWatchAddDocument);
  const { sending, error, run } = useSend<WatchedSource>(useCallback((source) => send(source), [send]));
  return { adding: sending, error, add: run };
}

/** Stops watching a service's logs, by its watch's id. */
export function useLogWatchRemove() {
  const [, send] = useMutationShowingOwnError(LogWatchRemoveDocument);
  const { pending, errors, run } = useKeyedSend(useCallback((id: string) => send({ id }), [send]));
  return { removing: pending, errors, remove: run };
}

/** Marks a service's patterns, or takes a mark back with null, one write in flight per pattern. */
export function useLogWatchPatternMarkSet(watchID: string) {
  const [, send] = useMutationShowingOwnError(LogWatchPatternMarkSetDocument);
  const sendMark = useCallback(
    (patternID: string, mark: LogWatchPatternMark | null) => send({ watchID, patternID: Number(patternID), mark }),
    [send, watchID],
  );
  const { pending, errors, run } = useKeyedSend(sendMark);
  return useMemo(
    () => ({
      marking: (patternID: number) => pending.has(String(patternID)),
      error: (patternID: number) => errors.get(String(patternID)),
      mark: (patternID: number, mark: LogWatchPatternMark | null) => run(String(patternID), mark),
    }),
    [pending, errors, run],
  );
}

/** Picks the model that suggests marks, or none with null. */
export function useLogSuggestionModelSet() {
  const [, send] = useMutationShowingOwnError(LogSuggestionModelSetDocument);
  const sendModel = useCallback(
    (pick: ModelPick | null) =>
      send({
        model: pick && { providerID: pick.model.providerID, modelID: pick.model.id, effort: pick.effort || null },
      }),
    [send],
  );
  const { sending, error, run } = useSend<ModelPick | null>(sendModel);
  return { sending, error, pick: run };
}
