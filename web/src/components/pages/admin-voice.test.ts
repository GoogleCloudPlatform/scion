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
  openai_model: '',
  effective_openai_model: 'gpt-realtime-2.1',
  openai_model_source: 'default',
  default_openai_model: 'gpt-realtime-2.1',
  openai_voice: '',
  effective_openai_voice: '',
  openai_voice_source: 'default',
  effective_openai_endpoint: 'wss://api.openai.com/v1/realtime',
  openai_endpoint_source: 'default',
  default_openai_endpoint: 'wss://api.openai.com/v1/realtime',
  custom_endpoint_operator_only: true,
  credential_status: 'missing',
  credential_configured: false,
  system_secret_configured: false,
  gemini_credential_source: 'unconfigured',
  gemini_credential_ref: '',
  effective_gemini_credential_ref: '',
  openai_credential_status: 'missing',
  openai_credential_configured: false,
  openai_system_secret_configured: false,
  openai_credential_source: 'unconfigured',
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

const CONFIGURED_GEMINI_PAYLOAD = {
  ...SAMPLE_VOICE_PAYLOAD,
  provider: 'gemini',
  effective_provider: 'gemini',
  provider_source: 'database',
  gemini_model: 'gemini-4-live',
  gemini_model_source: 'database',
  gemini_credential_ref: 'HUB_VOICE_GEMINI_KEY',
  effective_gemini_credential_ref: 'HUB_VOICE_GEMINI_KEY',
  gemini_credential_source: 'hub_secret',
  credential_status: 'configured',
  credential_configured: true,
  revision: 4,
};

const SAMPLE_GEMINI_CATALOG = {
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

const OPENAI_VOICE_IDS = [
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
];

const SAMPLE_OPENAI_CATALOG = {
  provider: 'openai',
  model: 'gpt-realtime-2.1',
  status: 'ready',
  stale: false,
  error_code: '',
  error_message: '',
  fetched_at: '2026-12-21T01:00:00Z',
  voices: OPENAI_VOICE_IDS.map((id) => ({
    id,
    display_name: id.charAt(0).toUpperCase() + id.slice(1),
    description: `${id} voice`,
    locale: 'en-US',
  })),
  total_count: 10,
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
    const expectsGeminiCatalog =
      payload.provider === 'gemini' &&
      payload.credential_configured &&
      payload.gemini_credential_source !== 'unconfigured';
    const expectsOpenAICatalog = payload.provider === 'openai';
    if (expectsGeminiCatalog || expectsOpenAICatalog) {
      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify(expectsOpenAICatalog ? SAMPLE_OPENAI_CATALOG : SAMPLE_GEMINI_CATALOG),
          {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          }
        )
      );
    }
    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-switch')).toBeTruthy();
    });
    if (expectsGeminiCatalog || expectsOpenAICatalog) {
      await vi.waitFor(() => {
        expect(fetchMock).toHaveBeenCalledTimes(3);
      });
    }
    return el;
  }

  it('renders closed provider allowlist (unconfigured/gemini/openai), active summary strip, and fail-closed notice with zero outbound calls', async () => {
    await mountLoaded();

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/admin/voice');
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/admin/experiments');

    const summary = el.shadowRoot?.querySelector('[data-active-voice-summary]')?.textContent ?? '';
    expect(summary).toContain('Unconfigured (fail closed)');
    expect(summary).toContain('Key presence only — not connection-tested');

    const options = Array.from(
      el.shadowRoot?.querySelectorAll('[data-voice-provider-select] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['', 'gemini', 'openai']);
    expect(options).not.toContain('simulator');

    expect(el.shadowRoot?.querySelector('[data-fail-closed-notice]')?.textContent).toContain(
      'fails closed while unconfigured'
    );
    expect(el.shadowRoot?.querySelector('[data-voice-api-key-input]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-action="clear-voice-api-key"]')).toBeNull();
  });

  it('renders Simulator (environment) in active summary without adding simulator to draft allowlist', async () => {
    await mountLoaded({
      provider: '',
      effective_provider: 'simulator',
      provider_source: 'environment',
    });

    const summary = el.shadowRoot?.querySelector('[data-active-voice-summary]')?.textContent ?? '';
    expect(summary).toContain('Simulator (environment)');
    expect(el.shadowRoot?.querySelector('[data-simulator-env-note]')?.textContent).toContain(
      'SCION_HUB_VOICE_PROVIDER'
    );
    const options = Array.from(
      el.shadowRoot?.querySelectorAll('[data-voice-provider-select] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['', 'gemini', 'openai']);
  });

  it('renders legacy hub_secret and environment sources cleanly for Gemini', async () => {
    await mountLoaded({
      provider: 'gemini',
      effective_provider: 'gemini',
      provider_source: 'database',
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

  it('switching draft Gemini -> OpenAI clears typed secret, shows fail-closed warning, and loads 10 OpenAI voices while guarding late Gemini catalog responses', async () => {
    // Mount with Gemini configured, holding the initial Gemini catalog promise so it resolves LATE.
    let resolveLateGeminiCatalog!: (res: Response) => void;
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(CONFIGURED_GEMINI_PAYLOAD), {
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
    const lateGeminiPromise = new Promise<Response>((resolve) => {
      resolveLateGeminiCatalog = resolve;
    });
    fetchMock.mockReturnValueOnce(lateGeminiPromise);

    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-voice-api-key-input]')).toBeTruthy();
    });

    // Type a Gemini draft secret before switching to OpenAI.
    const geminiKeyInput = el.shadowRoot?.querySelector(
      '[data-voice-api-key-input]'
    ) as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    geminiKeyInput.value = 'AIzaDraftSecretShouldBeCleared';
    geminiKeyInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    // Queue OpenAI catalog response and switch draft to openai.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const providerSel = el.shadowRoot?.querySelector('[data-voice-provider-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    providerSel.value = 'openai';
    providerSel.dispatchEvent(new Event('sl-change'));

    await vi.waitFor(() => {
      const voiceOpts = el.shadowRoot?.querySelectorAll('[data-voice-default-select] sl-option');
      expect(voiceOpts?.length).toBe(11); // Provider default + 10 OpenAI voices
    });

    // Active summary still shows Gemini Live; Unsaved changes badge is visible.
    expect(el.shadowRoot?.querySelector('[data-active-voice-summary]')?.textContent).toContain(
      'Gemini Live'
    );
    expect(el.shadowRoot?.querySelector('[data-unsaved-draft-badge]')).toBeTruthy();

    // Typed Gemini draft secret was wiped on provider switch.
    const openaiKeyInput = el.shadowRoot?.querySelector(
      '[data-voice-api-key-input]'
    ) as unknown as { value: string };
    expect(openaiKeyInput.value).toBe('');
    expect(el.shadowRoot?.textContent).not.toContain('AIzaDraftSecretShouldBeCleared');

    // Fail-closed warning explicitly states zero Gemini fallback.
    const warning = el.shadowRoot?.querySelector('[data-missing-key-warning]')?.textContent ?? '';
    expect(warning).toContain('OpenAI API key is missing');
    expect(warning).toContain('will not fall back to Gemini');

    // Resolve the stale Gemini catalog response LATE — it MUST NOT overwrite OpenAI's 10 voices.
    resolveLateGeminiCatalog(
      new Response(JSON.stringify(SAMPLE_GEMINI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    const finalVoiceValues = Array.from(
      el.shadowRoot?.querySelectorAll('[data-voice-default-select] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(finalVoiceValues).toEqual(['', ...OPENAI_VOICE_IDS]);
    expect(finalVoiceValues).not.toContain('Aoede');
    expect(fetchMock.mock.calls[3]?.[0]).toBe('/api/v1/admin/voice/voices?provider=openai');
  });

  it('opens eviction confirmation when switching provider, cancel makes zero PUT calls, confirm sends isolated openai_api_key', async () => {
    await mountLoaded(CONFIGURED_GEMINI_PAYLOAD);

    // Switch draft to OpenAI
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    const providerSel = el.shadowRoot?.querySelector('[data-voice-provider-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    providerSel.value = 'openai';
    providerSel.dispatchEvent(new Event('sl-change'));
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(4));

    const keyInput = el.shadowRoot?.querySelector('[data-voice-api-key-input]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    const fakeOpenAIKey = 'sk-test-openai-placeholder-123';
    keyInput.value = fakeOpenAIKey;
    keyInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    // Click Save -> opens eviction dialog, clears key input immediately, zero PUT calls yet.
    const saveBtn = el.shadowRoot?.querySelector(
      '[data-action="save-voice-config"]'
    ) as HTMLElement;
    saveBtn.click();
    await el.updateComplete;

    expect(keyInput.value).toBe('');
    expect(fetchMock).toHaveBeenCalledTimes(4);
    const dialog = el.shadowRoot?.querySelector('[data-confirm-save-dialog]');
    expect(dialog?.hasAttribute('open')).toBe(true);
    expect(dialog?.textContent).toContain('OpenAI Realtime');
    expect(dialog?.textContent).toContain('end active voice sessions immediately');
    expect(dialog?.textContent).toContain('People can reconnect with the microphone.');

    // Cancel leaves active config intact with zero PUT calls.
    (el.shadowRoot?.querySelector('[data-action="cancel-save-config"]') as HTMLElement).click();
    await el.updateComplete;
    expect(dialog?.hasAttribute('open')).toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(4);

    // Re-enter key, click Save, and confirm.
    keyInput.value = fakeOpenAIKey;
    keyInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;
    saveBtn.click();
    await el.updateComplete;

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...CONFIGURED_GEMINI_PAYLOAD,
          provider: 'openai',
          effective_provider: 'openai',
          provider_source: 'database',
          openai_credential_status: 'configured',
          openai_credential_configured: true,
          openai_system_secret_configured: true,
          openai_credential_source: 'system_secret',
          revision: 5,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    (el.shadowRoot?.querySelector('[data-action="confirm-save-config"]') as HTMLElement).click();

    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(6));
    const [putUrl, putInit] = fetchMock.mock.calls[4] as [string, RequestInit];
    expect(putUrl).toBe('/api/v1/admin/voice');
    expect(putInit.method).toBe('PUT');
    const sent = JSON.parse(putInit.body as string) as Record<string, unknown>;
    expect(sent).toEqual({
      provider: 'openai',
      gemini_model: 'gemini-4-live',
      gemini_voice: '',
      openai_model: '',
      openai_voice: '',
      openai_api_key: fakeOpenAIKey,
      expected_revision: 4,
    });
    expect(sent).not.toHaveProperty('gemini_api_key');
    expect(localStorage.length).toBe(0);
    expect(sessionStorage.length).toBe(0);
    expect(el.shadowRoot?.textContent).not.toContain(fakeOpenAIKey);
  });

  it('shows missing-key consequence confirmation when switching to a provider without an effective key, and cancel makes zero PUT calls', async () => {
    await mountLoaded(CONFIGURED_GEMINI_PAYLOAD);

    // Switch draft Gemini -> OpenAI with no configured OpenAI key and no draft key entered.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    const providerSel = el.shadowRoot?.querySelector('[data-voice-provider-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    providerSel.value = 'openai';
    providerSel.dispatchEvent(new Event('sl-change'));
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(4));

    const saveBtn = el.shadowRoot?.querySelector(
      '[data-action="save-voice-config"]'
    ) as HTMLElement;
    saveBtn.click();
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('[data-confirm-save-dialog]');
    expect(dialog?.hasAttribute('open')).toBe(true);
    expect(dialog?.textContent).toContain(
      'Switching will end active voice sessions. Voice will be unavailable until an OpenAI key is configured.'
    );
    expect(dialog?.textContent).not.toContain('People can reconnect with the microphone.');

    // Cancel makes zero PUT calls.
    (el.shadowRoot?.querySelector('[data-action="cancel-save-config"]') as HTMLElement).click();
    await el.updateComplete;
    expect(dialog?.hasAttribute('open')).toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(4);

    // Confirming missing-key switch submits PUT without openai_api_key.
    saveBtn.click();
    await el.updateComplete;
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...CONFIGURED_GEMINI_PAYLOAD,
          provider: 'openai',
          effective_provider: 'openai',
          provider_source: 'database',
          revision: 5,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    (el.shadowRoot?.querySelector('[data-action="confirm-save-config"]') as HTMLElement).click();
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(6));
    const [, putInit] = fetchMock.mock.calls[4] as [string, RequestInit];
    const sent = JSON.parse(putInit.body as string) as Record<string, unknown>;
    expect(sent.provider).toBe('openai');
    expect(sent).not.toHaveProperty('openai_api_key');
  });

  it('shows Gemini missing-key consequence when switching OpenAI -> Gemini without a Gemini key', async () => {
    await mountLoaded({
      ...SAMPLE_VOICE_PAYLOAD,
      provider: 'openai',
      effective_provider: 'openai',
      provider_source: 'database',
      openai_credential_status: 'configured',
      openai_credential_configured: true,
      openai_system_secret_configured: true,
      openai_credential_source: 'system_secret',
      credential_status: 'missing',
      credential_configured: false,
      gemini_credential_source: 'unconfigured',
      revision: 9,
    });

    const providerSel = el.shadowRoot?.querySelector('[data-voice-provider-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    providerSel.value = 'gemini';
    providerSel.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-action="save-voice-config"]') as HTMLElement).click();
    await el.updateComplete;
    const dialog = el.shadowRoot?.querySelector('[data-confirm-save-dialog]');
    expect(dialog?.hasAttribute('open')).toBe(true);
    expect(dialog?.textContent).toContain(
      'Switching will end active voice sessions. Voice will be unavailable until a Gemini key is configured.'
    );
    expect(dialog?.textContent).not.toContain('People can reconnect with the microphone.');
  });

  it('shows reconnect confirmation copy when switching to a provider whose key is already configured', async () => {
    await mountLoaded({
      ...CONFIGURED_GEMINI_PAYLOAD,
      openai_credential_status: 'configured',
      openai_credential_configured: true,
      openai_system_secret_configured: true,
      openai_credential_source: 'system_secret',
      revision: 10,
    });
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    const providerSel = el.shadowRoot?.querySelector('[data-voice-provider-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    providerSel.value = 'openai';
    providerSel.dispatchEvent(new Event('sl-change'));
    await vi.waitFor(() =>
      expect(el.shadowRoot?.querySelector('[data-voice-default-select]')).toBeTruthy()
    );

    (el.shadowRoot?.querySelector('[data-action="save-voice-config"]') as HTMLElement).click();
    await el.updateComplete;
    const dialog = el.shadowRoot?.querySelector('[data-confirm-save-dialog]');
    expect(dialog?.hasAttribute('open')).toBe(true);
    expect(dialog?.textContent).toContain(
      'Switching to OpenAI Realtime will end active voice sessions immediately. People can reconnect with the microphone.'
    );
  });

  it('saves voice-only changes without eviction confirmation and explains next-session effect', async () => {
    await mountLoaded({
      ...SAMPLE_VOICE_PAYLOAD,
      provider: 'openai',
      effective_provider: 'openai',
      provider_source: 'database',
      openai_credential_status: 'configured',
      openai_credential_configured: true,
      openai_system_secret_configured: true,
      openai_credential_source: 'system_secret',
      revision: 6,
    });

    const voiceSelect = el.shadowRoot?.querySelector('[data-voice-default-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    voiceSelect.value = 'coral';
    voiceSelect.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_VOICE_PAYLOAD,
          provider: 'openai',
          effective_provider: 'openai',
          provider_source: 'database',
          openai_voice: 'coral',
          effective_openai_voice: 'coral',
          openai_voice_source: 'database',
          openai_credential_status: 'configured',
          openai_credential_configured: true,
          openai_system_secret_configured: true,
          openai_credential_source: 'system_secret',
          revision: 7,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_OPENAI_CATALOG,
          hub_default_voice: 'coral',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const saveBtn = el.shadowRoot?.querySelector(
      '[data-action="save-voice-config"]'
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('next voice session');
    });
    // Dialog did NOT open for voice-only save.
    expect(el.shadowRoot?.querySelector('[data-confirm-save-dialog]')?.hasAttribute('open')).toBe(
      false
    );
    const [, init] = fetchMock.mock.calls[3] as [string, RequestInit];
    const sent = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(sent.openai_voice).toBe('coral');
    expect(sent).not.toHaveProperty('openai_api_key');
    expect(sent).not.toHaveProperty('confirm_secret_change');
  });

  it('replaces and clears OpenAI system API key with OpenAI-specific dialogs and confirm_secret_change=true', async () => {
    await mountLoaded({
      provider: 'openai',
      effective_provider: 'openai',
      provider_source: 'database',
      openai_credential_status: 'configured',
      openai_credential_configured: true,
      openai_system_secret_configured: true,
      openai_credential_source: 'system_secret',
      revision: 8,
    });

    // 1. Replace OpenAI key
    const keyInput = el.shadowRoot?.querySelector('[data-voice-api-key-input]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    keyInput.value = 'sk-openai-replacement-999';
    keyInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-action="save-voice-config"]') as HTMLElement).click();
    await el.updateComplete;
    const saveDialog = el.shadowRoot?.querySelector('[data-confirm-save-dialog]');
    expect(saveDialog?.hasAttribute('open')).toBe(true);
    expect(saveDialog?.getAttribute('label')).toContain('Replace OpenAI API key');
    expect((saveDialog?.textContent ?? '').replace(/\s+/g, ' ')).toContain(
      'Gemini credentials remain untouched'
    );

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: 'internal_error', message: 'Backend failed' }), {
        status: 500,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    (el.shadowRoot?.querySelector('[data-action="confirm-save-config"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Backend failed');
    });
    const [, replaceInit] = fetchMock.mock.calls[3] as [string, RequestInit];
    expect(JSON.parse(replaceInit.body as string)).toEqual({
      provider: 'openai',
      gemini_model: '',
      gemini_voice: '',
      openai_model: '',
      openai_voice: '',
      openai_api_key: 'sk-openai-replacement-999',
      confirm_secret_change: true,
      expected_revision: 8,
    });
    expect(keyInput.value).toBe('');

    // 2. Clear OpenAI key
    const clearBtn = el.shadowRoot?.querySelector(
      '[data-action="clear-voice-api-key"]'
    ) as HTMLElement;
    expect(clearBtn.textContent).toContain('Clear OpenAI API key');
    clearBtn.click();
    await el.updateComplete;

    const clearDialog = el.shadowRoot?.querySelector('[data-confirm-clear-dialog]');
    expect(clearDialog?.hasAttribute('open')).toBe(true);
    expect(clearDialog?.getAttribute('label')).toBe('Clear OpenAI API key?');
    expect(clearDialog?.textContent).toContain('OPENAI_API_KEY');
    expect(clearDialog?.textContent).toContain('Gemini credentials');

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_VOICE_PAYLOAD,
          provider: 'openai',
          effective_provider: 'openai',
          provider_source: 'database',
          openai_credential_status: 'missing',
          openai_credential_configured: false,
          openai_system_secret_configured: false,
          openai_credential_source: 'unconfigured',
          revision: 9,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    (el.shadowRoot?.querySelector('[data-action="confirm-clear-key"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-credential-status-badge]')?.textContent?.trim()
      ).toBe('Missing');
    });
    const [, clearInit] = fetchMock.mock.calls[4] as [string, RequestInit];
    expect(JSON.parse(clearInit.body as string)).toEqual({
      provider: 'openai',
      gemini_model: '',
      gemini_voice: '',
      openai_model: '',
      openai_voice: '',
      clear_openai_api_key: true,
      confirm_secret_change: true,
      expected_revision: 8,
    });
  });

  it('handles 409 revision_conflict with Reload settings and preserves non-secret draft on 400 validation_failed', async () => {
    await mountLoaded({
      provider: 'openai',
      effective_provider: 'openai',
      provider_source: 'database',
      openai_credential_status: 'configured',
      openai_credential_configured: true,
      openai_system_secret_configured: true,
      openai_credential_source: 'system_secret',
      revision: 10,
    });

    // 1. 400 validation_failed preserves non-secret model draft while clearing secret input
    const modelInput = el.shadowRoot?.querySelector('[data-voice-model-input]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    modelInput.value = 'bad model!';
    modelInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-action="save-voice-config"]') as HTMLElement).click();
    await el.updateComplete;
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({ error: 'validation_failed', message: 'Invalid OpenAI model identifier.' }),
        { status: 400, headers: { 'Content-Type': 'application/json' } }
      )
    );
    (el.shadowRoot?.querySelector('[data-action="confirm-save-config"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-config-error-alert]')?.textContent).toContain(
        'Invalid OpenAI model identifier.'
      );
    });
    expect(modelInput.value).toBe('bad model!');

    // 2. 409 revision_conflict renders Reload settings button
    (el.shadowRoot?.querySelector('[data-action="save-voice-config"]') as HTMLElement).click();
    await el.updateComplete;
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({ error: 'revision_conflict', message: 'Settings changed concurrently.' }),
        { status: 409, headers: { 'Content-Type': 'application/json' } }
      )
    );
    (el.shadowRoot?.querySelector('[data-action="confirm-save-config"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-action="reload-voice-settings"]')).toBeTruthy();
    });
  });

  it('opens confirmation dialog for Reset to defaults warning that both system API keys remain intact', async () => {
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
    expect(dialog?.textContent).toContain('Both stored system-managed');
    expect(dialog?.textContent).toContain('remain intact');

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

  it('shows forbidden message on 403', async () => {
    fetchMock.mockResolvedValueOnce(new Response('forbidden', { status: 403 }));
    fetchMock.mockResolvedValueOnce(new Response('forbidden', { status: 403 }));
    el = document.createElement('scion-page-admin-voice') as ScionPageAdminVoice;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('do not have permission');
    });
  });

  it('refreshes preset voices with provider/model body and handles 429, stale_cached, and fetch_failed', async () => {
    await mountLoaded(CONFIGURED_GEMINI_PAYLOAD);

    const refreshBtn = el.shadowRoot?.querySelector(
      '[data-action="refresh-voice-catalog"]'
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
    expect(JSON.parse(refreshInit.body as string)).toEqual({
      provider: 'gemini',
      model: 'gemini-4-live',
    });

    // 2. stale_cached response shows stale warning while keeping cached options selectable.
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_GEMINI_CATALOG,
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
    expect(el.shadowRoot?.querySelectorAll('[data-voice-default-select] sl-option').length).toBe(3);

    // 3. fetch_failed shows danger alert distinct from missing credentials.
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          ...SAMPLE_GEMINI_CATALOG,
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
    refreshBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Unable to load preset voices from provider.');
    });
    expect(el.shadowRoot?.textContent).not.toContain('Configure and save a Gemini API key');
  });

  it('clears refresh loading state when a refresh is superseded by a provider switch and allows a subsequent refresh', async () => {
    await mountLoaded(CONFIGURED_GEMINI_PAYLOAD);

    let resolveStaleGeminiRefresh!: (res: Response) => void;
    fetchMock.mockReturnValueOnce(
      new Promise<Response>((resolve) => {
        resolveStaleGeminiRefresh = resolve;
      })
    );

    const refreshBtn = el.shadowRoot?.querySelector(
      '[data-action="refresh-voice-catalog"]'
    ) as HTMLElement;
    expect(refreshBtn).toBeTruthy();
    refreshBtn.click();
    await el.updateComplete;

    expect(refreshBtn.hasAttribute('loading')).toBe(true);
    expect(refreshBtn.hasAttribute('disabled')).toBe(true);

    // Switch draft provider to OpenAI while the Gemini refresh is still in flight.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    const providerSel = el.shadowRoot?.querySelector('[data-voice-provider-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    providerSel.value = 'openai';
    providerSel.dispatchEvent(new Event('sl-change'));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-voice-default-select] sl-option').length).toBe(
        11
      );
    });

    // Resolve the superseded Gemini refresh late.
    resolveStaleGeminiRefresh(
      new Response(JSON.stringify(SAMPLE_GEMINI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    const openaiRefreshBtn = el.shadowRoot?.querySelector(
      '[data-action="refresh-voice-catalog"]'
    ) as HTMLElement;
    expect(openaiRefreshBtn.hasAttribute('loading')).toBe(false);
    expect(openaiRefreshBtn.hasAttribute('disabled')).toBe(false);

    // OpenAI voices were not overwritten by the stale Gemini refresh response.
    const voiceValues = Array.from(
      el.shadowRoot?.querySelectorAll('[data-voice-default-select] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(voiceValues).toEqual(['', ...OPENAI_VOICE_IDS]);

    // Triggering a fresh refresh on OpenAI succeeds cleanly.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    openaiRefreshBtn.click();

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(6);
    });
    const [url, init] = fetchMock.mock.calls[5] as [string, RequestInit];
    expect(url).toBe('/api/v1/admin/voice/voices/refresh');
    expect(init.method).toBe('POST');
    expect(JSON.parse(init.body as string)).toEqual({ provider: 'openai' });

    await vi.waitFor(() => {
      expect(openaiRefreshBtn.hasAttribute('loading')).toBe(false);
      expect(openaiRefreshBtn.hasAttribute('disabled')).toBe(false);
    });
  });

  it('does not let a late superseded refresh clear the loading state of a newer provider refresh', async () => {
    await mountLoaded(CONFIGURED_GEMINI_PAYLOAD);

    let resolveStaleGeminiRefresh!: (res: Response) => void;
    fetchMock.mockReturnValueOnce(
      new Promise<Response>((resolve) => {
        resolveStaleGeminiRefresh = resolve;
      })
    );

    const geminiRefreshBtn = el.shadowRoot?.querySelector(
      '[data-action="refresh-voice-catalog"]'
    ) as HTMLElement;
    geminiRefreshBtn.click();
    await el.updateComplete;
    expect(geminiRefreshBtn.hasAttribute('loading')).toBe(true);

    // Switch to OpenAI and let its initial catalog load complete.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    const providerSel = el.shadowRoot?.querySelector('[data-voice-provider-select]') as unknown as {
      value: string;
      dispatchEvent: (e: Event) => boolean;
    };
    providerSel.value = 'openai';
    providerSel.dispatchEvent(new Event('sl-change'));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-voice-default-select] sl-option').length).toBe(
        11
      );
    });

    // Start a new refresh on OpenAI while the stale Gemini refresh is still pending.
    let resolveOpenAIRefresh!: (res: Response) => void;
    fetchMock.mockReturnValueOnce(
      new Promise<Response>((resolve) => {
        resolveOpenAIRefresh = resolve;
      })
    );
    const openaiRefreshBtn = el.shadowRoot?.querySelector(
      '[data-action="refresh-voice-catalog"]'
    ) as HTMLElement;
    expect(openaiRefreshBtn.hasAttribute('loading')).toBe(false);
    openaiRefreshBtn.click();
    await el.updateComplete;
    expect(openaiRefreshBtn.hasAttribute('loading')).toBe(true);
    expect(openaiRefreshBtn.hasAttribute('disabled')).toBe(true);

    // Resolve the stale Gemini refresh while OpenAI's refresh is still in flight.
    resolveStaleGeminiRefresh(
      new Response(JSON.stringify(SAMPLE_GEMINI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    // The active OpenAI refresh must remain in loading/disabled state.
    expect(openaiRefreshBtn.hasAttribute('loading')).toBe(true);
    expect(openaiRefreshBtn.hasAttribute('disabled')).toBe(true);

    // Resolving OpenAI's refresh clears loading/disabled cleanly.
    resolveOpenAIRefresh(
      new Response(JSON.stringify(SAMPLE_OPENAI_CATALOG), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    await vi.waitFor(() => {
      expect(openaiRefreshBtn.hasAttribute('loading')).toBe(false);
      expect(openaiRefreshBtn.hasAttribute('disabled')).toBe(false);
    });
  });

  it('hides Reply summary text model section when experiment_enabled is false even if stale reply_renderer_experiment_enabled is true', async () => {
    await mountLoaded({
      ...CONFIGURED_GEMINI_PAYLOAD,
      experiment_enabled: false,
      reply_renderer_experiment_enabled: true,
    });
    expect(el.shadowRoot?.querySelector('[data-reply-renderer-section]')).toBeNull();
  });

  it('renders isolated Reply summary text model section when experiment_enabled is true with no retired child badge and clears draft key on provider switch', async () => {
    await mountLoaded({
      ...CONFIGURED_GEMINI_PAYLOAD,
      experiment_enabled: true,
      reply_renderer_provider: '',
      effective_reply_renderer_provider: '',
      reply_renderer_provider_source: 'none',
    });

    const section = el.shadowRoot?.querySelector('[data-reply-renderer-section]');
    expect(section).toBeTruthy();
    const normalizedText = (section?.textContent ?? '').replace(/\s+/g, ' ');
    expect(normalizedText).not.toContain('hub.voice_reply_renderer');
    expect(normalizedText).toContain('no fallback to live Voice provider credentials');

    const providerSel = el.shadowRoot?.querySelector(
      '[data-reply-renderer-provider-select]'
    ) as unknown as { value: string; dispatchEvent: (e: Event) => boolean };
    providerSel.value = 'gemini';
    providerSel.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const modelInput = el.shadowRoot?.querySelector(
      '[data-reply-renderer-model-input]'
    ) as unknown as { value: string; dispatchEvent: (e: Event) => boolean };
    expect(modelInput.value).toBe(''); // No default model
    expect(section?.textContent).toContain('Unconfigured (fails closed)');
    expect(section?.textContent).toContain('Missing');

    const keyInput = el.shadowRoot?.querySelector(
      '[data-reply-renderer-api-key-input]'
    ) as unknown as { value: string; dispatchEvent: (e: Event) => boolean };
    keyInput.value = 'test-gemini-summary-key';
    keyInput.dispatchEvent(new Event('sl-input'));
    await el.updateComplete;

    // Switching to OpenAI immediately clears the typed Gemini summary key.
    providerSel.value = 'openai';
    providerSel.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const openaiKeyInput = el.shadowRoot?.querySelector(
      '[data-reply-renderer-api-key-input]'
    ) as unknown as { value: string };
    expect(openaiKeyInput.value).toBe('');
  });
});
