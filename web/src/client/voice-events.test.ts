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

import { describe, it, expect, beforeEach, vi } from 'vitest';
import {
  getEffectiveVoiceMode,
  getVoiceCapabilities,
  getVoicePreferences,
  hydrateVoicePreferences,
  resetVoiceEventsStateForTests,
  setVoiceCapabilities,
  setVoicePreferences,
  VOICE_CAPABILITIES_CHANGED_EVENT,
  VOICE_PREFERENCES_CHANGED_EVENT,
  voiceMicStateLabel,
} from './voice-events.js';

describe('voice-events preference and capability seam', () => {
  beforeEach(() => {
    resetVoiceEventsStateForTests();
  });

  it('defaults to push_to_talk with empty hotwordPhrases when absent', () => {
    hydrateVoicePreferences(undefined);
    expect(getVoicePreferences()).toEqual({ mode: 'push_to_talk', hotwordPhrases: [] });
    expect(getEffectiveVoiceMode()).toBe('push_to_talk');
  });

  it('preserves saved hotword mode and returns null from getEffectiveVoiceMode while unavailable', () => {
    hydrateVoicePreferences({ voiceMode: 'hotword', voiceHotwordPhrases: ['Hey Scion'] });
    expect(getVoicePreferences()).toEqual({ mode: 'hotword', hotwordPhrases: ['Hey Scion'] });
    expect(getVoiceCapabilities().hotwordAvailable).toBe(false);
    expect(getEffectiveVoiceMode()).toBeNull();
  });

  it('preserves saved toggle_talk mode and returns null while toggleTalkAvailable is false', () => {
    setVoiceCapabilities({ toggleTalkAvailable: false });
    setVoicePreferences({ mode: 'toggle_talk' });
    expect(getEffectiveVoiceMode()).toBeNull();

    setVoiceCapabilities({ toggleTalkAvailable: true });
    expect(getEffectiveVoiceMode()).toBe('toggle_talk');
  });

  it('preserves hotwordPhrases across mode changes and dispatches change events', () => {
    const prefListener = vi.fn();
    const capListener = vi.fn();
    window.addEventListener(VOICE_PREFERENCES_CHANGED_EVENT, prefListener);
    window.addEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, capListener);
    try {
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: ['Hey Scion', 'Scion'] });
      setVoicePreferences({ mode: 'push_to_talk' });
      expect(getVoicePreferences()).toEqual({
        mode: 'push_to_talk',
        hotwordPhrases: ['Hey Scion', 'Scion'],
      });
      expect(prefListener).toHaveBeenCalledTimes(2);

      setVoiceCapabilities({ hotwordAvailable: true });
      expect(capListener).toHaveBeenCalledTimes(1);
    } finally {
      window.removeEventListener(VOICE_PREFERENCES_CHANGED_EVENT, prefListener);
      window.removeEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, capListener);
    }
  });
});

describe('turn detection preference', () => {
  it('defaults to manual and resets with the module state', async () => {
    const events = await import('./voice-events.js');
    events.resetVoiceEventsStateForTests();
    expect(events.getVoiceTurnDetection()).toBe('manual');
    events.setVoiceTurnDetection('auto');
    expect(events.getVoiceTurnDetection()).toBe('auto');
    events.resetVoiceEventsStateForTests();
    expect(events.getVoiceTurnDetection()).toBe('manual');
  });

  it('hydrates from the saved user preference and treats anything but auto as manual', async () => {
    const events = await import('./voice-events.js');
    events.resetVoiceEventsStateForTests();
    events.hydrateVoicePreferences({ voiceMode: 'toggle_talk', voiceTurnDetection: 'auto' });
    expect(events.getVoiceTurnDetection()).toBe('auto');
    events.hydrateVoicePreferences({ voiceMode: 'toggle_talk', voiceTurnDetection: 'bogus' });
    expect(events.getVoiceTurnDetection()).toBe('manual');
    events.hydrateVoicePreferences({ voiceTurnDetection: 'auto' });
    events.hydrateVoicePreferences(null);
    expect(events.getVoiceTurnDetection()).toBe('manual');
    events.resetVoiceEventsStateForTests();
  });
});

describe('voiceMicStateLabel', () => {
  it('uses one stable hands-free label across phases instead of "On device"', () => {
    expect(voiceMicStateLabel('on_device', 'listening')).toBe('Mic on');
    expect(voiceMicStateLabel('sending', 'hearing')).toBe('Mic on');
    expect(voiceMicStateLabel('on_device', 'finalizing')).toBe('Mic on');
  });

  it('keeps the plain labels outside hands-free', () => {
    expect(voiceMicStateLabel('on_device')).toBe('On device');
    expect(voiceMicStateLabel('mic_off', 'idle')).toBe('Mic off');
    expect(voiceMicStateLabel('sending')).toBe('Sending');
  });
});
