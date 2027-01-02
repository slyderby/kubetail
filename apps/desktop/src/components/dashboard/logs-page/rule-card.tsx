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
// What the user says of an entry: how much one alone matters, and how its importance rises
// with how often it comes. A model's suggestion fills the card in and saves nothing.
import { Button } from '@kubetail/ui/elements/button';
import { X } from 'lucide-react';
import { useState } from 'react';
import type { ReactNode } from 'react';

import { Age } from '@/components/dashboard/age';
import { DetailCard } from '@/components/dashboard/detail-card';
import { Select } from '@/components/primitives/field';
import { StatusPill } from '@/components/primitives/status-pill';
import { Input } from '@/components/primitives/text-entry';
import { VisibleText } from '@/components/primitives/visible-text';
import type { LogWatchRuleInput } from '@/gql/graphql';
import { IMPORTANCES, IMPORTANCE_TONE, MARK_LABEL, useLogRulePreview } from '@/lib/log-watch';
import type { LogEntry } from '@/lib/log-watch';

import { serviceName } from './columns';
import { EMPTY_DRAFT, STARTING_STEPS, draftOf, draftStep, inputOf, says, withStep } from './rule-draft';
import type { Draft, DraftStep, Unit } from './rule-draft';
import { RulePreview } from './rule-preview';

const SELECT = 'h-8 min-w-0 max-w-full px-2 text-xs';
const NUMBER = 'h-8 w-16 px-2 text-xs tabular-nums';

type RuleCardProps = {
  entry: LogEntry;
  // The cluster's entries, whose rules this one can take.
  entries: readonly LogEntry[];
  saving: boolean;
  error: string | undefined;
  onSave: (rule: LogWatchRuleInput | null) => void;
};

export function RuleCard({ entry, entries, saving, error, onSave }: RuleCardProps) {
  // What the user changed, from the first change on.
  const [edited, setEdited] = useState<Draft>();
  const draft = edited ?? draftOf(entry.rule);
  const change = (over: Partial<Draft>) => setEdited({ ...draft, ...over });
  const input = inputOf(draft);
  const stepped = draft.steps.length > 0;
  const fields = [...new Set([...entry.fields, draft.countBy])].filter(Boolean);
  const { preview, settled, error: previewError } = useLogRulePreview(entry, (stepped && input) || undefined);

  // Steps nobody has changed yet take the log's own numbers as they come.
  const usual = settled ? preview?.usualSteps.map(draftStep) : undefined;
  if (usual && draft.steps === STARTING_STEPS) change({ steps: usual });

  const addSteps = () => change({ steps: STARTING_STEPS, mark: draft.mark || 'Unimportant' });
  const setStep = (at: number, over: Partial<DraftStep>) =>
    change({ steps: draft.steps.map((s, i) => (i === at ? { ...s, ...over } : s)) });

  return (
    <DetailCard title="Importance">
      <div className="flex flex-col gap-3 p-3 text-xs">
        <Risen entry={entry} />
        {!entry.rule && entry.suggestion && (
          <div className="flex items-center justify-between gap-3">
            <p className="text-muted-foreground">
              The model suggests{' '}
              <span className="font-medium text-foreground">
                <VisibleText text={suggested(entry.suggestion)} />
              </span>
              {entry.suggestion.reason && (
                <>
                  : <VisibleText text={entry.suggestion.reason} />
                </>
              )}
            </p>
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={() => {
                const { mark, repeats, countBy } = entry.suggestion!;
                setEdited({ ...EMPTY_DRAFT, mark, steps: repeats ? STARTING_STEPS : [], countBy: countBy ?? '' });
              }}
            >
              Fill in
            </Button>
          </div>
        )}
        <Row label="On its own">
          <Select
            aria-label="On its own"
            className={SELECT}
            options={[
              { value: '', label: 'As Kubetail learnt' },
              { value: 'Unimportant', label: MARK_LABEL.Unimportant },
              { value: 'Important', label: MARK_LABEL.Important },
            ]}
            value={draft.mark}
            // An important entry has no step left to rise.
            onChange={(mark) => change(mark === 'Important' ? { mark, steps: [] } : { mark })}
          />
          <p className="mt-1 text-muted-foreground">{markNote(draft, entry)}</p>
        </Row>
        {draft.mark !== 'Important' && (
          <Row label="When it repeats">
            <div className="flex flex-col gap-2">
              {draft.steps.map((step, i) => (
                <Step
                  key={step.importance}
                  step={step}
                  onChange={(over) => setStep(i, over)}
                  onRemove={() => change({ steps: draft.steps.filter((s) => s !== step) })}
                />
              ))}
              <div className="flex flex-wrap items-center gap-2">
                {!stepped && (
                  <Button type="button" size="sm" variant="outline" onClick={addSteps}>
                    Add steps
                  </Button>
                )}
                {stepped && draft.steps.length < IMPORTANCES.length && (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => change({ steps: withStep(draft.steps) })}
                  >
                    Add a step
                  </Button>
                )}
                {stepped && (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    disabled={!usual}
                    onClick={() => change({ steps: usual! })}
                  >
                    Numbers from the usual
                  </Button>
                )}
                <CopyFrom entry={entry} entries={entries} onCopy={change} />
              </div>
              {stepped && (
                <p className="text-muted-foreground">
                  Suspicious is only shown here. Warning opens an incident, and Important makes it critical.
                </p>
              )}
            </div>
          </Row>
        )}
        {stepped && fields.length > 0 && (
          <Row label="Count">
            <Select
              aria-label="Count"
              className={SELECT}
              options={[
                { value: '', label: 'All entries together' },
                ...fields.map((field) => ({ value: field, label: `Separately for each ${field}` })),
              ]}
              value={draft.countBy}
              onChange={(countBy) => change({ countBy })}
            />
          </Row>
        )}
        {input !== null && (
          <Row label="Applies to">
            <Select
              aria-label="Applies to"
              className={SELECT}
              options={[
                { value: 'one', label: 'This service' },
                { value: 'every', label: 'Every service that writes it' },
              ]}
              value={draft.shared ? 'every' : 'one'}
              onChange={(to) => change({ shared: to === 'every' })}
            />
          </Row>
        )}
        {stepped && <RulePreview preview={preview} error={previewError} countBy={draft.countBy} />}
        {input === undefined && (
          <p role="alert" className="text-destructive">
            A step takes 1 to 10,000 entries in 1 second to 24 hours.
          </p>
        )}
        {error && (
          <p role="alert" className="text-destructive">
            <VisibleText text={error} />
          </p>
        )}
        <div className="flex gap-2">
          <Button
            type="button"
            size="sm"
            disabled={saving || input === undefined || says(draft, entry.rule)}
            onClick={() => onSave(input!)}
          >
            Save
          </Button>
          {entry.rule && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="ml-auto"
              disabled={saving}
              onClick={() => {
                setEdited(EMPTY_DRAFT);
                onSave(null);
              }}
            >
              Remove rule
            </Button>
          )}
        </div>
      </div>
    </DetailCard>
  );
}

// What a model suggests, as the middle of a sentence.
function suggested({ mark, repeats, countBy }: NonNullable<LogEntry['suggestion']>): string {
  if (!repeats) return MARK_LABEL[mark].toLowerCase();
  return countBy ? `steps for each ${countBy}` : 'steps';
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex gap-3">
      <span className="w-28 shrink-0 pt-2 text-muted-foreground">{label}</span>
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  );
}

// What one entry does by itself.
function markNote({ mark }: Draft, { level }: LogEntry): string {
  if (mark === 'Important') return 'Each one opens a critical incident.';
  if (mark === 'Unimportant') return 'One alone opens no incident.';
  if (level === 'Other') return 'It is below a warning, so one alone opens no incident.';
  return 'It opens an incident when it is new to the service, or part of a burst.';
}

const UNIT_OPTIONS: { value: Unit; label: string }[] = [
  { value: 'seconds', label: 'seconds' },
  { value: 'minutes', label: 'minutes' },
  { value: 'hours', label: 'hours' },
];

function Step({
  step: { importance, count, time, unit },
  onChange,
  onRemove,
}: {
  step: DraftStep;
  onChange: (over: Partial<DraftStep>) => void;
  onRemove: () => void;
}) {
  return (
    <div role="group" aria-label={importance} className="flex items-center gap-2">
      <Input
        aria-label="Entries"
        inputMode="numeric"
        className={NUMBER}
        value={count}
        onChange={(e) => onChange({ count: e.target.value })}
      />
      <span className="text-muted-foreground">times in</span>
      <Input
        aria-label="Time"
        inputMode="numeric"
        className={NUMBER}
        value={time}
        onChange={(e) => onChange({ time: e.target.value })}
      />
      <Select
        aria-label="Unit"
        className={SELECT}
        options={UNIT_OPTIONS}
        value={unit}
        onChange={(next) => onChange({ unit: next })}
      />
      <span className="text-muted-foreground">becomes</span>
      <span className="w-24">
        <StatusPill label={importance} tone={IMPORTANCE_TONE[importance]} />
      </span>
      <Button
        type="button"
        variant="ghost"
        size="icon"
        className="size-7"
        aria-label={`Remove the ${importance} step`}
        onClick={onRemove}
      >
        <X className="size-3.5" aria-hidden />
      </Button>
    </div>
  );
}

// Takes another entry's steps, and its field where this entry has it too.
function CopyFrom({
  entry,
  entries,
  onCopy,
}: {
  entry: LogEntry;
  entries: readonly LogEntry[];
  onCopy: (over: Partial<Draft>) => void;
}) {
  const others = entries.filter((e) => e.key !== entry.key && e.rule && e.rule.steps.length > 0);
  if (others.length === 0) return null;
  return (
    <Select
      aria-label="Copy from another rule"
      className={SELECT}
      options={[
        { value: '', label: 'Copy from another rule' },
        ...others.map((e) => ({ value: e.key, label: `${e.text} · ${serviceName(e.service)}` })),
      ]}
      value=""
      onChange={(key) => {
        const { mark, steps, countBy } = draftOf(others.find((e) => e.key === key)?.rule);
        onCopy({ mark, steps, countBy: entry.fields.includes(countBy) ? countBy : '' });
      }}
    />
  );
}

// The step the entry is at now, or the last it came to.
function Risen({ entry: { now, reached, rule } }: { entry: LogEntry }) {
  const reach = now ?? reached;
  if (!reach) return null;
  return (
    <p className="flex flex-wrap items-center gap-x-1.5 gap-y-1">
      {now ? 'Now' : 'It came to'}
      <StatusPill label={reach.importance} tone={IMPORTANCE_TONE[reach.importance]} />
      <span className="text-muted-foreground">
        {reach.count.toLocaleString()} {reach.count === 1 ? 'entry' : 'entries'}
        {rule?.countBy && (
          <>
            {' for '}
            <VisibleText text={`${rule.countBy} ${reach.value || '(none)'}`} />
          </>
        )}
        {', '}
        <Age timestamp={reach.at} className="" /> ago
      </span>
    </p>
  );
}
