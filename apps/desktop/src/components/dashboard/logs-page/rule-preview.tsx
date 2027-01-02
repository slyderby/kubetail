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
// What a rule would have found in the last day of an entry's log: a bar for each quarter of an
// hour in the colour of the step it came to, and how many times the entry would have risen.
import { Spinner } from '@kubetail/ui/elements/spinner';
import { cn } from '@kubetail/ui/lib/utils';

import { AbsoluteTime } from '@/components/primitives/absolute-time';
import { StatusPill } from '@/components/primitives/status-pill';
import { VisibleText } from '@/components/primitives/visible-text';
import type { LogWatchImportance } from '@/gql/graphql';
import { IMPORTANCE_TONE } from '@/lib/log-watch';
import type { LogRulePreview } from '@/lib/log-watch';
import { useTimestampStyle } from '@/lib/timestamp-settings';

const DAY_MS = 86_400_000;

const BAR: Record<LogWatchImportance, string> = {
  Suspicious: 'bg-muted-foreground',
  Warning: 'bg-warning',
  Important: 'bg-destructive',
};

type RulePreviewProps = {
  preview: LogRulePreview | undefined;
  error: string | null;
  // The field each value of which is counted on its own, '' for all together.
  countBy: string;
};

export function RulePreview({ preview, error, countBy }: RulePreviewProps) {
  const style = useTimestampStyle();
  if (error) {
    return (
      <p role="alert" className="text-destructive">
        The log could not be read: <VisibleText text={error} />
      </p>
    );
  }
  if (!preview) {
    return (
      <p className="flex items-center gap-2 text-muted-foreground">
        <Spinner size="sm" />
        Reading the last day of the log…
      </p>
    );
  }
  const { from, to, bars, last, usualPerMinute } = preview;
  const most = Math.max(1, ...bars.map((b) => b.count));
  const stretches = bars.map((bar, i) => ({ ...bar, start: (i * DAY_MS) / bars.length }));
  const whole = Date.parse(to) - Date.parse(from) >= DAY_MS;
  const risen: [LogWatchImportance, number][] = [
    ['Suspicious', preview.suspiciousCount],
    ['Warning', preview.warningCount],
    ['Important', preview.importantCount],
  ];
  return (
    <div className="flex flex-col gap-2 rounded-md border p-3">
      <div className="flex justify-between gap-4">
        <span>
          {whole ? 'This rule over the last 24 hours' : 'This rule since '}
          {!whole && <AbsoluteTime timestamp={from} style={style} />}
        </span>
        <span className="text-muted-foreground">
          usually at most {usualPerMinute.toLocaleString()} in a minute
          {countBy && (
            <>
              {' for one '}
              <VisibleText text={countBy} />
            </>
          )}
        </span>
      </div>
      <div
        role="img"
        aria-label={`Entries over the day, at most ${most.toLocaleString()} in a quarter of an hour`}
        className="flex h-12 items-end gap-px border-b"
      >
        {stretches.map(({ start, count, importance }) => (
          <div
            key={start}
            title={count > 0 ? `${count.toLocaleString()} ${count === 1 ? 'entry' : 'entries'}` : undefined}
            className={cn('min-w-0 flex-1 rounded-t-xs', importance ? BAR[importance] : 'bg-muted-foreground/30')}
            style={{ height: count > 0 ? `${Math.max(8, (100 * count) / most)}%` : 0 }}
          />
        ))}
      </div>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1">
        {risen.map(([importance, times]) => (
          <span key={importance} className="flex items-center gap-1.5 tabular-nums">
            <StatusPill label={importance} tone={IMPORTANCE_TONE[importance]} />
            {times.toLocaleString()}
          </span>
        ))}
        <span className="ml-auto text-muted-foreground">
          {last ? (
            <>
              last <AbsoluteTime timestamp={last.at} style={style} />
            </>
          ) : (
            'it would not have risen'
          )}
        </span>
      </div>
    </div>
  );
}
