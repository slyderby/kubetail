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

// The Logs page's filters: the level tabs, the search, the service and the mark. Each
// narrows what the ones before it leave.
import { Tabs, TabsList, TabsTrigger } from '@kubetail/ui/elements/tabs';
import { cn } from '@kubetail/ui/lib/utils';
import type { RefObject } from 'react';

import { Select } from '@/components/primitives/field';
import { SearchBox } from '@/components/primitives/text-entry';
import { MARK_LABEL } from '@/lib/log-watch';
import type { LogEntry, LogWatchService } from '@/lib/log-watch';
import { TONE } from '@/lib/tone';

import { serviceName } from './columns';

export type LevelTab = 'all' | 'error' | 'warning';
type MarkFilter = 'any' | 'none' | 'Important' | 'Unimportant';

export type LogFilters = {
  query: string;
  // A service's id, '' for every one.
  serviceID: string;
  mark: MarkFilter;
};

export const NO_FILTERS: LogFilters = { query: '', serviceID: '', mark: 'any' };

// A case-insensitive substring of the entry, its example, or its service's kind, namespace
// or name. Spaces at the ends are ignored.
export function matches(e: LogEntry, { query, serviceID, mark }: LogFilters): boolean {
  if (serviceID && e.serviceID !== serviceID) return false;
  if (mark !== 'any' && (e.mark ?? 'none') !== mark) return false;
  const q = query.trim().toLowerCase();
  return (
    !q || [e.text, e.sample, e.service.kind, serviceName(e.service)].some((text) => text.toLowerCase().includes(q))
  );
}

const TABS: readonly LevelTab[] = ['all', 'error', 'warning'];
const TAB_LABEL: Record<LevelTab, string> = {
  all: 'All',
  error: 'Errors',
  warning: 'Warnings',
};
const TAB_TONE: Record<LevelTab, string | undefined> = {
  all: undefined,
  error: TONE.error.text,
  warning: TONE.attention.text,
};

export function inTab(e: LogEntry, tab: LevelTab): boolean {
  return tab === 'all' || e.warning === (tab === 'warning');
}

export function LevelTabs({
  value,
  onChange,
  entries,
}: {
  value: LevelTab;
  onChange: (tab: LevelTab) => void;
  // What the filters leave, which the tabs count.
  entries: readonly LogEntry[];
}) {
  return (
    <Tabs value={value} onValueChange={(v) => onChange(v as LevelTab)}>
      <TabsList aria-label="Entries by level">
        {TABS.map((t) => {
          const count = entries.filter((e) => inTab(e, t)).length;
          return (
            <TabsTrigger key={t} value={t} className="gap-1.5 px-2.5">
              {TAB_LABEL[t]}
              <span
                className={cn(
                  'text-xs font-normal tabular-nums',
                  (count > 0 && TAB_TONE[t]) || 'text-muted-foreground',
                )}
              >
                {count}
              </span>
            </TabsTrigger>
          );
        })}
      </TabsList>
    </Tabs>
  );
}

const MARK_OPTIONS: { value: MarkFilter; label: string }[] = [
  { value: 'any', label: 'Any mark' },
  { value: 'none', label: 'Not marked' },
  { value: 'Important', label: MARK_LABEL.Important },
  { value: 'Unimportant', label: MARK_LABEL.Unimportant },
];

const SELECT = 'h-8 min-w-0 max-w-60 text-xs';

export function FilterRow({
  value,
  onChange,
  services,
  searchRef,
}: {
  value: LogFilters;
  onChange: (next: LogFilters) => void;
  // The services of the namespace scope.
  services: readonly LogWatchService[];
  searchRef: RefObject<HTMLInputElement | null>;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      <SearchBox
        ref={searchRef}
        aria-label="Filter log entries"
        placeholder="Search"
        value={value.query}
        onChange={(e) => onChange({ ...value, query: e.target.value })}
        onClear={() => onChange({ ...value, query: '' })}
      />
      <Select
        aria-label="Service"
        className={SELECT}
        options={[
          { value: '', label: 'All services' },
          ...services.map((s) => ({ value: s.id, label: serviceName(s) })),
        ]}
        value={value.serviceID}
        onChange={(serviceID) => onChange({ ...value, serviceID })}
      />
      <Select
        aria-label="Mark"
        className={SELECT}
        options={MARK_OPTIONS}
        value={value.mark}
        onChange={(mark) => onChange({ ...value, mark })}
      />
    </div>
  );
}
