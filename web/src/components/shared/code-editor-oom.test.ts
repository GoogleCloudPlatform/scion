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
import type { EditorView } from '@codemirror/view';

import { findOutOfMarkEdits } from '../../utils/critic-unmarked.js';
import './code-editor.js';
import type { ScionCodeEditor } from './code-editor.js';

const editors: ScionCodeEditor[] = [];

afterEach(() => {
  for (const el of editors.splice(0)) el.remove();
  vi.restoreAllMocks();
});

async function mountEditor(content: string): Promise<ScionCodeEditor> {
  const el = document.createElement('scion-code-editor');
  el.language = 'plaintext';
  el.content = content;
  editors.push(el);
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('.cm-content')).not.toBeNull();
  });
  return el;
}

describe('ScionCodeEditor out-of-mark flags (#7506)', () => {
  it('positions flags relative to .cm-scroller scrollTop and hides off-screen flags', async () => {
    const baseLines = Array.from({ length: 70 }, (_, i) => `Line ${i + 1} original`);
    const reviewLines = [...baseLines];
    reviewLines[0] = 'Line 1 EDITED';
    reviewLines[59] = 'Line 60 EDITED';
    const base = baseLines.join('\n') + '\n';
    const review = reviewLines.join('\n') + '\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(2);
    expect(edits[0].line).toBe(1);
    expect(edits[1].line).toBe(60);

    const el = await mountEditor(review);
    const view = (el as unknown as { editorView: EditorView }).editorView;
    const scroller = view.scrollDOM;

    // Simulate a 500px-tall scroller where each line is 20px tall.
    let scrollTop = 0;
    Object.defineProperty(scroller, 'clientHeight', { configurable: true, get: () => 500 });
    Object.defineProperty(scroller, 'scrollTop', {
      configurable: true,
      get: () => scrollTop,
      set: (v: number) => {
        scrollTop = v;
      },
    });
    vi.spyOn(view, 'lineBlockAt').mockImplementation((pos: number) => {
      const lineNum = view.state.doc.lineAt(pos).number - 1;
      const top = lineNum * 20;
      return {
        from: pos,
        to: pos,
        top,
        height: 20,
        bottom: top + 20,
        length: 0,
        type: 0,
        widget: null,
        widgetLineBreaks: 0,
      } as ReturnType<EditorView['lineBlockAt']>;
    });

    el.outOfMarkEdits = edits;

    // At scrollTop = 0: line 1 (top=0) is visible at 4px; line 60 (top=1180) is below the 500px fold.
    await vi.waitFor(() => {
      const initialFlags = Array.from(
        el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.oom-flag')
      );
      expect(initialFlags).toHaveLength(1);
      expect(initialFlags[0].dataset.flagIndex).toBe('0');
      expect(initialFlags[0].style.top).toBe('4px');
    });

    // Scroll down to line 60 (scrollTop = 1000).
    scrollTop = 1000;
    scroller.dispatchEvent(new Event('scroll'));
    await el.updateComplete;

    // Line 1 is now scrolled above the viewport (omitted); line 60 (1180 - 1000 + 4 = 184px) is visible.
    const scrolledFlags = Array.from(
      el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.oom-flag')
    );
    expect(scrolledFlags).toHaveLength(1);
    expect(scrolledFlags[0].dataset.flagIndex).toBe('1');
    expect(scrolledFlags[0].style.top).toBe('184px');

    // revealRange opens the popover for line 60 and clicking Revert emits review-revert-unmarked.
    const reverted: Array<{ index: number }> = [];
    el.addEventListener('review-revert-unmarked', (ev: Event) => {
      reverted.push((ev as CustomEvent<{ index: number }>).detail);
    });
    el.revealRange(edits[1].sourceFrom, edits[1].sourceTo, 1);
    await el.updateComplete;

    const revertBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('.oom-revert-btn');
    expect(revertBtn).not.toBeNull();
    revertBtn!.click();
    expect(reverted).toHaveLength(1);
    expect(reverted[0].index).toBe(1);

    // Removing the element detaches the scroll listener cleanly.
    const removeSpy = vi.spyOn(scroller, 'removeEventListener');
    el.remove();
    expect(removeSpy).toHaveBeenCalledWith('scroll', expect.any(Function));
  });
});
