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
  getVoiceTurnDetection,
  resetVoiceEventsStateForTests,
  setVoiceCapabilities,
} from '../../client/voice-events.js';
import {
  resetServerFlagStateForTests,
  setServerFlags,
  VOICE_DEBUG_TRANSCRIPT_FLAG,
  VOICE_MEMORY_FLAG,
  VOICE_MODE_FLAG,
} from '../../utils/feature-flags.js';
import './profile-voice.js';
import type { ScionPageProfileVoice } from './profile-voice.js';

describe('scion-page-profile-voice', () => {
  let el: ScionPageProfileVoice;
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
    resetVoiceEventsStateForTests();
    resetServerFlagStateForTests();
    setServerFlags({ [VOICE_MODE_FLAG]: false });
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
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

  describe('hands-free turn detection preference', () => {
    const toggle = () =>
      el.shadowRoot?.querySelector('#turn-detection-auto') as unknown as {
        checked: boolean;
        dispatchEvent: (e: Event) => boolean;
      } | null;

    it('is hidden and never saved while the experiment is off', async () => {
      await mountWithMe({ voiceMode: 'toggle_talk', voiceTurnDetection: 'auto' });
      expect(toggle()).toBeNull();
      expect(el.shadowRoot?.textContent).not.toContain('Hands-free turn detection');
      // A saved value still hydrates (hub-side enforcement and the controller gate on the flag).
      expect(getVoiceTurnDetection()).toBe('auto');

      fetchMock.mockResolvedValueOnce(new Response('{}', { status: 200 }));
      const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
        b.textContent?.includes('Save preferences')
      ) as HTMLElement;
      saveBtn.click();
      await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
      const [, init] = fetchMock.mock.calls[1] as [string, RequestInit];
      expect(JSON.parse(init.body as string).preferences).not.toHaveProperty('voiceTurnDetection');
    });

    it('loads the saved value, saves changes via PATCH and updates the live preference when hub.voice_mode is on', async () => {
      setServerFlags({ [VOICE_MODE_FLAG]: true });
      fetchMock.mockImplementation((input: string) => {
        if (input === '/auth/me') {
          return Promise.resolve(
            new Response(
              JSON.stringify({ id: 'user-123', preferences: { voiceMode: 'toggle_talk' } }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (input === '/api/v1/voice/voices') {
          return Promise.resolve(
            new Response(
              JSON.stringify({ provider: 'simulator', status: 'unavailable', voices: [] }),
              {
                status: 200,
                headers: { 'Content-Type': 'application/json' },
              }
            )
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      });
      el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('sl-radio-group')).toBeTruthy();
      });
      expect(toggle()).not.toBeNull();
      expect(toggle()!.checked).toBe(false);
      expect(getVoiceTurnDetection()).toBe('manual');

      toggle()!.checked = true;
      toggle()!.dispatchEvent(new Event('sl-change'));
      await el.updateComplete;
      const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
        b.textContent?.includes('Save preferences')
      ) as HTMLElement;
      saveBtn.click();
      await vi.waitFor(() => expect(getVoiceTurnDetection()).toBe('auto'));
      const patchCall = fetchMock.mock.calls.find((c) => c[0] === '/api/v1/users/user-123')!;
      expect(JSON.parse(patchCall[1]?.body as string).preferences).toMatchObject({
        voiceMode: 'toggle_talk',
        voiceTurnDetection: 'auto',
      });
    });

    it('shows a saved auto value as on when hub.voice_mode is on', async () => {
      setServerFlags({ [VOICE_MODE_FLAG]: true });
      fetchMock.mockImplementation((input: string) => {
        if (input === '/auth/me') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'user-123',
                preferences: { voiceMode: 'toggle_talk', voiceTurnDetection: 'auto' },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (input === '/api/v1/voice/voices') {
          return Promise.resolve(
            new Response(
              JSON.stringify({ provider: 'simulator', status: 'unavailable', voices: [] }),
              {
                status: 200,
                headers: { 'Content-Type': 'application/json' },
              }
            )
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      });
      el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(toggle()).not.toBeNull();
      });
      expect(toggle()!.checked).toBe(true);
    });

    it('keeps hands-free, memory tab, and debug transcript hidden when hub.voice_mode is off despite stale child flags, preserving saved preferences', async () => {
      setServerFlags({
        [VOICE_MODE_FLAG]: false,
        [VOICE_MEMORY_FLAG]: true,
        [VOICE_DEBUG_TRANSCRIPT_FLAG]: true,
      });
      window.history.pushState({}, '', '/profile/voice?tab=memory&entry=entry-42');
      try {
        await mountWithMe({
          voiceMode: 'toggle_talk',
          voiceHotwordPhrases: ['Hey Scion'],
          voiceTurnDetection: 'auto',
          voicePresets: { gemini: 'Aoede' },
        });
        expect(el.shadowRoot?.textContent).toContain(
          'Voice Mode is currently disabled on this Hub'
        );
        expect(toggle()).toBeNull();
        expect(el.shadowRoot?.querySelector('[role="tablist"]')).toBeNull();
        expect(el.shadowRoot?.querySelector('scion-profile-voice-memory')).toBeNull();
        expect(el.shadowRoot?.querySelector('scion-voice-debug-transcript-privacy')).toBeNull();
        expect(getVoiceTurnDetection()).toBe('auto');

        fetchMock.mockResolvedValueOnce(new Response('{}', { status: 200 }));
        const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
          b.textContent?.includes('Save preferences')
        ) as HTMLElement;
        saveBtn.click();
        await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
        const [, init] = fetchMock.mock.calls[1] as [string, RequestInit];
        const saved = JSON.parse(init.body as string).preferences;
        expect(saved).not.toHaveProperty('voiceTurnDetection');
        expect(saved).not.toHaveProperty('voicePresets');
      } finally {
        window.history.pushState({}, '', '/profile/voice');
      }
    });

    it('keeps Voice gates closed when server flags are unreadable/absent', async () => {
      resetServerFlagStateForTests();
      delete window.__SCION_FEATURES__;
      await mountWithMe({ voiceMode: 'toggle_talk', voiceTurnDetection: 'auto' });
      expect(el.shadowRoot?.textContent).toContain('Voice Mode is currently disabled on this Hub');
      expect(toggle()).toBeNull();
      expect(el.shadowRoot?.querySelector('[role="tablist"]')).toBeNull();
      expect(el.shadowRoot?.querySelector('scion-voice-debug-transcript-privacy')).toBeNull();
    });

    it('falls back cleanly from an open Memory tab when hub.voice_mode is toggled off', async () => {
      setServerFlags({ [VOICE_MODE_FLAG]: true, [VOICE_MEMORY_FLAG]: true });
      fetchMock.mockImplementation((input: string) => {
        if (input === '/auth/me') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'user-123',
                preferences: { voiceMode: 'toggle_talk', voiceTurnDetection: 'auto' },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (input === '/api/v1/voice/voices') {
          return Promise.resolve(
            new Response(
              JSON.stringify({ provider: 'simulator', status: 'unavailable', voices: [] }),
              {
                status: 200,
                headers: { 'Content-Type': 'application/json' },
              }
            )
          );
        }
        if (input === '/api/v1/voice/memory') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                memory_version: 1,
                paused: false,
                limit: 20,
                startup_limit: 5,
                entries: [],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      });
      el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('#voice-tab-memory')).not.toBeNull();
      });
      (el.shadowRoot?.querySelector('#voice-tab-memory') as HTMLButtonElement).click();
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('scion-profile-voice-memory')).not.toBeNull();
      });

      // Turn parent hub.voice_mode off while child flag stays true -> tab closes cleanly.
      setServerFlags({ [VOICE_MODE_FLAG]: false, [VOICE_MEMORY_FLAG]: true });
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[role="tablist"]')).toBeNull();
      expect(el.shadowRoot?.querySelector('scion-profile-voice-memory')).toBeNull();
      expect(el.shadowRoot?.textContent).toContain('Voice Mode is currently disabled on this Hub');
      expect(toggle()).toBeNull();
      expect(getVoiceTurnDetection()).toBe('auto');
    });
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
    // Experiment-off guard: never fetches /api/v1/voice/voices and never sends voicePresets.
    expect(fetchMock.mock.calls.map((c) => c[0])).not.toContain('/api/v1/voice/voices');
    expect(el.shadowRoot?.textContent).toContain(
      'Preset voice selection is available when Hub Voice Mode is enabled'
    );
  });

  it('loads preset voices when hub.voice_mode is enabled, filters client-side, and saves personal override vs Use Hub default', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });

    const sampleCatalog = {
      provider: 'gemini',
      model: 'gemini-4-live',
      status: 'ready',
      stale: false,
      voices: [
        {
          id: 'Aoede',
          display_name: 'Aoede',
          description: 'Breezy, middle pitch',
          locale: 'en-US',
          gender: 'FEMALE',
        },
        {
          id: 'Puck',
          display_name: 'Puck',
          description: 'Upbeat, energetic',
          locale: 'en-US',
          gender: 'MALE',
        },
      ],
      total_count: 2,
      hub_default_voice: 'Puck',
      user_voice: '',
      effective_voice: 'Puck',
      effective_source: 'hub',
      user_voice_compatible: true,
      hub_voice_compatible: true,
      unavailable_reason: '',
      applies_at: 'next_session',
    };

    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(JSON.stringify({ id: 'user-123', preferences: {} }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (input === '/api/v1/voice/voices') {
        return Promise.resolve(
          new Response(JSON.stringify(sampleCatalog), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'user-123' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('sl-select[label="Preferred preset voice"]')
      ).toBeTruthy();
    });

    const text = (el.shadowRoot?.textContent ?? '').replace(/\s+/g, ' ');
    expect(text).toContain('Effective voice: Puck (Hub default)');
    expect(text).toContain(
      'Voice changes apply at your next voice session for both immediate and delayed replies.'
    );

    // Client-side search filters cached options without extra fetches.
    const callCountBeforeSearch = fetchMock.mock.calls.length;
    const filterInput = el.shadowRoot?.querySelector(
      'sl-input[label="Filter voices"]'
    ) as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    filterInput.value = 'aoede';
    filterInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    const filteredValues = Array.from(
      el.shadowRoot?.querySelectorAll('sl-select[label="Preferred preset voice"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(filteredValues).toEqual(['', 'Aoede']);
    expect(fetchMock.mock.calls.length).toBe(callCountBeforeSearch);

    // Select personal override Aoede and save.
    const voiceSelect = el.shadowRoot?.querySelector(
      'sl-select[label="Preferred preset voice"]'
    ) as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    voiceSelect.value = 'Aoede';
    voiceSelect.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Save preferences')
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('(Personal override)');
    });
    const patchCall = fetchMock.mock.calls.find(
      (c) => c[0] === '/api/v1/users/user-123' && (c[1] as RequestInit)?.method === 'PATCH'
    );
    expect(patchCall).toBeTruthy();
    expect(JSON.parse((patchCall?.[1] as RequestInit).body as string)).toEqual({
      preferences: {
        voiceMode: 'push_to_talk',
        voiceHotwordPhrases: [],
        voiceTurnDetection: 'manual',
        voicePresets: { gemini: 'Aoede' },
      },
    });

    // Revert to "Use Hub default" ("") and save again.
    voiceSelect.value = '';
    voiceSelect.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('(Hub default)');
    });
    const patchCalls = fetchMock.mock.calls.filter(
      (c) => c[0] === '/api/v1/users/user-123' && (c[1] as RequestInit)?.method === 'PATCH'
    );
    expect(patchCalls.length).toBe(2);
    expect(JSON.parse((patchCalls[1]?.[1] as RequestInit).body as string)).toEqual({
      preferences: {
        voiceMode: 'push_to_talk',
        voiceHotwordPhrases: [],
        voiceTurnDetection: 'manual',
        voicePresets: { gemini: '' },
      },
    });
  });

  it('explains incompatible saved personal voice with warning alert while preserving the selection', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });

    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'user-123',
              preferences: { voicePresets: { gemini: 'LegacyVoice' } },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            provider: 'gemini',
            model: 'gemini-4-live',
            status: 'ready',
            stale: false,
            voices: [{ id: 'Puck', display_name: 'Puck', locale: 'en-US' }],
            total_count: 1,
            hub_default_voice: 'Puck',
            user_voice: 'LegacyVoice',
            effective_voice: 'Puck',
            effective_source: 'hub',
            user_voice_compatible: false,
            hub_voice_compatible: true,
            unavailable_reason:
              'Your saved voice "LegacyVoice" is unavailable for gemini (gemini-4-live). Your selection is preserved; using Hub default (Puck).',
            applies_at: 'next_session',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const warn = el.shadowRoot?.querySelector(
        '[data-section="preset-voice"] sl-alert[variant="warning"]'
      );
      expect(warn).toBeTruthy();
    });

    const text = el.shadowRoot?.textContent ?? '';
    expect(text).toContain('LegacyVoice');
    expect(text).toContain('unavailable');
    expect(text).toContain('preserved');
    expect(text).toContain('Hub default (Puck)');

    // Selection is preserved in the select control.
    const optionValues = Array.from(
      el.shadowRoot?.querySelectorAll('sl-select[label="Preferred preset voice"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(optionValues).toEqual(['', 'Puck', 'LegacyVoice']);
  });

  it('shows neutral alerts for unavailable and stale_cached catalog states without leaking admin metadata', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });

    // 1. Unavailable catalog state
    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(JSON.stringify({ id: 'user-123', preferences: {} }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            provider: 'gemini',
            model: 'gemini-4-live',
            status: 'unavailable',
            stale: false,
            voices: [],
            total_count: 0,
            hub_default_voice: '',
            user_voice: '',
            effective_voice: '',
            effective_source: 'provider_default',
            user_voice_compatible: true,
            hub_voice_compatible: true,
            unavailable_reason: '',
            applies_at: 'next_session',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const neutral = el.shadowRoot?.querySelector(
        '[data-section="preset-voice"] sl-alert[variant="neutral"]'
      );
      expect(neutral).toBeTruthy();
    });
    const unavailableText = el.shadowRoot?.textContent ?? '';
    expect(unavailableText).toContain('Preset voice options are currently unavailable');
    expect(unavailableText).not.toContain('API key');
    expect(unavailableText).not.toContain('credential');
    expect(
      Array.from(
        el.shadowRoot?.querySelectorAll('sl-select[label="Preferred preset voice"] sl-option') ?? []
      ).map((o) => o.getAttribute('value'))
    ).toEqual(['']);

    // 2. Stale cached catalog state
    el.remove();
    fetchMock.mockReset();
    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(JSON.stringify({ id: 'user-123', preferences: {} }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            provider: 'gemini',
            model: 'gemini-4-live',
            status: 'stale_cached',
            stale: true,
            voices: [{ id: 'Aoede', display_name: 'Aoede', locale: 'en-US' }],
            total_count: 1,
            hub_default_voice: '',
            user_voice: '',
            effective_voice: '',
            effective_source: 'provider_default',
            user_voice_compatible: true,
            hub_voice_compatible: true,
            unavailable_reason: '',
            applies_at: 'next_session',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Showing cached preset voices');
    });
    expect(
      Array.from(
        el.shadowRoot?.querySelectorAll('sl-select[label="Preferred preset voice"] sl-option') ?? []
      ).map((o) => o.getAttribute('value'))
    ).toEqual(['', 'Aoede']);
  });

  it('displays active OpenAI Realtime provider, filters 10-voice catalog, and saves openai voicePresets while preserving other prefs', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });

    const openaiVoices = [
      'alloy',
      'ash',
      'ballad',
      'coral',
      'echo',
      'sage',
      'shimmer',
      'verse',
      'marin',
      'cedar',
    ].map((id) => ({
      id,
      display_name: id.charAt(0).toUpperCase() + id.slice(1),
      description: `${id} preset`,
      locale: 'en-US',
    }));

    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'user-123',
              preferences: {
                voiceMode: 'toggle_talk',
                voiceHotwordPhrases: ['Hey Scion'],
                voiceTurnDetection: 'auto',
                voicePresets: { gemini: 'Aoede' },
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (input === '/api/v1/voice/voices') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              provider: 'openai',
              model: 'gpt-realtime-2.1',
              status: 'ready',
              stale: false,
              voices: openaiVoices,
              total_count: 10,
              hub_default_voice: 'coral',
              user_voice: '',
              effective_voice: 'coral',
              effective_source: 'hub',
              user_voice_compatible: true,
              hub_voice_compatible: true,
              unavailable_reason: '',
              applies_at: 'next_session',
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-effective-voice-summary]')).toBeTruthy();
    });

    const summary = el.shadowRoot?.querySelector('[data-effective-voice-summary]')?.textContent;
    expect(summary).toContain('Active provider:');
    expect(summary).toContain('OpenAI Realtime');
    expect(summary).toContain('Coral');
    expect(
      el.shadowRoot?.querySelectorAll('sl-select[label="Preferred preset voice"] sl-option').length
    ).toBe(11); // Use Hub default + 10 OpenAI voices

    // Filter client-side and select alloy
    const filterInput = el.shadowRoot?.querySelector(
      'sl-input[label="Filter voices"]'
    ) as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    filterInput.value = 'alloy';
    filterInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    expect(
      Array.from(
        el.shadowRoot?.querySelectorAll('sl-select[label="Preferred preset voice"] sl-option') ?? []
      ).map((o) => o.getAttribute('value'))
    ).toEqual(['', 'alloy']);

    const voiceSelect = el.shadowRoot?.querySelector(
      'sl-select[label="Preferred preset voice"]'
    ) as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    voiceSelect.value = 'alloy';
    voiceSelect.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Save preferences')
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock.mock.calls.some((c) => c[0] === '/api/v1/users/user-123')).toBe(true);
    });
    const patchCall = fetchMock.mock.calls.find((c) => c[0] === '/api/v1/users/user-123')!;
    const body = JSON.parse(patchCall[1]?.body as string) as {
      preferences: Record<string, unknown>;
    };
    expect(body.preferences).toEqual({
      voiceMode: 'toggle_talk',
      voiceHotwordPhrases: ['Hey Scion'],
      voiceTurnDetection: 'auto',
      voicePresets: { openai: 'alloy' },
    });
  });

  it('omits voicePresets from PATCH when activeProvider is simulator so saving other preferences never 400s', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true });

    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(
            JSON.stringify({ id: 'user-123', preferences: { voiceMode: 'toggle_talk' } }),
            {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            }
          )
        );
      }
      if (input === '/api/v1/voice/voices') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              provider: 'simulator',
              model: '',
              status: 'unavailable',
              stale: false,
              voices: [],
              total_count: 0,
              hub_default_voice: '',
              user_voice: '',
              effective_voice: '',
              effective_source: 'provider_default',
              user_voice_compatible: true,
              hub_voice_compatible: true,
              unavailable_reason: '',
              applies_at: 'next_session',
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-effective-voice-summary]')?.textContent).toContain(
        'Simulator'
      );
    });

    const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Save preferences')
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock.mock.calls.some((c) => c[0] === '/api/v1/users/user-123')).toBe(true);
    });
    const patchCall = fetchMock.mock.calls.find((c) => c[0] === '/api/v1/users/user-123')!;
    const body = JSON.parse(patchCall[1]?.body as string) as {
      preferences: Record<string, unknown>;
    };
    expect(body.preferences).not.toHaveProperty('voicePresets');
  });

  it('shows per-site Safari microphone guidance without requesting the microphone', async () => {
    const getUserMedia = vi.fn();
    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia },
      configurable: true,
    });
    await mountWithMe();
    const details = el.shadowRoot?.querySelector('#safari-mic-help sl-details');
    expect(details).toBeTruthy();
    expect(details?.getAttribute('summary')).toContain('Safari');
    expect(details?.getAttribute('summary')).toContain('Chrome');
    const text = (el.shadowRoot?.querySelector('#safari-mic-help')?.textContent ?? '').replace(
      /\s+/g,
      ' '
    );
    expect(text).toContain('Set Microphone to Allow');
    expect(text).toContain('Settings for This Website');
    expect(text).toContain('Website Settings');
    expect(text).toContain('Chrome on iPhone');
    expect(text).toContain(
      'Voice asks for microphone access when you activate the mic. In hands-free mode it stays on between turns. Turn the mic off to stop listening. Connecting or changing preferences won’t turn it on.'
    );
    expect(text).not.toMatch(/only when you start talking|when you stop talking/);
    expect(getUserMedia).not.toHaveBeenCalled();
  });

  it('renders native tablist with arrow-key navigation and lazy Memory tab when hub.voice_memory is enabled', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true, 'hub.voice_memory': true });

    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(JSON.stringify({ id: 'user-123', preferences: {} }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (input === '/api/v1/voice/memory') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              memory_version: 1,
              paused: false,
              limit: 20,
              startup_limit: 5,
              entries: [],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[role="tablist"]')).not.toBeNull();
    });

    const settingsTab = el.shadowRoot?.querySelector('#voice-tab-settings') as HTMLButtonElement;
    const memoryTab = el.shadowRoot?.querySelector('#voice-tab-memory') as HTMLButtonElement;
    expect(settingsTab.tagName).toBe('BUTTON');
    expect(settingsTab.getAttribute('role')).toBe('tab');
    expect(settingsTab.getAttribute('aria-selected')).toBe('true');
    expect(memoryTab.getAttribute('aria-selected')).toBe('false');

    // ArrowRight switches to Memory tab and lazily mounts <scion-profile-voice-memory>
    const tablist = el.shadowRoot?.querySelector('[role="tablist"]') as HTMLElement;
    tablist.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-profile-voice-memory')).not.toBeNull();
    });
    expect(memoryTab.getAttribute('aria-selected')).toBe('true');
    expect(memoryTab.textContent?.trim()).toBe('Memory (0 / 20)');
  });

  it('supports /profile/voice?tab=memory&entry=<id> deep link', async () => {
    setServerFlags({ [VOICE_MODE_FLAG]: true, 'hub.voice_memory': true });
    window.history.pushState({}, '', '/profile/voice?tab=memory&entry=entry-42');

    fetchMock.mockImplementation((input: string) => {
      if (input === '/auth/me') {
        return Promise.resolve(
          new Response(JSON.stringify({ id: 'user-123', preferences: {} }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (input === '/api/v1/voice/memory') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              memory_version: 2,
              paused: false,
              limit: 20,
              startup_limit: 5,
              entries: [],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    el = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const mem = el.shadowRoot?.querySelector('scion-profile-voice-memory') as {
        focusedEntryId?: string;
      } | null;
      expect(mem).not.toBeNull();
      expect(mem?.focusedEntryId).toBe('entry-42');
    });

    window.history.pushState({}, '', '/profile/voice');
  });
});
