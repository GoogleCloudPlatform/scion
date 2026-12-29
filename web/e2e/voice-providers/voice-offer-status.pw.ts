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
 * Offline Chromium Playwright E2E proof for Voice Mode Offer Synthesis Web UX
 * (ptone/scion#12596, PR 2).
 *
 * Strictly offline: all Hub HTTP routes and /api/v1/voice/ws are mocked locally
 * with synthetic fixtures only, zero paid calls, and zero credentials.
 */

import { mkdirSync } from 'node:fs';
import { join } from 'node:path';

import {
  expect,
  test,
  type BrowserContext,
  type Page,
  type WebSocketRoute,
} from '@playwright/test';

const CAPTURE_DIR = process.env.CAPTURE_VISUAL_DIR || '';

interface MockPendingReply {
  id: string;
  messageId: string;
}

interface MockAckRequest {
  replyId: string;
  messageId: string;
  body: Record<string, unknown>;
}

interface MockOfferHub {
  activeSockets: Set<WebSocketRoute>;
  hellos: Array<Record<string, unknown>>;
  cardActions: Array<{ message_id: string; action: string }>;
  pendingReplies: MockPendingReply[];
  ackRequests: MockAckRequest[];
  grantOfferStatusV1: boolean;
}

async function captureVisual(page: Page, filename: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: join(CAPTURE_DIR, filename) });
}

async function installMockOfferHub(
  context: BrowserContext,
  options: { grantOfferStatusV1?: boolean } = {}
): Promise<MockOfferHub> {
  const hub: MockOfferHub = {
    activeSockets: new Set<WebSocketRoute>(),
    hellos: [],
    cardActions: [],
    pendingReplies: [],
    ackRequests: [],
    grantOfferStatusV1: options.grantOfferStatusV1 ?? true,
  };

  let sessionCounter = 0;

  await context.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      readyState = 1;
      constructor() {
        super();
        queueMicrotask(() => this.onopen?.());
      }
      close(): void {}
    } as unknown as typeof EventSource;

    // Track getUserMedia calls so we can prove zero unexpected mic activation.
    const w = window as unknown as { __scionGumCalls?: number };
    w.__scionGumCalls = 0;
    const origGum = navigator.mediaDevices?.getUserMedia?.bind(navigator.mediaDevices);
    if (navigator.mediaDevices && origGum) {
      navigator.mediaDevices.getUserMedia = (
        constraints?: MediaStreamConstraints
      ): Promise<MediaStream> => {
        w.__scionGumCalls = (w.__scionGumCalls ?? 0) + 1;
        return origGum(constraints);
      };
    }
  });

  await context.routeWebSocket('**/api/v1/voice/ws', (ws) => {
    hub.activeSockets.add(ws);
    ws.onClose(() => {
      hub.activeSockets.delete(ws);
    });
    ws.onMessage((msg) => {
      if (typeof msg !== 'string') return;
      const parsed = JSON.parse(msg) as Record<string, unknown>;
      if (parsed.type === 'session.hello') {
        hub.hellos.push(parsed);
        sessionCounter++;
        const caps = Array.isArray(parsed.capabilities) ? parsed.capabilities : [];
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            capabilities: ['spoken_confirm_v1'],
            session_id: `vs_offer_e2e_${sessionCounter}`,
            epoch: sessionCounter,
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
            auto_turns: caps.includes('auto_turns'),
            ...(hub.grantOfferStatusV1 && caps.includes('offer_status_v1')
              ? { offer_status_v1: true }
              : {}),
          })
        );
      } else if (parsed.type === 'card.action') {
        hub.cardActions.push({
          message_id: typeof parsed.message_id === 'string' ? parsed.message_id : '',
          action: typeof parsed.action === 'string' ? parsed.action : '',
        });
      }
    });
  });

  await context.route('**/api/**', (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    if (path.endsWith('/agents') || path.endsWith('/agents/')) {
      return route.fulfill({ json: { agents: [] } });
    }
    if (path.endsWith('/projects')) return route.fulfill({ json: { projects: [] } });
    return route.fulfill({ json: {} });
  });

  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-voice-1',
        email: 'voice-user@example.test',
        displayName: 'Voice Operator',
        role: 'member',
        preferences: {
          voiceMode: 'toggle_talk',
          voiceHotwordPhrases: [],
          voiceTurnDetection: 'manual',
          voicePresets: {},
        },
      },
    })
  );

  await context.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );

  await context.route('**/api/v1/experiments', (route) =>
    route.fulfill({
      json: {
        experiments: {
          'hub.voice_mode': true,
        },
      },
    })
  );

  await context.route('**/api/v1/delegate/replies/*/ack', (route) => {
    const url = new URL(route.request().url());
    const replyId = decodeURIComponent(
      url.pathname.split('/api/v1/delegate/replies/')[1].split('/ack')[0]
    );
    const body = JSON.parse(route.request().postData() || '{}') as Record<string, unknown>;
    const idx = hub.pendingReplies.findIndex((r) => r.id === replyId);
    if (idx < 0) {
      hub.ackRequests.push({ replyId, messageId: '', body });
      return route.fulfill({
        status: 404,
        json: { error: 'reply_not_found' },
      });
    }
    const [removed] = hub.pendingReplies.splice(idx, 1);
    hub.ackRequests.push({ replyId: removed.id, messageId: removed.messageId, body });
    return route.fulfill({
      json: {
        id: removed.id,
        message_id: removed.messageId,
        state: 'acknowledged',
        outcome: 'dismissed',
      },
    });
  });

  await context.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: hub.pendingReplies } })
  );

  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );

  return hub;
}

async function getGumCallCount(page: Page): Promise<number> {
  return page.evaluate(
    () => (window as unknown as { __scionGumCalls?: number }).__scionGumCalls ?? 0
  );
}

async function connectViaToolbarMic(page: Page, hub: MockOfferHub): Promise<WebSocketRoute> {
  const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
  await expect(micBtn).toBeVisible();
  await micBtn.click();
  await expect(page.locator('[data-connection="connected"]')).toBeVisible();
  // Stop toggle-talk capture so the session sits cleanly connected with mic off.
  await micBtn.click();
  const sockets = Array.from(hub.activeSockets);
  expect(sockets.length).toBeGreaterThanOrEqual(1);
  return sockets[sockets.length - 1];
}

test.describe('Voice Mode Offer Status UX (ptone/scion#12596)', () => {
  test('desktop keyboard flow: suppressed catch-up & remainder offers, stale count 2->1->0, late offer after dismissal, spoken control, ordinary reply, and reconnect', async ({
    context,
  }) => {
    const hub = await installMockOfferHub(context, { grantOfferStatusV1: true });
    const page = await context.newPage();
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('scion-page-voice')).toBeVisible();

    const ws = await connectViaToolbarMic(page, hub);
    expect(hub.hellos).toHaveLength(1);
    expect(hub.hellos[0].capabilities).toContain('offer_status_v1');
    const gumAfterConnect = await getGumCallCount(page);

    // Deliver two synthetic pending reply cards and matching delegate reply mappings.
    hub.pendingReplies.push(
      { id: 'reply_b1', messageId: 'msg_b1' },
      { id: 'reply_b2', messageId: 'msg_b2' }
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_b1',
        sender: 'build-red',
        project: 'alpha',
        summary: 'Synthetic backlog reply one from build-red.',
        arrival_seq: 1,
        playback_state: 'interrupted',
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_b2',
        sender: 'build-blue',
        project: 'alpha',
        summary: 'Synthetic backlog reply two from build-blue.',
        arrival_seq: 2,
        playback_state: 'pending',
      })
    );
    await expect(page.locator('[data-reply-card="msg_b1"]')).toBeVisible();
    await expect(page.locator('[data-reply-card="msg_b2"]')).toBeVisible();

    // 1. Suppressed catch-up offer: quiet role="status" above feed, zero role="alert", zero caption duplication.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_cu_sup_1',
        seq: 1,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_b1', 'msg_b2'],
      })
    );
    const catchupStatus = page.locator('[data-offer-kind="catchup_offer"]');
    await expect(catchupStatus).toBeVisible();
    await expect(catchupStatus).toHaveAttribute('role', 'status');
    await expect(catchupStatus).toHaveAttribute('aria-live', 'polite');
    await expect(catchupStatus).toContainText(
      'You have 2 replies waiting. Select a reply to play it.'
    );
    await expect(page.locator('scion-page-voice .error-banner')).toHaveCount(0);
    await expect(page.locator('scion-page-voice [role="alert"]')).toHaveCount(0);
    await expect(page.locator('ul[aria-label="Reply captions"]')).toHaveCount(0);
    await captureVisual(page, '01-catchup-suppressed-desktop.png');

    // 2. Suppressed remainder offer inside msg_b1 card; no false speech_failed badge; Play enabled.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_rem_sup_1',
        seq: 2,
        text: 'Playback paused. Select Play to hear the reply from build red again.',
        final: true,
        offer_kind: 'remainder_offer',
        message_ids: ['msg_b1'],
      })
    );
    const cardB1 = page.locator('[data-reply-card="msg_b1"]');
    const remainderStatus = cardB1.locator('[data-offer-kind="remainder_offer"]');
    await expect(remainderStatus).toBeVisible();
    await expect(remainderStatus).toHaveAttribute('role', 'status');
    await expect(remainderStatus).toContainText(
      'Playback paused. Select Play to hear the reply from build red again.'
    );
    await expect(cardB1.locator('[data-reply-speech-failed]')).toHaveCount(0);
    await captureVisual(page, '02-remainder-suppressed-desktop.png');

    // 3. Keyboard Play (focus + Enter) on msg_b1 clears remainder notice and updates catch-up count 2 -> 1.
    const playB1 = cardB1.getByRole('button', { name: 'Play' });
    await playB1.focus();
    await page.keyboard.press('Enter');
    await expect(remainderStatus).toHaveCount(0);
    await expect(catchupStatus).toContainText(
      'You have 1 reply waiting. Select a reply to play it.'
    );
    expect(hub.cardActions).toContainEqual({ message_id: 'msg_b1', action: 'selected' });

    // 4. Dismiss msg_b2 via keyboard Space -> catch-up clears (1 -> 0).
    const cardB2 = page.locator('[data-reply-card="msg_b2"]');
    const dismissB2 = cardB2.getByRole('button', { name: 'Dismiss' });
    await dismissB2.focus();
    await page.keyboard.press('Space');
    await expect(cardB2).toHaveCount(0);
    await expect(catchupStatus).toHaveCount(0);
    expect(hub.ackRequests).toEqual([
      {
        replyId: 'reply_b2',
        messageId: 'msg_b2',
        body: { action: 'acknowledged', reason: 'dismissed' },
      },
    ]);

    // 5. Late catch-up offer still naming both ['msg_b1', 'msg_b2'] recomputes strictly from liveIds -> 1.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_cu_late_1',
        seq: 3,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_b1', 'msg_b2'],
      })
    );
    await expect(catchupStatus).toContainText(
      'You have 1 reply waiting. Select a reply to play it.'
    );

    // Dismiss msg_b1 -> late offer after full dismissal drops silently (zero stale prompt).
    await cardB1.getByRole('button', { name: 'Dismiss' }).click();
    await expect(cardB1).toHaveCount(0);
    await expect(catchupStatus).toHaveCount(0);
    expect(hub.ackRequests).toEqual([
      {
        replyId: 'reply_b2',
        messageId: 'msg_b2',
        body: { action: 'acknowledged', reason: 'dismissed' },
      },
      {
        replyId: 'reply_b1',
        messageId: 'msg_b1',
        body: { action: 'acknowledged', reason: 'dismissed' },
      },
    ]);
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_cu_late_2',
        seq: 4,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_b1', 'msg_b2'],
      })
    );
    await page.waitForTimeout(50);
    await expect(catchupStatus).toHaveCount(0);

    // 6. Spoken offer positive control + ordinary reply delivery unchanged.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_ord_1',
        sender: 'build-green',
        project: 'alpha',
        summary: 'Synthetic ordinary reply summary.',
        arrival_seq: 3,
        playback_state: 'pending',
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_spoken_offer_1',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_offer',
        message_ids: ['msg_ord_1'],
        audio: {
          encoding: 'pcm16',
          sample_rate_hz: 24000,
          channels: 1,
          frame_duration_ms: 20,
        },
        start_seq: 0,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_spoken_offer_1',
        seq: 5,
        text: 'You have 1 reply waiting. Select a reply to play it.',
        final: true,
        playback_id: 'pb_spoken_offer_1',
        generation: 1,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_ord_1'],
      })
    );
    await expect(catchupStatus).toContainText(
      'You have 1 reply waiting. Select a reply to play it.'
    );
    await expect(page.locator('ul[aria-label="Reply captions"]')).toHaveCount(0);

    // Ordinary reply playback attaches its caption to msg_ord_1 cleanly.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_ord_reply_1',
        stream_id: 2,
        generation: 2,
        kind: 'reply',
        message_ids: ['msg_ord_1'],
        audio: {
          encoding: 'pcm16',
          sample_rate_hz: 24000,
          channels: 1,
          frame_duration_ms: 20,
        },
        start_seq: 0,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_ord_reply_1',
        seq: 6,
        text: 'Build green finished all checks cleanly.',
        final: true,
        playback_id: 'pb_ord_reply_1',
        generation: 2,
      })
    );
    const cardOrd = page.locator('[data-reply-card="msg_ord_1"]');
    await expect(cardOrd.locator('ul[aria-label="Reply captions"]')).toContainText(
      'Build green finished all checks cleanly.'
    );

    // Zero unexpected microphone activations during offer handling.
    expect(await getGumCallCount(page)).toBe(gumAfterConnect);

    // 7. Disconnect clears quiet offer notice immediately (never offers Play while offline).
    await ws.close({ code: 1006, reason: 'network_drop' });
    await expect(page.locator('[data-connection="disconnected"]')).toBeVisible();
    await expect(catchupStatus).toHaveCount(0);
    expect(await getGumCallCount(page)).toBe(gumAfterConnect);

    // Reconnect starts clean with zero stale prompt.
    await connectViaToolbarMic(page, hub);
    await expect(catchupStatus).toHaveCount(0);
  });

  test('narrow viewport (375x812) touch flow: wrapping status, >=44px touch targets, zero overflow', async ({
    browser,
  }) => {
    const context = await browser.newContext({
      viewport: { width: 375, height: 812 },
      hasTouch: true,
      permissions: ['microphone'],
    });
    try {
      const hub = await installMockOfferHub(context, { grantOfferStatusV1: true });
      const page = await context.newPage();
      await page.goto('/voice', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('scion-page-voice')).toBeVisible();

      const ws = await connectViaToolbarMic(page, hub);
      const gumAfterConnect = await getGumCallCount(page);

      hub.pendingReplies.push(
        { id: 'reply_narrow_1', messageId: 'msg_narrow_1' },
        { id: 'reply_narrow_2', messageId: 'msg_narrow_2' }
      );
      ws.send(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'msg_narrow_1',
          sender: 'build-red',
          project: 'alpha',
          summary: 'Synthetic mobile backlog reply one.',
          arrival_seq: 1,
          playback_state: 'interrupted',
        })
      );
      ws.send(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'msg_narrow_2',
          sender: 'build-blue',
          project: 'alpha',
          summary: 'Synthetic mobile backlog reply two.',
          arrival_seq: 2,
          playback_state: 'pending',
        })
      );
      ws.send(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'cap_narrow_cu',
          seq: 1,
          text: 'You have 2 replies waiting. Select a reply to play it.',
          final: true,
          offer_kind: 'catchup_offer',
          message_ids: ['msg_narrow_1', 'msg_narrow_2'],
        })
      );
      ws.send(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'cap_narrow_rem',
          seq: 2,
          text: 'Playback paused. Select Play to hear the reply from build red again.',
          final: true,
          offer_kind: 'remainder_offer',
          message_ids: ['msg_narrow_1'],
        })
      );

      const catchupStatus = page.locator('[data-offer-kind="catchup_offer"]');
      const card1 = page.locator('[data-reply-card="msg_narrow_1"]');
      const remainderStatus = card1.locator('[data-offer-kind="remainder_offer"]');
      await expect(catchupStatus).toBeVisible();
      await expect(remainderStatus).toBeVisible();

      // Zero horizontal overflow at 375px.
      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth - document.documentElement.clientWidth
      );
      expect(overflow).toBeLessThanOrEqual(0);

      // Touch targets on Play and Dismiss meet >= 44px on narrow screens.
      const playBtn = card1.getByRole('button', { name: 'Play' });
      const dismissBtn = card1.getByRole('button', { name: 'Dismiss' });
      const playBox = await playBtn.boundingBox();
      const dismissBox = await dismissBtn.boundingBox();
      expect(playBox?.height ?? 0).toBeGreaterThanOrEqual(44);
      expect(playBox?.width ?? 0).toBeGreaterThanOrEqual(44);
      expect(dismissBox?.height ?? 0).toBeGreaterThanOrEqual(44);
      expect(dismissBox?.width ?? 0).toBeGreaterThanOrEqual(44);

      await captureVisual(page, '03-offer-status-narrow.png');

      // Real touch tap on Play clears remainder notice and updates catch-up count 2 -> 1.
      await playBtn.tap();
      await expect(remainderStatus).toHaveCount(0);
      await expect(catchupStatus).toContainText(
        'You have 1 reply waiting. Select a reply to play it.'
      );
      expect(await getGumCallCount(page)).toBe(gumAfterConnect);

      // Real touch tap on Dismiss for second card clears catch-up notice (1 -> 0).
      await page
        .locator('[data-reply-card="msg_narrow_2"]')
        .getByRole('button', { name: 'Dismiss' })
        .tap();
      await expect(page.locator('[data-reply-card="msg_narrow_2"]')).toHaveCount(0);
      await expect(catchupStatus).toHaveCount(0);
      expect(hub.ackRequests).toEqual([
        {
          replyId: 'reply_narrow_2',
          messageId: 'msg_narrow_2',
          body: { action: 'acknowledged', reason: 'dismissed' },
        },
      ]);
    } finally {
      await context.close();
    }
  });

  test('older Hub compatibility (offer_status_v1 absent): routes spoken offer cleanly without caption duplication', async ({
    context,
  }) => {
    const hub = await installMockOfferHub(context, { grantOfferStatusV1: false });
    const page = await context.newPage();
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('scion-page-voice')).toBeVisible();

    const ws = await connectViaToolbarMic(page, hub);
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_legacy_1',
        sender: 'build-red',
        project: 'alpha',
        summary: 'Synthetic legacy Hub reply.',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_legacy_offer',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_offer',
        message_ids: ['msg_legacy_1'],
        audio: {
          encoding: 'pcm16',
          sample_rate_hz: 24000,
          channels: 1,
          frame_duration_ms: 20,
        },
        start_seq: 0,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_legacy_offer',
        seq: 1,
        text: 'Would you like to hear it now?',
        final: true,
        playback_id: 'pb_legacy_offer',
        generation: 1,
      })
    );

    await expect(page.locator('[data-offer-kind="catchup_offer"]')).toContainText(
      'You have 1 reply waiting. Select a reply to play it.'
    );
    await expect(page.locator('ul[aria-label="Reply captions"]')).toHaveCount(0);
  });
});
