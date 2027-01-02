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

// The Logs page's columns, and the readings of an entry the list and the detail share.
import { Age } from '@/components/dashboard/age';
import type { TableSort, VirtualColumn } from '@/components/dashboard/virtual-table';
import { StatusPill } from '@/components/primitives/status-pill';
import { VisibleText } from '@/components/primitives/visible-text';
import type { LogWatchPatternLevel } from '@/gql/graphql';
import { IMPORTANCES, IMPORTANCE_TONE, MARK_LABEL } from '@/lib/log-watch';
import type { LogEntry, LogWatchService } from '@/lib/log-watch';
import type { Tone } from '@/lib/tone';
import { visibleTitle } from '@/lib/visible-text';

export const rowKey = (e: LogEntry) => e.key;

export const serviceName = (s: LogWatchService) => `${s.namespace}/${s.name}`;

// Newest first.
export const lastSeenSortValue = (e: LogEntry) => -Date.parse(e.lastSeenAt);

// The levels in the order the column sorts them, and the tone of each.
const LEVELS: readonly LogWatchPatternLevel[] = ['Error', 'Warning', 'Other'];
const LEVEL_TONE: Record<LogWatchPatternLevel, Tone> = { Error: 'error', Warning: 'attention', Other: 'muted' };

export function Level({ level }: { level: LogWatchPatternLevel }) {
  return <StatusPill label={level} tone={LEVEL_TONE[level]} />;
}

// What wants a look before what does not: an entry that rose, the most serious first, one that
// is important, one that may rise, one a model has words on, one with no rule and one that is
// not important.
function importanceRank({ now, rule, suggestion }: LogEntry): number {
  if (now) return IMPORTANCES.length - IMPORTANCES.indexOf(now.importance);
  if (rule?.mark === 'Important') return 4;
  if (rule?.steps.length) return 5;
  if (rule) return 8;
  return suggestion ? 6 : 7;
}

// The step an entry is at now, else what the user said of it, else what a model suggests,
// muted, since it changes nothing.
export function Importance({ entry: { now, rule, suggestion } }: { entry: LogEntry }) {
  if (now) return <StatusPill label={now.importance} tone={IMPORTANCE_TONE[now.importance]} />;
  if (rule?.mark === 'Important') return <StatusPill label={MARK_LABEL.Important} tone="error" />;
  const said = [];
  if (rule?.mark) said.push(MARK_LABEL[rule.mark]);
  if (rule?.steps.length) said.push(rule.steps.length === 1 ? '1 step' : `${rule.steps.length} steps`);
  if (!rule && suggestion)
    said.push(`Suggested: ${suggestion.repeats ? 'steps' : MARK_LABEL[suggestion.mark].toLowerCase()}`);
  return (
    <span className="truncate text-xs text-muted-foreground">
      <VisibleText text={said.join(' · ') || '—'} />
    </span>
  );
}

export const LOG_COLUMNS: readonly VirtualColumn<LogEntry>[] = [
  {
    key: 'lastSeen',
    header: 'Last seen',
    className: 'tabular-nums',
    width: 76,
    sortValue: lastSeenSortValue,
    cell: (e) => <Age timestamp={e.lastSeenAt} className="text-sm text-foreground" />,
  },
  {
    key: 'service',
    header: 'Service',
    className: 'truncate',
    width: 200,
    sortValue: (e) => serviceName(e.service),
    cell: ({ service: { name, kind, namespace } }) => (
      <>
        <div className="truncate font-mono text-xs text-primary" title={visibleTitle(name)}>
          <VisibleText text={name} />
        </div>
        <div className="truncate text-xs text-muted-foreground" title={visibleTitle(`${kind} · ${namespace}`)}>
          {kind} · <VisibleText text={namespace} />
        </div>
      </>
    ),
  },
  {
    key: 'level',
    header: 'Level',
    width: 92,
    sortValue: (e) => LEVELS.indexOf(e.level),
    cell: (e) => <Level level={e.level} />,
  },
  {
    key: 'entry',
    header: 'Entry',
    className: 'truncate',
    minWidth: 240,
    sortValue: (e) => e.text,
    cell: (e) => (
      <span className="font-mono text-xs text-foreground" title={visibleTitle(e.text)}>
        <VisibleText text={e.text} />
      </span>
    ),
  },
  {
    key: 'importance',
    header: 'Importance',
    className: 'truncate',
    width: 168,
    sortValue: importanceRank,
    cell: (e) => <Importance entry={e} />,
  },
  {
    key: 'count',
    header: 'Count',
    className: 'tabular-nums',
    width: 72,
    sortValue: (e) => e.count,
    descFirst: true,
    cell: (e) => <span className="text-sm text-muted-foreground">{e.count.toLocaleString()}</span>,
  },
];

export const DEFAULT_SORT: TableSort = { key: 'lastSeen', desc: false };
