import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AnswerInbox } from '../../client/voice-protocol.js';
import type { InboxFetchResult } from '../../client/voice-inbox-refresh.js';
import './voice-inbox-card.js';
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
