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

import { defineConfig } from '@playwright/test';

import { chromiumLaunchOptions } from '../../playwright-chromium.js';

/**
 * Voice Mode sparse long-term user memory browser acceptance (BM1-BM7,
 * ptone/scion#12551). Offline simulator-only proof: the Hub REST API, SSE
 * stream, Voice WebSocket, and provider responses are all simulated via
 * page.route / page.routeWebSocket (zero paid calls, zero credentials).
 * Runs at Desktop (1280x800) and Narrow (375x812, 320x640) widths.
 */

const CI = !!process.env.CI;
const launchOptions = chromiumLaunchOptions({
  args: [
    '--no-sandbox',
    '--disable-setuid-sandbox',
    '--use-fake-device-for-media-stream',
    '--use-fake-ui-for-media-stream',
  ],
});

export default defineConfig({
  testDir: '.',
  testMatch: ['*.pw.ts'],
  workers: 1,
  forbidOnly: CI,
  retries: CI ? 1 : 0,
  globalTimeout: CI ? 15 * 60_000 : 0,
  reporter: CI
    ? [
        ['github'],
        ['list'],
        ['html', { outputFolder: '../../playwright-report/voice-memory', open: 'never' }],
      ]
    : 'list',
  timeout: 60000,
  use: {
    trace: CI ? 'on-first-retry' : 'off',
    baseURL: 'http://127.0.0.1:4563',
    timezoneId: 'America/New_York',
    locale: 'en-US',
    launchOptions,
  },
  projects: [
    {
      name: 'desktop-1280',
      use: { browserName: 'chromium', viewport: { width: 1280, height: 800 } },
    },
    { name: 'narrow-375', use: { browserName: 'chromium', viewport: { width: 375, height: 812 } } },
    { name: 'narrow-320', use: { browserName: 'chromium', viewport: { width: 320, height: 640 } } },
  ],
  webServer: {
    command: 'npm run dev -- --host 127.0.0.1 --port 4563',
    cwd: new URL('../../', import.meta.url).pathname,
    url: 'http://127.0.0.1:4563/',
    reuseExistingServer: false,
    timeout: CI ? 120_000 : 60_000,
  },
});
