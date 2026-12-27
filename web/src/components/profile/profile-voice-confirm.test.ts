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
import './profile-voice-confirm.js';
import { POLICY_FRESH_MS } from './profile-voice-confirm.js';
import type { ScionProfileVoiceConfirm } from './profile-voice-confirm.js';
import type { UserPreferences } from '../../shared/types.js';
import {
  VOICE_CONFIRM_HUB_REQUIRED_COPY,
  VOICE_CONFIRM_NEARBY_DISCLOSURE,
  VOICE_CONFIRM_OPT_OUT_ACK,
  VOICE_CONFIRM_OPT_OUT_WARNING,
  VOICE_CONFIRM_UNVERIFIED_COPY,
} from '../../client/voice-confirm-pref.js';

type Policy = { confirm_hub_required?: boolean } | 'fail';

describe('scion-profile-voice-confirm', () => {
  let el: ScionProfileVoiceConfirm;
  let me: { id: string; preferences: UserPreferences };
  let policy: Policy;
  let patchStatus: { status: number; body?: unknown } | null;
  let patches: Array<Record<string, unknown>>;
  let patchCommits: boolean;
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;
  let storageWrites: string[];

  const json = (status: number, body: unknown): Promise<Response> =>
    Promise.resolve(
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })
    );

  beforeEach(() => {
    me = { id: 'user-1', preferences: {} };
    policy = {};
    patchStatus = null;
    patchCommits = true;
    patches = [];
    storageWrites = [];
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation((k: string) => {
      storageWrites.push(k);
    });
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>((input, init) => {
      if (input === '/api/v1/voice/voices') {
        return policy === 'fail' ? json(500, { error: { message: 'boom' } }) : json(200, policy);
      }
      if (input === '/auth/me') return json(200, me);
      if (input === '/api/v1/users/user-1' && init?.method === 'PATCH') {
        const body = JSON.parse(init.body as string) as { preferences: Record<string, unknown> };
        patches.push(body.preferences);
        if (patchStatus) return json(patchStatus.status, patchStatus.body ?? {});
        if (patchCommits) {
          me = {
            ...me,
            preferences: {
              ...me.preferences,
              voiceConfirmBeforeSending: body.preferences.voiceConfirmBeforeSending as boolean,
              voicePrefRevision: (me.preferences.voicePrefRevision ?? 0) + 1,
            },
          };
        }
        return json(200, me);
      }
      return json(404, {});
    });
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  async function mount(liveEnabled = true): Promise<ScionProfileVoiceConfirm> {
    el = document.createElement('scion-profile-voice-confirm') as ScionProfileVoiceConfirm;
    el.liveEnabled = liveEnabled;
    el.userId = me.id;
    el.preferences = me.preferences;
    document.body.appendChild(el);
    await vi.waitFor(() =>
      expect(el.shadowRoot?.querySelector('[data-voice-confirm]')).toBeTruthy()
    );
    await el.updateComplete;
    return el;
  }

  const q = <T extends Element = HTMLElement>(sel: string): T | null =>
    el.shadowRoot!.querySelector<T>(sel);
  const effective = (): string | null =>
    q('[data-effective]')?.getAttribute('data-effective') ?? null;

  async function pickOff(): Promise<void> {
    q<HTMLInputElement>('[data-voice-confirm-off]')!.click();
    await el.updateComplete;
  }
  async function acknowledge(): Promise<void> {
    const ack = q<HTMLInputElement>('[data-voice-confirm-ack]')!;
    ack.checked = true;
    ack.dispatchEvent(new Event('change'));
    await el.updateComplete;
  }

  it('defaults to on, discloses the nearby-voice risk even when on, and needs no warning', async () => {
    await mount();
    expect(effective()).toBe('on');
    expect(q<HTMLInputElement>('[data-voice-confirm-on]')!.checked).toBe(true);
    expect(q('[data-voice-confirm]')!.textContent).toContain(VOICE_CONFIRM_NEARBY_DISCLOSURE);
    expect(q('[data-voice-confirm-warning]')).toBeNull();
    expect(patches).toHaveLength(0);
  });

  it('shows one warning on opting out; Cancel leaves the saved value and sends nothing', async () => {
    await mount();
    await pickOff();
    expect(q('[data-voice-confirm-warning-text]')!.textContent).toContain(
      VOICE_CONFIRM_OPT_OUT_WARNING
    );
    expect(q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.disabled).toBe(true);
    q<HTMLButtonElement>('[data-voice-confirm-cancel]')!.click();
    await el.updateComplete;
    expect(q('[data-voice-confirm-warning]')).toBeNull();
    expect(q<HTMLInputElement>('[data-voice-confirm-on]')!.checked).toBe(true);
    expect(patches).toHaveLength(0);
    expect(effective()).toBe('on');
  });

  it('saves off only after acknowledgment with the expected revision, and reports success after read-back', async () => {
    policy = { confirm_hub_required: false };
    me.preferences = { voicePrefRevision: 7 };
    await mount();
    await pickOff();
    await acknowledge();
    q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.click();
    await vi.waitFor(() => expect(q('[data-voice-confirm-saved]')).toBeTruthy());
    expect(patches).toEqual([
      {
        voiceConfirmBeforeSending: false,
        voiceConfirmExpectedRevision: 7,
        voiceConfirmOptOutAck: VOICE_CONFIRM_OPT_OUT_ACK,
      },
    ]);
    expect(effective()).toBe('off');
    expect(q('[data-voice-confirm-warning]')).toBeNull();
  });

  it('never claims success before the Hub acknowledges: a failed save keeps the previous value', async () => {
    await mount();
    await pickOff();
    await acknowledge();
    patchStatus = { status: 500, body: { error: { message: 'store down' } } };
    q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.click();
    await vi.waitFor(() => expect(q('[data-voice-confirm-error]')).toBeTruthy());
    expect(q('[data-voice-confirm-saved]')).toBeNull();
    expect(q<HTMLInputElement>('[data-voice-confirm-on]')!.checked).toBe(true);
    expect(effective()).toBe('on');
  });

  it('does not report success when the read-back does not match the requested value', async () => {
    await mount();
    await pickOff();
    await acknowledge();
    patchCommits = false;
    q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.click();
    await vi.waitFor(() => expect(q('[data-voice-confirm-error]')).toBeTruthy());
    expect(q('[data-voice-confirm-saved]')).toBeNull();
    expect(effective()).toBe('on');
  });

  it('shows a revision conflict inline, reloads the current value and saves nothing', async () => {
    me.preferences = { voicePrefRevision: 2 };
    await mount();
    await pickOff();
    await acknowledge();
    // Another session turned it off and bumped the revision.
    me = { ...me, preferences: { voiceConfirmBeforeSending: true, voicePrefRevision: 9 } };
    patchStatus = {
      status: 409,
      body: {
        error: {
          message: 'voice preference revision is stale',
          details: { reason: 'preference_revision_conflict' },
        },
      },
    };
    q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.click();
    await vi.waitFor(() => expect(q('[data-voice-confirm-error]')).toBeTruthy());
    expect(q('[data-voice-confirm-error]')!.textContent).toContain('changed in another session');
    expect(q('[data-voice-confirm-saved]')).toBeNull();
    // Retry now carries the reloaded revision.
    patchStatus = null;
    await pickOff();
    await acknowledge();
    q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.click();
    await vi.waitFor(() => expect(patches).toHaveLength(2));
    expect(patches[1]!.voiceConfirmExpectedRevision).toBe(9);
  });

  it('returning to on needs no warning and sends an explicit true with the revision', async () => {
    me.preferences = { voiceConfirmBeforeSending: false, voicePrefRevision: 3 };
    policy = { confirm_hub_required: false };
    await mount();
    expect(effective()).toBe('off');
    q<HTMLInputElement>('[data-voice-confirm-on]')!.click();
    await vi.waitFor(() => expect(q('[data-voice-confirm-saved]')).toBeTruthy());
    expect(patches).toEqual([{ voiceConfirmBeforeSending: true, voiceConfirmExpectedRevision: 3 }]);
    expect(q('[data-voice-confirm-warning]')).toBeNull();
    expect(effective()).toBe('on');
  });

  describe('effective state follows the Hub policy answer', () => {
    it('explicit true: forced on, saved off preserved and announced', async () => {
      me.preferences = { voiceConfirmBeforeSending: false, voicePrefRevision: 1 };
      policy = { confirm_hub_required: true };
      await mount();
      expect(effective()).toBe('forced_on_saved_off');
      expect(q('[data-effective]')!.textContent).toContain(VOICE_CONFIRM_HUB_REQUIRED_COPY);
      expect(q('[data-effective]')!.getAttribute('role')).toBe('status');
      expect(q<HTMLInputElement>('[data-voice-confirm-off]')!.checked).toBe(true);
    });

    it('explicit false: effective off', async () => {
      me.preferences = { voiceConfirmBeforeSending: false };
      policy = { confirm_hub_required: false };
      await mount();
      expect(effective()).toBe('off');
    });

    it('absent: saved off is kept but never shown as effective off', async () => {
      me.preferences = { voiceConfirmBeforeSending: false };
      policy = {};
      await mount();
      expect(effective()).toBe('saved_off_unverified');
      expect(q('[data-effective]')!.textContent!.trim()).toBe(VOICE_CONFIRM_UNVERIFIED_COPY);
      expect(q('[data-effective]')!.textContent).not.toContain('send immediately');
    });

    it('failed policy response is treated as unknown', async () => {
      me.preferences = { voiceConfirmBeforeSending: false };
      policy = 'fail';
      await mount();
      expect(effective()).toBe('saved_off_unverified');
    });

    it('false then unavailable clears the effective off indication', async () => {
      me.preferences = { voiceConfirmBeforeSending: false };
      policy = { confirm_hub_required: false };
      await mount();
      expect(effective()).toBe('off');
      policy = 'fail';
      Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.waitFor(() => expect(effective()).toBe('saved_off_unverified'));
    });

    it('a verified off expires while the tab stays visible: cleared at expiry, then re-read', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
      try {
        me.preferences = { voiceConfirmBeforeSending: false };
        policy = { confirm_hub_required: false };
        await mount();
        expect(effective()).toBe('off');
        // The policy is unreadable when the freshness window ends.
        policy = 'fail';
        await vi.advanceTimersByTimeAsync(POLICY_FRESH_MS + 1);
        await vi.waitFor(() => expect(effective()).toBe('saved_off_unverified'));
        // A later successful read restores a verified answer.
        policy = { confirm_hub_required: true };
        await vi.advanceTimersByTimeAsync(POLICY_FRESH_MS + 1);
        await vi.waitFor(() => expect(effective()).toBe('forced_on_saved_off'));
      } finally {
        vi.useRealTimers();
      }
    });

    it('toggling Live clears a verified off at once and re-reads only while enabled', async () => {
      me.preferences = { voiceConfirmBeforeSending: false };
      policy = { confirm_hub_required: false };
      await mount();
      expect(effective()).toBe('off');
      el.liveEnabled = false;
      await vi.waitFor(() => expect(effective()).toBe('saved_off_unverified'));
      const calls = fetchMock.mock.calls.length;
      el.liveEnabled = true;
      await vi.waitFor(() => expect(effective()).toBe('off'));
      expect(fetchMock.mock.calls.length).toBeGreaterThan(calls);
    });

    it('window focus re-reads the policy', async () => {
      me.preferences = { voiceConfirmBeforeSending: false };
      policy = { confirm_hub_required: false };
      await mount();
      policy = {};
      window.dispatchEvent(new Event('focus'));
      await vi.waitFor(() => expect(effective()).toBe('saved_off_unverified'));
    });

    it('false then true flips to forced on after a refresh', async () => {
      me.preferences = { voiceConfirmBeforeSending: false };
      policy = { confirm_hub_required: false };
      await mount();
      policy = { confirm_hub_required: true };
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.waitFor(() => expect(effective()).toBe('forced_on_saved_off'));
    });
  });

  it('while Live is disabled the control is read-only, the saved value is kept and nothing is requested or written', async () => {
    me.preferences = { voiceConfirmBeforeSending: false, voicePrefRevision: 4 };
    await mount(false);
    expect(q('[data-voice-confirm-live-disabled]')).toBeTruthy();
    expect(q<HTMLInputElement>('[data-voice-confirm-off]')!.checked).toBe(true);
    expect(q<HTMLInputElement>('[data-voice-confirm-off]')!.disabled).toBe(true);
    expect(q<HTMLInputElement>('[data-voice-confirm-on]')!.disabled).toBe(true);
    q<HTMLInputElement>('[data-voice-confirm-on]')!.click();
    await el.updateComplete;
    expect(patches).toHaveLength(0);
    expect(fetchMock).not.toHaveBeenCalled();
    // Never "effective off" without a verified policy answer.
    expect(effective()).toBe('saved_off_unverified');
  });

  it('shows a Live-disabled rejection from the Hub as unchanged', async () => {
    await mount();
    await pickOff();
    await acknowledge();
    patchStatus = {
      status: 409,
      body: {
        error: { message: 'voice mode is not enabled', details: { reason: 'live_disabled' } },
      },
    };
    q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.click();
    await vi.waitFor(() => expect(q('[data-voice-confirm-error]')).toBeTruthy());
    expect(q('[data-voice-confirm-error]')!.textContent).toContain('unchanged');
    expect(effective()).toBe('on');
  });

  it('treats malformed stored values as on and never writes browser storage', async () => {
    me.preferences = { voiceConfirmBeforeSending: 'false' as unknown as boolean };
    await mount();
    expect(effective()).toBe('on');
    await pickOff();
    await acknowledge();
    q<HTMLButtonElement>('[data-voice-confirm-confirm-off]')!.click();
    await vi.waitFor(() => expect(q('[data-voice-confirm-saved]')).toBeTruthy());
    expect(storageWrites).toEqual([]);
  });
});
