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
 * Offline Chromium Playwright E2E suite for Voice Mode Play after unavailable
 * speech (ptone/scion#12590).
 *
 * Strictly offline: every Hub HTTP route and /api/v1/voice/ws WebSocket is
 * mocked locally with synthetic examples only. Zero paid calls, zero credentials.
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

async function captureVisual(page: Page, filename: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: join(CAPTURE_DIR, filename) });
}

/** Encodes a 36-byte v1 binary playback audio frame (matching pkg/voiceproto/frame.go). */
function encodePlaybackFrame(generation: number, sequence = 0, cue = false): Buffer {
  const payloadLen = 960;
  const buf = Buffer.alloc(36 + payloadLen);
  buf[0] = 0x56; // 'V'
  buf[1] = 0x4d; // 'M'
  buf[2] = 1; // version
  buf[3] = 2 | (cue ? 0x08 : 0x00); // kind=Playback (2) | Cue flag
  buf.writeUInt32BE(1, 4); // streamId
  buf.writeBigUInt64BE(1n, 8); // epoch
  buf.writeBigUInt64BE(BigInt(generation), 16); // generation
  buf.writeBigUInt64BE(BigInt(sequence), 24); // sequence
  buf.writeUInt32BE(payloadLen, 32); // payloadLen
  return buf;
}

interface MockPlayRetryHub {
  readonly sockets: WebSocketRoute[];
  readonly activeSocket: () => WebSocketRoute;
  readonly cardActions: Array<Record<string, unknown>>;
  readonly inputStarts: Array<Record<string, unknown>>;
  readonly hellos: Array<Record<string, unknown>>;
  playRetryV1: boolean;
  provider: 'gemini' | 'openai';
  sendCard: (card: {
    message_id: string;
    sender: string;
    project: string;
    summary: string;
    arrival_seq: number;
    playback_state: string;
    attempt_id?: string;
  }) => void;
  sendError: (err: {
    code: string;
    stage?: string;
    message: string;
    recoverable?: boolean;
    message_id?: string;
    attempt_id?: string;
  }) => void;
  sendPlaybackStart: (opts: {
    playback_id: string;
    generation: number;
    kind: 'reply' | 'cue';
    message_ids: string[];
    attempt_id?: string;
  }) => void;
  sendPlaybackFrame: (generation: number, sequence?: number, cue?: boolean) => void;
  dropSocket: (code?: number, reason?: string) => void;
}

async function installPlayRetryMockHub(
  context: BrowserContext,
  options: {
    provider?: 'gemini' | 'openai';
    playRetryV1?: boolean;
    initialPendingReplies?: Array<{
      messageId: string;
      senderAgentSlug: string;
      projectSlug: string;
      body: string;
      state: 'pending' | 'presented';
      createdAt: string;
    }>;
  } = {}
): Promise<MockPlayRetryHub> {
  let sessionCounter = 0;
  const hub: MockPlayRetryHub = {
    sockets: [],
    activeSocket: () => {
      const ws = hub.sockets[hub.sockets.length - 1];
      if (!ws) throw new Error('No active mock voice WebSocket');
      return ws;
    },
    cardActions: [],
    inputStarts: [],
    hellos: [],
    playRetryV1: options.playRetryV1 ?? true,
    provider: options.provider ?? 'gemini',
    sendCard(card) {
      hub.activeSocket().send(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          ...card,
        })
      );
    },
    sendError(err) {
      hub.activeSocket().send(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          recoverable: err.recoverable ?? true,
          ...err,
        })
      );
    },
    sendPlaybackStart(opts) {
      hub.activeSocket().send(
        JSON.stringify({
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: opts.playback_id,
          stream_id: 1,
          generation: opts.generation,
          message_ids: opts.message_ids,
          kind: opts.kind,
          audio: {
            encoding: 'pcm16',
            sample_rate_hz: 24000,
            channels: 1,
            frame_duration_ms: 20,
          },
          total_frames: 4,
          start_seq: 0,
          ...(opts.attempt_id ? { attempt_id: opts.attempt_id } : {}),
        })
      );
    },
    sendPlaybackFrame(generation, sequence = 0, cue = false) {
      hub.activeSocket().send(encodePlaybackFrame(generation, sequence, cue));
    },
    dropSocket(code = 1006, reason = 'network_drop') {
      void hub.activeSocket().close({ code, reason });
    },
  };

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

    // Count getUserMedia calls to assert zero mic activation during Play/Reconnect flows.
    (window as unknown as { __micAcquireCount: number }).__micAcquireCount = 0;
    const orig = navigator.mediaDevices?.getUserMedia?.bind(navigator.mediaDevices);
    if (navigator.mediaDevices) {
      navigator.mediaDevices.getUserMedia = async (
        constraints: MediaStreamConstraints | undefined
      ): Promise<MediaStream> => {
        (window as unknown as { __micAcquireCount: number }).__micAcquireCount++;
        if (orig) return orig(constraints);
        throw new Error('no media device');
      };
    }
  });

  await context.routeWebSocket('**/api/v1/voice/ws', (ws) => {
    hub.sockets.push(ws);
    ws.onMessage((msg) => {
      if (typeof msg !== 'string') return;
      const parsed = JSON.parse(msg) as Record<string, unknown>;
      if (parsed.type === 'session.hello') {
        hub.hellos.push(parsed);
        sessionCounter++;
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: `vs_${hub.provider}_${sessionCounter}`,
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
            capabilities: ['spoken_confirm_v1'],
            auto_turns:
              Array.isArray(parsed.capabilities) && parsed.capabilities.includes('auto_turns'),
            ...(hub.playRetryV1 &&
            Array.isArray(parsed.capabilities) &&
            parsed.capabilities.includes('play_retry_v1')
              ? { play_retry_v1: true }
              : {}),
          })
        );
      } else if (parsed.type === 'card.action') {
        hub.cardActions.push(parsed);
      } else if (parsed.type === 'input.start') {
        hub.inputStarts.push(parsed);
      }
    });
  });

  await context.route('**/api/**', (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith('/agents') || path.endsWith('/agents/')) {
      return route.fulfill({ json: { agents: [] } });
    }
    if (path.endsWith('/projects')) return route.fulfill({ json: { projects: [] } });
    if (path.endsWith('/users')) return route.fulfill({ json: { users: [] } });
    if (path.endsWith('/groups')) return route.fulfill({ json: { groups: [] } });
    return route.fulfill({ json: {} });
  });

  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-voice-1',
        email: 'voice@example.test',
        displayName: 'Voice Tester',
        role: 'member',
        preferences: {
          voiceMode: 'toggle_talk',
          voiceHotwordPhrases: ['Hey Scion'],
          voiceTurnDetection: 'manual',
          voicePresets: { gemini: 'Aoede', openai: 'alloy' },
        },
      },
    })
  );

  await context.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );

  await context.route('**/api/v1/auth/admin-status', (route) =>
    route.fulfill({ json: { isAdmin: false, isSuperAdmin: false, permissions: [] } })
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

  await context.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: options.initialPendingReplies ?? [] } })
  );

  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );

  return hub;
}

async function openVoiceAndConnect(page: Page, hub: MockPlayRetryHub): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-page-voice')).toBeVisible();
  // Connect via the mic-free Reconnect button when hydrated replies exist, or via controller.connect().
  const reconnectBtn = page.locator('scion-page-voice [data-voice-reconnect]');
  if ((await reconnectBtn.count()) > 0 && (await reconnectBtn.isVisible())) {
    await reconnectBtn.click();
  } else {
    await page.evaluate(async () => {
      interface VoiceControllerModule {
        getVoiceController: () => { connect: () => Promise<void> };
      }
      const mod =
        (await import('/src/client/voice-controller.ts')) as unknown as VoiceControllerModule;
      await mod.getVoiceController().connect();
    });
  }
  await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
  expect(hub.sockets.length).toBeGreaterThanOrEqual(1);
}

test.describe('Voice Mode Play after unavailable speech (#12590)', () => {
  for (const provider of ['gemini', 'openai'] as const) {
    test(`desktop (${provider} fake): repeated failure -> success, keyboard focus stability, cue vs reply, card switch + late result, offline reconnect`, async ({
      browser,
    }) => {
      const context = await browser.newContext({
        viewport: { width: 1280, height: 800 },
        reducedMotion: 'reduce',
      });
      const hub = await installPlayRetryMockHub(context, { provider });
      const page = await context.newPage();

      await openVoiceAndConnect(page, hub);

      hub.sendCard({
        message_id: 'reply-1',
        sender: 'build-agent',
        project: 'demo-alpha',
        summary: 'Synthetic reply 1: all unit checks completed with zero errors.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
      });
      hub.sendCard({
        message_id: 'reply-2',
        sender: 'qa-agent',
        project: 'demo-alpha',
        summary: 'Synthetic reply 2: verification suite ready for review.',
        arrival_seq: 2,
        playback_state: 'speech_failed',
      });

      const playBtn1 = page.locator('scion-page-voice [data-reply-play-button="reply-1"]');
      const status1 = page.locator('scion-page-voice [data-reply-play-status="reply-1"]');
      const announcer = page.locator('scion-page-voice [data-card-play-announcer]');
      await expect(playBtn1).toBeVisible();

      // 1. Keyboard Enter activates Play, immediately shows Preparing audio… BEFORE Hub responds,
      //    keeps focus on button, and guards rapid double Enter to 1 send.
      await playBtn1.focus();
      await page.keyboard.press('Enter');
      await page.keyboard.press('Enter');

      await expect(status1).toContainText('Preparing audio…');
      await expect(playBtn1).toHaveAttribute('aria-disabled', 'true');
      await expect(playBtn1).toHaveAttribute('aria-busy', 'true');
      await expect(playBtn1).toBeFocused();
      await expect(announcer).toHaveText('Preparing audio…');

      // Reduced motion disables animation on the progress indicator.
      const animName = await page
        .locator('scion-page-voice [data-reply-play-status="reply-1"] .play-progress-indicator')
        .evaluate((el) => getComputedStyle(el).animationName);
      expect(animName).toBe('none');

      if (provider === 'gemini') {
        await captureVisual(page, '01-desktop-preparing.png');
      }

      const selected1 = hub.cardActions.filter(
        (m) => m.action === 'selected' && m.message_id === 'reply-1'
      );
      expect(selected1).toHaveLength(1);
      const attempt1 = String(selected1[0].attempt_id);

      // 2. Cue alone NEVER transitions to Playing!
      hub.sendPlaybackStart({
        playback_id: 'pb-cue-1',
        generation: 1,
        kind: 'cue',
        message_ids: ['reply-1'],
      });
      hub.sendPlaybackFrame(1, 0, true);
      await expect(status1).toContainText('Preparing audio…');
      await expect(
        page.locator('scion-page-voice [data-reply-status="reply-1"]')
      ).not.toContainText('Playing');

      // 3. First failure (transcript-check / synthesis failure) -> exact copy + Try again; written reply preserved.
      hub.sendError({
        code: 'speech_failed',
        stage: 'speech_synthesis',
        message: 'transcript verification rejected',
        message_id: 'reply-1',
        attempt_id: attempt1,
      });
      hub.sendCard({
        message_id: 'reply-1',
        sender: 'build-agent',
        project: 'demo-alpha',
        summary: 'Synthetic reply 1: all unit checks completed with zero errors.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attempt1,
      });

      await expect(status1).toHaveText('Audio still unavailable. You can read the reply here.');
      await expect(status1).toHaveAttribute('role', 'status');
      await expect(playBtn1).toHaveText('Try again');
      await expect(playBtn1).toBeFocused();
      // Inline role="status" owns failure copy; the card-play announcer only announces start/playing.
      await expect(announcer).not.toContainText('Audio still unavailable');
      await expect(
        page.locator('scion-page-voice [data-reply-card="reply-1"] .item-body')
      ).toHaveText('Synthetic reply 1: all unit checks completed with zero errors.');
      const seqAfterFail1 = Number(await status1.getAttribute('data-play-attempt-seq'));

      if (provider === 'gemini') {
        await captureVisual(page, '02-desktop-repeat-failed.png');
      }

      // 4. Second consecutive failure updates attemptSeq and re-announces politely.
      await playBtn1.click();
      const attempt2 = String(
        hub.cardActions.filter((m) => m.action === 'selected' && m.message_id === 'reply-1')[1]
          .attempt_id
      );
      hub.sendCard({
        message_id: 'reply-1',
        sender: 'build-agent',
        project: 'demo-alpha',
        summary: 'Synthetic reply 1: all unit checks completed with zero errors.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attempt2,
      });
      await expect(status1).toHaveText('Audio still unavailable. You can read the reply here.');
      await expect(status1).toHaveAttribute('role', 'status');
      const seqAfterFail2 = Number(await status1.getAttribute('data-play-attempt-seq'));
      expect(seqAfterFail2).toBeGreaterThan(seqAfterFail1);
      await expect(announcer).not.toContainText('Audio still unavailable');

      // 5. Switch from reply-1 to reply-2 while reply-1 is preparing + late reply-1 failure ignored.
      await playBtn1.click();
      const attempt3 = String(
        hub.cardActions.filter((m) => m.action === 'selected' && m.message_id === 'reply-1')[2]
          .attempt_id
      );
      const playBtn2 = page.locator('scion-page-voice [data-reply-play-button="reply-2"]');
      await playBtn2.click();
      const attemptB = String(
        hub.cardActions.filter((m) => m.action === 'selected' && m.message_id === 'reply-2')[0]
          .attempt_id
      );

      await expect(page.locator('scion-page-voice [data-reply-status="reply-1"]')).toContainText(
        'Interrupted'
      );
      // Late failure for reply-1 attempt3 must NOT flip reply-1 to failed or disturb reply-2.
      hub.sendCard({
        message_id: 'reply-1',
        sender: 'build-agent',
        project: 'demo-alpha',
        summary: 'Synthetic reply 1: all unit checks completed with zero errors.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attempt3,
      });
      await expect(page.locator('scion-page-voice [data-reply-card="reply-1"]')).toHaveAttribute(
        'data-play-phase',
        'interrupted'
      );

      // Reply-2 starts real reply audio and transitions to Playing!
      hub.sendPlaybackStart({
        playback_id: 'pb-reply-2',
        generation: 2,
        kind: 'reply',
        message_ids: ['reply-2'],
        attempt_id: attemptB,
      });
      hub.sendPlaybackFrame(2, 0, false);
      await expect(page.locator('scion-page-voice [data-reply-status="reply-2"]')).toContainText(
        'Playing'
      );

      if (provider === 'gemini') {
        await captureVisual(page, '03-desktop-playing.png');
      }

      // 6. Disconnect -> offline notice with single mic-free Reconnect button. Play needs the
      // voice WebSocket so it is disabled; Dismiss acks over HTTP so it stays enabled.
      hub.dropSocket(1006, 'network_drop');
      const reconnectBtn = page.locator('scion-page-voice [data-voice-reconnect]');
      await expect(reconnectBtn).toHaveCount(1);
      await expect(reconnectBtn).toBeVisible();
      await expect(playBtn1).toBeDisabled();
      await expect(
        page.locator('scion-page-voice [data-reply-dismiss-button="reply-1"]')
      ).toBeEnabled();

      if (provider === 'gemini') {
        await captureVisual(page, '04-desktop-offline-reconnect.png');
      }

      // Click Reconnect -> connects without opening mic or auto-replaying.
      const selectedBeforeReconnect = hub.cardActions.filter((m) => m.action === 'selected').length;
      await reconnectBtn.click();
      await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
      expect(hub.cardActions.filter((m) => m.action === 'selected')).toHaveLength(
        selectedBeforeReconnect
      );
      expect(hub.inputStarts).toHaveLength(0);
      const micCount = await page.evaluate(
        () => (window as unknown as { __micAcquireCount: number }).__micAcquireCount
      );
      expect(micCount).toBe(0);

      await context.close();
    });
  }

  test('narrow touch (375x812, hasTouch) after reconnect: 3 failed replies + Dismiss control + all 4 failure/tap paths', async ({
    browser,
  }) => {
    const context = await browser.newContext({
      viewport: { width: 375, height: 812 },
      hasTouch: true,
      isMobile: true,
    });
    const hub = await installPlayRetryMockHub(context, { provider: 'gemini' });
    const page = await context.newPage();

    await openVoiceAndConnect(page, hub);

    // Seed three synthetic failed replies.
    for (let i = 1; i <= 3; i++) {
      hub.sendCard({
        message_id: `narrow-r${i}`,
        sender: `worker-${i}`,
        project: 'mobile-demo',
        summary: `Synthetic failed reply #${i} text remains readable on narrow screens.`,
        arrival_seq: i,
        playback_state: 'speech_failed',
      });
    }
    await expect(page.locator('scion-page-voice [data-reply-card]')).toHaveCount(3);

    // Drop connection and reconnect via touch tap on the single mic-free Reconnect button.
    hub.dropSocket(1006, 'mobile_drop');
    const reconnectBtn = page.locator('scion-page-voice [data-voice-reconnect]');
    await expect(reconnectBtn).toBeVisible();
    await captureVisual(page, '07-narrow-offline-reconnect.png');

    await reconnectBtn.tap();
    await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
    await expect(page.locator('scion-page-voice [data-reply-card]')).toHaveCount(3);
    await captureVisual(page, '05-narrow-post-reconnect-3-cards.png');

    // Control: actual touch tap on Dismiss removes reply #3 cleanly via the HTTP ack.
    // Dismiss resolves the Hub reply id from GET /api/v1/delegate/replies, then POSTs
    // /api/v1/delegate/replies/{id}/ack; it does not send a WebSocket card.action.
    await page.route('**/api/v1/delegate/replies', (route) =>
      route.fulfill({
        json: {
          replies: [
            {
              id: 'pending-reply-narrow-r3',
              messageId: 'narrow-r3',
              senderAgentSlug: 'worker-3',
              projectSlug: 'mobile-demo',
              body: 'Synthetic failed reply #3 text remains readable on narrow screens.',
              state: 'presented',
              createdAt: '2026-12-01T00:00:00Z',
            },
          ],
        },
      })
    );
    const acks: Array<{ path: string; body: unknown }> = [];
    await page.route('**/api/v1/delegate/replies/*/ack', (route) => {
      const request = route.request();
      acks.push({ path: new URL(request.url()).pathname, body: request.postDataJSON() });
      return route.fulfill({
        json: {
          id: 'pending-reply-narrow-r3',
          message_id: 'narrow-r3',
          state: 'acknowledged',
          outcome: 'dismissed',
        },
      });
    });
    const dismiss3 = page.locator('scion-page-voice [data-reply-dismiss-button="narrow-r3"]');
    await dismiss3.tap();
    await expect(page.locator('scion-page-voice [data-reply-card="narrow-r3"]')).toHaveCount(0);
    expect(acks).toEqual([
      {
        path: '/api/v1/delegate/replies/pending-reply-narrow-r3/ack',
        body: { action: 'acknowledged', reason: 'dismissed' },
      },
    ]);
    expect(hub.cardActions.some((m) => m.action === 'dismissed')).toBe(false);

    // Path (1) tap reaching selectCard + Path (4) repeat synthesis failure on reply #1:
    // Verify immediate Preparing audio… visible BEFORE Hub responds, 1 selected per tap, 0 resends.
    const play1 = page.locator('scion-page-voice [data-reply-play-button="narrow-r1"]');
    const status1 = page.locator('scion-page-voice [data-reply-play-status="narrow-r1"]');
    await play1.tap();
    await expect(status1).toContainText('Preparing audio…');
    // Force-tap while aria-disabled="true" to simulate a real finger double-tapping a busy button.
    await play1.tap({ force: true });
    const r1Selected = hub.cardActions.filter(
      (m) => m.action === 'selected' && m.message_id === 'narrow-r1'
    );
    expect(r1Selected).toHaveLength(1);

    hub.sendError({
      code: 'speech_failed',
      stage: 'speech_synthesis',
      message: 'synthesis failed again',
      message_id: 'narrow-r1',
      attempt_id: String(r1Selected[0].attempt_id),
    });
    hub.sendCard({
      message_id: 'narrow-r1',
      sender: 'worker-1',
      project: 'mobile-demo',
      summary: 'Synthetic failed reply #1 text remains readable on narrow screens.',
      arrival_seq: 1,
      playback_state: 'speech_failed',
      attempt_id: String(r1Selected[0].attempt_id),
    });
    await expect(status1).toHaveText('Audio still unavailable. You can read the reply here.');
    await expect(play1).toHaveText('Try again');

    // Path (3) Hub refusal on reply #2: immediate Preparing audio…, then Hub refuses with card_play_capture_active.
    const play2 = page.locator('scion-page-voice [data-reply-play-button="narrow-r2"]');
    const status2 = page.locator('scion-page-voice [data-reply-play-status="narrow-r2"]');
    await play2.tap();
    await expect(status2).toContainText('Preparing audio…');
    const r2Selected = hub.cardActions.filter(
      (m) => m.action === 'selected' && m.message_id === 'narrow-r2'
    );
    expect(r2Selected).toHaveLength(1);

    hub.sendError({
      code: 'invalid_message',
      stage: 'card_play_capture_active',
      message: 'capture active',
      message_id: 'narrow-r2',
      attempt_id: String(r2Selected[0].attempt_id),
    });
    await expect(status2).toHaveText('Finish speaking, then try again.');
    await expect(play2).toHaveText('Try again');
    await expect(page.locator('scion-page-voice .error-banner')).toHaveCount(0);
    await captureVisual(page, '06-narrow-preparing-and-refusal.png');

    // Path (2) sendCardAction returning false: force wsClient.sendCardAction to return false
    // while connectionState is still 'connected' to prove immediate disconnected feedback & 0 resends.
    await page.evaluate(async () => {
      interface VoiceControllerModule {
        getVoiceController: () => { wsClient: { sendCardAction: () => boolean } };
      }
      const mod =
        (await import('/src/client/voice-controller.ts')) as unknown as VoiceControllerModule;
      const ctrl = mod.getVoiceController();
      ctrl.wsClient.sendCardAction = (): boolean => false;
    });
    const selectedBeforeWriteFalse = hub.cardActions.filter((m) => m.action === 'selected').length;
    await play2.tap();
    await expect(status2).toHaveText('Voice disconnected. Reconnect to play this reply.');
    expect(hub.cardActions.filter((m) => m.action === 'selected')).toHaveLength(
      selectedBeforeWriteFalse
    );

    // Zero horizontal overflow and >= 44px touch targets on narrow viewport.
    const layoutMetrics = await page.evaluate(() => {
      const host = document.querySelector('scion-page-voice') as HTMLElement;
      const btn = host.shadowRoot?.querySelector(
        '[data-reply-play-button="narrow-r1"]'
      ) as HTMLElement | null;
      return {
        docOverflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
        hostOverflow: host.scrollWidth > host.clientWidth,
        btnHeight: btn ? btn.getBoundingClientRect().height : 0,
        micCount: (window as unknown as { __micAcquireCount: number }).__micAcquireCount,
      };
    });
    expect(layoutMetrics.docOverflow).toBe(false);
    expect(layoutMetrics.hostOverflow).toBe(false);
    expect(layoutMetrics.btnHeight).toBeGreaterThanOrEqual(44);
    expect(layoutMetrics.micCount).toBe(0);

    await context.close();
  });

  test('older-peer fallback (no play_retry_v1) and browser playback rejection', async ({
    browser,
  }) => {
    const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    const hub = await installPlayRetryMockHub(context, {
      provider: 'openai',
      playRetryV1: false,
    });
    const page = await context.newPage();

    await openVoiceAndConnect(page, hub);

    hub.sendCard({
      message_id: 'old-r1',
      sender: 'legacy-agent',
      project: 'compat',
      summary: 'Synthetic legacy-Hub reply.',
      arrival_seq: 1,
      playback_state: 'speech_failed',
    });

    const playBtn = page.locator('scion-page-voice [data-reply-play-button="old-r1"]');
    const status = page.locator('scion-page-voice [data-reply-play-status="old-r1"]');
    await playBtn.click();
    await expect(status).toContainText('Preparing audio…');

    const sent = hub.cardActions.filter(
      (m) => m.action === 'selected' && m.message_id === 'old-r1'
    );
    expect(sent).toHaveLength(1);
    expect(sent[0]).not.toHaveProperty('attempt_id');

    // Simulate browser AudioEngine playback rejection on enqueuePlaybackFrame.
    await page.evaluate(async () => {
      interface VoiceControllerModule {
        getVoiceController: () => {
          audioEngine: { enqueuePlaybackFrame: () => Promise<void> };
        };
      }
      const mod =
        (await import('/src/client/voice-controller.ts')) as unknown as VoiceControllerModule;
      const ctrl = mod.getVoiceController();
      ctrl.audioEngine.enqueuePlaybackFrame = (): Promise<void> =>
        Promise.reject(new Error('AudioContext suspended'));
    });

    hub.sendPlaybackStart({
      playback_id: 'pb-old-rej',
      generation: 1,
      kind: 'reply',
      message_ids: ['old-r1'],
    });
    hub.sendPlaybackFrame(1, 0, false);

    await expect(status).toHaveText('Audio still unavailable. You can read the reply here.');
    await expect(playBtn).toHaveText('Try again');

    await context.close();
  });
});
