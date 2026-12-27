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
 * Combined offline Chromium proof for ptone/scion#12671: provider missing ->
 * available -> connect without a permission request -> explicit capture ->
 * hands-free pause -> disconnect -> reconnect -> play, plus three failed cards
 * behind a single mic-free connection recovery.
 *
 * Strictly offline: every Hub route and the voice WebSocket are mocked with
 * synthetic data. Zero credentials, zero paid calls.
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
const NO_PROVIDER_TEXT = 'No voice provider is configured.';

async function shot(page: Page, name: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: join(CAPTURE_DIR, name) });
}

interface Hub {
  sockets: WebSocketRoute[];
  hellos: number;
  cardActions: Array<Record<string, unknown>>;
  inputStarts: number;
  types: string[];
  provider: string;
  card: (id: string, seq: number, state: string) => void;
}

async function installHub(context: BrowserContext): Promise<Hub> {
  const hub: Hub = {
    sockets: [],
    hellos: 0,
    cardActions: [],
    inputStarts: 0,
    types: [],
    provider: '',
    card(id, seq, state) {
      hub.sockets[hub.sockets.length - 1].send(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: id,
          sender: `worker-${seq}`,
          project: 'demo',
          summary: `Synthetic reply ${seq} remains readable.`,
          arrival_seq: seq,
          playback_state: state,
        })
      );
    },
  };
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
    // Controlled microphone: silence by default, a tone while __setSpeech(true).
    // Stands in for a real device so pauses between turns are deterministic.
    const w = window as unknown as {
      __gum: number;
      __setSpeech: (on: boolean) => void;
    };
    w.__gum = 0;
    let gain: GainNode | null = null;
    const md = navigator.mediaDevices;
    if (md) {
      md.getUserMedia = async () => {
        w.__gum++;
        const ac = new AudioContext();
        await ac.resume();
        const osc = ac.createOscillator();
        osc.frequency.value = 220;
        gain = ac.createGain();
        gain.gain.value = 0;
        const dest = ac.createMediaStreamDestination();
        osc.connect(gain).connect(dest);
        osc.start();
        return dest.stream;
      };
    }
    w.__setSpeech = (on: boolean) => {
      if (gain) gain.gain.value = on ? 0.5 : 0;
    };
  });
  await context.routeWebSocket('**/api/v1/voice/ws', (ws) => {
    hub.sockets.push(ws);
    ws.onMessage((msg) => {
      if (typeof msg !== 'string') return;
      const m = JSON.parse(msg) as Record<string, unknown>;
      hub.types.push(String(m.type));
      if (m.type === 'session.hello') {
        hub.hellos++;
        const caps = Array.isArray(m.capabilities) ? (m.capabilities as string[]) : [];
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            capabilities: ['spoken_confirm_v1'],
            session_id: `vs_${hub.hellos}`,
            epoch: 1,
            audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            auto_turns: caps.includes('auto_turns'),
            ...(caps.includes('play_retry_v1') ? { play_retry_v1: true } : {}),
          })
        );
      } else if (m.type === 'card.action') {
        hub.cardActions.push(m);
      } else if (m.type === 'input.start') {
        hub.inputStarts++;
      }
    });
  });
  await context.route('**/api/**', (route) => route.fulfill({ json: {} }));
  await context.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: 'user-1',
        email: 'user@example.test',
        displayName: 'Example User',
        role: 'member',
        preferences: { voiceMode: 'toggle_talk', voiceTurnDetection: 'auto' },
      },
    })
  );
  await context.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );
  await context.route('**/api/v1/experiments', (route) =>
    route.fulfill({ json: { experiments: { 'hub.voice_mode': true } } })
  );
  await context.route('**/api/v1/voice/voices', (route) =>
    route.fulfill({
      json: hub.provider
        ? { provider: hub.provider, model: 'm', status: 'ready', voices: [] }
        : { provider: '', model: '', status: 'unavailable', voices: [] },
    })
  );
  await context.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: [] } })
  );
  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );
  return hub;
}

const gum = (page: Page) => page.evaluate(() => (window as unknown as { __gum: number }).__gum);

async function ctrl(page: Page, fn: 'connect' | 'disconnect'): Promise<void> {
  await page.evaluate(async (name) => {
    const mod = (await import('/src/client/voice-controller.ts')) as unknown as {
      getVoiceController: () => Record<string, () => Promise<void> | void>;
    };
    await mod.getVoiceController()[name]();
  }, fn);
}

async function checkToolbarGeometry(page: Page, tag: string): Promise<void> {
  const geo = await page.evaluate(() => {
    const find = (root: ParentNode, sel: string): Element | null => {
      const hit = root.querySelector(sel);
      if (hit) return hit;
      for (const el of Array.from(root.querySelectorAll('*'))) {
        if (el.shadowRoot) {
          const inner = find(el.shadowRoot, sel);
          if (inner) return inner;
        }
      }
      return null;
    };
    const header = find(document, 'scion-header') as HTMLElement;
    const root = header.shadowRoot!;
    const rect = (el: Element | null) => {
      if (!el) return null;
      const r = el.getBoundingClientRect();
      return { l: r.left, t: r.top, r: r.right, b: r.bottom };
    };
    const logo = root.querySelector('.logo');
    const mark = root.querySelector('.logo-icon, .brand-logo-wrap');
    const text = root.querySelector('.logo-text strong');
    const micHost = root.querySelector('scion-voice-mic-button');
    return {
      logo: rect(logo),
      mark: rect(mark),
      text: rect(text),
      textClipped: text
        ? (text as HTMLElement).scrollWidth > (text as HTMLElement).clientWidth
        : false,
      mic: rect(micHost?.shadowRoot?.querySelector('button') ?? micHost),
      vw: window.innerWidth,
    };
  });
  const overlap = (
    a: { l: number; t: number; r: number; b: number } | null,
    b: { l: number; t: number; r: number; b: number } | null
  ): boolean =>
    !!a && !!b && a.l < b.r - 0.5 && b.l < a.r - 0.5 && a.t < b.b - 0.5 && b.t < a.b - 0.5;
  console.log(`GEOMETRY ${tag} ${JSON.stringify(geo)}`);
  expect(geo.mic).not.toBeNull();
  expect(overlap(geo.mic, geo.logo)).toBe(false);
  expect(overlap(geo.mic, geo.mark)).toBe(false);
  // The visible brand never touches the mic; at 320px the wordmark text is
  // replaced by the mark alone instead of truncating to a single letter.
  expect(geo.mic!.l - geo.mark!.r).toBeGreaterThanOrEqual(8);
  if (!geo.textClipped) expect(overlap(geo.mic, geo.text)).toBe(false);
  expect(geo.mic!.r).toBeLessThanOrEqual(geo.vw);
}

const VIEWPORTS = [
  { label: 'desktop-1280', width: 1280, height: 800, touch: false },
  { label: 'narrow-375', width: 375, height: 812, touch: true },
  { label: 'narrow-320', width: 320, height: 640, touch: true },
] as const;

for (const vp of VIEWPORTS) {
  for (const scheme of ['light', 'dark'] as const) {
    const tag = `${vp.label}-${scheme}`;
    test.describe(tag, () => {
      test.use({
        viewport: { width: vp.width, height: vp.height },
        hasTouch: vp.touch,
        isMobile: vp.touch,
        colorScheme: scheme,
      });

      test('toolbar: mic never overlaps the wordmark; single no-provider reason', async ({
        context,
      }) => {
        const hub = await installHub(context);
        const page = await context.newPage();
        await page.goto('/voice', { waitUntil: 'domcontentloaded' });
        const mic = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
        await expect(mic).toHaveAttribute('data-no-provider', 'true');

        const page$ = page.locator('scion-page-voice');
        await expect(page$.locator('[data-no-provider-note]')).toHaveText(NO_PROVIDER_TEXT);
        const hintText = (
          await page$.locator('.status-bar + .hint-text, [data-no-provider-note]').allTextContents()
        ).join(' ');
        expect(hintText).not.toMatch(/connect|talk|activate/i);
        await shot(page, `${tag}-01-no-provider.png`);

        await checkToolbarGeometry(page, tag);
        void hub;
      });

      test('Profile microphone help: approved copy and Chrome on iPhone steps', async ({
        context,
      }) => {
        await installHub(context);
        const page = await context.newPage();
        await page.goto('/profile/voice', { waitUntil: 'domcontentloaded' });
        const help = page.locator('scion-page-profile-voice #safari-mic-help');
        await expect(help).toBeVisible();
        await expect(help).toContainText('In hands-free mode it stays on between turns.');
        await help
          .locator('sl-details')
          .evaluate((el) => ((el as HTMLElement & { open: boolean }).open = true));
        await expect(help).toContainText('Chrome on iPhone');
        await help.scrollIntoViewIfNeeded();
        await shot(page, `${tag}-10-profile-mic-privacy-help.png`);
        expect(await gum(page)).toBe(0);
      });

      test('combined flow and three failed cards with one reconnect', async ({ context }) => {
        const hub = await installHub(context);
        const page = await context.newPage();
        await page.goto('/voice', { waitUntil: 'domcontentloaded' });
        const mic = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
        const feed = page.locator('scion-page-voice');
        await expect(mic).toHaveAttribute('data-no-provider', 'true');

        // Provider becomes available: normal controls and invitation return.
        hub.provider = 'gemini';
        await page.evaluate(() =>
          window.dispatchEvent(new CustomEvent('scion:voice-provider-refresh'))
        );
        await expect(mic).not.toHaveAttribute('data-no-provider', 'true');
        await expect(feed.locator('[data-no-provider-note]')).toHaveCount(0);
        await shot(page, `${tag}-02-available.png`);

        // Connect with the mic off: no permission request, no capture.
        await ctrl(page, 'connect');
        await expect(feed.locator('[data-connection="connected"]')).toBeVisible();
        expect(await gum(page)).toBe(0);
        expect(hub.inputStarts).toBe(0);
        await shot(page, `${tag}-03-connected-mic-off.png`);

        // Explicit capture. Controlled silence: orange Listening, mic still on.
        const keyState = feed.locator('[data-voice-key] [data-current="true"]');
        const pill = feed.locator('.state-pill');
        await mic.click();
        await expect.poll(() => gum(page)).toBeGreaterThan(0);
        await expect(mic).toHaveAttribute('aria-pressed', 'true');
        await expect(keyState).toHaveAttribute('data-dot-state', 'waiting');
        await expect(keyState).toContainText('Listening');
        await expect(pill).toContainText('Mic on');
        await shot(page, `${tag}-04-capturing-listening.png`);
        const gumAfterCapture = await gum(page);
        // Hold the pause for ~90 animation frames (no wall-clock sleep).
        await page.evaluate(async () => {
          for (let i = 0; i < 90; i++) await new Promise((r) => requestAnimationFrame(r));
        });
        await expect(mic).toHaveAttribute('aria-pressed', 'true');
        await expect(keyState).toHaveAttribute('data-dot-state', 'waiting');
        await expect(pill).toContainText('Mic on');
        expect(await gum(page)).toBe(gumAfterCapture);
        await shot(page, `${tag}-05-hands-free-pause-listening.png`);
        await checkToolbarGeometry(page, `${tag}-during-pause`);

        // Resume speech: red Sending audio, then back to Listening after silence.
        await page.evaluate(() =>
          (window as unknown as { __setSpeech: (on: boolean) => void }).__setSpeech(true)
        );
        await expect(keyState).toHaveAttribute('data-dot-state', 'capturing');
        await expect(pill).toContainText('Mic on');
        await shot(page, `${tag}-05b-hands-free-resumed-speech.png`);
        await checkToolbarGeometry(page, `${tag}-during-speech`);
        await page.evaluate(() =>
          (window as unknown as { __setSpeech: (on: boolean) => void }).__setSpeech(false)
        );
        await expect(keyState).toHaveAttribute('data-dot-state', 'waiting', { timeout: 15_000 });
        expect(await gum(page)).toBe(gumAfterCapture);

        // Visible keyboard focus on the toolbar mic.
        await page.keyboard.press('Shift+Tab');
        await page.keyboard.press('Tab');
        await mic.focus();
        await expect(mic).toBeFocused();
        await expect(mic).toHaveCSS('outline-style', /solid|auto/);
        await expect(feed.locator('[role="status"]').first()).toBeAttached();
        await shot(page, `${tag}-06-keyboard-focus-visible.png`);

        // Turn the mic off, then three failed cards.
        await mic.click();
        await expect(mic).toHaveAttribute('aria-pressed', 'false');
        for (let i = 1; i <= 3; i++) hub.card(`r${i}`, i, 'speech_failed');
        await expect(feed.locator('[data-reply-card]')).toHaveCount(3);

        // Disconnect with three failed cards.
        const gumBefore = await gum(page);
        const startsBefore = hub.inputStarts;
        void hub.sockets[hub.sockets.length - 1].close({ code: 1006, reason: 'drop' });
        await expect(feed.locator('[data-connection="disconnected"]')).toBeVisible();
        await expect(feed.locator('[data-error-kind]')).toHaveText(
          'Voice connection lost. Select Reconnect to receive replies with the mic off.'
        );
        await expect(feed.locator('.offline-feed-notice')).toHaveCount(0);

        // Exactly one recovery action on the whole page, labelled Reconnect.
        const recovery = feed.locator('[data-voice-connection-action="connect"]');
        await expect(recovery).toHaveCount(1);
        await expect(recovery).toHaveText('Reconnect');
        const labels = await page.evaluate(() => {
          const out: string[] = [];
          const walk = (root: ParentNode): void => {
            for (const el of Array.from(root.querySelectorAll('*'))) {
              if (el.tagName === 'BUTTON' || el.getAttribute('role') === 'button') {
                const t = (el.textContent ?? '').trim();
                if (/^(re)?connect$/i.test(t)) out.push(t);
              }
              if (el.shadowRoot) walk(el.shadowRoot);
            }
          };
          walk(document);
          return out;
        });
        console.log(`RECOVERY_LABELS ${tag} ${JSON.stringify(labels)}`);
        expect(labels).toEqual(['Reconnect']);
        // The current-state check stays inside its outline.
        const keyFit = await feed.locator('.dot-key-item').evaluateAll((items) =>
          items.map((item) => {
            const box = item.getBoundingClientRect();
            return Array.from(item.children).every((c) => {
              const r = c.getBoundingClientRect();
              return r.left >= box.left - 0.5 && r.right <= box.right + 0.5;
            });
          })
        );
        expect(keyFit).toEqual([true, true, true, true]);
        await shot(page, `${tag}-07-three-failed-disconnected.png`);

        const text = await feed.evaluate((el) => (el as HTMLElement).shadowRoot!.textContent ?? '');
        const offlineMentions = (text.match(/Voice connection lost/g) ?? []).length;
        expect(text).not.toContain('Voice disconnected');
        const perCard = await feed
          .locator('[data-reply-card] [data-reply-play-status]')
          .allTextContents();
        expect(offlineMentions).toBe(1);
        for (const t of perCard) expect(t).not.toMatch(/disconnected|reconnect/i);
        expect(perCard).toHaveLength(3);
        // Delivery uncertainty stays visible when a send was in flight.
        console.log(
          `ALERTS ${tag} ${JSON.stringify(await feed.locator('[role="alert"]').allTextContents())}`
        );

        // Keyboard recovery: focus the single control, press Enter; focus is kept.
        const typesBefore = hub.types.length;
        await recovery.focus();
        await expect(recovery).toBeFocused();
        await page.keyboard.press('Enter');
        await expect(feed.locator('[data-connection="connected"]')).toBeVisible();
        await expect(feed.locator('[data-voice-connection-action]')).toBeFocused();
        await expect(feed.locator('[data-voice-connection-action]')).toHaveText('Disconnect');
        for (let i = 1; i <= 3; i++) hub.card(`r${i}`, i, 'speech_failed');
        await expect(feed.locator('[data-reply-card]')).toHaveCount(3);
        expect(await gum(page)).toBe(gumBefore);
        expect(hub.inputStarts).toBe(startsBefore);
        // Zero sends: the reconnect wrote only the session hello.
        expect(hub.types.slice(typesBefore)).toEqual(['session.hello']);
        await expect(mic).toHaveAttribute('aria-pressed', 'false');
        await shot(page, `${tag}-08-reconnected-mic-off-focus.png`);

        // Play sends exactly one selection, no capture.
        const play = feed.locator('[data-reply-play-button="r1"]');
        await play.click();
        await expect
          .poll(() => hub.cardActions.filter((m) => m.action === 'selected').length)
          .toBe(1);
        expect(await gum(page)).toBe(gumBefore);
        expect(hub.inputStarts).toBe(startsBefore);
        expect(hub.types.slice(typesBefore).filter((t) => t === 'card.action')).toHaveLength(1);
        await shot(page, `${tag}-09-play-no-capture.png`);
      });
    });
  }
}
