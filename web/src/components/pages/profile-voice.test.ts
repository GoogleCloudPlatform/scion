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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import {
  getVoicePreferences,
  resetVoiceEventsStateForTests,
  setVoiceCapabilities,
} from '../../client/voice-events.js';
import {
  resetServerFlagStateForTests,
  setServerFlags,
  VOICE_MODE_FLAG,
} from '../../utils/feature-flags.js';
import './profile-voice.js';
import type { ScionPageProfileVoice } from './profile-voice.js';

describe('scion-page-profile-voice', () => {
  let el: ScionPageProfileVoice;
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    resetVoiceEventsStateForTests();
    resetServerFlagStateForTests();
    setServerFlags({ [VOICE_MODE_FLAG]: false });
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    vi.unstubAllGlobals();
  });

  async function mountWithMe(
    preferences?: Record<string, unknown>
  ): Promise<ScionPageProfileVoice> {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ id: 'user-123', preferences }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-radio-group')).toBeTruthy();
    });
    return el;
  }

  it('loads saved hotword preference and labels Hotword unavailable without opening the mic', async () => {
    const getUserMedia = vi.fn();
    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia },
      configurable: true,
    });

    await mountWithMe({ voiceMode: 'hotword', voiceHotwordPhrases: ['Hey Scion'] });

    const text = el.shadowRoot?.textContent ?? '';
    expect(text).toContain('Voice Mode is currently disabled on this Hub');
    expect(text).toContain('Hotword');
    expect(text).toContain('Unavailable');
    expect(text).toContain('Hey Scion');
    expect(getVoicePreferences()).toEqual({ mode: 'hotword', hotwordPhrases: ['Hey Scion'] });
    expect(getUserMedia).not.toHaveBeenCalled();

    // Restoring capabilities updates UI without opening mic.
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    await el.updateComplete;
    expect(getUserMedia).not.toHaveBeenCalled();
  });

  it('trims phrases, rejects empty/duplicate/control chars, preserves phrases across mode changes, and saves via PATCH', async () => {
    await mountWithMe({});

    const input = el.shadowRoot?.querySelector('sl-input') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    const addBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Add phrase')
    ) as HTMLElement;

    // Empty rejected
    input.value = '   ';
    input.dispatchEvent(new Event('sl-input'));
    addBtn.click();
    await el.updateComplete;
    expect(el.shadowRoot?.textContent).toContain('non-empty');

    // Valid phrase trimmed
    input.value = '  Hey <Scion>  ';
    input.dispatchEvent(new Event('sl-input'));
    addBtn.click();
    await el.updateComplete;
    const phraseEl = el.shadowRoot?.querySelector('.phrase-text');
    expect(phraseEl?.textContent).toBe('Hey <Scion>');

    // Case-insensitive duplicate rejected
    input.value = 'hey <scion>';
    input.dispatchEvent(new Event('sl-input'));
    addBtn.click();
    await el.updateComplete;
    expect(el.shadowRoot?.textContent).toContain('already in your list');

    // Control char rejected
    input.value = 'bad\nphrase';
    input.dispatchEvent(new Event('sl-input'));
    addBtn.click();
    await el.updateComplete;
    expect(el.shadowRoot?.textContent).toContain('control characters');

    // Switch mode and save
    const radioGroup = el.shadowRoot?.querySelector('sl-radio-group') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    radioGroup.value = 'toggle_talk';
    radioGroup.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ id: 'user-123' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Save preferences')
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(getVoicePreferences()).toEqual({
        mode: 'toggle_talk',
        hotwordPhrases: ['Hey <Scion>'],
      });
    });
    const [url, init] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(url).toBe('/api/v1/users/user-123');
    expect(init.method).toBe('PATCH');
    expect(JSON.parse(init.body as string)).toEqual({
      preferences: {
        voiceMode: 'toggle_talk',
        voiceHotwordPhrases: ['Hey <Scion>'],
      },
    });
  });
});
