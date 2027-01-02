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

// What Local-Server learnt of a cluster's logs, which it reads all the time: the services,
// the kinds of errors and warnings each writes, the marks the user gives, and the model that
// suggests them. Every name, entry and reason is text others wrote, drawn through
// VisibleText.
import { useCallback, useMemo } from 'react';

import { graphql } from '@/gql';
import type {
  LogSuggestionsStateWatchSubscription,
  LogWatchPatternMark,
  LogWatchStateWatchSubscription,
} from '@/gql/graphql';
import { stateWatchReducer } from '@/lib/graphql/state-watch';
import { useFoldedSubscription } from '@/lib/graphql/use-folded-subscription';
import type { SubscriptionPhase } from '@/lib/graphql/use-folded-subscription';
import { useKeyedSend } from '@/lib/graphql/use-keyed-send';
import { useMutationShowingOwnError } from '@/lib/graphql/use-mutation-showing-own-error';
import { useSend } from '@/lib/graphql/use-send';
import type { ModelPick } from '@/lib/models';

const LogWatchStateWatchDocument = graphql(`
  subscription LogWatchStateWatch($clusterID: ClusterID!) {
    logWatchStateWatch(clusterID: $clusterID) {
      reading
      trouble
      services {
        id
        kind
        namespace
        name
        uid
        gone
        learnUntil
        learning
        trouble
      }
      skippedCount
      patterns {
        serviceID
        id
        text
        sample
        warning
        count
        firstSeenAt
        lastSeenAt
        mark
        suggestion {
          mark
          reason
        }
      }
      patternCount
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

// Each is answered through its state watch, which is what the views draw.
const LogWatchReadingSetDocument = graphql(`
  mutation LogWatchReadingSet($clusterID: ClusterID!, $reading: Boolean!) {
    logWatchReadingSet(clusterID: $clusterID, reading: $reading)
  }
`);

const LogWatchPatternMarkSetDocument = graphql(`
  mutation LogWatchPatternMarkSet($serviceID: LogWatchServiceID!, $patternID: Int!, $mark: LogWatchPatternMark) {
    logWatchPatternMarkSet(serviceID: $serviceID, patternID: $patternID, mark: $mark)
  }
`);

const LogSuggestionModelSetDocument = graphql(`
  mutation LogSuggestionModelSet($model: LogSuggestionModelInput) {
    logSuggestionModelSet(model: $model) {
      providerID
    }
  }
`);

/** The most questions the model is asked an hour: Local-Server's `maxAsksPerHour` (`agent/logadvisor`), stated again here. */
export const MAX_SUGGESTIONS_PER_HOUR = 120;

/** What the user calls each mark. */
export const MARK_LABEL: Record<LogWatchPatternMark, string> = { Important: 'Important', Unimportant: 'Not important' };

export type LogWatchState = LogWatchStateWatchSubscription['logWatchStateWatch'];
export type LogWatchService = LogWatchState['services'][number];
export type LogWatchPattern = LogWatchState['patterns'][number];
export type LogSuggestions = LogSuggestionsStateWatchSubscription['logSuggestionsStateWatch'];

/** One kind of error or warning with the service that writes it, as a page's row. */
export type LogEntry = LogWatchPattern & { key: string; service: LogWatchService };

const reduceState = stateWatchReducer((d: LogWatchStateWatchSubscription) => d.logWatchStateWatch);
const reduceSuggestions = stateWatchReducer((d: LogSuggestionsStateWatchSubscription) => d.logSuggestionsStateWatch);

/** What a cluster's logs say; undefined until the first frame. */
export function useLogWatchState(clusterID: string): {
  state: LogWatchState | undefined;
  phase: SubscriptionPhase;
} {
  const { data, phase } = useFoldedSubscription(
    { query: LogWatchStateWatchDocument, variables: { clusterID } },
    reduceState,
    { unshared: true },
  );
  return { state: data, phase };
}

/** The entries of a cluster's logs, each with its service. */
export function logEntriesOf({ services, patterns }: LogWatchState): LogEntry[] {
  const byID = new Map(services.map((s) => [s.id, s]));
  return patterns.flatMap((p) => {
    const service = byID.get(p.serviceID);
    return service ? [{ ...p, key: `${p.serviceID}/${p.id}`, service }] : [];
  });
}

/** The model that suggests marks; undefined until the first frame. A write that depends on it waits for `live`. */
export function useLogSuggestions(): { suggestions: LogSuggestions | undefined; live: boolean } {
  const { data, phase } = useFoldedSubscription({ query: LogSuggestionsStateWatchDocument }, reduceSuggestions, {
    unshared: true,
  });
  return { suggestions: data, live: phase === 'live' };
}

/** Has a cluster's logs read, or read no more. */
export function useLogWatchReadingSet(clusterID: string) {
  const [, send] = useMutationShowingOwnError(LogWatchReadingSetDocument);
  const sendReading = useCallback((reading: boolean) => send({ clusterID, reading }), [send, clusterID]);
  const { sending, error, run } = useSend<boolean>(sendReading);
  return { sending, error, setReading: run };
}

/** Marks entries, or takes a mark back with null, one write in flight per entry. */
export function useLogEntryMarkSet() {
  const [, send] = useMutationShowingOwnError(LogWatchPatternMarkSetDocument);
  const sendMark = useCallback(
    (_key: string, { serviceID, id }: LogEntry, mark: LogWatchPatternMark | null) =>
      send({ serviceID, patternID: id, mark }),
    [send],
  );
  const { pending, errors, run } = useKeyedSend(sendMark);
  return useMemo(
    () => ({
      marking: (entry: LogEntry) => pending.has(entry.key),
      error: (entry: LogEntry) => errors.get(entry.key),
      mark: (entry: LogEntry, mark: LogWatchPatternMark | null) => run(entry.key, entry, mark),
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
