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
 * Short chat messages stay on a single line beside the floated three-dot menu
 * while long unbroken strings still wrap without horizontal overflow
 * (ptone/scion#12943).
 *
 * No gestures — runs on every project, including webkit-iphone @static.
 */

import { test, expect, type Page } from '@playwright/test';
import { openChatRail, openGeneralThread } from './fixture.js';
import { AGENT_MEMBER_ID, GENERAL_THREAD_ID, HUMAN_MEMBER_ID, PROJECT_A } from './mock-api.js';

const SHORT_WORDS = ['Teal', 'OK', 'Done.', 'Congratulations', 'Short hello.'];
const LONG_URL = `https://example.com/${'a'.repeat(160)}?q=1`;
const LONG_TOKEN = 'X'.repeat(120);

interface TestMessageSpec {
  id: string;
  sender: 'agent' | 'user';
  body: string;
  kind: 'short' | 'long';
}

const TEST_MESSAGES: TestMessageSpec[] = [
  ...SHORT_WORDS.map((word, idx) => ({
    id: `short-agent-${idx}`,
    sender: 'agent' as const,
    body: word,
    kind: 'short' as const,
  })),
  ...SHORT_WORDS.map((word, idx) => ({
    id: `short-user-${idx}`,
    sender: 'user' as const,
    body: word,
    kind: 'short' as const,
  })),
  {
    id: 'long-agent-url',
    sender: 'agent',
    body: LONG_URL,
    kind: 'long',
  },
  {
    id: 'long-user-token',
    sender: 'user',
    body: LONG_TOKEN,
    kind: 'long',
  },
];

async function mockShortAndLongMessages(page: Page): Promise<void> {
  const base = Date.parse('2026-09-01T00:00:00Z');
  const items = TEST_MESSAGES.map((m, idx) => ({
    id: m.id,
    projectId: PROJECT_A.id,
    sender: m.sender,
    senderId: m.sender === 'agent' ? AGENT_MEMBER_ID : HUMAN_MEMBER_ID,
    recipient: 'thread',
    recipientId: GENERAL_THREAD_ID,
    msg: m.body,
    type: 'chat',
    agentId: AGENT_MEMBER_ID,
    threadId: GENERAL_THREAD_ID,
    createdAt: new Date(base + idx * 60_000).toISOString(),
  }));

  await page.route(/\/api\/v1\/chat\/conversations\/([^/?]+)\/messages/, (route) => {
    void route.fulfill({ json: { items, messages: items } });
  });
}

interface TextMeasurement {
  id: string;
  body: string;
  bubbleWidth: number;
  contentWidth: number;
  contentScrollWidth: number;
  contentClientWidth: number;
  lineCount: number;
  lineRects: Array<{ left: number; right: number; top: number; bottom: number; width: number }>;
  actionsRect: { left: number; right: number; top: number; bottom: number; width: number } | null;
  overlapsActions: boolean;
  bubbleRight: number;
  scrollerRight: number;
  scrollerScrollWidth: number;
  scrollerClientWidth: number;
}

async function measureMessage(page: Page, msgId: string): Promise<TextMeasurement> {
  return page.evaluate((id) => {
    function findMessages(root: Document | ShadowRoot): HTMLElement[] {
      const out: HTMLElement[] = [];
      for (const el of Array.from(root.querySelectorAll('*'))) {
        if (el.tagName.toLowerCase() === 'scion-chat-message') {
          out.push(el as HTMLElement);
        }
        if (el.shadowRoot) {
          out.push(...findMessages(el.shadowRoot));
        }
      }
      return out;
    }

    function findScroller(root: Document | ShadowRoot): HTMLElement | null {
      const found = root.querySelector<HTMLElement>('.messages-scroll');
      if (found) return found;
      for (const el of Array.from(root.querySelectorAll('*'))) {
        if (el.shadowRoot) {
          const nested = findScroller(el.shadowRoot);
          if (nested) return nested;
        }
      }
      return null;
    }

    const msgEl = findMessages(document).find(
      (el) => (el as unknown as { messageId?: string }).messageId === id
    );
    if (!msgEl || !msgEl.shadowRoot) {
      throw new Error(`scion-chat-message ${id} not found`);
    }

    const bubble = msgEl.shadowRoot.querySelector<HTMLElement>('.bubble');
    const content = msgEl.shadowRoot.querySelector<HTMLElement>('.bubble-content');
    const bodyEl =
      msgEl.shadowRoot.querySelector<HTMLElement>('.md-content') ??
      msgEl.shadowRoot.querySelector<HTMLElement>('.plain-text');
    const actionsBtn = msgEl.shadowRoot.querySelector<HTMLElement>('button.msg-actions');
    const scroller = findScroller(document);
    if (!bubble || !content || !bodyEl || !scroller) {
      throw new Error(`missing bubble DOM for ${id}`);
    }

    const walker = document.createTreeWalker(bodyEl, NodeFilter.SHOW_TEXT);
    const rawRects: DOMRect[] = [];
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      if (!node.textContent || !node.textContent.trim()) continue;
      const range = document.createRange();
      range.selectNodeContents(node);
      for (const rect of Array.from(range.getClientRects())) {
        if (rect.width > 0 && rect.height > 0) {
          rawRects.push(rect);
        }
      }
    }

    // Group client rects into visual lines by vertical midpoint (within 2px).
    const lines: Array<{
      left: number;
      right: number;
      top: number;
      bottom: number;
      width: number;
    }> = [];
    for (const r of rawRects) {
      const midY = (r.top + r.bottom) / 2;
      const existing = lines.find((l) => Math.abs((l.top + l.bottom) / 2 - midY) <= 2);
      if (existing) {
        existing.left = Math.min(existing.left, r.left);
        existing.right = Math.max(existing.right, r.right);
        existing.top = Math.min(existing.top, r.top);
        existing.bottom = Math.max(existing.bottom, r.bottom);
        existing.width = existing.right - existing.left;
      } else {
        lines.push({
          left: r.left,
          right: r.right,
          top: r.top,
          bottom: r.bottom,
          width: r.width,
        });
      }
    }

    const actionsBox = actionsBtn ? actionsBtn.getBoundingClientRect() : null;
    const overlapsActions = actionsBox
      ? lines.some(
          (l) =>
            l.left < actionsBox.right - 0.5 &&
            l.right > actionsBox.left + 0.5 &&
            l.top < actionsBox.bottom - 0.5 &&
            l.bottom > actionsBox.top + 0.5
        )
      : false;

    const bubbleRect = bubble.getBoundingClientRect();
    const contentRect = content.getBoundingClientRect();
    const scrollerRect = scroller.getBoundingClientRect();

    return {
      id,
      body: (bodyEl.textContent ?? '').trim(),
      bubbleWidth: bubbleRect.width,
      contentWidth: contentRect.width,
      contentScrollWidth: content.scrollWidth,
      contentClientWidth: content.clientWidth,
      lineCount: lines.length,
      lineRects: lines,
      actionsRect: actionsBox
        ? {
            left: actionsBox.left,
            right: actionsBox.right,
            top: actionsBox.top,
            bottom: actionsBox.bottom,
            width: actionsBox.width,
          }
        : null,
      overlapsActions,
      bubbleRight: bubbleRect.right,
      scrollerRight: scrollerRect.right,
      scrollerScrollWidth: scroller.scrollWidth,
      scrollerClientWidth: scroller.clientWidth,
    };
  }, msgId);
}

test('@static short messages stay on one line beside the three-dot menu and long unbroken strings wrap without overflow', async ({
  page,
}, testInfo) => {
  await openChatRail(page, mockShortAndLongMessages);
  if (testInfo.project.name !== 'desktop-1440') {
    await openGeneralThread(page);
  }

  // Wait until all mocked messages have rendered their markdown content.
  await expect
    .poll(
      async () =>
        page.evaluate(() => {
          let count = 0;
          function walk(root: Document | ShadowRoot): void {
            for (const el of Array.from(root.querySelectorAll('*'))) {
              if (
                el.tagName.toLowerCase() === 'scion-chat-message' &&
                el.shadowRoot?.querySelector('.md-content, .plain-text')
              ) {
                count++;
              }
              if (el.shadowRoot) walk(el.shadowRoot);
            }
          }
          walk(document);
          return count;
        }),
      { timeout: 15_000 }
    )
    .toBe(TEST_MESSAGES.length);

  for (const spec of TEST_MESSAGES) {
    const m = await measureMessage(page, spec.id);
    expect(m.actionsRect, `${spec.id}: .msg-actions must be rendered`).not.toBeNull();
    expect(m.actionsRect!.width, `${spec.id}: .msg-actions must be visible`).toBeGreaterThan(0);

    if (spec.kind === 'short') {
      expect(
        m.lineCount,
        `${testInfo.project.name} ${spec.id} ("${spec.body}"): expected 1 line, got ${m.lineCount} (bubbleWidth=${m.bubbleWidth.toFixed(1)}px, actionsWidth=${m.actionsRect!.width.toFixed(1)}px, lines=${JSON.stringify(m.lineRects.map((l) => Math.round(l.width)))})`
      ).toBe(1);
      expect(
        m.overlapsActions,
        `${testInfo.project.name} ${spec.id}: text must not overlap .msg-actions`
      ).toBe(false);
      // Text must sit beside .msg-actions on the same horizontal band, not drop below it.
      const line = m.lineRects[0];
      const actions = m.actionsRect!;
      expect(
        line.top < actions.bottom && line.bottom > actions.top,
        `${testInfo.project.name} ${spec.id} ("${spec.body}"): text line (${line.top.toFixed(1)}..${line.bottom.toFixed(1)}) dropped below .msg-actions (${actions.top.toFixed(1)}..${actions.bottom.toFixed(1)}) (bubbleWidth=${m.bubbleWidth.toFixed(1)}px)`
      ).toBe(true);
    } else {
      expect(
        m.contentScrollWidth,
        `${testInfo.project.name} ${spec.id}: bubble content must not overflow horizontally`
      ).toBeLessThanOrEqual(m.contentClientWidth + 1);
      expect(
        m.bubbleRight,
        `${testInfo.project.name} ${spec.id}: bubble must stay within scroller`
      ).toBeLessThanOrEqual(m.scrollerRight + 1);
      expect(
        m.scrollerScrollWidth,
        `${testInfo.project.name} ${spec.id}: thread scroller must not overflow horizontally`
      ).toBeLessThanOrEqual(m.scrollerClientWidth + 1);
      expect(
        m.lineCount,
        `${testInfo.project.name} ${spec.id}: long unbroken string should wrap across multiple lines`
      ).toBeGreaterThan(1);
    }
  }
});
