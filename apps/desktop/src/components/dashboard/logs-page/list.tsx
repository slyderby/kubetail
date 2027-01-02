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

// The entries beside an open one's detail: one row each, the whole row the button that opens
// it, in the table's sort.
import { cn } from '@kubetail/ui/lib/utils';
import { ChevronRight } from 'lucide-react';
import { useMemo } from 'react';

import { Age } from '@/components/dashboard/age';
import { LIST_ROW } from '@/components/dashboard/row-size';
import { VirtualTable } from '@/components/dashboard/virtual-table';
import type { VirtualColumn } from '@/components/dashboard/virtual-table';
import { StatusDot } from '@/components/primitives/status-dot';
import { VisibleText } from '@/components/primitives/visible-text';
import type { LogEntry } from '@/lib/log-watch';
import { visibleTitle } from '@/lib/visible-text';

import { rowKey, serviceName } from './columns';

type LogsListProps = {
  // The rows the filters leave, sorted.
  rows: readonly LogEntry[];
  // How many entries the namespace scope holds.
  inScope: number;
  openKey: string;
  onOpen: (key: string) => void;
};

// One column, the row's whole width, that names no header.
function listColumns(openKey: string, onOpen: (key: string) => void): VirtualColumn<LogEntry>[] {
  return [
    {
      key: 'entry',
      header: 'Entry',
      cell: (e) => {
        const open = e.key === openKey;
        return (
          <button
            type="button"
            aria-current={open || undefined}
            onClick={() => onOpen(e.key)}
            className={cn('flex w-full items-center gap-2 px-3 py-2 text-left', open && 'bg-sidebar-accent')}
          >
            <StatusDot tone={e.warning ? 'attention' : 'error'} />
            <span className="min-w-0 flex-1 text-xs/4">
              <span className="block truncate font-mono text-foreground" title={visibleTitle(e.text)}>
                <VisibleText text={e.text} />
              </span>
              <span className="block truncate text-muted-foreground" title={visibleTitle(serviceName(e.service))}>
                <VisibleText text={serviceName(e.service)} />
              </span>
            </span>
            <Age timestamp={e.lastSeenAt} className="shrink-0 text-xs text-muted-foreground tabular-nums" />
            <ChevronRight className="size-4 shrink-0 text-muted-foreground" aria-hidden />
          </button>
        );
      },
    },
  ];
}

export function LogsList({ rows, inScope, openKey, onOpen }: LogsListProps) {
  const columns = useMemo(() => listColumns(openKey, onOpen), [openKey, onOpen]);
  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg border bg-background">
      <VirtualTable rows={rows} rowKey={rowKey} columns={columns} rowSize={LIST_ROW} headless initialRowKey={openKey} />
      <div className="border-t bg-card px-3 py-2.25 text-xs text-muted-foreground">
        Showing {rows.length} of {inScope} entries
      </div>
    </div>
  );
}
