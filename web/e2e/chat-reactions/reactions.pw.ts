// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/**
 * Real-hub end-to-end Playwright suite for native chat emoji reactions
 * (ptone/scion#10501, epic ptone/scion#1039).
 *
 * Runs against the real Go `scion` hub binary with `web.chat_reactions`
 * enabled and containerless test agents (`../harness/agent.ts`) backed by the
 * co-located runtime broker — no Docker daemon or live agent container needed.
 *
 * Scenarios covered (design §8 P7 & §9 AC4, AC5, AC6, AC7, AC9, AC11):
 *   1. Desktop toolbar add + live SSE to B without reload + B adds same emoji (count 2, mine)
 *   2. A removes reaction + B sees count drop / chip disappear live without reload
 *   3. SSE drop & reconnect re-syncs reactions without reload
 *   4. Soft-deleting a reacted message clears chips live for both users; deleted menu has only "Copy link" (#6566)
 *   5. Read-only member sees disabled chips, no add button, and API PUT returns 403 read_only
 *   6. Mobile viewport action sheet quick-react row works end to end
 *   7. Agent push on add & remove to sender / @-mentioned agent, bystander gets nothing, canonical history includes TypeReaction & excludes notices
 *   8. Reaction rows never render as bubbles and unread state / last activity is unchanged
 */

import { execFileSync } from 'node:child_process';
import * as crypto from 'node:crypto';
import * as fs from 'node:fs';
import * as path from 'node:path';
import { test, expect, type Browser, type BrowserContext, type Page } from '@playwright/test';
import { createTestAgent, type AgentSender } from '../harness/agent.js';
import { createSession, type AuthSession } from '../harness/auth.js';
import { readHubState, type HubState } from '../harness/hub.js';
import { stateFile } from './state.js';

interface TrackedEventSourceInfo {
  url: string;
  readyState: number;
}

declare global {
  interface Window {
    __e2eBootId?: string;
    __e2eEventSources?: EventSource[];
  }
}

interface HubApiResponse<T = unknown> {
  status: number;
  body: T;
}

interface ReactionPushedEntry {
  agent: string;
  state: string;
}

interface ReactionChangeApiResponse {
  changed: boolean;
  historyMessageId?: string;
  pushed?: ReactionPushedEntry[];
  reactions: {
    rev: number;
    items: Array<{
      emoji: string;
      name: string;
      count: number;
      mine?: boolean;
    }>;
  };
}

interface StoredReactionNoticeRow {
  messageId: string;
  recipientId: string;
  recipient: string;
  dispatchState: string;
  eventId: string;
  targetMessageId: string;
  emoji: string;
  op: string;
  actorKind: string;
  actorId: string;
}

interface TopicSummary {
  id: string;
  name: string;
  hasUnread: boolean;
  lastActivityAt: string;
  lastMessageId?: string;
}

interface CanonicalMessageItem {
  id: string;
  type: string;
  reactionEvent?: {
    op: string;
    emoji: string;
    name: string;
    targetMessageId: string;
  };
}

async function hubApi<T = unknown>(
  hub: HubState,
  token: string,
  method: string,
  apiPath: string,
  body?: unknown
): Promise<HubApiResponse<T>> {
  const res = await fetch(`${hub.baseURL}${apiPath}`, {
    method,
    headers: {
      Authorization: `Bearer ${token}`,
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
    },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
    signal: AbortSignal.timeout(15_000),
  });
  const text = await res.text();
  let parsed: unknown = text;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      // keep raw text
    }
  }
  return { status: res.status, body: parsed as T };
}

async function createProjectTopic(hub: HubState, projectId: string, name: string): Promise<string> {
  const deadline = Date.now() + 5_000;
  let res = await hubApi<{ id: string }>(
    hub,
    hub.devToken,
    'POST',
    `/api/v1/chat/spaces/${encodeURIComponent(projectId)}/threads`,
    { name }
  );
  // On fast CI cold boots, /healthz can return 200 ~100ms before the chat
  // subsystem finishes initializing (503 SERVICE_UNAVAILABLE).
  while (res.status === 503 && Date.now() < deadline) {
    await new Promise((resolve) => setTimeout(resolve, 100));
    res = await hubApi<{ id: string }>(
      hub,
      hub.devToken,
      'POST',
      `/api/v1/chat/spaces/${encodeURIComponent(projectId)}/threads`,
      { name }
    );
  }
  expect(res.status, JSON.stringify(res.body)).toBeLessThan(300);
  expect(res.body.id).toMatch(/^[0-9a-f-]{36}$/);
  return res.body.id;
}

async function sendUserTopicMessage(
  hub: HubState,
  accessToken: string,
  topicId: string,
  content: string
): Promise<{ id: string; conversationId: string }> {
  const res = await hubApi<{ id: string; conversationId?: string; conversation_id?: string }>(
    hub,
    accessToken,
    'POST',
    `/api/v1/chat/conversations/${encodeURIComponent(topicId)}/messages`,
    { content }
  );
  expect(res.status, JSON.stringify(res.body)).toBeLessThan(300);
  expect(res.body.id).toMatch(/^[0-9a-f-]{36}$/);

  let conversationId = res.body.conversationId ?? res.body.conversation_id ?? '';
  if (!conversationId) {
    const histRes = await hubApi<{
      conversationId?: string;
      messages?: Array<{ id: string; conversationId?: string }>;
    }>(
      hub,
      accessToken,
      'GET',
      `/api/v1/chat/conversations/${encodeURIComponent(topicId)}/messages?limit=10`
    );
    expect(histRes.status, JSON.stringify(histRes.body)).toBe(200);
    conversationId =
      histRes.body.conversationId ??
      histRes.body.messages?.find((m) => m.id === res.body.id)?.conversationId ??
      '';
  }
  expect(conversationId).toMatch(/^[0-9a-f-]{36}$/);
  return { id: res.body.id, conversationId };
}

function findHubDatabasePath(hub: HubState): string {
  const direct = path.join(hub.dbDir, 'e2e.db');
  if (fs.existsSync(direct)) return direct;
  const fallback = path.join(hub.dbDir, 'hub.db');
  if (fs.existsSync(fallback)) return fallback;
  throw new Error(`Could not locate hub SQLite DB under ${hub.dbDir}`);
}

/**
 * Queries persisted `reaction-notice` rows joined with `webchat_reaction_event`
 * for a given target message ID in the test hub's SQLite database.
 */
function queryReactionNoticeRows(
  hub: HubState,
  targetMessageId: string
): StoredReactionNoticeRow[] {
  const dbPath = findHubDatabasePath(hub);
  const py = `
import json, sqlite3, sys
db_path, target_id = sys.argv[1], sys.argv[2]
con = sqlite3.connect(db_path, timeout=10.0)
try:
    cur = con.execute(
        """
        SELECT m.id, COALESCE(m.recipient_id, ''), COALESCE(m.recipient, ''),
               COALESCE(m.dispatch_state, ''),
               e.event_id, e.target_message_id, e.emoji, e.op, e.actor_kind, e.actor_id
        FROM messages m
        JOIN webchat_reaction_event e ON e.message_id = m.id
        WHERE m.type = 'reaction-notice' AND e.target_message_id = ?
        ORDER BY m.created ASC, m.id ASC
        """,
        (target_id,),
    )
    rows = [
        {
            "messageId": r[0],
            "recipientId": r[1],
            "recipient": r[2],
            "dispatchState": r[3],
            "eventId": r[4],
            "targetMessageId": r[5],
            "emoji": r[6],
            "op": r[7],
            "actorKind": r[8],
            "actorId": r[9],
        }
        for r in cur.fetchall()
    ]
    print(json.dumps(rows))
finally:
    con.close()
`;
  const out = execFileSync('python3', ['-c', py, dbPath, targetMessageId], { encoding: 'utf8' });
  return JSON.parse(out.trim() || '[]') as StoredReactionNoticeRow[];
}

/**
 * Creates an authenticated browser context with a non-intrusive observer script
 * that stamps a per-navigation boot ID (`window.__e2eBootId`, proving live SSE
 * updates occurred without a page reload) and records `EventSource` instances
 * so tests can await stream readiness without arbitrary sleeps.
 */
async function openUserContext(
  browser: Browser,
  hub: HubState,
  session: AuthSession,
  extraContextOptions?: { viewport?: { width: number; height: number }; hasTouch?: boolean }
): Promise<{ context: BrowserContext; page: Page }> {
  const bootSeed = crypto.randomUUID();
  const context = await browser.newContext({
    baseURL: hub.baseURL,
    storageState: session.storageStatePath,
    ...(extraContextOptions ?? {}),
  });
  await context.addInitScript((seed: string) => {
    window.__e2eBootId = `${seed}:${performance.timeOrigin}`;
    const tracked: EventSource[] = [];
    window.__e2eEventSources = tracked;
    const NativeEventSource = window.EventSource;
    class ObservedEventSource extends NativeEventSource {
      constructor(url: string | URL, eventSourceInitDict?: EventSourceInit) {
        super(url, eventSourceInitDict);
        tracked.push(this);
      }
    }
    window.EventSource = ObservedEventSource;
  }, bootSeed);
  const page = await context.newPage();
  return { context, page };
}

/**
 * Navigates to a chat route (`domcontentloaded` — never `networkidle` because
 * SSE stays open) and waits until `<scion-chat-thread>` is visible and an
 * `EventSource` subscribed to `requiredSubject` is open (`readyState === 1`).
 */
async function openChatAndAwaitSSE(
  page: Page,
  routePath: string,
  requiredSubject: string
): Promise<string> {
  await page.goto(routePath, { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-chat-thread')).toBeVisible({ timeout: 20_000 });
  await waitForOpenSSE(page, requiredSubject);

  const bootId = await page.evaluate(() => window.__e2eBootId ?? '');
  expect(bootId).not.toBe('');
  return bootId;
}

async function waitForOpenSSE(page: Page, requiredSubject: string): Promise<void> {
  await expect
    .poll(
      async () => {
        const sources = await page.evaluate((): TrackedEventSourceInfo[] => {
          return (window.__e2eEventSources ?? []).map((es) => ({
            url: es.url,
            readyState: es.readyState,
          }));
        });
        return sources.some((s) => {
          if (s.readyState !== 1) return false;
          const decoded = decodeURIComponent(s.url);
          return decoded.includes('/events') && decoded.includes(requiredSubject);
        });
      },
      {
        timeout: 20_000,
        message: `Expected an open SSE stream subscribed to ${requiredSubject}`,
      }
    )
    .toBe(true);
}

async function assertNoPageReload(page: Page, expectedBootId: string): Promise<void> {
  const current = await page.evaluate(() => window.__e2eBootId ?? '');
  expect(current).toBe(expectedBootId);
}

test.describe('Native chat emoji reactions on real hub (web.chat_reactions)', () => {
  let hub!: HubState;
  let projectId = '';
  let userA!: AuthSession;
  let userB!: AuthSession;
  let userReadOnly!: AuthSession;
  let agentSender!: AgentSender;
  let agentMentioned!: AgentSender;
  let agentBystander!: AgentSender;

  test.beforeAll(async () => {
    const loadedHub = readHubState(stateFile());
    if (!loadedHub) {
      throw new Error('Hub state file was empty; did global-setup succeed?');
    }
    hub = loadedHub;

    const projectRes = await hubApi<{ id: string }>(hub, hub.devToken, 'POST', '/api/v1/projects', {
      name: `reactions-e2e-${Date.now()}`,
    });
    expect(projectRes.status, JSON.stringify(projectRes.body)).toBe(201);
    projectId = projectRes.body.id;

    userA = await createSession(hub.baseURL, {
      email: 'alice-reactions@e2e.test',
      role: 'member',
      displayName: 'Alice Reactions',
    });
    userB = await createSession(hub.baseURL, {
      email: 'bob-reactions@e2e.test',
      role: 'member',
      displayName: 'Bob Reactions',
    });
    userReadOnly = await createSession(hub.baseURL, {
      email: 'carol-readonly@e2e.test',
      role: 'viewer',
      displayName: 'Carol Viewer',
    });

    const rolesRes = await hubApi<{ items?: Array<{ id: string; name: string }> }>(
      hub,
      hub.devToken,
      'GET',
      `/api/v1/projects/${encodeURIComponent(projectId)}/members/assignable-roles`
    );
    expect(rolesRes.status).toBe(200);
    const adminRole = (rolesRes.body.items ?? []).find((r) => r.name === 'project-admin');
    const viewerRole = (rolesRes.body.items ?? []).find((r) => r.name === 'project-viewer');
    expect(adminRole, 'project-admin role must exist').toBeTruthy();
    expect(viewerRole, 'project-viewer role must exist').toBeTruthy();

    for (const user of [userA, userB]) {
      const addRes = await hubApi(
        hub,
        hub.devToken,
        'POST',
        `/api/v1/projects/${encodeURIComponent(projectId)}/members`,
        {
          roleDefinitionId: adminRole!.id,
          principalType: 'user',
          principalId: user.user.email,
        }
      );
      expect(addRes.status, JSON.stringify(addRes.body)).toBeLessThan(300);
    }

    const addViewerRes = await hubApi(
      hub,
      hub.devToken,
      'POST',
      `/api/v1/projects/${encodeURIComponent(projectId)}/members`,
      {
        roleDefinitionId: viewerRole!.id,
        principalType: 'user',
        principalId: userReadOnly.user.email,
      }
    );
    expect(addViewerRes.status, JSON.stringify(addViewerRes.body)).toBeLessThan(300);

    agentSender = await createTestAgent(hub, {
      projectId,
      name: 'react-sender-bot',
      role: 'baseline',
    });
    agentMentioned = await createTestAgent(hub, {
      projectId,
      name: 'react-mentioned-bot',
      role: 'baseline',
    });
    agentBystander = await createTestAgent(hub, {
      projectId,
      name: 'react-bystander-bot',
      role: 'baseline',
    });
  });

  test('scenarios 1 & 2: desktop toolbar react, live SSE sync to B, count 2 mine state, and live removal', async ({
    browser,
  }) => {
    const topicId = await createProjectTopic(hub, projectId, 'reactions-live-sync');
    const msg = await sendUserTopicMessage(
      hub,
      userA.accessToken,
      topicId,
      'Ship the v2 migration plan today?'
    );
    const routePath = `/chat/space/${projectId}/thread/${topicId}`;
    const chatSubject = `project.${projectId}.chat.>`;

    const ctxA = await openUserContext(browser, hub, userA);
    const ctxB = await openUserContext(browser, hub, userB);
    try {
      const bootA = await openChatAndAwaitSSE(ctxA.page, routePath, chatSubject);
      const bootB = await openChatAndAwaitSSE(ctxB.page, routePath, chatSubject);

      const msgA = ctxA.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      const msgB = ctxB.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      await expect(msgA).toBeVisible({ timeout: 15_000 });
      await expect(msgB).toBeVisible({ timeout: 15_000 });

      // Scenario 1: Human bubbles omit the inline react button (ptone/scion#11363);
      // A reacts with 👍 from the desktop context-menu reaction grid.
      await expect(msgA.locator('.msg-react-btn')).toHaveCount(0);
      await msgA.locator('.msg-actions').click();
      const ownCtxMenu = ctxA.page.locator('.context-menu');
      await expect(ownCtxMenu).toBeVisible();
      await ownCtxMenu.locator('.context-menu-react-btn[data-emoji="👍"]').click();

      const thumbA = msgA.locator('.reaction-chip[data-emoji="👍"]');
      const thumbB = msgB.locator('.reaction-chip[data-emoji="👍"]');

      await expect(thumbA).toBeVisible({ timeout: 15_000 });
      await expect(thumbA.locator('.reaction-count')).toHaveText('1');
      await expect(thumbA).toHaveAttribute('aria-pressed', 'true');

      // B sees the chip live over SSE without reload.
      await expect(thumbB).toBeVisible({ timeout: 15_000 });
      await expect(thumbB.locator('.reaction-count')).toHaveText('1');
      await expect(thumbB).toHaveAttribute('aria-pressed', 'false');
      await assertNoPageReload(ctxB.page, bootB);

      // B clicks the 👍 chip: both A and B see count 2 with mine=true.
      await thumbB.click();
      await expect(thumbB.locator('.reaction-count')).toHaveText('2', { timeout: 15_000 });
      await expect(thumbB).toHaveAttribute('aria-pressed', 'true');
      await expect(thumbA.locator('.reaction-count')).toHaveText('2', { timeout: 15_000 });
      await expect(thumbA).toHaveAttribute('aria-pressed', 'true');
      await assertNoPageReload(ctxA.page, bootA);
      await assertNoPageReload(ctxB.page, bootB);

      // Scenario 2: A removes 👍 -> count drops to 1 for both, mine flips for A only.
      await thumbA.click();
      await expect(thumbA.locator('.reaction-count')).toHaveText('1', { timeout: 15_000 });
      await expect(thumbA).toHaveAttribute('aria-pressed', 'false');
      await expect(thumbB.locator('.reaction-count')).toHaveText('1', { timeout: 15_000 });
      await expect(thumbB).toHaveAttribute('aria-pressed', 'true');

      // A adds 🎉 solo via the trailing add-chip (column 4 of picker on own right-aligned
      // message with Members sidebar open), B sees it live, then A removes 🎉 and B sees
      // it disappear live.
      await expect(ctxA.page.locator('scion-chat-members')).toBeVisible();
      await msgA.locator('.reaction-add-chip').click();
      await expect(msgA.locator('.reaction-picker')).toBeVisible();
      await msgA.locator('.reaction-picker-btn[data-emoji="🎉"]').click();

      const tadaA = msgA.locator('.reaction-chip[data-emoji="🎉"]');
      const tadaB = msgB.locator('.reaction-chip[data-emoji="🎉"]');
      await expect(tadaA).toBeVisible({ timeout: 15_000 });
      await expect(tadaB).toBeVisible({ timeout: 15_000 });

      await tadaA.click();
      await expect(tadaA).toHaveCount(0, { timeout: 15_000 });
      await expect(tadaB).toHaveCount(0, { timeout: 15_000 });
      await assertNoPageReload(ctxA.page, bootA);
      await assertNoPageReload(ctxB.page, bootB);

      // Picker placement regression: own message trailing add-chip (column 4 🛑),
      // keyboard ArrowRight + Escape focus return, and another participant's wide
      // left-aligned message via both context menu and trailing add-chip with
      // the Members sidebar open.
      const ownTrigger = msgA.locator('.reaction-add-chip');
      await ownTrigger.click();
      await expect(msgA.locator('.reaction-picker')).toBeVisible();
      await ctxA.page.keyboard.press('ArrowRight');
      await ctxA.page.keyboard.press('Escape');
      await expect(msgA.locator('.reaction-picker')).toHaveCount(0);
      await expect(ownTrigger).toBeFocused();

      await ownTrigger.click();
      await msgA.locator('.reaction-picker-btn[data-emoji="🛑"]').click();
      await expect(msgA.locator('.reaction-chip[data-emoji="🛑"]')).toBeVisible({
        timeout: 15_000,
      });

      const wideOtherMsg = await sendUserTopicMessage(
        hub,
        userB.accessToken,
        topicId,
        'A deliberately long message from Bob so the left-aligned bubble spans close to the Members sidebar on desktop widths.'
      );
      const otherMsgA = ctxA.page.locator(`scion-chat-message[id="msg-${wideOtherMsg.id}"]`);
      await expect(otherMsgA).toBeVisible({ timeout: 15_000 });

      // Agent/left-aligned bubbles omit the inline react button (ptone/scion#10932)
      // and offer the 4x3 reaction grid at the bottom of the desktop context menu.
      await expect(otherMsgA.locator('.msg-react-btn')).toHaveCount(0);
      await otherMsgA.locator('.msg-actions').click();
      const ctxMenu = ctxA.page.locator('.context-menu');
      await expect(ctxMenu).toBeVisible();
      await ctxMenu.locator('.context-menu-react-btn[data-emoji="🎉"]').click();
      await expect(otherMsgA.locator('.reaction-chip[data-emoji="🎉"]')).toBeVisible({
        timeout: 15_000,
      });

      await otherMsgA.locator('.reaction-add-chip').click();
      await expect(otherMsgA.locator('.reaction-picker')).toBeVisible();
      await otherMsgA.locator('.reaction-picker-btn[data-emoji="✅"]').click();
      await expect(otherMsgA.locator('.reaction-chip[data-emoji="✅"]')).toBeVisible({
        timeout: 15_000,
      });
    } finally {
      await ctxA.context.close();
      await ctxB.context.close();
    }
  });

  test('scenario 3: SSE drop and reconnect re-syncs missed reactions without reload', async ({
    browser,
  }) => {
    const topicId = await createProjectTopic(hub, projectId, 'reactions-reconnect');
    const msg = await sendUserTopicMessage(
      hub,
      userA.accessToken,
      topicId,
      'Reconnect resync target message'
    );
    const routePath = `/chat/space/${projectId}/thread/${topicId}`;
    const chatSubject = `project.${projectId}.chat.>`;

    const ctxB = await openUserContext(browser, hub, userB);
    try {
      const bootB = await openChatAndAwaitSSE(ctxB.page, routePath, chatSubject);
      const msgB = ctxB.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      await expect(msgB).toBeVisible({ timeout: 15_000 });

      // Simulate B's network / SSE connection dropping.
      await ctxB.context.setOffline(true);
      await ctxB.page.evaluate(() => {
        for (const es of window.__e2eEventSources ?? []) {
          es.close();
        }
        window.dispatchEvent(new Event('offline'));
      });
      await expect
        .poll(async () => {
          const sources = await ctxB.page.evaluate((): TrackedEventSourceInfo[] =>
            (window.__e2eEventSources ?? []).map((es) => ({
              url: es.url,
              readyState: es.readyState,
            }))
          );
          return sources.every((s) => s.readyState !== 1);
        })
        .toBe(true);

      // While B is offline, A reacts with 🚀 via the hub API.
      const reactRes = await hubApi<ReactionChangeApiResponse>(
        hub,
        userA.accessToken,
        'PUT',
        `/api/v1/conversations/${encodeURIComponent(msg.conversationId)}/messages/${encodeURIComponent(msg.id)}/reactions/rocket`
      );
      expect(reactRes.status, JSON.stringify(reactRes.body)).toBe(200);
      expect(reactRes.body.changed).toBe(true);

      // Restore B's connectivity; SSE reconnects and chat-thread refreshes history.
      await ctxB.context.setOffline(false);
      await ctxB.page.evaluate(() => {
        window.dispatchEvent(new Event('online'));
      });
      await waitForOpenSSE(ctxB.page, chatSubject);

      const rocketB = msgB.locator('.reaction-chip[data-emoji="🚀"]');
      await expect(rocketB).toBeVisible({ timeout: 20_000 });
      await expect(rocketB.locator('.reaction-count')).toHaveText('1');
      await expect(rocketB).toHaveAttribute('aria-pressed', 'false');
      await assertNoPageReload(ctxB.page, bootB);
    } finally {
      await ctxB.context.close();
    }
  });

  test('scenario 4: soft-deleting a reacted message clears chips live and limits menu to Copy link (#6566)', async ({
    browser,
  }) => {
    const topicId = await createProjectTopic(hub, projectId, 'reactions-soft-delete');
    const msg = await sendUserTopicMessage(
      hub,
      userA.accessToken,
      topicId,
      'Message that will be soft-deleted'
    );
    const routePath = `/chat/space/${projectId}/thread/${topicId}`;
    const chatSubject = `project.${projectId}.chat.>`;

    const ctxA = await openUserContext(browser, hub, userA);
    const ctxB = await openUserContext(browser, hub, userB);
    try {
      const bootA = await openChatAndAwaitSSE(ctxA.page, routePath, chatSubject);
      const bootB = await openChatAndAwaitSSE(ctxB.page, routePath, chatSubject);

      const msgA = ctxA.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      const msgB = ctxB.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      await expect(msgA).toBeVisible({ timeout: 15_000 });
      await expect(msgB).toBeVisible({ timeout: 15_000 });

      // A reacts with ❤️ and both users see the chip.
      const reactRes = await hubApi<ReactionChangeApiResponse>(
        hub,
        userA.accessToken,
        'PUT',
        `/api/v1/conversations/${encodeURIComponent(msg.conversationId)}/messages/${encodeURIComponent(msg.id)}/reactions/heart`
      );
      expect(reactRes.status, JSON.stringify(reactRes.body)).toBe(200);

      await expect(msgA.locator('.reaction-chip[data-emoji="❤️"]')).toBeVisible({
        timeout: 15_000,
      });
      await expect(msgB.locator('.reaction-chip[data-emoji="❤️"]')).toBeVisible({
        timeout: 15_000,
      });

      // Soft-delete the message as A.
      const delRes = await hubApi(
        hub,
        userA.accessToken,
        'DELETE',
        `/api/v1/chat/conversations/${encodeURIComponent(topicId)}/messages/${encodeURIComponent(msg.id)}`
      );
      expect(delRes.status, JSON.stringify(delRes.body)).toBeLessThan(300);

      // Chips disappear live for both users without reload.
      await expect(msgA.locator('.reaction-chip')).toHaveCount(0, { timeout: 15_000 });
      await expect(msgB.locator('.reaction-chip')).toHaveCount(0, { timeout: 15_000 });
      await assertNoPageReload(ctxA.page, bootA);
      await assertNoPageReload(ctxB.page, bootB);

      // Opening the deleted message's menu shows only "Copy link to msg" (#6566).
      await msgA.hover();
      await msgA.locator('.msg-actions').click();
      const menuItems = ctxA.page.locator(
        'scion-chat-thread .context-menu[role="menu"] [role="menuitem"], scion-chat-thread .context-menu[role="menu"] [role="menuitemcheckbox"]'
      );
      await expect(menuItems).toHaveCount(1, { timeout: 10_000 });
      await expect(menuItems.first()).toContainText('Copy link');
    } finally {
      await ctxA.context.close();
      await ctxB.context.close();
    }
  });

  test('scenario 5: read-only member sees disabled chips, no add button, and PUT returns 403', async ({
    browser,
  }) => {
    const topicId = await createProjectTopic(hub, projectId, 'reactions-readonly');
    const msg = await sendUserTopicMessage(
      hub,
      userA.accessToken,
      topicId,
      'Visible to read-only project viewers'
    );
    const reactRes = await hubApi<ReactionChangeApiResponse>(
      hub,
      userA.accessToken,
      'PUT',
      `/api/v1/conversations/${encodeURIComponent(msg.conversationId)}/messages/${encodeURIComponent(msg.id)}/reactions/eyes`
    );
    expect(reactRes.status, JSON.stringify(reactRes.body)).toBe(200);

    const routePath = `/chat/space/${projectId}/thread/${topicId}`;
    const chatSubject = `project.${projectId}.chat.>`;

    const ctxRO = await openUserContext(browser, hub, userReadOnly);
    try {
      await openChatAndAwaitSSE(ctxRO.page, routePath, chatSubject);
      const msgRO = ctxRO.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      await expect(msgRO).toBeVisible({ timeout: 15_000 });

      const eyesChip = msgRO.locator('.reaction-chip[data-emoji="👀"]');
      await expect(eyesChip).toBeVisible({ timeout: 15_000 });
      await expect(eyesChip).toBeDisabled();
      await expect(msgRO.locator('.msg-react-btn')).toHaveCount(0);
      await expect(msgRO.locator('.reaction-add-chip')).toHaveCount(0);

      // Direct API PUT as the read-only member returns 403 read_only.
      const putRes = await hubApi<{
        error?: { code?: string; details?: { reason?: string } };
      }>(
        hub,
        userReadOnly.accessToken,
        'PUT',
        `/api/v1/conversations/${encodeURIComponent(msg.conversationId)}/messages/${encodeURIComponent(msg.id)}/reactions/%2B1`
      );
      expect(putRes.status, JSON.stringify(putRes.body)).toBe(403);
      expect(putRes.body.error?.code, JSON.stringify(putRes.body)).toBe('chat_post_denied');
      expect(putRes.body.error?.details?.reason, JSON.stringify(putRes.body)).toBe('read_only');
    } finally {
      await ctxRO.context.close();
    }
  });

  test('scenario 6: mobile viewport action sheet quick-react row works live', async ({
    browser,
  }) => {
    const topicId = await createProjectTopic(hub, projectId, 'reactions-mobile-sheet');
    const msg = await sendUserTopicMessage(
      hub,
      userB.accessToken,
      topicId,
      'Mobile quick-react target message'
    );
    const routePath = `/chat/space/${projectId}/thread/${topicId}`;
    const chatSubject = `project.${projectId}.chat.>`;

    const ctxMobile = await openUserContext(browser, hub, userA, {
      viewport: { width: 390, height: 844 },
      hasTouch: true,
    });
    const ctxDesktopB = await openUserContext(browser, hub, userB);
    try {
      await openChatAndAwaitSSE(ctxMobile.page, routePath, chatSubject);
      const bootB = await openChatAndAwaitSSE(ctxDesktopB.page, routePath, chatSubject);

      const msgMobile = ctxMobile.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      const msgB = ctxDesktopB.page.locator(`scion-chat-message[id="msg-${msg.id}"]`);
      await expect(msgMobile).toBeVisible({ timeout: 15_000 });
      await expect(msgB).toBeVisible({ timeout: 15_000 });

      await msgMobile.locator('.msg-actions').click();
      const sheet = ctxMobile.page.locator('scion-chat-thread scion-action-sheet[open]');
      const quickBar = sheet.locator('.quick-reactions[role="group"]');
      await expect(quickBar).toBeVisible({ timeout: 10_000 });
      await expect(quickBar.locator('.quick-react-btn')).toHaveCount(12);

      await quickBar.locator('.quick-react-btn[data-emoji="🚀"]').click();
      await expect(quickBar).toHaveCount(0, { timeout: 10_000 });

      const rocketMobile = msgMobile.locator('.reaction-chip[data-emoji="🚀"]');
      const rocketB = msgB.locator('.reaction-chip[data-emoji="🚀"]');
      await expect(rocketMobile).toBeVisible({ timeout: 15_000 });
      await expect(rocketMobile.locator('.reaction-count')).toHaveText('1');
      await expect(rocketMobile).toHaveAttribute('aria-pressed', 'true');

      await expect(rocketB).toBeVisible({ timeout: 15_000 });
      await expect(rocketB.locator('.reaction-count')).toHaveText('1');
      await expect(rocketB).toHaveAttribute('aria-pressed', 'false');
      await assertNoPageReload(ctxDesktopB.page, bootB);
    } finally {
      await ctxMobile.context.close();
      await ctxDesktopB.context.close();
    }
  });

  test('scenario 7: agent push on add and remove reaches sender and @-mentioned agent only', async () => {
    const topicName = 'reactions-agent-push';
    const topicId = await createProjectTopic(hub, projectId, topicName);

    // agentSender posts a message; agentBystander posts an unrelated message in the same topic.
    const senderMsg = await agentSender.sendMessage({
      conversationRef: `#${topicName}`,
      msg: 'Proposal ready for review.',
    });
    expect(senderMsg.conversation_id).toMatch(/^[0-9a-f-]{36}$/);
    const convId = senderMsg.conversation_id!;

    await agentBystander.sendMessage({
      conversationRef: `#${topicName}`,
      msg: 'Bystander status check-in.',
    });

    // Human A posts a message @-mentioning agentMentioned (not agentBystander).
    const mentionMsg = await sendUserTopicMessage(
      hub,
      userA.accessToken,
      topicId,
      `@${agentMentioned.slug} please review this PR.`
    );

    // 1. Human A reacts 👍 to agentSender's message -> pushes to agentSender only.
    const addSenderRes = await hubApi<ReactionChangeApiResponse>(
      hub,
      userA.accessToken,
      'PUT',
      `/api/v1/conversations/${encodeURIComponent(convId)}/messages/${encodeURIComponent(senderMsg.message_id)}/reactions/%2B1`
    );
    expect(addSenderRes.status, JSON.stringify(addSenderRes.body)).toBe(200);
    expect(addSenderRes.body.changed).toBe(true);
    const addPushedAgents = (addSenderRes.body.pushed ?? []).map((p) => p.agent);
    expect(addPushedAgents).toContain(agentSender.slug);
    expect(addPushedAgents).not.toContain(agentBystander.slug);
    expect(addPushedAgents).not.toContain(agentMentioned.slug);

    const noticesAfterAdd = queryReactionNoticeRows(hub, senderMsg.message_id);
    expect(noticesAfterAdd).toHaveLength(1);
    expect(noticesAfterAdd[0]).toMatchObject({
      recipientId: agentSender.id,
      targetMessageId: senderMsg.message_id,
      emoji: '👍',
      op: 'add',
      actorKind: 'user',
      actorId: userA.user.id,
    });

    // 2. Human A removes 👍 from agentSender's message -> removal also pushes to agentSender only.
    const removeSenderRes = await hubApi<ReactionChangeApiResponse>(
      hub,
      userA.accessToken,
      'DELETE',
      `/api/v1/conversations/${encodeURIComponent(convId)}/messages/${encodeURIComponent(senderMsg.message_id)}/reactions/%2B1`
    );
    expect(removeSenderRes.status, JSON.stringify(removeSenderRes.body)).toBe(200);
    expect(removeSenderRes.body.changed).toBe(true);
    const removePushedAgents = (removeSenderRes.body.pushed ?? []).map((p) => p.agent);
    expect(removePushedAgents).toContain(agentSender.slug);
    expect(removePushedAgents).not.toContain(agentBystander.slug);

    const noticesAfterRemove = queryReactionNoticeRows(hub, senderMsg.message_id);
    expect(noticesAfterRemove).toHaveLength(2);
    expect(noticesAfterRemove[1]).toMatchObject({
      recipientId: agentSender.id,
      targetMessageId: senderMsg.message_id,
      emoji: '👍',
      op: 'remove',
      actorKind: 'user',
      actorId: userA.user.id,
    });
    expect(noticesAfterRemove.filter((n) => n.recipientId === agentBystander.id)).toHaveLength(0);

    // 3. Human A reacts ✅ to the message that @-mentioned agentMentioned -> pushes to agentMentioned only.
    const addMentionRes = await hubApi<ReactionChangeApiResponse>(
      hub,
      userA.accessToken,
      'PUT',
      `/api/v1/conversations/${encodeURIComponent(mentionMsg.conversationId)}/messages/${encodeURIComponent(mentionMsg.id)}/reactions/white_check_mark`
    );
    expect(addMentionRes.status, JSON.stringify(addMentionRes.body)).toBe(200);
    const mentionPushedAgents = (addMentionRes.body.pushed ?? []).map((p) => p.agent);
    expect(mentionPushedAgents).toContain(agentMentioned.slug);
    expect(mentionPushedAgents).not.toContain(agentBystander.slug);
    expect(mentionPushedAgents).not.toContain(agentSender.slug);

    const mentionNotices = queryReactionNoticeRows(hub, mentionMsg.id);
    expect(mentionNotices).toHaveLength(1);
    expect(mentionNotices[0]).toMatchObject({
      recipientId: agentMentioned.id,
      targetMessageId: mentionMsg.id,
      emoji: '✅',
      op: 'add',
    });
    expect(mentionNotices.filter((n) => n.recipientId === agentBystander.id)).toHaveLength(0);

    // 4. Canonical conversation list includes TypeReaction history rows and excludes TypeReactionNotice rows.
    const convMsgsRes = await agentSender.request<{
      messages?: CanonicalMessageItem[];
      items?: CanonicalMessageItem[];
    }>(`/api/v1/conversations/${encodeURIComponent(convId)}/messages?limit=50`);
    expect(convMsgsRes.status, convMsgsRes.text).toBe(200);
    const items = convMsgsRes.body.messages ?? convMsgsRes.body.items ?? [];
    expect(items.some((m) => m.type === 'reaction-notice')).toBe(false);
    const reactionRows = items.filter((m) => m.type === 'reaction');
    expect(reactionRows.length).toBeGreaterThanOrEqual(3);
    expect(
      reactionRows.some(
        (m) =>
          m.reactionEvent?.targetMessageId === senderMsg.message_id &&
          m.reactionEvent.op === 'add' &&
          m.reactionEvent.emoji === '👍'
      )
    ).toBe(true);
    expect(
      reactionRows.some(
        (m) =>
          m.reactionEvent?.targetMessageId === senderMsg.message_id &&
          m.reactionEvent.op === 'remove' &&
          m.reactionEvent.emoji === '👍'
      )
    ).toBe(true);
  });

  test('scenario 8: reaction rows never render as bubbles and unread state is unchanged', async ({
    browser,
  }) => {
    const topic1Id = await createProjectTopic(hub, projectId, 'reactions-unread-target');
    const topic2Id = await createProjectTopic(hub, projectId, 'reactions-unread-other');
    const msg = await sendUserTopicMessage(
      hub,
      userA.accessToken,
      topic1Id,
      'Only real bubble in this thread'
    );
    await sendUserTopicMessage(hub, userA.accessToken, topic2Id, 'Other topic anchor');

    const ctxB = await openUserContext(browser, hub, userB);
    try {
      const chatSubject = `project.${projectId}.chat.>`;
      // B visits topic1 and waits until the hub marks topic1 read, then moves to topic2.
      await openChatAndAwaitSSE(
        ctxB.page,
        `/chat/space/${projectId}/thread/${topic1Id}`,
        chatSubject
      );
      await expect(ctxB.page.locator(`scion-chat-message[id="msg-${msg.id}"]`)).toBeVisible({
        timeout: 15_000,
      });

      const getTopic1Summary = async (): Promise<TopicSummary> => {
        const res = await hubApi<{ threads: TopicSummary[] }>(
          hub,
          userB.accessToken,
          'GET',
          `/api/v1/chat/spaces/${encodeURIComponent(projectId)}/threads`
        );
        expect(res.status, JSON.stringify(res.body)).toBe(200);
        const list = res.body.threads;
        const found = list.find((t) => t.id === topic1Id);
        expect(found, `topic ${topic1Id} must be in threads list`).toBeTruthy();
        return found!;
      };

      await expect
        .poll(
          async () => {
            const s = await getTopic1Summary();
            return s.hasUnread;
          },
          { timeout: 15_000, message: 'Expected topic1 to be marked read for user B' }
        )
        .toBe(false);

      await openChatAndAwaitSSE(
        ctxB.page,
        `/chat/space/${projectId}/thread/${topic2Id}`,
        chatSubject
      );

      const before = await getTopic1Summary();
      expect(before.hasUnread).toBe(false);
      expect(before.lastActivityAt).toBeTruthy();
      expect(before.lastMessageId).toBe(msg.id);

      // A adds and removes multiple reactions on topic1's message.
      for (const emoji of ['+1', 'tada', 'rocket']) {
        const putRes = await hubApi(
          hub,
          userA.accessToken,
          'PUT',
          `/api/v1/conversations/${encodeURIComponent(msg.conversationId)}/messages/${encodeURIComponent(msg.id)}/reactions/${encodeURIComponent(emoji)}`
        );
        expect(putRes.status, JSON.stringify(putRes.body)).toBe(200);
      }
      const delRes = await hubApi(
        hub,
        userA.accessToken,
        'DELETE',
        `/api/v1/conversations/${encodeURIComponent(msg.conversationId)}/messages/${encodeURIComponent(msg.id)}/reactions/tada`
      );
      expect(delRes.status, JSON.stringify(delRes.body)).toBe(200);

      // hasUnread, lastActivityAt, and lastMessageId for topic1 are unchanged for B.
      const after = await getTopic1Summary();
      expect(after.hasUnread).toBe(false);
      expect(after.lastActivityAt).toBe(before.lastActivityAt);
      expect(after.lastMessageId).toBe(before.lastMessageId);

      // Navigating back to topic1 renders only the 1 real chat message bubble (never reaction rows).
      await openChatAndAwaitSSE(
        ctxB.page,
        `/chat/space/${projectId}/thread/${topic1Id}`,
        chatSubject
      );
      const renderedMessages = ctxB.page.locator('scion-chat-message');
      await expect(renderedMessages).toHaveCount(1, { timeout: 15_000 });
      await expect(renderedMessages.first()).toHaveAttribute('id', `msg-${msg.id}`);
      await expect(
        renderedMessages.first().locator('.reaction-chip[data-emoji="👍"]')
      ).toBeVisible();
      await expect(
        renderedMessages.first().locator('.reaction-chip[data-emoji="🚀"]')
      ).toBeVisible();
      await expect(renderedMessages.first().locator('.reaction-chip[data-emoji="🎉"]')).toHaveCount(
        0
      );
    } finally {
      await ctxB.context.close();
    }
  });
});
