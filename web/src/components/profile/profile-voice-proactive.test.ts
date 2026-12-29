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
  resetVoiceProactiveStoreForTests,
  VoiceProactiveStore,
  type VoiceDevicePermission,
  type VoiceProactivePreferences,
} from '../../client/voice-proactive.js';
import './profile-voice-proactive.js';
import type { ScionProfileVoiceProactive } from './profile-voice-proactive.js';

function makePrefs(over: Partial<VoiceProactivePreferences> = {}): VoiceProactivePreferences {
  return {
    owner_user_id: 'user-1',
    enabled: false,
    delivery_mode: 'cards_only',
    allowed_project_ids: [],
    project_scope: 'none',
    allowed_agent_ids: [],
    agent_scope: 'all_in_projects',
    muted_agent_ids: [],
    allowed_categories: ['blocker', 'completion', 'decision'],
    quiet_hours_enabled: false,
    quiet_start_minute: null,
    quiet_end_minute: null,
    quiet_timezone: '',
    revision: 1,
    timezone_verified: false,
    ...over,
  };
}

function makeDevicePerm(
  installationId: string,
  over: Partial<VoiceDevicePermission> = {}
): VoiceDevicePermission {
  return {
    owner_user_id: 'user-1',
    installation_id: installationId,
    device_label: 'This device',
    allow_announcements: false,
    muted: false,
    revision: 0,
    ...over,
  };
}

function jsonRes(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-profile-voice-proactive', () => {
  let el: ScionProfileVoiceProactive;
  let store: VoiceProactiveStore;
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;

  beforeEach(() => {
    resetVoiceProactiveStoreForTests();
    store = new VoiceProactiveStore({ channel: null, setSinkIdSupported: false });
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    store.dispose();
    resetVoiceProactiveStoreForTests();
    vi.unstubAllGlobals();
  });

  async function mount(
    prefs: VoiceProactivePreferences = makePrefs(),
    perm: VoiceDevicePermission = makeDevicePerm(store.getState().installationId)
  ): Promise<ScionProfileVoiceProactive> {
    fetchMock.mockImplementation((input: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET';
      if (input === '/api/v1/voice/proactive/preferences' && method === 'GET') {
        return Promise.resolve(jsonRes(prefs));
      }
      if (input.startsWith('/api/v1/voice/proactive/devices/') && method === 'GET') {
        return Promise.resolve(jsonRes(perm));
      }
      if (input === '/api/v1/projects') {
        return Promise.resolve(jsonRes({ projects: [{ id: 'proj-1', name: 'Atlas' }] }));
      }
      if (input.startsWith('/api/v1/agents')) {
        return Promise.resolve(jsonRes({ agents: [{ id: 'agent-1', name: 'Build' }] }));
      }
      return Promise.resolve(jsonRes({}, 404));
    });

    el = document.createElement('scion-profile-voice-proactive') as ScionProfileVoiceProactive;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-enabled]')).toBeTruthy();
    });
    return el;
  }

  it('renders Allow this device inside Delivery mode below Spoken on allowed devices, with no separate device section', async () => {
    await mount();

    const accountCard = el.shadowRoot!.querySelector('[data-section="proactive-account"]')!;
    expect(accountCard.textContent).toContain('Allow proactive updates');
    expect(accountCard.textContent).toContain(
      'Agents you allow can send you updates even if you haven’t spoken before.'
    );
    expect(accountCard.textContent).toContain('Select a verified time zone to enable quiet hours');

    // No standalone "This device" section/card after Save.
    expect(el.shadowRoot!.querySelectorAll('section')).toHaveLength(1);
    expect(el.shadowRoot!.querySelector('.device-card')).toBeNull();

    const delivery = Array.from(el.shadowRoot!.querySelectorAll('fieldset')).find(
      (fs) => fs.querySelector('legend')?.textContent?.trim() === 'Delivery mode'
    )!;
    const deviceBlock = delivery.querySelector('[data-section="proactive-device"]')!;
    expect(deviceBlock).toBeTruthy();
    const spoken = delivery.querySelector('input[value="spoken_when_eligible"]')!;
    const spokenRow = spoken.closest('label')!;
    expect(spokenRow.nextElementSibling).toBe(deviceBlock);

    const deviceText = (deviceBlock.textContent ?? '').replace(/\s+/g, ' ');
    expect(deviceText).toContain('Allow announcements on this device');
    expect(deviceText).toContain(
      'Applies only to this browser on this device. Never copied to other devices or accounts.'
    );
  });

  it('keeps Allow this device visible but disabled for Cards only and enabled for Spoken', async () => {
    const installationId = store.getState().installationId;
    await mount(makePrefs({ enabled: true }), makeDevicePerm(installationId, { revision: 1 }));
    const deviceToggle = el.shadowRoot!.querySelector<HTMLInputElement>(
      '[data-device-allow-announcements]'
    )!;
    expect(deviceToggle.disabled).toBe(true);

    const spoken = el.shadowRoot!.querySelector<HTMLInputElement>(
      'input[value="spoken_when_eligible"]'
    )!;
    spoken.checked = true;
    spoken.dispatchEvent(new Event('change'));
    await el.updateComplete;
    expect(deviceToggle.disabled).toBe(false);

    const cards = el.shadowRoot!.querySelector<HTMLInputElement>('input[value="cards_only"]')!;
    cards.checked = true;
    cards.dispatchEvent(new Event('change'));
    await el.updateComplete;
    expect(deviceToggle.disabled).toBe(true);
  });

  it('supports Save and Cancel on account settings and applies changes only after 200 OK', async () => {
    await mount();

    const toggle = el.shadowRoot!.querySelector<HTMLInputElement>('[data-proactive-enabled]')!;
    toggle.checked = true;
    toggle.dispatchEvent(new Event('change'));
    await el.updateComplete;

    // Cancel discards unsaved edits.
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-proactive-cancel]')!.click();
    await el.updateComplete;
    expect(toggle.checked).toBe(false);

    // Enable and Save.
    toggle.checked = true;
    toggle.dispatchEvent(new Event('change'));
    await el.updateComplete;

    const saved = makePrefs({ enabled: true, revision: 2 });
    fetchMock.mockResolvedValueOnce(jsonRes(saved, 200));

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-proactive-save]')!.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-account-saved]')).toBeTruthy();
    });
  });

  it('shows Reload settings on 409 revision_conflict without overwriting newer state', async () => {
    await mount(makePrefs({ revision: 3 }));

    const toggle = el.shadowRoot!.querySelector<HTMLInputElement>('[data-proactive-enabled]')!;
    toggle.checked = true;
    toggle.dispatchEvent(new Event('change'));
    await el.updateComplete;

    fetchMock.mockResolvedValueOnce(
      jsonRes({ error: { code: 'revision_conflict', message: 'stale revision' } }, 409)
    );
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-proactive-save]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-account-conflict]')).toBeTruthy();
    });

    const latest = makePrefs({ enabled: true, delivery_mode: 'spoken_when_eligible', revision: 4 });
    fetchMock.mockResolvedValueOnce(jsonRes(latest, 200));
    const reloadBtn = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-proactive-account-conflict] button'
    )!;
    expect(reloadBtn.textContent?.trim()).toBe('Reload settings');
    reloadBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-account-conflict]')).toBeNull();
    });
    expect(toggle.checked).toBe(true);
  });

  it('updates device permission independently without saving account preferences and handles 409 conflict', async () => {
    const installationId = store.getState().installationId;
    await mount(
      makePrefs({ enabled: true, delivery_mode: 'spoken_when_eligible' }),
      makeDevicePerm(installationId, { revision: 1 })
    );

    const deviceToggle = el.shadowRoot!.querySelector<HTMLInputElement>(
      '[data-device-allow-announcements]'
    )!;
    expect(deviceToggle.checked).toBe(false);
    expect(deviceToggle.disabled).toBe(false);

    const callsBefore = fetchMock.mock.calls.length;

    // First attempt hits 409 revision_conflict.
    fetchMock.mockResolvedValueOnce(
      jsonRes({ error: { code: 'revision_conflict', message: 'conflict' } }, 409)
    );
    deviceToggle.checked = true;
    deviceToggle.dispatchEvent(new Event('change'));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-device-conflict]')).toBeTruthy();
    });

    // Reload settings brings in authoritative state.
    fetchMock.mockResolvedValueOnce(
      jsonRes(makeDevicePerm(installationId, { allow_announcements: true, revision: 2 }), 200)
    );
    el.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-proactive-device-conflict] button'
    )!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-device-conflict]')).toBeNull();
      expect(deviceToggle.checked).toBe(true);
    });

    // Only device-permission requests; never an account preference write, and no Save needed.
    const newCalls = fetchMock.mock.calls.slice(callsBefore);
    expect(newCalls.length).toBeGreaterThan(0);
    for (const call of newCalls) {
      expect(String(call[0])).toContain('/api/v1/voice/proactive/devices/');
      expect(String(call[0])).not.toBe('/api/v1/voice/proactive/preferences');
    }
    expect(el.shadowRoot!.querySelector('[data-proactive-account-saved]')).toBeNull();
  });

  it('shows inline error with Retry on device save failure and keeps Live mute separate', async () => {
    const installationId = store.getState().installationId;
    await mount(
      makePrefs({ enabled: true, delivery_mode: 'spoken_when_eligible' }),
      makeDevicePerm(installationId, { revision: 1, muted: true })
    );
    const deviceToggle = el.shadowRoot!.querySelector<HTMLInputElement>(
      '[data-device-allow-announcements]'
    )!;
    fetchMock.mockResolvedValueOnce(jsonRes({ error: { code: 'boom', message: 'nope' } }, 500));
    deviceToggle.checked = true;
    deviceToggle.dispatchEvent(new Event('change'));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-device-error]')).toBeTruthy();
    });
    // No Live mute control lives in this card; the toggle only echoes the stored mute value.
    expect(el.shadowRoot!.textContent).not.toMatch(/Live mute/);
    expect(el.shadowRoot!.querySelector('[data-voice-mute], [aria-label*="mute" i]')).toBeNull();
    const init = fetchMock.mock.calls.at(-1)![1] as { body: string };
    const body = JSON.parse(init.body) as { muted: boolean };
    expect(body.muted).toBe(true);
  });

  it('keeps unset quiet_timezone unset without browser auto-prefill while listing browser zone in select', async () => {
    const origDTF = Intl.DateTimeFormat;
    const dtfSpy = vi.spyOn(Intl, 'DateTimeFormat').mockImplementation(function (
      this: Intl.DateTimeFormat,
      locales?: Intl.LocalesArgument,
      options?: Intl.DateTimeFormatOptions
    ) {
      const real = new origDTF(locales, options);
      if (options?.timeZone === undefined) {
        return {
          ...real,
          resolvedOptions: () => ({
            ...real.resolvedOptions(),
            timeZone: 'Pacific/Auckland',
          }),
        } as Intl.DateTimeFormat;
      }
      return real;
    } as unknown as typeof Intl.DateTimeFormat);

    try {
      await mount(makePrefs({ quiet_timezone: '', timezone_verified: false }));

      const tzSelect = el.shadowRoot!.querySelector<HTMLSelectElement>('#proactive-quiet-tz')!;
      expect(tzSelect.value).toBe('');

      const optionValues = Array.from(tzSelect.options).map((o) => o.value);
      expect(optionValues).toContain('');
      expect(optionValues).toContain('Pacific/Auckland');

      const status = el.shadowRoot!.querySelector('[data-proactive-tz-status]')!;
      expect(status.getAttribute('data-verified')).toBe('false');
      expect(status.textContent).toContain('Select a verified time zone to enable quiet hours');
    } finally {
      dtfSpy.mockRestore();
    }
  });

  it('transitions verified status when selecting and clearing quiet_timezone and saves quiet-hours payload', async () => {
    await mount(
      makePrefs({
        quiet_hours_enabled: false,
        quiet_start_minute: null,
        quiet_end_minute: null,
        quiet_timezone: '',
        timezone_verified: false,
        revision: 1,
      })
    );

    const quietToggle = el.shadowRoot!.querySelector<HTMLInputElement>(
      '[data-proactive-quiet-enabled]'
    )!;
    const startInput = el.shadowRoot!.querySelector<HTMLInputElement>('#proactive-quiet-start')!;
    const endInput = el.shadowRoot!.querySelector<HTMLInputElement>('#proactive-quiet-end')!;
    const tzSelect = el.shadowRoot!.querySelector<HTMLSelectElement>('#proactive-quiet-tz')!;

    quietToggle.checked = true;
    quietToggle.dispatchEvent(new Event('change'));
    startInput.value = '22:00';
    startInput.dispatchEvent(new Event('input'));
    endInput.value = '07:00';
    endInput.dispatchEvent(new Event('input'));
    tzSelect.value = 'America/New_York';
    tzSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    let status = el.shadowRoot!.querySelector('[data-proactive-tz-status]')!;
    expect(status.getAttribute('data-verified')).toBe('true');
    expect(status.textContent).toContain('Verified time zone (America/New_York)');

    const saved = makePrefs({
      quiet_hours_enabled: true,
      quiet_start_minute: 22 * 60,
      quiet_end_minute: 7 * 60,
      quiet_timezone: 'America/New_York',
      timezone_verified: true,
      revision: 2,
    });
    fetchMock.mockResolvedValueOnce(jsonRes(saved, 200));

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-proactive-save]')!.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-account-saved]')).toBeTruthy();
    });

    const putCall = fetchMock.mock.calls.find(
      ([url, init]) => url === '/api/v1/voice/proactive/preferences' && init?.method === 'PUT'
    );
    expect(putCall).toBeTruthy();
    const putBody = JSON.parse(String((putCall![1] as { body: string }).body)) as {
      quiet_hours_enabled: boolean;
      quiet_start_minute: number | null;
      quiet_end_minute: number | null;
      quiet_timezone: string;
    };
    expect(putBody.quiet_hours_enabled).toBe(true);
    expect(putBody.quiet_start_minute).toBe(22 * 60);
    expect(putBody.quiet_end_minute).toBe(7 * 60);
    expect(putBody.quiet_timezone).toBe('America/New_York');

    // Clearing the timezone transitions status back to unverified.
    tzSelect.value = '';
    tzSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    status = el.shadowRoot!.querySelector('[data-proactive-tz-status]')!;
    expect(status.getAttribute('data-verified')).toBe('false');
    expect(status.textContent).toContain('Select a verified time zone to enable quiet hours');
  });

  it('respects server savedPrefs.timezone_verified=false over client isValidTimeZone while draft matches saved zone', async () => {
    await mount(
      makePrefs({
        quiet_hours_enabled: true,
        quiet_timezone: 'America/New_York',
        timezone_verified: false,
      })
    );

    const tzSelect = el.shadowRoot!.querySelector<HTMLSelectElement>('#proactive-quiet-tz')!;
    const selectedOpt = tzSelect.querySelector<HTMLOptionElement>('option[selected]');
    expect(selectedOpt?.value).toBe('America/New_York');

    let status = el.shadowRoot!.querySelector('[data-proactive-tz-status]')!;
    expect(status.getAttribute('data-verified')).toBe('false');
    expect(status.textContent).toContain('Select a verified time zone to enable quiet hours');

    // Selecting a different valid zone uses client validation until saved.
    tzSelect.value = 'Europe/London';
    tzSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    status = el.shadowRoot!.querySelector('[data-proactive-tz-status]')!;
    expect(status.getAttribute('data-verified')).toBe('true');
    expect(status.textContent).toContain('Verified time zone (Europe/London)');

    // Switching back to the saved zone restores server-reported unverified authority.
    tzSelect.value = 'America/New_York';
    tzSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    status = el.shadowRoot!.querySelector('[data-proactive-tz-status]')!;
    expect(status.getAttribute('data-verified')).toBe('false');
  });
});
