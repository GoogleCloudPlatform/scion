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
 * Lazy-loaded Voice Mode Scion Inbox card (<scion-voice-inbox-card>).
 *
 * Loaded dynamically from <scion-page-voice> on the first answer_kind "inbox"
 * frame so assets/main.js never grows. Shows the closed Inbox projection with
 * an Open Inbox link and an explicit read-only Refresh (one authorized GET,
 * projected in the browser). It never touches the Voice session, microphone or
 * model, never writes to browser storage and never navigates on its own.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import { fullPageUrl } from '../../client/navigation.js';
import {
  INBOX_UNAVAILABLE_COPY,
  InboxRefreshModel,
  isClear,
  type InboxCardState,
  type InboxFetchResult,
} from '../../client/voice-inbox-refresh.js';
import type { AnswerInbox, InboxGroupCount, InboxGroupId } from '../../client/voice-protocol.js';
import { formatSourceTime } from '../../client/voice-time.js';

const INBOX_SUMMARY_URL = '/api/v1/users/me/inbox/summary?previews=0';
const INBOX_ROUTE = '/profile/inbox';
const REFRESH_TIMEOUT_MS = 15_000;

const GROUP_LABELS: Record<InboxGroupId, string> = {
  decisions: 'Decisions',
  reviews_to_address: 'Reviews to address',
  reviews_requested: 'Reviews requested from you',
  agent_questions: 'Agent questions',
  agent_secrets: 'Agent secret requests',
  pending_secrets: 'Pending secrets',
  agent_commands: 'Command requests',
  unread_conversations: 'Unread conversations',
};

/** One GET, abortable and time-boxed; the body is read only for a 200. */
export async function fetchInboxSummary(signal: AbortSignal): Promise<InboxFetchResult> {
  // An abort listener never fires on a signal that is already aborted.
  if (signal.aborted) throw new DOMException('The operation was aborted.', 'AbortError');
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), REFRESH_TIMEOUT_MS);
  const relay = (): void => ctl.abort();
  signal.addEventListener('abort', relay, { once: true });
  try {
    const res = await apiFetch(INBOX_SUMMARY_URL, {
      method: 'GET',
      signal: ctl.signal,
      authErrors: 'caller',
      suppressAccessDeniedToast: true,
      cache: 'no-store',
    });
    if (res.status !== 200) return { status: res.status };
    return { status: 200, body: await res.json() };
  } finally {
    clearTimeout(timer);
    signal.removeEventListener('abort', relay);
  }
}

@customElement('scion-voice-inbox-card')
export class ScionVoiceInboxCard extends LitElement {
  /** The projection delivered by the Hub with the spoken answer. */
  @property({ attribute: false })
  inbox: AnswerInbox | undefined;

  /** Signed-in account now (null when signed out). */
  @property({ attribute: false })
  accountId: string | null = null;

  /** Test seam: replaces the authorized GET. */
  @property({ attribute: false })
  fetcher: ((signal: AbortSignal) => Promise<InboxFetchResult>) | null = null;

  @state()
  private card: InboxCardState | null = null;

  private model: InboxRefreshModel | null = null;
  private ownerId: string | null = null;
  private currentAccount: string | null = null;
  private liveText = '';
  private liveSeq = 0;

  static override styles = css`
    :host {
      display: block;
    }
    section {
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.8125rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }
    h3 {
      margin: 0;
      font-size: 0.875rem;
      font-weight: 600;
    }
    h3:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }
    .status {
      display: inline-block;
      margin-left: 0.5rem;
      padding: 0 0.375rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      background: var(--scion-bg-subtle);
      font-size: 0.75rem;
      font-weight: 500;
    }
    dl {
      margin: 0;
      display: grid;
      grid-template-columns: 1fr auto;
      gap: 0.25rem 0.75rem;
    }
    dt {
      margin: 0;
    }
    dd {
      margin: 0;
      text-align: right;
      font-variant-numeric: tabular-nums;
      font-weight: 600;
    }
    dd.gap {
      font-weight: 400;
      color: var(--scion-text-muted);
    }
    p {
      margin: 0;
    }
    .muted {
      color: var(--scion-text-muted);
    }
    .actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
    }
    .btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-height: 44px;
      min-width: 44px;
      box-sizing: border-box;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
      font-weight: 500;
      text-decoration: none;
      cursor: pointer;
    }
    .btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }
    .btn[aria-disabled='true'] {
      cursor: progress;
      color: var(--scion-text-muted);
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
    @media (max-width: 480px) {
      .actions .btn {
        flex: 1 1 100%;
      }
      dl {
        grid-template-columns: 1fr;
        gap: 0;
      }
      dd {
        text-align: left;
        margin-bottom: 0.375rem;
      }
    }
  `;

  override willUpdate(changed: PropertyValues<this>): void {
    if (changed.has('accountId')) {
      this.currentAccount = this.accountId;
      // The account that first showed the card owns it.
      if (this.ownerId === null && this.model === null) this.ownerId = this.accountId;
      this.model?.checkAccount();
    }
    // No figures (withdrawn earlier) starts in the unavailable state.
    if (this.model === null) {
      if (this.ownerId === null) this.ownerId = this.accountId;
      this.currentAccount = this.accountId;
      this.model = new InboxRefreshModel(this.inbox ?? null, this.ownerId, {
        fetchSummary: (signal) => (this.fetcher ?? fetchInboxSummary)(signal),
        currentAccountId: () => this.currentAccount,
        formatTime: (iso) => formatSourceTime(iso),
        onChange: () => this.syncFromModel(),
      });
      this.card = this.model.state;
      // An account change before first paint clears it right away.
      this.model.checkAccount();
    }
  }

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.model) {
      // Moved or re-attached: re-read the account, then re-check ownership.
      this.currentAccount = this.accountId;
      this.model.attach();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.model?.detach();
  }

  private syncFromModel(): void {
    const next = this.model!.state;
    if (next.announcement && next.announcement !== this.card?.announcement) {
      this.liveText = next.announcement;
      this.liveSeq++;
    } else if (!next.announcement && this.card?.announcement) {
      this.liveText = '';
    }
    const wantFocus = next.needsHeadingFocus && !this.card?.needsHeadingFocus;
    const hadFocusInside = Boolean(this.renderRoot.querySelector('.btn:focus, .btn:focus-within'));
    const withdrawn = next.phase === 'unavailable' && this.card?.phase !== 'unavailable';
    this.card = next;
    if (withdrawn) {
      this.dispatchEvent(new CustomEvent('inbox-withdrawn', { bubbles: true, composed: true }));
    }
    if (wantFocus && hadFocusInside) {
      void this.updateComplete.then(() => {
        this.renderRoot.querySelector<HTMLElement>('h3')?.focus();
      });
    }
  }

  private onRefresh(): void {
    if (this.card?.phase === 'refreshing') return;
    void this.model?.refresh();
  }

  private renderValue(g: InboxGroupCount): TemplateResult {
    if (g.state === 'ok') {
      return g.capped
        ? html`<dd>
            <span aria-hidden="true">${g.count}+</span
            ><span class="sr-only">at least ${g.count}</span>
          </dd>`
        : html`<dd>${g.count}</dd>`;
    }
    return html`<dd class="gap">Couldn't check</dd>`;
  }

  override render(): TemplateResult | typeof nothing {
    const c = this.card;
    if (!c) return nothing;
    const inbox = c.inbox;
    const heading = inbox
      ? html`Scion Inbox · checked
          <time datetime=${inbox.generated_at}>${formatSourceTime(inbox.generated_at)}</time>`
      : html`Scion Inbox`;
    const label = inbox
      ? `Scion Inbox, checked ${formatSourceTime(inbox.generated_at)}`
      : 'Scion Inbox';
    return html`
      <section role="region" aria-label=${label} data-inbox-card data-phase=${c.phase}>
        <h3 tabindex="-1">
          ${heading}${c.earlier
            ? html`<span class="status" data-inbox-earlier>Earlier result</span>`
            : nothing}${inbox?.partial
            ? html`<span class="status" data-inbox-partial>Partial</span>`
            : nothing}
        </h3>
        ${inbox
          ? this.renderBody(inbox)
          : html`<p data-inbox-unavailable>${INBOX_UNAVAILABLE_COPY}</p>`}
        ${c.notice ? html`<p class="muted" data-inbox-notice>${c.notice}</p>` : nothing}
        ${inbox
          ? html`<div class="actions">
              <a
                class="btn"
                href=${fullPageUrl(INBOX_ROUTE)}
                target="_blank"
                rel="noopener"
                data-inbox-open
                >Open Inbox<span class="sr-only"> (opens in a new tab)</span></a
              >
              <button
                type="button"
                class="btn"
                data-inbox-refresh
                aria-disabled=${c.phase === 'refreshing' ? 'true' : 'false'}
                @click=${(): void => this.onRefresh()}
              >
                ${c.phase === 'refreshing' ? 'Refreshing…' : 'Refresh'}
              </button>
            </div>`
          : nothing}
        <div class="sr-only" role="status" aria-live="polite" aria-atomic="true" data-inbox-live>
          <span data-live-seq=${this.liveSeq}>${this.liveText}</span>
        </div>
      </section>
    `;
  }

  private renderBody(inbox: AnswerInbox): TemplateResult {
    const checked = inbox.groups.filter((g) => g.state !== 'not_enabled');
    const disabled = inbox.groups.filter((g) => g.state === 'not_enabled');
    const clear = isClear(inbox);
    return html`
      ${clear ? html`<p data-inbox-clear>Your Scion Inbox is clear.</p>` : nothing}
      <dl>
        ${checked.map(
          (g) =>
            html`<dt data-group=${g.id}>${GROUP_LABELS[g.id]}</dt>
              ${this.renderValue(g)}`
        )}
        <dt>${inbox.partial ? 'Total (checked sources)' : 'Total'}</dt>
        <dd data-inbox-total>
          ${inbox.total_capped
            ? html`<span aria-hidden="true">${inbox.total}+</span
                ><span class="sr-only">at least ${inbox.total}</span>`
            : inbox.total}
        </dd>
      </dl>
      ${disabled.length > 0
        ? html`<p class="muted" data-inbox-not-enabled>
            Not enabled: ${disabled.map((g) => GROUP_LABELS[g.id]).join(', ')}
          </p>`
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-inbox-card': ScionVoiceInboxCard;
  }
}
