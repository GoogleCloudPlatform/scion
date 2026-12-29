/**
 * Tests for <scion-quick-message-dialog>: cross-project label, Option B v2
 * conversation picker (DM first + Messages tab parity), per-row popout with
 * draft carry-over, sending to DM or shared thread, loading/empty/error states,
 * and native-chat-off fallback.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

vi.mock('../../client/api.js', () => ({
  apiFetch: vi.fn(() =>
    Promise.resolve(new Response(JSON.stringify({ conversations: [] }), { status: 200 }))
  ),
  extractApiError: vi.fn(async (res: Response, fallback: string) => {
    try {
      const data = (await res.json()) as { error?: { message?: string } };
      return data.error?.message || fallback;
    } catch {
      return fallback;
    }
  }),
}));

vi.mock('../../shared/message-mode.js', () => ({
  getDenialMessage: vi.fn((reason: string, name: string) => `denied:${reason}:${name}`),
}));

const currentUser = { id: '' };
vi.mock('../../client/state.js', () => ({
  stateManager: { getCurrentUserId: () => currentUser.id },
}));

const flags = { nativeChat: true };
vi.mock('../../utils/feature-flags.js', () => ({
  isFeatureEnabled: (name: string) => name === 'web.native_chat' && flags.nativeChat,
}));

await import('./quick-message-dialog.js');
type ScionQuickMessageDialog = import('./quick-message-dialog.js').ScionQuickMessageDialog;
import { apiFetch } from '../../client/api.js';
import { browserTimeZone, setPreferredTimeZone } from '../../utils/time.js';

function jsonResponse(payload: unknown, status = 200): Response {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-quick-message-dialog', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
    flags.nativeChat = false;
    currentUser.id = '';
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockImplementation(() => Promise.resolve(jsonResponse({})));
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('shows agent name in dialog label', async () => {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentName = 'my-agent';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('sl-dialog');
    expect(dialog?.getAttribute('label')).toBe('Message my-agent');
  });

  it('shows project / agent format for cross-project', async () => {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentName = 'remote-bot';
    el.projectName = 'other-project';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('sl-dialog');
    expect(dialog?.getAttribute('label')).toBe('Message other-project / remote-bot');
  });

  it('shows fallback when neither name is set', async () => {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('sl-dialog');
    expect(dialog?.getAttribute('label')).toBe('Send Message');
  });

  it('shows just agent name when projectName is set but agentName is not', async () => {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.projectName = 'other-project';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('sl-dialog');
    // projectName only shows when agentName is also set
    expect(dialog?.getAttribute('label')).toBe('Send Message');
  });

  it('sends structured_message without plain field', async () => {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentId = 'agent-123';
    el.agentName = 'my-agent';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;

    (el as unknown as { messageText: string }).messageText = 'hello agent';
    await (el as unknown as { handleSend: () => Promise<void> }).handleSend();

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const [url, init] = vi.mocked(apiFetch).mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/agents/agent-123/message');
    const body = JSON.parse(init.body as string) as {
      structured_message: Record<string, unknown>;
      interrupt: boolean;
    };
    expect(body).toMatchObject({
      structured_message: { msg: 'hello agent' },
      interrupt: false,
    });
    expect(body.structured_message).toEqual({ msg: 'hello agent' });
    expect('plain' in body.structured_message).toBe(false);
  });

  it('preserves structured message_denied denial messages on DM send', async () => {
    vi.mocked(apiFetch).mockResolvedValueOnce(
      jsonResponse({ error: { code: 'message_denied', details: { reason: 'not_owner' } } }, 403)
    );

    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentId = 'agent-123';
    el.agentName = 'my-agent';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;

    (el as unknown as { messageText: string }).messageText = 'hello';
    await (el as unknown as { handleSend: () => Promise<void> }).handleSend();
    await el.updateComplete;

    expect(el.open).toBe(true);
    expect(el.shadowRoot?.querySelector('.dialog-error')?.textContent).toBe(
      'denied:not_owner:my-agent'
    );
  });

  it('falls back to send-only mode without fetching conversations when native chat is disabled', async () => {
    flags.nativeChat = false;
    currentUser.id = 'user-1';
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentId = 'agent-123';
    el.agentName = 'my-agent';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="conversation-picker"]')).toBeNull();
    expect(apiFetch).not.toHaveBeenCalled();
  });
});

describe('scion-quick-message-dialog — Conversation picker & popout', () => {
  const AGENT = '11111111-1111-1111-1111-111111111111';
  const USER = '22222222-2222-2222-2222-222222222222';
  const DM_KEY = `dm:agent:${AGENT}:user:${USER}`;
  const DM_PATH = `/chat/dm/${encodeURIComponent(DM_KEY)}`;
  const DM_DRAFT_KEY = `scion-chat-draft-${DM_KEY}`;
  const TOPIC_ID = 'topic-77';
  const TOPIC_PATH = `/chat/space/proj-1/thread/${TOPIC_ID}`;
  const TOPIC_DRAFT_KEY = `scion-chat-draft-${TOPIC_ID}`;

  const SAMPLE_CONVERSATIONS = [
    {
      id: 'conv-group-1',
      projectId: 'proj-1',
      kind: 'group',
      surface: 'native',
      externalRef: `thread:proj-1:${TOPIC_ID}`,
      threadName: 'Release Coordination',
      lastActivityAt: '2026-11-27T02:30:00Z',
    },
    {
      id: 'conv-dm',
      kind: 'direct',
      surface: 'native',
      externalRef: DM_KEY,
      dmPeer: { kind: 'agent', id: AGENT, name: 'my-agent' },
      lastActivityAt: '2026-11-27T03:00:00Z',
    },
    {
      id: 'conv-group-2',
      projectId: 'proj-1',
      kind: 'group',
      surface: 'native',
      externalRef: 'thread:proj-1:topic-88',
      threadName: 'Native Chat Triage',
      lastActivityAt: '2026-11-27T02:00:00Z',
    },
    {
      id: 'conv-external',
      projectId: 'proj-1',
      kind: 'group',
      surface: 'discord',
      displayName: 'Discord Ops',
      lastActivityAt: '2026-11-27T01:00:00Z',
    },
  ];

  beforeEach(() => {
    document.body.innerHTML = '';
    localStorage.clear();
    currentUser.id = USER;
    flags.nativeChat = true;
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockImplementation((url: unknown) => {
      if (typeof url === 'string' && url.startsWith('/api/v1/conversations')) {
        return Promise.resolve(jsonResponse({ conversations: SAMPLE_CONVERSATIONS }));
      }
      return Promise.resolve(jsonResponse({ status: 'delivered' }));
    });
  });

  afterEach(() => {
    document.body.innerHTML = '';
    localStorage.clear();
  });

  async function mount(waitForLoad = true): Promise<ScionQuickMessageDialog> {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentId = AGENT;
    el.agentName = 'my-agent';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;
    if (waitForLoad) {
      await vi.waitFor(() => {
        const state = el as unknown as {
          conversationsLoading: boolean;
          conversationsLoaded: boolean;
          conversationsError: string | null;
        };
        expect(state.conversationsLoading).toBe(false);
        expect(state.conversationsLoaded || state.conversationsError !== null).toBe(true);
      });
      await el.updateComplete;
    }
    return el;
  }

  function rows(el: ScionQuickMessageDialog): HTMLElement[] {
    return Array.from(el.shadowRoot?.querySelectorAll('[data-testid="conversation-row"]') ?? []);
  }

  it('orders Agent DM first (deduplicated & selected by default), then Messages tab conversations in API order', async () => {
    const el = await mount();

    expect(apiFetch).toHaveBeenCalledWith(
      `/api/v1/conversations?agent_id=${encodeURIComponent(AGENT)}`
    );

    const listRows = rows(el);
    // 4 total: DM (deduplicated from API) + 2 native groups + 1 external discord group
    expect(listRows).toHaveLength(4);

    // 1. Agent DM first, selected by default, has popout button
    expect(listRows[0].getAttribute('data-conversation-key')).toBe(DM_KEY);
    expect(
      listRows[0].querySelector('button.conversation-select')?.getAttribute('aria-checked')
    ).toBe('true');
    expect(listRows[0].querySelector('[data-testid="conversation-popout"]')).not.toBeNull();
    expect(listRows[0].textContent).toContain('my-agent');
    expect(listRows[0].textContent).toContain('Direct');

    // 2. First shared group
    expect(listRows[1].getAttribute('data-conversation-key')).toBe(TOPIC_ID);
    expect(
      listRows[1].querySelector('button.conversation-select')?.getAttribute('aria-checked')
    ).toBe('false');
    expect(listRows[1].querySelector('[data-testid="conversation-popout"]')).not.toBeNull();
    expect(listRows[1].textContent).toContain('Release Coordination');
    expect(listRows[1].textContent).toContain('Group');

    // 3. Second shared group
    expect(listRows[2].getAttribute('data-conversation-key')).toBe('topic-88');
    expect(listRows[2].textContent).toContain('Native Chat Triage');

    // 4. External-surface row is read-only, non-selectable, no popout button
    expect(listRows[3].classList.contains('conversation-row--readonly')).toBe(true);
    expect(listRows[3].querySelector('button.conversation-select')).toBeNull();
    expect(listRows[3].querySelector('[data-testid="conversation-popout"]')).toBeNull();
    expect(listRows[3].textContent).toContain('Discord Ops');
    expect(listRows[3].textContent).toContain('discord');

    // Footer contains only Cancel and Send (no Jump to DM button)
    const footer = el.shadowRoot?.querySelector('[slot="footer"]');
    expect(Array.from(footer?.children ?? []).map((b) => b.textContent?.trim())).toEqual([
      'Cancel',
      'Send',
    ]);
  });

  it('opens the agent DM via its row popout button, closes the dialog, and carries unsent draft', async () => {
    const el = await mount();
    (el as unknown as { messageText: string }).messageText = 'half-written DM';

    const nav = vi.fn();
    const closed = vi.fn();
    document.addEventListener('nav-click', nav);
    el.addEventListener('sl-request-close', closed);
    try {
      const dmPopout = rows(el)[0].querySelector<HTMLButtonElement>(
        '[data-testid="conversation-popout"]'
      )!;
      dmPopout.click();
      expect(el.open).toBe(false);
      expect(closed).toHaveBeenCalledTimes(1);
      expect(nav).toHaveBeenCalledTimes(1);
      expect((nav.mock.calls[0][0] as CustomEvent).detail).toEqual({ path: DM_PATH });
      expect(localStorage.getItem(DM_DRAFT_KEY)).toBe('half-written DM');
    } finally {
      document.removeEventListener('nav-click', nav);
    }
  });

  it('opens a shared group conversation via its row popout button with draft carried over', async () => {
    localStorage.setItem(TOPIC_DRAFT_KEY, 'earlier group draft');
    const el = await mount();
    (el as unknown as { messageText: string }).messageText = 'new thread note';

    const nav = vi.fn();
    const closed = vi.fn();
    document.addEventListener('nav-click', nav);
    el.addEventListener('sl-request-close', closed);
    try {
      const groupPopout = rows(el)[1].querySelector<HTMLButtonElement>(
        '[data-testid="conversation-popout"]'
      )!;
      groupPopout.click();
      expect(el.open).toBe(false);
      expect(closed).toHaveBeenCalledTimes(1);
      expect(nav).toHaveBeenCalledTimes(1);
      expect((nav.mock.calls[0][0] as CustomEvent).detail).toEqual({ path: TOPIC_PATH });
      expect(localStorage.getItem(TOPIC_DRAFT_KEY)).toBe('earlier group draft\n\nnew thread note');
    } finally {
      document.removeEventListener('nav-click', nav);
    }
  });

  it('leaves an existing draft alone when popping out with nothing typed', async () => {
    localStorage.setItem(DM_DRAFT_KEY, 'earlier draft');
    const el = await mount();
    const dmPopout = rows(el)[0].querySelector<HTMLButtonElement>(
      '[data-testid="conversation-popout"]'
    )!;
    dmPopout.click();
    expect(localStorage.getItem(DM_DRAFT_KEY)).toBe('earlier draft');
  });

  it('sends to POST /api/v1/chat/conversations/{topicId}/messages when a shared group thread is selected', async () => {
    const el = await mount();
    vi.mocked(apiFetch).mockClear();

    // Select Release Coordination
    const groupSelect = rows(el)[1].querySelector<HTMLButtonElement>('button.conversation-select')!;
    groupSelect.click();
    await el.updateComplete;

    expect(groupSelect.getAttribute('aria-checked')).toBe('true');
    expect(
      el.shadowRoot?.querySelector('[data-testid="group-mention-hint"]')?.textContent
    ).toContain('@my-agent');

    const accepted = vi.fn();
    el.addEventListener('message-accepted', accepted);

    (el as unknown as { messageText: string }).messageText = '@my-agent check rollout';
    await (el as unknown as { handleSend: () => Promise<void> }).handleSend();

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const [url, init] = vi.mocked(apiFetch).mock.calls[0] as [string, RequestInit];
    expect(url).toBe(`/api/v1/chat/conversations/${TOPIC_ID}/messages`);
    const body = JSON.parse(init.body as string) as { content: string };
    expect(body.content).toBe('@my-agent check rollout');
    expect(accepted).toHaveBeenCalledTimes(1);
    expect(el.open).toBe(false);
  });

  it('supports keyboard arrow navigation across selectable rows in the radiogroup', async () => {
    const el = await mount();
    const list = el.shadowRoot?.querySelector<HTMLElement>('[data-testid="conversation-list"]');
    const radios = Array.from(
      el.shadowRoot?.querySelectorAll<HTMLButtonElement>(
        'button.conversation-select[role="radio"]'
      ) ?? []
    );
    expect(radios).toHaveLength(3);

    radios[0].focus();
    radios[0].dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    await el.updateComplete;
    expect(radios[1].getAttribute('aria-checked')).toBe('true');

    radios[1].dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
    await el.updateComplete;
    expect(radios[2].getAttribute('aria-checked')).toBe('true');

    radios[2].dispatchEvent(new KeyboardEvent('keydown', { key: 'Home', bubbles: true }));
    await el.updateComplete;
    expect(radios[0].getAttribute('aria-checked')).toBe('true');
    expect(list).toBeTruthy();
  });

  it('shows loading state while fetching without blocking sending', async () => {
    let resolveConvs!: (res: Response) => void;
    vi.mocked(apiFetch).mockImplementation((url: unknown) => {
      if (typeof url === 'string' && url.startsWith('/api/v1/conversations')) {
        return new Promise<Response>((resolve) => {
          resolveConvs = resolve;
        });
      }
      return Promise.resolve(jsonResponse({ status: 'delivered' }));
    });

    const el = await mount(false);
    expect(el.shadowRoot?.querySelector('[data-testid="conversations-loading"]')).not.toBeNull();
    // DM row is immediately available
    expect(rows(el)).toHaveLength(1);
    expect(rows(el)[0].getAttribute('data-conversation-key')).toBe(DM_KEY);

    // Sending works while conversations are still loading
    (el as unknown as { messageText: string }).messageText = 'send while loading';
    await (el as unknown as { handleSend: () => Promise<void> }).handleSend();
    expect(apiFetch).toHaveBeenCalledWith(
      `/api/v1/agents/${AGENT}/message`,
      expect.objectContaining({ method: 'POST' })
    );
    expect(el.open).toBe(false);

    // Resolving late does not crash
    resolveConvs(jsonResponse({ conversations: [] }));
  });

  it('shows empty (DM only) state and does not block sending', async () => {
    vi.mocked(apiFetch).mockImplementation((url: unknown) => {
      if (typeof url === 'string' && url.startsWith('/api/v1/conversations')) {
        return Promise.resolve(jsonResponse({ conversations: [] }));
      }
      return Promise.resolve(jsonResponse({ status: 'delivered' }));
    });

    const el = await mount();
    expect(rows(el)).toHaveLength(1);
    expect(rows(el)[0].getAttribute('data-conversation-key')).toBe(DM_KEY);
    expect(el.shadowRoot?.querySelector('[data-testid="conversations-empty"]')).not.toBeNull();

    (el as unknown as { messageText: string }).messageText = 'dm only send';
    await (el as unknown as { handleSend: () => Promise<void> }).handleSend();
    expect(el.open).toBe(false);
  });

  it('shows error state with Retry and does not block sending', async () => {
    let failFirst = true;
    vi.mocked(apiFetch).mockImplementation((url: unknown) => {
      if (typeof url === 'string' && url.startsWith('/api/v1/conversations')) {
        if (failFirst) {
          failFirst = false;
          return Promise.resolve(jsonResponse({ error: { message: 'backend unavailable' } }, 500));
        }
        return Promise.resolve(jsonResponse({ conversations: [SAMPLE_CONVERSATIONS[0]] }));
      }
      return Promise.resolve(jsonResponse({ status: 'delivered' }));
    });

    const el = await mount();
    const errEl = el.shadowRoot?.querySelector('[data-testid="conversations-error"]');
    expect(errEl?.textContent).toContain('backend unavailable');
    // DM row is still present and selectable
    expect(rows(el)).toHaveLength(1);

    // Retry loads conversations
    const retryBtn = el.shadowRoot?.querySelector<HTMLElement>(
      '[data-testid="conversations-retry"]'
    );
    expect(retryBtn).not.toBeNull();
    retryBtn?.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="conversations-error"]')).toBeNull();
    });
    await el.updateComplete;
    expect(rows(el)).toHaveLength(2);

    // Sending works cleanly
    (el as unknown as { messageText: string }).messageText = 'after retry';
    await (el as unknown as { handleSend: () => Promise<void> }).handleSend();
    expect(el.open).toBe(false);
  });

  it('uses the userId property and updates once userId is passed in', async () => {
    currentUser.id = '';
    vi.mocked(apiFetch).mockImplementation((url: unknown) => {
      if (typeof url === 'string' && url.startsWith('/api/v1/conversations')) {
        return Promise.resolve(jsonResponse({ conversations: [] }));
      }
      return Promise.resolve(jsonResponse({ status: 'delivered' }));
    });

    const el = await mount();
    expect(rows(el)).toHaveLength(0);

    el.userId = USER;
    await el.updateComplete;
    expect(rows(el)).toHaveLength(1);
    expect(rows(el)[0].getAttribute('data-conversation-key')).toBe(DM_KEY);
  });

  it('prefers the userId property over the app-wide current user', async () => {
    currentUser.id = '33333333-3333-3333-3333-333333333333';
    const el = await mount();
    el.userId = USER;
    await el.updateComplete;
    const nav = vi.fn();
    document.addEventListener('nav-click', nav);
    try {
      rows(el)[0].querySelector<HTMLButtonElement>('[data-testid="conversation-popout"]')!.click();
      expect((nav.mock.calls[0][0] as CustomEvent).detail).toEqual({ path: DM_PATH });
    } finally {
      document.removeEventListener('nav-click', nav);
    }
  });
});

describe('scion-quick-message-dialog — client_timezone', () => {
  beforeEach(() => {
    flags.nativeChat = false;
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockImplementation(() => Promise.resolve(jsonResponse({})));
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setPreferredTimeZone('');
    vi.mocked(apiFetch).mockClear();
  });

  async function sendText(text: string): Promise<Record<string, unknown>> {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentId = 'agent-1';
    el.agentName = 'my-agent';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;
    const textarea = el.shadowRoot?.querySelector('sl-textarea') as HTMLElement & { value: string };
    textarea.value = text;
    textarea.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    const sendBtn = el.shadowRoot?.querySelector('sl-button[variant="primary"]') as HTMLElement;
    sendBtn.click();
    await vi.waitFor(() => {
      expect(vi.mocked(apiFetch)).toHaveBeenCalledTimes(1);
    });
    const init = vi.mocked(apiFetch).mock.calls[0][1] as RequestInit;
    return JSON.parse(init.body as string) as Record<string, unknown>;
  }

  it('includes browser-detected client_timezone when Display timezone is Auto', async () => {
    setPreferredTimeZone('');
    const body = await sendText('hello on auto');
    expect(body.client_timezone).toBe(browserTimeZone());
  });

  it('omits client_timezone when Display timezone is pinned', async () => {
    setPreferredTimeZone('Europe/Berlin');
    const body = await sendText('hello pinned');
    expect('client_timezone' in body).toBe(false);
  });
});
