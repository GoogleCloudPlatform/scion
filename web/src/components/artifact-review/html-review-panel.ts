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
 * <scion-html-review-panel>: Lazy-loaded HTML artifact discussion gutter and
 * floating bottom toolbar (ptone/scion#11659, Phases 1–3).
 *
 * Intentionally does NOT import Milkdown or ReviewController so HTML-only
 * navigation never downloads the Markdown editor chunk.
 */

import { LitElement, css, html, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, query, state } from 'lit/decorators.js';
import { repeat } from 'lit/directives/repeat.js';

import {
  createHTMLPending,
  deleteHTMLPending,
  deleteHTMLPresence,
  discardHTMLPending,
  generateHTMLPresenceTabID,
  getHTMLDiscussion,
  getHTMLPresence,
  getHTMLThread,
  HTMLDiscussionAPIError,
  listHTMLPending,
  patchHTMLThreadState,
  putHTMLPresence,
  scalarToUtf16Offset,
  submitHTMLDiscussion,
  subscribeHTMLDiscussionChanges,
  updateHTMLPending,
} from '../../client/artifacts-html.js';
import type {
  HTMLAnchor,
  HTMLChangesSubscription,
  HTMLCommentDTO,
  HTMLDiscussionResponse,
  HTMLMention,
  HTMLPendingItem,
  HTMLPresenceParticipant,
  HTMLReviewTarget,
  HTMLThreadDetailResponse,
  HTMLThreadSummaryDTO,
} from '../../client/artifacts-html.js';
import { checkArtifactMentions } from '../../client/artifacts.js';
import type { MentionPrincipalRef, MentionsCheckResponse } from '../../client/artifacts.js';
import { cleanFrameDisplayText, findQuoteInBlockText } from './html-review-bridge.js';
import type {
  HTMLBlockTextEvent,
  HTMLGeometryEvent,
  HTMLLocateRequest,
  HTMLReviewThemeChoice,
  HTMLSelectionEvent,
  HTMLTextSelectionEvent,
} from './html-review-bridge.js';
import type { HTMLTargetScope } from './html-review-loader.js';
import { formatHTMLAuthorLabel, formatHTMLOpeningExcerpt } from './html-review-overlay.js';
import type { Agent } from '../../shared/types.js';
import type { MentionMember } from '../shared/chat/mention-autocomplete.js';
import { formatInstant } from '../../utils/time.js';
import './review-note-dialog.js';
import type { ScionReviewNoteDialog } from './review-note-dialog.js';
import '../shared/artifact-review-submit-dialog.js';
import type { ScionReviewSubmitDialog } from '../shared/artifact-review-submit-dialog.js';

const MAX_SUBMIT_ITEMS = 50;
const MAX_SUBMIT_MENTIONS = 10;

interface UnsavedDraft {
  kind: 'root' | 'reply';
  targetLabel: string;
  targetBadge?: string | undefined;
  quote?: string | undefined;
  body: string;
  mentions?: HTMLMention[] | undefined;
  error: string;
  anchor?: HTMLAnchor | undefined;
  threadId?: string | undefined;
  replyToId?: string | undefined;
}

interface PendingAck {
  rev: number;
  checkedAgainstSeq: number;
}

interface PendingTargetChoice {
  heading: string;
  description: string;
  disclosureQuote?: string | undefined;
  options: Array<{
    label: string;
    badge: string;
    anchor: HTMLAnchor;
    quote?: string | undefined;
  }>;
}

function newUUID(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  const b = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(b);
  }
  b[6] = (b[6] & 0x0f) | 0x40;
  b[8] = (b[8] & 0x3f) | 0x80;
  const h = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

function formatExpiryDate(iso: string): string {
  return formatInstant(iso, 'date') || 'in 30 days';
}

function shortQuote(text: string, maxLen = 80): string {
  const trimmed = text.replace(/\s+/g, ' ').trim();
  if (trimmed.length <= maxLen) return trimmed;
  return `${trimmed.slice(0, maxLen - 1)}…`;
}

export function anchorContinuityBadge(
  anchor: HTMLAnchor,
  originalSeq: number,
  followingTag?: string
): { label: string; styleClass: 'durable' | 'local' | 'untagged' } {
  if (followingTag || anchor.tag) {
    return { label: 'Follows this element', styleClass: 'durable' };
  }
  if (anchor.kind === 'text') {
    return { label: `Only on v${originalSeq}`, styleClass: 'local' };
  }
  return { label: 'Not following · No durable tag', styleClass: 'untagged' };
}

export function formatDetachReason(reason?: string): string {
  switch (reason) {
    case 'duplicate_tag':
      return 'Duplicate tag on this version';
    case 'missing_tag':
      return 'Original tag not found on this version';
    case 'local_anchor':
      return 'No durable tag (version-local anchor)';
    default:
      return 'Target unavailable on this version';
  }
}

@customElement('scion-html-review-panel')
export class ScionHtmlReviewPanel extends LitElement {
  @property({ type: String }) artifactId = '';
  @property({ type: Number }) viewedSeq = 0;
  @property({ type: String }) entryPath = 'index.html';
  @property({ type: String }) ownerLabel = 'the artifact owner';
  @property({ type: Boolean }) armed = false;
  @property({ type: Boolean }) helperReady = false;
  @property({ type: Boolean }) hasVisibleLayout = false;
  @property({ type: Boolean, reflect: true }) expanded = false;
  @property({ type: String }) initialThreadId = '';
  @property({ type: String }) themeChoice: HTMLReviewThemeChoice = 'system';
  @property({ type: Boolean }) mentionsEnabled = false;
  @property({ type: Boolean }) appVersion = false;
  @property({ attribute: false }) activeTextSelection: HTMLTextSelectionEvent | null = null;
  @property({ attribute: false }) agents: Agent[] = [];
  @property({ attribute: false }) members: MentionMember[] = [];

  @state() private loading = true;
  @state() private error = '';
  @state() private reconnecting = false;
  @state() private discussion: HTMLDiscussionResponse | null = null;
  @state() private openThreadsCache: HTMLThreadSummaryDTO[] = [];
  @state() private pendingItems: HTMLPendingItem[] = [];
  @state() private pendingCurrentSeq = 0;
  @state() private activeThread: HTMLThreadDetailResponse | null = null;
  @state() private quoteChanged = false;
  @state() private targetChoice: PendingTargetChoice | null = null;
  @state() private busy = false;
  @state() private notice = '';
  @state() private srAnnouncement = '';
  @state() private presenceParticipants: HTMLPresenceParticipant[] = [];
  @state() private presenceOverflowOpen = false;

  @state() private stateFilter: 'open' | 'closed' = 'open';
  @state() private mineFilter = false;
  @state() private comparingIds: Record<string, boolean> = {};
  @state() private acknowledgedByItem: Record<string, PendingAck> = {};
  @state() private itemConflicts: Record<string, string> = {};
  @state() private unsavedDraft: UnsavedDraft | null = null;
  @state() private recoveryBannerOpen = false;
  @state() private recoveryConfirmDiscard = false;

  @state() private leavePromptOpen = false;
  @state() private leavePromptReason: 'collapse' | 'version' | 'navigate' = 'collapse';
  @state() private leaveConfirmDiscard = false;

  @state() private targetScope: HTMLTargetScope | null = null;
  @state() private scopedExtraThreads: Record<string, HTMLThreadSummaryDTO> = {};
  private preScopeSnapshot: {
    stateFilter: 'open' | 'closed';
    mineFilter: boolean;
    scrollTop: number;
  } | null = null;
  private scopedListScrollTop = 0;
  private scopedLastFocusedThreadId: string | null = null;
  private targetChoiceReturnFocusEl: HTMLElement | null = null;

  @query('scion-review-note-dialog') private noteDialog?: ScionReviewNoteDialog;
  @query('scion-review-submit-dialog') private submitDialog?: ScionReviewSubmitDialog;

  private sseSub: HTMLChangesSubscription | null = null;
  private pollTimer: ReturnType<typeof setInterval> | null = null;
  private presenceTimer: ReturnType<typeof setInterval> | null = null;
  private presenceTabId = '';
  private presenceArtifactId = '';
  private loadGen = 0;
  private initialLoadDone = false;
  private initialThreadConsumed = false;
  private leaveResolve: ((allow: boolean) => void) | null = null;

  static override styles = css`
    :host {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      min-width: 0;
    }
    :host([expanded]) {
      height: 100%;
      min-height: 0;
      gap: 0;
    }
    :host([expanded]) .gutter {
      max-height: none;
      flex: 1;
      min-height: 0;
      border-radius: 0;
      border-top: none;
      border-right: none;
    }
    :host([expanded]) .toolbar {
      border-radius: 0;
      border-right: none;
      border-bottom: none;
    }
    .pending-target-btn {
      all: unset;
      cursor: pointer;
      display: flex;
      justify-content: space-between;
      align-items: center;
      gap: 0.5rem;
      width: 100%;
      text-align: left;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .pending-target-btn:hover .card-target {
      color: var(--scion-primary);
    }
    .pending-target-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }
    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }
    .gutter {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg);
      padding: 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      max-height: 70vh;
      overflow-y: auto;
    }
    .gutter-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      border-bottom: 1px solid var(--scion-border);
      padding-bottom: 0.5rem;
    }
    .gutter-title {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }
    .status-pill {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .filter-bar {
      display: flex;
      align-items: center;
      gap: 0.35rem;
      flex-wrap: wrap;
    }
    .filter-btn {
      font: inherit;
      font-size: 0.75rem;
      padding: 0.2rem 0.55rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      cursor: pointer;
    }
    .filter-btn[aria-pressed='true'] {
      border-color: var(--scion-primary);
      color: var(--scion-primary);
      font-weight: 600;
    }
    .section-label {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
      margin: 0.25rem 0 0 0;
    }
    .banner {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      padding: 0.6rem 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.45rem;
      font-size: 0.8125rem;
      color: var(--scion-text);
    }
    .banner.warning {
      border-color: var(--sl-color-warning-600);
    }
    .banner.danger {
      border-color: var(--sl-color-danger-600);
    }
    .card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      padding: 0.6rem 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.35rem;
    }
    .card.thread-card:hover {
      border-color: var(--scion-border-hover);
    }
    .card-footer {
      display: flex;
      justify-content: flex-end;
      align-items: center;
      margin-top: 0.25rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .card-reply-count {
      font-weight: 500;
    }
    .thread-detail {
      display: flex;
      flex-direction: column;
      gap: 0.65rem;
    }
    .thread-detail-header {
      display: flex;
      flex-direction: column;
      gap: 0.3rem;
      padding-bottom: 0.5rem;
      border-bottom: 1px solid var(--scion-border);
    }
    .thread-message {
      display: flex;
      flex-direction: column;
      gap: 0.3rem;
      padding-top: 0.5rem;
    }
    .thread-message + .thread-message {
      border-top: 1px solid var(--scion-border);
    }
    .detail-footer-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      margin-top: 0.25rem;
    }
    .reopen-hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin: 0.15rem 0 0 0;
    }
    .target-scope-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
      padding-bottom: 0.35rem;
      border-bottom: 1px solid var(--scion-border);
    }
    .target-scope-heading {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }
    .target-scope-heading:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }
    .card.pending {
      border-style: dashed;
    }
    .card.detached {
      background: var(--scion-bg-subtle);
      border-style: dashed;
    }
    .card.choice {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
    }
    .card.conflict {
      border-color: var(--sl-color-danger-600);
    }
    .card-head {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      flex-wrap: wrap;
    }
    .card-target {
      font-weight: 600;
      color: var(--scion-text);
    }
    .card-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .card-author {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-secondary);
    }
    .anchor-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: 0.7rem;
      padding: 0.1rem 0.4rem;
      border-radius: var(--scion-radius-sm);
      color: var(--scion-text-secondary);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      width: fit-content;
    }
    .anchor-badge.durable {
      border-style: solid;
      border-color: var(--scion-primary);
      color: var(--scion-text);
    }
    .anchor-badge.local {
      border-style: dashed;
      border-color: var(--scion-primary);
    }
    .anchor-badge.untagged {
      border-style: dotted;
      border-color: var(--scion-border-hover);
    }
    .quote-block {
      margin: 0.2rem 0;
      padding: 0.35rem 0.5rem;
      border-left: 3px solid var(--scion-border-hover);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
      overflow-wrap: anywhere;
    }
    .disclosure-label {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-muted);
      margin-top: 0.25rem;
    }
    .quote-changed-badge {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-warning-text);
      background: var(--scion-warning-bg);
      border: 1px solid var(--scion-warning-border);
      border-radius: var(--scion-radius-sm);
      padding: 0.2rem 0.45rem;
    }
    .detach-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      display: flex;
      flex-direction: column;
      gap: 0.15rem;
    }
    .warning-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.3rem;
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--sl-color-warning-700);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--sl-color-warning-500);
      border-radius: var(--scion-radius-sm);
      padding: 0.15rem 0.45rem;
      width: fit-content;
    }
    .compare-grid {
      display: grid;
      grid-template-columns: 1fr 1fr;
      gap: 0.5rem;
      padding: 0.45rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      background: var(--scion-bg-subtle);
      font-size: 0.75rem;
    }
    .compare-col {
      display: flex;
      flex-direction: column;
      gap: 0.2rem;
      min-width: 0;
    }
    .compare-title {
      font-weight: 600;
      color: var(--scion-text);
    }
    .reply-quote {
      display: flex;
      align-items: center;
      gap: 0.4rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      border-left: 2px solid var(--scion-border);
      padding-left: 0.45rem;
    }
    .jump-link {
      all: unset;
      cursor: pointer;
      color: var(--scion-primary);
      text-decoration: underline;
      font-size: 0.75rem;
      flex-shrink: 0;
    }
    .jump-link:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }
    .card-body {
      font-size: 0.875rem;
      color: var(--scion-text);
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }
    .card-actions {
      display: flex;
      align-items: center;
      gap: 0.4rem;
      flex-wrap: wrap;
      margin-top: 0.25rem;
    }
    .thread-btn {
      all: unset;
      cursor: pointer;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      width: 100%;
    }
    .thread-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }
    .toolbar {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
    }
    .toolbar-spacer {
      flex: 1;
    }
    .theme-group {
      display: inline-flex;
      gap: 0.25rem;
    }
    .theme-btn {
      font: inherit;
      font-size: 0.75rem;
      padding: 0.25rem 0.5rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      cursor: pointer;
    }
    .theme-btn[aria-pressed='true'] {
      border-color: var(--scion-primary);
      color: var(--scion-primary);
      font-weight: 600;
    }
    .theme-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }
    .empty {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.25rem 0;
    }
    .error-msg {
      font-size: 0.8125rem;
      color: var(--sl-color-danger-600);
      margin: 0;
    }
    .notice-msg {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0;
    }
    .notice-msg[data-selection-notice]:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }
    .presence-disclosure {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin: 0;
    }
    .presence-roster {
      display: inline-flex;
      align-items: center;
      gap: 0.35rem;
      flex-wrap: wrap;
      position: relative;
    }
    .presence-group {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
    }
    .presence-ver {
      font-size: 0.6875rem;
      color: var(--scion-text-muted);
    }
    .presence-badge {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-width: 1.5rem;
      height: 1.5rem;
      padding: 0 0.3rem;
      border-radius: 9999px;
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle, var(--scion-surface));
      color: var(--scion-text);
      font-size: 0.6875rem;
      font-weight: 600;
    }
    .presence-overflow-btn {
      font: inherit;
      font-size: 0.6875rem;
      font-weight: 600;
      padding: 0.15rem 0.45rem;
      border-radius: 9999px;
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text-muted);
      cursor: pointer;
    }
    .presence-overflow-list {
      margin: 0.25rem 0 0 0;
      padding: 0.35rem 0.6rem;
      list-style: none;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      background: var(--scion-surface);
      font-size: 0.75rem;
      color: var(--scion-text);
      display: flex;
      flex-direction: column;
      gap: 0.2rem;
    }
    .mention-chip {
      display: inline-block;
      padding: 0 0.25rem;
      border-radius: var(--scion-radius-sm);
      background: var(--scion-bg-subtle, var(--scion-surface));
      border: 1px solid var(--scion-border);
      color: var(--scion-primary);
      font-weight: 500;
    }
    @media (max-width: 960px) {
      :host {
        height: 100%;
        min-height: 0;
        gap: 0;
      }
      .gutter {
        flex: 1;
        min-height: 0;
        max-height: none;
        border-radius: 0;
        border-top: none;
        border-right: none;
        border-left: none;
      }
      .toolbar {
        flex-shrink: 0;
        border-radius: 0;
        border-right: none;
        border-left: none;
        border-bottom: none;
      }
    }
  `;

  get hasPendingWork(): boolean {
    return this.pendingItems.length > 0 || this.unsavedDraft !== null;
  }

  private get effectiveCurrentSeq(): number {
    return Math.max(this.discussion?.currentSeq ?? 0, this.pendingCurrentSeq, this.viewedSeq);
  }

  private onBeforeUnload = (e: BeforeUnloadEvent): void => {
    if (!this.hasPendingWork) return;
    // Never submit on unload; request browser native leave warning only.
    e.preventDefault();
    e.returnValue = '';
  };

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', this.onVisibilityChange);
    }
    if (typeof window !== 'undefined') {
      window.addEventListener('beforeunload', this.onBeforeUnload);
      window.addEventListener('pagehide', this.onPageHide);
    }
    if (this.artifactId && this.viewedSeq > 0) {
      void this.refreshAll(true);
      this.startPresence();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.onVisibilityChange);
    }
    if (typeof window !== 'undefined') {
      window.removeEventListener('beforeunload', this.onBeforeUnload);
      window.removeEventListener('pagehide', this.onPageHide);
    }
    this.stopPresence(true);
    this.teardownLive();
    if (this.leaveResolve) {
      this.leaveResolve(false);
      this.leaveResolve = null;
    }
  }

  override updated(changed: Map<string, unknown>): void {
    if (
      (changed.has('artifactId') || changed.has('viewedSeq')) &&
      this.artifactId &&
      this.viewedSeq > 0
    ) {
      const artifactChanged = changed.has('artifactId');
      this.discussion = null;
      this.openThreadsCache = [];
      this.activeThread = null;
      this.quoteChanged = false;
      this.targetChoice = null;
      this.targetChoiceReturnFocusEl = null;
      this.clearTargetScope(false);
      this.initialLoadDone = false;
      this.teardownLive();
      void this.refreshAll(true);
      if (artifactChanged) {
        this.stopPresence(true);
        this.startPresence();
      } else if (this.presenceTabId) {
        void this.tickPresence();
      } else {
        this.startPresence();
      }
    }
    if (
      changed.has('discussion') ||
      changed.has('openThreadsCache') ||
      changed.has('pendingItems') ||
      changed.has('unsavedDraft') ||
      changed.has('activeThread') ||
      changed.has('busy')
    ) {
      this.emitStateSnapshot();
    }
  }

  private onVisibilityChange = (): void => {
    if (typeof document === 'undefined') return;
    if (document.visibilityState === 'visible' && this.presenceTabId) {
      void this.tickPresence();
    }
  };

  private onPageHide = (): void => {
    this.stopPresence(true, true);
  };

  private startPresence(): void {
    this.stopPresence(false);
    if (!this.artifactId || this.viewedSeq <= 0) return;
    this.presenceTabId = generateHTMLPresenceTabID();
    this.presenceArtifactId = this.artifactId;
    if (typeof document === 'undefined' || document.visibilityState !== 'hidden') {
      void this.tickPresence();
    }
    this.presenceTimer = setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
        return;
      }
      void this.tickPresence();
    }, 15_000);
  }

  private async tickPresence(): Promise<void> {
    const artId = this.artifactId;
    const tabId = this.presenceTabId;
    const seq = this.viewedSeq;
    if (!artId || !tabId || seq <= 0) return;
    try {
      await putHTMLPresence(artId, tabId, seq);
    } catch {
      // Best-effort lease renewal; ignore transient or non-session errors.
    }
    try {
      const roster = await getHTMLPresence(artId);
      if (this.artifactId === artId) {
        this.presenceParticipants = roster.participants ?? [];
      }
    } catch {
      // Best-effort roster poll.
    }
  }

  private stopPresence(sendDelete: boolean, keepalive = false): void {
    if (this.presenceTimer) {
      clearInterval(this.presenceTimer);
      this.presenceTimer = null;
    }
    const artId = this.presenceArtifactId;
    const tabId = this.presenceTabId;
    this.presenceTabId = '';
    this.presenceArtifactId = '';
    if (sendDelete && artId && tabId) {
      void deleteHTMLPresence(artId, tabId, { keepalive }).catch(() => undefined);
    }
  }

  private announce(text: string): void {
    this.srAnnouncement = '';
    queueMicrotask(() => {
      this.srAnnouncement = text;
    });
  }

  /**
   * Prompt the user before collapsing review mode, switching versions, or
   * navigating away when private pending work or unsaved text exists.
   */
  requestLeave(reason: 'collapse' | 'version' | 'navigate' = 'collapse'): Promise<boolean> {
    if (!this.hasPendingWork) {
      return Promise.resolve(true);
    }
    if (this.leaveResolve) {
      this.leaveResolve(false);
      this.leaveResolve = null;
    }
    this.leavePromptReason = reason;
    this.leaveConfirmDiscard = false;
    this.leavePromptOpen = true;
    return new Promise<boolean>((resolve) => {
      this.leaveResolve = resolve;
    });
  }

  private resolveLeave(allow: boolean): void {
    this.leavePromptOpen = false;
    this.leaveConfirmDiscard = false;
    const resolve = this.leaveResolve;
    this.leaveResolve = null;
    resolve?.(allow);
  }

  /**
   * Resolves the visible target label for an anchor. On interactive app
   * versions, restricts shared labels strictly to verified public labels from
   * `scion-review.json` and file names (never live DOM excerpts).
   */
  private publicAnchorLabel(anchor: HTMLAnchor, fallbackKindLabel?: string): string {
    if (this.appVersion) {
      if (anchor.tag) {
        const verified = this.findTarget(anchor.tag, anchor.file);
        if (verified) return verified.label || verified.file;
      }
      return anchor.file || this.entryPath;
    }
    return anchor.label || anchor.tag || fallbackKindLabel || anchor.file;
  }

  /** Called by artifact-detail when the sandboxed iframe reports an element selection. */
  async handleFrameSelection(sel: HTMLSelectionEvent): Promise<void> {
    if (!this.discussion?.allowedActions.canComment) return;
    this.targetChoice = null;

    if (sel.tag) {
      const target = this.findTarget(sel.tag, sel.file);
      if (target) {
        await this.composeNewRoot(
          {
            kind: 'element',
            file: target.file,
            tag: target.tag,
            label: target.label,
            excerpt: this.appVersion ? undefined : sel.excerpt,
          },
          `Follows this element · ${target.label}`,
          this.appVersion ? undefined : sel.excerpt
        );
        return;
      }
    }

    // Untagged element (or unvalidated/duplicate tag): offer nearest validated tagged container as alternative.
    const untaggedAnchor: HTMLAnchor = {
      kind: 'element',
      file: sel.file,
      elementPath: sel.elementPath,
      point: sel.point,
      label: this.appVersion
        ? sel.file
        : sel.elementPath && sel.elementPath.length > 0
          ? 'Untagged element'
          : 'Page area',
      excerpt: this.appVersion ? undefined : sel.excerpt,
    };
    const nearest = sel.nearestTag ? this.findTarget(sel.nearestTag, sel.file) : undefined;
    if (nearest) {
      this.targetChoice = {
        heading: 'Choose comment target',
        description:
          'This element has no durable tag. You can follow its nearest tagged container or comment on this exact untagged element (it will stay open in Detached after a republish).',
        options: [
          {
            label: `Follow ${nearest.label}`,
            badge: 'Follows this element',
            anchor: {
              kind: 'element',
              file: nearest.file,
              tag: nearest.tag,
              label: nearest.label,
              excerpt: this.appVersion ? undefined : sel.nearestTagExcerpt || sel.excerpt,
            },
          },
          {
            label: 'Comment on this untagged element',
            badge: 'Not following · No durable tag',
            anchor: untaggedAnchor,
          },
        ],
      };
      this.announce(
        'Choose whether to follow the nearest tagged container or comment on the untagged element.'
      );
      await this.focusTargetChoice();
      return;
    }

    await this.composeNewRoot(
      untaggedAnchor,
      'Not following · No durable tag (stays open in Detached after a republish)',
      this.appVersion ? undefined : sel.excerpt
    );
  }

  private async focusTargetChoice(): Promise<void> {
    const active =
      this.shadowRoot?.activeElement instanceof HTMLElement
        ? this.shadowRoot.activeElement
        : typeof document !== 'undefined' && document.activeElement instanceof HTMLElement
          ? document.activeElement
          : null;
    if (active && !active.closest('.card.choice')) {
      this.targetChoiceReturnFocusEl = active;
    }
    await this.updateComplete;
    const choiceCard = this.shadowRoot?.querySelector('.card.choice') as HTMLElement | null;
    choiceCard?.scrollIntoView({ block: 'nearest' });
    const firstBtn = choiceCard?.querySelector('sl-button, button') as HTMLElement | null;
    firstBtn?.focus();
  }

  private dismissTargetChoice(restoreFocus = true): void {
    const returnEl = this.targetChoiceReturnFocusEl;
    this.targetChoiceReturnFocusEl = null;
    this.targetChoice = null;
    if (!restoreFocus) return;
    void this.updateComplete.then(() => {
      if (returnEl && returnEl.isConnected) {
        returnEl.focus();
        return;
      }
      const fallback = this.shadowRoot?.querySelector(
        '.toolbar sl-button, .toolbar button'
      ) as HTMLElement | null;
      fallback?.focus();
    });
  }

  private onTargetChoiceKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.dismissTargetChoice(true);
    }
  };

  private async focusSelectionNotice(): Promise<void> {
    await this.updateComplete;
    const noticeEl = this.shadowRoot?.querySelector(
      '[data-selection-notice]'
    ) as HTMLElement | null;
    noticeEl?.scrollIntoView({ block: 'nearest' });
    noticeEl?.focus();
  }

  /**
   * Called by artifact-detail ONLY after a trusted activation of the floating
   * Add comment button or the toolbar fallback action.
   */
  async handleTextSelectionAction(sel: HTMLTextSelectionEvent): Promise<void> {
    if (!this.discussion?.allowedActions.canComment) return;
    this.targetChoice = null;
    if (sel.tooLong) {
      this.notice = `Selection is too long (${sel.scalarLength ?? '>1024'} characters). Please select up to 1,024 characters.`;
      this.announce(this.notice);
      await this.focusSelectionNotice();
      return;
    }
    if (sel.multiBlock && sel.file) {
      const nearest = sel.nearestTag ? this.findTarget(sel.nearestTag, sel.file) : undefined;
      const options: PendingTargetChoice['options'] = [];
      if (nearest) {
        options.push({
          label: `Comment on ${nearest.label}`,
          badge: 'Follows this element',
          anchor: {
            kind: 'element',
            file: nearest.file,
            tag: nearest.tag,
            label: nearest.label,
            excerpt: this.appVersion ? undefined : sel.excerpt,
          },
        });
      }
      options.push({
        label: 'Comment on enclosing element',
        badge: 'Not following · No durable tag',
        anchor: {
          kind: 'element',
          file: sel.file,
          elementPath: sel.elementPath,
          label: this.appVersion ? sel.file : 'Enclosing element',
          excerpt: this.appVersion ? undefined : sel.excerpt,
        },
      });
      this.targetChoice = {
        heading: 'Selection spans multiple blocks',
        description:
          'Select text within one block to quote it directly, or comment on the common enclosing element.',
        options,
      };
      this.announce(
        'Selection spans multiple blocks. Choose the enclosing element or select within one block.'
      );
      await this.focusTargetChoice();
      return;
    }

    if (!sel.file || !sel.quote || sel.startOffset === undefined || sel.endOffset === undefined) {
      return;
    }
    const nearest = sel.nearestTag ? this.findTarget(sel.nearestTag, sel.file) : undefined;

    // On interactive app versions, never save a selected text quote — even
    // privately — without showing the exact proposed disclosure outside the
    // frame and getting explicit affirmative consent. If declined, fall back to
    // a public tag or page anchor only (no quote, no live excerpt).
    if (this.appVersion) {
      const approvedTextAnchor: HTMLAnchor = {
        kind: 'text',
        file: sel.file,
        elementPath: sel.elementPath,
        quote: sel.quote,
        prefix: sel.prefix ?? '',
        suffix: sel.suffix ?? '',
        startOffset: sel.startOffset,
        endOffset: sel.endOffset,
        tag: nearest?.tag,
        label: nearest ? nearest.label : sel.file,
        quoteConsent: true,
      };
      const publicFallbackAnchor: HTMLAnchor = nearest
        ? {
            kind: 'element',
            file: nearest.file,
            tag: nearest.tag,
            label: nearest.label,
          }
        : {
            kind: 'page',
            file: sel.file,
            label: sel.file,
          };
      this.targetChoice = {
        heading: 'Confirm text quote disclosure',
        description:
          'This artifact is an interactive app. Selected text may contain private output and will be saved with your comment if you approve it below. Decline to comment on the public anchor only.',
        disclosureQuote: sel.quote,
        options: [
          {
            label: 'Include quote (confirm disclosure)',
            badge: nearest ? `Follows ${nearest.label}` : `Only on v${this.viewedSeq}`,
            anchor: approvedTextAnchor,
            quote: sel.quote,
          },
          {
            label: nearest
              ? `Decline quote · use ${nearest.label}`
              : 'Decline quote · use page anchor',
            badge: nearest ? 'Follows this element' : 'Page comment',
            anchor: publicFallbackAnchor,
          },
        ],
      };
      this.announce(
        'Confirm whether to disclose the selected text quote in a comment, or decline to use a public anchor only.'
      );
      await this.focusTargetChoice();
      return;
    }

    const localTextAnchor: HTMLAnchor = {
      kind: 'text',
      file: sel.file,
      elementPath: sel.elementPath,
      quote: sel.quote,
      prefix: sel.prefix ?? '',
      suffix: sel.suffix ?? '',
      startOffset: sel.startOffset,
      endOffset: sel.endOffset,
      excerpt: sel.quote.slice(0, 240),
    };
    if (nearest) {
      this.targetChoice = {
        heading: 'Comment on selected text',
        description:
          'Attach this quote to the nearest tagged container so it follows across versions, or keep it local to this version.',
        options: [
          {
            label: `Follow ${nearest.label} (with quote)`,
            badge: 'Follows this element',
            anchor: {
              ...localTextAnchor,
              tag: nearest.tag,
              label: nearest.label,
            },
            quote: sel.quote,
          },
          {
            label: `Quote only on v${this.viewedSeq}`,
            badge: `Only on v${this.viewedSeq}`,
            anchor: localTextAnchor,
            quote: sel.quote,
          },
          {
            label: `Whole ${nearest.label} element`,
            badge: 'Follows this element',
            anchor: {
              kind: 'element',
              file: nearest.file,
              tag: nearest.tag,
              label: nearest.label,
              excerpt: sel.quote.slice(0, 240),
            },
          },
        ],
      };
      this.announce(
        'Choose whether to follow the tagged container or keep the text comment on this version.'
      );
      await this.focusTargetChoice();
      return;
    }

    await this.composeNewRoot(localTextAnchor, `Only on v${this.viewedSeq}`, sel.quote);
  }

  /** Called by artifact-detail when the helper returns block text for a durable text-range thread on a later version. */
  handleBlockTextForVerification(ev: HTMLBlockTextEvent): void {
    const t = this.activeThread;
    if (!t || t.anchor.kind !== 'text' || !t.anchor.quote) return;
    const tag = t.followingTag || t.anchor.tag;
    if (!tag || ev.tag !== tag) return;
    if (ev.missing || ev.ambiguous) {
      this.quoteChanged = false;
      return;
    }
    const match = findQuoteInBlockText(
      ev.text,
      t.anchor.quote,
      t.anchor.prefix ?? '',
      t.anchor.suffix ?? ''
    );
    if (match) {
      this.quoteChanged = false;
      this.emitLocate({
        tag,
        startOffset: match.startOffset,
        endOffset: match.endOffset,
        scrollIntoView: true,
      });
    } else {
      // Original text changed: attach to tagged element without highlighting unrelated words.
      this.quoteChanged = true;
      this.emitLocate({ tag, scrollIntoView: true });
    }
  }

  /** Called by artifact-detail when geometry feedback arrives for an active thread. */
  handleGeometryFeedback(ev: HTMLGeometryEvent): void {
    const t = this.activeThread;
    if (!t || t.anchor.kind !== 'text' || !t.anchor.quote) return;
    if (t.originalSeq === this.viewedSeq && ev.verifiedText !== undefined) {
      this.quoteChanged = ev.verifiedText !== t.anchor.quote;
    }
  }

  private findTarget(tag: string, file: string): HTMLReviewTarget | undefined {
    return this.discussion?.targets.find((t) => t.tag === tag && t.file === file);
  }

  private isEarlierItem(item: HTMLPendingItem): boolean {
    const cur = this.effectiveCurrentSeq;
    return cur > 0 && (item.startedSeq !== cur || item.viewedSeq !== cur);
  }

  private isAcknowledged(item: HTMLPendingItem): boolean {
    if (!this.isEarlierItem(item)) return true;
    const ack = this.acknowledgedByItem[item.id];
    return Boolean(
      ack && ack.rev === item.rev && ack.checkedAgainstSeq === this.effectiveCurrentSeq
    );
  }

  private acknowledgeKeepOnVersion(item: HTMLPendingItem): void {
    const cur = this.effectiveCurrentSeq;
    this.acknowledgedByItem = {
      ...this.acknowledgedByItem,
      [item.id]: { rev: item.rev, checkedAgainstSeq: cur },
    };
    const nextConflicts = { ...this.itemConflicts };
    delete nextConflicts[item.id];
    this.itemConflicts = nextConflicts;
    this.notice = `Confirmed keeping item on v${item.viewedSeq} (checked against v${cur}).`;
  }

  private toggleCompare(itemId: string): void {
    this.comparingIds = {
      ...this.comparingIds,
      [itemId]: !this.comparingIds[itemId],
    };
  }

  private async refreshAll(connectLive: boolean, preserveError = false): Promise<void> {
    const gen = ++this.loadGen;
    this.loading = !this.discussion;
    if (!preserveError) {
      this.error = '';
    }
    try {
      const disc = await getHTMLDiscussion(this.artifactId, this.viewedSeq, {
        state: this.stateFilter,
        mine: this.mineFilter,
      });
      if (gen !== this.loadGen) return;
      this.discussion = disc;
      if (this.stateFilter === 'open' && !this.mineFilter) {
        this.openThreadsCache = disc.threads;
      } else {
        // Keep openThreadsCache synced so persistent inline marks stay accurate
        // even while the user browses Closed or Mine in the gutter.
        try {
          const openDisc = await getHTMLDiscussion(this.artifactId, this.viewedSeq, {
            state: 'open',
            mine: false,
          });
          if (gen !== this.loadGen) return;
          this.openThreadsCache = openDisc.threads;
        } catch {
          // Retain previous openThreadsCache if background open-list fetch fails.
        }
      }
      if (disc.allowedActions.canComment) {
        // Load all caller pending items across versions so earlier drafts
        // surface with warnings on newer publications.
        const pend = await listHTMLPending(this.artifactId);
        if (gen !== this.loadGen) return;
        this.pendingItems = pend.items;
        this.pendingCurrentSeq = pend.currentSeq;
        if (!this.initialLoadDone && pend.items.length > 0) {
          this.recoveryBannerOpen = true;
        }
      } else {
        this.pendingItems = [];
        this.pendingCurrentSeq = disc.currentSeq;
      }
      this.initialLoadDone = true;

      if (this.activeThread) {
        const updatedThread = await getHTMLThread(
          this.artifactId,
          this.activeThread.id,
          this.viewedSeq
        );
        if (gen !== this.loadGen) return;
        this.activeThread = updatedThread;
      } else if (this.initialThreadId && !this.initialThreadConsumed) {
        this.initialThreadConsumed = true;
        const targetSummary =
          disc.threads.find((t) => t.id === this.initialThreadId) ??
          this.openThreadsCache.find((t) => t.id === this.initialThreadId);
        if (targetSummary) {
          void this.openThread(targetSummary);
        }
        // Unknown or inaccessible thread IDs are silently ignored (INV-8).
      }
      if (connectLive) {
        this.connectLive(disc.revision);
      }
      if (this.targetScope) {
        void this.reconcileScopedThreads();
      }
      this.emitStateSnapshot();
    } catch (err) {
      if (gen !== this.loadGen) return;
      this.discussion = null;
      this.openThreadsCache = [];
      this.pendingItems = [];
      this.activeThread = null;
      this.clearTargetScope(false);
      this.error = err instanceof Error ? err.message : 'Failed to load HTML discussion';
      this.emitStateSnapshot();
    } finally {
      if (gen === this.loadGen) {
        this.loading = false;
      }
    }
  }

  private connectLive(afterRev: number): void {
    this.teardownLive();
    this.reconnecting = false;
    this.sseSub = subscribeHTMLDiscussionChanges(
      this.artifactId,
      afterRev,
      (ev) => {
        if (ev.type === 'init') {
          this.reconnecting = false;
          return;
        }
        if (ev.type === 'revision' || ev.type === 'publication') {
          this.reconnecting = false;
          if (ev.type === 'publication' && ev.currentSeq) {
            this.pendingCurrentSeq = Math.max(this.pendingCurrentSeq, ev.currentSeq);
          }
          void this.refreshAll(false);
          return;
        }
        if (ev.type === 'revoked') {
          this.teardownLive();
          this.discussion = null;
          this.openThreadsCache = [];
          this.pendingItems = [];
          this.activeThread = null;
          this.clearTargetScope(false);
          this.error = 'Access to this discussion ended.';
          this.emitStateSnapshot();
        }
      },
      () => {
        this.reconnecting = true;
        this.startFallbackPolling();
      }
    );
  }

  private startFallbackPolling(): void {
    if (this.pollTimer) return;
    this.pollTimer = setInterval(() => {
      void this.refreshAll(false);
    }, 5000);
  }

  private teardownLive(): void {
    if (this.sseSub) {
      this.sseSub.close();
      this.sseSub = null;
    }
    if (this.pollTimer) {
      clearInterval(this.pollTimer);
      this.pollTimer = null;
    }
  }

  private async setStateFilter(next: 'open' | 'closed'): Promise<void> {
    const hadScope = this.targetScope !== null;
    if (hadScope) {
      this.clearTargetScope(false);
    }
    if (this.stateFilter === next && !hadScope) return;
    this.stateFilter = next;
    this.activeThread = null;
    this.quoteChanged = false;
    await this.refreshAll(false);
  }

  private async toggleMineFilter(): Promise<void> {
    if (this.targetScope) {
      this.clearTargetScope(false);
    }
    this.mineFilter = !this.mineFilter;
    this.activeThread = null;
    this.quoteChanged = false;
    await this.refreshAll(false);
  }

  private async composePageComment(): Promise<void> {
    if (!this.discussion?.allowedActions.canComment) return;
    await this.composeNewRoot(
      {
        kind: 'page',
        file: this.entryPath || 'index.html',
        label: 'Page comment',
      },
      `Only on v${this.viewedSeq} · Page-level comment`,
      undefined
    );
  }

  private async composeNewRoot(
    anchor: HTMLAnchor,
    targetBadge: string,
    quote?: string,
    initialNote = '',
    initialMentions?: HTMLMention[]
  ): Promise<void> {
    if (!this.noteDialog) return;
    const res = await this.noteDialog.askHTML({
      title: 'Add comment',
      targetBadge,
      quote: quote || undefined,
      context: anchor.file,
      note: initialNote,
      mentions: initialMentions,
      onDismiss: (draft) => {
        this.unsavedDraft = {
          kind: 'root',
          targetLabel: anchor.label || anchor.tag || anchor.file,
          targetBadge,
          quote,
          body: draft.body,
          mentions: draft.mentions,
          error: '',
          anchor,
        };
      },
    });
    if (!res || !res.body.trim()) return;
    await this.saveNewRoot(anchor, res.body, res.mentions);
  }

  private async saveNewRoot(
    anchor: HTMLAnchor,
    body: string,
    mentions?: HTMLMention[]
  ): Promise<void> {
    this.busy = true;
    this.error = '';
    this.notice = '';
    try {
      const saved = await createHTMLPending(this.artifactId, {
        operationId: newUUID(),
        viewedSeq: this.viewedSeq,
        anchor,
        body,
        ...(mentions && mentions.length > 0 ? { mentions } : {}),
      });
      this.unsavedDraft = null;
      this.pendingItems = [...this.pendingItems, saved];
      this.notice = 'Saved privately (Pending · only you).';
      this.announce('Comment saved privately.');
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Could not save comment';
      this.error = msg;
      this.unsavedDraft = {
        kind: 'root',
        targetLabel: anchor.label || anchor.tag || anchor.file,
        body,
        mentions,
        error: msg,
        anchor,
      };
    } finally {
      this.busy = false;
    }
  }

  private async composeReply(
    thread: HTMLThreadDetailResponse,
    replyToComment?: HTMLCommentDTO
  ): Promise<void> {
    if (!this.noteDialog || !this.discussion?.allowedActions.canComment) return;
    const targetComment = replyToComment ?? thread.comments[thread.comments.length - 1];
    const targetLabel = cleanFrameDisplayText(
      thread.anchor.label || thread.anchor.tag || thread.anchor.file,
      80
    );
    const targetBadge = `Reply on ${targetLabel}`;
    const quote = targetComment ? shortQuote(targetComment.body) : undefined;
    const res = await this.noteDialog.askHTML({
      title: 'Add reply',
      targetBadge,
      quote,
      context: thread.state === 'closed' ? 'Submitting a reply reopens this thread' : undefined,
      note: '',
      onDismiss: (draft) => {
        this.unsavedDraft = {
          kind: 'reply',
          targetLabel,
          targetBadge,
          quote,
          body: draft.body,
          mentions: draft.mentions,
          error: '',
          threadId: thread.id,
          replyToId: targetComment?.id,
        };
      },
    });
    if (!res || !res.body.trim()) return;
    await this.saveNewReply(thread.id, targetComment?.id, targetLabel, res.body, res.mentions);
  }

  private async saveNewReply(
    threadId: string,
    replyToId: string | undefined,
    targetLabel: string,
    body: string,
    mentions?: HTMLMention[]
  ): Promise<void> {
    this.busy = true;
    this.error = '';
    this.notice = '';
    try {
      const saved = await createHTMLPending(this.artifactId, {
        operationId: newUUID(),
        viewedSeq: this.viewedSeq,
        threadId,
        ...(replyToId ? { replyToId } : {}),
        body,
        ...(mentions && mentions.length > 0 ? { mentions } : {}),
      });
      this.unsavedDraft = null;
      this.pendingItems = [...this.pendingItems, saved];
      this.notice = 'Reply saved privately (Pending · only you).';
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Could not save reply';
      this.error = msg;
      this.unsavedDraft = {
        kind: 'reply',
        targetLabel,
        body,
        mentions,
        error: msg,
        threadId,
        replyToId,
      };
    } finally {
      this.busy = false;
    }
  }

  private async resumeUnsavedDraft(): Promise<void> {
    const draft = this.unsavedDraft;
    if (!draft || !this.noteDialog) return;
    if (draft.kind === 'root' && draft.anchor) {
      await this.composeNewRoot(
        draft.anchor,
        draft.targetBadge ||
          anchorContinuityBadge(draft.anchor, this.viewedSeq, draft.anchor.tag).label,
        draft.quote,
        draft.body,
        draft.mentions
      );
    } else if (draft.kind === 'reply' && draft.threadId) {
      const res = await this.noteDialog.askHTML({
        title: 'Add reply',
        targetBadge: draft.targetBadge || `Reply on ${draft.targetLabel}`,
        quote: draft.quote,
        note: draft.body,
        mentions: draft.mentions,
        onDismiss: (nextDraft) => {
          this.unsavedDraft = {
            ...draft,
            body: nextDraft.body,
            mentions: nextDraft.mentions,
            error: '',
          };
        },
      });
      if (!res || !res.body.trim()) return;
      await this.saveNewReply(
        draft.threadId,
        draft.replyToId,
        draft.targetLabel,
        res.body,
        res.mentions
      );
    }
  }

  private async retryUnsavedDraft(): Promise<void> {
    const draft = this.unsavedDraft;
    if (!draft) return;
    if (draft.kind === 'root' && draft.anchor) {
      await this.saveNewRoot(draft.anchor, draft.body, draft.mentions);
    } else if (draft.kind === 'reply' && draft.threadId) {
      await this.saveNewReply(
        draft.threadId,
        draft.replyToId,
        draft.targetLabel,
        draft.body,
        draft.mentions
      );
    }
  }

  private async editPending(item: HTMLPendingItem, advanceToCurrent = false): Promise<void> {
    if (!this.noteDialog) return;
    const cur = this.effectiveCurrentSeq;
    const title = advanceToCurrent ? `Edit for v${cur}` : 'Edit pending comment';
    const targetBadge = advanceToCurrent
      ? `Previewing matched target on v${cur} · ${item.currentTargetLabel || item.anchor?.label || item.anchor?.tag || 'Thread'}`
      : item.anchor
        ? anchorContinuityBadge(item.anchor, item.startedSeq, item.anchor.tag).label
        : 'Pending reply';
    const res = await this.noteDialog.askHTML({
      title,
      targetBadge,
      quote: item.anchor?.quote || undefined,
      context: advanceToCurrent
        ? `Started on v${item.startedSeq} · saving will update target to v${cur} while keeping original context.`
        : item.anchor?.file,
      note: item.body,
      mentions: item.mentions,
      editing: true,
    });
    if (res === null) return;
    if (!res.body.trim()) {
      await this.discardPending(item);
      return;
    }
    this.busy = true;
    this.error = '';
    try {
      const updated = await updateHTMLPending(this.artifactId, item.id, item.rev, res.body, {
        ...(advanceToCurrent ? { viewedSeq: cur } : {}),
        mentions: res.mentions,
      });
      this.pendingItems = this.pendingItems.map((p) => (p.id === updated.id ? updated : p));
      // Editing clears any prior acknowledgement for the old revision; if the
      // user explicitly saved "Edit for vM" against cur, acknowledge cur for
      // the new revision.
      const nextAck = { ...this.acknowledgedByItem };
      if (advanceToCurrent) {
        nextAck[updated.id] = { rev: updated.rev, checkedAgainstSeq: cur };
      } else {
        delete nextAck[updated.id];
      }
      this.acknowledgedByItem = nextAck;
      const nextConflicts = { ...this.itemConflicts };
      delete nextConflicts[updated.id];
      this.itemConflicts = nextConflicts;
      this.notice = advanceToCurrent
        ? `Updated for v${cur} (started on v${updated.startedSeq}).`
        : 'Pending comment updated.';
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not update pending comment';
    } finally {
      this.busy = false;
    }
  }

  private async discardPending(item: HTMLPendingItem): Promise<void> {
    this.busy = true;
    this.error = '';
    try {
      await deleteHTMLPending(this.artifactId, item.id, item.rev);
      this.pendingItems = this.pendingItems.filter((p) => p.id !== item.id);
      const nextAck = { ...this.acknowledgedByItem };
      delete nextAck[item.id];
      this.acknowledgedByItem = nextAck;
      const nextConflicts = { ...this.itemConflicts };
      delete nextConflicts[item.id];
      this.itemConflicts = nextConflicts;
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not discard pending comment';
    } finally {
      this.busy = false;
    }
  }

  private async discardAllPending(): Promise<boolean> {
    if (this.pendingItems.length === 0) {
      this.unsavedDraft = null;
      return true;
    }
    this.busy = true;
    this.error = '';
    try {
      // Discard in batches of up to 50 to honor server cap.
      const remaining = [...this.pendingItems];
      while (remaining.length > 0) {
        const chunk = remaining.splice(0, MAX_SUBMIT_ITEMS);
        await discardHTMLPending(
          this.artifactId,
          chunk.map((p) => ({ id: p.id, expectedRev: p.rev }))
        );
      }
      this.pendingItems = [];
      this.unsavedDraft = null;
      this.acknowledgedByItem = {};
      this.itemConflicts = {};
      this.recoveryBannerOpen = false;
      this.recoveryConfirmDiscard = false;
      this.notice = 'Pending comments discarded.';
      return true;
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not discard pending comments';
      await this.refreshAll(false, true);
      return false;
    } finally {
      this.busy = false;
    }
  }

  private async toggleThreadState(thread: HTMLThreadDetailResponse): Promise<void> {
    const nextState: 'open' | 'closed' = thread.state === 'open' ? 'closed' : 'open';
    this.busy = true;
    this.error = '';
    try {
      const updated = await patchHTMLThreadState(this.artifactId, thread.id, thread.rev, nextState);
      const {
        closedByKind: _prevClosedByKind,
        closedByRef: _prevClosedByRef,
        closedAt: _prevClosedAt,
        ...threadBase
      } = thread;
      this.activeThread = {
        ...threadBase,
        state: updated.state,
        rev: updated.rev,
        ...(updated.canClose !== undefined ? { canClose: updated.canClose } : {}),
        ...(updated.closedByKind !== undefined ? { closedByKind: updated.closedByKind } : {}),
        ...(updated.closedByRef !== undefined ? { closedByRef: updated.closedByRef } : {}),
        ...(updated.closedAt !== undefined ? { closedAt: updated.closedAt } : {}),
      };
      this.notice = nextState === 'closed' ? 'Thread closed.' : 'Thread reopened.';
      await this.refreshAll(false);
    } catch (err) {
      if (err instanceof HTMLDiscussionAPIError && err.code === 'thread_conflict') {
        this.error = 'Thread changed while you were viewing it. Refreshed latest state.';
        await this.refreshAll(false, true);
      } else {
        this.error = err instanceof Error ? err.message : 'Could not update thread state';
      }
    } finally {
      this.busy = false;
    }
  }

  /**
   * Groups pending items by viewedSeq and submits each version group separately
   * with its own recipient & warning preview. Returns true only when all groups
   * succeed.
   */
  private async submitPending(): Promise<boolean> {
    if (!this.discussion || this.pendingItems.length === 0 || !this.submitDialog) return false;
    const totalPending = this.pendingItems.length;
    // Build the batch greedily so it stays within both MAX_SUBMIT_ITEMS (50)
    // and the server's 10-distinct-mentions cap. If the very first item alone
    // exceeds 10 mentions, include just that item so the preview dialog opens
    // and guides the reviewer to edit it.
    const batch: HTMLPendingItem[] = [];
    const batchMentions = new Set<string>();
    for (const item of this.pendingItems) {
      if (batch.length >= MAX_SUBMIT_ITEMS) break;
      const itemKeys = new Set<string>();
      for (const m of item.mentions ?? []) {
        if ((m.kind === 'agent' || m.kind === 'user') && m.ref) {
          itemKeys.add(`${m.kind}:${m.ref}`);
        }
      }
      let added = 0;
      for (const k of itemKeys) {
        if (!batchMentions.has(k)) added++;
      }
      if (batch.length > 0 && batchMentions.size + added > MAX_SUBMIT_MENTIONS) {
        break;
      }
      batch.push(item);
      for (const k of itemKeys) {
        batchMentions.add(k);
      }
    }

    const cur = this.effectiveCurrentSeq;
    const unacked = batch.filter((p) => !this.isAcknowledged(p));
    if (unacked.length > 0) {
      const conflicts: Record<string, string> = { ...this.itemConflicts };
      for (const p of unacked) {
        conflicts[p.id] =
          `Review against v${cur} using Compare, Edit for v${cur}, or Keep on v${p.viewedSeq} before submitting.`;
      }
      this.itemConflicts = conflicts;
      this.error = `Check ${unacked.length} earlier-version ${unacked.length === 1 ? 'item' : 'items'} against v${cur} before submitting.`;
      return false;
    }

    // Group items by viewedSeq ascending so each version group gets its own preview + submit.
    const groupsMap = new Map<number, HTMLPendingItem[]>();
    for (const item of batch) {
      const list = groupsMap.get(item.viewedSeq) ?? [];
      list.push(item);
      groupsMap.set(item.viewedSeq, list);
    }
    const groups = Array.from(groupsMap.entries()).sort((a, b) => a[0] - b[0]);

    let totalPosted = 0;
    for (let i = 0; i < groups.length; i++) {
      const [groupSeq, items] = groups[i];
      const seen = new Set<string>();
      const principals: MentionPrincipalRef[] = [];
      for (const item of items) {
        for (const m of item.mentions ?? []) {
          if ((m.kind !== 'agent' && m.kind !== 'user') || !m.ref) continue;
          const key = `${m.kind}:${m.ref}`;
          if (seen.has(key)) continue;
          seen.add(key);
          principals.push({ kind: m.kind, ref: m.ref });
        }
      }
      const truncatedLocally = principals.length > MAX_SUBMIT_MENTIONS;
      const runMentionCheck = async (): Promise<{
        mentionCheck: MentionsCheckResponse | null;
        mentionCheckError?: string | undefined;
      }> => {
        if (principals.length === 0) {
          return { mentionCheck: null };
        }
        try {
          const resp = await checkArtifactMentions(this.artifactId, {
            principals: principals.slice(0, MAX_SUBMIT_MENTIONS),
          });
          return { mentionCheck: resp };
        } catch (err) {
          return {
            mentionCheck: null,
            mentionCheckError:
              err instanceof Error ? err.message : 'Could not verify mentioned recipients',
          };
        }
      };
      const initialCheck = await runMentionCheck();
      const mentionCheck = initialCheck.mentionCheck;
      const mentionCheckError = initialCheck.mentionCheckError;

      const confirmed = await this.submitDialog.askHTMLPreview({
        viewedSeq: groupSeq,
        currentSeq: cur,
        groupIndex: i + 1,
        groupTotal: groups.length,
        ownerLabel: this.ownerLabel,
        totalPendingCount: totalPending > batch.length ? totalPending : undefined,
        items: items.map((item) => ({
          id: item.id,
          targetLabel:
            item.anchor?.label ||
            item.anchor?.tag ||
            (item.anchor?.kind === 'text' ? 'Selected text' : item.initialAnchor.file),
          body: item.body,
          isReply: Boolean(item.threadId),
          startedSeq: item.startedSeq,
          viewedSeq: item.viewedSeq,
          earlierWarning: this.isEarlierItem(item)
            ? `Started on v${item.startedSeq} · Check against v${cur}`
            : undefined,
        })),
        mentionCheck,
        mentionCheckError,
        mentionsTruncatedLocally: truncatedLocally,
        onRetryMentionCheck: principals.length > 0 ? runMentionCheck : undefined,
      });
      if (!confirmed) {
        return false;
      }

      this.busy = true;
      this.error = '';
      this.notice = '';
      try {
        await submitHTMLDiscussion(this.artifactId, {
          operationId: newUUID(),
          viewedSeq: groupSeq,
          expectedCurrentSeq: cur,
          items: items.map((item) => ({
            id: item.id,
            expectedRev: item.rev,
            ...(this.isEarlierItem(item) ? { checkedAgainstSeq: cur } : {}),
          })),
        });
        const submittedIds = new Set(items.map((x) => x.id));
        this.pendingItems = this.pendingItems.filter((p) => !submittedIds.has(p.id));
        const nextAck = { ...this.acknowledgedByItem };
        const nextConflicts = { ...this.itemConflicts };
        for (const id of submittedIds) {
          delete nextAck[id];
          delete nextConflicts[id];
        }
        this.acknowledgedByItem = nextAck;
        this.itemConflicts = nextConflicts;
        totalPosted += items.length;
      } catch (err) {
        if (err instanceof HTMLDiscussionAPIError) {
          if (err.conflicts && err.conflicts.length > 0) {
            const nextConflicts: Record<string, string> = { ...this.itemConflicts };
            for (const c of err.conflicts) {
              nextConflicts[c.itemId] = c.message;
            }
            this.itemConflicts = nextConflicts;
          }
          if (err.code === 'stale_publication') {
            this.error = `A newer publication (v${err.currentSeq ?? ''}) exists. Warnings refreshed — review and submit again without losing edits.`;
            if (err.currentSeq) {
              this.pendingCurrentSeq = Math.max(this.pendingCurrentSeq, err.currentSeq);
            }
            await this.refreshAll(false, true);
          } else if (err.code === 'thread_closed') {
            this.error =
              'A target thread was closed before submit. Reopen it or discard the affected reply.';
            await this.refreshAll(false, true);
          } else if (err.code === 'pending_conflict') {
            this.error =
              'One or more pending items changed in another tab. Refreshed latest drafts.';
            await this.refreshAll(false, true);
          } else {
            this.error = err.message;
          }
        } else {
          this.error = err instanceof Error ? err.message : 'Could not submit comments';
        }
        return false;
      } finally {
        this.busy = false;
      }
    }

    const remainingCount = this.pendingItems.length;
    if (remainingCount === 0) {
      this.recoveryBannerOpen = false;
    }
    this.notice =
      remainingCount > 0
        ? `Posted ${totalPosted} comments (${remainingCount} pending remaining).`
        : totalPosted === 1
          ? 'Comment posted.'
          : `${totalPosted} comments posted.`;
    this.announce(this.notice);
    await this.refreshAll(false);
    return remainingCount === 0;
  }

  private locateSummary(summary: HTMLThreadSummaryDTO, scrollIntoView: boolean): void {
    if (summary.attachment === 'detached') {
      this.emitLocate({});
      return;
    }
    const tag = summary.followingTag || summary.anchor.tag;
    if (summary.anchor.kind === 'text') {
      if (summary.originalSeq === this.viewedSeq) {
        this.emitLocate({
          tag: tag || undefined,
          elementPath: summary.anchor.elementPath,
          startOffset: summary.anchor.startOffset,
          endOffset: summary.anchor.endOffset,
          scrollIntoView,
        });
      } else if (tag) {
        this.emitRequestBlockText(tag);
      }
      return;
    }
    if (tag) {
      this.emitLocate({ tag, scrollIntoView });
      return;
    }
    if (summary.originalSeq === this.viewedSeq && summary.anchor.elementPath?.length) {
      this.emitLocate({ elementPath: summary.anchor.elementPath, scrollIntoView });
      return;
    }
    this.emitLocate({});
  }

  private async openThread(summary: HTMLThreadSummaryDTO): Promise<void> {
    if (this.targetScope && !this.activeThread) {
      const gutter = this.shadowRoot?.querySelector('.gutter') as HTMLElement | null;
      this.scopedListScrollTop = gutter?.scrollTop ?? 0;
      this.scopedLastFocusedThreadId = summary.id;
    }
    this.quoteChanged = false;
    this.emitHover(null, null);
    this.emitSelect(summary.id, null);
    this.locateSummary(summary, true);
    try {
      const detail = await getHTMLThread(this.artifactId, summary.id, this.viewedSeq);
      this.activeThread = detail;
      this.emitStateSnapshot();
      if (
        detail.attachment === 'attached' &&
        detail.anchor.kind === 'text' &&
        detail.originalSeq !== this.viewedSeq &&
        (detail.followingTag || detail.anchor.tag)
      ) {
        this.emitRequestBlockText(detail.followingTag || detail.anchor.tag || '');
      }
    } catch (err) {
      if (err instanceof HTMLDiscussionAPIError && (err.status === 403 || err.status === 404)) {
        this.clearTargetScope(false);
      }
      this.error = err instanceof Error ? err.message : 'Could not open thread';
    }
  }

  private locatePending(p: HTMLPendingItem, scrollIntoView: boolean): void {
    if (p.threadId) {
      const parent =
        this.openThreadsCache.find((t) => t.id === p.threadId) ??
        this.discussion?.threads.find((t) => t.id === p.threadId);
      if (parent) {
        this.locateSummary(parent, scrollIntoView);
        return;
      }
    }
    const anchor = p.anchor;
    if (!anchor || p.matchStatus === 'detached') {
      if (!this.hasVisibleLayout) this.emitLocate({});
      return;
    }
    if (anchor.kind === 'text') {
      if (p.viewedSeq === this.viewedSeq && anchor.elementPath?.length) {
        this.emitLocate({
          tag: anchor.tag || undefined,
          elementPath: anchor.elementPath,
          startOffset: anchor.startOffset,
          endOffset: anchor.endOffset,
          scrollIntoView,
        });
      } else if (anchor.tag) {
        this.emitLocate({ tag: anchor.tag, scrollIntoView });
      }
      return;
    }
    if (anchor.tag) {
      this.emitLocate({ tag: anchor.tag, scrollIntoView });
      return;
    }
    if (p.viewedSeq === this.viewedSeq && anchor.elementPath?.length) {
      this.emitLocate({ elementPath: anchor.elementPath, scrollIntoView });
    }
  }

  public async selectThreadById(threadId: string): Promise<void> {
    const summary =
      this.discussion?.threads.find((t) => t.id === threadId) ??
      this.openThreadsCache.find((t) => t.id === threadId);
    if (summary) {
      await this.openThread(summary);
    } else {
      try {
        const detail = await getHTMLThread(this.artifactId, threadId, this.viewedSeq);
        this.activeThread = detail;
        this.emitSelect(detail.id, null);
        this.emitStateSnapshot();
      } catch {
        return;
      }
    }
    await this.updateComplete;
    const gutter = this.shadowRoot?.querySelector('.gutter') as HTMLElement | null;
    if (gutter) gutter.scrollTop = 0;
    const backBtn = this.shadowRoot?.querySelector('[data-active-thread]') as HTMLElement | null;
    backBtn?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
  }

  public focusPendingItem(pendingId: string): void {
    const item = this.pendingItems.find((p) => p.id === pendingId);
    if (!item) return;
    if (item.threadId && this.activeThread?.id !== item.threadId) {
      void this.selectThreadById(item.threadId);
      return;
    }
    if (!item.threadId && this.activeThread) {
      this.activeThread = null;
      this.emitStateSnapshot();
    }
    this.emitSelect(item.threadId ?? null, item.id);
    void this.updateComplete.then(() => {
      const card = this.shadowRoot?.querySelector(
        `[data-pending-id="${CSS.escape(pendingId)}"]`
      ) as HTMLElement | null;
      card?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
      const editBtn = card?.querySelector('sl-button') as HTMLElement | null;
      editBtn?.focus();
    });
  }

  public async openTargetScope(scope: HTMLTargetScope): Promise<void> {
    const targetLabel = cleanFrameDisplayText(scope.targetLabel, 80) || 'Selected target';
    const threadIds = Array.from(new Set(scope.threadIds.filter(Boolean)));
    const pendingIds = Array.from(new Set(scope.pendingIds.filter(Boolean)));
    if (!this.targetScope) {
      const gutter = this.shadowRoot?.querySelector('.gutter') as HTMLElement | null;
      this.preScopeSnapshot = {
        stateFilter: this.stateFilter,
        mineFilter: this.mineFilter,
        scrollTop: gutter?.scrollTop ?? 0,
      };
    }
    this.activeThread = null;
    this.quoteChanged = false;
    this.scopedListScrollTop = 0;
    this.scopedLastFocusedThreadId = null;
    this.targetScope = {
      groupKey: scope.groupKey,
      targetLabel,
      threadIds,
      pendingIds,
    };
    this.emitSelect(null, null);
    this.emitStateSnapshot();
    await this.reconcileScopedThreads();
    await this.updateComplete;
    const gutter = this.shadowRoot?.querySelector('.gutter') as HTMLElement | null;
    if (gutter) gutter.scrollTop = 0;
    const heading = this.shadowRoot?.querySelector(
      '[data-target-scope-heading]'
    ) as HTMLElement | null;
    heading?.focus();
    const sharedCount = this.getScopedSharedThreads().length;
    this.announce(`${targetLabel}, ${sharedCount} ${sharedCount === 1 ? 'thread' : 'threads'}.`);
  }

  public clearTargetScope(restorePrior = false): void {
    const snapshot = this.preScopeSnapshot;
    this.targetScope = null;
    this.scopedExtraThreads = {};
    this.scopedListScrollTop = 0;
    this.scopedLastFocusedThreadId = null;
    this.preScopeSnapshot = null;
    if (restorePrior && snapshot) {
      const filtersChanged =
        this.stateFilter !== snapshot.stateFilter || this.mineFilter !== snapshot.mineFilter;
      this.stateFilter = snapshot.stateFilter;
      this.mineFilter = snapshot.mineFilter;
      if (filtersChanged) {
        void this.refreshAll(false).then(() => {
          void this.updateComplete.then(() => {
            const gutter = this.shadowRoot?.querySelector('.gutter') as HTMLElement | null;
            if (gutter) gutter.scrollTop = snapshot.scrollTop;
          });
        });
      } else {
        void this.updateComplete.then(() => {
          const gutter = this.shadowRoot?.querySelector('.gutter') as HTMLElement | null;
          if (gutter) gutter.scrollTop = snapshot.scrollTop;
        });
      }
    }
  }

  private async reconcileScopedThreads(): Promise<void> {
    const scope = this.targetScope;
    if (!scope || !this.artifactId || this.viewedSeq <= 0) return;
    const known = new Map<string, HTMLThreadSummaryDTO>();
    for (const t of this.openThreadsCache) known.set(t.id, t);
    for (const t of this.discussion?.threads ?? []) {
      if (!known.has(t.id)) known.set(t.id, t);
    }
    const missing = scope.threadIds.filter((id) => !known.has(id));
    if (missing.length === 0) {
      if (Object.keys(this.scopedExtraThreads).length > 0) {
        this.scopedExtraThreads = {};
      }
      return;
    }
    const nextExtra: Record<string, HTMLThreadSummaryDTO> = {};
    await Promise.all(
      missing.map(async (tid) => {
        try {
          const detail = await getHTMLThread(this.artifactId, tid, this.viewedSeq);
          const root = detail.comments[0];
          if (!root) return;
          nextExtra[tid] = {
            id: detail.id,
            originalSeq: detail.originalSeq,
            anchor: detail.anchor,
            ...(detail.followingTag !== undefined ? { followingTag: detail.followingTag } : {}),
            ...(detail.followingFromSeq !== undefined
              ? { followingFromSeq: detail.followingFromSeq }
              : {}),
            state: detail.state,
            attachment: detail.attachment,
            ...(detail.detachReason !== undefined ? { detachReason: detail.detachReason } : {}),
            rev: detail.rev,
            lastActivityAt: detail.lastActivityAt,
            ...(detail.closedByKind !== undefined ? { closedByKind: detail.closedByKind } : {}),
            ...(detail.closedByRef !== undefined ? { closedByRef: detail.closedByRef } : {}),
            ...(detail.closedAt !== undefined ? { closedAt: detail.closedAt } : {}),
            ...(detail.canClose !== undefined ? { canClose: detail.canClose } : {}),
            replyCount: Math.max(0, detail.comments.length - 1),
            root,
          };
        } catch {
          // Silently ignore 404 or unauthorized off-page IDs (INV-12164-8).
        }
      })
    );
    if (this.targetScope?.groupKey === scope.groupKey) {
      this.scopedExtraThreads = nextExtra;
    }
  }

  private getScopedSharedThreads(): HTMLThreadSummaryDTO[] {
    const scope = this.targetScope;
    if (!scope) return [];
    const byId = new Map<string, HTMLThreadSummaryDTO>();
    for (const t of this.openThreadsCache) byId.set(t.id, t);
    for (const t of this.discussion?.threads ?? []) {
      if (!byId.has(t.id)) byId.set(t.id, t);
    }
    for (const [id, t] of Object.entries(this.scopedExtraThreads)) {
      if (!byId.has(id)) byId.set(id, t);
    }
    const out: HTMLThreadSummaryDTO[] = [];
    for (const id of scope.threadIds) {
      const found = byId.get(id);
      if (found && found.state === 'open') {
        out.push(found);
      }
    }
    return out;
  }

  private backFromDetail(): void {
    const returnToScope = this.targetScope !== null;
    const restoreScroll = this.scopedListScrollTop;
    const restoreThreadId = this.scopedLastFocusedThreadId;
    this.activeThread = null;
    this.quoteChanged = false;
    this.emitSelect(null, null);
    this.emitLocate({});
    this.emitStateSnapshot();
    if (returnToScope) {
      void this.updateComplete.then(() => {
        const gutter = this.shadowRoot?.querySelector('.gutter') as HTMLElement | null;
        if (gutter) gutter.scrollTop = restoreScroll;
        const cardBtn = restoreThreadId
          ? (this.shadowRoot?.querySelector(
              `[data-thread-id="${CSS.escape(restoreThreadId)}"] .thread-btn`
            ) as HTMLElement | null)
          : null;
        if (cardBtn) {
          cardBtn.focus();
        } else {
          const heading = this.shadowRoot?.querySelector(
            '[data-target-scope-heading]'
          ) as HTMLElement | null;
          heading?.focus();
        }
      });
    }
  }

  public async openSubmitDialog(): Promise<void> {
    await this.submitPending();
  }

  public async openPageComment(): Promise<void> {
    await this.composePageComment();
  }

  public clearActiveThread(): void {
    this.activeThread = null;
    this.quoteChanged = false;
    this.emitSelect(null, null);
    this.emitStateSnapshot();
  }

  private emitStateSnapshot(): void {
    this.dispatchEvent(
      new CustomEvent('html-review-state', {
        detail: {
          canComment: Boolean(this.discussion?.allowedActions.canComment),
          busy: this.busy,
          openThreads: this.openThreadsCache,
          validTargets: this.discussion?.targets ?? [],
          pendingItems: this.pendingItems,
          activeThreadId: this.activeThread?.id ?? null,
          hasPendingWork: this.hasPendingWork,
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitHover(threadId: string | null, pendingId: string | null): void {
    this.dispatchEvent(
      new CustomEvent('html-review-hover', {
        detail: { threadId, pendingId },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitSelect(threadId: string | null, pendingId: string | null): void {
    this.dispatchEvent(
      new CustomEvent('html-review-select', {
        detail: { threadId, pendingId },
        bubbles: true,
        composed: true,
      })
    );
  }

  private jumpToComment(commentId: string): void {
    const el = this.shadowRoot?.querySelector(
      `[data-comment-id="${CSS.escape(commentId)}"]`
    ) as HTMLElement | null;
    el?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
  }

  private emitLocate(req: HTMLLocateRequest): void {
    this.dispatchEvent(
      new CustomEvent('html-review-locate', {
        detail: req,
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitRequestBlockText(tag: string): void {
    if (!tag) return;
    this.dispatchEvent(
      new CustomEvent('html-review-request-block-text', {
        detail: { tag },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitNavigateVersion(seq: number): void {
    this.dispatchEvent(
      new CustomEvent('html-review-navigate-version', {
        detail: { seq },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitToggleArm(): void {
    this.dispatchEvent(
      new CustomEvent('html-review-arm-toggle', { bubbles: true, composed: true })
    );
  }

  private emitTheme(theme: HTMLReviewThemeChoice): void {
    this.dispatchEvent(
      new CustomEvent('html-review-theme', { detail: { theme }, bubbles: true, composed: true })
    );
  }

  private async onCollapseClick(): Promise<void> {
    const ok = await this.requestLeave('collapse');
    if (ok) {
      this.stopPresence(true);
      this.dispatchEvent(new CustomEvent('html-review-close', { bubbles: true, composed: true }));
    }
  }

  private renderTargetChoice(): TemplateResult | typeof nothing {
    const choice = this.targetChoice;
    if (!choice) return nothing;
    const isQuoteConsent = Boolean(choice.disclosureQuote);
    return html`
      <div
        class="card choice"
        role="region"
        aria-label=${choice.heading}
        ?data-quote-consent-card=${isQuoteConsent}
        @keydown=${this.onTargetChoiceKeyDown}
      >
        <div class="card-head">
          <span class="card-target">${choice.heading}</span>
        </div>
        <p class="notice-msg">${choice.description}</p>
        ${choice.disclosureQuote
          ? html`
              <div class="disclosure-label">Proposed quote to disclose outside the frame:</div>
              <blockquote class="quote-block" data-quote-disclosure-preview>
                ${choice.disclosureQuote}
              </blockquote>
            `
          : nothing}
        <div class="card-actions">
          ${choice.options.map(
            (opt) => html`
              <sl-button
                size="small"
                variant="default"
                ?data-quote-approve=${isQuoteConsent && Boolean(opt.quote)}
                ?data-quote-decline=${isQuoteConsent && !opt.quote}
                @click=${() => {
                  this.targetChoice = null;
                  this.targetChoiceReturnFocusEl = null;
                  void this.composeNewRoot(opt.anchor, opt.badge, opt.quote);
                }}
              >
                ${opt.label}
              </sl-button>
            `
          )}
          <sl-button
            size="small"
            variant="text"
            ?data-quote-cancel=${isQuoteConsent}
            @click=${() => {
              this.dismissTargetChoice(true);
            }}
          >
            Cancel
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderCommentBody(body: string, mentions?: HTMLMention[]): TemplateResult | string {
    if (!mentions || mentions.length === 0) return body;
    const sorted = [...mentions].sort((a, b) => a.start - b.start);
    const parts: Array<string | TemplateResult> = [];
    let cursorUtf16 = 0;
    for (const m of sorted) {
      const startUtf16 = scalarToUtf16Offset(body, m.start);
      const endUtf16 = scalarToUtf16Offset(body, m.end);
      if (startUtf16 < cursorUtf16 || endUtf16 <= startUtf16 || endUtf16 > body.length) {
        continue;
      }
      if (startUtf16 > cursorUtf16) {
        parts.push(body.slice(cursorUtf16, startUtf16));
      }
      if (m.displayName) {
        parts.push(
          html`<span class="mention-chip" data-mention-ref=${`${m.kind}:${m.ref}`}
            >@${m.displayName}</span
          >`
        );
      } else {
        // Without a server-resolved displayName, render as plain unbound text.
        parts.push(body.slice(startUtf16, endUtf16));
      }
      cursorUtf16 = endUtf16;
    }
    if (cursorUtf16 < body.length) {
      parts.push(body.slice(cursorUtf16));
    }
    return html`${parts}`;
  }

  private initialsFor(name: string): string {
    const words = name.trim().split(/\s+/).filter(Boolean);
    if (words.length === 0) return '?';
    if (words.length === 1) return [...words[0]].slice(0, 2).join('').toUpperCase();
    const first = [...words[0]][0] ?? '';
    const last = [...words[words.length - 1]][0] ?? '';
    return `${first}${last}`.toUpperCase();
  }

  private renderPresenceRoster(): TemplateResult | typeof nothing {
    const participants = this.presenceParticipants;
    if (participants.length === 0) return nothing;
    const maxVisible = 4;
    const visible = participants.slice(0, maxVisible);
    const overflow = participants.slice(maxVisible);
    // Group visible participants by their displayed version label (e.g. "v1", "v1, v2").
    const groups = new Map<string, HTMLPresenceParticipant[]>();
    for (const p of visible) {
      const verLabel = p.versions.length > 0 ? p.versions.map((v) => `v${v}`).join(', ') : '';
      const arr = groups.get(verLabel) ?? [];
      arr.push(p);
      groups.set(verLabel, arr);
    }
    return html`
      <div class="presence-roster" aria-label="Collaborators in Review">
        ${Array.from(groups.entries()).map(
          ([verLabel, members]) => html`
            <span class="presence-group">
              ${verLabel ? html`<span class="presence-ver">${verLabel}</span>` : nothing}
              ${members.map((p) => {
                const fullLabel = verLabel ? `${p.displayName} (${verLabel})` : p.displayName;
                return html`
                  <span
                    class="presence-badge"
                    title=${fullLabel}
                    aria-label=${fullLabel}
                    data-presence-name=${p.displayName}
                  >
                    ${this.initialsFor(p.displayName)}
                  </span>
                `;
              })}
            </span>
          `
        )}
        ${overflow.length > 0
          ? html`
              <button
                type="button"
                class="presence-overflow-btn"
                aria-expanded=${this.presenceOverflowOpen ? 'true' : 'false'}
                @click=${(): void => {
                  this.presenceOverflowOpen = !this.presenceOverflowOpen;
                }}
              >
                +${overflow.length}
              </button>
              ${this.presenceOverflowOpen
                ? html`
                    <ul class="presence-overflow-list" aria-label="More collaborators">
                      ${overflow.map((p) => {
                        const verLabel =
                          p.versions.length > 0
                            ? ` (${p.versions.map((v) => `v${v}`).join(', ')})`
                            : '';
                        return html`<li>${p.displayName}${verLabel}</li>`;
                      })}
                    </ul>
                  `
                : nothing}
            `
          : nothing}
      </div>
    `;
  }

  private renderLeavePrompt(): TemplateResult | typeof nothing {
    if (!this.leavePromptOpen) return nothing;
    if (this.unsavedDraft) {
      const failedSave = Boolean(this.unsavedDraft.error);
      return html`
        <div
          class="banner ${failedSave ? 'danger' : 'warning'}"
          role="dialog"
          aria-label="Unsaved comment"
        >
          <strong>
            ${failedSave
              ? 'You have unsaved comment text that failed to save.'
              : 'You have unsaved comment text.'}
          </strong>
          <span>
            ${failedSave
              ? 'Retry saving it or discard the unsaved text before leaving.'
              : 'Save it privately or discard the unsaved text before leaving.'}
          </span>
          <div class="card-actions">
            <sl-button
              size="small"
              variant="primary"
              ?disabled=${this.busy}
              @click=${async () => {
                await this.retryUnsavedDraft();
                if (!this.unsavedDraft && this.pendingItems.length === 0) {
                  this.resolveLeave(true);
                }
              }}
            >
              ${failedSave ? 'Retry save' : 'Save privately'}
            </sl-button>
            <sl-button
              size="small"
              variant="danger"
              ?disabled=${this.busy}
              @click=${() => {
                this.unsavedDraft = null;
                if (this.pendingItems.length === 0) {
                  this.resolveLeave(true);
                }
              }}
            >
              Discard unsaved
            </sl-button>
            <sl-button size="small" variant="default" @click=${() => this.resolveLeave(false)}>
              Stay
            </sl-button>
          </div>
        </div>
      `;
    }

    const actionLabel =
      this.leavePromptReason === 'version'
        ? 'switching versions'
        : this.leavePromptReason === 'navigate'
          ? 'leaving this page'
          : 'closing review mode';

    return html`
      <div class="banner warning" role="dialog" aria-label="Pending comments">
        <strong>
          You have ${this.pendingItems.length} private pending
          ${this.pendingItems.length === 1 ? 'comment' : 'comments'} before ${actionLabel}.
        </strong>
        ${this.leaveConfirmDiscard
          ? html`
              <span
                >Discard all ${this.pendingItems.length} pending items? This cannot be undone.</span
              >
              <div class="card-actions">
                <sl-button
                  size="small"
                  variant="danger"
                  ?disabled=${this.busy}
                  @click=${async () => {
                    const discarded = await this.discardAllPending();
                    if (discarded) this.resolveLeave(true);
                  }}
                >
                  Confirm discard
                </sl-button>
                <sl-button
                  size="small"
                  variant="default"
                  @click=${() => {
                    this.leaveConfirmDiscard = false;
                  }}
                >
                  Back
                </sl-button>
              </div>
            `
          : html`
              <div class="card-actions">
                <sl-button
                  size="small"
                  variant="primary"
                  ?disabled=${this.busy}
                  @click=${async () => {
                    const submitted = await this.submitPending();
                    if (submitted) this.resolveLeave(true);
                  }}
                >
                  Submit and leave
                </sl-button>
                <sl-button
                  size="small"
                  variant="default"
                  ?disabled=${this.busy}
                  @click=${() => this.resolveLeave(true)}
                >
                  Keep private and leave
                </sl-button>
                <sl-button
                  size="small"
                  variant="danger"
                  ?disabled=${this.busy}
                  @click=${() => {
                    this.leaveConfirmDiscard = true;
                  }}
                >
                  Discard
                </sl-button>
                <sl-button size="small" variant="text" @click=${() => this.resolveLeave(false)}>
                  Stay
                </sl-button>
              </div>
            `}
      </div>
    `;
  }

  private renderRecoveryBanner(): TemplateResult | typeof nothing {
    if (!this.recoveryBannerOpen || this.pendingItems.length === 0 || this.leavePromptOpen) {
      return nothing;
    }
    return html`
      <div class="banner" role="region" aria-label="Recovered pending comments">
        <strong>
          Recovered ${this.pendingItems.length} saved pending
          ${this.pendingItems.length === 1 ? 'comment' : 'comments'}
        </strong>
        <span>Saved privately for you (expires after 30 days of inactivity).</span>
        ${this.recoveryConfirmDiscard
          ? html`
              <div class="card-actions">
                <sl-button
                  size="small"
                  variant="danger"
                  ?disabled=${this.busy}
                  @click=${() => void this.discardAllPending()}
                >
                  Confirm discard all
                </sl-button>
                <sl-button
                  size="small"
                  variant="default"
                  @click=${() => {
                    this.recoveryConfirmDiscard = false;
                  }}
                >
                  Cancel
                </sl-button>
              </div>
            `
          : html`
              <div class="card-actions">
                <sl-button
                  size="small"
                  variant="default"
                  @click=${() => {
                    this.recoveryBannerOpen = false;
                  }}
                >
                  Resume
                </sl-button>
                <sl-button
                  size="small"
                  variant="primary"
                  ?disabled=${this.busy}
                  @click=${() => void this.submitPending()}
                >
                  Submit
                </sl-button>
                <sl-button
                  size="small"
                  variant="text"
                  ?disabled=${this.busy}
                  @click=${() => {
                    this.recoveryConfirmDiscard = true;
                  }}
                >
                  Discard
                </sl-button>
              </div>
            `}
      </div>
    `;
  }

  private renderUnsavedDraft(): TemplateResult | typeof nothing {
    if (!this.unsavedDraft) return nothing;
    const d = this.unsavedDraft;
    const failedSave = Boolean(d.error);
    return html`
      <div class="card ${failedSave ? 'conflict' : 'pending'}" data-unsaved-draft="true">
        <div class="card-head">
          <span class="card-target">${d.targetLabel}</span>
          <span>${failedSave ? 'Unsaved · save failed' : 'Unsaved draft · only you'}</span>
        </div>
        <div class="card-body">${d.body}</div>
        ${failedSave ? html`<p class="error-msg">${d.error}</p>` : nothing}
        <div class="card-actions">
          ${!failedSave
            ? html`<sl-button
                size="small"
                variant="default"
                ?disabled=${this.busy}
                @click=${() => void this.resumeUnsavedDraft()}
              >
                Resume editing
              </sl-button>`
            : nothing}
          <sl-button
            size="small"
            variant="primary"
            ?disabled=${this.busy}
            @click=${() => void this.retryUnsavedDraft()}
          >
            ${failedSave ? 'Retry save' : 'Save privately'}
          </sl-button>
          <sl-button
            size="small"
            variant="text"
            ?disabled=${this.busy}
            @click=${() => {
              this.unsavedDraft = null;
            }}
          >
            Discard unsaved
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderPendingCard(p: HTMLPendingItem): TemplateResult {
    const cur = this.effectiveCurrentSeq;
    const earlier = this.isEarlierItem(p);
    const acked = this.isAcknowledged(p);
    const conflictMsg = this.itemConflicts[p.id];
    const badge = p.anchor ? anchorContinuityBadge(p.anchor, p.startedSeq, p.anchor.tag) : null;
    const canAdvanceToCurrent = earlier && p.viewedSeq < cur && p.matchStatus !== 'detached';

    return html`
      <div
        class="card pending ${conflictMsg ? 'conflict' : ''}"
        data-pending-id=${p.id}
        @mouseenter=${() => {
          this.emitHover(p.threadId ?? null, p.id);
          if (!this.hasVisibleLayout) this.locatePending(p, false);
        }}
        @focusin=${() => {
          this.emitHover(p.threadId ?? null, p.id);
          if (!this.hasVisibleLayout) this.locatePending(p, false);
        }}
        @mouseleave=${() => {
          this.emitHover(null, null);
        }}
        @focusout=${() => {
          this.emitHover(null, null);
        }}
      >
        <button
          type="button"
          class="pending-target-btn"
          @click=${() => {
            this.emitSelect(p.threadId ?? null, p.id);
            this.locatePending(p, true);
          }}
        >
          <span class="card-target">
            ${p.threadId
              ? 'Pending reply'
              : p.anchor?.label ||
                p.anchor?.tag ||
                (p.anchor?.kind === 'text' ? 'Selected text' : 'Element')}
          </span>
          <span>Pending · only you · v${p.viewedSeq}</span>
        </button>
        ${badge
          ? html`<span class="anchor-badge ${badge.styleClass}">${badge.label}</span>`
          : nothing}
        ${p.anchor?.quote
          ? html`<blockquote class="quote-block">“${p.anchor.quote}”</blockquote>`
          : nothing}
        ${earlier
          ? html`
              <span class="warning-badge" data-earlier-warning=${p.id}>
                Started on v${p.startedSeq} · Check against v${cur} ${acked ? ' ✓' : ''}
              </span>
            `
          : nothing}
        ${this.comparingIds[p.id]
          ? html`
              <div class="compare-grid" data-compare-id=${p.id}>
                <div class="compare-col">
                  <span class="compare-title">Original (v${p.startedSeq})</span>
                  <span
                    >${p.initialAnchor.label || p.initialAnchor.tag || p.initialAnchor.file}</span
                  >
                  <span>${p.initialAnchor.excerpt || 'No excerpt captured'}</span>
                </div>
                <div class="compare-col">
                  <span class="compare-title">Current (v${cur})</span>
                  <span>
                    ${p.matchStatus === 'detached'
                      ? 'Detached · tag missing on current version'
                      : p.matchStatus === 'thread_closed'
                        ? 'Target thread is closed · submitting a reply reopens it'
                        : p.currentTargetLabel || p.anchor?.label || 'Matched target'}
                  </span>
                  <span>${p.currentTargetFile || p.anchor?.file || ''}</span>
                </div>
              </div>
            `
          : nothing}
        <div class="card-body">${p.body}</div>
        <div class="card-meta">Expires ${formatExpiryDate(p.expiresAt)}</div>
        ${conflictMsg ? html`<p class="error-msg" role="alert">${conflictMsg}</p>` : nothing}
        <div class="card-actions">
          ${earlier
            ? html`
                <sl-button size="small" variant="default" @click=${() => this.toggleCompare(p.id)}>
                  ${this.comparingIds[p.id] ? 'Hide compare' : 'Compare'}
                </sl-button>
                ${canAdvanceToCurrent
                  ? html`
                      <sl-button
                        size="small"
                        variant="default"
                        ?disabled=${this.busy}
                        @click=${() => void this.editPending(p, true)}
                      >
                        Edit for v${cur}
                      </sl-button>
                    `
                  : nothing}
                <sl-button
                  size="small"
                  variant=${acked ? 'success' : 'default'}
                  ?disabled=${this.busy}
                  @click=${() => this.acknowledgeKeepOnVersion(p)}
                >
                  Keep on v${p.viewedSeq}
                </sl-button>
              `
            : nothing}
          <sl-button
            size="small"
            ?disabled=${this.busy}
            @click=${() => void this.editPending(p, false)}
          >
            Edit
          </sl-button>
          <sl-button
            size="small"
            variant="text"
            ?disabled=${this.busy}
            @click=${() => void this.discardPending(p)}
          >
            Discard
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderPendingSection(): TemplateResult | typeof nothing {
    // When viewing a specific thread, its pending replies are rendered in context
    // beneath that thread; when target-scoped, show only matching private pending
    // items in this separate private section (excluded from shared counts, INV-12164-9).
    let visible = this.activeThread
      ? this.pendingItems.filter((p) => p.threadId !== this.activeThread!.id)
      : this.pendingItems;
    if (!this.activeThread && this.targetScope) {
      const pidSet = new Set(this.targetScope.pendingIds);
      const tidSet = new Set(this.targetScope.threadIds);
      visible = visible.filter(
        (p) => pidSet.has(p.id) || (p.threadId != null && tidSet.has(p.threadId))
      );
    }
    if (visible.length === 0) return nothing;
    return html`
      <p class="section-label">Pending · only you (${visible.length})</p>
      ${visible.map((p) => this.renderPendingCard(p))}
    `;
  }

  private renderThreadDetail(t: HTMLThreadDetailResponse): TemplateResult {
    const badge = anchorContinuityBadge(t.anchor, t.originalSeq, t.followingTag);
    const upgraded = t.followingTag && t.followingFromSeq && t.followingFromSeq !== t.originalSeq;
    const byId = new Map<string, HTMLCommentDTO>();
    for (const c of t.comments) {
      byId.set(c.id, c);
    }
    const threadPending = this.pendingItems.filter((p) => p.threadId === t.id);
    const canComment = Boolean(this.discussion?.allowedActions.canComment);
    const targetDisplay = cleanFrameDisplayText(
      this.publicAnchorLabel(t.anchor, t.anchor.kind === 'text' ? 'Selected text' : undefined),
      80
    );
    const quoteDisplay = t.anchor.quote ? cleanFrameDisplayText(t.anchor.quote, 300) : '';
    const excerptDisplay =
      !this.appVersion && t.anchor.excerpt ? cleanFrameDisplayText(t.anchor.excerpt, 300) : '';

    return html`
      <div class="card-actions">
        <sl-button
          size="small"
          variant="text"
          data-action="back-from-detail"
          @click=${() => this.backFromDetail()}
        >
          ${this.targetScope ? `← ${this.targetScope.targetLabel}` : '← All threads'}
        </sl-button>
      </div>
      <div class="thread-detail" data-active-thread=${t.id}>
        <div class="thread-detail-header">
          <div class="card-head">
            <span class="card-target">${targetDisplay}</span>
            <span class="anchor-badge ${badge.styleClass}">
              ${t.state === 'closed' ? 'Closed · ' : ''}${badge.label}
            </span>
          </div>
          <div class="detach-meta">
            <span>Origin: ${t.anchor.file} · v${t.originalSeq}</span>
            ${upgraded
              ? html`<span>Following ${t.followingTag} since v${t.followingFromSeq}</span>`
              : nothing}
            ${t.attachment === 'detached'
              ? html`<span>Detached: ${formatDetachReason(t.detachReason)}</span>`
              : nothing}
          </div>
          ${this.quoteChanged
            ? html`<div class="quote-changed-badge" role="status">
                Original text changed — showing saved quote without highlighting new words
              </div>`
            : nothing}
          ${quoteDisplay
            ? html`<blockquote class="quote-block">“${quoteDisplay}”</blockquote>`
            : excerptDisplay
              ? html`<blockquote class="quote-block">${excerptDisplay}</blockquote>`
              : nothing}
          ${t.originalSeq !== this.viewedSeq
            ? html`<div class="card-actions">
                <sl-button
                  size="small"
                  variant="text"
                  @click=${() => this.emitNavigateVersion(t.originalSeq)}
                >
                  View origin v${t.originalSeq}
                </sl-button>
              </div>`
            : nothing}
        </div>
        ${t.comments.map((c) => {
          const repliedTo = c.replyToId ? byId.get(c.replyToId) : undefined;
          return html`
            <div class="thread-message" data-comment-id=${c.id}>
              <div class="card-head">
                <strong>${formatHTMLAuthorLabel(c.authorDisplayName, c.authorKind)}</strong>
                <span>
                  ${c.startedSeq !== c.viewedSeq
                    ? `Started on v${c.startedSeq} · v${c.viewedSeq}`
                    : `v${c.viewedSeq}`}
                </span>
              </div>
              ${repliedTo
                ? html`
                    <div class="reply-quote">
                      <span>“${shortQuote(repliedTo.body)}”</span>
                      <button
                        type="button"
                        class="jump-link"
                        @click=${() => this.jumpToComment(repliedTo.id)}
                      >
                        Jump
                      </button>
                    </div>
                  `
                : nothing}
              <div class="card-body">${this.renderCommentBody(c.body, c.mentions)}</div>
              ${canComment
                ? html`
                    <div class="card-actions">
                      <sl-button
                        size="small"
                        variant="text"
                        ?disabled=${this.busy}
                        @click=${() => void this.composeReply(t, c)}
                      >
                        Reply to this
                      </sl-button>
                    </div>
                  `
                : nothing}
            </div>
          `;
        })}
        ${threadPending.length > 0
          ? html`
              <p class="section-label">Pending replies · only you (${threadPending.length})</p>
              ${threadPending.map((p) => this.renderPendingCard(p))}
            `
          : nothing}
        ${t.state === 'closed' && canComment
          ? html`<p class="reopen-hint" data-reopen-hint>Submitting a reply reopens this thread</p>`
          : nothing}
        ${canComment || t.canClose
          ? html`<div class="detail-footer-actions" data-detail-footer-actions>
              ${canComment
                ? html`<sl-button
                    size="small"
                    ?disabled=${this.busy}
                    @click=${() => void this.composeReply(t)}
                  >
                    Reply
                  </sl-button>`
                : nothing}
              ${t.canClose
                ? html`<sl-button
                    size="small"
                    variant="default"
                    ?disabled=${this.busy}
                    @click=${() => void this.toggleThreadState(t)}
                  >
                    ${t.state === 'open' ? 'Close thread' : 'Reopen thread'}
                  </sl-button>`
                : nothing}
            </div>`
          : nothing}
      </div>
    `;
  }

  private threadTargetGroupKey(ts: HTMLThreadSummaryDTO): string {
    const tag = (ts.followingTag || ts.anchor.tag || '').trim();
    if (tag) return `tag:${tag}`;
    const path = ts.anchor.elementPath?.join('.') ?? '';
    if (ts.anchor.kind === 'text') {
      return `text:${ts.anchor.file}:${path}:${ts.anchor.startOffset ?? ''}:${ts.anchor.endOffset ?? ''}`;
    }
    if (path) return `el:${ts.anchor.file}:${path}`;
    return `page:${ts.anchor.file}`;
  }

  private computeThreadAuthorLabels(threads: readonly HTMLThreadSummaryDTO[]): Map<string, string> {
    const labels = new Map<string, string>();
    const countsByKey = new Map<string, number>();
    const meta = threads.map((ts) => {
      const targetKey = this.threadTargetGroupKey(ts);
      const author = formatHTMLAuthorLabel(ts.root?.authorDisplayName, ts.root?.authorKind);
      const excerpt = formatHTMLOpeningExcerpt(ts.root?.body, 80);
      const collisionKey = `${targetKey}\0${author}\0${excerpt}`;
      countsByKey.set(collisionKey, (countsByKey.get(collisionKey) ?? 0) + 1);
      return { id: ts.id, author, collisionKey };
    });
    const seen = new Map<string, number>();
    for (const m of meta) {
      if ((countsByKey.get(m.collisionKey) ?? 0) >= 2) {
        const ordinal = (seen.get(m.collisionKey) ?? 0) + 1;
        seen.set(m.collisionKey, ordinal);
        labels.set(m.id, `${m.author} (#${ordinal})`);
      } else {
        labels.set(m.id, m.author);
      }
    }
    return labels;
  }

  private renderThreadCard(
    ts: HTMLThreadSummaryDTO,
    authorLabels: ReadonlyMap<string, string>
  ): TemplateResult {
    const badge = anchorContinuityBadge(ts.anchor, ts.originalSeq, ts.followingTag);
    const isDetached = ts.attachment === 'detached';
    const authorLabel =
      authorLabels.get(ts.id) ??
      formatHTMLAuthorLabel(ts.root?.authorDisplayName, ts.root?.authorKind);
    const targetDisplay = cleanFrameDisplayText(
      this.publicAnchorLabel(ts.anchor, ts.anchor.kind === 'text' ? 'Selected text' : undefined),
      80
    );
    const quoteDisplay = ts.anchor.quote ? cleanFrameDisplayText(ts.anchor.quote, 300) : '';
    const excerptDisplay =
      !this.appVersion && ts.anchor.excerpt ? cleanFrameDisplayText(ts.anchor.excerpt, 300) : '';

    return html`
      <div
        class="card thread-card ${isDetached ? 'detached' : ''}"
        data-thread-id=${ts.id}
        data-attachment=${ts.attachment}
        @mouseenter=${() => {
          this.emitHover(ts.id, null);
          if (!this.hasVisibleLayout) this.locateSummary(ts, false);
        }}
        @focusin=${() => {
          this.emitHover(ts.id, null);
          if (!this.hasVisibleLayout) this.locateSummary(ts, false);
        }}
        @mouseleave=${() => {
          this.emitHover(null, null);
          if (!this.hasVisibleLayout) this.emitLocate({});
        }}
        @focusout=${() => {
          this.emitHover(null, null);
        }}
      >
        <button type="button" class="thread-btn" @click=${() => void this.openThread(ts)}>
          <div class="card-head">
            <span class="card-target">${targetDisplay}</span>
          </div>
          <div class="card-head">
            <span class="card-author">${authorLabel}</span>
            <span>${ts.anchor.file} · v${ts.originalSeq}</span>
          </div>
          <div class="card-head">
            <span class="anchor-badge ${badge.styleClass}">${badge.label}</span>
          </div>
          ${quoteDisplay
            ? html`<blockquote class="quote-block">“${quoteDisplay}”</blockquote>`
            : excerptDisplay
              ? html`<blockquote class="quote-block">${excerptDisplay}</blockquote>`
              : nothing}
          ${isDetached
            ? html`<div class="detach-meta">
                <span>${formatDetachReason(ts.detachReason)}</span>
                ${ts.followingTag || ts.anchor.tag
                  ? html`<span>Original ID: ${ts.followingTag || ts.anchor.tag}</span>`
                  : nothing}
              </div>`
            : nothing}
          <div class="card-body">${this.renderCommentBody(ts.root.body, ts.root.mentions)}</div>
          ${ts.replyCount > 0
            ? html`<div class="card-footer">
                <span class="card-reply-count" data-reply-count=${String(ts.replyCount)}>
                  ${ts.replyCount} ${ts.replyCount === 1 ? 'reply' : 'replies'}
                </span>
              </div>`
            : nothing}
        </button>
        ${isDetached && ts.originalSeq !== this.viewedSeq
          ? html`<div class="card-actions">
              <sl-button
                size="small"
                variant="text"
                @click=${() => this.emitNavigateVersion(ts.originalSeq)}
              >
                View v${ts.originalSeq}
              </sl-button>
            </div>`
          : nothing}
      </div>
    `;
  }

  private renderScopedList(): TemplateResult {
    const scope = this.targetScope!;
    const scopedThreads = this.getScopedSharedThreads();
    const authorLabels = this.computeThreadAuthorLabels(scopedThreads);
    const sharedLabel = `${scopedThreads.length} ${scopedThreads.length === 1 ? 'thread' : 'threads'}`;

    return html`
      <div class="target-scope-bar" data-target-scope-bar>
        <h4 class="target-scope-heading" data-target-scope-heading tabindex="-1">
          ${scope.targetLabel} · ${sharedLabel}
        </h4>
        <sl-button
          size="small"
          variant="text"
          data-action="all-threads"
          @click=${() => this.clearTargetScope(true)}
        >
          All threads
        </sl-button>
      </div>
      ${scopedThreads.length === 0
        ? html`
            <p class="empty" data-scoped-empty>No open threads on ${scope.targetLabel}.</p>
            <div class="card-actions">
              <sl-button
                size="small"
                variant="default"
                data-action="scoped-empty-all"
                @click=${() => this.clearTargetScope(true)}
              >
                All threads
              </sl-button>
              <sl-button
                size="small"
                variant="default"
                data-action="scoped-empty-closed"
                @click=${() => void this.setStateFilter('closed')}
              >
                Closed
              </sl-button>
            </div>
          `
        : repeat(
            scopedThreads,
            (ts) => ts.id,
            (ts) => this.renderThreadCard(ts, authorLabels)
          )}
    `;
  }

  override render(): TemplateResult {
    const canComment = Boolean(this.discussion?.allowedActions.canComment);
    const pendingCount = this.pendingItems.length;
    const allThreads = this.discussion?.threads ?? [];
    const attachedThreads = allThreads.filter((t) => t.attachment !== 'detached');
    const detachedThreads = allThreads.filter((t) => t.attachment === 'detached');
    const attachedAuthorLabels = this.computeThreadAuthorLabels(attachedThreads);
    const detachedAuthorLabels = this.computeThreadAuthorLabels(detachedThreads);

    return html`
      <div class="sr-only" aria-live="polite">${this.srAnnouncement}</div>

      <div class="gutter" aria-label="HTML review discussion">
        <div class="gutter-header">
          <h3 class="gutter-title">Discussion</h3>
          <span class="status-pill">
            ${this.reconnecting
              ? 'Reconnecting…'
              : this.discussion
                ? `v${this.discussion.viewedSeq} · rev ${this.discussion.revision}`
                : ''}
          </span>
        </div>
        <p class="presence-disclosure">
          Your name is visible to collaborators while Review is open.
        </p>

        <div class="filter-bar" role="group" aria-label="Thread filters">
          <button
            type="button"
            class="filter-btn"
            aria-pressed=${this.stateFilter === 'open' ? 'true' : 'false'}
            @click=${() => void this.setStateFilter('open')}
          >
            Open
          </button>
          <button
            type="button"
            class="filter-btn"
            aria-pressed=${this.stateFilter === 'closed' ? 'true' : 'false'}
            @click=${() => void this.setStateFilter('closed')}
          >
            Closed
          </button>
          <button
            type="button"
            class="filter-btn"
            aria-pressed=${this.mineFilter ? 'true' : 'false'}
            @click=${() => void this.toggleMineFilter()}
          >
            Mine
          </button>
        </div>

        ${this.error ? html`<p class="error-msg" role="alert">${this.error}</p>` : nothing}
        ${this.notice
          ? html`<p class="notice-msg" data-selection-notice tabindex="-1">${this.notice}</p>`
          : nothing}
        ${this.renderTargetChoice()} ${this.renderLeavePrompt()} ${this.renderRecoveryBanner()}
        ${this.renderUnsavedDraft()} ${this.renderPendingSection()}
        ${this.loading
          ? html`<sl-spinner></sl-spinner>`
          : this.activeThread
            ? this.renderThreadDetail(this.activeThread)
            : this.targetScope
              ? this.renderScopedList()
              : html`
                  <p class="section-label">
                    ${`${this.stateFilter === 'closed' ? 'Closed' : 'Open'} threads (${attachedThreads.length})`}
                  </p>
                  ${attachedThreads.length === 0
                    ? html`<p class="empty">
                        ${this.stateFilter === 'closed'
                          ? 'No closed threads.'
                          : 'No attached comments on this version.'}
                        ${this.stateFilter === 'open' && canComment
                          ? this.helperReady
                            ? ' Right-click an element, select text, or click Add comment.'
                            : ' Use Add page comment to start a page-level thread.'
                          : ''}
                      </p>`
                    : repeat(
                        attachedThreads,
                        (ts) => ts.id,
                        (ts) => this.renderThreadCard(ts, attachedAuthorLabels)
                      )}
                  ${detachedThreads.length > 0
                    ? html`
                        <p class="section-label" data-section="detached">
                          Detached (${detachedThreads.length})
                        </p>
                        ${repeat(
                          detachedThreads,
                          (ts) => ts.id,
                          (ts) => this.renderThreadCard(ts, detachedAuthorLabels)
                        )}
                      `
                    : nothing}
                `}
      </div>

      <div class="toolbar" role="toolbar" aria-label="HTML review toolbar">
        ${canComment
          ? this.helperReady
            ? html`<sl-button
                size="small"
                variant=${this.armed ? 'primary' : 'default'}
                ?disabled=${this.busy}
                @click=${this.emitToggleArm}
              >
                ${this.armed ? 'Click an element…' : 'Add comment'}
              </sl-button>`
            : html`<sl-button
                size="small"
                variant="default"
                ?disabled=${this.busy}
                @click=${() => void this.composePageComment()}
              >
                Add page comment
              </sl-button>`
          : nothing}
        ${canComment && this.activeTextSelection && !this.activeTextSelection.cleared
          ? html`<sl-button
              size="small"
              variant="primary"
              ?disabled=${this.busy}
              @click=${() => {
                if (this.activeTextSelection) {
                  void this.handleTextSelectionAction(this.activeTextSelection);
                }
              }}
            >
              Comment on selection
            </sl-button>`
          : nothing}

        <div class="theme-group" role="group" aria-label="Preview theme">
          ${(['system', 'light', 'dark'] as HTMLReviewThemeChoice[]).map(
            (mode) => html`
              <button
                type="button"
                class="theme-btn"
                aria-pressed=${this.themeChoice === mode ? 'true' : 'false'}
                @click=${() => this.emitTheme(mode)}
              >
                ${mode[0].toUpperCase() + mode.slice(1)}
              </button>
            `
          )}
        </div>

        <span class="toolbar-spacer"></span>
        ${this.renderPresenceRoster()}
        ${canComment && pendingCount > 0
          ? html`<sl-button
              size="small"
              variant="primary"
              ?disabled=${this.busy}
              @click=${() => void this.submitPending()}
            >
              Submit ${pendingCount}
            </sl-button>`
          : nothing}

        <sl-button size="small" variant="default" @click=${() => void this.onCollapseClick()}
          >Close review</sl-button
        >
      </div>

      <scion-review-note-dialog
        ?mentionsEnabled=${this.mentionsEnabled}
        .agents=${this.agents}
        .members=${this.members}
      ></scion-review-note-dialog>
      <scion-review-submit-dialog></scion-review-submit-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-html-review-panel': ScionHtmlReviewPanel;
  }
}
