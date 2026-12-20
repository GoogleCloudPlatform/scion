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

import { afterEach, describe, expect, it, vi } from 'vitest';

const apiMocks = vi.hoisted(() => ({
  getHTMLDiscussion: vi.fn(),
  getHTMLThread: vi.fn(),
  listHTMLPending: vi.fn(),
  subscribeHTMLDiscussionChanges: vi.fn(() => ({ close: vi.fn() })),
}));

vi.mock('../../client/artifacts-html.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/artifacts-html.js')>();
  return {
    ...actual,
    getHTMLDiscussion: apiMocks.getHTMLDiscussion,
    getHTMLThread: apiMocks.getHTMLThread,
    listHTMLPending: apiMocks.listHTMLPending,
    subscribeHTMLDiscussionChanges: apiMocks.subscribeHTMLDiscussionChanges,
  };
});

import './html-review-panel.js';
import {
  anchorContinuityBadge,
  formatDetachReason,
  type ScionHtmlReviewPanel,
} from './html-review-panel.js';

describe('ScionHtmlReviewPanel (Phase 2)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.clearAllMocks();
  });

  it('distinguishes durable, local text, and untagged anchor badges and detach reasons', () => {
    expect(
      anchorContinuityBadge({ kind: 'element', file: 'index.html', tag: 'hero' }, 1, 'hero')
    ).toEqual({ label: 'Follows this element', styleClass: 'durable' });
    expect(
      anchorContinuityBadge({ kind: 'text', file: 'index.html', quote: 'one month' }, 7)
    ).toEqual({ label: 'Only on v7', styleClass: 'local' });
    expect(
      anchorContinuityBadge({ kind: 'element', file: 'index.html', elementPath: [1, 0] }, 7)
    ).toEqual({ label: 'Not following · No durable tag', styleClass: 'untagged' });

    expect(formatDetachReason('duplicate_tag')).toContain('Duplicate');
    expect(formatDetachReason('missing_tag')).toContain('not found');
    expect(formatDetachReason('local_anchor')).toContain('No durable tag');
  });

  it('renders Detached section with origin link, no-helper page comment fallback, and Original text changed banner', async () => {
    apiMocks.getHTMLDiscussion.mockResolvedValue({
      artifactId: 'art-1',
      revision: 3,
      currentSeq: 2,
      viewedSeq: 2,
      allowedActions: { canComment: true, canSubmit: true, canClose: false },
      targets: [{ tag: 'card', file: 'index.html', label: 'Pricing Card' }],
      threads: [
        {
          id: 'th-attached',
          originalSeq: 1,
          anchor: {
            kind: 'text',
            file: 'index.html',
            tag: 'card',
            label: 'Pricing Card',
            quote: 'old price',
            prefix: 'Pay ',
            suffix: ' monthly',
          },
          followingTag: 'card',
          followingFromSeq: 1,
          state: 'open',
          attachment: 'attached',
          rev: 1,
          lastActivityAt: '2026-12-17T00:00:00Z',
          replyCount: 0,
          root: {
            id: 'c-1',
            threadId: 'th-attached',
            ordinal: 1,
            startedSeq: 1,
            viewedSeq: 1,
            authorKind: 'user',
            authorRef: 'u1',
            authorDisplayName: 'Ada',
            body: 'Check this rate',
            mentions: [],
            composedAt: '2026-12-17T00:00:00Z',
            postedAt: '2026-12-17T00:00:00Z',
          },
        },
        {
          id: 'th-detached',
          originalSeq: 1,
          anchor: {
            kind: 'element',
            file: 'pricing.html',
            elementPath: [1, 2],
            excerpt: 'Legacy footnote',
          },
          state: 'open',
          attachment: 'detached',
          detachReason: 'local_anchor',
          rev: 1,
          lastActivityAt: '2026-12-17T00:00:00Z',
          replyCount: 0,
          root: {
            id: 'c-2',
            threadId: 'th-detached',
            ordinal: 1,
            startedSeq: 1,
            viewedSeq: 1,
            authorKind: 'user',
            authorRef: 'u1',
            authorDisplayName: 'Ada',
            body: 'Clarify footnote',
            mentions: [],
            composedAt: '2026-12-17T00:00:00Z',
            postedAt: '2026-12-17T00:00:00Z',
          },
        },
      ],
    });
    apiMocks.listHTMLPending.mockResolvedValue({ artifactId: 'art-1', currentSeq: 2, items: [] });
    apiMocks.getHTMLThread.mockResolvedValue({
      artifactId: 'art-1',
      revision: 3,
      currentSeq: 2,
      viewedSeq: 2,
      id: 'th-attached',
      originalSeq: 1,
      anchor: {
        kind: 'text',
        file: 'index.html',
        tag: 'card',
        label: 'Pricing Card',
        quote: 'old price',
        prefix: 'Pay ',
        suffix: ' monthly',
      },
      followingTag: 'card',
      followingFromSeq: 2,
      state: 'open',
      attachment: 'attached',
      rev: 2,
      lastActivityAt: '2026-12-17T00:00:00Z',
      comments: [
        {
          id: 'c-1',
          threadId: 'th-attached',
          ordinal: 1,
          startedSeq: 1,
          viewedSeq: 1,
          authorKind: 'user',
          authorRef: 'u1',
          authorDisplayName: 'Ada',
          body: 'Check this rate',
          mentions: [],
          composedAt: '2026-12-17T00:00:00Z',
          postedAt: '2026-12-17T00:00:00Z',
        },
      ],
      hasMore: false,
    });

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 2;
    panel.helperReady = false;
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-section="detached"]')).not.toBeNull();
    });

    const text = panel.shadowRoot!.textContent ?? '';
    expect(text).toContain('Open threads (1)');
    expect(text).toContain('Detached (1)');
    expect(text).toContain('pricing.html · v1');
    expect(text).toContain('Legacy footnote');
    expect(text).toContain('No durable tag');
    expect(text).toContain('Add page comment');

    // Clicking the attached thread and feeding changed block text triggers "Original text changed".
    const locatedEvents: CustomEvent[] = [];
    panel.addEventListener('html-review-locate', (e) => locatedEvents.push(e as CustomEvent));
    const btn = panel.shadowRoot!.querySelector(
      '[data-thread-id="th-attached"] .thread-btn'
    ) as HTMLButtonElement;
    btn.click();

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.textContent).toContain('Following card since v2');
    });

    panel.handleBlockTextForVerification({
      tag: 'card',
      file: 'index.html',
      text: 'Pay new price monthly',
      rects: [{ x: 0, y: 0, width: 100, height: 40 }],
    });
    await panel.updateComplete;
    expect(panel.shadowRoot!.textContent).toContain('Original text changed');
    // Fallback locate emits element tag without range offsets so unrelated words are never highlighted.
    const lastLocate = locatedEvents[locatedEvents.length - 1];
    expect(lastLocate.detail.tag).toBe('card');
    expect(lastLocate.detail.startOffset).toBeUndefined();
  });

  it('clears discussion, pending items, and active thread when refreshAll fails', async () => {
    apiMocks.getHTMLDiscussion.mockResolvedValue({
      artifactId: 'art-1',
      viewedSeq: 2,
      currentSeq: 2,
      revision: 1,
      targets: [{ tag: 'card', file: 'index.html', label: 'Card' }],
      allowedActions: { canComment: true, canSubmit: true, canClose: true },
      threads: [
        {
          id: 'th-1',
          originalSeq: 2,
          anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
          state: 'open',
          attachment: 'attached',
          rev: 1,
          lastActivityAt: '2026-12-18T00:00:00Z',
          replyCount: 0,
          root: {
            id: 'c-1',
            threadId: 'th-1',
            ordinal: 1,
            startedSeq: 2,
            viewedSeq: 2,
            authorKind: 'user',
            authorRef: 'u-1',
            body: 'Initial comment',
            mentions: [],
            composedAt: '2026-12-18T00:00:00Z',
            postedAt: '2026-12-18T00:00:00Z',
          },
        },
      ],
    });
    apiMocks.listHTMLPending.mockResolvedValueOnce({
      currentSeq: 2,
      items: [
        {
          id: 'p-1',
          artifactId: 'art-1',
          startedSeq: 2,
          viewedSeq: 2,
          rev: 1,
          initialAnchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
          anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
          body: 'Private draft',
          mentions: [],
          createdAt: '2026-12-18T00:00:00Z',
          updatedAt: '2026-12-18T00:00:00Z',
          expiresAt: '2027-01-17T00:00:00Z',
          matchStatus: 'matched',
        },
      ],
    });
    apiMocks.getHTMLThread.mockResolvedValueOnce({
      id: 'th-1',
      originalSeq: 2,
      anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Card' },
      state: 'open',
      attachment: 'attached',
      rev: 1,
      lastActivityAt: '2026-12-18T00:00:00Z',
      replyCount: 0,
      comments: [
        {
          id: 'c-1',
          threadId: 'th-1',
          ordinal: 1,
          startedSeq: 2,
          viewedSeq: 2,
          authorKind: 'user',
          authorRef: 'u-1',
          body: 'Initial comment',
          mentions: [],
          composedAt: '2026-12-18T00:00:00Z',
          postedAt: '2026-12-18T00:00:00Z',
        },
      ],
      hasMore: false,
    });

    const snapshots: Array<{
      canComment: boolean;
      openThreads: unknown[];
      pendingItems: unknown[];
      activeThreadId: string | null;
    }> = [];
    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.addEventListener('html-review-state', (e) => {
      snapshots.push((e as CustomEvent).detail);
    });
    panel.artifactId = 'art-1';
    panel.viewedSeq = 2;
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-pending-id="p-1"]')).not.toBeNull();
      expect(panel.shadowRoot?.querySelector('[data-thread-id="th-1"] .thread-btn')).not.toBeNull();
    });

    (panel.shadowRoot!.querySelector('[data-thread-id="th-1"] .thread-btn') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-active-thread="th-1"]')).not.toBeNull();
    });

    // Trigger a refreshAll that fails (e.g., revoked access / network failure).
    apiMocks.getHTMLDiscussion.mockRejectedValueOnce(new Error('403 Forbidden'));
    const closedBtn = Array.from(panel.shadowRoot!.querySelectorAll('.filter-btn')).find(
      (b) => b.textContent?.trim() === 'Closed'
    ) as HTMLButtonElement;
    closedBtn.click();

    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[role="alert"]')?.textContent).toContain(
        '403 Forbidden'
      );
    });

    expect(panel.shadowRoot?.querySelector('[data-pending-id="p-1"]')).toBeNull();
    expect(panel.shadowRoot?.querySelector('[data-active-thread="th-1"]')).toBeNull();
    const last = snapshots[snapshots.length - 1];
    expect(last.canComment).toBe(false);
    expect(last.openThreads).toEqual([]);
    expect(last.pendingItems).toEqual([]);
    expect(last.activeThreadId).toBeNull();
  });

  it('renders human-readable multi-thread labels without raw authorRef, focuses target choice/validation notice, and preserves unsaved draft on dismissal', async () => {
    const rawUserUid = '9f4a2e10-8b77-4b66-a555-1234567890ab';
    const rawAgentUid = 'agent-8f8e-raw-uid';

    apiMocks.getHTMLDiscussion.mockResolvedValue({
      artifactId: 'art-1',
      revision: 4,
      currentSeq: 1,
      viewedSeq: 1,
      allowedActions: { canComment: true, canSubmit: true, canClose: true },
      targets: [{ tag: 'card', file: 'index.html', label: 'Pricing Card' }],
      threads: [
        {
          id: 'th-dup-1',
          originalSeq: 1,
          anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
          followingTag: 'card',
          followingFromSeq: 1,
          state: 'open',
          attachment: 'attached',
          rev: 1,
          lastActivityAt: '2026-12-19T10:00:00Z',
          replyCount: 0,
          root: {
            id: 'c-dup-1',
            threadId: 'th-dup-1',
            ordinal: 1,
            startedSeq: 1,
            viewedSeq: 1,
            authorKind: 'user',
            authorRef: 'u-ada-1',
            authorDisplayName: 'Ada',
            body: 'Same note',
            mentions: [],
            composedAt: '2026-12-19T10:00:00Z',
            postedAt: '2026-12-19T10:00:00Z',
          },
        },
        {
          id: 'th-dup-2',
          originalSeq: 1,
          anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
          followingTag: 'card',
          followingFromSeq: 1,
          state: 'open',
          attachment: 'attached',
          rev: 1,
          lastActivityAt: '2026-12-19T10:01:00Z',
          replyCount: 0,
          root: {
            id: 'c-dup-2',
            threadId: 'th-dup-2',
            ordinal: 1,
            startedSeq: 1,
            viewedSeq: 1,
            authorKind: 'user',
            authorRef: 'u-ada-2',
            authorDisplayName: 'Ada',
            body: 'Same note',
            mentions: [],
            composedAt: '2026-12-19T10:01:00Z',
            postedAt: '2026-12-19T10:01:00Z',
          },
        },
        {
          id: 'th-unnamed-user',
          originalSeq: 1,
          anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
          followingTag: 'card',
          followingFromSeq: 1,
          state: 'open',
          attachment: 'attached',
          rev: 1,
          lastActivityAt: '2026-12-19T10:02:00Z',
          replyCount: 0,
          root: {
            id: 'c-u',
            threadId: 'th-unnamed-user',
            ordinal: 1,
            startedSeq: 1,
            viewedSeq: 1,
            authorKind: 'user',
            authorRef: rawUserUid,
            body: 'Unnamed user note',
            mentions: [],
            composedAt: '2026-12-19T10:02:00Z',
            postedAt: '2026-12-19T10:02:00Z',
          },
        },
      ],
    });
    apiMocks.listHTMLPending.mockResolvedValue({ artifactId: 'art-1', currentSeq: 1, items: [] });
    apiMocks.getHTMLThread.mockResolvedValue({
      artifactId: 'art-1',
      revision: 4,
      currentSeq: 1,
      viewedSeq: 1,
      id: 'th-unnamed-user',
      originalSeq: 1,
      anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
      followingTag: 'card',
      followingFromSeq: 1,
      state: 'open',
      attachment: 'attached',
      rev: 1,
      lastActivityAt: '2026-12-19T10:02:00Z',
      comments: [
        {
          id: 'c-u',
          threadId: 'th-unnamed-user',
          ordinal: 1,
          startedSeq: 1,
          viewedSeq: 1,
          authorKind: 'user',
          authorRef: rawUserUid,
          body: 'Unnamed user note',
          mentions: [],
          composedAt: '2026-12-19T10:02:00Z',
          postedAt: '2026-12-19T10:02:00Z',
        },
        {
          id: 'c-a',
          threadId: 'th-unnamed-user',
          ordinal: 2,
          startedSeq: 1,
          viewedSeq: 1,
          authorKind: 'agent',
          authorRef: rawAgentUid,
          body: 'Unnamed agent reply',
          mentions: [],
          composedAt: '2026-12-19T10:03:00Z',
          postedAt: '2026-12-19T10:03:00Z',
        },
      ],
      hasMore: false,
    });

    const panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    panel.helperReady = true;
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-thread-id="th-dup-1"]')).not.toBeNull();
    });

    const listText = panel.shadowRoot!.textContent ?? '';
    expect(listText).toContain('Ada (#1)');
    expect(listText).toContain('Ada (#2)');
    expect(listText).toContain('Reviewer');
    expect(listText).not.toContain(rawUserUid);
    expect(listText).not.toContain(`user:${rawUserUid}`);

    // Open thread detail and confirm unnamed user/agent fall back to Reviewer / Agent without raw refs.
    (
      panel.shadowRoot!.querySelector(
        '[data-thread-id="th-unnamed-user"] .thread-btn'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(
        panel.shadowRoot?.querySelector('[data-active-thread="th-unnamed-user"]')
      ).not.toBeNull();
    });
    const detailText = panel.shadowRoot!.textContent ?? '';
    expect(detailText).toContain('Reviewer');
    expect(detailText).toContain('Agent');
    expect(detailText).not.toContain(rawUserUid);
    expect(detailText).not.toContain(rawAgentUid);

    // Validation notice (tooLong) receives focus.
    await panel.handleTextSelectionAction({
      tooLong: true,
      scalarLength: 1400,
      rects: [],
    });
    await panel.updateComplete;
    const noticeEl = panel.shadowRoot!.querySelector('[data-selection-notice]') as HTMLElement;
    expect(noticeEl).not.toBeNull();
    expect(panel.shadowRoot!.activeElement).toBe(noticeEl);

    // Target choice receives focus on first option.
    await panel.handleTextSelectionAction({
      file: 'index.html',
      elementPath: [1, 0],
      quote: 'annual pricing',
      startOffset: 0,
      endOffset: 14,
      nearestTag: 'card',
      rects: [{ x: 10, y: 10, width: 80, height: 18 }],
    });
    await panel.updateComplete;
    const firstChoiceBtn = panel.shadowRoot!.querySelector('.card.choice sl-button') as HTMLElement;
    expect(firstChoiceBtn).not.toBeNull();
    expect(panel.shadowRoot!.activeElement).toBe(firstChoiceBtn);

    // Dismissing composer with unsaved text preserves it in unsavedDraft without submitting.
    const noteDialog = panel.shadowRoot!.querySelector('scion-review-note-dialog')!;
    const composePromise = panel.handleTextSelectionAction({
      file: 'index.html',
      elementPath: [1, 2],
      quote: 'local quote',
      startOffset: 0,
      endOffset: 11,
      rects: [{ x: 10, y: 10, width: 80, height: 18 }],
    });
    await panel.updateComplete;
    const ta = noteDialog.shadowRoot!.querySelector('textarea')!;
    ta.value = 'Unsaved mobile draft';
    ta.dispatchEvent(new Event('input'));
    noteDialog
      .shadowRoot!.querySelector('sl-dialog')!
      .dispatchEvent(new CustomEvent('sl-request-close'));
    await composePromise;
    await panel.updateComplete;

    const unsavedCard = panel.shadowRoot!.querySelector('[data-unsaved-draft="true"]');
    expect(unsavedCard).not.toBeNull();
    expect(unsavedCard!.textContent).toContain('Unsaved mobile draft');
    expect(unsavedCard!.textContent).toContain('Resume editing');
    expect(panel.hasPendingWork).toBe(true);
  });
});
