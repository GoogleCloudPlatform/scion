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
 * Pure detector for tmux copy-mode from an xterm.js terminal buffer.
 *
 * When a tmux pane enters copy-mode (via wheel up, touch scroll, or Ctrl-B [),
 * tmux renders a right-aligned `[<offset>/<total>]` badge on row 0 of the
 * alternate screen using `mode-style` (default yellow background / black
 * foreground, or reverse video). While in copy-mode, tmux pauses PTY output
 * for the pane (emitting 0 bytes for new underlying output) and removes the
 * badge as soon as copy-mode exits (`q`, `Esc`, scrolling back to live, or
 * `tmux copy-mode -q` on message delivery).
 */

export interface CopyModeBufferCell {
  getChars(): string;
  getFgColorMode(): number;
  getFgColor(): number;
  getBgColorMode(): number;
  getBgColor(): number;
  isBgDefault(): boolean;
  isInverse(): number;
}

export interface CopyModeBufferLine {
  getCell(x: number, cell?: CopyModeBufferCell): CopyModeBufferCell | undefined;
}

export interface CopyModeBuffer {
  readonly type: 'normal' | 'alternate';
  readonly viewportY: number;
  getLine(y: number): CopyModeBufferLine | undefined;
  getNullCell(): CopyModeBufferCell;
}

export interface CopyModeTerminalLike {
  readonly cols: number;
  readonly buffer: {
    readonly active: CopyModeBuffer;
  };
}

export interface TmuxCopyModePosition {
  readonly offset: number;
  readonly total: number;
}

/** Max length of a `[offset/total]` badge (`[999999999/999999999]` is 21). */
const MAX_BADGE_LEN = 24;
const BADGE_RE = /^\[(\d+)\/(\d+)\]$/;

function isModeStyled(cell: CopyModeBufferCell): boolean {
  return !cell.isBgDefault() || cell.isInverse() !== 0;
}

function sameCellStyle(
  cell: CopyModeBufferCell,
  fgMode: number,
  fgColor: number,
  bgMode: number,
  bgColor: number,
  inverse: number
): boolean {
  return (
    cell.getFgColorMode() === fgMode &&
    cell.getFgColor() === fgColor &&
    cell.getBgColorMode() === bgMode &&
    cell.getBgColor() === bgColor &&
    cell.isInverse() === inverse
  );
}

/**
 * Inspects the top visible row of `terminal` for tmux's copy-mode position
 * indicator (`[offset/total]`). Returns `{ offset, total }` when active, or
 * `null` otherwise.
 *
 * False-positive guards:
 * - Requires the alternate screen buffer (where tmux runs).
 * - Requires the badge to be flush-right at column `cols - 1`.
 * - Requires every cell in the badge to have uniform tmux `mode-style`
 *   highlighting (non-default background or inverse video), rejecting plain
 *   output that happens to end in `[N/M]`.
 * - Rejects full-width styled header/status bars where the cell immediately
 *   before `[` shares the same highlight background/inverse style.
 * - Requires `0 <= offset <= total`.
 */
export function detectTmuxCopyMode(terminal: CopyModeTerminalLike): TmuxCopyModePosition | null {
  const { cols } = terminal;
  if (cols < 5) return null;

  const active = terminal.buffer.active;
  if (active.type !== 'alternate') return null;

  const line = active.getLine(active.viewportY);
  if (!line) return null;

  const reuse = active.getNullCell();
  const lastCell = line.getCell(cols - 1, reuse);
  if (!lastCell || lastCell.getChars() !== ']' || !isModeStyled(lastCell)) return null;

  const fgMode = lastCell.getFgColorMode();
  const fgColor = lastCell.getFgColor();
  const bgMode = lastCell.getBgColorMode();
  const bgColor = lastCell.getBgColor();
  const inverse = lastCell.isInverse();

  const chars: string[] = [']'];
  const minCol = Math.max(0, cols - MAX_BADGE_LEN);
  let startCol = -1;

  for (let x = cols - 2; x >= minCol; x--) {
    const cell = line.getCell(x, reuse);
    if (!cell || !sameCellStyle(cell, fgMode, fgColor, bgMode, bgColor, inverse)) {
      return null;
    }
    const ch = cell.getChars();
    if (ch === '[') {
      chars.push(ch);
      startCol = x;
      break;
    }
    if (ch !== '/' && (ch.length !== 1 || ch < '0' || ch > '9')) {
      return null;
    }
    chars.push(ch);
  }

  if (startCol < 0) return null;

  // Guard against full-width styled banners ending in `[N/M]`: the cell
  // immediately preceding `[` must not share the badge's highlight background.
  if (startCol > 0) {
    const prev = line.getCell(startCol - 1, reuse);
    if (
      prev &&
      prev.getBgColorMode() === bgMode &&
      prev.getBgColor() === bgColor &&
      prev.isInverse() === inverse
    ) {
      return null;
    }
  }

  const text = chars.reverse().join('');
  const match = BADGE_RE.exec(text);
  if (!match) return null;

  const offset = Number(match[1]);
  const total = Number(match[2]);
  if (!Number.isSafeInteger(offset) || !Number.isSafeInteger(total) || offset > total) {
    return null;
  }

  return { offset, total };
}
