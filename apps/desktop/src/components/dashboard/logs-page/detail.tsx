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

// An open entry in full, in the column beside the list: the mark the user gives it, with a
// model's suggestion, an example as it was written, and where it comes from.
import { Button } from '@kubetail/ui/elements/button';

import { Age } from '@/components/dashboard/age';
import { DetailCard } from '@/components/dashboard/detail-card';
import { DetailPane } from '@/components/dashboard/detail-pane';
import { DetailRow } from '@/components/dashboard/detail-row';
import { SeenRow } from '@/components/dashboard/seen-row';
import { VisibleText } from '@/components/primitives/visible-text';
import type { LogWatchPatternMark } from '@/gql/graphql';
import { useHeldRow } from '@/lib/graphql/use-held-row';
import { MARK_LABEL } from '@/lib/log-watch';
import type { LogEntry, LogWatchService } from '@/lib/log-watch';
import { visibleTitle } from '@/lib/visible-text';

import { Level, serviceName } from './columns';

type LogEntryDetailProps = {
  // The open entry as the rows hold it now: absent once it is gone, or while a reconnect
  // masks the rows.
  entry: LogEntry | undefined;
  // The rows are all there are: an absent entry is gone.
  settled: boolean;
  marking: boolean;
  error: string | undefined;
  onMark: (entry: LogEntry, mark: LogWatchPatternMark | null) => void;
  // Opens the service's log; undefined while no log window can open.
  onViewLogs: ((service: LogWatchService) => void) | undefined;
  onClose: () => void;
  className?: string;
};

// The caller keys the detail on the open entry, so what it holds is that entry's.
export function LogEntryDetail({
  entry,
  settled,
  marking,
  error,
  onMark,
  onViewLogs,
  onClose,
  className,
}: LogEntryDetailProps) {
  const { shown, gone } = useHeldRow(entry, settled);
  return (
    <DetailPane
      label="Log entry"
      title={shown && <Title entry={shown} />}
      actions={
        shown && (
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={!onViewLogs || !shown.service.uid}
            onClick={() => onViewLogs?.(shown.service)}
          >
            View logs
          </Button>
        )
      }
      closeLabel="Close entry"
      note={gone ? 'This entry is no longer listed.' : undefined}
      onClose={onClose}
      className={className}
    >
      {shown && !gone && (
        <>
          <MarkCard entry={shown} marking={marking} error={error} onMark={(mark) => onMark(shown, mark)} />
          <DetailCard title="Example">
            <Entry text={shown.sample} />
          </DetailCard>
          {shown.text !== shown.sample && (
            <DetailCard title="What its entries share">
              <Entry text={shown.text} />
            </DetailCard>
          )}
          <Details entry={shown} />
        </>
      )}
    </DetailPane>
  );
}

function Title({ entry: { text, warning, service, lastSeenAt } }: { entry: LogEntry }) {
  return (
    <>
      <div className="flex min-w-0 items-center gap-2">
        <h2 className="truncate font-mono text-base/5.5 font-medium text-foreground" title={visibleTitle(text)}>
          <VisibleText text={text} />
        </h2>
        <Level warning={warning} />
      </div>
      <p className="mt-0.5 truncate text-xs/4.5 text-muted-foreground">
        <VisibleText text={serviceName(service)} />
        {' · last seen '}
        <Age timestamp={lastSeenAt} className="" /> ago
      </p>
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
