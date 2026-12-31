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

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { defaultAudioFormat, type AudioFormat } from '../../client/voice-protocol.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from '../../client/voice-audio.js';
import { VoiceController } from '../../client/voice-controller.js';
import {
  getVoicePreferences,
  hydrateVoicePreferences,
  resetVoiceEventsStateForTests,
  setVoicePreferences,
} from '../../client/voice-events.js';
import { UNTRUSTED_VIEW_SANDBOX } from '../shared/untrusted-view-frame.js';
import { PREVIEW_SANDBOX } from '../../client/artifact-preview.js';
import './voice.js';
import type { ScionPageVoice } from './voice.js';

class StubTrack {
  label = 'Desk Mic';
  muted = false;
  readyState = 'live';
  stop = vi.fn();
}

class StubStream {
  tracks = [new StubTrack()];
  getTracks() {
    return this.tracks;
  }
  getAudioTracks() {
    return this.tracks;
  }
}

class StubAudioEngine implements VoiceAudioEngine {
  streams: StubStream[] = [];
  emitPcm: ((pcm: Uint8Array, meta?: { sourcePeak?: number }) => void) | null = null;
  flushes: number[] = [];

  acquireMicrophone(): Promise<MediaStream> {
    const s = new StubStream();
    this.streams.push(s);
    return Promise.resolve(s as unknown as MediaStream);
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
  underrunListener: ((generation?: number) => void) | null = null;
  setUnderrunListener(listener: ((generation?: number) => void) | null): void {
    this.underrunListener = listener;
  }

  enqueuePlaybackFrame(): Promise<void> {
    return Promise.resolve();
  }
  flushPlayback(minGeneration: number): void {
    this.flushes.push(minGeneration);
  }
  dispose(): void {
    // no-op
  }
}

class StubSocket {
  static readonly OPEN = 1;
  /** When false the mock Hub behaves like a Hub that predates spoken_confirm_v1. */
  static grantSpokenConfirm = true;
  /** Optional explicit spoken_send_verification value in session.ready (undefined = absent). */
  static spokenSendVerification: boolean | undefined = undefined;
  binaryType: BinaryType = 'arraybuffer';
  readyState = StubSocket.OPEN;
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }
  close(): void {
    this.onclose?.({ code: 1000, reason: 'client_exit' } as CloseEvent);
  }
  ready(): void {
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_ui_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: [
          ...(StubSocket.grantSpokenConfirm ? ['spoken_confirm_v1'] : []),
          'reply_state_v1',
        ],
        ...(StubSocket.spokenSendVerification === undefined
          ? {}
          : { spoken_send_verification: StubSocket.spokenSendVerification }),
      }),
    } as MessageEvent);
  }
  receive(data: string): void {
    this.onmessage?.({ data } as MessageEvent);
  }
}

describe('<scion-page-voice>', () => {
  const mounted: ScionPageVoice[] = [];
  const controllers: VoiceController[] = [];

  let repliesResponder: () => Promise<Response> = () =>
    Promise.resolve(new Response(JSON.stringify({ replies: [] }), { status: 200 }));
  let interactionsResponder: () => Promise<Response> = () =>
    Promise.resolve(
      new Response(JSON.stringify({ dispatches: [], completedReplies: [] }), { status: 200 })
    );

  async function mountPage(opts: { autoReady?: boolean } = {}) {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/api/v1/delegate/replies/') && url.endsWith('/ack')) {
          const replyId = url.split('/api/v1/delegate/replies/')[1].split('/ack')[0];
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: replyId,
                state: 'acknowledged',
                outcome: 'dismissed',
                revision: 10,
              }),
              { status: 200 }
            )
          );
        }
        if (url.includes('/api/v1/delegate/interactions')) {
          return interactionsResponder();
        }
        if (url.includes('/api/v1/voice/voices')) {
          return Promise.resolve(
            new Response(JSON.stringify({ provider: 'gemini', voices: [] }), { status: 200 })
          );
        }
        if (url.includes('/api/v1/voice/continuity')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                degraded: false,
                continuation_verified: false,
                playback_lease: { owner: true, active_elsewhere: false, generation: 1 },
                unresolved_intents: [],
                replay_offered_reply_ids: [],
              }),
              { status: 200 }
            )
          );
        }
        return repliesResponder();
      })
    );
    const audio = new StubAudioEngine();
    const sockets: StubSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new StubSocket();
          sockets.push(s);
          if (opts.autoReady !== false) {
            queueMicrotask(() => s.ready());
          }
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = controller;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;
    return { el, controller, audio, sockets };
  }

  afterEach(() => {
    StubSocket.grantSpokenConfirm = true;
    StubSocket.spokenSendVerification = undefined;
    while (mounted.length > 0) mounted.pop()!.remove();
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
    resetVoiceEventsStateForTests();
    vi.unstubAllGlobals();
    repliesResponder = () =>
      Promise.resolve(new Response(JSON.stringify({ replies: [] }), { status: 200 }));
    interactionsResponder = () =>
      Promise.resolve(
        new Response(JSON.stringify({ dispatches: [], completedReplies: [] }), { status: 200 })
      );
  });

  describe('playback ownership pill', () => {
    async function renderWith(patch: Record<string, unknown>) {
      const { el, controller } = await mountPage();
      // Let mount-time controller notifications settle before overriding state.
      await new Promise((r) => setTimeout(r, 20));
      (el as unknown as { voiceState: object }).voiceState = {
        ...controller.getState(),
        connectionState: 'connected',
        continuityGranted: true,
        continuityDegraded: false,
        ...patch,
      };
      await el.updateComplete;
      const root = el.shadowRoot!;
      return {
        el,
        pill: root.querySelector('[data-playback-pill]') as HTMLElement,
        live: root.querySelector('[data-playback-lease-announcer]') as HTMLElement,
      };
    }

    it('confirmed holder: shows control copy and matching live announcement', async () => {
      const { pill, live } = await renderWith({
        playbackOwner: false,
        playbackActiveElsewhere: true,
        playbackLeaseAnnouncement: 'Another tab or device has audio control.',
      });
      expect(pill.textContent!.trim()).toBe('Another tab or device has audio control');
      expect(pill.getAttribute('data-playback-elsewhere')).toBe('true');
      expect(live.textContent!.trim()).toBe('Another tab or device has audio control.');
    });

    it('no confirmed holder: neutral copy and empty live region', async () => {
      const { pill, live } = await renderWith({
        playbackOwner: false,
        playbackActiveElsewhere: false,
        playbackLeaseAnnouncement: '',
      });
      expect(pill.textContent!.trim()).toBe('Audio not active on this tab');
      expect(pill.getAttribute('data-playback-elsewhere')).toBe('false');
      expect(live.textContent!.trim()).toBe('');
    });

    it('playback_lease_lost session.error does not claim another tab in the rendered page', async () => {
      const { el, controller, sockets } = await mountPage();
      await controller.connect();
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          code: 'playback_lease_lost',
          message: 'lost',
          recoverable: true,
        })
      );
      await vi.waitFor(() => expect(controller.getState().playbackOwner).toBe(false));
      await el.updateComplete;
      const text = el.shadowRoot!.textContent!.replace(/\s+/g, ' ');
      expect(text).toContain('Audio playback stopped on this tab.');
      expect(text).not.toMatch(/moved to another tab/i);
      expect(text).not.toMatch(/Another tab or device has audio control/i);
      expect(text).not.toMatch(/playing on another tab/i);
      const live = el.shadowRoot!.querySelector('[data-playback-lease-announcer]')!;
      expect(live.textContent!.trim()).toBe('');
    });

    it('owner: active-on-this-tab copy when unmuted, and muted auto-play copy when muted', async () => {
      const { el, pill } = await renderWith({
        playbackOwner: true,
        playbackActiveElsewhere: false,
      });
      expect(pill.textContent!.trim()).toBe('Audio active on this tab');
      expect(pill.getAttribute('data-playback-muted')).toBe('false');

      const proactiveStore = (
        el as unknown as { activeProactiveStore: () => { toggleLocalMute: () => Promise<void> } }
      ).activeProactiveStore();
      await proactiveStore.toggleLocalMute();
      await el.updateComplete;
      const mutedPill = el.shadowRoot!.querySelector('[data-playback-pill]')!;
      expect(mutedPill.getAttribute('data-playback-muted')).toBe('true');
      expect(mutedPill.textContent!.trim()).toBe('Auto-play muted · Play available');
      expect(mutedPill.textContent!.trim()).not.toContain('Audio active on this tab');
      await proactiveStore.toggleLocalMute();
    });
  });

  it('shows loading, then hydrated replies with disconnected Play/Dismiss disabled', async () => {
    let release!: (r: Response) => void;
    repliesResponder = () => new Promise<Response>((r) => (release = r));
    const { el, sockets, audio } = await mountPage();
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-interactions-state="loading"]')).not.toBeNull();
    release(
      new Response(
        JSON.stringify({
          replies: [
            {
              messageId: 'm1',
              senderAgentSlug: 'build-agent',
              projectId: 'scion',
              body: 'Tests passed.',
              state: 'pending',
              createdAt: '2026-01-01T00:00:00Z',
            },
          ],
        }),
        { status: 200 }
      )
    );
    await vi.waitFor(() => expect(root.querySelector('[data-reply-card="m1"]')).not.toBeNull());
    await el.updateComplete;
    expect(root.querySelector('[data-pending-state]')).toBeNull();
    // Play is disabled while WS is disconnected; Dismiss remains enabled via HTTP ack.
    expect(
      (root.querySelector('[data-reply-play-button="m1"]') as HTMLButtonElement).disabled
    ).toBe(true);
    expect(
      (root.querySelector('[data-reply-dismiss-button="m1"]') as HTMLButtonElement).disabled
    ).toBe(false);
    expect(root.querySelector('[data-pending-hint="offline"]')).not.toBeNull();
    expect(sockets).toHaveLength(0);
    expect(audio.streams).toHaveLength(0);
  });

  it('shows a true empty state and an error state with retry', async () => {
    const { el } = await mountPage();
    const root = el.shadowRoot!;
    await vi.waitFor(() =>
      expect(root.querySelector('[data-interactions-state="empty"]')).not.toBeNull()
    );

    repliesResponder = () => Promise.resolve(new Response('{}', { status: 500 }));
    const { el: el2 } = await mountPage();
    const root2 = el2.shadowRoot!;
    await vi.waitFor(() =>
      expect(root2.querySelector('[data-pending-state="error"]')).not.toBeNull()
    );
    expect(root2.querySelector('[data-interactions-state="empty"]')).toBeNull();
    repliesResponder = () => Promise.resolve(new Response('{"replies":[]}', { status: 200 }));
    (root2.querySelector('[data-pending-state="error"] button') as HTMLButtonElement).click();
    await vi.waitFor(() =>
      expect(root2.querySelector('[data-interactions-state="empty"]')).not.toBeNull()
    );
  });

  it('does not render Hold to talk, Mic off, or Reconnect buttons and displays status/errors/replies', async () => {
    const { el, controller, sockets } = await mountPage();
    const root = el.shadowRoot!;

    expect(root.querySelector('.ptt-button')).toBeNull();
    expect(root.querySelector('.mic-off-button')).toBeNull();
    const buttons = Array.from(root.querySelectorAll('button'));
    expect(buttons.some((b) => /hold to talk|mic off|reconnect/i.test(b.textContent ?? ''))).toBe(
      false
    );

    const pill = root.querySelector('.state-pill')!;
    expect(pill.textContent).toContain('Mic off');

    // Trigger a recoverable transport error and verify no Reconnect button appears in banner
    await controller.connect();
    sockets[0].onclose?.({ code: 1006, reason: '' } as CloseEvent);
    await el.updateComplete;
    // The neutral Live disconnected status replaces the generic alert banner.
    expect(root.querySelector('.error-banner')).toBeNull();
    const notice = root.querySelector('[data-live-disconnected]');
    expect(notice).not.toBeNull();
    expect(notice!.querySelector('button')).toBeNull();
    expect(notice!.textContent).not.toMatch(/press reconnect/i);
  });

  it('offers Reconnect with one neutral status and no generic alert after an established session drops', async () => {
    const { el, controller, sockets } = await mountPage();
    const root = el.shadowRoot!;
    await controller.connect();
    sockets[0].onclose?.({ code: 1006, reason: 'network_drop' } as CloseEvent);
    await el.updateComplete;
    expect(root.querySelector('[data-voice-reconnect]')).not.toBeNull();
    expect(root.querySelector('[data-error-kind]')).toBeNull();
    expect(root.querySelector('[data-live-disconnected]')?.textContent).toContain(
      'Live disconnected'
    );
    expect(root.textContent).not.toContain('Use the toolbar microphone');
  });

  it('shows delivery uncertainty, not a resend or Reconnect prompt, for an in-flight send', async () => {
    const { el, controller, sockets } = await mountPage();
    const root = el.shadowRoot!;
    await controller.connect();
    await controller.beginPushToTalk();
    controller.endPushToTalk('release', 'commit');
    sockets[0].onclose?.({ code: 1006, reason: 'network_drop' } as CloseEvent);
    await el.updateComplete;
    const text = root.querySelector('[data-error-kind]')?.textContent?.trim() ?? '';
    expect(text).toContain('while a message was being sent');
    expect(text).toMatch(/confirm delivery before trying again|Checking delivery/);
    expect(text).not.toContain('Select Reconnect');
    expect(text).not.toMatch(/resend|send again/i);
  });

  it('replaces the connect and talk helper with the single no-provider reason', async () => {
    const { el } = await mountPage();
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-no-provider-note]')).toBeNull();
    expect(root.querySelector('[data-voice-options-toggle]')).not.toBeNull();

    const status = await import('../../client/voice-provider-status.js');
    const spy = vi.spyOn(status, 'getVoiceProviderStatus').mockReturnValue('unconfigured');
    window.dispatchEvent(new CustomEvent(status.VOICE_PROVIDER_STATUS_CHANGED_EVENT));
    await el.updateComplete;
    expect(root.querySelector('[data-no-provider-note]')?.textContent?.trim()).toBe(
      'No voice provider is configured.'
    );
    expect(root.textContent).not.toContain('Use the microphone button');
    spy.mockRestore();
  });

  it('exposes a content-free mid-speech underrun readback on the page root and window', async () => {
    const { el, controller, audio, sockets } = await mountPage();
    const root = () => el.shadowRoot!.querySelector('.voice-layout')!;
    expect(root().getAttribute('data-mid-speech-underruns')).toBe('0');
    expect(window.__scionVoiceStats?.()).toMatchObject({
      midSpeechUnderruns: 0,
      inputMeter: null,
      diagnostics: {
        schema_version: 1,
        currentAttempt: null,
        lastFailedAttempt: null,
      },
    });

    void controller.connect();
    await vi.waitFor(() => expect(sockets).toHaveLength(1));
    await vi.waitFor(() => expect(controller.getState().connectionState).toBe('connected'));
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_stat',
        stream_id: 1,
        generation: 1,
        message_ids: ['m1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      })
    );
    audio.underrunListener?.(1);
    await el.updateComplete;
    expect(root().getAttribute('data-mid-speech-underruns')).toBe('1');
    expect(window.__scionVoiceStats?.()).toMatchObject({
      midSpeechUnderruns: 1,
      inputMeter: null,
      diagnostics: {
        schema_version: 1,
      },
    });

    el.remove();
    expect(window.__scionVoiceStats).toBeUndefined();
  });

  it('keeps the stats hook of a newer page when an older page disconnects late', async () => {
    const { el: older, controller } = await mountPage();
    const newer = document.createElement('scion-page-voice') as ScionPageVoice;
    newer.controller = controller;
    document.body.appendChild(newer);
    mounted.push(newer);
    await newer.updateComplete;
    const hook = window.__scionVoiceStats;
    expect(hook).toBeDefined();

    older.remove();
    expect(window.__scionVoiceStats).toBe(hook);

    newer.remove();
    expect(window.__scionVoiceStats).toBeUndefined();
  });

  it('unmounting <scion-page-voice> preserves active toggle-talk capture and pending reply cards', async () => {
    setVoicePreferences({ mode: 'toggle_talk' });
    const { el, controller, audio, sockets } = await mountPage();
    await controller.toggleTalk();
    await vi.waitFor(() => {
      expect(controller.getState().micState).toBe('sending');
    });

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_keep',
        sender: 'build-agent',
        project: 'scion',
        summary: 'Tests passed.',
        link: '/chat/dm/build-agent',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-reply-card="msg_keep"]')).not.toBeNull();

    // Navigating away from /voice unmounts the page, but toggle-talk remains active in singleton.
    el.remove();
    expect(controller.getState().micState).toBe('sending');
    expect(audio.streams[0].tracks[0].stop).not.toHaveBeenCalled();
    expect(controller.getState().replyCards).toHaveLength(1);
    expect(controller.getState().replyCards[0].message_id).toBe('msg_keep');

    // Stopping toggle-talk from another view commits and releases the microphone.
    await controller.toggleTalk();
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streams[0].tracks[0].stop).toHaveBeenCalledTimes(1);
  });

  it('keeps untrusted iframe sandboxes free of microphone delegation or weakened permissions', () => {
    const untrustedFrame = readFileSync(
      resolve(__dirname, '../shared/untrusted-view-frame.ts'),
      'utf-8'
    );
    const markdownFrame = readFileSync(
      resolve(__dirname, '../shared/artifact-markdown-frame.ts'),
      'utf-8'
    );
    expect(UNTRUSTED_VIEW_SANDBOX).toBe('allow-scripts');
    expect(PREVIEW_SANDBOX).not.toContain('allow-scripts');
    expect(untrustedFrame).not.toMatch(/allow\s*=\s*["'][^"']*microphone/i);
    expect(markdownFrame).not.toMatch(/allow\s*=\s*["'][^"']*microphone/i);
  });

  it('rejects protocol-relative and backslash reply-card links while allowing safe in-app paths', async () => {
    const { el, controller, sockets } = await mountPage();
    await controller.connect();

    const cards = [
      { id: 'c_proto', link: '//evil.example/phish', seq: 1 },
      { id: 'c_bslash', link: '/\\evil.example/phish', seq: 2 },
      { id: 'c_js', link: 'javascript:alert(1)', seq: 3 },
      { id: 'c_ok_chat', link: '/chat/dm/build-agent', seq: 4 },
      { id: 'c_ok_proj', link: '/projects/123', seq: 5 },
    ];
    for (const c of cards) {
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: c.id,
          sender: 'agent',
          project: 'proj',
          summary: 'Summary',
          link: c.link,
          arrival_seq: c.seq,
          playback_state: 'pending',
        })
      );
    }
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-reply-card="c_proto"] .card-link')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-reply-card="c_bslash"] .card-link')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-reply-card="c_js"] .card-link')).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-reply-card="c_ok_chat"] .card-link')?.getAttribute('href')
    ).toBe('/chat/dm/build-agent');
    expect(
      el.shadowRoot!.querySelector('[data-reply-card="c_ok_proj"] .card-link')?.getAttribute('href')
    ).toBe('/projects/123');
  });

  it('clears stale playing state under disconnect banner and enables explicit replay after reconnect', async () => {
    const { el, controller, sockets } = await mountPage();
    await controller.connect();

    const interactionsHeading = el.shadowRoot!.querySelector('[data-interactions-heading]');
    expect(interactionsHeading?.textContent).toContain('Interactions');

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_ui_play',
        sender: 'build-agent',
        project: 'scion',
        summary: 'Deploy complete.',
        arrival_seq: 1,
        playback_state: 'playing',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_ui_queued',
        sender: 'qa-agent',
        project: 'scion',
        summary: 'Tests queued.',
        arrival_seq: 2,
        playback_state: 'queued',
      })
    );
    await el.updateComplete;

    let cardEl = el.shadowRoot!.querySelector('[data-reply-card="msg_ui_play"]')!;
    expect(cardEl.querySelector('[data-reply-status="msg_ui_play"]')!.textContent!.trim()).toBe(
      'Playing'
    );
    let queuedCardEl = el.shadowRoot!.querySelector('[data-reply-card="msg_ui_queued"]')!;
    const queuedStatus = queuedCardEl.querySelector('[data-reply-status="msg_ui_queued"]')!;
    expect(queuedStatus.textContent).toContain('Pending · Queued');

    // Transport drops mid-playback
    sockets[0].onclose?.({ code: 1006, reason: 'network_drop' } as CloseEvent);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('.error-banner')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-live-disconnected]')!.textContent).toContain(
      'Live disconnected'
    );

    cardEl = el.shadowRoot!.querySelector('[data-reply-card="msg_ui_play"]')!;
    expect(cardEl.getAttribute('data-playback-state')).toBe('interrupted');
    expect(cardEl.textContent).toContain('Interrupted');
    expect(cardEl.textContent).not.toMatch(/\bplaying\b/i);
    expect(cardEl.textContent).toContain('build-agent');
    expect(cardEl.textContent).toContain('Deploy complete.');

    queuedCardEl = el.shadowRoot!.querySelector('[data-reply-card="msg_ui_queued"]')!;
    expect(queuedCardEl.textContent).toContain('Pending');
    expect(queuedCardEl.textContent).not.toContain('Disconnected');

    const [playBtnDisconnected, dismissBtnDisconnected] = Array.from(
      cardEl.querySelectorAll('button')
    );
    expect(playBtnDisconnected.textContent?.trim()).toBe('Play');
    expect(playBtnDisconnected.disabled).toBe(true);
    expect(dismissBtnDisconnected.textContent?.trim()).toBe('Dismiss');
    // Dismiss uses HTTP ack so it stays enabled when WS disconnects.
    expect(dismissBtnDisconnected.disabled).toBe(false);

    // Explicit reconnect re-enables Play/Dismiss without auto-sending card.action("selected")
    await controller.connect();
    await el.updateComplete;
    const sock2Before = sockets[1].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as { type: string; action?: string });
    expect(sock2Before.some((m) => m.type === 'card.action' && m.action === 'selected')).toBe(
      false
    );

    const [playBtnConnected, dismissBtnConnected] = Array.from(
      el.shadowRoot!.querySelectorAll('[data-reply-card="msg_ui_play"] button')
    ) as HTMLButtonElement[];
    expect(playBtnConnected.disabled).toBe(false);
    expect(dismissBtnConnected.disabled).toBe(false);
    playBtnConnected.click();

    const sock2After = sockets[1].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as { type: string; action?: string; message_id?: string });
    expect(
      sock2After.some(
        (m) => m.type === 'card.action' && m.action === 'selected' && m.message_id === 'msg_ui_play'
      )
    ).toBe(true);

    // Dismissing via HTTP ack removes the card from Pending.
    repliesResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            revision: 2,
            total_pending_count: 1,
            replies: [
              {
                id: 'rep_ui_play',
                messageId: 'msg_ui_play',
                senderAgentSlug: 'build-agent',
                body: 'Deploy complete.',
                state: 'pending',
                createdAt: '2026-06-01T10:00:00Z',
              },
            ],
          }),
          { status: 200 }
        )
      );
    dismissBtnConnected.click();
    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelector('[data-reply-card="msg_ui_play"]')).toBeNull()
    );
  });

  it('renders unified interaction feed with correlated groups, standalone turns/replies, scoped warnings, and clean Chat -> Voice return', async () => {
    const { el, controller, sockets } = await mountPage();
    await controller.connect();

    // 1. Accepted dispatch with a scoped receipt speech warning.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_ui_1',
        utterance_id: 'utt_ui_1',
        outcome: 'accepted',
        message_id: 'dispatch_ui_1',
        recipient: 'builder',
        project: 'alpha',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage: 'speech_synthesis',
        request_id: 'req_ui_1',
        message: 'tts failed',
        recoverable: true,
      })
    );
    // 2. Standalone clarification turn (no dispatch receipt).
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_ui_clarify',
        seq: 1,
        text: 'Could you clarify which agent?',
        final: true,
        utterance_id: 'utt_ui_clarify',
      })
    );
    // 3. Unattributed standalone reply.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'reply_ui_standalone',
        sender: 'builder',
        project: 'alpha',
        summary: 'Standalone message',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelector('.error-banner')).toBeNull();
    expect(root.querySelector('[data-receipt-warning="req_ui_1"]')).not.toBeNull();
    expect(root.querySelector('[data-feed-item="standalone-turn"]')).not.toBeNull();
    expect(
      root.querySelector('[data-reply-card="reply_ui_standalone"][data-standalone-reply]')
    ).not.toBeNull();

    // Simulate navigating away to Chat (unmount <scion-page-voice>).
    el.remove();

    // Delayed correlated reply arrives while viewing Chat and plays to Completed.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'reply_ui_done',
        reply_to_message_id: 'dispatch_ui_1',
        sender: 'builder',
        project: 'alpha',
        summary: 'Build green.',
        arrival_seq: 2,
        playback_state: 'completed',
      })
    );

    // Return to /voice (remount <scion-page-voice> against the same singleton controller).
    const el2 = document.createElement('scion-page-voice') as ScionPageVoice;
    el2.controller = controller;
    document.body.appendChild(el2);
    mounted.push(el2);
    await el2.updateComplete;

    const root2 = el2.shadowRoot!;
    // No stale global error banner; reply shows Played in Previously played with linked question preserved.
    expect(root2.querySelector('.error-banner')).toBeNull();
    const completedCard = root2.querySelector(
      '[data-interactions-list] [data-reply-card="reply_ui_done"]'
    )!;
    expect(completedCard).not.toBeNull();
    expect(
      completedCard.querySelector('[data-dispatch-message-id="dispatch_ui_1"]')
    ).not.toBeNull();
    expect(completedCard.getAttribute('data-playback-state')).toBe('completed');
    expect(completedCard.textContent).toContain('Played');
  });

  it('restores sent-only dispatches and completed exchanges on reload with zero pending replies, hiding Play/Dismiss and using Sent to copy', async () => {
    repliesResponder = () =>
      Promise.resolve(new Response(JSON.stringify({ replies: [] }), { status: 200 }));
    interactionsResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            dispatches: [
              {
                messageId: 'disp-solo',
                dispatchedAt: '2026-06-01T12:05:00Z',
                recipientSlug: 'planner',
                projectSlug: 'alpha',
                accepted: true,
              },
              {
                messageId: 'disp-exch',
                dispatchedAt: '2026-06-01T12:00:00Z',
                recipientSlug: 'builder',
                projectSlug: 'alpha',
                accepted: true,
              },
            ],
            completedReplies: [
              {
                id: 'rep-comp-1',
                messageId: 'msg-comp-1',
                senderAgentSlug: 'builder',
                projectSlug: 'alpha',
                body: 'All checks passed.',
                state: 'acknowledged',
                ackReason: 'completed',
                createdAt: '2026-06-01T12:01:00Z',
                replyToMessageId: 'disp-exch',
                parent: {
                  messageId: 'disp-exch',
                  dispatchedAt: '2026-06-01T12:00:00Z',
                  recipientSlug: 'builder',
                  projectSlug: 'alpha',
                  accepted: true,
                },
              },
            ],
          }),
          { status: 200 }
        )
      );

    const { el, controller, sockets, audio } = await mountPage();
    const root = el.shadowRoot!;

    await vi.waitFor(() =>
      expect(
        root.querySelector('[data-feed-history] [data-feed-history-request="parent:disp-solo"]')
      ).not.toBeNull()
    );
    await el.updateComplete;

    // Silent mount: no WS, no mic, no offline pending-actions hint; Pending section shows empty.
    expect(sockets).toHaveLength(0);
    expect(audio.streams).toHaveLength(0);
    expect(root.querySelector('[data-interactions-pending-jump]')).toBeNull();
    expect(root.querySelector('[data-pending-hint="offline"]')).toBeNull();
    expect(root.querySelector('[data-voice-feed]')).toBeNull();

    // Sent-only hydrated accepted dispatch routes to History with "Sent to [recipient]" copy
    // (not "Delivered") and keeps ID out of primary copy.
    const soloEl = root.querySelector(
      '[data-feed-history] [data-feed-history-request="parent:disp-solo"]'
    )!;
    const soloBody = soloEl.querySelector('[data-feed-history-request-summary]')!.textContent ?? '';
    expect(soloBody).toContain('Sent to');
    expect(soloBody).toContain('planner');
    expect(soloBody).not.toContain('Delivered');
    expect(soloBody).not.toContain('disp-solo');
    expect(soloEl.querySelectorAll('button')).toHaveLength(0);

    // Restored completed exchange card appears in Previously played with linked question preserved,
    // and omits Play and Dismiss because reload-restored history is not in the live Hub session.
    const compCard = root.querySelector('[data-interactions-list] [data-reply-card="msg-comp-1"]')!;
    expect(compCard).not.toBeNull();
    expect(compCard.querySelector('[data-dispatch-message-id="disp-exch"]')).not.toBeNull();
    expect(compCard.getAttribute('data-playback-state')).toBe('completed');
    expect(compCard.textContent).toContain('All checks passed.');
    expect(compCard.querySelector('[data-reply-status="msg-comp-1"]')?.textContent?.trim()).toBe(
      'Played'
    );
    expect(compCard.querySelector('[data-reply-play-button="msg-comp-1"]')).toBeNull();
    expect(compCard.querySelector('[data-reply-dismiss-button="msg-comp-1"]')).toBeNull();

    // Connecting WS afterward does NOT send card.action(displayed) for hydrated completed history.
    await controller.connect();
    await el.updateComplete;
    const sentFrames = sockets[0].sent
      .filter((s): s is string => typeof s === 'string')
      .map((s) => JSON.parse(s) as { type: string; message_id?: string });
    expect(sentFrames.filter((m) => m.type === 'card.action')).toHaveLength(0);
  });

  it('keeps pending replies visible when history fetch fails, and keeps history visible when pending fetch fails', async () => {
    // 1. History fails (500), pending succeeds -> pending card still renders with live controls.
    repliesResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            replies: [
              {
                messageId: 'pending-1',
                senderAgentSlug: 'builder',
                projectSlug: 'alpha',
                body: 'Needs attention.',
                state: 'pending',
                createdAt: '2026-06-01T12:10:00Z',
              },
            ],
          }),
          { status: 200 }
        )
      );
    interactionsResponder = () => Promise.resolve(new Response('{}', { status: 500 }));

    const { el } = await mountPage();
    const root = el.shadowRoot!;
    await vi.waitFor(() =>
      expect(root.querySelector('[data-reply-card="pending-1"]')).not.toBeNull()
    );
    expect(root.querySelectorAll('[data-reply-card="pending-1"] button')).toHaveLength(2);

    // 2. Pending fails (500), history succeeds -> history card still renders read-only.
    repliesResponder = () => Promise.resolve(new Response('{}', { status: 500 }));
    interactionsResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            dispatches: [
              {
                messageId: 'disp-hist-only',
                dispatchedAt: '2026-06-01T12:00:00Z',
                recipientSlug: 'reviewer',
                projectSlug: 'alpha',
                accepted: true,
              },
            ],
            completedReplies: [],
          }),
          { status: 200 }
        )
      );

    const { el: el2 } = await mountPage();
    const root2 = el2.shadowRoot!;
    await vi.waitFor(() =>
      expect(
        root2.querySelector(
          '[data-feed-history] [data-feed-history-request="parent:disp-hist-only"]'
        )
      ).not.toBeNull()
    );
    // Pending section reports its own fetch error independently without hiding history.
    expect(root2.querySelector('[data-pending-state="error"]')).not.toBeNull();
  });

  it('retains accepted cards on voice_config_changed eviction, shows one actionable message, and reconnects fresh on first click', async () => {
    const { el, controller, sockets, audio } = await mountPage();
    const root = el.shadowRoot!;

    await controller.connect();
    // Receive an accepted dispatch receipt and a pending reply card.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req-1',
        outcome: 'accepted',
        message_id: 'msg-disp-1',
        recipient: 'builder',
        project: 'alpha',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-reply-1',
        reply_to_message_id: 'msg-disp-1',
        sender: 'builder',
        project: 'alpha',
        summary: 'Build succeeded.',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    await el.updateComplete;
    expect(root.querySelector('[data-dispatch-message-id="msg-disp-1"]')).not.toBeNull();
    expect(root.querySelector('[data-reply-card="msg-reply-1"]')).not.toBeNull();

    // Hub evicts active session with session.error(recoverable: false) + 1001("voice_config_changed").
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'voice_config_changed',
        message: 'voice session closed because hub voice configuration changed',
        recoverable: false,
      })
    );
    sockets[0].onclose?.({ code: 1001, reason: 'voice_config_changed' } as CloseEvent);
    await el.updateComplete;

    // Single actionable message, mic/playback off, accepted cards preserved.
    const banners = root.querySelectorAll('.error-banner');
    expect(banners).toHaveLength(1);
    expect(banners[0].textContent).toContain(
      'Voice settings changed. Select the microphone to reconnect.'
    );
    expect(controller.getState().micState).toBe('mic_off');
    expect(controller.getState().playbackActive).toBe(false);
    expect(audio.streams).toHaveLength(0);
    expect(root.querySelector('[data-dispatch-message-id="msg-disp-1"]')).not.toBeNull();
    expect(root.querySelector('[data-reply-card="msg-reply-1"]')).not.toBeNull();

    // First explicit reconnect opens a fresh session without stale session_id.
    await controller.connect();
    await el.updateComplete;
    expect(sockets).toHaveLength(2);
    const secondHello = JSON.parse(sockets[1].sent[0] as string) as Record<string, unknown>;
    expect(secondHello.type).toBe('session.hello');
    expect(secondHello).not.toHaveProperty('session_id');
    expect(root.querySelector('.error-banner')).toBeNull();
  });

  it('shows Open Voice settings link on unconfigured provider_error only for admin users', async () => {
    const { el, controller, sockets } = await mountPage();
    el.pageData = {
      path: '/voice',
      title: 'Voice',
      user: { id: 'u-admin', email: 'a@test', name: 'Admin', role: 'admin' },
    };
    const root = el.shadowRoot!;

    // Simulate pre-ready 1008 provider_error close.
    const connectPromise = controller.connect();
    await vi.waitFor(() => expect(sockets).toHaveLength(1));
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        code: 'provider_error',
        message: 'voice provider unconfigured',
        recoverable: false,
      })
    );
    sockets[0].onclose?.({ code: 1008, reason: 'provider_error' } as CloseEvent);
    await connectPromise;
    await el.updateComplete;

    const adminLink = root.querySelector('[data-admin-voice-link]') as HTMLAnchorElement | null;
    expect(adminLink).not.toBeNull();
    expect(adminLink?.getAttribute('href')).toBe('/admin/voice');

    // Non-admin user does not see the admin settings link.
    el.pageData = {
      path: '/voice',
      title: 'Voice',
      user: { id: 'u-member', email: 'm@test', name: 'Member', role: 'member' },
    };
    await el.updateComplete;
    expect(root.querySelector('[data-admin-voice-link]')).toBeNull();
  });

  it('shows a single intact notice banner without duplicating micOffReason when error is active, and shows micOffReason notice when no error is set', async () => {
    const listeners = new Set<(next: ReturnType<VoiceController['getState']>) => void>();
    const baseState: ReturnType<VoiceController['getState']> = {
      micState: 'mic_off',
      connectionState: 'disconnected',
      localListening: false,
      activeTrigger: null,
      sessionId: null,
      epoch: 0,
      playbackActive: false,
      error: {
        kind: 'protocol',
        message: 'Voice settings changed. Select the microphone to reconnect.',
        recoverable: true,
      },
      replyCards: [],
      hydration: 'ready',
      historyHydration: 'ready',
      receipts: [],
      captions: [],
      receiptWarnings: {},
      playbackMessageIds: {},
      catchupNotice: null,
      remainderNotices: {},
      catchupRecap: null,
      feedItems: [],
      midSpeechUnderruns: 0,
      inputMeter: null,
      turnPhase: 'idle',
      pendingTurns: 0,
      micOffReason:
        'Microphone stopped because the voice connection was lost. Select the microphone to listen again.',
      longMessageWarning: false,
      cardPlayStates: {},
      cardPlayAnnouncement: null,
      spokenConfirmGranted: true,
      spokenUnsupportedNotice: null,
      memoryStatus: null,
      memoryProposals: [],
      memoryAnnouncement: '',
    };

    const fakeController = {
      subscribe: (cb: (next: ReturnType<VoiceController['getState']>) => void) => {
        listeners.add(cb);
        cb(baseState);
        return () => listeners.delete(cb);
      },
      hydratePendingReplies: () => Promise.resolve(),
      hydrateInteractionHistory: () => Promise.resolve(),
      markCardDisplayed: vi.fn(),
      midSpeechUnderrunCount: 0,
      inputDiagnostics: null,
    } as unknown as VoiceController;

    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = fakeController;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;

    const root = el.shadowRoot!;
    // When error is present alongside micOffReason, only the single error banner renders.
    expect(root.querySelectorAll('.error-banner')).toHaveLength(1);
    expect(root.querySelector('.error-banner')?.textContent).toContain(
      'Voice settings changed. Select the microphone to reconnect.'
    );
    expect(root.querySelector('[data-mic-off-notice]')).toBeNull();

    // When error clears and only micOffReason is set, the full accessible status notice renders.
    for (const cb of listeners) {
      cb({
        ...baseState,
        error: null,
        micOffReason:
          'Microphone stopped because the tab was hidden. Select the microphone to listen again.',
      });
    }
    await el.updateComplete;
    expect(root.querySelector('.error-banner')).toBeNull();
    const notice = root.querySelector('[data-mic-off-notice]');
    expect(notice?.getAttribute('role')).toBe('status');
    expect(notice?.textContent?.trim()).toBe(
      'Microphone stopped because the tab was hidden. Select the microphone to listen again.'
    );
  });

  it('uses theme-aware semantic contrast tokens for error and notice banners', () => {
    const ctor = customElements.get('scion-page-voice') as typeof ScionPageVoice | undefined;
    expect(ctor).toBeDefined();
    const cssText = String(ctor!.styles);
    const errorBlock = cssText.match(/\.error-banner\s*\{[^}]*\}/)?.[0] ?? '';
    expect(errorBlock).toContain('var(--scion-error-text)');
    expect(errorBlock).toContain('var(--scion-error-bg)');
    expect(errorBlock).toContain('var(--scion-error-border)');
    expect(errorBlock).not.toContain('var(--scion-danger-600)');

    const noticeBlock = cssText.match(/\.notice-banner\s*\{[^}]*\}/)?.[0] ?? '';
    expect(noticeBlock).toContain('var(--scion-text)');
    expect(noticeBlock).not.toContain('var(--scion-text-muted)');

    const offerBlock = cssText.match(/\.offer-status\s*\{[^}]*\}/)?.[0] ?? '';
    expect(offerBlock).toContain('var(--scion-text)');
    expect(offerBlock).toContain('var(--scion-bg-subtle)');
    expect(offerBlock).not.toContain('var(--scion-error');
    expect(offerBlock).not.toContain('animation');
  });

  it('renders quiet role="status" catch-up and remainder offer notices without role="alert" or caption duplication', async () => {
    const { el, controller, sockets } = await mountPage();
    const connectP = controller.connect();
    sockets[0].ready();
    await connectP;

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_offer_a',
        sender: 'build-red',
        project: 'alpha',
        summary: 'Synthetic reply A.',
        arrival_seq: 1,
        playback_state: 'interrupted',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_offer_b',
        sender: 'build-blue',
        project: 'alpha',
        summary: 'Synthetic reply B.',
        arrival_seq: 2,
        playback_state: 'pending',
      })
    );

    // Suppressed catch-up offer -> quiet inline role="status" above feed, no role="alert".
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_cu_ui',
        seq: 1,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_offer_a', 'msg_offer_b'],
      })
    );
    await el.updateComplete;

    const root = el.shadowRoot!;
    const catchupEl = root.querySelector('[data-offer-kind="catchup_offer"]');
    expect(catchupEl).not.toBeNull();
    expect(catchupEl?.getAttribute('role')).toBe('status');
    expect(catchupEl?.getAttribute('aria-live')).toBe('polite');
    expect(catchupEl?.textContent?.trim()).toBe(
      'You have 2 replies waiting. Select a reply to play it.'
    );
    expect(root.querySelector('.error-banner')).toBeNull();
    expect(root.querySelector('[role="alert"]')).toBeNull();
    expect(root.querySelectorAll('ul[aria-label="Reply captions"]')).toHaveLength(0);

    // Suppressed remainder offer -> quiet inline role="status" inside card A above actions.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_rem_ui',
        seq: 2,
        text: 'Playback paused. Select Play to hear the reply from build red again.',
        final: true,
        offer_kind: 'remainder_offer',
        message_ids: ['msg_offer_a'],
      })
    );
    await el.updateComplete;

    const cardA = root.querySelector('[data-reply-card="msg_offer_a"]')!;
    const remainderEl = cardA.querySelector('[data-offer-kind="remainder_offer"]');
    expect(remainderEl).not.toBeNull();
    expect(remainderEl?.getAttribute('role')).toBe('status');
    expect(remainderEl?.getAttribute('aria-live')).toBe('polite');
    expect(remainderEl?.textContent?.trim()).toBe(
      'Playback paused. Select Play to hear the reply from build red again.'
    );
    // Play button remains enabled while connected; no false speech_failed state.
    const playBtnA = cardA.querySelector('button.secondary-button') as HTMLButtonElement;
    expect(playBtnA.disabled).toBe(false);
    expect(cardA.querySelector('[data-reply-speech-failed]')).toBeNull();

    // Clicking Play on card A clears remainder notice and updates catch-up count 2 -> 1.
    playBtnA.click();
    await el.updateComplete;
    expect(cardA.querySelector('[data-offer-kind="remainder_offer"]')).toBeNull();
    expect(root.querySelector('[data-offer-kind="catchup_offer"]')?.textContent?.trim()).toBe(
      'You have 1 reply waiting. Select a reply to play it.'
    );

    // Clicking Dismiss on card B clears catch-up notice completely after HTTP ack.
    repliesResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            revision: 1,
            total_pending_count: 1,
            replies: [
              {
                id: 'rep_offer_b',
                messageId: 'msg_offer_b',
                senderAgentSlug: 'agent-b',
                body: 'Offer B',
                state: 'pending',
                createdAt: '2026-06-01T10:01:00Z',
              },
            ],
          }),
          { status: 200 }
        )
      );
    const cardB = root.querySelector('[data-reply-card="msg_offer_b"]')!;
    const dismissBtnB = cardB.querySelector(
      '[data-reply-dismiss-button="msg_offer_b"]'
    ) as HTMLButtonElement;
    dismissBtnB.click();
    await vi.waitFor(() =>
      expect(root.querySelector('[data-offer-kind="catchup_offer"]')).toBeNull()
    );
  });

  it('shows immediate Preparing audio… feedback, keeps focus stable via aria-disabled/aria-busy, and re-announces repeated failures', async () => {
    const { el, controller, sockets, audio } = await mountPage();
    await controller.connect();
    const root = el.shadowRoot!;

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_fail_ui',
        sender: 'build-agent',
        project: 'demo',
        summary: 'Synthetic reply text stays readable.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
      })
    );
    await el.updateComplete;

    const playBtn = root.querySelector('[data-reply-play-button="m_fail_ui"]') as HTMLButtonElement;
    expect(playBtn).not.toBeNull();
    playBtn.focus();
    playBtn.click();
    await el.updateComplete;
    await el.updateComplete;

    // Immediately shows Preparing audio…, aria-disabled/aria-busy without native disabled, focus preserved.
    expect(playBtn.disabled).toBe(false);
    expect(playBtn.getAttribute('aria-disabled')).toBe('true');
    expect(playBtn.getAttribute('aria-busy')).toBe('true');
    expect(playBtn.textContent?.trim()).toBe('Preparing…');
    expect(playBtn.getAttribute('aria-describedby')).toBe('reply-play-status-m_fail_ui');
    expect(root.querySelector('[data-reply-play-status="m_fail_ui"]')?.textContent).toContain(
      'Preparing audio…'
    );
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe(
      'Preparing audio…'
    );
    expect(audio.streams).toHaveLength(0);

    // Repeat tap while preparing is ignored.
    playBtn.click();
    const selectedSent = sockets[0].sent
      .filter((s): s is string => typeof s === 'string')
      .map((s) => JSON.parse(s) as { type: string; action?: string; message_id?: string })
      .filter((m) => m.type === 'card.action' && m.action === 'selected');
    expect(selectedSent).toHaveLength(1);

    // First failure -> exact copy + Try again + written reply preserved.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_fail_ui',
        sender: 'build-agent',
        project: 'demo',
        summary: 'Synthetic reply text stays readable.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
      })
    );
    await el.updateComplete;
    await el.updateComplete;

    expect(playBtn.textContent?.trim()).toBe('Try again');
    expect(playBtn.getAttribute('aria-disabled')).toBe('false');
    expect(playBtn.getAttribute('aria-busy')).toBe('false');
    expect(root.querySelector('[data-reply-play-status="m_fail_ui"]')?.textContent?.trim()).toBe(
      'Audio still unavailable. You can read the reply here.'
    );
    expect(root.querySelector('[data-reply-play-status="m_fail_ui"]')?.getAttribute('role')).toBe(
      'status'
    );
    expect(root.querySelector('[data-reply-card="m_fail_ui"] .item-body')?.textContent).toBe(
      'Synthetic reply text stays readable.'
    );
    // Failure copy is owned by the inline role="status" element and not duplicated in [data-card-play-announcer].
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).not.toBe(
      'Audio still unavailable. You can read the reply here.'
    );
  });

  it('offers a single mic-free Reconnect button above the feed when disconnected with live replies', async () => {
    const { el, controller, sockets, audio } = await mountPage();
    await controller.connect();
    const root = el.shadowRoot!;

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_off_1',
        sender: 'qa-agent',
        project: 'demo',
        summary: 'Synthetic offline reply.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
      })
    );
    await el.updateComplete;

    // Drop transport -> offline notice with single Reconnect button; Play & Dismiss disabled.
    sockets[0].onclose?.({ code: 1006, reason: 'network_drop' } as CloseEvent);
    await el.updateComplete;

    const reconnectBtns = root.querySelectorAll('[data-voice-reconnect]');
    expect(reconnectBtns).toHaveLength(1);
    expect(reconnectBtns[0].textContent?.trim()).toBe('Reconnect');
    // The top control is the only connection action; the feed notice only points to it.
    expect(
      Array.from(root.querySelectorAll('button')).filter((b) =>
        /^(re)?connect$/i.test(b.textContent?.trim() ?? '')
      )
    ).toHaveLength(1);
    expect(root.querySelector('.offline-feed-notice button')).toBeNull();
    // One instruction only: the banner carries the Reconnect copy, the feed notice is suppressed.
    expect(root.querySelector('.offline-feed-notice')).toBeNull();
    // The neutral Live disconnected status replaces the generic connection-lost alert.
    expect(root.querySelector('[data-error-kind]')).toBeNull();
    expect(root.querySelectorAll('[data-live-disconnected]')).toHaveLength(1);
    expect(root.textContent).not.toContain('toolbar microphone');
    // The connection state is announced once in the feed notice, not per failed card.
    expect(root.querySelector('[data-reply-play-status="m_off_1"]')?.textContent?.trim()).toBe(
      'Unable to play audio for this reply. Text summary is preserved above.'
    );
    expect(root.textContent).not.toContain('Reconnect to play this reply');
    expect(
      (root.querySelector('[data-reply-play-button="m_off_1"]') as HTMLButtonElement).disabled
    ).toBe(true);
    // Dismiss remains enabled via HTTP ack when WS is disconnected.
    expect(
      (root.querySelector('[data-reply-dismiss-button="m_off_1"]') as HTMLButtonElement).disabled
    ).toBe(false);

    // Click Reconnect -> reconnects WS with zero mic activation and zero auto-replay.
    (reconnectBtns[0] as HTMLButtonElement).click();
    await vi.waitFor(() => expect(controller.getState().connectionState).toBe('connected'));
    await el.updateComplete;

    expect(sockets).toHaveLength(2);
    expect(audio.streams).toHaveLength(0);
    expect(root.querySelector('[data-voice-reconnect]')).toBeNull();
    const sent2 = sockets[1].sent
      .filter((s): s is string => typeof s === 'string')
      .map((s) => JSON.parse(s) as { type: string; action?: string });
    expect(sent2.some((m) => m.type === 'card.action' && m.action === 'selected')).toBe(false);
  });

  it('renders grouped catch-up recap banner, exact status labels, Summarized badge gating, and focus recovery', async () => {
    const audio = new StubAudioEngine();
    const sockets: StubSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        wsFactory: () => {
          const s = new StubSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
      autoTurnsEnabled: () => false,
    });
    vi.spyOn(controller, 'hydratePendingReplies').mockResolvedValue();
    vi.spyOn(controller, 'hydrateInteractionHistory').mockResolvedValue();

    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = controller;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;

    const connectP = controller.connect();
    const sock = sockets[0];
    sock.ready();
    await connectP;

    const garden = [
      { id: 'msg_1', seq: 1, summary: 'Basil for the window.' },
      { id: 'msg_2', seq: 2, summary: 'Mint for the patio.' },
      { id: 'msg_3', seq: 3, summary: 'Thyme for the border.' },
    ];
    for (const item of garden) {
      sock.receive(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: item.id,
          sender: 'garden-planner',
          project: 'yard',
          summary: item.summary,
          arrival_seq: item.seq,
          playback_state: 'pending',
        })
      );
    }

    // Start playing recap.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_ui_1',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: ['msg_1', 'msg_2', 'msg_3'],
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_ui_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_ui_1',
        recap_status: 'playing',
        message_ids: ['msg_1', 'msg_2', 'msg_3'],
      })
    );
    await el.updateComplete;

    const root = el.shadowRoot!;
    const banner = root.querySelector('[data-catchup-recap]');
    expect(banner).not.toBeNull();
    expect(banner?.getAttribute('data-recap-status')).toBe('playing');
    expect(root.querySelector('[data-recap-status-pill]')?.textContent?.trim()).toBe('Playing');
    expect(root.querySelector('[data-recap-live-status]')?.getAttribute('role')).toBe('status');
    expect(root.querySelector('[data-recap-live-status]')?.textContent?.trim()).toBe(
      'Catch-up summary playing'
    );
    // Stop is visible while playing; Hide is NOT rendered while playing.
    expect(root.querySelector('[data-recap-stop]')).not.toBeNull();
    expect(root.querySelector('[data-recap-hide]')).toBeNull();
    // Summarized badge is NOT shown while playing.
    expect(root.querySelectorAll('[data-recap-badge="summarized"]')).toHaveLength(0);
    // No duplicated captions inside source cards.
    expect(root.querySelectorAll('.reply-card .caption-item')).toHaveLength(0);

    // Complete recap -> Summarized badge appears on all 3 unplayed source cards; Hide appears.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_ui_2',
        seq: 2,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_ui_1',
        recap_status: 'completed',
        message_ids: ['msg_1', 'msg_2', 'msg_3'],
      })
    );
    await el.updateComplete;
    expect(root.querySelector('[data-recap-status-pill]')?.textContent?.trim()).toBe(
      'Summary complete'
    );
    expect(root.querySelector('[data-recap-stop]')).toBeNull();
    expect(root.querySelector('[data-recap-hide]')).not.toBeNull();
    expect(root.querySelectorAll('[data-recap-badge="summarized"]')).toHaveLength(3);

    // Dismissing card #1 via HTTP ack clears the stale combined recap banner and moves focus to card #2.
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/ack')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'rep_1',
                message_id: 'msg_1',
                state: 'acknowledged',
                outcome: 'dismissed',
                revision: 2,
              }),
              { status: 200 }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              revision: 1,
              total_pending_count: 3,
              replies: [
                {
                  id: 'rep_1',
                  messageId: 'msg_1',
                  senderAgentSlug: 'garden-planner',
                  body: 'Basil',
                  state: 'pending',
                  createdAt: '2026-06-01T10:00:00Z',
                },
              ],
            }),
            { status: 200 }
          )
        );
      })
    );
    const card1Dismiss = root.querySelector<HTMLButtonElement>(
      '[data-reply-dismiss-button="msg_1"]'
    );
    expect(card1Dismiss).not.toBeNull();
    card1Dismiss!.focus();
    card1Dismiss!.click();
    await vi.waitFor(() => expect(root.querySelector('[data-catchup-recap]')).toBeNull());
    await el.updateComplete;
    const card2Play = root.querySelector<HTMLButtonElement>('[data-reply-play-button="msg_2"]');
    expect(root.activeElement).toBe(card2Play);

    // Count-only fallback renders "Replies waiting" (never labeled as a summary).
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_ui_3',
        seq: 3,
        text: 'You have 2 replies waiting from garden planner in the yard project. Select a reply to play it.',
        final: true,
        recap_id: 'recap_ui_2',
        recap_status: 'count_only',
        message_ids: ['msg_2', 'msg_3'],
      })
    );
    await el.updateComplete;
    expect(root.querySelector('[data-recap-status-pill]')?.textContent?.trim()).toBe(
      'Replies waiting'
    );
    expect(root.querySelector('.catchup-recap-title')?.textContent?.trim()).toBe(
      'Replies waiting · 2 replies'
    );
    expect(root.querySelector('[data-catchup-recap]')?.getAttribute('aria-label')).toBe(
      'Replies waiting'
    );

    // Reduced-motion media query is present in component styles.
    const ctor = customElements.get('scion-page-voice') as typeof ScionPageVoice;
    expect(String(ctor.styles)).toContain('prefers-reduced-motion: reduce');
    controller.destroyForTests();
  });

  it('renders Voice memory status states, save preview card, and separate Used memory chip with invalidation', async () => {
    const listeners = new Set<(next: ReturnType<VoiceController['getState']>) => void>();
    const retryMemory = vi.fn();
    const cancelMemoryProposal = vi.fn();
    const saveMemoryProposal = vi.fn();
    const setMemoryProposalScope = vi.fn();

    const makeState = (
      overrides: Partial<ReturnType<VoiceController['getState']>> = {}
    ): ReturnType<VoiceController['getState']> => ({
      micState: 'mic_off',
      connectionState: 'connected',
      localListening: false,
      activeTrigger: null,
      sessionId: 'vs_mem',
      epoch: 1,
      playbackActive: false,
      error: null,
      replyCards: [],
      hydration: 'ready',
      historyHydration: 'ready',
      receipts: [],
      captions: [],
      receiptWarnings: {},
      playbackMessageIds: {},
      catchupNotice: null,
      remainderNotices: {},
      catchupRecap: null,
      recallNegotiated: true,
      recallFocusGranted: false,
      replyRendererNegotiated: false,
      focusedMessageId: null,
      focusNotice: null,
      cardPlayStates: {},
      cardPlayAnnouncement: null,
      spokenConfirmGranted: true,
      spokenUnsupportedNotice: null,
      diagnostics: {
        schema_version: 1,
        build: 'test',
        provider_family: 'simulator',
        activation_mode: 'manual',
        currentAttempt: null,
        lastFailedAttempt: null,
        attempts: [],
        totalAttemptCount: 0,
      },
      feedItems: [
        {
          kind: 'standalone_turn',
          id: 'turn:utt_1',
          utteranceId: 'utt_1',
          captions: [
            {
              epoch: 1,
              spanId: 'cap_1',
              speaker: 'assistant',
              text: 'Atlas said the report is ready.',
              final: true,
              interrupted: false,
              seq: 1,
              utteranceId: 'utt_1',
            },
          ],
          memoryUsed: [
            {
              ref: {
                entry_id: 'e-91',
                kind: 'alias',
                key: 'release team',
                value: 'Atlas',
                scope: 'global',
                scope_label: 'Global',
                display_label: 'release team → Atlas',
              },
              invalidated: false,
            },
          ],
          answer: {
            utteranceId: 'utt_1',
            checkingVisible: false,
            receivedAtMs: 1000,
            orderSeq: 1,
            message: {
              v: 1,
              type: 'answer.source',
              epoch: 1,
              utterance_id: 'utt_1',
              state: 'verified',
              answer_kind: 'recall',
              as_of: '2026-12-22T14:15:00Z',
              sources: [
                {
                  ref: 's1',
                  kind: 'reply',
                  label: 'Atlas · Alpha',
                  agent: 'Atlas',
                  project: 'Alpha',
                  recorded_at: '2026-12-22T14:10:00Z',
                },
              ],
            },
          },
          sortTimestampMs: 1000,
          sortOrderSeq: 1,
        },
      ],
      midSpeechUnderruns: 0,
      inputMeter: null,
      turnPhase: 'idle',
      pendingTurns: 0,
      micOffReason: null,
      longMessageWarning: false,
      memoryStatus: {
        state: 'degraded_slow',
        memoryVersion: 2,
        loadedCount: 0,
        savedCount: 3,
        retrying: false,
      },
      memoryProposals: [
        {
          proposal: {
            v: 1,
            type: 'memory.proposal',
            epoch: 1,
            proposal_id: 'prop-1',
            proposal_memory_version: 2,
            kind: 'alias',
            key: 'release team',
            value: 'Atlas',
            display_text: 'By release team I mean Atlas',
            scope: 'project',
            project_id: 'proj-1',
            project_label: 'Alpha',
            at_limit: false,
          },
          selectedScope: 'project',
          status: 'pending',
        },
      ],
      memoryAnnouncement: '',
      ...overrides,
    });

    const fakeController = {
      subscribe: (cb: (next: ReturnType<VoiceController['getState']>) => void) => {
        listeners.add(cb);
        cb(makeState());
        return () => listeners.delete(cb);
      },
      hydratePendingReplies: () => Promise.resolve(),
      hydrateInteractionHistory: () => Promise.resolve(),
      markCardDisplayed: vi.fn(),
      retryMemory,
      cancelMemoryProposal,
      saveMemoryProposal,
      setMemoryProposalScope,
      midSpeechUnderrunCount: 0,
      inputDiagnostics: null,
    } as unknown as VoiceController;

    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = fakeController;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;

    const root = el.shadowRoot!;
    // Slow read banner + Retry memory
    expect(root.querySelector('[data-memory-status="degraded_slow"]')?.textContent).toContain(
      'Memory took too long to load. This session is running without saved memory.'
    );
    (root.querySelector('[data-retry-memory]') as HTMLButtonElement).click();
    expect(retryMemory).toHaveBeenCalledTimes(1);

    // Save preview card + scope switch + save/cancel
    const proposalCard = root.querySelector('[data-memory-proposal="prop-1"]');
    expect(proposalCard?.textContent).toContain('Remember ‘release team’ as Atlas?');
    (proposalCard?.querySelector('[data-proposal-scope-switch]') as HTMLButtonElement).click();
    expect(setMemoryProposalScope).toHaveBeenCalledWith('prop-1', 'global');
    (proposalCard?.querySelector('[data-proposal-save]') as HTMLButtonElement).click();
    expect(saveMemoryProposal).toHaveBeenCalledWith('prop-1');

    // Separate Used memory chip above Source block
    const chip = root.querySelector('[data-used-memory-chip="e-91"]') as HTMLAnchorElement;
    expect(chip.tagName).toBe('A');
    expect(chip.getAttribute('href')).toBe('/profile/voice?tab=memory&entry=e-91');
    expect(chip.getAttribute('aria-label')).toBe(
      'Used memory: release team means Atlas. Edit in Profile.'
    );
    expect(chip.textContent?.trim()).toBe('Used memory · release team → Atlas');
    expect(root.querySelector('.answer-block')?.textContent).toContain('Atlas');

    // Emit paused status + invalidated chip -> chip becomes muted non-clickable span while Source stays intact
    for (const cb of listeners) {
      cb(
        makeState({
          memoryStatus: {
            state: 'paused',
            memoryVersion: 3,
            loadedCount: 0,
            savedCount: 3,
            retrying: false,
          },
          feedItems: [
            {
              ...(makeState().feedItems[0] as Extract<
                ReturnType<VoiceController['getState']>['feedItems'][number],
                { kind: 'standalone_turn' }
              >),
              memoryUsed: [
                {
                  ref: {
                    entry_id: 'e-91',
                    kind: 'alias',
                    key: 'release team',
                    value: 'Atlas',
                    scope: 'global',
                    scope_label: 'Global',
                    display_label: 'release team → Atlas',
                  },
                  invalidated: true,
                },
              ],
            },
          ],
        })
      );
    }
    await el.updateComplete;
    expect(root.querySelector('[data-memory-status="paused"]')?.textContent?.trim()).toBe(
      'Memory paused'
    );
    const invalidatedChip = root.querySelector('[data-used-memory-chip="e-91"]') as HTMLElement;
    expect(invalidatedChip.tagName).toBe('SPAN');
    expect(invalidatedChip.textContent?.trim()).toBe('Memory no longer available');
    expect(root.querySelector('.answer-block')?.textContent).toContain('Atlas');
  });

  describe('page controls', () => {
    const patchCalls: Array<{ url: string; body: Record<string, unknown> }> = [];
    let patchResponder: () => Promise<Response> = () =>
      Promise.resolve(new Response('{}', { status: 200 }));

    async function mountControls() {
      const result = await mountPage();
      const base = vi.mocked(fetch).getMockImplementation()!;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          if (init?.method === 'PATCH') {
            const url =
              typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
            patchCalls.push({
              url,
              body: JSON.parse(init.body as string) as Record<string, unknown>,
            });
            return patchResponder();
          }
          return base(input, init);
        })
      );
      result.el.pageData = { user: { id: 'user-1' } } as unknown as ScionPageVoice['pageData'];
      await result.el.updateComplete;
      return result;
    }

    afterEach(() => {
      patchCalls.length = 0;
      patchResponder = () => Promise.resolve(new Response('{}', { status: 200 }));
    });

    const action = (el: ScionPageVoice) =>
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-voice-connection-action]')!;
    const current = (el: ScionPageVoice) =>
      Array.from(el.shadowRoot!.querySelectorAll('[data-voice-key] [data-current="true"]')).map(
        (n) => n.getAttribute('data-dot-state')
      );

    it('shows the four-entry key with exactly one current marker', async () => {
      const { el } = await mountControls();
      const items = el.shadowRoot!.querySelectorAll('[data-voice-key] li');
      expect(Array.from(items).map((i) => i.querySelector('.key-label')!.textContent)).toEqual([
        'Disconnected',
        'Connected',
        'Listening',
        'Sending audio',
      ]);
      expect(current(el)).toEqual(['disconnected']);
      expect(el.shadowRoot!.querySelector('[data-current="true"] .sr-only')?.textContent).toContain(
        'current'
      );
      expect(el.shadowRoot!.querySelector('[data-copy-diagnostics]')).not.toBeNull();
    });

    it('connects and disconnects with the microphone off and no permission request', async () => {
      const { el, controller, audio, sockets } = await mountControls();
      expect(action(el).textContent?.trim()).toBe('Connect');
      action(el).click();
      await vi.waitFor(() => expect(controller.getState().connectionState).toBe('connected'));
      await el.updateComplete;
      expect(action(el).textContent?.trim()).toBe('Disconnect');
      expect(current(el)).toEqual(['connected']);

      action(el).click();
      await el.updateComplete;
      expect(controller.getState().connectionState).toBe('disconnected');
      expect(action(el).textContent?.trim()).toBe('Connect');
      expect(current(el)).toEqual(['disconnected']);
      expect(sockets).toHaveLength(1);
      expect(audio.streams).toHaveLength(0);
      expect(
        sockets[0].sent.every((m) => typeof m !== 'string' || !m.includes('input.start'))
      ).toBe(true);
      expect(el.shadowRoot!.querySelector('.error-banner')).toBeNull();
    });

    it('treats Disconnect during a pending connect as silent', async () => {
      const { controller } = await mountControls();
      const pending = new VoiceController({
        audioEngine: new StubAudioEngine(),
        wsOptions: {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: () => new StubSocket() as unknown as WebSocket,
        },
      });
      controllers.push(pending);
      const attempt = pending.connect();
      expect(pending.getState().connectionState).toBe('connecting');
      pending.disconnect();
      await attempt;
      expect(pending.getState().connectionState).toBe('disconnected');
      expect(pending.getState().error).toBeNull();
      expect(controller.getState().error).toBeNull();
    });

    it('saves only the activation mode and updates both surfaces', async () => {
      const { el } = await mountControls();
      const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-voice-mode-select]')!;
      select.value = 'toggle_talk';
      select.dispatchEvent(new Event('change'));
      await vi.waitFor(() => expect(getVoicePreferences().mode).toBe('toggle_talk'));
      expect(patchCalls).toHaveLength(1);
      expect(patchCalls[0].url).toContain('/api/v1/users/user-1');
      expect(patchCalls[0].body).toEqual({ preferences: { voiceMode: 'toggle_talk' } });
      await el.updateComplete;
      expect(el.shadowRoot!.querySelector('[data-mode-announcer]')?.textContent).toContain(
        'Press-to-toggle'
      );
    });

    it('reverts the selector and reports a failed save', async () => {
      patchResponder = () =>
        Promise.resolve(
          new Response(JSON.stringify({ error: { message: 'nope' } }), { status: 500 })
        );
      const { el } = await mountControls();
      const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-voice-mode-select]')!;
      select.value = 'hotword';
      select.dispatchEvent(new Event('change'));
      await vi.waitFor(() =>
        expect(el.shadowRoot!.querySelector('[data-mode-error]')).not.toBeNull()
      );
      await el.updateComplete;
      expect(getVoicePreferences().mode).toBe('push_to_talk');
      expect(
        el.shadowRoot!.querySelector<HTMLSelectElement>('[data-voice-mode-select]')!.value
      ).toBe('push_to_talk');
    });

    it('serializes rapid changes so the last choice wins', async () => {
      const releases: Array<() => void> = [];
      patchResponder = () =>
        new Promise<Response>((r) => releases.push(() => r(new Response('{}', { status: 200 }))));
      const { el } = await mountControls();
      const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-voice-mode-select]')!;
      for (const v of ['toggle_talk', 'hotword', 'toggle_talk', 'push_to_talk']) {
        select.value = v;
        select.dispatchEvent(new Event('change'));
      }
      await vi.waitFor(() => expect(patchCalls).toHaveLength(1));
      expect(patchCalls[0].body).toEqual({ preferences: { voiceMode: 'toggle_talk' } });
      releases.shift()!();
      await vi.waitFor(() => expect(patchCalls).toHaveLength(2));
      expect(patchCalls[1].body).toEqual({ preferences: { voiceMode: 'push_to_talk' } });
      releases.shift()!();
      await vi.waitFor(() => expect(getVoicePreferences().mode).toBe('push_to_talk'));
    });

    it('ignores a save result that lands after an account switch', async () => {
      let release!: () => void;
      patchResponder = () =>
        new Promise<Response>((r) => (release = () => r(new Response('{}', { status: 200 }))));
      const { el } = await mountControls();
      const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-voice-mode-select]')!;
      select.value = 'toggle_talk';
      select.dispatchEvent(new Event('change'));
      await vi.waitFor(() => expect(patchCalls).toHaveLength(1));
      el.pageData = { user: { id: 'user-2' } } as unknown as ScionPageVoice['pageData'];
      await el.updateComplete;
      release();
      await new Promise((r) => setTimeout(r, 20));
      expect(getVoicePreferences().mode).toBe('push_to_talk');
    });

    it('saves the new account choice when it is made while the old save is in flight', async () => {
      const releases: Array<() => void> = [];
      patchResponder = () =>
        new Promise<Response>((r) => releases.push(() => r(new Response('{}', { status: 200 }))));
      const { el } = await mountControls();
      const pick = (v: string): void => {
        const sel = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-voice-mode-select]')!;
        sel.value = v;
        sel.dispatchEvent(new Event('change'));
      };
      pick('toggle_talk');
      await vi.waitFor(() => expect(patchCalls).toHaveLength(1));
      el.pageData = { user: { id: 'user-2' } } as unknown as ScionPageVoice['pageData'];
      await el.updateComplete;
      pick('hotword');
      await vi.waitFor(() => expect(patchCalls).toHaveLength(2));
      expect(patchCalls[1].url).toContain('/api/v1/users/user-2');
      expect(patchCalls[1].body).toEqual({ preferences: { voiceMode: 'hotword' } });
      // The old account's response lands late and must change nothing.
      releases[0]();
      await new Promise((r) => setTimeout(r, 20));
      expect(getVoicePreferences().mode).toBe('push_to_talk');
      releases[1]();
      await vi.waitFor(() => expect(getVoicePreferences().mode).toBe('hotword'));
      await el.updateComplete;
      expect(
        el.shadowRoot!.querySelector('[data-voice-mode-select]')!.getAttribute('aria-busy')
      ).toBe('false');
    });

    it('explains a saved but unavailable mode without arming the microphone', async () => {
      setVoicePreferences({ mode: 'hotword' });
      const { el, audio } = await mountControls();
      expect(el.shadowRoot!.querySelector('[data-mode-limit]')?.textContent).toContain(
        'Hotword is unavailable'
      );
      expect(audio.streams).toHaveLength(0);
    });
  });

  it('hides Discuss this and In focus when recall_focus_v1 is not echoed and shows them when echoed', async () => {
    const { el, sockets } = await mountPage({ autoReady: false });
    const connectPromise = el.controller!.connect();
    await vi.waitFor(() => expect(sockets.length).toBeGreaterThan(0));
    sockets[0].onopen?.(new Event('open'));
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_no_focus_cap',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await connectPromise;
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_focus_1',
        sender: 'designer',
        project: 'alpha',
        summary: 'Ready by three.',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );

    const root = el.shadowRoot!;
    await vi.waitFor(() =>
      expect(root.querySelector('[data-reply-card="msg_focus_1"]')).not.toBeNull()
    );
    expect(root.querySelector('[data-discuss="msg_focus_1"]')).toBeNull();
    expect(root.querySelector('[data-in-focus]')).toBeNull();
    expect(root.querySelector('[data-focus-bar]')).toBeNull();

    // Reconnect with recall_focus_v1 echoed -> Discuss this appears and toggles In focus.
    sockets[0].close(1006, 'drop');
    const connectPromise2 = el.controller!.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    sockets[1].onopen?.(new Event('open'));
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_with_focus_cap',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'recall_focus_v1'],
      })
    );
    await connectPromise2;

    await vi.waitFor(() =>
      expect(root.querySelector('[data-discuss="msg_focus_1"]')).not.toBeNull()
    );
    root.querySelector<HTMLButtonElement>('[data-discuss="msg_focus_1"]')!.click();
    await vi.waitFor(() => expect(root.querySelector('[data-in-focus]')).not.toBeNull());
    expect(root.querySelector('[data-focus-bar]')).not.toBeNull();
  });

  it('renders Spoken summary beside its separate caption and Play summary / Read full reply / Dismiss with sender-context aria-labels', async () => {
    const originalBody =
      'No agents are pending cleanup. Historical agents from earlier runs: `garden-planner` ' +
      '(2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78), `patio-scheduler`, and `border-helper`. ' +
      'Note: `patio-scheduler` still needs a manual log check before Friday.';
    const summaryText =
      'The coordinator says no agents are waiting for cleanup, though patio scheduler still needs a manual log check before Friday. Technical details are in the written reply.';
    const fullText =
      'Reply from coordinator. No agents are pending cleanup. Historical agents from earlier runs: garden planner, patio scheduler, and border helper. Note: patio scheduler still needs a manual log check before Friday. Technical details are in the written reply.';

    const { el, controller, sockets } = await mountPage({ autoReady: false });
    const connectPromise = controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBeGreaterThan(0));
    const sock = sockets[sockets.length - 1];
    sock.onopen?.(new Event('open'));
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_rr_ui_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        play_retry_v1: true,
        reply_renderer_v1: true,
      })
    );
    await connectPromise;

    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_rr_1',
        sender: 'coordinator',
        project: 'scion',
        summary: originalBody,
        arrival_seq: 1,
        playback_state: 'completed',
        has_summary: true,
        active_rendition: 'summary',
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_rr_sum',
        stream_id: 1,
        generation: 1,
        message_ids: ['m_rr_1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        rendition: 'summary',
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_rr_sum',
        seq: 1,
        text: summaryText,
        final: true,
        playback_id: 'pb_rr_sum',
        rendition: 'summary',
      })
    );
    await el.updateComplete;
    const root = el.shadowRoot!;

    // Full original reply is byte-identical above the Spoken summary caption.
    expect(root.querySelector('[data-reply-original-body="m_rr_1"]')?.textContent).toBe(
      originalBody
    );
    // Spoken summary label stays visible beside its separate caption after playback.
    expect(
      root.querySelector('[data-caption-rendition-label="summary"]')?.textContent?.trim()
    ).toBe('Summary caption'); // stream not yet acknowledged as completed
    expect(root.querySelector('[data-caption-text="cap_rr_sum"]')?.textContent).toBe(summaryText);
    // Caption list does NOT carry aria-live (avoids duplicate screen reader reading).
    expect(root.querySelector('ul.caption-list')?.getAttribute('aria-live')).toBeNull();

    // Native buttons with sender context in aria-label.
    const playSummaryBtn = root.querySelector(
      '[data-reply-play-summary-button="m_rr_1"]'
    ) as HTMLButtonElement;
    const readFullBtn = root.querySelector(
      '[data-reply-read-full-button="m_rr_1"]'
    ) as HTMLButtonElement;
    expect(playSummaryBtn.tagName).toBe('BUTTON');
    expect(readFullBtn.tagName).toBe('BUTTON');
    // Completed cards sit in Previously played and do not render a per-card Dismiss button.
    expect(root.querySelector('[data-reply-dismiss-button="m_rr_1"]')).toBeNull();
    expect(playSummaryBtn.textContent?.trim()).toBe('Play summary');
    expect(playSummaryBtn.getAttribute('aria-label')).toBe('Play summary from coordinator');
    expect(readFullBtn.textContent?.trim()).toBe('Read full reply');
    expect(readFullBtn.getAttribute('aria-label')).toBe('Read full reply from coordinator');

    // Activating Read full reply keeps focus (no native disabled), sets aria-busy/aria-disabled,
    // sends rendition: 'full', and switches caption to Full reply caption.
    readFullBtn.focus();
    readFullBtn.click();
    await el.updateComplete;
    expect(readFullBtn.disabled).toBe(false);
    expect(readFullBtn.getAttribute('aria-disabled')).toBe('true');
    expect(readFullBtn.getAttribute('aria-busy')).toBe('true');

    const sentFull = sock.sent
      .filter((s): s is string => typeof s === 'string')
      .map((s) => JSON.parse(s) as Record<string, unknown>)
      .find(
        (m) =>
          m.type === 'card.action' &&
          m.action === 'selected' &&
          m.message_id === 'm_rr_1' &&
          m.rendition === 'full'
      );
    expect(sentFull).toBeDefined();

    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_rr_full',
        stream_id: 1,
        generation: 2,
        message_ids: ['m_rr_1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        attempt_id: String(sentFull?.attempt_id),
        rendition: 'full',
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_rr_full',
        seq: 1,
        text: fullText,
        final: true,
        playback_id: 'pb_rr_full',
        attempt_id: String(sentFull?.attempt_id),
        rendition: 'full',
      })
    );
    await el.updateComplete;

    expect(root.querySelector('[data-caption-rendition-label="full"]')?.textContent?.trim()).toBe(
      'Full reply caption'
    );
    expect(root.querySelector('[data-caption-text="cap_rr_full"]')?.textContent).toBe(fullText);
    // Original reply remains byte-identical.
    expect(root.querySelector('[data-reply-original-body="m_rr_1"]')?.textContent).toBe(
      originalBody
    );

    // A non-summarized card (missing link / single rendition) shows only one Play button.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_rr_single',
        sender: 'garden-planner',
        project: 'scion',
        summary: 'Standalone message without link.',
        arrival_seq: 2,
        playback_state: 'pending',
        has_summary: false,
      })
    );
    await el.updateComplete;
    expect(root.querySelector('[data-reply-play-summary-button="m_rr_single"]')).toBeNull();
    expect(root.querySelector('[data-reply-read-full-button="m_rr_single"]')).toBeNull();
    const singlePlay = root.querySelector(
      '[data-reply-play-button="m_rr_single"]'
    ) as HTMLButtonElement;
    expect(singlePlay.textContent?.trim()).toBe('Play');
    expect(singlePlay.getAttribute('aria-label')).toBe('Play reply from garden-planner');

    controller.destroyForTests();
  });

  it('renders direct answers, truthful limitations, project checking, and verified vs unrendered assistant source links', async () => {
    const listeners = new Set<(next: ReturnType<VoiceController['getState']>) => void>();
    const makeState = (
      overrides: Partial<ReturnType<VoiceController['getState']>> = {}
    ): ReturnType<VoiceController['getState']> => ({
      micState: 'mic_off',
      connectionState: 'connected',
      localListening: false,
      activeTrigger: null,
      sessionId: 'vs_da',
      epoch: 1,
      playbackActive: false,
      error: null,
      replyCards: [],
      hydration: 'ready',
      historyHydration: 'ready',
      receipts: [],
      captions: [],
      receiptWarnings: {},
      playbackMessageIds: {},
      catchupNotice: null,
      remainderNotices: {},
      catchupRecap: null,
      feedItems: [],
      recallNegotiated: true,
      recallFocusGranted: false,
      replyRendererNegotiated: false,
      directAnswersNegotiated: true,
      focusedMessageId: null,
      focusNotice: null,
      midSpeechUnderruns: 0,
      playbackMetrics: {
        gapCount: 0,
        gapTotalMs: 0,
        gapMaxMs: 0,
        negotiatedWindow: 12,
        ackBatchSize: 1,
        minQueueDepthFrames: null,
        workletQueueDrops: 0,
      },
      inputMeter: null,
      turnPhase: 'idle',
      pendingTurns: 0,
      micOffReason: null,
      longMessageWarning: false,
      cardPlayStates: {},
      cardPlayAnnouncement: null,
      diagnostics: {
        schema_version: 1,
        build: 'test',
        provider_family: 'simulator',
        activation_mode: 'manual',
        currentAttempt: null,
        lastFailedAttempt: null,
        attempts: [],
        totalAttemptCount: 0,
      },
      spokenConfirmGranted: true,
      spokenUnsupportedNotice: null,
      memoryStatus: null,
      memoryProposals: [],
      memoryAnnouncement: '',
      ...overrides,
    });

    const fakeController = {
      subscribe: (cb: (next: ReturnType<VoiceController['getState']>) => void) => {
        listeners.add(cb);
        cb(makeState());
        return () => listeners.delete(cb);
      },
      hydratePendingReplies: () => Promise.resolve(),
      hydrateInteractionHistory: () => Promise.resolve(),
      markCardDisplayed: vi.fn(),
      midSpeechUnderrunCount: 0,
      inputDiagnostics: null,
    } as unknown as VoiceController;

    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = fakeController;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;

    const push = (state: ReturnType<VoiceController['getState']>) => {
      for (const cb of listeners) cb(state);
    };

    // 1. Simple reasoning + truthful limitation + caption-only & interrupted badges (no cards, no alerts).
    push(
      makeState({
        feedItems: [
          {
            kind: 'standalone_turn',
            id: 'turn:utt_lim',
            utteranceId: 'utt_lim',
            outcomeKind: 'limitation',
            captions: [
              {
                epoch: 1,
                spanId: 'sp_lim',
                speaker: 'assistant',
                text: 'I can’t check your project count from here.',
                final: true,
                interrupted: false,
                seq: 2,
                utteranceId: 'utt_lim',
                outcomeKind: 'limitation',
              },
            ],
            sortTimestampMs: 2000,
            sortOrderSeq: 2,
          },
          {
            kind: 'standalone_turn',
            id: 'turn:utt_reason',
            utteranceId: 'utt_reason',
            outcomeKind: 'direct_answer',
            captions: [
              {
                epoch: 1,
                spanId: 'sp_reason',
                speaker: 'assistant',
                text: 'An hour and a half.',
                final: true,
                interrupted: false,
                seq: 1,
                playbackId: 'pb_1',
                playbackCompleted: true,
                utteranceId: 'utt_reason',
                outcomeKind: 'direct_answer',
              },
            ],
            sortTimestampMs: 1000,
            sortOrderSeq: 1,
          },
        ],
      })
    );
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelectorAll('[data-feed-item="dispatch"]')).toHaveLength(0);
    expect(root.querySelectorAll('[role="alert"]')).toHaveLength(0);
    expect(root.querySelectorAll('.answer-block')).toHaveLength(0);
    expect(root.querySelector('[data-caption-span="sp_reason"]')?.textContent).toContain('Spoken');
    expect(root.querySelector('[data-caption-span="sp_lim"]')?.textContent).toContain('Written');
    expect(root.querySelector('[data-voice-announcer]')?.textContent?.trim()).toBe(
      'An hour and a half.'
    );

    // 2. Project checking shows "Checking projects…" and announces "Checking projects".
    push(
      makeState({
        feedItems: [
          {
            kind: 'standalone_turn',
            id: 'turn:utt_proj',
            utteranceId: 'utt_proj',
            captions: [],
            answer: {
              utteranceId: 'utt_proj',
              checkingVisible: true,
              receivedAtMs: 3000,
              orderSeq: 3,
              message: {
                v: 1,
                type: 'answer.source',
                epoch: 1,
                utterance_id: 'utt_proj',
                state: 'checking',
                answer_kind: 'projects',
              },
            },
            sortTimestampMs: 3000,
            sortOrderSeq: 3,
          },
        ],
      })
    );
    await el.updateComplete;
    expect(root.querySelector('[data-answer-state="checking"]')?.textContent).toContain(
      'Checking projects…'
    );
    expect(root.querySelector('[data-voice-announcer]')?.textContent?.trim()).toBe(
      'Checking projects'
    );

    // 2b. Per-caption classification: a playback stream id proves neither
    // completion nor summary content.
    const cap = (
      spanId: string,
      utt: string,
      seq: number,
      extra: Record<string, unknown> = {}
    ) => ({
      epoch: 1,
      spanId,
      speaker: 'assistant' as const,
      text: `Text ${spanId}.`,
      final: true,
      interrupted: false,
      seq,
      utteranceId: utt,
      ...extra,
    });
    const turn = (
      utt: string,
      state: 'verified' | 'unverified_fallback' | 'unavailable',
      captions: ReturnType<typeof cap>[],
      order: number
    ) => ({
      kind: 'standalone_turn' as const,
      id: `turn:${utt}`,
      utteranceId: utt,
      captions,
      answer: {
        utteranceId: utt,
        checkingVisible: false,
        receivedAtMs: order * 1000,
        orderSeq: order,
        message: {
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: utt,
          state,
          answer_kind: 'recall',
          sources: [],
        },
      },
      sortTimestampMs: order * 1000,
      sortOrderSeq: order,
    });
    push(
      makeState({
        feedItems: [
          turn(
            'utt_fb_done',
            'unverified_fallback',
            [cap('sp_fb_done', 'utt_fb_done', 1, { playbackId: 'pb_fb', playbackCompleted: true })],
            10
          ),
          turn(
            'utt_int',
            'unavailable',
            [cap('sp_int', 'utt_int', 2, { playbackId: 'pb_int', interrupted: true })],
            11
          ),
          turn('utt_unplayed', 'verified', [cap('sp_unplayed', 'utt_unplayed', 3)], 12),
          turn(
            'utt_mixed',
            'unverified_fallback',
            [
              cap('sp_mixed_audio', 'utt_mixed', 4, {
                playbackId: 'pb_mixed',
                playbackCompleted: true,
              }),
              cap('sp_mixed_written', 'utt_mixed', 5),
            ],
            13
          ),
          turn(
            'utt_summary',
            'verified',
            [
              cap('sp_summary', 'utt_summary', 6, {
                playbackId: 'pb_sum',
                playbackCompleted: true,
              }),
            ],
            14
          ),
        ] as never,
      })
    );
    await el.updateComplete;
    const capEl = (id: string) => root.querySelector(`[data-caption-span="${id}"]`)!;
    // Completed fallback: plain Assistant, Completed, never a spoken summary.
    expect(capEl('sp_fb_done').textContent).toContain('Assistant');
    expect(capEl('sp_fb_done').textContent).toContain('Completed');
    expect(capEl('sp_fb_done').hasAttribute('data-spoken-summary')).toBe(false);
    // Interrupted stream.
    expect(capEl('sp_int').textContent).toContain('Interrupted');
    expect(capEl('sp_int').hasAttribute('data-spoken-summary')).toBe(false);
    // Unplayed caption, even on a verified answer.
    expect(capEl('sp_unplayed').textContent).toContain('Caption only');
    expect(capEl('sp_unplayed').textContent).not.toContain('Spoken summary');
    expect(capEl('sp_unplayed').hasAttribute('data-spoken-summary')).toBe(false);
    // Mixed captions are classified individually.
    expect(capEl('sp_mixed_audio').textContent).toContain('Completed');
    expect(capEl('sp_mixed_written').textContent).toContain('Caption only');
    expect(
      root.querySelectorAll(
        '[data-feed-item="standalone-turn"][data-utterance-id="utt_mixed"] [data-spoken-summary]'
      )
    ).toHaveLength(0);
    // A genuine completed source summary keeps its label.
    expect(capEl('sp_summary').hasAttribute('data-spoken-summary')).toBe(true);
    expect(capEl('sp_summary').textContent).toContain('Spoken summary');
    expect(capEl('sp_summary').textContent).toContain('Completed');
    expect(root.textContent).not.toContain('Heard');

    // 2c. Strict completion for "Spoken summary", including the rendition badge,
    // and "Playing" only for the caption whose own stream is active.
    push(
      makeState({
        activePlaybackId: 'pb_now',
        playbackActive: true,
        feedItems: [
          turn(
            'utt_v_int',
            'verified',
            [
              cap('sp_v_int', 'utt_v_int', 20, {
                playbackId: 'pb_vi',
                interrupted: true,
                playbackCompleted: true,
              }),
            ],
            20
          ),
          turn(
            'utt_v_inc',
            'verified',
            [cap('sp_v_inc', 'utt_v_inc', 21, { playbackId: 'pb_vc' })],
            21
          ),
          turn(
            'utt_r_int',
            'verified',
            [
              cap('sp_r_int', 'utt_r_int', 22, {
                playbackId: 'pb_ri',
                rendition: 'summary',
                interrupted: true,
              }),
            ],
            22
          ),
          turn(
            'utt_r_inc',
            'verified',
            [cap('sp_r_inc', 'utt_r_inc', 23, { playbackId: 'pb_rc', rendition: 'summary' })],
            23
          ),
          turn(
            'utt_r_ok',
            'verified',
            [
              cap('sp_r_ok', 'utt_r_ok', 24, {
                playbackId: 'pb_ro',
                rendition: 'summary',
                playbackCompleted: true,
              }),
            ],
            24
          ),
          turn(
            'utt_other',
            'verified',
            [cap('sp_other', 'utt_other', 25, { playbackId: 'pb_other' })],
            25
          ),
          turn(
            'utt_active',
            'verified',
            [cap('sp_active', 'utt_active', 26, { playbackId: 'pb_now' })],
            26
          ),
        ] as never,
      })
    );
    await el.updateComplete;
    for (const id of ['sp_v_int', 'sp_v_inc']) {
      expect(capEl(id).hasAttribute('data-spoken-summary')).toBe(false);
      expect(capEl(id).textContent).not.toContain('Spoken summary');
    }
    for (const id of ['sp_r_int', 'sp_r_inc']) {
      expect(capEl(id).hasAttribute('data-spoken-summary')).toBe(false);
      expect(capEl(id).textContent).toContain('Summary caption');
      expect(capEl(id).textContent).not.toContain('Spoken summary');
    }
    expect(capEl('sp_r_int').textContent).toContain('Interrupted');
    expect(capEl('sp_r_ok').textContent).toContain('Spoken summary');
    expect(capEl('sp_other').textContent).toContain('Playback unconfirmed');
    expect(capEl('sp_other').textContent).not.toContain('Playing');
    expect(capEl('sp_active').textContent).toContain('Playing');

    // 3. Prior assistant answer: rendered span renders clickable button; unrendered (disconnected-before-render) span omits link.
    push(
      makeState({
        feedItems: [
          {
            kind: 'standalone_turn',
            id: 'turn:utt_prior_missing',
            utteranceId: 'utt_prior_missing',
            outcomeKind: 'direct_answer',
            captions: [
              {
                epoch: 1,
                spanId: 'sp_prior_missing_ans',
                speaker: 'assistant',
                text: 'My last written answer was: Hello.',
                final: true,
                interrupted: false,
                seq: 5,
                utteranceId: 'utt_prior_missing',
                outcomeKind: 'direct_answer',
              },
            ],
            answer: {
              utteranceId: 'utt_prior_missing',
              checkingVisible: false,
              receivedAtMs: 5000,
              orderSeq: 5,
              message: {
                v: 1,
                type: 'answer.source',
                epoch: 1,
                utterance_id: 'utt_prior_missing',
                state: 'verified',
                answer_kind: 'direct',
                as_of: '2026-12-22T22:15:00Z',
                sources: [
                  {
                    ref: 'a2',
                    kind: 'assistant',
                    label: 'Assistant',
                    recorded_at: '2026-12-22T22:10:00Z',
                    card_ref: { kind: 'assistant', span_id: 'sp_disconnected_never_rendered' },
                  },
                ],
              },
            },
            sortTimestampMs: 5000,
            sortOrderSeq: 5,
          },
          {
            kind: 'standalone_turn',
            id: 'turn:utt_prior_ok',
            utteranceId: 'utt_prior_ok',
            outcomeKind: 'direct_answer',
            captions: [
              {
                epoch: 1,
                spanId: 'sp_prior_ok_ans',
                speaker: 'assistant',
                text: 'My last spoken answer was: An hour and a half.',
                final: true,
                interrupted: false,
                seq: 4,
                playbackId: 'pb_2',
                playbackCompleted: true,
                utteranceId: 'utt_prior_ok',
                outcomeKind: 'direct_answer',
              },
            ],
            answer: {
              utteranceId: 'utt_prior_ok',
              checkingVisible: false,
              receivedAtMs: 4000,
              orderSeq: 4,
              message: {
                v: 1,
                type: 'answer.source',
                epoch: 1,
                utterance_id: 'utt_prior_ok',
                state: 'verified',
                answer_kind: 'direct',
                as_of: '2026-12-22T22:12:00Z',
                sources: [
                  {
                    ref: 'a1',
                    kind: 'assistant',
                    label: 'Assistant',
                    recorded_at: '2026-12-22T22:10:00Z',
                    card_ref: { kind: 'assistant', span_id: 'sp_orig' },
                  },
                ],
              },
            },
            sortTimestampMs: 4000,
            sortOrderSeq: 4,
          },
          {
            kind: 'standalone_turn',
            id: 'turn:utt_orig',
            utteranceId: 'utt_orig',
            outcomeKind: 'direct_answer',
            captions: [
              {
                epoch: 1,
                spanId: 'sp_orig',
                speaker: 'assistant',
                text: 'An hour and a half.',
                final: true,
                interrupted: false,
                seq: 1,
                playbackId: 'pb_1',
                playbackCompleted: true,
                utteranceId: 'utt_orig',
                outcomeKind: 'direct_answer',
              },
            ],
            sortTimestampMs: 1000,
            sortOrderSeq: 1,
          },
        ],
      })
    );
    await el.updateComplete;

    // Rendered span -> clickable source link button.
    const linkBtn = root.querySelector(
      '[data-source-span-link="sp_orig"]'
    ) as HTMLButtonElement | null;
    expect(linkBtn).not.toBeNull();
    expect(linkBtn?.textContent?.trim()).toContain('Assistant ·');

    // Unrendered span (disconnected before render) -> no broken link button, graceful unavailable note.
    expect(
      root.querySelector('[data-source-span-link="sp_disconnected_never_rendered"]')
    ).toBeNull();
    expect(root.querySelector('[data-source-unavailable-link]')?.textContent?.trim()).toBe(
      'Earlier answer is not available in this view.'
    );

    // Clicking the valid source link highlights the original span and announces politely.
    const origEl = root.querySelector('[data-caption-span="sp_orig"]') as HTMLElement;
    origEl.scrollIntoView = vi.fn();
    linkBtn!.click();
    await el.updateComplete;
    expect(origEl.scrollIntoView).toHaveBeenCalledTimes(1);
    expect(origEl.hasAttribute('data-highlighted')).toBe(true);
    expect(root.querySelector('[data-voice-announcer]')?.textContent?.trim()).toBe(
      'Jumped to earlier answer.'
    );
  });

  it('renders Pending (N) + Silence & dismiss all pending (N) and Previously played (M) + Clear played with exact status labels', async () => {
    repliesResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            delegateId: 'del-ui',
            revision: 5,
            total_pending_count: 3,
            replies: [
              {
                id: 'r1',
                messageId: 'm_play',
                senderAgentSlug: 'agent-1',
                projectSlug: 'alpha',
                body: 'First reading',
                state: 'pending',
                createdAt: '2026-06-01T10:00:00Z',
                created_revision: 3,
              },
              {
                id: 'r2',
                messageId: 'm_fail',
                senderAgentSlug: 'agent-2',
                projectSlug: 'alpha',
                body: 'Audio failed',
                state: 'pending',
                createdAt: '2026-06-01T10:01:00Z',
                created_revision: 4,
              },
              {
                id: 'r3',
                messageId: 'm_queue',
                senderAgentSlug: 'agent-3',
                projectSlug: 'alpha',
                body: 'Queued behind',
                state: 'pending',
                createdAt: '2026-06-01T10:02:00Z',
                created_revision: 5,
              },
            ],
          }),
          { status: 200 }
        )
      );
    interactionsResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            delegateId: 'del-ui',
            revision: 5,
            dispatches: [],
            completedReplies: [
              {
                id: 'r4',
                messageId: 'm_done',
                senderAgentSlug: 'agent-4',
                projectSlug: 'alpha',
                body: 'Previously played reply',
                state: 'acknowledged',
                ackReason: 'completed',
                createdAt: '2026-06-01T09:50:00Z',
                first_completed_at: '2026-06-01T09:51:00Z',
                updated_revision: 2,
              },
            ],
          }),
          { status: 200 }
        )
      );

    const { el, controller, sockets } = await mountPage();
    const root = el.shadowRoot!;
    await vi.waitFor(() =>
      expect(root.querySelector('[data-interactions-pending-jump]')?.textContent?.trim()).toBe(
        '3 pending'
      )
    );
    await controller.connect();

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_play',
        sender: 'agent-1',
        project: 'alpha',
        summary: 'First reading',
        arrival_seq: 1,
        playback_state: 'playing',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_fail',
        sender: 'agent-2',
        project: 'alpha',
        summary: 'Audio failed',
        arrival_seq: 2,
        playback_state: 'speech_failed',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_queue',
        sender: 'agent-3',
        project: 'alpha',
        summary: 'Queued behind',
        arrival_seq: 3,
        playback_state: 'queued',
      })
    );
    await el.updateComplete;

    expect(root.querySelector('[data-silence-dismiss-all]')?.textContent?.trim()).toBe(
      'Silence & dismiss all pending (3)'
    );
    expect(root.querySelector('[data-interactions-heading]')?.textContent?.trim()).toBe(
      'Interactions'
    );
    expect(root.querySelector('[data-clear-played]')?.textContent?.trim()).toBe(
      'Clear played replies (1)'
    );

    expect(root.querySelector('[data-reply-status="m_play"]')?.textContent?.trim()).toBe('Playing');
    expect(root.querySelector('[data-reply-status="m_fail"]')?.textContent?.trim()).toBe(
      'Pending · Audio unavailable'
    );
    expect(root.querySelector('[data-reply-status="m_queue"]')?.textContent?.trim()).toBe(
      'Pending · Queued'
    );
    expect(root.querySelector('[data-reply-status="m_done"]')?.textContent?.trim()).toBe('Played');
  });

  it('renders a dispatch send warning exactly once when the dispatch has multiple linked replies across Pending and Previously played, and once when it has no replies', async () => {
    const { el, controller, sockets } = await mountPage();
    await controller.connect();
    const root = el.shadowRoot!;

    // Dispatch 1: accepted + receipt speech_synthesis warning + 2 replies (1 played, 1 pending).
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_multi_warn',
        outcome: 'accepted',
        message_id: 'disp_multi_warn',
        recipient: 'garden-planner',
        project: 'yard',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage: 'speech_synthesis',
        request_id: 'req_multi_warn',
        message: 'Confirmation audio unavailable.',
        recoverable: true,
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'rep_multi_played',
        reply_to_message_id: 'disp_multi_warn',
        sender: 'garden-planner',
        project: 'yard',
        summary: 'First reply completed.',
        arrival_seq: 1,
        playback_state: 'completed',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'rep_multi_pending',
        reply_to_message_id: 'disp_multi_warn',
        sender: 'garden-planner',
        project: 'yard',
        summary: 'Second reply still pending.',
        arrival_seq: 2,
        playback_state: 'queued',
      })
    );

    // Dispatch 2: unrelated send warning with zero replies.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_solo_warn',
        outcome: 'accepted',
        message_id: 'disp_solo_warn',
        recipient: 'ops-bot',
        project: 'infra',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage: 'speech_synthesis',
        request_id: 'req_solo_warn',
        message: 'Solo warning audio unavailable.',
        recoverable: true,
      })
    );
    await el.updateComplete;

    expect(
      root.querySelector('[data-interactions-list] [data-reply-card="rep_multi_pending"]')
    ).not.toBeNull();
    expect(
      root.querySelector('[data-interactions-list] [data-reply-card="rep_multi_played"]')
    ).not.toBeNull();
    // Each warning renders exactly once — never duplicated onto every linked reply card.
    expect(root.querySelectorAll('[data-receipt-warning="req_multi_warn"]')).toHaveLength(1);
    expect(root.querySelectorAll('[data-receipt-warning="req_solo_warn"]')).toHaveLength(1);
  });

  it('shows Silence alone during replay of a played card even when pending replies exist, without dismissing pending items', async () => {
    repliesResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            delegateId: 'del-replay',
            revision: 5,
            total_pending_count: 2,
            replies: [
              {
                id: 'rp-1',
                messageId: 'm_pend_1',
                senderAgentSlug: 'agent-1',
                projectSlug: 'alpha',
                body: 'Pending one',
                state: 'pending',
                createdAt: '2026-06-01T10:00:00Z',
                created_revision: 4,
              },
              {
                id: 'rp-2',
                messageId: 'm_pend_2',
                senderAgentSlug: 'agent-2',
                projectSlug: 'alpha',
                body: 'Pending two',
                state: 'pending',
                createdAt: '2026-06-01T10:01:00Z',
                created_revision: 5,
              },
            ],
          }),
          { status: 200 }
        )
      );
    interactionsResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            delegateId: 'del-replay',
            revision: 5,
            dispatches: [],
            completedReplies: [
              {
                id: 'rc-1',
                messageId: 'm_played_1',
                senderAgentSlug: 'agent-done',
                projectSlug: 'alpha',
                body: 'Already played reply',
                state: 'acknowledged',
                ackReason: 'completed',
                createdAt: '2026-06-01T09:50:00Z',
                first_completed_at: '2026-06-01T09:51:00Z',
                updated_revision: 2,
              },
            ],
          }),
          { status: 200 }
        )
      );

    const { el, controller, sockets } = await mountPage();
    const root = el.shadowRoot!;
    await vi.waitFor(() =>
      expect(root.querySelector('[data-interactions-pending-jump]')?.textContent?.trim()).toBe(
        '2 pending'
      )
    );
    await controller.connect();

    // Normal playback of a pending card still shows the bulk Silence & dismiss all pending button.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_pend_1',
        stream_id: 1,
        generation: 1,
        kind: 'reply',
        message_ids: ['m_pend_1'],
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );
    await el.updateComplete;
    expect(root.querySelector('[data-silence-dismiss-all]')?.textContent?.trim()).toBe(
      'Silence & dismiss all pending (2)'
    );
    expect(root.querySelector('[data-silence-only]')).toBeNull();

    // Start replaying an already-played card while Pending (2) still exists -> Silence alone is shown.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_replay_done',
        stream_id: 2,
        generation: 2,
        kind: 'reply',
        message_ids: ['m_played_1'],
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );
    await el.updateComplete;
    expect(root.querySelector('[data-silence-only]')?.textContent?.trim()).toBe('Silence');
    expect(root.querySelector('[data-silence-dismiss-all]')).toBeNull();

    // Clicking Silence stops replay without dismissing pending items.
    (root.querySelector('[data-silence-only]') as HTMLButtonElement).click();
    await el.updateComplete;
    expect(root.querySelector('[data-interactions-pending-jump]')?.textContent?.trim()).toBe(
      '2 pending'
    );
    expect(root.querySelector('[data-reply-status="m_played_1"]')?.textContent?.trim()).toBe(
      'Played · Replay interrupted'
    );
    expect(root.querySelector('[data-silence-dismiss-all]')?.textContent?.trim()).toBe(
      'Silence & dismiss all pending (2)'
    );
    const silenceFrames = sockets[0].sent
      .filter((s): s is string => typeof s === 'string')
      .map((s) => JSON.parse(s) as { type: string; scope?: string })
      .filter((m) => m.type === 'session.silence');
    expect(silenceFrames).toEqual([
      { v: 1, type: 'session.silence', epoch: 1, scope: 'audio_only' },
    ]);
  });

  it('omits Play on reload-restored Previously played cards while keeping replay Play on live-session played cards', async () => {
    repliesResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            delegateId: 'del-hist',
            revision: 4,
            total_pending_count: 0,
            replies: [],
          }),
          { status: 200 }
        )
      );
    interactionsResponder = () =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            delegateId: 'del-hist',
            revision: 4,
            dispatches: [],
            completedReplies: [
              {
                id: 'rc-restored',
                messageId: 'm_restored_played',
                senderAgentSlug: 'agent-old',
                projectSlug: 'alpha',
                body: 'Restored from previous session.',
                state: 'acknowledged',
                ackReason: 'completed',
                createdAt: '2026-06-01T09:00:00Z',
                first_completed_at: '2026-06-01T09:01:00Z',
                updated_revision: 2,
              },
            ],
          }),
          { status: 200 }
        )
      );

    const { el, controller, sockets } = await mountPage();
    const root = el.shadowRoot!;
    await vi.waitFor(() =>
      expect(root.querySelector('[data-reply-card="m_restored_played"]')).not.toBeNull()
    );
    await controller.connect();

    // Live-session card completes during this WS session -> keeps replay Play button.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_live_played',
        sender: 'agent-live',
        project: 'alpha',
        summary: 'Completed live in this session.',
        arrival_seq: 1,
        playback_state: 'completed',
        revision: 5,
      })
    );
    await el.updateComplete;

    // Restored history card shows Played with no Play button.
    expect(root.querySelector('[data-reply-status="m_restored_played"]')?.textContent?.trim()).toBe(
      'Played'
    );
    expect(root.querySelector('[data-reply-play-button="m_restored_played"]')).toBeNull();

    // Live-session played card shows Played WITH a replay Play button.
    expect(root.querySelector('[data-reply-status="m_live_played"]')?.textContent?.trim()).toBe(
      'Played'
    );
    expect(root.querySelector('[data-reply-play-button="m_live_played"]')).not.toBeNull();
  });
  describe('spoken-confirmation Live surface (ptone/scion#12763)', () => {
    const BYPASS_SELECTOR = [
      'scion-voice-blank-composer',
      'scion-voice-draft-card',
      '[data-composer-send]',
      '[data-draft-send]',
      '[data-draft-edit]',
      '[data-ask-update]',
      'textarea',
      '[data-composer-recipient]',
    ].join(',');

    it('renders no composer, picker, editor, Save changes, manual Send or ask-for-update control', async () => {
      const { el, controller } = await mountPage();
      await controller.connect();
      await el.updateComplete;
      const root = el.shadowRoot!;
      expect(root.querySelector(BYPASS_SELECTOR)).toBeNull();
      const labels = Array.from(root.querySelectorAll('button')).map((b) =>
        (b.textContent ?? '').trim()
      );
      expect(labels.some((t) => /^send$|save changes|compose message|for an update/i.test(t))).toBe(
        false
      );
      expect(root.textContent).not.toMatch(/may send immediately|draft review/i);
    });

    it('keeps the deliberate Chat handoff available and never offers a send', async () => {
      const { el, controller } = await mountPage();
      await controller.connect();
      await el.updateComplete;
      expect(el.shadowRoot!.querySelector('[data-open-chat]')).not.toBeNull();
    });

    it('Chat handoff stops Live, clears captions, navigates to a fixed /chat path and never touches drafts or URLs', async () => {
      const { el, controller, sockets } = await mountPage();
      await controller.connect();
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'span_1',
          seq: 1,
          text: 'To Scout. Message synthetic body.',
          final: true,
        })
      );
      await el.updateComplete;
      expect(controller.getState().captions).toHaveLength(1);

      const draftKey = 'scion:chat:draft:synthetic';
      localStorage.setItem(draftKey, 'my unsent chat draft');
      const storageWrites = vi.spyOn(Storage.prototype, 'setItem');
      const navs: string[] = [];
      const onNav = (e: Event): void => {
        navs.push((e as CustomEvent<{ path: string }>).detail.path);
      };
      document.addEventListener('nav-click', onNav);
      const urlBefore = window.location.href;
      try {
        (el.shadowRoot!.querySelector('[data-open-chat]') as HTMLButtonElement).click();
        await el.updateComplete;
      } finally {
        document.removeEventListener('nav-click', onNav);
      }

      expect(navs).toEqual(['/chat']);
      expect(controller.getState().captions).toEqual([]);
      expect(controller.getState().micState).toBe('mic_off');
      expect(controller.getState().connectionState).not.toBe('connected');
      expect(localStorage.getItem(draftKey)).toBe('my unsent chat draft');
      expect(storageWrites).not.toHaveBeenCalled();
      expect(window.location.href).toBe(urlBefore);
      expect(navs.join('')).not.toMatch(/[?#]|synthetic/);
      localStorage.removeItem(draftKey);
      storageWrites.mockRestore();
    });

    it('shows one status notice and the single Chat handoff on explicit spoken_send_verification=false', async () => {
      StubSocket.spokenSendVerification = false;
      const { el, controller } = await mountPage();
      await controller.connect();
      await vi.waitFor(() =>
        expect(el.shadowRoot!.querySelector('[data-spoken-send-unavailable-notice]')).not.toBeNull()
      );
      const root = el.shadowRoot!;
      const notice = root.querySelector('[data-spoken-send-unavailable-notice]')!;
      expect(notice.getAttribute('role')).toBe('status');
      expect(notice.textContent!.trim()).toBe(
        'You can’t send messages by voice with this provider. Use Chat to send a message.'
      );
      expect(root.querySelectorAll('[data-spoken-send-unavailable-notice]')).toHaveLength(1);
      expect(root.querySelectorAll('[data-open-chat]')).toHaveLength(1);
      expect(root.querySelector('[data-spoken-unsupported-notice]')).toBeNull();
      expect(root.querySelector(BYPASS_SELECTOR)).toBeNull();
    });

    it.each([true, undefined])(
      'shows no send-unavailable notice when verification is %s',
      async (v) => {
        StubSocket.spokenSendVerification = v;
        const { el, controller } = await mountPage();
        await controller.connect();
        await vi.waitFor(() => expect(controller.getState().connectionState).toBe('connected'));
        await el.updateComplete;
        expect(el.shadowRoot!.querySelector('[data-spoken-send-unavailable-notice]')).toBeNull();
      }
    );

    it('tells the truth on a Hub without spoken_confirm_v1 and offers no send path', async () => {
      StubSocket.grantSpokenConfirm = false;
      const { el, controller } = await mountPage();
      await controller.connect();
      await vi.waitFor(() =>
        expect(el.shadowRoot!.querySelector('[data-spoken-unsupported-notice]')).not.toBeNull()
      );
      const root = el.shadowRoot!;
      expect(root.querySelector('[data-spoken-unsupported-notice]')!.textContent).toContain(
        "can't confirm spoken sends"
      );
      expect(root.querySelector(BYPASS_SELECTOR)).toBeNull();
      expect(root.querySelector('[data-open-chat]')).not.toBeNull();
      // One accessible notice, no repeated banner and no conflicting talk instructions.
      const text = root.textContent ?? '';
      expect(text.split("can't confirm spoken sends").length - 1).toBe(1);
      expect(root.querySelector('.error-banner')).toBeNull();
      expect(text).not.toContain('Use the microphone button');
      expect(
        (
          controller as unknown as { wsClient: { sendInputStart: () => boolean } }
        ).wsClient.sendInputStart()
      ).toBe(false);
    });

    it('Chat copy is neutral and never promises readback, whatever the saved preference', async () => {
      hydrateVoicePreferences({ voiceConfirmBeforeSending: false } as never);
      const { el, controller } = await mountPage();
      await controller.connect();
      await el.updateComplete;
      const hint = el.shadowRoot!.querySelector('[data-chat-handoff-hint]')!.textContent!;
      expect(hint.replace(/\s+/g, ' ')).toContain(
        'Use Chat to write or edit messages. Opening Chat stops Live and clears these captions.'
      );
      expect(hint).not.toMatch(/reading your message back|sends only by voice/i);
    });
  });

  describe('In reply to suppression before Hub sourceRef authorization', () => {
    it('suppresses inferred [data-in-reply-to] on non-self reply_to_message_id with /chat/ safeLink and preserves Open conversation in More', async () => {
      const { el, controller, sockets } = await mountPage();
      await controller.connect();
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'msg-reply-nonself',
          reply_to_message_id: 'msg-parent-other',
          sender: 'Aspen',
          project: 'Orchard',
          summary: 'Non-self reply with chat link.',
          link: '/chat/conv-orchard',
          arrival_seq: 1,
          playback_state: 'pending',
        })
      );
      await el.updateComplete;
      const root = el.shadowRoot!;
      expect(root.querySelector('[data-reply-card="msg-reply-nonself"]')).not.toBeNull();
      expect(root.querySelectorAll('[data-in-reply-to]')).toHaveLength(0);
      const openThread = root.querySelector<HTMLAnchorElement>(
        '[data-open-thread="msg-reply-nonself"]'
      );
      expect(openThread).not.toBeNull();
      expect(openThread!.getAttribute('href')).toBe('/chat/conv-orchard');
      expect(openThread!.textContent!.trim()).toBe('Open conversation');
    });

    it('suppresses inferred [data-in-reply-to] on a linkedQuestion reply with /chat/ safeLink and preserves Open conversation in More', async () => {
      const { el, controller, sockets } = await mountPage();
      await controller.connect();
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req-linked-1',
          outcome: 'accepted',
          message_id: 'msg-disp-linked',
          recipient: 'Aspen',
          project: 'Orchard',
        })
      );
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'msg-reply-linked',
          reply_to_message_id: 'msg-disp-linked',
          sender: 'Aspen',
          project: 'Orchard',
          summary: 'Correlated reply with linkedQuestion.',
          link: '/chat/conv-orchard',
          arrival_seq: 1,
          playback_state: 'pending',
        })
      );
      await el.updateComplete;
      const root = el.shadowRoot!;
      expect(root.querySelector('[data-linked-question="msg-disp-linked"]')).not.toBeNull();
      expect(root.querySelectorAll('[data-in-reply-to]')).toHaveLength(0);
      const openThread = root.querySelector<HTMLAnchorElement>(
        '[data-open-thread="msg-reply-linked"]'
      );
      expect(openThread).not.toBeNull();
      expect(openThread!.getAttribute('href')).toBe('/chat/conv-orchard');
    });

    it('suppresses inferred [data-in-reply-to] after REST hydration for both reply_to_message_id and linkedQuestion rows', async () => {
      repliesResponder = () =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              delegateId: 'del-synth-1',
              revision: 2,
              total_pending_count: 2,
              replies: [
                {
                  id: 'rep-hyd-1',
                  messageId: 'msg-hyd-linked',
                  replyToMessageId: 'msg-hyd-disp',
                  senderAgentSlug: 'Aspen',
                  projectSlug: 'Orchard',
                  body: 'Hydrated reply with linked dispatch.',
                  link: '/chat/conv-orchard',
                  state: 'pending',
                  createdAt: '2026-12-31T08:01:00Z',
                  created_revision: 1,
                  updated_revision: 1,
                },
                {
                  id: 'rep-hyd-2',
                  messageId: 'msg-hyd-nonself',
                  replyToMessageId: 'msg-hyd-parent-other',
                  senderAgentSlug: 'Birch',
                  projectSlug: 'Orchard',
                  body: 'Hydrated reply with non-self parent ID.',
                  link: '/chat/conv-orchard',
                  state: 'pending',
                  createdAt: '2026-12-31T08:00:00Z',
                  created_revision: 1,
                  updated_revision: 1,
                },
              ],
            }),
            { status: 200 }
          )
        );
      interactionsResponder = () =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              delegateId: 'del-synth-1',
              revision: 2,
              dispatches: [
                {
                  messageId: 'msg-hyd-disp',
                  accepted: true,
                  recipientSlug: 'Aspen',
                  projectSlug: 'Orchard',
                  dispatchedAt: '2026-12-31T08:00:30Z',
                },
              ],
              completedReplies: [],
            }),
            { status: 200 }
          )
        );

      const { el } = await mountPage();
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('[data-reply-card="msg-hyd-linked"]')).not.toBeNull();
        expect(el.shadowRoot!.querySelector('[data-reply-card="msg-hyd-nonself"]')).not.toBeNull();
      });
      await el.updateComplete;
      const root = el.shadowRoot!;
      expect(root.querySelector('[data-linked-question="msg-hyd-disp"]')).not.toBeNull();
      expect(root.querySelectorAll('[data-in-reply-to]')).toHaveLength(0);
    });
  });
});
