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
 * Locates and reverts out-of-mark edits in a CriticMarkup review
 * (ptone/scion#7506).
 *
 * A review may only add CriticMarkup marks without changing the clean
 * projection (`projectCritic(review, 'clean') === baseline`). When unmarked
 * text diverges from `baseline`, this module computes the exact changed spans
 * in `review` and produces safe per-span and all-span revert patches that
 * preserve every CriticMarkup mark and comment.
 */

import { normalizeCritic, parseCritic } from './critic.js';

/** One atomic source-text replacement in `review`. */
export interface SourcePatch {
  from: number;
  to: number;
  insert: string;
}

/** One out-of-mark divergence between a review's clean projection and baseline. */
export interface OutOfMarkEdit {
  /** Stable identifier within the current diff result. */
  id: string;
  kind: 'inserted' | 'deleted' | 'replaced';
  /** Start offset in the `review` source string. */
  sourceFrom: number;
  /** End offset in the `review` source string. */
  sourceTo: number;
  /** Start offset in `normalizeCritic(projectCritic(review, 'clean'))`. */
  cleanFrom: number;
  /** End offset in `normalizeCritic(projectCritic(review, 'clean'))`. */
  cleanTo: number;
  /** 1-based line number of `sourceFrom` in `review`. */
  line: number;
  /** Expected baseline text for this span (empty for pure insertions). */
  expected: string;
  /** Actual unmarked text present in the review (empty for pure deletions). */
  actual: string;
  /**
   * Source patches that revert this span to `expected` without touching any
   * CriticMarkup marks or comments that lie adjacent to or between the
   * changed unmarked pieces.
   */
  patches: SourcePatch[];
}

/** A piece of `review` that contributes characters to the clean projection. */
interface CleanPiece {
  cleanStart: number;
  cleanEnd: number;
  srcStart: number;
  srcEnd: number;
  /** Outer segment bounds in `review` (outside CriticMarkup delimiters for marks). */
  segStart: number;
  segEnd: number;
  /** True when this piece comes from inside a CriticMarkup mark delimiter. */
  isMark: boolean;
  /** Per-clean-char start offset in `review` (length = cleanLen + 1) when not 1:1. */
  charMap: number[] | null;
}

interface RawEdit {
  aFrom: number;
  aTo: number;
  bFrom: number;
  bTo: number;
}

const MAX_LINE_DIFF = 2000;
const MAX_CHAR_DIFF = 1000;

/**
 * Builds the normalized clean projection of `review` along with an exact
 * piecewise mapping from normalized-clean offsets back to `review` source
 * offsets. Marks that do not contribute to the clean projection (insertions,
 * comments, substitution new sides) are skipped so patches never swallow them.
 */
function buildCleanMap(review: string): { clean: string; pieces: CleanPiece[] } {
  const pieces: CleanPiece[] = [];
  let clean = '';
  let cleanPos = 0;

  for (const seg of parseCritic(review)) {
    let srcStart: number;
    let srcEnd: number;
    let isMark = false;
    if (seg.kind === 'text') {
      srcStart = seg.start;
      srcEnd = seg.end;
    } else if (seg.kind === 'highlight' || seg.kind === 'deletion') {
      srcStart = seg.start + 3;
      srcEnd = seg.end - 3;
      isMark = true;
    } else if (seg.kind === 'substitution') {
      srcStart = seg.start + 3;
      srcEnd = srcStart + seg.text.length;
      isMark = true;
    } else {
      continue;
    }

    const raw = review.slice(srcStart, srcEnd);
    const norm = normalizeCritic(raw);
    if (norm.length === 0) continue;

    let charMap: number[] | null = null;
    if (norm !== raw) {
      charMap = buildPieceCharMap(raw, srcStart);
    }

    pieces.push({
      cleanStart: cleanPos,
      cleanEnd: cleanPos + norm.length,
      srcStart,
      srcEnd,
      segStart: seg.start,
      segEnd: seg.end,
      isMark,
      charMap,
    });
    clean += norm;
    cleanPos += norm.length;
  }

  return { clean, pieces };
}

/**
 * Maps each code-unit offset in `normalizeCritic(raw)` to its offset in
 * `review` (starting at `srcBase`).
 */
function buildPieceCharMap(raw: string, srcBase: number): number[] {
  // First strip \r\n -> \n and \r -> \n while tracking source offsets.
  const lfChars: string[] = [];
  const lfSrcOffsets: number[] = [];
  for (let i = 0; i < raw.length; i++) {
    if (raw[i] === '\r') {
      lfChars.push('\n');
      lfSrcOffsets.push(srcBase + i);
      if (raw[i + 1] === '\n') i++;
    } else {
      lfChars.push(raw[i]);
      lfSrcOffsets.push(srcBase + i);
    }
  }
  const lfStr = lfChars.join('');
  const nfc = lfStr.normalize('NFC');
  if (nfc === lfStr) {
    lfSrcOffsets.push(srcBase + raw.length);
    return lfSrcOffsets;
  }
  // Rare non-NFC case: map grapheme-ish segments proportionally via NFC boundaries.
  const map: number[] = new Array<number>(nfc.length + 1);
  let rawIdx = 0;
  let nfcIdx = 0;
  while (rawIdx < lfStr.length && nfcIdx < nfc.length) {
    // Advance one base char + any combining marks in lfStr, compare its NFC.
    let rawEnd = rawIdx + 1;
    while (rawEnd < lfStr.length && /\p{M}/u.test(lfStr[rawEnd])) rawEnd++;
    const chunkNfc = lfStr.slice(rawIdx, rawEnd).normalize('NFC');
    const srcOff = lfSrcOffsets[rawIdx];
    for (let k = 0; k < chunkNfc.length && nfcIdx < nfc.length; k++) {
      map[nfcIdx++] = srcOff;
    }
    rawIdx = rawEnd;
  }
  while (nfcIdx < nfc.length) {
    map[nfcIdx++] = srcBase + raw.length;
  }
  map[nfc.length] = srcBase + raw.length;
  return map;
}

/** Maps a clean offset inside `piece` (inclusive of cleanStart..cleanEnd) to a source offset. */
function pieceCleanToSrc(piece: CleanPiece, cleanOffset: number): number {
  const rel = cleanOffset - piece.cleanStart;
  if (piece.charMap) {
    return piece.charMap[Math.max(0, Math.min(rel, piece.charMap.length - 1))];
  }
  return piece.srcStart + rel;
}

/** Splits text into lines keeping each line's trailing '\n' so joining reproduces text. */
function splitLinesKeepNewline(text: string): string[] {
  if (text.length === 0) return [];
  const out: string[] = [];
  let start = 0;
  for (let i = 0; i < text.length; i++) {
    if (text[i] === '\n') {
      out.push(text.slice(start, i + 1));
      start = i + 1;
    }
  }
  if (start < text.length) out.push(text.slice(start));
  return out;
}

/**
 * Generic Myers O(ND) diff over two indexed sequences `a` and `b`.
 * Returns ordered, non-overlapping RawEdit hunks, or null if edit distance > maxD.
 */
function myersDiff<T>(a: readonly T[], b: readonly T[], maxD: number): RawEdit[] | null {
  let pre = 0;
  while (pre < a.length && pre < b.length && a[pre] === b[pre]) pre++;
  let suf = 0;
  while (
    suf < a.length - pre &&
    suf < b.length - pre &&
    a[a.length - 1 - suf] === b[b.length - 1 - suf]
  ) {
    suf++;
  }
  const n = a.length - pre - suf;
  const m = b.length - pre - suf;
  if (n === 0 && m === 0) return [];
  if (n === 0 || m === 0) {
    return [{ aFrom: pre, aTo: pre + n, bFrom: pre, bTo: pre + m }];
  }
  if (Math.abs(n - m) > maxD) return null;
  const max = Math.min(n + m, maxD);
  const trace: Int32Array[] = [];
  let v = new Int32Array(3);
  let end = -1;

  for (let d = 0; d <= max; d++) {
    const next = new Int32Array(2 * d + 3);
    const get = (k: number): number => {
      const i = k + d;
      return i >= 0 && i < v.length ? v[i] : -1;
    };
    for (let k = -d; k <= d; k += 2) {
      let x = k === -d || (k !== d && get(k - 1) < get(k + 1)) ? get(k + 1) : get(k - 1) + 1;
      if (x < 0) x = 0;
      let y = x - k;
      while (x < n && y < m && a[pre + x] === b[pre + y]) {
        x++;
        y++;
      }
      next[k + d + 1] = x;
      if (x >= n && y >= m) {
        end = d;
        break;
      }
    }
    trace.push(next);
    v = next;
    if (end >= 0) break;
  }
  if (end < 0) return null;

  const at = (d: number, k: number): number => {
    const t = trace[d];
    const i = k + d + 1;
    return i >= 0 && i < t.length ? t[i] : -1;
  };
  type Op = { t: '=' | '-' | '+'; ai: number; bi: number };
  const ops: Op[] = [];
  let x = n;
  let y = m;
  for (let d = end; d > 0; d--) {
    const k = x - y;
    const prevK = k === -d || (k !== d && at(d - 1, k - 1) < at(d - 1, k + 1)) ? k + 1 : k - 1;
    const prevX = at(d - 1, prevK);
    const prevY = prevX - prevK;
    while (x > prevX && y > prevY) {
      x--;
      y--;
      ops.push({ t: '=', ai: x, bi: y });
    }
    if (x === prevX) {
      y--;
      ops.push({ t: '+', ai: x, bi: y });
    } else {
      x--;
      ops.push({ t: '-', ai: x, bi: y });
    }
  }
  ops.reverse();

  const edits: RawEdit[] = [];
  let cur: RawEdit | null = null;
  for (const op of ops) {
    if (op.t === '=') {
      if (cur) edits.push(cur);
      cur = null;
      continue;
    }
    cur ??= { aFrom: pre + op.ai, aTo: pre + op.ai, bFrom: pre + op.bi, bTo: pre + op.bi };
    if (op.t === '-') {
      cur.aTo = pre + op.ai + 1;
    } else {
      cur.bTo = pre + op.bi + 1;
    }
  }
  if (cur) edits.push(cur);
  return edits;
}

/**
 * Computes character-level diff hunks between `base` (a) and `clean` (b)
 * using line-level Myers diff followed by intra-hunk character diff so large
 * documents stay fast and exact.
 */
function diffCleanStrings(base: string, clean: string): RawEdit[] {
  if (base === clean) return [];
  const baseLines = splitLinesKeepNewline(base);
  const cleanLines = splitLinesKeepNewline(clean);

  // Prefix-sum char offsets for each line.
  const baseLineOff: number[] = [0];
  for (const l of baseLines) baseLineOff.push(baseLineOff[baseLineOff.length - 1] + l.length);
  const cleanLineOff: number[] = [0];
  for (const l of cleanLines) cleanLineOff.push(cleanLineOff[cleanLineOff.length - 1] + l.length);

  const lineEdits = myersDiff(baseLines, cleanLines, MAX_LINE_DIFF);
  if (!lineEdits) {
    return [{ aFrom: 0, aTo: base.length, bFrom: 0, bTo: clean.length }];
  }

  const charEdits: RawEdit[] = [];
  for (const le of lineEdits) {
    const aStart = baseLineOff[le.aFrom];
    const aEnd = baseLineOff[le.aTo];
    const bStart = cleanLineOff[le.bFrom];
    const bEnd = cleanLineOff[le.bTo];
    const aSlice = base.slice(aStart, aEnd);
    const bSlice = clean.slice(bStart, bEnd);
    if (aSlice.length === 0 || bSlice.length === 0) {
      charEdits.push({ aFrom: aStart, aTo: aEnd, bFrom: bStart, bTo: bEnd });
      continue;
    }
    const sub = myersDiff(aSlice.split(''), bSlice.split(''), MAX_CHAR_DIFF);
    if (!sub) {
      charEdits.push({ aFrom: aStart, aTo: aEnd, bFrom: bStart, bTo: bEnd });
      continue;
    }
    for (const se of sub) {
      charEdits.push({
        aFrom: aStart + se.aFrom,
        aTo: aStart + se.aTo,
        bFrom: bStart + se.bFrom,
        bTo: bStart + se.bTo,
      });
    }
  }
  return charEdits;
}

/**
 * Builds source patches in `review` that revert clean range `[cleanFrom, cleanTo)`
 * to `expected` without touching any CriticMarkup marks.
 */
function buildRevertPatches(
  pieces: readonly CleanPiece[],
  cleanFrom: number,
  cleanTo: number,
  expected: string,
  reviewLength: number
): { sourceFrom: number; sourceTo: number; patches: SourcePatch[] } {
  if (cleanFrom === cleanTo) {
    // Pure deletion in the review: insert `expected` at the exact source position,
    // staying outside adjacent CriticMarkup mark delimiters at piece boundaries.
    let at = reviewLength;
    for (const p of pieces) {
      if (cleanFrom >= p.cleanStart && cleanFrom <= p.cleanEnd) {
        if (p.isMark && cleanFrom === p.cleanStart) {
          at = p.segStart;
        } else if (p.isMark && cleanFrom === p.cleanEnd) {
          at = p.segEnd;
        } else {
          at = pieceCleanToSrc(p, cleanFrom);
        }
        break;
      }
      if (cleanFrom < p.cleanStart) {
        at = p.isMark ? p.segStart : p.srcStart;
        break;
      }
    }
    return { sourceFrom: at, sourceTo: at, patches: [{ from: at, to: at, insert: expected }] };
  }

  // Non-empty actual text in the review: collect every piece overlapping [cleanFrom, cleanTo).
  const patches: SourcePatch[] = [];
  for (const p of pieces) {
    if (p.cleanEnd <= cleanFrom) continue;
    if (p.cleanStart >= cleanTo) break;
    const ovStart = Math.max(cleanFrom, p.cleanStart);
    const ovEnd = Math.min(cleanTo, p.cleanEnd);
    const from = pieceCleanToSrc(p, ovStart);
    const to = pieceCleanToSrc(p, ovEnd);
    // Put the entire `expected` text into the first overlapping piece; clear any
    // remaining pieces so marks lying between them are preserved untouched.
    patches.push({ from, to, insert: patches.length === 0 ? expected : '' });
  }

  if (patches.length === 0) {
    return {
      sourceFrom: reviewLength,
      sourceTo: reviewLength,
      patches: [{ from: reviewLength, to: reviewLength, insert: expected }],
    };
  }

  return {
    sourceFrom: patches[0].from,
    sourceTo: patches[patches.length - 1].to,
    patches,
  };
}

/** Counts 1-based line number of `offset` in `text`. */
function lineAtOffset(text: string, offset: number): number {
  let line = 1;
  const end = Math.min(offset, text.length);
  for (let i = 0; i < end; i++) {
    if (text[i] === '\n') line++;
  }
  return line;
}

/**
 * Finds all out-of-mark edits between `review` and `baseline` (the base
 * version's clean text). Returns an empty array when `onlyMarksChanged` holds.
 */
export function findOutOfMarkEdits(review: string, baseline: string): OutOfMarkEdit[] {
  const normBase = normalizeCritic(baseline);
  const { clean, pieces } = buildCleanMap(review);
  if (clean === normBase) return [];

  const hunks = diffCleanStrings(normBase, clean);
  let cursorOffset = 0;
  let cursorLine = 1;
  return hunks.map((h, idx) => {
    const expected = normBase.slice(h.aFrom, h.aTo);
    const actual = clean.slice(h.bFrom, h.bTo);
    const kind: OutOfMarkEdit['kind'] =
      expected.length === 0 ? 'inserted' : actual.length === 0 ? 'deleted' : 'replaced';
    const { sourceFrom, sourceTo, patches } = buildRevertPatches(
      pieces,
      h.bFrom,
      h.bTo,
      expected,
      review.length
    );
    const clampedFrom = Math.min(sourceFrom, review.length);
    if (clampedFrom < cursorOffset) {
      cursorLine = lineAtOffset(review, clampedFrom);
      cursorOffset = clampedFrom;
    } else {
      for (let i = cursorOffset; i < clampedFrom; i++) {
        if (review[i] === '\n') cursorLine++;
      }
      cursorOffset = clampedFrom;
    }
    return {
      id: `oom-${idx}-${sourceFrom}-${sourceTo}`,
      kind,
      sourceFrom,
      sourceTo,
      cleanFrom: h.bFrom,
      cleanTo: h.bTo,
      line: cursorLine,
      expected,
      actual,
      patches,
    };
  });
}

/** Applies a set of non-overlapping SourcePatches to `text`. */
function applySourcePatches(text: string, patches: readonly SourcePatch[]): string {
  const sorted = [...patches].sort((a, b) => b.from - a.from || b.to - a.to);
  let out = text;
  for (const p of sorted) {
    out = out.slice(0, p.from) + p.insert + out.slice(p.to);
  }
  return out;
}

/**
 * Reverts a single out-of-mark edit in `review` to its baseline text,
 * keeping all CriticMarkup marks and comments intact.
 */
export function revertOutOfMarkEdit(review: string, edit: OutOfMarkEdit): string {
  return applySourcePatches(review, edit.patches);
}

/**
 * Reverts all out-of-mark edits in `review` to their baseline text in one
 * pass, keeping all CriticMarkup marks and comments intact.
 */
export function revertAllOutOfMarkEdits(review: string, edits: readonly OutOfMarkEdit[]): string {
  if (edits.length === 0) return review;
  const allPatches: SourcePatch[] = [];
  for (const e of edits) allPatches.push(...e.patches);
  return applySourcePatches(review, allPatches);
}
