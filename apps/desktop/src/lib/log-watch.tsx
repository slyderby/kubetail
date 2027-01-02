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
// the kinds of entries each writes, the rules the user gives them, and the model that suggests
// them. Every name, entry, field, value and reason is text others wrote, drawn through
// VisibleText.
import { useCallback, useMemo } from 'react';
import { useQuery } from 'urql';

import { graphql } from '@/gql';
import type {
  LogSuggestionsStateWatchSubscription,
  LogWatchImportance,
  LogWatchPatternMark,
  LogWatchRuleInput,
  LogWatchRulePreviewGetQuery,
  LogWatchStateWatchSubscription,
} from '@/gql/graphql';
import { refusalOf } from '@/lib/graphql/refusal';
import { stateWatchReducer } from '@/lib/graphql/state-watch';
import { useFoldedSubscription } from '@/lib/graphql/use-folded-subscription';
import type { SubscriptionPhase } from '@/lib/graphql/use-folded-subscription';
import { useKeyedSend } from '@/lib/graphql/use-keyed-send';
import { useMutationShowingOwnError } from '@/lib/graphql/use-mutation-showing-own-error';
import { useSend } from '@/lib/graphql/use-send';
import type { ModelPick } from '@/lib/models';
import type { Tone } from '@/lib/tone';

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
        level
        count
        firstSeenAt
        lastSeenAt
        fields
        rule {
          mark
          steps {
            importance
            count
            seconds
          }
          countBy
          shared
        }
        now {
          importance
          at
          count
          value
        }
        reached {
          importance
          at
          count
          value
        }
        suggestion {
          mark
          repeats
          countBy
          reason
        }
      }
      patternCount
      otherCount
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

const LogWatchRuleSetDocument = graphql(`
  mutation LogWatchRuleSet($serviceID: LogWatchServiceID!, $patternID: Int!, $rule: LogWatchRuleInput) {
    logWatchRuleSet(serviceID: $serviceID, patternID: $patternID, rule: $rule)
  }
`);

const LogWatchRulePreviewGetDocument = graphql(`
  query LogWatchRulePreviewGet($serviceID: LogWatchServiceID!, $patternID: Int!, $rule: LogWatchRuleInput!) {
    logWatchRulePreviewGet(serviceID: $serviceID, patternID: $patternID, rule: $rule) {
      from
      to
      bars {
        count
        importance
      }
      suspiciousCount
      warningCount
      importantCount
      last {
        importance
        at
        count
        value
      }
      usualPerMinute
      usualSteps {
        importance
        count
        seconds
      }
    }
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

/** The importances a step raises an entry to, in rising order, and the tone of each. */
export const IMPORTANCES: readonly LogWatchImportance[] = ['Suspicious', 'Warning', 'Important'];
export const IMPORTANCE_TONE: Record<LogWatchImportance, Tone> = {
  Suspicious: 'muted',
  Warning: 'attention',
  Important: 'error',
};

export type LogWatchState = LogWatchStateWatchSubscription['logWatchStateWatch'];
export type LogWatchService = LogWatchState['services'][number];
export type LogWatchPattern = LogWatchState['patterns'][number];
export type LogWatchRule = NonNullable<LogWatchPattern['rule']>;
export type LogWatchStep = LogWatchRule['steps'][number];
export type LogRulePreview = LogWatchRulePreviewGetQuery['logWatchRulePreviewGet'];
export type LogSuggestions = LogSuggestionsStateWatchSubscription['logSuggestionsStateWatch'];

/** One kind of entry with the service that writes it, as a page's row. */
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

/** The model that suggests rules; undefined until the first frame. A write that depends on it waits for `live`. */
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

/** Gives entries rules, or takes one away with null, one write in flight per entry. */
export function useLogEntryRuleSet() {
  const [, send] = useMutationShowingOwnError(LogWatchRuleSetDocument);
  const sendRule = useCallback(
    (_key: string, { serviceID, id }: LogEntry, rule: LogWatchRuleInput | null) =>
      send({ serviceID, patternID: id, rule }),
    [send],
  );
  const { pending, errors, run } = useKeyedSend(sendRule);
  return useMemo(
    () => ({
      saving: (entry: LogEntry) => pending.has(entry.key),
      error: (entry: LogEntry) => errors.get(entry.key),
      setRule: (entry: LogEntry, rule: LogWatchRuleInput | null) => run(entry.key, entry, rule),
    }),
    [pending, errors, run],
  );
}

/** What a rule would have found in the last day of an entry's log. With no rule nothing is asked. The last answer stays while the next is on its way, which `settled` tells. */
export function useLogRulePreview(
  { serviceID, id }: LogEntry,
  rule: LogWatchRuleInput | undefined,
): { preview: LogRulePreview | undefined; settled: boolean; error: string | null } {
  const [{ data, error, fetching }] = useQuery({
    query: LogWatchRulePreviewGetDocument,
    variables: { serviceID, patternID: id, rule: rule ?? { steps: [], shared: false } },
    requestPolicy: 'network-only',
    pause: !rule,
  });
  return { preview: data?.logWatchRulePreviewGet, settled: !fetching, error: refusalOf(error) };
}

/** Picks the model that suggests rules, or none with null. */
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
