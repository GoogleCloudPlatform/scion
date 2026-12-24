/**
 * Browser mirror of the Hub's closed Inbox projection (Go: recall.ProjectInbox
 * over hub projectInboxRaw). Parity is pinned by the shared golden fixture
 * pkg/voiceproto/recall/testdata/inbox_projection.json.
 *
 * The input is the raw GET /api/v1/users/me/inbox/summary body. Only the named
 * fields below are read; agentIds, nextExpiresAt, previews, hrefs, sub-counts
 * and every other key are never copied, so none can outlive this function.
 * Types only are imported so this module stays out of the entry bundle.
 */
import type {
  AnswerInbox,
  InboxGroupCount,
  InboxGroupId,
  InboxGroupState,
} from './voice-protocol.js';

const MAX_INBOX_COUNT = 1_000_000;

interface Source {
  state: string;
  timedOut: boolean;
  count: number;
  capped: boolean;
  toAddress?: number | undefined;
  toAddressCapped: boolean;
  requested?: number | undefined;
  requestedCapped: boolean;
}

function rec(v: unknown): Record<string, unknown> | undefined {
  return v && typeof v === 'object' && !Array.isArray(v)
    ? (v as Record<string, unknown>)
    : undefined;
}

function num(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

function readSource(v: unknown, reviews: boolean): Source | undefined {
  const c = rec(v);
  if (!c) return undefined;
  const src: Source = {
    state: typeof c.state === 'string' ? c.state : '',
    timedOut: c.state === 'error' && c.errorCode === 'timeout',
    count: num(c.count) ?? 0,
    capped: c.capped === true,
    toAddressCapped: false,
    requestedCapped: false,
  };
  if (reviews) {
    const b = rec(c.breakdown);
    if (b) {
      src.toAddress = num(b.toAddress);
      src.toAddressCapped = b.toAddressCapped === 1;
      src.requested = num(b.requested);
      src.requestedCapped = b.requestedCapped === 1;
    }
  }
  return src;
}

type Pick = (s: Source) => { count: number; capped: boolean; present: boolean };
const plain: Pick = (s) => ({ count: s.count, capped: s.capped, present: true });

function group(id: InboxGroupId, s: Source | undefined, pick: Pick): InboxGroupCount {
  const g: InboxGroupCount = { id, state: 'failed', count: 0, capped: false };
  if (!s) return g;
  switch (s.state) {
    case 'ok': {
      const p = pick(s);
      if (!p.present || p.count < 0 || p.count > MAX_INBOX_COUNT || !Number.isInteger(p.count)) {
        return g;
      }
      return { id, state: 'ok', count: p.count, capped: p.capped };
    }
    case 'disabled':
      g.state = 'not_enabled';
      break;
    case 'unavailable':
      g.state = 'unavailable';
      break;
    case 'error':
      if (s.timedOut) g.state = 'timed_out';
      break;
  }
  return g;
}

function isoSeconds(ms: number): string {
  return new Date(ms).toISOString().replace('.000Z', 'Z');
}

/**
 * Projects a raw Inbox summary into the closed card shape. A missing category
 * or review breakdown is a failed group, never a zero. Never throws: an
 * unusable body yields eight failed groups.
 */
export function projectInboxSummary(raw: unknown, nowMs: number = Date.now()): AnswerInbox {
  const body = rec(raw) ?? {};
  const cats = rec(body.categories) ?? {};
  const reviews = readSource(cats.reviews, true);
  const groups: InboxGroupCount[] = [
    group('decisions', readSource(cats.decisions, false), plain),
    group('reviews_to_address', reviews, (s) => ({
      count: s.toAddress ?? 0,
      capped: s.toAddressCapped,
      present: s.toAddress !== undefined,
    })),
    group('reviews_requested', reviews, (s) => ({
      count: s.requested ?? 0,
      capped: s.requestedCapped,
      present: s.requested !== undefined,
    })),
    group('agent_questions', readSource(cats.waiting, false), plain),
    group('agent_secrets', readSource(cats.agent_secrets, false), plain),
    group('pending_secrets', readSource(cats.pending_secrets, false), plain),
    group('agent_commands', readSource(cats.agent_executions, false), plain),
    group('unread_conversations', readSource(cats.chat, false), plain),
  ];
  const parsed = typeof body.generatedAt === 'string' ? Date.parse(body.generatedAt) : NaN;
  const total = num(body.total) ?? 0;
  let anyOk = false;
  let complete = true;
  let partial = false;
  for (const g of groups) {
    const state: InboxGroupState = g.state;
    if (state === 'ok') anyOk = true;
    else if (state !== 'not_enabled') {
      complete = false;
      partial = true;
    }
  }
  return {
    generated_at: isoSeconds(Number.isFinite(parsed) ? parsed : nowMs),
    partial,
    complete: complete && anyOk,
    total: total > 0 && total <= MAX_INBOX_COUNT && Number.isInteger(total) ? total : 0,
    total_capped: body.totalCapped === true,
    href: '/profile/inbox',
    groups,
  };
}
