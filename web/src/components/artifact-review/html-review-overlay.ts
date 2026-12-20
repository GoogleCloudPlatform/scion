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
 * Trusted parent-side persistent overlay engine for HTML artifact reviews
 * (ptone/scion#12091, design §Visible feedback in Review).
 *
 * Matches open shared threads and private pending items locally against the
 * helper's zero-knowledge visibleLayout snapshot without ever sending comment
 * bodies, reviewer data, or commented-target lists into the sandboxed iframe.
 */

import type {
  HTMLAnchor,
  HTMLPendingItem,
  HTMLReviewTarget,
  HTMLThreadSummaryDTO,
} from '../../client/artifacts-html.js';
import {
  cleanFrameDisplayText,
  findQuoteInBlockText,
  type HTMLHighlightRect,
  type HTMLVisibleLayoutBlock,
  type HTMLVisibleLayoutEvent,
} from './html-review-bridge.js';

const MAX_RENDERED_BOXES = 100;
const BUBBLE_ESTIMATED_WIDTH = 44;
const BUBBLE_ESTIMATED_HEIGHT = 24;
const FRAME_EDGE_PAD = 6;
const CLUSTER_DX = 36;
const CLUSTER_DY = 24;

/**
 * Returns a human-readable author label from the authorized server-resolved
 * display name, falling back to "Agent" or "Reviewer". Never exposes raw
 * identity keys (`authorRef`) or thread IDs.
 */
export function formatHTMLAuthorLabel(authorDisplayName?: string, authorKind?: string): string {
  const cleaned = cleanFrameDisplayText(authorDisplayName ?? '', 48);
  if (cleaned) return cleaned;
  return authorKind === 'agent' ? 'Agent' : 'Reviewer';
}

/**
 * Collapses whitespace and strips control/bidi characters to produce a short
 * plain-text opening excerpt for multi-thread choosers and thread lists.
 */
export function formatHTMLOpeningExcerpt(body?: string, maxLen = 80): string {
  const collapsed = (body ?? '').replace(/\s+/g, ' ').trim();
  if (!collapsed) return '';
  const cleaned = cleanFrameDisplayText(collapsed, maxLen + 1);
  if (cleaned.length <= maxLen) return cleaned;
  return `${cleaned.slice(0, Math.max(1, maxLen - 1)).trimEnd()}…`;
}

/**
 * Appends local ordinals (`(#1)`, `(#2)`, ...) to items whose visible
 * `(authorLabel, snippet)` pair collides within the same target group or
 * bubble. Keeps identity and thread keys strictly internal.
 */
export function disambiguateOverlayItems(items: HTMLOverlayBubbleItem[]): HTMLOverlayBubbleItem[] {
  if (items.length < 2) return items;
  const counts = new Map<string, number>();
  for (const item of items) {
    const key = `${item.authorLabel}\0${item.snippet}`;
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  const seen = new Map<string, number>();
  return items.map((item) => {
    const key = `${item.authorLabel}\0${item.snippet}`;
    if ((counts.get(key) ?? 0) < 2) return item;
    const ordinal = (seen.get(key) ?? 0) + 1;
    seen.set(key, ordinal);
    return {
      ...item,
      authorLabel: `${item.authorLabel} (#${ordinal})`,
    };
  });
}

export type HTMLOverlayEmphasis = 'none' | 'hover' | 'selected';

export interface HTMLOverlayMark {
  key: string;
  kind: 'text' | 'untagged' | 'tagged';
  rects: HTMLHighlightRect[];
  isPrivateOnly: boolean;
  emphasized: HTMLOverlayEmphasis;
  threadIds: string[];
  pendingIds: string[];
}

export interface HTMLOverlayBubbleItem {
  kind: 'thread' | 'pending';
  id: string;
  threadId?: string | undefined;
  authorLabel: string;
  snippet: string;
  targetLabel: string;
  replyCount?: number | undefined;
  quoteChanged?: boolean | undefined;
}

export interface HTMLOverlayBubble {
  id: string;
  groupKey: string;
  left: number;
  top: number;
  sharedCount: number;
  privateCount: number;
  emphasized: HTMLOverlayEmphasis;
  targetLabel: string;
  threadIds: string[];
  pendingIds: string[];
  items: HTMLOverlayBubbleItem[];
}

export interface HTMLOverlayModel {
  marks: HTMLOverlayMark[];
  bubbles: HTMLOverlayBubble[];
}

export interface ComputeHTMLOverlayInput {
  layout: HTMLVisibleLayoutEvent | null;
  currentFile: string;
  viewedSeq: number;
  validTargets: readonly HTMLReviewTarget[];
  openThreads: readonly HTMLThreadSummaryDTO[];
  pendingItems: readonly HTMLPendingItem[];
  frameWidth: number;
  frameHeight: number;
  selectedThreadId: string | null;
  selectedPendingId: string | null;
  hoveredThreadId: string | null;
  hoveredPendingId: string | null;
  showFeedback: boolean;
  /** When true, restricts visible target labels to verified scion-review.json labels and file names only. */
  appVersion?: boolean | undefined;
}

function pathKey(path: readonly number[]): string {
  return path.join('.');
}

function scalarSlice(str: string, startScalar: number, endScalar: number): string {
  const chars = Array.from(str);
  const s = Math.max(0, startScalar);
  const e = Math.min(chars.length, endScalar);
  if (e <= s) return '';
  return chars.slice(s, e).join('');
}

function strongestEmphasis(a: HTMLOverlayEmphasis, b: HTMLOverlayEmphasis): HTMLOverlayEmphasis {
  if (a === 'hover' || b === 'hover') return 'hover';
  if (a === 'selected' || b === 'selected') return 'selected';
  return 'none';
}

function clampRectToFrame(
  rect: HTMLHighlightRect,
  frameWidth: number,
  frameHeight: number
): HTMLHighlightRect | null {
  if (frameWidth <= 0 || frameHeight <= 0) return null;
  const x1 = Math.max(0, Math.min(frameWidth, rect.x));
  const y1 = Math.max(0, Math.min(frameHeight, rect.y));
  const x2 = Math.max(0, Math.min(frameWidth, rect.x + rect.width));
  const y2 = Math.max(0, Math.min(frameHeight, rect.y + rect.height));
  const w = Math.round((x2 - x1) * 100) / 100;
  const h = Math.round((y2 - y1) * 100) / 100;
  if (w <= 0 || h <= 0) return null;
  return {
    x: Math.round(x1 * 100) / 100,
    y: Math.round(y1 * 100) / 100,
    width: w,
    height: h,
  };
}

/**
 * Computes per-line highlight rects for half-open scalar range [startOffset, endOffset)
 * inside a reported visible block.
 */
export function computeTextRangeRects(
  block: HTMLVisibleLayoutBlock,
  startOffset: number,
  endOffset: number
): HTMLHighlightRect[] {
  if (endOffset <= startOffset) return [];
  const lines = block.lines;
  if (!lines || lines.length === 0) {
    return [block.rect];
  }
  const out: HTMLHighlightRect[] = [];
  for (const line of lines) {
    if (line.end <= startOffset || line.start >= endOffset) continue;
    const ovStart = Math.max(line.start, startOffset);
    const ovEnd = Math.min(line.end, endOffset);
    const span = line.end - line.start;
    if (span <= 0 || ovEnd <= ovStart) continue;
    const leftFrac = (ovStart - line.start) / span;
    const widthFrac = (ovEnd - ovStart) / span;
    const x = Math.round((line.x + line.width * leftFrac) * 100) / 100;
    const width = Math.max(2, Math.round(line.width * widthFrac * 100) / 100);
    out.push({ x, y: line.y, width, height: line.height });
  }
  return out.length > 0 ? out : [block.rect];
}

interface ResolvedTarget {
  groupKey: string;
  kind: 'text' | 'untagged' | 'tagged';
  rects: HTMLHighlightRect[];
  anchorRect: HTMLHighlightRect;
  targetLabel: string;
  quoteChanged?: boolean | undefined;
}

function resolveAnchorTarget(
  anchor: HTMLAnchor,
  effectiveTag: string | undefined,
  anchorSeq: number,
  viewedSeq: number,
  currentFile: string,
  validTargetMap: ReadonlyMap<string, HTMLReviewTarget>,
  tagMap: ReadonlyMap<string, HTMLHighlightRect>,
  ambiguousSet: ReadonlySet<string>,
  blockByPath: ReadonlyMap<string, HTMLVisibleLayoutBlock>,
  blocksByTag: ReadonlyMap<string, HTMLVisibleLayoutBlock[]>,
  appVersion = false
): ResolvedTarget | null {
  const tag = effectiveTag?.trim() || '';

  // Verify tagged targets against Hub-validated scion-review.json AND unique live DOM match (INV-5).
  let validTagRect: HTMLHighlightRect | null = null;
  let validTagLabel = '';
  if (tag) {
    const targetMeta = validTargetMap.get(tag);
    if (targetMeta && targetMeta.file === currentFile && !ambiguousSet.has(tag)) {
      const liveRect = tagMap.get(tag);
      if (liveRect) {
        validTagRect = liveRect;
        validTagLabel = targetMeta.label || tag;
      }
    }
  }

  if (anchor.kind === 'text') {
    const quote = anchor.quote ?? '';
    if (!quote) return null;

    if (anchorSeq === viewedSeq) {
      if (anchor.file !== currentFile) return null;
      const p = anchor.elementPath;
      if (!p || p.length === 0) return null;
      const pk = pathKey(p);
      const block = blockByPath.get(pk);
      if (!block || !block.text) return null;
      const start = anchor.startOffset ?? -1;
      const end = anchor.endOffset ?? -1;
      if (start < 0 || end <= start) return null;
      if (scalarSlice(block.text, start, end) !== quote) return null;
      const rects = computeTextRangeRects(block, start, end);
      if (rects.length === 0) return null;
      return {
        groupKey: `text:${pk}:${start}:${end}`,
        kind: 'text',
        rects,
        anchorRect: rects[0],
        targetLabel: appVersion
          ? cleanFrameDisplayText(validTagLabel || currentFile, 80)
          : cleanFrameDisplayText(anchor.label || validTagLabel || 'Selected text', 80),
      };
    }

    // Durable text range on a later version: search strictly inside the unique original tag.
    if (!tag || !validTagRect) return null;
    const tagBlocks = blocksByTag.get(tag) ?? [];
    const matches: Array<{ block: HTMLVisibleLayoutBlock; start: number; end: number }> = [];
    for (const block of tagBlocks) {
      if (!block.text) continue;
      const found = findQuoteInBlockText(
        block.text,
        quote,
        anchor.prefix ?? '',
        anchor.suffix ?? ''
      );
      if (found) {
        matches.push({ block, start: found.startOffset, end: found.endOffset });
      }
    }
    if (matches.length === 1) {
      const m = matches[0];
      const rects = computeTextRangeRects(m.block, m.start, m.end);
      return {
        groupKey: `text-tag:${tag}:${pathKey(m.block.elementPath)}:${m.start}:${m.end}`,
        kind: 'text',
        rects,
        anchorRect: rects[0],
        targetLabel: appVersion
          ? cleanFrameDisplayText(validTagLabel || currentFile, 80)
          : cleanFrameDisplayText(anchor.label || validTagLabel || tag, 80),
      };
    }
    // Quote changed or ambiguous inside tag: attach bubble to the tagged element without
    // highlighting unrelated words (design §2, INV-5).
    return {
      groupKey: `tag:${tag}`,
      kind: 'tagged',
      rects: [validTagRect],
      anchorRect: validTagRect,
      targetLabel: appVersion
        ? cleanFrameDisplayText(validTagLabel || currentFile, 80)
        : cleanFrameDisplayText(anchor.label || validTagLabel || tag, 80),
      quoteChanged: true,
    };
  }

  if (anchor.kind === 'element') {
    if (tag) {
      if (!validTagRect) return null;
      return {
        groupKey: `tag:${tag}`,
        kind: 'tagged',
        rects: [validTagRect],
        anchorRect: validTagRect,
        targetLabel: appVersion
          ? cleanFrameDisplayText(validTagLabel || currentFile, 80)
          : cleanFrameDisplayText(anchor.label || validTagLabel || tag, 80),
      };
    }
    // Untagged element: local to its original version only.
    if (anchorSeq !== viewedSeq || anchor.file !== currentFile) return null;
    const p = anchor.elementPath;
    if (!p || p.length === 0) return null;
    const pk = pathKey(p);
    const block = blockByPath.get(pk);
    if (!block) return null;
    return {
      groupKey: `untagged:${pk}`,
      kind: 'untagged',
      rects: [block.rect],
      anchorRect: block.rect,
      targetLabel: appVersion
        ? cleanFrameDisplayText(currentFile, 80)
        : cleanFrameDisplayText(anchor.label || anchor.excerpt || 'Element', 80),
    };
  }

  return null;
}

/**
 * Clamps a preview or chooser popover strictly within `.untrusted-frame-wrap`
 * so frame-supplied coordinates can never overlap provenance chrome or toolbars (INV-12).
 */
export function clampPopoverPosition(
  bubbleLeft: number,
  bubbleTop: number,
  frameWidth: number,
  frameHeight: number,
  popoverWidth = 260,
  popoverHeight = 160
): { left: number; top: number } {
  const maxLeft = Math.max(FRAME_EDGE_PAD, frameWidth - popoverWidth - FRAME_EDGE_PAD);
  const maxTop = Math.max(FRAME_EDGE_PAD, frameHeight - popoverHeight - FRAME_EDGE_PAD);
  // Prefer placing to the left of the right-edge bubble, or below it.
  let left = bubbleLeft - popoverWidth - 8;
  if (left < FRAME_EDGE_PAD) {
    left = bubbleLeft + BUBBLE_ESTIMATED_WIDTH + 8;
  }
  left = Math.max(FRAME_EDGE_PAD, Math.min(maxLeft, left));

  let top = bubbleTop;
  if (top + popoverHeight > frameHeight - FRAME_EDGE_PAD) {
    top = bubbleTop + BUBBLE_ESTIMATED_HEIGHT - popoverHeight;
  }
  top = Math.max(FRAME_EDGE_PAD, Math.min(maxTop, top));
  return { left: Math.round(left), top: Math.round(top) };
}

/**
 * Computes the complete trusted overlay model (marks + clustered bubbles) for
 * the current HTML iframe viewport.
 */
export function computeHTMLOverlay(input: ComputeHTMLOverlayInput): HTMLOverlayModel {
  const {
    layout,
    currentFile,
    viewedSeq,
    validTargets,
    openThreads,
    pendingItems,
    frameWidth,
    frameHeight,
    selectedThreadId,
    selectedPendingId,
    hoveredThreadId,
    hoveredPendingId,
    showFeedback,
    appVersion = false,
  } = input;

  if (
    !layout ||
    !currentFile ||
    layout.file !== currentFile ||
    frameWidth <= 0 ||
    frameHeight <= 0
  ) {
    return { marks: [], bubbles: [] };
  }

  const validTargetMap = new Map<string, HTMLReviewTarget>();
  for (const t of validTargets) {
    if (t.tag && t.file === currentFile) {
      validTargetMap.set(t.tag, t);
    }
  }

  const ambiguousSet = new Set<string>(layout.ambiguousTags);
  const tagMap = new Map<string, HTMLHighlightRect>();
  for (const t of layout.tags) {
    if (!ambiguousSet.has(t.tag)) {
      tagMap.set(t.tag, t.rect);
    }
  }

  const blockByPath = new Map<string, HTMLVisibleLayoutBlock>();
  const blocksByTag = new Map<string, HTMLVisibleLayoutBlock[]>();
  for (const b of layout.blocks) {
    blockByPath.set(pathKey(b.elementPath), b);
    const ownerTag = b.tag || b.nearestTag;
    if (ownerTag && !ambiguousSet.has(ownerTag)) {
      const list = blocksByTag.get(ownerTag);
      if (list) list.push(b);
      else blocksByTag.set(ownerTag, [b]);
    }
  }

  interface TargetGroup {
    key: string;
    kind: 'text' | 'untagged' | 'tagged';
    rects: HTMLHighlightRect[];
    anchorRect: HTMLHighlightRect;
    targetLabel: string;
    sharedCount: number;
    privateCount: number;
    emphasized: HTMLOverlayEmphasis;
    threadIds: string[];
    pendingIds: string[];
    items: HTMLOverlayBubbleItem[];
  }

  const groups = new Map<string, TargetGroup>();
  const threadGroupKey = new Map<string, string>();

  const ensureGroup = (resolved: ResolvedTarget): TargetGroup => {
    const existing = groups.get(resolved.groupKey);
    if (existing) return existing;
    const clampedRects: HTMLHighlightRect[] = [];
    for (const r of resolved.rects) {
      const cr = clampRectToFrame(r, frameWidth, frameHeight);
      if (cr) clampedRects.push(cr);
    }
    const anchorRect =
      clampRectToFrame(resolved.anchorRect, frameWidth, frameHeight) ??
      clampedRects[0] ??
      resolved.anchorRect;
    const next: TargetGroup = {
      key: resolved.groupKey,
      kind: resolved.kind,
      rects: clampedRects,
      anchorRect,
      targetLabel: resolved.targetLabel,
      sharedCount: 0,
      privateCount: 0,
      emphasized: 'none',
      threadIds: [],
      pendingIds: [],
      items: [],
    };
    groups.set(resolved.groupKey, next);
    return next;
  };

  // 1. Open attached shared threads.
  for (const ts of openThreads) {
    if (ts.state !== 'open' || ts.attachment !== 'attached') continue;
    const isHovered = hoveredThreadId === ts.id;
    const isSelected = selectedThreadId === ts.id;
    const emp: HTMLOverlayEmphasis = isHovered ? 'hover' : isSelected ? 'selected' : 'none';
    if (!showFeedback && emp === 'none') continue;

    const effectiveTag = ts.followingTag || ts.anchor.tag;
    const resolved = resolveAnchorTarget(
      ts.anchor,
      effectiveTag,
      ts.originalSeq,
      viewedSeq,
      currentFile,
      validTargetMap,
      tagMap,
      ambiguousSet,
      blockByPath,
      blocksByTag,
      appVersion
    );
    if (!resolved) continue;
    const group = ensureGroup(resolved);
    if (group.rects.length === 0) continue;
    group.sharedCount += 1;
    group.emphasized = strongestEmphasis(group.emphasized, emp);
    group.threadIds.push(ts.id);
    threadGroupKey.set(ts.id, group.key);
    group.items.push({
      kind: 'thread',
      id: ts.id,
      authorLabel: formatHTMLAuthorLabel(ts.root?.authorDisplayName, ts.root?.authorKind),
      snippet: formatHTMLOpeningExcerpt(ts.root?.body, 80),
      targetLabel: resolved.targetLabel,
      replyCount: ts.replyCount,
      quoteChanged: resolved.quoteChanged,
    });
  }

  // 2. Caller's private pending items (roots and replies). Never merged into sharedCount (INV-14).
  for (const p of pendingItems) {
    const isHovered =
      hoveredPendingId === p.id || (p.threadId != null && hoveredThreadId === p.threadId);
    const isSelected =
      selectedPendingId === p.id || (p.threadId != null && selectedThreadId === p.threadId);
    const emp: HTMLOverlayEmphasis = isHovered ? 'hover' : isSelected ? 'selected' : 'none';
    if (!showFeedback && emp === 'none') continue;

    if (p.threadId) {
      const parentKey = threadGroupKey.get(p.threadId);
      if (!parentKey) continue;
      const group = groups.get(parentKey);
      if (!group) continue;
      group.privateCount += 1;
      group.emphasized = strongestEmphasis(group.emphasized, emp);
      group.pendingIds.push(p.id);
      group.items.push({
        kind: 'pending',
        id: p.id,
        threadId: p.threadId,
        authorLabel: 'Pending reply · only you',
        snippet: formatHTMLOpeningExcerpt(p.body, 80),
        targetLabel: group.targetLabel,
      });
      continue;
    }

    if (!p.anchor || p.matchStatus === 'detached') continue;
    const anchorSeq = p.viewedSeq === viewedSeq ? viewedSeq : p.startedSeq;
    const resolved = resolveAnchorTarget(
      p.anchor,
      p.anchor.tag,
      anchorSeq,
      viewedSeq,
      currentFile,
      validTargetMap,
      tagMap,
      ambiguousSet,
      blockByPath,
      blocksByTag,
      appVersion
    );
    if (!resolved) continue;
    const group = ensureGroup(resolved);
    if (group.rects.length === 0) continue;
    group.privateCount += 1;
    group.emphasized = strongestEmphasis(group.emphasized, emp);
    group.pendingIds.push(p.id);
    group.items.push({
      kind: 'pending',
      id: p.id,
      authorLabel: 'Pending · only you',
      snippet: formatHTMLOpeningExcerpt(p.body, 80),
      targetLabel: resolved.targetLabel,
      quoteChanged: resolved.quoteChanged,
    });
  }

  // 3. Emit bounded marks (<= MAX_RENDERED_BOXES total rects, INV-14) and clustered bubbles.
  const marks: HTMLOverlayMark[] = [];
  let boxBudget = MAX_RENDERED_BOXES;

  const rawBubbles: HTMLOverlayBubble[] = [];
  const maxBubbleLeft = Math.max(
    FRAME_EDGE_PAD,
    frameWidth - BUBBLE_ESTIMATED_WIDTH - FRAME_EDGE_PAD
  );
  const maxBubbleTop = Math.max(
    FRAME_EDGE_PAD,
    frameHeight - BUBBLE_ESTIMATED_HEIGHT - FRAME_EDGE_PAD
  );

  for (const g of groups.values()) {
    if (g.rects.length === 0) continue;
    if (boxBudget > 0) {
      const sliced = g.rects.slice(0, boxBudget);
      boxBudget -= sliced.length;
      marks.push({
        key: g.key,
        kind: g.kind,
        rects: sliced,
        isPrivateOnly: g.sharedCount === 0 && g.privateCount > 0,
        emphasized: g.emphasized,
        threadIds: g.threadIds,
        pendingIds: g.pendingIds,
      });
    }

    if (showFeedback) {
      const rawLeft = g.anchorRect.x + g.anchorRect.width - 14;
      const rawTop = g.anchorRect.y - 8;
      const left = Math.round(Math.max(FRAME_EDGE_PAD, Math.min(maxBubbleLeft, rawLeft)));
      const top = Math.round(Math.max(FRAME_EDGE_PAD, Math.min(maxBubbleTop, rawTop)));
      rawBubbles.push({
        id: g.key,
        groupKey: g.key,
        left,
        top,
        sharedCount: g.sharedCount,
        privateCount: g.privateCount,
        emphasized: g.emphasized,
        targetLabel: g.targetLabel,
        threadIds: [...g.threadIds],
        pendingIds: [...g.pendingIds],
        items: g.items,
      });
    }
  }

  // Cluster overlapping bubbles so dense targets remain legible and clickable (INV-14).
  rawBubbles.sort((a, b) => a.top - b.top || a.left - b.left);
  const bubbles: HTMLOverlayBubble[] = [];
  for (const b of rawBubbles) {
    let clustered = false;
    for (const existing of bubbles) {
      if (
        Math.abs(existing.left - b.left) < CLUSTER_DX &&
        Math.abs(existing.top - b.top) < CLUSTER_DY
      ) {
        existing.groupKey = `${existing.groupKey}+${b.groupKey}`;
        existing.sharedCount += b.sharedCount;
        existing.privateCount += b.privateCount;
        existing.emphasized = strongestEmphasis(existing.emphasized, b.emphasized);
        existing.threadIds = existing.threadIds.concat(b.threadIds);
        existing.pendingIds = existing.pendingIds.concat(b.pendingIds);
        existing.items = existing.items.concat(b.items);
        if (existing.targetLabel !== b.targetLabel) {
          existing.targetLabel = `${existing.items.length} comments`;
        }
        clustered = true;
        break;
      }
    }
    if (!clustered) {
      bubbles.push(b);
    }
  }

  for (const b of bubbles) {
    if (b.items.length > 1) {
      b.items = disambiguateOverlayItems(b.items);
    }
  }

  return { marks, bubbles };
}
