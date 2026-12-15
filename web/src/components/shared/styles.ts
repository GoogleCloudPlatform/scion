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

import { css } from 'lit';

/**
 * Screen-reader-only utility class. Visually hides content while keeping
 * it accessible to assistive technology.
 *
 * Import and spread into a component's `styles` array:
 *   static override styles = [srOnlyStyles, css`...`];
 */
export const srOnlyStyles = css`
  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    padding: 0;
    margin: -1px;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border: 0;
  }
`;

/**
 * Pill badge marking a user principal whose status is 'invited' (not yet
 * signed in). Matches the invited status badge palette in admin-users.
 */
export const invitedStatusTagStyles = css`
  .status-badge.invited {
    display: inline-flex;
    align-items: center;
    flex-shrink: 0;
    padding: 0.125rem 0.5rem;
    border-radius: 9999px;
    font-size: 0.75rem;
    font-weight: 500;
    line-height: 1.25;
    background: var(--sl-color-primary-100, #dbeafe);
    color: var(--sl-color-primary-700, #1d4ed8);
    border: 1px solid var(--sl-color-primary-200, #bfdbfe);
  }
`;

/**
 * Shared styled monospace multiline `<textarea>` rules used by both
 * `<scion-system-one-spec-editor>` and `<scion-step-list-editor>` step body
 * renderers (e.g. CEL expressions).
 */
export const specTextareaStyles = css`
  .spec-textarea {
    width: 100%;
    box-sizing: border-box;
    min-height: 7rem;
    padding: 0.5rem 0.625rem;
    font-family: var(--scion-font-mono);
    font-size: 0.8125rem;
    line-height: 1.45;
    color: var(--scion-text);
    background: var(--scion-surface);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-sm);
    resize: vertical;
  }

  .spec-textarea:focus {
    outline: 2px solid var(--scion-border-active);
    outline-offset: 1px;
  }

  .spec-textarea[readonly] {
    background: var(--scion-bg-subtle);
    color: var(--scion-text-secondary);
  }

  .spec-textarea.has-error {
    border-color: var(--sl-color-danger-500);
  }
`;

/**
 * Caps auto-resizing `<sl-textarea resize="auto">` controls at a comfortable
 * viewport-relative height and restores vertical scrolling.
 *
 * Shoelace's `.textarea--resize-auto .textarea__control` sets `overflow-y:
 * hidden` and writes an inline `height: <scrollHeight>px` while
 * `.textarea__size-adjuster` mirrors `clientHeight` inside the same grid cell.
 * Bounding both parts with `max-height` stops unbounded expansion without
 * fighting inline height updates, and `overflow-y: auto` enables a visible
 * scrollbar and wheel/trackpad/keyboard scrolling once content exceeds the cap.
 *
 * Implementation notes:
 * - Consumers must set `resize="auto"` as an HTML attribute (not `.resize=`),
 *   because Shoelace's `SlTextarea.resize` property does not reflect to an
 *   attribute.
 * - `textarea-adjuster` is an undocumented Shoelace shadow part (present in
 *   Shoelace 2.x and guarded by DOM canary assertions in component tests).
 * - Inside mobile dialogs managed by `DialogKeyboardController`, the cap
 *   scales against `--scion-dialog-vv-height` so the textarea stays inside
 *   the visible dialog body above the software keyboard, falling back to
 *   `40vh` everywhere else.
 */
export const autoResizeTextareaStyles = css`
  sl-textarea[resize='auto']::part(textarea),
  sl-textarea[resize='auto']::part(textarea-adjuster) {
    max-height: min(calc(var(--scion-dialog-vv-height, 100vh) * 0.4), 20rem);
  }

  sl-textarea[resize='auto']::part(textarea) {
    overflow-y: auto;
  }
`;
