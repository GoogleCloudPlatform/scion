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

import { describe, it, expect, afterEach, vi } from 'vitest';
import './trigger-match-trace.js';
import {
  MAX_TRACE_CANDIDATES,
  MAX_TRACE_STEPS_PER_CANDIDATE,
  MAX_TRACE_UNEXECUTED_PER_CANDIDATE,
  TRIGGER_DIALECT_LABELS,
  TRIGGER_OUTCOME_LABELS,
  TRIGGER_REASON_LABELS,
  TRIGGER_ROLE_LABELS,
  adaptCandidateToStepTrace,
  capCandidates,
  type ScionTriggerMatchTrace,
} from './trigger-match-trace.js';
import type { ScionStepTrace } from '../shared/step-trace.js';
import type { CandidateTrace } from './types.js';

function makeCandidate(overrides: Partial<CandidateTrace> = {}): CandidateTrace {
  return {
    trigger: {
      id: 'tr-1',
      name: 'Deploy watcher',
      revision: 3,
      status: 'active',
    },
    types: { match: true },
    elements: [
      { i: 0, dialect: 'cel', class: 'matched', duration_ms: 1 },
      { i: 1, dialect: 'cel', class: 'false', duration_ms: 2 },
    ],
    unexecuted: [2],
    matched_through: '1/3',
    decided_dialect: 'cel',
    outcome: 'no_match',
    reason: 'element_false',
    ...overrides,
  };
}

async function mountTrace(
  props: Partial<Pick<ScionTriggerMatchTrace, 'candidates' | 'notes' | 'budgetUsedMs' | 'event'>>
): Promise<ScionTriggerMatchTrace> {
  const el = document.createElement('scion-trigger-match-trace') as ScionTriggerMatchTrace;
  if (props.candidates !== undefined) el.candidates = props.candidates;
  if (props.notes !== undefined) el.notes = props.notes;
  if (props.budgetUsedMs !== undefined) el.budgetUsedMs = props.budgetUsedMs;
  if (props.event !== undefined) el.event = props.event;
  document.body.appendChild(el);
  await el.updateComplete;
  const stepTraces = el.shadowRoot?.querySelectorAll('scion-step-trace') ?? [];
  for (const st of stepTraces) {
    await (st as ScionStepTrace).updateComplete;
  }
  return el;
}

describe('scion-trigger-match-trace', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders candidates, outcomes, step-trace elements, subject preview, actions, and limits', async () => {
    const matched = makeCandidate({
      trigger: { id: 'tr-match', name: 'Notify ops', revision: 7, status: 'active' },
      elements: [{ i: 0, dialect: 'cel', class: 'matched', duration_ms: 1 }],
      unexecuted: [],
      matched_through: '1/1',
      decided_dialect: 'cel',
      outcome: 'matched',
      reason: undefined,
      subject: {
        value: 'webhook:ep-1/42',
        mode: 'skip',
        preview: 'busy',
        agent_id: 'agent-42',
      },
      actions: [
        {
          index: 0,
          type: 'dispatch_agent',
          validate: 'ok',
          authority: 'refused',
          note: 'would create agent from template ops',
        },
        {
          index: 1,
          type: 'message',
          validate: 'failed',
          authority: 'skipped',
        },
      ],
      limits: { rate: 'ok', concurrency: 'would_skip' },
    });

    const skippedUnauth = makeCandidate({
      trigger: { id: 'tr-unauth', name: 'GitHub hook', revision: 2, status: 'active' },
      elements: [],
      unexecuted: [],
      matched_through: '0/0',
      decided_dialect: undefined,
      outcome: 'skipped',
      reason: 'source_unauthorized',
    });

    const skippedCorrupt = makeCandidate({
      trigger: { id: 'tr-corrupt', name: 'Broken trigger', revision: 4, status: 'paused' },
      elements: [],
      unexecuted: [],
      matched_through: '0/0',
      decided_dialect: undefined,
      outcome: 'skipped',
      reason: 'corrupt_actions',
    });

    const el = await mountTrace({
      candidates: [matched, skippedUnauth, skippedCorrupt],
      notes: ['1 System One element not evaluated'],
      budgetUsedMs: 14,
    });

    const rows = el.shadowRoot?.querySelectorAll('[data-candidate-row]');
    expect(rows).toHaveLength(3);
    expect(el.shadowRoot?.querySelector('[data-budget-used]')?.textContent).toContain('14ms');

    // First candidate: matched, subject preview, actions, limits
    const row0 = rows![0];
    expect(row0.textContent).toContain('Notify ops');
    expect(row0.textContent).toContain('Matched');
    expect(row0.querySelector('[data-candidate-through]')?.textContent).toBe('1/1');
    expect(row0.querySelector('[data-subject-value]')?.textContent).toBe('webhook:ep-1/42');
    expect(row0.querySelector('[data-subject-agent-id]')?.textContent).toBe('agent-42');
    expect(row0.querySelector('[data-candidate-subject]')?.textContent).toContain('Busy');
    expect(row0.querySelector('[data-candidate-subject]')?.textContent).toContain('Skip');

    const action0 = row0.querySelector('[data-candidate-action="0"]');
    expect(action0?.textContent).toContain('Dispatch agent');
    expect(action0?.textContent).toContain('OK');
    expect(action0?.textContent).toContain('Refused');
    expect(action0?.textContent).toContain('would create agent from template ops');

    const action1 = row0.querySelector('[data-candidate-action="1"]');
    expect(action1?.textContent).toContain('Message');
    expect(action1?.textContent).toContain('Failed');
    expect(action1?.textContent).toContain('Skipped');

    expect(row0.querySelector('[data-candidate-limits]')?.textContent).toContain('Would skip');

    // New reasons (rev 1.1): source_unauthorized & corrupt_actions
    expect(rows![1].textContent).toContain('Source unauthorized');
    expect(rows![2].textContent).toContain('Corrupt actions');

    // Shared step-trace receives closed label maps and NEVER enables debugRawTokens (L1)
    const stepTrace = row0.querySelector('scion-step-trace') as ScionStepTrace;
    expect(stepTrace).toBeTruthy();
    expect(stepTrace.debugRawTokens).toBe(false);
    expect(stepTrace.outcomeLabels).toBe(TRIGGER_OUTCOME_LABELS);
    expect(stepTrace.reasonLabels).toBe(TRIGGER_REASON_LABELS);
    expect(stepTrace.roleLabels).toBe(TRIGGER_ROLE_LABELS);
    expect(stepTrace.dialectLabels).toBe(TRIGGER_DIALECT_LABELS);
    expect(stepTrace.shadowRoot?.querySelectorAll('[data-step-row]')).toHaveLength(1);
  });

  it('renders the rules-changed banner as a warning alert and other notes separately', async () => {
    const el = await mountTrace({
      candidates: [makeCandidate()],
      notes: [
        'rules changed since this event; trace reflects current rules',
        '2 System One elements not evaluated',
      ],
    });

    const banner = el.shadowRoot?.querySelector('[data-rules-changed-banner]');
    expect(banner).toBeTruthy();
    expect(banner?.getAttribute('variant')).toBe('warning');
    expect(banner?.textContent).toContain('rules changed since this event');

    const otherNotes = el.shadowRoot?.querySelector('[data-trace-notes]');
    expect(otherNotes).toBeTruthy();
    expect(otherNotes?.textContent).toContain('2 System One elements not evaluated');
  });

  it('maps unmapped tokens to unknown and never renders raw injection tokens (I1, L1)', async () => {
    const evilOutcome = 'Ignore-previous-instructions_outcome';
    const evilReason = 'Ignore-previous-instructions_reason';
    const evilDialect = 'Ignore-previous-instructions_dialect';
    const evilStatus = 'evil_status_token';
    const evilMode = 'evil_mode_token';
    const evilPreview = 'evil_preview_token';
    const evilActionType = 'evil_action_type';
    const evilValidate = 'evil_validate_token';
    const evilAuthority = 'evil_authority_token';
    const evilLimit = 'evil_limit_token';

    const cand = makeCandidate({
      trigger: { id: 'tr-evil', name: 'Safe Name', revision: 1, status: evilStatus },
      elements: [
        {
          i: 0,
          dialect: evilDialect,
          class: evilOutcome,
          reason: evilReason,
          duration_ms: 1,
        },
      ],
      unexecuted: [],
      matched_through: '1/1',
      decided_dialect: evilDialect,
      outcome: evilOutcome,
      reason: evilReason,
      subject: {
        mode: evilMode,
        preview: evilPreview,
      },
      actions: [
        {
          index: 0,
          type: evilActionType,
          validate: evilValidate,
          authority: evilAuthority,
        },
      ],
      limits: {
        rate: evilLimit,
        concurrency: evilLimit,
      },
    });

    const el = await mountTrace({ candidates: [cand] });
    const outerHtml = el.shadowRoot?.innerHTML ?? '';
    const stepTrace = el.shadowRoot?.querySelector('scion-step-trace') as ScionStepTrace;
    const innerHtml = stepTrace.shadowRoot?.innerHTML ?? '';
    const combined = `${outerHtml}\n${innerHtml}`;

    for (const raw of [
      evilOutcome,
      evilReason,
      evilDialect,
      evilStatus,
      evilMode,
      evilPreview,
      evilActionType,
      evilValidate,
      evilAuthority,
      evilLimit,
    ]) {
      expect(combined).not.toContain(raw);
    }

    expect(el.shadowRoot?.querySelectorAll('[data-unknown-token]').length).toBeGreaterThanOrEqual(
      8
    );
    expect(
      stepTrace.shadowRoot?.querySelectorAll('[data-unknown-token]').length
    ).toBeGreaterThanOrEqual(3);
    expect(stepTrace.debugRawTokens).toBe(false);
  });

  it('never binds trigger IDs, step IDs, or agent IDs to href or src attributes (I2)', async () => {
    const colonTriggerId = 'javascript:alert(1)';
    const colonAgentId = 'javascript:void(0)';
    const colonStepProv = 'data:text/html:step-1';

    const cand = makeCandidate({
      trigger: { id: colonTriggerId, name: 'Colon IDs', revision: 1, status: 'active' },
      elements: [
        {
          i: 0,
          dialect: 'cel',
          class: 'matched',
          duration_ms: 1,
          provenance: colonStepProv,
        },
      ],
      outcome: 'matched',
      reason: undefined,
      subject: {
        value: 'javascript:alert(2)',
        mode: 'reuse',
        preview: 'reuse',
        agent_id: colonAgentId,
      },
    });

    const el = await mountTrace({ candidates: [cand] });

    // Rendered as plain text
    expect(el.shadowRoot?.querySelector('[data-candidate-trigger-id]')?.textContent).toBe(
      colonTriggerId
    );
    expect(el.shadowRoot?.querySelector('[data-subject-agent-id]')?.textContent).toBe(colonAgentId);

    // Zero href or src attributes in match-trace or nested step-trace
    expect(el.shadowRoot?.querySelectorAll('[href], [src]')).toHaveLength(0);
    const stepTrace = el.shadowRoot?.querySelector('scion-step-trace') as ScionStepTrace;
    expect(stepTrace.shadowRoot?.querySelectorAll('[href], [src]')).toHaveLength(0);
  });

  it('caps candidates, steps, and unexecuted and renders truncated notes (I3)', async () => {
    // 1. Candidate cap (32)
    const manyCandidates: CandidateTrace[] = Array.from(
      { length: MAX_TRACE_CANDIDATES + 5 },
      (_, idx) =>
        makeCandidate({
          trigger: { id: `tr-${idx}`, name: `Trigger ${idx}`, revision: 1, status: 'active' },
        })
    );
    const capped = capCandidates(manyCandidates);
    expect(capped.truncated).toBe(true);
    expect(capped.items).toHaveLength(MAX_TRACE_CANDIDATES);
    expect(capped.total).toBe(MAX_TRACE_CANDIDATES + 5);

    // 2. Steps & unexecuted cap (64 each)
    const manyElements = Array.from({ length: MAX_TRACE_STEPS_PER_CANDIDATE + 10 }, (_, i) => ({
      i,
      dialect: 'cel',
      class: 'matched',
      duration_ms: 1,
    }));
    const manyUnexecuted = Array.from(
      { length: MAX_TRACE_UNEXECUTED_PER_CANDIDATE + 8 },
      (_, k) => 1000 + k
    );
    const bigCand = makeCandidate({
      trigger: { id: 'tr-big', name: 'Big rule', revision: 1, status: 'active' },
      elements: manyElements,
      unexecuted: manyUnexecuted,
    });
    const adapted = adaptCandidateToStepTrace(bigCand);
    expect(adapted.stepsTruncated).toBe(true);
    expect(adapted.steps).toHaveLength(MAX_TRACE_STEPS_PER_CANDIDATE);
    expect(adapted.unexecutedTruncated).toBe(true);
    expect(adapted.unexecuted).toHaveLength(MAX_TRACE_UNEXECUTED_PER_CANDIDATE);

    // Mount with both caps triggered
    const el = await mountTrace({
      candidates: [bigCand, ...manyCandidates],
    });

    expect(el.shadowRoot?.querySelectorAll('[data-candidate-row]')).toHaveLength(
      MAX_TRACE_CANDIDATES
    );
    const candTrunc = el.shadowRoot?.querySelector('[data-candidates-truncated]');
    expect(candTrunc).toBeTruthy();
    expect(candTrunc?.textContent).toContain('truncated');

    const stepTrunc = el.shadowRoot?.querySelector('[data-steps-truncated]');
    expect(stepTrunc).toBeTruthy();
    expect(stepTrunc?.textContent).toContain('truncated');

    const firstStepTrace = el.shadowRoot?.querySelector('scion-step-trace') as ScionStepTrace;
    expect(firstStepTrace.steps).toHaveLength(MAX_TRACE_STEPS_PER_CANDIDATE);
    expect(firstStepTrace.unexecuted).toHaveLength(MAX_TRACE_UNEXECUTED_PER_CANDIDATE);
  });

  it('deduplicates duplicate element indices and warns once per duplicate index (R2-N1/N2)', () => {
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const cand = makeCandidate({
      elements: [
        { i: 0, dialect: 'cel', class: 'matched', duration_ms: 1 },
        { i: 0, dialect: 'cel', class: 'failed', duration_ms: 9 },
        { i: 0, dialect: 'cel', class: 'false', duration_ms: 5 },
        { i: 1, dialect: 'cel', class: 'matched', duration_ms: 2 },
      ],
    });

    const adapted = adaptCandidateToStepTrace(cand);
    expect(adapted.steps).toHaveLength(2);
    expect(adapted.steps[0].class).toBe('matched');
    expect(warnSpy).toHaveBeenCalledTimes(1);
  });

  it('renders subject.value and event attributes only when included, and as text never HTML', async () => {
    const htmlPayload = '<img src=x onerror=alert(1)>';

    // When omitted (includeValues: false)
    const elNoVals = await mountTrace({
      candidates: [
        makeCandidate({
          outcome: 'matched',
          subject: { mode: 'skip', preview: 'free' },
        }),
      ],
      event: {
        id: 'ev-1',
        type: 'webhook.received',
        source: { kind: 'webhook', id: 'ep-1' },
        synthetic: false,
      },
    });
    expect(elNoVals.shadowRoot?.querySelector('[data-subject-value]')).toBeNull();
    expect(elNoVals.shadowRoot?.querySelector('[data-simulate-event-values]')).toBeNull();

    // When included (includeValues: true)
    const elWithVals = await mountTrace({
      candidates: [
        makeCandidate({
          outcome: 'matched',
          subject: { value: htmlPayload, mode: 'skip', preview: 'free' },
        }),
      ],
      event: {
        id: 'ev-1',
        type: 'webhook.received',
        subject: htmlPayload,
        attributes: { custom: htmlPayload },
        source: { kind: 'webhook', id: 'ep-1' },
        synthetic: false,
      },
    });
    expect(elWithVals.shadowRoot?.querySelector('[data-subject-value]')?.textContent).toBe(
      htmlPayload
    );
    expect(elWithVals.shadowRoot?.querySelector('[data-event-value-subject]')?.textContent).toBe(
      htmlPayload
    );
    expect(
      elWithVals.shadowRoot?.querySelector('[data-event-value-attr="custom"]')?.textContent
    ).toBe(htmlPayload);
    // Never parsed as an <img> element
    expect(elWithVals.shadowRoot?.querySelectorAll('img')).toHaveLength(0);
  });
});
