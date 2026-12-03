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

import { LitElement, html } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  DIALOG_SETTLE_RECHECK_MS,
  DIALOG_VV_HEIGHT_VAR,
  DIALOG_VV_TOP_VAR,
  DialogKeyboardController,
  keyboardSafeDialogStyles,
} from './dialog-keyboard.js';

class FakeVisualViewport {
  height = 844;
  offsetTop = 0;
  private listeners = new Map<string, Set<() => void>>();

  addEventListener(type: string, listener: () => void): void {
    let set = this.listeners.get(type);
    if (!set) {
      set = new Set();
      this.listeners.set(type, set);
    }
    set.add(listener);
  }

  removeEventListener(type: string, listener: () => void): void {
    this.listeners.get(type)?.delete(listener);
  }

  fire(type: 'resize' | 'scroll', height: number, offsetTop = this.offsetTop): void {
    this.height = height;
    this.offsetTop = offsetTop;
    for (const listener of this.listeners.get(type) ?? []) listener();
  }

  listenerCount(type?: string): number {
    if (type) return this.listeners.get(type)?.size ?? 0;
    let total = 0;
    for (const set of this.listeners.values()) total += set.size;
    return total;
  }
}

@customElement('test-keyboard-safe-dialog-host')
class TestKeyboardSafeDialogHost extends LitElement {
  static override styles = [keyboardSafeDialogStyles];

  readonly keyboard = new DialogKeyboardController(this);

  @property({ type: Boolean }) open = false;

  override render() {
    return html`
      <sl-dialog label="Test" ?open=${this.open}>
        <sl-textarea data-testid="sl-ta"></sl-textarea>
        <textarea data-testid="native-ta"></textarea>
        <sl-input data-testid="sl-in" type="text"></sl-input>
        <sl-select data-testid="nested-select"></sl-select>
        <sl-button data-testid="action-btn">Submit</sl-button>
      </sl-dialog>
    `;
  }
}

afterEach(() => {
  document.body.replaceChildren();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function mountHost(open = false): Promise<TestKeyboardSafeDialogHost> {
  const el = document.createElement('test-keyboard-safe-dialog-host') as TestKeyboardSafeDialogHost;
  el.open = open;
  document.body.append(el);
  await el.updateComplete;
  return el;
}

describe('DialogKeyboardController', () => {
  it('tracks visualViewport while open, updates on resize/scroll, and cleans up on close', async () => {
    const vv = new FakeVisualViewport();
    vi.stubGlobal('visualViewport', vv);
    const el = await mountHost(false);

    // Closed dialog does not attach listeners or set CSS vars.
    expect(vv.listenerCount()).toBe(0);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('');
    expect(el.style.getPropertyValue(DIALOG_VV_TOP_VAR)).toBe('');

    // Opening starts tracking and seeds properties.
    el.open = true;
    await el.updateComplete;
    expect(vv.listenerCount('resize')).toBe(1);
    expect(vv.listenerCount('scroll')).toBe(1);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('844px');
    expect(el.style.getPropertyValue(DIALOG_VV_TOP_VAR)).toBe('0px');

    // Keyboard shrinks visual viewport and pans offsetTop.
    vv.fire('resize', 370, 0);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('370px');
    expect(el.style.getPropertyValue(DIALOG_VV_TOP_VAR)).toBe('0px');

    vv.fire('scroll', 350, 44);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('350px');
    expect(el.style.getPropertyValue(DIALOG_VV_TOP_VAR)).toBe('44px');

    // Closing removes listeners and clears CSS vars.
    el.open = false;
    await el.updateComplete;
    expect(vv.listenerCount()).toBe(0);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('');
    expect(el.style.getPropertyValue(DIALOG_VV_TOP_VAR)).toBe('');
  });

  it('scrolls focused sl-textarea, textarea, and sl-input into view on focusin and viewport change', async () => {
    const vv = new FakeVisualViewport();
    vi.stubGlobal('visualViewport', vv);
    const el = await mountHost(true);

    const slTextarea = el.shadowRoot!.querySelector<HTMLElement>('[data-testid="sl-ta"]')!;
    const slTextareaScroll = vi.spyOn(slTextarea, 'scrollIntoView').mockImplementation(() => {});

    slTextarea.dispatchEvent(new FocusEvent('focusin', { bubbles: true, composed: true }));
    expect(slTextareaScroll).toHaveBeenCalledWith({ block: 'nearest', inline: 'nearest' });

    const nativeTextarea = el.shadowRoot!.querySelector<HTMLTextAreaElement>(
      '[data-testid="native-ta"]'
    )!;
    const nativeScroll = vi.spyOn(nativeTextarea, 'scrollIntoView').mockImplementation(() => {});
    nativeTextarea.focus();
    nativeTextarea.dispatchEvent(new FocusEvent('focusin', { bubbles: true, composed: true }));
    expect(nativeScroll).toHaveBeenCalledWith({ block: 'nearest', inline: 'nearest' });

    nativeScroll.mockClear();
    vv.fire('resize', 340, 20);
    expect(nativeScroll).toHaveBeenCalledWith({ block: 'nearest', inline: 'nearest' });

    // Non-editable controls (buttons) are not scrolled into view.
    const btn = el.shadowRoot!.querySelector<HTMLElement>('[data-testid="action-btn"]')!;
    const btnScroll = vi.spyOn(btn, 'scrollIntoView').mockImplementation(() => {});
    btn.focus();
    btn.dispatchEvent(new FocusEvent('focusin', { bubbles: true, composed: true }));
    expect(btnScroll).not.toHaveBeenCalled();
  });

  it('performs a settle recheck after field focus to catch late iOS accessory bars', async () => {
    vi.useFakeTimers();
    const vv = new FakeVisualViewport();
    vi.stubGlobal('visualViewport', vv);
    const el = await mountHost(true);

    const nativeTextarea = el.shadowRoot!.querySelector<HTMLTextAreaElement>(
      '[data-testid="native-ta"]'
    )!;
    const scrollSpy = vi.spyOn(nativeTextarea, 'scrollIntoView').mockImplementation(() => {});
    nativeTextarea.focus();
    nativeTextarea.dispatchEvent(new FocusEvent('focusin', { bubbles: true, composed: true }));

    // Simulate iOS accessory bar shrinking visualViewport without firing resize.
    vv.height = 310;
    vv.offsetTop = 12;
    scrollSpy.mockClear();

    vi.advanceTimersByTime(DIALOG_SETTLE_RECHECK_MS);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('310px');
    expect(el.style.getPropertyValue(DIALOG_VV_TOP_VAR)).toBe('12px');
    expect(scrollSpy).toHaveBeenCalledWith({ block: 'nearest', inline: 'nearest' });
  });

  it('ignores bubbled sl-hide events from nested Shoelace popups', async () => {
    const vv = new FakeVisualViewport();
    vi.stubGlobal('visualViewport', vv);
    const el = await mountHost(true);
    expect(vv.listenerCount()).toBe(2);

    const nestedSelect = el.shadowRoot!.querySelector('[data-testid="nested-select"]')!;
    nestedSelect.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    nestedSelect.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));

    // Dialog is still open, so viewport tracking must stay active.
    expect(vv.listenerCount()).toBe(2);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('844px');
  });

  it('cleans up listeners on disconnect and resumes on reconnect while open', async () => {
    const vv = new FakeVisualViewport();
    vi.stubGlobal('visualViewport', vv);
    const el = await mountHost(true);
    expect(vv.listenerCount()).toBe(2);

    el.remove();
    expect(vv.listenerCount()).toBe(0);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('');

    document.body.append(el);
    await el.updateComplete;
    expect(vv.listenerCount()).toBe(2);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('844px');
  });

  it('handles missing visualViewport and implausible height values gracefully', async () => {
    vi.stubGlobal('visualViewport', undefined);
    const el = await mountHost(true);
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('');

    const vv = new FakeVisualViewport();
    vv.height = 0;
    vi.stubGlobal('visualViewport', vv);
    el.keyboard.sync();
    expect(el.style.getPropertyValue(DIALOG_VV_HEIGHT_VAR)).toBe('');
  });

  it('scopes keyboardSafeDialogStyles to mobile/coarse-pointer media query and clamps to --scion-app-height', () => {
    const cssText = keyboardSafeDialogStyles.cssText;
    expect(cssText).toContain('@media (max-width: 768px), (pointer: coarse)');
    expect(cssText).toContain(
      `height: min(var(${DIALOG_VV_HEIGHT_VAR}, 100dvh), var(--scion-app-height, 100dvh))`
    );
    expect(cssText).toContain(`var(${DIALOG_VV_TOP_VAR}, 0px)`);
  });
});
