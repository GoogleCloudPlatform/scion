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
 * ProseMirror decorations for out-of-mark edits in the graphical review editor
 * (ptone/scion#7506). Maps each OutOfMarkEdit from the Markdown source onto
 * its corresponding range in the rendered ProseMirror document so the editor
 * can highlight the offending text, position right-margin red flags, and
 * scroll directly to each span.
 */

import type { Node } from '@milkdown/prose/model';
import { Plugin, PluginKey } from '@milkdown/prose/state';
import type { EditorState } from '@milkdown/prose/state';
import { Decoration, DecorationSet } from '@milkdown/prose/view';

import { normalizeCritic, projectCritic } from '../../../utils/critic.js';
import type { OutOfMarkEdit } from '../../../utils/critic-unmarked.js';
import { COMMENT, markKeyOf } from './schema.js';

export const SET_UNMARKED_META = 'criticSetUnmarked';

export interface MappedUnmarkedRange {
  edit: OutOfMarkEdit;
  from: number;
  to: number;
}

export interface UnmarkedPluginState {
  edits: readonly OutOfMarkEdit[];
  source: string;
  activeIndex: number;
  ranges: MappedUnmarkedRange[];
  decorations: DecorationSet;
}

export const unmarkedKey = new PluginKey<UnmarkedPluginState>('criticUnmarked');

interface PmTextPiece {
  pmStart: number;
  pmEnd: number;
  cleanStart: number;
  cleanEnd: number;
}

/** Collects the clean rendered text of a ProseMirror doc and its position map. */
function buildPmCleanMap(doc: Node): { text: string; pieces: PmTextPiece[]; fallbackPos: number } {
  const pieces: PmTextPiece[] = [];
  let text = '';
  let fallbackPos = 1;
  let firstBlock = true;

  doc.descendants((node, pos) => {
    if (node.isTextblock) {
      if (!firstBlock) {
        text += '\n';
      } else {
        firstBlock = false;
        fallbackPos = Math.min(pos + 1, doc.content.size);
      }
      return true;
    }
    if (node.type.name === COMMENT) return false;
    if (node.isText) {
      const k = markKeyOf(node.marks);
      if (k === 'ins' || k === 'subNew') return false;
      const t = node.text ?? '';
      if (t.length > 0) {
        const cleanStart = text.length;
        text += t;
        pieces.push({
          pmStart: pos,
          pmEnd: pos + t.length,
          cleanStart,
          cleanEnd: text.length,
        });
      }
      return false;
    }
    return true;
  });

  return { text, pieces, fallbackPos: Math.min(fallbackPos, doc.content.size) };
}

/** Maps a character offset in `pmClean` to a ProseMirror document position. */
function pmCleanOffsetToPos(
  pieces: readonly PmTextPiece[],
  offset: number,
  fallbackPos: number,
  side: 'start' | 'end'
): number {
  for (const p of pieces) {
    if (side === 'start') {
      if (offset >= p.cleanStart && offset < p.cleanEnd) {
        return p.pmStart + (offset - p.cleanStart);
      }
      if (offset < p.cleanStart) return p.pmStart;
    } else {
      if (offset > p.cleanStart && offset <= p.cleanEnd) {
        return p.pmStart + (offset - p.cleanStart);
      }
      if (offset <= p.cleanStart) return p.pmStart;
    }
  }
  const last = pieces[pieces.length - 1];
  return last ? last.pmEnd : fallbackPos;
}

/** Strips common inline Markdown punctuation to aid matching against rendered text. */
function stripMdSyntax(s: string): string {
  return s.replace(/[*_`~[\]()>#]/g, '').trim();
}

/**
 * Finds the best match index of `needle` in `haystack` starting at `minIndex`,
 * preferring occurrences closest to `targetIndex`.
 */
function findClosestMatch(
  haystack: string,
  needle: string,
  minIndex: number,
  targetIndex: number
): number {
  if (!needle) return -1;
  let best = -1;
  let bestDist = Infinity;
  let from = Math.max(0, minIndex);
  while (from <= haystack.length - needle.length) {
    const idx = haystack.indexOf(needle, from);
    if (idx < 0) break;
    const dist = Math.abs(idx - targetIndex);
    if (dist < bestDist) {
      bestDist = dist;
      best = idx;
    } else if (idx > targetIndex) {
      break;
    }
    from = idx + 1;
  }
  return best;
}

/** Maps ordered OutOfMarkEdits onto ProseMirror document positions. */
export function mapOutOfMarkEditsToDoc(
  doc: Node,
  source: string,
  edits: readonly OutOfMarkEdit[]
): MappedUnmarkedRange[] {
  if (edits.length === 0) return [];
  const { text: pmText, pieces, fallbackPos } = buildPmCleanMap(doc);
  const cleanSrc = normalizeCritic(projectCritic(source, 'clean'));
  const srcLen = Math.max(1, cleanSrc.length);
  const pmLen = pmText.length;

  let cursor = 0;
  const mapped: MappedUnmarkedRange[] = [];

  for (const edit of edits) {
    const target = Math.round((edit.cleanFrom / srcLen) * pmLen);
    let pmCleanFrom = -1;
    let pmCleanTo = -1;

    if (edit.actual.length > 0) {
      // Try exact actual text first, then stripped Markdown text.
      const candidates = [edit.actual, stripMdSyntax(edit.actual)].filter((c) => c.length > 0);
      for (const cand of candidates) {
        const idx = findClosestMatch(pmText, cand, cursor, target);
        if (idx >= 0) {
          pmCleanFrom = idx;
          pmCleanTo = idx + cand.length;
          break;
        }
      }
    }

    if (pmCleanFrom < 0) {
      // Pure deletion or Markdown-only change: anchor using surrounding context.
      const rawPrefix = cleanSrc.slice(Math.max(0, edit.cleanFrom - 24), edit.cleanFrom);
      const rawSuffix = cleanSrc.slice(edit.cleanTo, edit.cleanTo + 24);
      const prefix = stripMdSyntax(rawPrefix);
      const suffix = stripMdSyntax(rawSuffix);

      // Try progressively shorter trailing slices of prefix.
      for (const len of [16, 10, 6, 3]) {
        const tail = prefix.slice(-len);
        if (tail.length < Math.min(3, prefix.length) || tail.length === 0) continue;
        const idx = findClosestMatch(pmText, tail, Math.max(0, cursor - len), target - tail.length);
        if (idx >= 0) {
          pmCleanFrom = idx + tail.length;
          pmCleanTo = pmCleanFrom;
          break;
        }
      }
      if (pmCleanFrom < 0) {
        for (const len of [16, 10, 6, 3]) {
          const head = suffix.slice(0, len);
          if (head.length < Math.min(3, suffix.length) || head.length === 0) continue;
          const idx = findClosestMatch(pmText, head, cursor, target);
          if (idx >= 0) {
            pmCleanFrom = idx;
            pmCleanTo = idx;
            break;
          }
        }
      }
    }

    if (pmCleanFrom < 0) {
      const clamped = Math.max(cursor, Math.min(target, pmLen));
      pmCleanFrom = clamped;
      pmCleanTo = clamped;
    }

    cursor = Math.max(cursor, pmCleanTo);
    const from = pmCleanOffsetToPos(pieces, pmCleanFrom, fallbackPos, 'start');
    const to =
      pmCleanTo > pmCleanFrom
        ? Math.max(from, pmCleanOffsetToPos(pieces, pmCleanTo, fallbackPos, 'end'))
        : from;

    mapped.push({ edit, from, to });
  }

  return mapped;
}

function buildDecorations(
  doc: Node,
  ranges: readonly MappedUnmarkedRange[],
  activeIndex: number
): DecorationSet {
  if (ranges.length === 0) return DecorationSet.empty;
  const decos: Decoration[] = [];
  ranges.forEach((r, idx) => {
    const active = idx === activeIndex;
    if (r.to > r.from) {
      decos.push(
        Decoration.inline(r.from, r.to, {
          class: active ? 'oom-span oom-span-active' : 'oom-span',
          'data-oom-id': r.edit.id,
          'data-oom-index': String(idx),
        })
      );
    } else {
      decos.push(
        Decoration.widget(
          r.from,
          () => {
            const el = document.createElement('span');
            el.className = active ? 'oom-caret oom-caret-active' : 'oom-caret';
            el.dataset.oomId = r.edit.id;
            el.dataset.oomIndex = String(idx);
            el.setAttribute('aria-hidden', 'true');
            return el;
          },
          { side: 0 }
        )
      );
    }
  });
  return DecorationSet.create(doc, decos);
}

/** Returns the currently mapped out-of-mark ranges for `state`. */
export function unmarkedRanges(state: EditorState): readonly MappedUnmarkedRange[] {
  return unmarkedKey.getState(state)?.ranges ?? [];
}

/** ProseMirror plugin displaying out-of-mark highlights and deletion carets. */
export function unmarkedPlugin(): Plugin<UnmarkedPluginState> {
  const empty: UnmarkedPluginState = {
    edits: [],
    source: '',
    activeIndex: -1,
    ranges: [],
    decorations: DecorationSet.empty,
  };
  return new Plugin<UnmarkedPluginState>({
    key: unmarkedKey,
    state: {
      init: () => empty,
      apply(tr, prev): UnmarkedPluginState {
        const meta = tr.getMeta(SET_UNMARKED_META) as
          | { edits: readonly OutOfMarkEdit[]; source: string; activeIndex: number }
          | undefined;
        if (meta) {
          const ranges = mapOutOfMarkEditsToDoc(tr.doc, meta.source, meta.edits);
          return {
            edits: meta.edits,
            source: meta.source,
            activeIndex: meta.activeIndex,
            ranges,
            decorations: buildDecorations(tr.doc, ranges, meta.activeIndex),
          };
        }
        if (tr.docChanged && prev.ranges.length > 0) {
          const ranges = prev.ranges.map((r) => ({
            edit: r.edit,
            from: tr.mapping.map(r.from),
            to: tr.mapping.map(r.to),
          }));
          return {
            ...prev,
            ranges,
            decorations: prev.decorations.map(tr.mapping, tr.doc),
          };
        }
        return prev;
      },
    },
    props: {
      decorations(state): DecorationSet {
        return unmarkedKey.getState(state)?.decorations ?? DecorationSet.empty;
      },
    },
  });
}
