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

// The Settings dialog's Log watching tab: the services whose logs are read, what each was
// seen to write, with the user's mark and a model's suggestion, and the model that
// suggests. Only a press of the user marks. Every list draws its state watch.
import { Button } from '@kubetail/ui/elements/button';
import { useState } from 'react';
import type { SubmitEvent } from 'react';

import { AbsoluteTime } from '@/components/primitives/absolute-time';
import { Dialog } from '@/components/primitives/dialog';
import { ModelPicker } from '@/components/primitives/model-picker';
import { RelativeTime } from '@/components/primitives/relative-time';
import { VisibleText } from '@/components/primitives/visible-text';
import type { LogWatchPatternMark } from '@/gql/graphql';
import { useCachedObjectsOf } from '@/lib/cluster-cached-data-objects';
import { countLabel } from '@/lib/cluster-health';
import { displayName, useClusters } from '@/lib/clusters';
import type { Cluster } from '@/lib/clusters';
import { snapshotState } from '@/lib/graphql/use-folded-subscription';
import {
  type LogWatch,
  type LogWatchPattern,
  MARK_LABEL,
  MAX_LOG_WATCHES,
  MAX_SUGGESTIONS_PER_HOUR,
  useLogSuggestionModelSet,
  useLogSuggestions,
  useLogWatchAdd,
  useLogWatches,
  useLogWatchPatternMarkSet,
  useLogWatchPatterns,
  useLogWatchRemove,
  WATCHED_KINDS,
  type WatchedKind,
} from '@/lib/log-watches';
import { modelOf, NO_MODELS_TEXT, seedPick, useModels } from '@/lib/models';
import type { ModelPick } from '@/lib/models';
import { useSelectSettingsTab } from '@/lib/settings-tab';
import { useTimestampStyle } from '@/lib/timestamp-settings';
import { visibleTitle } from '@/lib/visible-text';

import { Field, Select } from './field';
import { Group, Intro } from './group';

export function LogWatchingSettings() {
  const { watches, phase } = useLogWatches();
  const { clusters } = useClusters();
  return (
    <>
      <Intro lede="While Kubetail is running, the tray included, it reads these services' logs. For its first day it learns which errors and warnings a service usually writes. After that a new kind, or far more errors than usual, opens an incident. What it learns and how you mark it stay on this computer.">
        {watches === undefined ? (
          snapshotState(phase) === 'failed' && (
            <p className="text-sm text-muted-foreground">The watched services could not be loaded.</p>
          )
        ) : (
          <>
            {watches.length > 0 && (
              <ul aria-label="Watched services" className="divide-y rounded-lg border">
                {watches.map((watch) => (
                  <WatchRow key={watch.id} watch={watch} cluster={clusters?.find((c) => c.id === watch.clusterID)} />
                ))}
              </ul>
            )}
            <AddService clusters={clusters ?? []} full={watches.length >= MAX_LOG_WATCHES} />
          </>
        )}
      </Intro>
      <Suggestions />
    </>
  );
}

function WatchRow({ watch, cluster }: { watch: LogWatch; cluster: Cluster | undefined }) {
  const { removing, errors, remove } = useLogWatchRemove();
  const [shown, setShown] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const service = `${watch.namespace}/${watch.name}`;
  const error = errors.get(watch.id);
  return (
    <li className="flex flex-col gap-3 px-4 py-3">
      <div className="flex items-center gap-2">
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span className="truncate text-sm text-popover-foreground">
            <VisibleText text={service} />
          </span>
          <span className="truncate text-xs text-muted-foreground">
            {watch.kind}
            {cluster && (
              <>
                {' · '}
                <VisibleText text={displayName(cluster)} />
              </>
            )}
          </span>
          <WatchState watch={watch} />
        </div>
        <Button
          type="button"
          variant="outline"
          size="sm"
          aria-expanded={shown}
          aria-label={`${shown ? 'Hide' : 'Show'} what ${visibleTitle(service)} writes`}
          onClick={() => setShown(!shown)}
        >
          {shown ? 'Hide entries' : 'Show entries'}
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          aria-label={`Stop watching ${visibleTitle(service)}`}
          // Local-Server ends the entries' watch as it stops: a list still drawn would report it.
          onClick={() => {
            setShown(false);
            setConfirming(true);
          }}
        >
          Stop
        </Button>
      </div>
      {shown && <Patterns watchID={watch.id} />}
      <Dialog
        open={confirming}
        onOpenChange={setConfirming}
        title={
          <>
            Stop watching <VisibleText text={service} />?
          </>
        }
        description="This deletes what its log taught, your marks included, and its incidents."
      >
        {error && (
          <p role="alert" className="text-xs text-destructive">
            <VisibleText text={error} />
          </p>
        )}
        <div className="flex justify-end gap-2">
          <Button variant="outline" onClick={() => setConfirming(false)}>
            Cancel
          </Button>
          <Button variant="destructive" disabled={removing.has(watch.id)} onClick={() => void remove(watch.id)}>
            Stop watching
          </Button>
        </div>
      </Dialog>
    </li>
  );
}

function WatchState({ watch }: { watch: LogWatch }) {
  const style = useTimestampStyle();
  const counts = `${countLabel(watch.patternCount, 'kind')} of entries, ${watch.unmarkedCount} not marked`;
  return (
    <span className="text-xs text-muted-foreground">
      {watch.trouble ? (
        <span className="text-destructive">
          Not read now: <VisibleText text={watch.trouble} />
        </span>
      ) : (
        watch.learning && (
          <>
            Learning until <AbsoluteTime timestamp={watch.learnUntil} style={style} />
          </>
        )
      )}
      {(watch.trouble || watch.learning) && ' · '}
      {counts}
    </span>
  );
}

// Which patterns the list shows: those with no mark, with one of them, or all.
type Filter = 'unmarked' | LogWatchPatternMark | 'all';

const FILTERS: { value: Filter; label: string }[] = [
  { value: 'unmarked', label: 'Not marked' },
  { value: 'Important', label: MARK_LABEL.Important },
  { value: 'Unimportant', label: MARK_LABEL.Unimportant },
  { value: 'all', label: 'All' },
];

// How many more patterns each press of Show more draws.
const PAGE = 20;

function Patterns({ watchID }: { watchID: string }) {
  const { patterns, phase } = useLogWatchPatterns(watchID);
  const marks = useLogWatchPatternMarkSet(watchID);
  const [filter, setFilter] = useState<Filter>('unmarked');
  const [limit, setLimit] = useState(PAGE);
  if (patterns === undefined) {
    const text = snapshotState(phase) === 'failed' ? 'The entries could not be loaded.' : 'Loading…';
    return <p className="text-xs text-muted-foreground">{text}</p>;
  }
  const held = patterns.filter((p) => filter === 'all' || (filter === 'unmarked' ? !p.mark : p.mark === filter));
  return (
    <div className="flex flex-col gap-2">
      <Field label="Show">
        {(id) => (
          <Select
            id={id}
            className="h-8 w-40 text-xs"
            options={FILTERS}
            value={filter}
            onChange={(next) => {
              setFilter(next);
              setLimit(PAGE);
            }}
          />
        )}
      </Field>
      {held.length === 0 ? (
        <p className="text-xs text-muted-foreground">
          {patterns.length === 0 ? 'No errors or warnings so far.' : 'None of its entries.'}
        </p>
      ) : (
        <ul aria-label="Kinds of entries" className="divide-y rounded-md border">
          {held.slice(0, limit).map((p) => (
            <PatternRow
              key={p.id}
              pattern={p}
              busy={marks.marking(p.id)}
              error={marks.error(p.id)}
              onMark={(mark) => void marks.mark(p.id, mark)}
            />
          ))}
        </ul>
      )}
      {held.length > limit && (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="self-start"
          onClick={() => setLimit(limit + PAGE)}
        >{`Show more (${held.length - limit})`}</Button>
      )}
    </div>
  );
}

function PatternRow({
  pattern: { text, sample, warning, count, lastSeenAt, mark, suggestion },
  busy,
  error,
  onMark,
}: {
  pattern: LogWatchPattern;
  busy: boolean;
  error: string | undefined;
  onMark: (mark: LogWatchPatternMark | null) => void;
}) {
  return (
    <li className="flex flex-col gap-1.5 px-3 py-2 text-xs">
      <span className="text-muted-foreground">
        {warning ? 'Warning' : 'Error'} · {count.toLocaleString()} {count === 1 ? 'entry' : 'entries'} · last{' '}
        <RelativeTime ms={Date.parse(lastSeenAt)} />
      </span>
      <p className="font-mono wrap-anywhere whitespace-pre-wrap">
        <VisibleText text={text} />
      </p>
      {sample !== text && (
        <details>
          <summary className="cursor-default text-muted-foreground">Example</summary>
          <p className="mt-1 font-mono wrap-anywhere whitespace-pre-wrap text-muted-foreground">
            <VisibleText text={sample} />
          </p>
        </details>
      )}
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
            disabled={busy}
            onClick={() => onMark(mark === value ? null : value)}
          >
            {MARK_LABEL[value]}
          </Button>
        ))}
      </div>
      {error && (
        <p role="alert" className="text-destructive">
          <VisibleText text={error} />
        </p>
      )}
    </li>
  );
}

const KIND_OPTIONS = WATCHED_KINDS.map(({ kind }) => ({ value: kind, label: kind }));

// A service is picked from what the cluster's cache lists, so a mistyped one is never
// watched. No namespace or name holds a slash.
function AddService({ clusters, full }: { clusters: Cluster[]; full: boolean }) {
  const { adding, error, add } = useLogWatchAdd();
  const [pickedCluster, setPickedCluster] = useState<string>();
  const [kind, setKind] = useState<WatchedKind>('Deployment');
  const [pickedService, setPickedService] = useState('');
  const cluster = clusters.find((c) => c.id === pickedCluster) ?? clusters[0];
  const cacheID = cluster?.activeCache?.id;
  const { gvr } = WATCHED_KINDS.find((k) => k.kind === kind)!;
  const { objects, phase } = useCachedObjectsOf({ clusterID: cluster?.id, cacheID }, gvr, { unshared: true });
  const services = objects.map((o) => `${o.namespace}/${o.name}`);
  const service = services.includes(pickedService) ? pickedService : '';

  if (!cluster) return <p className="text-sm text-muted-foreground">No clusters to watch.</p>;
  const submit = (e: SubmitEvent<HTMLFormElement>) => {
    e.preventDefault();
    const [namespace, name] = service.split('/');
    void add({ clusterID: cluster.id, kind, namespace, name });
  };
  let note: string | null = null;
  if (full) note = `At most ${MAX_LOG_WATCHES} services are watched. Stop one to add another.`;
  else if (!cacheID) note = 'Kubetail holds no list of this cluster’s services. Turn its sync on in Clusters.';
  else if (snapshotState(phase) === 'failed') note = 'This cluster’s services could not be loaded.';
  else if (snapshotState(phase) === 'held' && services.length === 0) note = `This cluster has no ${kind}.`;
  return (
    <form aria-label="Add a service" className="flex flex-col gap-2 rounded-lg border px-4 py-3" onSubmit={submit}>
      <div className="grid grid-cols-[1fr_auto_2fr_auto] items-end gap-2">
        <Field label="Cluster">
          {(id) => (
            <Select
              id={id}
              className="min-w-0"
              options={clusters.map((c) => ({ value: c.id, label: displayName(c) }))}
              value={cluster.id}
              onChange={setPickedCluster}
            />
          )}
        </Field>
        <Field label="Kind">{(id) => <Select id={id} options={KIND_OPTIONS} value={kind} onChange={setKind} />}</Field>
        <Field label="Service">
          {(id) => (
            <Select
              id={id}
              className="min-w-0"
              options={[{ value: '', label: 'Pick a service' }, ...services.map((s) => ({ value: s, label: s }))]}
              value={service}
              disabled={services.length === 0}
              onChange={setPickedService}
            />
          )}
        </Field>
        <Button type="submit" disabled={!service || full || adding}>
          Watch
        </Button>
      </div>
      {note && <p className="text-xs text-muted-foreground">{note}</p>}
      {error && (
        <p role="alert" className="text-xs text-destructive">
          <VisibleText text={error} />
        </p>
      )}
    </form>
  );
}

// The model that suggests marks. It is off until the user turns it on, since the model's
// provider then reads the entries. While on, a pick writes the setting at once.
function Suggestions() {
  const { suggestions, live } = useLogSuggestions();
  const { models, snapshotComplete } = useModels();
  const { sending, error, pick: write } = useLogSuggestionModelSet();
  const selectTab = useSelectSettingsTab();
  const [chosen, setChosen] = useState<ModelPick>();
  if (!suggestions) return null;

  const { model, trouble } = suggestions;
  const pick = model
    ? { model: { providerID: model.providerID, id: model.modelID }, effort: model.effort ?? '' }
    : (chosen ?? seedPick(models));
  return (
    <Group
      title="Suggested marks"
      lede={`A model reads one example of each new kind of entry, with the marks you gave, and suggests one. It marks nothing itself. The entries go to the model's provider, with the secrets Kubetail recognizes blanked. At most ${MAX_SUGGESTIONS_PER_HOUR} questions an hour.`}
    >
      <div className="flex flex-wrap items-center gap-2">
        {pick && (
          <ModelPicker
            models={models}
            pick={pick}
            picked={modelOf(models, pick.model)}
            onPick={(next) => (model ? void write(next) : setChosen(next))}
            onManageProviders={() => selectTab('Providers')}
          />
        )}
        {model ? (
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={sending || !live}
            onClick={() => void write(null)}
          >
            Turn off
          </Button>
        ) : (
          <Button type="button" size="sm" disabled={sending || !live || !pick} onClick={() => pick && void write(pick)}>
            Suggest marks
          </Button>
        )}
      </div>
      {!pick && snapshotComplete && <p className="text-xs text-muted-foreground">{NO_MODELS_TEXT}</p>}
      {trouble && (
        <p className="text-xs text-muted-foreground">
          <VisibleText text={trouble} />
        </p>
      )}
      {error && (
        <p role="alert" className="text-xs text-destructive">
          <VisibleText text={error} />
        </p>
      )}
    </Group>
  );
}
