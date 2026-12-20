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
  effective_gemini_endpoint:
    'wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent',
  gemini_endpoint_source: 'default',
  default_gemini_endpoint:
    'wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent',
  custom_endpoint_operator_only: true,
  gemini_credential_ref: '',
  effective_gemini_credential_ref: '',
  gemini_credential_source: 'unconfigured',
  credential_configured: false,
  experiment_enabled: false,
  revision: 3,
  restart_required: false,
  startup_only_notes: [
    'Hub-managed Voice settings saved here take effect live.',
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

describe('scion-page-admin-voice', () => {
  let el: ScionPageAdminVoice;
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    vi.unstubAllGlobals();
  });

  async function mountLoaded(): Promise<ScionPageAdminVoice> {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_VOICE_PAYLOAD), {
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
    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-switch')).toBeTruthy();
    });
    return el;
  }

  it('renders closed provider allowlist (no simulator), effective sources, and operator-only endpoint', async () => {
    await mountLoaded();

    const options = Array.from(el.shadowRoot?.querySelectorAll('sl-option') ?? []).map((o) =>
      o.getAttribute('value')
    );
    expect(options).toEqual(['', 'gemini']);
    expect(options).not.toContain('simulator');

    const text = el.shadowRoot?.textContent ?? '';
    expect(text).toContain('generativelanguage.googleapis.com');
    expect(text).toContain('source: default');
    expect(text).toContain('Credential not configured');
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

  it('saves provider config via PUT /api/v1/admin/voice with expected_revision and credential ref only', async () => {
    await mountLoaded();

    const sel = el.shadowRoot?.querySelector('sl-select') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    sel.value = 'gemini';
    sel.dispatchEvent(new Event('sl-change'));

    const inputs = Array.from(
      el.shadowRoot?.querySelectorAll('sl-input') ?? []
    ) as unknown as Array<{
      value: string;
      dispatchEvent: (e: Event) => boolean;
    }>;
    inputs[0].value = 'gemini-4-live';
    inputs[0].dispatchEvent(new Event('sl-input'));
    inputs[1].value = 'HUB_VOICE_GEMINI_KEY';
    inputs[1].dispatchEvent(new Event('sl-input'));

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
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
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const saveBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Save provider settings')
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Credential resolved');
    });
    const [url, init] = fetchMock.mock.calls[2] as [string, RequestInit];
    expect(url).toBe('/api/v1/admin/voice');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body as string)).toEqual({
      provider: 'gemini',
      gemini_model: 'gemini-4-live',
      gemini_credential_ref: 'HUB_VOICE_GEMINI_KEY',
      expected_revision: 3,
    });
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
});
