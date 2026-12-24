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
 * Voice Mode Scion Inbox card browser acceptance (inbox_read_v1). Provider =
 * simulator only; the Hub, the voice WebSocket and the Inbox summary endpoint
 * are scripted. Set INBOX_EVIDENCE_DIR to also write screenshots (never
 * committed). Seed: 2 decisions, 1 review to address, 1 requested review,
 * 3 unread conversations.
 */

import { AxeBuilder } from '@axe-core/playwright';
import { expect, test, type Page, type Route } from '@playwright/test';
import { mkdirSync } from 'node:fs';
import { resolve } from 'node:path';
import { answerSource, caption, installMockHub, openVoice, type MockHub } from './mock-hub.js';

const SUMMARY = '**/api/v1/users/me/inbox/summary**';
const QUESTION = 'What needs my attention?';
const SPOKEN =
  "Two decisions need you. One review needs your response. You've been asked to review one item. Three unread conversations.";
const CHECKED = '2026-12-22T22:41:00Z';
const LATER = '2026-12-22T22:43:00Z';
const EVIDENCE = process.env.INBOX_EVIDENCE_DIR;

type Cat = Record<string, unknown>;
const cat = (count: number, extra: Cat = {}): Cat => ({
  state: 'ok',
  count,
  capped: false,
  countsTowardTotal: true,
  href: '/profile/inbox?tab=x',
  previews: [],
  ...extra,
});

/** A raw Hub summary body, including fields the card must never keep. */
function rawSummary(o: {
  generatedAt: string;
  decisions?: number;
  toAddress?: number;
  requested?: number;
  chat?: Cat | number;
  decisionsCat?: Cat;
}): Record<string, unknown> {
  const toAddress = o.toAddress ?? 1;
  const requested = o.requested ?? 1;
  const chat = typeof o.chat === 'object' ? o.chat : cat(o.chat ?? 3);
  const decisionCount = o.decisionsCat ? Number(o.decisionsCat.count) : (o.decisions ?? 2);
  const chatCount = Number(chat.state === 'ok' ? chat.count : 0);
  return {
    generatedAt: o.generatedAt,
    total: decisionCount + toAddress + requested + chatCount,
    totalCapped: false,
    categories: {
      decisions: o.decisionsCat ?? cat(o.decisions ?? 2, { nextExpiresAt: '2026-12-23T00:00:00Z' }),
      waiting: cat(0, { agentIds: ['agent-secret-id'] }),
      pending_secrets: cat(0),
      agent_secrets: cat(0),
      agent_executions: cat(0),
      reviews: cat(toAddress + requested, {
        breakdown: { toAddress, toAddressCapped: 0, requested, requestedCapped: 0, drafts: 4 },
      }),
      chat,
    },
  };
}

const wireInbox = (
  groups: { id: string; state?: string; count?: number; capped?: boolean }[],
  extra: Record<string, unknown> = {}
): Record<string, unknown> => ({
  generated_at: CHECKED,
  partial: groups.some((g) => g.state && !['ok', 'not_enabled'].includes(g.state)),
  complete: false,
  total: 0,
  total_capped: false,
  href: '/profile/inbox',
  groups: groups.map((g) => ({
    id: g.id,
    state: g.state ?? 'ok',
    count: g.count ?? 0,
    capped: g.capped ?? false,
  })),
  ...extra,
});

const IDS = [
  'decisions',
  'reviews_to_address',
  'reviews_requested',
  'agent_questions',
  'agent_secrets',
  'pending_secrets',
  'agent_commands',
  'unread_conversations',
];
const groupsWith = (
  over: Record<string, { state?: string; count?: number; capped?: boolean }>
): { id: string; state?: string; count?: number; capped?: boolean }[] =>
  IDS.map((id) => ({ id, ...(over[id] ?? {}) }));

const SEEDED = wireInbox(
  groupsWith({
    decisions: { count: 2 },
    reviews_to_address: { count: 1 },
    reviews_requested: { count: 1 },
    unread_conversations: { count: 3 },
  }),
  { complete: true, total: 7 }
);

function sendInbox(hub: MockHub, inbox: Record<string, unknown>, state = 'verified'): void {
  hub.send(caption('user', QUESTION, 'sp_user'));
  hub.send(
    answerSource(state, {
      answer_kind: 'inbox',
      sources: [{ ref: 'inbox', kind: 'hub', label: 'Scion Inbox', recorded_at: CHECKED }],
      inbox,
    })
  );
  hub.send(caption('assistant', SPOKEN, 'sp_asst'));
}

const card = (page: Page) => page.locator('scion-voice-inbox-card');
const region = (page: Page) => page.getByRole('region', { name: /^Scion Inbox/ });
const refreshBtn = (page: Page) => page.getByRole('button', { name: /Refresh|Refreshing/ });
const live = (page: Page) => card(page).locator('[data-inbox-live]');

async function shot(page: Page, name: string): Promise<void> {
  if (!EVIDENCE) return;
  mkdirSync(EVIDENCE, { recursive: true });
  const project = test.info().project.name;
  if ((await region(page).count()) > 0) {
    await region(page).screenshot({ path: resolve(EVIDENCE, `${project}-${name}-card.png`) });
  }
  await page.screenshot({ path: resolve(EVIDENCE, `${project}-${name}-page.png`) });
}

/** Counts GET requests to the summary endpoint and rejects every other method. */
function trackSummary(page: Page, respond: (route: Route, n: number) => Promise<void> | void) {
  const seen: { method: string; url: string }[] = [];
  void page.route(SUMMARY, async (route) => {
    seen.push({ method: route.request().method(), url: route.request().url() });
    await respond(route, seen.length);
  });
  return seen;
}

async function storageKeys(page: Page): Promise<string[]> {
  return page.evaluate(async () => {
    const keys = [
      ...Object.keys(localStorage).map((k) => `l:${k}`),
      ...Object.keys(sessionStorage).map((k) => `s:${k}`),
    ];
    const dbs = (await indexedDB.databases?.()) ?? [];
    return [...keys, ...dbs.map((d) => `i:${d.name}`)].sort();
  });
}

/** Rows, total, clear state, checked time and live text must always agree. */
async function expectFigures(
  page: Page,
  f: { rows: Record<string, string>; total: string; clear: boolean; checked: string; live?: string }
): Promise<void> {
  for (const [label, value] of Object.entries(f.rows)) {
    await expect(region(page).locator(`dt:text-is("${label}") + dd`)).toHaveText(value);
  }
  await expect(region(page).locator('[data-inbox-total]')).toHaveText(f.total);
  await expect(region(page).locator('[data-inbox-clear]')).toHaveCount(f.clear ? 1 : 0);
  await expect(region(page).locator('time')).toHaveAttribute('datetime', f.checked);
  // One checked time only: no footer under the card.
  await expect(page.locator('[data-answer-as-of]')).toHaveCount(0);
  if (f.live !== undefined) {
    await expect(live(page)).toContainText(f.live);
    if (!f.clear) await expect(live(page)).not.toContainText(/clear|Nothing pending/i);
  }
}

async function setup(page: Page): Promise<MockHub> {
  const hub = await installMockHub(page, {
    subprotocol: 'scion.voice.v1.ext',
    capabilities: ['recall', 'inbox_read_v1'],
  });
  await openVoice(page, hub);
  return hub;
}

test.describe('voice inbox card', () => {
  test('seeded counts, distinct review rows, Open Inbox opens a new tab only on activation', async ({
    page,
    context,
  }) => {
    const hub = await setup(page);
    const before = page.url();
    sendInbox(hub, SEEDED);

    await expect(region(page)).toBeVisible();
    await expect(region(page).getByRole('heading', { level: 3 })).toContainText(
      'Scion Inbox · checked'
    );
    const rows = region(page).locator('dl');
    await expect(rows.locator('dt', { hasText: /^Decisions$/ })).toBeVisible();
    const row = (label: string) => rows.locator(`dt:text-is("${label}") + dd`);
    await expect(row('Decisions')).toHaveText('2');
    await expect(row('Reviews to address')).toHaveText('1');
    await expect(row('Reviews requested from you')).toHaveText('1');
    await expect(row('Unread conversations')).toHaveText('3');
    await expect(region(page).locator('[data-inbox-total]')).toHaveText('7');
    // The turn's spoken answer and caption are the Hub's, untouched by the card.
    await expect(page.getByLabel('Turn captions').getByText(SPOKEN)).toBeVisible();
    await expect(page.getByText('Your Scion Inbox is clear.')).toHaveCount(0);

    const open = region(page).getByRole('link', { name: /Open Inbox/ });
    await expect(open).toHaveAttribute('href', '/profile/inbox');
    await expect(open).toHaveAttribute('target', '_blank');
    await expect(open).toHaveAttribute('rel', /noopener/);
    // No automatic navigation, no popup, no extra tab.
    expect(page.url()).toBe(before);
    expect(context.pages()).toHaveLength(1);
    await shot(page, '01-seeded');
  });

  test('independent zero swaps never read as unchecked, and clear needs a complete read', async ({
    page,
  }) => {
    const hub = await setup(page);
    sendInbox(hub, wireInbox(groupsWith({}), { complete: true }));
    await expect(region(page).locator('[data-inbox-clear]')).toHaveText(
      'Your Scion Inbox is clear.'
    );
    await expect(region(page).locator('dt:text-is("Decisions") + dd')).toHaveText('0');
    await shot(page, '02-clear');
  });

  test('partial read: failed category is a gap, never zero, never clear', async ({ page }) => {
    const hub = await setup(page);
    sendInbox(hub, wireInbox(groupsWith({ unread_conversations: { state: 'timed_out' } })));
    await expect(region(page).locator('[data-inbox-partial]')).toHaveText('Partial');
    await expect(region(page).locator('dt:text-is("Unread conversations") + dd')).toHaveText(
      "Couldn't check"
    );
    await expect(region(page).locator('[data-inbox-clear]')).toHaveCount(0);
    await expect(region(page).getByText('Total (checked sources)')).toBeVisible();
    await shot(page, '03-partial');
  });

  test('capped counts are qualified for sight and screen readers', async ({ page }) => {
    const hub = await setup(page);
    sendInbox(
      hub,
      wireInbox(groupsWith({ decisions: { count: 200, capped: true } }), {
        total: 200,
        total_capped: true,
        complete: true,
      })
    );
    await expect(region(page).locator('dt:text-is("Decisions") + dd')).toContainText('200+');
    await expect(region(page).locator('dt:text-is("Decisions") + dd .sr-only')).toHaveText(
      'at least 200'
    );
    await expect(region(page).locator('[data-inbox-total]')).toContainText('at least 200');
    await shot(page, '04-capped');
  });

  test('disabled groups are card-only and labelled Not enabled', async ({ page }) => {
    const hub = await setup(page);
    sendInbox(
      hub,
      wireInbox(groupsWith({ unread_conversations: { state: 'not_enabled' } }), { complete: true })
    );
    await expect(region(page).locator('[data-inbox-not-enabled]')).toContainText(
      'Not enabled: Unread conversations'
    );
    await expect(region(page).locator('dt:text-is("Unread conversations")')).toHaveCount(0);
    await shot(page, '05-not-enabled');
  });

  test('refresh: one read-only GET, figures and time replaced, announced once, focus and caption unchanged', async ({
    page,
  }) => {
    const hub = await setup(page);
    const seen = trackSummary(page, (route) =>
      route.fulfill({
        json: rawSummary({ generatedAt: LATER, decisions: 0, toAddress: 0, requested: 0, chat: 5 }),
      })
    );
    sendInbox(hub, SEEDED);
    const receivedBefore = hub.received.length;
    const socketsBefore = hub.sockets.length;
    const keysBefore = await storageKeys(page);

    const btn = refreshBtn(page);
    await btn.focus();
    await btn.press('Enter');

    await expectFigures(page, {
      rows: { Decisions: '0', 'Reviews to address': '0', 'Unread conversations': '5' },
      total: '5',
      clear: false,
      checked: LATER,
      live: '5 unread conversations.',
    });
    await expect(live(page)).toContainText('Scion Inbox refreshed, checked');
    expect(seen).toHaveLength(1);
    expect(seen[0]?.method).toBe('GET');
    expect(new URL(seen[0]?.url ?? '').searchParams.get('previews')).toBe('0');
    // Focus stays on Refresh; the spoken answer and caption are intact.
    await expect(refreshBtn(page)).toBeFocused();
    await expect(page.getByLabel('Turn captions').getByText(SPOKEN)).toBeVisible();
    // Session, microphone and model untouched: no frames, no reconnect, no storage.
    expect(hub.received.length).toBe(receivedBefore);
    expect(hub.sockets.length).toBe(socketsBefore);
    expect(await storageKeys(page)).toEqual(keysBefore);
    await shot(page, '06-refreshed');
  });

  test('failed refresh keeps figures, never advances the time, and says so', async ({ page }) => {
    const hub = await setup(page);
    trackSummary(page, (route) => route.fulfill({ status: 503, json: { error: 'busy' } }));
    sendInbox(hub, SEEDED);
    await refreshBtn(page).click();
    await expect(region(page).locator('[data-inbox-earlier]')).toHaveText('Earlier result');
    await expect(region(page).locator('time')).toHaveAttribute('datetime', CHECKED);
    await expect(region(page).locator('[data-inbox-notice]')).toContainText(
      "Couldn't refresh. Showing the result from"
    );
    await expect(region(page).locator('dt:text-is("Decisions") + dd')).toHaveText('2');
    await expect(live(page)).toContainText("Couldn't refresh");
    await shot(page, '07-refresh-failed');
  });

  test('disconnected refresh still works without reconnecting or touching the mic', async ({
    page,
  }) => {
    const hub = await setup(page);
    trackSummary(page, (route) =>
      route.fulfill({ json: rawSummary({ generatedAt: LATER, decisions: 4 }) })
    );
    sendInbox(hub, SEEDED);
    await expect(region(page)).toBeVisible();
    hub.drop();
    await page.waitForTimeout(300);
    const sockets = hub.sockets.length;
    await refreshBtn(page).click();
    await expectFigures(page, {
      rows: { Decisions: '4', 'Reviews to address': '1', 'Unread conversations': '3' },
      total: '9',
      clear: false,
      checked: LATER,
      live: '4 decisions',
    });
    await page.waitForTimeout(500);
    expect(hub.sockets.length).toBe(sockets);
    await expect(page.getByLabel('Turn captions').getByText(SPOKEN)).toBeVisible();
    await shot(page, '08-disconnected-refresh');
  });

  test('access loss on refresh clears figures at once and moves focus to the card heading', async ({
    page,
  }) => {
    const hub = await setup(page);
    trackSummary(page, (route) => route.fulfill({ status: 404, json: {} }));
    sendInbox(hub, SEEDED);
    await refreshBtn(page).focus();
    await page.keyboard.press('Space');
    await expect(region(page).locator('[data-inbox-unavailable]')).toHaveText(
      "Your Scion Inbox isn't available here."
    );
    await expect(region(page).locator('dl')).toHaveCount(0);
    await expect(region(page).getByRole('link', { name: /Open Inbox/ })).toHaveCount(0);
    await expect(refreshBtn(page)).toHaveCount(0);
    await expect(region(page).getByRole('heading', { level: 3 })).toBeFocused();
    await expect(live(page)).toContainText("isn't available here");
    await shot(page, '09-access-lost');
  });

  for (const status of [401, 403]) {
    test(`a ${status} on refresh clears without leaving the page`, async ({ page }) => {
      const hub = await setup(page);
      const url = page.url();
      trackSummary(page, (route) => route.fulfill({ status, json: {} }));
      sendInbox(hub, SEEDED);
      await refreshBtn(page).click();
      await expect(region(page).locator('[data-inbox-unavailable]')).toBeVisible();
      expect(page.url()).toBe(url);
    });
  }

  test('a late refresh response after the card is withdrawn is discarded', async ({ page }) => {
    const hub = await setup(page);
    let release: () => void = () => undefined;
    const gate = new Promise<void>((r) => (release = r));
    trackSummary(page, async (route) => {
      await gate;
      await route.fulfill({ json: rawSummary({ generatedAt: LATER, decisions: 9 }) });
    });
    sendInbox(hub, SEEDED);
    const btn = refreshBtn(page);
    await btn.click();
    await expect(btn).toHaveAttribute('aria-disabled', 'true');
    await expect(btn).toHaveText('Refreshing…');
    // Pressing again while in flight is inert (stays focusable).
    await btn.click({ force: true });
    // Access is withdrawn for the turn before the response lands.
    hub.send(answerSource('access_changed', { answer_kind: 'inbox' }));
    await expect(region(page)).toHaveCount(0);
    release();
    await page.waitForTimeout(300);
    await expect(region(page)).toHaveCount(0);
    await expect(page.getByText('9', { exact: true })).toHaveCount(0);
  });

  test('old peer without inbox_read_v1: recall answers unchanged, no Inbox UI', async ({
    page,
  }) => {
    const hub = await installMockHub(page, {
      subprotocol: 'scion.voice.v1.ext',
      capabilities: ['recall'],
    });
    await openVoice(page, hub);
    const hello = hub.received.find((m) => m.type === 'session.hello') as {
      capabilities?: string[];
    };
    expect(hello.capabilities).toEqual(expect.arrayContaining(['recall', 'inbox_read_v1']));
    hub.send(caption('user', 'Anything from the designer?', 'sp_u'));
    hub.send(answerSource('verified', { answer_kind: 'recall', sources: [] }));
    await expect(page.locator('[data-answer-state="verified"]')).toBeVisible();
    await expect(card(page)).toHaveCount(0);
    await expect(page.getByRole('link', { name: /Open Inbox/ })).toHaveCount(0);
  });

  test('unavailable_here answers carry no card or counts', async ({ page }) => {
    const hub = await setup(page);
    hub.send(caption('user', QUESTION, 'sp_u'));
    hub.send(answerSource('unavailable', { answer_kind: 'inbox', reason: 'unavailable_here' }));
    await expect(page.locator('[data-answer-state="unavailable"]')).toBeVisible();
    await expect(card(page)).toHaveCount(0);
  });

  test('keyboard order, reduced motion, accessibility and layout', async ({ page }) => {
    await page.emulateMedia({ reducedMotion: 'reduce' });
    const hub = await setup(page);
    let release: () => void = () => undefined;
    const gate = new Promise<void>((r) => (release = r));
    trackSummary(page, async (route) => {
      await gate;
      await route.fulfill({ json: rawSummary({ generatedAt: LATER }) });
    });
    sendInbox(hub, SEEDED);
    await expect(region(page)).toBeVisible();

    const open = region(page).getByRole('link', { name: /Open Inbox/ });
    await open.focus();
    await page.keyboard.press('Tab');
    await expect(refreshBtn(page)).toBeFocused();
    await page.keyboard.press('Enter');
    // Text state, no motion required to read it.
    await expect(refreshBtn(page)).toHaveText('Refreshing…');
    const animated = await card(page).evaluate(
      (el) =>
        el.shadowRoot!.querySelectorAll('.btn, section').length > 0 &&
        [...el.shadowRoot!.querySelectorAll('*')].some(
          (n) => getComputedStyle(n).animationName !== 'none'
        )
    );
    expect(animated).toBe(false);
    release();
    await expect(refreshBtn(page)).toHaveText('Refresh');

    const axe = await new AxeBuilder({ page }).include('scion-page-voice').analyze();
    expect(
      axe.violations.filter((v) => /scion-voice-inbox-card|inbox/i.test(JSON.stringify(v.nodes)))
    ).toEqual([]);

    // Layout: no horizontal scroll and 44px touch targets at every project width.
    const m = await card(page).evaluate((el) => {
      const r = el.getBoundingClientRect();
      const targets = [...el.shadowRoot!.querySelectorAll<HTMLElement>('.btn')].map((b) => {
        const t = b.getBoundingClientRect();
        return { w: t.width, h: t.height };
      });
      return {
        overflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
        right: r.right - document.documentElement.clientWidth,
        targets,
      };
    });
    expect(m.overflow).toBeLessThanOrEqual(0);
    expect(m.right).toBeLessThanOrEqual(0);
    for (const t of m.targets) {
      expect(t.h).toBeGreaterThanOrEqual(44);
      expect(t.w).toBeGreaterThanOrEqual(44);
    }
    await shot(page, '10-keyboard-reduced-motion');
  });

  test('390px phone width: no overflow and full-width controls', async ({ page }, info) => {
    test.skip(info.project.name !== 'narrow-375', 'one explicit 390px pass');
    await page.setViewportSize({ width: 390, height: 844 });
    const hub = await setup(page);
    sendInbox(hub, SEEDED);
    await expect(region(page)).toBeVisible();
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - document.documentElement.clientWidth
    );
    expect(overflow).toBeLessThanOrEqual(0);
    await shot(page, '11-390');
  });
});

test.describe('voice inbox card consistency and copy', () => {
  test('a genuine zero refresh is clear; one non-zero row is never clear', async ({ page }) => {
    const hub = await setup(page);
    let n = 0;
    trackSummary(page, (route) => {
      n++;
      return route.fulfill({
        json:
          n === 1
            ? rawSummary({ generatedAt: LATER, decisions: 0, toAddress: 0, requested: 0, chat: 0 })
            : rawSummary({
                generatedAt: '2026-12-22T22:45:00Z',
                decisions: 0,
                toAddress: 0,
                requested: 0,
                chat: 1,
              }),
      });
    });
    sendInbox(hub, SEEDED);
    await refreshBtn(page).click();
    await expectFigures(page, {
      rows: { Decisions: '0', 'Unread conversations': '0' },
      total: '0',
      clear: true,
      checked: LATER,
      live: 'Nothing pending.',
    });
    await shot(page, '13-genuine-zero');
    await refreshBtn(page).click();
    await expectFigures(page, {
      rows: { Decisions: '0', 'Unread conversations': '1' },
      total: '1',
      clear: false,
      checked: '2026-12-22T22:45:00Z',
      live: '1 unread conversation.',
    });
  });

  test('inconsistent data (total 0 but a non-zero row) is never shown as clear', async ({
    page,
  }) => {
    const hub = await setup(page);
    sendInbox(
      hub,
      wireInbox(groupsWith({ unread_conversations: { count: 5 } }), { complete: true, total: 0 })
    );
    await expect(region(page).locator('dt:text-is("Unread conversations") + dd')).toHaveText('5');
    await expect(region(page).locator('[data-inbox-clear]')).toHaveCount(0);
  });

  test('unavailable and read-failed Inbox answers use reason copy, not the generic source line', async ({
    page,
  }) => {
    const hub = await setup(page);
    hub.send(caption('user', QUESTION, 'sp_u1'));
    hub.send(
      answerSource('unavailable', {
        utterance_id: 'u_a',
        answer_kind: 'inbox',
        reason: 'unavailable_here',
      })
    );
    hub.send(
      answerSource('unavailable', {
        utterance_id: 'u_b',
        answer_kind: 'inbox',
        reason: 'read_failed',
      })
    );
    await expect(
      page.locator('[data-answer-copy]', { hasText: "I can't access your Scion Inbox here." })
    ).toBeVisible();
    await expect(
      page.locator('[data-answer-copy]', { hasText: "I couldn't load your Inbox just now." })
    ).toBeVisible();
    await expect(page.getByText(/No source you can view/)).toHaveCount(0);
    await shot(page, '14-unavailable');
  });

  test('a generic unavailable event is never read as an Inbox answer', async ({ page }) => {
    const hub = await setup(page);
    hub.send(answerSource('unavailable', { reason: 'unavailable_here' }));
    await expect(
      page.locator('[data-answer-copy]', {
        hasText: 'No source you can view is available for this answer.',
      })
    ).toBeVisible();
    await expect(
      page.locator('scion-voice-inbox-card, [data-answer-copy]', { hasText: /Scion Inbox/ })
    ).toHaveCount(0);
  });

  test('access loss keeps the original caption and a single unavailable card', async ({ page }) => {
    const hub = await setup(page);
    trackSummary(page, (route) => route.fulfill({ status: 403, json: {} }));
    sendInbox(hub, SEEDED);
    await refreshBtn(page).click();
    await expect(region(page).locator('[data-inbox-unavailable]')).toBeVisible();
    await expect(page.locator('[data-answer-as-of]')).toHaveCount(0);
    await expect(page.getByLabel('Turn captions').getByText(SPOKEN)).toBeVisible();
    // The withdrawn state survives a re-render of the turn.
    hub.send(caption('user', 'Another question', 'sp_user2'));
    await expect(region(page).locator('[data-inbox-unavailable]')).toBeVisible();
    await expect(region(page).locator('dl')).toHaveCount(0);
  });
});

test.describe('voice inbox card touch', () => {
  test.use({ hasTouch: true });
  test('tap Refresh and Open Inbox', async ({ page }) => {
    const hub = await setup(page);
    trackSummary(page, (route) =>
      route.fulfill({ json: rawSummary({ generatedAt: LATER, decisions: 6 }) })
    );
    sendInbox(hub, SEEDED);
    await refreshBtn(page).tap();
    await expectFigures(page, {
      rows: { Decisions: '6', 'Reviews requested from you': '1', 'Unread conversations': '3' },
      total: '11',
      clear: false,
      checked: LATER,
      live: '6 decisions',
    });
    await shot(page, '12-touch-refreshed');
  });
});
