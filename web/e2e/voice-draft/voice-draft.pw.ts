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
 * Offline Chromium Playwright acceptance suite for the narrowed read-only
 * Voice Mode Draft card (Cancel & Dismiss only), O5 capability negotiation,
 * focus invariants, and Finish/UNKNOWN copy (ptone/scion#12555 slice G6).
 *
 * All steps run against a controlled mock Hub (HTTP route mocks + in-page
 * MockWebSocket for /api/v1/voice/ws). Zero real audio, provider, or credentials.
 */

import { test, expect, type Page } from '@playwright/test';
import { installEventSourceStub } from '../event-source-stub.js';

interface MockHubControl {
  readonly sockets: Array<{
    sent: string[];
    receive: (msg: object) => void;
    drop: (code?: number, reason?: string) => void;
  }>;
  readonly readyOptions: {
    draft?: boolean;
    recall?: boolean;
    autoTurns?: boolean;
    sessionId?: string;
  };
}

declare global {
  interface Window {
    __mockVoiceHub?: MockHubControl;
  }
}

interface SetupOptions {
  draftGranted?: boolean;
  recallGranted?: boolean;
  autoTurnsGranted?: boolean;
  voiceTurnDetection?: 'manual' | 'auto';
  sessionId?: string;
  agents?: Array<{ id: string; name: string; projectSlug: string }>;
  onRestDelegateSend?: () => void;
}

async function setupVoiceMockHub(page: Page, opts: SetupOptions = {}): Promise<void> {
  const {
    draftGranted = true,
    recallGranted = false,
    autoTurnsGranted = false,
    voiceTurnDetection = 'manual',
    sessionId = 'vs_e2e_1',
    agents = [
      { id: '11111111-1111-1111-1111-111111111111', name: 'Build', projectSlug: 'Atlas' },
      { id: '22222222-2222-2222-2222-222222222222', name: 'Ops', projectSlug: 'Core' },
    ],
    onRestDelegateSend,
  } = opts;

  await installEventSourceStub(page);

  await page.addInitScript(
    (cfg: { draft: boolean; recall: boolean; autoTurns: boolean; sessionId: string }) => {
      window.__SCION_FEATURES__ = {
        'hub.voice_mode': true,
      };

      // Synthetic silent MediaStream so toolbar mic activation works in headless Chromium with zero real audio.
      if (navigator.mediaDevices) {
        navigator.mediaDevices.getUserMedia = (): Promise<MediaStream> => {
          const ctx = new AudioContext();
          const dest = ctx.createMediaStreamDestination();
          return Promise.resolve(dest.stream);
        };
      }

      const RealWebSocket = window.WebSocket;
      const control: MockHubControl = {
        sockets: [],
        readyOptions: {
          draft: cfg.draft,
          recall: cfg.recall,
          autoTurns: cfg.autoTurns,
          sessionId: cfg.sessionId,
        },
      };
      window.__mockVoiceHub = control;

      class MockVoiceWebSocket extends EventTarget {
        static readonly CONNECTING = 0;
        static readonly OPEN = 1;
        static readonly CLOSING = 2;
        static readonly CLOSED = 3;
        readonly CONNECTING = 0;
        readonly OPEN = 1;
        readonly CLOSING = 2;
        readonly CLOSED = 3;

        url: string;
        protocol = 'scion.voice.v1.feed';
        binaryType: BinaryType = 'arraybuffer';
        readyState = 0;
        onopen: ((ev: Event) => void) | null = null;
        onmessage: ((ev: MessageEvent) => void) | null = null;
        onerror: ((ev: Event) => void) | null = null;
        onclose: ((ev: CloseEvent) => void) | null = null;

        private readonly record: {
          sent: string[];
          receive: (msg: object) => void;
          drop: (code?: number, reason?: string) => void;
        };

        constructor(url: string | URL) {
          super();
          this.url = String(url);
          this.record = {
            sent: [],
            receive: (msg: object) => {
              if (this.readyState !== 1) return;
              const ev = new MessageEvent('message', { data: JSON.stringify(msg) });
              this.onmessage?.(ev);
            },
            drop: (code = 1006, reason = 'network_drop') => {
              if (this.readyState === 3) return;
              this.readyState = 3;
              const ev = new CloseEvent('close', { code, reason });
              this.onclose?.(ev);
            },
          };
          control.sockets.push(this.record);

          setTimeout(() => {
            if (this.readyState !== 0) return;
            this.readyState = 1;
            this.onopen?.(new Event('open'));
          }, 10);
        }

        send(data: string | ArrayBuffer | ArrayBufferView): void {
          if (typeof data !== 'string') return;
          this.record.sent.push(data);
          let parsed: { type?: string };
          try {
            parsed = JSON.parse(data) as { type?: string };
          } catch {
            return;
          }
          if (parsed.type === 'session.hello') {
            const caps: string[] = [];
            if (control.readyOptions.draft) caps.push('draft');
            if (control.readyOptions.recall) caps.push('recall');
            if (control.readyOptions.autoTurns) caps.push('auto_turns');
            setTimeout(() => {
              this.record.receive({
                v: 1,
                type: 'session.ready',
                session_id: control.readyOptions.sessionId ?? 'vs_e2e_1',
                epoch: 1,
                audio: {
                  encoding: 'pcm16',
                  sample_rate_hz: 24000,
                  channels: 1,
                  frame_duration_ms: 20,
                },
                credit_window_frames: 12,
                idle_timeout_ms: 60000,
                pending_count: 0,
                reconciled: true,
                ...(control.readyOptions.draft ? { draft: true } : {}),
                ...(control.readyOptions.recall ? { recall: true } : {}),
                ...(control.readyOptions.autoTurns ? { auto_turns: true } : {}),
                ...(caps.length > 0 ? { capabilities: caps } : {}),
              });
            }, 10);
          }
        }

        close(code = 1000, reason = 'client_exit'): void {
          if (this.readyState === 3) return;
          this.readyState = 3;
          this.onclose?.(new CloseEvent('close', { code, reason }));
        }
      }

      const PatchedWebSocket = function (
        this: unknown,
        url: string | URL,
        protocols?: string | string[]
      ) {
        const s = String(url);
        if (s.includes('/api/v1/voice/ws')) {
          return new MockVoiceWebSocket(url);
        }
        return new RealWebSocket(url, protocols);
      } as unknown as typeof WebSocket;
      Object.assign(PatchedWebSocket, {
        CONNECTING: 0,
        OPEN: 1,
        CLOSING: 2,
        CLOSED: 3,
      });
      window.WebSocket = PatchedWebSocket;
    },
    {
      draft: draftGranted,
      recall: recallGranted,
      autoTurns: autoTurnsGranted,
      sessionId,
    }
  );

  await page.route('**/auth/me', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        id: 'user-1',
        email: 'alice@example.test',
        name: 'Alice',
        role: 'admin',
        preferences: {
          voiceMode: 'toggle_talk',
          voiceTurnDetection,
        },
      }),
    })
  );

  await page.route('**/api/**', async (route) => {
    const url = new URL(route.request().url());
    const p = url.pathname;

    if (p === '/api/v1/system/status') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: '{"complete":true}',
      });
    }
    if (p === '/api/v1/settings/public') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ appName: 'Scion', onboardingComplete: true }),
      });
    }
    if (p === '/api/v1/experiments') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          experiments: {
            'hub.voice_mode': true,
          },
        }),
      });
    }
    if (p === '/api/v1/delegate/replies') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ replies: [] }),
      });
    }
    if (p === '/api/v1/delegate/interactions') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ dispatches: [], completedReplies: [] }),
      });
    }
    if (p === '/api/v1/agents') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ agents }),
      });
    }
    if (p === '/api/v1/delegate/messages') {
      onRestDelegateSend?.();
      return route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'REST delegate send forbidden from voice blank composer' }),
      });
    }
    if (p === '/api/v1/notifications') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ notifications: [] }),
      });
    }
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: '{}',
    });
  });
}

async function openVoiceAndConnect(page: Page, keepMicOn = false): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-page-voice')).toBeVisible();
  const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
  await expect(micBtn).toBeVisible();
  await micBtn.click();
  await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
  if (!keepMicOn) {
    await micBtn.click();
  }
}

async function receiveFrame(page: Page, msg: object, socketIndex = -1): Promise<void> {
  await page.evaluate(
    ({ frame, idx }) => {
      const sockets = window.__mockVoiceHub?.sockets ?? [];
      const target = idx < 0 ? sockets[sockets.length - 1] : sockets[idx];
      if (!target) throw new Error('No mock voice socket available');
      target.receive(frame);
    },
    { frame: msg, idx: socketIndex }
  );
}

async function dropSocket(
  page: Page,
  socketIndex = -1,
  code = 1006,
  reason = 'network_drop'
): Promise<void> {
  await page.evaluate(
    ({ idx, closeCode, closeReason }) => {
      const sockets = window.__mockVoiceHub?.sockets ?? [];
      const target = idx < 0 ? sockets[sockets.length - 1] : sockets[idx];
      target?.drop(closeCode, closeReason);
    },
    { idx: socketIndex, closeCode: code, closeReason: reason }
  );
}

async function setNextSessionId(page: Page, sessionId: string): Promise<void> {
  await page.evaluate((id) => {
    if (window.__mockVoiceHub) {
      window.__mockVoiceHub.readyOptions.sessionId = id;
    }
  }, sessionId);
}

async function getAllSentFrames(page: Page): Promise<Array<Record<string, unknown>>> {
  return page.evaluate(() => {
    const sockets = window.__mockVoiceHub?.sockets ?? [];
    const all: Array<Record<string, unknown>> = [];
    for (const sock of sockets) {
      for (const raw of sock.sent) {
        all.push(JSON.parse(raw) as Record<string, unknown>);
      }
    }
    return all;
  });
}

async function getSentFrames(
  page: Page,
  socketIndex = -1
): Promise<Array<Record<string, unknown>>> {
  return page.evaluate((idx) => {
    const sockets = window.__mockVoiceHub?.sockets ?? [];
    const target = idx < 0 ? sockets[sockets.length - 1] : sockets[idx];
    if (!target) return [];
    return target.sent.map((s) => JSON.parse(s) as Record<string, unknown>);
  }, socketIndex);
}

function draftMsg(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    v: 1,
    type: 'draft.update',
    epoch: 1,
    draft_id: 'dr_1',
    revision: 1,
    seq: 1,
    state: 'draft',
    recipient_label: 'Build',
    project_label: 'Atlas',
    body: 'The test passed',
    actions: ['send', 'edit', 'cancel'],
    token: 'tok_1',
    request_id: '',
    ...overrides,
  };
}

test.describe('Voice Mode read-only Draft card acceptance suite', () => {
  test('renders read-only Draft card with Cancel & Dismiss only, handles Cancel and Dismiss-while-pending', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // No blank composer button on the voice page
    await expect(page.locator('scion-page-voice [data-voice-compose-btn]')).toHaveCount(0);

    await receiveFrame(page, draftMsg());
    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_1"]');
    await expect(card).toBeVisible();
    await expect(card.locator('[data-draft-heading]')).toContainText('Draft · Not sent');
    await expect(card.locator('[data-draft-recipient]')).toContainText('Build');
    await expect(card.locator('[data-draft-project]')).toContainText('Atlas');
    await expect(card.locator('[data-draft-body]')).toContainText('The test passed');

    // W5: Send, Edit, Cancel, and Dismiss exist; Check status and Compose remain absent in draft state
    await expect(card.locator('[data-draft-send]')).toBeVisible();
    await expect(card.locator('[data-draft-edit]')).toBeVisible();
    await expect(card.locator('[data-draft-cancel]')).toBeVisible();
    await expect(card.locator('[data-draft-dismiss]')).toBeVisible();
    await expect(card.locator('[data-draft-check-status]')).toHaveCount(0);
    await expect(card.locator('[data-draft-open-composer]')).toHaveCount(0);

    // User-initiated Cancel emits draft.action(cancel) and focuses card container on terminal canceled
    await card.locator('[data-draft-cancel]').focus();
    await card.locator('[data-draft-cancel]').click();

    const sent = await getSentFrames(page);
    const cancelFrames = sent.filter((f) => f.type === 'draft.action' && f.action === 'cancel');
    expect(cancelFrames).toHaveLength(1);
    const cancelActionId = String(cancelFrames[0].action_id);

    // While Cancel is pending, Cancel is disabled ("Canceling…") and Dismiss remains enabled
    await expect(card.locator('[data-draft-cancel]')).toHaveAttribute('aria-disabled', 'true');
    await expect(card.locator('[data-draft-dismiss]')).not.toHaveAttribute('aria-disabled', 'true');

    await receiveFrame(
      page,
      draftMsg({
        seq: 2,
        state: 'canceled',
        cancel_reason: 'user',
        actions: [],
        last_action: { action_id: cancelActionId, outcome: 'ok' },
      })
    );
    await expect(card.locator('[data-draft-heading]')).toContainText('Canceled · Not sent');
    await expect(card.locator('[data-draft-cancel]')).toHaveCount(0);
    await expect(card.locator('[data-draft-dismiss]')).toHaveCount(0);
    await expect(card).toBeFocused();

    // Second draft: Dismiss while Cancel is pending succeeds and focuses feed heading (never mic)
    await receiveFrame(page, draftMsg({ draft_id: 'dr_2', seq: 1 }));
    const card2 = page.locator('scion-voice-draft-card [data-draft-card="dr_2"]');
    await expect(card2).toBeVisible();
    await card2.locator('[data-draft-cancel]').click();
    await card2.locator('[data-draft-dismiss]').click();
    await expect(card2).toHaveCount(0);
    await expect(page.locator('scion-page-voice [data-voice-feed-heading]')).toBeFocused();

    const sentAfter = await getSentFrames(page);
    const draftActions = sentAfter.filter((f) => f.type === 'draft.action');
    expect(draftActions.every((f) => f.action === 'cancel' || f.action === 'dismiss')).toBe(true);
  });

  test('Hub-initiated superseded and withdrawn cancels never move focus even when focus is inside the card', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    await receiveFrame(page, draftMsg({ draft_id: 'dr_sup', seq: 1 }));
    const supCard = page.locator('scion-voice-draft-card [data-draft-card="dr_sup"]');
    await expect(supCard).toBeVisible();
    await supCard.locator('[data-draft-cancel]').focus();
    await expect(supCard.locator('[data-draft-cancel]')).toBeFocused();

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_sup',
        seq: 2,
        state: 'canceled',
        cancel_reason: 'superseded',
        actions: [],
      })
    );
    await expect(supCard.locator('[data-draft-heading]')).toContainText(
      'Replaced by a newer draft · Not sent'
    );
    await expect(supCard).not.toBeFocused();

    await receiveFrame(page, draftMsg({ draft_id: 'dr_wd', seq: 1 }));
    const wdCard = page.locator('scion-voice-draft-card [data-draft-card="dr_wd"]');
    await expect(wdCard).toBeVisible();
    await wdCard.locator('[data-draft-dismiss]').focus();
    await expect(wdCard.locator('[data-draft-dismiss]')).toBeFocused();

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_wd',
        seq: 2,
        state: 'canceled',
        cancel_reason: 'withdrawn',
        actions: [],
      })
    );
    await expect(wdCard.locator('[data-draft-heading]')).toContainText('Withdrawn · Not sent');
    await expect(wdCard).not.toBeFocused();
  });

  test('renders terminal/recovery states, preserves labels across reconnect, and labels UNKNOWN dispatches', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // Sending -> transport drop -> delivery_unconfirmed -> reconnect empty-label snapshot preserves To/Project/Message
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_rec',
        seq: 1,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Deploy branch v2',
      })
    );
    const recCard = page.locator('scion-voice-draft-card [data-draft-card="dr_rec"]');
    await expect(recCard.locator('[data-draft-heading]')).toContainText('Sending…');

    await dropSocket(page);
    await expect(recCard.locator('[data-draft-heading]')).toContainText(
      'Delivery unconfirmed. It may or may not have been sent.'
    );
    await expect(recCard.locator('[data-draft-dismiss]')).toBeVisible();
    await expect(recCard.locator('[data-draft-check-status]')).toBeVisible();

    // Reconnect and receive synthesized snapshot with empty labels/body
    const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_rec',
        seq: 2,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        token: '',
        actions: ['dismiss'],
      })
    );
    await expect(recCard.locator('[data-draft-recipient]')).toContainText('Build');
    await expect(recCard.locator('[data-draft-project]')).toContainText('Atlas');
    await expect(recCard.locator('[data-draft-body]')).toContainText('Deploy branch v2');

    // Expired, failed (unavailable & rate_limited), accepted
    await receiveFrame(
      page,
      draftMsg({ draft_id: 'dr_exp', seq: 1, state: 'expired', actions: [] })
    );
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_exp"] [data-draft-heading]')
    ).toContainText('Expired · Not sent');

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_rl',
        seq: 1,
        state: 'failed',
        failure_code: 'rate_limited',
        actions: [],
      })
    );
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_rl"] [data-draft-heading]')
    ).toContainText('Not sent · Too many messages, try again shortly');

    await receiveFrame(
      page,
      draftMsg({ draft_id: 'dr_ok', seq: 1, state: 'accepted', actions: [] })
    );
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_ok"] [data-draft-heading]')
    ).toContainText('Sent to Build · Atlas');

    // UNKNOWN tool.result dispatch badge reads "Delivery unconfirmed"
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_unk_1',
      outcome: 'unknown',
      recipient: 'Build',
      project: 'Atlas',
    });
    await expect(
      page.locator('scion-page-voice [data-receipt-outcome="unknown"] .outcome-badge')
    ).toContainText('Delivery unconfirmed');
  });

  test('two-tab isolation (B8): draft in tab 1 never appears in tab 2', async ({ context }) => {
    const tab1 = await context.newPage();
    const tab2 = await context.newPage();
    await setupVoiceMockHub(tab1, { draftGranted: true, sessionId: 'vs_tab_1' });
    await setupVoiceMockHub(tab2, { draftGranted: true, sessionId: 'vs_tab_2' });
    await openVoiceAndConnect(tab1);
    await openVoiceAndConnect(tab2);

    await receiveFrame(tab1, draftMsg({ draft_id: 'dr_tab1_only' }));
    await expect(
      tab1.locator('scion-voice-draft-card [data-draft-card="dr_tab1_only"]')
    ).toBeVisible();
    await expect(tab2.locator('scion-voice-draft-card')).toHaveCount(0);

    await tab1.close();
    await tab2.close();
  });

  test('accessibility, reduced motion, 390px narrow layout, and single mic control visibility', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.emulateMedia({ reducedMotion: 'reduce' });
    await setupVoiceMockHub(page, {
      draftGranted: true,
      autoTurnsGranted: true,
      voiceTurnDetection: 'auto',
    });
    await openVoiceAndConnect(page, true);

    // Single mic control remains visible while draft is open
    const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
    await expect(micBtn).toBeVisible();
    await expect(micBtn).toHaveAttribute('aria-pressed', 'true');

    await receiveFrame(page, draftMsg({ draft_id: 'dr_a11y', seq: 1, state: 'draft' }));
    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_a11y"]');
    await expect(card).toBeVisible();
    await expect(micBtn).toBeVisible();

    // Stacked buttons >= 44px touch target at 390px
    const cancelBox = await card.locator('[data-draft-cancel]').boundingBox();
    const dismissBox = await card.locator('[data-draft-dismiss]').boundingBox();
    expect(cancelBox).not.toBeNull();
    expect(dismissBox).not.toBeNull();
    expect(cancelBox!.height).toBeGreaterThanOrEqual(44);
    expect(dismissBox!.height).toBeGreaterThanOrEqual(44);
    expect(dismissBox!.y).toBeGreaterThan(cancelBox!.y);

    // Live regions present: polite status + alert
    await expect(card.locator('[data-draft-live-polite]')).toHaveAttribute('aria-live', 'polite');
    await expect(card.locator('[data-draft-live-alert]')).toHaveAttribute('role', 'alert');

    // Reduced motion hides spinner in sending state
    await receiveFrame(page, draftMsg({ draft_id: 'dr_a11y', seq: 2, state: 'sending' }));
    const spinnerDisplay = await card
      .locator('.sending-spinner')
      .evaluate((el) => getComputedStyle(el).display);
    expect(spinnerDisplay).toBe('none');
  });

  test('O5 capability negotiation: old Hub shows truthful notice and rejects ungranted draft.update (B19)', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: false });
    await openVoiceAndConnect(page);

    const sent = await getSentFrames(page);
    const hello = sent.find((f) => f.type === 'session.hello') as { capabilities?: string[] };
    expect(hello?.capabilities).toContain('draft');

    // Old-Hub notice uses exact designer ruling copy and must not claim "Nothing is sent" or "Reload"
    const notice = page.locator('scion-page-voice [data-draft-unsupported-notice]');
    await expect(notice).toBeVisible();
    await expect(notice).toContainText(
      "Draft review isn't available here. Spoken requests may send immediately."
    );
    await expect(notice).not.toContainText('Nothing is sent');
    await expect(notice).not.toContainText('Reload');

    // Ungranted draft.update triggers protocol error and renders zero draft cards
    await receiveFrame(page, draftMsg({ draft_id: 'dr_ungranted' }));
    await expect(page.locator('scion-page-voice [data-error-kind="protocol"]')).toBeVisible();
    await expect(page.locator('scion-voice-draft-card')).toHaveCount(0);
  });

  test('W2 Check status: still-unconfirmed settles immediately, preserves R3 snapshot and focus, and reconciles to accepted', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w2_e2e',
        revision: 1,
        seq: 1,
        state: 'delivery_unconfirmed',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Deploy branch v2',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_w2_e2e',
      })
    );

    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_w2_e2e"]');
    const checkBtn = card.locator('[data-draft-check-status]');
    const dismissBtn = card.locator('[data-draft-dismiss]');
    await expect(card).toBeVisible();
    await expect(checkBtn).toBeVisible();
    await expect(dismissBtn).toBeVisible();
    await expect(card.locator('[data-draft-cancel]')).toHaveCount(0);
    await expect(card.locator('[data-draft-send]')).toHaveCount(0);
    await expect(card.locator('[data-draft-edit]')).toHaveCount(0);

    // Activate Check status -> sends draft.action(check_status) without token, disables Check button with spinner, keeps Dismiss enabled.
    await checkBtn.focus();
    await checkBtn.click();
    await expect(checkBtn).toHaveAttribute('aria-disabled', 'true');
    await expect(card.locator('[data-draft-spinner]')).toBeVisible();
    await expect(dismissBtn).not.toHaveAttribute('aria-disabled', 'true');

    const sentAfterFirst = await getSentFrames(page);
    const firstCheck = sentAfterFirst.find(
      (f) => f.type === 'draft.action' && f.action === 'check_status'
    ) as { action_id?: string; token?: string; draft_id?: string } | undefined;
    expect(firstCheck?.draft_id).toBe('dr_w2_e2e');
    expect(firstCheck?.action_id).toBeTruthy();
    expect(firstCheck).not.toHaveProperty('token');

    // Same-revision status-only response with empty labels/body + last_action(ok) settles immediately,
    // preserves To/Project/Message (R3), shows truthful notice, and leaves focus on Check again button.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w2_e2e',
        revision: 1,
        seq: 2,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_w2_e2e',
        last_action: { action_id: firstCheck!.action_id!, outcome: 'ok' },
      })
    );

    await expect(card.locator('[data-draft-spinner]')).toHaveCount(0);
    await expect(checkBtn).not.toHaveAttribute('aria-disabled', 'true');
    await expect(checkBtn).toContainText('Check again');
    await expect(card.locator('[data-draft-recipient]')).toContainText('Build');
    await expect(card.locator('[data-draft-project]')).toContainText('Atlas');
    await expect(card.locator('[data-draft-body]')).toContainText('Deploy branch v2');
    const notice = card.locator('[data-draft-status-notice]');
    await expect(notice).toContainText('Delivery still unconfirmed.');
    await expect(notice).toContainText('It may or may not have been sent.');
    await expect(notice).not.toContainText('automatically');

    const focusedAttr = await page.evaluate(() => {
      const voice = document.querySelector('scion-page-voice');
      const cardEl = voice?.shadowRoot?.querySelector('scion-voice-draft-card');
      const active = cardEl?.shadowRoot?.activeElement;
      return active?.hasAttribute('data-draft-check-status') ?? false;
    });
    expect(focusedAttr).toBe(true);

    // Check again -> exact tool.result(accepted) transitions card to accepted and counts 1 dispatch.
    await checkBtn.click();
    const sentAfterSecond = await getSentFrames(page);
    const checks = sentAfterSecond.filter(
      (f) => f.type === 'draft.action' && f.action === 'check_status'
    ) as Array<{ action_id: string }>;
    expect(checks).toHaveLength(2);

    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w2_e2e',
      action_id: checks[1].action_id,
      outcome: 'accepted',
      message_id: 'msg_e2e_confirmed',
      recipient: 'Build',
      project: 'Atlas',
    });

    await expect(card.locator('[data-draft-heading]')).toContainText('Sent to Build · Atlas');
    await expect(checkBtn).toHaveCount(0);
    await expect(dismissBtn).toHaveCount(0);
  });

  test('W2 Check status: Dismiss stays unlocked while check_status is pending and cold empty snapshot shows generic notice', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // Cold empty status-only snapshot renders generic notice without fabricating To/Project/Message.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w2_cold_e2e',
        revision: 1,
        seq: 1,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_w2_cold_e2e',
      })
    );

    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_w2_cold_e2e"]');
    await expect(card).toBeVisible();
    await expect(card.locator('[data-draft-recipient]')).toHaveCount(0);
    await expect(card.locator('[data-draft-body]')).toHaveCount(0);
    await expect(card.locator('[data-draft-generic-notice]')).toBeVisible();
    await expect(card.locator('[data-draft-status-notice]')).toContainText(
      'Delivery still unconfirmed.'
    );

    // Start check_status, then immediately click Dismiss while check_status is pending.
    await card.locator('[data-draft-check-status]').click();
    await expect(card.locator('[data-draft-check-status]')).toHaveAttribute(
      'aria-disabled',
      'true'
    );
    await card.locator('[data-draft-dismiss]').click();
    await expect(card).toHaveCount(0);

    const sent = await getSentFrames(page);
    expect(sent.some((f) => f.type === 'draft.action' && f.action === 'dismiss')).toBe(true);
  });

  test('W2 Check status: denied check_status tool.result keeps card delivery_unconfirmed and re-enables Check again', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w2_denied_e2e',
        revision: 1,
        seq: 1,
        state: 'delivery_unconfirmed',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Deploy branch v3',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_w2_denied_e2e',
      })
    );

    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_w2_denied_e2e"]');
    const checkBtn = card.locator('[data-draft-check-status]');
    const dismissBtn = card.locator('[data-draft-dismiss]');
    await expect(card).toBeVisible();

    await checkBtn.focus();
    await checkBtn.click();
    await expect(checkBtn).toHaveAttribute('aria-disabled', 'true');

    const sent = await getSentFrames(page);
    const checkFrame = sent.find(
      (f) => f.type === 'draft.action' && f.action === 'check_status'
    ) as { action_id: string };

    // Denied check_status tool.result must never mark the card terminal "Not sent".
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w2_denied_e2e',
      action_id: checkFrame.action_id,
      outcome: 'denied',
      reason: 'rate_limited',
    });

    await expect(card).toHaveAttribute('data-draft-state', 'delivery_unconfirmed');
    await expect(card.locator('[data-draft-heading]')).not.toContainText('Not sent');
    await expect(card.locator('[data-draft-spinner]')).toHaveCount(0);
    await expect(checkBtn).not.toHaveAttribute('aria-disabled', 'true');
    await expect(checkBtn).toContainText('Check again');
    await expect(dismissBtn).toBeVisible();
    await expect(card.locator('[data-draft-status-notice]')).toContainText(
      'Delivery still unconfirmed.'
    );
    await expect(card.locator('[data-draft-status-notice]')).not.toContainText('automatically');

    const focusedOnCheck = await page.evaluate(() => {
      const voice = document.querySelector('scion-page-voice');
      const cardEl = voice?.shadowRoot?.querySelector('scion-voice-draft-card');
      return cardEl?.shadowRoot?.activeElement?.hasAttribute('data-draft-check-status') ?? false;
    });
    expect(focusedOnCheck).toBe(true);
  });

  test('W3 Send: single-flight send, accepted-not-settled, exact correlation, and focus preservation', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w3_send_e2e',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Ship release 42',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_w3_send_e2e',
        request_id: '',
      })
    );

    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_w3_send_e2e"]');
    const sendBtn = card.locator('[data-draft-send]');
    const cancelBtn = card.locator('[data-draft-cancel]');
    const dismissBtn = card.locator('[data-draft-dismiss]');
    await expect(card).toBeVisible();
    await expect(sendBtn).toBeVisible();
    await expect(card.locator('[data-draft-edit]')).toBeVisible();

    // Focus Send and double-tap: synchronously consumes once and keeps focus on Send.
    await sendBtn.focus();
    await sendBtn.click();
    await sendBtn.click({ force: true });

    await expect(card).toHaveAttribute('data-draft-state', 'sending');
    await expect(sendBtn).toHaveAttribute('aria-disabled', 'true');
    await expect(sendBtn).toContainText('Sending…');
    await expect(cancelBtn).not.toHaveAttribute('aria-disabled', 'true');
    await expect(dismissBtn).not.toHaveAttribute('aria-disabled', 'true');

    const sentAfterDoubleTap = await getSentFrames(page);
    const sendFrames = sentAfterDoubleTap.filter(
      (f) => f.type === 'draft.action' && f.action === 'send'
    ) as Array<{ action_id: string; token: string }>;
    expect(sendFrames).toHaveLength(1);
    expect(sendFrames[0].token).toBe('tok_w3_send_e2e');
    const sendActionId = sendFrames[0].action_id;

    // Non-terminal sending(ok) is accepted-not-settled; focus stays on Send button.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w3_send_e2e',
        revision: 1,
        seq: 2,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Ship release 42',
        actions: [],
        token: '',
        request_id: 'req_w3_send_e2e',
        last_action: { action_id: sendActionId, outcome: 'ok' },
      })
    );
    await expect(card).toHaveAttribute('data-draft-state', 'sending');
    const focusedOnSend = await page.evaluate(() => {
      const voice = document.querySelector('scion-page-voice');
      const cardEl = voice?.shadowRoot?.querySelector('scion-voice-draft-card');
      return cardEl?.shadowRoot?.activeElement?.hasAttribute('data-draft-send') ?? false;
    });
    expect(focusedOnSend).toBe(true);

    // Mismatched request_id receipt must NOT settle.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_unrelated',
      action_id: sendActionId,
      outcome: 'accepted',
      message_id: 'msg_unrelated',
    });
    await expect(card).toHaveAttribute('data-draft-state', 'sending');

    // Exact action_id + request_id settles to accepted and focuses card container (never mic).
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w3_send_e2e',
      action_id: sendActionId,
      outcome: 'accepted',
      message_id: 'msg_w3_send_e2e',
    });
    await expect(card).toHaveAttribute('data-draft-state', 'accepted');
    await expect(card.locator('[data-draft-heading]')).toContainText('Sent to Build · Atlas');
    const focusedOnContainer = await page.evaluate(() => {
      const voice = document.querySelector('scion-page-voice');
      const cardEl = voice?.shadowRoot?.querySelector('scion-voice-draft-card');
      return cardEl?.shadowRoot?.activeElement?.hasAttribute('data-draft-container') ?? false;
    });
    expect(focusedOnContainer).toBe(true);
  });

  test('W3 Send/Cancel races: Send-then-Cancel (both receipt orders) and Cancel-then-Send', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // Case 1: Send-then-Cancel where Cancel is rejected (already_sending) and Send settles accepted.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_race_a',
        revision: 1,
        seq: 1,
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_a',
        request_id: '',
      })
    );
    const cardA = page.locator('scion-voice-draft-card [data-draft-card="dr_race_a"]');
    await cardA.locator('[data-draft-send]').click();
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_race_a',
        revision: 1,
        seq: 2,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_race_a',
      })
    );
    // Cancel is NEVER locked out during sending.
    await expect(cardA.locator('[data-draft-cancel]')).not.toHaveAttribute('aria-disabled', 'true');
    await cardA.locator('[data-draft-cancel]').click();

    const sentA = await getSentFrames(page);
    const sendA = sentA.find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_race_a' && f.action === 'send'
    ) as { action_id: string };
    const cancelA = sentA.find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_race_a' && f.action === 'cancel'
    ) as { action_id: string; token: string };
    expect(cancelA.token).toBe('tok_race_a');

    // Rejected cancel clears only cancel and preserves pending send.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_race_a',
        revision: 1,
        seq: 3,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_race_a',
        last_action: { action_id: cancelA.action_id, outcome: 'rejected', code: 'already_sending' },
      })
    );
    await expect(cardA).toHaveAttribute('data-draft-state', 'sending');
    await expect(cardA.locator('[data-draft-rejection]')).toContainText('already sending');

    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_race_a',
      action_id: sendA.action_id,
      outcome: 'accepted',
      message_id: 'msg_race_a',
    });
    await expect(cardA).toHaveAttribute('data-draft-state', 'accepted');

    // Case 2: Send-then-Cancel where Hub cancels first and late Send receipt is ignored.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_race_b',
        revision: 1,
        seq: 1,
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_b',
        request_id: '',
      })
    );
    const cardB = page.locator('scion-voice-draft-card [data-draft-card="dr_race_b"]');
    await cardB.locator('[data-draft-send]').click();
    await cardB.locator('[data-draft-cancel]').click();

    const sentB = await getSentFrames(page);
    const sendB = sentB.find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_race_b' && f.action === 'send'
    ) as { action_id: string };
    const cancelB = sentB.find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_race_b' && f.action === 'cancel'
    ) as { action_id: string };

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_race_b',
        revision: 1,
        seq: 2,
        state: 'canceled',
        cancel_reason: 'user',
        actions: [],
        token: '',
        last_action: { action_id: cancelB.action_id, outcome: 'ok' },
      })
    );
    await expect(cardB).toHaveAttribute('data-draft-state', 'canceled');
    // Late send receipt must NOT resurrect or mutate terminal canceled draft.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_race_b',
      action_id: sendB.action_id,
      outcome: 'accepted',
      message_id: 'msg_race_b_late',
    });
    await expect(cardB).toHaveAttribute('data-draft-state', 'canceled');

    // Case 3: Cancel-then-Send blocks Send while Cancel is pending.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_race_c',
        revision: 1,
        seq: 1,
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_c',
        request_id: '',
      })
    );
    const cardC = page.locator('scion-voice-draft-card [data-draft-card="dr_race_c"]');
    await cardC.locator('[data-draft-cancel]').click();
    await expect(cardC.locator('[data-draft-send]')).toHaveAttribute('aria-disabled', 'true');
    await cardC.locator('[data-draft-send]').click({ force: true });

    const sentC = await getSentFrames(page);
    expect(
      sentC.filter(
        (f) => f.type === 'draft.action' && f.draft_id === 'dr_race_c' && f.action === 'send'
      )
    ).toHaveLength(0);
  });

  test('W3 Send: disconnect after Send preserves snapshot to Check status (no auto-resend) and denied(rate_limited) copy is truthful', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w3_disc',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Check staging',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_w3_disc',
        request_id: '',
      })
    );
    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_w3_disc"]');
    await card.locator('[data-draft-send]').click();
    const sentBeforeDrop = await getSentFrames(page);
    const sendFrame = sentBeforeDrop.find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_w3_disc' && f.action === 'send'
    ) as { action_id: string };
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w3_disc',
        revision: 1,
        seq: 2,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Check staging',
        actions: [],
        token: '',
        request_id: 'req_w3_disc',
        last_action: { action_id: sendFrame.action_id, outcome: 'ok' },
      })
    );

    // Drop transport after Send -> delivery_unconfirmed with preserved snapshot, no automatic reconciliation promise.
    await dropSocket(page);
    await expect(card).toHaveAttribute('data-draft-state', 'delivery_unconfirmed');
    await expect(card.locator('[data-draft-recipient]')).toContainText('Build');
    await expect(card.locator('[data-draft-project]')).toContainText('Atlas');
    await expect(card.locator('[data-draft-body]')).toContainText('Check staging');
    await expect(card.locator('[data-draft-heading]')).toContainText(
      'Delivery unconfirmed. It may or may not have been sent.'
    );
    await expect(card.locator('[data-draft-heading]')).not.toContainText('automatically');
    await expect(card.locator('[data-draft-check-status]')).toBeVisible();
    await expect(card.locator('[data-draft-dismiss]')).toBeVisible();
    await expect(card.locator('[data-draft-send]')).toHaveCount(0);

    // Reconnect must NOT auto-replay Send.
    const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await expect
      .poll(async () => page.evaluate(() => window.__mockVoiceHub?.sockets.length ?? 0))
      .toBe(2);
    const sock2Frames = await getSentFrames(page, 1);
    expect(sock2Frames.some((f) => f.type === 'draft.action' && f.action === 'send')).toBe(false);

    // Denied rate_limited send on a fresh draft surfaces truthful copy.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w3_rl',
        revision: 1,
        seq: 1,
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_w3_rl',
        request_id: '',
      }),
      1
    );
    const cardRl = page.locator('scion-voice-draft-card [data-draft-card="dr_w3_rl"]');
    await cardRl.locator('[data-draft-send]').click();
    const sock2After = await getSentFrames(page, 1);
    const sendRl = sock2After.find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_w3_rl' && f.action === 'send'
    ) as { action_id: string };
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w3_rl',
        revision: 1,
        seq: 2,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_w3_rl',
        last_action: { action_id: sendRl.action_id, outcome: 'ok' },
      }),
      1
    );
    await receiveFrame(
      page,
      {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_w3_rl',
        action_id: sendRl.action_id,
        outcome: 'denied',
        reason: 'rate_limited',
      },
      1
    );
    await expect(cardRl).toHaveAttribute('data-draft-state', 'failed');
    await expect(cardRl.locator('[data-draft-heading]')).toContainText(
      'Not sent · Too many messages, try again shortly'
    );
  });

  test('W4 blank composer: no standing toolbar entry, offer-only open, stale offer gives no entry, zero preselection, single-flight WS compose, matching acceptance polite status & conditional focus restoration', async ({
    page,
  }) => {
    let restSendCount = 0;
    await setupVoiceMockHub(page, {
      draftGranted: true,
      agents: [{ id: '11111111-1111-1111-1111-111111111111', name: 'Build', projectSlug: 'Atlas' }],
      onRestDelegateSend: () => {
        restSendCount++;
      },
    });
    await openVoiceAndConnect(page);

    // O1: Draft grant alone (no Hub composer offer) gives NO Compose entry point anywhere on the page.
    await expect(page.locator('scion-page-voice [data-voice-compose]')).toHaveCount(0);
    await expect(page.locator('scion-voice-draft-card [data-draft-compose]')).toHaveCount(0);

    // Partial transcript / evidence-less events and content-free composer offer MUST NOT auto-open composer.
    await receiveFrame(page, {
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'user',
      span_id: 'sp_partial_1',
      seq: 1,
      text: 'tell...',
      final: false,
    });
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w4_stale',
        revision: 1,
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    const staleOfferCard = page.locator('scion-voice-draft-card [data-draft-card="dr_w4_stale"]');
    await expect(staleOfferCard.locator('[data-draft-compose]')).toBeVisible();

    // O1: Superseded/stale offer removes the Compose entry point immediately.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w4_stale',
        revision: 1,
        seq: 2,
        state: 'canceled',
        cancel_reason: 'superseded',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: [],
        token: '',
        request_id: '',
      })
    );
    await expect(staleOfferCard.locator('[data-draft-compose]')).toHaveCount(0);

    // Fresh live composer offer arrives.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w4_offer',
        revision: 1,
        seq: 3,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );

    const offerCard = page.locator('scion-voice-draft-card [data-draft-card="dr_w4_offer"]');
    await expect(offerCard).toBeVisible();
    await expect(offerCard.locator('[data-draft-compose]')).toBeVisible();
    await expect(offerCard.locator('[data-draft-dismiss]')).toBeVisible();
    await expect(offerCard.locator('[data-draft-send]')).toHaveCount(0);
    await expect(page.locator('scion-voice-blank-composer')).toHaveCount(0);

    // Explicit click opens blank composer with zero preselection (even with 1 agent) and focuses recipient picker (never mic).
    await offerCard.locator('[data-draft-compose]').click();
    const composer = page.locator('scion-voice-blank-composer');
    await expect(composer).toBeVisible();
    const recipient = composer.locator('[data-composer-recipient]');
    const body = composer.locator('[data-composer-body]');
    const sendBtn = composer.locator('[data-composer-send]');

    await expect(recipient).toHaveValue('');
    await expect(body).toHaveValue('');
    await expect(sendBtn).toHaveAttribute('aria-disabled', 'true');
    await expect(recipient.locator('option').nth(1)).toContainText('Build · Atlas');

    // Focus landed on recipient picker and NOT on mic button.
    const focusInfo = await page.evaluate(() => {
      let active: Element | null = document.activeElement;
      while (active && active.shadowRoot?.activeElement) {
        active = active.shadowRoot.activeElement;
      }
      return {
        tag: active?.tagName ?? '',
        isRecipient: active?.hasAttribute('data-composer-recipient') ?? false,
        isMic: active?.classList.contains('voice-mic-btn') ?? false,
      };
    });
    expect(focusInfo.isRecipient).toBe(true);
    expect(focusInfo.isMic).toBe(false);

    // Select recipient, write body, and double-click Send -> single-flight: exactly 1 WS compose frame, 0 REST sends.
    await recipient.selectOption('11111111-1111-1111-1111-111111111111');
    await body.fill('Check deploy logs');
    await expect(sendBtn).not.toHaveAttribute('aria-disabled', 'true');
    await sendBtn.click();
    await expect(sendBtn).toHaveAttribute('aria-disabled', 'true');
    await sendBtn.click({ force: true });

    const sentComposeFrames = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(sentComposeFrames).toHaveLength(1);
    expect(sentComposeFrames[0]).toMatchObject({
      type: 'draft.action',
      action: 'compose',
      draft_id: 'dr_w4_offer',
      agent_id: '11111111-1111-1111-1111-111111111111',
      body: 'Check deploy logs',
    });
    expect(sentComposeFrames[0].token).toBeUndefined();
    expect(sentComposeFrames[0].revision).toBeUndefined();
    expect(restSendCount).toBe(0);

    const actionId = (sentComposeFrames[0] as { action_id: string }).action_id;

    // Receipt for another request MUST NOT settle active compose.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_other',
      action_id: 'act_foreign',
      outcome: 'accepted',
      message_id: 'msg_other',
    });
    await expect(composer.locator('[data-composer-card]')).toHaveAttribute(
      'data-composer-phase',
      'submitting'
    );

    // R1: Exact accepted receipt closes composer, dismisses offer card, leaves visible polite status using local labels,
    // and restores focus to the feed heading (never mic) because focus was still inside the closing composer.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w4_ok',
      action_id: actionId,
      outcome: 'accepted',
      message_id: 'msg_w4_ok',
      recipient: 'ignored-slug',
      project: 'ignored-project',
    });
    await expect(composer).toHaveCount(0);
    await expect(offerCard).toHaveCount(0);

    const statusNotice = page.locator('scion-page-voice [data-composer-status-notice]');
    await expect(statusNotice).toBeVisible();
    await expect(statusNotice).toHaveAttribute('role', 'status');
    await expect(statusNotice).toHaveAttribute('aria-live', 'polite');
    await expect(statusNotice).toContainText('Message sent to Build · Atlas.');

    const focusAfterAccept = await page.evaluate(() => {
      let active: Element | null = document.activeElement;
      while (active && active.shadowRoot?.activeElement) {
        active = active.shadowRoot.activeElement;
      }
      return {
        isFeedHeading: active?.hasAttribute('data-voice-feed-heading') ?? false,
        isMic: active?.classList.contains('voice-mic-btn') ?? false,
      };
    });
    expect(focusAfterAccept.isFeedHeading).toBe(true);
    expect(focusAfterAccept.isMic).toBe(false);

    // Replay of the same accepted receipt must never double-count or alter notice.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w4_ok',
      action_id: actionId,
      outcome: 'accepted',
      message_id: 'msg_w4_ok',
    });
    await expect(statusNotice).toContainText('Message sent to Build · Atlas.');

    // R1: Next offer open clears the prior sent status; moving focus elsewhere before acceptance leaves focus untouched.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w4_offer_2',
        revision: 1,
        seq: 4,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_w4_offer_2"] [data-draft-compose]')
      .click();
    await expect(statusNotice).toHaveCount(0);
    await recipient.selectOption('11111111-1111-1111-1111-111111111111');
    await body.fill('Second compose');
    await sendBtn.click();

    // Move focus OUTSIDE the composer before acceptance arrives.
    const externalFocusEl = page.locator('scion-voice-draft-card [data-draft-card="dr_w4_stale"]');
    await externalFocusEl.focus();

    const sent2 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(sent2).toHaveLength(2);
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w4_ok_2',
      action_id: (sent2[1] as { action_id: string }).action_id,
      outcome: 'accepted',
      message_id: 'msg_w4_ok_2',
    });
    await expect(composer).toHaveCount(0);
    await expect(statusNotice).toContainText('Message sent to Build · Atlas.');

    // Focus was outside the composer, so it must NOT be moved to feed heading.
    const focusAfterExternal = await page.evaluate(() => {
      let active: Element | null = document.activeElement;
      while (active && active.shadowRoot?.activeElement) {
        active = active.shadowRoot.activeElement;
      }
      return {
        isFeedHeading: active?.hasAttribute('data-voice-feed-heading') ?? false,
        cardId: active?.getAttribute('data-draft-card') ?? '',
      };
    });
    expect(focusAfterExternal.isFeedHeading).toBe(false);
    expect(focusAfterExternal.cardId).toBe('dr_w4_stale');

    const stats = await page.evaluate(() => window.__scionVoiceStats?.().actionCounters);
    expect(stats).toEqual({
      drafts: 0,
      userComposedSends: 2,
      cancellations: 1,
      dispatches: 2,
    });
  });

  test('W4 blank composer: UTF-8 4096-byte cap (no silent truncation), denied outcomes, unknown without synthetic check_status, Stop waiting late accepted does not close newer composer', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // Deliver a live Hub composer offer.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w4_flow_1',
        revision: 1,
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_w4_flow_1"] [data-draft-compose]')
      .click();
    const composer = page.locator('scion-voice-blank-composer');
    await expect(composer).toBeVisible();

    const recipient = composer.locator('[data-composer-recipient]');
    const body = composer.locator('[data-composer-body]');
    const sendBtn = composer.locator('[data-composer-send]');

    await recipient.selectOption('11111111-1111-1111-1111-111111111111');

    // 1025 4-byte emoji = 4100 UTF-8 bytes -> blocked with ZERO silent truncation.
    const overText = '😀'.repeat(1025);
    await body.fill(overText);
    await expect(body).toHaveValue(overText);
    await expect(sendBtn).toHaveAttribute('aria-disabled', 'true');
    await expect(composer.locator('[data-composer-error]')).toContainText('4,096');

    // Valid body -> submit with offer draft_id.
    await body.fill('Status check');
    await sendBtn.click();
    const frames1 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(frames1).toHaveLength(1);
    expect(frames1[0].draft_id).toBe('dr_w4_flow_1');

    // Denied: unavailable -> returns to open.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w4_unavail',
      action_id: (frames1[0] as { action_id: string }).action_id,
      outcome: 'denied',
      reason: 'unavailable',
    });
    await expect(composer.locator('[data-composer-card]')).toHaveAttribute(
      'data-composer-phase',
      'open'
    );
    await expect(composer.locator('[data-composer-notice]')).toContainText('unavailable');

    // Denied: "delegate send rate limited" -> returns to open with rate-limit copy.
    await sendBtn.click();
    const frames2 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(frames2).toHaveLength(2);
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w4_rl',
      action_id: (frames2[1] as { action_id: string }).action_id,
      outcome: 'denied',
      reason: 'delegate send rate limited',
    });
    await expect(composer.locator('[data-composer-card]')).toHaveAttribute(
      'data-composer-phase',
      'open'
    );
    await expect(composer.locator('[data-composer-notice]')).toContainText('Too many messages');

    // Unknown: delivery unconfirmed -> NO check_status, NO synthetic draft ID, NO auto-retry; offers Open conversation + Dismiss.
    await sendBtn.click();
    const frames3 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(frames3).toHaveLength(3);
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w4_unk',
      action_id: (frames3[2] as { action_id: string }).action_id,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await expect(composer.locator('[data-composer-card]')).toHaveAttribute(
      'data-composer-phase',
      'unconfirmed'
    );
    await expect(composer.locator('[data-draft-check-status]')).toHaveCount(0);
    await expect(composer.locator('[data-composer-open-conversation]')).toHaveAttribute(
      'href',
      '/agents/11111111-1111-1111-1111-111111111111'
    );
    await expect(composer.locator('[data-composer-notice]')).not.toContainText('automatically');
    await composer.locator('[data-composer-dismiss]').click();
    await expect(composer).toHaveCount(0);

    // Mid-submit "Stop waiting" never claims canceled; opening a newer offer clears the notice and a late
    // accepted receipt for the stopped action MUST NOT close the newer composer or overwrite its notice.
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_w4_flow_1"] [data-draft-compose]')
      .click();
    await expect(composer).toBeVisible();
    await recipient.selectOption('11111111-1111-1111-1111-111111111111');
    await body.fill('Late receipt test');
    await sendBtn.click();
    const frames4 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(frames4).toHaveLength(4);
    const stopBtn = composer.locator('[data-composer-cancel]');
    await expect(stopBtn).toContainText('Stop waiting');
    await stopBtn.click();
    await expect(composer).toHaveCount(0);

    const statusNotice = page.locator('scion-page-voice [data-composer-status-notice]');
    await expect(statusNotice).toContainText('Stopped waiting. The message may still be sent.');
    await expect(statusNotice).not.toContainText(/canceled|cancelled/i);

    // Open a newer composer offer before the late accepted receipt arrives.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w4_flow_2',
        revision: 1,
        seq: 2,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_w4_flow_2"] [data-draft-compose]')
      .click();
    await expect(composer).toBeVisible();
    await expect(statusNotice).toHaveCount(0);

    // Late accepted receipt for frames4[3] arrives while newer composer is open:
    // newer composer stays open, notice stays absent, and counters account truthfully.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w4_late',
      action_id: (frames4[3] as { action_id: string }).action_id,
      outcome: 'accepted',
      message_id: 'msg_w4_late',
    });
    await expect(composer).toBeVisible();
    await expect(statusNotice).toHaveCount(0);

    const stats = await page.evaluate(() => window.__scionVoiceStats?.().actionCounters);
    expect(stats).toEqual({
      drafts: 0,
      userComposedSends: 1,
      cancellations: 0,
      dispatches: 1,
    });
  });

  test('W4 blank composer: narrow viewport, reduced motion, reconnect alone gives no entry, and ungranted old Hub gives no Compose entry', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.emulateMedia({ reducedMotion: 'reduce' });

    // Ungranted old Hub: no Compose entry point and approved copy unchanged.
    await setupVoiceMockHub(page, { draftGranted: false });
    await openVoiceAndConnect(page);
    await expect(page.locator('scion-page-voice [data-voice-compose]')).toHaveCount(0);
    await expect(page.locator('scion-voice-draft-card [data-draft-compose]')).toHaveCount(0);
    await expect(page.locator('scion-page-voice [data-draft-unsupported-notice]')).toContainText(
      "Draft review isn't available here. Spoken requests may send immediately."
    );
  });

  test('W5 Edit: discard, Escape, double-submit guard, reordered/replayed receipts, rev-2 token Send ordering, and focus invariants', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_e2e_1',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Original message',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_w5_e2e_r1',
        request_id: '',
      })
    );

    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_w5_e2e_1"]');
    await expect(card).toBeVisible();
    await expect(card.locator('[data-draft-edit]')).toBeVisible();

    // 1. Open Edit -> focuses labelled textarea; Send absent; recipient/project read-only.
    await card.locator('[data-draft-edit]').click();
    const textarea = card.locator('[data-draft-edit-body]');
    await expect(textarea).toBeVisible();
    await expect(textarea).toBeFocused();
    await expect(card.locator('[data-draft-send]')).toHaveCount(0);
    await expect(card.locator('[data-composer-recipient]')).toHaveCount(0);
    await expect(card.locator('[data-draft-cancel]')).toBeVisible();
    await expect(card.locator('[data-draft-dismiss]')).toBeVisible();

    // 2. Discard changes -> local only (zero wire frames), restores original body and focuses Edit button.
    await textarea.fill('Unsaved draft text');
    await card.locator('[data-draft-discard]').click();
    await expect(textarea).toHaveCount(0);
    await expect(card.locator('[data-draft-body]')).toContainText('Original message');
    await expect(card.locator('[data-draft-edit]')).toBeFocused();
    const afterDiscard = (await getSentFrames(page)).filter((f) => f.type === 'draft.action');
    expect(afterDiscard).toHaveLength(0);

    // 3. Escape in edit mode -> discards edit, never sends, focuses Edit button.
    await card.locator('[data-draft-edit]').click();
    await expect(textarea).toBeFocused();
    await textarea.fill('Escape text');
    await textarea.press('Escape');
    await expect(textarea).toHaveCount(0);
    await expect(card.locator('[data-draft-body]')).toContainText('Original message');
    await expect(card.locator('[data-draft-edit]')).toBeFocused();
    const afterEscape = (await getSentFrames(page)).filter((f) => f.type === 'draft.action');
    expect(afterEscape).toHaveLength(0);

    // 4. Save changes -> single-flight (double-click emits only one draft.action edit), Send absent, Cancel/Dismiss enabled.
    await card.locator('[data-draft-edit]').click();
    await textarea.fill('Edited message for rev 2');
    const saveBtn = card.locator('[data-draft-save]');
    await saveBtn.click();
    await saveBtn.click({ force: true });

    const editFrames = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'edit'
    );
    expect(editFrames).toHaveLength(1);
    const editFrame = editFrames[0] as {
      action_id: string;
      revision: number;
      token: string;
      body: string;
    };
    expect(editFrame.revision).toBe(1);
    expect(editFrame.token).toBe('tok_w5_e2e_r1');
    expect(editFrame.body).toBe('Edited message for rev 2');
    await expect(saveBtn).toHaveAttribute('aria-disabled', 'true');
    await expect(card.locator('[data-draft-spinner]')).toBeVisible();
    await expect(card.locator('[data-draft-send]')).toHaveCount(0);
    await expect(card.locator('[data-draft-cancel]')).not.toHaveAttribute('aria-disabled', 'true');
    await expect(card.locator('[data-draft-dismiss]')).not.toHaveAttribute('aria-disabled', 'true');

    // 5. Stray tool.result, reordered/other-draft snapshots never settle pending edit.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_stray',
      action_id: editFrame.action_id,
      outcome: 'accepted',
      message_id: 'msg_stray',
    });
    await expect(saveBtn).toHaveAttribute('aria-disabled', 'true');

    // 6. Hub confirms edit with rev 2 + NEW token + Hub-reported body -> no send yet, focuses Send button.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_e2e_1',
        revision: 2,
        seq: 2,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Edited message for rev 2 (Hub canonical)',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_w5_e2e_r2',
        request_id: '',
        last_action: { action_id: editFrame.action_id, outcome: 'ok' },
      })
    );
    await expect(textarea).toHaveCount(0);
    await expect(card).toHaveAttribute('data-draft-revision', '2');
    await expect(card.locator('[data-draft-body]')).toContainText(
      'Edited message for rev 2 (Hub canonical)'
    );
    await expect(card.locator('[data-draft-send]')).toBeFocused();

    // 7. Stale rev-1 snapshot cannot restore old token or old body.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_e2e_1',
        revision: 1,
        seq: 3,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Original message',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_w5_e2e_r1',
        request_id: '',
      })
    );
    await expect(card).toHaveAttribute('data-draft-revision', '2');
    await expect(card.locator('[data-draft-body]')).toContainText(
      'Edited message for rev 2 (Hub canonical)'
    );

    // 8. Explicit Send uses rev 2 + new token tok_w5_e2e_r2 (never rev 1 / tok_w5_e2e_r1).
    await card.locator('[data-draft-send]').click();
    const sendFrames = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'send'
    );
    expect(sendFrames).toHaveLength(1);
    const sendFrame = sendFrames[0] as { action_id: string; revision: number; token: string };
    expect(sendFrame.revision).toBe(2);
    expect(sendFrame.token).toBe('tok_w5_e2e_r2');

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_e2e_1',
        revision: 2,
        seq: 4,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Edited message for rev 2 (Hub canonical)',
        actions: [],
        token: '',
        request_id: 'req_w5_e2e_1',
        last_action: { action_id: sendFrame.action_id, outcome: 'ok' },
      })
    );
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w5_e2e_1',
      action_id: sendFrame.action_id,
      outcome: 'accepted',
      message_id: 'msg_w5_e2e_1',
    });
    await expect(card).toHaveAttribute('data-draft-state', 'accepted');
    await expect(card).toBeFocused();
    const stats = await page.evaluate(() => window.__scionVoiceStats?.().actionCounters);
    expect(stats?.dispatches).toBe(1);
  });

  test('W5 Edit races: Cancel during pending Edit (Cancel wins & Edit wins) and Escape during pending Edit', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // Order A: Cancel wins while Edit is pending; late rev-2 Edit never resurrects canceled draft.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_race_a',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Race A initial',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_a_r1',
        request_id: '',
      })
    );
    const cardA = page.locator('scion-voice-draft-card [data-draft-card="dr_w5_race_a"]');
    await cardA.locator('[data-draft-edit]').click();
    await cardA.locator('[data-draft-edit-body]').fill('Race A edited');
    await cardA.locator('[data-draft-save]').click();
    // Cancel MUST stay unlocked while edit is pending!
    await expect(cardA.locator('[data-draft-cancel]')).not.toHaveAttribute('aria-disabled', 'true');
    await cardA.locator('[data-draft-cancel]').click();

    const framesA = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && (f as { draft_id?: string }).draft_id === 'dr_w5_race_a'
    );
    expect(framesA.map((f) => f.action)).toEqual(['edit', 'cancel']);
    const cancelActA = (framesA[1] as { action_id: string }).action_id;
    const editActA = (framesA[0] as { action_id: string }).action_id;

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_race_a',
        revision: 1,
        seq: 2,
        state: 'canceled',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Race A initial',
        actions: [],
        token: '',
        request_id: '',
        cancel_reason: 'user',
        last_action: { action_id: cancelActA, outcome: 'ok' },
      })
    );
    await expect(cardA).toHaveAttribute('data-draft-state', 'canceled');

    // Late rev-2 edit acknowledgment MUST NOT resurrect the canceled draft.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_race_a',
        revision: 2,
        seq: 3,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Race A edited',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_a_r2_late',
        request_id: '',
        last_action: { action_id: editActA, outcome: 'ok' },
      })
    );
    await expect(cardA).toHaveAttribute('data-draft-state', 'canceled');

    // Order B: Escape during pending Edit keeps Send suppressed and Cancel reachable; Edit wins rev 2, stale rev-1 cancel rejected, rev-2 cancel succeeds.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_race_b',
        revision: 1,
        seq: 4,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Race B initial',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_b_r1',
        request_id: '',
      })
    );
    const cardB = page.locator('scion-voice-draft-card [data-draft-card="dr_w5_race_b"]');
    await cardB.locator('[data-draft-edit]').click();
    await cardB.locator('[data-draft-edit-body]').fill('Race B edited');
    await cardB.locator('[data-draft-save]').click();
    await cardB.locator('[data-draft-edit-body]').press('Escape');
    // Still pending edit, Send still absent, Cancel still reachable.
    await expect(cardB.locator('[data-draft-send]')).toHaveCount(0);
    await expect(cardB.locator('[data-draft-cancel]')).not.toHaveAttribute('aria-disabled', 'true');
    await cardB.locator('[data-draft-cancel]').click();

    const framesB = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && (f as { draft_id?: string }).draft_id === 'dr_w5_race_b'
    );
    const editActB = (framesB[0] as { action_id: string }).action_id;
    const cancelActBR1 = (framesB[1] as { action_id: string }).action_id;

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_race_b',
        revision: 2,
        seq: 5,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Race B edited',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_b_r2',
        request_id: '',
        last_action: { action_id: editActB, outcome: 'ok' },
      })
    );
    await expect(cardB).toHaveAttribute('data-draft-revision', '2');

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_race_b',
        revision: 2,
        seq: 6,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Race B edited',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_race_b_r2',
        request_id: '',
        last_action: { action_id: cancelActBR1, outcome: 'rejected', code: 'stale_revision' },
      })
    );
    await expect(cardB.locator('[data-draft-cancel]')).not.toHaveAttribute('aria-disabled', 'true');
    await cardB.locator('[data-draft-cancel]').click();

    const cancelFramesB = (await getSentFrames(page)).filter(
      (f) =>
        f.type === 'draft.action' &&
        (f as { draft_id?: string }).draft_id === 'dr_w5_race_b' &&
        f.action === 'cancel'
    );
    expect(cancelFramesB).toHaveLength(2);
    expect((cancelFramesB[1] as { revision: number; token: string }).revision).toBe(2);
    expect((cancelFramesB[1] as { revision: number; token: string }).token).toBe('tok_race_b_r2');
  });

  test('W5 Edit validation: empty, whitespace, 4096-byte multibyte boundary, oversize without silent truncation, and XSS safety', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    const xssBody = '<img src=x onerror="window.__w5Xss=true"><script>window.__w5Xss=true</script>';
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w5_val',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: xssBody,
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_w5_val_r1',
        request_id: '',
      })
    );

    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_w5_val"]');
    await expect(card.locator('[data-draft-body]')).toContainText(xssBody);
    const xssRan = await page.evaluate(() => Boolean((window as { __w5Xss?: boolean }).__w5Xss));
    expect(xssRan).toBe(false);

    await card.locator('[data-draft-edit]').click();
    const textarea = card.locator('[data-draft-edit-body]');
    const saveBtn = card.locator('[data-draft-save]');

    // Empty body blocked inline.
    await textarea.fill('');
    await saveBtn.click();
    await expect(card.locator('[data-draft-edit-error]')).toContainText('Message cannot be empty.');

    // Whitespace-only blocked inline.
    await textarea.fill('   \t\n  ');
    await saveBtn.click();
    await expect(card.locator('[data-draft-edit-error]')).toContainText('Message cannot be empty.');

    // Multi-byte oversize (>4096 UTF-8 bytes) blocked inline with zero silent truncation.
    const overEmoji = '🚀'.repeat(1025);
    await textarea.fill(overEmoji);
    await expect(textarea).toHaveValue(overEmoji);
    await expect(card.locator('[data-draft-edit-byte-count]')).toContainText('4100 / 4096 bytes');
    await expect(card.locator('[data-draft-edit-byte-count]')).toHaveAttribute(
      'data-over-limit',
      'true'
    );
    await saveBtn.click();
    await expect(card.locator('[data-draft-edit-error]')).toContainText('4,096-byte limit');
    const sentBeforeValid = (await getSentFrames(page)).filter((f) => f.type === 'draft.action');
    expect(sentBeforeValid).toHaveLength(0);

    // Exact 4096 UTF-8 bytes (1024 * 4-byte emoji) succeeds untruncated.
    const exactEmoji = '🚀'.repeat(1024);
    await textarea.fill(exactEmoji);
    await expect(card.locator('[data-draft-edit-byte-count]')).toContainText('4096 / 4096 bytes');
    await expect(card.locator('[data-draft-edit-byte-count]')).toHaveAttribute(
      'data-over-limit',
      'false'
    );
    await saveBtn.click();
    const editFrames = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'edit'
    );
    expect(editFrames).toHaveLength(1);
    expect((editFrames[0] as { body: string }).body).toBe(exactEmoji);
  });

  test('W6 late-confirmation status: Delivery unconfirmed -> Sent / Not sent with polite aria-live, zero resend, zero focus move, and newer composer undisturbed', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // 1. Offer #1 -> open blank composer -> submit -> unknown -> Delivery unconfirmed -> late accepted -> Sent.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w6_e2e_1',
        revision: 1,
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    const offer1 = page.locator('scion-voice-draft-card [data-draft-card="dr_w6_e2e_1"]');
    await offer1.locator('[data-draft-compose]').click();

    const composer = page.locator('scion-voice-blank-composer [data-composer-card]');
    await expect(composer).toBeVisible();
    await composer
      .locator('[data-composer-recipient]')
      .selectOption('11111111-1111-1111-1111-111111111111');
    await composer.locator('[data-composer-body]').fill('W6 slow confirmation message');
    await composer.locator('[data-composer-send]').click();

    const composeFrames1 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(composeFrames1).toHaveLength(1);
    const actionId1 = (composeFrames1[0] as { action_id: string }).action_id;

    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_1',
      action_id: actionId1,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await expect(composer).toHaveAttribute('data-composer-phase', 'unconfirmed');
    await expect(composer).toHaveAttribute('data-composer-late-status', 'delivery_unconfirmed');
    await expect(composer.locator('[data-composer-heading]')).toContainText('Delivery unconfirmed');
    await expect(composer.locator('[data-composer-notice]')).toHaveAttribute('aria-live', 'polite');

    // Focus Dismiss button to prove late confirmation never moves focus.
    const dismissBtn = composer.locator('[data-composer-dismiss]');
    await dismissBtn.focus();
    await expect(dismissBtn).toBeFocused();

    // Conflicting request_id and foreign action_id are ignored.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_wrong',
      action_id: actionId1,
      outcome: 'accepted',
      message_id: 'msg_wrong_req',
    });
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_foreign',
      action_id: 'act_foreign_other',
      outcome: 'accepted',
      message_id: 'msg_foreign',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'delivery_unconfirmed');

    // Matching late accepted updates status to Sent with zero resend and zero focus movement.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_1',
      action_id: actionId1,
      outcome: 'accepted',
      message_id: 'msg_w6_e2e_1',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'sent');
    await expect(composer.locator('[data-composer-heading]')).toContainText('Sent');
    await expect(composer.locator('[data-composer-notice]')).toContainText(
      'Message sent to Build · Atlas.'
    );
    await expect(dismissBtn).toBeFocused();
    const composeFramesAfterLate = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(composeFramesAfterLate).toHaveLength(1);
    const stats1 = await page.evaluate(() => window.__scionVoiceStats?.().actionCounters);
    expect(stats1?.userComposedSends).toBe(1);

    await dismissBtn.click();
    await expect(composer).toHaveCount(0);

    // 2. Offer #2 -> unknown -> denied -> replay accepted: finishes Not sent with zero additional successes.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w6_e2e_2',
        revision: 1,
        seq: 2,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_w6_e2e_2"] [data-draft-compose]')
      .click();
    await composer
      .locator('[data-composer-recipient]')
      .selectOption('11111111-1111-1111-1111-111111111111');
    await composer.locator('[data-composer-body]').fill('W6 denied after unknown');
    await composer.locator('[data-composer-send]').click();

    const composeFrames2 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(composeFrames2).toHaveLength(2);
    const actionId2 = (composeFrames2[1] as { action_id: string }).action_id;

    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_2',
      action_id: actionId2,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'delivery_unconfirmed');

    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_2',
      action_id: actionId2,
      outcome: 'denied',
      reason: 'unavailable',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'not_sent');
    await expect(composer.locator('[data-composer-heading]')).toContainText('Not sent');

    // Replayed accepted after denied is ignored.
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_2',
      action_id: actionId2,
      outcome: 'accepted',
      message_id: 'msg_replay_denied',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'not_sent');
    const stats2 = await page.evaluate(() => window.__scionVoiceStats?.().actionCounters);
    expect(stats2?.userComposedSends).toBe(1);

    await composer.locator('[data-composer-dismiss]').click();

    // 3. Offer #3 becomes unconfirmed and dismissed, then Offer #4 opens a newer composer with typed text & focus;
    //    late accepted for #3 MUST NOT disturb #4's text, recipient, or focus.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w6_e2e_3',
        revision: 1,
        seq: 3,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_w6_e2e_3"] [data-draft-compose]')
      .click();
    await composer
      .locator('[data-composer-recipient]')
      .selectOption('11111111-1111-1111-1111-111111111111');
    await composer.locator('[data-composer-body]').fill('Third slow msg');
    await composer.locator('[data-composer-send]').click();

    const composeFrames3 = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    const actionId3 = (composeFrames3[2] as { action_id: string }).action_id;

    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_3',
      action_id: actionId3,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await composer.locator('[data-composer-dismiss]').click();

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_w6_e2e_4',
        revision: 1,
        seq: 4,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_w6_e2e_4"] [data-draft-compose]')
      .click();
    const bodyInput = composer.locator('[data-composer-body]');
    await composer
      .locator('[data-composer-recipient]')
      .selectOption('11111111-1111-1111-1111-111111111111');
    await bodyInput.fill('Do not disturb this draft');
    await bodyInput.focus();
    await expect(bodyInput).toBeFocused();

    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_w6_e2e_3',
      action_id: actionId3,
      outcome: 'accepted',
      message_id: 'msg_w6_e2e_3',
    });
    await expect(composer).toHaveAttribute('data-composer-phase', 'open');
    await expect(composer.locator('[data-composer-recipient]')).toHaveValue(
      '11111111-1111-1111-1111-111111111111'
    );
    await expect(bodyInput).toHaveValue('Do not disturb this draft');
    await expect(bodyInput).toBeFocused();
    const stats3 = await page.evaluate(() => window.__scionVoiceStats?.().actionCounters);
    expect(stats3?.userComposedSends).toBe(2);
  });

  test('G7 acceptance (grounded draft): confirmed single send, UNKNOWN recovery (accepted, denied, ambiguous, silence), and late receipt never restores send authority', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // (a) One confirmed single send (exactly one dispatch observed).
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_ok',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'G7 confirmed single send',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_g7_ok',
        request_id: '',
      })
    );
    const okCard = page.locator('scion-voice-draft-card [data-draft-card="dr_g7_ok"]');
    await expect(okCard).toBeVisible();
    await okCard.locator('[data-draft-send]').click();
    await okCard.locator('[data-draft-send]').click({ force: true });

    const okSendFrames = (await getSentFrames(page)).filter(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_g7_ok' && f.action === 'send'
    );
    expect(okSendFrames).toHaveLength(1);
    const okActionId = String(okSendFrames[0].action_id);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_ok',
        revision: 1,
        seq: 2,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'G7 confirmed single send',
        actions: [],
        token: '',
        request_id: 'req_g7_ok',
        last_action: { action_id: okActionId, outcome: 'ok' },
      })
    );
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_ok',
      action_id: okActionId,
      outcome: 'accepted',
      message_id: 'msg_g7_ok',
    });
    await expect(okCard).toHaveAttribute('data-draft-state', 'accepted');
    await expect(okCard.locator('[data-draft-heading]')).toContainText('Sent to Build · Atlas');
    await expect(okCard.locator('[data-draft-send]')).toHaveCount(0);
    expect(await page.evaluate(() => window.__scionVoiceStats?.().actionCounters)).toEqual({
      drafts: 1,
      userComposedSends: 0,
      cancellations: 0,
      dispatches: 1,
    });

    // (b1) UNKNOWN -> Delivery unconfirmed -> late accepted -> Sent; late draft frame never restores send authority.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_unk_ok',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'G7 delayed accepted',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_g7_unk_ok',
        request_id: '',
      })
    );
    const unkOkCard = page.locator('scion-voice-draft-card [data-draft-card="dr_g7_unk_ok"]');
    await unkOkCard.locator('[data-draft-send]').click();
    const unkOkSend = (await getSentFrames(page)).find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_g7_unk_ok' && f.action === 'send'
    ) as { action_id: string };

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_unk_ok',
        revision: 1,
        seq: 2,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_g7_unk_ok',
        last_action: { action_id: unkOkSend.action_id, outcome: 'ok' },
      })
    );
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_unk_ok',
      action_id: unkOkSend.action_id,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await expect(unkOkCard).toHaveAttribute('data-draft-state', 'delivery_unconfirmed');
    await expect(unkOkCard.locator('[data-draft-heading]')).toContainText('Delivery unconfirmed');
    await expect(unkOkCard.locator('[data-draft-send]')).toHaveCount(0);

    // Attempted same-revision regression to draft must NEVER restore send authority.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_unk_ok',
        revision: 1,
        seq: 3,
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_forged_regression',
        request_id: 'req_g7_unk_ok',
      })
    );
    await expect(unkOkCard).toHaveAttribute('data-draft-state', 'delivery_unconfirmed');
    await expect(unkOkCard.locator('[data-draft-send]')).toHaveCount(0);

    // Late accepted snapshot settles to Sent without restoring send authority or resending.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_unk_ok',
        revision: 1,
        seq: 4,
        state: 'accepted',
        actions: [],
        token: '',
        request_id: 'req_g7_unk_ok',
        message_id: 'msg_g7_unk_ok',
      })
    );
    await expect(unkOkCard).toHaveAttribute('data-draft-state', 'accepted');
    await expect(unkOkCard.locator('[data-draft-heading]')).toContainText('Sent to Build · Atlas');
    await expect(unkOkCard.locator('[data-draft-send]')).toHaveCount(0);
    expect(
      (await getSentFrames(page)).filter(
        (f) => f.type === 'draft.action' && f.draft_id === 'dr_g7_unk_ok' && f.action === 'send'
      )
    ).toHaveLength(1);
    expect(await page.evaluate(() => window.__scionVoiceStats?.().actionCounters)).toEqual({
      drafts: 2,
      userComposedSends: 0,
      cancellations: 0,
      dispatches: 2,
    });

    // (b2) UNKNOWN -> late denied (unavailable) and late ambiguous (stale_destination) -> Not sent; never restores send authority.
    for (const item of [
      {
        id: 'dr_g7_unk_denied',
        failureCode: 'unavailable',
        wantText: 'Not sent · Recipient unavailable',
      },
      {
        id: 'dr_g7_unk_ambig',
        failureCode: 'stale_destination',
        wantText: 'Not sent',
      },
    ]) {
      await receiveFrame(
        page,
        draftMsg({
          draft_id: item.id,
          revision: 1,
          seq: 1,
          state: 'draft',
          actions: ['send', 'edit', 'cancel'],
          token: `tok_${item.id}`,
          request_id: '',
        })
      );
      const card = page.locator(`scion-voice-draft-card [data-draft-card="${item.id}"]`);
      await card.locator('[data-draft-send]').click();
      const sendFrame = (await getSentFrames(page)).find(
        (f) => f.type === 'draft.action' && f.draft_id === item.id && f.action === 'send'
      ) as { action_id: string };
      await receiveFrame(
        page,
        draftMsg({
          draft_id: item.id,
          revision: 1,
          seq: 2,
          state: 'sending',
          actions: [],
          token: '',
          request_id: `req_${item.id}`,
          last_action: { action_id: sendFrame.action_id, outcome: 'ok' },
        })
      );
      await receiveFrame(page, {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: `req_${item.id}`,
        action_id: sendFrame.action_id,
        outcome: 'unknown',
        reason: 'delivery unconfirmed',
      });
      await expect(card).toHaveAttribute('data-draft-state', 'delivery_unconfirmed');

      await receiveFrame(
        page,
        draftMsg({
          draft_id: item.id,
          revision: 1,
          seq: 3,
          state: 'failed',
          failure_code: item.failureCode,
          actions: [],
          token: '',
          request_id: `req_${item.id}`,
        })
      );
      await expect(card).toHaveAttribute('data-draft-state', 'failed');
      await expect(card.locator('[data-draft-heading]')).toContainText(item.wantText);
      await expect(card.locator('[data-draft-send]')).toHaveCount(0);

      // Late draft snapshot cannot revive terminal failed card.
      await receiveFrame(
        page,
        draftMsg({
          draft_id: item.id,
          revision: 1,
          seq: 4,
          state: 'draft',
          actions: ['send', 'edit', 'cancel'],
          token: 'tok_revive_attempt',
          request_id: `req_${item.id}`,
        })
      );
      await expect(card).toHaveAttribute('data-draft-state', 'failed');
      await expect(card.locator('[data-draft-send]')).toHaveCount(0);
    }

    // (b3) UNKNOWN -> silence -> stays Delivery unconfirmed; never restores send authority.
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_unk_silent',
        revision: 1,
        seq: 1,
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_g7_unk_silent',
        request_id: '',
      })
    );
    const silentCard = page.locator('scion-voice-draft-card [data-draft-card="dr_g7_unk_silent"]');
    await silentCard.locator('[data-draft-send]').click();
    const silentSend = (await getSentFrames(page)).find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_g7_unk_silent' && f.action === 'send'
    ) as { action_id: string };
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_unk_silent',
        revision: 1,
        seq: 2,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_g7_unk_silent',
        last_action: { action_id: silentSend.action_id, outcome: 'ok' },
      })
    );
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_unk_silent',
      action_id: silentSend.action_id,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    // Silence on receipt (unrelated caption only).
    await receiveFrame(page, {
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'sp_silent_check',
      seq: 1,
      text: 'Standing by.',
      final: true,
    });
    await expect(silentCard).toHaveAttribute('data-draft-state', 'delivery_unconfirmed');
    await expect(silentCard.locator('[data-draft-heading]')).toContainText('Delivery unconfirmed');
    await expect(silentCard.locator('[data-draft-send]')).toHaveCount(0);

    // Final counters: 5 drafts seen, 0 user-composed sends, 0 cancellations, exactly 2 confirmed dispatches.
    expect(await page.evaluate(() => window.__scionVoiceStats?.().actionCounters)).toEqual({
      drafts: 5,
      userComposedSends: 0,
      cancellations: 0,
      dispatches: 2,
    });
  });

  test('G7 acceptance (grounded draft): reconnect and eviction never silently resend', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true, sessionId: 'vs_g7_dr_1' });
    await openVoiceAndConnect(page);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_reconn',
        revision: 1,
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'G7 reconnect no-resend draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_g7_reconn',
        request_id: '',
      })
    );
    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_g7_reconn"]');
    await card.locator('[data-draft-send]').click();
    const send0 = (await getSentFrames(page, 0)).find(
      (f) => f.type === 'draft.action' && f.draft_id === 'dr_g7_reconn' && f.action === 'send'
    ) as { action_id: string };
    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_reconn',
        revision: 1,
        seq: 2,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_g7_reconn',
        last_action: { action_id: send0.action_id, outcome: 'ok' },
      }),
      0
    );

    const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();

    // 1. Network drop (1006) during sending -> delivery_unconfirmed -> reconnect (new session_id).
    await dropSocket(page, 0, 1006, 'network_drop');
    await expect(card).toHaveAttribute('data-draft-state', 'delivery_unconfirmed');
    await expect(card.locator('[data-draft-send]')).toHaveCount(0);

    await setNextSessionId(page, 'vs_g7_dr_2');
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await expect
      .poll(async () => page.evaluate(() => window.__mockVoiceHub?.sockets.length ?? 0))
      .toBe(2);

    expect(
      (await getSentFrames(page, 1)).filter((f) => f.type === 'draft.action' && f.action === 'send')
    ).toHaveLength(0);
    expect(
      (await getAllSentFrames(page)).filter((f) => f.type === 'draft.action' && f.action === 'send')
    ).toHaveLength(1);
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(0);

    // 2. Eviction (1008 voice_config_changed) -> reconnect -> still zero resends.
    await dropSocket(page, 1, 1008, 'voice_config_changed');
    await setNextSessionId(page, 'vs_g7_dr_3');
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await expect
      .poll(async () => page.evaluate(() => window.__mockVoiceHub?.sockets.length ?? 0))
      .toBe(3);

    expect(
      (await getSentFrames(page, 2)).filter((f) => f.type === 'draft.action' && f.action === 'send')
    ).toHaveLength(0);
    expect(
      (await getAllSentFrames(page)).filter((f) => f.type === 'draft.action' && f.action === 'send')
    ).toHaveLength(1);
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(0);

    // 3. Confirm via read-only Check status -> dispatches becomes 1; subsequent eviction + reconnect keeps dispatches=1 and sends=1.
    await card.locator('[data-draft-check-status]').click();
    const checkFrame = (await getSentFrames(page, 2)).find(
      (f) => f.type === 'draft.action' && f.action === 'check_status'
    ) as { action_id: string };
    await receiveFrame(
      page,
      {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_g7_reconn',
        action_id: checkFrame.action_id,
        outcome: 'accepted',
        message_id: 'msg_g7_reconn',
      },
      2
    );
    await expect(card).toHaveAttribute('data-draft-state', 'accepted');
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(1);

    await dropSocket(page, 2, 1001, 'going_away');
    await setNextSessionId(page, 'vs_g7_dr_4');
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await expect
      .poll(async () => page.evaluate(() => window.__mockVoiceHub?.sockets.length ?? 0))
      .toBe(4);

    expect(
      (await getSentFrames(page, 3)).filter((f) => f.type === 'draft.action' && f.action === 'send')
    ).toHaveLength(0);
    expect(
      (await getAllSentFrames(page)).filter((f) => f.type === 'draft.action' && f.action === 'send')
    ).toHaveLength(1);
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(1);
  });

  test('G7 acceptance (Gemini manual composer): confirmed single send, UNKNOWN recovery (accepted, denied, ambiguous, silence), and late receipt never restores send authority', async ({
    page,
  }) => {
    let restSendCount = 0;
    await setupVoiceMockHub(page, {
      draftGranted: true,
      onRestDelegateSend: () => {
        restSendCount++;
      },
    });
    await openVoiceAndConnect(page);

    const openOfferAndSubmit = async (
      offerId: string,
      seq: number,
      text: string
    ): Promise<string> => {
      await receiveFrame(
        page,
        draftMsg({
          draft_id: offerId,
          revision: 1,
          seq,
          state: 'composer',
          recipient_label: '',
          project_label: '',
          body: '',
          reason_category: 'evidence_unavailable',
          actions: ['compose', 'dismiss'],
          token: '',
          request_id: '',
        })
      );
      await page
        .locator(`scion-voice-draft-card [data-draft-card="${offerId}"] [data-draft-compose]`)
        .click();
      const composer = page.locator('scion-voice-blank-composer [data-composer-card]');
      await expect(composer).toBeVisible();
      await expect(composer.locator('[data-composer-recipient]')).toHaveValue('');
      await expect(composer.locator('[data-composer-body]')).toHaveValue('');
      await composer
        .locator('[data-composer-recipient]')
        .selectOption('11111111-1111-1111-1111-111111111111');
      await composer.locator('[data-composer-body]').fill(text);
      await composer.locator('[data-composer-send]').click();
      await composer.locator('[data-composer-send]').click({ force: true });

      const matching = (await getSentFrames(page)).filter(
        (f) => f.type === 'draft.action' && f.action === 'compose' && f.draft_id === offerId
      );
      expect(matching).toHaveLength(1);
      return String(matching[0].action_id);
    };

    const composer = page.locator('scion-voice-blank-composer [data-composer-card]');

    // (a) One confirmed single send (exactly one dispatch observed).
    const act1 = await openOfferAndSubmit('dr_g7_gem_1', 1, 'G7 Gemini confirmed send');
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_1',
      action_id: act1,
      outcome: 'accepted',
      message_id: 'msg_g7_gem_1',
    });
    await expect(composer).toHaveCount(0);
    await expect(page.locator('scion-page-voice [data-composer-status-notice]')).toContainText(
      'Message sent to Build · Atlas.'
    );
    expect(await page.evaluate(() => window.__scionVoiceStats?.().actionCounters)).toEqual({
      drafts: 0,
      userComposedSends: 1,
      cancellations: 0,
      dispatches: 1,
    });

    // (b1) UNKNOWN -> Delivery unconfirmed -> late accepted -> Sent; never restores send authority.
    const act2 = await openOfferAndSubmit('dr_g7_gem_2', 2, 'G7 Gemini late accepted');
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_2',
      action_id: act2,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'delivery_unconfirmed');
    await expect(composer.locator('[data-composer-send]')).toHaveCount(0);
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_2',
      action_id: act2,
      outcome: 'accepted',
      message_id: 'msg_g7_gem_2',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'sent');
    await expect(composer.locator('[data-composer-heading]')).toContainText('Sent');
    await expect(composer.locator('[data-composer-send]')).toHaveCount(0);
    await expect(composer.locator('[data-composer-recipient]')).toHaveCount(0);
    await expect(composer.locator('[data-composer-body]')).toHaveCount(0);
    await composer.locator('[data-composer-dismiss]').click();

    // (b2) UNKNOWN -> late denied -> Not sent; never restores send authority.
    const act3 = await openOfferAndSubmit('dr_g7_gem_3', 3, 'G7 Gemini late denied');
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_3',
      action_id: act3,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_3',
      action_id: act3,
      outcome: 'denied',
      reason: 'unavailable',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'not_sent');
    await expect(composer.locator('[data-composer-heading]')).toContainText('Not sent');
    await expect(composer.locator('[data-composer-send]')).toHaveCount(0);
    await composer.locator('[data-composer-dismiss]').click();

    // (b3) UNKNOWN -> late ambiguous -> Not sent; replayed accepted ignored; never restores send authority.
    const act4 = await openOfferAndSubmit('dr_g7_gem_4', 4, 'G7 Gemini late ambiguous');
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_4',
      action_id: act4,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_4',
      action_id: act4,
      outcome: 'ambiguous',
      reason: 'multiple_matches',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'not_sent');
    await expect(composer.locator('[data-composer-heading]')).toContainText('Not sent');
    await expect(composer.locator('[data-composer-send]')).toHaveCount(0);
    await expect(composer.locator('[data-composer-open-conversation]')).toHaveCount(0);
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_4',
      action_id: act4,
      outcome: 'accepted',
      message_id: 'msg_g7_gem_4_replay',
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'not_sent');
    await composer.locator('[data-composer-dismiss]').click();

    // (b4) UNKNOWN -> silence -> stays Delivery unconfirmed; never restores send authority.
    const act5 = await openOfferAndSubmit('dr_g7_gem_5', 5, 'G7 Gemini silence');
    await receiveFrame(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_g7_gem_5',
      action_id: act5,
      outcome: 'unknown',
      reason: 'delivery unconfirmed',
    });
    await receiveFrame(page, {
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'sp_g7_gem_silence',
      seq: 1,
      text: 'Standing by.',
      final: true,
    });
    await expect(composer).toHaveAttribute('data-composer-late-status', 'delivery_unconfirmed');
    await expect(composer.locator('[data-composer-heading]')).toContainText('Delivery unconfirmed');
    await expect(composer.locator('[data-composer-send]')).toHaveCount(0);
    await composer.locator('[data-composer-dismiss]').click();

    expect(restSendCount).toBe(0);
    expect(await page.evaluate(() => window.__scionVoiceStats?.().actionCounters)).toEqual({
      drafts: 0,
      userComposedSends: 2,
      cancellations: 0,
      dispatches: 2,
    });
  });

  test('G7 acceptance (Gemini manual composer): reconnect and eviction never silently resend', async ({
    page,
  }) => {
    let restSendCount = 0;
    await setupVoiceMockHub(page, {
      draftGranted: true,
      sessionId: 'vs_g7_gem_1',
      onRestDelegateSend: () => {
        restSendCount++;
      },
    });
    await openVoiceAndConnect(page);

    await receiveFrame(
      page,
      draftMsg({
        draft_id: 'dr_g7_gem_reconn',
        revision: 1,
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
        token: '',
        request_id: '',
      })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_g7_gem_reconn"] [data-draft-compose]')
      .click();
    const composer = page.locator('scion-voice-blank-composer [data-composer-card]');
    await composer
      .locator('[data-composer-recipient]')
      .selectOption('11111111-1111-1111-1111-111111111111');
    await composer.locator('[data-composer-body]').fill('G7 Gemini reconnect no-resend');
    await composer.locator('[data-composer-send]').click();

    const compose0 = (await getSentFrames(page, 0)).filter(
      (f) => f.type === 'draft.action' && f.action === 'compose'
    );
    expect(compose0).toHaveLength(1);
    const composeActionId = String(compose0[0].action_id);

    const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();

    // 1. Network drop (1006) during submitting -> unconfirmed -> reconnect (new session_id).
    await dropSocket(page, 0, 1006, 'network_drop');
    await expect(composer).toHaveAttribute('data-composer-phase', 'unconfirmed');
    await expect(composer).toHaveAttribute('data-composer-late-status', 'delivery_unconfirmed');
    await expect(composer.locator('[data-composer-send]')).toHaveCount(0);

    await setNextSessionId(page, 'vs_g7_gem_2');
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await expect
      .poll(async () => page.evaluate(() => window.__mockVoiceHub?.sockets.length ?? 0))
      .toBe(2);

    expect(
      (await getSentFrames(page, 1)).filter(
        (f) => f.type === 'draft.action' && f.action === 'compose'
      )
    ).toHaveLength(0);
    expect(
      (await getAllSentFrames(page)).filter(
        (f) => f.type === 'draft.action' && f.action === 'compose'
      )
    ).toHaveLength(1);
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(0);

    // 2. Eviction (1008 voice_config_changed) -> reconnect -> still zero resends.
    await dropSocket(page, 1, 1008, 'voice_config_changed');
    await setNextSessionId(page, 'vs_g7_gem_3');
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await expect
      .poll(async () => page.evaluate(() => window.__mockVoiceHub?.sockets.length ?? 0))
      .toBe(3);

    expect(
      (await getSentFrames(page, 2)).filter(
        (f) => f.type === 'draft.action' && f.action === 'compose'
      )
    ).toHaveLength(0);
    expect(
      (await getAllSentFrames(page)).filter(
        (f) => f.type === 'draft.action' && f.action === 'compose'
      )
    ).toHaveLength(1);
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(0);

    // 3. Late accepted receipt on new socket -> Sent (dispatches=1); subsequent eviction + reconnect keeps dispatches=1 and compose frames=1.
    await receiveFrame(
      page,
      {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_g7_gem_reconn',
        action_id: composeActionId,
        outcome: 'accepted',
        message_id: 'msg_g7_gem_reconn',
      },
      2
    );
    await expect(composer).toHaveAttribute('data-composer-late-status', 'sent');
    await expect(composer.locator('[data-composer-send]')).toHaveCount(0);
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(1);

    await dropSocket(page, 2, 1001, 'going_away');
    await setNextSessionId(page, 'vs_g7_gem_4');
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await micBtn.click();
    await expect
      .poll(async () => page.evaluate(() => window.__mockVoiceHub?.sockets.length ?? 0))
      .toBe(4);

    expect(
      (await getSentFrames(page, 3)).filter(
        (f) => f.type === 'draft.action' && f.action === 'compose'
      )
    ).toHaveLength(0);
    expect(
      (await getAllSentFrames(page)).filter(
        (f) => f.type === 'draft.action' && f.action === 'compose'
      )
    ).toHaveLength(1);
    expect(
      (await page.evaluate(() => window.__scionVoiceStats?.().actionCounters))?.dispatches
    ).toBe(1);
    expect(restSendCount).toBe(0);
  });
});
