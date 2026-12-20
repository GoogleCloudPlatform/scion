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
 * The swipe sequence between the rail, conversation and members panels
 * works both as a fast flick and as a slower drag past the distance
 * threshold, and a vertical touch-scroll inside any panel is never
 * mistaken for a horizontal swipe. Mobile-only: swipe and the panel track
 * don't apply on desktop, where all three panels are visible at once.
 */

import { test, expect, type Page } from '@playwright/test';
import { openChatRail, openGeneralThread, currentPanel } from './fixture.js';
import {
  touchSwipe,
  touchScroll,
  assertNoHorizontalOverflow,
  deepActiveElementTagName,
} from './helpers.js';

/** Swipe horizontally across the middle of the viewport. */
async function swipeAcross(
  page: Page,
  dx: number,
  { steps, ms }: { steps: number; ms: number }
): Promise<void> {
  const vp = page.viewportSize();
  const w = vp?.width ?? 375;
  const h = vp?.height ?? 812;
  const x1 = w / 2;
  const y = h / 2;
  await touchSwipe(page, x1, y, x1 + dx, y, steps, ms);
  // The panel-track transform transition must settle before the next step.
  await page.waitForTimeout(400);
}

async function runSequence(
  page: Page,
  { dx, steps, ms }: { dx: number; steps: number; ms: number }
): Promise<void> {
  await openChatRail(page);
  expect(await currentPanel(page)).toBe('left');

  await swipeAcross(page, -dx, { steps, ms }); // rail -> conversation
  expect(await currentPanel(page)).toBe('center');
  await assertNoHorizontalOverflow(page);

  await swipeAcross(page, -dx, { steps, ms }); // conversation -> members
  expect(await currentPanel(page)).toBe('right');
  await assertNoHorizontalOverflow(page);

  await swipeAcross(page, dx, { steps, ms }); // members -> conversation
  expect(await currentPanel(page)).toBe('center');
  await assertNoHorizontalOverflow(page);

  await swipeAcross(page, dx, { steps, ms }); // conversation -> rail
  expect(await currentPanel(page)).toBe('left');
  await assertNoHorizontalOverflow(page);
}

test.describe('the swipe sequence moves between rail, conversation and members', () => {
  test('a fast flick moves one panel per swipe', async ({ page }, testInfo) => {
    test.skip(testInfo.project.name === 'desktop-1440', 'swipe is mobile-only');
    // chat.ts's swipe handler decides "fast" by the real elapsed time
    // between touchstart and touchend (Date.now()), which otherwise makes
    // this test depend on CDP round-trip and renderer latency rather than
    // on the gesture itself. setFixedTime freezes only Date.now()/new
    // Date() — real timers and CSS transitions keep running — so every
    // touchend below computes the same (zero) elapsed time regardless of
    // how long the real gesture actually took under load.
    await page.clock.setFixedTime(Date.now());
    // Short distance, few touchmove steps: fast flicks qualify by speed
    // (now controlled by the frozen clock above), not distance.
    await runSequence(page, { dx: 70, steps: 3, ms: 60 });
  });

  test('a slow drag past the distance threshold also moves one panel per swipe', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name === 'desktop-1440', 'swipe is mobile-only');
    // Long distance, long duration: slow drags qualify by distance alone.
    await runSequence(page, { dx: 150, steps: 8, ms: 700 });
  });
});

test('a vertical touch-scroll inside any panel never changes the active panel', async ({
  page,
}, testInfo) => {
  test.skip(testInfo.project.name === 'desktop-1440', 'the mobile panel track is mobile-only');

  const vp = page.viewportSize();
  const w = vp?.width ?? 375;
  const h = vp?.height ?? 812;

  // The rail: a mostly-vertical drag (the swipe handler's axis lock) must
  // be treated as scrolling the thread list, not as a horizontal swipe.
  await openChatRail(page);
  expect(await currentPanel(page)).toBe('left');
  await touchScroll(page, w / 2, h / 2, 0, -300);
  expect(await currentPanel(page)).toBe('left');
  await touchScroll(page, w / 2, h / 2, 0, 300);
  expect(await currentPanel(page)).toBe('left');

  // The conversation panel: the message list is the long vertical scroller
  // sitting right next to the swipe track, so this is the panel most at
  // risk of a false-positive swipe.
  await openGeneralThread(page);
  expect(await currentPanel(page)).toBe('center');
  await touchScroll(page, w / 2, h / 2, 0, -300);
  expect(await currentPanel(page)).toBe('center');
  await touchScroll(page, w / 2, h / 2, 0, 300);
  expect(await currentPanel(page)).toBe('center');

  // The members panel.
  await page.locator('.mobile-members').click();
  await expect(page.locator('.v2-panels')).toHaveAttribute('data-panel', 'right');
  await page.waitForTimeout(400);
  await touchScroll(page, w / 2, h / 2, 0, -300);
  expect(await currentPanel(page)).toBe('right');
  await touchScroll(page, w / 2, h / 2, 0, 300);
  expect(await currentPanel(page)).toBe('right');
});

test('long-pressing and dragging horizontally inside the composer textarea neither swipes panels nor blurs focus', async ({
  page,
}, testInfo) => {
  test.skip(testInfo.project.name === 'desktop-1440', 'swipe is mobile-only');

  await openChatRail(page);
  await openGeneralThread(page);
  expect(await currentPanel(page)).toBe('center');

  const slTextarea = page.locator('scion-chat-composer sl-textarea').first();
  await slTextarea.evaluate((el) => (el as unknown as HTMLElement).focus());
  await page.keyboard.type(
    'First line of a multi-line message to test dragging the caret horizontally.\nSecond line of draft text.'
  );
  expect(await deepActiveElementTagName(page)).toBe('textarea');

  const nativeTextarea = page.locator('scion-chat-composer sl-textarea textarea').first();
  const touchAction = await nativeTextarea.evaluate((el) => getComputedStyle(el).touchAction);
  expect(touchAction).toBe('auto');

  const box = await nativeTextarea.boundingBox();
  expect(box, 'composer textarea has a layout box').not.toBeNull();
  const rect = box!;
  const y = rect.y + rect.height / 2;

  // 550ms long-press followed by a 200px horizontal drag inside the textarea
  // (leftward, which would swipe to the members panel if not isolated).
  const longPressAndDrag = async (startX: number, endX: number): Promise<void> => {
    const cdp = await page.context().newCDPSession(page);
    try {
      await cdp.send('Input.dispatchTouchEvent', {
        type: 'touchStart',
        touchPoints: [{ x: startX, y }],
      });
      await page.waitForTimeout(550);
      const steps = 15;
      for (let i = 1; i <= steps; i++) {
        await cdp.send('Input.dispatchTouchEvent', {
          type: 'touchMove',
          touchPoints: [{ x: startX + ((endX - startX) * i) / steps, y }],
        });
        await page.waitForTimeout(10);
      }
      await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
    } finally {
      await cdp.detach();
    }
    await page.waitForTimeout(400);
  };

  const leftDragStart = rect.x + Math.max(rect.width - 12, rect.width / 2);
  await longPressAndDrag(leftDragStart, leftDragStart - 200);
  expect(await currentPanel(page), 'horizontal drag inside textarea stays on center panel').toBe(
    'center'
  );
  expect(
    await deepActiveElementTagName(page),
    'horizontal drag inside textarea keeps textarea focused'
  ).toBe('textarea');

  // Normal panel swipes outside the composer still work.
  await swipeAcross(page, -150, { steps: 8, ms: 700 });
  expect(await currentPanel(page), 'normal swipe outside composer moves to members panel').toBe(
    'right'
  );
  await swipeAcross(page, 150, { steps: 8, ms: 700 });
  expect(await currentPanel(page), 'normal swipe back returns to center panel').toBe('center');
});

test('focusing the composer pauses conversation-header avatar animations on mobile and blurring restores them', async ({
  page,
}, testInfo) => {
  await openChatRail(page, async (p) => {
    await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/threads/, async (route) => {
      await route.fulfill({
        json: {
          threads: [
            {
              id: 'thread-01',
              name: 'general',
              isGeneral: true,
              pinned: false,
              hasUnread: false,
              hasUnreadMention: false,
              defaultAgent: 'coder-one',
            },
          ],
        },
      });
    });
    await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/members/, (route) =>
      route.fulfill({
        json: {
          humans: [],
          agents: [
            {
              id: 'agent-avatar-1',
              kind: 'agent',
              displayName: 'Coder One',
              slug: 'coder-one',
              phase: 'running',
              activity: 'working',
              avatar: { family: 'pocket-bots', body: 'crab', finish: 'honey' },
            },
          ],
        },
      })
    );
    await p.route(/\/api\/v1\/chat\/topics\//, (route) =>
      route.fulfill({ json: { id: 'thread-01', name: 'general', defaultAgent: 'coder-one' } })
    );
  });
  await openGeneralThread(page);

  const headerAvatar = page
    .locator('.v2-thread-header scion-agent-avatar.conv-hero-avatar')
    .first();
  await expect(headerAvatar).toBeVisible({ timeout: 15_000 });

  const readAvatarMotion = async (): Promise<{
    animated: boolean;
    motionClass: 'enabled' | 'static' | 'none';
    runningAnimations: number;
  }> =>
    headerAvatar.evaluate((el) => {
      const host = el as HTMLElement & { animated?: boolean };
      const svg = host.shadowRoot?.querySelector('svg.avatar') ?? null;
      const runningAnimations = svg
        ? svg.getAnimations({ subtree: true }).filter((a) => a.playState === 'running').length
        : 0;
      const motionClass = svg?.classList.contains('motion-enabled')
        ? 'enabled'
        : svg?.classList.contains('motion-static')
          ? 'static'
          : 'none';
      return { animated: Boolean(host.animated), motionClass, runningAnimations };
    });

  // Before focusing the composer, the conversation-header avatar animates.
  await expect
    .poll(async () => (await readAvatarMotion()).runningAnimations, {
      message: 'header avatar has running CSS animations before composer focus',
    })
    .toBeGreaterThan(0);
  expect((await readAvatarMotion()).motionClass).toBe('enabled');

  // Focus the composer textarea.
  const slTextarea = page.locator('scion-chat-composer sl-textarea').first();
  await slTextarea.evaluate((el) => (el as unknown as HTMLElement).focus());
  expect(await deepActiveElementTagName(page)).toBe('textarea');

  if (testInfo.project.name === 'desktop-1440') {
    const desktopState = await readAvatarMotion();
    expect(desktopState.animated, 'desktop keeps animated=true while composing').toBe(true);
    expect(desktopState.motionClass).toBe('enabled');
    expect(desktopState.runningAnimations).toBeGreaterThan(0);
  } else {
    await expect
      .poll(async () => (await readAvatarMotion()).runningAnimations, {
        message: 'mobile composer focus pauses all running SVG animations on header avatar',
      })
      .toBe(0);
    const focusedState = await readAvatarMotion();
    expect(focusedState.animated).toBe(false);
    expect(focusedState.motionClass).toBe('static');

    // Blur the composer textarea and verify animations resume cleanly.
    const nativeTextarea = page.locator('scion-chat-composer sl-textarea textarea').first();
    await nativeTextarea.evaluate((el) => (el as HTMLElement).blur());
    await expect
      .poll(async () => (await readAvatarMotion()).runningAnimations, {
        message: 'blurring composer restores header avatar animations on mobile',
      })
      .toBeGreaterThan(0);
    const blurredState = await readAvatarMotion();
    expect(blurredState.animated).toBe(true);
    expect(blurredState.motionClass).toBe('enabled');
  }
});
