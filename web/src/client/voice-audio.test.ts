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
import { BrowserVoiceAudioEngine, type VoicePlaybackRenderedMeta } from './voice-audio.js';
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
    engine.flushPlayback(2);
    emitWorkletRendered(node, {
      generation: 1,
      seq: 3,
      queueDepth: 0,
      consumed: true,
      nonzero: true,
      isCue: false,
    });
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
