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

import { describe, it, expect, afterEach } from 'vitest';
import { clearSourceExtensionsForTests, registerSourceKind } from './source-extensions.js';
import {
  TRIGGER_EVENTS_FILTER_SCHEMA,
  TRIGGER_FIRES_FILTER_SCHEMA,
  buildEventValueSuggestions,
  buildFireValueSuggestions,
  extractEventServerParams,
  extractFireServerParams,
  getActiveEventIdFromQuery,
  matchTriggerEventQuery,
  matchTriggerFireQuery,
  parseValidTriggerQuery,
} from './trigger-filter.js';
import type {
  TriggerDefinition,
  TriggerEventSummary,
  TriggerFire,
  WebhookEndpoint,
} from './types.js';

const NOW_MS = Date.parse('2026-12-03T12:00:00Z');
const EVENT_UUID_1 = '11111111-1111-4111-8111-111111111111';
const EVENT_UUID_2 = '22222222-2222-4222-8222-222222222222';
const TRIGGER_UUID_1 = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const ENDPOINT_UUID_1 = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee';

const ENDPOINTS: WebhookEndpoint[] = [
  {
    id: ENDPOINT_UUID_1,
    projectId: 'proj-1',
    name: 'ci-deploys',
    url: 'https://example.test/hooks/1',
    auth: 'hmac',
    signatureMode: 'required',
    maxBodyBytes: 65536,
    replayWindowSeconds: 300,
    secretVersion: 1,
    configVersion: 1,
    status: 'active',
    receiveCount: 10,
    rejectCount: 0,
    createdAt: '2026-12-01T00:00:00Z',
    updatedAt: '2026-12-01T00:00:00Z',
  },
];

const TRIGGERS: TriggerDefinition[] = [
  {
    id: TRIGGER_UUID_1,
    projectId: 'proj-1',
    name: 'deploy-bot',
    source: { kind: 'webhook', id: ENDPOINT_UUID_1 },
    match: { rules: [{ dialect: 'cel', expr: 'true' }] },
    subject: {},
    status: 'active',
    authorizationRevision: 1,
    fireCount: 3,
    errorCount: 1,
    createdAt: '2026-12-01T00:00:00Z',
    updatedAt: '2026-12-01T00:00:00Z',
  },
];

describe('trigger-filter (trigger_events)', () => {
  afterEach(() => {
    clearSourceExtensionsForTests();
  });

  it('extracts single positive server params and maps source: kind vs endpoint', () => {
    const knownKinds = new Set(['custom-src']);

    const qKind = parseValidTriggerQuery(
      'status:failed source:custom-src since:24h is:matched',
      TRIGGER_EVENTS_FILTER_SCHEMA
    );
    const pKind = extractEventServerParams(qKind, ENDPOINTS, knownKinds, NOW_MS);
    expect(pKind.status).toBe('failed');
    expect(pKind.source).toBe('custom-src');
    expect(pKind.sourceId).toBeUndefined();
    expect(pKind.since).toBe('2026-12-02T12:00:00.000Z');

    const qEpName = parseValidTriggerQuery('source:ci-deploys', TRIGGER_EVENTS_FILTER_SCHEMA);
    const pEpName = extractEventServerParams(qEpName, ENDPOINTS, knownKinds, NOW_MS);
    expect(pEpName.sourceId).toBe(ENDPOINT_UUID_1);
    expect(pEpName.source).toBeUndefined();

    const qEpUuid = parseValidTriggerQuery(
      `source:${ENDPOINT_UUID_1}`,
      TRIGGER_EVENTS_FILTER_SCHEMA
    );
    const pEpUuid = extractEventServerParams(qEpUuid, [], knownKinds, NOW_MS);
    expect(pEpUuid.sourceId).toBe(ENDPOINT_UUID_1);
    expect(pEpUuid.source).toBeUndefined();
  });

  it('keeps multi-value OR and negated terms client-side', () => {
    const q = parseValidTriggerQuery(
      'status:pending,failed -source:webhook -since:1h',
      TRIGGER_EVENTS_FILTER_SCHEMA
    );
    const p = extractEventServerParams(q, ENDPOINTS, new Set(), NOW_MS);
    expect(p.status).toBeUndefined();
    expect(p.source).toBeUndefined();
    expect(p.since).toBeUndefined();
    expect(p.serverKey).toBe('');
  });

  it('matches client-side event keys including is:matched, -is:matched, type, subject, since, and text', () => {
    const matchedRecent: TriggerEventSummary = {
      id: EVENT_UUID_1,
      projectId: 'proj-1',
      source: { kind: 'webhook', id: ENDPOINT_UUID_1 },
      type: 'webhook.received',
      subject: 'deploy/prod',
      dedupKey: 'd1',
      occurredAt: '2026-12-03T11:30:00Z',
      receivedAt: '2026-12-03T11:30:00Z',
      attributes: { endpoint_name: 'ci-deploys' },
      payloadBytes: 128,
      status: 'processed',
      matchCount: 2,
      fireCount: 1,
      createdAt: '2026-12-03T11:30:00Z',
    };
    const unmatchedOlder: TriggerEventSummary = {
      ...matchedRecent,
      id: EVENT_UUID_2,
      type: 'custom.ping',
      subject: 'health',
      receivedAt: '2026-12-02T18:00:00Z',
      status: 'failed',
      matchCount: 0,
      fireCount: 0,
    };

    const qMatched = parseValidTriggerQuery('is:matched', TRIGGER_EVENTS_FILTER_SCHEMA);
    expect(matchTriggerEventQuery(qMatched, matchedRecent, ENDPOINTS, NOW_MS)).toBe(true);
    expect(matchTriggerEventQuery(qMatched, unmatchedOlder, ENDPOINTS, NOW_MS)).toBe(false);

    const qUnmatched = parseValidTriggerQuery('-is:matched', TRIGGER_EVENTS_FILTER_SCHEMA);
    expect(matchTriggerEventQuery(qUnmatched, matchedRecent, ENDPOINTS, NOW_MS)).toBe(false);
    expect(matchTriggerEventQuery(qUnmatched, unmatchedOlder, ENDPOINTS, NOW_MS)).toBe(true);

    const qSinceWindow = parseValidTriggerQuery(
      'since:24h -since:1h',
      TRIGGER_EVENTS_FILTER_SCHEMA
    );
    expect(matchTriggerEventQuery(qSinceWindow, matchedRecent, ENDPOINTS, NOW_MS)).toBe(false);
    expect(matchTriggerEventQuery(qSinceWindow, unmatchedOlder, ENDPOINTS, NOW_MS)).toBe(true);

    const qTypeSubj = parseValidTriggerQuery(
      'type:webhook.received subject:deploy/prod',
      TRIGGER_EVENTS_FILTER_SCHEMA
    );
    expect(matchTriggerEventQuery(qTypeSubj, matchedRecent, ENDPOINTS, NOW_MS)).toBe(true);
    expect(matchTriggerEventQuery(qTypeSubj, unmatchedOlder, ENDPOINTS, NOW_MS)).toBe(false);

    const qText = parseValidTriggerQuery('ci-deploys', TRIGGER_EVENTS_FILTER_SCHEMA);
    expect(matchTriggerEventQuery(qText, matchedRecent, ENDPOINTS, NOW_MS)).toBe(true);
  });

  it('builds dynamic suggestions from registered source kinds and endpoints', () => {
    registerSourceKind('custom-src', { label: 'Custom Source' });
    const provider = buildEventValueSuggestions([], ENDPOINTS);
    const sourceSuggestions = provider('source', '');
    const values = sourceSuggestions.map((s) => (typeof s === 'string' ? s : s.value));
    expect(values).toContain('webhook');
    expect(values).toContain('custom-src');
    expect(values).toContain('ci-deploys');
  });
});

describe('trigger-filter (trigger_fires)', () => {
  it('resolves server params and keeps unresolvable rule/event refs client-side (never 400)', () => {
    const qResolved = parseValidTriggerQuery(
      `status:failed rule:deploy-bot event:${EVENT_UUID_1} since:7d`,
      TRIGGER_FIRES_FILTER_SCHEMA
    );
    const pResolved = extractFireServerParams(qResolved, TRIGGERS, NOW_MS);
    expect(pResolved.status).toBe('failed');
    expect(pResolved.triggerId).toBe(TRIGGER_UUID_1);
    expect(pResolved.eventId).toBe(EVENT_UUID_1);
    expect(pResolved.since).toBe('2026-11-26T12:00:00.000Z');

    const qUnresolved = parseValidTriggerQuery(
      'rule:unknown-rule event:11111111',
      TRIGGER_FIRES_FILTER_SCHEMA
    );
    const pUnresolved = extractFireServerParams(qUnresolved, TRIGGERS, NOW_MS);
    expect(pUnresolved.triggerId).toBeUndefined();
    expect(pUnresolved.eventId).toBeUndefined();
    expect(pUnresolved.serverKey).toBe('');
  });

  it('extracts active eventId for the single-source-of-truth chip', () => {
    const qSingle = parseValidTriggerQuery(
      `event:${EVENT_UUID_1} status:fired`,
      TRIGGER_FIRES_FILTER_SCHEMA
    );
    expect(getActiveEventIdFromQuery(qSingle)).toBe(EVENT_UUID_1);

    const qNegated = parseValidTriggerQuery(`-event:${EVENT_UUID_1}`, TRIGGER_FIRES_FILTER_SCHEMA);
    expect(getActiveEventIdFromQuery(qNegated)).toBe('');

    const qMulti = parseValidTriggerQuery(
      `event:${EVENT_UUID_1},${EVENT_UUID_2}`,
      TRIGGER_FIRES_FILTER_SCHEMA
    );
    expect(getActiveEventIdFromQuery(qMulti)).toBe('');
  });

  it('matches fire keys and extended free text (execSummary.outcome, decidedDialect, matchedThrough, error, resultRef)', () => {
    const fire: TriggerFire = {
      id: 'fire-1',
      triggerId: TRIGGER_UUID_1,
      eventId: EVENT_UUID_1,
      projectId: 'proj-1',
      actionType: 'exec',
      status: 'failed',
      resultRef: 'res-99',
      error: 'command exited with timeout',
      matchedThrough: 'rule[0]',
      decidedDialect: 'cel',
      execSummary: {
        outcome: 'timed_out',
        exitCode: 124,
        durationMs: 5000,
        outputBytes: 0,
      },
      startedAt: '2026-12-03T11:45:00Z',
    };
    const ctx = { trigger: TRIGGERS[0], sourceKind: 'webhook' };

    expect(
      matchTriggerFireQuery(
        parseValidTriggerQuery(
          'dialect:cel source:webhook rule:deploy-bot',
          TRIGGER_FIRES_FILTER_SCHEMA
        ),
        fire,
        ctx,
        NOW_MS
      )
    ).toBe(true);
    expect(
      matchTriggerFireQuery(
        parseValidTriggerQuery('event:11111111', TRIGGER_FIRES_FILTER_SCHEMA),
        fire,
        ctx,
        NOW_MS
      )
    ).toBe(true);

    // Extended free text covers all arch-specified fields
    for (const needle of ['timed_out', 'cel', 'rule[0]', 'timeout', 'res-99']) {
      expect(
        matchTriggerFireQuery(
          parseValidTriggerQuery(needle, TRIGGER_FIRES_FILTER_SCHEMA),
          fire,
          ctx,
          NOW_MS
        ),
        `free text should match "${needle}"`
      ).toBe(true);
    }

    const suggest = buildFireValueSuggestions([fire], TRIGGERS);
    expect(suggest('rule', '').map((v) => (typeof v === 'string' ? v : v.value))).toContain(
      'deploy-bot'
    );
  });
});
