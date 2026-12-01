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
 * the Copy button must not overlap the code content at rest or while scrolled,
 * on narrow mobile widths as well as desktop.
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

  const pre = page.locator('scion-chat-message .md-content pre').first();
  const code = pre.locator('code');
  const copyBtn = pre.locator('.copy-btn');

  await expect(pre).toBeVisible();
  await expect(copyBtn).toBeVisible();

  const metrics = await pre.evaluate((preEl) => {
    const codeEl = preEl.querySelector('code') as HTMLElement;
    const btnEl = preEl.querySelector('.copy-btn') as HTMLElement;
    const preRect = preEl.getBoundingClientRect();
    const codeRect = codeEl.getBoundingClientRect();
    const btnRect = btnEl.getBoundingClientRect();
    return {
      preRight: preRect.right,
      codeRight: codeRect.right,
      btnLeft: btnRect.left,
      btnRight: btnRect.right,
      codeScrollWidth: codeEl.scrollWidth,
      codeClientWidth: codeEl.clientWidth,
    };
  });

  // The visible code box must end to the left of the Copy button so the button
  // never covers code characters at rest.
  expect(metrics.codeRight).toBeLessThanOrEqual(metrics.btnLeft);
  // The Copy button itself stays inside the <pre> frame.
  expect(metrics.btnRight).toBeLessThanOrEqual(metrics.preRight + 0.5);

  // When the line overflows horizontally (narrow/mobile widths), the code
  // scrolls horizontally while the Copy button stays put without overlapping.
  if (metrics.codeScrollWidth > metrics.codeClientWidth) {
    const afterScroll = await pre.evaluate((preEl) => {
      const codeEl = preEl.querySelector('code') as HTMLElement;
      const btnEl = preEl.querySelector('.copy-btn') as HTMLElement;
      codeEl.scrollLeft = codeEl.scrollWidth;
      const codeRect = codeEl.getBoundingClientRect();
      const btnRect = btnEl.getBoundingClientRect();
      return {
        scrollLeft: codeEl.scrollLeft,
        codeRight: codeRect.right,
        btnLeft: btnRect.left,
      };
    });
    expect(afterScroll.scrollLeft).toBeGreaterThan(0);
    expect(afterScroll.codeRight).toBeLessThanOrEqual(afterScroll.btnLeft);
  }

  // Even when the button label widens to "Copied!", it still must not overlap.
  await copyBtn.evaluate((btn) => {
    btn.textContent = 'Copied!';
  });
  const copiedMetrics = await pre.evaluate((preEl) => {
    const codeEl = preEl.querySelector('code') as HTMLElement;
    const btnEl = preEl.querySelector('.copy-btn') as HTMLElement;
    return {
      codeRight: codeEl.getBoundingClientRect().right,
      btnLeft: btnEl.getBoundingClientRect().left,
    };
  });
  expect(copiedMetrics.codeRight).toBeLessThanOrEqual(copiedMetrics.btnLeft);
  await expect(code).toContainText('make rollout');
});
