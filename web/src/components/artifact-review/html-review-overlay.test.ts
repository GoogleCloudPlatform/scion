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

import { describe, it, expect } from 'vitest';
import {
  clampPopoverPosition,
  computeHTMLOverlay,
  computeTextRangeRects,
  disambiguateOverlayItems,
  formatHTMLAuthorLabel,
  formatHTMLOpeningExcerpt,
} from './html-review-overlay.js';
import type { HTMLVisibleLayoutEvent } from './html-review-bridge.js';
import type {
  HTMLPendingItem,
  HTMLReviewTarget,
  HTMLThreadSummaryDTO,
} from '../../client/artifacts-html.js';

function makeThread(overrides: Partial<HTMLThreadSummaryDTO> = {}): HTMLThreadSummaryDTO {
  return {
    id: 't-1',
    state: 'open',
    originalSeq: 1,
    attachment: 'attached',
    rev: 1,
    lastActivityAt: '2026-12-18T12:00:00Z',
    anchor: {
      kind: 'element',
      file: 'index.html',
      tag: 'pricing-annual',
      label: 'Annual plan',
    },
    replyCount: 0,
    root: {
      id: 'c-1',
      threadId: 't-1',
      ordinal: 1,
      startedSeq: 1,
      viewedSeq: 1,
      authorKind: 'user',
      authorRef: 'user-1',
      authorDisplayName: 'Ada',
      body: 'Looks good on annual plan.',
      mentions: [],
      composedAt: '2026-12-18T12:00:00Z',
      postedAt: '2026-12-18T12:00:00Z',
    },
    ...overrides,
  };
}

function makePending(overrides: Partial<HTMLPendingItem> = {}): HTMLPendingItem {
  return {
    id: 'p-1',
    artifactId: 'art-1',
    startedSeq: 1,
    viewedSeq: 1,
    rev: 1,
    initialAnchor: {
      kind: 'element',
      file: 'index.html',
      tag: 'pricing-annual',
      label: 'Annual plan',
    },
    anchor: {
      kind: 'element',
      file: 'index.html',
      tag: 'pricing-annual',
      label: 'Annual plan',
    },
    body: 'Private note on annual plan',
    mentions: [],
    createdAt: '2026-12-18T12:00:00Z',
    updatedAt: '2026-12-18T12:00:00Z',
    expiresAt: '2027-01-17T12:00:00Z',
    matchStatus: 'matched',
    ...overrides,
  };
}

const BASE_TARGETS: HTMLReviewTarget[] = [
  { tag: 'pricing-annual', file: 'index.html', label: 'Annual plan' },
  { tag: 'pricing-monthly', file: 'index.html', label: 'Monthly plan' },
];

const BASE_LAYOUT: HTMLVisibleLayoutEvent = {
  file: 'index.html',
  tags: [
    { tag: 'pricing-annual', rect: { x: 20, y: 40, width: 260, height: 120 }, elementPath: [1, 0] },
    {
      tag: 'pricing-monthly',
      rect: { x: 300, y: 40, width: 260, height: 120 },
      elementPath: [1, 1],
    },
  ],
  blocks: [
    {
      elementPath: [1, 1, 1],
      rect: { x: 310, y: 80, width: 240, height: 40 },
      nearestTag: 'pricing-monthly',
      text: '$12 / seat / month, billed monthly with flexible seat counts.',
      lines: [
        { start: 0, end: 30, x: 310, y: 80, width: 240, height: 18 },
        { start: 30, end: 61, x: 310, y: 100, width: 220, height: 18 },
      ],
    },
    {
      elementPath: [1, 2],
      rect: { x: 20, y: 200, width: 540, height: 90 },
      text: 'Untagged callout content',
      lines: [{ start: 0, end: 24, x: 20, y: 220, width: 200, height: 18 }],
    },
  ],
  ambiguousTags: [],
};

describe('html-review-overlay', () => {
  it('matches tagged, untagged, and multiline text targets simultaneously and separates private from shared counts', () => {
    const taggedThread = makeThread({ id: 't-tag' });
    const textThread = makeThread({
      id: 't-text',
      anchor: {
        kind: 'text',
        file: 'index.html',
        elementPath: [1, 1, 1],
        quote: 'billed monthly with flexible',
        startOffset: 20,
        endOffset: 48,
      },
      root: {
        ...makeThread().root,
        id: 'c-text',
        threadId: 't-text',
        body: 'Clarify billing cadence',
      },
    });
    const untaggedPending = makePending({
      id: 'p-untagged',
      anchor: {
        kind: 'element',
        file: 'index.html',
        elementPath: [1, 2],
        excerpt: 'Untagged callout',
      },
      body: 'Add a tag here',
    });
    const privateReply = makePending({
      id: 'p-reply',
      threadId: 't-tag',
      body: 'Private follow-up',
    });
    delete privateReply.anchor;

    const model = computeHTMLOverlay({
      layout: BASE_LAYOUT,
      currentFile: 'index.html',
      viewedSeq: 1,
      validTargets: BASE_TARGETS,
      openThreads: [taggedThread, textThread],
      pendingItems: [untaggedPending, privateReply],
      frameWidth: 800,
      frameHeight: 600,
      selectedThreadId: 't-text',
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: true,
    });

    expect(model.marks).toHaveLength(3);
    const textMark = model.marks.find((m) => m.kind === 'text');
    expect(textMark).toBeDefined();
    // Multiline selection spanning line 1 (20..30) and line 2 (30..48) yields 2 line rects.
    expect(textMark!.rects).toHaveLength(2);
    expect(textMark!.emphasized).toBe('selected');

    const untaggedMark = model.marks.find((m) => m.kind === 'untagged');
    expect(untaggedMark).toBeDefined();
    expect(untaggedMark!.isPrivateOnly).toBe(true);

    const taggedBubble = model.bubbles.find((b) => b.id === 'tag:pricing-annual');
    expect(taggedBubble).toBeDefined();
    // INV-14: private reply is NOT merged into sharedCount.
    expect(taggedBubble!.sharedCount).toBe(1);
    expect(taggedBubble!.privateCount).toBe(1);
  });

  it('verifies tags against Hub validTargets and rejects ambiguous or unlisted tags (INV-5)', () => {
    const unlistedThread = makeThread({
      id: 't-unlisted',
      anchor: { kind: 'element', file: 'index.html', tag: 'spoofed-tag' },
    });
    const ambiguousThread = makeThread({
      id: 't-ambig',
      anchor: { kind: 'element', file: 'index.html', tag: 'pricing-annual' },
    });

    const layout: HTMLVisibleLayoutEvent = {
      ...BASE_LAYOUT,
      tags: [
        ...BASE_LAYOUT.tags,
        { tag: 'spoofed-tag', rect: { x: 10, y: 10, width: 50, height: 50 } },
      ],
      ambiguousTags: ['pricing-annual'],
    };

    const model = computeHTMLOverlay({
      layout,
      currentFile: 'index.html',
      viewedSeq: 1,
      validTargets: BASE_TARGETS,
      openThreads: [unlistedThread, ambiguousThread],
      pendingItems: [],
      frameWidth: 800,
      frameHeight: 600,
      selectedThreadId: null,
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: true,
    });

    expect(model.marks).toHaveLength(0);
    expect(model.bubbles).toHaveLength(0);
  });

  it('verifies moved durable text ranges on later versions and falls back to tagged element on quote change (INV-5)', () => {
    const movedExact = makeThread({
      id: 't-moved',
      originalSeq: 1,
      followingTag: 'pricing-monthly',
      anchor: {
        kind: 'text',
        file: 'index.html',
        tag: 'pricing-monthly',
        quote: 'billed monthly',
        prefix: 'month, ',
        suffix: ' with',
        startOffset: 0,
        endOffset: 14,
      },
    });
    const changedQuote = makeThread({
      id: 't-changed',
      originalSeq: 1,
      followingTag: 'pricing-annual',
      anchor: {
        kind: 'text',
        file: 'index.html',
        tag: 'pricing-annual',
        quote: 'old deleted copy',
        startOffset: 0,
        endOffset: 16,
      },
    });

    const model = computeHTMLOverlay({
      layout: BASE_LAYOUT,
      currentFile: 'index.html',
      viewedSeq: 2,
      validTargets: BASE_TARGETS,
      openThreads: [movedExact, changedQuote],
      pendingItems: [],
      frameWidth: 800,
      frameHeight: 600,
      selectedThreadId: null,
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: true,
    });

    const textMark = model.marks.find((m) => m.kind === 'text');
    expect(textMark).toBeDefined();
    expect(textMark!.threadIds).toEqual(['t-moved']);

    const fallbackMark = model.marks.find((m) => m.kind === 'tagged');
    expect(fallbackMark).toBeDefined();
    expect(fallbackMark!.threadIds).toEqual(['t-changed']);
    const fallbackBubble = model.bubbles.find((b) => b.id === 'tag:pricing-annual');
    expect(fallbackBubble?.items[0].quoteChanged).toBe(true);
  });

  it('hides persistent marks when showFeedback is false while revealing hovered/selected targets', () => {
    const t1 = makeThread({ id: 't-1' });
    const t2 = makeThread({
      id: 't-2',
      anchor: { kind: 'element', file: 'index.html', tag: 'pricing-monthly', label: 'Monthly' },
    });

    const model = computeHTMLOverlay({
      layout: BASE_LAYOUT,
      currentFile: 'index.html',
      viewedSeq: 1,
      validTargets: BASE_TARGETS,
      openThreads: [t1, t2],
      pendingItems: [],
      frameWidth: 800,
      frameHeight: 600,
      selectedThreadId: 't-2',
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: false,
    });

    expect(model.bubbles).toHaveLength(0);
    expect(model.marks).toHaveLength(1);
    expect(model.marks[0].threadIds).toEqual(['t-2']);
    expect(model.marks[0].emphasized).toBe('selected');
  });

  it('clamps extreme coordinates inside frame bounds, strips bidi/control chars, and caps boxes at 100 (INV-11, INV-12, INV-14)', () => {
    const extremeLayout: HTMLVisibleLayoutEvent = {
      file: 'index.html',
      tags: [
        {
          tag: 'pricing-annual',
          rect: { x: -9999, y: -9999, width: 99999, height: 99999 },
        },
      ],
      blocks: [],
      ambiguousTags: [],
    };
    const maliciousThread = makeThread({
      id: 't-xss',
      anchor: {
        kind: 'element',
        file: 'index.html',
        tag: 'pricing-annual',
        label: 'Plan \u202E<img src=x onerror=alert(1)>',
      },
      root: {
        ...makeThread().root,
        authorDisplayName: 'Mallory\u202E',
        body: 'Check \u202E<b>bold</b>',
      },
    });

    const model = computeHTMLOverlay({
      layout: extremeLayout,
      currentFile: 'index.html',
      viewedSeq: 1,
      validTargets: BASE_TARGETS,
      openThreads: [maliciousThread],
      pendingItems: [],
      frameWidth: 640,
      frameHeight: 480,
      selectedThreadId: null,
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: true,
    });

    expect(model.bubbles).toHaveLength(1);
    const b = model.bubbles[0];
    expect(b.left).toBeGreaterThanOrEqual(6);
    expect(b.left).toBeLessThanOrEqual(640 - 44 - 6);
    expect(b.top).toBeGreaterThanOrEqual(6);
    expect(b.top).toBeLessThanOrEqual(480 - 24 - 6);
    expect(b.targetLabel).not.toContain('\u202E');
    expect(b.items[0].authorLabel).toBe('Mallory');
    expect(b.items[0].snippet).not.toContain('\u202E');

    const pop = clampPopoverPosition(b.left, b.top, 640, 480, 260, 160);
    expect(pop.left).toBeGreaterThanOrEqual(6);
    expect(pop.left + 260).toBeLessThanOrEqual(640 - 6);
    expect(pop.top).toBeGreaterThanOrEqual(6);
    expect(pop.top + 160).toBeLessThanOrEqual(480 - 6);

    // computeTextRangeRects interpolation check.
    const lineRects = computeTextRangeRects(BASE_LAYOUT.blocks[0], 0, 15);
    expect(lineRects).toHaveLength(1);
    expect(lineRects[0].width).toBe(120);
  });

  it('uses human-readable multi-thread labels without exposing authorRef or thread IDs', () => {
    const rawUserUid = '9f4a2e10-8b77-4b66-a555-1234567890ab';
    const rawAgentUid = 'agent-uuid-7777-8888';

    // Missing authorDisplayName falls back to Reviewer / Agent, never authorRef.
    expect(formatHTMLAuthorLabel('', 'user')).toBe('Reviewer');
    expect(formatHTMLAuthorLabel('   ', 'agent')).toBe('Agent');
    expect(formatHTMLAuthorLabel('Ada Lovelace', 'user')).toBe('Ada Lovelace');
    expect(formatHTMLOpeningExcerpt('  Line 1\n\tLine 2  ', 80)).toBe('Line 1 Line 2');

    const tNoNameUser = makeThread({
      id: 'thread-uuid-1111',
      root: {
        ...makeThread().root,
        id: 'c-1',
        threadId: 'thread-uuid-1111',
        authorKind: 'user',
        authorRef: rawUserUid,
        authorDisplayName: '',
        body: 'Check renewal terms',
      },
    });
    const { authorDisplayName: _omit, ...baseRootNoName } = makeThread().root;
    const tNoNameAgent = makeThread({
      id: 'thread-uuid-2222',
      root: {
        ...baseRootNoName,
        id: 'c-2',
        threadId: 'thread-uuid-2222',
        authorKind: 'agent',
        authorRef: rawAgentUid,
        body: 'Updated copy for v2',
      },
    });
    const tDup1 = makeThread({
      id: 'thread-uuid-3333',
      root: {
        ...makeThread().root,
        id: 'c-3',
        threadId: 'thread-uuid-3333',
        authorKind: 'user',
        authorRef: 'u-ada-1',
        authorDisplayName: 'Ada',
        body: 'Please verify pricing',
      },
    });
    const tDup2 = makeThread({
      id: 'thread-uuid-4444',
      root: {
        ...makeThread().root,
        id: 'c-4',
        threadId: 'thread-uuid-4444',
        authorKind: 'user',
        authorRef: 'u-ada-2',
        authorDisplayName: 'Ada',
        body: 'Please verify pricing',
      },
    });
    const privateNote = makePending({
      id: 'pending-uuid-5555',
      body: 'Private follow-up note',
    });

    const model = computeHTMLOverlay({
      layout: BASE_LAYOUT,
      currentFile: 'index.html',
      viewedSeq: 1,
      validTargets: BASE_TARGETS,
      openThreads: [tNoNameUser, tNoNameAgent, tDup1, tDup2],
      pendingItems: [privateNote],
      frameWidth: 800,
      frameHeight: 600,
      selectedThreadId: null,
      selectedPendingId: null,
      hoveredThreadId: null,
      hoveredPendingId: null,
      showFeedback: true,
    });

    const bubble = model.bubbles.find((b) => b.id === 'tag:pricing-annual');
    expect(bubble).toBeDefined();
    expect(bubble!.items).toHaveLength(5);

    const byId = new Map(bubble!.items.map((it) => [it.id, it]));
    expect(byId.get('thread-uuid-1111')?.authorLabel).toBe('Reviewer');
    expect(byId.get('thread-uuid-1111')?.snippet).toBe('Check renewal terms');
    expect(byId.get('thread-uuid-2222')?.authorLabel).toBe('Agent');
    expect(byId.get('thread-uuid-3333')?.authorLabel).toBe('Ada (#1)');
    expect(byId.get('thread-uuid-4444')?.authorLabel).toBe('Ada (#2)');
    expect(byId.get('pending-uuid-5555')?.authorLabel).toBe('Pending · only you');

    // No raw authorRef or thread ID leaks into any visible label.
    for (const item of bubble!.items) {
      expect(item.authorLabel).not.toContain(rawUserUid);
      expect(item.authorLabel).not.toContain(rawAgentUid);
      expect(item.authorLabel).not.toContain('thread-uuid');
      expect(item.snippet).not.toContain(rawUserUid);
    }

    // Reordering input preserves internal id mapping cleanly.
    const reordered = disambiguateOverlayItems([
      {
        kind: 'thread',
        id: 'thread-b',
        authorLabel: 'Ada',
        snippet: 'Same',
        targetLabel: 'Annual plan',
      },
      {
        kind: 'thread',
        id: 'thread-a',
        authorLabel: 'Ada',
        snippet: 'Same',
        targetLabel: 'Annual plan',
      },
    ]);
    expect(reordered[0]).toMatchObject({ id: 'thread-b', authorLabel: 'Ada (#1)' });
    expect(reordered[1]).toMatchObject({ id: 'thread-a', authorLabel: 'Ada (#2)' });
  });
});
