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

// The line over the entries: the button that pauses the reading or resumes it, beside what
// it acts on, how many of the cluster's services are read and learnt, and why others are not.
import { Button } from '@kubetail/ui/elements/button';

import { AbsoluteTime } from '@/components/primitives/absolute-time';
import { VisibleText } from '@/components/primitives/visible-text';
import { countLabel } from '@/lib/cluster-health';
import type { LogWatchService, LogWatchState } from '@/lib/log-watch';
import { useTimestampStyle } from '@/lib/timestamp-settings';

import { serviceName } from './columns';

type StatusProps = {
  state: LogWatchState;
  sending: boolean;
  error: string | null;
  onReading: (reading: boolean) => void;
};

export function LogsStatus({ state, sending, error, onReading }: StatusProps) {
  const reading = state.reading === true;
  return (
    <div className="mb-3 flex items-start gap-3">
      <Button type="button" variant="outline" size="sm" disabled={sending} onClick={() => onReading(!reading)}>
        {reading ? 'Pause reading' : 'Resume reading'}
      </Button>
      <div className="flex min-h-8 min-w-0 flex-1 flex-col justify-center gap-0.5 text-xs text-muted-foreground">
        {reading ? (
          <Reading state={state} />
        ) : (
          <p>Kubetail is not reading this cluster&apos;s logs. What they taught it is kept.</p>
        )}
        {error && (
          <p role="alert" className="text-destructive">
            <VisibleText text={error} />
          </p>
        )}
      </div>
    </div>
  );
}

function Reading({ state: { trouble, services, skippedCount } }: { state: LogWatchState }) {
  const style = useTimestampStyle();
  if (trouble) {
    return (
      <p className="text-destructive">
        Not read now: <VisibleText text={trouble} />
      </p>
    );
  }
  const present = services.filter((s) => !s.gone);
  const read = present.filter((s) => !s.trouble);
  const learning = read.filter((s) => s.learning);
  const until = learning.map((s) => s.learnUntil).toSorted((a, b) => Date.parse(b) - Date.parse(a))[0];
  return (
    <>
      <p>
        Reading the logs of {read.length === present.length ? '' : `${read.length} of `}
        {countLabel(present.length, 'service')}, also while this page is closed.
      </p>
      {until !== undefined && (
        <p>
          Learning what {learningWho(learning.length, read.length)} until{' '}
          <AbsoluteTime timestamp={until} style={style} />. Until then only an entry marked Important opens an incident.
        </p>
      )}
      {skippedCount > 0 && (
        <p>{countLabel(skippedCount, 'more service')} not read: this is the most Kubetail reads in one cluster.</p>
      )}
      {[...byTrouble(present)].map(([why, those]) => (
        <p key={why}>
          Not read now: {those.length > NAMED ? countLabel(those.length, 'service') : <Names services={those} />}
          {' ('}
          <VisibleText text={why} />)
        </p>
      ))}
    </>
  );
}

function learningWho(learning: number, read: number): string {
  if (learning === 1) return '1 service usually writes';
  return `${learning === read ? 'they' : countLabel(learning, 'service')} usually write`;
}

// The most services a line names.
const NAMED = 3;

function Names({ services }: { services: LogWatchService[] }) {
  return <VisibleText text={services.map(serviceName).join(', ')} />;
}

// The services that are not read, by why.
function byTrouble(services: LogWatchService[]): Map<string, LogWatchService[]> {
  const out = new Map<string, LogWatchService[]>();
  for (const s of services) {
    if (s.trouble) out.set(s.trouble, [...(out.get(s.trouble) ?? []), s]);
  }
  return out;
}
