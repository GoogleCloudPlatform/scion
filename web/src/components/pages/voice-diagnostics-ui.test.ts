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

import { afterEach, describe, expect, it, vi } from 'vitest';
import { defaultAudioFormat, type AudioFormat } from '../../client/voice-protocol.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from '../../client/voice-audio.js';
import { VoiceController } from '../../client/voice-controller.js';
import { resetVoiceEventsStateForTests } from '../../client/voice-events.js';
import type { PageData } from '../../shared/types.js';
import './voice.js';
import type { ScionPageVoice } from './voice.js';

class SentinelTrack {
  label = 'SENTINEL_DEVICE_LABEL_USB_MIC_995';
  muted = false;
  readyState = 'live';
  stop = vi.fn();
}

class SentinelStream {
  tracks = [new SentinelTrack()];
  getTracks() {
    return this.tracks;
  }
  getAudioTracks() {
    return this.tracks;
  }
}

class StubAudioEngine implements VoiceAudioEngine {
  acquireCalls = 0;
  emitPcm: ((pcm: Uint8Array, meta?: { sourcePeak?: number }) => void) | null = null;

  acquireMicrophone(): Promise<MediaStream> {
    this.acquireCalls++;
    return Promise.resolve(new SentinelStream() as unknown as MediaStream);
  }
  stopMediaStream(stream: MediaStream | null | undefined): void {
    stream?.getTracks().forEach((t) => t.stop());
  }
  startCaptureWorklet(
    stream: MediaStream,
    _format: AudioFormat,
    onPcm: (pcm: Uint8Array, meta?: { sourcePeak?: number }) => void
  ): Promise<VoiceAudioCaptureSession> {
    this.emitPcm = onPcm;
    return Promise.resolve({ stop: () => this.stopMediaStream(stream) });
  }
  enqueuePlaybackFrame(): Promise<void> {
    return Promise.resolve();
  }
  flushPlayback(): void {
    // no-op
  }
  dispose(): void {
    // no-op
  }
}

class MockSocket {
  static readonly OPEN = 1;
  binaryType: BinaryType = 'arraybuffer';
  readyState = MockSocket.OPEN;
  protocol = 'scion.voice.v1.feed';
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }
  close(code = 1000, reason = ''): void {
    this.onclose?.({ code, reason } as CloseEvent);
  }
  open(): void {
    this.onopen?.(new Event('open'));
  }
  receive(data: string | ArrayBuffer): void {
    this.onmessage?.({ data } as MessageEvent);
  }
  drop(code: number, reason = ''): void {
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

describe('<scion-page-voice> Copy diagnostics UI & accessibility', () => {
  const mounted: ScionPageVoice[] = [];
  const controllers: VoiceController[] = [];

  afterEach(() => {
    while (mounted.length > 0) {
      mounted.pop()!.remove();
    }
    while (controllers.length > 0) {
      controllers.pop()!.destroyForTests();
    }
    resetVoiceEventsStateForTests();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  async function mountVoicePage(pageData?: PageData) {
    const sockets: MockSocket[] = [];
    const audio = new StubAudioEngine();
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/voice/voices')) {
        return Promise.resolve(
          new Response(JSON.stringify({ provider: 'gemini', voices: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ replies: [], dispatches: [], completedReplies: [] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    });

    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = controller;
    if (pageData) el.pageData = pageData;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;
    return { el, controller, audio, sockets };
  }

  it('copies diagnostics on fresh tab with zero mic/WS side effects and announces via aria-live', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    const { el, audio, sockets } = await mountVoicePage();
    const statusCard = el.shadowRoot!.querySelector('section[aria-label="Voice status"]')!;
    expect(statusCard).not.toBeNull();

    const copyBtn = statusCard.querySelector<HTMLButtonElement>('[data-copy-diagnostics]')!;
    expect(copyBtn).not.toBeNull();
    expect(copyBtn.type).toBe('button');
    expect(copyBtn.textContent?.trim()).toBe('Copy diagnostics');

    const disclosure = statusCard.querySelector<HTMLDetailsElement>('[data-diag-disclosure]')!;
    expect(disclosure).not.toBeNull();
    expect(disclosure.open).toBe(false);
    expect(disclosure.querySelector('summary')?.textContent?.trim()).toBe('Diagnostics details');

    // Expand disclosure and click Copy diagnostics -> zero mic or WS activity
    disclosure.open = true;
    copyBtn.click();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    await el.updateComplete;

    expect(audio.acquireCalls).toBe(0);
    expect(sockets).toHaveLength(0);
    expect(copyBtn.textContent?.trim()).toBe('Copied');
    const copied = writeText.mock.calls[0][0] as string;
    expect(copied).toContain('Scion Voice Diagnostics (v1)');
    expect(copied).toContain('Ref: none');
    expect(copied).toContain('Last failed attempt: none');

    const live = statusCard.querySelector('[data-diag-announcer]')!;
    expect(live.getAttribute('role')).toBe('status');
    expect(live.getAttribute('aria-live')).toBe('polite');
    expect(live.getAttribute('aria-atomic')).toBe('true');
    expect(live.textContent?.trim()).toBe('Copied diagnostics (no voice connection yet).');
  });

  it('opens read-only textarea fallback when clipboard rejects and returns focus on Escape/Close', async () => {
    const writeText = vi.fn().mockRejectedValue(new Error('Clipboard denied'));
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    const { el } = await mountVoicePage();
    const copyBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-copy-diagnostics]')!;
    copyBtn.click();
    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelector('[data-diag-fallback]')).not.toBeNull()
    );
    await el.updateComplete;

    const panel = el.shadowRoot!.querySelector<HTMLElement>('[data-diag-fallback]')!;
    expect(panel.getAttribute('role')).toBe('region');
    expect(panel.getAttribute('aria-label')).toBe('Diagnostics text');

    const textarea = panel.querySelector<HTMLTextAreaElement>('[data-diag-fallback-textarea]')!;
    expect(textarea.readOnly).toBe(true);
    expect(textarea.value).toContain('Scion Voice Diagnostics (v1)');
    expect(el.shadowRoot!.activeElement).toBe(textarea);

    const live = el.shadowRoot!.querySelector('[data-diag-announcer]')!;
    expect(live.textContent?.trim()).toBe(
      'Clipboard unavailable. Diagnostics text is selected below for manual copy.'
    );

    // Escape closes fallback and returns focus to Copy diagnostics button
    panel.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await vi.waitFor(() => expect(el.shadowRoot!.querySelector('[data-diag-fallback]')).toBeNull());
    expect(el.shadowRoot!.activeElement).toBe(copyBtn);
  });

  it('renders one scoped warning per failed attempt, preserves lastFailedAttempt across reconnect, and clears on pageData user change', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    const { el, controller, sockets } = await mountVoicePage({
      title: 'Voice',
      path: '/voice',
      user: { id: 'user-a', email: 'a@example.com', name: 'A', role: 'member' },
    });

    // Attempt 1 fails with 1008 + 26-char Hub support_ref
    const failedRef = 'vref-4f7h1234567890abcdefghjkmn';
    const readyRef = 'vref-9g8d9012345678abcdefghjkmn';
    void controller.connect();
    await vi.waitFor(() => expect(sockets).toHaveLength(1));
    sockets[0].open();
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        code: 'provider_error',
        message: 'unconfigured',
        recoverable: false,
        support_ref: failedRef,
        close_reason: 'provider_unavailable',
      })
    );
    sockets[0].drop(1008, 'provider_error');
    await el.updateComplete;

    const warnings = el.shadowRoot!.querySelectorAll('[data-diag-failed-warning]');
    expect(warnings).toHaveLength(1);
    expect(warnings[0].textContent).toContain('provider_unavailable');
    expect(warnings[0].textContent).toContain(failedRef);

    // Attempt 2 reconnects cleanly with 26-char Hub support_ref
    const p2 = controller.connect();
    await vi.waitFor(() => expect(sockets).toHaveLength(2));
    sockets[1].open();
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_2',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        diag_v1: true,
        support_ref: readyRef,
      })
    );
    await p2;
    await el.updateComplete;

    // The prominent warning clears once the retry is connected; the Last failed attempt row stays
    expect(el.shadowRoot!.querySelectorAll('[data-diag-failed-warning]')).toHaveLength(0);
    const lastFailedRow = el.shadowRoot!.querySelector('[data-diag-last-failed]');
    expect(lastFailedRow).not.toBeNull();
    expect(lastFailedRow!.textContent).toContain(failedRef);

    const copyBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-copy-diagnostics]')!;
    copyBtn.click();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    await el.updateComplete;
    expect(writeText.mock.calls[0][0] as string).toContain('Provider: gemini');
    expect(writeText.mock.calls[0][0] as string).toContain(`Ref: ${readyRef}`);
    expect(el.shadowRoot!.querySelector('[data-diag-announcer]')!.textContent?.trim()).toBe(
      'Diagnostics copied (includes current session and last failed attempt).'
    );

    // Account change via pageData.user clears diagnostics
    el.pageData = {
      title: 'Voice',
      path: '/voice',
      user: { id: 'user-b', email: 'b@example.com', name: 'B', role: 'member' },
    };
    await el.updateComplete;

    expect(controller.diagnosticsSnapshot.currentAttempt).toBeNull();
    expect(controller.diagnosticsSnapshot.lastFailedAttempt).toBeNull();
    expect(el.shadowRoot!.querySelectorAll('[data-diag-failed-warning]')).toHaveLength(0);
  });

  it('never exposes deviceLabel in window.__scionVoiceStats() or copied diagnostics', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    const { el, controller, audio, sockets } = await mountVoicePage();
    const talk = controller.toggleTalk();
    await vi.waitFor(() => expect(sockets).toHaveLength(1));
    sockets[0].open();
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_3',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        diag_v1: true,
        support_ref: 'vref-safe7788',
      })
    );
    await talk;
    audio.emitPcm?.(new Uint8Array(960), { sourcePeak: 0.4 });
    await el.updateComplete;

    const stats = window.__scionVoiceStats?.();
    expect(stats).toBeDefined();
    expect(JSON.stringify(stats)).not.toContain('SENTINEL_DEVICE_LABEL_USB_MIC_995');
    expect(stats?.inputMeter).not.toHaveProperty('deviceLabel');

    const copyBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-copy-diagnostics]')!;
    copyBtn.click();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    expect(writeText.mock.calls[0][0] as string).not.toContain('SENTINEL_DEVICE_LABEL_USB_MIC_995');
  });

  describe('established-session disconnect copy', () => {
    const readyFrame = (ref: string): string =>
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_live',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        diag_v1: true,
        support_ref: ref,
      });
    const ref1 = 'vref-4f7h1234567890abcdefghjkmn';
    const ref2 = 'vref-9g8d9012345678abcdefghjkmn';

    async function connectReady(
      controller: VoiceController,
      sockets: MockSocket[],
      el: ScionPageVoice,
      ref: string
    ): Promise<MockSocket> {
      const n = sockets.length;
      const p = controller.connect();
      await vi.waitFor(() => expect(sockets).toHaveLength(n + 1));
      sockets[n].open();
      sockets[n].receive(readyFrame(ref));
      await p;
      await el.updateComplete;
      return sockets[n];
    }

    const q = (el: ScionPageVoice, sel: string): Element | null =>
      el.shadowRoot!.querySelector(sel);
    const connectLabel = (el: ScionPageVoice): string | undefined =>
      q(el, '[data-voice-connection-action="connect"]')?.textContent?.trim();

    it('shows neutral Live disconnected with Reconnect after a foreground 1006 drop', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      const s = await connectReady(controller, sockets, el, ref1);
      // Healthy socket: backgrounding alone changes nothing.
      const vis = vi.spyOn(document, 'visibilityState', 'get');
      vis.mockReturnValue('hidden');
      document.dispatchEvent(new Event('visibilitychange'));
      vis.mockReturnValue('visible');
      document.dispatchEvent(new Event('visibilitychange'));
      await el.updateComplete;
      expect(q(el, '[data-live-disconnected]')).toBeNull();
      expect(q(el, '[data-voice-connection-action="disconnect"]')).not.toBeNull();
      expect(sockets).toHaveLength(1);

      // Hidden, then the socket drops, then the tab is foregrounded again.
      vis.mockReturnValue('hidden');
      document.dispatchEvent(new Event('visibilitychange'));

      const socketCount = sockets.length;
      s.drop(1006, '');
      vis.mockReturnValue('visible');
      document.dispatchEvent(new Event('visibilitychange'));
      await el.updateComplete;

      const notice = q(el, '[data-live-disconnected]')!;
      expect(notice).not.toBeNull();
      expect(notice.textContent).toContain('Live disconnected');
      expect(notice.textContent).not.toMatch(/failed|1006|network|sleep|background/i);
      expect(q(el, '[data-diag-failed-warning]')).toBeNull();
      // Exactly one announcement: no generic connection-lost alert alongside the status.
      expect(q(el, '[data-error-kind]')).toBeNull();
      expect(el.shadowRoot!.querySelectorAll('[role="alert"]')).toHaveLength(0);
      expect(el.shadowRoot!.querySelectorAll('[data-live-disconnected]')).toHaveLength(1);
      expect(connectLabel(el)).toBe('Reconnect');
      // No automatic retry.
      expect(sockets).toHaveLength(socketCount);
      // Detail retained in Diagnostics.
      const summary = q(el, '[data-diag-summary]')!.textContent!;
      expect(summary).toContain('Disconnected after session was ready');
      expect(summary).toContain('code 1006');
    });

    it('clears the Live disconnected copy after a successful reconnect', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      const s = await connectReady(controller, sockets, el, ref1);
      s.drop(1006, '');
      await el.updateComplete;
      expect(q(el, '[data-live-disconnected]')).not.toBeNull();

      await connectReady(controller, sockets, el, ref2);
      expect(q(el, '[data-live-disconnected]')).toBeNull();
      expect(q(el, '[data-diag-failed-warning]')).toBeNull();
      expect(q(el, '[data-error-kind]')).toBeNull();
      expect(el.shadowRoot!.querySelectorAll('[role="alert"]')).toHaveLength(0);
      expect(connectLabel(el)).toBeUndefined();
      // Detail stays in Diagnostics as the last disconnect row.
      const last = q(el, '[data-diag-last-failed]')!.textContent!;
      expect(last).toContain('Last disconnect');
      const writeText = vi.fn().mockResolvedValue(undefined);
      Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
      (q(el, '[data-copy-diagnostics]') as HTMLButtonElement).click();
      await vi.waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
      await el.updateComplete;
      expect(q(el, '[data-diag-announcer]')!.textContent).toContain('previous live disconnect');
      expect(last).toContain('Code: 1006');
    });

    it('keeps the Last failed attempt copy for a never-ready initial connect failure', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      void controller.connect();
      await vi.waitFor(() => expect(sockets).toHaveLength(1));
      sockets[0].open();
      sockets[0].drop(1006, '');
      await el.updateComplete;

      expect(q(el, '[data-live-disconnected]')).toBeNull();
      expect(q(el, '[data-diag-failed-warning]')!.textContent).toContain('Last failed attempt');
      expect(q(el, '[data-diag-summary]')!.textContent).toContain('disconnected before ready');
    });

    it('still treats a drop as established after the bounded stage list evicts ws.ready_received', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      const s = await connectReady(controller, sockets, el, ref1);
      const store = (
        controller as unknown as { diagnosticsStore: { recordReplyCardRendered(): void } }
      ).diagnosticsStore;
      for (let i = 0; i < 45; i++) store.recordReplyCardRendered();
      expect(
        controller.diagnosticsSnapshot.currentAttempt!.stages.some(
          (st) => st.stage === 'ws.ready_received'
        )
      ).toBe(false);
      s.drop(1006, '');
      await el.updateComplete;
      expect(q(el, '[data-live-disconnected]')).not.toBeNull();
      expect(q(el, '[data-diag-failed-warning]')).toBeNull();
    });

    it('labels a drop after ready without diag_v1 or a support ref as a live disconnect', async () => {
      const writeText = vi.fn().mockResolvedValue(undefined);
      Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
      const { el, controller, sockets } = await mountVoicePage();
      const p = controller.connect();
      await vi.waitFor(() => expect(sockets).toHaveLength(1));
      sockets[0].open();
      sockets[0].receive(
        JSON.stringify({
          ...(JSON.parse(readyFrame(ref1)) as Record<string, unknown>),
          diag_v1: undefined,
          support_ref: undefined,
        })
      );
      await p;
      sockets[0].drop(1006, '');
      await el.updateComplete;

      expect(controller.diagnosticsSnapshot.currentAttempt!.support_ref).toBe('unknown');
      const summary = q(el, '[data-diag-summary]')!.textContent!;
      expect(summary).toContain('Disconnected after session was ready');
      expect(summary).toContain('code 1006');
      expect(summary).not.toContain('before ready');
      expect(q(el, '[data-live-disconnected]')).not.toBeNull();

      (q(el, '[data-copy-diagnostics]') as HTMLButtonElement).click();
      await vi.waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
      await el.updateComplete;
      expect(q(el, '[data-diag-announcer]')!.textContent).toContain(
        'previous live session disconnected'
      );
    });

    it('drops the Last failed attempt notice once a retry reaches ready, keeping history in Diagnostics', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      void controller.connect();
      await vi.waitFor(() => expect(sockets).toHaveLength(1));
      sockets[0].open();
      sockets[0].drop(1006, '');
      await el.updateComplete;
      expect(q(el, '[data-diag-failed-warning]')).not.toBeNull();

      await connectReady(controller, sockets, el, ref2);
      expect(controller.diagnosticsSnapshot.lastFailedAttempt!.attempt_index).toBe(1);
      expect(controller.diagnosticsSnapshot.currentAttempt!.attempt_index).toBe(2);
      expect(q(el, '[data-diag-failed-warning]')).toBeNull();
      expect(q(el, '[data-live-disconnected]')).toBeNull();
      expect(q(el, '[data-diag-last-failed]')!.textContent).toContain('Last failed attempt');
    });

    it('shows no failure copy after an explicit disconnect', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      await connectReady(controller, sockets, el, ref1);
      controller.disconnect();
      await el.updateComplete;
      expect(q(el, '[data-live-disconnected]')).toBeNull();
      expect(q(el, '[data-diag-failed-warning]')).toBeNull();
    });

    it('does not show failure copy for an ordinary idle timeout', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      const s = await connectReady(controller, sockets, el, ref1);
      s.receive(JSON.stringify({ v: 1, type: 'session.close', code: 'idle_timeout' }));
      s.drop(1000, 'idle_timeout');
      await el.updateComplete;
      expect(q(el, '[data-live-disconnected]')).toBeNull();
      expect(q(el, '[data-diag-failed-warning]')).toBeNull();
    });

    it('keeps authorization loss (4401) out of the failed-attempt copy and offers Reconnect', async () => {
      const { el, controller, sockets } = await mountVoicePage();
      const s = await connectReady(controller, sockets, el, ref1);
      s.drop(4401, 'unauthorized');
      await el.updateComplete;
      expect(q(el, '[data-diag-failed-warning]')).toBeNull();
      expect(q(el, '[data-live-disconnected]')).not.toBeNull();
      expect(connectLabel(el)).toBe('Reconnect');
      expect(q(el, '[data-diag-summary]')!.textContent).toContain('code 4401');
      // One opaque status; the error banner is not repeated.
      expect(q(el, '[data-access-check]')!.textContent).toContain('Reconnect to check your access');
      expect(q(el, '[data-error-kind]')).toBeNull();
    });

    describe('after 4401', () => {
      const COPY = 'Live disconnected. Reconnect to check your access.';
      const user = { id: 'u1', email: 'a@b', displayName: 'A' } as unknown as PageData['user'];
      const statusText = (el: ScionPageVoice): string =>
        el.shadowRoot!.textContent!.split(COPY).length - 1 + '';

      function authMe(res: () => Response): ReturnType<typeof vi.fn> {
        const spy = vi.fn();
        const prev = (globalThis.fetch as typeof fetch).bind(globalThis);
        vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
          if (url.includes('/auth/me')) {
            spy();
            return Promise.resolve(res());
          }
          return prev(input, init);
        });
        return spy;
      }

      it('shows one opaque status and Reconnect after an established 4401', async () => {
        const { el, controller, sockets } = await mountVoicePage({ user } as PageData);
        const s = await connectReady(controller, sockets, el, ref1);
        s.drop(4401, 'unauthorized');
        await el.updateComplete;
        expect(statusText(el)).toBe('1');
        expect(connectLabel(el)).toBe('Reconnect');
        expect(q(el, '[data-error-kind]')).toBeNull();
      });

      it('shows one opaque status and Reconnect after a second 4401 before ready', async () => {
        const { el, controller, sockets } = await mountVoicePage({ user } as PageData);
        const s = await connectReady(controller, sockets, el, ref1);
        s.drop(4401, 'unauthorized');
        await el.updateComplete;
        authMe(() => new Response(JSON.stringify({ id: 'u1' }), { status: 200 }));
        q(el, '[data-voice-connection-action="connect"]')!.dispatchEvent(new Event('click'));
        await vi.waitFor(() => expect(sockets).toHaveLength(2));
        sockets[1].open();
        sockets[1].drop(4401, 'unauthorized');
        await el.updateComplete;
        expect(statusText(el)).toBe('1');
        expect(connectLabel(el)).toBe('Reconnect');
        expect(q(el, '[data-diag-failed-warning]')).toBeNull();
      });

      it('routes the Reconnect click through the same-user preflight', async () => {
        const { el, controller, sockets } = await mountVoicePage({ user } as PageData);
        const s = await connectReady(controller, sockets, el, ref1);
        s.drop(4401, 'unauthorized');
        await el.updateComplete;
        const spy = authMe(() => new Response(JSON.stringify({ id: 'other' }), { status: 200 }));
        q(el, '[data-voice-connection-action="connect"]')!.dispatchEvent(new Event('click'));
        await vi.waitFor(() => expect(spy).toHaveBeenCalledTimes(1));
        await el.updateComplete;
        expect(sockets).toHaveLength(1);
        expect(statusText(el)).toBe('1');
      });

      it('keeps ordinary network drops on the existing Connect/Reconnect path', async () => {
        const { el, controller, sockets } = await mountVoicePage({ user } as PageData);
        const s = await connectReady(controller, sockets, el, ref1);
        s.drop(1006, 'network_drop');
        await el.updateComplete;
        expect(statusText(el)).toBe('0');
        const spy = authMe(() => new Response('{}', { status: 200 }));
        q(el, '[data-voice-connection-action="connect"]')!.dispatchEvent(new Event('click'));
        await vi.waitFor(() => expect(sockets).toHaveLength(2));
        expect(spy).not.toHaveBeenCalled();
      });
    });
  });
});
