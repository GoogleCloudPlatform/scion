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
import {
  MAX_DIAG_ATTEMPTS,
  MAX_DIAG_STAGES_PER_ATTEMPT,
  TIMING_SKIPPED,
  TIMING_UNKNOWN,
  VoiceDiagnosticsStore,
  formatDiagTiming,
  formatVoiceDiagnosticsText,
  sanitizeBuildId,
  sanitizeCloseReason,
  sanitizeSupportRef,
  sanitizeVoiceInputDiagnostics,
  timingOk,
} from './voice-diagnostics.js';
import {
  decodeServerMessage,
  defaultAudioFormat,
  encodeClientMessage,
  FrameFlags,
  FrameKind,
  encodeAudioFrame,
} from './voice-protocol.js';
import { VoiceController } from './voice-controller.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from './voice-audio.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../utils/auth.js';

const SENTINELS = [
  'SENTINEL_AUDIO_PCM_991',
  'SENTINEL_TRANSCRIPT_992',
  'SENTINEL_PROMPT_993',
  'SENTINEL_REPLY_BODY_994',
  'SENTINEL_DEVICE_LABEL_USB_MIC_995',
  'SENTINEL_API_KEY_996',
  'SENTINEL_PROVIDER_URL_997',
  'SENTINEL_RAW_ERR_TEXT_998',
  'SENTINEL_USER_UUID_999',
  'SENTINEL_SESSION_ID_999',
] as const;

class FakeTrack {
  label: string;
  muted = false;
  readyState = 'live';
  stop = vi.fn();
  constructor(label = 'SENTINEL_DEVICE_LABEL_USB_MIC_995') {
    this.label = label;
  }
}

class FakeStream {
  tracks: FakeTrack[];
  constructor(label = 'SENTINEL_DEVICE_LABEL_USB_MIC_995') {
    this.tracks = [new FakeTrack(label)];
  }
  getTracks() {
    return this.tracks;
  }
  getAudioTracks() {
    return this.tracks;
  }
}

class FakeAudioEngine implements VoiceAudioEngine {
  rejectPlayback = false;
  acquireCalls = 0;
  emitPcm: ((pcm: Uint8Array, meta?: { sourcePeak?: number }) => void) | null = null;
  acquireMicrophone(): Promise<MediaStream> {
    this.acquireCalls++;
    return Promise.resolve(new FakeStream() as unknown as MediaStream);
  }
  stopMediaStream(stream: MediaStream | null | undefined): void {
    stream?.getTracks().forEach((t) => t.stop());
  }
  startCaptureWorklet(
    stream: MediaStream,
    _format: ReturnType<typeof defaultAudioFormat>,
    onPcm: (pcm: Uint8Array, meta?: { sourcePeak?: number }) => void
  ): Promise<VoiceAudioCaptureSession> {
    this.emitPcm = onPcm;
    return Promise.resolve({ stop: () => this.stopMediaStream(stream) });
  }
  enqueuePlaybackFrame(
    generation: number,
    seq: number,
    _pcm: Uint8Array,
    _format: ReturnType<typeof defaultAudioFormat>,
    onRendered?: (gen: number, seq: number) => void
  ): Promise<void> {
    if (this.rejectPlayback) {
      return Promise.reject(new Error('SENTINEL_RAW_ERR_TEXT_998'));
    }
    onRendered?.(generation, seq);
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

describe('VoiceDiagnosticsStore & protocol diag_v1', () => {
  const controllers: VoiceController[] = [];

  afterEach(() => {
    while (controllers.length > 0) {
      controllers.pop()!.destroyForTests();
    }
    vi.restoreAllMocks();
  });

  it('encodes diag_v1 capability and decodes optional diag_v1 wire fields with old-peer compatibility', () => {
    const encoded = encodeClientMessage({
      v: 1,
      type: 'session.hello',
      client_kind: 'web',
      audio: defaultAudioFormat(),
      capabilities: ['offer_status_v1', 'diag_v1', 'diag_v1'],
    });
    expect(JSON.parse(encoded).capabilities).toEqual(['offer_status_v1', 'diag_v1']);

    const readyNew = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        diag_v1: true,
        support_ref: 'vref-0123456789abcdefghjkmnpqrs',
      })
    );
    expect(readyNew.type).toBe('session.ready');
    if (readyNew.type === 'session.ready') {
      expect(readyNew.diag_v1).toBe(true);
      expect(readyNew.support_ref).toBe('vref-0123456789abcdefghjkmnpqrs');
    }

    // Old peer omits diag_v1 & support_ref
    const readyOld = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_old',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    if (readyOld.type === 'session.ready') {
      expect(readyOld.diag_v1).toBeUndefined();
      expect(readyOld.support_ref).toBeUndefined();
    }

    const errMsg = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        code: 'policy_violation',
        message: 'rate limit',
        recoverable: false,
        support_ref: 'vref-2p7q9k4m',
        close_reason: 'input_rate_limit',
        speech_failed_reason: 'transcript_partial',
      })
    );
    if (errMsg.type === 'session.error') {
      expect(errMsg.support_ref).toBe('vref-2p7q9k4m');
      expect(errMsg.close_reason).toBe('input_rate_limit');
      expect(errMsg.speech_failed_reason).toBe('transcript_partial');
    }

    const cardMsg = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm1',
        sender: 'agent',
        project: 'p1',
        summary: 'hi',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        speech_failed_reason: 'transcript_mismatch',
      })
    );
    if (cardMsg.type === 'reply.card') {
      expect(cardMsg.speech_failed_reason).toBe('transcript_mismatch');
    }
  });

  it('enforces bounded tab memory (10 attempts, 40 stages, <64 KiB) and zero browser storage writes', () => {
    const localSet = vi.spyOn(Storage.prototype, 'setItem');
    let mono = 100;
    const store = new VoiceDiagnosticsStore({
      build: 'bfbe8cb7',
      nowMono: () => (mono += 5),
      nowWall: () => Date.UTC(2026, 11, 23, 4, 13, 22),
    });

    for (let i = 0; i < 15; i++) {
      store.beginConnect({
        resumed: false,
        autoTurnsRequested: true,
        autoTurnsOffered: 'yes',
        activationMode: 'hands_free',
      });
      store.recordHelloSent({ subprotocol: 'scion.voice.v1.feed', autoTurnsRequested: true });
      store.recordReady({
        diagV1: true,
        supportRef: `vref-0123456789abcdefghjkmnpq${String(i).padStart(2, '0')}`,
        autoTurnsGranted: true,
      });
      for (let s = 0; s < 55; s++) {
        store.recordRecoverableError({ code: 'stale_epoch' });
      }
      store.recordClose({ code: 1000, protocolCode: 'client_exit', initiatingSide: 'client' });
    }

    const snap = store.snapshot();
    expect(snap.totalAttemptCount).toBe(15);
    expect(snap.attempts.length).toBeLessThanOrEqual(MAX_DIAG_ATTEMPTS);
    for (const a of snap.attempts) {
      expect(a.stages.length).toBeLessThanOrEqual(MAX_DIAG_STAGES_PER_ATTEMPT);
    }
    expect(JSON.stringify(snap).length).toBeLessThan(64 * 1024);
    expect(localSet).not.toHaveBeenCalled();
  });

  it('accepts 26-char Crockford Base32 refs and rejects invalid, non-Crockford, oversized, or injected refs and builds', () => {
    expect(sanitizeSupportRef('vref-0123456789abcdefghjkmnpqrs')).toBe(
      'vref-0123456789abcdefghjkmnpqrs'
    );
    expect(sanitizeSupportRef('vt-0123456789abcdefghjkmnpqrs')).toBe(
      'vt-0123456789abcdefghjkmnpqrs'
    );
    expect(sanitizeSupportRef('vr-0123456789abcdefghjkmnpqrs')).toBe(
      'vr-0123456789abcdefghjkmnpqrs'
    );
    expect(sanitizeSupportRef('vp-0123456789abcdefghjkmnpqrs')).toBe(
      'vp-0123456789abcdefghjkmnpqrs'
    );
    // Rejects non-Crockford letters (i, l, o, u)
    expect(sanitizeSupportRef('vref-0123456789abcdefghi0000000')).toBe('unknown');
    expect(sanitizeSupportRef('vref-0123456789abcdefghl0000000')).toBe('unknown');
    expect(sanitizeSupportRef('vref-0123456789abcdefgho0000000')).toBe('unknown');
    expect(sanitizeSupportRef('vref-0123456789abcdefghu0000000')).toBe('unknown');
    // Rejects too-short (<8) and over-long (>32)
    expect(sanitizeSupportRef('vref-1234567')).toBe('unknown');
    expect(sanitizeSupportRef(`vref-${'a'.repeat(33)}`)).toBe('unknown');
    // Rejects garbage, unknown prefix, and injection strings
    expect(sanitizeSupportRef('sess-0123456789abcdefghjkmnpqrs')).toBe('unknown');
    expect(sanitizeSupportRef('vref-01234567\nRef: injected')).toBe('unknown');
    expect(sanitizeSupportRef('https://evil.example/vref-01234567')).toBe('unknown');

    // Build sanitizer accepts short commit SHAs and rejects URLs/paths/spaces
    expect(sanitizeBuildId('bfbe8cb7')).toBe('bfbe8cb7');
    expect(sanitizeBuildId('bfbe8cb7-dirty')).toBe('bfbe8cb7-dirty');
    expect(sanitizeBuildId('https://example.com/secret')).toBe('unknown');
    expect(sanitizeBuildId('bad build with spaces')).toBe('unknown');
  });

  it('hydrates provider_family from /api/v1/voice/voices through VoiceController', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ provider: 'gemini', voices: [] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ provider: '' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ provider: 'SENTINEL_PROVIDER_URL_997' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );

    const controller = new VoiceController({
      audioEngine: new FakeAudioEngine(),
      wsOptions: { wsFactory: () => new MockSocket() as unknown as WebSocket },
    });
    controllers.push(controller);

    await controller.hydrateVoiceProvider();
    expect(controller.diagnosticsSnapshot.provider_family).toBe('gemini');
    expect(formatVoiceDiagnosticsText(controller.diagnosticsSnapshot)).toContain(
      'Provider: gemini'
    );

    await controller.hydrateVoiceProvider();
    expect(controller.diagnosticsSnapshot.provider_family).toBe('none');

    await controller.hydrateVoiceProvider();
    expect(controller.diagnosticsSnapshot.provider_family).toBe('unknown');
    expect(fetchSpy).toHaveBeenCalledTimes(3);
  });

  it('preserves lastFailedAttempt across reconnect and keeps 4401 internal details private', () => {
    expect(sanitizeCloseReason('expired')).toBe('unauthorized');
    expect(sanitizeCloseReason('revoked')).toBe('unauthorized');
    expect(sanitizeCloseReason('verification_unavailable')).toBe('unauthorized');
    expect(sanitizeSupportRef('SENTINEL_USER_UUID_999')).toBe('unknown');

    let mono = 0;
    const store = new VoiceDiagnosticsStore({
      build: 'bfbe8cb7',
      nowMono: () => (mono += 10),
    });
    store.setProviderFamily('gemini');

    // Attempt 1 fails with 1008 provider_unavailable
    store.beginConnect({
      resumed: false,
      autoTurnsRequested: false,
      autoTurnsOffered: 'no',
      activationMode: 'manual',
    });
    store.recordClose({
      code: 1008,
      closeReason: 'provider_unavailable',
      supportRef: 'vref-4f7h1234567890abcdefghjkmn',
      initiatingSide: 'server',
    });

    // Attempt 2 connects cleanly
    store.beginConnect({
      resumed: false,
      autoTurnsRequested: true,
      autoTurnsOffered: 'yes',
      activationMode: 'hands_free',
    });
    store.recordReady({
      diagV1: true,
      supportRef: 'vref-9g8d9012345678abcdefghjkmn',
      autoTurnsGranted: true,
    });

    const snap = store.snapshot();
    expect(snap.currentAttempt?.support_ref).toBe('vref-9g8d9012345678abcdefghjkmn');
    expect(snap.currentAttempt?.status).toBe('ready');
    expect(snap.lastFailedAttempt?.support_ref).toBe('vref-4f7h1234567890abcdefghjkmn');
    expect(snap.lastFailedAttempt?.close_reason).toBe('provider_unavailable');
    expect(snap.lastFailedAttempt?.ws_close_code).toBe(1008);

    const text = formatVoiceDiagnosticsText(snap);
    expect(text).toContain('Ref: vref-9g8d9012345678abcdefghjkmn');
    expect(text).toContain(
      'Last failed attempt: Ref=vref-4f7h1234567890abcdefghjkmn, code=1008, reason=provider_unavailable, side=server'
    );
  });

  it('distinguishes unknown vs skipped vs observed 0 timings and separates cue vs reply playback', () => {
    expect(formatDiagTiming(timingOk(0))).toBe('0');
    expect(formatDiagTiming(TIMING_SKIPPED)).toBe('skipped');
    expect(formatDiagTiming(TIMING_UNKNOWN)).toBe('unknown');

    const mono = 100;
    const store = new VoiceDiagnosticsStore({
      nowMono: () => mono,
    });
    store.beginConnect({
      resumed: false,
      autoTurnsRequested: false,
      autoTurnsOffered: 'no',
      activationMode: 'manual',
    });
    // Observed 0ms connect
    store.recordReady({ diagV1: true, supportRef: 'vref-0000aaaa', autoTurnsGranted: false });
    // Cue plays ok, reply fails verification -> reply skipped
    store.recordPlaybackStarted('cue');
    store.recordPlaybackEnded('cue', 'ok');
    store.recordReplyCardReceived('transcript_partial');

    const snap = store.snapshot();
    expect(snap.currentAttempt?.timings.connect).toEqual({ state: 'ok', ms: 0 });
    expect(snap.currentAttempt?.timings.mic_to_frame).toEqual({ state: 'unknown' });
    expect(snap.currentAttempt?.browser_cue_playback).toBe('ok');
    expect(snap.currentAttempt?.browser_reply_playback).toBe('skipped');
    expect(snap.currentAttempt?.speech_failed_reason).toBe('transcript_partial');

    const text = formatVoiceDiagnosticsText(snap);
    expect(text).toContain('connect=0, mic_to_frame=unknown');
    expect(text).toContain('cue_play=ok, reply_play=skipped');
    expect(text).toContain('Speech failed: transcript_partial');
  });

  it('records early disconnect with Ref: unknown and approx_client_utc labeled approx_for_log_search_only', () => {
    const store = new VoiceDiagnosticsStore({
      nowMono: () => 50,
      nowWall: () => Date.UTC(2026, 11, 23, 4, 13, 45),
    });
    store.beginConnect({
      resumed: false,
      autoTurnsRequested: false,
      autoTurnsOffered: 'no',
    });
    store.recordClose({ code: 1006, initiatingSide: 'unknown' });

    const snap = store.snapshot();
    expect(snap.currentAttempt?.support_ref).toBe('unknown');
    expect(snap.currentAttempt?.initiating_side).toBe('unknown');
    expect(snap.currentAttempt?.approx_client_utc).toBe('2026-12-23T04:13Z');
    expect(snap.currentAttempt?.approx_client_utc_note).toBe('approx_for_log_search_only');

    const text = formatVoiceDiagnosticsText(snap);
    expect(text).toContain('Ref: unknown');
    expect(text).toContain('Approx client UTC (approx_for_log_search_only): 2026-12-23T04:13Z');
  });

  it('preserves distinct recoverable session.error codes with ws_closed=false and clears on account change', async () => {
    const sockets: MockSocket[] = [];
    const audio = new FakeAudioEngine();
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

    const p = controller.connect();
    await vi.waitFor(() => expect(sockets).toHaveLength(1));
    sockets[0].open();
    const hello = JSON.parse(sockets[0].sent[0] as string) as { capabilities?: string[] };
    expect(hello.capabilities).toContain('diag_v1');

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'SENTINEL_SESSION_ID_999',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        diag_v1: true,
        support_ref: 'vref-7h8j9k2m',
      })
    );
    await p;

    const distinctCodes = [
      'invalid_message',
      'stale_epoch',
      'stale_generation',
      'not_reconciled',
      'credit_exceeded',
    ] as const;

    for (const code of distinctCodes) {
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code,
          message: 'SENTINEL_RAW_ERR_TEXT_998',
          recoverable: true,
        })
      );
    }

    const snap = controller.diagnosticsSnapshot;
    expect(snap.currentAttempt?.recoverable_errors.map((e) => e.error_code)).toEqual([
      ...distinctCodes,
    ]);
    for (const err of snap.currentAttempt?.recoverable_errors ?? []) {
      expect(err.stage).toBe('ws.recoverable_error');
      expect(err.ws_closed).toBe(false);
      expect(err.recoverable).toBe(true);
    }

    // Account teardown event clears diagnostics immediately
    window.dispatchEvent(new CustomEvent(ACCOUNT_TEARDOWN_EVENT));
    expect(controller.diagnosticsSnapshot.currentAttempt).toBeNull();
    expect(controller.diagnosticsSnapshot.lastFailedAttempt).toBeNull();
    expect(controller.diagnosticsSnapshot.attempts).toEqual([]);
  });

  it('old-peer compatibility: older Hub omitting diag_v1 records diag_v1=false and support_ref=unknown cleanly', async () => {
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: new FakeAudioEngine(),
      wsOptions: {
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    const p = controller.connect();
    await vi.waitFor(() => expect(sockets).toHaveLength(1));
    sockets[0].open();
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_old_hub',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await p;

    const snap = controller.diagnosticsSnapshot;
    expect(snap.currentAttempt?.diag_v1).toBe(false);
    expect(snap.currentAttempt?.support_ref).toBe('unknown');
    expect(controller.getState().error).toBeNull();
  });

  it('passes strict sentinel leak matrix across copied plain-text and sanitized stats (including FakeTrack.label)', async () => {
    const sockets: MockSocket[] = [];
    const audio = new FakeAudioEngine();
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

    const talkPromise = controller.toggleTalk();
    await vi.waitFor(() => expect(sockets).toHaveLength(1));
    sockets[0].open();
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'SENTINEL_SESSION_ID_999',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        diag_v1: true,
        support_ref: 'vref-3n4p5q6r',
      })
    );
    await talkPromise;

    // Emit capture frame with FakeTrack.label = SENTINEL_DEVICE_LABEL_USB_MIC_995
    audio.emitPcm?.(new Uint8Array(960), { sourcePeak: 0.5 });

    // Deliver reply card containing sentinels in summary/sender/project/message_id
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'SENTINEL_USER_UUID_999',
        sender: 'SENTINEL_PROMPT_993',
        project: 'SENTINEL_PROVIDER_URL_997',
        summary: 'SENTINEL_REPLY_BODY_994 SENTINEL_TRANSCRIPT_992 SENTINEL_API_KEY_996',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        speech_failed_reason: 'SENTINEL_RAW_ERR_TEXT_998',
      })
    );

    // Also test browser playback failure path with sentinel error text
    audio.rejectPlayback = true;
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_1',
        stream_id: 1,
        generation: 1,
        message_ids: ['SENTINEL_USER_UUID_999'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );
    sockets[0].receive(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: FrameFlags.None,
        streamId: 1,
        epoch: 1,
        generation: 1,
        sequence: 0,
        payload: new TextEncoder().encode('SENTINEL_AUDIO_PCM_991'),
      })
    );
    await vi.waitFor(() =>
      expect(controller.diagnosticsSnapshot.currentAttempt?.speech_failed_reason).toBe(
        'browser_playback_failed'
      )
    );

    const sanitizedMeter = sanitizeVoiceInputDiagnostics(controller.inputDiagnostics);
    const snap = controller.diagnosticsSnapshot;
    const plainText = formatVoiceDiagnosticsText(snap);
    const statsJson = JSON.stringify({
      midSpeechUnderruns: controller.midSpeechUnderrunCount,
      inputMeter: sanitizedMeter,
      diagnostics: snap,
    });

    // Sanity check that FakeTrack really had the sentinel on raw inputDiagnostics
    expect(controller.inputDiagnostics?.deviceLabel).toBe('SENTINEL_DEVICE_LABEL_USB_MIC_995');

    for (const sentinel of SENTINELS) {
      expect(plainText).not.toContain(sentinel);
      expect(statsJson).not.toContain(sentinel);
    }
    expect(sanitizedMeter).not.toHaveProperty('deviceLabel');
  });
});

describe('playback buffering metrics in Copy diagnostics (content-free)', () => {
  const metrics = {
    gapCount: 2,
    gapTotalMs: 420,
    gapMaxMs: 300,
    negotiatedWindow: 64,
    ackBatchSize: 4,
    minQueueDepthFrames: 12,
    workletQueueDrops: 0,
  };
  const snap = new VoiceDiagnosticsStore().snapshot();

  it('appends one measured line with no cause labels or RTT', () => {
    const text = formatVoiceDiagnosticsText(snap, metrics);
    expect(text).toContain(
      'Playback (browser measured): gaps=2 gap_total=420ms gap_max=300ms window=64 ack_batch=4 min_queue=12 queue_drops=0'
    );
    expect(text).not.toMatch(/credit.?starved|network.?starved|rtt/i);
  });

  it('reports unobserved min queue depth as unknown and omits the line without metrics', () => {
    expect(formatVoiceDiagnosticsText(snap, { ...metrics, minQueueDepthFrames: null })).toContain(
      'min_queue=unknown'
    );
    expect(formatVoiceDiagnosticsText(snap)).not.toContain('Playback (browser measured)');
  });
});
