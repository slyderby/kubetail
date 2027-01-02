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
import type { LogWatchPatternMark } from '@/gql/graphql';
import { MARK_LABEL } from '@/lib/log-watch';
import type { LogEntry, LogWatchService } from '@/lib/log-watch';
import { visibleTitle } from '@/lib/visible-text';

export const rowKey = (e: LogEntry) => e.key;

export const serviceName = (s: LogWatchService) => `${s.namespace}/${s.name}`;

// Newest first.
export const lastSeenSortValue = (e: LogEntry) => -Date.parse(e.lastSeenAt);

export function Level({ warning }: { warning: boolean }) {
  return warning ? <StatusPill label="Warning" tone="attention" /> : <StatusPill label="Error" tone="error" />;
}

// The marks in the order the column sorts them: what wants a look before what does not.
const MARK_RANK: Record<LogWatchPatternMark, number> = {
  Important: 0,
  Unimportant: 3,
};

// The user's mark, else the one a model suggests, muted, since it changes nothing.
export function Mark({ mark, suggestion }: Pick<LogEntry, 'mark' | 'suggestion'>) {
  if (mark === 'Important') return <StatusPill label={MARK_LABEL.Important} tone="error" />;
  let text = '—';
  if (mark) text = MARK_LABEL[mark];
  else if (suggestion) text = `Suggested: ${MARK_LABEL[suggestion.mark].toLowerCase()}`;
  return <span className="text-xs text-muted-foreground">{text}</span>;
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
    sortValue: (e) => Number(e.warning),
    cell: (e) => <Level warning={e.warning} />,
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
    key: 'mark',
    header: 'Mark',
    width: 168,
    sortValue: ({ mark, suggestion }) => (mark ? MARK_RANK[mark] : Number(!suggestion) + 1),
    cell: (e) => <Mark mark={e.mark} suggestion={e.suggestion} />,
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
