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
 * Tests for per-mention delivery results (ptone/scion#2830) and
 * downgraded-interrupt indicators (ptone/scion#2832) on sent chat messages.
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';

class FakeStateManager extends EventTarget {
  currentScope: { type: string; userId: string } | null = null;
  getAgent(): undefined {
    return undefined;
  }
  clearAgents(): void {}
  setAgent(): void {}
}
const fakeStateManager = new FakeStateManager();
const apiFetch = vi.fn();

vi.mock('../../../client/main.js', async () => ({
  ...(await import('../../../client/__fixtures__/main-stub.js')),
  get stateManager() {
    return fakeStateManager;
  },
}));
vi.mock('../../../client/api.js', () => ({
  apiFetch: (...args: unknown[]) => apiFetch(...args) as unknown,
  extractApiError: () => Promise.resolve('error'),
}));
vi.mock('../../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));
vi.mock('../confirm-dialog.js', () => ({ showConfirm: vi.fn() }));

type ScionChatThread = import('./chat-thread.js').ScionChatThread;
type ScionChatMessage = import('./chat-message.js').ScionChatMessage;
type ChatSendDetail = import('./chat-composer.js').ChatSendDetail;

const KEY = 'topic-1';

function jsonResponse(body: Record<string, unknown>, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: () => Promise.resolve(body),
  } as unknown as Response;
}

async function mountThread(defaultAgent = 'primary-agent'): Promise<ScionChatThread> {
  const el = document.createElement('scion-chat-thread') as ScionChatThread;
  el.conversationKey = KEY;
  el.defaultAgent = defaultAgent;
  document.body.appendChild(el);
  await el.updateComplete;
  await vi.waitFor(() => expect(apiFetch).toHaveBeenCalled());
  for (let i = 0; i < 6; i++) {
    await Promise.resolve();
    await el.updateComplete;
  }
  return el;
}

async function triggerV2Send(
  el: ScionChatThread,
  detail: Partial<ChatSendDetail> & { text: string }
): Promise<void> {
  const onSuccess = vi.fn();
  const onError = vi.fn();
  const composer = el.shadowRoot?.querySelector('scion-chat-composer');
  expect(composer).toBeTruthy();
  composer!.dispatchEvent(
    new CustomEvent<ChatSendDetail>('chat-send', {
      detail: {
        text: detail.text,
        interrupt: detail.interrupt ?? false,
        mentions: detail.mentions ?? [],
        onSuccess,
        onError,
      },
      bubbles: true,
      composed: true,
    })
  );
  await vi.waitFor(() => expect(onSuccess).toHaveBeenCalled());
  for (let i = 0; i < 6; i++) {
    await Promise.resolve();
    await el.updateComplete;
  }
}

describe('scion-chat-message downgraded-interrupt indicator (#2832)', () => {
  beforeAll(async () => {
    await import('./chat-message.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('shows "Queued (not interrupted)" when interruptDowngraded is true on a dispatched message', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage & {
      interruptDowngraded: boolean;
    };
    el.body = 'urgent update';
    el.sender = 'user:me';
    el.fromAgent = false;
    el.dispatchState = 'dispatched';
    el.interruptDowngraded = true;
    document.body.appendChild(el);
    await el.updateComplete;

    const indicator = el.shadowRoot?.querySelector('.delivery-state.interrupt-downgraded');
    expect(indicator).toBeTruthy();
    expect(indicator?.textContent?.trim()).toContain('Queued (not interrupted)');
    expect(indicator?.querySelector('sl-icon')?.getAttribute('name')).toBe('clock');
  });

  it('does not show downgraded indicator when interruptDowngraded is false', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage & {
      interruptDowngraded: boolean;
    };
    el.body = 'urgent update';
    el.sender = 'user:me';
    el.fromAgent = false;
    el.dispatchState = 'dispatched';
    el.interruptDowngraded = false;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('.delivery-state.interrupt-downgraded')).toBeNull();
  });

  it('hides downgraded indicator on failed, deferred, agent, or deleted messages', async () => {
    for (const setup of [
      { dispatchState: 'failed', fromAgent: false, deletedAt: '' },
      { dispatchState: 'deferred', fromAgent: false, deletedAt: '' },
      { dispatchState: 'dispatched', fromAgent: true, deletedAt: '' },
      { dispatchState: 'dispatched', fromAgent: false, deletedAt: '2026-12-01T00:00:00Z' },
    ]) {
      const el = document.createElement('scion-chat-message') as ScionChatMessage & {
        interruptDowngraded: boolean;
      };
      el.body = 'test';
      el.sender = setup.fromAgent ? 'agent:bot' : 'user:me';
      el.fromAgent = setup.fromAgent;
      el.dispatchState = setup.dispatchState;
      el.deletedAt = setup.deletedAt;
      el.interruptDowngraded = true;
      document.body.appendChild(el);
      await el.updateComplete;

      expect(el.shadowRoot?.querySelector('.delivery-state.interrupt-downgraded')).toBeNull();
      el.remove();
    }
  });
});

describe('scion-chat-thread per-mention delivery results and downgraded interrupt (#2830, #2832)', () => {
  beforeAll(async () => {
    await import('./chat-thread.js');
  });

  beforeEach(() => {
    apiFetch.mockReset();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders no mention footer when all mentions were delivered', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-all-ok',
              content: 'hello @primary-agent @ok-agent @helper-agent @alice',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [
                { slug: 'primary-agent', status: 'delivered' },
                { slug: 'ok-agent', status: 'delivered' },
                { slug: 'helper-agent', status: 'delivered', interrupted: true },
                { slug: 'alice', status: 'not_found' },
              ],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'hello @primary-agent @ok-agent @helper-agent @alice',
      mentions: ['primary-agent', 'ok-agent', 'helper-agent', 'alice'],
    });

    expect(el.shadowRoot?.querySelector('.mention-results')).toBeNull();
  });

  it('renders only non-success mention results for a mix of delivered, deferred, failed, and not_found', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-1',
              content: 'hello @primary-agent @ok-agent @def-agent @err-agent @alice',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [
                { slug: 'primary-agent', status: 'delivered' },
                { slug: 'ok-agent', status: 'delivered' },
                { slug: 'def-agent', status: 'deferred' },
                {
                  slug: 'err-agent',
                  status: 'error',
                  error: 'Agent unreachable (suspended)',
                },
                { slug: 'alice', status: 'not_found' },
              ],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'hello @primary-agent @ok-agent @def-agent @err-agent @alice',
      mentions: ['primary-agent', 'ok-agent', 'def-agent', 'err-agent', 'alice'],
    });

    const footer = el.shadowRoot?.querySelector('.mention-results');
    expect(footer).toBeTruthy();

    // Delivered mentions and "Also notified:" list are omitted.
    expect(footer?.querySelector('.mention-delivered-group')).toBeNull();
    expect(footer?.textContent).not.toContain('Also notified');
    expect(footer?.textContent).not.toContain('@ok-agent');
    expect(footer?.textContent).not.toContain('@primary-agent');

    // Deferred mention shown with distinct badge and text.
    const deferredBadge = footer?.querySelector('.mention-badge.mention-deferred');
    expect(deferredBadge).toBeTruthy();
    expect(deferredBadge?.textContent).toContain('@def-agent');
    expect(deferredBadge?.textContent).toContain('deferred');

    // Failed mention shown with distinct badge, text, and reason.
    const failedBadge = footer?.querySelector('.mention-badge.mention-failed');
    expect(failedBadge).toBeTruthy();
    expect(failedBadge?.textContent).toContain('@err-agent');
    expect(failedBadge?.textContent).toContain('failed');
    expect(failedBadge?.textContent).toContain('Agent unreachable (suspended)');

    // Human / unknown not_found mention must not be rendered as failed.
    expect(footer?.textContent).not.toContain('@alice');
  });

  it('renders deferred mention footer with its badge and no "Also notified" list', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-deferred-only',
              content: 'check @reinc-agent',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [{ slug: 'reinc-agent', status: 'deferred' }],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'check @reinc-agent',
      mentions: ['reinc-agent'],
    });

    const footer = el.shadowRoot?.querySelector('.mention-results');
    expect(footer).toBeTruthy();
    expect(footer?.querySelector('.mention-delivered-group')).toBeNull();
    expect(footer?.textContent).not.toContain('Also notified');
    expect(footer?.querySelector('.mention-badge.mention-deferred')?.textContent).toContain(
      '@reinc-agent'
    );
    expect(footer?.querySelector('.mention-badge.mention-failed')).toBeNull();
  });

  it('renders held mention footer with queued-until-resume badge and no "Also notified" list', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-held-only',
              content: 'check @suspended-agent',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [{ slug: 'suspended-agent', status: 'held' }],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'check @suspended-agent',
      mentions: ['suspended-agent'],
    });

    const footer = el.shadowRoot?.querySelector('.mention-results');
    expect(footer).toBeTruthy();
    expect(footer?.querySelector('.mention-delivered-group')).toBeNull();
    expect(footer?.textContent).not.toContain('Also notified');
    const heldBadge = footer?.querySelector('.mention-badge.mention-held');
    expect(heldBadge).toBeTruthy();
    const heldText = heldBadge?.textContent?.replace(/\s+/g, ' ').trim();
    expect(heldText).toContain('@suspended-agent');
    expect(heldText).toContain('queued until it resumes');
    expect(heldText).not.toContain('not interrupted');
    expect(footer?.querySelector('.mention-status-queued')).toBeNull();
    expect(footer?.querySelector('.mention-badge.mention-deferred')).toBeNull();
    expect(footer?.querySelector('.mention-badge.mention-failed')).toBeNull();
  });

  it('renders held mention with interrupted: false as a single badge noting it was not interrupted', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-held-not-interrupted',
              content: 'urgent @suspended-agent',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [{ slug: 'suspended-agent', status: 'held', interrupted: false }],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'urgent @suspended-agent',
      interrupt: true,
      mentions: ['suspended-agent'],
    });

    const footer = el.shadowRoot?.querySelector('.mention-results');
    expect(footer).toBeTruthy();
    expect(footer?.querySelectorAll('.mention-badge')).toHaveLength(1);
    const heldBadge = footer?.querySelector('.mention-badge.mention-held');
    expect(heldBadge).toBeTruthy();
    const heldText = heldBadge?.textContent?.replace(/\s+/g, ' ').trim();
    expect(heldText).toContain('@suspended-agent');
    expect(heldText).toContain('queued until it resumes (not interrupted)');
    expect(footer?.querySelector('.mention-status-queued')).toBeNull();
  });

  it('renders only held mention for a mix of delivered and held mentions', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-mixed-held',
              content: 'ping @primary-agent @ok-agent @suspended-agent',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [
                { slug: 'primary-agent', status: 'delivered' },
                { slug: 'ok-agent', status: 'delivered' },
                { slug: 'suspended-agent', status: 'held' },
              ],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'ping @primary-agent @ok-agent @suspended-agent',
      mentions: ['primary-agent', 'ok-agent', 'suspended-agent'],
    });

    const footer = el.shadowRoot?.querySelector('.mention-results');
    expect(footer).toBeTruthy();
    expect(footer?.querySelector('.mention-delivered-group')).toBeNull();
    expect(footer?.textContent).not.toContain('Also notified');
    expect(footer?.textContent).not.toContain('@primary-agent');
    expect(footer?.textContent).not.toContain('@ok-agent');
    const heldBadge = footer?.querySelector('.mention-badge.mention-held');
    expect(heldBadge).toBeTruthy();
    expect(heldBadge?.textContent?.replace(/\s+/g, ' ').trim()).toContain('@suspended-agent');
    expect(heldBadge?.textContent?.replace(/\s+/g, ' ').trim()).toContain(
      'queued until it resumes'
    );
  });

  it('renders failed mention footer with its badge and no "Also notified" list', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-failed-only',
              content: 'check @unauth-agent',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [
                { slug: 'unauth-agent', status: 'unauthorized', error: 'insufficient permissions' },
              ],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'check @unauth-agent',
      mentions: ['unauth-agent'],
    });

    const footer = el.shadowRoot?.querySelector('.mention-results');
    expect(footer).toBeTruthy();
    expect(footer?.querySelector('.mention-delivered-group')).toBeNull();
    expect(footer?.textContent).not.toContain('Also notified');
    const failedBadge = footer?.querySelector('.mention-badge.mention-failed');
    expect(failedBadge?.textContent).toContain('@unauth-agent');
    expect(failedBadge?.textContent).toContain('insufficient permissions');
    expect(footer?.querySelector('.mention-badge.mention-deferred')).toBeNull();
  });

  it('surfaces downgraded interrupt on primary message and secondary mentions when interrupted is false', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-int-downgraded',
              content: 'stop @queued-mention @running-mention',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              interrupted: false,
              mentions: [
                { slug: 'queued-mention', status: 'delivered', interrupted: false },
                { slug: 'running-mention', status: 'delivered', interrupted: true },
              ],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'stop @queued-mention @running-mention',
      interrupt: true,
      mentions: ['queued-mention', 'running-mention'],
    });

    const msgEl = el.shadowRoot?.querySelector('scion-chat-message#msg-msg-int-downgraded') as
      | (ScionChatMessage & { interruptDowngraded: boolean })
      | null;
    expect(msgEl).toBeTruthy();
    expect(msgEl?.interruptDowngraded).toBe(true);
    await msgEl?.updateComplete;
    expect(
      msgEl?.shadowRoot?.querySelector('.delivery-state.interrupt-downgraded')?.textContent
    ).toContain('Queued (not interrupted)');

    const footer = el.shadowRoot?.querySelector('.mention-results');
    expect(footer).toBeTruthy();
    expect(footer?.querySelector('.mention-delivered-group')).toBeNull();
    expect(footer?.textContent).not.toContain('Also notified');
    expect(footer?.textContent).not.toContain('@running-mention');
    const queuedMention = footer?.querySelector('.mention-status-queued');
    expect(queuedMention).toBeTruthy();
    expect(queuedMention?.textContent?.replace(/\s+/g, ' ').trim()).toContain('@queued-mention');
    expect(queuedMention?.textContent?.replace(/\s+/g, ' ').trim()).toContain(
      'queued (not interrupted)'
    );
  });

  it('does not show downgraded interrupt when interrupted is true', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-int-applied',
              content: 'stop now',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              interrupted: true,
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'stop now',
      interrupt: true,
    });

    const msgEl = el.shadowRoot?.querySelector('scion-chat-message#msg-msg-int-applied') as
      | (ScionChatMessage & { interruptDowngraded: boolean })
      | null;
    expect(msgEl).toBeTruthy();
    expect(msgEl?.interruptDowngraded).toBe(false);
  });

  it('hides mention results footer once a sent message is deleted', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-mentions-deleted',
              content: 'ping @ok-agent @err-agent',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
              mentions: [
                { slug: 'ok-agent', status: 'delivered' },
                { slug: 'err-agent', status: 'error', error: 'Agent unreachable' },
              ],
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'ping @ok-agent @err-agent',
      mentions: ['ok-agent', 'err-agent'],
    });

    expect(el.shadowRoot?.querySelector('.mention-results')).toBeTruthy();

    fakeStateManager.dispatchEvent(
      new CustomEvent('chat-message-deleted', {
        detail: {
          data: {
            conversationKey: KEY,
            messageId: 'msg-mentions-deleted',
            deletedAt: '2026-12-03T09:05:00Z',
          },
        },
      })
    );
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('.mention-results')).toBeNull();
  });

  it('handles older server responses omitting mentions and interrupted without error', async () => {
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.includes('/messages')) {
        return Promise.resolve(
          jsonResponse(
            {
              id: 'msg-legacy-server',
              content: 'urgent ping @other-agent',
              sender: 'user:me',
              senderId: 'u1',
              type: 'chat',
              createdAt: '2026-12-03T09:00:00Z',
              dispatchState: 'dispatched',
            },
            201
          )
        );
      }
      return Promise.resolve(jsonResponse({ messages: [], nextCursor: null }));
    });

    const el = await mountThread('primary-agent');
    await triggerV2Send(el, {
      text: 'urgent ping @other-agent',
      interrupt: true,
      mentions: ['other-agent'],
    });

    const msgEl = el.shadowRoot?.querySelector('scion-chat-message#msg-msg-legacy-server') as
      | (ScionChatMessage & { interruptDowngraded: boolean })
      | null;
    expect(msgEl).toBeTruthy();
    expect(msgEl?.interruptDowngraded).toBe(false);
    await msgEl?.updateComplete;
    expect(msgEl?.shadowRoot?.querySelector('.delivery-state.interrupt-downgraded')).toBeNull();
    expect(el.shadowRoot?.querySelector('.mention-results')).toBeNull();
  });
});
