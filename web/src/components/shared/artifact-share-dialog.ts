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
 * The Share dialog of an artifact (experiment hub.artifacts), for its owner
 * or an admin: share links (create with a fixed lifetime, shown once;
 * revoke), people and projects (grants), and the artifact's retention.
 *
 * A share link opens the artifact in the hub's sandboxed viewer; the token
 * is shown only in the answer that created it and never again.
 *
 * With mode "retention" it is the Retention and access dialog, for a caller
 * who may change the artifact's expiry, revoke its links and remove its
 * grants but is not offered sharing here (a steward, canShare without
 * canManage; later also the custodians of ptone/scion#4531): the same
 * Retention section first, then the links with Revoke only (no lifetime
 * picker, no Create link) and the grants with Remove only (no search, no
 * Add, permissions as text; the home project's grant is shown and never
 * removable). It is kept separate from the page's entry point so other
 * callers can reuse it. Its hints follow shareAuthority: a steward is told
 * to create links and give access with the CLI, any other caller that only
 * the owner can.
 *
 * With mode "manage" it is the Manage access dialog (experiment
 * web.artifact_manage_access, ptone/scion#7107): one dialog for every
 * caller who may change access or retention, with People and access, Link
 * sharing and Retention each editable, read-only or hidden as the page's
 * capabilities decide (artifact-access-sections.ts). Every render and load
 * decision reads those section states; the two older modes are fixed
 * presets of them, so they render as before.
 */

import { LitElement, html, css, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';
import { invitedStatusTagStyles } from './styles.js';
import { live } from 'lit/directives/live.js';

import { apiFetch } from '../../client/api.js';
import {
  BOUNDED_REVIEW_CREATOR,
  linkLifetimeChoices,
  PERMISSION_LABELS,
  SELECTABLE_PERMISSIONS,
  createLink,
  createReviewRequests,
  deleteGrant,
  expiryImpact,
  extendLink,
  listGrants,
  listLinks,
  patchArtifact,
  putGrant,
  revealLink,
  reviewRequestRefusalText,
  revokeLink,
  createdLinkUrl,
} from '../../client/artifacts.js';
import type {
  Artifact,
  ArtifactGrant,
  CreateLinkResponse,
  CreateReviewRequestsResponse,
  GrantPermission,
  ReviewRequestResult,
  ShareLink,
} from '../../client/artifacts.js';
import { principalLabel, principalName, projectName } from '../../client/principal-names.js';
import {
  MODE_PRESETS,
  NO_SECTIONS,
  STEWARD_CREATE_LINK,
  needsAccessData,
  sectionStates,
} from './artifact-access-sections.js';
import type { AccessCapabilities, SectionStates } from './artifact-access-sections.js';
import { formatInstant, formatRelative } from '../../utils/time.js';
import { copyToClipboard } from '../../utils/clipboard.js';

/** Delay before the subject search runs. */
const SEARCH_DELAY_MS = 250;

/** Fewest characters the subject search runs for. */
const MIN_SEARCH_LENGTH = 2;

/** Links ending sooner than this also show how far off they are. */
const SOON_MS = 3 * 24 * 60 * 60 * 1000;

/** Tooltip explaining an invited user who has not yet signed in. */
export const INVITED_USER_TOOLTIP = 'Has not signed in yet. Access starts at first sign-in.';

/** A user or project the search offers. */
export interface ShareSubject {
  subjectKind: ArtifactGrant['subjectKind'];
  subjectRef: string;
  label: string;
  detail: string;
  /** User status when known (e.g. 'active' or 'invited'). */
  status?: string;
}

/**
 * "share": the full Share dialog; "retention": the Retention and access
 * dialog (ptone/scion#4535, mock states S5 and S6): retention, share links
 * with Revoke only, and grants with Remove only; "manage": the Manage
 * access dialog (ptone/scion#7107), its sections decided from the
 * capabilities.
 */
export type ShareDialogMode = 'share' | 'retention' | 'manage';

/** A retention choice: keep, the current expiry, or a number of days from now. */
export type RetentionChoice = 'never' | 'current' | `${number}d`;

/** The retention choices the dialog offers, besides the current expiry. */
export const RETENTION_DAYS = [1, 7, 30, 90] as const;

/** The expiry a retention choice stands for; null keeps the artifact until deleted. */
export function retentionExpiry(
  choice: RetentionChoice,
  current: string | undefined,
  now: Date
): Date | null {
  if (choice === 'never') return null;
  if (choice === 'current') return current ? new Date(current) : null;
  const days = Number(choice.slice(0, -1));
  return new Date(now.getTime() + days * 24 * 60 * 60 * 1000);
}

/** The sentence warning what an expiry change cuts, or '' when it cuts nothing. */
export function expiryWarning(linksCutShort: number, grantsRemoved: number): string {
  const parts: string[] = [];
  if (linksCutShort > 0) {
    parts.push(`${linksCutShort} ${linksCutShort === 1 ? 'link' : 'links'} will be cut short`);
  }
  if (grantsRemoved > 0) {
    parts.push(`${grantsRemoved} ${grantsRemoved === 1 ? 'grant' : 'grants'} will be removed`);
  }
  return parts.join(' and ');
}

/** Pending offer to send a review request right after a review-capable grant (ptone/scion#11304, ptone/scion#7732). */
interface ReviewOffer {
  subjectRef: string;
  label: string;
  sending: boolean;
  error: string | null;
  retryable: boolean;
}

/** Whether a grant permission allows reviewing the artifact (read < review < write < admin). */
export function allowsReview(permission: GrantPermission): boolean {
  return permission === 'review' || permission === 'write' || permission === 'admin';
}

/** The permissions the home project's grant may have (the API refuses admin and review). */
const HOME_GRANT_PERMISSIONS: readonly GrantPermission[] = ['read', 'write'];

/** Permissions a manager may give a user in Manage access. */
const MANAGE_USER_PERMISSIONS: readonly GrantPermission[] = ['read', 'review', 'write', 'admin'];

/** Permissions a steward may give a user in Manage access (never admin). */
const STEWARD_USER_PERMISSIONS: readonly GrantPermission[] = ['read', 'review', 'write'];

/** Permissions a steward may give an agent or another project (never review or admin). */
const STEWARD_NON_USER_PERMISSIONS: readonly GrantPermission[] = ['read', 'write'];

@customElement('scion-artifact-share-dialog')
export class ScionArtifactShareDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @property({ type: Object }) artifact: Artifact | null = null;
  @property({ type: Boolean, reflect: true }) open = false;
  /** The signed-in user, shown as "You". */
  @property({ type: String }) currentUserId = '';
  /** "review" limits the dialog to giving users review access. */
  @property({ type: String }) mode: ShareDialogMode = 'share';
  /**
   * In retention mode: the caller's steward clause (the GET's
   * shareAuthority, "project_owner" or "delegator"). A steward may also
   * create links and give access, from the CLI, and the hints say so; a
   * caller without one (a custodian) is told only the owner can.
   */
  @property({ type: String }) shareAuthority = '';
  /**
   * In manage mode: the caller's capability flags, from the artifact GET.
   * Without them every section is hidden.
   */
  @property({ attribute: false }) capabilities: AccessCapabilities | null = null;
  /**
   * Whether the caller is allowed to request reviews on this artifact
   * (same gate as the Request review button: review-requests experiment,
   * canPublish, and currentSeq > 0). Defaults to false (fail-closed).
   */
  @property({ type: Boolean }) canRequestReview = false;

  @state() private loading = false;
  @state() private loadError: string | null = null;
  @state() private error: string | null = null;
  @state() private links: ShareLink[] = [];
  @state() private grants: ArtifactGrant[] = [];
  @state() private crossProjectSharing = false;
  /** The link lifetimes offered: the hub's, once GET /links answers. */
  @state() private lifetimes = linkLifetimeChoices();
  @state() private maxExtendTtlHours = 30 * 24;
  @state() private ttlHours = this.lifetimes.selected;
  @state() private creating = false;
  @state() private created: CreateLinkResponse | null = null;
  @state() private copied = false;
  @state() private busyId = '';
  @state() private revealedUrls = new Map<string, string>();
  @state() private revealingId = '';
  @state() private copiedLinkId = '';
  @state() private extendingId = '';
  @state() private extendHours = 7 * 24;
  @state() private extendBusyId = '';
  @state() private extendNotice: string | null = null;
  @state() private query = '';
  @state() private suggestions: ShareSubject[] = [];
  @state() private subject: ShareSubject | null = null;
  @state() private permission: GrantPermission = 'read';
  @state() private adding = false;
  @state() private retention: RetentionChoice = 'never';
  @state() private saving = false;
  /** Display names by "user:id", "agent:id" or "project:id". */
  @state() private names = new Map<string, string>();
  /** Post-grant offer to send a review request to the person just given review-capable access. */
  @state() private reviewOffer: ReviewOffer | null = null;
  /** Polite status announcement after a review request completes from the offer. */
  @state() private reviewOfferStatus: string | null = null;

  private searchTimer: ReturnType<typeof setTimeout> | null = null;
  private searchGen = 0;
  private loadGen = 0;
  /**
   * Bumped whenever a created link is forgotten, so a link whose creation
   * answers after the dialog closed or reopened is never shown.
   */
  private createGen = 0;
  /** Bumped whenever revealed share-link URLs are forgotten so stale in-flight reveals are discarded. */
  private revealGen = 0;
  /** Bumped whenever the review-request offer is cleared or replaced. */
  private reviewOfferGen = 0;

  static override styles = [
    invitedStatusTagStyles,
    css`
      ${keyboardSafeDialogStyles}

      sl-dialog::part(panel) {
        width: min(640px, 95vw);
      }
      section + section {
        border-top: 1px solid var(--scion-border, #e2e8f0);
        margin-top: 1rem;
        padding-top: 1rem;
      }
      h3 {
        display: flex;
        align-items: center;
        gap: 0.4rem;
        margin: 0 0 0.25rem;
        font-size: 0.875rem;
      }
      .hint {
        margin: 0 0 0.6rem;
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
      }
      .hint sl-icon {
        vertical-align: -0.125em;
      }
      .row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        margin-bottom: 0.6rem;
      }
      .row label {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
      }
      .row .grow {
        flex: 1;
        min-width: 0;
      }
      table {
        width: 100%;
        border-collapse: collapse;
        font-size: 0.8125rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: calc(var(--scion-radius) * 0.75);
      }
      th {
        text-align: left;
        font-size: 0.6875rem;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--sl-color-neutral-600);
        padding: 0.4rem 0.6rem;
        background: var(--scion-bg-subtle, #f8fafc);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }
      td {
        padding: 0.4rem 0.6rem;
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }
      tr:last-child td {
        border-bottom: none;
      }
      td.action {
        text-align: right;
        white-space: nowrap;
      }
      .link-actions {
        display: inline-flex;
        gap: 0.35rem;
        align-items: center;
        justify-content: flex-end;
        flex-wrap: wrap;
      }
      tr.link-detail-row td {
        padding-top: 0.25rem;
        padding-bottom: 0.6rem;
        background: var(--scion-bg-subtle, #f8fafc);
      }
      .link-reveal-box {
        display: flex;
        gap: 0.5rem;
        align-items: center;
      }
      .link-reveal-box sl-input {
        flex: 1;
      }
      .link-reveal-box sl-input::part(input) {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
      }
      .link-extend-box {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem;
        align-items: center;
      }
      .link-extend-max {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }
      .link-notice {
        font-size: 0.75rem;
      }
      .muted {
        color: var(--scion-text-muted, #64748b);
      }
      .empty {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
        margin: 0.25rem 0;
      }
      .created {
        margin-bottom: 0.6rem;
      }
      .created .url {
        display: flex;
        gap: 0.5rem;
        margin: 0.4rem 0;
      }
      .created .url sl-input {
        flex: 1;
      }
      .created .url sl-input::part(input) {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
      }
      .picker {
        position: relative;
      }
      .suggestions {
        position: absolute;
        z-index: 10;
        left: 0;
        right: 0;
        top: 100%;
        margin: 0.125rem 0 0;
        padding: 0.25rem 0;
        list-style: none;
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: calc(var(--scion-radius) * 0.75);
        box-shadow: var(--sl-shadow-medium);
        max-height: 14rem;
        overflow-y: auto;
      }
      .suggestions button {
        display: flex;
        width: 100%;
        gap: 0.5rem;
        align-items: center;
        padding: 0.35rem 0.6rem;
        border: none;
        background: none;
        font: inherit;
        font-size: 0.8125rem;
        text-align: left;
        cursor: pointer;
      }
      .suggestions button:hover,
      .suggestions button:focus-visible {
        background: var(--scion-bg-subtle, #f1f5f9);
      }
      .grant {
        display: flex;
        align-items: center;
        gap: 0.6rem;
        padding: 0.45rem 0;
        border-top: 1px solid var(--scion-border, #e2e8f0);
        font-size: 0.875rem;
      }
      .grant .who {
        flex: 1;
        min-width: 0;
      }
      .grant .who small {
        display: block;
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }
      .grant > sl-icon {
        color: var(--sl-color-neutral-500);
      }
      sl-alert {
        margin-bottom: 0.6rem;
      }
      .sr-only {
        position: absolute;
        width: 1px;
        height: 1px;
        overflow: hidden;
        clip: rect(0 0 0 0);
        white-space: nowrap;
      }
      .authority {
        margin: 0 0 1rem;
        padding: 0.6rem 0.75rem;
        font-size: 0.8125rem;
        background: var(--scion-bg-subtle, #f8fafc);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: calc(var(--scion-radius) * 0.75);
      }
      .expires {
        margin: 0 0 0.25rem;
        font-size: 0.875rem;
      }
      .footer {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
      }
      .review-offer-actions {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem;
        margin-top: 0.5rem;
      }
    `,
  ];

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (this.searchTimer) clearTimeout(this.searchTimer);
    this.forgetCreated();
    this.forgetRevealed();
    this.forgetReviewOffer();
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('open')) return;
    if (changed.has('artifact')) {
      const prev = changed.get('artifact') as Artifact | null | undefined;
      if (prev?.id !== this.artifact?.id) {
        this.forgetRevealed();
      }
    }
    if (!this.reviewOffer) return;
    if (changed.has('canRequestReview') && !this.canRequestReview) {
      this.forgetReviewOffer();
    } else if (changed.has('artifact')) {
      const prev = changed.get('artifact') as Artifact | null | undefined;
      if (
        prev?.id !== this.artifact?.id ||
        (prev?.currentSeq ?? 0) !== (this.artifact?.currentSeq ?? 0)
      ) {
        this.forgetReviewOffer();
      }
    }
  }

  override updated(changed: Map<string, unknown>): void {
    if (!changed.has('open')) return;
    if (this.open) {
      this.reset();
      this.resolveAuthorityNames();
      if (!needsAccessData(this.states)) return;
      void this.load();
    } else {
      // A created or revealed link stays neither in memory nor in the hidden
      // dialog once it closes.
      this.forgetCreated();
      this.forgetRevealed();
      this.forgetReviewOffer();
    }
  }

  /** Each section's state: the mode's preset, or in manage mode from the capabilities. */
  private get states(): SectionStates {
    if (this.mode !== 'manage') return MODE_PRESETS[this.mode];
    if (!this.capabilities) return NO_SECTIONS;
    return sectionStates(this.capabilities, { stewardCreateLink: STEWARD_CREATE_LINK });
  }

  /** Whether the caller may grant admin ("Can manage") on this artifact. */
  private get canGrantAdmin(): boolean {
    return this.states.people === 'edit';
  }

  /** Permission choices offered in the Add row for the current caller and picked subject. */
  private addPermissionOptions(): readonly GrantPermission[] {
    if (this.mode !== 'manage') return SELECTABLE_PERMISSIONS;
    if (this.subject?.subjectKind === 'scope') {
      return this.canGrantAdmin ? SELECTABLE_PERMISSIONS : STEWARD_NON_USER_PERMISSIONS;
    }
    return this.canGrantAdmin ? MANAGE_USER_PERMISSIONS : STEWARD_USER_PERMISSIONS;
  }

  /** Permission choices offered on an existing non-home grant row. */
  private grantPermissionOptions(g: ArtifactGrant): readonly GrantPermission[] {
    if (this.mode !== 'manage') return SELECTABLE_PERMISSIONS;
    const isUser = g.subjectKind === 'principal' && splitPrincipal(g.subjectRef)[0] === 'user';
    if (isUser) {
      return this.canGrantAdmin ? MANAGE_USER_PERMISSIONS : STEWARD_USER_PERMISSIONS;
    }
    return this.canGrantAdmin ? SELECTABLE_PERMISSIONS : STEWARD_NON_USER_PERMISSIONS;
  }

  /** The caller's steward clause: the capabilities' in manage mode, the property otherwise. */
  private get authority(): string {
    return this.mode === 'manage' ? (this.capabilities?.shareAuthority ?? '') : this.shareAuthority;
  }

  private forgetCreated(): void {
    this.createGen++;
    this.created = null;
    this.copied = false;
  }

  private forgetRevealed(): void {
    this.revealGen++;
    this.revealedUrls = new Map();
    this.revealingId = '';
    this.copiedLinkId = '';
    this.extendingId = '';
    this.extendBusyId = '';
    this.extendNotice = null;
  }

  private forgetReviewOffer(): void {
    this.reviewOfferGen++;
    this.reviewOffer = null;
    this.reviewOfferStatus = null;
  }

  private reset(): void {
    this.error = null;
    this.forgetCreated();
    this.forgetRevealed();
    this.forgetReviewOffer();
    this.lifetimes = linkLifetimeChoices();
    this.maxExtendTtlHours = 30 * 24;
    this.ttlHours = this.lifetimes.selected;
    this.query = '';
    this.suggestions = [];
    this.subject = null;
    this.permission = 'read';
    this.retention = this.artifact?.expiresAt ? 'current' : 'never';
    if (!needsAccessData(this.states)) {
      // Review mode reads no grants or links; drop any a previous Share
      // session left, so neither the search filter nor the page uses them.
      this.loadGen++;
      this.loading = false;
      this.loadError = null;
      this.links = [];
      this.grants = [];
      this.crossProjectSharing = false;
    }
  }

  /** Loads the links and grants; quiet keeps the sections shown meanwhile. */
  private async load(quiet = false): Promise<void> {
    const a = this.artifact;
    if (!a || !needsAccessData(this.states)) return;
    const gen = ++this.loadGen;
    if (!quiet) this.loading = true;
    this.loadError = null;
    try {
      const [links, grants] = await Promise.all([listLinks(a.id), listGrants(a.id)]);
      if (gen !== this.loadGen) return;
      this.links = links.links;
      this.lifetimes = linkLifetimeChoices(links.defaultTtlHours, links.maxTtlHours);
      this.maxExtendTtlHours = Math.min(links.maxExtendTtlHours ?? 30 * 24, 30 * 24);
      this.ttlHours = this.lifetimes.selected;
      this.grants = grants.grants;
      this.crossProjectSharing = grants.crossProjectSharing;
      this.resolveNames();
    } catch (err) {
      if (gen !== this.loadGen) return;
      this.loadError = err instanceof Error ? err.message : 'Could not load sharing settings';
    } finally {
      if (gen === this.loadGen) this.loading = false;
    }
  }

  private resolveNames(): void {
    const want: Array<[string, Promise<string>]> = [];
    const add = (key: string, lookup: () => Promise<string>): void => {
      if (!this.names.has(key)) want.push([key, lookup()]);
    };
    for (const l of this.links) {
      const [kind, ref] = splitPrincipal(l.createdBy ?? '');
      if (kind) add(`${kind}:${ref}`, () => principalName(kind, ref));
    }
    for (const g of this.grants) {
      if (g.subjectKind === 'scope') {
        add(`project:${g.subjectRef}`, () => projectName(g.subjectRef));
      } else {
        const [kind, ref] = splitPrincipal(g.subjectRef);
        if (kind) add(`${kind}:${ref}`, () => principalName(kind, ref));
      }
    }
    const a = this.artifact;
    if (
      a?.ownerKind === 'agent' &&
      a.ownerRef &&
      this.grants.some(
        (g) => g.createdBy === BOUNDED_REVIEW_CREATOR && !this.boundedGrantPredatesTransfer(g, a)
      )
    ) {
      add(`agent:${a.ownerRef}`, () => principalName('agent', a.ownerRef));
    }
    for (const [key, p] of want) {
      void p.then((name) => {
        if (name && this.isConnected) this.names = new Map(this.names).set(key, name);
      });
    }
  }

  private close(): void {
    this.forgetCreated();
    this.forgetRevealed();
    this.forgetReviewOffer();
    this.dispatchEvent(new CustomEvent('artifact-share-closed', { bubbles: true, composed: true }));
  }

  private fail(err: unknown, fallback: string): void {
    this.error = err instanceof Error ? err.message : fallback;
  }

  // ── Share links ─────────────────────────────────────────────

  private async create(): Promise<void> {
    const a = this.artifact;
    if (!a || this.creating) return;
    this.creating = true;
    this.error = null;
    this.copied = false;
    const gen = this.createGen;
    try {
      const created = await createLink(a.id, this.ttlHours);
      // Closed (or closed and reopened) meanwhile: the link is not shown.
      // It is listed, and revocable, the next time the dialog opens.
      if (gen !== this.createGen || !this.open) return;
      this.created = created;
      this.links = [created.link, ...this.links.filter((l) => l.id !== created.link.id)];
      this.resolveNames();
    } catch (err) {
      this.fail(err, 'Could not create the link');
    } finally {
      this.creating = false;
    }
  }

  private async copyCreated(): Promise<void> {
    if (!this.created) return;
    if (await copyToClipboard(createdLinkUrl(this.created, window.location.origin))) {
      this.copied = true;
    } else {
      this.error = 'Could not copy. Select the link and copy it yourself.';
    }
  }

  private async revoke(link: ShareLink): Promise<void> {
    const a = this.artifact;
    if (!a || this.busyId) return;
    this.busyId = link.id;
    this.error = null;
    try {
      await revokeLink(a.id, link.id);
      this.links = this.links.filter((l) => l.id !== link.id);
      if (this.created?.link.id === link.id) this.created = null;
      if (this.revealedUrls.has(link.id)) {
        const next = new Map(this.revealedUrls);
        next.delete(link.id);
        this.revealedUrls = next;
      }
      if (this.extendingId === link.id) this.extendingId = '';
    } catch (err) {
      this.fail(err, 'Could not revoke the link');
    } finally {
      this.busyId = '';
    }
  }

  private async toggleRevealLink(link: ShareLink): Promise<void> {
    const a = this.artifact;
    if (!a || this.revealingId) return;
    if (this.revealedUrls.has(link.id)) {
      const next = new Map(this.revealedUrls);
      next.delete(link.id);
      this.revealedUrls = next;
      return;
    }
    this.revealingId = link.id;
    this.error = null;
    const gen = this.revealGen;
    try {
      const resp = await revealLink(a.id, link.id);
      if (gen !== this.revealGen || !this.open || this.artifact?.id !== a.id) return;
      const url = createdLinkUrl(resp, window.location.origin);
      this.revealedUrls = new Map(this.revealedUrls).set(link.id, url);
    } catch (err) {
      if (gen === this.revealGen) this.fail(err, 'Could not reveal the link');
    } finally {
      if (gen === this.revealGen) this.revealingId = '';
    }
  }

  private async copyExistingLink(link: ShareLink): Promise<void> {
    const a = this.artifact;
    if (!a || this.revealingId) return;
    this.revealingId = link.id;
    this.error = null;
    const gen = this.revealGen;
    try {
      const resp = await revealLink(a.id, link.id);
      if (gen !== this.revealGen || !this.open || this.artifact?.id !== a.id) return;
      const url = createdLinkUrl(resp, window.location.origin);
      if (await copyToClipboard(url)) {
        this.copiedLinkId = link.id;
      } else {
        this.revealedUrls = new Map(this.revealedUrls).set(link.id, url);
        this.error = 'Could not copy. Select the link and copy it yourself.';
      }
    } catch (err) {
      if (gen === this.revealGen) this.fail(err, 'Could not copy the link');
    } finally {
      if (gen === this.revealGen) this.revealingId = '';
    }
  }

  private openExtend(link: ShareLink): void {
    if (this.extendingId === link.id) {
      this.extendingId = '';
      return;
    }
    const choices = linkLifetimeChoices(this.lifetimes.selected, this.maxExtendTtlHours);
    this.extendHours = choices.selected;
    this.extendingId = link.id;
    this.extendNotice = null;
    this.error = null;
  }

  private async confirmExtend(link: ShareLink): Promise<void> {
    const a = this.artifact;
    if (!a || this.extendBusyId) return;
    this.extendBusyId = link.id;
    this.error = null;
    this.extendNotice = null;
    try {
      const resp = await extendLink(a.id, link.id, this.extendHours);
      if (!this.open || this.artifact?.id !== a.id) return;
      this.links = this.links.map((l) => (l.id === link.id ? resp.link : l));
      this.extendingId = '';
      if (resp.clampedToArtifactExpiry) {
        this.extendNotice = `Link extended to ${formatInstant(resp.link.expiresAt)} (artifact expiry).`;
      }
    } catch (err) {
      this.fail(err, 'Could not extend the link');
    } finally {
      this.extendBusyId = '';
    }
  }

  // ── People and projects ─────────────────────────────────────

  private onQuery(e: Event): void {
    this.query = (e.target as HTMLInputElement).value;
    this.subject = null;
    if (this.searchTimer) clearTimeout(this.searchTimer);
    const q = this.query.trim();
    if (q.length < MIN_SEARCH_LENGTH) {
      this.searchGen++;
      this.suggestions = [];
      return;
    }
    this.searchTimer = setTimeout(() => void this.search(q), SEARCH_DELAY_MS);
  }

  private async search(q: string): Promise<void> {
    const gen = ++this.searchGen;
    const users = searchUsers(q);
    const projects = this.crossProjectSharing ? searchProjects(q) : Promise.resolve([]);
    const [u, p] = await Promise.all([users, projects]);
    if (gen !== this.searchGen) return;
    const taken = new Set(this.grants.map((g) => `${g.subjectKind}:${g.subjectRef}`));
    this.suggestions = [...u, ...p].filter((s) => !taken.has(`${s.subjectKind}:${s.subjectRef}`));
  }

  private pick(s: ShareSubject): void {
    this.subject = s;
    this.query = s.label;
    this.suggestions = [];
    if (!this.addPermissionOptions().includes(this.permission)) {
      this.permission = 'read';
    }
  }

  private async add(): Promise<void> {
    const a = this.artifact;
    const s = this.subject;
    if (!a || !s || this.adding) return;
    this.adding = true;
    this.error = null;
    try {
      const g = await putGrant(a.id, s.subjectKind, s.subjectRef, this.permission);
      this.grants = [...this.grants.filter((x) => x.id !== g.id), g];
      const key = s.subjectKind === 'scope' ? `project:${s.subjectRef}` : s.subjectRef;
      this.names = new Map(this.names).set(key, s.label);
      const grantedPermission = this.permission;
      this.subject = null;
      this.query = '';
      this.maybeOfferReviewRequest(s, grantedPermission);
    } catch (err) {
      this.fail(err, 'Could not share');
    } finally {
      this.adding = false;
    }
  }

  private canOfferReviewRequest(
    subjectKind: ArtifactGrant['subjectKind'],
    subjectRef: string,
    permission: GrantPermission
  ): boolean {
    if (!this.canRequestReview) return false;
    if ((this.artifact?.currentSeq ?? 0) <= 0) return false;
    if (!allowsReview(permission)) return false;
    if (subjectKind !== 'principal' || splitPrincipal(subjectRef)[0] !== 'user') return false;
    if (this.currentUserId && subjectRef === `user:${this.currentUserId}`) return false;
    return true;
  }

  private focusAfterUpdate(gen: number, selector: string): void {
    void this.updateComplete.then(() => {
      if (gen !== this.reviewOfferGen || !this.open) return;
      this.shadowRoot?.querySelector<HTMLElement>(selector)?.focus();
    });
  }

  private maybeOfferReviewRequest(s: ShareSubject, permission: GrantPermission): void {
    this.forgetReviewOffer();
    if (!this.canOfferReviewRequest(s.subjectKind, s.subjectRef, permission)) return;
    const gen = this.reviewOfferGen;
    this.reviewOffer = {
      subjectRef: s.subjectRef,
      label: s.label,
      sending: false,
      error: null,
      retryable: true,
    };
    this.focusAfterUpdate(gen, '.review-offer-send');
  }

  private dismissReviewOffer(): void {
    const gen = ++this.reviewOfferGen;
    this.reviewOffer = null;
    this.focusAfterUpdate(gen, '.picker sl-input');
  }

  private async sendReviewRequest(): Promise<void> {
    const a = this.artifact;
    const offer = this.reviewOffer;
    if (!a || !offer || offer.sending || !offer.retryable) return;
    const gen = this.reviewOfferGen;
    this.reviewOffer = { ...offer, sending: true, error: null };
    try {
      const res = await createReviewRequests(a.id, { reviewers: [offer.subjectRef] });
      if (gen !== this.reviewOfferGen || !this.open) return;
      const r: ReviewRequestResult | undefined =
        res.requests.find((x) => x.reviewer === offer.subjectRef) ?? res.requests[0];
      if (r?.outcome === 'refused') {
        this.reviewOffer = {
          ...offer,
          sending: false,
          error: reviewRequestRefusalText(r.code),
          retryable: r.code === 'unavailable',
        };
        this.focusAfterUpdate(gen, '.review-offer-actions sl-button');
        return;
      }
      this.dispatchEvent(
        new CustomEvent<CreateReviewRequestsResponse>('artifact-review-requested', {
          detail: res,
          bubbles: true,
          composed: true,
        })
      );
      this.reviewOffer = null;
      if (r?.outcome === 'unchanged') {
        this.reviewOfferStatus = `A review request is already open for ${offer.label}.`;
      } else if (r?.outcome === 'reminded') {
        this.reviewOfferStatus = r.notifySkipped
          ? `Reminder recorded for ${offer.label} (notification skipped).`
          : `Reminder sent to ${offer.label}.`;
      } else if (r?.notifySkipped) {
        this.reviewOfferStatus = `Review request created for ${offer.label} (notification skipped).`;
      } else {
        this.reviewOfferStatus = `Review request sent to ${offer.label}.`;
      }
      this.focusAfterUpdate(gen, '.picker sl-input');
    } catch (err) {
      if (gen !== this.reviewOfferGen || !this.open) return;
      this.reviewOffer = {
        ...offer,
        sending: false,
        error: err instanceof Error ? err.message : 'Could not send the review request',
        retryable: true,
      };
      this.focusAfterUpdate(gen, '.review-offer-actions sl-button');
    }
  }

  private async changePermission(g: ArtifactGrant, permission: GrantPermission): Promise<void> {
    const a = this.artifact;
    if (!a || permission === g.permission || this.busyId) return;
    this.busyId = g.id;
    this.error = null;
    try {
      const updated = await putGrant(a.id, g.subjectKind, g.subjectRef, permission);
      this.grants = this.grants.map((x) => (x.id === g.id ? updated : x));
      if (this.canOfferReviewRequest(g.subjectKind, g.subjectRef, permission)) {
        const [kind, ref] = splitPrincipal(g.subjectRef);
        const label = kind ? this.label(kind, ref) : g.subjectRef;
        this.maybeOfferReviewRequest(
          { subjectKind: g.subjectKind, subjectRef: g.subjectRef, label, detail: '' },
          permission
        );
      } else if (g.subjectKind === 'principal' && this.reviewOffer?.subjectRef === g.subjectRef) {
        this.forgetReviewOffer();
      }
    } catch (err) {
      this.fail(err, 'Could not change the permission');
      // live() puts the select back to the stored permission.
      this.requestUpdate();
    } finally {
      this.busyId = '';
    }
  }

  private async removeGrant(g: ArtifactGrant): Promise<void> {
    const a = this.artifact;
    if (!a || this.busyId) return;
    this.busyId = g.id;
    this.error = null;
    try {
      await deleteGrant(a.id, g.id);
      this.grants = this.grants.filter((x) => x.id !== g.id);
      if (g.subjectKind === 'principal' && this.reviewOffer?.subjectRef === g.subjectRef) {
        this.forgetReviewOffer();
      }
    } catch (err) {
      this.fail(err, 'Could not remove access');
    } finally {
      this.busyId = '';
    }
  }

  // ── Retention ───────────────────────────────────────────────

  private get initialRetention(): RetentionChoice {
    return this.artifact?.expiresAt ? 'current' : 'never';
  }

  private get retentionChanged(): boolean {
    return this.retention !== this.initialRetention;
  }

  private async saveRetention(): Promise<void> {
    const a = this.artifact;
    if (!a || this.saving) return;
    const expiry = retentionExpiry(this.retention, a.expiresAt, new Date());
    this.saving = true;
    this.error = null;
    try {
      const res = await patchArtifact(a.id, { expiresAt: expiry ? expiry.toISOString() : null });
      this.artifact = res.artifact;
      this.retention = this.initialRetention;
      this.dispatchEvent(
        new CustomEvent<Artifact>('artifact-changed', {
          detail: res.artifact,
          bubbles: true,
          composed: true,
        })
      );
    } catch (err) {
      this.fail(err, 'Could not change the expiry');
    } finally {
      this.saving = false;
    }
  }

  // ── Rendering ───────────────────────────────────────────────

  private label(kind: string, ref: string): string {
    return principalLabel(kind, ref, this.names.get(`${kind}:${ref}`) ?? '', this.currentUserId);
  }

  private renderLinks(a: Artifact): TemplateResult {
    const st = this.states.links;
    const manage = this.mode === 'manage';
    let hint: TemplateResult | typeof nothing;
    if (st === 'revoke-only') {
      hint = html`<p class="hint">${this.retentionLinksHint()}</p>`;
    } else if (manage) {
      hint = nothing;
    } else {
      hint = html`<p class="hint">
        Anyone with a link can view the current version without signing in. Links always expire.
        ${a.expiresAt
          ? html`<br /><sl-icon name="clock"></sl-icon> This artifact expires
              ${formatInstant(a.expiresAt)}.`
          : nothing}
      </p>`;
    }
    return html`
      <section aria-labelledby="links-heading">
        <h3 id="links-heading">
          <sl-icon name="link-45deg"></sl-icon>${manage ? 'Link sharing' : 'Share links'}
        </h3>
        ${manage ? this.renderLinkSummary() : nothing} ${hint}
        ${st === 'edit' ? this.renderCreateRow() : nothing}
        ${this.extendNotice
          ? html`<sl-alert class="clamped" variant="primary" open>
              <sl-icon slot="icon" name="clock"></sl-icon>
              ${this.extendNotice}
            </sl-alert>`
          : nothing}
        ${this.links.length === 0
          ? html`<p class="empty">No active links.</p>`
          : html`
              <table>
                <thead>
                  <tr>
                    <th>Created by</th>
                    <th>Created</th>
                    <th>Expires</th>
                    <th><span class="sr-only">Actions</span></th>
                  </tr>
                </thead>
                <tbody>
                  ${this.links.map((l) => this.renderLink(l, a))}
                </tbody>
              </table>
            `}
      </section>
    `;
  }

  /** Manage mode's summary of who a link reaches and the active links. */
  private renderLinkSummary(): TemplateResult {
    const n = this.links.length;
    // The latest expiry, kept as a number and seeded from the first link.
    // A later link replaces it when it is strictly later, or when the kept
    // expiry is empty. An unparsable expiry (NaN) never compares later, so
    // it never replaces a valid one, and a non-empty unparsable first one
    // stays.
    let latest = this.links[0]?.expiresAt ?? '';
    let latestMs = Date.parse(latest);
    for (const l of this.links.slice(1)) {
      const ms = Date.parse(l.expiresAt);
      if (!latest || ms > latestMs) {
        latest = l.expiresAt;
        latestMs = ms;
      }
    }
    return html`<p class="hint summary">
      <strong>Anyone with the link</strong> can view the current version without signing in. Links
      always expire.
      ${n === 0
        ? html`No active links.`
        : html`<strong>${n} active ${n === 1 ? 'link' : 'links'}</strong>; the latest expires
            ${formatInstant(latest)}.`}
    </p>`;
  }

  /** The lifetime picker and Create link, with the link just created. */
  private renderCreateRow(): TemplateResult {
    return html`
      <div class="row">
        <label for="ttl">Expires in</label>
        <sl-select
          id="ttl"
          size="small"
          .value=${live(String(this.ttlHours))}
          @sl-change=${(e: Event): void => {
            this.ttlHours = Number((e.target as HTMLInputElement).value);
          }}
        >
          ${this.lifetimes.options.map(
            (l) => html`<sl-option value=${String(l.hours)}>${l.label}</sl-option>`
          )}
        </sl-select>
        <sl-button
          size="small"
          variant="primary"
          ?loading=${this.creating}
          @click=${(): void => void this.create()}
        >
          <sl-icon slot="prefix" name="link-45deg"></sl-icon>
          Create link
        </sl-button>
      </div>
      ${this.renderCreated()}
    `;
  }

  private renderCreated(): TemplateResult | typeof nothing {
    const c = this.created;
    if (!c) return nothing;
    const url = createdLinkUrl(c, window.location.origin);
    // Copy follows the approved Share mock: the success alert says the link
    // is shown once and until when it works; when the artifact's expiry cut
    // the link short, the alert keeps only the shown-once line and a
    // separate notice gives the end (mock states 1b and 1d).
    const until = formatInstant(c.link.expiresAt);
    return html`
      <sl-alert class="created" variant="success" open>
        <sl-icon slot="icon" name="check-circle-fill"></sl-icon>
        <strong>Link created.</strong>
        <div class="url">
          <sl-input
            size="small"
            readonly
            aria-label="Share link"
            .value=${url}
            @focus=${(e: Event): void => (e.target as HTMLInputElement).select?.()}
          ></sl-input>
          <sl-button size="small" @click=${(): void => void this.copyCreated()}>
            <sl-icon slot="prefix" name="clipboard"></sl-icon>
            ${this.copied ? 'Copied' : 'Copy'}
          </sl-button>
        </div>
        <div class="once">
          <sl-icon name=${c.link.retrievable ? 'info-circle' : 'exclamation-triangle'}></sl-icon>
          ${c.link.retrievable
            ? c.clampedToArtifactExpiry
              ? 'Anyone with it can view this artifact until you revoke it. You can copy or extend this link below while it is active.'
              : `Anyone with it can view this artifact until ${until} or until you revoke it. You can copy or extend this link below while it is active.`
            : c.clampedToArtifactExpiry
              ? 'Copy it now: the link is shown only once.'
              : `Copy it now: the link is shown only once. Anyone with it can view this artifact until ${until} or until you revoke it.`}
        </div>
      </sl-alert>
      ${c.clampedToArtifactExpiry
        ? html`<sl-alert class="clamped" variant="primary" open>
            <sl-icon slot="icon" name="clock"></sl-icon>
            The link ends <strong>${until}</strong>, when the artifact expires.
          </sl-alert>`
        : nothing}
    `;
  }

  private renderLink(l: ShareLink, a: Artifact): TemplateResult {
    const [kind, ref] = splitPrincipal(l.createdBy ?? '');
    const end = new Date(l.expiresAt).getTime();
    const soon = end - Date.now() < SOON_MS;
    const atArtifactExpiry = !!a.expiresAt && new Date(a.expiresAt).getTime() === end;
    const revealedUrl = this.revealedUrls.get(l.id);
    const showExtend = this.extendingId === l.id;
    const preChangeNotice = l.retrievable === false;
    const canReveal = Boolean(l.retrievable && l.canReveal);
    const canExtend = Boolean(l.canExtend && !atArtifactExpiry);
    const extendChoices = linkLifetimeChoices(this.lifetimes.selected, this.maxExtendTtlHours);
    const maxExtendMs = Date.now() + this.maxExtendTtlHours * 3600 * 1000;
    const artExpiryMs = a.expiresAt ? new Date(a.expiresAt).getTime() : Number.POSITIVE_INFINITY;
    const clampedByArtifact = artExpiryMs < maxExtendMs;
    const maxAllowedIso = new Date(Math.min(maxExtendMs, artExpiryMs)).toISOString();

    return html`
      <tr>
        <td>${kind ? this.label(kind, ref) : html`<span class="muted">—</span>`}</td>
        <td>${formatInstant(l.createdAt)}</td>
        <td>
          ${formatInstant(l.expiresAt)}
          ${atArtifactExpiry
            ? html`<span class="muted">(artifact expiry)</span>`
            : soon
              ? html`<span class="muted">(${formatRelative(l.expiresAt)})</span>`
              : nothing}
          ${preChangeNotice
            ? html`<div class="link-notice muted">
                Created before re-copy was available — create a new link to share.
              </div>`
            : nothing}
        </td>
        <td class="action">
          <div class="link-actions">
            ${canReveal
              ? html`
                  <sl-button
                    class="link-copy-btn"
                    size="small"
                    ?loading=${this.revealingId === l.id}
                    ?disabled=${!!this.revealingId && this.revealingId !== l.id}
                    @click=${(): void => void this.copyExistingLink(l)}
                  >
                    <sl-icon slot="prefix" name="clipboard"></sl-icon>
                    ${this.copiedLinkId === l.id ? 'Copied' : 'Copy'}
                  </sl-button>
                  <sl-button
                    class="link-reveal-btn"
                    size="small"
                    ?loading=${this.revealingId === l.id}
                    ?disabled=${!!this.revealingId && this.revealingId !== l.id}
                    @click=${(): void => void this.toggleRevealLink(l)}
                  >
                    <sl-icon slot="prefix" name=${revealedUrl ? 'eye-slash' : 'eye'}></sl-icon>
                    ${revealedUrl ? 'Hide' : 'Show'}
                  </sl-button>
                `
              : nothing}
            ${canExtend
              ? html`
                  <sl-button
                    class="link-extend-btn"
                    size="small"
                    ?disabled=${!!this.extendBusyId}
                    @click=${(): void => this.openExtend(l)}
                  >
                    <sl-icon slot="prefix" name="clock-history"></sl-icon>
                    Extend
                  </sl-button>
                `
              : nothing}
            <sl-button
              size="small"
              variant="danger"
              outline
              ?loading=${this.busyId === l.id}
              ?disabled=${!!this.busyId && this.busyId !== l.id}
              @click=${(): void => void this.revoke(l)}
            >
              <sl-icon slot="prefix" name="trash"></sl-icon>
              Revoke
            </sl-button>
          </div>
        </td>
      </tr>
      ${revealedUrl
        ? html`
            <tr class="link-detail-row">
              <td colspan="4">
                <div class="link-reveal-box">
                  <sl-input
                    class="revealed-link-input"
                    size="small"
                    readonly
                    label="Share link"
                    .value=${revealedUrl}
                    @focus=${(e: Event): void => (e.target as HTMLInputElement).select?.()}
                  ></sl-input>
                </div>
              </td>
            </tr>
          `
        : nothing}
      ${showExtend
        ? html`
            <tr class="link-detail-row">
              <td colspan="4">
                <div class="link-extend-box">
                  <sl-select
                    class="extend-ttl-select"
                    size="small"
                    label="Extend lifetime"
                    .value=${live(String(this.extendHours))}
                    @sl-change=${(e: Event): void => {
                      this.extendHours = Number((e.target as HTMLInputElement).value);
                    }}
                  >
                    ${extendChoices.options.map(
                      (opt) => html`<sl-option value=${String(opt.hours)}>${opt.label}</sl-option>`
                    )}
                  </sl-select>
                  <sl-button
                    class="extend-confirm-btn"
                    size="small"
                    variant="primary"
                    ?loading=${this.extendBusyId === l.id}
                    @click=${(): void => void this.confirmExtend(l)}
                  >
                    Confirm
                  </sl-button>
                  <sl-button
                    class="extend-cancel-btn"
                    size="small"
                    ?disabled=${this.extendBusyId === l.id}
                    @click=${(): void => {
                      this.extendingId = '';
                    }}
                  >
                    Cancel
                  </sl-button>
                  <span class="link-extend-max">
                    Up to
                    ${formatInstant(maxAllowedIso)}${clampedByArtifact ? ' (artifact expiry)' : ''}
                  </span>
                </div>
              </td>
            </tr>
          `
        : nothing}
    `;
  }

  private renderReviewOffer(): TemplateResult | typeof nothing {
    const offer = this.reviewOffer;
    if (offer) {
      if (offer.error) {
        return html`
          <sl-alert class="review-offer" variant="danger" open role="alert">
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            <div>
              Access was granted to <strong>${offer.label}</strong>, but the review request could
              not be sent: ${offer.error}
            </div>
            <div class="review-offer-actions">
              ${offer.retryable
                ? html`
                    <sl-button
                      class="review-offer-send"
                      size="small"
                      variant="primary"
                      ?loading=${offer.sending}
                      ?disabled=${offer.sending}
                      @click=${(): void => void this.sendReviewRequest()}
                      >Retry</sl-button
                    >
                    <sl-button
                      size="small"
                      ?disabled=${offer.sending}
                      @click=${(): void => this.dismissReviewOffer()}
                      >Just share access</sl-button
                    >
                  `
                : html`
                    <sl-button size="small" @click=${(): void => this.dismissReviewOffer()}
                      >Dismiss</sl-button
                    >
                  `}
            </div>
          </sl-alert>
        `;
      }
      return html`
        <sl-alert class="review-offer" variant="primary" open role="status">
          <sl-icon slot="icon" name="info-circle"></sl-icon>
          <div>
            Send a review request to <strong>${offer.label}</strong> so this artifact appears in
            their inbox?
          </div>
          <div class="review-offer-actions">
            <sl-button
              class="review-offer-send"
              size="small"
              variant="primary"
              ?loading=${offer.sending}
              ?disabled=${offer.sending}
              @click=${(): void => void this.sendReviewRequest()}
            >
              <sl-icon slot="prefix" name="send"></sl-icon>
              Send review request
            </sl-button>
            <sl-button
              size="small"
              ?disabled=${offer.sending}
              @click=${(): void => this.dismissReviewOffer()}
              >Just share access</sl-button
            >
          </div>
        </sl-alert>
      `;
    }
    if (this.reviewOfferStatus) {
      return html`
        <sl-alert class="review-offer-status" variant="success" open role="status">
          <sl-icon slot="icon" name="check-circle-fill"></sl-icon>
          ${this.reviewOfferStatus}
        </sl-alert>
      `;
    }
    return nothing;
  }

  private renderPeople(heading = 'People and projects'): TemplateResult {
    return html`
      <section aria-labelledby="people-heading">
        <h3 id="people-heading"><sl-icon name="people"></sl-icon>${heading}</h3>
        ${this.renderReviewOffer()}
        <div class="row">
          <div class="picker grow">
            <sl-input
              size="small"
              placeholder=${this.crossProjectSharing ? 'User or project' : 'User'}
              aria-label=${this.crossProjectSharing ? 'User or project' : 'User'}
              autocomplete="off"
              .value=${this.query}
              @sl-input=${(e: Event): void => this.onQuery(e)}
            ></sl-input>
            ${this.suggestions.length > 0
              ? html`<ul class="suggestions" role="listbox">
                  ${this.suggestions.map(
                    (s) =>
                      html`<li role="option">
                        <button type="button" @click=${(): void => this.pick(s)}>
                          <sl-icon
                            name=${s.subjectKind === 'scope' ? 'folder' : 'person'}
                          ></sl-icon>
                          <span>${s.label}</span>
                          ${s.status === 'invited'
                            ? html`<sl-tooltip content=${INVITED_USER_TOOLTIP}>
                                <span class="status-badge invited">Invited</span>
                              </sl-tooltip>`
                            : nothing}
                          <span class="muted">${s.detail}</span>
                        </button>
                      </li>`
                  )}
                </ul>`
              : nothing}
          </div>
          ${this.renderPermissionSelect(
            this.permission,
            false,
            (p) => {
              this.permission = p;
            },
            this.addPermissionOptions()
          )}
          <sl-button
            size="small"
            ?disabled=${!this.subject}
            ?loading=${this.adding}
            @click=${(): void => void this.add()}
            >Add</sl-button
          >
        </div>
        ${this.crossProjectSharing
          ? nothing
          : html`<p class="hint">Sharing with other projects is turned off on this hub.</p>`}
        ${this.grants.map((g) => this.renderGrant(g))}
      </section>
    `;
  }

  /**
   * Manage mode's people section: managers get all levels including Can manage;
   * stewards get Can view, Can review and Can edit (never Can manage).
   */
  private renderManagePeople(): TemplateResult | typeof nothing {
    const st = this.states.people;
    if (st === 'hidden') return nothing;
    if (st === 'edit' || st === 'bounded') return this.renderPeople('People and access');
    return this.renderAccessList('People and access');
  }

  /** Manage mode's note on why a steward may manage access. */
  private renderAuthorityNote(a: Artifact): TemplateResult | typeof nothing {
    const c = this.capabilities;
    if (!c || c.canManage || !c.shareAuthority) return nothing;
    if (c.shareAuthority === 'project_owner') {
      const project = this.names.get(`project:${a.scopeRef}`) || a.scopeRef;
      return html`<p class="authority">
        You can manage access because you are an owner of <strong>${project}</strong>, the home
        project of this agent's artifact. You cannot give <em>${PERMISSION_LABELS.admin}</em> or
        move it.
      </p>`;
    }
    const agent = this.names.get(`agent:${a.ownerRef}`) || a.ownerRef;
    return html`<p class="authority">
      You can manage access because you delegated to <strong>${agent}</strong>, the agent that owns
      this artifact. You cannot give <em>${PERMISSION_LABELS.admin}</em> or move it.
    </p>`;
  }

  /** Resolves the names the authority note shows. */
  private resolveAuthorityNames(): void {
    const a = this.artifact;
    const c = this.capabilities;
    if (this.mode !== 'manage' || !a || !c || c.canManage) return;
    let key = '';
    let lookup: (() => Promise<string>) | null = null;
    if (c.shareAuthority === 'project_owner' && a.scopeRef) {
      key = `project:${a.scopeRef}`;
      lookup = () => projectName(a.scopeRef);
    } else if (c.shareAuthority === 'delegator' && a.ownerRef) {
      key = `agent:${a.ownerRef}`;
      lookup = () => principalName('agent', a.ownerRef);
    }
    if (!lookup || this.names.has(key)) return;
    void lookup().then((name) => {
      if (name && this.isConnected) this.names = new Map(this.names).set(key, name);
    });
  }

  /** Retention mode's hint for share links, by what the caller may do elsewhere. */
  private retentionLinksHint(): TemplateResult {
    return this.authority
      ? html`You can revoke links here. Create links with <code>scion artifact share</code>.`
      : html`You can revoke links. Only the owner can create them.`;
  }

  /** Retention mode's hint for grants, by what the caller may do elsewhere. */
  private retentionAccessHint(): TemplateResult {
    return this.authority
      ? html`You can remove access here. Give access with <code>scion artifact grants</code>.`
      : html`You can remove access. Only the owner can give it.`;
  }

  /** Retention mode's people section: the grants, with Remove only. */
  private renderAccessList(heading = 'People and projects'): TemplateResult {
    const others = this.grants.filter((g) => !g.home);
    return html`
      <section aria-labelledby="people-heading">
        <h3 id="people-heading"><sl-icon name="people"></sl-icon>${heading}</h3>
        <p class="hint">${this.retentionAccessHint()}</p>
        ${this.grants.map((g) => this.renderGrantReadOnly(g))}
        ${others.length === 0
          ? html`<p class="empty">No other people or projects have access.</p>`
          : nothing}
      </section>
    `;
  }

  /**
   * Whether a bounded grant was created earlier than the artifact's last
   * ownership transfer (or has an unparseable timestamp while a transfer is
   * recorded). In that case the current owner may not be the agent that wrote
   * the grant, so its slug must not be attributed.
   */
  private boundedGrantPredatesTransfer(g: ArtifactGrant, a: Artifact | null): boolean {
    if (!a?.transferredAt) return false;
    const transferMs = Date.parse(a.transferredAt);
    if (!Number.isFinite(transferMs)) return true;
    const grantMs = Date.parse(g.createdAt);
    if (!Number.isFinite(grantMs)) return true;
    return grantMs < transferMs;
  }

  /**
   * Role-gated label for a bounded review grant written by an agent review
   * request (ptone/scion#5550, #9311). The hub writes bounded grants only for
   * the owning agent, so the owner slug is only trusted for grants created
   * after the last transfer; earlier grants use the slug-less form. Sponsor
   * grants (system:sponsor_review) keep the plain "Can review" label.
   */
  private boundedGrantLabel(g: ArtifactGrant): string | null {
    if (g.createdBy !== BOUNDED_REVIEW_CREATOR) return null;
    const a = this.artifact;
    const slug =
      a?.ownerKind === 'agent' && a.ownerRef && !this.boundedGrantPredatesTransfer(g, a)
        ? this.names.get(`agent:${a.ownerRef}`) || a.ownerRef
        : '';
    return slug
      ? `${PERMISSION_LABELS.review} · requested by agent ${slug} · while they have a project role`
      : `${PERMISSION_LABELS.review} · requested by agent · while they have a project role`;
  }

  /** A grant in retention mode: its permission as text, and Remove unless it is the home project's. */
  private renderGrantReadOnly(g: ArtifactGrant): TemplateResult {
    const isScope = g.subjectKind === 'scope';
    let who: string;
    if (isScope) {
      who = this.names.get(`project:${g.subjectRef}`) || g.subjectRef;
    } else {
      const [kind, ref] = splitPrincipal(g.subjectRef);
      who = kind ? this.label(kind, ref) : g.subjectRef;
    }
    const boundedLabel = this.boundedGrantLabel(g);
    return html`<div class="grant">
      <sl-icon name=${isScope ? 'folder' : 'person'}></sl-icon>
      <span class="who">
        <strong>${who}</strong>
        ${g.home
          ? html`<span class="muted">(home project)</span>`
          : isScope
            ? html`<span class="muted">(project)</span>`
            : nothing}
        ${boundedLabel ? html`<small class="grant-bounded">${boundedLabel}</small>` : nothing}
      </span>
      ${boundedLabel
        ? nothing
        : html`<span class="muted permission">${PERMISSION_LABELS[g.permission]}</span>`}
      ${g.home
        ? nothing
        : html`<sl-button
            size="small"
            variant="text"
            ?loading=${this.busyId === g.id}
            ?disabled=${!!this.busyId && this.busyId !== g.id}
            @click=${(): void => void this.removeGrant(g)}
            >Remove</sl-button
          >`}
    </div>`;
  }

  private renderPermissionSelect(
    value: GrantPermission,
    disabled: boolean,
    onChange: (p: GrantPermission) => void,
    options: readonly GrantPermission[] = SELECTABLE_PERMISSIONS
  ): TemplateResult {
    return html`<sl-select
      size="small"
      aria-label="Permission"
      .value=${live(value)}
      ?disabled=${disabled}
      @sl-change=${(e: Event): void =>
        onChange((e.target as HTMLInputElement).value as GrantPermission)}
    >
      ${options.map((p) => html`<sl-option value=${p}>${PERMISSION_LABELS[p]}</sl-option>`)}
    </sl-select>`;
  }

  private renderGrant(g: ArtifactGrant): TemplateResult {
    const isScope = g.subjectKind === 'scope';
    let who: string;
    if (isScope) {
      who = this.names.get(`project:${g.subjectRef}`) || g.subjectRef;
    } else {
      const [kind, ref] = splitPrincipal(g.subjectRef);
      who = kind ? this.label(kind, ref) : g.subjectRef;
    }
    if (g.home) {
      // The home project's grant may be read or write, never admin
      // (ptone/scion#4582); it is never removed here.
      return html`<div class="grant">
        <sl-icon name="folder"></sl-icon>
        <span class="who"><strong>${who}</strong> <span class="muted">(home project)</span></span>
        ${this.renderPermissionSelect(
          g.permission,
          !!this.busyId,
          (p) => {
            void this.changePermission(g, p);
          },
          HOME_GRANT_PERMISSIONS
        )}
      </div>`;
    }
    // While cross-project sharing is off, a grant to another project can
    // still be removed but not changed (ptone/scion#4586).
    const locked = isScope && !this.crossProjectSharing;
    const boundedLabel = this.boundedGrantLabel(g);
    return html`<div class="grant">
      <sl-icon name=${isScope ? 'folder' : 'person'}></sl-icon>
      <span class="who">
        <strong>${who}</strong> ${isScope ? html`<span class="muted">(project)</span>` : nothing}
        ${isScope && this.crossProjectSharing
          ? html`<small>Cross-project sharing is on for this hub</small>`
          : nothing}
        ${locked
          ? html`<small
              >Cross-project sharing is off: this grant can be removed but not changed</small
            >`
          : nothing}
        ${boundedLabel ? html`<small class="grant-bounded">${boundedLabel}</small>` : nothing}
      </span>
      ${boundedLabel
        ? nothing
        : this.mode !== 'manage' && g.permission === 'review'
          ? html`<span class="muted">${PERMISSION_LABELS.review}</span>`
          : !this.canGrantAdmin && g.permission === 'admin'
            ? html`<span class="muted permission">${PERMISSION_LABELS.admin}</span>`
            : this.renderPermissionSelect(
                g.permission,
                !!this.busyId || locked,
                (p) => {
                  void this.changePermission(g, p);
                },
                this.grantPermissionOptions(g)
              )}
      <sl-button
        size="small"
        variant="text"
        ?loading=${this.busyId === g.id}
        ?disabled=${!!this.busyId && this.busyId !== g.id}
        @click=${(): void => void this.removeGrant(g)}
        >Remove</sl-button
      >
    </div>`;
  }

  private renderRetention(a: Artifact): TemplateResult {
    const now = new Date();
    const expiry = retentionExpiry(this.retention, a.expiresAt, now);
    const impact = this.retentionChanged
      ? expiryImpact(expiry, this.links, this.grants, now)
      : { linksCutShort: 0, grantsRemoved: 0 };
    const warning = expiryWarning(impact.linksCutShort, impact.grantsRemoved);
    return html`
      <section aria-labelledby="retention-heading">
        <h3 id="retention-heading"><sl-icon name="clock"></sl-icon>Retention</h3>
        <p class="hint">When the artifact expires it is deleted with its links and grants.</p>
        <div class="row">
          <label for="retention">Expires</label>
          <sl-select
            id="retention"
            size="small"
            .value=${live(this.retention)}
            @sl-change=${(e: Event): void => {
              this.retention = (e.target as HTMLInputElement).value as RetentionChoice;
            }}
          >
            ${a.expiresAt
              ? html`<sl-option value="current">${formatInstant(a.expiresAt)}</sl-option>`
              : nothing}
            <sl-option value="never">Never (keep until deleted)</sl-option>
            ${RETENTION_DAYS.map(
              (d) =>
                html`<sl-option value=${`${d}d`}>In ${d} ${d === 1 ? 'day' : 'days'}</sl-option>`
            )}
          </sl-select>
          ${this.retentionChanged
            ? html`<span class="muted"
                >was: ${a.expiresAt ? formatInstant(a.expiresAt) : 'Never'}</span
              >`
            : nothing}
        </div>
        ${warning && expiry
          ? html`<sl-alert variant="warning" open>
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              <strong>${warning}</strong> when the artifact expires on
              ${formatInstant(expiry.toISOString())}.
            </sl-alert>`
          : nothing}
      </section>
    `;
  }

  /** The sections in the mode's order, each in its state. */
  private renderSections(a: Artifact): TemplateResult {
    const st = this.states;
    if (this.mode === 'manage') {
      return html`${this.renderAuthorityNote(a)} ${this.renderManagePeople()}
      ${st.links === 'hidden' ? nothing : this.renderLinks(a)}
      ${st.retention === 'edit' ? this.renderRetention(a) : nothing}`;
    }
    let people: TemplateResult | typeof nothing = nothing;
    if (st.people === 'edit') people = this.renderPeople();
    else if (st.people === 'remove-only') people = this.renderAccessList();
    const links = st.links === 'hidden' ? nothing : this.renderLinks(a);
    const retention = st.retention === 'edit' ? this.renderRetention(a) : nothing;
    // The retention preset puts Retention first (mock states S5 and S6).
    return this.mode === 'retention'
      ? html`${retention} ${links} ${people}`
      : html`${links} ${people} ${retention}`;
  }

  private renderBody(a: Artifact): TemplateResult {
    if (!needsAccessData(this.states)) {
      return html`
        ${this.error
          ? html`<sl-alert variant="danger" open role="alert">
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this.error}
            </sl-alert>`
          : nothing}
        ${this.renderSections(a)}
      `;
    }
    if (this.loading) {
      return html`<div class="row"><sl-spinner></sl-spinner> Loading…</div>`;
    }
    if (this.loadError) {
      return html`<sl-alert variant="danger" open>
        <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
        ${this.loadError}
        <sl-button size="small" @click=${(): void => void this.load()}>Retry</sl-button>
      </sl-alert>`;
    }
    return html`
      ${this.error
        ? html`<sl-alert variant="danger" open role="alert">
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            ${this.error}
          </sl-alert>`
        : nothing}
      ${this.renderSections(a)}
    `;
  }

  private dialogLabel(a: Artifact | null): string {
    if (this.mode === 'manage') return a ? `Manage access: “${a.title}”` : 'Manage access';
    if (this.mode === 'retention')
      return a ? `Retention and access: “${a.title}”` : 'Retention and access';
    return a ? `Share “${a.title}”` : 'Share';
  }

  override render(): TemplateResult {
    const a = this.artifact;
    return html`
      <sl-dialog
        label=${this.dialogLabel(a)}
        ?open=${this.open}
        @sl-after-hide=${(e: Event): void => {
          if (e.target === e.currentTarget && this.open) this.close();
        }}
      >
        ${a ? this.renderBody(a) : nothing}
        <div slot="footer" class="footer">
          ${this.retentionChanged
            ? html`
                <sl-button
                  size="small"
                  ?disabled=${this.saving}
                  @click=${(): void => {
                    this.retention = this.initialRetention;
                  }}
                  >Cancel</sl-button
                >
                <sl-button
                  size="small"
                  variant="primary"
                  ?loading=${this.saving}
                  @click=${(): void => void this.saveRetention()}
                  >Save</sl-button
                >
              `
            : html`<sl-button size="small" variant="primary" @click=${(): void => this.close()}
                >Done</sl-button
              >`}
        </div>
      </sl-dialog>
    `;
  }
}

/** Splits "user:<id>" or "agent:<id>" into its kind and id; ['', ''] otherwise. */
export function splitPrincipal(ref: string): ['user' | 'agent' | '', string] {
  const i = ref.indexOf(':');
  if (i <= 0) return ['', ''];
  const kind = ref.slice(0, i);
  if (kind !== 'user' && kind !== 'agent') return ['', ''];
  return [kind, ref.slice(i + 1)];
}

export async function searchUsers(q: string): Promise<ShareSubject[]> {
  try {
    const res = await apiFetch(`/api/v1/users?search=${encodeURIComponent(q)}&limit=10`, {
      suppressAccessDeniedToast: true,
    });
    if (!res.ok) return [];
    const body = (await res.json()) as {
      users?: Array<{ id: string; email: string; displayName?: string; status?: string }>;
    };
    return (body.users ?? [])
      .filter((u) => !u.status || u.status === 'active' || u.status === 'invited')
      .slice(0, 5)
      .map((u) => ({
        subjectKind: 'principal' as const,
        subjectRef: `user:${u.id}`,
        label: u.displayName || u.email,
        detail: u.displayName ? u.email : '',
        ...(u.status ? { status: u.status } : {}),
      }));
  } catch {
    return [];
  }
}

async function searchProjects(q: string): Promise<ShareSubject[]> {
  try {
    const res = await apiFetch(`/api/v1/projects?search=${encodeURIComponent(q)}&limit=5`, {
      suppressAccessDeniedToast: true,
    });
    if (!res.ok) return [];
    const body = (await res.json()) as {
      projects?: Array<{ id: string; name?: string; slug?: string }>;
    };
    return (body.projects ?? []).map((p) => ({
      subjectKind: 'scope' as const,
      subjectRef: p.id,
      label: p.name || p.slug || p.id,
      detail: 'project',
    }));
  } catch {
    return [];
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-artifact-share-dialog': ScionArtifactShareDialog;
  }
}
