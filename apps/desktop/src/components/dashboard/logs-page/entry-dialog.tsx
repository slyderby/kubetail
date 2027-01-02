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

// An open entry in full, in a dialog over the table: the mark the user gives it, with a
// model's suggestion, an example as it was written, and where it comes from.
import { Button } from '@kubetail/ui/elements/button';
import { X } from 'lucide-react';
import { useState } from 'react';

import { Age } from '@/components/dashboard/age';
import { DetailCard } from '@/components/dashboard/detail-card';
import { DetailRow } from '@/components/dashboard/detail-row';
import { SeenRow } from '@/components/dashboard/seen-row';
import { DialogClose, DialogDescription, DialogTitle, PanelDialog } from '@/components/primitives/dialog';
import { VisibleText } from '@/components/primitives/visible-text';
import type { LogWatchPatternMark } from '@/gql/graphql';
import { useHeldRow } from '@/lib/graphql/use-held-row';
import { MARK_LABEL } from '@/lib/log-watch';
import type { LogEntry, LogWatchService } from '@/lib/log-watch';
import { visibleTitle } from '@/lib/visible-text';

import { Level, serviceName } from './columns';

type BodyProps = {
  // The cluster's entries, whatever the filters leave of them.
  entries: readonly LogEntry[];
  // The entries are all there are: an open one they lack is gone.
  settled: boolean;
  marking: (entry: LogEntry) => boolean;
  error: (entry: LogEntry) => string | undefined;
  onMark: (entry: LogEntry, mark: LogWatchPatternMark | null) => void;
  // Opens the service's log; undefined while no log window can open.
  onViewLogs: ((service: LogWatchService) => void) | undefined;
};

type LogEntryDialogProps = BodyProps & {
  // The entry that shows, as it was when it was opened; none closes the dialog.
  opened: LogEntry | undefined;
  onClose: () => void;
};

export function LogEntryDialog({ opened, onClose, ...body }: LogEntryDialogProps) {
  // The last entry shown, so the dialog keeps its content through its close animation.
  const [last, setLast] = useState(opened);
  if (opened && opened !== last) setLast(opened);
  return (
    <PanelDialog
      open={opened !== undefined}
      // It has no trigger, so it only ever asks to close.
      onOpenChange={onClose}
      className="w-180 flex-col bg-popover shadow-2xl sm:max-w-[calc(100%-2rem)]"
    >
      {last && <Body key={last.key} opened={last} {...body} />}
    </PanelDialog>
  );
}

function Body({ opened, entries, settled, marking, error, onMark, onViewLogs }: BodyProps & { opened: LogEntry }) {
  const { shown = opened, gone } = useHeldRow(
    entries.find((e) => e.key === opened.key),
    settled,
  );
  const { text, sample, warning, service, lastSeenAt } = shown;
  return (
    <>
      <div className="flex shrink-0 items-start gap-2 border-b py-3.5 pr-3 pl-5">
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-2">
            <DialogTitle
              className="truncate font-mono text-[15px] font-medium text-foreground"
              title={visibleTitle(text)}
            >
              <VisibleText text={text} />
            </DialogTitle>
            <Level warning={warning} />
          </div>
          <DialogDescription className="mt-0.5 truncate text-xs text-muted-foreground">
            <VisibleText text={serviceName(service)} />
            {' · last seen '}
            <Age timestamp={lastSeenAt} className="" /> ago
          </DialogDescription>
        </div>
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={!onViewLogs || !service.uid || gone}
          onClick={() => onViewLogs?.(service)}
        >
          View logs
        </Button>
        <DialogClose
          aria-label="Close"
          render={<Button type="button" variant="ghost" size="icon" className="size-8" />}
        >
          <X className="size-4" aria-hidden />
        </DialogClose>
      </div>
      <div className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto p-5">
        {gone ? (
          <p className="text-sm text-muted-foreground">This entry is no longer listed.</p>
        ) : (
          <>
            <MarkCard
              entry={shown}
              marking={marking(shown)}
              error={error(shown)}
              onMark={(mark) => onMark(shown, mark)}
            />
            <DetailCard title="Example">
              <Entry text={sample} />
            </DetailCard>
            {text !== sample && (
              <DetailCard title="What its entries share">
                <Entry text={text} />
              </DetailCard>
            )}
            <Details entry={shown} />
          </>
        )}
      </div>
    </>
  );
}

function Entry({ text }: { text: string }) {
  return (
    <p className="p-3 font-mono text-xs/4.5 wrap-anywhere whitespace-pre-wrap text-foreground">
      <VisibleText text={text} trailing="lines" />
    </p>
  );
}

function MarkCard({
  entry: { mark, suggestion },
  marking,
  error,
  onMark,
}: {
  entry: LogEntry;
  marking: boolean;
  error: string | undefined;
  onMark: (mark: LogWatchPatternMark | null) => void;
}) {
  return (
    <DetailCard title="Mark">
      <div className="flex flex-col gap-2 p-3 text-xs">
        {!mark && suggestion && (
          <p className="text-muted-foreground">
            The model suggests <span className="font-medium text-foreground">{MARK_LABEL[suggestion.mark]}</span>
            {suggestion.reason && (
              <>
                : <VisibleText text={suggestion.reason} />
              </>
            )}
          </p>
        )}
        <div className="flex gap-2">
          {(['Important', 'Unimportant'] as const).map((value) => (
            <Button
              key={value}
              type="button"
              size="sm"
              variant={mark === value ? 'default' : 'outline'}
              aria-pressed={mark === value}
              disabled={marking}
              onClick={() => onMark(mark === value ? null : value)}
            >
              {MARK_LABEL[value]}
            </Button>
          ))}
        </div>
        <p className="text-muted-foreground">
          An important entry opens an incident each time the service writes it. One that is not important never does.
        </p>
        {error && (
          <p role="alert" className="text-destructive">
            <VisibleText text={error} />
          </p>
        )}
      </div>
    </DetailCard>
  );
}

function Details({ entry: { service, count, firstSeenAt, lastSeenAt } }: { entry: LogEntry }) {
  return (
    <DetailCard title="Details">
      <dl className="flex flex-col gap-2 p-3">
        <DetailRow label={service.kind} title={visibleTitle(service.name)} className="font-mono text-primary">
          <VisibleText text={service.name} />
        </DetailRow>
        <DetailRow label="Namespace" title={visibleTitle(service.namespace)}>
          <VisibleText text={service.namespace} />
        </DetailRow>
        <DetailRow label="Count">{count.toLocaleString()}</DetailRow>
        <SeenRow label="First seen" timestamp={firstSeenAt} />
        <SeenRow label="Last seen" timestamp={lastSeenAt} />
      </dl>
    </DetailCard>
  );
}
