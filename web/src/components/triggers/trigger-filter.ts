/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Shared filter-query helpers for the Project Triggers Events (`trigger_events`)
 * and History (`trigger_fires`) tabs.
 *
 * Schemas are canonically registered in `pkg/filterquery/schemas/triggers.go`
 * and exported to `web/src/shared/filter-query/schemas.generated.json`.
 */

import {
  getViewSchema,
  knownKeysFor,
  match,
  parse as parseFilterQuery,
  validate as validateFilterQuery,
  type FilterRow,
  type Query,
  type Term,
  type ValueSuggestion,
  type ValueSuggestionProvider,
  type ViewSchema,
} from '../../shared/filter-query/index.js';
import { getRegisteredSourceKinds } from './source-extensions.js';
import type {
  TriggerDefinition,
  TriggerEventSummary,
  TriggerFire,
  WebhookEndpoint,
} from './types.js';

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const SINCE_HOURS: Readonly<Record<string, number>> = {
  '1h': 1,
  '24h': 24,
  '7d': 168,
};

const SINCE_WINDOWS = ['1h', '24h', '7d'] as const;

export const TRIGGER_EVENTS_FILTER_SCHEMA: ViewSchema = getViewSchema('trigger_events') ?? {
  view: 'trigger_events',
  keys: [],
  textHelp: '',
};

export const TRIGGER_FIRES_FILTER_SCHEMA: ViewSchema = getViewSchema('trigger_fires') ?? {
  view: 'trigger_fires',
  keys: [],
  textHelp: '',
};

export function sinceValueToMs(val: string): number | null {
  const hours = SINCE_HOURS[val.toLowerCase()];
  return hours ? hours * 3600 * 1000 : null;
}

export function sinceValueToIso(val: string, nowMs = Date.now()): string {
  const ms = sinceValueToMs(val);
  if (!ms) return '';
  return new Date(nowMs - ms).toISOString();
}

/**
 * Returns the `since:` enum windows (`1h`, `24h`, `7d`) that contain `isoTimestamp`
 * relative to `nowMs`. Used by client-side `match()` evaluation.
 */
export function matchingSinceWindows(isoTimestamp: string, nowMs = Date.now()): string[] {
  const ts = Date.parse(isoTimestamp);
  if (!Number.isFinite(ts)) return [];
  const ageMs = nowMs - ts;
  const out: string[] = [];
  for (const w of SINCE_WINDOWS) {
    const windowMs = SINCE_HOURS[w] * 3600 * 1000;
    if (ageMs <= windowMs) {
      out.push(w);
    }
  }
  return out;
}

/**
 * Parse and validate a raw filter string against `schema`.
 * Returns the parsed `Query` when valid, or `null` on syntax/validation error.
 */
export function parseValidTriggerQuery(raw: string, schema: ViewSchema): Query | null {
  const parsed = parseFilterQuery(raw, knownKeysFor(schema));
  if (parsed.error || !parsed.query) return null;
  const validation = validateFilterQuery(parsed.query, schema, raw);
  if (validation.error) return null;
  return parsed.query;
}

/**
 * Returns the single positive value for `key` if and only if the query contains
 * exactly one term for `key`, it is not negated, and it has exactly one value.
 */
function singlePositiveValue(terms: readonly Term[], key: string): string | null {
  const lowerKey = key.toLowerCase();
  const matching = terms.filter((t) => t.key.toLowerCase() === lowerKey);
  if (matching.length !== 1) return null;
  const term = matching[0];
  if (term.negate || term.values.length !== 1) return null;
  return term.values[0];
}

export interface EventServerParams {
  source?: string;
  sourceId?: string;
  status?: string;
  since?: string;
  /** Deterministic key for refetch detection (uses `since` window token, not ticking ISO). */
  serverKey: string;
}

/**
 * Extracts existing `GET /projects/{id}/trigger-events` query params from a
 * parsed `trigger_events` query.
 *
 * Dual mapping for `source:`:
 * - `'webhook'` or a registered source kind -> `?source=<kind>`
 * - matching loaded endpoint name/ID or UUID -> `?sourceId=<id>`
 * - other unknown string -> `?source=<raw>`
 */
export function extractEventServerParams(
  query: Query | null,
  endpoints: readonly WebhookEndpoint[],
  knownSourceKinds: ReadonlySet<string>,
  nowMs = Date.now()
): EventServerParams {
  if (!query || query.mode !== 'structured') {
    return { serverKey: '' };
  }

  const out: EventServerParams = { serverKey: '' };
  const keyParts: string[] = [];

  const status = singlePositiveValue(query.terms, 'status');
  if (status) {
    out.status = status.toLowerCase();
    keyParts.push(`status=${out.status}`);
  }

  const since = singlePositiveValue(query.terms, 'since');
  if (since) {
    const iso = sinceValueToIso(since, nowMs);
    if (iso) {
      out.since = iso;
      keyParts.push(`since=${since.toLowerCase()}`);
    }
  }

  const source = singlePositiveValue(query.terms, 'source');
  if (source) {
    const lower = source.toLowerCase();
    if (lower === 'webhook' || knownSourceKinds.has(lower)) {
      out.source = lower;
      keyParts.push(`source=${out.source}`);
    } else {
      const ep = endpoints.find(
        (e) => e.id.toLowerCase() === lower || e.name.toLowerCase() === lower
      );
      if (ep) {
        out.sourceId = ep.id;
        keyParts.push(`sourceId=${out.sourceId}`);
      } else if (UUID_RE.test(source)) {
        out.sourceId = source;
        keyParts.push(`sourceId=${out.sourceId.toLowerCase()}`);
      } else {
        out.source = source;
        keyParts.push(`source=${out.source}`);
      }
    }
  }

  out.serverKey = keyParts.join('&');
  return out;
}

export function matchTriggerEventQuery(
  query: Query | null,
  ev: TriggerEventSummary,
  endpoints: readonly WebhookEndpoint[],
  nowMs = Date.now()
): boolean {
  if (!query) return true;
  const endpointName =
    ev.attributes?.['endpoint_name'] || endpoints.find((e) => e.id === ev.source.id)?.name || '';

  const row: FilterRow = {
    values(key: string): string[] {
      switch (key.toLowerCase()) {
        case 'status':
          return ev.status ? [ev.status] : [];
        case 'type':
          return ev.type ? [ev.type] : [];
        case 'source':
          return [ev.source.kind, ev.source.id, endpointName].filter(Boolean);
        case 'subject':
          return ev.subject ? [ev.subject] : [];
        case 'since':
          return matchingSinceWindows(ev.receivedAt, nowMs);
        case 'is':
          return ev.matchCount > 0 ? ['matched'] : [];
        default:
          return [];
      }
    },
    text(): string[] {
      return [
        ev.type,
        ev.subject,
        ev.source.kind,
        ev.source.id,
        endpointName,
        ev.id,
        ev.status,
      ].filter(Boolean);
    },
  };

  return match(query, row);
}

export function buildEventValueSuggestions(
  events: readonly TriggerEventSummary[],
  endpoints: readonly WebhookEndpoint[]
): ValueSuggestionProvider {
  return (key: string): ValueSuggestion[] => {
    switch (key.toLowerCase()) {
      case 'source': {
        const out: ValueSuggestion[] = [{ value: 'webhook', help: 'source kind' }];
        for (const { sourceKind, entry } of getRegisteredSourceKinds()) {
          out.push({ value: sourceKind, help: entry.label });
        }
        for (const ep of endpoints) {
          if (ep.name) {
            out.push({ value: ep.name, help: 'endpoint' });
          }
        }
        for (const ev of events) {
          if (ev.source.kind) out.push(ev.source.kind);
          const epName = ev.attributes?.['endpoint_name'];
          if (epName) out.push({ value: epName, help: 'endpoint' });
        }
        return out;
      }
      case 'type': {
        const seen = new Set<string>();
        const out: ValueSuggestion[] = [];
        for (const ev of events) {
          if (ev.type && !seen.has(ev.type)) {
            seen.add(ev.type);
            out.push(ev.type);
          }
        }
        return out;
      }
      case 'subject': {
        const seen = new Set<string>();
        const out: ValueSuggestion[] = [];
        for (const ev of events) {
          if (ev.subject && !seen.has(ev.subject)) {
            seen.add(ev.subject);
            out.push(ev.subject);
          }
        }
        return out;
      }
      default:
        return [];
    }
  };
}

export interface FireServerParams {
  triggerId?: string;
  eventId?: string;
  status?: string;
  since?: string;
  /** Deterministic key for refetch detection (uses `since` window token, not ticking ISO). */
  serverKey: string;
}

/**
 * Extracts existing `GET /projects/{id}/trigger-fires` query params from a
 * parsed `trigger_fires` query.
 *
 * Unresolvable `rule:` names and non-UUID `event:` values are omitted from the
 * server request so the API never returns 400; they filter client-side instead.
 */
export function extractFireServerParams(
  query: Query | null,
  triggers: readonly TriggerDefinition[],
  nowMs = Date.now()
): FireServerParams {
  if (!query || query.mode !== 'structured') {
    return { serverKey: '' };
  }

  const out: FireServerParams = { serverKey: '' };
  const keyParts: string[] = [];

  const status = singlePositiveValue(query.terms, 'status');
  if (status) {
    out.status = status.toLowerCase();
    keyParts.push(`status=${out.status}`);
  }

  const since = singlePositiveValue(query.terms, 'since');
  if (since) {
    const iso = sinceValueToIso(since, nowMs);
    if (iso) {
      out.since = iso;
      keyParts.push(`since=${since.toLowerCase()}`);
    }
  }

  const rule = singlePositiveValue(query.terms, 'rule');
  if (rule) {
    const lower = rule.toLowerCase();
    const tr = triggers.find((t) => t.id.toLowerCase() === lower || t.name.toLowerCase() === lower);
    if (tr) {
      out.triggerId = tr.id;
      keyParts.push(`triggerId=${out.triggerId}`);
    } else if (UUID_RE.test(rule)) {
      out.triggerId = rule;
      keyParts.push(`triggerId=${out.triggerId.toLowerCase()}`);
    }
  }

  const event = singlePositiveValue(query.terms, 'event');
  if (event && UUID_RE.test(event)) {
    out.eventId = event;
    keyParts.push(`eventId=${out.eventId.toLowerCase()}`);
  }

  out.serverKey = keyParts.join('&');
  return out;
}

/**
 * Returns the active single positive `event:` value from `query`, if any.
 * Used as the single source of truth for the removable Event filter chip.
 */
export function getActiveEventIdFromQuery(query: Query | null): string {
  if (!query || query.mode !== 'structured') return '';
  return singlePositiveValue(query.terms, 'event') ?? '';
}

export interface FireFilterRowContext {
  trigger?: TriggerDefinition;
  event?: TriggerEventSummary;
  sourceKind?: string;
}

export function matchTriggerFireQuery(
  query: Query | null,
  fire: TriggerFire,
  ctx: FireFilterRowContext,
  nowMs = Date.now()
): boolean {
  if (!query) return true;
  const triggerName = ctx.trigger?.name ?? '';
  const sourceKind = ctx.sourceKind || ctx.event?.source?.kind || ctx.trigger?.source?.kind || '';
  const sourceId = ctx.event?.source?.id || ctx.trigger?.source?.id || '';

  const row: FilterRow = {
    values(key: string): string[] {
      switch (key.toLowerCase()) {
        case 'status':
          return fire.status ? [fire.status] : [];
        case 'rule':
          return [fire.triggerId, fire.triggerId.slice(0, 8), triggerName].filter(Boolean);
        case 'event':
          return fire.eventId ? [fire.eventId, fire.eventId.slice(0, 8)] : [];
        case 'source':
          return [sourceKind, sourceId].filter(Boolean);
        case 'since':
          return matchingSinceWindows(fire.startedAt, nowMs);
        case 'dialect':
          return fire.decidedDialect ? [fire.decidedDialect] : [];
        default:
          return [];
      }
    },
    text(): string[] {
      return [
        triggerName,
        fire.triggerId,
        fire.eventId,
        fire.status,
        fire.execSummary?.outcome ?? '',
        fire.decidedDialect ?? '',
        fire.matchedThrough ?? '',
        fire.error ?? '',
        fire.resultRef ?? '',
      ].filter(Boolean);
    },
  };

  return match(query, row);
}

export function buildFireValueSuggestions(
  fires: readonly TriggerFire[],
  triggers: readonly TriggerDefinition[]
): ValueSuggestionProvider {
  return (key: string): ValueSuggestion[] => {
    switch (key.toLowerCase()) {
      case 'rule':
        return triggers.map((t) => ({ value: t.name, help: t.id.slice(0, 8) }));
      case 'event': {
        const seen = new Set<string>();
        const out: ValueSuggestion[] = [];
        for (const f of fires) {
          if (f.eventId && !seen.has(f.eventId)) {
            seen.add(f.eventId);
            out.push(f.eventId);
          }
        }
        return out;
      }
      case 'source': {
        const out: ValueSuggestion[] = [{ value: 'webhook', help: 'source kind' }];
        for (const { sourceKind, entry } of getRegisteredSourceKinds()) {
          out.push({ value: sourceKind, help: entry.label });
        }
        for (const t of triggers) {
          if (t.source?.kind) out.push(t.source.kind);
        }
        return out;
      }
      default:
        return [];
    }
  };
}

export function isQueryActive(query: Query | null, rawText: string): boolean {
  if (rawText.trim() !== '') return true;
  if (!query) return false;
  if (query.mode === 'text') return query.text.trim() !== '';
  return (
    query.terms.length > 0 ||
    Boolean(query.text && query.text.trim() !== '') ||
    Boolean(query.excludeText && query.excludeText.length > 0)
  );
}
