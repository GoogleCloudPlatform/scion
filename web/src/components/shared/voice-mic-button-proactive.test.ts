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
import {
  publishVoiceChromeSnapshot,
  resetVoiceEventsStateForTests,
  type VoiceChromeSnapshot,
} from '../../client/voice-events.js';
import {
  resetVoiceProactiveStoreForTests,
  VoiceProactiveStore,
} from '../../client/voice-proactive.js';
import {
  resetServerFlagStateForTests,
  setServerFlags,
  VOICE_MODE_FLAG,
} from '../../utils/feature-flags.js';
import './voice-mic-button.js';
import type { ScionVoiceMicButton } from './voice-mic-button.js';

function snap(over: Partial<VoiceChromeSnapshot> = {}): VoiceChromeSnapshot {
  return {
    micState: 'mic_off',
    connectionState: 'connected',
    localListening: false,
    pendingReplyCount: 0,
    playbackActive: false,
    errorMessage: null,
    ...over,
  };
}

describe('<scion-voice-mic-button> proactive toolbar controls', () => {
  let el: ScionVoiceMicButton;
  let store: VoiceProactiveStore;
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;

  beforeEach(() => {
    resetVoiceEventsStateForTests();
    resetServerFlagStateForTests();
    resetVoiceProactiveStoreForTests();
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    store = new VoiceProactiveStore({ channel: null, setSinkIdSupported: false });
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
    fetchMock.mockResolvedValue(
      new Response(
        JSON.stringify({
          owner_user_id: 'user-1',
          installation_id: store.getState().installationId,
          device_label: 'This device',
          allow_announcements: true,
          muted: false,
          revision: 1,
          updates: [],
          next_cursor: 0,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: 0,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    store.dispose();
    resetVoiceProactiveStoreForTests();
    resetVoiceEventsStateForTests();
    resetServerFlagStateForTests();
    vi.unstubAllGlobals();
  });

  async function mount(): Promise<ScionVoiceMicButton> {
    el = document.createElement('scion-voice-mic-button') as ScionVoiceMicButton;
    el.proactiveStore = store;
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('offers no mute control and no updates pill in the toolbar', async () => {
    await mount();
    store.setUnreadPendingCount(3, false);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-voice-updates-badge]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-voice-mute-updates]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-voice-muted-indicator]')).toBeNull();
    // Nothing to hold, so no empty strip with its separator line.
    expect(el.shadowRoot!.querySelector('[data-voice-proactive-toolbar]')).toBeNull();
  });

  it('shows a named, non-interactive indicator while updates are muted, hands-free included', async () => {
    await mount();
    await store.toggleLocalMute();
    await el.updateComplete;

    const indicator = (): HTMLElement | null =>
      el.shadowRoot!.querySelector<HTMLElement>('[data-voice-muted-indicator]');
    expect(indicator()?.getAttribute('role')).toBe('img');
    expect(indicator()?.getAttribute('aria-label')).toBe('Updates muted on this device');
    expect(indicator()?.closest('a, button, [tabindex]')).toBeNull();

    publishVoiceChromeSnapshot(snap({ micState: 'on_device', turnPhase: 'listening' }));
    await el.updateComplete;
    expect(indicator()).not.toBeNull();

    await store.toggleLocalMute();
    await el.updateComplete;
    expect(indicator()).toBeNull();
  });

  it('shows Muted here · Retry sync when the mute sync fails, without activating the microphone', async () => {
    const getUserMedia = vi.fn();
    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia },
      configurable: true,
    });
    await mount();

    fetchMock.mockResolvedValueOnce(new Response('{}', { status: 500 }));
    await store.toggleLocalMute();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-voice-mute-retry-sync]')).toBeTruthy();
    });
    expect(el.shadowRoot!.querySelector('[data-voice-mute-retry-sync]')?.textContent?.trim()).toBe(
      'Muted here · Retry sync'
    );
    expect(getUserMedia).not.toHaveBeenCalled();
  });

  it('shows Listen here when connected, permitted, and another tab holds playback, and Stop when playing', async () => {
    await mount();
    store.applyDevicePermissionFromServer(
      {
        owner_user_id: 'user-1',
        installation_id: store.getState().installationId,
        device_label: 'This laptop',
        allow_announcements: true,
        muted: false,
        revision: 2,
      },
      false
    );
    store.setPlaybackOwnerElsewhere(true);
    publishVoiceChromeSnapshot(snap({ connectionState: 'connected', playbackActive: true }));
    await el.updateComplete;

    const listenBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-voice-listen-here]')!;
    expect(listenBtn.textContent?.trim()).toBe('Listen here');

    const stopBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-voice-stop]')!;
    expect(stopBtn.textContent?.trim()).toContain('Stop');

    listenBtn.click();
    await el.updateComplete;
    expect(store.getState().playbackOwnerElsewhere).toBe(false);
    expect(el.shadowRoot!.querySelector('[data-voice-listen-here]')).toBeNull();

    // Suppressing header Stop on the Live route hides [data-voice-stop] without breaking global Stop elsewhere.
    el.suppressStop = true;
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-voice-stop]')).toBeNull();
    el.suppressStop = false;
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-voice-stop]')).not.toBeNull();
  });
});
