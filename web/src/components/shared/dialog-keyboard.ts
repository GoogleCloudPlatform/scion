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
 * Shared mobile keyboard-safe dialog helper (`ptone/scion#10858`, generalizing
 * `ptone/scion#9271`).
 *
 * On iOS Safari and iOS home-screen PWAs, opening the on-screen keyboard does
 * not shrink the layout viewport (`100vh` / `100dvh`), so Shoelace's
 * `sl-dialog` (`position: fixed; inset: 0`) stays centered against the full
 * screen height and its text fields / footer actions sit behind the keyboard
 * and its accessory bar.
 *
 * Usage in any LitElement component that renders an `<sl-dialog>` with text
 * entry:
 *
 * ```ts
 * import {
 *   DialogKeyboardController,
 *   keyboardSafeDialogStyles,
 * } from './dialog-keyboard.js';
 *
 * @customElement('my-dialog')
 * export class MyDialog extends LitElement {
 *   static override styles = [keyboardSafeDialogStyles, css`...`];
 *   readonly _dialogKeyboard = new DialogKeyboardController(this);
 * }
 * ```
 *
 * Desktop layout (`min-width: 769px` with fine pointer) is completely
 * unaffected: the visual-viewport sizing rules are scoped to
 * `@media (max-width: 768px), (pointer: coarse)`.
 */

import { css, type ReactiveController, type ReactiveControllerHost } from 'lit';

/** CSS custom property holding the live `visualViewport.height` while a dialog is open. */
export const DIALOG_VV_HEIGHT_VAR = '--scion-dialog-vv-height';

/** CSS custom property holding the live `visualViewport.offsetTop` while a dialog is open. */
export const DIALOG_VV_TOP_VAR = '--scion-dialog-vv-top';

/** Default delay (ms) for a follow-up sync after field focus to catch late iOS accessory bars. */
export const DIALOG_SETTLE_RECHECK_MS = 350;

/**
 * Shared styles that size and position `sl-dialog` against the visual viewport
 * on phones and touch screens so the on-screen keyboard never covers text
 * fields or footer buttons. Include alongside `DialogKeyboardController`.
 */
export const keyboardSafeDialogStyles = css`
  @media (max-width: 768px), (pointer: coarse) {
    sl-dialog {
      --header-spacing: 0.875rem 1rem;
      --body-spacing: 0.75rem 1rem;
      --footer-spacing: 0.75rem 1rem;
    }
    sl-dialog::part(base) {
      top: var(--scion-dialog-vv-top, 0px);
      bottom: auto;
      height: min(var(--scion-dialog-vv-height, 100dvh), var(--scion-app-height, 100dvh));
      padding: max(env(safe-area-inset-top), 0.5rem) 0.75rem
        max(0.5rem, calc(env(safe-area-inset-bottom, 0px) * (1 - var(--scion-kb-open, 0))));
      box-sizing: border-box;
    }
    sl-dialog::part(panel) {
      max-width: 100%;
      max-height: 100%;
    }
    sl-dialog::part(body) {
      min-height: 0;
    }
  }
`;

export type DialogKeyboardHost = ReactiveControllerHost & HTMLElement;

export interface DialogKeyboardOptions {
  /**
   * Delay in ms for a follow-up visualViewport sync after an editable field
   * receives focus, catching late iOS accessory bars (AutoFill / QuickType)
   * that shrink the visual viewport without firing an immediate resize event.
   * Defaults to `DIALOG_SETTLE_RECHECK_MS`; pass `0` to disable.
   */
  settleRecheckMs?: number;
}

const TEXT_INPUT_TYPES = new Set([
  'text',
  'search',
  'email',
  'url',
  'tel',
  'password',
  'number',
  'date',
  'time',
  'datetime-local',
  'month',
  'week',
]);

function isOpenDialog(el: Element): boolean {
  if (el.tagName !== 'SL-DIALOG') return false;
  const prop = (el as unknown as { open?: unknown }).open;
  if (typeof prop === 'boolean') return prop;
  return el.hasAttribute('open');
}

function isEditableElement(el: Element | null): el is HTMLElement {
  if (!el) return false;
  const tag = el.tagName;
  if (tag === 'TEXTAREA' || tag === 'SL-TEXTAREA') return true;
  if (tag === 'SL-INPUT') {
    const rawType =
      el.getAttribute('type') ?? (el as HTMLElement & { type?: string }).type ?? 'text';
    return TEXT_INPUT_TYPES.has(rawType.toLowerCase());
  }
  if (tag === 'INPUT') {
    const rawType = (el as HTMLInputElement).type || 'text';
    return TEXT_INPUT_TYPES.has(rawType.toLowerCase());
  }
  return (el as HTMLElement).isContentEditable === true;
}

/**
 * Reactive controller that tracks `window.visualViewport` while any
 * `<sl-dialog>` in its host's shadow root is open, writing
 * `--scion-dialog-vv-height` and `--scion-dialog-vv-top` onto the host and
 * scrolling focused text fields into view as the keyboard opens or pans.
 */
export class DialogKeyboardController implements ReactiveController {
  private readonly host: DialogKeyboardHost;
  private readonly settleRecheckMs: number;
  private tracking = false;
  private hasInlineVars = false;
  private attachedRoot: ShadowRoot | null = null;
  private settleTimer: number | null = null;

  constructor(host: DialogKeyboardHost, options?: DialogKeyboardOptions) {
    this.host = host;
    this.settleRecheckMs = options?.settleRecheckMs ?? DIALOG_SETTLE_RECHECK_MS;
    host.addController(this);
  }

  hostConnected(): void {
    this.attachRootListeners();
    this.refresh();
  }

  hostUpdated(): void {
    this.attachRootListeners();
    this.refresh();
  }

  hostDisconnected(): void {
    this.detachRootListeners();
    this.stopTracking();
  }

  /** Imperatively stops visualViewport tracking and clears inline CSS variables. */
  stop(): void {
    this.stopTracking();
  }

  /** Re-checks whether any `<sl-dialog>` in the host shadow root is open. */
  refresh(): void {
    if (!this.host.isConnected) {
      this.stopTracking();
      return;
    }
    if (this.hasOpenDialog()) {
      this.startTracking();
    } else {
      this.stopTracking();
    }
  }

  /** Writes the current `window.visualViewport` dimensions onto the host. */
  sync(): void {
    if (!this.host.isConnected || !this.hasOpenDialog()) return;
    const vv = window.visualViewport;
    if (!vv) return;
    if (Number.isFinite(vv.height) && vv.height > 0) {
      this.host.style.setProperty('--scion-dialog-vv-height', `${vv.height}px`);
      this.hasInlineVars = true;
    }
    if (Number.isFinite(vv.offsetTop)) {
      this.host.style.setProperty('--scion-dialog-vv-top', `${vv.offsetTop}px`);
      this.hasInlineVars = true;
    }
  }

  /** Scrolls the currently focused editable field inside an open dialog into view. */
  scrollFocusedFieldIntoView(fallbackTarget?: EventTarget | null): void {
    const field = this.findFocusedEditableInOpenDialog(fallbackTarget);
    if (field) {
      this.scrollElementIntoView(field);
    }
  }

  private hasOpenDialog(): boolean {
    const root = this.host.shadowRoot;
    if (!root || typeof root.querySelectorAll !== 'function') return false;
    const dialogs = root.querySelectorAll('sl-dialog');
    for (let i = 0; i < dialogs.length; i++) {
      if (isOpenDialog(dialogs[i])) return true;
    }
    return false;
  }

  private isOwnDialogEvent(e: Event): boolean {
    const root = this.host.shadowRoot;
    if (!root) return false;
    const origin = e.composedPath()[0];
    return (
      origin instanceof Element && origin.tagName === 'SL-DIALOG' && origin.getRootNode() === root
    );
  }

  private findFocusedEditableInOpenDialog(fallbackTarget?: EventTarget | null): HTMLElement | null {
    const root = this.host.shadowRoot;
    if (!root) return null;

    let hostLevelEl: Element | null = root.activeElement;
    if (
      !hostLevelEl &&
      fallbackTarget instanceof Element &&
      fallbackTarget.getRootNode() === root
    ) {
      hostLevelEl = fallbackTarget;
    }
    if (!hostLevelEl) return null;

    const dialog = hostLevelEl.closest('sl-dialog');
    if (!dialog || !isOpenDialog(dialog)) return null;

    let deepest: Element = hostLevelEl;
    while (deepest.shadowRoot?.activeElement) {
      deepest = deepest.shadowRoot.activeElement;
    }
    if (isEditableElement(deepest)) return deepest;
    if (isEditableElement(hostLevelEl)) return hostLevelEl;
    return null;
  }

  private scrollElementIntoView(el: HTMLElement): void {
    if (typeof el.scrollIntoView === 'function') {
      el.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    }
  }

  private readonly onVisualViewportChange = (): void => {
    if (!this.hasOpenDialog()) {
      this.stopTracking();
      return;
    }
    this.sync();
    this.scrollFocusedFieldIntoView();
  };

  private readonly onDialogShow = (e: Event): void => {
    if (!this.isOwnDialogEvent(e)) return;
    if (this.hasOpenDialog()) {
      this.startTracking();
    }
  };

  private readonly onDialogAfterShow = (e: Event): void => {
    if (!this.isOwnDialogEvent(e)) return;
    if (this.hasOpenDialog()) {
      this.startTracking();
      this.sync();
      this.scrollFocusedFieldIntoView();
    }
  };

  private readonly onDialogHide = (e: Event): void => {
    if (!this.isOwnDialogEvent(e)) return;
    if (!this.hasOpenDialog()) {
      this.stopTracking();
    }
  };

  private readonly onFocusIn = (e: Event): void => {
    if (!this.hasOpenDialog()) return;
    this.startTracking();
    const field = this.findFocusedEditableInOpenDialog(e.target);
    if (!field) return;
    this.sync();
    this.scrollElementIntoView(field);
    this.scheduleSettleRecheck();
  };

  private scheduleSettleRecheck(): void {
    if (this.settleRecheckMs <= 0) return;
    this.clearSettleTimer();
    this.settleTimer = window.setTimeout(() => {
      this.settleTimer = null;
      if (!this.host.isConnected || !this.hasOpenDialog()) return;
      this.sync();
      this.scrollFocusedFieldIntoView();
    }, this.settleRecheckMs);
  }

  private clearSettleTimer(): void {
    if (this.settleTimer !== null) {
      window.clearTimeout(this.settleTimer);
      this.settleTimer = null;
    }
  }

  private startTracking(): void {
    const vv = window.visualViewport;
    if (!vv) return;
    this.sync();
    if (this.tracking) return;
    this.tracking = true;
    vv.addEventListener('resize', this.onVisualViewportChange);
    vv.addEventListener('scroll', this.onVisualViewportChange);
  }

  private stopTracking(): void {
    this.clearSettleTimer();
    if (!this.tracking && !this.hasInlineVars) return;
    const vv = window.visualViewport;
    if (vv && this.tracking) {
      vv.removeEventListener('resize', this.onVisualViewportChange);
      vv.removeEventListener('scroll', this.onVisualViewportChange);
    }
    this.tracking = false;
    this.hasInlineVars = false;
    this.host.style.removeProperty(DIALOG_VV_HEIGHT_VAR);
    this.host.style.removeProperty(DIALOG_VV_TOP_VAR);
  }

  private attachRootListeners(): void {
    const root = this.host.shadowRoot;
    if (!root || root === this.attachedRoot || typeof root.addEventListener !== 'function') return;
    this.detachRootListeners();
    this.attachedRoot = root;
    root.addEventListener('sl-show', this.onDialogShow);
    root.addEventListener('sl-after-show', this.onDialogAfterShow);
    root.addEventListener('sl-hide', this.onDialogHide);
    root.addEventListener('sl-after-hide', this.onDialogHide);
    root.addEventListener('focusin', this.onFocusIn);
  }

  private detachRootListeners(): void {
    const root = this.attachedRoot;
    if (!root) return;
    if (typeof root.removeEventListener === 'function') {
      root.removeEventListener('sl-show', this.onDialogShow);
      root.removeEventListener('sl-after-show', this.onDialogAfterShow);
      root.removeEventListener('sl-hide', this.onDialogHide);
      root.removeEventListener('sl-after-hide', this.onDialogHide);
      root.removeEventListener('focusin', this.onFocusIn);
    }
    this.attachedRoot = null;
  }
}
