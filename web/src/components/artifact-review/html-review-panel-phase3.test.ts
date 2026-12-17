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
} from '../../client/artifacts-html.js';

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
import { HTMLDiscussionAPIError } from '../../client/artifacts-html.js';

function makeDiscussion(overrides: Partial<HTMLDiscussionResponse> = {}): HTMLDiscussionResponse {
  return {
    artifactId: 'art-1',
    revision: 3,
    currentSeq: 2,
    viewedSeq: 2,
    allowedActions: { canComment: true, canSubmit: true, canClose: true },
    targets: [{ tag: 'card', file: 'index.html', label: 'Pricing Card' }],
    threads: [
      {
        id: 'thread-1',
        originalSeq: 1,
        anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
        followingTag: 'card',
        followingFromSeq: 1,
        state: 'open',
        attachment: 'attached',
        rev: 1,
        lastActivityAt: '2026-12-17T10:00:00Z',
        canClose: true,
        replyCount: 1,
        root: {
          id: 'c-1',
          threadId: 'thread-1',
          ordinal: 1,
          startedSeq: 1,
          viewedSeq: 1,
          authorKind: 'user',
          authorRef: 'u-1',
          authorDisplayName: 'Ada',
          body: 'Show renewal date',
          mentions: [],
          composedAt: '2026-12-17T10:00:00Z',
          postedAt: '2026-12-17T10:00:00Z',
        },
      },
    ],
    ...overrides,
  };
}

function makeThreadDetail(
  overrides: Partial<HTMLThreadDetailResponse> = {}
): HTMLThreadDetailResponse {
  return {
    artifactId: 'art-1',
    revision: 3,
    currentSeq: 2,
    viewedSeq: 2,
    id: 'thread-1',
    originalSeq: 1,
    anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
    followingTag: 'card',
    followingFromSeq: 1,
    state: 'open',
    attachment: 'attached',
    rev: 1,
    lastActivityAt: '2026-12-17T10:00:00Z',
    canClose: true,
    comments: [
      {
        id: 'c-1',
        threadId: 'thread-1',
        ordinal: 1,
        startedSeq: 1,
        viewedSeq: 1,
        authorKind: 'user',
        authorRef: 'u-1',
        authorDisplayName: 'Ada',
        body: 'Show renewal date',
        mentions: [],
        composedAt: '2026-12-17T10:00:00Z',
        postedAt: '2026-12-17T10:00:00Z',
      },
      {
        id: 'c-2',
        threadId: 'thread-1',
        ordinal: 2,
        replyToId: 'c-1',
        startedSeq: 2,
        viewedSeq: 2,
        authorKind: 'user',
        authorRef: 'u-2',
        authorDisplayName: 'Bo',
        body: 'Agreed, adding it now',
        mentions: [],
        composedAt: '2026-12-17T10:05:00Z',
        postedAt: '2026-12-17T10:05:00Z',
      },
    ],
    hasMore: false,
    ...overrides,
  };
}

function makePending(overrides: Partial<HTMLPendingItem> = {}): HTMLPendingItem {
  return {
    id: 'pend-1',
    artifactId: 'art-1',
    startedSeq: 2,
    initialAnchor: {
      kind: 'element',
      file: 'index.html',
      tag: 'card',
      label: 'Pricing Card',
      excerpt: 'Old excerpt',
    },
    viewedSeq: 2,
    rev: 1,
    anchor: {
      kind: 'element',
      file: 'index.html',
      tag: 'card',
      label: 'Pricing Card',
      excerpt: 'Old excerpt',
    },
    body: 'Pending root comment',
    mentions: [],
    matchStatus: 'matched',
    currentTargetLabel: 'Pricing Card v2',
    currentTargetFile: 'index.html',
    createdAt: '2026-12-17T10:00:00Z',
    updatedAt: '2026-12-17T10:00:00Z',
    expiresAt: '2027-01-16T10:00:00Z',
    ...overrides,
  };
}

async function mountPanel(
  discussion = makeDiscussion(),
  pendingItems: HTMLPendingItem[] = [],
  currentSeq = discussion.currentSeq
): Promise<ScionHtmlReviewPanel> {
  mockGetHTMLDiscussion.mockResolvedValue(discussion);
  mockListHTMLPending.mockResolvedValue({
    artifactId: discussion.artifactId,
    currentSeq,
    items: pendingItems,
  });
  mockSubscribe.mockReturnValue({ close: vi.fn() });

  const el = document.createElement('scion-html-review-panel') as ScionHtmlReviewPanel;
  el.artifactId = discussion.artifactId;
  el.viewedSeq = discussion.viewedSeq;
  el.ownerLabel = 'Owner Agent';
  document.body.appendChild(el);

  await vi.waitFor(() => {
    expect(mockGetHTMLDiscussion).toHaveBeenCalled();
    expect(el.shadowRoot?.querySelector('.gutter')).toBeTruthy();
  });
  await el.updateComplete;
  return el;
}

describe('scion-html-review-panel Phase 3', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders reload recovery banner for saved pending items and discards atomically after confirmation', async () => {
    const p1 = makePending({ id: 'pend-1', body: 'First draft', rev: 1 });
    const p2 = makePending({ id: 'pend-2', body: 'Second draft', rev: 2 });
    mockDiscardHTMLPending.mockResolvedValue(undefined);

    const el = await mountPanel(makeDiscussion(), [p1, p2]);
    const banner = el.shadowRoot!.querySelector('[aria-label="Recovered pending comments"]');
    expect(banner).toBeTruthy();
    expect(banner!.textContent!.replace(/\s+/g, ' ')).toContain(
      'Recovered 2 saved pending comments'
    );
    expect(el.shadowRoot!.textContent).toContain('Submit 2');
    expect(el.shadowRoot!.textContent).toContain('Expires');

    // Click Discard in recovery banner -> requires second confirmation step.
    const discardBtn = Array.from(banner!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Discard'
    );
    expect(discardBtn).toBeTruthy();
    (discardBtn as HTMLElement).click();
    await el.updateComplete;

    const confirmBtn = Array.from(banner!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Confirm discard all'
    );
    expect(confirmBtn).toBeTruthy();
    (confirmBtn as HTMLElement).click();

    await vi.waitFor(() => {
      expect(mockDiscardHTMLPending).toHaveBeenCalledWith('art-1', [
        { id: 'pend-1', expectedRev: 1 },
        { id: 'pend-2', expectedRev: 2 },
      ]);
    });
    await el.updateComplete;
    expect(el.hasPendingWork).toBe(false);
  });

  it('shows earlier-version warning, side-by-side compare, Keep on vN, and submits version groups separately', async () => {
    const pV1 = makePending({
      id: 'pend-v1',
      startedSeq: 1,
      viewedSeq: 1,
      rev: 1,
      body: 'Comment from v1',
    });
    const pV2 = makePending({
      id: 'pend-v2',
      startedSeq: 2,
      viewedSeq: 2,
      rev: 1,
      body: 'Comment on v2',
    });
    mockSubmitHTMLDiscussion.mockResolvedValue({
      commentIds: ['c'],
      threadIds: ['t'],
      revision: 4,
      viewedSeq: 1,
      delivery: 'queued',
    });

    const el = await mountPanel(makeDiscussion({ currentSeq: 2, viewedSeq: 2 }), [pV1, pV2], 2);

    const warnBadge = el.shadowRoot!.querySelector('[data-earlier-warning="pend-v1"]');
    expect(warnBadge).toBeTruthy();
    expect(warnBadge!.textContent).toContain('Started on v1 · Check against v2');

    // Toggle Compare side-by-side view.
    const cardV1 = el.shadowRoot!.querySelector('[data-pending-id="pend-v1"]')!;
    const compareBtn = Array.from(cardV1.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Compare'
    );
    expect(compareBtn).toBeTruthy();
    (compareBtn as HTMLElement).click();
    await el.updateComplete;
    const compareGrid = el.shadowRoot!.querySelector('[data-compare-id="pend-v1"]');
    expect(compareGrid).toBeTruthy();
    expect(compareGrid!.textContent).toContain('Original (v1)');
    expect(compareGrid!.textContent).toContain('Current (v2)');

    // Stub submitDialog.askHTMLPreview to auto-confirm.
    const submitDialog = el.shadowRoot!.querySelector('scion-review-submit-dialog') as unknown as {
      askHTMLPreview: ReturnType<typeof vi.fn>;
    };
    submitDialog.askHTMLPreview = vi.fn().mockResolvedValue(true);

    // Submitting before acknowledging pV1 blocks with an actionable error.
    const submitBtn = Array.from(el.shadowRoot!.querySelectorAll('.toolbar sl-button')).find((b) =>
      b.textContent?.includes('Submit 2')
    );
    expect(submitBtn).toBeTruthy();
    (submitBtn as HTMLElement).click();
    await el.updateComplete;
    expect(mockSubmitHTMLDiscussion).not.toHaveBeenCalled();
    expect(el.shadowRoot!.textContent).toContain('Check 1 earlier-version item against v2');

    // Click Keep on v1 to acknowledge.
    const keepBtn = Array.from(cardV1.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Keep on v1')
    );
    expect(keepBtn).toBeTruthy();
    (keepBtn as HTMLElement).click();
    await el.updateComplete;

    // Now submit: submits v1 group first (with checkedAgainstSeq: 2), then v2 group separately.
    (submitBtn as HTMLElement).click();
    await vi.waitFor(() => {
      expect(mockSubmitHTMLDiscussion).toHaveBeenCalledTimes(2);
    });
    expect(mockSubmitHTMLDiscussion.mock.calls[0][1]).toMatchObject({
      viewedSeq: 1,
      expectedCurrentSeq: 2,
      items: [{ id: 'pend-v1', expectedRev: 1, checkedAgainstSeq: 2 }],
    });
    expect(mockSubmitHTMLDiscussion.mock.calls[1][1]).toMatchObject({
      viewedSeq: 2,
      expectedCurrentSeq: 2,
      items: [{ id: 'pend-v2', expectedRev: 1 }],
    });
  });

  it('displays reply quotes, pending replies in context beneath thread, and toggles close/reopen + filters', async () => {
    const pReply = makePending({
      id: 'pend-reply',
      threadId: 'thread-1',
      replyToId: 'c-1',
      body: 'My private reply',
    });
    delete pReply.anchor;
    mockGetHTMLThread.mockResolvedValue(makeThreadDetail());
    mockPatchHTMLThreadState.mockResolvedValue({
      artifactId: 'art-1',
      revision: 4,
      id: 'thread-1',
      originalSeq: 1,
      anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
      state: 'closed',
      rev: 2,
      lastActivityAt: '2026-12-17T10:00:00Z',
      canClose: true,
    });

    const el = await mountPanel(makeDiscussion(), [pReply]);

    // Open thread-1.
    const threadBtn = el.shadowRoot!.querySelector('.thread-btn') as HTMLElement;
    expect(threadBtn).toBeTruthy();
    threadBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-active-thread="thread-1"]')).toBeTruthy();
    });
    await el.updateComplete;

    // Reply quote + Jump link + pending reply shown in context beneath thread.
    const threadEl = el.shadowRoot!.querySelector('[data-active-thread="thread-1"]')!;
    expect(threadEl.textContent).toContain('Show renewal date');
    expect(threadEl.querySelector('.jump-link')).toBeTruthy();
    expect(threadEl.querySelector('[data-pending-id="pend-reply"]')).toBeTruthy();

    // Close thread.
    const closeBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Close thread'
    );
    expect(closeBtn).toBeTruthy();
    (closeBtn as HTMLElement).click();
    await vi.waitFor(() => {
      expect(mockPatchHTMLThreadState).toHaveBeenCalledWith('art-1', 'thread-1', 1, 'closed');
    });

    // Switch to Closed and Mine filters.
    const filterBtns = Array.from(el.shadowRoot!.querySelectorAll('.filter-btn'));
    const closedBtn = filterBtns.find((b) => b.textContent?.trim() === 'Closed') as HTMLElement;
    const mineBtn = filterBtns.find((b) => b.textContent?.trim() === 'Mine') as HTMLElement;
    expect(closedBtn).toBeTruthy();
    expect(mineBtn).toBeTruthy();

    closedBtn.click();
    await vi.waitFor(() => {
      expect(mockGetHTMLDiscussion).toHaveBeenLastCalledWith('art-1', 2, {
        state: 'closed',
        mine: false,
      });
    });
    mineBtn.click();
    await vi.waitFor(() => {
      expect(mockGetHTMLDiscussion).toHaveBeenLastCalledWith('art-1', 2, {
        state: 'closed',
        mine: true,
      });
    });
  });

  it('handles intentional leave prompt, failed submit stays in place, and registers beforeunload', async () => {
    const p1 = makePending({ id: 'pend-1', body: 'Keep me safe' });
    const el = await mountPanel(makeDiscussion(), [p1]);

    // beforeunload triggers native leave warning while pending work exists.
    const ev = new Event('beforeunload', { cancelable: true }) as BeforeUnloadEvent;
    window.dispatchEvent(ev);
    expect(ev.defaultPrevented).toBe(true);

    // Stub submitDialog to confirm, but submit API fails with 409 stale_publication -> user stays in place!
    const submitDialog = el.shadowRoot!.querySelector('scion-review-submit-dialog') as unknown as {
      askHTMLPreview: ReturnType<typeof vi.fn>;
    };
    submitDialog.askHTMLPreview = vi.fn().mockResolvedValue(true);
    mockSubmitHTMLDiscussion.mockRejectedValueOnce(
      new HTMLDiscussionAPIError(409, 'stale_publication', 'newer publication exists', {
        currentSeq: 3,
      })
    );

    const leavePromise = el.requestLeave('collapse');
    await el.updateComplete;

    const dialog = el.shadowRoot!.querySelector('[aria-label="Pending comments"]')!;
    expect(dialog).toBeTruthy();
    const submitLeaveBtn = Array.from(dialog.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Submit and leave'
    );
    expect(submitLeaveBtn).toBeTruthy();
    (submitLeaveBtn as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.textContent).toContain('A newer publication (v3) exists');
    });
    // Prompt remains open (user stayed in place).
    expect(el.shadowRoot!.querySelector('[aria-label="Pending comments"]')).toBeTruthy();

    // Choosing "Keep private and leave" resolves true and preserves pending work.
    const keepLeaveBtn = Array.from(dialog.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Keep private and leave'
    );
    expect(keepLeaveBtn).toBeTruthy();
    (keepLeaveBtn as HTMLElement).click();
    await expect(leavePromise).resolves.toBe(true);
    expect(el.hasPendingWork).toBe(true);
  });

  it('distinguishes unsaved failed text from confirmed items and supports retry save', async () => {
    mockCreateHTMLPending
      .mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValueOnce(makePending({ id: 'pend-saved', body: 'Saved after retry' }));

    const el = await mountPanel(makeDiscussion(), []);
    const noteDialog = el.shadowRoot!.querySelector('scion-review-note-dialog') as unknown as {
      askHTML: ReturnType<typeof vi.fn>;
    };
    noteDialog.askHTML = vi.fn().mockResolvedValue({ body: 'Saved after retry' });

    await el.handleFrameSelection({
      selectionKind: 'element',
      file: 'index.html',
      tag: 'card',
      excerpt: 'Card text',
      rects: [],
    });
    await el.updateComplete;

    const unsavedCard = el.shadowRoot!.querySelector('[data-unsaved-draft="true"]');
    expect(unsavedCard).toBeTruthy();
    expect(unsavedCard!.textContent).toContain('Unsaved · save failed');
    expect(unsavedCard!.textContent).toContain('offline');

    const retryBtn = Array.from(unsavedCard!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Retry save'
    );
    expect(retryBtn).toBeTruthy();
    (retryBtn as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-unsaved-draft="true"]')).toBeNull();
      expect(el.shadowRoot!.querySelector('[data-pending-id="pend-saved"]')).toBeTruthy();
    });
  });

  it('clears stale close metadata on activeThread when reopening a closed thread', async () => {
    const closedDetail = makeThreadDetail({
      state: 'closed',
      rev: 2,
      closedByKind: 'user',
      closedByRef: 'u-1',
      closedAt: '2026-12-17T11:00:00Z',
    });
    const reopenedDetail = makeThreadDetail({ state: 'open', rev: 3 });
    mockGetHTMLThread.mockResolvedValueOnce(closedDetail).mockResolvedValueOnce(reopenedDetail);
    mockPatchHTMLThreadState.mockResolvedValueOnce({
      artifactId: 'art-1',
      revision: 5,
      id: 'thread-1',
      originalSeq: 1,
      anchor: { kind: 'element', file: 'index.html', tag: 'card', label: 'Pricing Card' },
      state: 'open',
      rev: 3,
      lastActivityAt: '2026-12-17T10:00:00Z',
      canClose: true,
    });

    const el = await mountPanel(makeDiscussion(), []);
    const threadBtn = el.shadowRoot!.querySelector('.thread-btn') as HTMLElement;
    threadBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-active-thread="thread-1"]')).toBeTruthy();
    });
    await el.updateComplete;

    // Pause the subsequent refreshAll getHTMLThread so we assert the immediate state update from toggleThreadState.
    let releaseRefresh!: (v: HTMLThreadDetailResponse) => void;
    mockGetHTMLThread.mockReset();
    mockGetHTMLThread.mockReturnValueOnce(
      new Promise<HTMLThreadDetailResponse>((resolve) => {
        releaseRefresh = resolve;
      })
    );

    const reopenBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Reopen thread'
    );
    expect(reopenBtn).toBeTruthy();
    (reopenBtn as HTMLElement).click();

    await vi.waitFor(() => {
      expect(mockPatchHTMLThreadState).toHaveBeenCalledWith('art-1', 'thread-1', 2, 'open');
      const active = (el as unknown as { activeThread: HTMLThreadDetailResponse | null })
        .activeThread;
      expect(active?.state).toBe('open');
      expect(active?.closedByKind).toBeUndefined();
      expect(active?.closedByRef).toBeUndefined();
      expect(active?.closedAt).toBeUndefined();
    });

    releaseRefresh(reopenedDetail);
  });
});
