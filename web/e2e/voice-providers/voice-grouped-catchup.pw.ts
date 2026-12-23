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
 * Offline Chromium Playwright E2E proof for Voice Mode Grouped Spoken Catch-up
 * (ptone/scion#12600, Phase 2).
 *
 * Strictly offline simulator: every Hub HTTP route and /api/v1/voice/ws
 * WebSocket is mocked locally with synthetic garden-planner data, zero paid
 * provider calls, and zero real credentials.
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
  senderAgentSlug: string;
  projectSlug: string;
  body: string;
  state: 'pending' | 'presented';
  createdAt: string;
  recappedAt?: string;
  recapOutcome?: 'completed' | 'stopped';
  replyToMessageId?: string;
  parent?: {
    messageId: string;
    dispatchedAt: string;
    recipientSlug: string;
    projectSlug: string;
    accepted: boolean;
  };
}

interface MockCatchupHub {
  pendingReplies: MockPendingReply[];
  activeSockets: Set<WebSocketRoute>;
  hellos: Array<Record<string, unknown>>;
  clientMessages: Array<Record<string, unknown>>;
}

async function captureVisual(page: Page, filename: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: join(CAPTURE_DIR, filename) });
}

function makeGardenPendingReplies(
  outcomes: Partial<Record<string, 'completed' | 'stopped'>> = {}
): MockPendingReply[] {
  const parent = {
    messageId: 'disp-garden-1',
    dispatchedAt: '2026-06-01T09:59:00Z',
    recipientSlug: 'garden-planner',
    projectSlug: 'yard',
    accepted: true,
  };
  const items: Array<{ id: string; body: string; at: string }> = [
    { id: 'msg-garden-window', body: 'Basil for the window.', at: '2026-06-01T10:00:00Z' },
    { id: 'msg-garden-patio', body: 'Mint for the patio.', at: '2026-06-01T10:01:00Z' },
    { id: 'msg-garden-border', body: 'Thyme for the border.', at: '2026-06-01T10:02:00Z' },
  ];
  return items.map((item) => ({
    id: `row-${item.id}`,
    messageId: item.id,
    senderAgentSlug: 'garden-planner',
    projectSlug: 'yard',
    body: item.body,
    state: 'pending',
    createdAt: item.at,
    replyToMessageId: parent.messageId,
    parent,
    ...(outcomes[item.id]
      ? { recappedAt: '2026-06-01T10:05:00Z', recapOutcome: outcomes[item.id] }
      : {}),
  }));
}

async function installCatchupHub(
  context: BrowserContext,
  initialPendingReplies: MockPendingReply[] = []
): Promise<MockCatchupHub> {
  const state: MockCatchupHub = {
    pendingReplies: initialPendingReplies,
    activeSockets: new Set<WebSocketRoute>(),
    hellos: [],
    clientMessages: [],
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
  });

  await context.routeWebSocket('**/api/v1/voice/ws', (ws) => {
    state.activeSockets.add(ws);
    ws.onClose(() => {
      state.activeSockets.delete(ws);
    });
    ws.onMessage((msg) => {
      if (typeof msg !== 'string') return;
      const parsed = JSON.parse(msg) as Record<string, unknown>;
      state.clientMessages.push(parsed);
      if (parsed.type === 'session.hello') {
        state.hellos.push(parsed);
        sessionCounter++;
        const caps = Array.isArray(parsed.capabilities) ? (parsed.capabilities as string[]) : [];
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: `vs_catchup_${sessionCounter}`,
            epoch: 1,
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: 24000,
              channels: 1,
              frame_duration_ms: 20,
            },
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: state.pendingReplies.length,
            reconciled: true,
            auto_turns: caps.includes('auto_turns'),
            catchup_recap_v1: caps.includes('catchup_recap_v1'),
          })
        );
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
    if (path.endsWith('/users')) return route.fulfill({ json: { users: [] } });
    if (path.endsWith('/groups')) return route.fulfill({ json: { groups: [] } });
    return route.fulfill({ json: {} });
  });

  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-voice-1',
        email: 'user@example.test',
        displayName: 'Voice User',
        role: 'member',
        preferences: {
          voiceMode: 'toggle_talk',
          voiceHotwordPhrases: ['Hey Scion'],
          voiceTurnDetection: 'manual',
          voicePresets: { gemini: 'Aoede' },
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
        },
      },
    })
  );

  await context.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: state.pendingReplies } })
  );

  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );

  return state;
}

async function connectVoicePage(page: Page, hub: MockCatchupHub): Promise<WebSocketRoute> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-page-voice')).toBeVisible();

  const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
  await expect(micBtn).toBeVisible();
  await micBtn.click();
  await expect(page.locator('[data-connection="connected"]')).toBeVisible();
  // End toggle-talk capture cleanly while keeping the WS session connected.
  await micBtn.click();

  const socket = Array.from(hub.activeSockets)[0];
  expect(socket).toBeDefined();
  return socket;
}

function sendGardenCards(ws: WebSocketRoute): void {
  const cards = [
    { id: 'msg-garden-window', seq: 1, summary: 'Basil for the window.' },
    { id: 'msg-garden-patio', seq: 2, summary: 'Mint for the patio.' },
    { id: 'msg-garden-border', seq: 3, summary: 'Thyme for the border.' },
  ];
  for (const c of cards) {
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: c.id,
        reply_to_message_id: 'disp-garden-1',
        sender: 'garden-planner',
        project: 'yard',
        summary: c.summary,
        arrival_seq: c.seq,
        playback_state: 'pending',
      })
    );
  }
}

async function assertNoHorizontalOverflow(page: Page): Promise<void> {
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth
  );
  expect(overflow).toBeLessThanOrEqual(1);
}

test.describe('Voice Mode Grouped Spoken Catch-up (ptone/scion#12600, offline simulator)', () => {
  test('first proof at desktop (1280x800) and narrow mobile (375x812): single recap, Summarized only after completion, no caption duplication', async ({
    context,
  }) => {
    const hub = await installCatchupHub(context, makeGardenPendingReplies());
    const page = await context.newPage();
    await page.setViewportSize({ width: 1280, height: 800 });

    const ws = await connectVoicePage(page, hub);
    expect(hub.hellos).toHaveLength(1);
    expect(hub.hellos[0].capabilities).toContain('catchup_recap_v1');

    sendGardenCards(ws);
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_1',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        total_frames: 2,
        start_seq: 0,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_recap_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        playback_id: 'pb_recap_1',
        generation: 1,
        recap_id: 'recap_0001',
        recap_status: 'playing',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
      })
    );

    const banner = page.locator('[data-catchup-recap]');
    await expect(banner).toBeVisible();
    await expect(banner).toHaveAttribute('data-recap-status', 'playing');
    await expect(banner.locator('[data-recap-status-pill]')).toHaveText('Playing');
    await expect(banner.locator('[data-recap-live-status]')).toHaveAttribute('role', 'status');
    await expect(banner.locator('[data-recap-live-status]')).toHaveText('Catch-up summary playing');
    // Stop visible while playing; Hide absent while playing.
    await expect(banner.locator('[data-recap-stop]')).toBeVisible();
    await expect(banner.locator('[data-recap-hide]')).toHaveCount(0);
    // Summarized badge must NOT appear while playing.
    await expect(page.locator('[data-recap-badge="summarized"]')).toHaveCount(0);
    // Zero duplicated multi-ID captions inside source cards.
    await expect(page.locator('.reply-card .caption-item')).toHaveCount(0);
    await captureVisual(page, '01-catchup-recap-playing-desktop.png');

    // Server emits completed reply cards + completed recap caption after PlaybackAckCompleted.
    for (const [idx, item] of [
      ['msg-garden-window', 'Basil for the window.'],
      ['msg-garden-patio', 'Mint for the patio.'],
      ['msg-garden-border', 'Thyme for the border.'],
    ].entries()) {
      ws.send(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: item[0],
          reply_to_message_id: 'disp-garden-1',
          sender: 'garden-planner',
          project: 'yard',
          summary: item[1],
          arrival_seq: idx + 1,
          playback_state: 'pending',
          recap_outcome: 'completed',
        })
      );
    }
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_recap_2',
        seq: 2,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_0001',
        recap_status: 'completed',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
      })
    );

    await expect(banner).toHaveAttribute('data-recap-status', 'completed');
    await expect(banner.locator('[data-recap-status-pill]')).toHaveText('Summary complete');
    await expect(banner.locator('[data-recap-stop]')).toHaveCount(0);
    await expect(banner.locator('[data-recap-hide]')).toBeVisible();
    await expect(page.locator('[data-recap-badge="summarized"]')).toHaveCount(3);
    await expect(page.locator('.reply-card .caption-item')).toHaveCount(0);
    await assertNoHorizontalOverflow(page);
    await captureVisual(page, '02-catchup-recap-completed-desktop.png');

    // Narrow mobile viewport (375x812): zero overflow and >= 44x44px touch targets.
    await page.setViewportSize({ width: 375, height: 812 });
    await expect(banner).toBeVisible();
    await assertNoHorizontalOverflow(page);
    const hideBox = await banner.locator('[data-recap-hide]').boundingBox();
    expect(hideBox).not.toBeNull();
    expect(hideBox!.height).toBeGreaterThanOrEqual(44);
    expect(hideBox!.width).toBeGreaterThanOrEqual(44);
    const playBox = await page
      .locator('[data-reply-card="msg-garden-window"] button', { hasText: 'Play' })
      .boundingBox();
    expect(playBox).not.toBeNull();
    expect(playBox!.height).toBeGreaterThanOrEqual(44);
    expect(playBox!.width).toBeGreaterThanOrEqual(44);
    await captureVisual(page, '03-catchup-recap-completed-mobile.png');
  });

  test('count-only fallback renders Replies waiting (never a summary) with no Summarized badges', async ({
    context,
  }) => {
    const hub = await installCatchupHub(context, makeGardenPendingReplies());
    const page = await context.newPage();
    const ws = await connectVoicePage(page, hub);
    sendGardenCards(ws);

    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_count_1',
        seq: 1,
        text: 'You have 3 replies waiting from garden planner in the yard project. Select a reply to play it.',
        final: true,
        recap_id: 'recap_count_1',
        recap_status: 'count_only',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
      })
    );

    const banner = page.locator('[data-catchup-recap]');
    await expect(banner).toBeVisible();
    await expect(banner).toHaveAttribute('data-recap-status', 'count_only');
    await expect(banner).toHaveAttribute('aria-label', 'Replies waiting');
    await expect(banner.locator('.catchup-recap-title')).toHaveText('Replies waiting · 3 replies');
    await expect(banner.locator('[data-recap-status-pill]')).toHaveText('Replies waiting');
    await expect(page.locator('[data-recap-badge="summarized"]')).toHaveCount(0);
    await expect(page.locator('.error-banner')).toHaveCount(0);
    await captureVisual(page, '04-catchup-count-only-desktop.png');
  });

  test('keyboard Stop transitions to Stopped (not Paused), reveals Hide only after stop, and Play plays only selected card', async ({
    context,
  }) => {
    const hub = await installCatchupHub(context, makeGardenPendingReplies());
    const page = await context.newPage();
    const ws = await connectVoicePage(page, hub);
    sendGardenCards(ws);

    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_stop',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        total_frames: 4,
        start_seq: 0,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_stop_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_stop_1',
        recap_status: 'playing',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
      })
    );

    const stopBtn = page.locator('[data-recap-stop]');
    await expect(stopBtn).toBeVisible();
    await expect(page.locator('[data-recap-hide]')).toHaveCount(0);
    await stopBtn.focus();
    await page.keyboard.press('Enter');

    const banner = page.locator('[data-catchup-recap]');
    await expect(banner).toHaveAttribute('data-recap-status', 'stopped');
    await expect(banner.locator('[data-recap-status-pill]')).toHaveText('Stopped');
    await expect(banner.locator('[data-recap-status-pill]')).not.toHaveText('Paused');
    await expect(page.locator('[data-recap-hide]')).toBeVisible();
    await expect(page.locator('[data-recap-badge="summarized"]')).toHaveCount(0);

    // Verify session.cancel was sent to the simulated Hub.
    expect(hub.clientMessages.some((m) => m.type === 'session.cancel')).toBe(true);

    // Focus moved to Hide; pressing Enter hides the banner without dismissing source cards.
    await page.keyboard.press('Enter');
    await expect(page.locator('[data-catchup-recap]')).toHaveCount(0);
    await expect(page.locator('[data-reply-card]')).toHaveCount(3);

    // Keyboard Play on card #2 selects only card #2.
    const card2Play = page.locator('[data-reply-card="msg-garden-patio"] button', {
      hasText: 'Play',
    });
    await card2Play.focus();
    await page.keyboard.press('Enter');

    expect(
      hub.clientMessages.some(
        (m) =>
          m.type === 'card.action' && m.message_id === 'msg-garden-patio' && m.action === 'selected'
      )
    ).toBe(true);

    // Simulated Hub marks only card #2 completed; cards #1 and #3 remain unplayed.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-garden-patio',
        reply_to_message_id: 'disp-garden-1',
        sender: 'garden-planner',
        project: 'yard',
        summary: 'Mint for the patio.',
        arrival_seq: 2,
        playback_state: 'completed',
      })
    );
    await expect(page.locator('[data-reply-card="msg-garden-patio"]')).toHaveAttribute(
      'data-playback-state',
      'completed'
    );
    await expect(page.locator('[data-reply-card="msg-garden-window"]')).toHaveAttribute(
      'data-playback-state',
      'pending'
    );
    await expect(page.locator('[data-reply-card="msg-garden-border"]')).toHaveAttribute(
      'data-playback-state',
      'pending'
    );
  });

  test('mid-playback source Dismiss and access loss clear stale combined recap with deterministic focus recovery and no auto-retry', async ({
    context,
  }) => {
    const hub = await installCatchupHub(context, makeGardenPendingReplies());
    const page = await context.newPage();
    const ws = await connectVoicePage(page, hub);
    sendGardenCards(ws);

    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_dismiss',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        total_frames: 4,
        start_seq: 0,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_dismiss_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_dismiss_1',
        recap_status: 'playing',
        message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
      })
    );

    await expect(page.locator('[data-catchup-recap]')).toBeVisible();

    // Keyboard Dismiss on card #1 removes card #1, clears stale recap banner, and focuses card #2's Play button.
    const card1Dismiss = page.locator('[data-reply-card="msg-garden-window"] button', {
      hasText: 'Dismiss',
    });
    await card1Dismiss.focus();
    await page.keyboard.press('Enter');

    await expect(page.locator('[data-catchup-recap]')).toHaveCount(0);
    await expect(page.locator('[data-reply-card="msg-garden-window"]')).toHaveCount(0);
    await expect(page.locator('scion-page-voice')).not.toContainText('Basil for the window.');

    // Out-of-order late playing/completed captions for the dismissed recap must not resurrect it or mark cards Summarized.
    for (const lateStatus of ['playing', 'completed'] as const) {
      ws.send(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: `cap_dismiss_late_${lateStatus}`,
          seq: 10,
          text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
          final: true,
          recap_id: 'recap_dismiss_1',
          recap_status: lateStatus,
          message_ids: ['msg-garden-window', 'msg-garden-patio', 'msg-garden-border'],
        })
      );
    }
    await expect(page.locator('[data-catchup-recap]')).toHaveCount(0);
    await expect(page.locator('[data-recap-badge="summarized"]')).toHaveCount(0);

    const focusedCardId = await page.evaluate(() => {
      const host = document.querySelector('scion-page-voice');
      const active = host?.shadowRoot?.activeElement as HTMLElement | null;
      return active?.closest('[data-reply-card]')?.getAttribute('data-reply-card') ?? null;
    });
    expect(focusedCardId).toBe('msg-garden-patio');

    // Simulate server-side access-loss interruption during a recap on the remaining two cards.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_acl',
        stream_id: 2,
        generation: 3,
        kind: 'catchup_recap',
        message_ids: ['msg-garden-patio', 'msg-garden-border'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        total_frames: 2,
        start_seq: 0,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_acl_1',
        seq: 2,
        text: 'Mint for the patio and thyme for the border.',
        final: true,
        recap_id: 'recap_acl_1',
        recap_status: 'playing',
        message_ids: ['msg-garden-patio', 'msg-garden-border'],
      })
    );
    await expect(page.locator('[data-catchup-recap]')).toBeVisible();

    ws.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_acl_2',
        seq: 3,
        text: '',
        final: true,
        interrupted: true,
        recap_id: 'recap_acl_1',
        recap_status: 'interrupted',
      })
    );
    await expect(page.locator('[data-catchup-recap]')).toHaveCount(0);
  });

  test('reload persistence shows Summarized only on completed recapOutcome cards and respects prefers-reduced-motion', async ({
    context,
  }) => {
    const replies = makeGardenPendingReplies({
      'msg-garden-window': 'completed',
      'msg-garden-patio': 'stopped',
    });
    await installCatchupHub(context, replies);
    const page = await context.newPage();
    await page.emulateMedia({ reducedMotion: 'reduce' });

    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('[data-reply-card="msg-garden-window"]')).toBeVisible();

    // Only recapOutcome === 'completed' renders Summarized; 'stopped' and unset do not.
    await expect(
      page.locator('[data-reply-card="msg-garden-window"] [data-recap-badge="summarized"]')
    ).toBeVisible();
    await expect(
      page.locator('[data-reply-card="msg-garden-patio"] [data-recap-badge="summarized"]')
    ).toHaveCount(0);
    await expect(
      page.locator('[data-reply-card="msg-garden-border"] [data-recap-badge="summarized"]')
    ).toHaveCount(0);
    // No recap banner auto-played on mount.
    await expect(page.locator('[data-catchup-recap]')).toHaveCount(0);

    // Reduced motion verified via computed style.
    const transitionDuration = await page.evaluate(() => {
      const host = document.querySelector('scion-page-voice');
      const card = host?.shadowRoot?.querySelector('.reply-card');
      return card ? getComputedStyle(card).transitionDuration : '';
    });
    expect(transitionDuration).toBe('0s');
  });
});
