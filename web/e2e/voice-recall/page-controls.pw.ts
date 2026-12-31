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
 * Voice page controls browser acceptance: Connect/Disconnect without the
 * microphone, the four-dot key matching the toolbar, and the shared Activation
 * mode preference. Offline: the Hub, preference endpoint and voice WebSocket are
 * simulated (mock-hub.ts); no credentials, provider or recordings. Set
 * CAPTURE_VISUAL_DIR to save screenshots (never committed).
 */

import { mkdirSync } from 'node:fs';
import { join } from 'node:path';

import { expect, test, type Page } from '@playwright/test';
import { installMockHub, patchSubprotocol, type MockHub } from './mock-hub.js';

const CAPTURE_DIR = process.env.CAPTURE_VISUAL_DIR || '';

async function capture(page: Page, name: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  const project = test.info().project.name;
  await page.screenshot({ path: join(CAPTURE_DIR, `${project}-${name}`) });
}

interface Opts {
  voiceMode?: string;
  provider?: string;
  patchStatus?: number;
  theme?: 'light' | 'dark';
}

interface Setup {
  hub: MockHub;
  patches: Array<Record<string, unknown>>;
}

async function setup(page: Page, opts: Opts = {}): Promise<Setup> {
  const hub = await installMockHub(page);
  const patches: Array<Record<string, unknown>> = [];
  await page.addInitScript((theme) => {
    window.localStorage.setItem('scion-theme', theme);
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
  }, opts.theme ?? 'light');
  await page.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-1',
        email: 'owner@example.test',
        displayName: 'Owner',
        role: 'admin',
        preferences: { voiceMode: opts.voiceMode ?? 'push_to_talk' },
      },
    })
  );
  await page.route('**/api/v1/voice/voices', (route) =>
    route.fulfill({
      json: { provider: opts.provider ?? 'gemini', model: 'm', status: 'ready', voices: [] },
    })
  );
  await page.route('**/api/v1/users/user-1', async (route) => {
    const req = route.request();
    if (req.method() !== 'PATCH') return route.fulfill({ json: {} });
    patches.push(JSON.parse(req.postData() ?? '{}') as Record<string, unknown>);
    const status = opts.patchStatus ?? 200;
    return route.fulfill({
      status,
      json: status === 200 ? {} : { error: { message: 'simulated failure' } },
    });
  });
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await page.locator('scion-page-voice').waitFor();
  await patchSubprotocol(page, hub);
  return { hub, patches };
}

const gum = (page: Page) => page.evaluate(() => (window as unknown as { __gum: number }).__gum);
const action = (page: Page) => page.locator('scion-page-voice [data-voice-connection-action]');
const key = (page: Page) => page.locator('scion-page-voice [data-voice-key]');
const select = (page: Page) => page.locator('scion-page-voice [data-voice-mode-select]');
const currentKey = (page: Page) =>
  key(page).locator('[data-current="true"]').getAttribute('data-dot-state');
const toolbarDot = (page: Page) =>
  page.locator('scion-voice-mic-button [data-voice-dot]').first().getAttribute('data-voice-dot');

const inputStarts = (hub: MockHub) => hub.received.filter((m) => m.type === 'input.start').length;

test.describe('voice page controls', () => {
  test('gray, green, gray with the microphone off: no permission request, no send', async ({
    page,
  }) => {
    const { hub } = await setup(page);
    await expect(action(page)).toHaveText('Connect');
    await expect(key(page).locator('li')).toHaveCount(4);
    await expect(key(page).locator('[data-current="true"]')).toHaveCount(1);
    expect(await currentKey(page)).toBe('disconnected');
    await capture(page, 'controls-01-disconnected.png');

    await action(page).click();
    await expect(action(page)).toHaveText('Disconnect');
    expect(await currentKey(page)).toBe('connected');
    await expect(page.locator('scion-page-voice [data-connection]')).toHaveText('Connected');
    expect(await toolbarDot(page)).toBe('connected');
    await capture(page, 'controls-02-connected.png');

    await action(page).click();
    await expect(action(page)).toHaveText('Connect');
    expect(await currentKey(page)).toBe('disconnected');
    expect(await toolbarDot(page)).toBe('disconnected');
    expect(await gum(page)).toBe(0);
    expect(inputStarts(hub)).toBe(0);
    await capture(page, 'controls-03-disconnected-again.png');
  });

  test('Disconnect during active capture stops the microphone and keeps the page', async ({
    page,
  }) => {
    const { hub } = await setup(page);
    await action(page).click();
    await expect(action(page)).toHaveText('Disconnect');
    await page.evaluate(
      "import('/src/client/voice-controller.ts').then((m) => m.getVoiceController().beginToggleTalk())"
    );
    await expect.poll(() => gum(page)).toBe(1);
    await expect(page.locator('scion-page-voice .state-pill')).not.toContainText('Mic off');
    expect(['waiting', 'capturing']).toContain(await currentKey(page));
    expect(await toolbarDot(page)).toBe(await currentKey(page));
    await capture(page, 'controls-04-capturing.png');

    await action(page).click();
    await expect(page.locator('scion-page-voice .state-pill')).toContainText('Mic off');
    await expect(page.locator('scion-page-voice [data-connection]')).toHaveText('Disconnected');
    await expect(action(page)).toHaveText('Connect');
    expect(await currentKey(page)).toBe('disconnected');
    expect(hub.received.filter((m) => m.type === 'input.end')).toHaveLength(0);
    expect(await gum(page)).toBe(1);
    await expect(page.locator('scion-page-voice .error-banner')).toHaveCount(0);
  });

  test('rapid Disconnect then Connect ends connected on a fresh socket', async ({ page }) => {
    const { hub } = await setup(page);
    await action(page).click();
    await expect(action(page)).toHaveText('Disconnect');
    await action(page).click();
    await expect(action(page)).toHaveText('Connect');
    await action(page).click();
    await expect(action(page)).toHaveText('Disconnect');
    expect(hub.sockets.length).toBeGreaterThanOrEqual(2);
    expect(await currentKey(page)).toBe('connected');
  });

  test('no provider: Connect is disabled and explained, no socket opens', async ({ page }) => {
    const { hub } = await setup(page, { provider: '' });
    await expect(page.locator('scion-page-voice [data-no-provider-note]')).toHaveText(
      'No voice provider is configured.'
    );
    await expect(action(page)).toBeDisabled();
    expect(hub.sockets).toHaveLength(0);
    await capture(page, 'controls-05-no-provider.png');
  });

  test('activation mode saves only voiceMode, and does not touch the microphone', async ({
    page,
  }) => {
    const { patches } = await setup(page);
    await page.locator('scion-page-voice [data-voice-options-toggle]').click();
    await select(page).selectOption('toggle_talk');
    await expect.poll(() => patches.length).toBe(1);
    expect(patches[0]).toEqual({ preferences: { voiceMode: 'toggle_talk' } });
    await expect(page.locator('scion-page-voice [data-mode-announcer]')).toContainText(
      'Press-to-toggle'
    );
    expect(await gum(page)).toBe(0);
  });

  test('saved mode is reflected after reload', async ({ page }) => {
    await setup(page, { voiceMode: 'toggle_talk' });
    await page.locator('scion-page-voice [data-voice-options-toggle]').click();
    await expect(select(page)).toHaveValue('toggle_talk');
  });

  test('failed save reverts the selector and says so', async ({ page }) => {
    const { patches } = await setup(page, { patchStatus: 500 });
    await page.locator('scion-page-voice [data-voice-options-toggle]').click();
    await select(page).selectOption('hotword');
    await expect(page.locator('scion-page-voice [data-mode-error]')).toContainText('not saved');
    await expect(select(page)).toHaveValue('push_to_talk');
    expect(patches).toHaveLength(1);
    await capture(page, 'controls-06-save-failed.png');
  });

  test('layout fits the viewport and the selector is keyboard reachable', async ({
    page,
  }, info) => {
    await setup(page);
    await page.locator('scion-page-voice [data-voice-options-toggle]').click();
    const overflow = await page.evaluate(() => {
      const root = document.querySelector('scion-page-voice')!.shadowRoot!;
      const card = root.querySelector('.voice-card')!.getBoundingClientRect();
      const vw = document.documentElement.clientWidth;
      const rights = Array.from(
        root.querySelectorAll(
          '[data-voice-controls] > *, [data-voice-controls] button, [data-voice-key] li, [data-copy-diagnostics]'
        )
      ).map((n) => (n as HTMLElement).getBoundingClientRect().right - card.right);
      return {
        doc: document.documentElement.scrollWidth - vw,
        maxRight: Math.max(...rights),
      };
    });
    expect(overflow.doc).toBeLessThanOrEqual(0);
    expect(overflow.maxRight).toBeLessThanOrEqual(0);
    if (info.project.name.startsWith('narrow')) {
      const cols = await key(page).evaluate(
        (el) => getComputedStyle(el).gridTemplateColumns.split(' ').length
      );
      expect(cols).toBe(2);
    }
    await select(page).focus();
    await expect(select(page)).toBeFocused();
    await capture(page, `controls-07-layout.png`);
  });

  test('dark theme renders the key and controls', async ({ page }) => {
    await setup(page, { theme: 'dark' });
    await page.locator('scion-page-voice [data-voice-options-toggle]').click();
    await expect(key(page)).toBeVisible();
    await capture(page, 'controls-08-dark.png');
  });
});
