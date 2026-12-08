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
 * Reactions completeness, keyboard navigation, mobile quick-react sheet,
 * deleted-message menu filtering (#6566), and axe accessibility checks across
 * desktop and mobile viewports in light and dark themes.
 */

import { test, expect, type Page, type TestInfo } from '@playwright/test';
import { AxeBuilder } from '@axe-core/playwright';
import { openChatRail, openGeneralThread } from './fixture.js';
import { GENERAL_THREAD_ID, HUMAN_MEMBER_ID, PROJECT_A } from './mock-api.js';

const DESKTOP = 'desktop-1440';
const CONV_UUID = 'conv-reactions-a11y-1';

interface MockReactionsOptions {
  readOnly?: boolean;
}

async function setupReactionThreadMocks(
  page: Page,
  opts: MockReactionsOptions = {}
): Promise<{ reactionCalls: Array<{ method: string; url: string }> }> {
  const reactionCalls: Array<{ method: string; url: string }> = [];

  await openChatRail(page, async (p) => {
    await p.addInitScript(() => {
      const win = window as unknown as { __SCION_FEATURES__?: Record<string, boolean> };
      win.__SCION_FEATURES__ = {
        ...(win.__SCION_FEATURES__ ?? {}),
        'web.native_chat': true,
        'web.chat_reactions': true,
      };
    });

    await p.route(/\/api\/v1\/chat\/conversations\/([^/?]+)\/messages/, (route) => {
      const capabilities = opts.readOnly
        ? { actions: ['read'], reason: 'read_only' }
        : { actions: ['read', 'post', 'react'] };
      const messages = [
        {
          id: 'msg-live-1',
          conversationId: CONV_UUID,
          projectId: PROJECT_A.id,
          sender: 'user:ada@example.com',
          senderId: HUMAN_MEMBER_ID,
          recipient: 'thread',
          recipientId: GENERAL_THREAD_ID,
          msg: 'Please review this deployment plan.',
          type: 'chat',
          agentId: '',
          threadId: GENERAL_THREAD_ID,
          createdAt: '2026-09-01T00:00:00Z',
          reactions: {
            rev: 1,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 2,
                mine: true,
                actors: [
                  {
                    kind: 'user',
                    id: HUMAN_MEMBER_ID,
                    name: 'Ada Lovelace',
                    reactedAt: '2026-09-01T00:00:10Z',
                  },
                  {
                    kind: 'user',
                    id: 'user-grace',
                    name: 'Grace Hopper',
                    reactedAt: '2026-09-01T00:00:20Z',
                  },
                ],
              },
              {
                emoji: '🚀',
                name: 'rocket',
                count: 1,
                mine: false,
                actors: [
                  {
                    kind: 'user',
                    id: 'user-grace',
                    name: 'Grace Hopper',
                    reactedAt: '2026-09-01T00:00:25Z',
                  },
                ],
              },
            ],
          },
        },
        {
          id: 'msg-deleted-1',
          conversationId: CONV_UUID,
          projectId: PROJECT_A.id,
          sender: 'user:ada@example.com',
          senderId: HUMAN_MEMBER_ID,
          recipient: 'thread',
          recipientId: GENERAL_THREAD_ID,
          msg: 'Removed message body',
          type: 'chat',
          agentId: '',
          threadId: GENERAL_THREAD_ID,
          createdAt: '2026-09-01T00:01:00Z',
        },
        {
          id: 'msg-own-1',
          conversationId: CONV_UUID,
          projectId: PROJECT_A.id,
          sender: 'user:fixture@example.test',
          senderId: 'fixture-user',
          recipient: 'thread',
          recipientId: GENERAL_THREAD_ID,
          msg: 'Own human message verifying no inline react button.',
          type: 'chat',
          agentId: '',
          threadId: GENERAL_THREAD_ID,
          createdAt: '2026-09-01T00:02:00Z',
        },
      ];
      void route.fulfill({
        json: {
          _capabilities: capabilities,
          items: messages,
          messages,
          messageExtensions: {
            'msg-deleted-1': {
              messageId: 'msg-deleted-1',
              deletedAt: '2026-09-01T00:02:00Z',
            },
          },
        },
      });
    });

    await p.route(
      /\/api\/v1\/conversations\/[^/]+\/messages\/[^/]+\/reactions\/[^/?]+/,
      (route) => {
        const method = route.request().method();
        const url = route.request().url();
        reactionCalls.push({ method, url });
        const emoji = decodeURIComponent(url.split('/reactions/')[1] ?? '👍');
        const adding = method === 'PUT';
        void route.fulfill({
          json: {
            changed: true,
            reactions: {
              rev: 1 + reactionCalls.length,
              items: adding
                ? [
                    {
                      emoji: '👍',
                      name: '+1',
                      count: 2,
                      mine: true,
                      actors: [
                        {
                          kind: 'user',
                          id: HUMAN_MEMBER_ID,
                          name: 'Ada Lovelace',
                          reactedAt: '2026-09-01T00:00:10Z',
                        },
                        {
                          kind: 'user',
                          id: 'user-grace',
                          name: 'Grace Hopper',
                          reactedAt: '2026-09-01T00:00:20Z',
                        },
                      ],
                    },
                    ...(emoji !== '👍'
                      ? [
                          {
                            emoji,
                            name: 'reacted',
                            count: 1,
                            mine: true,
                            actors: [
                              {
                                kind: 'user',
                                id: HUMAN_MEMBER_ID,
                                name: 'Ada Lovelace',
                                reactedAt: '2026-09-01T00:03:00Z',
                              },
                            ],
                          },
                        ]
                      : []),
                  ]
                : [
                    {
                      emoji: '👍',
                      name: '+1',
                      count: 1,
                      mine: false,
                      actors: [
                        {
                          kind: 'user',
                          id: 'user-grace',
                          name: 'Grace Hopper',
                          reactedAt: '2026-09-01T00:00:20Z',
                        },
                      ],
                    },
                  ],
            },
          },
        });
      }
    );
  });

  if (page.viewportSize()!.width <= 768) {
    await openGeneralThread(page);
  }
  await expect(page.locator('scion-chat-message').first()).toBeVisible({ timeout: 15_000 });
  return { reactionCalls };
}

/**
 * Known pre-existing `color-contrast` nodes inside `scion-page-chat` that
 * predate chat reactions (deleted-message placeholder text, composer "no agent"
 * hint, and the active space-rail item). Baselined narrowly by rule id and
 * shadow-DOM target so any contrast regression on reaction chips, picker,
 * quick-react bar, or action sheet still fails the scan.
 */
function isPreexistingContrastNode(target: readonly unknown[]): boolean {
  const selectors = target.flat(Infinity).map(String);
  const has = (substr: string): boolean => selectors.some((s) => s.includes(substr));
  if (has('scion-chat-thread') && has('.deleted-message')) return true;
  if (has('scion-chat-composer') && has('.hint')) return true;
  if (has('scion-chat-space-rail') && has('.active')) return true;
  return false;
}

/**
 * Extract failing numeric contrast checks from axe's `results.incomplete`
 * (for example single-character `.reaction-count` spans that axe reports under
 * `shortTextContent` rather than `violations`). Skips entries without a numeric
 * `contrastRatio` (such as `bgOverlap` or `nonBmp`) and applies the same narrow
 * pre-existing baseline.
 */
function findIncompleteContrastFailures(
  incomplete: ReadonlyArray<{
    id: string;
    nodes: ReadonlyArray<{
      target: readonly unknown[];
      any?: ReadonlyArray<{
        data?: {
          contrastRatio?: number;
          expectedContrastRatio?: string | number;
          fgColor?: string;
          bgColor?: string;
        } | null;
      }>;
    }>;
  }>
): string[] {
  const failures: string[] = [];
  for (const rule of incomplete) {
    if (rule.id !== 'color-contrast') continue;
    for (const node of rule.nodes) {
      if (isPreexistingContrastNode(node.target)) continue;
      for (const check of node.any ?? []) {
        const data = check.data;
        if (!data || typeof data.contrastRatio !== 'number' || data.contrastRatio <= 0) continue;
        const expected =
          typeof data.expectedContrastRatio === 'number'
            ? data.expectedContrastRatio
            : parseFloat(data.expectedContrastRatio ?? '');
        if (!Number.isFinite(expected) || data.contrastRatio >= expected) continue;
        failures.push(
          `[incomplete color-contrast] ${JSON.stringify(node.target)}: ${data.contrastRatio}:1 < ${expected}:1 (fg ${data.fgColor ?? '?'} on bg ${data.bgColor ?? '?'})`
        );
      }
    }
  }
  return failures;
}

async function assertNoSeriousAxeViolations(page: Page, contextLabel: string): Promise<void> {
  // Use a single light-DOM selector; axe-core pierces open shadow roots
  // automatically (passing a multi-element string array to `include()` is
  // interpreted as an iframe path and silently analyzes 0 nodes).
  const results = await new AxeBuilder({ page })
    .withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa'])
    .include('scion-page-chat')
    .analyze();

  // Guard against a vacuous scan that analyzes zero nodes.
  const passedNodes = results.passes.reduce((sum, p) => sum + p.nodes.length, 0);
  expect(results.passes.length, `axe rule passes (${contextLabel})`).toBeGreaterThan(0);
  expect(passedNodes, `axe analyzed nodes (${contextLabel})`).toBeGreaterThan(0);

  const unexpected = results.violations
    .filter((v) => v.impact === 'serious' || v.impact === 'critical')
    .map((v) => ({
      ...v,
      nodes:
        v.id === 'color-contrast'
          ? v.nodes.filter((n) => !isPreexistingContrastNode(n.target))
          : v.nodes,
    }))
    .filter((v) => v.nodes.length > 0);

  if (unexpected.length > 0) {
    const summary = unexpected
      .map(
        (v) =>
          `[${v.impact}] ${v.id}: ${v.description} (${v.nodes.length} instance(s)) — ${JSON.stringify(v.nodes[0]?.target)} — ${v.nodes[0]?.failureSummary ?? ''}`
      )
      .join('\n');
    expect(unexpected, `Axe violations (${contextLabel}):\n${summary}`).toHaveLength(0);
  }

  const incompleteContrast = findIncompleteContrastFailures(results.incomplete);
  if (incompleteContrast.length > 0) {
    expect(
      incompleteContrast,
      `Axe incomplete color-contrast failures (${contextLabel}):\n${incompleteContrast.join('\n')}`
    ).toHaveLength(0);
  }
}

async function enableDarkTheme(page: Page): Promise<void> {
  await page.evaluate(() => {
    document.documentElement.classList.add('sl-theme-dark');
    document.documentElement.setAttribute('data-theme', 'dark');
  });
  await page.waitForTimeout(150);
}

test('desktop: keyboard picker navigation, chip toggle, and axe clean (light & dark)', async ({
  page,
}, testInfo: TestInfo) => {
  test.skip(testInfo.project.name !== DESKTOP, 'desktop-only keyboard & picker flow');

  const { reactionCalls } = await setupReactionThreadMocks(page);

  const liveMsg = page.locator('scion-chat-message').first();
  const thumbChip = liveMsg.locator('.reaction-chip[data-emoji="👍"]');
  await expect(thumbChip).toBeVisible();
  await expect(thumbChip).toHaveAttribute('aria-pressed', 'true');
  await expect(thumbChip).toHaveAttribute('aria-label', '👍 2 reactions, including you');
  await expect(thumbChip).toHaveAttribute('title', 'Ada Lovelace, Grace Hopper');

  // Keyboard toggle on chip via Enter dispatches DELETE.
  await thumbChip.focus();
  await page.keyboard.press('Enter');
  await expect.poll(() => reactionCalls.length).toBe(1);
  expect(reactionCalls[0].method).toBe('DELETE');
  await expect(thumbChip).toHaveAttribute('aria-pressed', 'false');

  // Left-aligned/agent bubbles omit the inline toolbar react button (ptone/scion#10932)
  // and open the chip picker via the trailing add-chip (and the 4x3 grid in the desktop
  // context menu).
  await expect(liveMsg.locator('.msg-react-btn')).toHaveCount(0);
  const trigger = liveMsg.locator('.reaction-add-chip');
  await expect(trigger).toHaveAttribute('aria-haspopup', 'grid');
  await expect(trigger).toHaveAttribute('aria-expanded', 'false');
  await trigger.focus();
  await page.keyboard.press('Enter');

  const picker = liveMsg.locator('.reaction-picker[role="grid"]');
  await expect(picker).toBeVisible();
  await expect(trigger).toHaveAttribute('aria-expanded', 'true');

  // Axe check with reaction chips and picker grid open (light theme).
  await assertNoSeriousAxeViolations(page, 'desktop light with picker open');

  // Dark theme axe check with picker open.
  await enableDarkTheme(page);
  await assertNoSeriousAxeViolations(page, 'desktop dark with picker open');

  // Arrow navigation + Escape closes and returns focus to trigger.
  await page.keyboard.press('ArrowRight');
  await page.keyboard.press('ArrowDown');
  await page.keyboard.press('Escape');
  await expect(picker).toHaveCount(0);
  await expect(trigger).toHaveAttribute('aria-expanded', 'false');
  await expect(trigger).toBeFocused();

  // Re-open, arrow to 👎, and press Space to select; focus returns to trigger.
  await page.keyboard.press('Enter');
  await expect(picker).toBeVisible();
  await page.keyboard.press('ArrowRight');
  await page.keyboard.press('Space');
  await expect(picker).toHaveCount(0);
  await expect(trigger).toBeFocused();
  await expect.poll(() => reactionCalls.length).toBe(2);
  expect(reactionCalls[1].method).toBe('PUT');

  // Desktop context menu includes the 4x3 quick-reaction grid at the bottom and passes axe.
  await liveMsg.locator('.msg-actions').click();
  const ctxReactions = page.locator('.context-menu .context-menu-reactions');
  await expect(ctxReactions).toBeVisible();
  await expect(ctxReactions.locator('.context-menu-react-btn')).toHaveCount(12);
  await assertNoSeriousAxeViolations(page, 'desktop dark with context menu reactions open');
  await page.keyboard.press('Escape');
  await expect(ctxReactions).toHaveCount(0);

  // Own human bubble also omits the inline react button (ptone/scion#11363) and offers
  // the 4x3 quick-reaction grid in the desktop context menu.
  const ownMsg = page.locator('scion-chat-message[id="msg-msg-own-1"]');
  await expect(ownMsg).toBeVisible();
  await expect(ownMsg.locator('.msg-react-btn')).toHaveCount(0);
  await ownMsg.locator('.msg-actions').click();
  await expect(ctxReactions).toBeVisible();
  await expect(ctxReactions.locator('.context-menu-react-btn')).toHaveCount(12);
  await page.keyboard.press('Escape');
  await expect(ctxReactions).toHaveCount(0);
});

test('desktop: read-only member sees disabled chips and passes axe', async ({
  page,
}, testInfo: TestInfo) => {
  test.skip(testInfo.project.name !== DESKTOP, 'desktop read-only check');

  await setupReactionThreadMocks(page, { readOnly: true });

  const liveMsg = page.locator('scion-chat-message').first();
  const thumbChip = liveMsg.locator('.reaction-chip[data-emoji="👍"]');
  await expect(thumbChip).toBeVisible();
  await expect(thumbChip).toBeDisabled();
  await expect(liveMsg.locator('.msg-react-btn')).toHaveCount(0);
  await expect(liveMsg.locator('.reaction-add-chip')).toHaveCount(0);

  await assertNoSeriousAxeViolations(page, 'desktop read-only');
});

test('mobile: action sheet quick-react row, touch targets, deleted #6566 filter, and axe', async ({
  page,
}, testInfo: TestInfo) => {
  test.skip(testInfo.project.name === DESKTOP, 'mobile-only action sheet flow');

  const { reactionCalls } = await setupReactionThreadMocks(page);

  // Tap the live message's More actions button to open the mobile action sheet.
  const liveMsg = page.locator('scion-chat-message').first();
  const liveMoreBtn = liveMsg.locator('.msg-actions');
  await liveMoreBtn.click();

  const sheet = page.locator('scion-chat-thread scion-action-sheet[open]');
  const quickBar = sheet.locator('.quick-reactions[role="group"]');
  await expect(quickBar).toBeVisible();
  const quickBtns = quickBar.locator('.quick-react-btn');
  await expect(quickBtns).toHaveCount(12);

  // Every quick-react button meets 44px touch target and fits within the viewport width.
  const vw = page.viewportSize()!.width;
  const firstBox = await quickBtns.first().boundingBox();
  const lastBox = await quickBtns.last().boundingBox();
  expect(firstBox!.width).toBeGreaterThanOrEqual(44);
  expect(firstBox!.height).toBeGreaterThanOrEqual(44);
  expect(lastBox!.x + lastBox!.width).toBeLessThanOrEqual(vw + 1);

  // Axe check on the open mobile action sheet (light + dark).
  await assertNoSeriousAxeViolations(page, `mobile ${testInfo.project.name} light sheet`);
  await enableDarkTheme(page);
  await assertNoSeriousAxeViolations(page, `mobile ${testInfo.project.name} dark sheet`);

  // Tapping 🚀 fires PUT and closes the sheet.
  await quickBar.locator('.quick-react-btn[data-emoji="🚀"]').click();
  await expect(quickBar).toHaveCount(0);
  await expect.poll(() => reactionCalls.length).toBe(1);
  expect(reactionCalls[0].method).toBe('PUT');

  // Own human bubble also omits the inline react button on mobile (ptone/scion#11363)
  // and exposes the quick-react bar in the mobile action sheet.
  const ownMsg = page.locator('scion-chat-message[id="msg-msg-own-1"]');
  await expect(ownMsg).toBeVisible();
  await expect(ownMsg.locator('.msg-react-btn')).toHaveCount(0);
  await ownMsg.locator('.msg-actions').click();
  await expect(quickBar).toBeVisible();
  await expect(quickBar.locator('.quick-react-btn')).toHaveCount(12);
  await quickBar.locator('.quick-react-btn[data-emoji="👍"]').click();
  await expect(quickBar).toHaveCount(0);
  await expect.poll(() => reactionCalls.length).toBe(2);
  expect(reactionCalls[1].method).toBe('PUT');

  // Open action sheet on the deleted message: no quick-react bar, only "Copy link to msg" (#6566).
  const deletedMsg = page.locator('scion-chat-message').nth(1);
  await deletedMsg.locator('.msg-actions').click();
  await expect(sheet.locator('dialog[open]')).toBeVisible();
  await expect(sheet.locator('.quick-reactions')).toHaveCount(0);
  const itemIds = await sheet
    .locator('dialog[open] .item')
    .evaluateAll((els) => els.map((el) => el.getAttribute('data-id')));
  expect(itemIds).toEqual(['copy-link']);
});
