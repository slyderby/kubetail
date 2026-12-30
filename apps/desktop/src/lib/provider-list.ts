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

// Every model provider the app lists, each with where its credentials can come
// from and whether it is set up: Settings' Providers tab and onboarding's *All
// providers* read the same list.
import { CHATGPT_ID, GOOGLE_ID, OPENROUTER_ID } from '@/lib/connectors';
import { type Catalog, providersOf } from '@/lib/models';
import type { ModelProviderCredentialState } from '@/lib/provider-credentials';

/** Where a provider's credentials can come from. */
export type CredentialSource =
  | 'environment'
  | 'aws-connector'
  | 'access-key'
  | 'google-connector'
  | 'azure-connector'
  | 'chatgpt-connector'
  | 'openrouter-connector'
  | 'api-key'
  | 'host'
  | 'endpoint';

/** Whether a source is a connector's sign-in. */
export function isConnector(source: CredentialSource): boolean {
  return source.endsWith('-connector');
}

export type Provider = {
  id: string;
  label: string;
  sources: CredentialSource[];
  /** The provider's credential, from the state watch. */
  credential?: ModelProviderCredentialState;
  /** What a provider with no key lacks until it is set up. */
  missing?: string;
  /** Whether the catalog lists a model of it. */
  served: boolean;
  /** Checking until the launch has read the keyring. A disabled provider serves no models. */
  status: 'set-up' | 'not-set-up' | 'checking' | 'disabled';
};

type Entry = Omit<Provider, 'status' | 'served'>;

// Placeholder: Bedrock and Foundry await the LLM rebuild.
const PROVIDERS: Entry[] = [
  { id: 'bedrock', label: 'Amazon Bedrock', sources: ['aws-connector', 'access-key'], missing: 'Needs credentials' },
  { id: 'foundry', label: 'Microsoft Foundry', sources: ['azure-connector', 'api-key'], missing: 'Needs credentials' },
];

// The connector that signs a provider's own endpoint, by id.
const CONNECTORS: Record<string, CredentialSource> = {
  [CHATGPT_ID]: 'chatgpt-connector',
  [GOOGLE_ID]: 'google-connector',
  [OPENROUTER_ID]: 'openrouter-connector',
};

/**
 * Every provider, by name: those from the state watch, then the placeholders, set
 * up while the catalog serves them, then any other provider the catalog serves,
 * with no sources.
 */
export function providersFrom(models: Catalog['models'], credentials: ModelProviderCredentialState[]): Provider[] {
  const served = providersOf(models);
  const isServed = (id: string) => served.some((s) => s.id === id);
  const reported = credentials.map((c): Provider => ({
    id: c.id,
    label: c.label,
    sources: sourcesOf(c),
    credential: c,
    served: isServed(c.id),
    status: statusOf(c),
  }));
  const others = PROVIDERS.map((p): Provider => ({
    ...p,
    served: isServed(p.id),
    status: isServed(p.id) ? 'set-up' : 'not-set-up',
  }));
  const known = new Set([...reported, ...others].map((p) => p.id));
  const unknown = served
    .filter((s) => !known.has(s.id))
    .map(({ id, label }): Provider => ({ id, label, sources: [], served: true, status: 'set-up' }));
  return [...reported, ...others, ...unknown].toSorted((a, b) => a.label.localeCompare(b.label));
}

/**
 * A provider with a host takes no credential: its one source is the host. One
 * at the user's endpoint takes its address and its key in one form.
 */
export function sourcesOf(c: ModelProviderCredentialState): CredentialSource[] {
  if (c.host !== null) return ['host'];
  if (c.takesEndpoint) return ['endpoint'];
  const keys: CredentialSource[] = c.keyVariable === null ? [] : ['environment', 'api-key'];
  const connector = CONNECTORS[c.id];
  return connector ? [...keys, connector] : keys;
}

/** A provider with a host needs no credential, so on is set up; one at the user's endpoint needs its address alone. */
export function statusOf({
  source,
  enabled,
  host,
  takesEndpoint,
  endpoint,
}: ModelProviderCredentialState): Provider['status'] {
  if (source === 'Restoring') return 'checking';
  if (!enabled) return 'disabled';
  if (host !== null) return 'set-up';
  if (takesEndpoint) return endpoint ? 'set-up' : 'not-set-up';
  return source === 'None' ? 'not-set-up' : 'set-up';
}
