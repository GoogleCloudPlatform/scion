/**
 * Refresh state machine for the Voice Scion Inbox card (inbox_read_v1).
 *
 * Refresh is a read-only, user-activated GET of the Inbox summary projected in
 * the browser. It never touches the Voice session, microphone or model, writes
 * nothing to browser storage, keeps no raw response field after projection and
 * discards late, superseded and cross-account responses.
 */
import { projectInboxSummary } from './voice-inbox-projection.js';
import type { AnswerInbox, InboxGroupCount } from './voice-protocol.js';

export type InboxCardPhase = 'ready' | 'refreshing' | 'unavailable';

export interface InboxCardState {
  phase: InboxCardPhase;
  /** Current figures; null once access is lost. */
  inbox: AnswerInbox | null;
  /** True when the figures are an earlier result kept after a failed Refresh. */
  earlier: boolean;
  /** Inline failure text; empty when none. */
  notice: string;
  /** Text for the single polite live region; empty when nothing to announce. */
  announcement: string;
  /** Set when access loss removed the control that had focus. */
  needsHeadingFocus: boolean;
}

export interface InboxFetchResult {
  status: number;
  body?: unknown;
}

export interface InboxRefreshDeps {
  /** GET /api/v1/users/me/inbox/summary?previews=0. Rejects on network errors or abort. */
  fetchSummary: (signal: AbortSignal) => Promise<InboxFetchResult>;
  /** Signed-in account now; null when signed out. */
  currentAccountId: () => string | null;
  /** Formats an ISO time for display ("today at 2:14 PM"). */
  formatTime: (iso: string) => string;
  onChange: () => void;
}

export const INBOX_UNAVAILABLE_COPY = "Your Scion Inbox isn't available here.";

const LABELS: Record<InboxGroupCount['id'], [string, string]> = {
  decisions: ['decision', 'decisions'],
  reviews_to_address: ['review to address', 'reviews to address'],
  reviews_requested: ['review requested from you', 'reviews requested from you'],
  agent_questions: ['agent question', 'agent questions'],
  agent_secrets: ['agent secret request', 'agent secret requests'],
  pending_secrets: ['pending secret', 'pending secrets'],
  agent_commands: ['command request', 'command requests'],
  unread_conversations: ['unread conversation', 'unread conversations'],
};

/** Short, digit-based sentence used for the one-time refresh announcement. */
export function summarizeInbox(inbox: AnswerInbox): string {
  const parts: string[] = [];
  const gaps: string[] = [];
  for (const g of inbox.groups) {
    if (g.state === 'ok' && g.count > 0) {
      const [one, many] = LABELS[g.id];
      parts.push(
        `${g.capped ? 'at least ' : ''}${g.count} ${g.count === 1 && !g.capped ? one : many}`
      );
    } else if (g.state !== 'ok' && g.state !== 'not_enabled') {
      gaps.push(LABELS[g.id][1]);
    }
  }
  const out: string[] = [];
  if (parts.length > 0) out.push(`${parts.join(', ')}.`);
  else if (isClear(inbox)) out.push('Nothing pending.');
  if (gaps.length > 0) out.push(`Couldn't check ${gaps.join(', ')}.`);
  return out.join(' ');
}

/**
 * Only a complete read in which every checked group is zero and uncapped is
 * clear (Go: InboxSummary.Clear). A row or total that disagrees is never clear.
 */
export function isClear(inbox: AnswerInbox): boolean {
  return (
    inbox.complete &&
    inbox.total === 0 &&
    !inbox.total_capped &&
    inbox.groups.every((g) => g.state !== 'ok' || (g.count === 0 && !g.capped))
  );
}

function anyOk(inbox: AnswerInbox): boolean {
  return inbox.groups.some((g) => g.state === 'ok');
}

function allNotEnabled(inbox: AnswerInbox): boolean {
  return inbox.groups.every((g) => g.state === 'not_enabled');
}

export class InboxRefreshModel {
  state: InboxCardState;
  private generation = 0;
  private abort: AbortController | null = null;

  constructor(
    initial: AnswerInbox | null,
    private readonly ownerId: string | null,
    private readonly deps: InboxRefreshDeps
  ) {
    this.state = {
      phase: initial ? 'ready' : 'unavailable',
      inbox: initial,
      earlier: false,
      notice: '',
      announcement: '',
      needsHeadingFocus: false,
    };
  }

  private set(patch: Partial<InboxCardState>): void {
    this.state = { ...this.state, ...patch };
    this.deps.onChange();
  }

  private sameAccount(): boolean {
    return this.ownerId !== null && this.deps.currentAccountId() === this.ownerId;
  }

  /** Clears everything immediately; later responses are ignored. */
  private clear(announcement: string, focusHeading: boolean): void {
    this.generation++;
    this.abort?.abort();
    this.abort = null;
    this.set({
      phase: 'unavailable',
      inbox: null,
      earlier: false,
      notice: '',
      announcement,
      needsHeadingFocus: focusHeading,
    });
  }

  /** Called when the signed-in account may have changed. */
  checkAccount(): void {
    if (this.state.phase === 'unavailable') return;
    if (!this.sameAccount()) this.clear('', true);
  }

  /**
   * The card left the document (it may be moved and re-attached). Abandons any
   * request in flight and drops "Refreshing" without a notice; figures, and a
   * clear that already happened, are kept as they are.
   */
  detach(): void {
    this.generation++;
    this.abort?.abort();
    this.abort = null;
    if (this.state.phase === 'refreshing') this.set({ phase: 'ready' });
  }

  /** The card is in the document again: re-check the account before anything else. */
  attach(): void {
    this.checkAccount();
  }

  /** Starts a Refresh. A newer call supersedes any request still in flight. */
  async refresh(): Promise<void> {
    if (this.state.phase === 'unavailable') return;
    if (!this.sameAccount()) {
      this.clear('', true);
      return;
    }
    const gen = ++this.generation;
    this.abort?.abort();
    const ctl = new AbortController();
    this.abort = ctl;
    this.set({ phase: 'refreshing', announcement: '', notice: '', needsHeadingFocus: false });

    let result: InboxFetchResult | null;
    try {
      result = await this.deps.fetchSummary(ctl.signal);
    } catch {
      result = null;
    }
    // Late, superseded or cross-account answers are dropped without a trace.
    if (gen !== this.generation) return;
    if (!this.sameAccount()) {
      this.clear('', true);
      return;
    }
    this.abort = null;

    if (result && (result.status === 401 || result.status === 403 || result.status === 404)) {
      this.clear(INBOX_UNAVAILABLE_COPY, true);
      return;
    }
    if (result && result.status === 200) {
      const next = projectInboxSummary(result.body);
      if (allNotEnabled(next)) {
        this.clear(INBOX_UNAVAILABLE_COPY, true);
        return;
      }
      if (anyOk(next)) {
        const when = this.deps.formatTime(next.generated_at);
        this.set({
          phase: 'ready',
          inbox: next,
          earlier: false,
          notice: '',
          announcement: `Scion Inbox refreshed, checked ${when}. ${summarizeInbox(next)}`.trim(),
        });
        return;
      }
    }
    // Transient failure: keep prior figures and their timestamp.
    const prior = this.state.inbox;
    const when = prior ? this.deps.formatTime(prior.generated_at) : '';
    const notice = `Couldn't refresh. Showing the result from ${when}.`;
    this.set({ phase: 'ready', earlier: true, notice, announcement: notice });
  }
}
