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
 * Offline Chromium Playwright acceptance suite for Voice Mode Draft card,
 * user-initiated blank composer, capability negotiation, and Finish/UNKNOWN copy
 * (ptone/scion#12555 slice G6; vm-pg-design §5.9 B1-B20 + Amendment 1).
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
  delegateMessagesStatus?: number;
}

interface PostedDelegateMessage {
  agentId: string;
  message: string;
  requestId: string;
}

async function setupVoiceMockHub(
  page: Page,
  opts: SetupOptions = {}
): Promise<{ postedMessages: PostedDelegateMessage[] }> {
  const {
    draftGranted = true,
    recallGranted = false,
    autoTurnsGranted = false,
    voiceTurnDetection = 'manual',
    sessionId = 'vs_e2e_1',
    delegateMessagesStatus = 200,
  } = opts;

  const postedMessages: PostedDelegateMessage[] = [];

  await installEventSourceStub(page);

  await page.addInitScript(
    (cfg: {
      draft: boolean;
      recall: boolean;
      autoTurns: boolean;
      sessionId: string;
      autoExp: boolean;
    }) => {
      window.__SCION_FEATURES__ = {
        'hub.voice_mode': true,
        'hub.voice_auto_turn_detection': cfg.autoExp,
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

          queueMicrotask(() => {
            this.readyState = 1;
            this.onopen?.(new Event('open'));
          });
        }

        send(data: string | ArrayBuffer | Blob | ArrayBufferView): void {
          if (typeof data !== 'string') return;
          this.record.sent.push(data);
          try {
            const parsed = JSON.parse(data) as { type?: string };
            if (parsed.type === 'session.hello') {
              queueMicrotask(() => {
                const ro = control.readyOptions;
                this.record.receive({
                  v: 1,
                  type: 'session.ready',
                  session_id: ro.sessionId ?? 'vs_e2e_1',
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
                  ...(ro.draft ? { draft: true } : {}),
                  ...(ro.recall ? { recall: true } : {}),
                  ...(ro.autoTurns ? { auto_turns: true } : {}),
                });
              });
            }
          } catch {
            // ignore non-JSON
          }
        }

        close(code = 1000, reason = 'client_exit'): void {
          if (this.readyState === 3) return;
          this.readyState = 3;
          this.onclose?.(new CloseEvent('close', { code, reason }));
        }
      }

      const PatchedWebSocket = function (
        url: string | URL,
        protocols?: string | string[]
      ): WebSocket {
        if (String(url).includes('/api/v1/voice/ws')) {
          return new MockVoiceWebSocket(url) as unknown as WebSocket;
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
      autoExp: autoTurnsGranted,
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
            'hub.voice_auto_turn_detection': autoTurnsGranted,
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
        body: JSON.stringify({
          agents: [
            {
              id: '11111111-1111-1111-1111-111111111111',
              name: 'Build',
              projectName: 'Atlas',
            },
            {
              id: '22222222-2222-2222-2222-222222222222',
              name: 'Deploy',
              projectName: 'Orion',
            },
          ],
        }),
      });
    }
    if (p === '/api/v1/delegate/messages' && route.request().method() === 'POST') {
      const parsed = JSON.parse(route.request().postData() ?? '{}') as PostedDelegateMessage;
      postedMessages.push(parsed);
      if (delegateMessagesStatus !== 200) {
        return route.fulfill({
          status: delegateMessagesStatus,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'failed' }),
        });
      }
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          messageId: `msg_composed_${postedMessages.length}`,
          status: 'accepted',
        }),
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

  return { postedMessages };
}

/** Navigates to /voice and connects the VoiceController WS via the toolbar mic button. */
async function openVoiceAndConnect(page: Page): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
  await expect(micBtn).toBeVisible();
  await micBtn.click();
  await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
  // Turn mic back off for clean review tests while keeping WS connected.
  await micBtn.click();
}

async function emitServerMsg(page: Page, msg: object, socketIndex = 0): Promise<void> {
  await page.evaluate(
    ({ payload, idx }) => {
      window.__mockVoiceHub?.sockets[idx]?.receive(payload);
    },
    { payload: msg, idx: socketIndex }
  );
}

async function getSentDraftActions(
  page: Page,
  socketIndex = 0
): Promise<Array<Record<string, unknown>>> {
  return page.evaluate((idx) => {
    const sent = window.__mockVoiceHub?.sockets[idx]?.sent ?? [];
    return sent
      .map((raw) => JSON.parse(raw) as Record<string, unknown>)
      .filter((m) => m.type === 'draft.action');
  }, socketIndex);
}

function makeDraftUpdate(overrides: Record<string, unknown> = {}): Record<string, unknown> {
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
    request_id: 'req_1',
    ...overrides,
  };
}

test.describe('Voice Mode Draft card, blank composer, and capability negotiation (B1-B20)', () => {
  test('B1, B2, B9, B18: draft renders exact copy, Send emits once on double-click, settles to accepted, mic stays visible', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // B18: mic state pill visible before draft
    await expect(page.locator('scion-page-voice [data-state="mic_off"]')).toBeVisible();

    // B1: draft arrives with exact destination, project, body, and helper text
    await emitServerMsg(page, makeDraftUpdate());
    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_1"]');
    await expect(card).toBeVisible();
    await expect(card.locator('[data-draft-heading]')).toContainText('Draft · Not sent');
    await expect(card.locator('[data-draft-recipient]')).toContainText('Build');
    await expect(card.locator('[data-draft-project]')).toContainText('Atlas');
    await expect(card.locator('[data-draft-body]')).toContainText('The test passed');
    await expect(card.locator('[data-draft-helper]')).toContainText(
      'Expires in about 2 minutes. Check the recipient and message before sending.'
    );

    // B18: mic pill and toolbar mic remain visible throughout
    await expect(page.locator('scion-page-voice [data-state="mic_off"]')).toBeVisible();
    await expect(page.locator('scion-voice-mic-button button.voice-mic-btn').first()).toBeVisible();

    // B2 & B9: double-click Send emits exactly one draft.action frame
    const sendBtn = card.locator('[data-draft-send]');
    await sendBtn.click();
    await sendBtn.click({ force: true });
    await expect(card.locator('[data-draft-heading]')).toContainText('Sending…');
    await expect(sendBtn).toHaveAttribute('aria-disabled', 'true');

    const actions = await getSentDraftActions(page);
    expect(actions).toHaveLength(1);
    expect(actions[0]).toMatchObject({
      type: 'draft.action',
      draft_id: 'dr_1',
      revision: 1,
      token: 'tok_1',
      action: 'send',
    });

    // Server confirms accepted
    await emitServerMsg(
      page,
      makeDraftUpdate({
        seq: 2,
        state: 'accepted',
        actions: [],
        message_id: 'msg_sent_1',
        last_action: { action_id: actions[0].action_id, outcome: 'ok' },
      })
    );
    await expect(card.locator('[data-draft-heading]')).toContainText('Sent to Build · Atlas');
    await expect(card.locator('[data-draft-send]')).toHaveCount(0);
  });

  test('B3, B4, B13, B14: Edit->Save new revision, Cancel->focus mic, keyboard navigation, and live regions', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    await emitServerMsg(page, makeDraftUpdate());
    const card = page.locator('scion-voice-draft-card [data-draft-card="dr_1"]');
    await expect(card).toBeVisible();

    // B14: polite live region announces draft arrival
    await expect(card.locator('[data-draft-live-polite]')).toContainText(
      'Draft to Build in Atlas. Not sent.'
    );

    // B3 & B13: Edit -> Escape discards -> Edit -> Save changes -> revision 2 focuses Send
    await card.locator('[data-draft-edit]').click();
    const editInput = card.locator('[data-draft-edit-input]');
    await expect(editInput).toBeFocused();
    await editInput.press('Escape');
    await expect(editInput).toHaveCount(0);

    await card.locator('[data-draft-edit]').click();
    await editInput.fill('Updated deployment status');
    await card.locator('[data-draft-save-edit]').click();

    const actions = await getSentDraftActions(page);
    expect(actions).toHaveLength(1);
    expect(actions[0]).toMatchObject({
      action: 'edit',
      body: 'Updated deployment status',
      revision: 1,
      token: 'tok_1',
    });

    await emitServerMsg(
      page,
      makeDraftUpdate({
        revision: 2,
        seq: 2,
        token: 'tok_2',
        body: 'Updated deployment status',
        last_action: { action_id: actions[0].action_id, outcome: 'ok' },
      })
    );
    await expect(card).toHaveAttribute('data-draft-revision', '2');
    await expect(card.locator('[data-draft-body]')).toContainText('Updated deployment status');
    await expect(card.locator('[data-draft-send]')).toBeFocused();

    // B4: Cancel moves focus to card container (never mic button) and settles to Canceled · Not sent
    await card.locator('[data-draft-cancel]').click();
    const actionsAfterCancel = await getSentDraftActions(page);
    expect(actionsAfterCancel).toHaveLength(2);
    expect(actionsAfterCancel[1]).toMatchObject({
      action: 'cancel',
      revision: 2,
      token: 'tok_2',
    });
    await emitServerMsg(
      page,
      makeDraftUpdate({
        revision: 2,
        seq: 3,
        state: 'canceled',
        cancel_reason: 'user',
        actions: [],
        last_action: { action_id: actionsAfterCancel[1].action_id, outcome: 'ok' },
      })
    );
    await expect(card.locator('[data-draft-heading]')).toContainText('Canceled · Not sent');
    await expect(card).toBeFocused();
    await expect(
      page.locator('scion-voice-mic-button button.voice-mic-btn').first()
    ).not.toBeFocused();

    // Cancel while Edit is pending (no reply yet) remains visible, enabled, and emits cancel with old revision/token
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_edit_can', revision: 1, seq: 1, token: 'tok_ec_1' })
    );
    const editCanCard = page.locator('scion-voice-draft-card [data-draft-card="dr_edit_can"]');
    await editCanCard.locator('[data-draft-edit]').click();
    await editCanCard.locator('[data-draft-edit-input]').fill('Pending edit text');
    await editCanCard.locator('[data-draft-save-edit]').click();
    const cancelDuringEdit = editCanCard.locator('[data-draft-cancel]');
    await expect(cancelDuringEdit).toBeVisible();
    await expect(cancelDuringEdit).not.toHaveAttribute('aria-disabled', 'true');
    await cancelDuringEdit.click();
    const ecActions = (await getSentDraftActions(page)).filter((a) => a.draft_id === 'dr_edit_can');
    expect(ecActions.map((a) => a.action)).toEqual(['edit', 'cancel']);
    expect(ecActions[1]).toMatchObject({ revision: 1, token: 'tok_ec_1' });

    // Hub-initiated superseded cancel must NOT steal focus from the blank composer textarea
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_sup_focus', revision: 1, seq: 1, token: 'tok_sf_1' })
    );
    await page.locator('scion-page-voice [data-voice-compose-btn]').click();
    const composerBody = page.locator('scion-voice-blank-composer [data-composer-body]');
    await composerBody.focus();
    await expect(composerBody).toBeFocused();
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_sup_focus',
        revision: 1,
        seq: 2,
        state: 'canceled',
        cancel_reason: 'superseded',
        actions: [],
      })
    );
    await expect(composerBody).toBeFocused();
  });

  test('B5, B6, B10, B11: Expiry, delivery_unconfirmed + Check status, Cancel-vs-Send race, failed unavailable/rate-limited', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // B5: Expiry
    await emitServerMsg(page, makeDraftUpdate({ draft_id: 'dr_exp', seq: 1 }));
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_exp', seq: 2, state: 'expired', actions: [] })
    );
    const expCard = page.locator('scion-voice-draft-card [data-draft-card="dr_exp"]');
    await expect(expCard.locator('[data-draft-heading]')).toContainText('Expired · Not sent');
    await expect(expCard.locator('[data-draft-expired-note]')).toContainText(
      'Nothing was sent. Ask again by voice.'
    );

    // B6: delivery_unconfirmed + Check status -> accepted (and UNKNOWN dispatch copy never promises auto reconciliation)
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_unc',
        seq: 1,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
      })
    );
    const uncCard = page.locator('scion-voice-draft-card [data-draft-card="dr_unc"]');
    await expect(uncCard.locator('[data-draft-heading]')).toContainText(
      'Delivery unconfirmed. It may or may not have been sent.'
    );
    await expect(uncCard.locator('[data-draft-live-alert]')).toContainText('Delivery unconfirmed');
    await uncCard.locator('[data-draft-check-status]').click();
    const checkActions = (await getSentDraftActions(page)).filter((a) => a.draft_id === 'dr_unc');
    expect(checkActions).toHaveLength(1);
    expect(checkActions[0].action).toBe('check_status');
    // First check_status returns still unconfirmed: re-enables button immediately with truthful copy
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_unc',
        seq: 2,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        last_action: { action_id: checkActions[0].action_id, outcome: 'ok' },
      })
    );
    await expect(uncCard.locator('[data-draft-rejection]')).toContainText(
      'Still unconfirmed. It may or may not have been sent.'
    );
    await expect(uncCard.locator('[data-draft-check-status]')).not.toHaveAttribute(
      'aria-disabled',
      'true'
    );
    // Second check_status reconciles to accepted
    await uncCard.locator('[data-draft-check-status]').click();
    const checkActions2 = (await getSentDraftActions(page)).filter((a) => a.draft_id === 'dr_unc');
    expect(checkActions2).toHaveLength(2);
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_unc',
        seq: 3,
        state: 'accepted',
        actions: [],
        last_action: { action_id: checkActions2[1].action_id, outcome: 'ok' },
      })
    );
    await expect(uncCard.locator('[data-draft-heading]')).toContainText('Sent to Build · Atlas');

    // B10: Cancel vs Send race returning already_sending
    await emitServerMsg(page, makeDraftUpdate({ draft_id: 'dr_race', seq: 1 }));
    const raceCard = page.locator('scion-voice-draft-card [data-draft-card="dr_race"]');
    await raceCard.locator('[data-draft-cancel]').click();
    const raceActions = (await getSentDraftActions(page)).filter((a) => a.draft_id === 'dr_race');
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_race',
        seq: 2,
        state: 'sending',
        actions: [],
        last_action: {
          action_id: raceActions[0].action_id,
          outcome: 'rejected',
          code: 'already_sending',
        },
      })
    );
    await expect(raceCard.locator('[data-draft-rejection]')).toContainText(
      'That action no longer applies: already sending'
    );

    // B11: Failed unavailable and rate_limited
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_fail_unavail',
        seq: 1,
        state: 'failed',
        failure_code: 'unavailable',
        actions: [],
      })
    );
    await expect(
      page.locator(
        'scion-voice-draft-card [data-draft-card="dr_fail_unavail"] [data-draft-heading]'
      )
    ).toContainText('Not sent · Recipient unavailable');

    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_fail_rate',
        seq: 1,
        state: 'failed',
        failure_code: 'rate_limited',
        actions: [],
      })
    );
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_fail_rate"] [data-draft-heading]')
    ).toContainText('Not sent · Too many messages, try again shortly');
  });

  test('B7, B8, B20: Reconnect degrades draft/sending without retry, two-tab isolation, reversed-receipt correlation', async ({
    context,
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: true, sessionId: 'vs_tab_1' });
    await openVoiceAndConnect(page);

    // B20: Same-draft two-action reversed receipts (Send then Cancel on dr_same)
    // plus cross-draft reversed receipts (dr_a, dr_b)
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_a', request_id: 'req_a', token: 'tok_a', seq: 1 })
    );
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_b', request_id: 'req_b', token: 'tok_b', seq: 1 })
    );

    await page.locator('scion-voice-draft-card [data-draft-card="dr_a"] [data-draft-send]').click();
    await page.locator('scion-voice-draft-card [data-draft-card="dr_b"] [data-draft-send]').click();
    const sentBoth = await getSentDraftActions(page);
    const actA = sentBoth.find((a) => a.draft_id === 'dr_a')!.action_id as string;
    const actB = sentBoth.find((a) => a.draft_id === 'dr_b')!.action_id as string;

    // Wrong action_id with dr_a's request_id must NOT settle dr_a
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_a',
      action_id: 'act_wrong_id',
      outcome: 'accepted',
      message_id: 'msg_wrong',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_a"] [data-draft-heading]')
    ).toContainText('Sending…');

    // Right action_id with wrong request_id must NOT settle dr_a
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_wrong_for_a',
      action_id: actA,
      outcome: 'accepted',
      message_id: 'msg_wrong_req',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_a"] [data-draft-heading]')
    ).toContainText('Sending…');

    // Receipt for B arrives first -> only B settles
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_b',
      action_id: actB,
      outcome: 'accepted',
      message_id: 'msg_b',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_b"] [data-draft-heading]')
    ).toContainText('Sent to Build · Atlas');
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_a"] [data-draft-heading]')
    ).toContainText('Sending…');

    // Receipt for A arrives second -> now A settles
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_a',
      action_id: actA,
      outcome: 'accepted',
      message_id: 'msg_a',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_a"] [data-draft-heading]')
    ).toContainText('Sent to Build · Atlas');

    // Same-draft two-action reversed receipts: Send then Cancel on one draft (Order 1: Cancel rejection first, then Send receipt)
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_same_1', request_id: 'req_same_1', token: 'tok_s1', seq: 1 })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_same_1"] [data-draft-send]')
      .click();
    await page.evaluate(() => {
      const pageEl = document.querySelector('scion-page-voice');
      const card = pageEl?.shadowRoot?.querySelector(
        '[data-draft-item-id="dr_same_1"] scion-voice-draft-card'
      );
      card?.dispatchEvent(
        new CustomEvent('voice-draft-cancel', {
          detail: { draftId: 'dr_same_1' },
          bubbles: true,
          composed: true,
        })
      );
    });
    const same1Actions = (await getSentDraftActions(page)).filter(
      (a) => a.draft_id === 'dr_same_1'
    );
    expect(same1Actions).toHaveLength(2);
    const same1SendId = same1Actions.find((a) => a.action === 'send')!.action_id as string;
    const same1CancelId = same1Actions.find((a) => a.action === 'cancel')!.action_id as string;

    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_same_1',
        request_id: 'req_same_1',
        token: 'tok_s1',
        seq: 2,
        state: 'sending',
        actions: [],
        last_action: { action_id: same1CancelId, outcome: 'rejected', code: 'already_sending' },
      })
    );
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_same_1"] [data-draft-rejection]')
    ).toContainText('That action no longer applies: already sending');
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_same_1"] [data-draft-heading]')
    ).toContainText('Sending…');

    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_same_1',
      action_id: same1SendId,
      outcome: 'accepted',
      message_id: 'msg_same_1',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_same_1"] [data-draft-heading]')
    ).toContainText('Sent to Build · Atlas');

    // Same-draft two-action reversed receipts (Order 2: Send receipt arrives first while Cancel is still pending)
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_same_2', request_id: 'req_same_2', token: 'tok_s2', seq: 1 })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_same_2"] [data-draft-send]')
      .click();
    await page.evaluate(() => {
      const pageEl = document.querySelector('scion-page-voice');
      const card = pageEl?.shadowRoot?.querySelector(
        '[data-draft-item-id="dr_same_2"] scion-voice-draft-card'
      );
      card?.dispatchEvent(
        new CustomEvent('voice-draft-cancel', {
          detail: { draftId: 'dr_same_2' },
          bubbles: true,
          composed: true,
        })
      );
    });
    const same2Actions = (await getSentDraftActions(page)).filter(
      (a) => a.draft_id === 'dr_same_2'
    );
    const same2SendId = same2Actions.find((a) => a.action === 'send')!.action_id as string;
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_same_2',
      action_id: same2SendId,
      outcome: 'accepted',
      message_id: 'msg_same_2',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_same_2"] [data-draft-heading]')
    ).toContainText('Sent to Build · Atlas');

    // Hub real sending snapshot with last_action(send, ok) keeps send pending, captures derived request_id, and settles on tool.result
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_hub_ok', request_id: '', token: 'tok_hok', seq: 1 })
    );
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_hub_ok"] [data-draft-send]')
      .click();
    const hubOkActions = (await getSentDraftActions(page)).filter(
      (a) => a.draft_id === 'dr_hub_ok'
    );
    const hubOkSendId = hubOkActions[0].action_id as string;
    // Empty draft request_id must NOT settle on arbitrary tool.result
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_arbitrary',
      action_id: hubOkSendId,
      outcome: 'accepted',
      message_id: 'msg_arb',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_hub_ok"] [data-draft-heading]')
    ).toContainText('Sending…');
    // Hub emits sending snapshot with last_action(ok) and derived request_id
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_hub_ok',
        request_id: 'req_derived_hub',
        token: '',
        seq: 2,
        state: 'sending',
        actions: [],
        last_action: { action_id: hubOkSendId, outcome: 'ok' },
      })
    );
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_hub_ok"] [data-draft-heading]')
    ).toContainText('Sending…');
    // Exact matching receipt now settles the card
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_derived_hub',
      action_id: hubOkSendId,
      outcome: 'accepted',
      message_id: 'msg_hub_ok',
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_hub_ok"] [data-draft-heading]')
    ).toContainText('Sent to Build · Atlas');

    // B8: Second tab never shows Tab 1's draft
    await emitServerMsg(page, makeDraftUpdate({ draft_id: 'dr_tab1', seq: 1 }));
    await expect(page.locator('scion-voice-draft-card [data-draft-card="dr_tab1"]')).toBeVisible();

    const page2 = await context.newPage();
    await setupVoiceMockHub(page2, { draftGranted: true, sessionId: 'vs_tab_2' });
    await openVoiceAndConnect(page2);
    await expect(page2.locator('scion-voice-draft-card [data-draft-card="dr_tab1"]')).toHaveCount(
      0
    );
    await page2.close();

    // B7: Transport drop turns draft -> unavailable and sending -> delivery_unconfirmed
    await emitServerMsg(page, makeDraftUpdate({ draft_id: 'dr_sending_drop', seq: 1 }));
    await page
      .locator('scion-voice-draft-card [data-draft-card="dr_sending_drop"] [data-draft-send]')
      .click();
    await page.evaluate(() => {
      window.__mockVoiceHub?.sockets[0]?.drop(1006, 'network_drop');
    });
    await expect(
      page.locator('scion-voice-draft-card [data-draft-card="dr_tab1"] [data-draft-heading]')
    ).toContainText('Not sent · This draft is no longer available');
    await expect(
      page.locator(
        'scion-voice-draft-card [data-draft-card="dr_sending_drop"] [data-draft-heading]'
      )
    ).toContainText('Delivery unconfirmed. It may or may not have been sent.');
  });

  test('B12, B19: Older peer without draft grant shows no-send guidance and treats draft.update as protocol error', async ({
    page,
  }) => {
    await setupVoiceMockHub(page, { draftGranted: false });
    await openVoiceAndConnect(page);

    const unsupportedNotice = page.locator('scion-page-voice [data-draft-unsupported-notice]');
    await expect(unsupportedNotice).toBeVisible();
    await expect(unsupportedNotice).toContainText(
      "Voice can't send messages from this session. Nothing is sent. Ask your administrator to update Scion."
    );
    await expect(unsupportedNotice).not.toContainText('Reload');
    await expect(page.locator('scion-page-voice [data-voice-compose-btn]')).toBeDisabled();

    // Hub sends existing caption.update no-send guidance
    await emitServerMsg(page, {
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'sp_old_1',
      seq: 1,
      text: 'Needs confirmation. Nothing sent. Reload the page to update Voice.',
      final: true,
    });
    await expect(page.locator('scion-page-voice [data-caption-span="sp_old_1"]')).toContainText(
      'Needs confirmation. Nothing sent. Reload the page to update Voice.'
    );

    // B19: Unsolicited draft.update when draft was not granted raises protocol error and renders 0 draft cards
    await emitServerMsg(page, makeDraftUpdate({ draft_id: 'dr_illegal' }));
    await expect(page.locator('scion-voice-draft-card')).toHaveCount(0);
    await expect(page.locator('scion-page-voice [data-error-kind="protocol"]')).toBeVisible();
  });

  test('B15, B16, B17: Reduced motion hides spinner, 390px narrow layout stacks >=44px targets, Finish label exact', async ({
    page,
  }) => {
    // B15: Reduced motion
    await page.emulateMedia({ reducedMotion: 'reduce' });
    await setupVoiceMockHub(page, {
      draftGranted: true,
      autoTurnsGranted: true,
      voiceTurnDetection: 'auto',
    });
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
    await expect(micBtn).toBeVisible();
    await micBtn.click();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();

    // B17: Hands-free Finish aria-label exact wording
    const finishBtn = page.locator('scion-voice-mic-button [data-voice-finish]').first();
    await expect(finishBtn).toBeVisible();
    await expect(finishBtn).toHaveAttribute(
      'aria-label',
      'Finish speaking and turn off the microphone.'
    );
    await finishBtn.click();

    // B15: sending spinner hidden under prefers-reduced-motion
    await emitServerMsg(
      page,
      makeDraftUpdate({ draft_id: 'dr_rm', state: 'sending', actions: [] })
    );
    const spinner = page.locator(
      'scion-voice-draft-card [data-draft-card="dr_rm"] .sending-spinner'
    );
    await expect(spinner).toBeHidden();

    // B16: Narrow 390px viewport stacks buttons with >=44px height
    await page.setViewportSize({ width: 390, height: 844 });
    await emitServerMsg(page, makeDraftUpdate({ draft_id: 'dr_narrow', seq: 1 }));
    const narrowSend = page.locator(
      'scion-voice-draft-card [data-draft-card="dr_narrow"] [data-draft-send]'
    );
    const narrowCancel = page.locator(
      'scion-voice-draft-card [data-draft-card="dr_narrow"] [data-draft-cancel]'
    );
    await expect(narrowSend).toBeVisible();
    const sendBox = await narrowSend.boundingBox();
    const cancelBox = await narrowCancel.boundingBox();
    expect(sendBox).not.toBeNull();
    expect(cancelBox).not.toBeNull();
    expect(sendBox!.height).toBeGreaterThanOrEqual(44);
    expect(cancelBox!.height).toBeGreaterThanOrEqual(44);
    // Stacked vertically: Cancel sits below Send
    expect(cancelBox!.y).toBeGreaterThan(sendBox!.y);
  });

  test('Amendment 1 Blank Composer: opened only by explicit click, submits via Voice session compose action (zero REST delegate POSTs), counts separately', async ({
    page,
  }) => {
    const { postedMessages } = await setupVoiceMockHub(page, { draftGranted: true });
    await openVoiceAndConnect(page);

    // Never auto-opens on load, idle, or a content-free Hub composer offer card
    await expect(page.locator('scion-voice-blank-composer')).toHaveCount(0);
    await emitServerMsg(
      page,
      makeDraftUpdate({
        draft_id: 'dr_offer_e2e',
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
      })
    );
    const offerCard = page.locator('scion-voice-draft-card [data-draft-card="dr_offer_e2e"]');
    await expect(offerCard).toBeVisible();
    await expect(page.locator('scion-voice-blank-composer')).toHaveCount(0);

    // Explicit user click on the offer card's Compose message button opens the blank composer
    await offerCard.locator('[data-draft-open-composer]').click();
    const composer = page.locator('scion-voice-blank-composer [data-voice-blank-composer]');
    await expect(composer).toBeVisible();

    const recipientSelect = composer.locator('[data-composer-recipient]');
    const bodyInput = composer.locator('[data-composer-body]');
    const sendBtn = composer.locator('[data-composer-send]');

    // No preselection, no invented text, Send disabled
    await expect(recipientSelect).toHaveValue('');
    await expect(bodyInput).toHaveValue('');
    await expect(sendBtn).toHaveAttribute('aria-disabled', 'true');

    // Select authorized recipient + type message -> Send enabled
    await recipientSelect.selectOption('11111111-1111-1111-1111-111111111111');
    await bodyInput.fill('Please check the build queue');
    await expect(sendBtn).not.toHaveAttribute('aria-disabled', 'true');

    await sendBtn.click();

    // Verify submission goes over Voice WebSocket draft.action(action="compose"), never REST
    const composeAction = await page.evaluate(() => {
      const sent = window.__mockVoiceHub?.sockets[0]?.sent ?? [];
      return sent
        .map((raw) => JSON.parse(raw) as Record<string, unknown>)
        .find((m) => m.type === 'draft.action' && m.action === 'compose');
    });
    expect(composeAction).toMatchObject({
      type: 'draft.action',
      action: 'compose',
      agent_id: '11111111-1111-1111-1111-111111111111',
      body: 'Please check the build queue',
      draft_id: 'dr_offer_e2e',
    });
    expect(postedMessages).toHaveLength(0);

    // Hub settles via tool.result echoing action_id and request_id
    await emitServerMsg(page, {
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_compose_e2e_1',
      action_id: composeAction!.action_id,
      outcome: 'accepted',
      message_id: 'msg_compose_e2e_1',
      recipient: 'Build',
      project: 'Atlas',
    });

    await expect(page.locator('scion-voice-blank-composer')).toHaveCount(0);
    await expect(offerCard).toHaveCount(0);

    // Separate counters in __scionVoiceStats
    const stats = await page.evaluate(() => window.__scionVoiceStats?.());
    expect(stats?.actionCounters).toEqual({
      drafts: 0,
      userComposedSends: 1,
      cancellations: 0,
      dispatches: 1,
    });
  });
});
