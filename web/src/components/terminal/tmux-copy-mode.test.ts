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

import { describe, expect, it } from 'vitest';
import {
  detectTmuxCopyMode,
  type CopyModeBufferCell,
  type CopyModeBufferLine,
  type CopyModeTerminalLike,
} from './tmux-copy-mode.js';

interface CellSpec {
  char: string;
  fgMode?: number;
  fgColor?: number;
  bgMode?: number;
  bgColor?: number;
  bgDefault?: boolean;
  inverse?: number;
}

function makeCell(spec: CellSpec): CopyModeBufferCell {
  const bgDefault = spec.bgDefault ?? true;
  return {
    getChars: () => spec.char,
    getFgColorMode: () => spec.fgMode ?? 0,
    getFgColor: () => spec.fgColor ?? 0,
    getBgColorMode: () => spec.bgMode ?? (bgDefault ? 0 : 1),
    getBgColor: () => spec.bgColor ?? (bgDefault ? 0 : 3),
    isBgDefault: () => bgDefault,
    isInverse: () => spec.inverse ?? 0,
  };
}

/**
 * Builds a single-row terminal stub for testing `detectTmuxCopyMode`.
 * Cells default to plain spaces with default background; `spans` overlay
 * styled text starting at `col`.
 */
function makeTerminal(options: {
  cols?: number;
  bufferType?: 'normal' | 'alternate';
  viewportY?: number;
  spans?: Array<{ col: number; text: string; style?: Omit<CellSpec, 'char'> }>;
}): CopyModeTerminalLike {
  const cols = options.cols ?? 80;
  const viewportY = options.viewportY ?? 0;
  const cells: CellSpec[] = Array.from({ length: cols }, () => ({ char: ' ' }));
  for (const span of options.spans ?? []) {
    for (let i = 0; i < span.text.length; i++) {
      const idx = span.col + i;
      if (idx >= 0 && idx < cols) {
        cells[idx] = { char: span.text[i], ...span.style };
      }
    }
  }
  const line: CopyModeBufferLine = {
    getCell: (x: number) => (x >= 0 && x < cols ? makeCell(cells[x]) : undefined),
  };
  return {
    cols,
    buffer: {
      active: {
        type: options.bufferType ?? 'alternate',
        viewportY,
        getLine: (y: number) => (y === viewportY ? line : undefined),
        getNullCell: () => makeCell({ char: '' }),
      },
    },
  };
}

const TMUX_MODE_STYLE: Omit<CellSpec, 'char'> = {
  fgMode: 1,
  fgColor: 0, // black
  bgMode: 1,
  bgColor: 3, // yellow
  bgDefault: false,
  inverse: 0,
};

describe('detectTmuxCopyMode', () => {
  it('detects right-aligned tmux mode-style [offset/total] indicator on alternate screen row 0', () => {
    const term = makeTerminal({
      cols: 80,
      spans: [{ col: 74, text: '[5/22]', style: TMUX_MODE_STYLE }],
    });
    expect(detectTmuxCopyMode(term)).toEqual({ offset: 5, total: 22 });
  });

  it('detects [0/0] and [offset/total] with inverse video mode-style', () => {
    const term = makeTerminal({
      cols: 40,
      spans: [
        {
          col: 35,
          text: '[0/0]',
          style: { bgDefault: true, inverse: 1 },
        },
      ],
    });
    expect(detectTmuxCopyMode(term)).toEqual({ offset: 0, total: 0 });
  });

  it('ignores normal-screen buffer even with styled [offset/total] at the right edge', () => {
    const term = makeTerminal({
      cols: 80,
      bufferType: 'normal',
      spans: [{ col: 74, text: '[5/22]', style: TMUX_MODE_STYLE }],
    });
    expect(detectTmuxCopyMode(term)).toBeNull();
  });

  it('ignores plain unstyled [offset/total] appearing in normal output at row 0 right edge', () => {
    const term = makeTerminal({
      cols: 80,
      spans: [{ col: 74, text: '[5/22]', style: { bgDefault: true, inverse: 0 } }],
    });
    expect(detectTmuxCopyMode(term)).toBeNull();
  });

  it('ignores styled [offset/total] that is not flush-right at cols - 1', () => {
    const term = makeTerminal({
      cols: 80,
      spans: [{ col: 70, text: '[5/22]', style: TMUX_MODE_STYLE }],
    });
    expect(detectTmuxCopyMode(term)).toBeNull();
  });

  it('ignores invalid ranges where offset > total', () => {
    const term = makeTerminal({
      cols: 80,
      spans: [{ col: 73, text: '[25/22]', style: TMUX_MODE_STYLE }],
    });
    expect(detectTmuxCopyMode(term)).toBeNull();
  });

  it('ignores a full-width styled header bar ending with [1/5]', () => {
    const term = makeTerminal({
      cols: 20,
      spans: [{ col: 0, text: 'Header bar     [1/5]', style: TMUX_MODE_STYLE }],
    });
    expect(detectTmuxCopyMode(term)).toBeNull();
  });

  it('ignores mixed-style cells inside [5/22]', () => {
    const term = makeTerminal({
      cols: 80,
      spans: [
        { col: 74, text: '[5/', style: TMUX_MODE_STYLE },
        { col: 77, text: '22]', style: { ...TMUX_MODE_STYLE, bgColor: 4 } },
      ],
    });
    expect(detectTmuxCopyMode(term)).toBeNull();
  });

  it('returns null when row 0 has normal content with no copy-mode indicator', () => {
    const term = makeTerminal({
      cols: 80,
      spans: [{ col: 0, text: 'user@host:~$ ls -la' }],
    });
    expect(detectTmuxCopyMode(term)).toBeNull();
  });

  it('returns null when terminal width is below 5 columns', () => {
    for (const cols of [0, 1, 4]) {
      const term = makeTerminal({
        cols,
        spans: cols > 0 ? [{ col: 0, text: '[0/]'.slice(0, cols), style: TMUX_MODE_STYLE }] : [],
      });
      expect(detectTmuxCopyMode(term)).toBeNull();
    }
  });

  it('detects [0/0] at the exact 5-column narrow-terminal boundary (startCol === 0)', () => {
    const term = makeTerminal({
      cols: 5,
      spans: [{ col: 0, text: '[0/0]', style: TMUX_MODE_STYLE }],
    });
    expect(detectTmuxCopyMode(term)).toEqual({ offset: 0, total: 0 });
  });
});
