import { describe, expect, it } from 'vitest';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import {
  INBOX_UNAVAILABLE_COPY,
  InboxRefreshModel,
  isClear,
  summarizeInbox,
  type InboxFetchResult,
} from './voice-inbox-refresh.js';
import { projectInboxSummary } from './voice-inbox-projection.js';

const golden = JSON.parse(
  readFileSync(
    resolve(__dirname, '../../../pkg/voiceproto/recall/testdata/inbox_projection.json'),
    'utf8'
  )
) as { cases: { name: string; input: Record<string, unknown> }[] };
const rawOf = (name: string, generatedAt?: string): unknown => {
  const c = golden.cases.find((x) => x.name === name)!;
  return generatedAt ? { ...c.input, generatedAt } : c.input;
};

const seeded = projectInboxSummary(rawOf('seeded_2_decisions_1_review_1_requested_3_unread'));

interface Pending {
  resolve: (r: InboxFetchResult) => void;
  reject: (e: unknown) => void;
  signal: AbortSignal;
}

function setup(account: string | null = 'u1') {
  let current = account;
  const pending: Pending[] = [];
  let changes = 0;
  const model = new InboxRefreshModel(seeded, account, {
    fetchSummary: (signal) =>
      new Promise((resolve, reject) => {
        pending.push({ resolve, reject, signal });
      }),
    currentAccountId: () => current,
    formatTime: (iso) => `at ${iso.slice(11, 16)}`,
    onChange: () => void changes++,
  });
  return {
    model,
    pending,
    setAccount: (a: string | null) => (current = a),
    changes: () => changes,
  };
}

const flush = (): Promise<void> => new Promise((r) => setTimeout(r, 0));

describe('InboxRefreshModel', () => {
  it('replaces figures and time on success and announces once', async () => {
    const t = setup();
    const p = t.model.refresh();
    expect(t.model.state.phase).toBe('refreshing');
    t.pending[0]!.resolve({
      status: 200,
      body: rawOf('decisions_two_chat_failed', '2026-12-24T22:16:00Z'),
    });
    await p;
    const s = t.model.state;
    expect(s.phase).toBe('ready');
    expect(s.earlier).toBe(false);
    expect(s.inbox?.generated_at).toBe('2026-12-24T22:16:00Z');
    expect(s.announcement).toBe(
      "Scion Inbox refreshed, checked at 22:16. 2 decisions. Couldn't check unread conversations."
    );
  });

  it('keeps figures and the original timestamp on transient failure', async () => {
    for (const outcome of [{ status: 503 }, { status: 500 }, 'network'] as const) {
      const t = setup();
      const p = t.model.refresh();
      if (outcome === 'network') t.pending[0]!.reject(new Error('offline'));
      else t.pending[0]!.resolve(outcome);
      await p;
      expect(t.model.state.inbox).toEqual(seeded);
      expect(t.model.state.earlier).toBe(true);
      expect(t.model.state.phase).toBe('ready');
      expect(t.model.state.notice).toBe("Couldn't refresh. Showing the result from at 22:14.");
    }
  });

  it('treats a 200 with nothing checked as a failure, not as zeros', async () => {
    const t = setup();
    const p = t.model.refresh();
    t.pending[0]!.resolve({ status: 200, body: { generatedAt: '2026-12-24T22:20:00Z' } });
    await p;
    expect(t.model.state.inbox).toEqual(seeded);
    expect(t.model.state.earlier).toBe(true);
  });

  it('clears immediately on 401, 403 and 404 and asks for heading focus', async () => {
    for (const status of [401, 403, 404]) {
      const t = setup();
      const p = t.model.refresh();
      t.pending[0]!.resolve({ status });
      await p;
      expect(t.model.state).toMatchObject({
        phase: 'unavailable',
        inbox: null,
        announcement: INBOX_UNAVAILABLE_COPY,
        needsHeadingFocus: true,
      });
    }
  });

  it('clears when every category is disabled', async () => {
    const t = setup();
    const p = t.model.refresh();
    const disabled = Object.fromEntries(
      [
        'decisions',
        'waiting',
        'pending_secrets',
        'reviews',
        'chat',
        'agent_secrets',
        'agent_executions',
      ].map((k) => [k, { state: 'disabled', count: 0 }])
    );
    t.pending[0]!.resolve({ status: 200, body: { generatedAt: 'x', categories: disabled } });
    await p;
    expect(t.model.state.phase).toBe('unavailable');
  });

  it('discards a late response from a superseded refresh', async () => {
    const t = setup();
    const first = t.model.refresh();
    const second = t.model.refresh();
    expect(t.pending[0]!.signal.aborted).toBe(true);
    t.pending[1]!.resolve({
      status: 200,
      body: rawOf('decisions_two_chat_failed', '2026-12-24T22:30:00Z'),
    });
    await second;
    const after = t.model.state;
    t.pending[0]!.resolve({
      status: 200,
      body: rawOf('all_zero_complete_is_clear', '2026-12-24T22:25:00Z'),
    });
    await first;
    expect(t.model.state).toBe(after);
    expect(t.model.state.inbox?.generated_at).toBe('2026-12-24T22:30:00Z');
  });

  it('drops a response that arrives after an account change and clears at once', async () => {
    const t = setup('u1');
    const p = t.model.refresh();
    t.setAccount('u2');
    t.model.checkAccount();
    expect(t.model.state).toMatchObject({ phase: 'unavailable', inbox: null });
    expect(t.pending[0]!.signal.aborted).toBe(true);
    t.pending[0]!.resolve({ status: 200, body: rawOf('all_zero_complete_is_clear') });
    await p;
    expect(t.model.state.inbox).toBeNull();
    expect(t.model.state.announcement).toBe('');
  });

  it('drops a response when the account changed without a notification', async () => {
    const t = setup('u1');
    const p = t.model.refresh();
    t.setAccount(null);
    t.pending[0]!.resolve({ status: 200, body: rawOf('all_zero_complete_is_clear') });
    await p;
    expect(t.model.state.inbox).toBeNull();
    expect(t.model.state.phase).toBe('unavailable');
  });

  it('detach abandons the request quietly and refresh works again after attach', async () => {
    const a = setup('u1');
    const p = a.model.refresh();
    a.model.detach();
    expect(a.model.state.phase).toBe('ready');
    expect(a.pending[0]!.signal.aborted).toBe(true);
    const before = a.model.state;
    a.pending[0]!.resolve({ status: 200, body: rawOf('all_zero_complete_is_clear') });
    await p;
    expect(a.model.state).toBe(before);
    expect(a.model.state.notice).toBe('');

    a.model.attach();
    const p2 = a.model.refresh();
    a.pending[1]!.resolve({
      status: 200,
      body: rawOf('decisions_two_chat_failed', '2026-12-24T22:30:00Z'),
    });
    await p2;
    expect(a.model.state.inbox?.generated_at).toBe('2026-12-24T22:30:00Z');

    // A clear that already happened is never undone by a move.
    const c = setup('u1');
    c.setAccount('u2');
    c.model.attach();
    c.model.detach();
    c.model.attach();
    expect(c.model.state).toMatchObject({ phase: 'unavailable', inbox: null });
    await c.model.refresh();
    expect(c.pending).toHaveLength(0);

    const b = setup(null);
    await b.model.refresh();
    await flush();
    expect(b.pending).toHaveLength(0);
    expect(b.model.state.phase).toBe('unavailable');
  });
});

describe('summarizeInbox', () => {
  it('qualifies capped counts and never calls incomplete coverage clear', () => {
    const capped = projectInboxSummary(rawOf('capped_decisions_and_reviews_to_address'));
    expect(summarizeInbox(capped)).toBe(
      'at least 200 decisions, at least 12 reviews to address, 1 review requested from you.'
    );
    const partial = projectInboxSummary(rawOf('chat_timed_out_rest_zero_is_partial_never_clear'));
    expect(summarizeInbox(partial)).toBe("Couldn't check unread conversations.");
    expect(summarizeInbox(projectInboxSummary(rawOf('all_zero_complete_is_clear')))).toBe(
      'Nothing pending.'
    );
  });
});

describe('isClear', () => {
  it('requires every checked row to be zero as well as the total', () => {
    const clear = projectInboxSummary(rawOf('all_zero_complete_is_clear'));
    expect(isClear(clear)).toBe(true);
    // Hub total says 0 but a row has items: never clear.
    const lying = {
      ...clear,
      groups: clear.groups.map((g, i) => (i === 7 ? { ...g, count: 5 } : g)),
    };
    expect(isClear(lying)).toBe(false);
    expect(summarizeInbox(lying)).toBe('5 unread conversations.');
    expect(
      isClear({
        ...clear,
        groups: clear.groups.map((g, i) => (i === 0 ? { ...g, state: 'failed' as const } : g)),
        complete: false,
      })
    ).toBe(false);
  });
});
