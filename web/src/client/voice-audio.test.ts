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
import { BrowserVoiceAudioEngine } from './voice-audio.js';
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
