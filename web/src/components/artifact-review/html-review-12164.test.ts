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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  HTMLDiscussionResponse,
  HTMLPendingItem,
  HTMLThreadDetailResponse,
  HTMLThreadSummaryDTO,
} from '../../client/artifacts-html.js';
import { computeHTMLOverlay } from './html-review-overlay.js';

const mockGetHTMLDiscussion = vi.fn();
const mockGetHTMLThread = vi.fn();
const mockListHTMLPending = vi.fn();
const mockCreateHTMLPending = vi.fn();
const mockUpdateHTMLPending = vi.fn();
const mockDeleteHTMLPending = vi.fn();
const mockDiscardHTMLPending = vi.fn();
const mockPatchHTMLThreadState = vi.fn();
const mockSubmitHTMLDiscussion = vi.fn();
const mockSubscribe = vi.fn();

vi.mock('../../client/artifacts-html.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/artifacts-html.js')>();
  return {
    ...actual,
    getHTMLDiscussion: (...args: unknown[]) => mockGetHTMLDiscussion(...args),
    getHTMLThread: (...args: unknown[]) => mockGetHTMLThread(...args),
    listHTMLPending: (...args: unknown[]) => mockListHTMLPending(...args),
    createHTMLPending: (...args: unknown[]) => mockCreateHTMLPending(...args),
    updateHTMLPending: (...args: unknown[]) => mockUpdateHTMLPending(...args),
    deleteHTMLPending: (...args: unknown[]) => mockDeleteHTMLPending(...args),
    discardHTMLPending: (...args: unknown[]) => mockDiscardHTMLPending(...args),
    patchHTMLThreadState: (...args: unknown[]) => mockPatchHTMLThreadState(...args),
    submitHTMLDiscussion: (...args: unknown[]) => mockSubmitHTMLDiscussion(...args),
    subscribeHTMLDiscussionChanges: (...args: unknown[]) => mockSubscribe(...args),
  };
});

import './html-review-panel.js';
import type { ScionHtmlReviewPanel } from './html-review-panel.js';

function makeSummary(
  id: string,
  body: string,
  overrides: Partial<HTMLThreadSummaryDTO> = {}
): HTMLThreadSummaryDTO {
  return {
    id,
    originalSeq: 1,
    anchor: { kind: 'element', file: 'index.html', tag: 'annual', label: 'Annual plan card' },
    followingTag: 'annual',
    followingFromSeq: 1,
    state: 'open',
    attachment: 'attached',
    rev: 1,
    lastActivityAt: '2026-12-19T19:00:00Z',
    canClose: true,
    replyCount: 0,
    root: {
      id: `c-${id}`,
      threadId: id,
      ordinal: 1,
      startedSeq: 1,
      viewedSeq: 1,
      authorKind: 'user',
      authorRef: 'u-1',
      authorDisplayName: 'Ada Reviewer',
      body,
      mentions: [],
      composedAt: '2026-12-19T19:00:00Z',
      postedAt: '2026-12-19T19:00:00Z',
    },
    ...overrides,
  };
}

function makeDetail(
  id: string,
  body: string,
  overrides: Partial<HTMLThreadDetailResponse> = {}
): HTMLThreadDetailResponse {
  return {
    artifactId: 'art-12164',
    revision: 4,
    currentSeq: 2,
    viewedSeq: 2,
    id,
    originalSeq: 1,
    anchor: { kind: 'element', file: 'index.html', tag: 'annual', label: 'Annual plan card' },
    followingTag: 'annual',
    followingFromSeq: 1,
    state: 'open',
    attachment: 'attached',
    rev: 1,
    lastActivityAt: '2026-12-19T19:00:00Z',
    canClose: true,
    comments: [
      {
        id: `c-${id}`,
        threadId: id,
        ordinal: 1,
        startedSeq: 1,
        viewedSeq: 1,
        authorKind: 'user',
        authorRef: 'u-1',
        authorDisplayName: 'Ada Reviewer',
        body,
        mentions: [],
        composedAt: '2026-12-19T19:00:00Z',
        postedAt: '2026-12-19T19:00:00Z',
      },
    ],
    hasMore: false,
    ...overrides,
  };
}

function makeDiscussion(threads: HTMLThreadSummaryDTO[]): HTMLDiscussionResponse {
  return {
    artifactId: 'art-12164',
    revision: 4,
    currentSeq: 2,
    viewedSeq: 2,
    allowedActions: { canComment: true, canSubmit: true, canClose: true },
    targets: [{ tag: 'annual', file: 'index.html', label: 'Annual plan card' }],
    threads,
  };
}

describe('HTML review discussion navigation & thread actions (#12164)', () => {
  let panel: ScionHtmlReviewPanel;
  let sseCallback: ((ev: { type: string }) => void) | null = null;

  beforeEach(() => {
    vi.clearAllMocks();
    sseCallback = null;
    mockSubscribe.mockImplementation((_id, _rev, onEvent) => {
      sseCallback = onEvent;
      return { close: vi.fn() };
    });
    mockListHTMLPending.mockResolvedValue({
      artifactId: 'art-12164',
      currentSeq: 2,
      items: [],
    });
    panel = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
    document.body.appendChild(panel);
  });

  afterEach(() => {
    panel.remove();
  });

  it('omits zero reply counts and places positive reply counts at the bottom right', async () => {
    const t0 = makeSummary('t-0', 'Zero replies', { replyCount: 0 });
    const t1 = makeSummary('t-1', 'One reply', { replyCount: 1 });
    const t3 = makeSummary('t-3', 'Three replies', { replyCount: 3 });
    mockGetHTMLDiscussion.mockResolvedValue(makeDiscussion([t0, t1, t3]));

    panel.artifactId = 'art-12164';
    panel.viewedSeq = 2;
    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelectorAll('[data-thread-id]').length).toBe(3);
    });

    const card0 = panel.shadowRoot!.querySelector('[data-thread-id="t-0"]')!;
    const card1 = panel.shadowRoot!.querySelector('[data-thread-id="t-1"]')!;
    const card3 = panel.shadowRoot!.querySelector('[data-thread-id="t-3"]')!;

    expect(card0.querySelector('[data-reply-count]')).toBeNull();
    expect(card0.textContent).not.toContain('0 replies');
    expect(card1.querySelector('.card-footer [data-reply-count]')?.textContent?.trim()).toBe(
      '1 reply'
    );
    expect(card3.querySelector('.card-footer [data-reply-count]')?.textContent?.trim()).toBe(
      '3 replies'
    );
  });

  it('renders flat detail without nested card outlines and co-locates Reply + Close thread after last message', async () => {
    const t1 = makeSummary('t-1', 'Check pricing tier', { replyCount: 1 });
    mockGetHTMLDiscussion.mockResolvedValue(makeDiscussion([t1]));
    mockGetHTMLThread.mockResolvedValue(makeDetail('t-1', 'Check pricing tier'));

    panel.artifactId = 'art-12164';
    panel.viewedSeq = 2;
    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-thread-id="t-1"]')).not.toBeNull();
    });

    await panel.selectThreadById('t-1');
    await panel.updateComplete;

    const detail = panel.shadowRoot!.querySelector('[data-active-thread="t-1"]')!;
    expect(detail.classList.contains('thread-detail')).toBe(true);
    expect(detail.classList.contains('card')).toBe(false);
    const msg = detail.querySelector('[data-comment-id="c-t-1"]')!;
    expect(msg.classList.contains('thread-message')).toBe(true);
    expect(msg.classList.contains('card')).toBe(false);

    const footer = detail.querySelector('[data-detail-footer-actions]')!;
    expect(footer).not.toBeNull();
    expect(footer.textContent).toContain('Reply');
    expect(footer.textContent).toContain('Close thread');
  });

  it('syncs updated.canClose on PATCH close and allows replying to closed threads without PATCH', async () => {
    const t1 = makeSummary('t-1', 'Check pricing tier');
    mockGetHTMLDiscussion.mockResolvedValue(makeDiscussion([t1]));
    mockGetHTMLThread.mockResolvedValue(
      makeDetail('t-1', 'Check pricing tier', { canClose: true })
    );
    mockPatchHTMLThreadState.mockResolvedValue({
      artifactId: 'art-12164',
      revision: 5,
      id: 't-1',
      originalSeq: 1,
      anchor: t1.anchor,
      state: 'closed',
      rev: 2,
      lastActivityAt: '2026-12-19T19:05:00Z',
      closedByKind: 'user',
      closedByRef: 'u-2',
      closedAt: '2026-12-19T19:05:00Z',
      canClose: false,
    });

    panel.artifactId = 'art-12164';
    panel.viewedSeq = 2;
    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelector('[data-thread-id="t-1"]')).not.toBeNull();
    });
    await panel.selectThreadById('t-1');
    await panel.updateComplete;

    // Close thread as non-root reviewer: server returns canClose: false -> Reopen button hidden.
    // Make refreshAll return the closed detail with canClose: false too.
    mockGetHTMLThread.mockResolvedValue(
      makeDetail('t-1', 'Check pricing tier', { state: 'closed', rev: 2, canClose: false })
    );
    const closeBtn = Array.from(
      panel.shadowRoot!.querySelectorAll('[data-detail-footer-actions] sl-button')
    ).find((b) => b.textContent?.includes('Close thread')) as HTMLElement;
    closeBtn.click();

    await vi.waitFor(() => {
      expect(mockPatchHTMLThreadState).toHaveBeenCalledWith('art-12164', 't-1', 1, 'closed');
    });
    await panel.updateComplete;

    const detail = panel.shadowRoot!.querySelector('[data-active-thread="t-1"]')!;
    expect(detail.querySelector('[data-reopen-hint]')?.textContent).toContain(
      'Submitting a reply reopens this thread'
    );
    expect(detail.textContent).not.toContain('Reopen thread');
    expect(detail.textContent).toContain('Reply');
    expect(detail.textContent).toContain('Reply to this');

    // Opening Reply on a closed thread never triggers a PATCH call (INV-12164-6).
    mockPatchHTMLThreadState.mockClear();
    const noteDialog = panel.shadowRoot!.querySelector('scion-review-note-dialog') as unknown as {
      askHTML: ReturnType<typeof vi.fn>;
    };
    const askSpy = vi.fn().mockResolvedValue({ body: 'Reopening reply', mentions: [] });
    noteDialog.askHTML = askSpy;
    mockCreateHTMLPending.mockResolvedValue({
      id: 'pend-reply-1',
      artifactId: 'art-12164',
      startedSeq: 2,
      initialAnchor: { kind: 'reply', file: 'index.html' },
      viewedSeq: 2,
      rev: 1,
      threadId: 't-1',
      body: 'Reopening reply',
      mentions: [],
      createdAt: '2026-12-19T19:06:00Z',
      updatedAt: '2026-12-19T19:06:00Z',
      expiresAt: '2027-01-18T19:06:00Z',
    });

    const replyBtn = Array.from(
      detail.querySelectorAll('[data-detail-footer-actions] sl-button')
    ).find((b) => b.textContent?.trim() === 'Reply') as HTMLElement;
    replyBtn.click();

    await vi.waitFor(() => {
      expect(mockCreateHTMLPending).toHaveBeenCalledTimes(1);
    });
    expect(mockPatchHTMLThreadState).not.toHaveBeenCalled();
    expect(askSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        context: 'Submitting a reply reopens this thread',
      })
    );
  });

  it('opens scoped rail with sanitized heading, excludes private pending from shared count, reconciles off-page IDs, and clears on teardown/revoked/filter', async () => {
    const t1 = makeSummary('t-1', 'Thread one');
    const t2 = makeSummary('t-2', 'Thread two');
    const privatePending: HTMLPendingItem = {
      id: 'p-1',
      artifactId: 'art-12164',
      startedSeq: 2,
      initialAnchor: {
        kind: 'element',
        file: 'index.html',
        tag: 'annual',
        label: 'Annual plan card',
      },
      viewedSeq: 2,
      rev: 1,
      anchor: { kind: 'element', file: 'index.html', tag: 'annual', label: 'Annual plan card' },
      body: 'Private note only for me',
      mentions: [],
      createdAt: '2026-12-19T19:00:00Z',
      updatedAt: '2026-12-19T19:00:00Z',
      expiresAt: '2027-01-18T19:00:00Z',
    };
    mockGetHTMLDiscussion.mockResolvedValue(makeDiscussion([t1, t2]));
    mockListHTMLPending.mockResolvedValue({
      artifactId: 'art-12164',
      currentSeq: 2,
      items: [privatePending],
    });
    // t-offpage exists on Hub; t-missing returns 404 (must be dropped silently).
    mockGetHTMLThread.mockImplementation((_artId: string, tid: string) => {
      if (tid === 't-offpage') return Promise.resolve(makeDetail('t-offpage', 'Off-page thread'));
      return Promise.reject(new Error('not found'));
    });

    panel.artifactId = 'art-12164';
    panel.viewedSeq = 2;
    await vi.waitFor(() => {
      expect(panel.shadowRoot?.querySelectorAll('[data-thread-id]').length).toBe(2);
    });

    // Open target scope with malicious bidi + HTML tag in label, 3 valid + 1 missing thread, and 1 private pending.
    await panel.openTargetScope({
      groupKey: 'tag:annual',
      targetLabel: 'Annual \u202E<img src=x onerror=alert(1)> plan',
      threadIds: ['t-1', 't-2', 't-offpage', 't-missing'],
      pendingIds: ['p-1'],
    });
    await panel.updateComplete;

    const heading = panel.shadowRoot!.querySelector('[data-target-scope-heading]') as HTMLElement;
    expect(heading).not.toBeNull();
    // Shared count is 3 (excludes private pending p-1 and missing t-missing); bidi stripped, HTML escaped as text.
    expect(heading.textContent).toContain('3 threads');
    expect(heading.textContent).not.toContain('\u202E');
    expect(heading.querySelector('img')).toBeNull();
    expect(panel.shadowRoot!.querySelectorAll('[data-thread-id]').length).toBe(3);
    expect(panel.shadowRoot!.querySelectorAll('[data-pending-id="p-1"]').length).toBe(1);

    // No grouping keys or pending IDs serialized to URL or storage (INV-12164-10).
    expect(window.location.search).not.toContain('tag:annual');
    expect(window.location.hash).not.toContain('tag:annual');
    expect(window.location.href).not.toContain('p-1');

    // Explicit SSE revoked clears scope immediately.
    sseCallback?.({ type: 'revoked' });
    await panel.updateComplete;
    expect(panel.shadowRoot!.querySelector('[data-target-scope-heading]')).toBeNull();
  });

  it('computeHTMLOverlay preserves all authorized member IDs before 3-item preview truncation', () => {
    const threads = Array.from({ length: 5 }, (_, i) => makeSummary(`t-${i + 1}`, `Body ${i + 1}`));
    const pending: HTMLPendingItem = {
      id: 'p-1',
      artifactId: 'art-12164',
      startedSeq: 1,
      initialAnchor: {
        kind: 'element',
        file: 'index.html',
        tag: 'annual',
        label: 'Annual plan card',
      },
      viewedSeq: 1,
      rev: 1,
      anchor: { kind: 'element', file: 'index.html', tag: 'annual', label: 'Annual plan card' },
      body: 'Private note',
      mentions: [],
      createdAt: '2026-12-19T19:00:00Z',
      updatedAt: '2026-12-19T19:00:00Z',
      expiresAt: '2027-01-18T19:00:00Z',
    };
    const model = computeHTMLOverlay({
      layout: {
        file: 'index.html',
        tags: [{ tag: 'annual', rect: { x: 20, y: 20, width: 200, height: 80 } }],
        blocks: [],
        ambiguousTags: [],
      },
      currentFile: 'index.html',
      viewedSeq: 1,
      validTargets: [{ tag: 'annual', file: 'index.html', label: 'Annual plan card' }],
      openThreads: threads,
      pendingItems: [pending],
      frameWidth: 640,
      frameHeight: 480,
      selectedThreadId: null,
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: true,
    });

    expect(model.bubbles.length).toBe(1);
    expect(model.bubbles[0].groupKey).toBe('tag:annual');
    expect(model.bubbles[0].sharedCount).toBe(5);
    expect(model.bubbles[0].privateCount).toBe(1);
    expect(model.bubbles[0].threadIds).toEqual(['t-1', 't-2', 't-3', 't-4', 't-5']);
    expect(model.bubbles[0].pendingIds).toEqual(['p-1']);
  });
});
