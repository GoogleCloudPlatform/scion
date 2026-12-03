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
 * Per-step synthetic & opt-in live `/test` panel for Message Policies (U2 + U2b).
 *
 * - Defaults to synthetic dry-run via `POST .../message-policies[/policyId]/test`
 *   only when explicitly triggered (never while typing).
 * - When judgment steps exist and `systemOneEnabled` is true, synthetic mode ALWAYS
 *   sends a `sample.step_judgments[<step_id>]` entry for EVERY judgment step so no
 *   implicit live provider call can occur.
 * - Live `/test` (omitting `step_judgments`) requires an explicit confirmation
 *   dialog stating provider call/cost, selected fields sent, no retry,
 *   `project.secret_read`, and 30/min rate limit. Cancel sends nothing.
 *   `429 rate_limited` surfaces the `Retry-After` seconds.
 * - Renders chain step results (`through`, `deciding_step`, `verdict`, `steps[]`)
 *   via Base B `<scion-step-trace>` using closed engine label maps (I1),
 *   text-only step IDs (I2), and capped `steps`/`unexecuted` arrays (I3).
 * - Displays `observed` metric values ONLY in this test panel (paired with the
 *   step's configured `verdict_mapping` metric/op/threshold/floor and server
 *   `consumer_handling`), and NEVER displays or echoes a sample message body.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

import { apiFetch } from '../../client/api.js';
import '../shared/step-trace.js';
import {
  DISABLED_CHAIN_CAPABILITIES,
  NEVER_CHAIN_AUTHORABLE_SURFACES,
  sanitizeChainAuthoringCapabilities,
  type ChainAuthoringCapabilities,
} from './capabilities.js';
import { parseJudgmentSpec, type ParsedSpecQuestion } from './judgment-verdict-controls.js';
import {
  MAX_TRACE_STEPS,
  POLICY_TRACE_DIALECT_LABELS,
  POLICY_TRACE_OUTCOME_LABELS,
  POLICY_TRACE_REASON_LABELS,
  POLICY_TRACE_ROLE_LABELS,
  adaptTestResponseToStepTrace,
} from './trace-adapter.js';
import {
  KNOWN_ENFORCED_SURFACES,
  formatSurfaceLabel,
  isLegacyFormatPolicy,
  parsePolicyApiError,
  type MessagePolicy,
  type MessagePolicyInlineSpec,
  type MessagePolicyStep,
  type SyntheticStepAnswer,
  type SyntheticStepJudgment,
  type TestMessagePolicyRequest,
  type TestMessagePolicyResponse,
} from './types.js';

interface DraftSyntheticAnswer {
  questionId: string;
  type: 'binary' | 'choice';
  options: readonly string[];
  status: 'answered' | 'refused' | 'abstained';
  boolVal: boolean;
  choiceVal: string;
  metricName: string;
  metricValue: string;
  isNativeMetric: boolean;
}

interface DraftStepJudgment {
  stepId: string;
  flagsText: string;
  labelsText: string;
  answers: DraftSyntheticAnswer[];
}

const PORTABLE_METRIC_NAMES = new Set(['p_top', 'margin', 'norm_entropy']);

function buildDefaultDraftForStep(step: MessagePolicyStep): DraftStepJudgment {
  const parsed = parseJudgmentSpec(step.system_one);
  const vm = step.verdict_mapping;
  const answers: DraftSyntheticAnswer[] = parsed.questions.map((q: ParsedSpecQuestion) => {
    const isMappedQ = vm?.question === q.id;
    const metricName = isMappedQ && vm?.metric ? vm.metric : 'p_top';
    return {
      questionId: q.id,
      type: q.type,
      options: q.options,
      status: 'answered',
      boolVal: isMappedQ && vm?.answer_match?.bool !== undefined ? vm.answer_match.bool : true,
      choiceVal:
        isMappedQ && vm?.answer_match?.choice !== undefined
          ? vm.answer_match.choice
          : (q.options[0] ?? ''),
      metricName,
      metricValue: '0.9',
      isNativeMetric: !PORTABLE_METRIC_NAMES.has(metricName),
    };
  });

  if (answers.length === 0 && vm?.question) {
    const isChoice = vm.answer_match?.choice !== undefined;
    const metricName = vm.metric || 'p_top';
    answers.push({
      questionId: vm.question,
      type: isChoice ? 'choice' : 'binary',
      options: isChoice && vm.answer_match?.choice ? [vm.answer_match.choice] : [],
      status: 'answered',
      boolVal: vm.answer_match?.bool ?? true,
      choiceVal: vm.answer_match?.choice ?? '',
      metricName,
      metricValue: '0.9',
      isNativeMetric: !PORTABLE_METRIC_NAMES.has(metricName),
    });
  }

  return {
    stepId: step.id,
    flagsText: '',
    labelsText: '',
    answers,
  };
}

function parseKeyValBoolMap(text: string): Record<string, boolean> | undefined {
  const out: Record<string, boolean> = {};
  for (const part of text.split(',')) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const eq = trimmed.indexOf('=');
    if (eq <= 0) continue;
    const k = trimmed.slice(0, eq).trim();
    const v = trimmed
      .slice(eq + 1)
      .trim()
      .toLowerCase();
    if (k && (v === 'true' || v === 'false')) {
      out[k] = v === 'true';
    }
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function parseKeyValStringMap(text: string): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const part of text.split(',')) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const eq = trimmed.indexOf('=');
    if (eq <= 0) continue;
    const k = trimmed.slice(0, eq).trim();
    const v = trimmed.slice(eq + 1).trim();
    if (k) {
      out[k] = v;
    }
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

/**
 * Builds the `sample.step_judgments` map for synthetic `/test` runs.
 * Always emits an entry for EVERY judgment step so no implicit live call occurs.
 */
export function buildSyntheticStepJudgmentsPayload(
  judgmentSteps: readonly MessagePolicyStep[],
  drafts: Record<string, DraftStepJudgment>
): Record<string, SyntheticStepJudgment> {
  const out: Record<string, SyntheticStepJudgment> = {};
  for (const step of judgmentSteps) {
    if (!step.id) continue;
    const draft = drafts[step.id] ?? buildDefaultDraftForStep(step);
    const entry: SyntheticStepJudgment = {};
    const flags = parseKeyValBoolMap(draft.flagsText);
    if (flags) entry.flags = flags;
    const labels = parseKeyValStringMap(draft.labelsText);
    if (labels) entry.labels = labels;

    if (draft.answers.length > 0) {
      const answersMap: Record<string, SyntheticStepAnswer> = {};
      for (const a of draft.answers) {
        if (!a.questionId.trim()) continue;
        const ans: SyntheticStepAnswer = {
          status: a.status,
        };
        if (a.status === 'answered') {
          if (a.type === 'choice') {
            ans.choice = a.choiceVal;
          } else {
            ans.bool = a.boolVal;
          }
          const numVal = Number.parseFloat(a.metricValue);
          if (a.metricName.trim() && Number.isFinite(numVal)) {
            if (a.isNativeMetric || !PORTABLE_METRIC_NAMES.has(a.metricName.trim())) {
              ans.native_metrics = { [a.metricName.trim()]: numVal };
            } else {
              ans.metrics = { [a.metricName.trim()]: numVal };
            }
          }
        }
        answersMap[a.questionId.trim()] = ans;
      }
      if (Object.keys(answersMap).length > 0) {
        entry.answers = answersMap;
      }
    }

    out[step.id] = entry;
  }
  return out;
}

@customElement('scion-message-policy-test-panel')
export class ScionMessagePolicyTestPanel extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @property({ type: String })
  projectId = '';

  /** Saved policy to test (uses `POST .../message-policies/{id}/test`). */
  @property({ type: Object })
  policy: MessagePolicy | null = null;

  /** Unsaved inline policy spec to test (uses `POST .../message-policies/test`). */
  @property({ type: Object })
  inlineSpec: MessagePolicyInlineSpec | null = null;

  /** Admitted chain capabilities from the server CAP contract. */
  @property({ type: Object })
  chainCapabilities: ChainAuthoringCapabilities = DISABLED_CHAIN_CAPABILITIES;

  /** Whether `hub.system_one` is enabled. When false, judgment test controls are hidden. */
  @property({ type: Boolean })
  systemOneEnabled = false;

  @state() private sampleSurface = '';
  @state() private sampleBody = '';
  @state() private sampleHasChoices = false;
  @state() private sampleUrgent = false;
  @state() private sampleAttachmentCount = 0;

  @state() private judgmentDrafts: Record<string, DraftStepJudgment> = {};
  @state() private liveConfirmOpen = false;

  @state() private running = false;
  @state() private error: string | null = null;
  @state() private rateLimitRetryAfter: number | null = null;
  @state() private result: TestMessagePolicyResponse | null = null;

  static override styles = css`
    ${keyboardSafeDialogStyles}

    :host {
      display: block;
    }

    .panel {
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .field-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
      gap: 0.75rem;
      align-items: end;
    }

    .checkbox-row {
      display: flex;
      gap: 1rem;
      flex-wrap: wrap;
      align-items: center;
    }

    .field-label {
      display: block;
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin-bottom: 0.25rem;
    }

    .sample-body {
      width: 100%;
      box-sizing: border-box;
      min-height: 5rem;
      padding: 0.5rem 0.625rem;
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      resize: vertical;
    }

    .judgment-box {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      padding: 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
    }

    .judgment-step-card {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding: 0.625rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
    }

    .answer-row {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(130px, 1fr));
      gap: 0.5rem;
      align-items: end;
      padding-top: 0.375rem;
      border-top: 1px dashed var(--scion-border);
    }

    .actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .result-card {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .result-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      font-size: 0.875rem;
    }

    .kv-grid {
      display: grid;
      grid-template-columns: 140px 1fr;
      gap: 0.25rem 0.75rem;
      font-size: 0.8125rem;
    }

    .kv-key {
      color: var(--scion-text-muted);
    }

    .mono {
      font-family: var(--scion-font-mono);
    }

    .trace-heading {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0.25rem 0 0 0;
    }

    .comparison-list {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      font-size: 0.8125rem;
    }

    .comparison-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      padding: 0.375rem 0.5rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
    }

    .confirm-facts {
      margin: 0.5rem 0 0 0;
      padding-left: 1.25rem;
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      font-size: 0.875rem;
    }
  `;

  private get effectiveSteps(): readonly MessagePolicyStep[] {
    if (this.policy?.steps && this.policy.steps.length > 0) {
      return this.policy.steps;
    }
    if (this.inlineSpec?.steps && this.inlineSpec.steps.length > 0) {
      return this.inlineSpec.steps;
    }
    return [];
  }

  private get judgmentSteps(): readonly MessagePolicyStep[] {
    return this.effectiveSteps.filter((s) => s.role === 'judgment');
  }

  private get showJudgmentControls(): boolean {
    return this.systemOneEnabled && this.judgmentSteps.length > 0;
  }

  private get availableSurfaces(): readonly string[] {
    const scopeSurfaces = this.policy?.scope?.surfaces ?? this.inlineSpec?.scope?.surfaces ?? [];
    const caps = sanitizeChainAuthoringCapabilities(this.chainCapabilities);
    const isStepsPolicy = Boolean(
      (this.policy && !isLegacyFormatPolicy(this.policy)) ||
      (this.inlineSpec?.steps && this.inlineSpec.steps.length > 0)
    );
    const pool = isStepsPolicy ? caps.surfaces : KNOWN_ENFORCED_SURFACES;
    const merged: string[] = [];
    for (const s of [...scopeSurfaces, ...pool]) {
      if (s && !NEVER_CHAIN_AUTHORABLE_SURFACES.has(s) && !merged.includes(s)) {
        merged.push(s);
      }
    }
    return merged.length > 0 ? merged : ['agent_to_user'];
  }

  private syncJudgmentDrafts(): void {
    const next: Record<string, DraftStepJudgment> = {};
    for (const st of this.judgmentSteps) {
      if (!st.id) continue;
      next[st.id] = this.judgmentDrafts[st.id] ?? buildDefaultDraftForStep(st);
    }
    this.judgmentDrafts = next;
  }

  override connectedCallback(): void {
    super.connectedCallback();
    if (!this.sampleSurface) {
      this.sampleSurface = this.availableSurfaces[0] ?? 'agent_to_user';
    }
    this.syncJudgmentDrafts();
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('policy') || changed.has('inlineSpec')) {
      const surfaces = this.availableSurfaces;
      if (!this.sampleSurface || !surfaces.includes(this.sampleSurface)) {
        this.sampleSurface = surfaces[0] ?? 'agent_to_user';
      }
      this.judgmentDrafts = {};
      this.syncJudgmentDrafts();
      this.liveConfirmOpen = false;
      this.result = null;
      this.error = null;
      this.rateLimitRetryAfter = null;
    }
  }

  private updateDraft(
    stepId: string,
    updater: (prev: DraftStepJudgment) => DraftStepJudgment
  ): void {
    const step = this.judgmentSteps.find((s) => s.id === stepId);
    const prev =
      this.judgmentDrafts[stepId] ??
      (step
        ? buildDefaultDraftForStep(step)
        : { stepId, flagsText: '', labelsText: '', answers: [] });
    this.judgmentDrafts = {
      ...this.judgmentDrafts,
      [stepId]: updater(prev),
    };
  }

  public async runTest(mode: 'synthetic' | 'live' = 'synthetic'): Promise<void> {
    if (this.running || !this.projectId) return;

    this.liveConfirmOpen = false;
    this.error = null;
    this.rateLimitRetryAfter = null;

    const jSteps = this.judgmentSteps;
    // R2: Synthetic mode MUST always send a step_judgments entry for EVERY
    // judgment step regardless of `systemOneEnabled` so no implicit live
    // provider call (or secret_read authz / rate-limit charge) can ever occur.
    if (mode === 'synthetic' && jSteps.some((s) => !s.id?.trim())) {
      this.error =
        'Every judgment step must have a non-empty step ID before running a synthetic test.';
      return;
    }

    this.running = true;

    const includeSyntheticJudgments = mode === 'synthetic' && jSteps.length > 0;
    const stepJudgments = includeSyntheticJudgments
      ? buildSyntheticStepJudgmentsPayload(jSteps, this.judgmentDrafts)
      : undefined;

    const reqBody: TestMessagePolicyRequest = {
      ...(this.inlineSpec && !this.policy ? { policy: this.inlineSpec } : {}),
      sample: {
        surface: this.sampleSurface || this.availableSurfaces[0],
        body: this.sampleBody,
        has_choices: this.sampleHasChoices,
        urgent: this.sampleUrgent,
        attachment_count: Math.max(0, Math.floor(this.sampleAttachmentCount || 0)),
        ...(stepJudgments ? { step_judgments: stepJudgments } : {}),
      },
    };

    const url = this.policy
      ? `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/${encodeURIComponent(this.policy.id)}/test`
      : `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/test`;

    try {
      const res = await apiFetch(url, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(reqBody),
      });
      if (!this.isConnected) return;

      if (!res.ok) {
        const parsed = await parsePolicyApiError(res, `HTTP ${res.status}`);
        if (parsed.status === 429) {
          this.rateLimitRetryAfter = parsed.retryAfterSeconds ?? null;
          this.error = parsed.retryAfterSeconds
            ? `Live test rate limit exceeded. Retry in ${parsed.retryAfterSeconds}s.`
            : parsed.message;
        } else {
          this.error = parsed.message;
        }
        return;
      }

      const data = (await res.json()) as TestMessagePolicyResponse;
      if (!this.isConnected) return;
      this.result = data;
    } catch (err) {
      if (!this.isConnected) return;
      this.error = err instanceof Error ? err.message : 'Test request failed';
    } finally {
      if (this.isConnected) {
        this.running = false;
      }
    }
  }

  private renderSyntheticJudgmentInputs(): TemplateResult | typeof nothing {
    if (!this.showJudgmentControls) return nothing;
    const jSteps = this.judgmentSteps;

    return html`
      <div class="judgment-box" data-synthetic-judgments-section>
        <span class="field-label" style="margin: 0;">Synthetic judgment inputs (default)</span>
        <p class="note">
          Every judgment step sends a synthetic <code>sample.step_judgments</code> entry so no
          provider call is made during synthetic test runs.
        </p>
        ${jSteps.map((st) => {
          const draft = this.judgmentDrafts[st.id] ?? buildDefaultDraftForStep(st);
          return html`
            <div class="judgment-step-card" data-synthetic-step=${st.id}>
              <strong class="mono">${st.id}</strong>
              <div class="field-grid">
                <sl-input
                  size="small"
                  label="Flags (key=true|false, comma-separated)"
                  placeholder="e.g. risky=true"
                  .value=${draft.flagsText}
                  data-synth-flags=${st.id}
                  @sl-input=${(e: Event) => {
                    const val = (e.target as HTMLInputElement).value;
                    this.updateDraft(st.id, (prev) => ({ ...prev, flagsText: val }));
                  }}
                ></sl-input>
                <sl-input
                  size="small"
                  label="Labels (key=val, comma-separated)"
                  placeholder="e.g. category=billing"
                  .value=${draft.labelsText}
                  data-synth-labels=${st.id}
                  @sl-input=${(e: Event) => {
                    const val = (e.target as HTMLInputElement).value;
                    this.updateDraft(st.id, (prev) => ({ ...prev, labelsText: val }));
                  }}
                ></sl-input>
              </div>
              ${draft.answers.map(
                (ans, aIdx) => html`
                  <div class="answer-row" data-synth-answer=${`${st.id}:${ans.questionId}`}>
                    <sl-input
                      size="small"
                      label="Question"
                      readonly
                      .value=${ans.questionId}
                    ></sl-input>
                    <sl-select
                      size="small"
                      label="Status"
                      hoist
                      .value=${ans.status}
                      data-synth-answer-status=${`${st.id}:${ans.questionId}`}
                      @sl-change=${(e: Event) => {
                        const status = (e.target as HTMLSelectElement).value as
                          | 'answered'
                          | 'refused'
                          | 'abstained';
                        this.updateDraft(st.id, (prev) => {
                          const answers = [...prev.answers];
                          answers[aIdx] = { ...ans, status };
                          return { ...prev, answers };
                        });
                      }}
                    >
                      <sl-option value="answered">answered</sl-option>
                      <sl-option value="abstained">abstained</sl-option>
                      <sl-option value="refused">refused</sl-option>
                    </sl-select>
                    ${ans.status === 'answered'
                      ? html`
                          ${ans.type === 'choice'
                            ? html`
                                <sl-input
                                  size="small"
                                  label="Choice"
                                  .value=${ans.choiceVal}
                                  data-synth-answer-choice=${`${st.id}:${ans.questionId}`}
                                  @sl-input=${(e: Event) => {
                                    const choiceVal = (e.target as HTMLInputElement).value;
                                    this.updateDraft(st.id, (prev) => {
                                      const answers = [...prev.answers];
                                      answers[aIdx] = { ...ans, choiceVal };
                                      return { ...prev, answers };
                                    });
                                  }}
                                ></sl-input>
                              `
                            : html`
                                <sl-select
                                  size="small"
                                  label="Bool"
                                  hoist
                                  .value=${ans.boolVal ? 'true' : 'false'}
                                  data-synth-answer-bool=${`${st.id}:${ans.questionId}`}
                                  @sl-change=${(e: Event) => {
                                    const boolVal =
                                      (e.target as HTMLSelectElement).value === 'true';
                                    this.updateDraft(st.id, (prev) => {
                                      const answers = [...prev.answers];
                                      answers[aIdx] = { ...ans, boolVal };
                                      return { ...prev, answers };
                                    });
                                  }}
                                >
                                  <sl-option value="true">true</sl-option>
                                  <sl-option value="false">false</sl-option>
                                </sl-select>
                              `}
                          <sl-input
                            size="small"
                            label="Metric name"
                            .value=${ans.metricName}
                            data-synth-answer-metric=${`${st.id}:${ans.questionId}`}
                            @sl-input=${(e: Event) => {
                              const metricName = (e.target as HTMLInputElement).value;
                              this.updateDraft(st.id, (prev) => {
                                const answers = [...prev.answers];
                                answers[aIdx] = {
                                  ...ans,
                                  metricName,
                                  isNativeMetric: !PORTABLE_METRIC_NAMES.has(metricName.trim()),
                                };
                                return { ...prev, answers };
                              });
                            }}
                          ></sl-input>
                          <sl-input
                            size="small"
                            type="number"
                            step="any"
                            label="Metric value"
                            .value=${ans.metricValue}
                            data-synth-answer-metric-value=${`${st.id}:${ans.questionId}`}
                            @sl-input=${(e: Event) => {
                              const metricValue = (e.target as HTMLInputElement).value;
                              this.updateDraft(st.id, (prev) => {
                                const answers = [...prev.answers];
                                answers[aIdx] = { ...ans, metricValue };
                                return { ...prev, answers };
                              });
                            }}
                          ></sl-input>
                        `
                      : nothing}
                  </div>
                `
              )}
            </div>
          `;
        })}
      </div>
    `;
  }

  private renderLiveConfirmDialog(): TemplateResult | typeof nothing {
    if (!this.showJudgmentControls) return nothing;
    return html`
      <sl-dialog
        label="Confirm live System One test"
        ?open=${this.liveConfirmOpen}
        data-live-test-confirm-dialog
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (!this.running) {
            this.liveConfirmOpen = false;
          }
        }}
      >
        <p style="margin: 0;">
          Running a live test invokes the configured System One provider without synthetic
          judgments:
        </p>
        <ul class="confirm-facts" data-live-test-confirm-facts>
          <li>Makes a live external provider call and may incur provider cost.</li>
          <li>Sends the selected sample message fields to the configured provider.</li>
          <li>No automatic retry is performed on failure.</li>
          <li>Requires <code>project.secret_read</code> permission on this project.</li>
          <li>Rate-limited to 30 requests per minute per caller per project.</li>
        </ul>
        <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
          <sl-button
            size="small"
            variant="default"
            ?disabled=${this.running}
            data-live-test-cancel
            @click=${() => {
              this.liveConfirmOpen = false;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            size="small"
            variant="warning"
            ?loading=${this.running}
            data-live-test-confirm
            @click=${() => void this.runTest('live')}
          >
            Run live test
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderResult(): TemplateResult | typeof nothing {
    const r = this.result;
    if (!r) return nothing;

    const hasSteps = Array.isArray(r.steps) && r.steps.length > 0;
    const adapted = hasSteps ? adaptTestResponseToStepTrace(r) : null;
    const observedRows = (r.steps ?? []).filter(
      (st) => st.executed && typeof st.observed === 'number'
    );

    return html`
      <div class="result-card" data-test-result>
        <div class="result-header">
          <sl-badge variant=${r.scope_matched ? 'primary' : 'neutral'} data-test-scope-matched>
            ${r.scope_matched ? 'Scope matched' : 'Scope not matched'}
          </sl-badge>
          <sl-badge
            variant=${r.class === 'violation'
              ? 'danger'
              : r.class === 'failed' || r.class === 'uncertain'
                ? 'warning'
                : 'success'}
            data-test-class
          >
            ${r.class}
          </sl-badge>
          <sl-badge variant=${r.outcome === 'reject' ? 'danger' : 'success'} data-test-outcome>
            ${r.outcome}
          </sl-badge>
          <span class="mono" data-test-action>${r.action}</span>
          <span class="note" data-test-elapsed>${r.elapsed_ms} ms</span>
        </div>

        <div class="kv-grid">
          <span class="kv-key">Surface</span>
          <span class="mono">${formatSurfaceLabel(r.surface)}</span>
          <span class="kv-key">Body size</span>
          <span class="mono" data-test-body-bytes>
            ${r.body_bytes} bytes${r.body_truncated ? ' (truncated)' : ''}
          </span>
          ${r.verdict
            ? html`
                <span class="kv-key">Chain verdict</span>
                <span class="mono" data-test-verdict>${r.verdict}</span>
              `
            : nothing}
          ${typeof r.through === 'number'
            ? html`
                <span class="kv-key">Through step</span>
                <span class="mono" data-test-through>${r.through}</span>
              `
            : nothing}
          ${r.deciding_step
            ? html`
                <span class="kv-key">Deciding step</span>
                <span class="mono" data-test-deciding-step>
                  ${r.deciding_step.id} (${r.deciding_step.role})
                </span>
              `
            : nothing}
          ${r.reason
            ? html`
                <span class="kv-key">Reject reason</span>
                <span data-test-reason>${r.reason}</span>
              `
            : nothing}
          ${r.remediation
            ? html`
                <span class="kv-key">Remediation</span>
                <span data-test-remediation>${r.remediation}</span>
              `
            : nothing}
        </div>

        ${observedRows.length > 0
          ? html`
              <h4 class="trace-heading">Verdict mapping comparisons (test panel only)</h4>
              <div class="comparison-list" data-test-step-comparisons>
                ${observedRows.map((sr) => {
                  const authored = this.effectiveSteps.find((s) => s.id === sr.id);
                  const vm = authored?.verdict_mapping;
                  const met =
                    sr.consumer_handling === 'reject:mapping' ||
                    sr.consumer_handling === 'skip_policy';
                  return html`
                    <div class="comparison-row" data-test-comparison-row=${sr.id}>
                      <span class="mono"><strong>${sr.id}</strong></span>
                      ${vm
                        ? html`
                            <span class="mono">
                              ${vm.metric} ${vm.op}
                              ${vm.threshold}${vm.floor
                                ? ` (floor ${vm.floor.metric} ${vm.floor.op} ${vm.floor.value})`
                                : ''}
                            </span>
                          `
                        : nothing}
                      <span class="mono" data-test-observed=${sr.id}>observed=${sr.observed}</span>
                      <sl-badge variant=${met ? 'primary' : 'neutral'} data-test-met=${sr.id}>
                        ${met ? 'met' : 'not met'}
                      </sl-badge>
                      ${sr.synthetic
                        ? html`<sl-badge variant="neutral">synthetic</sl-badge>`
                        : nothing}
                    </div>
                  `;
                })}
              </div>
            `
          : nothing}
        ${adapted
          ? html`
              <h4 class="trace-heading">Per-step trace</h4>
              ${adapted.truncated
                ? html`
                    <sl-alert variant="warning" open data-trace-truncated-notice>
                      <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                      Showing the first ${MAX_TRACE_STEPS} of ${adapted.totalStepCount} steps.
                    </sl-alert>
                  `
                : nothing}
              <scion-step-trace
                data-test-step-trace
                .steps=${adapted.steps}
                .through=${adapted.through}
                .decidingIndex=${adapted.decidingIndex}
                .unexecuted=${adapted.unexecuted}
                .verdict=${adapted.verdict}
                .outcomeLabels=${POLICY_TRACE_OUTCOME_LABELS}
                .reasonLabels=${POLICY_TRACE_REASON_LABELS}
                .roleLabels=${POLICY_TRACE_ROLE_LABELS}
                .dialectLabels=${POLICY_TRACE_DIALECT_LABELS}
                mode="expanded"
              ></scion-step-trace>
            `
          : nothing}
      </div>
    `;
  }

  override render(): TemplateResult {
    const targetName = this.policy?.name ?? this.inlineSpec?.name ?? 'Draft policy';
    const surfaces = this.availableSurfaces;

    return html`
      <div class="panel" data-policy-test-panel>
        <p class="note">
          Synthetic dry-run for <strong>${targetName}</strong>. Nothing is stored, no provider calls
          are made unless you explicitly confirm a live test, and sample bodies are never echoed in
          results.
        </p>

        <div class="field-grid">
          <sl-select
            size="small"
            label="Sample surface"
            hoist
            .value=${this.sampleSurface || surfaces[0]}
            data-test-surface-select
            @sl-change=${(e: Event) => {
              this.sampleSurface = (e.target as HTMLSelectElement).value;
            }}
          >
            ${surfaces.map((s) => html`<sl-option value=${s}>${formatSurfaceLabel(s)}</sl-option>`)}
          </sl-select>

          <sl-input
            size="small"
            type="number"
            min="0"
            label="Attachment count"
            .value=${String(this.sampleAttachmentCount)}
            data-test-attachment-count
            @sl-input=${(e: Event) => {
              const n = Number.parseInt((e.target as HTMLInputElement).value, 10);
              this.sampleAttachmentCount = Number.isFinite(n) && n >= 0 ? n : 0;
            }}
          ></sl-input>
        </div>

        <div class="checkbox-row">
          <sl-checkbox
            ?checked=${this.sampleHasChoices}
            data-test-has-choices
            @sl-change=${(e: Event) => {
              this.sampleHasChoices = (e.target as HTMLInputElement).checked;
            }}
          >
            has_choices
          </sl-checkbox>
          <sl-checkbox
            ?checked=${this.sampleUrgent}
            data-test-urgent
            @sl-change=${(e: Event) => {
              this.sampleUrgent = (e.target as HTMLInputElement).checked;
            }}
          >
            urgent
          </sl-checkbox>
        </div>

        <div>
          <label class="field-label" for="test-sample-body">Sample message body</label>
          <textarea
            id="test-sample-body"
            class="sample-body"
            placeholder="Enter sample text to evaluate..."
            .value=${this.sampleBody}
            data-test-sample-body
            @input=${(e: Event) => {
              this.sampleBody = (e.target as HTMLTextAreaElement).value;
            }}
          ></textarea>
        </div>

        ${this.renderSyntheticJudgmentInputs()}

        <div class="actions">
          <sl-button
            size="small"
            variant="primary"
            ?loading=${this.running}
            data-run-synthetic-test
            @click=${() => void this.runTest('synthetic')}
          >
            <sl-icon slot="prefix" name="play-circle"></sl-icon>
            Run synthetic test
          </sl-button>
          ${this.showJudgmentControls
            ? html`
                <sl-button
                  size="small"
                  variant="warning"
                  ?disabled=${this.running}
                  data-open-live-test-dialog
                  @click=${() => {
                    this.liveConfirmOpen = true;
                  }}
                >
                  Run live test…
                </sl-button>
              `
            : nothing}
        </div>

        ${this.error
          ? html`
              <sl-alert
                variant="danger"
                open
                data-test-error
                data-rate-limit-retry=${this.rateLimitRetryAfter !== null
                  ? String(this.rateLimitRetryAfter)
                  : ''}
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.error}
              </sl-alert>
            `
          : nothing}
        ${this.renderResult()} ${this.renderLiveConfirmDialog()}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-message-policy-test-panel': ScionMessagePolicyTestPanel;
  }
}
