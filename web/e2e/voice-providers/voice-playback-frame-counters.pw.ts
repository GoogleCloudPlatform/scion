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
 * Isolated offline Chromium Playwright E2E spec comparing VoiceController
 * playback PCM16 frame counters against an independent Chromium WebAudio output
 * sample tap and synthetic Hub emitted frame totals (Part of ptone/scion#12640).
 *
 * Covers:
 * - Completed-card mic-off replay (active capture -> micOff -> explicit Play ->
 *   fresh playback_id/generation -> worklet drain before single completed ack
 *   matching final seq -> mic remains off) for both nonzero and silent PCM16
 * - Cue exclusion (both FrameFlags.Cue and unmarked flags=0 cue frames)
 * - Empty (0-byte / 1-byte) and partial-tail padded input exclusion
 * - Stale and superseded generation exclusion
 * - Strictly content-free controller inspection surface
 *
 * Scope boundary: headless Chromium WebAudio output tap verification proves
 * synthetic browser rendering and counter parity only; it does NOT claim
 * physical speaker/device audibility.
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
const FRAME_KIND_PLAYBACK = 2;
const FRAME_FLAG_CUE = 0x08;

type FramePayloadKind = 'nonzero' | 'silent' | 'partial_tail_padded' | 'empty_0' | 'empty_1';

interface ProbeEvent {
  kind: 'worklet_rendered' | 'worklet_drop' | 'ws_playback_ack';
  generation?: number;
  seq?: number;
  queueDepth?: number;
  consumed?: boolean;
  nonzero?: boolean;
  isCue?: boolean;
  totalDrops?: number;
  playbackId?: string;
  ackedSeq?: number;
  status?: string;
}

interface CounterProbeSnapshot {
  getUserMediaCalls: number;
  trackStates: string[];
  captureWorkletCount: number;
  captureStopMessages: number;
  playbackWorkletCount: number;
  playbackContextStates: string[];
  sampleRate: number;
  renderedSamples: number;
  nonzeroSamples: number;
  peakAbs: number;
  tapCallbacks: number;
  workletDrops: number;
  events: ProbeEvent[];
}

interface ControllerInspectionSnapshot {
  frameCounters: {
    renderedPcmFrames: number;
    renderedNonzeroPcmFrames: number;
  };
  frameCounterKeys: string[];
  metrics: {
    workletQueueDrops: number;
    renderedPcmFrames?: number;
    renderedNonzeroPcmFrames?: number;
  };
  windowStatsPlaybackMetrics?: {
    renderedPcmFrames?: number;
    renderedNonzeroPcmFrames?: number;
  };
  playbackActive: boolean;
  micState: string;
}

interface MockCounterHub {
  activeSockets: Set<WebSocketRoute>;
  clientMessages: Array<Record<string, unknown>>;
  binaryClientFrames: Array<{ kind: number; generation: number; seq: number }>;
}

/**
 * Mirrors Hub `pkg/voiceproto/session.go` content-free PCM16 counting rules:
 * non-cue frames with >= 2 payload bytes count as 1 emitted wire frame, and
 * nonzero iff any little-endian int16 sample != 0.
 */
function buildSyntheticPlaybackFrame(params: {
  epoch: number;
  streamId: number;
  generation: number;
  sequence: number;
  payloadKind: FramePayloadKind;
  flags?: number;
}): { wire: Buffer; hubEmitted: number; hubNonzero: number } {
  const { epoch, streamId, generation, sequence, payloadKind, flags = 0 } = params;

  let payload: Buffer;
  if (payloadKind === 'empty_0') {
    payload = Buffer.alloc(0);
  } else if (payloadKind === 'empty_1') {
    payload = Buffer.from([0x7f]);
  } else {
    payload = Buffer.alloc(BYTES_PER_FRAME);
    if (payloadKind === 'nonzero') {
      const baseSample = sequence * SAMPLES_PER_FRAME;
      for (let i = 0; i < SAMPLES_PER_FRAME; i++) {
        const t = (baseSample + i) / SAMPLE_RATE_HZ;
        const sample = Math.round(Math.sin(2 * Math.PI * 440 * t) * 16384);
        payload.writeInt16LE(sample, i * 2);
      }
    } else if (payloadKind === 'partial_tail_padded') {
      // 100 nonzero samples followed by 380 zero-pad samples in a single negotiated wire frame.
      for (let i = 0; i < 100; i++) {
        const sample = Math.round(Math.sin((2 * Math.PI * 440 * i) / SAMPLE_RATE_HZ) * 16384);
        payload.writeInt16LE(sample, i * 2);
      }
    }
  }

  const wire = Buffer.alloc(36 + payload.byteLength);
  wire[0] = 0x56; // 'V'
  wire[1] = 0x4d; // 'M'
  wire[2] = 1; // version
  wire[3] = FRAME_KIND_PLAYBACK | (flags & 0x0c);
  wire.writeUInt32BE(streamId, 4);
  wire.writeBigUInt64BE(BigInt(epoch), 8);
  wire.writeBigUInt64BE(BigInt(generation), 16);
  wire.writeBigUInt64BE(BigInt(sequence), 24);
  wire.writeUInt32BE(payload.byteLength, 32);
  payload.copy(wire, 36);

  const isCueFlag = (flags & FRAME_FLAG_CUE) !== 0;
  let hubEmitted = 0;
  let hubNonzero = 0;
  if (!isCueFlag && payload.byteLength >= 2) {
    hubEmitted = 1;
    for (let i = 0; i + 1 < payload.byteLength; i += 2) {
      if (payload.readInt16LE(i) !== 0) {
        hubNonzero = 1;
        break;
      }
    }
  }
  return { wire, hubEmitted, hubNonzero };
}

const E2E_OUTPUT_TAP_WORKLET_SOURCE = `
class E2EOutputTapProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this.renderedSamples = 0;
    this.nonzeroSamples = 0;
    this.peakAbs = 0;
    this.quanta = 0;
    this.port.onmessage = (ev) => {
      const msg = ev.data || {};
      if (msg.type === 'reset') {
        this.renderedSamples = 0;
        this.nonzeroSamples = 0;
        this.peakAbs = 0;
        this.quanta = 0;
        this.port.postMessage({ type: 'reset_ack', reqId: msg.reqId });
      } else if (msg.type === 'snapshot') {
        this.port.postMessage({
          type: 'snapshot',
          reqId: msg.reqId,
          renderedSamples: this.renderedSamples,
          nonzeroSamples: this.nonzeroSamples,
          peakAbs: this.peakAbs,
          quanta: this.quanta,
        });
      }
    };
  }
  process(inputs) {
    const ch = inputs[0] && inputs[0][0];
    if (ch) {
      this.quanta++;
      this.renderedSamples += ch.length;
      for (let i = 0; i < ch.length; i++) {
        const abs = Math.abs(ch[i]);
        if (abs > 1e-6) this.nonzeroSamples++;
        if (abs > this.peakAbs) this.peakAbs = abs;
      }
    }
    return true;
  }
}
registerProcessor('e2e-output-tap', E2EOutputTapProcessor);
`;

async function installOutputTapProbe(context: BrowserContext): Promise<void> {
  await context.addInitScript((tapWorkletSource: string) => {
    interface TapStats {
      renderedSamples: number;
      nonzeroSamples: number;
      peakAbs: number;
      quanta: number;
    }

    interface InternalProbe {
      getUserMediaCalls: number;
      tracks: MediaStreamTrack[];
      captureWorkletCount: number;
      captureStopMessages: number;
      playbackWorkletCount: number;
      playbackContexts: AudioContext[];
      sampleRate: number;
      retainedNodes: AudioNode[];
      tapNode: AudioWorkletNode | null;
      nextReqId: number;
      pendingTapRequests: Map<number, (data: TapStats) => void>;
      workletDrops: number;
      events: Array<{
        kind: 'worklet_rendered' | 'worklet_drop' | 'ws_playback_ack';
        generation?: number;
        seq?: number;
        queueDepth?: number;
        consumed?: boolean;
        nonzero?: boolean;
        isCue?: boolean;
        totalDrops?: number;
        playbackId?: string;
        ackedSeq?: number;
        status?: string;
      }>;
      resetPlaybackWindow: () => Promise<void>;
      snapshot: () => Promise<{
        getUserMediaCalls: number;
        trackStates: string[];
        captureWorkletCount: number;
        captureStopMessages: number;
        playbackWorkletCount: number;
        playbackContextStates: string[];
        sampleRate: number;
        renderedSamples: number;
        nonzeroSamples: number;
        peakAbs: number;
        tapCallbacks: number;
        workletDrops: number;
        events: InternalProbe['events'];
      }>;
    }

    const requestTap = (type: 'reset' | 'snapshot'): Promise<TapStats> => {
      const node = probe.tapNode;
      if (!node) {
        return Promise.resolve({ renderedSamples: 0, nonzeroSamples: 0, peakAbs: 0, quanta: 0 });
      }
      const reqId = ++probe.nextReqId;
      return new Promise<TapStats>((resolve) => {
        probe.pendingTapRequests.set(reqId, resolve);
        node.port.postMessage({ type, reqId });
      });
    };

    const probe: InternalProbe = {
      getUserMediaCalls: 0,
      tracks: [],
      captureWorkletCount: 0,
      captureStopMessages: 0,
      playbackWorkletCount: 0,
      playbackContexts: [],
      sampleRate: 0,
      retainedNodes: [],
      tapNode: null,
      nextReqId: 0,
      pendingTapRequests: new Map(),
      workletDrops: 0,
      events: [],
      async resetPlaybackWindow() {
        probe.events = [];
        await requestTap('reset');
      },
      async snapshot() {
        const tap = await requestTap('snapshot');
        return {
          getUserMediaCalls: probe.getUserMediaCalls,
          trackStates: probe.tracks.map((t) => t.readyState),
          captureWorkletCount: probe.captureWorkletCount,
          captureStopMessages: probe.captureStopMessages,
          playbackWorkletCount: probe.playbackWorkletCount,
          playbackContextStates: probe.playbackContexts.map((c) => c.state),
          sampleRate: probe.sampleRate,
          renderedSamples: tap.renderedSamples,
          nonzeroSamples: tap.nonzeroSamples,
          peakAbs: tap.peakAbs,
          tapCallbacks: tap.quanta,
          workletDrops: probe.workletDrops,
          events: probe.events.slice(),
        };
      },
    };

    (window as unknown as { __voiceCounterProbe?: InternalProbe }).__voiceCounterProbe = probe;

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

    // 2. Preload our independent audio-thread observer worklet alongside
    //    the app's AudioWorklet module so it connects synchronously before any frames render.
    const tapLoadedWorklets = new WeakSet<Worklet>();
    let tapBlobUrl: string | null = null;
    if (typeof Worklet !== 'undefined' && Worklet.prototype) {
      const addModuleDesc = Object.getOwnPropertyDescriptor(Worklet.prototype, 'addModule');
      const origAddModule =
        typeof addModuleDesc?.value === 'function'
          ? (addModuleDesc.value as (
              this: Worklet,
              moduleURL: string | URL,
              options?: WorkletOptions
            ) => Promise<void>)
          : null;
      if (origAddModule) {
        Worklet.prototype.addModule = async function (
          this: Worklet,
          moduleURL: string | URL,
          options?: WorkletOptions
        ): Promise<void> {
          const urlStr = String(moduleURL);
          if (tapBlobUrl && urlStr === tapBlobUrl) {
            return origAddModule.call(this, moduleURL, options);
          }
          const tasks: Array<Promise<void>> = [origAddModule.call(this, moduleURL, options)];
          if (!tapLoadedWorklets.has(this)) {
            tapLoadedWorklets.add(this);
            tapBlobUrl ??= URL.createObjectURL(
              new Blob([tapWorkletSource], { type: 'application/javascript' })
            );
            tasks.push(origAddModule.call(this, tapBlobUrl));
          }
          await Promise.all(tasks);
        };
      }
    }

    // 3. Attach the independent audio-thread observer AudioWorkletNode to scion-voice-playback
    //    and record worklet port messages on the same timeline as playback.ack.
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
            probe.sampleRate = ctx.sampleRate;
            const tapNode = new target(ctx, 'e2e-output-tap', {
              numberOfInputs: 1,
              numberOfOutputs: 1,
              channelCount: 1,
            });
            tapNode.port.onmessage = (ev: MessageEvent): void => {
              const data = ev.data as {
                type?: string;
                reqId?: number;
                renderedSamples?: number;
                nonzeroSamples?: number;
                peakAbs?: number;
                quanta?: number;
              };
              if (typeof data?.reqId === 'number') {
                const resolver = probe.pendingTapRequests.get(data.reqId);
                if (resolver) {
                  probe.pendingTapRequests.delete(data.reqId);
                  resolver({
                    renderedSamples: data.renderedSamples ?? 0,
                    nonzeroSamples: data.nonzeroSamples ?? 0,
                    peakAbs: data.peakAbs ?? 0,
                    quanta: data.quanta ?? 0,
                  });
                }
              }
            };
            const zeroGain = ctx.createGain();
            zeroGain.gain.value = 0;
            node.connect(tapNode);
            tapNode.connect(zeroGain);
            zeroGain.connect(ctx.destination);
            probe.tapNode = tapNode;
            probe.retainedNodes.push(tapNode, zeroGain);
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
                      consumed?: boolean;
                      nonzero?: boolean;
                      isCue?: boolean;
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
                        consumed: Boolean(msg.consumed),
                        nonzero: Boolean(msg.nonzero),
                        isCue: Boolean(msg.isCue),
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

    // 3. Record outbound playback.ack sends on the same JS timeline.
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
  }, E2E_OUTPUT_TAP_WORKLET_SOURCE);
}

async function readProbe(page: Page): Promise<CounterProbeSnapshot> {
  return page.evaluate(async () => {
    const w = window as unknown as {
      __voiceCounterProbe: { snapshot: () => Promise<CounterProbeSnapshot> };
    };
    return w.__voiceCounterProbe.snapshot();
  });
}

async function resetProbeWindow(page: Page): Promise<void> {
  await page.evaluate(async () => {
    const w = window as unknown as {
      __voiceCounterProbe: { resetPlaybackWindow: () => Promise<void> };
    };
    await w.__voiceCounterProbe.resetPlaybackWindow();
  });
}

async function readControllerInspection(page: Page): Promise<ControllerInspectionSnapshot> {
  return page.evaluate(async () => {
    interface VoiceControllerMod {
      getVoiceController: () => {
        playbackFrameCountersSnapshot: () => {
          renderedPcmFrames: number;
          renderedNonzeroPcmFrames: number;
        };
        playbackMetricsSnapshot: () => {
          workletQueueDrops: number;
          renderedPcmFrames?: number;
          renderedNonzeroPcmFrames?: number;
        };
        getState: () => { playbackActive: boolean; micState: string };
      };
    }
    const mod = (await import('/src/client/voice-controller.ts')) as unknown as VoiceControllerMod;
    const ctrl = mod.getVoiceController();
    const frameCounters = ctrl.playbackFrameCountersSnapshot();
    const metrics = ctrl.playbackMetricsSnapshot();
    const state = ctrl.getState();
    const stats = (
      window as unknown as {
        __scionVoiceStats?: () => {
          playbackMetrics?: {
            renderedPcmFrames?: number;
            renderedNonzeroPcmFrames?: number;
          };
        };
      }
    ).__scionVoiceStats?.();
    return {
      frameCounters,
      frameCounterKeys: Object.keys(frameCounters).sort(),
      metrics: {
        workletQueueDrops: metrics.workletQueueDrops,
        renderedPcmFrames: metrics.renderedPcmFrames,
        renderedNonzeroPcmFrames: metrics.renderedNonzeroPcmFrames,
      },
      windowStatsPlaybackMetrics: stats?.playbackMetrics
        ? {
            renderedPcmFrames: stats.playbackMetrics.renderedPcmFrames,
            renderedNonzeroPcmFrames: stats.playbackMetrics.renderedNonzeroPcmFrames,
          }
        : undefined,
      playbackActive: state.playbackActive,
      micState: state.micState,
    };
  });
}

async function installSyntheticCounterHub(context: BrowserContext): Promise<MockCounterHub> {
  const hub: MockCounterHub = {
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
            session_id: `vs_counter_${sessionCounter}`,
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
        id: 'user-voice-counters',
        email: 'voice-counters@example.test',
        displayName: 'Voice Counters Tester',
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
        delegateId: 'del-counters-e2e',
        revision: 1,
        total_pending_count: 0,
        replies: [],
      },
    })
  );

  await context.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({
      json: {
        delegateId: 'del-counters-e2e',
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

test.describe('Controller playback frame counters vs Chromium output tap (ptone/scion#12640)', () => {
  for (const vp of VIEWPORTS) {
    test(`${vp.name}: proves parity across nonzero, silent, cue exclusion, empty/padding-only, stale/superseded gen, and mic-off replay`, async ({
      browser,
    }) => {
      const context = await browser.newContext({
        viewport: { width: vp.width, height: vp.height },
        permissions: ['microphone'],
      });

      try {
        const hub = await installSyntheticCounterHub(context);
        await installOutputTapProbe(context);
        const page = await context.newPage();

        await page.goto('/voice', { waitUntil: 'domcontentloaded' });
        const voice = page.locator('scion-page-voice');
        await expect(voice).toBeVisible();

        // 1. Active capture -> explicit micOff teardown.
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

        await micBtn.click();
        await expect(voice.locator('.state-pill[data-state="mic_off"]')).toBeVisible();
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

        const teardownProbe = await readProbe(page);
        const baselineGetUserMedia = teardownProbe.getUserMediaCalls;
        const baselineCaptureWorklets = teardownProbe.captureWorkletCount;
        const baselineInputStarts = hub.clientMessages.filter(
          (m) => m.type === 'input.start'
        ).length;
        const baselineCaptureFrames = hub.binaryClientFrames.filter((f) => f.kind === 1).length;

        // Deliver a completed reply card for mic-off replay testing.
        const messageId = 'msg-counter-replay-1';
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'reply.card',
            epoch: 1,
            message_id: messageId,
            sender: 'greenhouse-sensor',
            project: 'yard',
            summary: 'Irrigation schedule and soil readings are nominal.',
            arrival_seq: 1,
            playback_state: 'completed',
            revision: 2,
          })
        );

        const card = voice.locator(`[data-reply-card="${messageId}"]`);
        const playBtn = voice.locator(`[data-reply-play-button="${messageId}"]`);
        await expect(card).toBeVisible();
        await expect(playBtn).toBeVisible();

        let selectClicks = 0;

        // Helper for a completed-card mic-off replay with quantitative counter + tap parity assertions.
        const runCompletedCardReplay = async (params: {
          playbackId: string;
          streamId: number;
          generation: number;
          frames: FramePayloadKind[];
          tapCheck:
            | { kind: 'full_frames' }
            | { kind: 'partial_tail'; fullNonzeroFrames: number; partialNonzeroSamples: number };
        }): Promise<{ hubEmitted: number; hubNonzero: number }> => {
          const { playbackId, streamId, generation, frames, tapCheck } = params;
          const finalSeq = frames.length - 1;
          selectClicks++;

          await resetProbeWindow(page);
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
            .toBe(selectClicks);

          const selectedActions = hub.clientMessages.filter(
            (m) => m.type === 'card.action' && m.action === 'selected' && m.message_id === messageId
          );
          const rawAttemptId = selectedActions[selectedActions.length - 1]?.attempt_id;
          const attemptId = typeof rawAttemptId === 'string' ? rawAttemptId : '';
          expect(attemptId.length).toBeGreaterThan(0);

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

          let hubEmitted = 0;
          let hubNonzero = 0;
          for (let seq = 0; seq < frames.length; seq++) {
            const built = buildSyntheticPlaybackFrame({
              epoch: 1,
              streamId,
              generation,
              sequence: seq,
              payloadKind: frames[seq],
            });
            hubEmitted += built.hubEmitted;
            hubNonzero += built.hubNonzero;
            ws.send(built.wire);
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

          // Wait for the independent audio-thread observer worklet tap to observe
          // at least the rendered wire frames before reading sample totals.
          await expect
            .poll(async () => {
              const p = await readProbe(page);
              if (p.sampleRate <= 0 || p.tapCallbacks === 0) return false;
              const samplesPerWireFrame = Math.round(
                (SAMPLES_PER_FRAME * p.sampleRate) / SAMPLE_RATE_HZ
              );
              return p.renderedSamples >= Math.max(128, hubEmitted * samplesPerWireFrame);
            })
            .toBe(true);
          // For nonzero streams, wait until the audio-thread tap has observed the
          // rendered nonzero samples; for silent/empty streams, idle WebAudio padding
          // is also zero so the tap verifies active quanta and strictly zero nonzero output.
          await expect
            .poll(async () => {
              const p = await readProbe(page);
              const samplesPerWireFrame = Math.round(
                (SAMPLES_PER_FRAME * p.sampleRate) / SAMPLE_RATE_HZ
              );
              if (tapCheck.kind === 'partial_tail') {
                const minExpected = Math.floor(
                  (tapCheck.fullNonzeroFrames * 0.9 +
                    (tapCheck.partialNonzeroSamples / SAMPLES_PER_FRAME) * 0.85) *
                    samplesPerWireFrame
                );
                return p.nonzeroSamples >= minExpected;
              }
              if (hubNonzero > 0) {
                return p.nonzeroSamples >= Math.floor(hubNonzero * 0.9 * samplesPerWireFrame);
              }
              return p.tapCallbacks >= 2;
            })
            .toBe(true);

          const completedAcks = hub.clientMessages.filter(
            (m) =>
              m.type === 'playback.ack' &&
              m.playback_id === playbackId &&
              m.generation === generation &&
              m.status === 'completed'
          );
          expect(completedAcks).toHaveLength(1);
          expect(completedAcks[0].seq).toBe(finalSeq);
          // Wire playback.ack schema remains strictly unchanged.
          expect(completedAcks[0]).not.toHaveProperty('renderedPcmFrames');
          expect(completedAcks[0]).not.toHaveProperty('renderedNonzeroPcmFrames');

          // Real worklet drain happened BEFORE playback.ack(completed).
          const probe = await readProbe(page);
          const renderedForGen = probe.events.filter(
            (e) => e.kind === 'worklet_rendered' && e.generation === generation
          );
          expect(renderedForGen.map((e) => e.seq)).toEqual(
            Array.from({ length: frames.length }, (_, i) => i)
          );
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

          // Compare controller counters against Hub emitted frames AND quantitatively
          // against the independent Chromium output sample tap.
          const inspection = await readControllerInspection(page);
          expect(inspection.frameCounterKeys).toEqual([
            'renderedNonzeroPcmFrames',
            'renderedPcmFrames',
          ]);
          expect(inspection.frameCounters).toEqual({
            renderedPcmFrames: hubEmitted,
            renderedNonzeroPcmFrames: hubNonzero,
          });
          expect(inspection.metrics.renderedPcmFrames).toBe(hubEmitted);
          expect(inspection.metrics.renderedNonzeroPcmFrames).toBe(hubNonzero);
          expect(inspection.windowStatsPlaybackMetrics).toEqual({
            renderedPcmFrames: hubEmitted,
            renderedNonzeroPcmFrames: hubNonzero,
          });
          expect(inspection.metrics.workletQueueDrops).toBe(0);
          expect(inspection.playbackActive).toBe(false);
          expect(inspection.micState).toBe('mic_off');

          expect(probe.sampleRate).toBeGreaterThan(0);
          expect(probe.tapCallbacks).toBeGreaterThan(0);
          const deviceSamplesPerWireFrame = Math.round(
            (SAMPLES_PER_FRAME * probe.sampleRate) / SAMPLE_RATE_HZ
          );
          // Every counted wire frame must be backed by real resampled output samples.
          expect(probe.renderedSamples).toBeGreaterThanOrEqual(
            inspection.frameCounters.renderedPcmFrames * deviceSamplesPerWireFrame
          );

          if (tapCheck.kind === 'partial_tail') {
            const minNonzero = Math.floor(
              (tapCheck.fullNonzeroFrames * 0.9 +
                (tapCheck.partialNonzeroSamples / SAMPLES_PER_FRAME) * 0.85) *
                deviceSamplesPerWireFrame
            );
            const maxNonzero = Math.ceil(
              (tapCheck.fullNonzeroFrames +
                tapCheck.partialNonzeroSamples / SAMPLES_PER_FRAME +
                0.05) *
                deviceSamplesPerWireFrame
            );
            expect(probe.nonzeroSamples).toBeGreaterThanOrEqual(minNonzero);
            expect(probe.nonzeroSamples).toBeLessThanOrEqual(maxNonzero);
            expect(probe.peakAbs).toBeGreaterThan(0.1);
            // Tap-derived nonzero wire frame count matches controller counter directly.
            expect(inspection.frameCounters.renderedNonzeroPcmFrames).toBe(
              Math.ceil(probe.nonzeroSamples / deviceSamplesPerWireFrame)
            );
          } else {
            // Quantitative tap-derived nonzero frame count compared directly to controller
            // (independent of hubNonzero: fails if silent/empty frames are counted nonzero
            // or if nonzero frames are dropped).
            const tapMeasuredNonzeroFrames = Math.round(
              probe.nonzeroSamples / deviceSamplesPerWireFrame
            );
            expect(inspection.frameCounters.renderedNonzeroPcmFrames).toBe(
              tapMeasuredNonzeroFrames
            );
            if (tapMeasuredNonzeroFrames === 0) {
              expect(probe.nonzeroSamples).toBe(0);
              expect(probe.peakAbs).toBe(0);
            } else {
              expect(probe.nonzeroSamples).toBeGreaterThanOrEqual(
                Math.floor(
                  inspection.frameCounters.renderedNonzeroPcmFrames *
                    0.9 *
                    deviceSamplesPerWireFrame
                )
              );
              expect(probe.nonzeroSamples).toBeLessThanOrEqual(
                Math.ceil(
                  (inspection.frameCounters.renderedNonzeroPcmFrames + 0.05) *
                    deviceSamplesPerWireFrame
                )
              );
              expect(probe.peakAbs).toBeGreaterThan(0.1);
            }
          }

          return { hubEmitted, hubNonzero };
        };

        // Case 1: Nonzero PCM16 completed-card mic-off replay (8 nonzero wire frames).
        await runCompletedCardReplay({
          playbackId: 'pb_ctr_nonzero',
          streamId: 101,
          generation: 1,
          frames: Array.from({ length: 8 }, () => 'nonzero'),
          tapCheck: { kind: 'full_frames' },
        });

        // Case 2: Cue exclusion — both FrameFlags.Cue and unmarked flags=0 cue frames.
        // Cue renders real nonzero audio on the Chromium output tap, yet must neither
        // reset nor increment the speech counters (remains 8 / 8 from Case 1).
        await resetProbeWindow(page);
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_ctr_cue',
            stream_id: 102,
            generation: 2,
            kind: 'cue',
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: SAMPLE_RATE_HZ,
              channels: 1,
              frame_duration_ms: FRAME_DURATION_MS,
            },
            start_seq: 0,
          })
        );
        ws.send(
          buildSyntheticPlaybackFrame({
            epoch: 1,
            streamId: 102,
            generation: 2,
            sequence: 0,
            payloadKind: 'nonzero',
            flags: FRAME_FLAG_CUE,
          }).wire
        );
        ws.send(
          buildSyntheticPlaybackFrame({
            epoch: 1,
            streamId: 102,
            generation: 2,
            sequence: 1,
            payloadKind: 'nonzero',
            flags: 0, // unmarked cue frame on wire
          }).wire
        );
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'playback.end',
            epoch: 1,
            playback_id: 'pb_ctr_cue',
            generation: 2,
            reason: 'generated',
            last_sent_seq: 1,
          })
        );
        await expect
          .poll(() =>
            hub.clientMessages.filter(
              (m) =>
                m.type === 'playback.ack' &&
                m.playback_id === 'pb_ctr_cue' &&
                m.generation === 2 &&
                m.status === 'completed'
            )
          )
          .toHaveLength(1);
        await expect
          .poll(async () => {
            const p = await readProbe(page);
            if (p.sampleRate <= 0) return false;
            const samplesPerWireFrame = Math.round(
              (SAMPLES_PER_FRAME * p.sampleRate) / SAMPLE_RATE_HZ
            );
            return p.nonzeroSamples >= Math.floor(2 * 0.9 * samplesPerWireFrame);
          })
          .toBe(true);

        const cueProbe = await readProbe(page);
        const cueDeviceSamplesPerFrame = Math.round(
          (SAMPLES_PER_FRAME * cueProbe.sampleRate) / SAMPLE_RATE_HZ
        );
        expect(Math.round(cueProbe.nonzeroSamples / cueDeviceSamplesPerFrame)).toBe(2);
        expect(cueProbe.peakAbs).toBeGreaterThan(0.1);
        expect(
          cueProbe.events
            .filter((e) => e.kind === 'worklet_rendered' && e.generation === 2)
            .every((e) => e.isCue === true)
        ).toBe(true);
        const afterCue = await readControllerInspection(page);
        expect(afterCue.frameCounters).toEqual({
          renderedPcmFrames: 8,
          renderedNonzeroPcmFrames: 8,
        });

        // Case 3: Silent PCM16 completed-card mic-off replay (6 zero-filled wire frames).
        await runCompletedCardReplay({
          playbackId: 'pb_ctr_silent',
          streamId: 103,
          generation: 3,
          frames: Array.from({ length: 6 }, () => 'silent'),
          tapCheck: { kind: 'full_frames' },
        });

        // Case 4a: Mixed empty (0-byte, 1-byte) + nonzero + partial-tail padded input.
        // Only the 3 non-empty wire frames count (3 / 3); empty frames do not count;
        // WebAudio out.fill(0) quantum padding adds 0; completed ack still matches seq=4.
        await runCompletedCardReplay({
          playbackId: 'pb_ctr_mixed_empty',
          streamId: 104,
          generation: 4,
          frames: ['empty_0', 'empty_1', 'nonzero', 'nonzero', 'partial_tail_padded'],
          tapCheck: {
            kind: 'partial_tail',
            fullNonzeroFrames: 2,
            partialNonzeroSamples: 100,
          },
        });

        // Case 4b: Purely empty input (0-byte + 1-byte): counters strictly 0 / 0, tap 0 nonzero.
        await runCompletedCardReplay({
          playbackId: 'pb_ctr_all_empty',
          streamId: 105,
          generation: 5,
          frames: ['empty_0', 'empty_1'],
          tapCheck: { kind: 'full_frames' },
        });

        // Case 5: Stale and superseded generation exclusion.
        // Start gen=6, render 2 nonzero frames, inject stale gen=5 start + frame,
        // then supersede with gen=7 (1 silent + 2 nonzero) while injecting late gen=6 frames.
        await resetProbeWindow(page);
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_ctr_superseded',
            stream_id: 106,
            generation: 6,
            kind: 'reply',
            message_ids: [messageId],
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: SAMPLE_RATE_HZ,
              channels: 1,
              frame_duration_ms: FRAME_DURATION_MS,
            },
            start_seq: 0,
          })
        );
        for (let seq = 0; seq < 2; seq++) {
          ws.send(
            buildSyntheticPlaybackFrame({
              epoch: 1,
              streamId: 106,
              generation: 6,
              sequence: seq,
              payloadKind: 'nonzero',
            }).wire
          );
        }
        await expect
          .poll(async () => (await readControllerInspection(page)).frameCounters)
          .toEqual({ renderedPcmFrames: 2, renderedNonzeroPcmFrames: 2 });

        // Stale gen=5 start and frame must be ignored and must not reset gen=6 counters.
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_ctr_stale_5',
            stream_id: 105,
            generation: 5,
            kind: 'reply',
            message_ids: [messageId],
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: SAMPLE_RATE_HZ,
              channels: 1,
              frame_duration_ms: FRAME_DURATION_MS,
            },
            start_seq: 0,
          })
        );
        ws.send(
          buildSyntheticPlaybackFrame({
            epoch: 1,
            streamId: 105,
            generation: 5,
            sequence: 0,
            payloadKind: 'nonzero',
          }).wire
        );
        await page.waitForTimeout(80);
        expect((await readControllerInspection(page)).frameCounters).toEqual({
          renderedPcmFrames: 2,
          renderedNonzeroPcmFrames: 2,
        });

        // Supersede gen=6 with gen=7 (1 silent + 2 nonzero) and inject late gen=6 frames.
        await resetProbeWindow(page);
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_ctr_winner_7',
            stream_id: 107,
            generation: 7,
            kind: 'reply',
            message_ids: [messageId],
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: SAMPLE_RATE_HZ,
              channels: 1,
              frame_duration_ms: FRAME_DURATION_MS,
            },
            start_seq: 0,
          })
        );
        // Late superseded gen=6 frame after gen=7 started must be dropped.
        ws.send(
          buildSyntheticPlaybackFrame({
            epoch: 1,
            streamId: 106,
            generation: 6,
            sequence: 2,
            payloadKind: 'nonzero',
          }).wire
        );
        const gen7Kinds: FramePayloadKind[] = ['silent', 'nonzero', 'nonzero'];
        let gen7HubEmitted = 0;
        let gen7HubNonzero = 0;
        for (let seq = 0; seq < gen7Kinds.length; seq++) {
          const built = buildSyntheticPlaybackFrame({
            epoch: 1,
            streamId: 107,
            generation: 7,
            sequence: seq,
            payloadKind: gen7Kinds[seq],
          });
          gen7HubEmitted += built.hubEmitted;
          gen7HubNonzero += built.hubNonzero;
          ws.send(built.wire);
        }
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'playback.end',
            epoch: 1,
            playback_id: 'pb_ctr_winner_7',
            generation: 7,
            reason: 'generated',
            last_sent_seq: gen7Kinds.length - 1,
          })
        );
        await expect
          .poll(() =>
            hub.clientMessages.filter(
              (m) =>
                m.type === 'playback.ack' &&
                m.playback_id === 'pb_ctr_winner_7' &&
                m.generation === 7 &&
                m.status === 'completed'
            )
          )
          .toHaveLength(1);
        await expect
          .poll(async () => {
            const p = await readProbe(page);
            if (p.sampleRate <= 0) return false;
            const samplesPerWireFrame = Math.round(
              (SAMPLES_PER_FRAME * p.sampleRate) / SAMPLE_RATE_HZ
            );
            return (
              p.renderedSamples >= 3 * samplesPerWireFrame &&
              p.nonzeroSamples >= Math.floor(2 * 0.9 * samplesPerWireFrame)
            );
          })
          .toBe(true);

        const gen7Inspection = await readControllerInspection(page);
        const gen7Probe = await readProbe(page);
        const gen7SamplesPerFrame = Math.round(
          (SAMPLES_PER_FRAME * gen7Probe.sampleRate) / SAMPLE_RATE_HZ
        );
        expect(gen7Inspection.frameCounters).toEqual({
          renderedPcmFrames: gen7HubEmitted,
          renderedNonzeroPcmFrames: gen7HubNonzero,
        });
        expect(gen7Inspection.frameCounters).toEqual({
          renderedPcmFrames: 3,
          renderedNonzeroPcmFrames: 2,
        });
        // Quantitative tap comparison for mixed silent+nonzero stream (1 silent + 2 nonzero):
        expect(gen7Probe.renderedSamples).toBeGreaterThanOrEqual(
          gen7Inspection.frameCounters.renderedPcmFrames * gen7SamplesPerFrame
        );
        expect(gen7Inspection.frameCounters.renderedNonzeroPcmFrames).toBe(
          Math.round(gen7Probe.nonzeroSamples / gen7SamplesPerFrame)
        );
        expect(gen7Probe.nonzeroSamples).toBeLessThanOrEqual(Math.ceil(2.05 * gen7SamplesPerFrame));
        expect(gen7Probe.peakAbs).toBeGreaterThan(0.1);

        // Final mic-off invariant: zero mic reopening or capture activity throughout all replays.
        const finalProbe = await readProbe(page);
        expect(finalProbe.getUserMediaCalls).toBe(baselineGetUserMedia);
        expect(finalProbe.captureWorkletCount).toBe(baselineCaptureWorklets);
        expect(finalProbe.trackStates.every((s) => s === 'ended')).toBe(true);
        expect(hub.clientMessages.filter((m) => m.type === 'input.start').length).toBe(
          baselineInputStarts
        );
        expect(hub.binaryClientFrames.filter((f) => f.kind === 1).length).toBe(
          baselineCaptureFrames
        );
      } finally {
        await context.close();
      }
    });
  }
});
