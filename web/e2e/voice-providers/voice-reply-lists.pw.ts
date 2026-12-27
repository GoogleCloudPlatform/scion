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
 * Offline Chromium Playwright E2E proof for Voice Page Reply Lists
 * (ptone/scion#12643, Phase 2).
 *
 * Strictly offline simulator: every Hub HTTP route and /api/v1/voice/ws
 * WebSocket is mocked locally with synthetic fixtures, zero paid provider
 * calls, and zero real credentials.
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

interface MockParent {
  messageId: string;
  dispatchedAt: string;
  recipientSlug: string;
  projectSlug: string;
  accepted: boolean;
}

interface MockPendingReply {
  id: string;
  messageId: string;
  senderAgentSlug: string;
  projectSlug: string;
  body: string;
  state: 'pending' | 'presented';
  createdAt: string;
  created_revision: number;
  updated_revision: number;
  recappedAt?: string;
  recapOutcome?: 'completed' | 'stopped';
  replyToMessageId?: string;
  parent?: MockParent;
}

interface MockCompletedReply {
  id: string;
  messageId: string;
  senderAgentSlug: string;
  projectSlug: string;
  body: string;
  state: 'acknowledged';
  ackReason: 'completed';
  createdAt: string;
  acknowledgedAt: string;
  first_completed_at: string;
  updated_revision: number;
  clearedAt?: string;
  replyToMessageId?: string;
  parent?: MockParent;
}

interface MockReplyListsHub {
  revision: number;
  pendingReplies: MockPendingReply[];
  completedReplies: MockCompletedReply[];
  conversationMessages: string[];
  activeSockets: Set<WebSocketRoute>;
  clientMessages: Array<Record<string, unknown>>;
  bulkDismissRequests: Array<Record<string, unknown>>;
  clearPlayedRequests: Array<Record<string, unknown>>;
  ackRequests: Array<{ id: string; body: Record<string, unknown> }>;
  nextBulkDismissOverride?: (
    req: Record<string, unknown>
  ) => { status: number; body: Record<string, unknown> } | null;
  staleRepliesOverride?: { revision: number; replies: MockPendingReply[] } | null;
  offlineHttp?: boolean;
}

async function captureVisual(
  page: Page,
  filename: string,
  tallViewport?: { width: number; height: number }
): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  const prev = page.viewportSize();
  if (tallViewport) {
    await page.setViewportSize(tallViewport);
  }
  await page.screenshot({ path: join(CAPTURE_DIR, filename) });
  if (tallViewport && prev) {
    await page.setViewportSize(prev);
  }
}

function makeBinaryPlaybackFrame(epoch: number, generation: number, sequence: number): Buffer {
  const payloadLen = 160;
  const buf = Buffer.alloc(36 + payloadLen);
  buf[0] = 0x56; // 'V'
  buf[1] = 0x4d; // 'M'
  buf[2] = 1; // version
  buf[3] = 2; // FrameKind.Playback
  buf.writeUInt32BE(1, 4); // streamId
  buf.writeBigUInt64BE(BigInt(epoch), 8);
  buf.writeBigUInt64BE(BigInt(generation), 16);
  buf.writeBigUInt64BE(BigInt(sequence), 24);
  buf.writeUInt32BE(payloadLen, 32);
  return buf;
}

function seedDefaultState(): {
  pending: MockPendingReply[];
  completed: MockCompletedReply[];
  messages: string[];
} {
  const p1: MockParent = {
    messageId: 'disp-plan-1',
    dispatchedAt: '2026-06-01T09:58:00Z',
    recipientSlug: 'garden-planner',
    projectSlug: 'yard',
    accepted: true,
  };
  const p2: MockParent = {
    messageId: 'disp-hist-1',
    dispatchedAt: '2026-06-01T09:40:00Z',
    recipientSlug: 'soil-checker',
    projectSlug: 'yard',
    accepted: true,
  };
  const pending: MockPendingReply[] = [
    {
      id: '11111111-1111-4111-8111-111111111101',
      messageId: 'msg-p1',
      senderAgentSlug: 'garden-planner',
      projectSlug: 'yard',
      body: 'Basil is ready for the sunny window box.',
      state: 'pending',
      createdAt: '2026-06-01T10:00:00Z',
      created_revision: 3,
      updated_revision: 3,
      replyToMessageId: p1.messageId,
      parent: p1,
    },
    {
      id: '11111111-1111-4111-8111-111111111102',
      messageId: 'msg-p2',
      senderAgentSlug: 'water-bot',
      projectSlug: 'yard',
      body: 'Drip line pressure is steady at 20 PSI.',
      state: 'pending',
      createdAt: '2026-06-01T10:01:00Z',
      created_revision: 4,
      updated_revision: 4,
    },
    {
      id: '11111111-1111-4111-8111-111111111103',
      messageId: 'msg-p3',
      senderAgentSlug: 'seed-keeper',
      projectSlug: 'yard',
      body: 'Thyme seedlings arrived in tray two.',
      state: 'pending',
      createdAt: '2026-06-01T10:02:00Z',
      created_revision: 5,
      updated_revision: 5,
    },
  ];
  const completed: MockCompletedReply[] = [
    {
      id: '22222222-2222-4222-8222-222222222201',
      messageId: 'msg-c1',
      senderAgentSlug: 'soil-checker',
      projectSlug: 'yard',
      body: 'Compost bed pH is 6.5.',
      state: 'acknowledged',
      ackReason: 'completed',
      createdAt: '2026-06-01T09:41:00Z',
      acknowledgedAt: '2026-06-01T09:42:00Z',
      first_completed_at: '2026-06-01T09:42:00Z',
      updated_revision: 1,
      replyToMessageId: p2.messageId,
      parent: p2,
    },
    {
      id: '22222222-2222-4222-8222-222222222202',
      messageId: 'msg-c2',
      senderAgentSlug: 'weather-watch',
      projectSlug: 'yard',
      body: 'Light breeze expected tonight.',
      state: 'acknowledged',
      ackReason: 'completed',
      createdAt: '2026-06-01T09:45:00Z',
      acknowledgedAt: '2026-06-01T09:46:00Z',
      first_completed_at: '2026-06-01T09:46:00Z',
      updated_revision: 2,
    },
  ];
  return {
    pending,
    completed,
    messages: ['disp-plan-1', 'disp-hist-1', 'msg-p1', 'msg-p2', 'msg-p3', 'msg-c1', 'msg-c2'],
  };
}

async function installReplyListsHub(
  context: BrowserContext,
  initial?: {
    revision?: number;
    pending?: MockPendingReply[];
    completed?: MockCompletedReply[];
    messages?: string[];
  }
): Promise<MockReplyListsHub> {
  const defaults = seedDefaultState();
  const state: MockReplyListsHub = {
    revision: initial?.revision ?? 5,
    pendingReplies: initial?.pending ?? defaults.pending,
    completedReplies: initial?.completed ?? defaults.completed,
    conversationMessages: initial?.messages ?? defaults.messages,
    activeSockets: new Set<WebSocketRoute>(),
    clientMessages: [],
    bulkDismissRequests: [],
    clearPlayedRequests: [],
    ackRequests: [],
    offlineHttp: false,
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
        sessionCounter++;
        const caps = Array.isArray(parsed.capabilities) ? (parsed.capabilities as string[]) : [];
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: `vs_rl_${sessionCounter}`,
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
            offer_status_v1: caps.includes('offer_status_v1'),
            play_retry_v1: caps.includes('play_retry_v1'),
            diag_v1: caps.includes('diag_v1'),
            catchup_recap_v1: caps.includes('catchup_recap_v1'),
            capabilities: [
              'spoken_confirm_v1',
              ...(caps.includes('reply_state_v1') ? ['reply_state_v1'] : []),
            ],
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
        id: 'user-voice-rl',
        email: 'voice-rl@example.test',
        displayName: 'Voice Tester',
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

  await context.route('**/api/v1/voice/voices', (route) =>
    route.fulfill({ json: { provider: 'gemini', voices: [] } })
  );

  await context.route('**/api/v1/delegate/replies/bulk-dismiss', (route) => {
    if (state.offlineHttp) {
      return route.abort('failed');
    }
    const req = JSON.parse(route.request().postData() || '{}') as Record<string, unknown>;
    state.bulkDismissRequests.push(req);
    if (state.nextBulkDismissOverride) {
      const override = state.nextBulkDismissOverride(req);
      state.nextBulkDismissOverride = undefined;
      if (override) {
        return route.fulfill({ status: override.status, json: override.body });
      }
    }

    const mode = typeof req.mode === 'string' ? req.mode : 'snapshot';
    const asOfRev = Number(req.as_of_revision ?? 0);
    const knownIds = new Set(
      Array.isArray(req.known_reply_ids) ? (req.known_reply_ids as string[]) : []
    );
    const explicitIds = new Set(Array.isArray(req.reply_ids) ? (req.reply_ids as string[]) : []);

    const dismissedIds: string[] = [];
    const dismissedMsgIds: string[] = [];
    const remaining: MockPendingReply[] = [];

    for (const r of state.pendingReplies) {
      const inScope =
        mode === 'explicit_ids'
          ? explicitIds.has(r.id)
          : r.created_revision <= asOfRev || knownIds.has(r.id);
      if (inScope) {
        dismissedIds.push(r.id);
        dismissedMsgIds.push(r.messageId);
      } else {
        remaining.push(r);
      }
    }
    state.pendingReplies = remaining;
    if (dismissedIds.length > 0) {
      state.revision++;
    }

    const fanout = JSON.stringify({
      v: 1,
      type: 'reply.state_changed',
      epoch: 1,
      revision: state.revision,
      kind: 'bulk_dismissed',
      dismissed_message_ids: dismissedMsgIds,
    });
    for (const ws of state.activeSockets) {
      ws.send(fanout);
    }

    return route.fulfill({
      json: {
        action_id: req.action_id,
        revision: state.revision,
        dismissed_ids: dismissedIds,
        dismissed_message_ids: dismissedMsgIds,
        already_completed_ids: [],
        already_completed_message_ids: [],
        already_dismissed_ids: [],
        unconfirmed_ids: [],
      },
    });
  });

  await context.route('**/api/v1/delegate/replies/*/ack', (route) => {
    if (state.offlineHttp) {
      return route.abort('failed');
    }
    const url = new URL(route.request().url());
    const id = url.pathname.split('/api/v1/delegate/replies/')[1].split('/ack')[0];
    const body = JSON.parse(route.request().postData() || '{}') as Record<string, unknown>;
    state.ackRequests.push({ id, body });

    const completedMatch = state.completedReplies.find((c) => c.id === id);
    if (completedMatch) {
      return route.fulfill({
        json: {
          id,
          message_id: completedMatch.messageId,
          state: 'acknowledged',
          outcome: 'already_completed',
          first_completed_at: completedMatch.first_completed_at,
          revision: state.revision,
        },
      });
    }

    const idx = state.pendingReplies.findIndex((r) => r.id === id);
    if (idx < 0) {
      return route.fulfill({
        json: {
          id,
          state: 'acknowledged',
          outcome: 'already_dismissed',
          revision: state.revision,
        },
      });
    }
    const [removed] = state.pendingReplies.splice(idx, 1);
    state.revision++;

    const fanout = JSON.stringify({
      v: 1,
      type: 'reply.state_changed',
      epoch: 1,
      revision: state.revision,
      kind: 'dismissed',
      dismissed_message_ids: [removed.messageId],
    });
    for (const ws of state.activeSockets) {
      ws.send(fanout);
    }

    return route.fulfill({
      json: {
        id: removed.id,
        message_id: removed.messageId,
        state: 'acknowledged',
        outcome: 'dismissed',
        revision: state.revision,
      },
    });
  });

  await context.route('**/api/v1/delegate/replies', (route) => {
    if (state.staleRepliesOverride) {
      const stale = state.staleRepliesOverride;
      state.staleRepliesOverride = null;
      return route.fulfill({
        json: {
          delegateId: 'del-e2e',
          revision: stale.revision,
          total_pending_count: stale.replies.length,
          replies: stale.replies,
        },
      });
    }
    return route.fulfill({
      json: {
        delegateId: 'del-e2e',
        revision: state.revision,
        total_pending_count: state.pendingReplies.length,
        replies: state.pendingReplies,
      },
    });
  });

  await context.route('**/api/v1/delegate/interactions/clear-played', (route) => {
    if (state.offlineHttp) {
      return route.abort('failed');
    }
    const req = JSON.parse(route.request().postData() || '{}') as Record<string, unknown>;
    state.clearPlayedRequests.push(req);
    const asOfRev = Number(req.as_of_revision ?? 0);
    const knownIds = new Set(
      Array.isArray(req.known_reply_ids) ? (req.known_reply_ids as string[]) : []
    );

    const clearedIds: string[] = [];
    const clearedMsgIds: string[] = [];
    for (const c of state.completedReplies) {
      if (!c.clearedAt && (c.updated_revision <= asOfRev || knownIds.has(c.id))) {
        c.clearedAt = '2026-06-01T11:00:00Z';
        clearedIds.push(c.id);
        clearedMsgIds.push(c.messageId);
      }
    }
    if (clearedIds.length > 0) {
      state.revision++;
    }

    const fanout = JSON.stringify({
      v: 1,
      type: 'reply.state_changed',
      epoch: 1,
      revision: state.revision,
      kind: 'played_cleared',
      cleared_played_message_ids: clearedMsgIds,
    });
    for (const ws of state.activeSockets) {
      ws.send(fanout);
    }

    return route.fulfill({
      json: {
        action_id: req.action_id,
        revision: state.revision,
        cleared_ids: clearedIds,
        cleared_message_ids: clearedMsgIds,
        unconfirmed_ids: [],
      },
    });
  });

  await context.route('**/api/v1/delegate/interactions', (route) => {
    const visibleCompleted = state.completedReplies.filter((c) => !c.clearedAt);
    const dispatches: MockParent[] = [];
    const seen = new Set<string>();
    for (const c of visibleCompleted) {
      if (c.parent && !seen.has(c.parent.messageId)) {
        seen.add(c.parent.messageId);
        dispatches.push(c.parent);
      }
    }
    return route.fulfill({
      json: {
        delegateId: 'del-e2e',
        revision: state.revision,
        dispatches,
        completedReplies: visibleCompleted,
      },
    });
  });

  return state;
}

async function openAndConnectVoice(page: Page, hub: MockReplyListsHub): Promise<WebSocketRoute> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-page-voice')).toBeVisible();
  const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
  await expect(micBtn).toBeVisible();
  await micBtn.click();
  await expect(page.locator('scion-page-voice [data-connection="connected"]')).toBeVisible();
  await micBtn.click();
  await expect(page.locator('scion-page-voice .state-pill[data-state="mic_off"]')).toBeVisible();
  const sockets = Array.from(hub.activeSockets);
  expect(sockets.length).toBeGreaterThan(0);
  return sockets[sockets.length - 1];
}

test.describe('Voice page reply lists (ptone/scion#12643)', () => {
  test('renders Pending (3) / Previously played (2), interrupts first read with fresh arrival + late frame race, and keeps only fresh after reconnect', async ({
    context,
    page,
  }) => {
    const hub = await installReplyListsHub(context);
    const ws = await openAndConnectVoice(page, hub);

    // Emit live states: p1 playing, p2 speech_failed, p3 queued; plus unrelated send warning.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req-unrelated',
        outcome: 'accepted',
        message_id: 'disp-unrelated',
        recipient: 'ops-bot',
        project: 'infra',
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage: 'speech_synthesis',
        request_id: 'req-unrelated',
        message: 'Receipt confirmation audio failed.',
        recoverable: true,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-p1',
        reply_to_message_id: 'disp-plan-1',
        sender: 'garden-planner',
        project: 'yard',
        summary: 'Basil is ready for the sunny window box.',
        link: '/projects/yard/conversations/c1#msg-p1',
        arrival_seq: 1,
        playback_state: 'playing',
        revision: 5,
        created_revision: 3,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-p2',
        sender: 'water-bot',
        project: 'yard',
        summary: 'Drip line pressure is steady at 20 PSI.',
        arrival_seq: 2,
        playback_state: 'speech_failed',
        revision: 5,
        created_revision: 4,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-p3',
        sender: 'seed-keeper',
        project: 'yard',
        summary: 'Thyme seedlings arrived in tray two.',
        arrival_seq: 3,
        playback_state: 'queued',
        revision: 5,
        created_revision: 5,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-p1',
        stream_id: 1,
        generation: 1,
        kind: 'reply',
        message_ids: ['msg-p1'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 0,
      })
    );

    const voice = page.locator('scion-page-voice');
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (3)');
    await expect(voice.locator('[data-silence-dismiss-all]')).toHaveText(
      'Silence & dismiss all pending (3)'
    );
    await expect(voice.locator('[data-played-heading]')).toHaveText('Previously played (2)');
    await expect(voice.locator('[data-clear-played]')).toHaveText('Clear played');

    await expect(voice.locator('[data-reply-status="msg-p1"]')).toHaveText('Pending · Playing');
    await expect(voice.locator('[data-reply-status="msg-p2"]')).toHaveText(
      'Pending · Audio unavailable'
    );
    await expect(voice.locator('[data-reply-status="msg-p3"]')).toHaveText('Pending · Queued');
    await expect(voice.locator('[data-reply-status="msg-c1"]')).toHaveText('Played');
    await expect(voice.locator('[data-reply-status="msg-c2"]')).toHaveText('Played');

    // Linked questions, source links, and unrelated send warning preserved without duplicates.
    await expect(voice.locator('[data-reply-card="msg-p1"] [data-linked-question]')).toContainText(
      'garden-planner'
    );
    await expect(voice.locator('[data-reply-card="msg-p1"] .card-link')).toHaveAttribute(
      'href',
      '/projects/yard/conversations/c1#msg-p1'
    );
    await expect(voice.locator('[data-receipt-warning="req-unrelated"]')).toBeVisible();
    await expect(voice.locator('[data-reply-card="msg-p1"]')).toHaveCount(1);

    await captureVisual(page, 'p2-desktop-reply-lists.png', { width: 1280, height: 1450 });

    // Race a fresh arrival (created_revision: 6 > as_of_revision: 5) on the Hub before bulk dismiss commits.
    const freshReply: MockPendingReply = {
      id: '11111111-1111-4111-8111-111111111104',
      messageId: 'msg-fresh',
      senderAgentSlug: 'greenhouse-bot',
      projectSlug: 'yard',
      body: 'Fresh arrival after tap time.',
      state: 'pending',
      createdAt: '2026-06-01T10:05:00Z',
      created_revision: 6,
      updated_revision: 6,
    };
    hub.pendingReplies.push(freshReply);

    const inputMsgsBefore = hub.clientMessages.filter(
      (m) => m.type === 'input.start' || m.type === 'input.end'
    ).length;

    await voice.locator('[data-silence-dismiss-all]').click();

    // Send a late binary audio frame for silenced generation 1 (must be dropped silently).
    ws.send(makeBinaryPlaybackFrame(1, 1, 99));

    // Deliver fresh arrival over WS.
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-fresh',
        sender: 'greenhouse-bot',
        project: 'yard',
        summary: 'Fresh arrival after tap time.',
        arrival_seq: 4,
        playback_state: 'pending',
        revision: 7,
        created_revision: 6,
      })
    );

    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (1)');
    await expect(voice.locator('[data-pending-list] [data-reply-card]')).toHaveCount(1);
    await expect(voice.locator('[data-reply-card="msg-fresh"]')).toBeVisible();
    await expect(voice.locator('[data-played-heading]')).toHaveText('Previously played (2)');
    await expect(voice.locator('[data-offer-kind="catchup_offer"]')).toHaveCount(0);

    // Verify session.silence(all_pending), zero outbound sends, unchanged mic & WS state.
    expect(
      hub.clientMessages.some((m) => m.type === 'session.silence' && m.scope === 'all_pending')
    ).toBe(true);
    const inputMsgsAfter = hub.clientMessages.filter(
      (m) => m.type === 'input.start' || m.type === 'input.end'
    ).length;
    expect(inputMsgsAfter).toBe(inputMsgsBefore);
    await expect(voice.locator('.state-pill[data-state="mic_off"]')).toBeVisible();
    await expect(voice.locator('[data-connection="connected"]')).toBeVisible();

    // Drop and reconnect -> only fresh arrival remains in Pending (1).
    await ws.close({ code: 1006, reason: 'drop' });
    await expect(voice.locator('[data-voice-reconnect]')).toBeVisible();
    await voice.locator('[data-voice-reconnect]').click();
    await expect(voice.locator('[data-connection="connected"]')).toBeVisible();
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (1)');
    await expect(voice.locator('[data-reply-card="msg-fresh"]')).toBeVisible();
  });

  test('supports replay-only Silence (never bulk-dismisses on reconnect) and bulk silence during grouped catch-up recap', async ({
    context,
    page,
  }) => {
    const defaults = seedDefaultState();
    const hub = await installReplyListsHub(context, {
      revision: 2,
      pending: [],
      completed: [],
    });
    const ws = await openAndConnectVoice(page, hub);
    const voice = page.locator('scion-page-voice');

    // Deliver two live-session completed cards so they are replayable in this session,
    // and record them in the Hub store so reconnect hydration sees them as completed.
    hub.completedReplies = defaults.completed;
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-c1',
        sender: 'soil-checker',
        project: 'yard',
        summary: 'Compost bed pH is 6.5.',
        arrival_seq: 1,
        playback_state: 'completed',
        revision: 2,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-c2',
        sender: 'weather-watch',
        project: 'yard',
        summary: 'Light breeze expected tonight.',
        arrival_seq: 2,
        playback_state: 'completed',
        revision: 2,
      })
    );

    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (0)');
    await expect(voice.locator('[data-silence-dismiss-all]')).toHaveCount(0);

    // Start replay of msg-c1.
    await voice.locator('[data-reply-play-button="msg-c1"]').click();
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-replay-c1',
        stream_id: 1,
        generation: 1,
        kind: 'reply',
        message_ids: ['msg-c1'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 0,
      })
    );

    // Only Silence button is shown (never Silence & dismiss all pending).
    await expect(voice.locator('[data-silence-only]')).toHaveText('Silence');
    await expect(voice.locator('[data-silence-dismiss-all]')).toHaveCount(0);

    await voice.locator('[data-silence-only]').click();
    await expect(voice.locator('[data-reply-status="msg-c1"]')).toHaveText(
      'Played · Replay interrupted'
    );
    expect(hub.bulkDismissRequests).toHaveLength(0);
    expect(
      hub.clientMessages.some((m) => m.type === 'session.silence' && m.scope === 'audio_only')
    ).toBe(true);

    // Now test replay-only Silence when Pending (2) exists (must NOT require bulk dismiss, and reconnect must not dismiss).
    hub.pendingReplies = [defaults.pending[0], defaults.pending[1]];
    hub.revision = 5;
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-p1',
        sender: 'garden-planner',
        project: 'yard',
        summary: 'Basil is ready.',
        arrival_seq: 1,
        playback_state: 'pending',
        revision: 5,
        created_revision: 3,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-p2',
        sender: 'water-bot',
        project: 'yard',
        summary: 'Drip line steady.',
        arrival_seq: 2,
        playback_state: 'pending',
        revision: 5,
        created_revision: 4,
      })
    );
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (2)');
    await voice.locator('[data-reply-play-button="msg-c2"]').click();
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-replay-c2-with-pending',
        stream_id: 2,
        generation: 2,
        kind: 'reply',
        message_ids: ['msg-c2'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 0,
      })
    );
    await expect(voice.locator('[data-silence-only]')).toHaveText('Silence');
    await expect(voice.locator('[data-silence-dismiss-all]')).toHaveCount(0);
    await voice.locator('[data-silence-only]').click();
    await expect(voice.locator('[data-reply-status="msg-c2"]')).toHaveText(
      'Played · Replay interrupted'
    );
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (2)');
    expect(hub.bulkDismissRequests).toHaveLength(0);

    // Reconnect after replay-only Silence must keep all pending items untouched.
    await ws.close({ code: 1006, reason: 'replay-reconnect-check' });
    await voice.locator('[data-voice-reconnect]').click();
    await expect(voice.locator('[data-connection="connected"]')).toBeVisible();
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (2)');
    expect(hub.bulkDismissRequests).toHaveLength(0);
    const ws2 = Array.from(hub.activeSockets)[hub.activeSockets.size - 1];

    // Now test grouped catch-up recap + bulk silence/dismiss.
    ws2.send(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-recap',
        stream_id: 3,
        generation: 4,
        kind: 'catchup_recap',
        message_ids: ['msg-p1', 'msg-p2'],
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 0,
      })
    );
    ws2.send(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap-recap-1',
        seq: 1,
        text: 'Summary of two yard replies.',
        final: true,
        recap_id: 'recap-1',
        recap_status: 'playing',
        message_ids: ['msg-p1', 'msg-p2'],
      })
    );

    await expect(voice.locator('[data-catchup-recap]')).toBeVisible();
    await expect(voice.locator('[data-silence-dismiss-all]')).toHaveText(
      'Silence & dismiss all pending (2)'
    );
    await voice.locator('[data-silence-dismiss-all]').click();

    await expect(voice.locator('[data-catchup-recap]')).toHaveCount(0);
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (0)');
    // Recapped items were dismissed, never falsely marked Played.
    await expect(voice.locator('[data-played-heading]')).toHaveText('Previously played (2)');
  });

  test('preserves concurrent completion race and persists Clear played across reload without deleting original messages', async ({
    context,
    page,
  }) => {
    const hub = await installReplyListsHub(context);
    await openAndConnectVoice(page, hub);
    const voice = page.locator('scion-page-voice');

    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (3)');
    await expect(voice.locator('[data-played-heading]')).toHaveText('Previously played (2)');
    // Restored /interactions played cards show Played without a dead Play button.
    await expect(voice.locator('[data-reply-status="msg-c1"]')).toHaveText('Played');
    await expect(voice.locator('[data-reply-play-button="msg-c1"]')).toHaveCount(0);

    // Concurrent completion race: msg-p2 completes elsewhere before bulk dismiss commits.
    hub.nextBulkDismissOverride = () => {
      const completedP2 = hub.pendingReplies.find((r) => r.messageId === 'msg-p2')!;
      hub.pendingReplies = hub.pendingReplies.filter((r) => r.messageId === 'msg-p3');
      hub.completedReplies.push({
        id: completedP2.id,
        messageId: completedP2.messageId,
        senderAgentSlug: completedP2.senderAgentSlug,
        projectSlug: completedP2.projectSlug,
        body: completedP2.body,
        state: 'acknowledged',
        ackReason: 'completed',
        createdAt: completedP2.createdAt,
        acknowledgedAt: '2026-06-01T10:03:00Z',
        first_completed_at: '2026-06-01T10:03:00Z',
        updated_revision: 6,
      });
      hub.revision = 6;
      return {
        status: 200,
        body: {
          action_id: 'race-1',
          revision: 6,
          dismissed_ids: ['11111111-1111-4111-8111-111111111101'],
          dismissed_message_ids: ['msg-p1'],
          already_completed_ids: [completedP2.id],
          already_completed_message_ids: ['msg-p2'],
          already_dismissed_ids: [],
          unconfirmed_ids: [],
        },
      };
    };

    await voice.locator('[data-silence-dismiss-all]').click();
    // msg-p2 preserved in Previously played (now 3 played); msg-p3 stays pending.
    await expect(voice.locator('[data-played-heading]')).toHaveText('Previously played (3)');
    await expect(voice.locator('[data-played-section] [data-reply-card="msg-p2"]')).toBeVisible();

    // Tap Clear played -> hides played cards & empty dispatch wrappers, preserves pending msg-p3 and original messages.
    await voice.locator('[data-clear-played]').click();
    await expect(voice.locator('[data-played-heading]')).toHaveText('Previously played (0)');
    await expect(voice.locator('[data-played-state="empty"]')).toBeVisible();
    await expect(voice.locator('[data-pending-section] [data-reply-card="msg-p3"]')).toBeVisible();

    // Reload page -> Clear played persists, pending reply survives, original conversation messages untouched.
    await page.reload({ waitUntil: 'domcontentloaded' });
    await expect(voice.locator('[data-played-heading]')).toHaveText('Previously played (0)');
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (1)');
    await expect(voice.locator('[data-reply-card="msg-p3"]')).toBeVisible();
    expect(hub.conversationMessages).toContain('msg-c1');
    expect(hub.conversationMessages).toContain('msg-c2');
  });

  test('recovers from partial bulk failure (retrying only unresolved original scope) and rejects stale HTTP hydration', async ({
    context,
    page,
  }) => {
    const hub = await installReplyListsHub(context);
    const ws = await openAndConnectVoice(page, hub);
    const voice = page.locator('scion-page-voice');

    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (3)');

    // Partial failure: 2 dismissed, 1 unconfirmed (msg-p3).
    hub.nextBulkDismissOverride = () => {
      hub.pendingReplies = hub.pendingReplies.filter((r) => r.messageId === 'msg-p3');
      hub.revision = 6;
      return {
        status: 200,
        body: {
          action_id: 'partial-1',
          revision: 6,
          dismissed_ids: [
            '11111111-1111-4111-8111-111111111101',
            '11111111-1111-4111-8111-111111111102',
          ],
          dismissed_message_ids: ['msg-p1', 'msg-p2'],
          already_completed_ids: [],
          already_completed_message_ids: [],
          already_dismissed_ids: [],
          unconfirmed_ids: ['11111111-1111-4111-8111-111111111103'],
        },
      };
    };

    await voice.locator('[data-silence-dismiss-all]').click();
    await expect(voice.locator('[data-bulk-dismiss-status]')).toContainText(
      'Audio stopped. 2 dismissed. 1 dismissal unconfirmed.'
    );
    await expect(voice.locator('[data-bulk-dismiss-retry]')).toHaveText('Retry unconfirmed (1)');

    // Fresh arrival before retry.
    const fresh: MockPendingReply = {
      id: '11111111-1111-4111-8111-111111111109',
      messageId: 'msg-new-arrival',
      senderAgentSlug: 'greenhouse-bot',
      projectSlug: 'yard',
      body: 'Do not dismiss me on retry.',
      state: 'pending',
      createdAt: '2026-06-01T10:10:00Z',
      created_revision: 7,
      updated_revision: 7,
    };
    hub.pendingReplies.push(fresh);
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-new-arrival',
        sender: 'greenhouse-bot',
        project: 'yard',
        summary: 'Do not dismiss me on retry.',
        arrival_seq: 9,
        playback_state: 'pending',
        revision: 7,
        created_revision: 7,
      })
    );

    await voice.locator('[data-bulk-dismiss-retry]').click();
    await expect(voice.locator('[data-bulk-dismiss-status]')).toHaveCount(0);
    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (1)');
    await expect(voice.locator('[data-reply-card="msg-new-arrival"]')).toBeVisible();
    // Verify retry sent ONLY the unconfirmed ID in explicit_ids mode.
    expect(hub.bulkDismissRequests[1]).toMatchObject({
      mode: 'explicit_ids',
      reply_ids: ['11111111-1111-4111-8111-111111111103'],
    });

    // Stale HTTP hydration (revision 4 < maxSeenRevision) on reconnect must never resurrect dismissed items.
    hub.staleRepliesOverride = {
      revision: 4,
      replies: seedDefaultState().pending,
    };
    await ws.close({ code: 1006, reason: 'stale-check' });
    await voice.locator('[data-voice-reconnect]').click();
    await expect(voice.locator('[data-connection="connected"]')).toBeVisible();
    await expect(voice.locator('[data-reply-card="msg-p1"]')).toHaveCount(0);
    await expect(voice.locator('[data-reply-card="msg-new-arrival"]')).toBeVisible();
  });

  test('converges single dismiss, bulk dismiss, and Clear played across two tabs without reload', async ({
    context,
  }) => {
    const hub = await installReplyListsHub(context);
    const tab1 = await context.newPage();
    const tab2 = await context.newPage();

    await openAndConnectVoice(tab1, hub);
    await openAndConnectVoice(tab2, hub);

    const v1 = tab1.locator('scion-page-voice');
    const v2 = tab2.locator('scion-page-voice');

    await expect(v1.locator('[data-pending-heading]')).toHaveText('Pending (3)');
    await expect(v2.locator('[data-pending-heading]')).toHaveText('Pending (3)');

    // Single dismiss in Tab 1 -> converges in Tab 2.
    await v1.locator('[data-reply-dismiss-button="msg-p1"]').click();
    await expect(v1.locator('[data-pending-heading]')).toHaveText('Pending (2)');
    await expect(v2.locator('[data-pending-heading]')).toHaveText('Pending (2)');
    await expect(v2.locator('[data-reply-card="msg-p1"]')).toHaveCount(0);

    // Bulk dismiss in Tab 1 -> converges in Tab 2.
    await v1.locator('[data-silence-dismiss-all]').click();
    await expect(v1.locator('[data-pending-heading]')).toHaveText('Pending (0)');
    await expect(v2.locator('[data-pending-heading]')).toHaveText('Pending (0)');

    // Clear played in Tab 1 -> converges in Tab 2.
    await v1.locator('[data-clear-played]').click();
    await expect(v1.locator('[data-played-heading]')).toHaveText('Previously played (0)');
    await expect(v2.locator('[data-played-heading]')).toHaveText('Previously played (0)');
  });

  test('enforces 320px narrow wrapping, >=44px touch targets, keyboard focus restoration, and polite ARIA announcements', async ({
    context,
    page,
  }) => {
    await page.setViewportSize({ width: 320, height: 640 });
    const hub = await installReplyListsHub(context);
    await openAndConnectVoice(page, hub);
    const voice = page.locator('scion-page-voice');

    await expect(voice.locator('[data-pending-heading]')).toHaveText('Pending (3)');
    await captureVisual(page, 'p2-narrow-320px-reply-lists.png');

    // Verify no horizontal overflow at 320px and >=44px tap targets on reply list action buttons.
    const metrics = await page.evaluate(() => {
      const host = document.querySelector('scion-page-voice')!;
      const root = host.shadowRoot!;
      const buttons = Array.from(root.querySelectorAll<HTMLButtonElement>('.reply-list-btn')).map(
        (b) => {
          const r = b.getBoundingClientRect();
          return { text: b.textContent?.trim() ?? '', width: r.width, height: r.height };
        }
      );
      return {
        scrollWidth: document.documentElement.scrollWidth,
        clientWidth: document.documentElement.clientWidth,
        buttons,
      };
    });
    expect(metrics.scrollWidth).toBeLessThanOrEqual(metrics.clientWidth + 2);
    expect(metrics.buttons.length).toBeGreaterThan(0);
    for (const btn of metrics.buttons) {
      expect(btn.height).toBeGreaterThanOrEqual(44);
      expect(btn.width).toBeGreaterThanOrEqual(44);
    }

    // Keyboard dismiss on focused card #1 moves focus deterministically to card #2's action button.
    const dismiss1 = voice.locator('[data-reply-dismiss-button="msg-p1"]');
    await dismiss1.focus();
    await page.keyboard.press('Enter');
    await expect(voice.locator('[data-reply-card="msg-p1"]')).toHaveCount(0);

    const focusedAttr = await page.evaluate(() => {
      const host = document.querySelector('scion-page-voice')!;
      const active = host.shadowRoot?.activeElement as HTMLElement | null;
      return (
        active?.getAttribute('data-reply-play-button') ??
        active?.getAttribute('data-reply-dismiss-button') ??
        null
      );
    });
    expect(focusedAttr).toBe('msg-p2');

    // Polite ARIA live announcement fired.
    await expect(voice.locator('[data-voice-announcer]')).toContainText('Reply dismissed.');
  });
});
