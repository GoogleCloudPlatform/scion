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
 * U2b Component & Unit Tests: System One judgment step authoring, typed
 * `verdict_mapping` controls, discovery fallback, C1 overlap, Base B I1-I3,
 * and synthetic/live `/test` (MOCK/component & SYN).
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

import './policy-form.js';
import './policy-test-panel.js';
import './policy-list.js';
import './judgment-verdict-controls.js';
import '../shared/step-trace.js';

import type { ScionStepListEditor } from '../shared/step-list-editor.js';
import type { ScionStepTrace } from '../shared/step-trace.js';
import {
  DISABLED_CHAIN_CAPABILITIES,
  P45_JUDGMENT_CHAIN_CAPABILITIES,
  W_PRESENT_CHAIN_CAPABILITIES,
  hasJudgmentStepAdmission,
  sanitizeChainAuthoringCapabilities,
  type ChainAuthoringCapabilities,
} from './capabilities.js';
import {
  buildAvailableMetrics,
  computeInstanceAvailability,
  computeMetricOverlap,
  parseJudgmentSpec,
  updateSpecBoundInstance,
  type ScionJudgmentVerdictControls,
} from './judgment-verdict-controls.js';
import {
  DEFAULT_JUDGMENT_SPEC,
  buildPolicyPayload,
  mapPolicyErrorToUi,
  reconcileChainStepChanges,
  type ScionMessagePolicyForm,
} from './policy-form.js';
import {
  buildSyntheticStepJudgmentsPayload,
  type ScionMessagePolicyTestPanel,
} from './policy-test-panel.js';
import {
  MAX_TRACE_STEPS,
  POLICY_TRACE_DIALECT_LABELS,
  POLICY_TRACE_OUTCOME_LABELS,
  POLICY_TRACE_REASON_LABELS,
  POLICY_TRACE_ROLE_LABELS,
  adaptTestResponseToStepTrace,
} from './trace-adapter.js';
import {
  KNOWN_CEL_FAILURE_REASONS,
  KNOWN_SYSTEM_ONE_FAILURE_REASONS,
  type MessagePolicy,
  type MessagePolicyStep,
  type MessagePolicyVerdictMapping,
  type SystemOneAvailableInstanceMeta,
  type TestMessagePolicyRequest,
  type TestMessagePolicyResponse,
} from './types.js';

function jsonResponse(body: unknown, status = 200, headers?: Record<string, string>): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...(headers ?? {}) },
  });
}

function toUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  if (input instanceof URL) return input.href;
  return input.url;
}

function toBodyText(body: BodyInit | null | undefined): string {
  return typeof body === 'string' ? body : '{}';
}

/**
 * F3 / 21:00 helper: adds a new step via Base A's single "+ Add step" button, then
 * explicitly switches its Dialect to `system_one` (which selects the `judgment` role).
 */
async function addJudgmentStepViaCard(form: ScionMessagePolicyForm): Promise<ScionStepListEditor> {
  const editor = form.shadowRoot!.querySelector('[data-chain-step-editor]') as ScionStepListEditor;
  await editor.updateComplete;
  const addBtn = editor.shadowRoot!.querySelector('[data-add-step]') as HTMLElement;
  addBtn.click();
  await form.updateComplete;
  await editor.updateComplete;
  const newIdx = editor.steps.length - 1;
  const dialectSel = editor.shadowRoot!.querySelector(
    `[data-step-dialect="${newIdx}"]`
  ) as HTMLSelectElement;
  dialectSel.value = 'system_one';
  dialectSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
  await form.updateComplete;
  await editor.updateComplete;
  return editor;
}

const SAMPLE_JUDGMENT_SPEC = {
  spec: {
    version: 1,
    binding: { instance: 'gemini-main' },
    questions: [
      { id: 'is_secret', type: 'binary', instructions: 'Does the message contain a secret?' },
      {
        id: 'severity',
        type: 'choice',
        instructions: 'Classify the severity level.',
        options: [
          { id: 'low', description: 'Low severity' },
          { id: 'high', description: 'High severity' },
        ],
      },
      {
        id: 'numeric_score',
        type: 'score',
        instructions: 'Score question (excluded by PV9).',
      },
    ],
  },
  inputs: ['message.body'],
};

const SAMPLE_INSTANCE_COMPLETE: SystemOneAvailableInstanceMeta = {
  name: 'gemini-main',
  adapter: 'gemini',
  model: 'gemini-2.5-flash',
  enabled: true,
  questionTypes: ['binary', 'choice'],
  distributionCompleteness: { binary: 'complete', choice: 'partial' },
  nativeMetrics: [
    {
      name: 'gemini.confidence',
      unit: 'probability',
      min: 0,
      max: 1,
      higher_means: 'higher model certainty',
      source: 'provider-undocumented',
    },
  ],
  abstains: true,
};

const SAMPLE_INSTANCE_DISABLED: SystemOneAvailableInstanceMeta = {
  name: 'disabled-inst',
  adapter: 'gemini',
  model: 'gemini-2.5-pro',
  enabled: false,
  questionTypes: ['binary'],
  distributionCompleteness: { binary: 'none' },
  nativeMetrics: [
    {
      name: 'gemini.raw_score',
      unit: 'logit',
      min: -10,
      max: 10,
      source: 'provider-documented',
    },
  ],
  abstains: false,
};

describe('U2b: verdict_mapping field mapping, round-trip & Base A reference preservation', () => {
  it('maps verdict_mapping fields on create/PATCH/replace, preserves untouched step refs and unknown fields', () => {
    const vm: MessagePolicyVerdictMapping = {
      question: 'is_secret',
      answer_match: { bool: true },
      metric: 'p_top',
      op: '>=',
      threshold: 0.85,
      verdict: 'reject',
      floor: { metric: 'margin', op: '>=', value: 0.2 },
    };

    const untouchedGuard: MessagePolicyStep = {
      id: 'g1',
      role: 'guard',
      dialect: 'cel',
      expr: 'surface == "agent_to_user"',
      x_unknown_vendor_ext: { nested: [1, 2, 3], flag: true },
    };

    const judgmentStep: MessagePolicyStep = {
      id: 'j1',
      role: 'judgment',
      dialect: 'system_one',
      system_one: JSON.stringify(SAMPLE_JUDGMENT_SPEC),
      verdict_mapping: vm,
      x_step_opaque: 'preserve-me',
    };

    // Create payload
    const createPayload = buildPolicyPayload({
      isEdit: false,
      name: 'secret-check',
      description: 'Judgment chain',
      enabled: true,
      mode: 'shadow',
      surfaces: ['agent_to_user'],
      allSenders: true,
      senderAgentIds: [],
      recipientAgentIds: [],
      steps: [untouchedGuard, judgmentStep],
      onUncertain: 'reject',
      onFailed: 'reject',
      onFailedReasons: [{ reason: 'system_one_cap_exceeded', outcome: 'admit' }],
      rejectReason: 'Blocked',
      rejectRemediation: 'Remove secrets',
    });

    expect(createPayload.on_uncertain).toBe('reject');
    expect(createPayload.steps).toHaveLength(2);
    expect(createPayload.steps![0].x_unknown_vendor_ext).toEqual({ nested: [1, 2, 3], flag: true });
    expect(createPayload.steps![1].x_step_opaque).toBe('preserve-me');
    expect(createPayload.steps![1].system_one).toEqual(SAMPLE_JUDGMENT_SPEC);
    expect(createPayload.steps![1].verdict_mapping).toEqual(vm);

    // PATCH payload with expected_revision
    const patchPayload = buildPolicyPayload({
      isEdit: true,
      existingRevision: 7,
      existingMode: 'shadow',
      existingEnabled: true,
      name: 'secret-check',
      description: 'Updated',
      enabled: true,
      mode: 'shadow',
      surfaces: ['agent_to_user'],
      allSenders: true,
      senderAgentIds: [],
      recipientAgentIds: [],
      steps: [untouchedGuard, judgmentStep],
      onUncertain: 'admit',
      onFailed: 'reject',
      onFailedReasons: [],
      rejectReason: 'Blocked',
      rejectRemediation: '',
    });

    expect('expected_revision' in patchPayload && patchPayload.expected_revision).toBe(7);
    expect(patchPayload.on_uncertain).toBe('admit');
    expect(patchPayload.steps![0].x_unknown_vendor_ext).toEqual({ nested: [1, 2, 3], flag: true });
    expect(patchPayload.steps![1].verdict_mapping).toEqual(vm);
  });

  it('excludes score questions from parsed spec and updates binding.instance cleanly', () => {
    const parsed = parseJudgmentSpec(SAMPLE_JUDGMENT_SPEC);
    expect(parsed.valid).toBe(true);
    expect(parsed.boundInstance).toBe('gemini-main');
    expect(parsed.questions.map((q) => `${q.id}:${q.type}`)).toEqual([
      'is_secret:binary',
      'severity:choice',
    ]);
    expect(parsed.questions[1].options).toEqual(['low', 'high']);

    const updated = updateSpecBoundInstance(SAMPLE_JUDGMENT_SPEC, 'claude-alt');
    expect(parseJudgmentSpec(updated).boundInstance).toBe('claude-alt');

    const unbound = updateSpecBoundInstance(updated, undefined);
    expect(parseJudgmentSpec(unbound).boundInstance).toBeUndefined();
  });

  it('passes untouched rows by reference when editing a sibling step in scion-message-policy-form', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = toUrl(input);
      if (url.endsWith('/available-instances')) {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: [SAMPLE_INSTANCE_COMPLETE] })
        );
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: ['gemini-main'] }));
    });

    try {
      const untouched: MessagePolicyStep = {
        id: 'g1',
        role: 'guard',
        dialect: 'cel',
        expr: 'surface == "agent_to_user"',
        x_keep: { a: 1 },
      };
      const editable: MessagePolicyStep = {
        id: 'v1',
        role: 'violation',
        dialect: 'cel',
        expr: 'message.body.contains("bad")',
      };
      const policy: MessagePolicy = {
        id: 'pol-1',
        project_id: 'proj-1',
        name: 'ref-check',
        enabled: true,
        mode: 'shadow',
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true } },
        steps: [untouched, editable],
        on_failed: 'reject',
        revision: 3,
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      };

      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.policy = policy;
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      expect(editor.steps[0]).toBe(untouched);
      expect(editor.steps[1]).toBe(editable);

      // Simulate editing row 1 only via Base A steps-changed event
      const updatedRow1: MessagePolicyStep = {
        ...editable,
        expr: 'message.body.contains("worse")',
      };
      editor.dispatchEvent(
        new CustomEvent('steps-changed', {
          detail: { steps: [editor.steps[0], updatedRow1] },
          bubbles: true,
          composed: true,
        })
      );
      await form.updateComplete;
      expect(editor.steps[0]).toBe(untouched);
    } finally {
      fetchSpy.mockRestore();
      document.body.innerHTML = '';
    }
  });
});

describe('U2b: judgment cap from server metadata, two-judgment warning, and 400/422/409 targeting', () => {
  let fetchSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = toUrl(input);
      if (url.endsWith('/available-instances')) {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: [SAMPLE_INSTANCE_COMPLETE] })
        );
      }
      if (url.endsWith('/instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: ['gemini-main'] }));
      }
      return Promise.resolve(jsonResponse({}));
    });
  });

  afterEach(() => {
    fetchSpy.mockRestore();
    document.body.innerHTML = '';
  });

  it('enforces judgment cap from server metadata (max=1 and max=2), shows time warning at 2, and maps crafted 3rd step 400', async () => {
    // Fixture 1: max_judgment_steps = 1
    const max1Caps: ChainAuthoringCapabilities = {
      ...P45_JUDGMENT_CHAIN_CAPABILITIES,
      max_judgment_steps: 1,
    };

    const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
    form.projectId = 'proj-1';
    form.systemOneEnabled = true;
    form.chainCapabilities = max1Caps;
    document.body.appendChild(form);
    await form.updateComplete;

    expect(form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim()).toBe(
      '1 of 1 allowed judgment steps remaining'
    );
    expect(form.shadowRoot!.querySelector('[data-add-judgment-step]')).toBeNull();

    const editor = await addJudgmentStepViaCard(form);
    expect(form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim()).toBe(
      '0 of 1 allowed judgment steps remaining'
    );
    // CEL row 0 offers only CEL roles (no Judgment option) and explicit dialect switch to system_one is blocked at cap
    expect(
      editor.shadowRoot!.querySelector('[data-step-role-select="0"] sl-option[value="judgment"]')
    ).toBeNull();
    const row0Dialect = editor.shadowRoot!.querySelector(
      '[data-step-dialect="0"]'
    ) as HTMLSelectElement;
    row0Dialect.value = 'system_one';
    row0Dialect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await form.updateComplete;
    await editor.updateComplete;
    expect(editor.steps[0]?.dialect).toBe('cel');
    expect(form.shadowRoot!.querySelector('[data-two-judgment-time-warning]')).toBeNull();

    // Fixture 2: max_judgment_steps = 2
    form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
    await form.updateComplete;
    await editor.updateComplete;
    expect(form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim()).toBe(
      '1 of 2 allowed judgment steps remaining'
    );

    await addJudgmentStepViaCard(form);
    expect(form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim()).toBe(
      '0 of 2 allowed judgment steps remaining'
    );
    // At cap (0 of 2 remaining), explicit dialect switch on row 0 to system_one is blocked
    const row0DialectAtCap2 = editor.shadowRoot!.querySelector(
      '[data-step-dialect="0"]'
    ) as HTMLSelectElement;
    row0DialectAtCap2.value = 'system_one';
    row0DialectAtCap2.dispatchEvent(
      new CustomEvent('sl-change', { bubbles: true, composed: true })
    );
    await form.updateComplete;
    await editor.updateComplete;
    expect(editor.steps[0]?.dialect).toBe('cel');
    const warning = form.shadowRoot!.querySelector('[data-two-judgment-time-warning]');
    expect(warning).not.toBeNull();
    expect(warning?.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      'Judgment steps in this policy run one after another within a shared 1.5 s budget; later steps may time out and follow the failure setting.'
    );
    // F7: Failure & rejection handling is collapsed by default; expand to verify on_uncertain
    expect(form.shadowRoot!.querySelector('[data-input-on-uncertain]')).toBeNull();
    (form.shadowRoot!.querySelector('[data-failure-section-toggle]') as HTMLElement).click();
    await form.updateComplete;
    expect(form.shadowRoot!.querySelector('[data-input-on-uncertain]')).not.toBeNull();

    // Crafted 3rd judgment step server 400 maps to steps[2].role
    const mappedCap = mapPolicyErrorToUi(
      {
        status: 400,
        code: 'validation_error',
        message: 'chain may contain at most 2 judgment steps',
        details: { field: 'steps[2].role' },
      },
      [
        { id: 'j1', role: 'judgment', dialect: 'system_one' },
        { id: 'j2', role: 'judgment', dialect: 'system_one' },
        { id: 'j3', role: 'judgment', dialect: 'system_one' },
      ]
    );
    expect(mappedCap.rowErrors[2]?.message).toContain('at most 2 judgment steps');
  });

  it('targets 400 invalid_verdict_mapping, role_dialect_mismatch, unsupported_dialect, chain_has_no_verdict, CEL line/col, 422 step/role, and 409 conflict', () => {
    const steps: MessagePolicyStep[] = [
      { id: 'j1', role: 'judgment', dialect: 'system_one' },
      { id: 'v1', role: 'violation', dialect: 'cel', expr: 'bad(' },
    ];

    const vmErr = mapPolicyErrorToUi(
      {
        status: 400,
        code: 'invalid_verdict_mapping',
        message: 'threshold 1.5 is outside metric "p_top" range [0, 1]',
        details: { field: 'steps[0].verdict_mapping.threshold' },
      },
      steps
    );
    expect(vmErr.rowErrors[0]?.category).toBe('invalid_verdict_mapping');
    expect(vmErr.verdictFieldErrors[0]?.threshold).toContain('outside metric');

    const floorErr = mapPolicyErrorToUi(
      {
        status: 400,
        code: 'invalid_verdict_mapping',
        message: 'empty intersection',
        details: { field: 'steps[0].verdict_mapping.floor' },
      },
      steps
    );
    expect(floorErr.verdictFieldErrors[0]?.floor).toBe('empty intersection');

    const mismatchErr = mapPolicyErrorToUi(
      {
        status: 400,
        code: 'role_dialect_mismatch',
        message: 'step role "judgment" requires dialect "system_one"',
        details: { field: 'steps[0].dialect' },
      },
      steps
    );
    expect(mismatchErr.rowErrors[0]?.category).toBe('role_dialect_mismatch');

    const unsupportedErr = mapPolicyErrorToUi(
      {
        status: 400,
        code: 'unsupported_dialect',
        message: 'system_one dialect is not admitted',
        details: { field: 'steps[0].dialect', category: 'dialect_not_allowed' },
      },
      steps
    );
    expect(unsupportedErr.rowErrors[0]?.category).toBe('dialect_not_allowed');

    const noVerdictErr = mapPolicyErrorToUi(
      {
        status: 400,
        code: 'chain_has_no_verdict',
        message: 'chain must contain at least one verdict-capable step',
        details: { field: 'steps' },
      },
      steps
    );
    expect(noVerdictErr.bannerMessage).toContain('at least one verdict-capable step');

    const celErr = mapPolicyErrorToUi(
      {
        status: 400,
        code: 'invalid_rule',
        message: 'syntax error',
        details: { field: 'steps[1].expr', line: 1, column: 5 },
      },
      steps
    );
    expect(celErr.rowErrors[1]).toMatchObject({ line: 1, column: 5, message: 'syntax error' });

    const err422 = mapPolicyErrorToUi(
      {
        status: 422,
        code: 'message_policy_rejected',
        message: 'Rejected by policy',
        details: { step: 'j1', role: 'judgment' },
      },
      steps
    );
    expect(err422.rowErrors[0]?.category).toBe('role:judgment');
    expect(err422.bannerMessage).toContain('Step "j1" (judgment)');

    const err409 = mapPolicyErrorToUi(
      {
        status: 409,
        code: 'revision_conflict',
        message: 'Revision mismatch',
        details: { expected_revision: 2, current_revision: 3 },
      },
      steps
    );
    expect(err409.isRevisionConflict).toBe(true);
    expect(err409.conflictCurrent).toBe(3);
  });
});

describe('U2b: badges from server data only, portable/native metric rules, and C1 overlap', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('derives availability, metric list, undocumented-source warning from server data and renders NO calibration badge', async () => {
    // 1. Disabled instance is NEVER usable, even if allowlisted and systemOneEnabled
    const disabledAvail = computeInstanceAvailability(
      'disabled-inst',
      SAMPLE_INSTANCE_DISABLED,
      ['disabled-inst'],
      true
    );
    expect(disabledAvail).toEqual({
      name: 'disabled-inst',
      discovered: true,
      enabled: false,
      allowlisted: true,
      usable: false,
    });

    // 2. Portable metrics absent when distributionCompleteness is "none"
    const portableDecls = P45_JUDGMENT_CHAIN_CAPABILITIES.judgment_mapping!.portable_metrics;
    const noneMetrics = buildAvailableMetrics({
      questionType: 'binary',
      boundInstanceMeta: SAMPLE_INSTANCE_DISABLED,
      discoveryAvailable: true,
      portableMetrics: portableDecls,
    });
    expect(noneMetrics.map((m) => m.name)).toEqual(['gemini.raw_score']);

    // 3. Portable metrics present when distributionCompleteness is "complete" or "partial"
    const completeMetrics = buildAvailableMetrics({
      questionType: 'binary',
      boundInstanceMeta: SAMPLE_INSTANCE_COMPLETE,
      discoveryAvailable: true,
      portableMetrics: portableDecls,
    });
    expect(completeMetrics.map((m) => m.name)).toEqual([
      'p_top',
      'margin',
      'norm_entropy',
      'gemini.confidence',
    ]);
    expect(completeMetrics.find((m) => m.name === 'norm_entropy')?.direction).toBe(
      'lower_stronger'
    );
    expect(completeMetrics.find((m) => m.name === 'gemini.confidence')?.undocumented).toBe(true);

    // 4. Component renders undocumented badge, direction label, missing-results note, and NO calibration badge
    const el = document.createElement(
      'scion-judgment-verdict-controls'
    ) as ScionJudgmentVerdictControls;
    el.questions = parseJudgmentSpec(SAMPLE_JUDGMENT_SPEC).questions;
    el.judgmentMapping = P45_JUDGMENT_CHAIN_CAPABILITIES.judgment_mapping!;
    el.boundInstanceName = 'gemini-main';
    el.boundInstanceMeta = SAMPLE_INSTANCE_COMPLETE;
    el.allowlistedNames = ['gemini-main'];
    el.discoveryAvailable = true;
    el.systemOneEnabled = true;
    el.value = {
      question: 'is_secret',
      answer_match: { bool: true },
      metric: 'gemini.confidence',
      op: '>=',
      threshold: 0.8,
      verdict: 'reject',
    };
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-avail-badge="usable"]')?.textContent?.trim()).toBe(
      'usable'
    );
    expect(el.shadowRoot!.querySelector('[data-undocumented-source-badge]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-missing-results-note]')?.textContent).toContain(
      'on_uncertain'
    );
    // EM resolution #7: NO calibration badge / claim
    expect(el.shadowRoot!.textContent?.toLowerCase()).not.toContain('calibrat');

    // Switch to disabled instance -> usable badge must say "not usable"
    el.boundInstanceName = 'disabled-inst';
    el.boundInstanceMeta = SAMPLE_INSTANCE_DISABLED;
    el.allowlistedNames = ['disabled-inst'];
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-avail-badge="usable"]')?.textContent?.trim()).toBe(
      'not usable'
    );
  });

  it('computes C1 metric overlap: blocks empty range on save, allows floor>=0.9/verdict>=0.8 and cross-metric floors', async () => {
    // Valid overlapping same-metric example (C1): floor >= 0.9 with verdict >= 0.8 -> [0.9, 1]
    const valid = computeMetricOverlap({
      metric: 'p_top',
      op: '>=',
      threshold: 0.8,
      floor: { metric: 'p_top', op: '>=', value: 0.9 },
      domainMin: 0,
      domainMax: 1,
    });
    expect(valid.kind).toBe('same_metric');
    expect(valid.empty).toBe(false);
    expect(valid.rangeLabel).toContain('[0.9, 1]');

    // Empty intersection: floor >= 0.9 with verdict < 0.8
    const empty = computeMetricOverlap({
      metric: 'p_top',
      op: '<',
      threshold: 0.8,
      floor: { metric: 'p_top', op: '>=', value: 0.9 },
      domainMin: 0,
      domainMax: 1,
    });
    expect(empty.kind).toBe('same_metric');
    expect(empty.empty).toBe(true);

    // Cross-metric: never blocks, displays both conditions
    const cross = computeMetricOverlap({
      metric: 'p_top',
      op: '>=',
      threshold: 0.8,
      floor: { metric: 'margin', op: '>=', value: 0.2 },
      domainMin: 0,
      domainMax: 1,
    });
    expect(cross.kind).toBe('cross_metric');
    expect(cross.empty).toBe(false);
    expect(cross.rangeLabel).toContain('margin >= 0.2');
    expect(cross.rangeLabel).toContain('p_top >= 0.8');

    // Verify form blocks POST/PATCH when overlap is empty (zero save fetches)
    const saveFetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = toUrl(input);
      if (url.endsWith('/available-instances') || url.endsWith('/instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
      }
      return Promise.resolve(jsonResponse({ id: 'pol-1' }));
    });

    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      form.policy = {
        id: 'pol-overlap',
        project_id: 'proj-1',
        name: 'overlap-test',
        enabled: true,
        mode: 'shadow',
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true } },
        steps: [
          {
            id: 'j1',
            role: 'judgment',
            dialect: 'system_one',
            system_one: SAMPLE_JUDGMENT_SPEC,
            verdict_mapping: {
              question: 'is_secret',
              answer_match: { bool: true },
              metric: 'p_top',
              op: '<',
              threshold: 0.8,
              verdict: 'reject',
              floor: { metric: 'p_top', op: '>=', value: 0.9 },
            },
          },
        ],
        on_uncertain: 'admit',
        on_failed: 'reject',
        revision: 1,
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      };
      document.body.appendChild(form);
      await form.updateComplete;
      saveFetchSpy.mockClear();

      await form.handleSave();
      await form.updateComplete;

      // Save was blocked client-side: no POST/PATCH sent to message-policies
      const mutationCalls = saveFetchSpy.mock.calls.filter(([url, init]) => {
        const u = toUrl(url);
        const method = (init?.method ?? 'GET').toUpperCase();
        return u.includes('/message-policies') && (method === 'POST' || method === 'PATCH');
      });
      expect(mutationCalls).toHaveLength(0);
      expect(form.shadowRoot!.querySelector('[data-form-error]')?.textContent).toContain(
        'Empty range'
      );
    } finally {
      saveFetchSpy.mockRestore();
    }
  });
});

describe('U2b: hub.system_one off, missing step_kind admission, and A2 403/404 discovery fallback', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('hides judgment controls, makes zero A2/allowlist calls when hub.system_one is off, and preserves existing judgment steps read-only', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    try {
      const existingJudgment: MessagePolicyStep = {
        id: 'j1',
        role: 'judgment',
        dialect: 'system_one',
        system_one: SAMPLE_JUDGMENT_SPEC,
        verdict_mapping: {
          question: 'is_secret',
          answer_match: { bool: true },
          metric: 'p_top',
          op: '>=',
          threshold: 0.8,
          verdict: 'reject',
        },
      };
      const policy: MessagePolicy = {
        id: 'pol-s1-off',
        project_id: 'proj-1',
        name: 's1-off-policy',
        enabled: true,
        mode: 'shadow',
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true } },
        steps: [existingJudgment],
        on_uncertain: 'admit',
        on_failed: 'reject',
        revision: 4,
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      };

      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = false;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      form.policy = policy;
      document.body.appendChild(form);
      await form.updateComplete;

      // Zero judgment add controls and zero A2/allowlist calls
      expect(form.shadowRoot!.querySelector('[data-add-judgment-step]')).toBeNull();
      expect(fetchSpy).not.toHaveBeenCalled();

      // Test panel also hides synthetic judgment inputs and live test button when systemOneEnabled is false
      const panel = document.createElement(
        'scion-message-policy-test-panel'
      ) as ScionMessagePolicyTestPanel;
      panel.projectId = 'proj-1';
      panel.policy = policy;
      panel.systemOneEnabled = false;
      panel.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(panel);
      await panel.updateComplete;

      expect(panel.shadowRoot!.querySelector('[data-synthetic-judgments-section]')).toBeNull();
      expect(panel.shadowRoot!.querySelector('[data-open-live-test-dialog]')).toBeNull();
      expect(fetchSpy).not.toHaveBeenCalled();
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('hides judgment controls when chain_authoring omits judgment/system_one (pre-P4+P5, disabled, or absent)', async () => {
    expect(hasJudgmentStepAdmission(W_PRESENT_CHAIN_CAPABILITIES, true)).toBe(false);
    expect(hasJudgmentStepAdmission(DISABLED_CHAIN_CAPABILITIES, true)).toBe(false);
    expect(hasJudgmentStepAdmission(sanitizeChainAuthoringCapabilities(undefined), true)).toBe(
      false
    );

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(jsonResponse({ presets: [] }));
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      expect(form.shadowRoot!.querySelector('[data-add-judgment-step]')).toBeNull();
      const s1Calls = fetchSpy.mock.calls.filter(([u]) => {
        const url = typeof u === 'string' ? u : u instanceof URL ? u.toString() : u.url;
        return url.includes('/system-one/');
      });
      expect(s1Calls).toHaveLength(0);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('falls back gracefully on A2 403/404 and empty allowlist without speculating native metrics', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = toUrl(input);
      if (url.endsWith('/available-instances')) {
        return Promise.resolve(jsonResponse({ error: 'forbidden' }, 403));
      }
      if (url.endsWith('/instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
      }
      return Promise.resolve(jsonResponse({}));
    });

    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);

      await vi.waitFor(() => {
        expect(form.shadowRoot!.querySelector('[data-no-providers-allowed-notice]')).not.toBeNull();
      });

      // Non-binder metric fallback: portable metrics only, zero speculated native metrics
      const nonBinderMetrics = buildAvailableMetrics({
        questionType: 'binary',
        discoveryAvailable: false,
        portableMetrics: P45_JUDGMENT_CHAIN_CAPABILITIES.judgment_mapping!.portable_metrics,
      });
      expect(nonBinderMetrics.every((m) => m.kind === 'portable')).toBe(true);
      expect(nonBinderMetrics.map((m) => m.name)).toEqual(['p_top', 'margin', 'norm_entropy']);
    } finally {
      fetchSpy.mockRestore();
    }
  });
});

describe('U2b: Base B I1-I3 security invariants and synthetic/live /test (SYN)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('enforces Base B I1-I3 for P4+P5 reason/dialect tokens, unknown fallback, cap, and no-body invariant', async () => {
    expect(Object.isFrozen(POLICY_TRACE_REASON_LABELS)).toBe(true);
    expect(Object.isFrozen(POLICY_TRACE_DIALECT_LABELS)).toBe(true);
    expect(Object.isFrozen(POLICY_TRACE_OUTCOME_LABELS)).toBe(true);
    expect(Object.isFrozen(POLICY_TRACE_ROLE_LABELS)).toBe(true);

    expect(POLICY_TRACE_DIALECT_LABELS.system_one_synthetic?.label).toBe('System One (synthetic)');
    expect(POLICY_TRACE_REASON_LABELS.admitted_input_key_unavailable?.label).toBe(
      'Admitted input key unavailable'
    );
    expect(POLICY_TRACE_REASON_LABELS.below_floor?.label).toBe('Below floor');
    expect(POLICY_TRACE_OUTCOME_LABELS['reject:mapping']?.label).toBe('Reject (mapping)');
    expect(POLICY_TRACE_OUTCOME_LABELS['outcome:on_uncertain:below_floor']?.label).toBe(
      'On uncertain (Below floor)'
    );

    // Oversized steps array capped at MAX_TRACE_STEPS (I3)
    const manySteps = Array.from({ length: MAX_TRACE_STEPS + 5 }, (_, i) => ({
      index: i,
      id: `javascript:alert(${i})`,
      role: 'judgment',
      dialect: 'system_one_synthetic',
      executed: i < 2,
      class: 'uncertain',
      consumer_handling: 'outcome:on_uncertain:unmapped_future_token',
      reason: 'unmapped_future_token',
      duration_ms: 12,
    }));

    const adapted = adaptTestResponseToStepTrace({
      policy_name: 'cap-test',
      mode: 'shadow',
      surface: 'agent_to_user',
      scope_matched: true,
      class: 'uncertain',
      outcome: 'admit',
      action: 'shadow',
      elapsed_ms: 25,
      body_bytes: 10,
      body_truncated: false,
      through: 1,
      verdict: 'allow',
      steps: manySteps,
    });

    expect(adapted.truncated).toBe(true);
    expect(adapted.steps).toHaveLength(MAX_TRACE_STEPS);

    const traceEl = document.createElement('scion-step-trace') as ScionStepTrace;
    traceEl.steps = adapted.steps;
    traceEl.unexecuted = adapted.unexecuted;
    traceEl.outcomeLabels = POLICY_TRACE_OUTCOME_LABELS;
    traceEl.reasonLabels = POLICY_TRACE_REASON_LABELS;
    traceEl.roleLabels = POLICY_TRACE_ROLE_LABELS;
    traceEl.dialectLabels = POLICY_TRACE_DIALECT_LABELS;
    traceEl.mode = 'expanded';
    document.body.appendChild(traceEl);
    await traceEl.updateComplete;

    // I1: unmapped token renders "unknown" (never raw server token)
    expect(traceEl.shadowRoot!.textContent).not.toContain('unmapped_future_token');
    expect(traceEl.shadowRoot!.textContent?.toLowerCase()).toContain('unknown');

    // I2: step IDs never bound to href or src
    expect(traceEl.shadowRoot!.querySelectorAll('[href], [src]')).toHaveLength(0);
  });

  it('sends synthetic step_judgments for EVERY judgment step, renders unreached steps and observed in test panel only', async () => {
    const capturedBodies: TestMessagePolicyRequest[] = [];
    const secretSampleBody = 'TOP-SECRET-BODY-NEVER-ECHOED';

    const testResp: TestMessagePolicyResponse = {
      policy_name: 'two-step-judgment',
      mode: 'enforce',
      surface: 'agent_to_user',
      scope_matched: true,
      class: 'violation',
      outcome: 'reject',
      action: 'rejected',
      elapsed_ms: 14,
      body_bytes: secretSampleBody.length,
      body_truncated: false,
      through: 0,
      deciding_step: { id: 'j1', role: 'judgment' },
      verdict: 'reject',
      steps: [
        {
          index: 0,
          id: 'j1',
          role: 'judgment',
          dialect: 'system_one_synthetic',
          executed: true,
          synthetic: true,
          class: 'pass',
          consumer_handling: 'reject:mapping',
          observed: 0.93,
          duration_ms: 10,
        },
        {
          index: 1,
          id: 'j2',
          role: 'judgment',
          dialect: 'system_one_synthetic',
          executed: false,
          synthetic: true,
        },
      ],
    };

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      capturedBodies.push(JSON.parse(toBodyText(init?.body)) as TestMessagePolicyRequest);
      return Promise.resolve(jsonResponse(testResp));
    });

    try {
      const policy: MessagePolicy = {
        id: 'pol-synth',
        project_id: 'proj-1',
        name: 'two-step-judgment',
        enabled: true,
        mode: 'enforce',
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true } },
        steps: [
          {
            id: 'j1',
            role: 'judgment',
            dialect: 'system_one',
            system_one: SAMPLE_JUDGMENT_SPEC,
            verdict_mapping: {
              question: 'is_secret',
              answer_match: { bool: true },
              metric: 'p_top',
              op: '>=',
              threshold: 0.8,
              verdict: 'reject',
            },
          },
          {
            id: 'j2',
            role: 'judgment',
            dialect: 'system_one',
            system_one: SAMPLE_JUDGMENT_SPEC,
          },
        ],
        on_uncertain: 'admit',
        on_failed: 'reject',
        revision: 1,
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      };

      const panel = document.createElement(
        'scion-message-policy-test-panel'
      ) as ScionMessagePolicyTestPanel;
      panel.projectId = 'proj-1';
      panel.policy = policy;
      panel.systemOneEnabled = true;
      panel.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(panel);
      await panel.updateComplete;

      const ta = panel.shadowRoot!.querySelector('[data-test-sample-body]') as HTMLTextAreaElement;
      ta.value = secretSampleBody;
      ta.dispatchEvent(new Event('input'));
      await panel.updateComplete;

      const runBtn = panel.shadowRoot!.querySelector('[data-run-synthetic-test]') as HTMLElement;
      runBtn.click();
      await vi.waitFor(() => {
        expect(panel.shadowRoot!.querySelector('[data-test-result]')).not.toBeNull();
      });

      // Synthetic mode MUST send step_judgments for EVERY judgment step (j1 AND j2)
      expect(capturedBodies).toHaveLength(1);
      expect(Object.keys(capturedBodies[0].sample.step_judgments ?? {}).sort()).toEqual([
        'j1',
        'j2',
      ]);

      // Observed is displayed in test panel, sample body is NEVER echoed in result card
      expect(panel.shadowRoot!.querySelector('[data-test-observed="j1"]')?.textContent).toContain(
        '0.93'
      );
      expect(panel.shadowRoot!.querySelector('[data-test-met="j1"]')?.textContent?.trim()).toBe(
        'met'
      );
      expect(panel.shadowRoot!.querySelector('[data-test-result]')?.textContent).not.toContain(
        secretSampleBody
      );

      // Helper unit check: buildSyntheticStepJudgmentsPayload covers every judgment step even with empty drafts
      const built = buildSyntheticStepJudgmentsPayload(policy.steps!, {});
      expect(Object.keys(built).sort()).toEqual(['j1', 'j2']);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('gates live /test behind confirmation dialog, sends nothing on cancel, and displays 429 Retry-After', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(() =>
      Promise.resolve(
        jsonResponse({ error: { code: 'rate_limited', message: 'rate limit exceeded' } }, 429, {
          'Retry-After': '42',
        })
      )
    );

    try {
      const policy: MessagePolicy = {
        id: 'pol-live',
        project_id: 'proj-1',
        name: 'live-judgment',
        enabled: true,
        mode: 'shadow',
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true } },
        steps: [
          {
            id: 'j1',
            role: 'judgment',
            dialect: 'system_one',
            system_one: SAMPLE_JUDGMENT_SPEC,
          },
        ],
        on_uncertain: 'admit',
        on_failed: 'reject',
        revision: 1,
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      };

      const panel = document.createElement(
        'scion-message-policy-test-panel'
      ) as ScionMessagePolicyTestPanel;
      panel.projectId = 'proj-1';
      panel.policy = policy;
      panel.systemOneEnabled = true;
      panel.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(panel);
      await panel.updateComplete;

      // Opening the dialog sends NOTHING
      const openBtn = panel.shadowRoot!.querySelector(
        '[data-open-live-test-dialog]'
      ) as HTMLElement;
      openBtn.click();
      await panel.updateComplete;
      expect(fetchSpy).not.toHaveBeenCalled();

      // Dialog states §2(d) facts
      const facts =
        panel.shadowRoot!.querySelector('[data-live-test-confirm-facts]')?.textContent ?? '';
      expect(facts.toLowerCase()).toContain('cost');
      expect(facts.toLowerCase()).toContain('no automatic retry');
      expect(facts).toContain('project.secret_read');
      expect(facts).toContain('30 requests per minute');

      // Cancel sends NOTHING
      const cancelBtn = panel.shadowRoot!.querySelector('[data-live-test-cancel]') as HTMLElement;
      cancelBtn.click();
      await panel.updateComplete;
      expect(fetchSpy).not.toHaveBeenCalled();

      // Confirm sends live request (WITHOUT step_judgments) and surfaces 429 Retry-After
      openBtn.click();
      await panel.updateComplete;
      const confirmBtn = panel.shadowRoot!.querySelector('[data-live-test-confirm]') as HTMLElement;
      confirmBtn.click();
      await vi.waitFor(() => {
        expect(panel.shadowRoot!.querySelector('[data-test-error]')).not.toBeNull();
      });

      expect(fetchSpy).toHaveBeenCalledTimes(1);
      const sentBody = JSON.parse(toBodyText(fetchSpy.mock.calls[0][1]?.body)) as {
        sample?: { step_judgments?: unknown };
      };
      expect(sentBody.sample?.step_judgments).toBeUndefined();

      const errEl = panel.shadowRoot!.querySelector('[data-test-error]')!;
      expect(errEl.getAttribute('data-rate-limit-retry')).toBe('42');
      expect(errEl.textContent).toContain('42s');
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('R1: pins dialect to role when driving [data-step-dialect] in both directions and prevents cap bypass', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = toUrl(input);
      if (url.endsWith('/available-instances')) {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: [SAMPLE_INSTANCE_COMPLETE] })
        );
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: ['gemini-main'] }));
    });

    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = { ...P45_JUDGMENT_CHAIN_CAPABILITIES, max_judgment_steps: 1 };
      document.body.appendChild(form);
      await form.updateComplete;

      // Add 1 judgment step via F3 card header so we have row 0 (CEL violation) and row 1 (System One judgment) at cap (1 of 1)
      const editor = await addJudgmentStepViaCard(form);
      expect(editor.steps).toHaveLength(2);
      expect(editor.steps[0]).toMatchObject({ role: 'violation', dialect: 'cel' });
      expect(editor.steps[1]).toMatchObject({ role: 'judgment', dialect: 'system_one' });

      // Direction 1 (at cap 1 of 1): attempting to switch CEL violation row 0's dialect select -> system_one
      // must be rejected (remains violation/cel, cap stays 1 of 1)
      const celDialectSelect = editor.shadowRoot!.querySelector(
        '[data-step-dialect="0"]'
      ) as HTMLSelectElement;
      expect(celDialectSelect).not.toBeNull();
      celDialectSelect.value = 'system_one';
      celDialectSelect.dispatchEvent(
        new CustomEvent('sl-change', { bubbles: true, composed: true })
      );
      await form.updateComplete;
      await editor.updateComplete;

      expect(editor.steps[0]).toMatchObject({ role: 'violation', dialect: 'cel' });
      expect(
        form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim()
      ).toBe('0 of 1 allowed judgment steps remaining');

      // Direction 2 (F3 pinned pair switch): switching judgment row 1's dialect select -> cel
      // must keep the pair pinned by switching role to violation (never mismatched judgment/cel)
      const judgmentDialectSelect = editor.shadowRoot!.querySelector(
        '[data-step-dialect="1"]'
      ) as HTMLSelectElement;
      expect(judgmentDialectSelect).not.toBeNull();
      judgmentDialectSelect.value = 'cel';
      judgmentDialectSelect.dispatchEvent(
        new CustomEvent('sl-change', { bubbles: true, composed: true })
      );
      await form.updateComplete;
      await editor.updateComplete;

      expect(editor.steps[1]).toMatchObject({ role: 'violation', dialect: 'cel' });
      expect(
        form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim()
      ).toBe('1 of 1 allowed judgment steps remaining');
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('R2: sends sample.step_judgments for all judgment steps on synthetic test even when hub.system_one is off, and blocks empty-ID judgment steps', async () => {
    const capturedBodies: TestMessagePolicyRequest[] = [];
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      capturedBodies.push(JSON.parse(toBodyText(init?.body)) as TestMessagePolicyRequest);
      return Promise.resolve(
        jsonResponse({
          policy_name: 'two-judgment-off',
          mode: 'shadow',
          surface: 'agent_to_user',
          scope_matched: true,
          class: 'pass',
          outcome: 'admit',
          action: 'shadow',
          elapsed_ms: 5,
          body_bytes: 0,
          body_truncated: false,
          steps: [],
        })
      );
    });

    try {
      const policy: MessagePolicy = {
        id: 'pol-r2',
        project_id: 'proj-1',
        name: 'two-judgment-off',
        enabled: true,
        mode: 'shadow',
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true } },
        steps: [
          { id: 'j1', role: 'judgment', dialect: 'system_one', system_one: SAMPLE_JUDGMENT_SPEC },
          { id: 'j2', role: 'judgment', dialect: 'system_one', system_one: SAMPLE_JUDGMENT_SPEC },
        ],
        on_uncertain: 'admit',
        on_failed: 'reject',
        revision: 1,
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      };

      const panel = document.createElement(
        'scion-message-policy-test-panel'
      ) as ScionMessagePolicyTestPanel;
      panel.projectId = 'proj-1';
      panel.policy = policy;
      panel.systemOneEnabled = false;
      panel.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(panel);
      await panel.updateComplete;

      // Press Run synthetic test with systemOneEnabled = false -> MUST still attach step_judgments for j1 and j2
      const runBtn = panel.shadowRoot!.querySelector('[data-run-synthetic-test]') as HTMLElement;
      runBtn.click();
      await vi.waitFor(() => {
        expect(panel.shadowRoot!.querySelector('[data-test-result]')).not.toBeNull();
      });
      expect(capturedBodies).toHaveLength(1);
      expect(Object.keys(capturedBodies[0].sample.step_judgments ?? {}).sort()).toEqual([
        'j1',
        'j2',
      ]);

      // Empty-ID judgment step must be blocked client-side (zero additional fetches)
      panel.policy = {
        ...policy,
        id: 'pol-r2-empty-id',
        steps: [
          { id: '', role: 'judgment', dialect: 'system_one', system_one: SAMPLE_JUDGMENT_SPEC },
        ],
      };
      await panel.updateComplete;
      runBtn.click();
      await panel.updateComplete;
      expect(capturedBodies).toHaveLength(1);
      expect(panel.shadowRoot!.querySelector('[data-test-error]')?.textContent).toContain(
        'non-empty step ID'
      );
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('R3: default "+ Judgment" scaffold uses only strict server Envelope/Spec/Question keys (instructions, no prompt)', async () => {
    const allowedEnvelopeKeys = new Set([
      'dialect',
      'spec',
      'inputs',
      'payload_paths',
      'params',
      'on_oversize',
      'timeout',
    ]);
    const allowedQuestionKeys = new Set([
      'id',
      'type',
      'instructions',
      'criteria',
      'options',
      'options_from',
      'extra_options',
      'levels',
    ]);

    for (const k of Object.keys(DEFAULT_JUDGMENT_SPEC)) {
      expect(allowedEnvelopeKeys.has(k)).toBe(true);
    }
    expect(DEFAULT_JUDGMENT_SPEC.spec.version).toBe(1);
    expect(DEFAULT_JUDGMENT_SPEC.inputs).toEqual(['message.body']);
    expect(DEFAULT_JUDGMENT_SPEC.spec.questions).toHaveLength(1);

    const q = DEFAULT_JUDGMENT_SPEC.spec.questions[0];
    for (const k of Object.keys(q)) {
      expect(allowedQuestionKeys.has(k)).toBe(true);
    }
    expect(Object.prototype.hasOwnProperty.call(q, 'prompt')).toBe(false);
    expect(typeof q.instructions).toBe('string');
    expect(q.instructions.trim().length).toBeGreaterThan(0);

    // Also verify clicking "+ Judgment" in the form produces this exact schema-valid scaffold
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      await addJudgmentStepViaCard(form);

      const inline = form.getInlineSpec();
      const jStep = inline.steps.find((s) => s.role === 'judgment');
      expect(jStep?.system_one).toEqual(DEFAULT_JUDGMENT_SPEC);
    } finally {
      fetchSpy.mockRestore();
    }
  });
});

describe('U2b follow-up: R-F chain_disabled, ID reconciliation, empty-spec binding, and form-level Base A wiring', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('Item 1 (R-F): excludes chain_disabled from selectable options for new entries, keeps trace label, and preserves stored key untouched on save', async () => {
    expect(KNOWN_CEL_FAILURE_REASONS).not.toContain('chain_disabled');
    expect(KNOWN_SYSTEM_ONE_FAILURE_REASONS).not.toContain('chain_disabled');
    expect(POLICY_TRACE_REASON_LABELS.chain_disabled?.label).toBe('Chains disabled');

    let capturedPatchBody: Record<string, unknown> | undefined;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = toUrl(input);
      if (init?.method === 'PATCH') {
        capturedPatchBody = JSON.parse(toBodyText(init.body)) as Record<string, unknown>;
        return Promise.resolve(jsonResponse({ id: 'pol-rf', revision: 2 }, 200));
      }
      if (url.endsWith('/available-instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
      }
      if (url.endsWith('/instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
      }
      return Promise.resolve(jsonResponse({}));
    });

    try {
      // 1) New policy: adding an override does not offer `chain_disabled` (CEL-only or with judgment)
      const newForm = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      newForm.projectId = 'proj-1';
      newForm.systemOneEnabled = true;
      newForm.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(newForm);
      await newForm.updateComplete;

      (newForm.shadowRoot!.querySelector('[data-failure-section-toggle]') as HTMLElement).click();
      await newForm.updateComplete;
      (newForm.shadowRoot!.querySelector('[data-add-failed-reason]') as HTMLElement).click();
      await newForm.updateComplete;
      const newRow = newForm.shadowRoot!.querySelector('[data-failed-reason-row="0"]')!;
      const newOptions = Array.from(
        newRow.querySelectorAll('sl-select:first-of-type sl-option')
      ).map((el) => el.getAttribute('value'));
      expect(newOptions).not.toContain('chain_disabled');

      // 2) Existing policy with stored `chain_disabled` key: renders on its row, new row doesn't offer it,
      // and saving the policy preserves `chain_disabled` untouched in `on_failed_reasons`.
      const existingPolicy: MessagePolicy = {
        id: 'pol-rf',
        project_id: 'proj-1',
        name: 'stored-chain-disabled',
        description: 'before edit',
        enabled: true,
        mode: 'enforce',
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true } },
        steps: [{ id: 'violation', role: 'violation', dialect: 'cel', expr: 'true' }],
        on_failed: 'reject',
        on_failed_reasons: { chain_disabled: 'admit' },
        revision: 1,
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      };

      const editForm = document.createElement(
        'scion-message-policy-form'
      ) as ScionMessagePolicyForm;
      editForm.projectId = 'proj-1';
      editForm.policy = existingPolicy;
      editForm.systemOneEnabled = false;
      editForm.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      document.body.appendChild(editForm);
      await editForm.updateComplete;

      (editForm.shadowRoot!.querySelector('[data-failure-section-toggle]') as HTMLElement).click();
      await editForm.updateComplete;

      const storedRow = editForm.shadowRoot!.querySelector('[data-failed-reason-row="0"]')!;
      const storedSelects = storedRow.querySelectorAll('sl-select');
      const storedReasonSelect = storedSelects[0] as HTMLSelectElement;
      const storedOutcomeSelect = storedSelects[1] as HTMLSelectElement;
      expect(storedReasonSelect.value).toBe('chain_disabled');
      // Stored retired-key row must include its own <sl-option> so it does not render blank
      const storedReasonOptions = Array.from(storedReasonSelect.querySelectorAll('sl-option')).map(
        (el) => el.getAttribute('value')
      );
      expect(storedReasonOptions).toContain('chain_disabled');
      // Retired-key row locks outcome select so flipping admit<->reject cannot trigger R-F 400
      expect(storedOutcomeSelect.hasAttribute('disabled')).toBe(true);

      // Adding a second override must NOT offer `chain_disabled` on the new row, and its outcome is editable
      (editForm.shadowRoot!.querySelector('[data-add-failed-reason]') as HTMLElement).click();
      await editForm.updateComplete;
      const addedRow = editForm.shadowRoot!.querySelector('[data-failed-reason-row="1"]')!;
      const addedSelects = addedRow.querySelectorAll('sl-select');
      const addedOptions = Array.from(addedSelects[0].querySelectorAll('sl-option')).map((el) =>
        el.getAttribute('value')
      );
      expect(addedOptions).not.toContain('chain_disabled');
      expect(addedSelects[1].hasAttribute('disabled')).toBe(false);

      // Remove the newly added row so only the stored `chain_disabled` remains, then save
      (addedRow.querySelector('sl-icon-button[name="trash"]') as HTMLElement).click();
      await editForm.updateComplete;

      const formEl = editForm.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(() => {
        expect(capturedPatchBody).toBeDefined();
      });
      expect(capturedPatchBody!.on_failed_reasons).toEqual({ chain_disabled: 'admit' });
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('Item 2: reconcileChainStepChanges keys by step id so moves and deletes next to unknown pairs do not duplicate or drop steps', () => {
    const stepA: MessagePolicyStep = { id: 'a', role: 'guard', dialect: 'cel', expr: 'true' };
    const stepB: MessagePolicyStep = { id: 'b', role: 'violation', dialect: 'cel', expr: 'false' };
    const stepX: MessagePolicyStep = {
      id: 'x',
      role: 'violation',
      dialect: 'future_dialect',
      expr: 'x',
    };

    // Move: [A, X] -> [X, A] must preserve [X, A] (not duplicate A and drop X)
    const moved = reconcileChainStepChanges([stepA, stepX], [stepX, stepA], 2);
    expect(moved).toEqual([stepX, stepA]);

    // Delete: [A, B, X] -> [B, X] must preserve [B, X] (not duplicate B and drop X)
    const deleted = reconcileChainStepChanges([stepA, stepB, stepX], [stepB, stepX], 2);
    expect(deleted).toEqual([stepB, stepX]);

    // In-place invalid dialect switch on a known valid row is still rejected
    const mutatedA: MessagePolicyStep = { ...stepA, dialect: 'system_one' };
    const rejected = reconcileChainStepChanges([stepA, stepX], [mutatedA, stepX], 2);
    expect(rejected).toEqual([stepA, stepX]);

    // F1: duplicate step IDs on an in-place forbidden dialect switch must restore the same-slot row
    // without duplicating the later row or dropping the earlier one.
    const dupA: MessagePolicyStep = { id: 'dup', role: 'guard', dialect: 'cel', expr: 'A' };
    const dupB: MessagePolicyStep = { id: 'dup', role: 'violation', dialect: 'cel', expr: 'B' };
    const mutatedDupA: MessagePolicyStep = { ...dupA, dialect: 'system_one' };
    const dupReconciled = reconcileChainStepChanges([dupA, dupB], [mutatedDupA, dupB], 2);
    expect(dupReconciled).toEqual([dupA, dupB]);
    expect(dupReconciled.map((s) => s.expr)).toEqual(['A', 'B']);
  });

  it('Item 3: updateSpecBoundInstance on empty spec emits a valid minimal Envelope with 1 question (never questions: [])', () => {
    expect(updateSpecBoundInstance('', undefined)).toBe('');

    const bound = updateSpecBoundInstance('', 'synth-inst');
    const parsed = JSON.parse(bound) as {
      spec: {
        version: number;
        binding?: { instance?: string };
        questions: Array<Record<string, unknown>>;
      };
      inputs: string[];
    };
    expect(parsed.spec.version).toBe(1);
    expect(parsed.spec.binding).toEqual({ instance: 'synth-inst' });
    expect(parsed.spec.questions).toHaveLength(1);
    expect(parsed.spec.questions[0]).toEqual({
      id: 'q1',
      type: 'binary',
      instructions: 'Evaluate whether this message violates the policy.',
    });
    expect(Object.prototype.hasOwnProperty.call(parsed.spec.questions[0], 'prompt')).toBe(false);
    expect(parsed.inputs).toEqual(['message.body']);
  });

  it('Item 5a: mounts <scion-judgment-verdict-controls> inside Base A <scion-step-list-editor> via .rowSlots', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = await addJudgmentStepViaCard(form);

      const controls = editor.shadowRoot!.querySelector(
        'scion-judgment-verdict-controls'
      ) as ScionJudgmentVerdictControls | null;
      expect(controls).not.toBeNull();
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('Item 5b: mounted verdict controls wire verdict-mapping-changed through Base A into form payload and render server verdictFieldErrors', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = toUrl(input);
      if (init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse(
            {
              error: {
                code: 'invalid_verdict_mapping',
                message: 'threshold must be in [0, 1]',
                details: { field: 'steps[1].verdict_mapping.threshold' },
              },
            },
            400
          )
        );
      }
      if (url.endsWith('/available-instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
      }
      if (url.endsWith('/instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
      }
      return Promise.resolve(jsonResponse({}));
    });

    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      // Set policy name so client-side validation passes on submit
      const nameInput = form.shadowRoot!.querySelector('[data-input-name]') as HTMLInputElement;
      nameInput.value = 'form-wiring-test';
      nameInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));

      // Add a judgment step (row 1) via F3 card header
      const editor = await addJudgmentStepViaCard(form);

      const controls = editor.shadowRoot!.querySelector(
        'scion-judgment-verdict-controls'
      ) as ScionJudgmentVerdictControls;
      expect(controls).not.toBeNull();
      await controls.updateComplete;

      // Toggle verdict mapping ON inside the mounted controls -> must flow into form payload
      const enableToggle = controls.shadowRoot!.querySelector(
        '[data-vm-enable-toggle]'
      ) as HTMLElement & { checked: boolean };
      expect(enableToggle).not.toBeNull();
      enableToggle.checked = true;
      enableToggle.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await controls.updateComplete;
      await form.updateComplete;

      const inline = form.getInlineSpec();
      const jStep = inline.steps.find((s) => s.role === 'judgment');
      expect(jStep?.verdict_mapping).toEqual({
        question: 'q1',
        answer_match: { bool: true },
        metric: 'p_top',
        op: '>=',
        threshold: 0.8,
        verdict: 'reject',
      });

      // Submit form -> server returns 400 invalid_verdict_mapping on steps[1].verdict_mapping.threshold
      // -> must render [data-vm-error="threshold"] inside the mounted controls
      const formEl = form.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));

      await vi.waitFor(async () => {
        await form.updateComplete;
        await editor.updateComplete;
        await controls.updateComplete;
        const errEl = controls.shadowRoot!.querySelector('[data-vm-error="threshold"]');
        expect(errEl).not.toBeNull();
        expect(errEl?.textContent).toContain('threshold must be in [0, 1]');
      });
    } finally {
      fetchSpy.mockRestore();
    }
  });
});

describe('Editor revision (F3/F4/F5/F7/F8, Step ID token validation, and shared 1.5 s budget warning)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('F3 + F6-ready cap: single "+ Add step" button, no "+ Judgment"/"Add CEL step", respects max_judgment_steps = max_steps (3+ judgment steps allowed) and shows verbatim 1.5 s budget warning at 2+', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const equalMaxCaps: ChainAuthoringCapabilities = {
        ...P45_JUDGMENT_CHAIN_CAPABILITIES,
        max_steps: 8,
        max_judgment_steps: 8,
      };
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = equalMaxCaps;
      document.body.appendChild(form);
      await form.updateComplete;

      // Single "+ Add step" button inside Base A; no separate "+ Judgment" or "Add CEL step"
      expect(form.shadowRoot!.querySelector('[data-add-judgment-step]')).toBeNull();
      expect(
        form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim()
      ).toBe('8 of 8 allowed judgment steps remaining');
      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;
      const addBtn = editor.shadowRoot!.querySelector('[data-add-step]') as HTMLElement;
      expect(addBtn).not.toBeNull();
      expect(addBtn.textContent?.trim()).toBe('Add step');

      // Add 3 judgment steps via the card header Role select (proves no hard-coded max of 2)
      await addJudgmentStepViaCard(form);
      await addJudgmentStepViaCard(form);
      await addJudgmentStepViaCard(form);

      const jSteps = editor.steps.filter((s) => s.role === 'judgment');
      expect(jSteps).toHaveLength(3);
      expect(jSteps.every((s) => s.dialect === 'system_one')).toBe(true);
      expect(jSteps.map((s) => s.id)).toEqual(['judgment_1', 'judgment_2', 'judgment_3']);

      // Verbatim 1.5 s shared budget warning visible at 2+ judgment steps
      const warning = form.shadowRoot!.querySelector('[data-two-judgment-time-warning]');
      expect(warning).not.toBeNull();
      expect(warning?.textContent?.replace(/\s+/g, ' ').trim()).toBe(
        'Judgment steps in this policy run one after another within a shared 1.5 s budget; later steps may time out and follow the failure setting.'
      );

      // F1: Recipient kinds checkboxes removed
      expect(form.shadowRoot!.querySelectorAll('[data-recipient-kind]')).toHaveLength(0);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('F1: removes Recipient kinds control, never sends scope.recipient.kinds, ignores legacy kinds on GET, and offers/writes recipient.agent_ids only for agent_dm/mention_delivery', async () => {
    const capturedPayloads: Array<{ method: string; body: Record<string, unknown> }> = [];
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      const method = init?.method ?? 'GET';
      if (method === 'POST' || method === 'PATCH') {
        capturedPayloads.push({
          method,
          body: JSON.parse(toBodyText(init?.body)) as Record<string, unknown>,
        });
        return Promise.resolve(
          jsonResponse({ id: 'pol-f1', revision: 2 }, method === 'POST' ? 201 : 200)
        );
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
    });

    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = false;
      form.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      form.agents = [
        { id: 'agent-1', name: 'worker-a', slug: 'worker-a' },
        { id: 'agent-2', name: 'worker-b', slug: 'worker-b' },
      ];
      document.body.appendChild(form);
      await form.updateComplete;

      // No Recipient kinds controls anywhere
      expect(form.shadowRoot!.querySelectorAll('[data-recipient-kind]')).toHaveLength(0);

      // Default surface is agent_to_user -> specific recipient agents picker is NOT offered
      expect(form.shadowRoot!.querySelector('[data-input-recipient-agents]')).toBeNull();

      // Enable agent_dm surface -> specific recipient agents picker IS offered
      const dmCheckbox = form.shadowRoot!.querySelector(
        '[data-surface-checkbox="agent_dm"]'
      ) as HTMLElement & { checked: boolean };
      expect(dmCheckbox).not.toBeNull();
      dmCheckbox.checked = true;
      dmCheckbox.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;

      const recipientSelect = form.shadowRoot!.querySelector(
        '[data-input-recipient-agents]'
      ) as HTMLElement & { value: string[] };
      expect(recipientSelect).not.toBeNull();
      recipientSelect.value = ['agent-2'];
      recipientSelect.dispatchEvent(
        new CustomEvent('sl-change', { bubbles: true, composed: true })
      );
      await form.updateComplete;

      // Submit create -> writes scope.recipient.agent_ids and NEVER scope.recipient.kinds
      const nameInput = form.shadowRoot!.querySelector('[data-input-name]') as HTMLInputElement;
      nameInput.value = 'f1-dm-policy';
      nameInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      const formEl = form.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(() => {
        expect(capturedPayloads).toHaveLength(1);
      });

      const createScope = capturedPayloads[0].body.scope as {
        surfaces: string[];
        recipient?: Record<string, unknown>;
      };
      expect(createScope.surfaces).toContain('agent_dm');
      expect(createScope.recipient?.agent_ids).toEqual(['agent-2']);
      expect('kinds' in (createScope.recipient ?? {})).toBe(false);

      // Edit a stored policy whose GET response includes legacy `scope.recipient.kinds: ['user']`:
      // must ignore `kinds` on read and never echo it back in PATCH even when scope changes
      const legacyKindsPolicy: MessagePolicy = {
        id: 'pol-f1',
        project_id: 'proj-1',
        name: 'stored-kinds-policy',
        enabled: true,
        mode: 'shadow',
        scope: {
          surfaces: ['agent_to_user'],
          sender: { all_agents: true },
          recipient: { kinds: ['user'] },
        },
        steps: [{ id: 'violation_1', role: 'violation', dialect: 'cel', expr: 'true' }],
        on_failed: 'reject',
        revision: 1,
        created_at: '2026-12-01T00:00:00Z',
        updated_at: '2026-12-01T00:00:00Z',
      };

      const editForm = document.createElement(
        'scion-message-policy-form'
      ) as ScionMessagePolicyForm;
      editForm.projectId = 'proj-1';
      editForm.policy = legacyKindsPolicy;
      editForm.systemOneEnabled = false;
      editForm.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      editForm.agents = form.agents;
      document.body.appendChild(editForm);
      await editForm.updateComplete;

      expect(editForm.shadowRoot!.querySelectorAll('[data-recipient-kind]')).toHaveLength(0);

      // Select mention_delivery + recipient agent -> PATCH must include agent_ids and NEVER kinds
      const mentionCb = editForm.shadowRoot!.querySelector(
        '[data-surface-checkbox="mention_delivery"]'
      ) as HTMLElement & { checked: boolean };
      mentionCb.checked = true;
      mentionCb.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await editForm.updateComplete;

      const editRecipSel = editForm.shadowRoot!.querySelector(
        '[data-input-recipient-agents]'
      ) as HTMLElement & { value: string[] };
      expect(editRecipSel).not.toBeNull();
      editRecipSel.value = ['agent-1'];
      editRecipSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await editForm.updateComplete;

      const editFormEl = editForm.shadowRoot!.querySelector('form') as HTMLFormElement;
      editFormEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(() => {
        expect(capturedPayloads).toHaveLength(2);
      });

      const patchScope = capturedPayloads[1].body.scope as {
        surfaces: string[];
        recipient?: Record<string, unknown>;
      };
      expect(patchScope.surfaces).toContain('mention_delivery');
      expect(patchScope.recipient?.agent_ids).toEqual(['agent-1']);
      expect('kinds' in (patchScope.recipient ?? {})).toBe(false);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('F3 gating: hides Judgment role option when System One is off or step_kinds omits judgment/system_one', async () => {
    const formOff = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
    formOff.projectId = 'proj-1';
    formOff.systemOneEnabled = false;
    formOff.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
    document.body.appendChild(formOff);
    await formOff.updateComplete;
    const editorOff = formOff.shadowRoot!.querySelector(
      '[data-chain-step-editor]'
    ) as ScionStepListEditor;
    await editorOff.updateComplete;
    expect(
      editorOff.shadowRoot!.querySelector('[data-step-role-select="0"] sl-option[value="judgment"]')
    ).toBeNull();

    const formNoCap = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
    formNoCap.projectId = 'proj-1';
    formNoCap.systemOneEnabled = true;
    formNoCap.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
    document.body.appendChild(formNoCap);
    await formNoCap.updateComplete;
    const editorNoCap = formNoCap.shadowRoot!.querySelector(
      '[data-chain-step-editor]'
    ) as ScionStepListEditor;
    await editorNoCap.updateComplete;
    expect(
      editorNoCap.shadowRoot!.querySelector(
        '[data-step-role-select="0"] sl-option[value="judgment"]'
      )
    ).toBeNull();
  });

  it('F4 + F5 + F8: per-card header has Step ID, Role with verbatim tooltip, Dialect, reorder/delete; body switches cleanly between CEL (with fields reference) and System One (spec + picker + verdict controls)', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      // F4 / A / B: ordinal top bar has ordinal + reorder/delete; fields row has Step ID -> Dialect -> Role (tooltip)
      const ordinalBar = editor.shadowRoot!.querySelector('[data-step-ordinal-row="0"]')!;
      const headerRow = editor.shadowRoot!.querySelector('[data-step-fields-row="0"]')!;
      expect(ordinalBar.querySelector('[data-step-select="0"]')).not.toBeNull();
      expect(ordinalBar.querySelector('[data-step-up="0"]')).not.toBeNull();
      expect(ordinalBar.querySelector('[data-step-down="0"]')).not.toBeNull();
      expect(ordinalBar.querySelector('[data-step-remove="0"]')).not.toBeNull();
      expect(headerRow.querySelector('[data-step-id-input="0"]')).not.toBeNull();
      expect(headerRow.querySelector('[data-step-dialect="0"]')).not.toBeNull();
      expect(headerRow.querySelector('[data-step-role-select="0"]')).not.toBeNull();
      expect(headerRow.querySelector('[data-step-role-info="0"]')).not.toBeNull();

      // F8 / C amendment: dialect-specific Role tooltip text (CEL step shows Violation + Guard)
      const tooltipText =
        headerRow.querySelector('[data-step-role-tooltip="0"]')?.textContent ?? '';
      expect(tooltipText).toContain('Violation: true → reject message');
      expect(tooltipText).toContain('Guard: false → skip this policy (does not reject)');
      expect(tooltipText).not.toContain('Judgment:');

      // F5 (CEL body): CEL expression + Fields reference toggle inside CEL body, no System One editor
      expect(editor.shadowRoot!.querySelector('[data-step-expr="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-system-one-editor="0"]')).toBeNull();
      const fieldsRefBtn = editor.shadowRoot!.querySelector(
        '[data-toggle-fields-ref="0"]'
      ) as HTMLElement;
      expect(fieldsRefBtn).not.toBeNull();
      fieldsRefBtn.click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.shadowRoot!.querySelector('[data-fields-reference]')).not.toBeNull();

      // F5 (switch to System One via Dialect select): Role syncs to judgment, body switches to picker + spec + verdict controls
      const dialectSel = editor.shadowRoot!.querySelector(
        '[data-step-dialect="0"]'
      ) as HTMLSelectElement;
      dialectSel.value = 'system_one';
      dialectSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;

      expect(editor.steps[0]).toMatchObject({ role: 'judgment', dialect: 'system_one' });
      expect(editor.shadowRoot!.querySelector('[data-step-expr="0"]')).toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-instance-picker="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-system-one-editor="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('scion-judgment-verdict-controls')).not.toBeNull();
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('F7: Failure & rejection handling section is collapsed by default and expands on toggle', async () => {
    const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
    form.projectId = 'proj-1';
    form.systemOneEnabled = false;
    form.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
    document.body.appendChild(form);
    await form.updateComplete;

    const toggle = form.shadowRoot!.querySelector('[data-failure-section-toggle]') as HTMLElement;
    expect(toggle).not.toBeNull();
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(form.shadowRoot!.querySelector('[data-failure-section-body]')).toBeNull();

    toggle.click();
    await form.updateComplete;
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(form.shadowRoot!.querySelector('[data-failure-section-body]')).not.toBeNull();
    expect(form.shadowRoot!.querySelector('[data-input-on-failed]')).not.toBeNull();
  });

  it('Step ID: auto-fills valid token defaults (violation_1, violation_2, judgment_1) and validates token shape inline, blocking invalid submit', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      // Auto-filled default ID on first step
      expect(editor.steps[0].id).toBe('violation_1');
      expect(editor.shadowRoot!.querySelector('[data-step-id-error="0"]')).toBeNull();

      // Typing a non-token Step ID (spaces / uppercase) shows inline validation error
      const idInput = editor.shadowRoot!.querySelector(
        '[data-step-id-input="0"]'
      ) as HTMLInputElement;
      idInput.value = 'Check words';
      idInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;

      const idErr = editor.shadowRoot!.querySelector('[data-step-id-error="0"]');
      expect(idErr).not.toBeNull();
      expect(idErr?.textContent).toContain('chain.<step_id>');

      // Submitting with an invalid Step ID is blocked client-side (zero POST calls)
      const nameInput = form.shadowRoot!.querySelector('[data-input-name]') as HTMLInputElement;
      nameInput.value = 'bad-step-id-policy';
      nameInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      const formEl = form.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await form.updateComplete;

      const postCalls = fetchSpy.mock.calls.filter(
        ([, init]) => (init as RequestInit | undefined)?.method === 'POST'
      );
      expect(postCalls).toHaveLength(0);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('E1 (F1 safety): projects effective surfaces from stored recipient.kinds on read so untouched save omits scope and sender-only edit PATCHes only [agent_to_user] without widening', async () => {
    const capturedPatches: Array<Record<string, unknown>> = [];
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      if (init?.method === 'PATCH') {
        capturedPatches.push(JSON.parse(toBodyText(init.body)) as Record<string, unknown>);
        return Promise.resolve(jsonResponse({ id: 'pol-e1', revision: 2 }, 200));
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
    });

    try {
      const narrowedPolicy: MessagePolicy = {
        id: 'pol-e1',
        project_id: 'proj-1',
        name: 'kinds-narrowed',
        description: 'v1',
        enabled: true,
        mode: 'shadow',
        scope: {
          surfaces: ['agent_to_user', 'agent_dm'],
          sender: { all_agents: true },
          recipient: { kinds: ['user'] },
        },
        steps: [{ id: 'violation_1', role: 'violation', dialect: 'cel', expr: 'true' }],
        on_failed: 'reject',
        revision: 1,
        created_at: '2026-12-01T00:00:00Z',
        updated_at: '2026-12-01T00:00:00Z',
      };

      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.policy = narrowedPolicy;
      form.systemOneEnabled = false;
      form.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      form.agents = [{ id: 'agent-1', name: 'worker-a', slug: 'worker-a' }];
      document.body.appendChild(form);
      await form.updateComplete;

      // 1) Editor must show ONLY agent_to_user checked (agent_dm excluded by kinds: ['user'])
      const userCb = form.shadowRoot!.querySelector(
        '[data-surface-checkbox="agent_to_user"]'
      ) as HTMLElement;
      const dmCb = form.shadowRoot!.querySelector(
        '[data-surface-checkbox="agent_dm"]'
      ) as HTMLElement;
      expect(userCb.hasAttribute('checked')).toBe(true);
      expect(dmCb.hasAttribute('checked')).toBe(false);

      // 2) Untouched save must NOT send `scope` in PATCH
      const formEl = form.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(() => {
        expect(capturedPatches).toHaveLength(1);
      });
      expect('scope' in capturedPatches[0]).toBe(false);

      // 3) Sender-only edit must PATCH surfaces: ['agent_to_user'] only (no agent_dm, no kinds)
      const allSendersCb = form.shadowRoot!.querySelector(
        '[data-input-all-senders]'
      ) as HTMLElement & { checked: boolean };
      allSendersCb.checked = false;
      allSendersCb.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;

      const senderSel = form.shadowRoot!.querySelector(
        '[data-input-sender-agents]'
      ) as HTMLElement & { value: string[] };
      senderSel.value = ['agent-1'];
      senderSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;

      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(() => {
        expect(capturedPatches).toHaveLength(2);
      });
      const patchScope = capturedPatches[1].scope as {
        surfaces: string[];
        sender?: { all_agents?: boolean; agent_ids?: string[] };
        recipient?: Record<string, unknown>;
      };
      expect(patchScope.surfaces).toEqual(['agent_to_user']);
      expect(patchScope.sender).toEqual({ all_agents: false, agent_ids: ['agent-1'] });
      expect('kinds' in (patchScope.recipient ?? {})).toBe(false);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('E2 (F1 safety): preserves unknown stored scope.recipient.agent_ids as selectable "unknown agent <id>" options so edits never widen to any agent', async () => {
    const capturedPatches: Array<Record<string, unknown>> = [];
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      if (init?.method === 'PATCH') {
        capturedPatches.push(JSON.parse(toBodyText(init.body)) as Record<string, unknown>);
        return Promise.resolve(jsonResponse({ id: 'pol-e2', revision: 2 }, 200));
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
    });

    try {
      const unknownAgentPolicy: MessagePolicy = {
        id: 'pol-e2',
        project_id: 'proj-1',
        name: 'unknown-recip-agent',
        enabled: true,
        mode: 'shadow',
        scope: {
          surfaces: ['agent_dm'],
          sender: { all_agents: true },
          recipient: { agent_ids: ['deleted-agent-99'] },
        },
        steps: [{ id: 'violation_1', role: 'violation', dialect: 'cel', expr: 'true' }],
        on_failed: 'reject',
        revision: 1,
        created_at: '2026-12-01T00:00:00Z',
        updated_at: '2026-12-01T00:00:00Z',
      };

      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.policy = unknownAgentPolicy;
      form.systemOneEnabled = false;
      form.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      form.agents = [{ id: 'agent-1', name: 'worker-a', slug: 'worker-a' }];
      document.body.appendChild(form);
      await form.updateComplete;

      const recipientSel = form.shadowRoot!.querySelector(
        '[data-input-recipient-agents]'
      ) as HTMLElement & { value: string[] };
      expect(recipientSel).not.toBeNull();
      expect(recipientSel.value).toEqual(['deleted-agent-99']);

      // Unknown agent must have a matching <sl-option> so Shoelace displays and preserves it
      const unknownOpt = recipientSel.querySelector(
        '[data-unknown-recipient-agent="deleted-agent-99"]'
      );
      expect(unknownOpt).not.toBeNull();
      expect(unknownOpt?.textContent?.trim()).toBe('unknown agent deleted-agent-99');

      // Adding a known agent alongside the unknown one preserves both on save
      recipientSel.value = ['deleted-agent-99', 'agent-1'];
      recipientSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;

      const formEl = form.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(() => {
        expect(capturedPatches).toHaveLength(1);
      });
      const patchScope = capturedPatches[0].scope as {
        recipient?: { agent_ids?: string[] };
      };
      expect(patchScope.recipient?.agent_ids).toEqual(['deleted-agent-99', 'agent-1']);
    } finally {
      fetchSpy.mockRestore();
    }
  });
});

describe('Policy form revision A–G (component tests through real Base A editor)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('A & B: places ordinal step number on its own top-left bar (updates on reorder), removes duplicate role badge, and orders fields Step ID -> Dialect -> Role', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      // Add a second step so we can reorder
      (editor.shadowRoot!.querySelector('[data-add-step]') as HTMLElement).click();
      await form.updateComplete;
      await editor.updateComplete;

      // A: ordinal row is distinct from fields row and sits above it
      const ordRow0 = editor.shadowRoot!.querySelector('[data-step-ordinal-row="0"]')!;
      const fieldsRow0 = editor.shadowRoot!.querySelector('[data-step-fields-row="0"]')!;
      expect(ordRow0).not.toBeNull();
      expect(fieldsRow0).not.toBeNull();
      expect(
        ordRow0.compareDocumentPosition(fieldsRow0) & Node.DOCUMENT_POSITION_FOLLOWING
      ).not.toBe(0);
      expect(ordRow0.querySelector('[data-step-select="0"]')?.textContent?.trim()).toBe('1');
      expect(
        editor
          .shadowRoot!.querySelector('[data-step-ordinal-row="1"] [data-step-select="1"]')
          ?.textContent?.trim()
      ).toBe('2');
      expect(ordRow0.querySelector('[data-step-id-input="0"]')).toBeNull();

      // Reorder step 0 down -> step IDs swap positions while ordinals stay 1 and 2
      expect(editor.steps.map((s) => s.id)).toEqual(['violation_1', 'violation_2']);
      (ordRow0.querySelector('[data-step-down="0"]') as HTMLElement).click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.steps.map((s) => s.id)).toEqual(['violation_2', 'violation_1']);
      expect(
        editor
          .shadowRoot!.querySelector('[data-step-ordinal-row="0"] [data-step-select="0"]')
          ?.textContent?.trim()
      ).toBe('1');
      expect(
        editor
          .shadowRoot!.querySelector('[data-step-ordinal-row="1"] [data-step-select="1"]')
          ?.textContent?.trim()
      ).toBe('2');

      // B: no duplicate static role badge; exact DOM order Step ID -> Dialect -> Role
      expect(editor.shadowRoot!.querySelectorAll('.role-badge')).toHaveLength(0);
      const reorderedFieldsRow0 = editor.shadowRoot!.querySelector('[data-step-fields-row="0"]')!;
      const idInput = reorderedFieldsRow0.querySelector('[data-step-id-input="0"]')!;
      const dialectSelect = reorderedFieldsRow0.querySelector('[data-step-dialect="0"]')!;
      const roleSelect = reorderedFieldsRow0.querySelector('[data-step-role-select="0"]')!;
      const roleInfo = reorderedFieldsRow0.querySelector('[data-step-role-info="0"]')!;
      expect(
        idInput.compareDocumentPosition(dialectSelect) & Node.DOCUMENT_POSITION_FOLLOWING
      ).not.toBe(0);
      expect(
        dialectSelect.compareDocumentPosition(roleSelect) & Node.DOCUMENT_POSITION_FOLLOWING
      ).not.toBe(0);
      expect(
        roleSelect.compareDocumentPosition(roleInfo) & Node.DOCUMENT_POSITION_FOLLOWING
      ).not.toBe(0);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('C (amendment): renders dialect-specific Role tooltip lines, swaps on dialect switch, and keeps Role dropdown with single System One option', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      const readTooltipLines = () =>
        Array.from(
          editor.shadowRoot!.querySelectorAll(
            '[data-step-role-tooltip="0"] [data-role-tooltip-line]'
          )
        ).map((el) => el.textContent?.trim());

      // 1. CEL step: 2 separate "- " bullet lines
      expect(readTooltipLines()).toEqual([
        '- Violation: true → reject message',
        '- Guard: false → skip this policy (does not reject)',
      ]);

      // 2. Switch dialect to system_one: single Judgment bullet + Role dropdown stays present with single Judgment option
      const dialectSel = editor.shadowRoot!.querySelector(
        '[data-step-dialect="0"]'
      ) as HTMLSelectElement;
      dialectSel.value = 'system_one';
      dialectSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;

      expect(readTooltipLines()).toEqual([
        '- Judgment: Evaluates a System One spec (validated on Save only).',
      ]);
      const s1RoleSelect = editor.shadowRoot!.querySelector(
        '[data-step-role-select="0"]'
      ) as HTMLSelectElement | null;
      expect(s1RoleSelect).not.toBeNull();
      expect(s1RoleSelect?.tagName.toLowerCase()).toBe('sl-select');
      expect(s1RoleSelect?.value).toBe('judgment');
      const s1RoleOptions = Array.from(s1RoleSelect!.querySelectorAll('sl-option')).map((o) =>
        o.getAttribute('value')
      );
      expect(s1RoleOptions).toEqual(['judgment']);

      // 3. Switch dialect back to cel: 2 CEL bullet lines return
      const dialectSelAfter = editor.shadowRoot!.querySelector(
        '[data-step-dialect="0"]'
      ) as HTMLSelectElement;
      dialectSelAfter.value = 'cel';
      dialectSelAfter.dispatchEvent(
        new CustomEvent('sl-change', { bubbles: true, composed: true })
      );
      await form.updateComplete;
      await editor.updateComplete;

      expect(readTooltipLines()).toEqual([
        '- Violation: true → reject message',
        '- Guard: false → skip this policy (does not reject)',
      ]);
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('D: CEL expression uses shared styled native <textarea class="spec-textarea"> with accessible name, aria-invalid on error, single @input emission, no JSON parsing, and fields reference', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      if (init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse(
            {
              error: {
                code: 'invalid_rule',
                message: 'syntax error',
                details: { field: 'steps[0].expr', line: 1, column: 3 },
              },
            },
            400
          )
        );
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
    });
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = false;
      form.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      const celEl = editor.shadowRoot!.querySelector('[data-step-expr="0"]') as HTMLTextAreaElement;
      expect(celEl).not.toBeNull();
      // Same native <textarea class="spec-textarea"> element type & shared style class as S1 spec editor
      expect(celEl.tagName.toLowerCase()).toBe('textarea');
      expect(celEl.classList.contains('spec-textarea')).toBe(true);
      // Accessible name via both <label for="step-cel-0"> and aria-label
      expect(celEl.id).toBe('step-cel-0');
      const labelEl = editor.shadowRoot!.querySelector('label[for="step-cel-0"]');
      expect(labelEl?.textContent?.trim()).toBe('CEL expression');
      expect(celEl.getAttribute('aria-label')).toBe('CEL expression');
      expect(celEl.getAttribute('aria-invalid')).toBe('false');
      // No JSON parser or spec-specific controls for CEL
      expect(editor.shadowRoot!.querySelector('[data-spec-parse-status]')).toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-spec-byte-count]')).toBeNull();

      // Single @input listener fires steps-changed once per keystroke (no duplicate onChange)
      let stepsChangedCount = 0;
      editor.addEventListener('steps-changed', () => {
        stepsChangedCount += 1;
      });
      celEl.value = "message.body.contains('TOKEN') && !message.urgent";
      celEl.dispatchEvent(new Event('input', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;
      expect(stepsChangedCount).toBe(1);
      expect(editor.steps[0].expr).toBe("message.body.contains('TOKEN') && !message.urgent");

      // Row error sets aria-invalid="true" and has-error class on CEL textarea
      const nameInp = form.shadowRoot!.querySelector('[data-input-name]') as HTMLInputElement;
      nameInp.value = 'cel-err-policy';
      nameInp.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      const formEl = form.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(async () => {
        await form.updateComplete;
        await editor.updateComplete;
        const ta = editor.shadowRoot!.querySelector('[data-step-expr="0"]') as HTMLTextAreaElement;
        expect(ta.getAttribute('aria-invalid')).toBe('true');
        expect(ta.classList.contains('has-error')).toBe(true);
      });

      // Fields reference toggle works
      const toggleBtn = editor.shadowRoot!.querySelector(
        '[data-toggle-fields-ref="0"]'
      ) as HTMLElement;
      expect(toggleBtn).not.toBeNull();
      toggleBtn.click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.shadowRoot!.querySelector('[data-fields-reference]')).not.toBeNull();
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('E: "Optional failure hints" disclosure is collapsed by default, and reason/remediation values survive collapse, reopen, and save', async () => {
    let capturedPostBody: Record<string, unknown> | undefined;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
      if (init?.method === 'POST') {
        capturedPostBody = JSON.parse(toBodyText(init.body)) as Record<string, unknown>;
        return Promise.resolve(jsonResponse({ id: 'pol-e', revision: 1 }, 201));
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
    });
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = false;
      form.chainCapabilities = W_PRESENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      // Collapsed by default, exact label "Optional failure hints"
      const toggle = editor.shadowRoot!.querySelector(
        '[data-step-failure-hints-toggle="0"]'
      ) as HTMLElement;
      expect(toggle).not.toBeNull();
      expect(toggle.textContent?.trim()).toBe('Optional failure hints');
      expect(toggle.getAttribute('aria-expanded')).toBe('false');
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).toBeNull();

      // Expand and enter reason + remediation
      toggle.click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(toggle.getAttribute('aria-expanded')).toBe('true');

      const reasonInp = editor.shadowRoot!.querySelector(
        '[data-step-reason-input="0"]'
      ) as HTMLInputElement;
      reasonInp.value = 'Contains restricted token';
      reasonInp.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;

      const remInp = editor.shadowRoot!.querySelector(
        '[data-step-remediation-input="0"]'
      ) as HTMLInputElement;
      remInp.value = 'Remove the token before sending';
      remInp.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;

      // Collapse and reopen -> values survive; add a 2nd step and reorder -> open state follows step identity
      toggle.click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).toBeNull();

      toggle.click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(
        (editor.shadowRoot!.querySelector('[data-step-reason-input="0"]') as HTMLInputElement).value
      ).toBe('Contains restricted token');
      expect(
        (editor.shadowRoot!.querySelector('[data-step-remediation-input="0"]') as HTMLInputElement)
          .value
      ).toBe('Remove the token before sending');

      // Add violation_2 and move violation_1 down to index 1 -> open state follows violation_1 (not index 0)
      (editor.shadowRoot!.querySelector('[data-add-step]') as HTMLElement).click();
      await form.updateComplete;
      await editor.updateComplete;
      (editor.shadowRoot!.querySelector('[data-step-down="0"]') as HTMLElement).click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).not.toBeNull();
      // Remove violation_2 (now at index 0) so violation_1 returns to index 0
      (editor.shadowRoot!.querySelector('[data-step-remove="0"]') as HTMLElement).click();
      await form.updateComplete;
      await editor.updateComplete;

      // Collapse again, fill name & expr, save -> POST payload includes both values
      (
        editor.shadowRoot!.querySelector('[data-step-failure-hints-toggle="0"]') as HTMLElement
      ).click();
      await form.updateComplete;
      await editor.updateComplete;

      const nameInp = form.shadowRoot!.querySelector('[data-input-name]') as HTMLInputElement;
      nameInp.value = 'hints-policy';
      nameInp.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      const exprEl = editor.shadowRoot!.querySelector(
        '[data-step-expr="0"]'
      ) as HTMLTextAreaElement;
      exprEl.value = 'true';
      exprEl.dispatchEvent(new Event('input', { bubbles: true, composed: true }));
      await form.updateComplete;

      const formEl = form.shadowRoot!.querySelector('form') as HTMLFormElement;
      formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await vi.waitFor(() => {
        expect(capturedPostBody).toBeDefined();
      });
      const steps = capturedPostBody!.steps as Array<Record<string, unknown>>;
      expect(steps[0].reason).toBe('Contains restricted token');
      expect(steps[0].remediation).toBe('Remove the token before sending');
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('F: moves "Without a verdict mapping..." explanation into an accessible info-glyph tooltip beside Direct verdict mapping label', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = await addJudgmentStepViaCard(form);
      const controls = editor.shadowRoot!.querySelector(
        'scion-judgment-verdict-controls'
      ) as ScionJudgmentVerdictControls;
      expect(controls).not.toBeNull();
      await controls.updateComplete;

      // Inline meta-note paragraph is gone
      expect(controls.shadowRoot!.querySelector('p.meta-note')).toBeNull();

      // Accessible info-glyph tooltip sits beside Direct verdict mapping label and preserves chain.<step_id> meaning
      const infoBtn = controls.shadowRoot!.querySelector('[data-vm-info-btn]');
      const infoContent = controls.shadowRoot!.querySelector('[data-vm-info-content]');
      expect(infoBtn).not.toBeNull();
      expect(infoBtn?.getAttribute('name')).toBe('info-circle');
      expect(infoContent?.textContent).toContain('Without a verdict mapping');
      expect(infoContent?.textContent).toContain('chain.<step_id>');
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('G: shows "R of M allowed judgment steps remaining" at cap 2 and F6 cap 8, recomputing on add, remove, role change, and capability reload', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES; // cap 2
      document.body.appendChild(form);
      await form.updateComplete;

      const counterText = () =>
        form.shadowRoot!.querySelector('[data-judgment-cap-counter]')?.textContent?.trim();

      // Cap 2: 0 -> 1 -> 2 judgments
      expect(counterText()).toBe('2 of 2 allowed judgment steps remaining');
      const editor = await addJudgmentStepViaCard(form);
      expect(counterText()).toBe('1 of 2 allowed judgment steps remaining');
      await addJudgmentStepViaCard(form);
      expect(counterText()).toBe('0 of 2 allowed judgment steps remaining');

      // Over-cap clamp: capability reload to max_judgment_steps=1 while 2 judgments exist -> clamped to "0 of 1"
      form.chainCapabilities = {
        ...P45_JUDGMENT_CHAIN_CAPABILITIES,
        max_judgment_steps: 1,
      };
      await form.updateComplete;
      await editor.updateComplete;
      expect(counterText()).toBe('0 of 1 allowed judgment steps remaining');

      // Capability reload to F6-style cap 8 -> immediately recomputes to 6 of 8 remaining
      form.chainCapabilities = {
        ...P45_JUDGMENT_CHAIN_CAPABILITIES,
        max_steps: 8,
        max_judgment_steps: 8,
      };
      await form.updateComplete;
      await editor.updateComplete;
      expect(counterText()).toBe('6 of 8 allowed judgment steps remaining');

      // Explicit dialect change (system_one -> cel on row 2) -> recomputes to 7 of 8 remaining
      const dialectSel2 = editor.shadowRoot!.querySelector(
        '[data-step-dialect="2"]'
      ) as HTMLSelectElement;
      dialectSel2.value = 'cel';
      dialectSel2.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;
      expect(counterText()).toBe('7 of 8 allowed judgment steps remaining');

      // Remove remaining judgment step (row 1) -> recomputes to 8 of 8 remaining
      (editor.shadowRoot!.querySelector('[data-step-remove="1"]') as HTMLElement).click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(counterText()).toBe('8 of 8 allowed judgment steps remaining');
    } finally {
      fetchSpy.mockRestore();
    }
  });
});

describe('Policy UI feedback 21:00 (ptone 7c9f16bf)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('scopes Role options per dialect, forbids role-triggered dialect switches, and updates Role on explicit dialect changes', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      // CEL step: Role dropdown offers ONLY Guard and Violation (never Judgment)
      const celRoleSel = editor.shadowRoot!.querySelector(
        '[data-step-role-select="0"]'
      ) as HTMLSelectElement;
      const celRoleValues = Array.from(celRoleSel.querySelectorAll('sl-option')).map((o) =>
        o.getAttribute('value')
      );
      expect(celRoleValues).toEqual(['guard', 'violation']);

      // Attempting to select 'judgment' on a CEL step's Role dropdown NEVER switches dialect
      celRoleSel.value = 'judgment';
      celRoleSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.steps[0]?.dialect).toBe('cel');
      expect(editor.steps[0]?.role).toBe('violation');

      // Explicit dialect change cel -> system_one selects Judgment and shows ONLY Judgment option
      const dialectSel = editor.shadowRoot!.querySelector(
        '[data-step-dialect="0"]'
      ) as HTMLSelectElement;
      dialectSel.value = 'system_one';
      dialectSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.steps[0]?.dialect).toBe('system_one');
      expect(editor.steps[0]?.role).toBe('judgment');

      const s1RoleSel = editor.shadowRoot!.querySelector(
        '[data-step-role-select="0"]'
      ) as HTMLSelectElement;
      expect(s1RoleSel.tagName.toLowerCase()).toBe('sl-select');
      expect(
        Array.from(s1RoleSel.querySelectorAll('sl-option')).map((o) => o.getAttribute('value'))
      ).toEqual(['judgment']);

      // Attempting to select 'violation' on a System One step's Role dropdown NEVER switches dialect
      s1RoleSel.value = 'violation';
      s1RoleSel.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.steps[0]?.dialect).toBe('system_one');
      expect(editor.steps[0]?.role).toBe('judgment');

      // Explicit dialect change system_one -> cel selects a valid CEL role (violation)
      const dialectSel2 = editor.shadowRoot!.querySelector(
        '[data-step-dialect="0"]'
      ) as HTMLSelectElement;
      dialectSel2.value = 'cel';
      dialectSel2.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.steps[0]?.dialect).toBe('cel');
      expect(editor.steps[0]?.role).toBe('violation');
    } finally {
      fetchSpy.mockRestore();
    }
  });

  it('scopes CEL fields-reference and Optional failure hints to stable row identity across independent toggles, Step ID edits, and reorders', async () => {
    const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
    form.projectId = 'proj-1';
    form.systemOneEnabled = true;
    form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
    document.body.appendChild(form);
    await form.updateComplete;

    const editor = form.shadowRoot!.querySelector(
      '[data-chain-step-editor]'
    ) as ScionStepListEditor;
    await editor.updateComplete;

    // Add a second CEL step -> 2 CEL steps (row 0 and row 1)
    (editor.shadowRoot!.querySelector('[data-add-step]') as HTMLElement).click();
    await form.updateComplete;
    await editor.updateComplete;
    expect(editor.steps).toHaveLength(2);

    // Open Fields reference AND Optional failure hints on row 0 ONLY
    (editor.shadowRoot!.querySelector('[data-toggle-fields-ref="0"]') as HTMLElement).click();
    (
      editor.shadowRoot!.querySelector('[data-step-failure-hints-toggle="0"]') as HTMLElement
    ).click();
    await form.updateComplete;
    await editor.updateComplete;

    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).not.toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).not.toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).toBeNull();

    // Edit Step ID of row 0 -> both disclosures stay open on row 0 (not keyed by editable step.id)
    const idInput0 = editor.shadowRoot!.querySelector(
      '[data-step-id-input="0"]'
    ) as HTMLInputElement;
    idInput0.value = 'renamed_cel_step';
    idInput0.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await form.updateComplete;
    await editor.updateComplete;

    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).not.toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).not.toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).toBeNull();

    // Reorder: move row 0 down to row 1 -> both disclosures follow the renamed step to index 1
    (editor.shadowRoot!.querySelector('[data-step-down="0"]') as HTMLElement).click();
    await form.updateComplete;
    await editor.updateComplete;

    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).not.toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).not.toBeNull();

    // Toggling row 0's fields reference now opens row 0 without closing row 1
    (editor.shadowRoot!.querySelector('[data-toggle-fields-ref="0"]') as HTMLElement).click();
    await form.updateComplete;
    await editor.updateComplete;
    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).not.toBeNull();
    expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).not.toBeNull();
  });

  it('R1 regression: moving a judgment row (no hints/reference rendered) past a keyed CEL row never couples Fields reference or Optional failure hints', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockImplementation(() =>
        Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }))
      );
    try {
      const form = document.createElement('scion-message-policy-form') as ScionMessagePolicyForm;
      form.projectId = 'proj-1';
      form.systemOneEnabled = true;
      form.chainCapabilities = P45_JUDGMENT_CHAIN_CAPABILITIES;
      form.policy = {
        id: 'pol-r1',
        project_id: 'proj-1',
        name: 'r1-repro',
        description: '',
        enabled: true,
        mode: 'shadow',
        revision: 1,
        scope: { surfaces: ['agent_to_user'], sender: { all_agents: true }, recipient: {} },
        steps: [
          {
            id: 'j_zero',
            role: 'judgment',
            dialect: 'system_one',
            system_one: JSON.stringify(SAMPLE_JUDGMENT_SPEC),
          },
          {
            id: 'c_one',
            role: 'violation',
            dialect: 'cel',
            expr: 'message.body.contains("X")',
          },
        ],
        on_failed: 'admit',
      };
      document.body.appendChild(form);
      await form.updateComplete;

      const editor = form.shadowRoot!.querySelector(
        '[data-chain-step-editor]'
      ) as ScionStepListEditor;
      await editor.updateComplete;

      // Open c_one's Fields reference and Optional failure hints (row 1)
      (editor.shadowRoot!.querySelector('[data-toggle-fields-ref="1"]') as HTMLElement).click();
      (
        editor.shadowRoot!.querySelector('[data-step-failure-hints-toggle="1"]') as HTMLElement
      ).click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).not.toBeNull();

      // Move row 0 (j_zero) down -> order becomes [c_one, j_zero]
      (editor.shadowRoot!.querySelector('[data-step-down="0"]') as HTMLElement).click();
      await form.updateComplete;
      await editor.updateComplete;
      expect(editor.steps.map((s) => (s as { id?: string }).id)).toEqual(['c_one', 'j_zero']);
      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).not.toBeNull();

      // Switch j_zero (row 1) to CEL via Dialect select -> both disclosures must start CLOSED (never coupled to c_one)
      const dialectSel1 = editor.shadowRoot!.querySelector(
        '[data-step-dialect="1"]'
      ) as HTMLSelectElement;
      dialectSel1.value = 'cel';
      dialectSel1.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
      await form.updateComplete;
      await editor.updateComplete;

      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).toBeNull();

      // Toggling row 1's Fields reference and hints must NOT close row 0's
      (editor.shadowRoot!.querySelector('[data-toggle-fields-ref="1"]') as HTMLElement).click();
      (
        editor.shadowRoot!.querySelector('[data-step-failure-hints-toggle="1"]') as HTMLElement
      ).click();
      await form.updateComplete;
      await editor.updateComplete;

      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).not.toBeNull();

      // Closing row 1 again leaves row 0 open
      (editor.shadowRoot!.querySelector('[data-toggle-fields-ref="1"]') as HTMLElement).click();
      (
        editor.shadowRoot!.querySelector('[data-step-failure-hints-toggle="1"]') as HTMLElement
      ).click();
      await form.updateComplete;
      await editor.updateComplete;

      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-fields-reference-step="1"]')).toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="0"]')).not.toBeNull();
      expect(editor.shadowRoot!.querySelector('[data-step-failure-hints-body="1"]')).toBeNull();
    } finally {
      fetchSpy.mockRestore();
    }
  });
});
