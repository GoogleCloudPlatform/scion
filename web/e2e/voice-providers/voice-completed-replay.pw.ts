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
 * Isolated offline Chromium Playwright E2E spec for completed-card mic-off
 * replay (Part of ptone/scion#12640).
 *
 * Proves the browser WebAudio playback pipeline after capture teardown
 * (active capture -> micOff -> explicit Play on a completed card -> real
 * AudioWorklet rendering -> playback.ack(completed)) for both nonzero PCM16
 * and silent PCM16 frames, with zero production edits and zero live calls.
 *
 * Scope boundary: headless Chromium WebAudio rendering proves worklet sample
 * consumption and wire acknowledgement; it does NOT establish physical speaker
 * audibility or iOS Safari audio-session routing.
 */

import {
  expect,
  test,
  type BrowserContext,
  type Page,
  type WebSocketRoute,
} from '@playwright/test';

const SAMPLE_RATE_HZ = 24000;
const FRAME_DURATION_MS = 20;
const SAMPLES_PER_FRAME = (SAMPLE_RATE_HZ * FRAME_DURATION_MS) / 1000; // 480
const BYTES_PER_FRAME = SAMPLES_PER_FRAME * 2; // 960 bytes (PCM16 mono)

interface ProbeEvent {
  kind: 'worklet_rendered' | 'worklet_drop' | 'ws_playback_ack';
  generation?: number;
  seq?: number;
  queueDepth?: number;
  totalDrops?: number;
  playbackId?: string;
  ackedSeq?: number;
  status?: string;
}

interface ReplayProbeSnapshot {
  getUserMediaCalls: number;
  trackStates: string[];
  captureWorkletCount: number;
  captureStopMessages: number;
  playbackWorkletCount: number;
  playbackContextStates: string[];
  renderedSamples: number;
  nonzeroSamples: number;
  peakAbs: number;
  tapCallbacks: number;
  workletDrops: number;
  events: ProbeEvent[];
}

interface MockReplayHub {
  activeSockets: Set<WebSocketRoute>;
  clientMessages: Array<Record<string, unknown>>;
  binaryClientFrames: Array<{ kind: number; generation: number; seq: number }>;
}

function makeBinaryPlaybackFrame(
  epoch: number,
  streamId: number,
  generation: number,
  sequence: number,
  mode: 'nonzero' | 'silent'
): Buffer {
  const buf = Buffer.alloc(36 + BYTES_PER_FRAME);
  buf[0] = 0x56; // 'V'
  buf[1] = 0x4d; // 'M'
  buf[2] = 1; // version
  buf[3] = 2; // FrameKind.Playback
  buf.writeUInt32BE(streamId, 4);
  buf.writeBigUInt64BE(BigInt(epoch), 8);
  buf.writeBigUInt64BE(BigInt(generation), 16);
  buf.writeBigUInt64BE(BigInt(sequence), 24);
  buf.writeUInt32BE(BYTES_PER_FRAME, 32);

  if (mode === 'nonzero') {
    // 440 Hz PCM16 sine wave (amplitude ~16384 -> ~0.5 Float32 peak).
    const baseSample = sequence * SAMPLES_PER_FRAME;
    for (let i = 0; i < SAMPLES_PER_FRAME; i++) {
      const t = (baseSample + i) / SAMPLE_RATE_HZ;
      const sample = Math.round(Math.sin(2 * Math.PI * 440 * t) * 16384);
      buf.writeInt16LE(sample, 36 + i * 2);
    }
  }
  return buf;
}

async function installReplayProbe(context: BrowserContext): Promise<void> {
  await context.addInitScript(() => {
    interface InternalProbe {
      getUserMediaCalls: number;
      tracks: MediaStreamTrack[];
      captureWorkletCount: number;
      captureStopMessages: number;
      playbackWorkletCount: number;
      playbackContexts: AudioContext[];
      retainedNodes: AudioNode[];
      renderedSamples: number;
      nonzeroSamples: number;
      peakAbs: number;
      tapCallbacks: number;
      workletDrops: number;
      events: Array<{
        kind: 'worklet_rendered' | 'worklet_drop' | 'ws_playback_ack';
        generation?: number;
        seq?: number;
        queueDepth?: number;
        totalDrops?: number;
        playbackId?: string;
        ackedSeq?: number;
        status?: string;
      }>;
      resetPlaybackWindow: () => void;
      snapshot: () => {
        getUserMediaCalls: number;
        trackStates: string[];
        captureWorkletCount: number;
        captureStopMessages: number;
        playbackWorkletCount: number;
        playbackContextStates: string[];
        renderedSamples: number;
        nonzeroSamples: number;
        peakAbs: number;
        tapCallbacks: number;
        workletDrops: number;
        events: InternalProbe['events'];
      };
    }

    const probe: InternalProbe = {
      getUserMediaCalls: 0,
      tracks: [],
      captureWorkletCount: 0,
      captureStopMessages: 0,
      playbackWorkletCount: 0,
      playbackContexts: [],
      retainedNodes: [],
      renderedSamples: 0,
      nonzeroSamples: 0,
      peakAbs: 0,
      tapCallbacks: 0,
      workletDrops: 0,
      events: [],
      resetPlaybackWindow() {
        probe.renderedSamples = 0;
        probe.nonzeroSamples = 0;
        probe.peakAbs = 0;
        probe.tapCallbacks = 0;
        probe.events = [];
      },
      snapshot() {
        return {
          getUserMediaCalls: probe.getUserMediaCalls,
          trackStates: probe.tracks.map((t) => t.readyState),
          captureWorkletCount: probe.captureWorkletCount,
          captureStopMessages: probe.captureStopMessages,
          playbackWorkletCount: probe.playbackWorkletCount,
          playbackContextStates: probe.playbackContexts.map((c) => c.state),
          renderedSamples: probe.renderedSamples,
          nonzeroSamples: probe.nonzeroSamples,
          peakAbs: probe.peakAbs,
          tapCallbacks: probe.tapCallbacks,
          workletDrops: probe.workletDrops,
          events: probe.events.slice(),
        };
      },
    };

    (window as unknown as { __voiceReplayProbe?: InternalProbe }).__voiceReplayProbe = probe;

    // 1. Observe getUserMedia calls and MediaStreamTrack teardown.
    if (navigator.mediaDevices && typeof navigator.mediaDevices.getUserMedia === 'function') {
      const origGetUserMedia = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
      navigator.mediaDevices.getUserMedia = async (
        constraints?: MediaStreamConstraints
      ): Promise<MediaStream> => {
        probe.getUserMediaCalls++;
        const stream = await origGetUserMedia(constraints);
        for (const track of stream.getTracks()) {
          probe.tracks.push(track);
        }
        return stream;
      };
    }

    // 2. Observe AudioWorkletNode creation, worklet port messages, and real
    //    rendered Float32 output samples from scion-voice-playback.
    const OrigAudioWorkletNode = window.AudioWorkletNode;
    const origPortOnMessageDesc = Object.getOwnPropertyDescriptor(
      MessagePort.prototype,
      'onmessage'
    );

    window.AudioWorkletNode = new Proxy(OrigAudioWorkletNode, {
      construct(target, args: ConstructorParameters<typeof AudioWorkletNode>): AudioWorkletNode {
        const node = new target(...args);
        const [ctx, name] = args;

        if (name === 'scion-voice-capture') {
          probe.captureWorkletCount++;
          const origPost = node.port.postMessage.bind(node.port);
          node.port.postMessage = ((message: unknown, transfer?: Transferable[]) => {
            if (
              message &&
              typeof message === 'object' &&
              (message as { type?: unknown }).type === 'stop'
            ) {
              probe.captureStopMessages++;
            }
            return transfer ? origPost(message, transfer) : origPost(message);
          }) as typeof node.port.postMessage;
        } else if (name === 'scion-voice-playback') {
          probe.playbackWorkletCount++;
          if (ctx instanceof AudioContext) {
            probe.playbackContexts.push(ctx);
            // Attach a parallel read-only tap to observe actual rendered Float32
            // samples emitted by ScionVoicePlaybackProcessor.process().
            const tap = ctx.createScriptProcessor(256, 1, 1);
            const zeroGain = ctx.createGain();
            zeroGain.gain.value = 0;
            tap.onaudioprocess = (ev: AudioProcessingEvent): void => {
              const ch = ev.inputBuffer.getChannelData(0);
              probe.tapCallbacks++;
              probe.renderedSamples += ch.length;
              for (let i = 0; i < ch.length; i++) {
                const abs = Math.abs(ch[i]);
                if (abs > 1e-6) {
                  probe.nonzeroSamples++;
                }
                if (abs > probe.peakAbs) {
                  probe.peakAbs = abs;
                }
              }
            };
            node.connect(tap);
            tap.connect(zeroGain);
            zeroGain.connect(ctx.destination);
            probe.retainedNodes.push(tap, zeroGain);
          }

          if (origPortOnMessageDesc?.set && origPortOnMessageDesc?.get) {
            Object.defineProperty(node.port, 'onmessage', {
              configurable: true,
              get(): ((this: MessagePort, ev: MessageEvent) => unknown) | null {
                return origPortOnMessageDesc.get!.call(this) as
                  | ((this: MessagePort, ev: MessageEvent) => unknown)
                  | null;
              },
              set(handler: ((this: MessagePort, ev: MessageEvent) => unknown) | null): void {
                if (!handler) {
                  origPortOnMessageDesc.set!.call(this, null);
                  return;
                }
                origPortOnMessageDesc.set!.call(
                  this,
                  function (this: MessagePort, ev: MessageEvent): unknown {
                    const msg = ev.data as {
                      type?: string;
                      generation?: number;
                      seq?: number;
                      queueDepth?: number;
                      total?: number;
                    };
                    if (
                      msg?.type === 'rendered' &&
                      typeof msg.generation === 'number' &&
                      typeof msg.seq === 'number'
                    ) {
                      probe.events.push({
                        kind: 'worklet_rendered',
                        generation: msg.generation,
                        seq: msg.seq,
                        queueDepth: msg.queueDepth,
                      });
                    } else if (msg?.type === 'drop' && typeof msg.total === 'number') {
                      probe.workletDrops = msg.total;
                      probe.events.push({
                        kind: 'worklet_drop',
                        totalDrops: msg.total,
                      });
                    }
                    return handler.call(this, ev);
                  }
                );
              },
            });
          }
        }

        return node;
      },
    });

    // 3. Record outbound playback.ack sends on the same JS timeline as worklet
    //    rendered events so ordering (drain before completed ack) is exact.
    const wsProto = WebSocket.prototype as {
      send: (data: string | ArrayBufferLike | Blob | ArrayBufferView) => void;
    };
    const origWsSend = wsProto.send;
    wsProto.send = function (
      this: WebSocket,
      data: string | ArrayBufferLike | Blob | ArrayBufferView
    ): void {
      if (typeof data === 'string') {
        try {
          const parsed = JSON.parse(data) as Record<string, unknown>;
          if (parsed.type === 'playback.ack') {
            probe.events.push({
              kind: 'ws_playback_ack',
              playbackId: typeof parsed.playback_id === 'string' ? parsed.playback_id : '',
              generation: Number(parsed.generation ?? 0),
              ackedSeq: Number(parsed.seq ?? -1),
              status: typeof parsed.status === 'string' ? parsed.status : '',
            });
          }
        } catch {
          // Ignore non-JSON payloads.
        }
      }
      return origWsSend.call(this, data);
    };
  });
}

async function readProbe(page: Page): Promise<ReplayProbeSnapshot> {
  return page.evaluate(() => {
    const w = window as unknown as {
      __voiceReplayProbe: { snapshot: () => ReplayProbeSnapshot };
    };
    return w.__voiceReplayProbe.snapshot();
  });
}

async function resetPlaybackProbeWindow(page: Page): Promise<void> {
  await page.evaluate(() => {
    const w = window as unknown as {
      __voiceReplayProbe: { resetPlaybackWindow: () => void };
    };
    w.__voiceReplayProbe.resetPlaybackWindow();
  });
}

async function installSyntheticReplayHub(context: BrowserContext): Promise<MockReplayHub> {
  const hub: MockReplayHub = {
    activeSockets: new Set<WebSocketRoute>(),
    clientMessages: [],
    binaryClientFrames: [],
  };
  let sessionCounter = 0;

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
  });

  await context.routeWebSocket('**/api/v1/voice/ws', (ws) => {
    hub.activeSockets.add(ws);
    ws.onClose(() => {
      hub.activeSockets.delete(ws);
    });
    ws.onMessage((msg) => {
      if (typeof msg !== 'string') {
        const buf = Buffer.isBuffer(msg) ? msg : Buffer.from(msg);
        if (buf.byteLength >= 36 && buf[0] === 0x56 && buf[1] === 0x4d) {
          hub.binaryClientFrames.push({
            kind: buf[3],
            generation: Number(buf.readBigUInt64BE(16)),
            seq: Number(buf.readBigUInt64BE(24)),
          });
        }
        return;
      }
      const parsed = JSON.parse(msg) as Record<string, unknown>;
      hub.clientMessages.push(parsed);
      if (parsed.type === 'session.hello') {
        sessionCounter++;
        const caps = Array.isArray(parsed.capabilities) ? (parsed.capabilities as string[]) : [];
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: `vs_replay_${sessionCounter}`,
            epoch: 1,
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: SAMPLE_RATE_HZ,
              channels: 1,
              frame_duration_ms: FRAME_DURATION_MS,
            },
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            offer_status_v1: caps.includes('offer_status_v1'),
            play_retry_v1: caps.includes('play_retry_v1'),
            diag_v1: caps.includes('diag_v1'),
            catchup_recap_v1: caps.includes('catchup_recap_v1'),
            capabilities: [
              'spoken_confirm_v1',
              ...(caps.includes('reply_state_v1') ? ['reply_state_v1'] : []),
            ],
          })
        );
      }
    });
  });

  await context.route('**/api/**', (route) => {
    const path = new URL(route.request().url()).pathname;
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
        id: 'user-voice-replay',
        email: 'voice-replay@example.test',
        displayName: 'Voice Replay Tester',
        role: 'member',
        preferences: {
          voiceMode: 'toggle_talk',
          voiceHotwordPhrases: ['Hey Scion'],
          voiceTurnDetection: 'manual',
          voicePresets: { gemini: 'Aoede' },
        },
      },
    })
  );

  await context.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );

  await context.route('**/api/v1/auth/admin-status', (route) =>
    route.fulfill({ json: { isAdmin: false, isSuperAdmin: false, permissions: [] } })
  );

  await context.route('**/api/v1/experiments', (route) =>
    route.fulfill({
      json: {
        experiments: {
          'hub.voice_mode': true,
          'hub.voice_auto_turn_detection': false,
        },
      },
    })
  );

  await context.route('**/api/v1/voice/voices', (route) =>
    route.fulfill({ json: { provider: 'gemini', voices: [] } })
  );

  await context.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({
      json: {
        delegateId: 'del-replay-e2e',
        revision: 1,
        total_pending_count: 0,
        replies: [],
      },
    })
  );

  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({
      json: {
        delegateId: 'del-replay-e2e',
        revision: 1,
        dispatches: [],
        completedReplies: [],
      },
    })
  );

  return hub;
}

const VIEWPORTS = [
  { name: 'desktop-1280', width: 1280, height: 800 },
  { name: 'mobile-390', width: 390, height: 844 },
] as const;

test.describe('Completed-card mic-off replay E2E (ptone/scion#12640)', () => {
  for (const vp of VIEWPORTS) {
    test(`${vp.name}: active capture -> micOff teardown -> completed-card replay renders nonzero and silent PCM16 through playback.ack(completed)`, async ({
      browser,
    }) => {
      const context = await browser.newContext({
        viewport: { width: vp.width, height: vp.height },
        permissions: ['microphone'],
      });

      try {
        const hub = await installSyntheticReplayHub(context);
        await installReplayProbe(context);
        const page = await context.newPage();

        await page.goto('/voice', { waitUntil: 'domcontentloaded' });
        const voice = page.locator('scion-page-voice');
        await expect(voice).toBeVisible();

        // 1. Start active capture via the real mic button.
        const micBtn = page.locator('scion-voice-mic-button button.voice-mic-btn').first();
        await expect(micBtn).toBeVisible();
        await micBtn.click();

        await expect(voice.locator('[data-connection="connected"]')).toBeVisible();
        await expect
          .poll(() => hub.clientMessages.filter((m) => m.type === 'input.start').length)
          .toBe(1);
        await expect
          .poll(async () => {
            const p = await readProbe(page);
            return (
              p.getUserMediaCalls >= 1 &&
              p.captureWorkletCount >= 1 &&
              p.trackStates.includes('live')
            );
          })
          .toBe(true);

        const sockets = Array.from(hub.activeSockets);
        expect(sockets.length).toBeGreaterThanOrEqual(1);
        const ws = sockets[sockets.length - 1];

        // 2. Explicit capture teardown (micOff).
        await micBtn.click();
        await expect(voice.locator('.state-pill[data-state="mic_off"]')).toBeVisible();
        await expect
          .poll(() => hub.clientMessages.filter((m) => m.type === 'input.end').length)
          .toBe(1);
        await expect
          .poll(async () => {
            const p = await readProbe(page);
            return (
              p.captureStopMessages >= 1 &&
              p.trackStates.length > 0 &&
              p.trackStates.every((s) => s === 'ended')
            );
          })
          .toBe(true);

        // Snapshot post-teardown baseline to verify zero mic reopening later.
        const teardownProbe = await readProbe(page);
        const baselineGetUserMedia = teardownProbe.getUserMediaCalls;
        const baselineCaptureWorklets = teardownProbe.captureWorkletCount;
        const baselineInputStarts = hub.clientMessages.filter(
          (m) => m.type === 'input.start'
        ).length;
        const baselineCaptureFrames = hub.binaryClientFrames.filter((f) => f.kind === 1).length;

        // 3. Deliver a completed reply card in the active session.
        const messageId = 'msg-completed-replay-1';
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'reply.card',
            epoch: 1,
            message_id: messageId,
            sender: 'soil-checker',
            project: 'yard',
            summary: 'Compost bed moisture and pH are within target range.',
            arrival_seq: 1,
            playback_state: 'completed',
            revision: 2,
          })
        );

        const card = voice.locator(`[data-reply-card="${messageId}"]`);
        const playBtn = voice.locator(`[data-reply-play-button="${messageId}"]`);
        const statusLabel = voice.locator(`[data-reply-status="${messageId}"]`);

        await expect(card).toBeVisible();
        await expect(card).toHaveAttribute('data-playback-state', 'completed');
        await expect(statusLabel).toHaveText('Played');
        await expect(playBtn).toBeVisible();
        await expect(playBtn).toHaveText('Play');

        // Helper to exercise one full completed-card replay cycle and assert all invariants.
        const runReplayCase = async (params: {
          mode: 'nonzero' | 'silent';
          playbackId: string;
          streamId: number;
          generation: number;
          expectedTotalSelects: number;
          frameCount: number;
        }): Promise<void> => {
          const { mode, playbackId, streamId, generation, expectedTotalSelects, frameCount } =
            params;
          const finalSeq = frameCount - 1;

          await resetPlaybackProbeWindow(page);

          // Explicit Play click while mic_off.
          await playBtn.click();

          await expect
            .poll(
              () =>
                hub.clientMessages.filter(
                  (m) =>
                    m.type === 'card.action' &&
                    m.action === 'selected' &&
                    m.message_id === messageId
                ).length
            )
            .toBe(expectedTotalSelects);

          const selectedActions = hub.clientMessages.filter(
            (m) => m.type === 'card.action' && m.action === 'selected' && m.message_id === messageId
          );
          const rawAttemptId = selectedActions[selectedActions.length - 1]?.attempt_id;
          const attemptId = typeof rawAttemptId === 'string' ? rawAttemptId : '';
          expect(attemptId.length).toBeGreaterThan(0);

          // Hub starts fresh playback_id & generation.
          ws.send(
            JSON.stringify({
              v: 1,
              type: 'playback.start',
              epoch: 1,
              playback_id: playbackId,
              stream_id: streamId,
              generation,
              kind: 'reply',
              message_ids: [messageId],
              attempt_id: attemptId,
              audio: {
                encoding: 'pcm16',
                sample_rate_hz: SAMPLE_RATE_HZ,
                channels: 1,
                frame_duration_ms: FRAME_DURATION_MS,
              },
              start_seq: 0,
            })
          );

          // Stream first 4 frames (one ackBatchSize) and confirm active playback + progress ack before ending.
          for (let seq = 0; seq < 4; seq++) {
            ws.send(makeBinaryPlaybackFrame(1, streamId, generation, seq, mode));
          }

          await expect
            .poll(() =>
              hub.clientMessages.some(
                (m) =>
                  m.type === 'playback.ack' &&
                  m.playback_id === playbackId &&
                  m.generation === generation &&
                  m.status === 'progress'
              )
            )
            .toBe(true);
          await expect(card).toHaveAttribute('data-play-phase', 'playing');
          await expect(statusLabel).toHaveText('Played · Playing');
          // Must not have acknowledged completion before final frames are streamed & drained.
          expect(
            hub.clientMessages.filter(
              (m) =>
                m.type === 'playback.ack' &&
                m.playback_id === playbackId &&
                m.generation === generation &&
                m.status === 'completed'
            )
          ).toHaveLength(0);

          // Stream remaining frames and signal playback.end(generated).
          for (let seq = 4; seq < frameCount; seq++) {
            ws.send(makeBinaryPlaybackFrame(1, streamId, generation, seq, mode));
          }
          ws.send(
            JSON.stringify({
              v: 1,
              type: 'playback.end',
              epoch: 1,
              playback_id: playbackId,
              generation,
              reason: 'generated',
              last_sent_seq: finalSeq,
            })
          );

          // Wait for wire playback.ack(completed) matching final seq.
          await expect
            .poll(() =>
              hub.clientMessages.filter(
                (m) =>
                  m.type === 'playback.ack' &&
                  m.playback_id === playbackId &&
                  m.generation === generation &&
                  m.status === 'completed'
              )
            )
            .toHaveLength(1);

          // Allow a brief settle window to verify zero duplicate completed acks and zero auto-retry.
          await page.waitForTimeout(150);

          const completedAcks = hub.clientMessages.filter(
            (m) =>
              m.type === 'playback.ack' &&
              m.playback_id === playbackId &&
              m.generation === generation &&
              m.status === 'completed'
          );
          expect(completedAcks).toHaveLength(1);
          expect(completedAcks[0].seq).toBe(finalSeq);

          // Verify real worklet drain occurred BEFORE playback.ack(completed).
          const probe = await readProbe(page);
          const renderedForGen = probe.events.filter(
            (e) => e.kind === 'worklet_rendered' && e.generation === generation
          );
          const renderedSeqs = renderedForGen.map((e) => e.seq);
          expect(renderedSeqs).toEqual(Array.from({ length: frameCount }, (_, i) => i));

          const lastRenderIdx = probe.events.findIndex(
            (e) =>
              e.kind === 'worklet_rendered' && e.generation === generation && e.seq === finalSeq
          );
          const completedAckIdx = probe.events.findIndex(
            (e) =>
              e.kind === 'ws_playback_ack' &&
              e.playbackId === playbackId &&
              e.generation === generation &&
              e.status === 'completed'
          );
          expect(lastRenderIdx).toBeGreaterThanOrEqual(0);
          expect(completedAckIdx).toBeGreaterThan(lastRenderIdx);

          // Assert rendered output sample evidence independently from playback.ack.
          expect(probe.tapCallbacks).toBeGreaterThan(0);
          expect(probe.renderedSamples).toBeGreaterThan(0);
          if (mode === 'nonzero') {
            expect(probe.nonzeroSamples).toBeGreaterThan(0);
            expect(probe.peakAbs).toBeGreaterThan(0.1);
          } else {
            expect(probe.nonzeroSamples).toBe(0);
            expect(probe.peakAbs).toBe(0);
          }

          // Running output context, zero worklet queue drops, and controller metrics check.
          expect(probe.playbackWorkletCount).toBeGreaterThanOrEqual(1);
          expect(probe.playbackContextStates.length).toBeGreaterThanOrEqual(1);
          expect(probe.playbackContextStates.every((s) => s === 'running')).toBe(true);
          expect(probe.workletDrops).toBe(0);

          const controllerMetrics = await page.evaluate(async () => {
            interface VoiceControllerMod {
              getVoiceController: () => {
                playbackMetricsSnapshot: () => { workletQueueDrops: number };
                getState: () => { playbackActive: boolean; micState: string };
              };
            }
            const mod =
              (await import('/src/client/voice-controller.ts')) as unknown as VoiceControllerMod;
            const ctrl = mod.getVoiceController();
            return {
              drops: ctrl.playbackMetricsSnapshot().workletQueueDrops,
              playbackActive: ctrl.getState().playbackActive,
              micState: ctrl.getState().micState,
            };
          });
          expect(controllerMetrics.drops).toBe(0);
          expect(controllerMetrics.playbackActive).toBe(false);
          expect(controllerMetrics.micState).toBe('mic_off');

          // Return to Completed UI state.
          await expect(card).toHaveAttribute('data-playback-state', 'completed');
          await expect(card).toHaveAttribute('data-play-phase', 'idle');
          await expect(statusLabel).toHaveText('Played');
          await expect(playBtn).toHaveText('Play');
          await expect(playBtn).not.toHaveAttribute('aria-disabled', 'true');

          // Zero mic reopening, zero input.start, zero capture frames, and zero auto-retry.
          expect(probe.getUserMediaCalls).toBe(baselineGetUserMedia);
          expect(probe.captureWorkletCount).toBe(baselineCaptureWorklets);
          expect(probe.trackStates.every((s) => s === 'ended')).toBe(true);
          expect(hub.clientMessages.filter((m) => m.type === 'input.start').length).toBe(
            baselineInputStarts
          );
          expect(hub.binaryClientFrames.filter((f) => f.kind === 1).length).toBe(
            baselineCaptureFrames
          );
          await expect(voice.locator('.state-pill[data-state="mic_off"]')).toBeVisible();
          expect(
            hub.clientMessages.filter(
              (m) =>
                m.type === 'card.action' && m.action === 'selected' && m.message_id === messageId
            ).length
          ).toBe(expectedTotalSelects);
        };

        // Case A: Nonzero PCM16 replay (fresh playback_id & generation 1).
        await runReplayCase({
          mode: 'nonzero',
          playbackId: 'pb-replay-nonzero-1',
          streamId: 1,
          generation: 1,
          expectedTotalSelects: 1,
          frameCount: 8,
        });

        // Case B: Silent PCM16 replay (distinct fresh playback_id & generation 2).
        await runReplayCase({
          mode: 'silent',
          playbackId: 'pb-replay-silent-2',
          streamId: 2,
          generation: 2,
          expectedTotalSelects: 2,
          frameCount: 8,
        });
      } finally {
        await context.close();
      }
    });
  }
});
