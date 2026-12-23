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
 * Offline Playwright E2E acceptance suite for Voice Mode Copy diagnostics UI
 * (ptone/scion#12589, Slice 2).
 *
 * Strictly offline: every Hub HTTP route and /api/v1/voice/ws WebSocket is
 * mocked locally with zero paid provider calls and zero real credentials.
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

const DEVICE_LABEL_SENTINEL = 'SENTINEL_DEVICE_LABEL_USB_MIC_995';
const REPLY_BODY_SENTINEL = 'SENTINEL_REPLY_BODY_994';
const SESSION_ID_SENTINEL = 'SENTINEL_SESSION_ID_999';

type WsScriptMode = 'ready' | 'fail_1008' | 'fail_4401' | 'early_1006';

interface MockDiagHub {
  nextMode: WsScriptMode;
  nextRef: string;
  hellos: Array<Record<string, unknown>>;
  wsCount: number;
  activeSockets: Set<WebSocketRoute>;
}

async function captureVisual(page: Page, filename: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: join(CAPTURE_DIR, filename) });
}

async function installMockDiagHub(context: BrowserContext): Promise<MockDiagHub> {
  const state: MockDiagHub = {
    nextMode: 'ready',
    nextRef: 'vref-0123456789abcdefghjkmnpqrs',
    hellos: [],
    wsCount: 0,
    activeSockets: new Set<WebSocketRoute>(),
  };

  await context.addInitScript((deviceLabel: string) => {
    const win = window as unknown as {
      __gumCalls: number;
      __clipboardMode: 'ok' | 'reject';
      __copiedTexts: string[];
    };
    win.__gumCalls = 0;
    win.__clipboardMode = 'ok';
    win.__copiedTexts = [];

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

    // Wrap getUserMedia to count mic activations and attach sentinel deviceLabel.
    const origGetUserMedia = navigator.mediaDevices?.getUserMedia?.bind(navigator.mediaDevices);
    if (navigator.mediaDevices && origGetUserMedia) {
      navigator.mediaDevices.getUserMedia = async (
        constraints?: MediaStreamConstraints
      ): Promise<MediaStream> => {
        win.__gumCalls += 1;
        const stream = await origGetUserMedia(constraints);
        for (const track of stream.getAudioTracks()) {
          try {
            Object.defineProperty(track, 'label', {
              value: deviceLabel,
              configurable: true,
            });
          } catch {
            // Ignore if track.label is non-configurable in this browser build.
          }
        }
        return stream;
      };
    }

    // Controllable clipboard writeText for deterministic success + rejection tests.
    Object.defineProperty(navigator, 'clipboard', {
      value: {
        writeText: (text: string): Promise<void> => {
          if (win.__clipboardMode === 'reject') {
            return Promise.reject(new Error('Clipboard access denied'));
          }
          win.__copiedTexts.push(text);
          return Promise.resolve();
        },
      },
      configurable: true,
    });
  }, DEVICE_LABEL_SENTINEL);

  await context.routeWebSocket('**/api/v1/voice/ws', (ws) => {
    state.wsCount += 1;
    state.activeSockets.add(ws);
    const mode = state.nextMode;
    const ref = state.nextRef;

    ws.onClose(() => {
      state.activeSockets.delete(ws);
    });

    if (mode === 'early_1006') {
      // Simulate immediate early disconnect before session.ready.
      ws.onMessage(() => {
        void ws.close({ code: 1006, reason: '' });
      });
      return;
    }

    ws.onMessage((raw) => {
      if (typeof raw !== 'string') return;
      const parsed = JSON.parse(raw) as Record<string, unknown>;
      if (parsed.type !== 'session.hello') return;
      state.hellos.push(parsed);

      if (mode === 'fail_1008') {
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.error',
            code: 'provider_error',
            message: 'voice provider is not configured',
            recoverable: false,
            support_ref: ref,
            close_reason: 'provider_unavailable',
          })
        );
        void ws.close({ code: 1008, reason: 'provider_error' });
        return;
      }

      if (mode === 'fail_4401') {
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.error',
            code: 'unauthorized',
            message: 'session revoked',
            recoverable: false,
            support_ref: ref,
            close_reason: 'unauthorized',
          })
        );
        void ws.close({ code: 4401, reason: 'unauthorized' });
        return;
      }

      const caps = Array.isArray(parsed.capabilities) ? parsed.capabilities : [];
      ws.send(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: SESSION_ID_SENTINEL,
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
          auto_turns: caps.includes('auto_turns'),
          offer_status_v1: caps.includes('offer_status_v1'),
          play_retry_v1: caps.includes('play_retry_v1'),
          ...(caps.includes('diag_v1') ? { diag_v1: true, support_ref: ref } : {}),
        })
      );
    });
  });

  await context.route('**/api/**', (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    if (path.endsWith('/delegate/replies')) {
      return route.fulfill({ json: { replies: [] } });
    }
    if (path.endsWith('/delegate/interactions')) {
      return route.fulfill({ json: { dispatches: [], completedReplies: [] } });
    }
    if (path.endsWith('/voice/voices')) {
      return route.fulfill({ json: { provider: 'gemini', voices: [] } });
    }
    if (path.endsWith('/system/status')) {
      return route.fulfill({ json: { complete: true } });
    }
    if (path.endsWith('/auth/admin-status')) {
      return route.fulfill({ json: { isAdmin: false, isSuperAdmin: false, permissions: [] } });
    }
    if (path.endsWith('/experiments')) {
      return route.fulfill({
        json: {
          experiments: {
            'hub.voice_mode': true,
            'hub.voice_auto_turn_detection': true,
          },
        },
      });
    }
    return route.fulfill({ json: {} });
  });

  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-diag-1',
        email: 'diag@example.test',
        displayName: 'Diag User',
        role: 'member',
        preferences: {
          voiceMode: 'toggle_talk',
          voiceTurnDetection: 'manual',
        },
      },
    })
  );

  return state;
}

async function getGumCalls(page: Page): Promise<number> {
  return page.evaluate(() => (window as unknown as { __gumCalls: number }).__gumCalls);
}

async function getCopiedTexts(page: Page): Promise<string[]> {
  return page.evaluate(() => (window as unknown as { __copiedTexts: string[] }).__copiedTexts);
}

async function triggerMicToggle(page: Page): Promise<void> {
  const micButton = page.locator('scion-voice-mic-button button').first();
  await expect(micButton).toBeVisible();
  await micButton.click();
}

test.describe('Voice Mode Copy diagnostics UX (ptone/scion#12589)', () => {
  test('desktop: fresh keyboard copy, connected diag_v1 + sentinel check, failed 1008 + reconnect preservation, early 1006, clipboard fallback, and account clear', async ({
    context,
  }) => {
    const hub = await installMockDiagHub(context);
    const page = await context.newPage();
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('scion-page-voice')).toBeVisible();

    const copyBtn = page.locator('scion-page-voice [data-copy-diagnostics]');
    const disclosure = page.locator('scion-page-voice [data-diag-disclosure]');
    const announcer = page.locator('scion-page-voice [data-diag-announcer]');

    // 1. Fresh load: keyboard focus + Enter on Copy diagnostics, zero mic/WS calls
    await expect(copyBtn).toBeVisible();
    await expect(disclosure).not.toHaveAttribute('open', '');
    await copyBtn.focus();
    await page.keyboard.press('Enter');
    await expect(copyBtn).toContainText('Copied');
    await expect(announcer).toHaveText('Copied diagnostics (no voice connection yet).');
    expect(await getGumCalls(page)).toBe(0);
    expect(hub.wsCount).toBe(0);
    const freshCopied = await getCopiedTexts(page);
    expect(freshCopied[0]).toContain('Scion Voice Diagnostics (v1)');
    expect(freshCopied[0]).toContain('Ref: none');

    // 2. Failed 1008 attempt -> one scoped warning per failed attempt (26-char Hub ref)
    const failedRef = 'vref-4f7h1008567890abcdefghjkmn';
    const readyRef = 'vref-9g8d9012345678abcdefghjkmn';
    hub.nextMode = 'fail_1008';
    hub.nextRef = failedRef;
    await triggerMicToggle(page);
    const failedWarning = page.locator('scion-page-voice [data-diag-failed-warning]');
    await expect(failedWarning).toHaveCount(1);
    await expect(failedWarning).toContainText('provider_unavailable');
    await expect(failedWarning).toContainText(failedRef);

    // 3. Reconnect with diag_v1 negotiated -> lastFailedAttempt preserved alongside new healthy session
    hub.nextMode = 'ready';
    hub.nextRef = readyRef;
    await triggerMicToggle(page);
    await expect(page.locator('scion-page-voice .conn-pill')).toHaveText('Connected');

    // Still exactly one scoped warning for the failed attempt
    await expect(failedWarning).toHaveCount(1);

    // Deliver a reply card with sentinel body so we can verify sentinel-free copy
    const activeWs = Array.from(hub.activeSockets)[0];
    expect(activeWs).toBeDefined();
    activeWs.send(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-sentinel-1',
        sender: 'build-agent',
        project: 'alpha',
        summary: REPLY_BODY_SENTINEL,
        arrival_seq: 1,
        playback_state: 'speech_failed',
        speech_failed_reason: 'transcript_partial',
      })
    );

    // Expand Diagnostics details and verify 26-char vref-, provider, and Last failed attempt row
    await disclosure.locator('summary').click();
    await expect(disclosure).toHaveAttribute('open', '');
    await expect(page.locator('scion-page-voice [data-diag-ref]')).toContainText(readyRef);
    await expect(page.locator('scion-page-voice [data-diag-last-failed]')).toContainText(failedRef);
    await captureVisual(page, '01-desktop-connected-details.png');

    await copyBtn.click();
    await expect(announcer).toHaveText(
      'Diagnostics copied (includes current session and last failed attempt).'
    );
    const copiedAll = await getCopiedTexts(page);
    const reconnectText = copiedAll[copiedAll.length - 1];
    expect(reconnectText).toContain(`Ref: ${readyRef}`);
    expect(reconnectText).toMatch(/Build: [0-9a-f]{8}(-dirty)? \| Provider: gemini/);
    expect(reconnectText).toContain(`Last failed attempt: Ref=${failedRef}`);
    expect(reconnectText).toContain('Speech failed: transcript_partial');
    expect(reconnectText).not.toContain(DEVICE_LABEL_SENTINEL);
    expect(reconnectText).not.toContain(REPLY_BODY_SENTINEL);
    expect(reconnectText).not.toContain(SESSION_ID_SENTINEL);

    // Verify window.__scionVoiceStats() strips deviceLabel and all sentinels
    const statsJson = await page.evaluate(() => {
      const fn = (window as unknown as { __scionVoiceStats?: () => unknown }).__scionVoiceStats;
      return JSON.stringify(fn ? fn() : null);
    });
    expect(statsJson).toContain(readyRef);
    expect(statsJson).not.toContain(DEVICE_LABEL_SENTINEL);
    expect(statsJson).not.toContain('deviceLabel');
    expect(statsJson).not.toContain(REPLY_BODY_SENTINEL);
    expect(statsJson).not.toContain(SESSION_ID_SENTINEL);

    // 4. Clipboard write rejection -> fallback textarea opens, receives focus, Escape returns focus
    await page.evaluate(() => {
      (window as unknown as { __clipboardMode: 'ok' | 'reject' }).__clipboardMode = 'reject';
    });
    await copyBtn.click();
    const fallbackPanel = page.locator('scion-page-voice [data-diag-fallback]');
    const fallbackTextarea = page.locator('scion-page-voice [data-diag-fallback-textarea]');
    await expect(fallbackPanel).toBeVisible();
    await expect(fallbackTextarea).toBeFocused();
    await expect(announcer).toHaveText(
      'Clipboard unavailable. Diagnostics text is selected below for manual copy.'
    );
    await captureVisual(page, '02-desktop-clipboard-fallback.png');

    await page.keyboard.press('Escape');
    await expect(fallbackPanel).toHaveCount(0);
    await expect(copyBtn).toBeFocused();

    // Restore clipboard ok mode
    await page.evaluate(() => {
      (window as unknown as { __clipboardMode: 'ok' | 'reject' }).__clipboardMode = 'ok';
    });

    // 5. Early disconnect (1006 before session.ready) -> Ref: unavailable, side: unknown, copyable
    for (const ws of Array.from(hub.activeSockets)) {
      void ws.close({ code: 1000, reason: '' });
    }
    await expect(page.locator('scion-page-voice .conn-pill')).toHaveText('Disconnected');
    hub.nextMode = 'early_1006';
    await triggerMicToggle(page);
    await expect(page.locator('scion-page-voice [data-diag-summary]')).toContainText(
      'Ref: unavailable'
    );
    await expect(page.locator('scion-page-voice [data-diag-summary]')).toContainText(
      'Side: unknown'
    );
    await copyBtn.click();
    await expect(announcer).toHaveText(
      'Diagnostics copied. No server reference was received before disconnect.'
    );
    const earlyCopied = (await getCopiedTexts(page)).at(-1) ?? '';
    expect(earlyCopied).toContain('Ref: unknown');
    expect(earlyCopied).toContain('approx_for_log_search_only');

    // 6. Account change clears diagnostics
    await page.evaluate(() => {
      window.dispatchEvent(
        new CustomEvent('scion:account-teardown', { detail: { reason: 'logout' } })
      );
    });
    await expect(failedWarning).toHaveCount(0);
    await expect(page.locator('scion-page-voice [data-diag-summary]')).toContainText(
      'Ref: none yet'
    );
  });

  test('narrow (375x812): zero horizontal overflow, Copy diagnostics >= 44px touch target, no clipping', async ({
    context,
  }) => {
    const hub = await installMockDiagHub(context);
    hub.nextMode = 'ready';
    hub.nextRef = 'vref-3n4r5w77345678abcdefghjkmn';
    const page = await context.newPage();
    await page.setViewportSize({ width: 375, height: 812 });
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('scion-page-voice')).toBeVisible();

    const copyBtn = page.locator('scion-page-voice [data-copy-diagnostics]');
    const disclosure = page.locator('scion-page-voice [data-diag-disclosure]');
    await expect(copyBtn).toBeVisible();

    // Check touch target height >= 44px
    const box = await copyBtn.boundingBox();
    expect(box).not.toBeNull();
    expect(box!.height).toBeGreaterThanOrEqual(44);

    // Expand details and verify zero horizontal overflow on narrow viewport
    await disclosure.locator('summary').click();
    await expect(disclosure).toHaveAttribute('open', '');
    await captureVisual(page, '03-narrow-375-details.png');

    const overflow = await page.evaluate(() => {
      const doc = document.documentElement;
      const host = document.querySelector('scion-page-voice') as HTMLElement | null;
      return {
        docScrollWidth: doc.scrollWidth,
        docClientWidth: doc.clientWidth,
        hostScrollWidth: host ? host.scrollWidth : 0,
        hostClientWidth: host ? host.clientWidth : 0,
      };
    });
    expect(overflow.docScrollWidth).toBeLessThanOrEqual(overflow.docClientWidth);
    expect(overflow.hostScrollWidth).toBeLessThanOrEqual(overflow.hostClientWidth);
  });
});
