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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  BrowserVoiceAudioEngine,
  PLAYBACK_RESUME_TIMEOUT_MS,
  VoiceAudioError,
  type VoicePlaybackRenderedMeta,
} from './voice-audio.js';
import { defaultAudioFormat } from './voice-protocol.js';

let nodes: FakeNode[] = [];

class FakeNode {
  constructor() {
    nodes.push(this);
  }
  port = { onmessage: null as unknown, postMessage: vi.fn() };
  connect = vi.fn();
  disconnect = vi.fn();
}

let contexts: FakeContext[] = [];
let initialState = 'suspended';

class FakeContext {
  state: string = initialState;
  destination = {};
  resumeCalls = 0;
  audioWorklet = { addModule: vi.fn().mockResolvedValue(undefined) };
  constructor() {
    contexts.push(this);
  }
  resume(): Promise<void> {
    this.resumeCalls++;
    this.state = 'running';
    return Promise.resolve();
  }
  close(): Promise<void> {
    this.state = 'closed';
    return Promise.resolve();
  }
}

describe('BrowserVoiceAudioEngine playback unlock', () => {
  beforeEach(() => {
    contexts = [];
    nodes = [];
    initialState = 'suspended';
    vi.stubGlobal('AudioContext', FakeContext);
    vi.stubGlobal('AudioWorkletNode', FakeNode);
  });
  afterEach(() => vi.unstubAllGlobals());

  it('unlockPlayback creates and resumes the context synchronously (mic-off replay)', () => {
    const engine = new BrowserVoiceAudioEngine();
    engine.unlockPlayback();
    expect(contexts).toHaveLength(1);
    expect(contexts[0].resumeCalls).toBe(1);
  });

  it('resumes an iOS "interrupted" context before enqueueing audio', async () => {
    initialState = 'interrupted';
    const engine = new BrowserVoiceAudioEngine();
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), () => {});
    expect(contexts[0].resumeCalls).toBe(1);
  });

  it('replaces a closed context after teardown instead of reusing it', async () => {
    const engine = new BrowserVoiceAudioEngine();
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), () => {});
    contexts[0].state = 'closed';
    await engine.enqueuePlaybackFrame(1, 1, new Uint8Array(960), defaultAudioFormat(), () => {});
    expect(contexts).toHaveLength(2);
    expect(contexts[1].audioWorklet.addModule).toHaveBeenCalledTimes(1);
  });

  it('unlockPlayback after the context closes resets the stale node and routes frames to a fresh one', async () => {
    const engine = new BrowserVoiceAudioEngine();
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), () => {});
    const oldNode = nodes[0];
    contexts[0].state = 'closed';
    engine.unlockPlayback();
    expect(contexts).toHaveLength(2);
    expect(oldNode.port.onmessage).toBeNull();
    expect(oldNode.disconnect).toHaveBeenCalled();
    await engine.enqueuePlaybackFrame(1, 1, new Uint8Array(960), defaultAudioFormat(), () => {});
    expect(nodes).toHaveLength(2);
    expect(nodes[1].port.postMessage).toHaveBeenCalledTimes(1);
    expect(oldNode.port.postMessage).toHaveBeenCalledTimes(1);
  });

  it('setOutputSink applies setSinkId when supported and falls back cleanly when unsupported', async () => {
    const engine = new BrowserVoiceAudioEngine();
    engine.unlockPlayback();
    // Default fake AudioContext has no setSinkId -> clean fallback returns false.
    expect(await engine.setOutputSink('sink-headphones')).toBe(false);

    // Attach setSinkId to active context -> applies cleanly and returns true.
    const setSinkId = vi.fn().mockResolvedValue(undefined);
    (contexts[0] as unknown as { setSinkId?: (id: string) => Promise<void> }).setSinkId = setSinkId;
    expect(await engine.setOutputSink('sink-headphones')).toBe(true);
    expect(setSinkId).toHaveBeenCalledWith('sink-headphones');

    // Rejection falls back cleanly without throwing.
    setSinkId.mockRejectedValueOnce(new Error('NotAllowedError'));
    expect(await engine.setOutputSink('sink-denied')).toBe(false);
  });

  it('resumePlaybackOutput creates and resumes suspended or interrupted contexts and resolves true when running', async () => {
    const engine = new BrowserVoiceAudioEngine();
    expect(await engine.resumePlaybackOutput()).toBe(true);
    expect(contexts).toHaveLength(1);
    expect(contexts[0].resumeCalls).toBe(1);
    expect(engine.isOutputRunning()).toBe(true);

    // Already running: resolves true without calling resume() again.
    expect(await engine.resumePlaybackOutput()).toBe(true);
    expect(contexts[0].resumeCalls).toBe(1);

    // iOS interrupted state resumes cleanly.
    contexts[0].state = 'interrupted';
    expect(await engine.resumePlaybackOutput()).toBe(true);
    expect(contexts[0].resumeCalls).toBe(2);
  });

  it('resumePlaybackOutput resolves false on rejection, still-suspended state, or disposal without touching microphone', async () => {
    const getUserMedia = vi.fn();
    vi.stubGlobal('navigator', { mediaDevices: { getUserMedia } });

    const engine = new BrowserVoiceAudioEngine();
    engine.unlockPlayback();
    contexts[0].state = 'suspended';

    // Rejected resume() resolves false (never throws).
    contexts[0].resume = vi
      .fn()
      .mockRejectedValueOnce(new DOMException('blocked', 'NotAllowedError'));
    expect(await engine.resumePlaybackOutput()).toBe(false);
    expect(engine.isOutputRunning()).toBe(false);

    // Resolves while still suspended -> false.
    contexts[0].resume = vi.fn().mockResolvedValueOnce(undefined);
    expect(await engine.resumePlaybackOutput()).toBe(false);

    // Disposed before resume settles -> false.
    let resolveLate!: () => void;
    contexts[0].resume = vi.fn().mockImplementationOnce(
      () =>
        new Promise<void>((res) => {
          resolveLate = () => {
            contexts[0].state = 'running';
            res();
          };
        })
    );
    const pending = engine.resumePlaybackOutput();
    engine.dispose();
    resolveLate();
    expect(await pending).toBe(false);
    expect(getUserMedia).not.toHaveBeenCalled();
  });

  it('rejects enqueuePlaybackFrame with output_suspended when ctx.resume() hangs past timeout or resolves while still suspended', async () => {
    vi.useFakeTimers();
    try {
      // REPRO-2A: ctx.resume() hangs indefinitely (autoplay-blocked without gesture).
      const engineHang = new BrowserVoiceAudioEngine();
      engineHang.unlockPlayback();
      contexts[0].state = 'suspended';
      contexts[0].resume = vi.fn(() => new Promise<void>(() => {}));

      const hangPromise = engineHang.enqueuePlaybackFrame(
        1,
        0,
        new Uint8Array(960),
        defaultAudioFormat(),
        () => {}
      );
      const settledHang = hangPromise.then(
        () => ({ ok: true as const }),
        (err: unknown) => ({ ok: false as const, err })
      );
      await vi.advanceTimersByTimeAsync(PLAYBACK_RESUME_TIMEOUT_MS);
      const resHang = await settledHang;
      expect(resHang.ok).toBe(false);
      if (!resHang.ok) {
        expect(resHang.err).toBeInstanceOf(VoiceAudioError);
        expect((resHang.err as VoiceAudioError).code).toBe('output_suspended');
      }
      expect(nodes).toHaveLength(0);

      // REPRO-2B: ctx.resume() resolves while ctx.state remains 'suspended'.
      const engineStillSuspended = new BrowserVoiceAudioEngine();
      engineStillSuspended.unlockPlayback();
      const ctx2 = contexts[1];
      ctx2.state = 'suspended';
      ctx2.resume = vi.fn().mockResolvedValue(undefined);

      await expect(
        engineStillSuspended.enqueuePlaybackFrame(
          1,
          0,
          new Uint8Array(960),
          defaultAudioFormat(),
          () => {}
        )
      ).rejects.toMatchObject({ name: 'VoiceAudioError', code: 'output_suspended' });
      expect(nodes).toHaveLength(0);

      // Context suspends mid-worklet load -> must not post frames to suspended worklet.
      const engineMidLoad = new BrowserVoiceAudioEngine();
      engineMidLoad.unlockPlayback();
      const ctx3 = contexts[2];
      ctx3.state = 'running';
      ctx3.audioWorklet.addModule = vi.fn().mockImplementation(() => {
        ctx3.state = 'suspended';
        return Promise.resolve();
      });
      await expect(
        engineMidLoad.enqueuePlaybackFrame(
          1,
          0,
          new Uint8Array(960),
          defaultAudioFormat(),
          () => {}
        )
      ).rejects.toMatchObject({ name: 'VoiceAudioError', code: 'output_suspended' });
      expect(nodes).toHaveLength(0);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('BrowserVoiceAudioEngine PCM frame counter bridge', () => {
  beforeEach(() => {
    contexts = [];
    nodes = [];
    initialState = 'running';
    vi.stubGlobal('AudioContext', FakeContext);
    vi.stubGlobal('AudioWorkletNode', FakeNode);
  });
  afterEach(() => vi.unstubAllGlobals());

  function emitWorkletRendered(
    node: FakeNode,
    msg: {
      generation: number;
      seq: number;
      queueDepth: number;
      consumed: boolean;
      nonzero: boolean;
      isCue?: boolean;
    }
  ): void {
    const handler = node.port.onmessage as ((e: MessageEvent) => void) | null;
    handler?.({ data: { type: 'rendered', ...msg } } as MessageEvent);
  }

  it('forwards consumed/nonzero/isCue metadata, counts non-cue consumed frames, retains on flush, and clears on dispose', async () => {
    const engine = new BrowserVoiceAudioEngine();
    const received: Array<{
      generation: number;
      seq: number;
      queueDepth: number | undefined;
      meta: VoicePlaybackRenderedMeta | undefined;
    }> = [];
    const onRendered = (
      generation: number,
      seq: number,
      queueDepth?: number,
      meta?: VoicePlaybackRenderedMeta
    ) => {
      received.push({ generation, seq, queueDepth, meta });
    };

    engine.beginPlaybackAttempt(1);
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), onRendered);
    await engine.enqueuePlaybackFrame(1, 1, new Uint8Array(0), defaultAudioFormat(), onRendered);
    await engine.enqueuePlaybackFrame(1, 2, new Uint8Array(960), defaultAudioFormat(), onRendered);

    const node = nodes[0];
    // Nonzero consumed frame
    emitWorkletRendered(node, {
      generation: 1,
      seq: 0,
      queueDepth: 2,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    // Empty input (consumed: false) — still fires onRendered for playback.ack, never increments counters
    emitWorkletRendered(node, {
      generation: 1,
      seq: 1,
      queueDepth: 1,
      consumed: false,
      nonzero: false,
      isCue: false,
    });
    // Silent consumed frame
    emitWorkletRendered(node, {
      generation: 1,
      seq: 2,
      queueDepth: 0,
      consumed: true,
      nonzero: false,
      isCue: false,
    });
    // Duplicate (gen=1, seq=0) ignored by dedupe
    emitWorkletRendered(node, {
      generation: 1,
      seq: 0,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });

    expect(received[0]?.meta).toEqual({ consumed: true, nonzero: true, isCue: false });
    expect(received[1]?.meta).toEqual({ consumed: false, nonzero: false, isCue: false });
    expect(received[2]?.meta).toEqual({ consumed: true, nonzero: false, isCue: false });
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });

    // Flush retains last non-cue attempt totals and ignores late rendered events from the flushed generation
    const receivedBeforeFlush = received.length;
    engine.flushPlayback(2);
    emitWorkletRendered(node, {
      generation: 1,
      seq: 3,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    expect(received).toHaveLength(receivedBeforeFlush);
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });

    // Cue forwards isCue:true to worklet and neither clears nor adds to retained totals
    engine.beginPlaybackAttempt(2, { isCue: true });
    await engine.enqueuePlaybackFrame(2, 0, new Uint8Array(960), defaultAudioFormat(), onRendered, {
      isCue: true,
    });
    const lastCall = node.port.postMessage.mock.calls[node.port.postMessage.mock.calls.length - 1];
    expect(lastCall?.[0]).toMatchObject({ type: 'frame', generation: 2, seq: 0, isCue: true });
    emitWorkletRendered(node, {
      generation: 2,
      seq: 0,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: true,
    });
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });

    // Teardown clears retained totals
    engine.dispose();
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 0,
      renderedNonzeroPcmFrames: 0,
    });
  });

  it('keeps counters dormant on legacy calls without beginPlaybackAttempt while preserving playback and acks', async () => {
    const engine = new BrowserVoiceAudioEngine();
    const acks: Array<{ generation: number; seq: number }> = [];
    const onRendered = (generation: number, seq: number) => {
      acks.push({ generation, seq });
    };

    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), onRendered);
    const node = nodes[0];
    expect(node.port.postMessage).toHaveBeenCalledTimes(1);

    emitWorkletRendered(node, {
      generation: 1,
      seq: 0,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });

    expect(acks).toEqual([{ generation: 1, seq: 0 }]);
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 0,
      renderedNonzeroPcmFrames: 0,
    });
  });

  it('does not reset or increment retained totals on unbound future enqueue/rendered, and counts only after explicit beginPlaybackAttempt', async () => {
    const engine = new BrowserVoiceAudioEngine();
    const acks: Array<{ generation: number; seq: number }> = [];
    const onRendered = (generation: number, seq: number) => {
      acks.push({ generation, seq });
    };

    engine.beginPlaybackAttempt(1);
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), onRendered);
    await engine.enqueuePlaybackFrame(1, 1, new Uint8Array(960), defaultAudioFormat(), onRendered);
    const node = nodes[0];
    emitWorkletRendered(node, {
      generation: 1,
      seq: 0,
      queueDepth: 1,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    emitWorkletRendered(node, {
      generation: 1,
      seq: 1,
      queueDepth: 0,
      consumed: true,
      nonzero: false,
      isCue: false,
    });
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });

    // Flush retains 2/1
    engine.flushPlayback(2);
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });

    // Unbound future enqueue (e.g. legacy caller or unmarked cue without beginPlaybackAttempt)
    // must preserve playback/acks without resetting or incrementing retained totals.
    await engine.enqueuePlaybackFrame(3, 0, new Uint8Array(960), defaultAudioFormat(), onRendered);
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });
    emitWorkletRendered(node, {
      generation: 3,
      seq: 0,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    expect(acks).toContainEqual({ generation: 3, seq: 0 });
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });

    // Explicit accepted non-cue start resets and counts
    engine.beginPlaybackAttempt(4);
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 0,
      renderedNonzeroPcmFrames: 0,
    });
    await engine.enqueuePlaybackFrame(4, 0, new Uint8Array(960), defaultAudioFormat(), onRendered);
    emitWorkletRendered(node, {
      generation: 4,
      seq: 0,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 1,
      renderedNonzeroPcmFrames: 1,
    });

    // Subsequent cue neither clears nor adds
    engine.beginPlaybackAttempt(5, { isCue: true });
    await engine.enqueuePlaybackFrame(5, 0, new Uint8Array(960), defaultAudioFormat(), onRendered, {
      isCue: true,
    });
    emitWorkletRendered(node, {
      generation: 5,
      seq: 0,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: true,
    });
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 1,
      renderedNonzeroPcmFrames: 1,
    });
  });
});

describe('BrowserVoiceAudioEngine session reset and attempt isolation', () => {
  beforeEach(() => {
    contexts = [];
    nodes = [];
    initialState = 'running';
    vi.stubGlobal('AudioContext', FakeContext);
    vi.stubGlobal('AudioWorkletNode', FakeNode);
  });
  afterEach(() => vi.unstubAllGlobals());

  function emitWorkletRendered(
    node: FakeNode,
    msg: {
      generation: number;
      seq: number;
      queueDepth: number;
      consumed: boolean;
      nonzero: boolean;
      isCue?: boolean;
    }
  ): void {
    const handler = node.port.onmessage as ((e: MessageEvent) => void) | null;
    handler?.({ data: { type: 'rendered', ...msg } } as MessageEvent);
  }

  it('isolates old node/port on resetPlaybackSession so delayed old gen=1 report is rejected while fresh gen=1 drains once', async () => {
    const engine = new BrowserVoiceAudioEngine();
    const oldCalls: Array<{ generation: number; seq: number }> = [];
    const newCalls: Array<{ generation: number; seq: number }> = [];

    // Old session: gen=1 enqueued, then monotonic flushes raise floor to 3.
    engine.beginPlaybackAttempt(1);
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), (g, s) =>
      oldCalls.push({ generation: g, seq: s })
    );
    await engine.enqueuePlaybackFrame(1, 1, new Uint8Array(960), defaultAudioFormat(), (g, s) =>
      oldCalls.push({ generation: g, seq: s })
    );
    expect(nodes).toHaveLength(1);
    const oldNode = nodes[0];
    const capturedOldOnMessage = oldNode.port.onmessage as ((e: MessageEvent) => void) | null;
    engine.flushPlayback(2);
    engine.flushPlayback(3);
    engine.flushPlayback(1);

    // Changed session resets playback without closing AudioContext or reloading worklet module.
    engine.resetPlaybackSession();
    expect(contexts).toHaveLength(1);
    expect(contexts[0].state).toBe('running');
    expect(oldNode.port.onmessage).toBeNull();
    expect(oldNode.disconnect).toHaveBeenCalledTimes(1);
    expect(oldNode.port.postMessage).toHaveBeenCalledWith({ type: 'reset' });
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 0,
      renderedNonzeroPcmFrames: 0,
    });

    // Fresh session reuses gen=1 (pb_e1 equivalent).
    engine.beginPlaybackAttempt(1);
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), (g, s) =>
      newCalls.push({ generation: g, seq: s })
    );
    await engine.enqueuePlaybackFrame(1, 1, new Uint8Array(960), defaultAudioFormat(), (g, s) =>
      newCalls.push({ generation: g, seq: s })
    );
    expect(contexts).toHaveLength(1);
    expect(contexts[0].audioWorklet.addModule).toHaveBeenCalledTimes(1);
    expect(nodes).toHaveLength(2);
    const newNode = nodes[1];

    // Delayed old gen=1 seq=1 rendered report (via detached port OR captured old handler) is rejected.
    const delayedEvent = {
      data: {
        type: 'rendered',
        generation: 1,
        seq: 1,
        queueDepth: 0,
        consumed: true,
        nonzero: true,
        isCue: false,
      },
    } as MessageEvent;
    emitWorkletRendered(oldNode, {
      generation: 1,
      seq: 1,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    capturedOldOnMessage?.(delayedEvent);
    expect(newCalls).toEqual([]);
    expect(oldCalls).toEqual([]);
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 0,
      renderedNonzeroPcmFrames: 0,
    });

    // Fresh lower-generation frames render on the new node and fire the new callback once each.
    emitWorkletRendered(newNode, {
      generation: 1,
      seq: 0,
      queueDepth: 1,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    emitWorkletRendered(newNode, {
      generation: 1,
      seq: 1,
      queueDepth: 0,
      consumed: true,
      nonzero: false,
      isCue: false,
    });
    expect(newCalls).toEqual([
      { generation: 1, seq: 0 },
      { generation: 1, seq: 1 },
    ]);
    expect(engine.playbackFrameCountersSnapshot()).toEqual({
      renderedPcmFrames: 2,
      renderedNonzeroPcmFrames: 1,
    });
  });

  it('guards late async enqueuePlaybackFrame completion across resetPlaybackSession', async () => {
    let resolveAddModule!: () => void;
    const addModuleGate = new Promise<void>((resolve) => {
      resolveAddModule = resolve;
    });
    class GatedContext extends FakeContext {
      override audioWorklet = { addModule: vi.fn().mockReturnValue(addModuleGate) };
    }
    vi.stubGlobal('AudioContext', GatedContext);

    const engine = new BrowserVoiceAudioEngine();
    const staleCallback = vi.fn();
    const freshCallback = vi.fn();

    // Start an async enqueue in the old session that suspends on worklet loading.
    const staleEnqueue = engine.enqueuePlaybackFrame(
      1,
      0,
      new Uint8Array(960),
      defaultAudioFormat(),
      staleCallback
    );

    // Session resets while the old enqueue is still in flight.
    engine.resetPlaybackSession();

    // New session enqueues gen=1 frame and worklet module finishes loading.
    const freshEnqueue = engine.enqueuePlaybackFrame(
      1,
      0,
      new Uint8Array(960),
      defaultAudioFormat(),
      freshCallback
    );
    resolveAddModule();
    await Promise.all([staleEnqueue, freshEnqueue]);

    // Only the fresh enqueue posted PCM and registered its callback.
    expect(nodes).toHaveLength(1);
    expect(nodes[0].port.postMessage).toHaveBeenCalledTimes(1);
    emitWorkletRendered(nodes[0], {
      generation: 1,
      seq: 0,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
    expect(staleCallback).not.toHaveBeenCalled();
    expect(freshCallback).toHaveBeenCalledTimes(1);
  });

  it('swallows delayed resume() rejection across resetPlaybackSession while preserving genuine current failures', async () => {
    let rejectOldResume!: (err: Error) => void;
    let resumeCall = 0;
    class DeferredResumeContext extends FakeContext {
      override resume(): Promise<void> {
        this.resumeCalls++;
        resumeCall++;
        if (resumeCall === 1) {
          return new Promise<void>((_, reject) => {
            rejectOldResume = reject;
          });
        }
        if (resumeCall === 2) {
          this.state = 'running';
          return Promise.resolve();
        }
        return Promise.reject(new Error('current resume failed'));
      }
    }
    initialState = 'suspended';
    vi.stubGlobal('AudioContext', DeferredResumeContext);

    const engine = new BrowserVoiceAudioEngine();
    const staleCallback = vi.fn();
    const freshCallback = vi.fn();

    // Old session enqueue suspends on resume().
    const staleEnqueue = engine.enqueuePlaybackFrame(
      1,
      0,
      new Uint8Array(960),
      defaultAudioFormat(),
      staleCallback
    );

    // Session resets before old resume() rejects.
    engine.resetPlaybackSession();

    // Fresh session succeeds on gen=1.
    await engine.enqueuePlaybackFrame(
      1,
      0,
      new Uint8Array(960),
      defaultAudioFormat(),
      freshCallback
    );

    // Delayed rejection from old session must resolve cleanly (no stale error propagation).
    rejectOldResume(new Error('old resume rejected'));
    await expect(staleEnqueue).resolves.toBeUndefined();

    // Genuine current-session resume() rejection still propagates to the caller.
    contexts[0].state = 'suspended';
    await expect(
      engine.enqueuePlaybackFrame(1, 1, new Uint8Array(960), defaultAudioFormat(), freshCallback)
    ).rejects.toThrow('current resume failed');
  });

  it('preserves same-session flush(N) fence and drops < N frames', async () => {
    const engine = new BrowserVoiceAudioEngine();
    const rendered = vi.fn();

    engine.beginPlaybackAttempt(1);
    await engine.enqueuePlaybackFrame(1, 0, new Uint8Array(960), defaultAudioFormat(), rendered);
    expect(nodes).toHaveLength(1);
    const node = nodes[0];
    expect(node.port.postMessage).toHaveBeenCalledTimes(1);

    // Same-session flush(3) raises the floor without resetting the session.
    engine.flushPlayback(3);
    expect(node.port.postMessage).toHaveBeenLastCalledWith({ type: 'flush', minGeneration: 3 });

    // Stale gen=1 and gen=2 frames are dropped before posting to the worklet.
    await engine.enqueuePlaybackFrame(1, 1, new Uint8Array(960), defaultAudioFormat(), rendered);
    await engine.enqueuePlaybackFrame(2, 0, new Uint8Array(960), defaultAudioFormat(), rendered);
    expect(node.port.postMessage).toHaveBeenCalledTimes(2); // only initial frame + flush

    // gen=3 frame passes through to the same node.
    engine.beginPlaybackAttempt(3);
    await engine.enqueuePlaybackFrame(3, 0, new Uint8Array(960), defaultAudioFormat(), rendered);
    expect(node.port.postMessage).toHaveBeenCalledTimes(3);
    expect(nodes).toHaveLength(1);
  });
});
