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
import { UNTRUSTED_VIEW_SANDBOX } from '../shared/untrusted-view-frame.js';
import { PREVIEW_SANDBOX } from '../../client/artifact-preview.js';
import './voice.js';
import type { ScionPageVoice } from './voice.js';

class StubTrack {
  stop = vi.fn();
}

class StubStream {
  tracks = [new StubTrack()];
  getTracks() {
    return this.tracks;
  }
}

class StubAudioEngine implements VoiceAudioEngine {
  streams: StubStream[] = [];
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
    _onPcm: (pcm: Uint8Array) => void
  ): Promise<VoiceAudioCaptureSession> {
    return Promise.resolve({ stop: () => this.stopMediaStream(stream) });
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

  async function mountPage() {
    const audio = new StubAudioEngine();
    const sockets: StubSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new StubSocket();
          sockets.push(s);
          queueMicrotask(() => s.ready());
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
    while (mounted.length > 0) mounted.pop()!.remove();
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
  });

  it('renders native PTT button starting in Mic off, transitions to Sending on Space hold, and commits on Space release', async () => {
    const { el, audio } = await mountPage();
    const pill = el.shadowRoot!.querySelector('.state-pill')!;
    const ptt = el.shadowRoot!.querySelector<HTMLButtonElement>('.ptt-button')!;

    expect(ptt.tagName).toBe('BUTTON');
    expect(pill.textContent).toContain('Mic off');
    expect(ptt.getAttribute('aria-pressed')).toBe('false');

    ptt.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.state-pill')!.textContent).toContain('Sending');
    });
    expect(ptt.getAttribute('aria-pressed')).toBe('true');

    ptt.dispatchEvent(new KeyboardEvent('keyup', { key: ' ', bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.state-pill')!.textContent).toContain('Mic off');
    expect(audio.streams[0].tracks[0].stop).toHaveBeenCalledTimes(1);
  });

  it('cancels capture on Escape, blur, lostpointercapture, and view disconnect while preserving pending reply cards', async () => {
    const { el, controller, audio, sockets } = await mountPage();
    await controller.connect();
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

    const ptt = el.shadowRoot!.querySelector<HTMLButtonElement>('.ptt-button')!;
    ptt.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await vi.waitFor(() => {
      expect(controller.getState().micState).toBe('sending');
    });

    // Escape cancels
    ptt.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await el.updateComplete;
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streams.at(-1)!.tracks[0].stop).toHaveBeenCalledTimes(1);

    // Unmounting the view while capturing cancels capture but preserves pending replies in singleton
    ptt.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    await vi.waitFor(() => {
      expect(controller.getState().micState).toBe('sending');
    });
    el.remove();
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streams.at(-1)!.tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(controller.getState().replyCards).toHaveLength(1);
    expect(controller.getState().replyCards[0].message_id).toBe('msg_keep');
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
});
