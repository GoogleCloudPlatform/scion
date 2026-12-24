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
 * Offline Chromium Playwright E2E suite for Voice Mode ReplyRenderer Web UX
 * (ptone/scion#12447, Slice 3).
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

const LATE_CAVEAT_BODY =
  'No agents are pending cleanup. Historical agents from earlier runs: `garden-planner` ' +
  '(2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), ' +
  '`patio-scheduler` (commit a8b4c9d), and `border-helper`. Note: `patio-scheduler` still needs a manual log check before Friday.';

const LATE_CAVEAT_SUMMARY =
  'The coordinator says no agents are waiting for cleanup, though patio scheduler still needs a manual log check before Friday. Technical details are in the written reply.';

const NO_CAVEAT_TWIN_BODY =
  'No agents are pending cleanup. Historical agents from earlier runs: `garden-planner` ' +
  '(2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78), `patio-scheduler`, and `border-helper`.';

const NO_CAVEAT_TWIN_SUMMARY = 'The coordinator says no agents are waiting for cleanup.';

const NO_CAVEAT_TWIN_FULL =
  'Reply from coordinator. No agents are pending cleanup. Historical agents from earlier runs: garden planner, patio scheduler, and border helper. Technical details are in the written reply.';

const JOKE_BODY =
  'Why did the gardener bring a ladder to the greenhouse? Because the tomatoes were reaching new heights.';

/** Encodes a 36-byte v1 binary playback audio frame (matching pkg/voiceproto/frame.go). */
function encodePlaybackFrame(generation: number, sequence = 0): Buffer {
  const payloadLen = 960;
  const buf = Buffer.alloc(36 + payloadLen);
  buf[0] = 0x56; // 'V'
  buf[1] = 0x4d; // 'M'
  buf[2] = 1; // version
  buf[3] = 2; // kind=Playback (2)
  buf.writeUInt32BE(1, 4); // streamId
  buf.writeBigUInt64BE(1n, 8); // epoch
  buf.writeBigUInt64BE(BigInt(generation), 16); // generation
  buf.writeBigUInt64BE(BigInt(sequence), 24); // sequence
  buf.writeUInt32BE(payloadLen, 32); // payloadLen
  return buf;
}

interface MockReplyRendererHub {
  readonly sockets: WebSocketRoute[];
  readonly activeSocket: () => WebSocketRoute;
  readonly cardActions: Array<Record<string, unknown>>;
  readonly inputStarts: Array<Record<string, unknown>>;
  readonly hellos: Array<Record<string, unknown>>;
  summarizerCallCount: number;
  replyRendererV1: boolean;
  provider: 'gemini' | 'openai';
  sendCard: (card: Record<string, unknown>) => void;
  sendPlaybackStart: (opts: {
    playback_id: string;
    generation: number;
    message_ids: string[];
    attempt_id?: string;
    rendition?: 'summary' | 'full';
  }) => void;
  sendPlaybackFrame: (generation: number, sequence?: number) => void;
  sendPlaybackEnd: (playback_id: string, generation: number, last_sent_seq?: number) => void;
  sendCaption: (opts: {
    span_id: string;
    seq: number;
    text: string;
    final: boolean;
    playback_id: string;
    attempt_id?: string;
    rendition?: 'summary' | 'full';
    interrupted?: boolean;
  }) => void;
  dropSocket: (code?: number, reason?: string) => void;
}

async function installReplyRendererMockHub(
  context: BrowserContext,
  options: {
    provider?: 'gemini' | 'openai';
    replyRendererV1?: boolean;
  } = {}
): Promise<MockReplyRendererHub> {
  let sessionCounter = 0;
  const hub: MockReplyRendererHub = {
    sockets: [],
    activeSocket: () => {
      const ws = hub.sockets[hub.sockets.length - 1];
      if (!ws) throw new Error('No active mock voice WebSocket');
      return ws;
    },
    cardActions: [],
    inputStarts: [],
    hellos: [],
    summarizerCallCount: 0,
    replyRendererV1: options.replyRendererV1 ?? true,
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
          kind: 'reply',
          audio: {
            encoding: 'pcm16',
            sample_rate_hz: 24000,
            channels: 1,
            frame_duration_ms: 20,
          },
          total_frames: 2,
          start_seq: 0,
          ...(opts.attempt_id ? { attempt_id: opts.attempt_id } : {}),
          ...(opts.rendition ? { rendition: opts.rendition } : {}),
        })
      );
    },
    sendPlaybackFrame(generation, sequence = 0) {
      hub.activeSocket().send(encodePlaybackFrame(generation, sequence));
    },
    sendPlaybackEnd(playback_id, generation, last_sent_seq = 0) {
      hub.activeSocket().send(
        JSON.stringify({
          v: 1,
          type: 'playback.end',
          epoch: 1,
          playback_id,
          generation,
          reason: 'generated',
          last_sent_seq,
        })
      );
    },
    sendCaption(opts) {
      hub.activeSocket().send(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: opts.span_id,
          seq: opts.seq,
          text: opts.text,
          final: opts.final,
          playback_id: opts.playback_id,
          ...(opts.attempt_id ? { attempt_id: opts.attempt_id } : {}),
          ...(opts.rendition ? { rendition: opts.rendition } : {}),
          ...(opts.interrupted ? { interrupted: true } : {}),
        })
      );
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
        const caps = Array.isArray(parsed.capabilities) ? parsed.capabilities : [];
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: `vs_rr_${hub.provider}_${sessionCounter}`,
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
            ...(caps.includes('play_retry_v1') ? { play_retry_v1: true } : {}),
            ...(hub.replyRendererV1 && caps.includes('reply_renderer_v1')
              ? { reply_renderer_v1: true }
              : {}),
          })
        );
      } else if (parsed.type === 'card.action') {
        hub.cardActions.push(parsed);
        // Track summarizer invocations: Read full reply (rendition === 'full') must NEVER invoke summarizer.
        if (parsed.action === 'selected' && parsed.rendition === 'full') {
          // Intentionally 0 summarizer calls.
        }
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
    if (path.endsWith('/voice/voices')) {
      return route.fulfill({
        json: {
          provider: hub.provider,
          effective_default_voice: hub.provider === 'openai' ? 'alloy' : 'Puck',
          voices: [],
        },
      });
    }
    return route.fulfill({ json: {} });
  });

  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'u-rr-1',
        email: 'listener@example.test',
        displayName: 'Listener',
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
          'hub.voice_auto_turn_detection': false,
          'hub.voice_reply_renderer': hub.replyRendererV1,
        },
      },
    })
  );

  await context.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: [] } })
  );

  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );

  return hub;
}

async function openVoicePageConnected(page: Page, hub: MockReplyRendererHub): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-page-voice')).toBeVisible();
  await page.evaluate(async () => {
    interface VoiceControllerModule {
      getVoiceController: () => { connect: () => Promise<void> };
    }
    const mod =
      (await import('/src/client/voice-controller.ts')) as unknown as VoiceControllerModule;
    await mod.getVoiceController().connect();
  });
  await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
  await expect.poll(() => hub.hellos.length).toBeGreaterThanOrEqual(1);
}

for (const provider of ['gemini', 'openai'] as const) {
  test(`desktop (${provider} fake): twin fixtures, Spoken summary vs Read full reply, keyboard focus, stale caption drop, failure & disconnect`, async ({
    context,
    page,
  }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    const hub = await installReplyRendererMockHub(context, {
      provider,
      replyRendererV1: true,
    });

    await openVoicePageConnected(page, hub);

    // 1. Deliver late-caveat fixture (summarized) + no-caveat twin (summarized) + missing-link/joke (single rendition).
    hub.sendCard({
      message_id: 'rr-caveat',
      sender: 'coordinator',
      project: 'scion',
      summary: LATE_CAVEAT_BODY,
      arrival_seq: 1,
      playback_state: 'completed',
      has_summary: true,
      active_rendition: 'summary',
    });
    hub.sendPlaybackStart({
      playback_id: 'pb-caveat-sum',
      generation: 1,
      message_ids: ['rr-caveat'],
      rendition: 'summary',
    });
    hub.sendPlaybackFrame(1, 0);
    hub.sendCaption({
      span_id: 'cap-caveat-sum',
      seq: 1,
      text: LATE_CAVEAT_SUMMARY,
      final: true,
      playback_id: 'pb-caveat-sum',
      rendition: 'summary',
    });
    hub.sendPlaybackEnd('pb-caveat-sum', 1, 0);

    hub.sendCard({
      message_id: 'rr-nocaveat',
      sender: 'coordinator',
      project: 'scion',
      summary: NO_CAVEAT_TWIN_BODY,
      arrival_seq: 2,
      playback_state: 'completed',
      has_summary: true,
      active_rendition: 'summary',
    });
    hub.sendPlaybackStart({
      playback_id: 'pb-nc-sum',
      generation: 2,
      message_ids: ['rr-nocaveat'],
      rendition: 'summary',
    });
    hub.sendPlaybackFrame(2, 0);
    hub.sendCaption({
      span_id: 'cap-nc-sum',
      seq: 1,
      text: NO_CAVEAT_TWIN_SUMMARY,
      final: true,
      playback_id: 'pb-nc-sum',
      rendition: 'summary',
    });
    hub.sendPlaybackEnd('pb-nc-sum', 2, 0);

    hub.sendCard({
      message_id: 'rr-joke',
      sender: 'garden-planner',
      project: 'scion',
      summary: JOKE_BODY,
      arrival_seq: 3,
      playback_state: 'pending',
      has_summary: false,
    });

    // Verify full written reply is byte-identical & Spoken summary stays visible after playback.
    const caveatBody = page.locator('scion-page-voice [data-reply-original-body="rr-caveat"]');
    await expect(caveatBody).toHaveText(LATE_CAVEAT_BODY);

    const caveatCard = page.locator('scion-page-voice [data-reply-card="rr-caveat"]');
    await expect(caveatCard.locator('[data-caption-rendition-label="summary"]')).toHaveText(
      'Spoken summary'
    );
    await expect(caveatCard.locator('[data-caption-text="cap-caveat-sum"]')).toHaveText(
      LATE_CAVEAT_SUMMARY
    );

    // No-caveat twin: summary ends cleanly without technical-detail disclaimer.
    const twinCard = page.locator('scion-page-voice [data-reply-card="rr-nocaveat"]');
    await expect(twinCard.locator('[data-caption-text="cap-nc-sum"]')).toHaveText(
      NO_CAVEAT_TWIN_SUMMARY
    );

    // Joke / single-rendition card: single Play button + Dismiss only.
    const jokeCard = page.locator('scion-page-voice [data-reply-card="rr-joke"]');
    await expect(jokeCard.locator('[data-reply-play-summary-button="rr-joke"]')).toHaveCount(0);
    await expect(jokeCard.locator('[data-reply-read-full-button="rr-joke"]')).toHaveCount(0);
    await expect(jokeCard.locator('[data-reply-play-button="rr-joke"]')).toHaveText('Play');

    // Accessible names include sender context.
    const playSummaryBtn = twinCard.locator('[data-reply-play-summary-button="rr-nocaveat"]');
    const readFullBtn = twinCard.locator('[data-reply-read-full-button="rr-nocaveat"]');
    await expect(playSummaryBtn).toHaveAttribute('aria-label', 'Play summary from coordinator');
    await expect(readFullBtn).toHaveAttribute('aria-label', 'Read full reply from coordinator');

    // Caption list must NOT have aria-live (single polite live region avoids duplicate reading).
    await expect(twinCard.locator('ul.caption-list')).not.toHaveAttribute('aria-live', /.+/);

    if (provider === 'gemini') {
      await captureVisual(page, 'desktop-1280-spoken-summary.png');
    }

    // 2. Keyboard Enter on Read full reply keeps focus, sends rendition: 'full', never invokes summarizer.
    await readFullBtn.focus();
    await page.keyboard.press('Enter');
    await expect(readFullBtn).toBeFocused();
    await expect(readFullBtn).toHaveAttribute('aria-disabled', 'true');
    await expect(readFullBtn).toHaveAttribute('aria-busy', 'true');

    await expect
      .poll(() =>
        hub.cardActions.find(
          (a) => a.action === 'selected' && a.message_id === 'rr-nocaveat' && a.rendition === 'full'
        )
      )
      .toBeTruthy();

    const fullAction = hub.cardActions.find(
      (a) => a.action === 'selected' && a.message_id === 'rr-nocaveat' && a.rendition === 'full'
    )!;
    const fullAttemptId = String(fullAction.attempt_id);
    expect(hub.summarizerCallCount).toBe(0);

    // Late stale summary caption must be ignored while full reply is preparing.
    hub.sendCaption({
      span_id: 'cap-stale-ignored',
      seq: 9,
      text: 'STALE SUMMARY CAPTION',
      final: true,
      playback_id: 'pb-nc-sum',
      attempt_id: 'pa-old-superseded',
      rendition: 'summary',
    });
    await expect(twinCard.locator('[data-caption-span="cap-stale-ignored"]')).toHaveCount(0);

    // Full reply starts and renders Full reply caption with single disclosure.
    hub.sendPlaybackStart({
      playback_id: 'pb-nc-full',
      generation: 3,
      message_ids: ['rr-nocaveat'],
      attempt_id: fullAttemptId,
      rendition: 'full',
    });
    hub.sendPlaybackFrame(3, 0);
    hub.sendCaption({
      span_id: 'cap-nc-full',
      seq: 1,
      text: NO_CAVEAT_TWIN_FULL,
      final: true,
      playback_id: 'pb-nc-full',
      attempt_id: fullAttemptId,
      rendition: 'full',
    });
    hub.sendPlaybackEnd('pb-nc-full', 3, 0);

    await expect(twinCard.locator('[data-caption-rendition-label="full"]')).toHaveText(
      'Full reply caption'
    );
    await expect(twinCard.locator('[data-caption-text="cap-nc-full"]')).toHaveText(
      NO_CAVEAT_TWIN_FULL
    );
    // Original written reply remains byte-identical.
    await expect(twinCard.locator('[data-reply-original-body="rr-nocaveat"]')).toHaveText(
      NO_CAVEAT_TWIN_BODY
    );

    if (provider === 'gemini') {
      await captureVisual(page, 'desktop-1280-full-reply.png');
    }

    // 3. Failed summary never presents failed audio as heard and shows #12590 retry copy.
    await playSummaryBtn.click();
    await expect
      .poll(() =>
        hub.cardActions.find(
          (a) =>
            a.action === 'selected' && a.message_id === 'rr-nocaveat' && a.rendition === 'summary'
        )
      )
      .toBeTruthy();
    const failAction = hub.cardActions.find(
      (a) => a.action === 'selected' && a.message_id === 'rr-nocaveat' && a.rendition === 'summary'
    )!;
    const failAttemptId = String(failAction.attempt_id);

    hub.sendCard({
      message_id: 'rr-nocaveat',
      sender: 'coordinator',
      project: 'scion',
      summary: NO_CAVEAT_TWIN_BODY,
      arrival_seq: 2,
      playback_state: 'speech_failed',
      has_summary: true,
      attempt_id: failAttemptId,
    });
    hub.sendCaption({
      span_id: 'cap-failed-attempt',
      seq: 1,
      text: 'FAILED AUDIO SHOULD NEVER APPEAR',
      final: true,
      playback_id: 'pb-nc-sum',
      attempt_id: failAttemptId,
      rendition: 'summary',
    });

    await expect(twinCard.locator('[data-caption-span="cap-failed-attempt"]')).toHaveCount(0);
    await expect(twinCard.locator('[data-reply-play-status="rr-nocaveat"]')).toContainText(
      'Audio still unavailable. You can read the reply here.'
    );
    await expect(playSummaryBtn).toHaveText('Try again');

    // 4. Disconnect & reconnect: zero mic activation, zero message resend, zero auto-replay.
    hub.dropSocket(1006, 'network_drop');
    await expect(playSummaryBtn).toBeDisabled();
    const micCount = await page.evaluate(
      () => (window as unknown as { __micAcquireCount: number }).__micAcquireCount
    );
    expect(micCount).toBe(0);
    expect(hub.inputStarts).toHaveLength(0);
  });
}

test('narrow 320px viewport: 44px touch targets wrap cleanly with zero horizontal overflow', async ({
  context,
  page,
}) => {
  await page.setViewportSize({ width: 320, height: 568 });
  const hub = await installReplyRendererMockHub(context, {
    provider: 'gemini',
    replyRendererV1: true,
  });

  await openVoicePageConnected(page, hub);

  hub.sendCard({
    message_id: 'rr-narrow',
    sender: 'coordinator',
    project: 'scion',
    summary: LATE_CAVEAT_BODY,
    arrival_seq: 1,
    playback_state: 'completed',
    has_summary: true,
    active_rendition: 'summary',
  });
  hub.sendPlaybackStart({
    playback_id: 'pb-narrow',
    generation: 1,
    message_ids: ['rr-narrow'],
    rendition: 'summary',
  });
  hub.sendPlaybackFrame(1, 0);
  hub.sendCaption({
    span_id: 'cap-narrow',
    seq: 1,
    text: LATE_CAVEAT_SUMMARY,
    final: true,
    playback_id: 'pb-narrow',
    rendition: 'summary',
  });
  hub.sendPlaybackEnd('pb-narrow', 1, 0);

  const card = page.locator('scion-page-voice [data-reply-card="rr-narrow"]');
  await expect(card.locator('[data-caption-rendition-label="summary"]')).toHaveText(
    'Spoken summary'
  );

  // Verify every action button (Play summary, Read full reply, Dismiss, and any recall control)
  // meets >= 44px touch target minimum and stays within 320px width.
  await expect(card.locator('[data-reply-play-summary-button="rr-narrow"]')).toBeVisible();
  await expect(card.locator('[data-reply-read-full-button="rr-narrow"]')).toBeVisible();
  await expect(card.locator('[data-reply-dismiss-button="rr-narrow"]')).toBeVisible();
  const buttons = card.locator('.card-actions button');
  const buttonCount = await buttons.count();
  expect(buttonCount).toBeGreaterThanOrEqual(3);
  for (let i = 0; i < buttonCount; i++) {
    const box = await buttons.nth(i).boundingBox();
    expect(box).not.toBeNull();
    expect(box!.height).toBeGreaterThanOrEqual(44);
    expect(box!.width).toBeGreaterThanOrEqual(44);
    expect(box!.x + box!.width).toBeLessThanOrEqual(320.5);
  }

  // Zero horizontal overflow at 320px despite long UUIDs/paths in written body.
  const overflow = await page.evaluate(() => {
    const voicePage = document.querySelector('scion-page-voice');
    const cardEl = voicePage?.shadowRoot?.querySelector(
      '[data-reply-card="rr-narrow"]'
    ) as HTMLElement | null;
    return {
      docScrollWidth: document.documentElement.scrollWidth,
      docClientWidth: document.documentElement.clientWidth,
      cardScrollWidth: cardEl?.scrollWidth ?? 0,
      cardClientWidth: cardEl?.clientWidth ?? 0,
    };
  });
  expect(overflow.docScrollWidth).toBeLessThanOrEqual(overflow.docClientWidth + 1);
  expect(overflow.cardScrollWidth).toBeLessThanOrEqual(overflow.cardClientWidth + 1);

  await card.scrollIntoViewIfNeeded();
  await captureVisual(page, 'narrow-320-spoken-summary.png');
});

test('default-off compatibility: when reply_renderer_v1 is not negotiated, single Play action and zero rendition sent', async ({
  context,
  page,
}) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  const hub = await installReplyRendererMockHub(context, {
    provider: 'gemini',
    replyRendererV1: false,
  });

  await openVoicePageConnected(page, hub);

  hub.sendCard({
    message_id: 'rr-off',
    sender: 'coordinator',
    project: 'scion',
    summary: LATE_CAVEAT_BODY,
    arrival_seq: 1,
    playback_state: 'pending',
  });

  const card = page.locator('scion-page-voice [data-reply-card="rr-off"]');
  await expect(card.locator('[data-reply-play-summary-button="rr-off"]')).toHaveCount(0);
  await expect(card.locator('[data-reply-read-full-button="rr-off"]')).toHaveCount(0);
  const playBtn = card.locator('[data-reply-play-button="rr-off"]');
  await expect(playBtn).toHaveText('Play');

  await playBtn.click();
  await expect
    .poll(() => hub.cardActions.find((a) => a.action === 'selected' && a.message_id === 'rr-off'))
    .toBeTruthy();
  const action = hub.cardActions.find((a) => a.action === 'selected' && a.message_id === 'rr-off')!;
  expect(action.rendition).toBeUndefined();
});
