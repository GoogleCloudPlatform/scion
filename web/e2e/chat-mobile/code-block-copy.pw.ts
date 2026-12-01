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
 * Guard for plain markdown `<pre>` code blocks with an injected `.copy-btn`:
 * the Copy button must not overlap the code text at rest or while scrolled,
 * on narrow mobile widths (320–390 px) as well as desktop (1440 px), while
 * keeping `<pre>` itself at full width as the horizontal scroller.
 */

import { test, expect, type Page } from '@playwright/test';
import { openChatRail, openGeneralThread } from './fixture.js';
import { AGENT_MEMBER_ID, GENERAL_THREAD_ID, PROJECT_A } from './mock-api.js';

const LONG_COMMAND =
  'make rollout STAGE=canary REGION=mock-region-1 TARGET=prod-cluster-east-1 EXTRA_FLAGS=--dry-run --verbose';

async function openThreadWithCodeBlock(page: Page): Promise<void> {
  await openChatRail(page, async (pw) => {
    await pw.route(/\/api\/v1\/chat\/conversations\/([^/?]+)\/messages/, async (route) => {
      const messages = [
        {
          id: `${GENERAL_THREAD_ID}-code-msg`,
          projectId: PROJECT_A.id,
          sender: 'agent',
          senderId: AGENT_MEMBER_ID,
          recipient: 'thread',
          recipientId: GENERAL_THREAD_ID,
          msg: `Run this command:\n\n\`\`\`\n${LONG_COMMAND}\n\`\`\``,
          type: 'chat',
          agentId: AGENT_MEMBER_ID,
          threadId: GENERAL_THREAD_ID,
          createdAt: '2026-09-01T00:00:00Z',
        },
      ];
      await route.fulfill({ json: { items: messages, messages } });
    });
  });

  if ((page.viewportSize()?.width ?? 0) <= 768) {
    await openGeneralThread(page);
  }
}

test('@static code block Copy button does not overlap long code lines', async ({ page }) => {
  await openThreadWithCodeBlock(page);

  const wrap = page.locator('scion-chat-message .md-content .md-pre-wrap').first();
  const pre = wrap.locator('> pre');
  const copyBtn = wrap.locator('> .copy-btn');

  await expect(wrap).toBeVisible();
  await expect(pre).toBeVisible();
  await expect(copyBtn).toBeVisible();

  const metrics = await wrap.evaluate((wrapEl) => {
    const preEl = wrapEl.querySelector(':scope > pre') as HTMLElement;
    const codeEl = preEl.querySelector('code') as HTMLElement;
    const btnEl = wrapEl.querySelector(':scope > .copy-btn') as HTMLElement;
    const wrapRect = wrapEl.getBoundingClientRect();
    const codeRect = codeEl.getBoundingClientRect();
    const btnRect = btnEl.getBoundingClientRect();
    return {
      wrapRight: wrapRect.right,
      codeTop: codeRect.top,
      btnBottom: btnRect.bottom,
      btnRight: btnRect.right,
      preOverflowX: getComputedStyle(preEl).overflowX,
      preScrollWidth: preEl.scrollWidth,
      preClientWidth: preEl.clientWidth,
    };
  });

  // <pre> stays the horizontal scroller, and code starts strictly below the
  // Copy button so long lines never run underneath it at rest.
  expect(metrics.preOverflowX).toBe('auto');
  expect(metrics.codeTop).toBeGreaterThanOrEqual(metrics.btnBottom);
  // The Copy button itself stays inside the wrapper frame.
  expect(metrics.btnRight).toBeLessThanOrEqual(metrics.wrapRight + 0.5);

  // When the line overflows horizontally (narrow/mobile widths), <pre> scrolls
  // horizontally while the Copy button stays pinned without overlapping code.
  if (metrics.preScrollWidth > metrics.preClientWidth) {
    const afterScroll = await wrap.evaluate((wrapEl) => {
      const preEl = wrapEl.querySelector(':scope > pre') as HTMLElement;
      const codeEl = preEl.querySelector('code') as HTMLElement;
      const btnEl = wrapEl.querySelector(':scope > .copy-btn') as HTMLElement;
      preEl.scrollLeft = preEl.scrollWidth;
      return {
        scrollLeft: preEl.scrollLeft,
        codeTop: codeEl.getBoundingClientRect().top,
        btnBottom: btnEl.getBoundingClientRect().bottom,
      };
    });
    expect(afterScroll.scrollLeft).toBeGreaterThan(0);
    expect(afterScroll.codeTop).toBeGreaterThanOrEqual(afterScroll.btnBottom);
  }

  // Even when the button label widens to "Copied!", it still does not overlap.
  await copyBtn.evaluate((btn) => {
    btn.textContent = 'Copied!';
  });
  const copiedMetrics = await wrap.evaluate((wrapEl) => {
    const codeEl = wrapEl.querySelector(':scope > pre > code') as HTMLElement;
    const btnEl = wrapEl.querySelector(':scope > .copy-btn') as HTMLElement;
    return {
      codeTop: codeEl.getBoundingClientRect().top,
      btnBottom: btnEl.getBoundingClientRect().bottom,
    };
  });
  expect(copiedMetrics.codeTop).toBeGreaterThanOrEqual(copiedMetrics.btnBottom);
  await expect(pre).toContainText('make rollout');
});
