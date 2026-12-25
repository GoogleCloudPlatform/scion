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
 * Non-mutating ProseMirror decoration plugin for plain-text auto-links in
 * `<scion-review-editor>`: `scion://attachment/<uuid>`, `owner/repo#123`,
 * and container file paths (`/scion-volumes/...`, `/workspace/...`).
 *
 * Using `Decoration.inline` rather than ProseMirror `link` marks guarantees
 * that the underlying document and serialized Markdown are never mutated
 * outside CriticMarkup marks.
 */

import type { Node } from '@milkdown/prose/model';
import { Plugin, PluginKey, TextSelection } from '@milkdown/prose/state';
import type { EditorState } from '@milkdown/prose/state';
import { Decoration, DecorationSet } from '@milkdown/prose/view';

import {
  ATTACHMENT_REF_PATTERN,
  CONTAINER_PATH_PATTERN,
  GITHUB_REF_REGEX,
  baseName,
  formatAttachmentRef,
  isRecognizedFilePath,
  parseContainerPath,
} from '../../../client/artifacts.js';
import type { PathLinkTarget } from '../../../client/artifacts.js';
import type { RenderContext } from './safe-render.js';

export const AUTOLINKS_KEY = new PluginKey<DecorationSet>('criticAutolinks');

const EXTERNAL_URI_IN_TEXT = /(?:https?|gs):\/\/[^\s<>"')]+/gi;

export type AutolinkTarget =
  | { kind: 'attachment'; id: string; href: string }
  | { kind: 'path'; containerPath: string; location: PathLinkTarget; name: string; href: string }
  | { kind: 'external'; href: string };

export interface AutolinkSpan {
  from: number;
  to: number;
  target: AutolinkTarget;
}

function externalUriRanges(text: string): Array<[number, number]> {
  const ranges: Array<[number, number]> = [];
  const re = new RegExp(EXTERNAL_URI_IN_TEXT.source, EXTERNAL_URI_IN_TEXT.flags);
  let m: RegExpExecArray | null;
  while ((m = re.exec(text)) !== null) {
    if (m[0].length === 0) {
      re.lastIndex++;
      continue;
    }
    ranges.push([m.index, m.index + m[0].length]);
  }
  return ranges;
}

function scanTextNode(
  text: string,
  nodePos: number,
  inInlineCode: boolean,
  hasProject: boolean
): AutolinkSpan[] {
  const hits: AutolinkSpan[] = [];

  if (!inInlineCode) {
    const attRe = new RegExp(ATTACHMENT_REF_PATTERN.source, ATTACHMENT_REF_PATTERN.flags);
    let m: RegExpExecArray | null;
    while ((m = attRe.exec(text)) !== null) {
      if (m[0].length === 0) {
        attRe.lastIndex++;
        continue;
      }
      const id = m[1].toLowerCase();
      hits.push({
        from: nodePos + m.index,
        to: nodePos + m.index + m[0].length,
        target: { kind: 'attachment', id, href: formatAttachmentRef(id) },
      });
    }

    const ghRe = new RegExp(GITHUB_REF_REGEX.source, GITHUB_REF_REGEX.flags);
    while ((m = ghRe.exec(text)) !== null) {
      if (m[0].length === 0) {
        ghRe.lastIndex++;
        continue;
      }
      const [, boundary, owner, repo, num] = m;
      const start = m.index + boundary.length;
      const end = m.index + m[0].length;
      hits.push({
        from: nodePos + start,
        to: nodePos + end,
        target: { kind: 'external', href: `https://github.com/${owner}/${repo}/issues/${num}` },
      });
    }
  }

  if (hasProject) {
    const uriRanges = externalUriRanges(text);
    const pathRe = new RegExp(CONTAINER_PATH_PATTERN.source, CONTAINER_PATH_PATTERN.flags);
    let m: RegExpExecArray | null;
    while ((m = pathRe.exec(text)) !== null) {
      if (m[0].length === 0) {
        pathRe.lastIndex++;
        continue;
      }
      if (uriRanges.some(([start, end]) => m!.index >= start && m!.index < end)) continue;
      const containerPath = m[0];
      if (!isRecognizedFilePath(containerPath)) continue;
      const location = parseContainerPath(containerPath);
      if (!location) continue;
      hits.push({
        from: nodePos + m.index,
        to: nodePos + m.index + containerPath.length,
        target: {
          kind: 'path',
          containerPath,
          location,
          name: baseName(location.filePath),
          href: containerPath,
        },
      });
    }
  }

  if (hits.length <= 1) return hits;
  hits.sort((a, b) => a.from - b.from || b.to - a.to);
  const out: AutolinkSpan[] = [];
  let cursor = -1;
  for (const h of hits) {
    if (h.from < cursor) continue;
    out.push(h);
    cursor = h.to;
  }
  return out;
}

/** Collects every auto-link span in `doc` under `rc` without mutating the doc. */
export function collectAutolinks(doc: Node, rc: RenderContext): AutolinkSpan[] {
  const hasProject = Boolean(rc.projectId);
  const spans: AutolinkSpan[] = [];
  doc.descendants((node, pos) => {
    if (node.type.name === 'code_block') return false;
    if (!node.isText || !node.text) return true;
    if (node.marks.some((m) => m.type.name === 'link')) return true;
    const inInlineCode = node.marks.some(
      (m) => m.type.name === 'inlineCode' || m.type.name === 'inline_code'
    );
    const found = scanTextNode(node.text, pos, inInlineCode, hasProject);
    for (const s of found) spans.push(s);
    return true;
  });
  return spans;
}

function buildDecorations(doc: Node, rc: RenderContext): DecorationSet {
  const spans = collectAutolinks(doc, rc);
  if (spans.length === 0) return DecorationSet.empty;
  const decos = spans.map((s) =>
    Decoration.inline(s.from, s.to, {
      class: `review-autolink review-autolink-${s.target.kind}`,
      'data-autolink-kind': s.target.kind,
    })
  );
  return DecorationSet.create(doc, decos);
}

/** Finds the auto-link span covering `pos` (inclusive of boundaries) in `doc`. */
export function autolinkAtPos(doc: Node, pos: number, rc: RenderContext): AutolinkSpan | null {
  const spans = collectAutolinks(doc, rc);
  for (const s of spans) {
    if (pos >= s.from && pos <= s.to) return s;
  }
  return null;
}

/** Finds the auto-link span covering the current text selection, or null. */
export function autolinkAtSelection(state: EditorState, rc: RenderContext): AutolinkSpan | null {
  const sel = state.selection;
  if (!(sel instanceof TextSelection)) return null;
  const spans = collectAutolinks(state.doc, rc);
  for (const s of spans) {
    if (sel.empty) {
      if (sel.from >= s.from && sel.from <= s.to) return s;
    } else if (sel.from >= s.from && sel.to <= s.to) {
      return s;
    }
  }
  return null;
}

/** Read-only ProseMirror plugin that decorates auto-links in the review editor. */
export function autolinksPlugin(getContext: () => RenderContext): Plugin<DecorationSet> {
  return new Plugin<DecorationSet>({
    key: AUTOLINKS_KEY,
    state: {
      init: (_config, state) => buildDecorations(state.doc, getContext()),
      apply: (tr, prev, _oldState, newState) =>
        tr.docChanged ? buildDecorations(newState.doc, getContext()) : prev,
    },
    props: {
      decorations: (state) => AUTOLINKS_KEY.getState(state) ?? DecorationSet.empty,
    },
  });
}
