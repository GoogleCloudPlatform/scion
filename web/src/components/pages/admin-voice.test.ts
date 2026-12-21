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
  resetServerFlagStateForTests,
  VOICE_MODE_FLAG,
  voiceModeEnabled,
} from '../../utils/feature-flags.js';
import { VOICE_EXPERIMENT_CHANGED_EVENT } from '../../client/voice-events.js';
import './admin-voice.js';
import type { ScionPageAdminVoice } from './admin-voice.js';

const SAMPLE_VOICE_PAYLOAD = {
  provider: '',
  effective_provider: '',
  provider_source: 'default',
  gemini_model: '',
  effective_gemini_model: 'gemini-4-live',
  gemini_model_source: 'default',
  default_gemini_model: 'gemini-4-live',
  gemini_voice: '',
  effective_gemini_voice: '',
  gemini_voice_source: 'default',
  effective_gemini_endpoint:
    'wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent',
  gemini_endpoint_source: 'default',
  default_gemini_endpoint:
    'wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent',
  custom_endpoint_operator_only: true,
  credential_status: 'missing',
  credential_configured: false,
  system_secret_configured: false,
  gemini_credential_source: 'unconfigured',
  gemini_credential_ref: '',
  effective_gemini_credential_ref: '',
  credential_config_revision: 'rev-3:unconfigured:cv-0',
  experiment_enabled: false,
  revision: 3,
  restart_required: false,
  startup_only_notes: [
    'Hub-managed Voice settings and API keys saved here take effect live.',
    'Deploy-time env vars require a Hub restart.',
  ],
};

const SAMPLE_EXPERIMENTS_PAYLOAD = {
  revision: 7,
  experiments: [
    {
      name: VOICE_MODE_FLAG,
      layers: ['server', 'web'],
      default: false,
      override: null,
      enabled: false,
    },
  ],
};

const CONFIGURED_VOICE_PAYLOAD = {
  ...SAMPLE_VOICE_PAYLOAD,
  provider: 'gemini',
  effective_provider: 'gemini',
  provider_source: 'database',
  gemini_model: 'gemini-4-live',
  gemini_model_source: 'database',
  gemini_credential_ref: 'HUB_VOICE_GEMINI_KEY',
  effective_gemini_credential_ref: 'HUB_VOICE_GEMINI_KEY',
  gemini_credential_source: 'hub_secret',
  credential_configured: true,
  revision: 4,
};

const SAMPLE_ADMIN_CATALOG = {
  provider: 'gemini',
  model: 'gemini-4-live',
  status: 'ready',
  stale: false,
  error_code: '',
  error_message: '',
  fetched_at: '2026-12-21T01:00:00Z',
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
  hub_default_voice: '',
  hub_voice_compatible: true,
};

describe('scion-page-admin-voice', () => {
  let el: ScionPageAdminVoice;
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    localStorage.clear();
    sessionStorage.clear();
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    vi.unstubAllGlobals();
  });

  async function mountLoaded(
    voiceOverride: Partial<typeof SAMPLE_VOICE_PAYLOAD> = {}
  ): Promise<ScionPageAdminVoice> {
    const payload = { ...SAMPLE_VOICE_PAYLOAD, ...voiceOverride };
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(payload), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_EXPERIMENTS_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    const expectsCatalog =
      payload.effective_provider === 'gemini' &&
      payload.credential_configured &&
      payload.gemini_credential_source !== 'unconfigured';
    if (expectsCatalog) {
      fetchMock.mockResolvedValueOnce(
        new Response(JSON.stringify(SAMPLE_ADMIN_CATALOG), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }
    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-switch')).toBeTruthy();
    });
    if (expectsCatalog) {
      await vi.waitFor(() => {
        expect(fetchMock).toHaveBeenCalledTimes(3);
      });
    }
    return el;
  }

  it('renders closed provider allowlist, Missing status, masked write-only input, and makes zero outbound provider calls', async () => {
    await mountLoaded();

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/admin/voice');
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/admin/experiments');

    const options = Array.from(el.shadowRoot?.querySelectorAll('sl-option') ?? []).map((o) =>
      o.getAttribute('value')
    );
    expect(options).toEqual(['', 'gemini']);
    expect(options).not.toContain('simulator');

    const statusBadge = el.shadowRoot?.querySelector('[data-credential-status-badge]');
    expect(statusBadge?.textContent?.trim()).toBe('Missing');
    const sourceBadge = el.shadowRoot?.querySelector('[data-credential-source-badge]');
    expect(sourceBadge?.textContent?.trim()).toBe('Source: None');

    const keyInput = el.shadowRoot?.querySelector('[data-voice-api-key-input]') as HTMLElement & {
      value: string;
    };
    expect(keyInput).toBeTruthy();
    expect(keyInput.getAttribute('type')).toBe('password');
    expect(keyInput.getAttribute('autocomplete')).toBe('new-password');
    expect(keyInput.getAttribute('data-1p-ignore')).toBe('true');
    expect(keyInput.getAttribute('data-lpignore')).toBe('true');
    expect(keyInput.value).toBe('');

    // Clear API key button hidden when no system secret exists.
    expect(el.shadowRoot?.querySelector('[data-action="clear-voice-api-key"]')).toBeNull();
  });

  it('renders legacy hub_secret and environment sources cleanly', async () => {
    await mountLoaded({
      credential_status: 'configured',
      credential_configured: true,
      system_secret_configured: false,
      gemini_credential_source: 'hub_secret',
      gemini_credential_ref: 'LEGACY_VOICE_KEY',
      effective_gemini_credential_ref: 'LEGACY_VOICE_KEY',
    });

    expect(
      el.shadowRoot?.querySelector('[data-credential-status-badge]')?.textContent?.trim()
    ).toBe('Configured');
    expect(
      el.shadowRoot?.querySelector('[data-credential-source-badge]')?.textContent?.trim()
    ).toBe('Source: Legacy Hub secret (LEGACY_VOICE_KEY)');
    expect((el.shadowRoot?.textContent ?? '').replace(/\s+/g, ' ')).toContain(
      'without modifying or deleting the legacy shared secret'
    );
  });

  it('toggles hub.voice_mode via /api/v1/admin/experiments and syncs client feature flags', async () => {
    await mountLoaded();

    const expListener = vi.fn();
    window.addEventListener(VOICE_EXPERIMENT_CHANGED_EVENT, expListener);
    try {
      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            revision: 8,
            experiments: [
              {
                name: VOICE_MODE_FLAG,
                layers: ['server', 'web'],
                default: false,
                override: true,
                enabled: true,
              },
            ],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );

      const sw = el.shadowRoot?.querySelector('sl-switch') as unknown as {
        checked: boolean;
        dispatchEvent: (e: Event) => boolean;
      };
      sw.checked = true;
      sw.dispatchEvent(new Event('sl-change'));

      await vi.waitFor(() => {
        expect(voiceModeEnabled()).toBe(true);
      });
      const [url, init] = fetchMock.mock.calls[2] as [string, RequestInit];
      expect(url).toBe('/api/v1/admin/experiments');
      expect(init.method).toBe('PUT');
      expect(JSON.parse(init.body as string)).toEqual({
        expected_revision: 7,
        overrides: { [VOICE_MODE_FLAG]: true },
      });
      expect(expListener).toHaveBeenCalledTimes(1);
    } finally {
      window.removeEventListener(VOICE_EXPERIMENT_CHANGED_EVENT, expListener);
    }
  });

  it('sets first-time API key directly, clears input immediately on submit, and never writes client storage', async () => {
    await mountLoaded();

    const sel = el.shadowRoot?.querySelector('sl-select') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    sel.value = 'gemini';
    sel.dispatchEvent(new Event('sl-change'));

    const keyInput = el.shadowRoot?.querySelector('[data-voice-api-key-input]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    const secretVal = 'AIzaSyTestFirstTimeKey_12345';
    keyInput.value = secretVal;
    keyInput.dispatchEvent(new Event('sl-input'));

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_VOICE_PAYLOAD,
          provider: 'gemini',
          effective_provider: 'gemini',
          provider_source: 'database',
          credential_status: 'configured',
          credential_configured: true,
          system_secret_configured: true,
          gemini_credential_source: 'system_secret',
          revision: 4,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_ADMIN_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const saveBtn = el.shadowRoot?.querySelector(
      '[data-action="save-voice-config"]'
    ) as HTMLElement;
    saveBtn.click();

    await el.updateComplete;
    // Input cleared immediately upon submit.
    expect(keyInput.value).toBe('');

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-credential-status-badge]')?.textContent?.trim()
      ).toBe('Configured');
    });
    await vi.waitFor(() => {
      const voiceSelect = el.shadowRoot?.querySelector('sl-select[label="Hub default voice"]');
      expect(voiceSelect?.querySelectorAll('sl-option').length).toBe(3);
    });
    const [url, init] = fetchMock.mock.calls[2] as [string, RequestInit];
    expect(url).toBe('/api/v1/admin/voice');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body as string)).toEqual({
      provider: 'gemini',
      gemini_model: '',
      gemini_voice: '',
      gemini_api_key: secretVal,
      expected_revision: 3,
    });
    expect(fetchMock.mock.calls[3]?.[0]).toBe('/api/v1/admin/voice/voices');
    expect(localStorage.length).toBe(0);
    expect(sessionStorage.length).toBe(0);
    expect(el.shadowRoot?.textContent).not.toContain(secretVal);
  });

  it('omits gemini_api_key on blank save when already configured and clears input on failed submit', async () => {
    await mountLoaded({
      provider: 'gemini',
      effective_provider: 'gemini',
      provider_source: 'database',
      credential_status: 'configured',
      credential_configured: true,
      system_secret_configured: true,
      gemini_credential_source: 'system_secret',
    });

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_VOICE_PAYLOAD,
          provider: 'gemini',
          effective_provider: 'gemini',
          provider_source: 'database',
          credential_status: 'configured',
          credential_configured: true,
          system_secret_configured: true,
          gemini_credential_source: 'system_secret',
          revision: 4,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_ADMIN_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const saveBtn = el.shadowRoot?.querySelector(
      '[data-action="save-voice-config"]'
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(5);
    });
    const [putUrl, init] = fetchMock.mock.calls[3] as [string, RequestInit];
    expect(putUrl).toBe('/api/v1/admin/voice');
    const sent = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(sent).not.toHaveProperty('gemini_api_key');
    expect(sent).not.toHaveProperty('confirm_secret_change');
    expect(fetchMock.mock.calls[4]?.[0]).toBe('/api/v1/admin/voice/voices');
  });

  it('opens confirmation dialog before replacing an existing API key and sends confirm_secret_change=true', async () => {
    await mountLoaded({
      provider: 'gemini',
      effective_provider: 'gemini',
      provider_source: 'database',
      credential_status: 'configured',
      credential_configured: true,
      system_secret_configured: true,
      gemini_credential_source: 'system_secret',
    });

    const keyInput = el.shadowRoot?.querySelector('[data-voice-api-key-input]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    const replacement = 'AIzaSyReplacementSecret_9999';
    keyInput.value = replacement;
    keyInput.dispatchEvent(new Event('sl-input'));

    const saveBtn = el.shadowRoot?.querySelector(
      '[data-action="save-voice-config"]'
    ) as HTMLElement;
    saveBtn.click();

    await el.updateComplete;
    // Input cleared immediately and replace dialog opened without sending PUT yet.
    expect(keyInput.value).toBe('');
    expect(fetchMock).toHaveBeenCalledTimes(3);
    const replaceDialog = el.shadowRoot?.querySelector('[data-confirm-replace-dialog]');
    expect(replaceDialog?.hasAttribute('open')).toBe(true);

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: 'internal_error', message: 'Backend failed' }), {
        status: 500,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const confirmBtn = el.shadowRoot?.querySelector(
      '[data-action="confirm-replace-key"]'
    ) as HTMLElement;
    confirmBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Backend failed');
    });
    const [, init] = fetchMock.mock.calls[3] as [string, RequestInit];
    expect(JSON.parse(init.body as string)).toEqual({
      provider: 'gemini',
      gemini_model: '',
      gemini_voice: '',
      gemini_api_key: replacement,
      confirm_secret_change: true,
      expected_revision: 3,
    });
    expect(keyInput.value).toBe('');
  });

  it('opens confirmation dialog before clearing API key and sends clear_gemini_api_key + confirm_secret_change', async () => {
    await mountLoaded({
      provider: 'gemini',
      effective_provider: 'gemini',
      provider_source: 'database',
      credential_status: 'configured',
      credential_configured: true,
      system_secret_configured: true,
      gemini_credential_source: 'system_secret',
    });

    const clearBtn = el.shadowRoot?.querySelector(
      '[data-action="clear-voice-api-key"]'
    ) as HTMLElement;
    expect(clearBtn).toBeTruthy();
    clearBtn.click();

    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-confirm-clear-dialog]')?.hasAttribute('open')).toBe(
      true
    );

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_VOICE_PAYLOAD,
          provider: 'gemini',
          effective_provider: 'gemini',
          provider_source: 'database',
          credential_status: 'missing',
          credential_configured: false,
          system_secret_configured: false,
          gemini_credential_source: 'unconfigured',
          revision: 4,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const confirmClear = el.shadowRoot?.querySelector(
      '[data-action="confirm-clear-key"]'
    ) as HTMLElement;
    confirmClear.click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-credential-status-badge]')?.textContent?.trim()
      ).toBe('Missing');
    });
    const [, init] = fetchMock.mock.calls[3] as [string, RequestInit];
    expect(JSON.parse(init.body as string)).toEqual({
      provider: 'gemini',
      gemini_model: '',
      gemini_voice: '',
      clear_gemini_api_key: true,
      confirm_secret_change: true,
      expected_revision: 3,
    });
    // Clearing the last credential clears the preset voice catalog without refetching.
    expect(fetchMock).toHaveBeenCalledTimes(4);
    expect(el.shadowRoot?.textContent).toContain('Missing API key');
  });

  it('opens confirmation dialog for Reset to defaults warning that system API key remains intact', async () => {
    await mountLoaded({
      provider: 'gemini',
      effective_provider: 'gemini',
      provider_source: 'database',
      credential_status: 'configured',
      credential_configured: true,
      system_secret_configured: true,
      gemini_credential_source: 'system_secret',
    });

    const resetBtn = el.shadowRoot?.querySelector(
      '[data-action="reset-voice-config"]'
    ) as HTMLElement;
    resetBtn.click();

    await el.updateComplete;
    const dialog = el.shadowRoot?.querySelector('[data-confirm-reset-dialog]');
    expect(dialog?.hasAttribute('open')).toBe(true);
    expect(dialog?.textContent).toContain('remains intact');

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_VOICE_PAYLOAD,
          credential_status: 'configured',
          credential_configured: true,
          system_secret_configured: true,
          gemini_credential_source: 'system_secret',
          revision: 4,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const confirmReset = el.shadowRoot?.querySelector(
      '[data-action="confirm-reset-config"]'
    ) as HTMLElement;
    confirmReset.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(4);
    });
    const [url, init] = fetchMock.mock.calls[3] as [string, RequestInit];
    expect(url).toBe('/api/v1/admin/voice');
    expect(init.method).toBe('DELETE');
    expect(JSON.parse(init.body as string)).toEqual({ expected_revision: 3 });
  });

  it('renders read-only view when voice GET succeeds (200) and experiments GET returns 403', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ ...SAMPLE_VOICE_PAYLOAD, experiment_enabled: true }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(new Response('forbidden', { status: 403 }));
    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-switch')).toBeTruthy();
    });

    const text = el.shadowRoot?.textContent ?? '';
    expect(text).not.toContain('do not have permission');
    expect(text).toContain('Read-only: requires hub.experiments.update');
    const sw = el.shadowRoot?.querySelector('sl-switch');
    expect(sw?.hasAttribute('disabled')).toBe(true);
    expect(sw?.hasAttribute('checked')).toBe(true);
  });

  it('reverts sl-switch checked state when PUT /api/v1/admin/experiments fails', async () => {
    await mountLoaded();

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: 'revision_conflict', message: 'Conflict' }), {
        status: 409,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const sw = el.shadowRoot?.querySelector('sl-switch') as unknown as {
      checked: boolean;
      dispatchEvent: (e: Event) => boolean;
    };
    sw.checked = true;
    sw.dispatchEvent(new Event('sl-change'));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Conflict');
    });
    expect(sw.checked).toBe(false);
    expect(voiceModeEnabled()).toBe(false);
  });

  it('shows forbidden message on 403', async () => {
    fetchMock.mockResolvedValueOnce(new Response('forbidden', { status: 403 }));
    fetchMock.mockResolvedValueOnce(new Response('forbidden', { status: 403 }));
    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('do not have permission');
    });
  });

  it('does not fetch preset voices when credentials are missing and shows missing-key guidance', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_VOICE_PAYLOAD,
          provider: 'gemini',
          effective_provider: 'gemini',
          provider_source: 'database',
          credential_configured: false,
          gemini_credential_source: 'unconfigured',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_EXPERIMENTS_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-section="default-preset-voice"]')).toBeTruthy();
    });

    const calledUrls = fetchMock.mock.calls.map((c) => c[0]);
    expect(calledUrls).toEqual(['/api/v1/admin/voice', '/api/v1/admin/experiments']);
    expect(calledUrls).not.toContain('/api/v1/admin/voice/voices');

    const text = el.shadowRoot?.textContent ?? '';
    expect(text).toContain(
      'Missing API key — configure a provider key above to load preset voices'
    );
    expect(text).toContain('Provider default');
    expect(text).toContain('Hub default voice changes apply at the next voice session.');
  });

  it('loads preset voices when configured, filters client-side, and saves Hub default voice', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(CONFIGURED_VOICE_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_EXPERIMENTS_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_ADMIN_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const voiceSelect = el.shadowRoot?.querySelector('sl-select[label="Hub default voice"]');
      expect(voiceSelect?.querySelectorAll('sl-option').length).toBe(3);
    });

    // Client-side search filters cached options without triggering network calls.
    const filterInput = el.shadowRoot?.querySelector(
      'sl-input[label="Filter voices"]'
    ) as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    filterInput.value = 'puck';
    filterInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    const filteredOptions = Array.from(
      el.shadowRoot?.querySelectorAll('sl-select[label="Hub default voice"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(filteredOptions).toEqual(['', 'Puck']);
    expect(fetchMock).toHaveBeenCalledTimes(3);

    // Select Puck and save via PUT /api/v1/admin/voice.
    const voiceSelect = el.shadowRoot?.querySelector(
      'sl-select[label="Hub default voice"]'
    ) as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    voiceSelect.value = 'Puck';
    voiceSelect.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...CONFIGURED_VOICE_PAYLOAD,
          gemini_voice: 'Puck',
          effective_gemini_voice: 'Puck',
          gemini_voice_source: 'database',
          revision: 5,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_ADMIN_CATALOG,
          hub_default_voice: 'Puck',
          hub_voice_compatible: true,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Save provider settings')
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Effective:');
      expect(el.shadowRoot?.textContent).toContain('Puck');
    });

    const [url, init] = fetchMock.mock.calls[3] as [string, RequestInit];
    expect(url).toBe('/api/v1/admin/voice');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body as string)).toEqual({
      provider: 'gemini',
      gemini_model: 'gemini-4-live',
      gemini_voice: 'Puck',
      expected_revision: 4,
    });
  });

  it('refreshes preset voices via POST /api/v1/admin/voice/voices/refresh and handles 429 and stale_cached', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(CONFIGURED_VOICE_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_EXPERIMENTS_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_ADMIN_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const voiceSelect = el.shadowRoot?.querySelector('sl-select[label="Hub default voice"]');
      expect(voiceSelect?.querySelectorAll('sl-option').length).toBe(3);
    });

    const refreshBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Refresh voices')
    ) as HTMLElement;
    expect(refreshBtn).toBeTruthy();

    // 1. 429 rate-limit response shows warning and preserves cached options.
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          error: 'rate_limited',
          message: 'Voice list refresh is temporarily rate limited.',
        }),
        { status: 429, headers: { 'Content-Type': 'application/json', 'Retry-After': '30' } }
      )
    );
    refreshBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('temporarily rate limited');
    });
    const [refreshUrl, refreshInit] = fetchMock.mock.calls[3] as [string, RequestInit];
    expect(refreshUrl).toBe('/api/v1/admin/voice/voices/refresh');
    expect(refreshInit.method).toBe('POST');
    expect((refreshInit.headers as Record<string, string>)['Content-Type']).toBe(
      'application/json'
    );
    expect(refreshInit.body).toBe('{}');
    expect(
      el.shadowRoot?.querySelectorAll('sl-select[label="Hub default voice"] sl-option').length
    ).toBe(3);

    // 2. stale_cached response shows stale warning while keeping cached options selectable.
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_ADMIN_CATALOG,
          status: 'stale_cached',
          stale: true,
          error_code: 'provider_fetch_failed',
          error_message: 'Upstream provider temporarily unreachable.',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    refreshBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('showing cached preset voices');
    });
    expect(
      el.shadowRoot?.querySelectorAll('sl-select[label="Hub default voice"] sl-option').length
    ).toBe(3);
  });

  it('distinguishes fetch_failed from missing_credentials', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(CONFIGURED_VOICE_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_EXPERIMENTS_PAYLOAD), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_ADMIN_CATALOG,
          status: 'fetch_failed',
          stale: false,
          error_code: 'provider_fetch_failed',
          error_message: 'Unable to load preset voices from provider.',
          voices: [],
          total_count: 0,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Unable to load preset voices from provider.');
    });
    const text = el.shadowRoot?.textContent ?? '';
    expect(text).not.toContain('Missing API key');
    const options = Array.from(
      el.shadowRoot?.querySelectorAll('sl-select[label="Hub default voice"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['']);
  });
});
