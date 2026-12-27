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

/**
 * Offline two-tab Playwright E2E proof for Multi-Provider Voice Mode
 * (ptone/scion#12539, PR 4).
 *
 * Strictly offline: every Hub HTTP route and /api/v1/voice/ws WebSocket is
 * mocked locally with zero paid calls and zero real credentials.
 */

import { mkdirSync } from 'node:fs';
import { join } from 'node:path';

import {
  expect,
  test,
  type BrowserContext,
  type Page,
  type WebSocketRoute,
} from '@playwright/test';

const CAPTURE_DIR = process.env.CAPTURE_VISUAL_DIR || '';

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

const GEMINI_VOICES = [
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
];

const OPENAI_VOICES = OPENAI_VOICE_IDS.map((id) => ({
  id,
  display_name: id.charAt(0).toUpperCase() + id.slice(1),
  description: `${id} preset`,
  locale: 'en-US',
}));

interface MockVoiceConfig {
  provider: string;
  effective_provider: string;
  provider_source: string;
  gemini_model: string;
  effective_gemini_model: string;
  gemini_model_source: string;
  default_gemini_model: string;
  gemini_voice: string;
  effective_gemini_voice: string;
  gemini_voice_source: string;
  effective_gemini_endpoint: string;
  gemini_endpoint_source: string;
  default_gemini_endpoint: string;
  openai_model: string;
  effective_openai_model: string;
  openai_model_source: string;
  default_openai_model: string;
  openai_voice: string;
  effective_openai_voice: string;
  openai_voice_source: string;
  effective_openai_endpoint: string;
  openai_endpoint_source: string;
  default_openai_endpoint: string;
  custom_endpoint_operator_only: boolean;
  credential_status: string;
  credential_configured: boolean;
  system_secret_configured: boolean;
  gemini_credential_source: string;
  gemini_credential_ref: string;
  effective_gemini_credential_ref: string;
  openai_credential_status: string;
  openai_credential_configured: boolean;
  openai_system_secret_configured: boolean;
  openai_credential_source: string;
  credential_config_revision: string;
  experiment_enabled: boolean;
  revision: number;
  restart_required: boolean;
  startup_only_notes: string[];
}

interface MockUserPrefs {
  voiceMode: 'push_to_talk' | 'toggle_talk' | 'hotword';
  voiceHotwordPhrases: string[];
  voiceTurnDetection: 'manual' | 'auto';
  voicePresets: Record<string, string>;
}

interface MockHubController {
  config: MockVoiceConfig;
  prefs: MockUserPrefs;
  activeSockets: Set<WebSocketRoute>;
  hellos: Array<Record<string, unknown>>;
  inputEnds: Array<Record<string, unknown>>;
  nextPutError: { status: number; body: Record<string, unknown> } | null;
  delayNextGeminiCatalog: boolean;
  releaseDelayedGeminiCatalog: (() => void) | null;
  evictionMode: 'voice_config_changed' | 'legacy_provider_error';
  evictAll: () => void;
  /** Sends session.close(idle_timeout) then closes with 1000; optionally preceded by session.error. */
  idleCloseAll: (opts?: { reason?: string; errorFirst?: boolean }) => void;
}

async function captureVisual(page: Page, filename: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: join(CAPTURE_DIR, filename) });
}

async function installMockHub(context: BrowserContext): Promise<MockHubController> {
  const state: MockHubController = {
    config: {
      provider: 'gemini',
      effective_provider: 'gemini',
      provider_source: 'database',
      gemini_model: '',
      effective_gemini_model: 'gemini-4-live',
      gemini_model_source: 'default',
      default_gemini_model: 'gemini-4-live',
      gemini_voice: 'Aoede',
      effective_gemini_voice: 'Aoede',
      gemini_voice_source: 'database',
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
      credential_status: 'configured',
      credential_configured: true,
      system_secret_configured: true,
      gemini_credential_source: 'system_secret',
      gemini_credential_ref: '',
      effective_gemini_credential_ref: '',
      openai_credential_status: 'missing',
      openai_credential_configured: false,
      openai_system_secret_configured: false,
      openai_credential_source: 'unconfigured',
      credential_config_revision: 'rev-1:system_secret:cv-1',
      experiment_enabled: true,
      revision: 1,
      restart_required: false,
      startup_only_notes: [
        'Hub-managed Voice settings and API keys saved here take effect live.',
        'Deploy-time env vars require a Hub restart.',
      ],
    },
    prefs: {
      voiceMode: 'toggle_talk',
      voiceHotwordPhrases: ['Hey Scion'],
      voiceTurnDetection: 'auto',
      voicePresets: { gemini: 'Aoede' },
    },
    activeSockets: new Set<WebSocketRoute>(),
    hellos: [],
    inputEnds: [],
    nextPutError: null,
    delayNextGeminiCatalog: false,
    releaseDelayedGeminiCatalog: null,
    evictionMode: 'voice_config_changed',
    idleCloseAll(opts = {}): void {
      for (const ws of Array.from(state.activeSockets)) {
        if (opts.errorFirst) {
          ws.send(
            JSON.stringify({
              v: 1,
              type: 'session.error',
              epoch: 1,
              code: 'provider_error',
              message: 'upstream failed',
              recoverable: false,
            })
          );
        }
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.close',
            epoch: 1,
            code: 'idle_timeout',
            ...(opts.reason ? { reason: opts.reason } : {}),
          })
        );
        void ws.close({ code: 1000, reason: opts.reason ?? '' });
        state.activeSockets.delete(ws);
      }
    },
    evictAll(): void {
      for (const ws of Array.from(state.activeSockets)) {
        const code =
          state.evictionMode === 'voice_config_changed' ? 'voice_config_changed' : 'provider_error';
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.error',
            epoch: 1,
            code,
            message: 'voice session closed because hub voice configuration changed',
            recoverable: false,
          })
        );
        void ws.close({ code: 1001, reason: code });
        state.activeSockets.delete(ws);
      }
    },
  };

  let sessionCounter = 0;

  await context.addInitScript(() => {
    // Stub EventSource (no SSE server behind mocks).
    window.EventSource = class extends EventTarget {
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      readyState = 1;
      constructor() {
        super();
        queueMicrotask(() => this.onopen?.());
      }
      close(): void {}
    } as unknown as typeof EventSource;
  });

  await context.routeWebSocket('**/api/v1/voice/ws', (ws) => {
    state.activeSockets.add(ws);
    ws.onClose(() => {
      state.activeSockets.delete(ws);
    });
    ws.onMessage((msg) => {
      if (typeof msg !== 'string') return;
      const parsed = JSON.parse(msg) as Record<string, unknown>;
      if (parsed.type === 'input.end') state.inputEnds.push(parsed);
      if (parsed.type === 'session.hello') {
        state.hellos.push(parsed);
        sessionCounter++;
        const sessionId = `vs_${state.config.effective_provider || 'unconf'}_${sessionCounter}`;
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: sessionId,
            epoch: 1,
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: 24000,
              channels: 1,
              frame_duration_ms: 20,
            },
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1'],
            auto_turns:
              Array.isArray(parsed.capabilities) && parsed.capabilities.includes('auto_turns'),
          })
        );
      }
    });
  });

  await context.route('**/api/**', (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    if (path.endsWith('/agents') || path.endsWith('/agents/')) {
      return route.fulfill({ json: { agents: [] } });
    }
    if (path.endsWith('/projects')) return route.fulfill({ json: { projects: [] } });
    if (path.endsWith('/users')) return route.fulfill({ json: { users: [] } });
    if (path.endsWith('/groups')) return route.fulfill({ json: { groups: [] } });
    return route.fulfill({ json: {} });
  });

  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-admin-1',
        email: 'admin@example.test',
        displayName: 'Admin Operator',
        role: 'admin',
        preferences: state.prefs,
      },
    })
  );

  await context.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );

  await context.route('**/api/v1/auth/admin-status', (route) =>
    route.fulfill({
      json: {
        isAdmin: true,
        isSuperAdmin: true,
        permissions: [
          'hub.voice.read',
          'hub.voice.update',
          'hub.experiments.read',
          'hub.experiments.update',
        ],
      },
    })
  );

  await context.route('**/api/v1/experiments', (route) =>
    route.fulfill({
      json: {
        experiments: {
          'hub.voice_mode': true,
        },
      },
    })
  );

  await context.route('**/api/v1/admin/experiments', (route) =>
    route.fulfill({
      json: {
        revision: 3,
        experiments: [
          {
            name: 'hub.voice_mode',
            layers: ['server', 'web'],
            default: false,
            override: true,
            enabled: true,
          },
        ],
      },
    })
  );

  await context.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: [] } })
  );

  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );

  await context.route('**/api/v1/admin/voice/voices*', async (route) => {
    const url = new URL(route.request().url());
    const provider = url.searchParams.get('provider') || state.config.effective_provider;
    if (provider === 'gemini' && state.delayNextGeminiCatalog) {
      state.delayNextGeminiCatalog = false;
      await new Promise<void>((resolve) => {
        state.releaseDelayedGeminiCatalog = resolve;
      });
    }
    if (provider === 'openai') {
      return route.fulfill({
        json: {
          provider: 'openai',
          model: state.config.effective_openai_model,
          status: 'ready',
          stale: false,
          error_code: '',
          error_message: '',
          fetched_at: '2026-12-22T00:00:00Z',
          voices: OPENAI_VOICES,
          total_count: OPENAI_VOICES.length,
          hub_default_voice: state.config.effective_openai_voice,
          hub_voice_compatible: true,
        },
      });
    }
    return route.fulfill({
      json: {
        provider: 'gemini',
        model: state.config.effective_gemini_model,
        status: 'ready',
        stale: false,
        error_code: '',
        error_message: '',
        fetched_at: '2026-12-22T00:00:00Z',
        voices: GEMINI_VOICES,
        total_count: GEMINI_VOICES.length,
        hub_default_voice: state.config.effective_gemini_voice,
        hub_voice_compatible: true,
      },
    });
  });

  await context.route('**/api/v1/voice/voices', (route) => {
    const active = state.config.effective_provider;
    const isOpenAI = active === 'openai';
    const voices = isOpenAI ? OPENAI_VOICES : GEMINI_VOICES;
    const hubDefault = isOpenAI
      ? state.config.effective_openai_voice
      : state.config.effective_gemini_voice;
    const userVoice = state.prefs.voicePresets[active] ?? '';
    const effectiveVoice = userVoice || hubDefault || '';
    const effectiveSource = userVoice ? 'user' : hubDefault ? 'hub' : 'provider_default';
    return route.fulfill({
      json: {
        provider: active,
        model: isOpenAI ? state.config.effective_openai_model : state.config.effective_gemini_model,
        status: 'ready',
        stale: false,
        voices,
        total_count: voices.length,
        hub_default_voice: hubDefault,
        user_voice: userVoice,
        effective_voice: effectiveVoice,
        effective_source: effectiveSource,
        user_voice_compatible: true,
        hub_voice_compatible: true,
        unavailable_reason: '',
        applies_at: 'next_session',
      },
    });
  });

  await context.route('**/api/v1/users/user-admin-1', async (route) => {
    if (route.request().method() === 'PATCH') {
      const body = JSON.parse(route.request().postData() ?? '{}') as {
        preferences?: Partial<MockUserPrefs>;
      };
      if (body.preferences) {
        state.prefs = {
          ...state.prefs,
          ...body.preferences,
          voicePresets: {
            ...state.prefs.voicePresets,
            ...(body.preferences.voicePresets ?? {}),
          },
        };
      }
      return route.fulfill({ json: { id: 'user-admin-1', preferences: state.prefs } });
    }
    return route.fulfill({ json: { id: 'user-admin-1', preferences: state.prefs } });
  });

  await context.route('**/api/v1/admin/voice', async (route) => {
    const method = route.request().method();
    if (method === 'GET') {
      return route.fulfill({ json: state.config });
    }
    if (method === 'PUT') {
      if (state.nextPutError) {
        const err = state.nextPutError;
        state.nextPutError = null;
        return route.fulfill({ status: err.status, json: err.body });
      }
      const req = JSON.parse(route.request().postData() ?? '{}') as Record<string, unknown>;
      const prevProvider = state.config.provider;
      const prevGeminiModel = state.config.gemini_model;
      const prevOpenAIModel = state.config.openai_model;
      const hasSecretMutation = Boolean(
        req.gemini_api_key ||
        req.openai_api_key ||
        req.clear_gemini_api_key ||
        req.clear_openai_api_key
      );

      if (typeof req.provider === 'string') {
        state.config.provider = req.provider;
        state.config.effective_provider = req.provider;
        state.config.provider_source = req.provider ? 'database' : 'default';
      }
      if (typeof req.gemini_model === 'string') {
        state.config.gemini_model = req.gemini_model;
        state.config.effective_gemini_model = req.gemini_model || state.config.default_gemini_model;
        state.config.gemini_model_source = req.gemini_model ? 'database' : 'default';
      }
      if (typeof req.gemini_voice === 'string') {
        state.config.gemini_voice = req.gemini_voice;
        state.config.effective_gemini_voice = req.gemini_voice;
        state.config.gemini_voice_source = req.gemini_voice ? 'database' : 'default';
      }
      if (typeof req.openai_model === 'string') {
        state.config.openai_model = req.openai_model;
        state.config.effective_openai_model = req.openai_model || state.config.default_openai_model;
        state.config.openai_model_source = req.openai_model ? 'database' : 'default';
      }
      if (typeof req.openai_voice === 'string') {
        state.config.openai_voice = req.openai_voice;
        state.config.effective_openai_voice = req.openai_voice;
        state.config.openai_voice_source = req.openai_voice ? 'database' : 'default';
      }
      if (typeof req.openai_api_key === 'string' && req.openai_api_key) {
        state.config.openai_credential_status = 'configured';
        state.config.openai_credential_configured = true;
        state.config.openai_system_secret_configured = true;
        state.config.openai_credential_source = 'system_secret';
      }
      if (typeof req.gemini_api_key === 'string' && req.gemini_api_key) {
        state.config.credential_status = 'configured';
        state.config.credential_configured = true;
        state.config.system_secret_configured = true;
        state.config.gemini_credential_source = 'system_secret';
      }

      state.config.revision++;

      const shouldEvict =
        state.config.provider !== prevProvider ||
        state.config.gemini_model !== prevGeminiModel ||
        state.config.openai_model !== prevOpenAIModel ||
        hasSecretMutation;

      if (shouldEvict) {
        state.evictAll();
      }
      return route.fulfill({ json: state.config });
    }
    return route.fulfill({ json: state.config });
  });

  return state;
}

async function selectShoelaceOption(
  page: Page,
  selectSelector: string,
  value: string
): Promise<void> {
  const select = page.locator(selectSelector);
  await select.evaluate((el, nextVal) => {
    (el as HTMLElement & { value: string }).value = nextVal;
    el.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
  }, value);
}

async function fillShoelaceInput(page: Page, inputSelector: string, value: string): Promise<void> {
  const input = page.locator(inputSelector);
  await input.evaluate((el, nextVal) => {
    (el as HTMLElement & { value: string }).value = nextVal;
    el.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
  }, value);
}

interface ContrastMeasurement {
  foreground: string;
  background: string;
  effectiveBackground: string;
  ratio: number;
}

async function measureElementContrast(page: Page, selector: string): Promise<ContrastMeasurement> {
  return page.locator(selector).evaluate((el) => {
    interface Rgba {
      r: number;
      g: number;
      b: number;
      a: number;
    }

    const parseColor = (raw: string): Rgba => {
      const trimmed = raw.trim().toLowerCase();
      if (trimmed === 'transparent') {
        return { r: 0, g: 0, b: 0, a: 0 };
      }
      const srgbMatch = trimmed.match(
        /^color\(\s*srgb\s+([\d.]+)\s+([\d.]+)\s+([\d.]+)(?:\s*\/\s*([\d.]+%?))?\s*\)$/
      );
      if (srgbMatch) {
        const alphaRaw = srgbMatch[4];
        const a = alphaRaw
          ? alphaRaw.endsWith('%')
            ? parseFloat(alphaRaw) / 100
            : parseFloat(alphaRaw)
          : 1;
        return {
          r: Math.min(1, Math.max(0, parseFloat(srgbMatch[1]))),
          g: Math.min(1, Math.max(0, parseFloat(srgbMatch[2]))),
          b: Math.min(1, Math.max(0, parseFloat(srgbMatch[3]))),
          a: Math.min(1, Math.max(0, a)),
        };
      }
      const rgbMatch = trimmed.match(
        /^rgba?\(\s*([\d.]+)(?:\s*,\s*|\s+)([\d.]+)(?:\s*,\s*|\s+)([\d.]+)(?:\s*(?:,|\/)\s*([\d.]+%?))?\s*\)$/
      );
      if (rgbMatch) {
        const alphaRaw = rgbMatch[4];
        const a = alphaRaw
          ? alphaRaw.endsWith('%')
            ? parseFloat(alphaRaw) / 100
            : parseFloat(alphaRaw)
          : 1;
        return {
          r: Math.min(1, Math.max(0, parseFloat(rgbMatch[1]) / 255)),
          g: Math.min(1, Math.max(0, parseFloat(rgbMatch[2]) / 255)),
          b: Math.min(1, Math.max(0, parseFloat(rgbMatch[3]) / 255)),
          a: Math.min(1, Math.max(0, a)),
        };
      }
      throw new Error(`Unsupported computed color format: ${raw}`);
    };

    const compositeOver = (fg: Rgba, bg: Rgba): Rgba => {
      const a = fg.a + bg.a * (1 - fg.a);
      if (a === 0) return { r: 0, g: 0, b: 0, a: 0 };
      return {
        r: (fg.r * fg.a + bg.r * bg.a * (1 - fg.a)) / a,
        g: (fg.g * fg.a + bg.g * bg.a * (1 - fg.a)) / a,
        b: (fg.b * fg.a + bg.b * bg.a * (1 - fg.a)) / a,
        a,
      };
    };

    const luminance = (c: Rgba): number => {
      const toLinear = (v: number): number =>
        v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4);
      return 0.2126 * toLinear(c.r) + 0.7152 * toLinear(c.g) + 0.0722 * toLinear(c.b);
    };

    const style = window.getComputedStyle(el);
    const fgRaw = style.color;
    const bgRaw = style.backgroundColor;

    // Collect translucent background layers up through Shadow DOM hosts until opaque.
    const layers: Rgba[] = [];
    let current: Element | null = el;
    while (current) {
      const layer = parseColor(window.getComputedStyle(current).backgroundColor);
      if (layer.a > 0) {
        layers.push(layer);
        if (layer.a >= 0.999) break;
      }
      if (current.parentElement) {
        current = current.parentElement;
      } else {
        const root = current.getRootNode();
        current = root instanceof ShadowRoot ? root.host : null;
      }
    }

    let effectiveBg: Rgba = { r: 1, g: 1, b: 1, a: 1 };
    for (let i = layers.length - 1; i >= 0; i--) {
      effectiveBg = compositeOver(layers[i], effectiveBg);
    }

    const fg = compositeOver(parseColor(fgRaw), effectiveBg);
    const l1 = luminance(fg);
    const l2 = luminance(effectiveBg);
    const ratio = (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
    const toRgbString = (c: Rgba): string =>
      `rgb(${Math.round(c.r * 255)}, ${Math.round(c.g * 255)}, ${Math.round(c.b * 255)})`;

    return {
      foreground: fgRaw,
      background: bgRaw,
      effectiveBackground: toRgbString(effectiveBg),
      ratio: Number(ratio.toFixed(2)),
    };
  });
}

test.describe('Multi-Provider Voice Mode (Gemini -> OpenAI -> Gemini)', () => {
  test('two-tab admin switch, eviction reconnect before voice-only save, profile recovery, and CAS conflict', async ({
    context,
  }) => {
    const hub = await installMockHub(context);

    // Step 1: Open Tab 1 (Admin -> Voice) with delayed initial Gemini catalog to test race guard.
    hub.delayNextGeminiCatalog = true;
    const adminPage = await context.newPage();
    await adminPage.goto('/admin/voice', { waitUntil: 'domcontentloaded' });
    await expect(adminPage.locator('[data-active-voice-summary]')).toContainText('Gemini Live');
    await captureVisual(adminPage, '01-admin-voice-gemini-desktop.png');

    // Open Tab 2 (Voice page) and connect via toolbar mic button.
    const voicePage = await context.newPage();
    await voicePage.goto('/voice', { waitUntil: 'domcontentloaded' });
    await expect(voicePage.locator('scion-page-voice')).toBeVisible();

    const micBtn = voicePage.locator('scion-voice-mic-button button.voice-mic-btn').first();
    await expect(micBtn).toBeVisible();
    await micBtn.click();
    await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
    expect(hub.activeSockets.size).toBe(1);
    expect(hub.hellos).toHaveLength(1);

    // Stop toggle-talk capture so we sit cleanly connected, and push an accepted receipt + reply card.
    await micBtn.click();
    const initialSocket = Array.from(hub.activeSockets)[0];
    initialSocket.send(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req-e2e-1',
        outcome: 'accepted',
        message_id: 'msg-e2e-1',
        recipient: 'builder',
        project: 'alpha',
      })
    );
    initialSocket.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'reply-e2e-1',
        reply_to_message_id: 'msg-e2e-1',
        sender: 'builder',
        project: 'alpha',
        summary: 'All backend checks passed.',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    await expect(voicePage.locator('[data-dispatch-message-id="msg-e2e-1"]')).toBeVisible();
    await expect(voicePage.locator('[data-reply-card="reply-e2e-1"]')).toBeVisible();

    // Step 2: Tab 1 types a Gemini draft key, switches draft to OpenAI while late Gemini catalog resolves.
    await fillShoelaceInput(adminPage, '[data-voice-api-key-input]', 'AIza-draft-must-clear');
    await selectShoelaceOption(adminPage, '[data-voice-provider-select]', 'openai');
    await expect(adminPage.locator('[data-missing-key-warning]')).toContainText(
      'will not fall back to Gemini'
    );
    await expect(adminPage.locator('[data-voice-default-select] sl-option')).toHaveCount(11);

    // Release delayed Gemini catalog response LATE — OpenAI's 10 voices must remain intact.
    hub.releaseDelayedGeminiCatalog?.();
    await adminPage.waitForTimeout(50);
    await expect(adminPage.locator('[data-voice-default-select] sl-option')).toHaveCount(11);
    await expect(adminPage.locator('[data-active-voice-summary]')).toContainText('Gemini Live');
    const keyValAfterSwitch = await adminPage
      .locator('[data-voice-api-key-input]')
      .evaluate((el) => (el as HTMLElement & { value: string }).value);
    expect(keyValAfterSwitch).toBe('');
    await captureVisual(adminPage, '02-admin-voice-openai-draft-desktop.png');

    // Step 3: Click Save without key -> missing-key eviction confirmation opens; Cancel leaves Tab 2 connected.
    await adminPage.locator('[data-action="save-voice-config"]').click();
    await expect(adminPage.locator('[data-confirm-save-dialog]')).toHaveAttribute('open', '');
    await expect(adminPage.locator('[data-confirm-save-dialog]')).toContainText(
      'Switching will end active voice sessions. Voice will be unavailable until an OpenAI key is configured.'
    );
    await expect(adminPage.locator('[data-confirm-save-dialog]')).not.toContainText(
      'People can reconnect with the microphone.'
    );
    if (CAPTURE_DIR) {
      await adminPage.waitForTimeout(350);
    }
    await captureVisual(adminPage, '03-admin-voice-eviction-dialog-desktop.png');
    await adminPage.locator('[data-action="cancel-save-config"]').click();
    await expect(adminPage.locator('[data-confirm-save-dialog]')).not.toHaveAttribute('open', '');
    await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
    expect(hub.activeSockets.size).toBe(1);

    // Step 4: Enter placeholder OpenAI key, Save, confirm eviction -> Tab 2 evicted with voice_config_changed.
    await fillShoelaceInput(adminPage, '[data-voice-api-key-input]', 'test-openai-placeholder');
    await adminPage.locator('[data-action="save-voice-config"]').click();
    await expect(adminPage.locator('[data-confirm-save-dialog]')).toHaveAttribute('open', '');
    await expect(adminPage.locator('[data-confirm-save-dialog]')).toContainText(
      'People can reconnect with the microphone.'
    );
    await adminPage.locator('[data-action="confirm-save-config"]').click();
    await expect(adminPage.locator('[data-active-voice-summary]')).toContainText('OpenAI Realtime');

    // Tab 2 receives single actionable message, retains accepted receipt & reply card, mic stays off.
    await expect(voicePage.locator('.error-banner')).toHaveCount(1);
    await expect(voicePage.locator('.error-banner')).toContainText(
      'Voice settings changed. Select the microphone to reconnect.'
    );
    await expect(voicePage.locator('[data-connection="disconnected"]')).toBeVisible();
    await expect(voicePage.locator('[data-state="mic_off"]')).toBeVisible();
    await expect(voicePage.locator('[data-dispatch-message-id="msg-e2e-1"]')).toBeVisible();
    await expect(voicePage.locator('[data-reply-card="reply-e2e-1"]')).toBeVisible();
    await captureVisual(voicePage, '04-voice-config-changed-reconnect-desktop.png');

    // Step 6 BEFORE Step 5 (§9.2 binding sequence): First explicit mic click opens fresh session with NO stale session_id.
    await micBtn.click();
    await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
    await expect(voicePage.locator('.error-banner')).toHaveCount(0);
    expect(hub.hellos).toHaveLength(2);
    expect(hub.hellos[1]).not.toHaveProperty('session_id');
    expect(hub.activeSockets.size).toBe(1);
    // Stop capture so Tab 2 remains connected & idle.
    await micBtn.click();

    // Step 5: Reload Tab 1 -> OpenAI persisted, key input empty, save voice-only change -> same socket survives!
    await adminPage.reload({ waitUntil: 'domcontentloaded' });
    await expect(adminPage.locator('[data-active-voice-summary]')).toContainText('OpenAI Realtime');
    await expect(adminPage.locator('[data-credential-source-badge]')).toContainText(
      'Hub system secret'
    );
    const keyValAfterReload = await adminPage
      .locator('[data-voice-api-key-input]')
      .evaluate((el) => (el as HTMLElement & { value: string }).value);
    expect(keyValAfterReload).toBe('');

    const socketBeforeVoiceSave = Array.from(hub.activeSockets)[0];
    await selectShoelaceOption(adminPage, '[data-voice-default-select]', 'coral');
    await adminPage.locator('[data-action="save-voice-config"]').click();
    // Voice-only save MUST NOT open eviction dialog and MUST explain next_session effect.
    await expect(adminPage.locator('[data-confirm-save-dialog]')).not.toHaveAttribute('open', '');
    await expect(adminPage.locator('sl-alert[variant="success"]')).toContainText(
      'next voice session'
    );
    // Assert the EXACT same connected socket in Tab 2 survived with NO new hello!
    expect(hub.activeSockets.size).toBe(1);
    expect(Array.from(hub.activeSockets)[0]).toBe(socketBeforeVoiceSave);
    expect(hub.hellos).toHaveLength(2);
    await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();

    // Profile check: OpenAI Realtime active, pick alloy, verify voiceTurnDetection survives.
    const profilePage = await context.newPage();
    await profilePage.goto('/profile/voice', { waitUntil: 'domcontentloaded' });
    await expect(profilePage.locator('[data-effective-voice-summary]')).toContainText(
      'OpenAI Realtime'
    );
    await selectShoelaceOption(profilePage, 'sl-select[label="Preferred preset voice"]', 'alloy');
    await profilePage.locator('sl-button', { hasText: 'Save preferences' }).click();
    await expect(profilePage.locator('sl-alert[variant="success"]')).toBeVisible();
    expect(hub.prefs.voicePresets.openai).toBe('alloy');
    expect(hub.prefs.voiceTurnDetection).toBe('auto');
    await captureVisual(profilePage, '10-profile-voice-before-switchback-desktop.png');

    // CAS 409 conflict & Reload settings recovery in Tab 1.
    hub.nextPutError = {
      status: 409,
      body: { error: 'revision_conflict', message: 'Settings changed by another admin.' },
    };
    await selectShoelaceOption(adminPage, '[data-voice-default-select]', 'sage');
    await adminPage.locator('[data-action="save-voice-config"]').click();
    await expect(adminPage.locator('[data-action="reload-voice-settings"]')).toBeVisible();
    await adminPage.locator('[data-action="reload-voice-settings"]').click();
    await expect(adminPage.locator('[data-action="reload-voice-settings"]')).toHaveCount(0);

    // Step 7: Switch back OpenAI -> Gemini -> Tab 2 reconnects fresh on first click, Profile recovers Aoede.
    await selectShoelaceOption(adminPage, '[data-voice-provider-select]', 'gemini');
    await adminPage.locator('[data-action="save-voice-config"]').click();
    await expect(adminPage.locator('[data-confirm-save-dialog]')).toHaveAttribute('open', '');
    await adminPage.locator('[data-action="confirm-save-config"]').click();
    await expect(adminPage.locator('[data-active-voice-summary]')).toContainText('Gemini Live');

    await expect(voicePage.locator('.error-banner')).toContainText(
      'Voice settings changed. Select the microphone to reconnect.'
    );
    await micBtn.click();
    await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
    expect(hub.hellos).toHaveLength(3);
    expect(hub.hellos[2]).not.toHaveProperty('session_id');

    await profilePage.reload({ waitUntil: 'domcontentloaded' });
    await expect(profilePage.locator('[data-effective-voice-summary]')).toContainText(
      'Gemini Live'
    );
    await expect(profilePage.locator('[data-effective-voice-summary]')).toContainText('Aoede');
    await profilePage.locator('[data-effective-voice-summary]').scrollIntoViewIfNeeded();
    await captureVisual(profilePage, '11-profile-voice-after-switchback-desktop.png');

    // Narrow viewport verification at BOTH 480px and 360px:
    // - Zero bounding-box overlap between menu button and microphone button
    // - Inline toolbar explanation collapsed visually while full accessible notice stays intact
    // - Both menu and microphone targets remain operable
    const verifyNarrowVoiceLayout = async (
      width: number,
      screenshotName?: string
    ): Promise<void> => {
      await voicePage.setViewportSize({ width, height: 800 });
      hub.evictAll();
      await expect(voicePage.locator('.error-banner')).toHaveCount(1);
      await expect(voicePage.locator('.error-banner')).toContainText(
        'Voice settings changed. Select the microphone to reconnect.'
      );
      await expect(voicePage.locator('[data-mic-off-notice]')).toHaveCount(0);

      // Inline toolbar explanation collapses visually on narrow screens while keeping accessible text.
      const turnLabel = voicePage.locator('scion-voice-mic-button [data-voice-turn-label]').first();
      if ((await turnLabel.count()) > 0) {
        const labelBox = await turnLabel.boundingBox();
        expect(labelBox).not.toBeNull();
        expect(labelBox!.width).toBeLessThanOrEqual(2);
        expect(labelBox!.height).toBeLessThanOrEqual(2);
        expect((await turnLabel.textContent())?.trim().length ?? 0).toBeGreaterThan(0);
      }

      const menuBtn = voicePage.locator('scion-header button.mobile-menu-btn').first();
      await expect(menuBtn).toBeVisible();
      await expect(micBtn).toBeVisible();

      const menuBox = await menuBtn.boundingBox();
      const micBox = await micBtn.boundingBox();
      expect(menuBox).not.toBeNull();
      expect(micBox).not.toBeNull();
      // Strictly separate horizontal targets: zero bounding-box overlap.
      expect(menuBox!.x + menuBox!.width).toBeLessThanOrEqual(micBox!.x);

      if (screenshotName) {
        await captureVisual(voicePage, screenshotName);
      }

      // Assert WCAG AA contrast (>= 4.5:1) on the reconnect notice in light theme.
      const lightContrast = await measureElementContrast(voicePage, '.error-banner');
      test.info().annotations.push({
        type: `light-reconnect-contrast-${width}px`,
        description: `${lightContrast.ratio}:1 (${lightContrast.foreground} on ${lightContrast.effectiveBackground})`,
      });
      expect(
        lightContrast.ratio,
        `light theme reconnect notice contrast (${lightContrast.foreground} on ${lightContrast.effectiveBackground})`
      ).toBeGreaterThanOrEqual(4.5);

      // Verify both menu button and microphone button are clickable.
      await menuBtn.click();
      await voicePage.keyboard.press('Escape');
      await micBtn.click();
      await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
    };

    await verifyNarrowVoiceLayout(480, '06-voice-config-changed-reconnect-narrow.png');
    await verifyNarrowVoiceLayout(360, '07-voice-config-changed-reconnect-360px.png');

    // Dark-theme narrow Voice (480px, evicted with config-changed notice):
    // always assert WCAG AA contrast (>= 4.5:1) in dark theme as well.
    await voicePage.setViewportSize({ width: 480, height: 800 });
    await voicePage.locator('scion-header button.user-trigger[aria-label="Account menu"]').click();
    const voiceThemeToggle = voicePage.locator(
      'scion-header button.theme-switch-row[role="menuitemcheckbox"][aria-label="Theme, toggle dark mode"]'
    );
    await voiceThemeToggle.click();
    await expect(voiceThemeToggle).toHaveAttribute('aria-checked', 'true');
    await voicePage.keyboard.press('Escape');
    hub.evictAll();
    await expect(voicePage.locator('.error-banner')).toContainText(
      'Voice settings changed. Select the microphone to reconnect.'
    );
    const darkContrast = await measureElementContrast(voicePage, '.error-banner');
    test.info().annotations.push({
      type: 'dark-reconnect-contrast-480px',
      description: `${darkContrast.ratio}:1 (${darkContrast.foreground} on ${darkContrast.effectiveBackground})`,
    });
    expect(
      darkContrast.ratio,
      `dark theme reconnect notice contrast (${darkContrast.foreground} on ${darkContrast.effectiveBackground})`
    ).toBeGreaterThanOrEqual(4.5);
    await captureVisual(voicePage, '09-voice-config-changed-dark-narrow.png');

    // Additional narrow + dark-theme Admin visual captures when CAPTURE_VISUAL_DIR is set.
    if (CAPTURE_DIR) {
      await adminPage.setViewportSize({ width: 480, height: 800 });
      await selectShoelaceOption(adminPage, '[data-voice-provider-select]', 'openai');
      await expect(adminPage.locator('[data-voice-default-select] sl-option')).toHaveCount(11);
      await captureVisual(adminPage, '05-admin-voice-openai-draft-narrow.png');

      // Dark-theme desktop Admin Voice (OpenAI)
      await adminPage.setViewportSize({ width: 1280, height: 800 });
      await adminPage
        .locator('scion-header button.user-trigger[aria-label="Account menu"]')
        .click();
      const adminThemeToggle = adminPage.locator(
        'scion-header button.theme-switch-row[role="menuitemcheckbox"][aria-label="Theme, toggle dark mode"]'
      );
      await adminThemeToggle.click();
      await expect(adminThemeToggle).toHaveAttribute('aria-checked', 'true');
      await adminPage.keyboard.press('Escape');
      await adminPage.locator('[data-active-voice-summary]').scrollIntoViewIfNeeded();
      await captureVisual(adminPage, '08-admin-voice-openai-dark-desktop.png');
    }
  });

  test('new browser against legacy Hub (provider_error + 1001) shows neutral disconnect copy and reconnects fresh', async ({
    context,
  }) => {
    const hub = await installMockHub(context);
    hub.evictionMode = 'legacy_provider_error';

    const voicePage = await context.newPage();
    await voicePage.goto('/voice', { waitUntil: 'domcontentloaded' });
    const micBtn = voicePage.locator('scion-voice-mic-button button.voice-mic-btn').first();
    await micBtn.click();
    await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
    await micBtn.click();

    hub.evictAll();
    await expect(voicePage.locator('.error-banner')).toHaveCount(1);
    await expect(voicePage.locator('.error-banner')).toContainText(
      'Voice session disconnected. Select the microphone to reconnect.'
    );
    await expect(voicePage.locator('.error-banner')).not.toContainText('Voice settings changed');

    await micBtn.click();
    await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
    expect(hub.hellos).toHaveLength(2);
    expect(hub.hellos[1]).not.toHaveProperty('session_id');
  });

  for (const viewport of [
    { name: 'desktop', width: 1280, height: 800 },
    { name: 'narrow', width: 390, height: 800 },
  ]) {
    test(`single mic control: tap stops, Escape discards, no second commit (${viewport.name})`, async ({
      context,
    }) => {
      const hub = await installMockHub(context);
      const voicePage = await context.newPage();
      await voicePage.setViewportSize({ width: viewport.width, height: viewport.height });
      await voicePage.goto('/voice', { waitUntil: 'domcontentloaded' });
      const micBtn = voicePage.locator('scion-voice-mic-button button.voice-mic-btn').first();
      const toolbarButtons = voicePage.locator('scion-voice-mic-button button');
      const pill = voicePage.locator('.state-pill');
      await expect(micBtn).toBeVisible();

      // Tap between turns: waiting for speech, one control, honest label, clean stop.
      await micBtn.click();
      await expect(voicePage.locator('[data-connection="connected"]')).toBeVisible();
      await expect(micBtn).toHaveAttribute('aria-pressed', 'true');
      await expect(toolbarButtons).toHaveCount(1);
      await expect(voicePage.locator('scion-voice-mic-button [data-voice-finish]')).toHaveCount(0);
      await expect(voicePage.locator('scion-voice-mic-button [data-voice-cancel]')).toHaveCount(0);
      await expect(micBtn).toHaveAttribute('aria-label', /Escape/);
      await expect(voicePage.getByText('On device')).toHaveCount(0);
      await expect(pill).toHaveText(/Mic on/);
      await expect(voicePage.locator('scion-voice-mic-button .voice-status-dot')).toHaveAttribute(
        'data-dot-state',
        /waiting|capturing/
      );
      await captureVisual(voicePage, `12-single-mic-listening-${viewport.name}.png`);
      const before = hub.inputEnds.length;
      await micBtn.click();
      await expect(micBtn).toHaveAttribute('aria-pressed', 'false');
      await expect(pill).toContainText('Mic off');
      await captureVisual(voicePage, `13-single-mic-off-${viewport.name}.png`);
      // Tapping can only commit audio that was actually spoken; never more than one end.
      expect(hub.inputEnds.length - before).toBeLessThanOrEqual(1);

      // Escape discards: no commit end is ever sent for the interrupted turn.
      await micBtn.click();
      await expect(micBtn).toHaveAttribute('aria-pressed', 'true');
      const beforeEscape = hub.inputEnds.filter((e) => e.disposition === 'commit').length;
      await micBtn.press('Escape');
      await expect(micBtn).toHaveAttribute('aria-pressed', 'false');
      expect(hub.inputEnds.filter((e) => e.disposition === 'commit').length).toBe(beforeEscape);

      // Double tap (tap racing the stop it just caused) leaves the mic off, never re-arms.
      await micBtn.click();
      await expect(micBtn).toHaveAttribute('aria-pressed', 'true');
      await micBtn.dblclick();
      await expect(voicePage.locator('.error-banner')).toHaveCount(0);
    });

    test(`toolbar dot: waiting vs speech, two turns with delayed first reply, off, disconnect (${viewport.name})`, async ({
      context,
    }) => {
      await installMockHub(context);
      const voicePage = await context.newPage();
      await voicePage.setViewportSize({ width: viewport.width, height: viewport.height });
      await voicePage.goto('/voice', { waitUntil: 'domcontentloaded' });
      const micBtn = voicePage.locator('scion-voice-mic-button button.voice-mic-btn').first();
      const dot = voicePage.locator('scion-voice-mic-button .voice-status-dot');
      await expect(micBtn).toBeVisible();

      // Controller phases are simulated by publishing chrome snapshots (no real speech).
      const publish = async (detail: Record<string, unknown>): Promise<void> => {
        await voicePage.evaluate((d) => {
          window.dispatchEvent(new CustomEvent('scion:voice-state-changed', { detail: d }));
        }, detail);
      };
      const base = {
        connectionState: 'connected',
        localListening: false,
        pendingReplyCount: 0,
        playbackActive: false,
        errorMessage: null,
      };
      const waiting = (pendingTurns: number) => ({
        ...base,
        micState: 'on_device',
        turnPhase: 'listening',
        pendingTurns,
      });
      const speech = (pendingTurns: number) => ({
        ...base,
        micState: 'sending',
        turnPhase: 'hearing',
        pendingTurns,
      });
      const style = (prop: string): Promise<string> =>
        dot.evaluate((el, p) => getComputedStyle(el).getPropertyValue(p), prop);
      const expectWaiting = async (): Promise<void> => {
        await expect(dot).toHaveAttribute('data-dot-state', 'waiting');
        // Hollow ring: transparent fill, visible border (non-color cue).
        expect(await style('background-color')).toBe('rgba(0, 0, 0, 0)');
        expect(parseFloat(await style('border-top-width'))).toBeGreaterThan(0);
        await expect(micBtn).toHaveAttribute('aria-label', /listening for speech/);
        await expect(micBtn).toHaveAttribute('title', /listening for speech/);
        await expect(
          voicePage.locator('scion-voice-mic-button [data-voice-turn-label]')
        ).toHaveCount(0);
      };
      const expectSpeech = async (): Promise<void> => {
        await expect(dot).toHaveAttribute('data-dot-state', 'capturing');
        // Solid filled dot, no ring border.
        expect(await style('background-color')).not.toBe('rgba(0, 0, 0, 0)');
        expect(parseFloat(await style('border-top-width'))).toBe(0);
        await expect(micBtn).toHaveAttribute('aria-label', /hearing speech/);
        await expect(
          voicePage.locator('scion-voice-mic-button [data-voice-turn-label]')
        ).toHaveCount(0);
      };

      await publish(waiting(0));
      await expectWaiting();
      await captureVisual(voicePage, `20-dot-waiting-${viewport.name}.png`);

      // Turn 1: speech, then back to orange while the first reply is still pending.
      await publish(speech(0));
      await expectSpeech();
      await captureVisual(voicePage, `21-dot-speech-${viewport.name}.png`);
      await publish(waiting(1));
      await expectWaiting();
      await captureVisual(voicePage, `22-dot-waiting-reply-pending-${viewport.name}.png`);

      // Turn 2 starts before the delayed first reply arrives.
      await publish(speech(1));
      await expectSpeech();
      await publish(waiting(2));
      await expectWaiting();
      await publish(waiting(1));
      await expectWaiting();
      await publish(waiting(0));
      await expectWaiting();

      // Reduced motion: no pulse animation on the speech dot.
      await voicePage.emulateMedia({ reducedMotion: 'reduce' });
      await publish(speech(0));
      await expectSpeech();
      expect(await style('animation-name')).toBe('none');
      await voicePage.emulateMedia({ reducedMotion: 'no-preference' });
      expect(await style('animation-name')).not.toBe('none');

      // Mic off, still connected.
      await publish({ ...base, micState: 'mic_off', turnPhase: 'idle', pendingTurns: 0 });
      await expect(dot).toHaveAttribute('data-dot-state', 'connected');
      await expect(micBtn).toHaveAttribute('aria-pressed', 'false');
      await captureVisual(voicePage, `23-dot-off-${viewport.name}.png`);

      // Disconnect.
      await publish({
        ...base,
        connectionState: 'disconnected',
        micState: 'mic_off',
        turnPhase: 'idle',
        pendingTurns: 0,
      });
      await expect(dot).toHaveAttribute('data-dot-state', 'disconnected');
      await expect(micBtn).toHaveAttribute('aria-label', /Disconnected/);
      await captureVisual(voicePage, `24-dot-disconnected-${viewport.name}.png`);
    });
  }
});

for (const viewport of [
  { name: 'desktop', width: 1280, height: 800 },
  { name: 'narrow', width: 390, height: 800 },
]) {
  test.describe(`Voice idle_timeout presentation (${viewport.name})`, () => {
    const IDLE_COPY = 'Voice session timed out while idle. Select the microphone to reconnect.';

    async function openConnected(context: BrowserContext) {
      const hub = await installMockHub(context);
      const page = await context.newPage();
      await page.setViewportSize({ width: viewport.width, height: viewport.height });
      await page.goto('/voice', { waitUntil: 'domcontentloaded' });
      const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
      await micBtn.click();
      await expect(page.locator('[data-connection="connected"]')).toBeVisible();
      await micBtn.click();
      return { hub, page, micBtn };
    }

    test('ordinary idle_timeout is neutral, shows guidance once, and reconnects', async ({
      context,
    }) => {
      const { hub, page, micBtn } = await openConnected(context);
      hub.idleCloseAll();
      await expect(page.locator('[data-mic-off-notice]')).toHaveCount(1);
      await expect(page.locator('[data-mic-off-notice]')).toHaveText(IDLE_COPY);
      await expect(page.locator('.error-banner')).toHaveCount(0);
      await expect(page.locator('[role="alert"]')).toHaveCount(0);
      await captureVisual(page, `idle-timeout-neutral-${viewport.name}.png`);

      await micBtn.click();
      await expect(page.locator('[data-connection="connected"]')).toBeVisible();
      await expect(page.locator('[data-mic-off-notice]')).toHaveCount(0);
      expect(hub.hellos).toHaveLength(2);
    });

    test('an error before the close stays visible', async ({ context }) => {
      const { hub, page } = await openConnected(context);
      hub.idleCloseAll({ errorFirst: true });
      await expect(page.locator('.error-banner')).toHaveCount(1);
      await expect(page.locator('.error-banner')).not.toContainText('timed out while idle');
      await captureVisual(page, `idle-timeout-error-then-close-${viewport.name}.png`);
    });

    test('an interrupted in-flight turn keeps its warning', async ({ context }) => {
      const { hub, page } = await openConnected(context);
      hub.idleCloseAll({ reason: 'idle_timeout_in_flight_turn' });
      await expect(page.locator('.error-banner')).toHaveCount(1);
      await expect(page.locator('.error-banner')).toContainText('Check the receipt');
      await captureVisual(page, `idle-timeout-in-flight-${viewport.name}.png`);
    });
  });
}
