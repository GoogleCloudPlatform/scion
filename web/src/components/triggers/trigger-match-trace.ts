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
 * Trigger match-trace viewer (`scion-trigger-match-trace`).
 *
 * Implements test-events-and-simulate-design §3.6 and UI-SH rev 2/3 (§2, §2a, §2b)
 * on top of the shared `<scion-step-trace>` component.
 *
 * Security invariants (Base B security review I1-I3, L1, R2-N1/N2):
 * - I1: Every label map (`TRIGGER_OUTCOME_LABELS`, `TRIGGER_REASON_LABELS`,
 *   `TRIGGER_ROLE_LABELS`, `TRIGGER_DIALECT_LABELS`, and the candidate detail
 *   maps) is a frozen closed constant derived strictly from engine enums, never
 *   from payload or response data. Unmapped tokens resolve to `"unknown"`.
 * - I2: Trigger IDs, step IDs, and agent IDs are rendered as plain text only
 *   and are NEVER bound to `href` or `src` attributes (IDs may contain `:`).
 * - I3: Candidates, per-candidate steps, unexecuted indices, actions, and notes
 *   are capped before passing to `<scion-step-trace>` or rendering, with an
 *   explicit truncated note whenever a cap is hit.
 * - L1: `debugRawTokens` is never enabled on `<scion-step-trace>`.
 * - R2-N1/N2: Duplicate step indices within a candidate are deduplicated
 *   (first entry wins) with a single `console.warn` per duplicate index.
 * - Values (`subject.value`, `event.subject`, `event.attributes`, `action.note`)
 *   render only when present in the response, as plain text (never HTML).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import '../shared/step-trace.js';
import {
  resolveOutcome,
  type StepTraceOutcomeLabels,
  type StepTraceStep,
} from '../shared/step-trace.js';
import {
  TRIGGER_ACTION_TYPES,
  type CandidateActionTrace,
  type CandidateTrace,
  type SimulateEventSummary,
} from './types.js';

/** Hard UI caps (I3) applied before passing data to `<scion-step-trace>` or rendering. */
export const MAX_TRACE_CANDIDATES = 32;
export const MAX_TRACE_STEPS_PER_CANDIDATE = 64;
export const MAX_TRACE_UNEXECUTED_PER_CANDIDATE = 64;
export const MAX_TRACE_ACTIONS_PER_CANDIDATE = 32;
export const MAX_TRACE_NOTES = 16;
export const MAX_TRACE_NOTE_LENGTH = 512;
export const MAX_TRACE_EVENT_ATTRIBUTES = 64;

/**
 * Closed outcome & element-class vocabulary (I1):
 * - Candidate outcomes (`pkg/hub/trigger/evaluate.go`)
 * - Rule element classes (`pkg/triggerrule/triggerrule.go`)
 */
export const TRIGGER_OUTCOME_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  matched: Object.freeze({ label: 'Matched', variant: 'success' as const }),
  no_match: Object.freeze({ label: 'No match', variant: 'neutral' as const }),
  skipped: Object.freeze({ label: 'Skipped', variant: 'warning' as const }),
  undetermined: Object.freeze({ label: 'Undetermined', variant: 'warning' as const }),
  false: Object.freeze({ label: 'False', variant: 'neutral' as const }),
  uncertain: Object.freeze({ label: 'Uncertain', variant: 'warning' as const }),
  failed: Object.freeze({ label: 'Failed', variant: 'danger' as const }),
  budget: Object.freeze({ label: 'Budget', variant: 'warning' as const }),
  not_evaluated: Object.freeze({ label: 'Not evaluated', variant: 'neutral' as const }),
});

/**
 * Closed candidate & element reason vocabulary (I1):
 * - Candidate reasons (`pkg/hub/trigger/evaluate.go`), including
 *   `source_unauthorized` and `corrupt_actions` (rev 1.1)
 * - Rule element reasons (`pkg/triggerrule/triggerrule.go`)
 */
export const TRIGGER_REASON_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  types: Object.freeze({ label: 'Type mismatch', variant: 'neutral' as const }),
  element_false: Object.freeze({ label: 'Rule false', variant: 'neutral' as const }),
  uncertain: Object.freeze({ label: 'Uncertain', variant: 'warning' as const }),
  failed: Object.freeze({ label: 'Failed', variant: 'danger' as const }),
  budget: Object.freeze({ label: 'Budget exhausted', variant: 'warning' as const }),
  paused: Object.freeze({ label: 'Paused', variant: 'neutral' as const }),
  not_evaluated: Object.freeze({ label: 'Not evaluated', variant: 'neutral' as const }),
  source_unauthorized: Object.freeze({ label: 'Source unauthorized', variant: 'danger' as const }),
  source_mismatch: Object.freeze({ label: 'Source mismatch', variant: 'neutral' as const }),
  corrupt_actions: Object.freeze({ label: 'Corrupt actions', variant: 'danger' as const }),
  agent_not_allowed: Object.freeze({ label: 'Agent not allowed', variant: 'danger' as const }),
  initiator_not_authorized: Object.freeze({
    label: 'Initiator not authorized',
    variant: 'danger' as const,
  }),
  source_kind_disabled: Object.freeze({
    label: 'Source kind disabled',
    variant: 'warning' as const,
  }),
  self_cause: Object.freeze({ label: 'Self cause', variant: 'neutral' as const }),
  agent_messages_excluded: Object.freeze({
    label: 'Agent messages excluded',
    variant: 'neutral' as const,
  }),
  budget_exhausted: Object.freeze({ label: 'Budget exhausted', variant: 'warning' as const }),
  compile_budget_exhausted: Object.freeze({
    label: 'Compile budget exhausted',
    variant: 'warning' as const,
  }),
  corrupt_rules: Object.freeze({ label: 'Corrupt rules', variant: 'danger' as const }),
  eval_failed: Object.freeze({ label: 'Evaluation failed', variant: 'danger' as const }),
  compile_error: Object.freeze({ label: 'Compile error', variant: 'danger' as const }),
  unsupported_dialect: Object.freeze({ label: 'Unsupported dialect', variant: 'warning' as const }),
});

/** Closed step role vocabulary (I1). */
export const TRIGGER_ROLE_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  filter: Object.freeze({ label: 'Filter', variant: 'neutral' as const }),
  subject: Object.freeze({ label: 'Subject', variant: 'neutral' as const }),
  judgment: Object.freeze({ label: 'Judgment', variant: 'primary' as const }),
});

/** Closed rule dialect vocabulary (I1). */
export const TRIGGER_DIALECT_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  cel: Object.freeze({ label: 'CEL', variant: 'neutral' as const }),
  system_one: Object.freeze({ label: 'System One', variant: 'primary' as const }),
});

/** Closed trigger status vocabulary (I1). */
export const TRIGGER_STATUS_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  active: Object.freeze({ label: 'Active', variant: 'success' as const }),
  paused: Object.freeze({ label: 'Paused', variant: 'warning' as const }),
});

/** Closed subject policy mode vocabulary (I1). */
export const SUBJECT_MODE_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  new: Object.freeze({ label: 'New', variant: 'neutral' as const }),
  skip: Object.freeze({ label: 'Skip', variant: 'neutral' as const }),
  reuse: Object.freeze({ label: 'Reuse', variant: 'primary' as const }),
});

/** Closed subject preview vocabulary (I1). */
export const SUBJECT_PREVIEW_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  free: Object.freeze({ label: 'Free', variant: 'success' as const }),
  busy: Object.freeze({ label: 'Busy', variant: 'warning' as const }),
  reuse: Object.freeze({ label: 'Reuse', variant: 'primary' as const }),
  unknown: Object.freeze({ label: 'Unknown', variant: 'neutral' as const }),
});

/** Closed action type vocabulary (I1; keys derived from `TRIGGER_ACTION_TYPES` matching `pkg/store/trigger_store.go`). */
export const ACTION_TYPE_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  [TRIGGER_ACTION_TYPES.DISPATCH_AGENT]: Object.freeze({
    label: 'Dispatch agent',
    variant: 'primary' as const,
  }),
  [TRIGGER_ACTION_TYPES.MESSAGE]: Object.freeze({
    label: 'Message',
    variant: 'primary' as const,
  }),
  [TRIGGER_ACTION_TYPES.GITHUB_COMMENT]: Object.freeze({
    label: 'GitHub comment',
    variant: 'primary' as const,
  }),
  [TRIGGER_ACTION_TYPES.EXEC]: Object.freeze({
    label: 'Exec',
    variant: 'primary' as const,
  }),
});

/** Closed action validate/authority vocabulary (I1, rev 1.1). */
export const ACTION_CHECK_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  ok: Object.freeze({ label: 'OK', variant: 'success' as const }),
  refused: Object.freeze({ label: 'Refused', variant: 'danger' as const }),
  skipped: Object.freeze({ label: 'Skipped', variant: 'neutral' as const }),
  failed: Object.freeze({ label: 'Failed', variant: 'danger' as const }),
  unknown: Object.freeze({ label: 'Unknown', variant: 'neutral' as const }),
});

/** Closed rate/concurrency limit preview vocabulary (I1). */
export const LIMIT_PREVIEW_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  ok: Object.freeze({ label: 'OK', variant: 'success' as const }),
  would_skip: Object.freeze({ label: 'Would skip', variant: 'warning' as const }),
  unknown: Object.freeze({ label: 'Unknown', variant: 'neutral' as const }),
});

/** Closed source enrichment status vocabulary (I1; matches `pkg/hub/trigger/evaluate.go` EnrichmentStatus*). */
export const ENRICHMENT_STATUS_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze({
  stored: Object.freeze({ label: 'Stored', variant: 'neutral' as const }),
  run: Object.freeze({ label: 'Run now', variant: 'warning' as const }),
  failed: Object.freeze({ label: 'Failed', variant: 'danger' as const }),
  'skipped(budget)': Object.freeze({ label: 'Skipped (budget)', variant: 'warning' as const }),
});

export interface CappedList<T> {
  items: T[];
  truncated: boolean;
  total: number;
}

export interface AdaptedCandidateTrace {
  steps: StepTraceStep[];
  unexecuted: number[];
  through?: number | undefined;
  decidingIndex?: number | undefined;
  stepsTruncated: boolean;
  totalSteps: number;
  unexecutedTruncated: boolean;
  totalUnexecuted: number;
}

/** Caps a candidate list to `MAX_TRACE_CANDIDATES` (I3). */
export function capCandidates(
  candidates: readonly CandidateTrace[] | undefined | null
): CappedList<CandidateTrace> {
  const list: readonly CandidateTrace[] = Array.isArray(candidates)
    ? (candidates as readonly CandidateTrace[])
    : [];
  if (list.length <= MAX_TRACE_CANDIDATES) {
    return { items: [...list], truncated: false, total: list.length };
  }
  return {
    items: list.slice(0, MAX_TRACE_CANDIDATES),
    truncated: true,
    total: list.length,
  };
}

/** Parses the numerator from `matched_through` (e.g., `"1/3"` -> `1`). */
export function parseMatchedThrough(raw: string | undefined): number | undefined {
  if (typeof raw !== 'string') return undefined;
  const m = /^(\d+)\s*\/\s*(\d+)$/.exec(raw.trim());
  if (!m) return undefined;
  const num = Number.parseInt(m[1], 10);
  return Number.isInteger(num) && num >= 0 ? num : undefined;
}

/**
 * Adapts a hub `CandidateTrace` into bounded props for `<scion-step-trace>`:
 * - Deduplicates element indices (warns once per duplicate index, first wins).
 * - Caps `steps` to `MAX_TRACE_STEPS_PER_CANDIDATE` and `unexecuted` to
 *   `MAX_TRACE_UNEXECUTED_PER_CANDIDATE` (I3).
 * - Derives `through` and `decidingIndex` for the rejecting/halting element.
 */
export function adaptCandidateToStepTrace(candidate: CandidateTrace): AdaptedCandidateTrace {
  const rawElements = Array.isArray(candidate.elements) ? candidate.elements : [];
  const seenIndices = new Set<number>();
  const warnedDupIndices = new Set<number>();
  const uniqueSteps: StepTraceStep[] = [];

  for (const el of rawElements) {
    if (!el || typeof el.i !== 'number' || !Number.isInteger(el.i)) {
      continue;
    }
    if (seenIndices.has(el.i)) {
      if (!warnedDupIndices.has(el.i)) {
        warnedDupIndices.add(el.i);
        console.warn(`scion-trigger-match-trace: ignoring duplicate element index ${el.i}`);
      }
      continue;
    }
    seenIndices.add(el.i);
    uniqueSteps.push({
      index: el.i,
      dialect: el.dialect,
      class: el.class,
      reason: el.reason,
      durationMs: el.duration_ms,
      provenance: el.provenance,
    });
  }

  const stepsTruncated = uniqueSteps.length > MAX_TRACE_STEPS_PER_CANDIDATE;
  const steps = stepsTruncated ? uniqueSteps.slice(0, MAX_TRACE_STEPS_PER_CANDIDATE) : uniqueSteps;

  const rawUnexecuted = Array.isArray(candidate.unexecuted) ? candidate.unexecuted : [];
  const validUnexecuted: number[] = [];
  const seenUnexec = new Set<number>();
  for (const idx of rawUnexecuted) {
    if (typeof idx === 'number' && Number.isInteger(idx) && !seenUnexec.has(idx)) {
      seenUnexec.add(idx);
      validUnexecuted.push(idx);
    }
  }
  const unexecutedTruncated = validUnexecuted.length > MAX_TRACE_UNEXECUTED_PER_CANDIDATE;
  const unexecuted = unexecutedTruncated
    ? validUnexecuted.slice(0, MAX_TRACE_UNEXECUTED_PER_CANDIDATE)
    : validUnexecuted;

  const through = parseMatchedThrough(candidate.matched_through);

  let decidingIndex: number | undefined;
  if (candidate.outcome !== 'matched' && uniqueSteps.length > 0) {
    const nonMatched = [...uniqueSteps].reverse().find((s) => s.class !== 'matched');
    const candidateIdx = nonMatched ? nonMatched.index : uniqueSteps[uniqueSteps.length - 1].index;
    // Only highlight decidingIndex if the deciding step is within the visible (uncapped) slice.
    if (steps.some((s) => s.index === candidateIdx)) {
      decidingIndex = candidateIdx;
    }
  }

  return {
    steps,
    unexecuted,
    through,
    decidingIndex,
    stepsTruncated,
    totalSteps: uniqueSteps.length,
    unexecutedTruncated,
    totalUnexecuted: validUnexecuted.length,
  };
}

function isRulesChangedNote(note: string): boolean {
  return /rules changed since this event/i.test(note);
}

function isSourceKindDisabledNote(note: string): boolean {
  return /source kind is disabled/i.test(note);
}

function parseEnrichmentNote(note: string): string | null {
  const m = /^enrichment:\s*(.+)$/i.exec(note.trim());
  return m ? m[1].trim() : null;
}

function capNoteText(note: string): string {
  return note.length > MAX_TRACE_NOTE_LENGTH ? `${note.slice(0, MAX_TRACE_NOTE_LENGTH)}…` : note;
}

@customElement('scion-trigger-match-trace')
export class ScionTriggerMatchTrace extends LitElement {
  @property({ type: Array })
  candidates: readonly CandidateTrace[] = [];

  @property({ type: Array })
  notes: readonly string[] = [];

  @property({ type: Number })
  budgetUsedMs?: number;

  @property({ type: Object })
  event?: SimulateEventSummary;

  @state()
  private collapsedCandidates: ReadonlySet<number> = new Set();

  static override styles = css`
    :host {
      display: block;
      color: var(--scion-text);
    }

    .match-trace-root {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .trace-meta-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-secondary);
    }

    .notes-list {
      margin: 0;
      padding-left: 1.25rem;
    }

    .truncated-note {
      font-size: 0.75rem;
      color: var(--scion-badge-warning-text);
      background: var(--scion-badge-warning-bg);
      padding: 0.375rem 0.625rem;
      border-radius: var(--scion-radius-sm);
    }

    .empty-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px dashed var(--scion-border);
      border-radius: var(--scion-radius-sm);
    }

    .candidate-list {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
    }

    .candidate-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      overflow: hidden;
    }

    .candidate-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      width: 100%;
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: none;
      color: inherit;
      font: inherit;
      text-align: left;
      cursor: pointer;
    }

    .candidate-header:focus-visible {
      outline: 2px solid var(--scion-border-active);
      outline-offset: -2px;
    }

    .candidate-header-left {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      min-width: 0;
    }

    .candidate-header-right {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
      flex-shrink: 0;
    }

    .candidate-name {
      font-weight: 600;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .candidate-id,
    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-secondary);
    }

    .muted {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .chip {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      font-size: 0.75rem;
      font-weight: 600;
      border-radius: var(--scion-radius-sm);
      background: var(--scion-badge-neutral-bg);
      color: var(--scion-badge-neutral-text);
    }

    .chip[data-variant='primary'] {
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
    }

    .chip[data-variant='success'] {
      background: var(--scion-badge-success-bg);
      color: var(--scion-badge-success-text);
    }

    .chip[data-variant='warning'] {
      background: var(--scion-badge-warning-bg);
      color: var(--scion-badge-warning-text);
    }

    .chip[data-variant='danger'] {
      background: var(--scion-badge-danger-bg);
      color: var(--scion-badge-danger-text);
    }

    .candidate-body {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      padding: 0.75rem;
      border-top: 1px solid var(--scion-border);
    }

    .subblock {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      padding: 0.5rem 0.625rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      font-size: 0.8125rem;
    }

    .subblock-title {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
    }

    .inline-fields {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .field-pair {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
    }

    .action-row {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
      padding: 0.25rem 0;
      border-bottom: 1px solid var(--scion-border);
    }

    .action-row:last-child {
      border-bottom: none;
    }

    .action-note {
      font-size: 0.75rem;
      color: var(--scion-text-secondary);
    }

    .kv-list {
      display: grid;
      grid-template-columns: auto 1fr;
      gap: 0.25rem 0.75rem;
      margin: 0;
      font-size: 0.75rem;
    }

    .kv-list dt {
      font-family: var(--scion-font-mono);
      color: var(--scion-text-muted);
    }

    .kv-list dd {
      margin: 0;
      font-family: var(--scion-font-mono);
      color: var(--scion-text);
      word-break: break-word;
    }
  `;

  private toggleCandidate(idx: number): void {
    const next = new Set(this.collapsedCandidates);
    if (next.has(idx)) {
      next.delete(idx);
    } else {
      next.add(idx);
    }
    this.collapsedCandidates = next;
  }

  private renderClosedChip(
    rawToken: unknown,
    labels: Readonly<StepTraceOutcomeLabels>,
    dataAttr: string
  ): TemplateResult {
    const resolved = resolveOutcome(rawToken, labels);
    const tokenAttr = resolved.known && resolved.token ? resolved.token : 'unknown';
    return html`
      <span
        class="chip"
        data-variant=${resolved.variant}
        data-token-kind=${dataAttr}
        data-token-value=${tokenAttr}
        ?data-unknown-token=${!resolved.known}
        >${resolved.label}</span
      >
    `;
  }

  private renderNotes(): TemplateResult | typeof nothing {
    const rawNotes = Array.isArray(this.notes)
      ? this.notes.filter((n): n is string => typeof n === 'string' && n.length > 0)
      : [];
    if (rawNotes.length === 0) return nothing;

    const notesTruncated = rawNotes.length > MAX_TRACE_NOTES;
    const capped = notesTruncated ? rawNotes.slice(0, MAX_TRACE_NOTES) : rawNotes;

    const sourceKindDisabled: string[] = [];
    const rulesChanged: string[] = [];
    const enrichmentStatuses: string[] = [];
    const otherNotes: string[] = [];

    for (const note of capped) {
      const enrichToken = parseEnrichmentNote(note);
      if (enrichToken !== null) {
        enrichmentStatuses.push(enrichToken);
      } else if (isSourceKindDisabledNote(note)) {
        sourceKindDisabled.push(capNoteText(note));
      } else if (isRulesChangedNote(note)) {
        rulesChanged.push(capNoteText(note));
      } else {
        otherNotes.push(capNoteText(note));
      }
    }

    return html`
      ${sourceKindDisabled.length > 0
        ? html`
            <sl-alert variant="warning" open data-source-kind-disabled-banner>
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${sourceKindDisabled.map((note) => html`<div>${note}</div>`)}
            </sl-alert>
          `
        : nothing}
      ${rulesChanged.length > 0
        ? html`
            <sl-alert variant="warning" open data-rules-changed-banner>
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${rulesChanged.map((note) => html`<div>${note}</div>`)}
            </sl-alert>
          `
        : nothing}
      ${enrichmentStatuses.length > 0
        ? html`
            <div class="inline-fields" data-enrichment-notes>
              ${enrichmentStatuses.map(
                (statusToken) => html`
                  <span class="field-pair">
                    <span class="muted">Enrichment:</span>
                    ${this.renderClosedChip(
                      statusToken,
                      ENRICHMENT_STATUS_LABELS,
                      'enrichment-status'
                    )}
                  </span>
                `
              )}
            </div>
          `
        : nothing}
      ${otherNotes.length > 0
        ? html`
            <sl-alert variant="primary" open data-trace-notes>
              <sl-icon slot="icon" name="info-circle"></sl-icon>
              <ul class="notes-list">
                ${otherNotes.map((note) => html`<li>${note}</li>`)}
              </ul>
            </sl-alert>
          `
        : nothing}
      ${notesTruncated
        ? html`
            <div class="truncated-note" data-notes-truncated>
              Showing first ${MAX_TRACE_NOTES} of ${rawNotes.length} notes (truncated).
            </div>
          `
        : nothing}
    `;
  }

  private renderEventValues(): TemplateResult | typeof nothing {
    const ev = this.event;
    if (!ev) return nothing;
    const hasSubject = typeof ev.subject === 'string' && ev.subject.length > 0;
    const allAttrEntries =
      ev.attributes && typeof ev.attributes === 'object' ? Object.entries(ev.attributes) : [];
    if (!hasSubject && allAttrEntries.length === 0) return nothing;

    const attrsTruncated = allAttrEntries.length > MAX_TRACE_EVENT_ATTRIBUTES;
    const attrEntries = attrsTruncated
      ? allAttrEntries.slice(0, MAX_TRACE_EVENT_ATTRIBUTES)
      : allAttrEntries;

    return html`
      <div class="subblock" data-simulate-event-values>
        <div class="subblock-title">Evaluated Event Values</div>
        <dl class="kv-list">
          ${hasSubject
            ? html`
                <dt>subject</dt>
                <dd data-event-value-subject>${ev.subject}</dd>
              `
            : nothing}
          ${attrEntries.map(
            ([k, v]) => html`
              <dt>${k}</dt>
              <dd data-event-value-attr=${k}>${v}</dd>
            `
          )}
        </dl>
        ${attrsTruncated
          ? html`
              <div class="truncated-note" data-event-attributes-truncated>
                Showing first ${MAX_TRACE_EVENT_ATTRIBUTES} of ${allAttrEntries.length} event
                attributes (truncated).
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderSubjectBlock(cand: CandidateTrace): TemplateResult | typeof nothing {
    const subj = cand.subject;
    if (!subj) return nothing;
    const hasValue = typeof subj.value === 'string' && subj.value.length > 0;
    const hasAgentId = typeof subj.agent_id === 'string' && subj.agent_id.length > 0;
    return html`
      <div class="subblock" data-candidate-subject>
        <div class="subblock-title">Subject Preview</div>
        <div class="inline-fields">
          ${subj.mode
            ? html`
                <span class="field-pair">
                  <span class="muted">Mode:</span>
                  ${this.renderClosedChip(subj.mode, SUBJECT_MODE_LABELS, 'subject-mode')}
                </span>
              `
            : nothing}
          ${subj.preview
            ? html`
                <span class="field-pair">
                  <span class="muted">Preview:</span>
                  ${this.renderClosedChip(subj.preview, SUBJECT_PREVIEW_LABELS, 'subject-preview')}
                </span>
              `
            : nothing}
          ${hasAgentId
            ? html`
                <span class="field-pair">
                  <span class="muted">Agent:</span>
                  <span class="mono" data-subject-agent-id>${subj.agent_id}</span>
                </span>
              `
            : nothing}
          ${hasValue
            ? html`
                <span class="field-pair">
                  <span class="muted">Value:</span>
                  <span class="mono" data-subject-value>${subj.value}</span>
                </span>
              `
            : nothing}
        </div>
      </div>
    `;
  }

  private renderActionsBlock(cand: CandidateTrace): TemplateResult | typeof nothing {
    const rawActions = Array.isArray(cand.actions) ? cand.actions : [];
    if (rawActions.length === 0) return nothing;
    const actionsTruncated = rawActions.length > MAX_TRACE_ACTIONS_PER_CANDIDATE;
    const actions: CandidateActionTrace[] = actionsTruncated
      ? rawActions.slice(0, MAX_TRACE_ACTIONS_PER_CANDIDATE)
      : rawActions;

    return html`
      <div class="subblock" data-candidate-actions>
        <div class="subblock-title">Actions (${rawActions.length})</div>
        ${actions.map(
          (act) => html`
            <div class="action-row" data-candidate-action=${act.index}>
              <span class="mono">#${act.index}</span>
              ${this.renderClosedChip(act.type, ACTION_TYPE_LABELS, 'action-type')}
              <span class="field-pair">
                <span class="muted">Validate:</span>
                ${this.renderClosedChip(act.validate, ACTION_CHECK_LABELS, 'action-validate')}
              </span>
              ${act.authority
                ? html`
                    <span class="field-pair">
                      <span class="muted">Authority:</span>
                      ${this.renderClosedChip(
                        act.authority,
                        ACTION_CHECK_LABELS,
                        'action-authority'
                      )}
                    </span>
                  `
                : nothing}
              ${act.note
                ? html`<span class="action-note" data-action-note>${act.note}</span>`
                : nothing}
            </div>
          `
        )}
        ${actionsTruncated
          ? html`
              <div class="truncated-note" data-actions-truncated>
                Showing first ${MAX_TRACE_ACTIONS_PER_CANDIDATE} of ${rawActions.length} actions
                (truncated).
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderLimitsBlock(cand: CandidateTrace): TemplateResult | typeof nothing {
    const limits = cand.limits;
    if (!limits || (!limits.rate && !limits.concurrency)) return nothing;
    return html`
      <div class="subblock" data-candidate-limits>
        <div class="subblock-title">Limits Preview</div>
        <div class="inline-fields">
          ${limits.rate
            ? html`
                <span class="field-pair">
                  <span class="muted">Rate:</span>
                  ${this.renderClosedChip(limits.rate, LIMIT_PREVIEW_LABELS, 'limit-rate')}
                </span>
              `
            : nothing}
          ${limits.concurrency
            ? html`
                <span class="field-pair">
                  <span class="muted">Concurrency:</span>
                  ${this.renderClosedChip(
                    limits.concurrency,
                    LIMIT_PREVIEW_LABELS,
                    'limit-concurrency'
                  )}
                </span>
              `
            : nothing}
        </div>
      </div>
    `;
  }

  private renderCandidate(cand: CandidateTrace, idx: number): TemplateResult {
    const adapted = adaptCandidateToStepTrace(cand);
    const expanded = !this.collapsedCandidates.has(idx);
    const resolvedOutcome = resolveOutcome(cand.outcome, TRIGGER_OUTCOME_LABELS);
    const outcomeToken =
      resolvedOutcome.known && resolvedOutcome.token ? resolvedOutcome.token : 'unknown';

    return html`
      <div class="candidate-card" data-candidate-row=${idx} data-candidate-outcome=${outcomeToken}>
        <button
          type="button"
          class="candidate-header"
          aria-expanded=${expanded ? 'true' : 'false'}
          data-candidate-toggle=${idx}
          @click=${(): void => this.toggleCandidate(idx)}
        >
          <span class="candidate-header-left">
            <sl-icon name=${expanded ? 'chevron-down' : 'chevron-right'}></sl-icon>
            <span class="candidate-name">${cand.trigger?.name || 'Unnamed trigger'}</span>
            ${cand.trigger?.id
              ? html`<span class="candidate-id" data-candidate-trigger-id>${cand.trigger.id}</span>`
              : nothing}
            ${typeof cand.trigger?.revision === 'number'
              ? html`<span class="muted">rev ${cand.trigger.revision}</span>`
              : nothing}
            ${this.renderClosedChip(cand.trigger?.status, TRIGGER_STATUS_LABELS, 'trigger-status')}
          </span>
          <span class="candidate-header-right">
            ${this.renderClosedChip(cand.outcome, TRIGGER_OUTCOME_LABELS, 'candidate-outcome')}
            ${cand.reason
              ? this.renderClosedChip(cand.reason, TRIGGER_REASON_LABELS, 'candidate-reason')
              : nothing}
            ${cand.matched_through
              ? html`<span class="mono" data-candidate-through>${cand.matched_through}</span>`
              : nothing}
            ${cand.decided_dialect
              ? this.renderClosedChip(
                  cand.decided_dialect,
                  TRIGGER_DIALECT_LABELS,
                  'decided-dialect'
                )
              : nothing}
          </span>
        </button>

        ${expanded
          ? html`
              <div class="candidate-body" data-candidate-body=${idx}>
                <div class="inline-fields">
                  <span class="field-pair">
                    <span class="muted">Event types filter:</span>
                    <span
                      class="chip"
                      data-variant=${cand.types?.match ? 'success' : 'neutral'}
                      data-candidate-types-match=${cand.types?.match ? 'true' : 'false'}
                      >${cand.types?.match ? 'Matched' : 'Did not match'}</span
                    >
                  </span>
                </div>

                <scion-step-trace
                  .steps=${adapted.steps}
                  .unexecuted=${adapted.unexecuted}
                  .through=${adapted.through}
                  .decidingIndex=${adapted.decidingIndex}
                  .verdict=${cand.outcome}
                  .outcomeLabels=${TRIGGER_OUTCOME_LABELS}
                  .reasonLabels=${TRIGGER_REASON_LABELS}
                  .roleLabels=${TRIGGER_ROLE_LABELS}
                  .dialectLabels=${TRIGGER_DIALECT_LABELS}
                  mode="expanded"
                ></scion-step-trace>

                ${adapted.stepsTruncated || adapted.unexecutedTruncated
                  ? html`
                      <div class="truncated-note" data-steps-truncated>
                        ${adapted.stepsTruncated
                          ? `Steps truncated to first ${MAX_TRACE_STEPS_PER_CANDIDATE} of ${adapted.totalSteps}. `
                          : ''}
                        ${adapted.unexecutedTruncated
                          ? `Unexecuted steps truncated to first ${MAX_TRACE_UNEXECUTED_PER_CANDIDATE} of ${adapted.totalUnexecuted}.`
                          : ''}
                      </div>
                    `
                  : nothing}
                ${this.renderSubjectBlock(cand)} ${this.renderActionsBlock(cand)}
                ${this.renderLimitsBlock(cand)}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  override render(): TemplateResult {
    const capped = capCandidates(this.candidates);
    const hasBudget =
      typeof this.budgetUsedMs === 'number' &&
      Number.isFinite(this.budgetUsedMs) &&
      this.budgetUsedMs >= 0;

    return html`
      <div class="match-trace-root" data-trigger-match-trace>
        ${this.renderNotes()}
        ${capped.truncated
          ? html`
              <div class="truncated-note" data-candidates-truncated>
                Showing first ${MAX_TRACE_CANDIDATES} of ${capped.total} candidate triggers
                (truncated).
              </div>
            `
          : nothing}
        ${this.renderEventValues()}
        <div class="trace-meta-bar">
          <span>Candidates evaluated: ${capped.total}</span>
          ${hasBudget
            ? html`<span class="mono" data-budget-used
                >Budget used: ${Math.round(this.budgetUsedMs!)}ms</span
              >`
            : nothing}
        </div>
        ${capped.items.length === 0
          ? html`
              <div class="empty-note" data-no-candidates>
                No candidate triggers matched this event source.
              </div>
            `
          : html`
              <div class="candidate-list">
                ${capped.items.map((cand, idx) => this.renderCandidate(cand, idx))}
              </div>
            `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-match-trace': ScionTriggerMatchTrace;
  }
}
