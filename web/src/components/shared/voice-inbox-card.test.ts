import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AnswerInbox } from '../../client/voice-protocol.js';
import type { InboxFetchResult } from '../../client/voice-inbox-refresh.js';
import { fetchInboxSummary } from './voice-inbox-card.js';
import type { ScionVoiceInboxCard } from './voice-inbox-card.js';

const ids = [
  'decisions',
  'reviews_to_address',
  'reviews_requested',
  'agent_questions',
  'agent_secrets',
  'pending_secrets',
  'agent_commands',
  'unread_conversations',
] as const;

const inbox: AnswerInbox = {
  generated_at: '2026-12-24T22:14:03Z',
  partial: false,
  complete: true,
  total: 2,
  total_capped: false,
  href: '/profile/inbox',
  groups: ids.map((id) => ({
    id,
    state: 'ok' as const,
    count: id === 'decisions' ? 2 : 0,
    capped: false,
  })),
};

async function mount(
  accountId: string | null,
  fetcher: (s: AbortSignal) => Promise<InboxFetchResult>
): Promise<ScionVoiceInboxCard> {
  const el = document.createElement('scion-voice-inbox-card') as ScionVoiceInboxCard;
  el.inbox = inbox;
  el.accountId = accountId;
  el.fetcher = fetcher;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

afterEach(() => {
  document.body.innerHTML = '';
});

describe('fetchInboxSummary', () => {
  it('throws AbortError at once for an already-aborted signal and sends no request', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const ctl = new AbortController();
    ctl.abort();
    await expect(fetchInboxSummary(ctl.signal)).rejects.toMatchObject({ name: 'AbortError' });
    expect(fetchSpy).not.toHaveBeenCalled();
    fetchSpy.mockRestore();
  });
});

describe('<scion-voice-inbox-card> reparenting', () => {
  const refreshButton = (el: ScionVoiceInboxCard): HTMLButtonElement =>
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-inbox-refresh]')!;

  it('Refresh still fetches after the element is moved', async () => {
    let calls = 0;
    const el = await mount('u1', () => {
      calls++;
      return Promise.resolve({ status: 503 });
    });
    const other = document.createElement('div');
    document.body.appendChild(other);
    other.appendChild(el);
    await el.updateComplete;
    refreshButton(el).click();
    await vi.waitFor(() => expect(calls).toBe(1));
    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelector('[data-inbox-earlier]')).not.toBeNull()
    );
  });

  it('a move during a Refresh clears Refreshing, drops the stale answer and lets Refresh run again', async () => {
    const resolvers: ((r: InboxFetchResult) => void)[] = [];
    const signals: AbortSignal[] = [];
    const el = await mount('u1', (signal) => {
      signals.push(signal);
      return new Promise((resolve) => resolvers.push(resolve));
    });
    refreshButton(el).click();
    await el.updateComplete;
    expect(refreshButton(el).getAttribute('aria-disabled')).toBe('true');

    const holder = document.createElement('div');
    document.body.appendChild(holder);
    holder.appendChild(el);
    await el.updateComplete;
    expect(signals[0]!.aborted).toBe(true);
    expect(refreshButton(el).getAttribute('aria-disabled')).toBe('false');
    expect(refreshButton(el).textContent!.trim()).toBe('Refresh');
    resolvers[0]!({ status: 200, body: {} });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-inbox-notice]')).toBeNull();

    refreshButton(el).click();
    await vi.waitFor(() => expect(resolvers).toHaveLength(2));
    expect(signals[1]!.aborted).toBe(false);
  });

  it('account change while detached clears on re-attach and never resurrects figures', async () => {
    const el = await mount('u1', () => new Promise(() => undefined));
    const holder = document.createElement('div');
    el.remove();
    el.accountId = 'u2';
    holder.appendChild(el);
    document.body.appendChild(holder);
    await el.updateComplete;
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('dl')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-inbox-unavailable]')).not.toBeNull();
    // Moving it again keeps it cleared, even if the old account id comes back.
    el.accountId = 'u1';
    holder.remove();
    document.body.appendChild(el);
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('dl')).toBeNull();
  });

  it('account change after a move still clears the card', async () => {
    const el = await mount('u1', () => new Promise(() => undefined));
    const holder = document.createElement('div');
    document.body.appendChild(holder);
    holder.appendChild(el);
    await el.updateComplete;
    el.accountId = 'u2';
    await el.updateComplete;
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('dl')).toBeNull();
  });
});

describe('<scion-voice-inbox-card>', () => {
  it('renders figures, a new-tab Open Inbox link and a Refresh button', async () => {
    const el = await mount('u1', () => new Promise(() => undefined));
    const root = el.shadowRoot!;
    expect(root.querySelector('h3')!.textContent).toContain('Scion Inbox · checked');
    const open = root.querySelector<HTMLAnchorElement>('[data-inbox-open]')!;
    expect(open.getAttribute('target')).toBe('_blank');
    expect(open.getAttribute('rel')).toContain('noopener');
    expect(root.querySelector('[data-inbox-refresh]')).not.toBeNull();
  });

  it('clears figures and controls immediately when the signed-in account changes', async () => {
    let calls = 0;
    const el = await mount('u1', () => {
      calls++;
      return new Promise(() => undefined);
    });
    el.accountId = 'u2';
    await el.updateComplete;
    await el.updateComplete;
    const root = el.shadowRoot!;
    expect(root.querySelector('dl')).toBeNull();
    expect(root.querySelector('[data-inbox-open]')).toBeNull();
    expect(root.querySelector('[data-inbox-unavailable]')).not.toBeNull();
    expect(calls).toBe(0);
  });

  it('tells the page once when figures are cleared so they cannot be restored', async () => {
    const el = await mount('u1', () => Promise.resolve({ status: 403 }));
    let events = 0;
    el.addEventListener('inbox-withdrawn', () => events++);
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-inbox-refresh]')!.click();
    await vi.waitFor(() => expect(events).toBe(1));
    expect(el.shadowRoot!.querySelector('[data-inbox-unavailable]')).not.toBeNull();
  });

  it('renders nothing for a signed-out page and never fetches', async () => {
    let calls = 0;
    const el = await mount(null, () => {
      calls++;
      return new Promise(() => undefined);
    });
    expect(el.shadowRoot!.querySelector('dl')).toBeNull();
    expect(calls).toBe(0);
  });

  it('aborts an in-flight refresh when removed from the page', async () => {
    let signal: AbortSignal | undefined;
    const el = await mount('u1', (s) => {
      signal = s;
      return new Promise(() => undefined);
    });
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-inbox-refresh]')!.click();
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-inbox-refresh]')!.getAttribute('aria-disabled')
    ).toBe('true');
    el.remove();
    expect(signal!.aborted).toBe(true);
  });
});
