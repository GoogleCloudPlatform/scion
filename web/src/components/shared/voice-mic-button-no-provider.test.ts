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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const controller = vi.hoisted(() => ({
  toggleTalk: vi.fn(() => Promise.resolve()),
  beginPushToTalk: vi.fn(() => Promise.resolve()),
  endPushToTalk: vi.fn(),
  cancelActiveInput: vi.fn(),
  micOff: vi.fn(),
}));
const loader = vi.hoisted(() => ({ load: vi.fn() }));
const api = vi.hoisted(() => ({ apiFetch: vi.fn() }));

vi.mock('../../client/voice-controller-loader.js', () => ({
  getLoadedVoiceControllerModule: () => ({ getVoiceController: () => controller }),
  loadVoiceController: () => {
    loader.load();
    return Promise.resolve({ getVoiceController: () => controller });
  },
}));
vi.mock('../../client/api.js', () => api);
vi.mock('../../utils/feature-flags.js', () => ({ voiceModeEnabled: () => true }));

import {
  getVoiceToolbarPresentation,
  VOICE_NO_PROVIDER_TEXT,
  type ScionVoiceMicButton,
} from './voice-mic-button.js';
import './voice-mic-button.js';
import {
  publishVoiceChromeSnapshot,
  resetVoiceEventsStateForTests,
  setVoicePreferences,
  type VoiceChromeSnapshot,
} from '../../client/voice-events.js';
import {
  VOICE_PROVIDER_REFRESH_EVENT,
  getVoiceProviderStatus,
  resetVoiceProviderStatus,
} from '../../client/voice-provider-status.js';

const json = (body: unknown, status = 200) =>
  Promise.resolve(new Response(JSON.stringify(body), { status }));

const micOff: VoiceChromeSnapshot = {
  micState: 'mic_off',
  connectionState: 'disconnected',
  localListening: false,
  pendingReplyCount: 0,
  playbackActive: false,
  errorMessage: 'Voice connection failed',
};

describe('toolbar mic with no voice provider configured', () => {
  const mounted: ScionVoiceMicButton[] = [];
  beforeEach(() => {
    api.apiFetch.mockReset();
    controller.toggleTalk.mockClear();
    controller.beginPushToTalk.mockClear();
    loader.load.mockClear();
    resetVoiceProviderStatus();
    setVoicePreferences({ mode: 'toggle_talk' });
  });
  afterEach(() => {
    while (mounted.length) mounted.pop()!.remove();
    resetVoiceEventsStateForTests();
    resetVoiceProviderStatus();
  });

  async function mount(response: Promise<Response> | (() => Promise<Response>)) {
    api.apiFetch.mockImplementation(typeof response === 'function' ? response : () => response);
    const el = document.createElement('scion-voice-mic-button') as ScionVoiceMicButton;
    document.body.appendChild(el);
    mounted.push(el);
    await vi.waitFor(() => expect(api.apiFetch).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
    return el;
  }
  const btn = (el: ScionVoiceMicButton) =>
    el.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!;
  const tip = (el: ScionVoiceMicButton) => el.shadowRoot!.querySelector('[role="tooltip"]');

  it('presentation: exact text, no dot/meter/error, only for confirmed unconfigured', () => {
    const p = getVoiceToolbarPresentation(micOff, undefined, 'toggle_talk', 'unconfigured');
    expect(p.noProvider).toBe(true);
    expect(p.description).toBe('No voice provider is configured.');
    expect(p.title).toBe('No voice provider is configured.');
    expect(p.meterLevel).toBeNull();
    expect(p.turnLabel).toBe('');
    for (const status of ['unknown', 'configured'] as const) {
      const other = getVoiceToolbarPresentation(micOff, undefined, 'toggle_talk', status);
      expect(other.noProvider).toBe(false);
      expect(other.description).toBe('');
    }
  });

  it('grays the whole control with an exact accessible description and no dot', async () => {
    const el = await mount(json({ provider: '', status: 'unavailable' }));
    expect(getVoiceProviderStatus()).toBe('unconfigured');
    const b = btn(el);
    expect(b.getAttribute('aria-disabled')).toBe('true');
    expect(b.hasAttribute('disabled')).toBe(false); // stays focusable
    expect(b.hasAttribute('title')).toBe(false);
    const describedBy = b.getAttribute('aria-describedby')!;
    const desc = el.shadowRoot!.getElementById(describedBy)!;
    expect(desc.textContent!.trim()).toBe(VOICE_NO_PROVIDER_TEXT);
    expect(VOICE_NO_PROVIDER_TEXT).toBe('No voice provider is configured.');
    expect(el.shadowRoot!.querySelector('.voice-status-dot')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-voice-meter-status]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-voice-turn-label]')).toBeNull();
    expect(el.shadowRoot!.querySelector('.voice-mic-glyph')).toBeNull();
  });

  it('activation by click, Enter, Space, pointer and touch never reaches the controller', async () => {
    const el = await mount(json({ provider: '' }));
    const b = btn(el);
    b.click();
    for (const key of ['Enter', ' ']) {
      b.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }));
      b.dispatchEvent(new KeyboardEvent('keyup', { key, bubbles: true, cancelable: true }));
    }
    for (const pointerType of ['mouse', 'touch']) {
      b.dispatchEvent(
        new PointerEvent('pointerdown', {
          pointerId: 1,
          isPrimary: true,
          button: 0,
          pointerType,
          bubbles: true,
          cancelable: true,
        })
      );
      b.dispatchEvent(new PointerEvent('pointerup', { pointerId: 1, bubbles: true }));
    }
    await new Promise((r) => setTimeout(r, 0));
    expect(loader.load).not.toHaveBeenCalled();
    expect(controller.toggleTalk).not.toHaveBeenCalled();
    expect(controller.beginPushToTalk).not.toHaveBeenCalled();
  });

  it('push-to-talk preference is also inert', async () => {
    setVoicePreferences({ mode: 'push_to_talk' });
    const el = await mount(json({ provider: '' }));
    btn(el).dispatchEvent(
      new PointerEvent('pointerdown', {
        pointerId: 1,
        isPrimary: true,
        button: 0,
        pointerType: 'touch',
        bubbles: true,
        cancelable: true,
      })
    );
    btn(el).dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    expect(controller.beginPushToTalk).not.toHaveBeenCalled();
  });

  it('a tap or Enter reveals the explanation, Escape or an outside tap dismisses it', async () => {
    const el = await mount(json({ provider: '' }));
    const control = () => el.shadowRoot!.querySelector<HTMLElement>('.voice-toolbar-control')!;
    expect(control().dataset.tipOpen).toBe('false');
    btn(el).dispatchEvent(
      new PointerEvent('pointerdown', {
        pointerId: 1,
        isPrimary: true,
        button: 0,
        pointerType: 'touch',
        bubbles: true,
        cancelable: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(control().dataset.tipOpen).toBe('true');
    expect(tip(el)!.textContent!.trim()).toBe(VOICE_NO_PROVIDER_TEXT);
    btn(el).dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await el.updateComplete;
    expect(control().dataset.tipOpen).toBe('false');
    btn(el).dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await el.updateComplete;
    expect(control().dataset.tipOpen).toBe('true');
    document.body.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(control().dataset.tipOpen).toBe('false');
  });

  it('restores normal controls after a refresh finds a provider, without opening the mic', async () => {
    let body: unknown = { provider: '' };
    const el = await mount(() => json(body));
    expect(btn(el).dataset.noProvider).toBe('true');
    body = { provider: 'gemini' };
    window.dispatchEvent(new CustomEvent(VOICE_PROVIDER_REFRESH_EVENT));
    await vi.waitFor(() => expect(getVoiceProviderStatus()).toBe('configured'));
    await el.updateComplete;
    expect(btn(el).dataset.noProvider).toBeUndefined();
    expect(btn(el).getAttribute('aria-label')).toContain('Voice microphone off');
    expect(el.shadowRoot!.querySelector('.voice-status-dot')).not.toBeNull();
    expect(tip(el)).toBeNull();
    expect(controller.toggleTalk).not.toHaveBeenCalled();
    expect(loader.load).not.toHaveBeenCalled();
  });

  it.each([
    ['network error', () => Promise.reject(new TypeError('network'))],
    ['policy denial', () => json({ error: { code: 'forbidden' } }, 403)],
    ['server error', () => json({ error: { code: 'unavailable' } }, 503)],
    [
      'configured provider with missing credentials',
      () => json({ provider: 'openai', status: 'unavailable' }),
    ],
    ['response without a provider field', () => json({ status: 'unavailable' })],
  ])('keeps normal controls on %s', async (_name, response) => {
    const el = await mount(response);
    expect(btn(el).dataset.noProvider).toBeUndefined();
    expect(btn(el).getAttribute('aria-label')).toContain('Voice microphone off');
    expect(tip(el)).toBeNull();
  });

  it('stays normal while the check is still loading', async () => {
    const el = await mount(new Promise<Response>(() => undefined));
    expect(getVoiceProviderStatus()).toBe('unknown');
    expect(btn(el).dataset.noProvider).toBeUndefined();
  });

  it('does not hide a live microphone if the provider is later reported unconfigured', async () => {
    let body: unknown = { provider: 'gemini' };
    const el = await mount(() => json(body));
    publishVoiceChromeSnapshot({ ...micOff, micState: 'sending', connectionState: 'connected' });
    body = { provider: '' };
    window.dispatchEvent(new CustomEvent(VOICE_PROVIDER_REFRESH_EVENT));
    await vi.waitFor(() => expect(getVoiceProviderStatus()).toBe('unconfigured'));
    await el.updateComplete;
    expect(btn(el).dataset.noProvider).toBeUndefined();
    expect(btn(el).getAttribute('aria-pressed')).toBe('true');
  });
});
