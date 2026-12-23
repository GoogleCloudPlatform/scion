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
 * Offline Chromium proof for ptone/scion#12639: the toolbar microphone is
 * grayed and explained when the Hub confirms no voice provider is configured,
 * and stays distinct from loading, network, policy and credential states.
 *
 * Strictly offline: every Hub route and the voice WebSocket are mocked; no
 * credentials, no provider calls. The fake media device is never opened because
 * getUserMedia is counted (and must stay at zero) on the grayed control.
 */

import { mkdirSync } from 'node:fs';
import { join } from 'node:path';

import { expect, test, type BrowserContext, type Page } from '@playwright/test';

const CAPTURE_DIR = process.env.CAPTURE_VISUAL_DIR || '';
const NO_PROVIDER_TEXT = 'No voice provider is configured.';

type CatalogMode =
  | 'unconfigured'
  | 'configured'
  | 'network'
  | 'denied'
  | 'server_error'
  | 'missing_credentials'
  | 'hang';

interface Hub {
  mode: CatalogMode;
  catalogCalls: number;
  socketOpens: number;
}

async function capture(page: Page, name: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: join(CAPTURE_DIR, name) });
}

async function installHub(context: BrowserContext, initial: CatalogMode): Promise<Hub> {
  const hub: Hub = { mode: initial, catalogCalls: 0, socketOpens: 0 };

  await context.addInitScript(() => {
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
    const w = window as unknown as { __gum: number };
    w.__gum = 0;
    const md = navigator.mediaDevices;
    if (md?.getUserMedia) {
      const real = md.getUserMedia.bind(md);
      md.getUserMedia = (c?: MediaStreamConstraints) => {
        w.__gum++;
        return real(c);
      };
    }
  });

  await context.routeWebSocket('**/api/v1/voice/ws', () => {
    hub.socketOpens++;
  });

  await context.route('**/api/**', (route) => route.fulfill({ json: {} }));
  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-1',
        email: 'user@example.test',
        displayName: 'Example User',
        role: 'member',
        preferences: { voiceMode: 'toggle_talk' },
      },
    })
  );
  await context.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );
  await context.route('**/api/v1/experiments', (route) =>
    route.fulfill({ json: { experiments: { 'hub.voice_mode': true } } })
  );
  await context.route('**/api/v1/voice/voices', async (route) => {
    hub.catalogCalls++;
    switch (hub.mode) {
      case 'unconfigured':
        // Mirrors the Hub: provider "" with a sanitized "unavailable" catalog.
        return route.fulfill({
          json: { provider: '', model: '', status: 'unavailable', voices: [] },
        });
      case 'configured':
        return route.fulfill({
          json: { provider: 'gemini', model: 'm', status: 'ready', voices: [] },
        });
      case 'missing_credentials':
        return route.fulfill({
          json: { provider: 'openai', model: 'm', status: 'unavailable', voices: [] },
        });
      case 'denied':
        return route.fulfill({ status: 403, json: { error: { code: 'forbidden' } } });
      case 'server_error':
        return route.fulfill({ status: 503, json: { error: { code: 'unavailable' } } });
      case 'network':
        return route.abort('failed');
      case 'hang':
        return new Promise<void>(() => undefined);
    }
  });
  return hub;
}

async function open(context: BrowserContext, hub: Hub): Promise<Page> {
  const page = await context.newPage();
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-voice-mic-button button.voice-mic-btn').first()).toBeVisible();
  await expect.poll(() => hub.catalogCalls).toBeGreaterThan(0);
  return page;
}

const gum = (page: Page) => page.evaluate(() => (window as unknown as { __gum: number }).__gum);

function suite(label: string, viewport: { width: number; height: number }, touch: boolean): void {
  test.describe(label, () => {
    test.use({ viewport, hasTouch: touch, isMobile: touch });

    test('confirmed no provider: grayed, explained, inert, restored on refresh', async ({
      context,
    }) => {
      const hub = await installHub(context, 'unconfigured');
      const page = await open(context, hub);
      const host = page.locator('scion-voice-mic-button').first();
      const mic = host.locator('button.voice-mic-btn');
      const tip = host.locator('[role="tooltip"]');

      await expect(mic).toHaveAttribute('data-no-provider', 'true');
      await expect(mic).toHaveAttribute('aria-disabled', 'true');
      await expect(host.locator('.voice-status-dot')).toHaveCount(0);
      await expect(host.locator('.voice-mic-glyph')).toHaveCount(0);
      await expect(host.locator('[data-voice-turn-label]')).toHaveCount(0);
      await expect(mic).toHaveAccessibleDescription(NO_PROVIDER_TEXT);
      await expect(tip).toBeHidden();
      await capture(page, `${label}-01-grayed.png`);

      if (touch) {
        await mic.tap({ force: true });
        await expect(tip).toBeVisible();
        await expect(tip).toHaveText(NO_PROVIDER_TEXT);
        await capture(page, `${label}-02-touch-explanation.png`);
        await page.locator('body').tap({ position: { x: 4, y: viewport.height - 4 } });
        await expect(tip).toBeHidden();
      } else {
        await mic.hover();
        await expect(tip).toBeVisible();
        await expect(tip).toHaveText(NO_PROVIDER_TEXT);
        await capture(page, `${label}-02-hover-explanation.png`);
        await page.mouse.move(2, viewport.height - 2);
        await expect(tip).toBeHidden();
        await mic.focus();
        await expect(tip).toBeVisible();
        await capture(page, `${label}-03-focus-explanation.png`);
        await mic.blur();
        await expect(tip).toBeHidden();
      }

      // Keyboard focus reaches the control and shows the explanation.
      await mic.focus();
      await expect(tip).toHaveText(NO_PROVIDER_TEXT);

      // Activation: Enter, Space, click: no prompt/capture, no socket.
      await mic.press('Enter');
      await mic.press('Space');
      await mic.dispatchEvent('click');
      if (!touch) await mic.click({ force: true });
      await page.waitForTimeout(300);
      expect(await gum(page)).toBe(0);
      expect(hub.socketOpens).toBe(0);

      // Configuration refresh restores the normal controls without opening the mic.
      hub.mode = 'configured';
      await page.evaluate(() =>
        window.dispatchEvent(new CustomEvent('scion:voice-provider-refresh'))
      );
      await expect(mic).not.toHaveAttribute('data-no-provider', 'true');
      await expect(host.locator('.voice-status-dot')).toHaveCount(1);
      await expect(tip).toHaveCount(0);
      expect(await gum(page)).toBe(0);
      expect(hub.socketOpens).toBe(0);
      await capture(page, `${label}-04-restored.png`);
    });

    for (const mode of [
      'network',
      'denied',
      'server_error',
      'missing_credentials',
      'hang',
    ] as const) {
      test(`${mode} stays distinct from confirmed no provider`, async ({ context }) => {
        const hub = await installHub(context, mode);
        const page = await open(context, hub);
        const host = page.locator('scion-voice-mic-button').first();
        const mic = host.locator('button.voice-mic-btn');
        await page.waitForTimeout(300);
        await expect(mic).not.toHaveAttribute('data-no-provider', 'true');
        await expect(host.locator('[role="tooltip"]')).toHaveCount(0);
        await expect(host.locator('.voice-status-dot')).toHaveCount(1);
        await expect(mic).toHaveAttribute('aria-label', /Voice microphone off/);
        await capture(page, `${label}-state-${mode}.png`);
      });
    }
  });
}

suite('desktop', { width: 1280, height: 800 }, false);
suite('narrow', { width: 390, height: 800 }, true);
