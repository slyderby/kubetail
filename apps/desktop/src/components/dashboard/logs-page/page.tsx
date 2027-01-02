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

// The Logs page: the kinds of errors and warnings the services of the window's cluster
// write, as Local-Server read them from every service's log. Its first visit in a cluster
// starts the reading, which goes on while Kubetail runs.
import { Spinner } from '@kubetail/ui/elements/spinner';
import { cn } from '@kubetail/ui/lib/utils';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';

import { chevronColumn } from '@/components/dashboard/chevron-column';
import { ListPane } from '@/components/dashboard/list-pane';
import { TALL_ROW } from '@/components/dashboard/row-size';
import { TABLE_CELLS, TABLE_HEADER } from '@/components/dashboard/table-style';
import { VirtualTable } from '@/components/dashboard/virtual-table';
import type { TableSort } from '@/components/dashboard/virtual-table';
import { VisibleText } from '@/components/primitives/visible-text';
import { useActiveCluster } from '@/lib/active-cluster';
import { snapshotState } from '@/lib/graphql/use-folded-subscription';
import type { SubscriptionPhase } from '@/lib/graphql/use-folded-subscription';
import { logEntriesOf, useLogEntryMarkSet, useLogWatchReadingSet, useLogWatchState } from '@/lib/log-watch';
import type { LogEntry, LogWatchService, LogWatchState } from '@/lib/log-watch';
import { useLogWindows } from '@/lib/log-windows';
import { useNamespaceScope } from '@/lib/namespace-scope';
import { sortRows } from '@/lib/sort-rows';

import { DEFAULT_SORT, LOG_COLUMNS, rowKey } from './columns';
import { LogEntryDetail } from './detail';
import { FilterRow, LevelTabs, NO_FILTERS, inTab, matches } from './filters';
import type { LevelTab } from './filters';
import { LogsList } from './list';
import { LogsStatus } from './status';

// The caller keys the page by cache, so a cluster switch starts it afresh.
export function LogsPage() {
  const { clusterID, active } = useActiveCluster();
  if (!active || clusterID === undefined) {
    return (
      <p className="text-sm text-muted-foreground">
        No synced cache for this cluster yet — its logs are read once syncing has started.
      </p>
    );
  }
  return <ClusterLogs clusterID={clusterID} />;
}

function ClusterLogs({ clusterID }: { clusterID: string }) {
  const { state, phase } = useLogWatchState(clusterID);
  const { sending, error, setReading } = useLogWatchReadingSet(clusterID);

  // Nobody has decided on this cluster yet, and opening its logs does.
  const undecided = state !== undefined && state.reading == null;
  useEffect(() => {
    if (undecided) void setReading(true);
  }, [undecided, setReading]);

  if (snapshotState(phase) === 'failed' && !state) {
    return <p className="text-sm text-muted-foreground">The logs could not be loaded.</p>;
  }
  if (!state || (undecided && !error)) {
    return (
      <div className="flex items-center gap-2 text-sm text-muted-foreground">
        <Spinner size="sm" />
        Loading logs…
      </div>
    );
  }
  return (
    <>
      <LogsStatus state={state} sending={sending} error={error} onReading={(reading) => void setReading(reading)} />
      <LogEntries state={state} phase={phase} />
    </>
  );
}

// The entries: level tabs, filters and a sortable table, or, with one open, a list of the
// same rows beside its detail.
function LogEntries({ state, phase }: { state: LogWatchState; phase: SubscriptionPhase }) {
  const { namespace } = useNamespaceScope();
  const inScope = useCallback(
    (s: LogWatchService) => namespace === undefined || s.namespace === namespace,
    [namespace],
  );
  const entries = useMemo(() => logEntriesOf(state).filter((e) => inScope(e.service)), [state, inScope]);
  const services = useMemo(() => state.services.filter(inScope), [state.services, inScope]);

  // The open entry is a selection inside the page, as an open event is: it stays out of the
  // URL, and a new namespace scope closes it and lets go of the service.
  const [openKey, setOpenKey] = useState<string>();
  const [filters, setFilters] = useState(NO_FILTERS);
  const [scope, setScope] = useState(namespace);
  if (scope !== namespace) {
    setScope(namespace);
    setOpenKey(undefined);
    setFilters({ ...filters, serviceID: '' });
  }

  const [tab, setTab] = useState<LevelTab>('all');
  const [sort, setSort] = useState<TableSort>(DEFAULT_SORT);
  const matched = useMemo(() => entries.filter((e) => matches(e, filters)), [entries, filters]);
  const rows = useMemo(
    () =>
      sortRows(
        matched.filter((e) => inTab(e, tab)),
        LOG_COLUMNS.find((c) => c.key === sort.key)!.sortValue!,
        sort.desc,
      ),
    [matched, tab, sort],
  );
  // A press sorts by the column, the next reverses it.
  const onSort = (key: string) => {
    const first = Boolean(LOG_COLUMNS.find((c) => c.key === key)!.descFirst);
    setSort({ key, desc: sort.key === key ? !sort.desc : first });
  };
  const columns = useMemo(
    () => [
      ...LOG_COLUMNS,
      chevronColumn({
        nameOf: (e: LogEntry) => e.text,
        onOpen: (e: LogEntry) => setOpenKey(e.key),
      }),
    ],
    [],
  );

  const marks = useLogEntryMarkSet();
  const { ready, openObject } = useLogWindows();
  const viewLogs = ({ kind, uid, namespace: ns, name }: LogWatchService) =>
    openObject({
      apiVersion: 'apps/v1',
      resource: `${kind.toLowerCase()}s`,
      kind,
      uid: uid!,
      namespace: ns,
      name,
    });

  // Closing the detail removes the control that had focus, so the search takes it.
  const searchRef = useRef<HTMLInputElement>(null);
  const focusSearch = useRef(false);
  const onClose = () => {
    focusSearch.current = true;
    setOpenKey(undefined);
  };
  useEffect(() => {
    if (!focusSearch.current || openKey !== undefined) return;
    focusSearch.current = false;
    searchRef.current?.focus();
  });

  // An open entry stays on screen to say it is gone, even when it was the last.
  if (entries.length === 0 && openKey === undefined) {
    return (
      <p className="text-sm text-muted-foreground">
        No errors or warnings so far
        {namespace !== undefined && (
          <>
            {' in '}
            <VisibleText text={namespace} />
          </>
        )}
        .
      </p>
    );
  }

  const tabs = <LevelTabs value={tab} onChange={setTab} entries={matched} />;
  const filterRow = <FilterRow value={filters} onChange={setFilters} services={services} searchRef={searchRef} />;

  if (openKey !== undefined) {
    const open = entries.find((e) => e.key === openKey);
    return (
      <div className="-mr-2.5 flex min-h-0 flex-1">
        <ListPane widthKey="dashboard-logs-list-width" resizeLabel="Resize log entries list">
          {/* The tabs scroll sideways in a list narrower than they are. */}
          <div className="shrink-0 overflow-x-auto">{tabs}</div>
          {filterRow}
          <LogsList rows={rows} inScope={entries.length} openKey={openKey} onOpen={setOpenKey} />
        </ListPane>
        <LogEntryDetail
          key={openKey}
          className="ml-2 min-w-0 flex-1"
          entry={open}
          settled={phase === 'live'}
          marking={open !== undefined && marks.marking(open)}
          error={open && marks.error(open)}
          onMark={(entry, mark) => void marks.mark(entry, mark)}
          onViewLogs={ready ? viewLogs : undefined}
          onClose={onClose}
        />
      </div>
    );
  }

  const more = state.patternCount - state.patterns.length;
  return (
    <>
      <div className="mb-3">{tabs}</div>
      <div className="mb-3">{filterRow}</div>
      <div
        className={cn(
          'flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg border bg-background shadow-sm',
          TABLE_CELLS,
        )}
      >
        <VirtualTable
          rows={rows}
          rowKey={rowKey}
          columns={columns}
          rowSize={TALL_ROW}
          headerClassName={TABLE_HEADER}
          sort={sort}
          onSort={onSort}
        />
        <div className="flex justify-between gap-4 border-t bg-muted px-4 py-2.5 text-xs text-muted-foreground">
          <span>
            Showing {rows.length} of {entries.length} kinds of entries
            {more > 0 && `, without the ${more.toLocaleString()} written longest ago`}
          </span>
          <span>Sorted by {LOG_COLUMNS.find((c) => c.key === sort.key)!.header.toLowerCase()}</span>
        </div>
      </div>
    </>
  );
}
