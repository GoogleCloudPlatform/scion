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
 * Project Rule Proposals view (`<scion-rule-proposal-list>`).
 *
 * Lists trigger rule proposals with status filtering and cursor paging,
 * displays proposal details (proposer, verb, target, base revision,
 * before/after diff summary, timestamps, and outcome), and approves or rejects
 * pending proposals through the existing decision-answer path.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { answerDecision } from '../../client/decision-prompts.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { resourceStyles } from '../shared/resource-styles.js';
import {
  RULE_PROPOSAL_STATUSES,
  proposalStatusBadgeVariant,
  type GetRuleProposalResponse,
  type ListRuleProposalsResponse,
  type RuleProposalDiffView,
  type RuleProposalView,
} from './types.js';

const PROPOSAL_PAGE_LIMIT = 25;

type ProposalStatusFilter = 'all' | (typeof RULE_PROPOSAL_STATUSES)[number];

const STATUS_FILTER_OPTIONS: ReadonlyArray<{ value: ProposalStatusFilter; label: string }> = [
  { value: 'pending', label: 'Pending' },
  { value: 'approved', label: 'Approved' },
  { value: 'rejected', label: 'Rejected' },
  { value: 'withdrawn', label: 'Withdrawn' },
  { value: 'stale', label: 'Stale' },
  { value: 'expired', label: 'Expired' },
  { value: 'all', label: 'All statuses' },
];

function shortId(id: string, maxLen = 8): string {
  return id.length > maxLen ? id.slice(0, maxLen) : id;
}

function formatProposer(p: RuleProposalView): string {
  const label = (p.proposerLabel || p.proposerPrincipalId || '').trim();
  if (p.proposerDeleted && !label.toLowerCase().includes('deleted')) {
    return label ? `${label} (deleted)` : 'proposer deleted';
  }
  return label || '—';
}

function formatTargetSummary(p: RuleProposalView): string {
  const id = p.targetId?.trim();
  if (!id) return 'New trigger';
  const name = p.diff?.targetName?.trim();
  return name ? `${name} (${shortId(id)})` : shortId(id);
}

function formatApprover(p: RuleProposalView): string {
  const id = p.approverPrincipalId?.trim();
  if (!id) return '—';
  const kind = p.approverPrincipalKind?.trim();
  return kind ? `${kind}:${id}` : id;
}

function formatDiffValue(value: unknown): string {
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

function formatProposalContent(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return trimmed;
  }
}

function generateIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `rp-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
}

@customElement('scion-rule-proposal-list')
export class ScionRuleProposalList extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: Boolean })
  active = true;

  @state() private statusFilter: ProposalStatusFilter = 'pending';
  @state() private proposals: RuleProposalView[] = [];
  @state() private scope = '';
  @state() private nextCursor = '';
  @state() private totalCount = 0;
  @state() private loading = true;
  @state() private loadingMore = false;
  @state() private error: string | null = null;

  // Detail dialog state
  @state() private detailOpen = false;
  @state() private detailLoading = false;
  @state() private detailError: string | null = null;
  @state() private detailProposal: RuleProposalView | null = null;

  // Decision-answer (approve / reject) state
  @state() private rejectReason = '';
  @state() private actionSubmitting: 'approve' | 'reject' | null = null;
  @state() private actionError: string | null = null;

  private loadSeq = 0;
  private detailSeq = 0;
  private listAbortController: AbortController | null = null;
  private hasLoadedOnce = false;

  static override styles = [
    resourceStyles,
    keyboardSafeDialogStyles,
    css`
      .toolbar {
        display: flex;
        flex-wrap: wrap;
        align-items: flex-end;
        justify-content: space-between;
        gap: 0.75rem;
        margin-bottom: 1rem;
      }

      .toolbar-filters {
        display: flex;
        flex-wrap: wrap;
        align-items: flex-end;
        gap: 0.75rem;
      }

      .toolbar-filters sl-select {
        min-width: 180px;
      }

      .toolbar-actions {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .result-count {
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .scope-banner {
        margin-bottom: 0.75rem;
      }

      .mono {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .muted {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .proposal-summary {
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
        margin-top: 0.125rem;
        max-width: 28rem;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }

      .link-btn {
        background: none;
        border: none;
        padding: 0;
        color: var(--scion-primary);
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
        cursor: pointer;
        text-decoration: underline;
        text-align: left;
      }

      .load-more {
        display: flex;
        justify-content: center;
        margin-top: 1rem;
      }

      .detail-dialog::part(panel) {
        width: min(760px, 94vw);
        max-width: 94vw;
      }

      .detail-header-badges {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
        margin-bottom: 1rem;
      }

      .detail-section {
        margin-bottom: 1.25rem;
      }

      .detail-section:last-child {
        margin-bottom: 0;
      }

      .detail-title {
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-muted);
        margin-bottom: 0.5rem;
      }

      .kv-table {
        width: 100%;
        border-collapse: collapse;
        font-size: 0.8125rem;
      }

      .kv-table td {
        padding: 0.375rem 0.5rem;
        border-bottom: 1px solid var(--scion-border);
        vertical-align: top;
        word-break: break-word;
      }

      .kv-table tr:last-child td {
        border-bottom: none;
      }

      .kv-table td:first-child {
        width: 10rem;
        white-space: nowrap;
      }

      .diff-grid {
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
        gap: 0.75rem;
      }

      .diff-card {
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        padding: 0.75rem;
      }

      .diff-card-title {
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text-muted);
        margin-bottom: 0.5rem;
      }

      .diff-entry {
        margin-bottom: 0.5rem;
      }

      .diff-entry:last-child {
        margin-bottom: 0;
      }

      .diff-key {
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .json-viewer {
        margin: 0.25rem 0 0 0;
        padding: 0.5rem 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
        overflow-x: auto;
        white-space: pre-wrap;
        word-break: break-word;
        max-height: 260px;
      }

      .review-box {
        padding: 0.875rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .review-actions {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.projectId && this.active) {
      void this.loadProposals(false);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.listAbortController?.abort();
    this.listAbortController = null;
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('projectId') && this.projectId) {
      this.hasLoadedOnce = false;
      if (this.active) {
        void this.loadProposals(false);
      }
      return;
    }
    if (changed.has('active') && this.active && this.projectId && !this.hasLoadedOnce) {
      void this.loadProposals(false);
    }
  }

  async loadProposals(append: boolean): Promise<void> {
    if (!this.projectId) return;

    const seq = ++this.loadSeq;
    this.listAbortController?.abort();
    const controller = new AbortController();
    this.listAbortController = controller;

    if (append) {
      this.loadingMore = true;
    } else {
      this.loading = true;
      this.error = null;
    }

    const params = new URLSearchParams();
    params.set('limit', String(PROPOSAL_PAGE_LIMIT));
    if (this.statusFilter !== 'all') {
      params.set('status', this.statusFilter);
    }
    if (append && this.nextCursor) {
      params.set('cursor', this.nextCursor);
    }

    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/rule-proposals?${params.toString()}`,
        { signal: controller.signal }
      );
      if (seq !== this.loadSeq || !this.isConnected) return;

      if (res.status === 404) {
        this.proposals = [];
        this.nextCursor = '';
        this.totalCount = 0;
        this.dispatchEvent(
          new CustomEvent('proposals-unavailable', { bubbles: true, composed: true })
        );
        return;
      }

      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }

      const data = (await res.json()) as ListRuleProposalsResponse;
      if (seq !== this.loadSeq || !this.isConnected) return;

      const items = Array.isArray(data.proposals) ? data.proposals : [];
      this.proposals = append ? [...this.proposals, ...items] : items;
      this.scope = data.scope ?? '';
      this.nextCursor = data.nextCursor ?? '';
      this.totalCount =
        typeof data.totalCount === 'number' ? data.totalCount : this.proposals.length;
      this.hasLoadedOnce = true;
    } catch (err) {
      if (controller.signal.aborted || seq !== this.loadSeq || !this.isConnected) return;
      this.error = err instanceof Error ? err.message : 'Failed to load rule proposals';
    } finally {
      if (seq === this.loadSeq && this.isConnected) {
        this.loading = false;
        this.loadingMore = false;
      }
    }
  }

  async openProposalDetail(proposalId: string): Promise<void> {
    if (!this.projectId || !proposalId) return;

    this.detailOpen = true;
    this.detailLoading = true;
    this.detailError = null;
    this.actionError = null;
    this.actionSubmitting = null;
    this.rejectReason = '';

    await this.fetchProposalDetail(proposalId);
  }

  private async fetchProposalDetail(proposalId: string): Promise<void> {
    const seq = ++this.detailSeq;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/rule-proposals/${encodeURIComponent(proposalId)}`
      );
      if (seq !== this.detailSeq || !this.isConnected) return;

      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }

      const data = (await res.json()) as GetRuleProposalResponse;
      if (seq !== this.detailSeq || !this.isConnected) return;

      this.detailProposal = data.proposal ?? null;
      if (!this.detailProposal) {
        this.detailError = 'Proposal detail response was empty.';
      }
    } catch (err) {
      if (seq !== this.detailSeq || !this.isConnected) return;
      this.detailError = err instanceof Error ? err.message : 'Failed to load proposal detail';
    } finally {
      if (seq === this.detailSeq && this.isConnected) {
        this.detailLoading = false;
      }
    }
  }

  private async submitDecision(choice: 'approve' | 'reject'): Promise<void> {
    const prop = this.detailProposal;
    if (!prop || prop.status !== 'pending' || !prop.decisionRef || this.actionSubmitting) {
      return;
    }

    this.actionSubmitting = choice;
    this.actionError = null;

    const idempotencyKey = generateIdempotencyKey();
    const comment = choice === 'reject' ? this.rejectReason.trim() || undefined : undefined;

    try {
      const result = await answerDecision(
        prop.decisionRef,
        choice,
        idempotencyKey,
        undefined,
        undefined,
        comment
      );
      if (!this.isConnected) return;

      if (result.ok) {
        this.rejectReason = '';
        this.dispatchEvent(
          new CustomEvent('proposal-decided', {
            detail: { proposalId: prop.id, choice },
            bubbles: true,
            composed: true,
          })
        );
        await Promise.all([this.fetchProposalDetail(prop.id), this.loadProposals(false)]);
      } else {
        this.actionError = result.message;
        if (result.status === 409) {
          await Promise.all([this.fetchProposalDetail(prop.id), this.loadProposals(false)]);
        }
      }
    } finally {
      if (this.isConnected) {
        this.actionSubmitting = null;
      }
    }
  }

  private handleStatusChange(e: Event): void {
    const target = e.target as HTMLElement & { value?: string };
    const next = (target.value || 'pending') as ProposalStatusFilter;
    if (next === this.statusFilter) return;
    this.statusFilter = next;
    this.nextCursor = '';
    void this.loadProposals(false);
  }

  private renderDiffMap(title: string, map: Record<string, unknown>) {
    const keys = Object.keys(map).sort();
    return html`
      <div class="diff-card" data-proposal-diff-side=${title.toLowerCase()}>
        <div class="diff-card-title">${title}</div>
        ${keys.map(
          (key) => html`
            <div class="diff-entry">
              <div class="diff-key">${key}</div>
              <pre class="json-viewer">${formatDiffValue(map[key])}</pre>
            </div>
          `
        )}
      </div>
    `;
  }

  private renderDiffSection(diff: RuleProposalDiffView) {
    const hasBefore = diff.before && Object.keys(diff.before).length > 0;
    const hasAfter = diff.after && Object.keys(diff.after).length > 0;
    if (!hasBefore && !hasAfter) return nothing;

    return html`
      <div class="detail-section" data-proposal-diff>
        <div class="detail-title">Diff Summary</div>
        <div class="diff-grid">
          ${hasBefore ? this.renderDiffMap('Before', diff.before!) : nothing}
          ${hasAfter ? this.renderDiffMap('After', diff.after!) : nothing}
        </div>
      </div>
    `;
  }

  private renderDetailDialog() {
    const prop = this.detailProposal;
    const canReview =
      prop !== null &&
      prop.status === 'pending' &&
      Boolean(prop.decisionRef?.trim()) &&
      this.scope !== 'caller';

    return html`
      <sl-dialog
        class="detail-dialog"
        label=${prop ? `Proposal ${shortId(prop.id)}` : 'Rule Proposal'}
        ?open=${this.detailOpen}
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.detailOpen = false;
          this.actionError = null;
        }}
      >
        ${this.detailLoading
          ? html`
              <div class="loading-state" data-proposal-detail-loading>
                <sl-spinner></sl-spinner>
                <p>Loading proposal...</p>
              </div>
            `
          : this.detailError
            ? html`
                <sl-alert variant="danger" open data-proposal-detail-error>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.detailError}
                </sl-alert>
              `
            : prop
              ? html`
                  <div class="detail-header-badges">
                    <sl-badge
                      variant=${proposalStatusBadgeVariant(prop.status)}
                      data-proposal-detail-status
                    >
                      ${prop.status}
                    </sl-badge>
                    <sl-badge variant="neutral">${prop.verb}</sl-badge>
                    <span class="mono">${prop.id}</span>
                  </div>

                  ${prop.governsProposer
                    ? html`
                        <div class="detail-section">
                          <sl-alert variant="warning" open data-proposal-governs-warning>
                            <sl-icon slot="icon" name="shield-exclamation"></sl-icon>
                            ${prop.governsProposerReason?.trim() ||
                            'This proposal modifies or deletes a rule that governs the proposing agent.'}
                          </sl-alert>
                        </div>
                      `
                    : nothing}
                  ${prop.summary?.trim()
                    ? html`
                        <div class="detail-section" data-proposal-detail-summary>
                          <div class="detail-title">Summary</div>
                          <div>${prop.summary}</div>
                        </div>
                      `
                    : nothing}

                  <div class="detail-section">
                    <div class="detail-title">Metadata</div>
                    <table class="kv-table">
                      <tr>
                        <td class="muted">Proposer</td>
                        <td>
                          ${formatProposer(prop)}
                          ${prop.proposerPrincipalKind && prop.proposerPrincipalId
                            ? html`<span class="muted">
                                (${prop.proposerPrincipalKind}:${prop.proposerPrincipalId})
                              </span>`
                            : nothing}
                        </td>
                      </tr>
                      <tr>
                        <td class="muted">Verb</td>
                        <td class="mono">${prop.verb}</td>
                      </tr>
                      <tr>
                        <td class="muted">Target Trigger</td>
                        <td class="mono">
                          ${prop.targetId?.trim()
                            ? html`${prop.targetId.trim()}${prop.diff?.targetName?.trim()
                                ? ` (${prop.diff.targetName.trim()})`
                                : ''}${prop.diff?.targetStatus?.trim()
                                ? ` [${prop.diff.targetStatus.trim()}]`
                                : ''}`
                            : '— (new trigger)'}
                        </td>
                      </tr>
                      ${prop.baseRevision !== undefined
                        ? html`
                            <tr>
                              <td class="muted">Base Revision</td>
                              <td class="mono">${prop.baseRevision}</td>
                            </tr>
                          `
                        : nothing}
                      ${prop.baseTargetDigest?.trim()
                        ? html`
                            <tr>
                              <td class="muted">Base Digest</td>
                              <td class="mono">${prop.baseTargetDigest}</td>
                            </tr>
                          `
                        : nothing}
                      <tr>
                        <td class="muted">Content Digest</td>
                        <td class="mono">${prop.contentDigest}</td>
                      </tr>
                      <tr>
                        <td class="muted">Created</td>
                        <td>${formatInstantWithZone(prop.createdAt)}</td>
                      </tr>
                      <tr>
                        <td class="muted">Expires</td>
                        <td>${formatInstantWithZone(prop.expiresAt)}</td>
                      </tr>
                      ${prop.decidedAt || prop.approverPrincipalId
                        ? html`
                            <tr>
                              <td class="muted">Outcome</td>
                              <td>
                                <sl-badge variant=${proposalStatusBadgeVariant(prop.status)}>
                                  ${prop.status}
                                </sl-badge>
                                ${prop.approverPrincipalId
                                  ? html` by <span class="mono">${formatApprover(prop)}</span>`
                                  : nothing}
                                ${prop.decidedAt
                                  ? html` on ${formatInstantWithZone(prop.decidedAt)}`
                                  : nothing}
                              </td>
                            </tr>
                          `
                        : nothing}
                    </table>
                  </div>

                  ${prop.diff ? this.renderDiffSection(prop.diff) : nothing}
                  ${prop.content?.trim()
                    ? html`
                        <div class="detail-section" data-proposal-content>
                          <div class="detail-title">Proposed Content</div>
                          <pre class="json-viewer">${formatProposalContent(prop.content)}</pre>
                        </div>
                      `
                    : nothing}
                  ${canReview
                    ? html`
                        <div class="detail-section" data-proposal-review-section>
                          <div class="detail-title">Review</div>
                          <div class="review-box">
                            ${this.actionError
                              ? html`
                                  <sl-alert variant="danger" open data-proposal-action-error>
                                    <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                                    ${this.actionError}
                                  </sl-alert>
                                `
                              : nothing}
                            <sl-input
                              label="Rejection reason (optional)"
                              size="small"
                              placeholder="Optional note when rejecting this proposal"
                              .value=${this.rejectReason}
                              ?disabled=${this.actionSubmitting !== null}
                              data-proposal-reject-reason
                              @sl-input=${(e: Event) => {
                                this.rejectReason =
                                  (e.target as HTMLElement & { value?: string }).value ?? '';
                              }}
                            ></sl-input>
                            <div class="review-actions">
                              <sl-button
                                variant="success"
                                size="small"
                                ?loading=${this.actionSubmitting === 'approve'}
                                ?disabled=${this.actionSubmitting !== null}
                                data-proposal-approve-btn
                                @click=${() => void this.submitDecision('approve')}
                              >
                                <sl-icon slot="prefix" name="check-lg"></sl-icon>
                                Approve
                              </sl-button>
                              <sl-button
                                variant="danger"
                                size="small"
                                ?loading=${this.actionSubmitting === 'reject'}
                                ?disabled=${this.actionSubmitting !== null}
                                data-proposal-reject-btn
                                @click=${() => void this.submitDecision('reject')}
                              >
                                <sl-icon slot="prefix" name="x-lg"></sl-icon>
                                Reject
                              </sl-button>
                            </div>
                          </div>
                        </div>
                      `
                    : nothing}
                `
              : nothing}

        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.detailOpen = false;
            this.actionError = null;
          }}
        >
          Close
        </sl-button>
      </sl-dialog>
    `;
  }

  override render() {
    return html`
      <div class="toolbar">
        <div class="toolbar-filters">
          <sl-select
            label="Status"
            size="small"
            .value=${this.statusFilter}
            data-proposal-status-filter
            @sl-change=${(e: Event) => this.handleStatusChange(e)}
          >
            ${STATUS_FILTER_OPTIONS.map(
              (opt) => html`<sl-option value=${opt.value}>${opt.label}</sl-option>`
            )}
          </sl-select>
        </div>
        <div class="toolbar-actions">
          ${!this.loading && !this.error
            ? html`<span class="result-count" data-proposal-count>
                ${this.totalCount} ${this.totalCount === 1 ? 'proposal' : 'proposals'}
              </span>`
            : nothing}
          <sl-button
            size="small"
            variant="default"
            ?loading=${this.loading}
            data-proposal-refresh-btn
            @click=${() => void this.loadProposals(false)}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Refresh
          </sl-button>
        </div>
      </div>

      ${this.scope === 'caller'
        ? html`
            <sl-alert variant="primary" open class="scope-banner" data-proposal-caller-scope>
              <sl-icon slot="icon" name="info-circle"></sl-icon>
              Showing only rule proposals submitted by this agent.
            </sl-alert>
          `
        : nothing}
      ${this.loading
        ? html`
            <div class="loading-state">
              <sl-spinner></sl-spinner>
              <p>Loading rule proposals...</p>
            </div>
          `
        : this.error
          ? html`
              <div class="error-state">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <h2>Failed to Load Proposals</h2>
                <div class="error-details">${this.error}</div>
                <sl-button variant="primary" @click=${() => void this.loadProposals(false)}>
                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                  Retry
                </sl-button>
              </div>
            `
          : this.proposals.length === 0
            ? html`
                <div class="empty-state" data-proposal-empty>
                  <sl-icon name="inbox"></sl-icon>
                  <h3>No rule proposals found</h3>
                  <p>
                    ${this.statusFilter === 'all'
                      ? 'No rule proposals have been submitted for this project.'
                      : `No ${this.statusFilter} rule proposals found for this project.`}
                  </p>
                </div>
              `
            : html`
                <div class="table-container">
                  <table>
                    <thead>
                      <tr>
                        <th>Proposal</th>
                        <th>Verb</th>
                        <th>Target</th>
                        <th>Proposer</th>
                        <th>Status</th>
                        <th>Expires / Decided</th>
                        <th>Actions</th>
                      </tr>
                    </thead>
                    <tbody>
                      ${this.proposals.map(
                        (p) => html`
                          <tr data-proposal-row=${p.id}>
                            <td>
                              <button
                                type="button"
                                class="link-btn"
                                data-proposal-open=${p.id}
                                @click=${() => void this.openProposalDetail(p.id)}
                              >
                                ${shortId(p.id)}
                              </button>
                              ${p.summary?.trim()
                                ? html`<div class="proposal-summary" title=${p.summary}>
                                    ${p.summary}
                                  </div>`
                                : nothing}
                            </td>
                            <td>
                              <sl-badge variant="neutral">${p.verb}</sl-badge>
                            </td>
                            <td class="mono">${formatTargetSummary(p)}</td>
                            <td>${formatProposer(p)}</td>
                            <td>
                              <sl-badge variant=${proposalStatusBadgeVariant(p.status)}>
                                ${p.status}
                              </sl-badge>
                            </td>
                            <td>
                              ${p.decidedAt
                                ? html`<span title=${formatInstantWithZone(p.decidedAt)}>
                                    Decided ${formatRelative(p.decidedAt)}
                                  </span>`
                                : html`<span title=${formatInstantWithZone(p.expiresAt)}>
                                    Expires ${formatRelative(p.expiresAt)}
                                  </span>`}
                            </td>
                            <td>
                              <sl-button
                                size="small"
                                variant="default"
                                data-proposal-inspect-btn=${p.id}
                                @click=${() => void this.openProposalDetail(p.id)}
                              >
                                <sl-icon slot="prefix" name="eye"></sl-icon>
                                Inspect
                              </sl-button>
                            </td>
                          </tr>
                        `
                      )}
                    </tbody>
                  </table>
                </div>

                ${this.nextCursor
                  ? html`
                      <div class="load-more">
                        <sl-button
                          size="small"
                          variant="default"
                          ?loading=${this.loadingMore}
                          data-proposal-load-more
                          @click=${() => void this.loadProposals(true)}
                        >
                          Load more
                        </sl-button>
                      </div>
                    `
                  : nothing}
              `}
      ${this.renderDetailDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-rule-proposal-list': ScionRuleProposalList;
  }
}
