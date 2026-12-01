/**
 * Tests for <scion-quick-message-dialog>: cross-project label and the
 * "Open agent DM" footer button.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

vi.mock('../../client/api.js', () => ({
  apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  extractApiError: vi.fn(() => Promise.resolve('Error')),
}));

vi.mock('../../shared/message-mode.js', () => ({
  getDenialMessage: vi.fn(() => 'denied'),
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

describe('scion-quick-message-dialog', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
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
    const { apiFetch } = await import('../../client/api.js');
    vi.mocked(apiFetch).mockClear();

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
    vi.mocked(apiFetch).mockClear();
  });
});

describe('scion-quick-message-dialog — Open agent DM', () => {
  const AGENT = '11111111-1111-1111-1111-111111111111';
  const USER = '22222222-2222-2222-2222-222222222222';
  const DM_KEY = `dm:agent:${AGENT}:user:${USER}`;
  const DM_PATH = `/chat/dm/${encodeURIComponent(DM_KEY)}`;
  const DRAFT_KEY = `scion-chat-draft-${DM_KEY}`;

  beforeEach(() => {
    document.body.innerHTML = '';
    localStorage.clear();
    currentUser.id = USER;
    flags.nativeChat = true;
  });

  afterEach(() => {
    document.body.innerHTML = '';
    localStorage.clear();
  });

  async function mount(): Promise<ScionQuickMessageDialog> {
    const el = document.createElement('scion-quick-message-dialog') as ScionQuickMessageDialog;
    el.agentId = AGENT;
    el.agentName = 'my-agent';
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  function dmButton(el: ScionQuickMessageDialog): HTMLElement | null {
    return el.shadowRoot?.querySelector<HTMLElement>('sl-button.open-dm') ?? null;
  }

  it('renders the button in the footer, before Cancel and Send', async () => {
    const el = await mount();
    const btn = dmButton(el);
    expect(btn?.textContent?.trim()).toBe('Open agent DM');
    const footer = el.shadowRoot?.querySelector('[slot="footer"]');
    expect(footer?.firstElementChild).toBe(btn);
    const actions = footer?.querySelector('.dialog-footer-actions');
    expect(Array.from(actions?.children ?? []).map((b) => b.textContent?.trim())).toEqual([
      'Cancel',
      'Send',
    ]);
  });

  it('closes the dialog and navigates to the agent DM', async () => {
    const el = await mount();
    const nav = vi.fn();
    const closed = vi.fn();
    document.addEventListener('nav-click', nav);
    el.addEventListener('sl-request-close', closed);
    try {
      dmButton(el)!.click();
      expect(el.open).toBe(false);
      expect(closed).toHaveBeenCalledTimes(1);
      expect(nav).toHaveBeenCalledTimes(1);
      expect((nav.mock.calls[0][0] as CustomEvent).detail).toEqual({ path: DM_PATH });
    } finally {
      document.removeEventListener('nav-click', nav);
    }
  });

  it('carries unsent text into the DM draft', async () => {
    const el = await mount();
    (el as unknown as { messageText: string }).messageText = 'half-written';
    dmButton(el)!.click();
    expect(localStorage.getItem(DRAFT_KEY)).toBe('half-written');
  });

  it('appends unsent text to an existing DM draft', async () => {
    localStorage.setItem(DRAFT_KEY, 'earlier draft');
    const el = await mount();
    (el as unknown as { messageText: string }).messageText = 'new text';
    dmButton(el)!.click();
    expect(localStorage.getItem(DRAFT_KEY)).toBe('earlier draft\n\nnew text');
  });

  it('leaves an existing DM draft alone when nothing was typed', async () => {
    localStorage.setItem(DRAFT_KEY, 'earlier draft');
    const el = await mount();
    dmButton(el)!.click();
    expect(localStorage.getItem(DRAFT_KEY)).toBe('earlier draft');
  });

  it('is hidden when native chat is disabled', async () => {
    flags.nativeChat = false;
    const el = await mount();
    expect(dmButton(el)).toBeNull();
  });

  it('is hidden when the signed-in user is unknown', async () => {
    currentUser.id = '';
    const el = await mount();
    expect(dmButton(el)).toBeNull();
  });

  it('uses the userId property and appears once the user is passed in', async () => {
    currentUser.id = '';
    const el = await mount();
    expect(dmButton(el)).toBeNull();
    el.userId = USER;
    await el.updateComplete;
    const nav = vi.fn();
    document.addEventListener('nav-click', nav);
    try {
      dmButton(el)!.click();
      expect((nav.mock.calls[0][0] as CustomEvent).detail).toEqual({ path: DM_PATH });
    } finally {
      document.removeEventListener('nav-click', nav);
    }
  });

  it('prefers the userId property over the app-wide current user', async () => {
    currentUser.id = '33333333-3333-3333-3333-333333333333';
    const el = await mount();
    el.userId = USER;
    await el.updateComplete;
    const nav = vi.fn();
    document.addEventListener('nav-click', nav);
    try {
      dmButton(el)!.click();
      expect((nav.mock.calls[0][0] as CustomEvent).detail).toEqual({ path: DM_PATH });
    } finally {
      document.removeEventListener('nav-click', nav);
    }
  });
});

describe('scion-quick-message-dialog — client_timezone', () => {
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
