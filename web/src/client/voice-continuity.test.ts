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
  VOICE_PROTOCOL_VERSION,
  VOICE_WS_EXT_SUBPROTOCOL,
  VOICE_WS_SUBPROTOCOL,
  decodeServerMessage,
  defaultAudioFormat,
  encodeClientMessage,
  type SessionHelloMessage,
  type SessionReadyMessage,
} from './voice-protocol.js';
import {
  CONTINUATION_STORAGE_KEY,
  DEVICE_ID_STORAGE_KEY,
  INSTALLATION_ID_STORAGE_KEY,
  VoiceContinuityStorage,
} from './voice-continuity-storage.js';
import { VoiceWSClient, formatSessionErrorMessage } from './voice-ws-client.js';
import { CONTINUITY_RECONCILE_WINDOW_MS, VoiceController } from './voice-controller.js';
import {
  createInitialVoiceDraftMachineState,
  reduceVoiceDraftState,
} from './voice-draft-reducer.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from './voice-audio.js';

class MemoryStorage implements Storage {
  private map = new Map<string, string>();
  get length(): number {
    return this.map.size;
  }
  clear(): void {
    this.map.clear();
  }
  getItem(key: string): string | null {
    return this.map.get(key) ?? null;
  }
  key(index: number): string | null {
    return Array.from(this.map.keys())[index] ?? null;
  }
  removeItem(key: string): void {
    this.map.delete(key);
  }
  setItem(key: string, value: string): void {
    this.map.set(key, value);
  }
}

class FakeBroadcastChannel {
  static peers: FakeBroadcastChannel[] = [];
  onmessage: ((ev: MessageEvent) => void) | null = null;
  constructor(readonly name: string) {
    FakeBroadcastChannel.peers.push(this);
  }
  postMessage(data: unknown): void {
    for (const peer of FakeBroadcastChannel.peers) {
      if (peer !== this && peer.name === this.name) {
        peer.onmessage?.({ data } as MessageEvent);
      }
    }
  }
  close(): void {
    FakeBroadcastChannel.peers = FakeBroadcastChannel.peers.filter((p) => p !== this);
  }
}

class MockWebSocket {
  static OPEN = 1;
  static CLOSED = 3;
  readyState = MockWebSocket.OPEN;
  binaryType = 'arraybuffer';
  protocol: string;
  sent: Array<string | ArrayBuffer> = [];
  onopen: (() => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  constructor(
    readonly url: string,
    readonly requestedProtocols: string[],
    selectedProtocol = VOICE_WS_EXT_SUBPROTOCOL
  ) {
    this.protocol = selectedProtocol;
    queueMicrotask(() => this.onopen?.());
  }

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }

  receiveJson(obj: object): void {
    this.onmessage?.({ data: JSON.stringify(obj) } as MessageEvent);
  }

  close(code = 1000, reason = ''): void {
    this.readyState = MockWebSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

function makeFakeAudioEngine(): VoiceAudioEngine & { flushCount: number } {
  const engine: VoiceAudioEngine & { flushCount: number } = {
    flushCount: 0,
    acquireMicrophone: vi.fn(() =>
      Promise.resolve({ getTracks: () => [] } as unknown as MediaStream)
    ),
    stopMediaStream: vi.fn(),
    startCaptureWorklet: vi.fn(
      (): Promise<VoiceAudioCaptureSession> =>
        Promise.resolve({
          stop: vi.fn(),
        })
    ),
    enqueuePlaybackFrame: vi.fn(),
    flushPlayback: vi.fn(() => {
      engine.flushCount++;
    }),
    unlockPlayback: vi.fn(),
    dispose: vi.fn(),
  };
  return engine;
}

function makeReadyEnvelope(overrides: Partial<SessionReadyMessage> = {}): SessionReadyMessage {
  return {
    v: VOICE_PROTOCOL_VERSION,
    type: 'session.ready',
    session_id: 'vs_hub_a',
    epoch: 1,
    audio: defaultAudioFormat(),
    credit_window_frames: 12,
    idle_timeout_ms: 60000,
    pending_count: 0,
    reconciled: true,
    capabilities: ['continuity', 'draft'],
    continuation_id: 'vc_token_abc',
    continuation_verified: false,
    playback_owner: true,
    playback_lease_generation: 1,
    ...overrides,
  };
}

afterEach(() => {
  FakeBroadcastChannel.peers = [];
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('Voice continuity protocol codec', () => {
  it('encodes session.hello continuity fields and strips ASCII control chars', () => {
    const hello: SessionHelloMessage = {
      v: 1,
      type: 'session.hello',
      client_kind: 'web',
      audio: defaultAudioFormat(),
      capabilities: ['continuity', 'draft'],
      continuation_id: 'vc_abc\x00123',
      device_id: 'vd_tab_1',
      installation_id: 'vi_browser_1',
      claim_playback: true,
      visible: true,
      audio_ready: true,
    };
    const encoded = JSON.parse(encodeClientMessage(hello)) as Record<string, unknown>;
    expect(encoded.capabilities).toEqual(['continuity', 'draft']);
    expect(encoded.continuation_id).toBe('vc_abc123');
    expect(encoded.device_id).toBe('vd_tab_1');
    expect(encoded.installation_id).toBe('vi_browser_1');
    expect(encoded.claim_playback).toBe(true);
    expect(encoded.visible).toBe(true);
    expect(encoded.audio_ready).toBe(true);
  });

  it('encodes playback.claim and rejects invalid actions', () => {
    const claim = JSON.parse(
      encodeClientMessage({ v: 1, type: 'playback.claim', epoch: 2, action: 'claim' })
    ) as Record<string, unknown>;
    expect(claim).toEqual({ v: 1, type: 'playback.claim', epoch: 2, action: 'claim' });

    const release = JSON.parse(
      encodeClientMessage({ v: 1, type: 'playback.claim', epoch: 2, action: 'release' })
    ) as Record<string, unknown>;
    expect(release).toEqual({ v: 1, type: 'playback.claim', epoch: 2, action: 'release' });

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'playback.claim',
        epoch: 0,
        action: 'claim',
      })
    ).toThrow();
  });

  it('decodes turn.committed, playback.lease, session.ready continuity fields, and reply.card replay_offered', () => {
    const ready = decodeServerMessage(
      JSON.stringify(
        makeReadyEnvelope({
          continuation_verified: true,
          playback_owner: false,
          playback_lease_generation: 4,
          continuity_degraded: false,
          unresolved_intents: [
            {
              request_id: 'req-1',
              utterance_id: 'utt-1',
              stage: 'dispatching',
              target_agent_slug: 'atlas',
              created_at: '2026-12-23T22:00:00Z',
              reconcile_deadline_at: '2026-12-23T22:00:30Z',
            },
          ],
        })
      )
    );
    expect(ready.type).toBe('session.ready');
    if (ready.type === 'session.ready') {
      expect(ready.continuation_id).toBe('vc_token_abc');
      expect(ready.playback_owner).toBe(false);
      expect(ready.unresolved_intents).toHaveLength(1);
    }

    const committed = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'turn.committed',
        epoch: 1,
        request_id: 'req-1',
        utterance_id: 'utt-1',
        stage: 'committed',
        created_at: '2026-12-23T22:00:00Z',
      })
    );
    expect(committed.type).toBe('turn.committed');

    const lease = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'playback.lease',
        epoch: 1,
        owner: false,
        generation: 5,
        reason: 'taken_over',
        holder_label: 'another tab or device',
      })
    );
    expect(lease.type).toBe('playback.lease');

    const card = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-1',
        sender: 'atlas',
        project: 'release',
        summary: 'Deploy finished.',
        arrival_seq: 1,
        playback_state: 'interrupted',
        replay_offered: true,
        prior_attempt: true,
      })
    );
    expect(card.type).toBe('reply.card');
    if (card.type === 'reply.card') {
      expect(card.replay_offered).toBe(true);
      expect(card.prior_attempt).toBe(true);
    }
  });

  it('formats storage_unavailable and playback_lease_lost error codes cleanly', () => {
    expect(formatSessionErrorMessage('storage_unavailable')).toContain(
      'Voice continuity storage is temporarily unavailable'
    );
    expect(formatSessionErrorMessage('playback_lease_lost')).toContain('another tab or device');
    expect(
      formatSessionErrorMessage('provider_error', { preReady: false, stage: 'commit' })
    ).toContain('Nothing was sent');
  });
});

describe('VoiceContinuityStorage tab-clone guard', () => {
  it('regenerates device_id and clears copied continuation_id when a duplicated tab collides', () => {
    const sharedSessionA = new MemoryStorage();
    const sharedLocal = new MemoryStorage();
    const tabA = new VoiceContinuityStorage({
      sessionStorage: sharedSessionA,
      localStorage: sharedLocal,
      broadcastChannelFactory: (name) =>
        new FakeBroadcastChannel(name) as unknown as BroadcastChannel,
    });
    tabA.setContinuationId('vc_tab_a_token');

    // Simulate browser tab duplication cloning sessionStorage values.
    const clonedSessionB = new MemoryStorage();
    clonedSessionB.setItem(DEVICE_ID_STORAGE_KEY, tabA.getDeviceId());
    clonedSessionB.setItem(CONTINUATION_STORAGE_KEY, tabA.getContinuationId()!);

    const clonedSpy = vi.fn();
    const tabB = new VoiceContinuityStorage({
      sessionStorage: clonedSessionB,
      localStorage: sharedLocal,
      broadcastChannelFactory: (name) =>
        new FakeBroadcastChannel(name) as unknown as BroadcastChannel,
      onDeviceCloned: clonedSpy,
    });

    expect(clonedSpy).toHaveBeenCalledTimes(1);
    expect(tabB.getDeviceId()).not.toBe(tabA.getDeviceId());
    expect(tabB.getContinuationId()).toBeNull();
    expect(tabB.getInstallationId()).toBe(tabA.getInstallationId());
    expect(sharedLocal.getItem(INSTALLATION_ID_STORAGE_KEY)).toBe(tabA.getInstallationId());

    tabA.destroy();
    tabB.destroy();
  });
});

describe('VoiceWSClient continuity negotiation', () => {
  it('sends ext continuity fields only when scion.voice.v1.ext is negotiated', async () => {
    const sockets: MockWebSocket[] = [];
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost/api/v1/voice/ws',
        getCapabilities: () => ['continuity', 'draft'],
        getContinuityHello: () => ({
          continuation_id: 'vc_1',
          device_id: 'vd_1',
          installation_id: 'vi_1',
          claim_playback: true,
          visible: true,
          audio_ready: true,
        }),
        wsFactory: (url, protocols) => {
          const sock = new MockWebSocket(url, protocols, VOICE_WS_SUBPROTOCOL);
          sockets.push(sock);
          return sock as unknown as WebSocket;
        },
      }
    );

    const readyPromise = client.connect();
    await new Promise((r) => setTimeout(r, 0));
    expect(sockets[0].requestedProtocols[0]).toBe(VOICE_WS_EXT_SUBPROTOCOL);
    const hello = JSON.parse(sockets[0].sent[0] as string) as Record<string, unknown>;
    // Legacy subprotocol selected -> additive ext fields must NOT be sent.
    expect(hello).not.toHaveProperty('continuation_id');
    expect(hello).not.toHaveProperty('device_id');

    sockets[0].receiveJson({
      ...makeReadyEnvelope(),
      capabilities: undefined,
      continuation_id: undefined,
    });
    await readyPromise;
    expect(client.continuityGranted).toBe(false);
    expect(client.sendPlaybackClaim('claim')).toBe(false);
  });
});

describe('VoiceController continuity state machine & C3 guards', () => {
  it('reconciles failover intents, transitions at 30s deadline, and sets 5m duplicate warning', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-23T22:00:00.000Z'));

    const sockets: MockWebSocket[] = [];
    const storage = new VoiceContinuityStorage({
      sessionStorage: new MemoryStorage(),
      localStorage: new MemoryStorage(),
    });
    const controller = new VoiceController({
      audioEngine: makeFakeAudioEngine(),
      continuityStorage: storage,
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const sock = new MockWebSocket(url, protocols, VOICE_WS_EXT_SUBPROTOCOL);
          sockets.push(sock);
          return sock as unknown as WebSocket;
        },
      },
    });

    const connectP = controller.connect({ claimPlayback: true });
    await vi.advanceTimersByTimeAsync(1);
    sockets[0].receiveJson(makeReadyEnvelope());
    await connectP;

    expect(storage.getContinuationId()).toBe('vc_token_abc');
    expect(controller.getState().continuityGranted).toBe(true);
    expect(controller.getState().playbackOwner).toBe(true);

    // Hub confirms pre-dispatch intent commit.
    sockets[0].receiveJson({
      v: 1,
      type: 'turn.committed',
      epoch: 1,
      request_id: 'req-failover-1',
      utterance_id: 'utt-1',
      stage: 'committed',
      created_at: '2026-12-23T22:00:00.000Z',
    });
    expect(controller.getState().unresolvedIntents).toHaveLength(1);
    expect(controller.getState().unresolvedIntents[0].stage).toBe('committed');
    expect(controller.getState().duplicateSendWarning).toBe(false);

    // Advance past 30s reconciliation deadline -> transitions to unconfirmed + 5m duplicate warning.
    await vi.advanceTimersByTimeAsync(CONTINUITY_RECONCILE_WINDOW_MS + 50);
    expect(controller.getState().unresolvedIntents[0].stage).toBe('unconfirmed');
    expect(controller.getState().duplicateSendWarning).toBe(true);

    // Late reconciliation receipt settles the intent and preserves original created_at.
    sockets[0].receiveJson({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req-failover-1',
      utterance_id: 'utt-1',
      outcome: 'accepted',
      message_id: 'msg-persisted-1',
      recipient: 'atlas',
    });
    expect(controller.getState().unresolvedIntents).toHaveLength(0);
    expect(controller.getState().duplicateSendWarning).toBe(false);
    expect(controller.getState().receipts[0].message_id).toBe('msg-persisted-1');

    controller.destroyForTests();
  });

  it('handles playback lease takeover, Listen here claim, Play again offer, and storage_unavailable', async () => {
    const sockets: MockWebSocket[] = [];
    const audio = makeFakeAudioEngine();
    const controller = new VoiceController({
      audioEngine: audio,
      continuityStorage: new VoiceContinuityStorage({
        sessionStorage: new MemoryStorage(),
        localStorage: new MemoryStorage(),
      }),
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const sock = new MockWebSocket(url, protocols, VOICE_WS_EXT_SUBPROTOCOL);
          sockets.push(sock);
          return sock as unknown as WebSocket;
        },
      },
    });

    const connectP = controller.connect();
    await new Promise((r) => setTimeout(r, 0));
    sockets[0].receiveJson(
      makeReadyEnvelope({
        playback_owner: false,
        playback_lease_generation: 2,
      })
    );
    await connectP;

    expect(controller.getState().playbackOwner).toBe(false);
    expect(controller.getState().playbackActiveElsewhere).toBe(true);

    // Click "Listen here" -> sends playback.claim(claim).
    controller.claimPlayback();
    const sentMsgs = sockets[0].sent.map((s) => JSON.parse(s as string) as Record<string, unknown>);
    expect(sentMsgs).toContainEqual({
      v: 1,
      type: 'playback.claim',
      epoch: 1,
      action: 'claim',
    });

    // Hub grants lease.
    sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: true,
      generation: 3,
      reason: 'claimed',
    });
    expect(controller.getState().playbackOwner).toBe(true);
    expect(controller.getState().playbackLeaseGeneration).toBe(3);

    // Hub delivers reply.card with replay_offered: true.
    sockets[0].receiveJson({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply-interrupted-1',
      sender: 'atlas',
      project: 'release',
      summary: 'Build green.',
      arrival_seq: 1,
      playback_state: 'interrupted',
      replay_offered: true,
      prior_attempt: true,
    });
    expect(controller.getState().replayOfferedReplyIds).toContain('reply-interrupted-1');

    // Remote tab takes over playback lease -> local tab loses ownership.
    sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: false,
      generation: 4,
      reason: 'taken_over',
      holder_label: 'another tab or device',
    });
    expect(controller.getState().playbackOwner).toBe(false);
    expect(controller.getState().playbackActiveElsewhere).toBe(true);
    expect(controller.getState().playbackLeaseAnnouncement).toContain('another tab or device');

    // Storage outage on commit -> continuityDegraded=true, playbackOwner=false.
    sockets[0].receiveJson({
      v: 1,
      type: 'session.error',
      epoch: 1,
      code: 'storage_unavailable',
      stage: 'commit',
      message: 'continuity storage unavailable',
      recoverable: true,
      utterance_id: 'utt-refused',
    });
    expect(controller.getState().continuityDegraded).toBe(true);
    expect(controller.getState().playbackOwner).toBe(false);
    expect(controller.notSentUtteranceIds).toContain('utt-refused');

    controller.destroyForTests();
  });

  it('C3 guard: non-speech tool.result (action_id or drf_/cmp_req_) never pops unrelated speech utterance', async () => {
    const sockets: MockWebSocket[] = [];
    const controller = new VoiceController({
      audioEngine: makeFakeAudioEngine(),
      continuityStorage: new VoiceContinuityStorage({
        sessionStorage: new MemoryStorage(),
        localStorage: new MemoryStorage(),
      }),
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const sock = new MockWebSocket(url, protocols, VOICE_WS_EXT_SUBPROTOCOL);
          sockets.push(sock);
          return sock as unknown as WebSocket;
        },
      },
    });

    const connectP = controller.connect();
    await new Promise((r) => setTimeout(r, 0));
    sockets[0].receiveJson(makeReadyEnvelope());
    await connectP;

    // Seed an uncertain speech utterance via private field access for deterministic unit test.
    (controller as unknown as { uncertainUtteranceIds: string[] }).uncertainUtteranceIds = [
      'utt-speech-1',
    ];

    // Non-speech draft receipt (drf_ prefix, no utterance_id) must NOT pop utt-speech-1.
    sockets[0].receiveJson({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'drf_0123456789abcdef',
      outcome: 'accepted',
      message_id: 'msg-draft-1',
    });
    expect(controller.unknownUtteranceIds).toEqual(['utt-speech-1']);

    // Non-speech composer receipt (cmp_req_ prefix, no utterance_id) must NOT pop utt-speech-1.
    sockets[0].receiveJson({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'cmp_req_0123456789abcdef',
      outcome: 'accepted',
      message_id: 'msg-cmp-1',
    });
    expect(controller.unknownUtteranceIds).toEqual(['utt-speech-1']);

    // Non-speech action_id receipt must NOT pop utt-speech-1.
    sockets[0].receiveJson({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req-ask-1',
      action_id: 'act-1',
      outcome: 'accepted',
    });
    expect(controller.unknownUtteranceIds).toEqual(['utt-speech-1']);

    // Matching speech receipt pops utt-speech-1.
    sockets[0].receiveJson({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req-speech-1',
      utterance_id: 'utt-speech-1',
      outcome: 'accepted',
      message_id: 'msg-speech-1',
    });
    expect(controller.unknownUtteranceIds).toEqual([]);

    controller.destroyForTests();
  });

  it('C3 guard: voice-draft-reducer resets per-draft seq watermark when session_id changes across failover', () => {
    let state = createInitialVoiceDraftMachineState(1, 'user-1');
    state = reduceVoiceDraftState(state, { kind: 'session.ready', sessionId: 'vs_hub_a' }).state;

    // Hub A sends draft at seq=5 in delivery_unconfirmed state.
    state = reduceVoiceDraftState(state, {
      kind: 'wire.draft_update',
      nowMs: 1000,
      msg: {
        v: 1,
        type: 'draft.update',
        epoch: 1,
        draft_id: 'drf-1',
        revision: 2,
        seq: 5,
        state: 'delivery_unconfirmed',
        recipient_label: 'atlas',
        project_label: 'release',
        body: 'Ship it',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'drf_aaa',
      },
    }).state;
    expect(state.drafts[0].seq).toBe(5);
    expect(state.drafts[0].state).toBe('delivery_unconfirmed');

    // Hub failover -> new session_id vs_hub_b resets seq watermark to 0.
    state = reduceVoiceDraftState(state, { kind: 'session.ready', sessionId: 'vs_hub_b' }).state;
    expect(state.drafts[0].seq).toBe(0);

    // Hub B sends reconciled accepted update starting at seq=1 -> accepted cleanly!
    state = reduceVoiceDraftState(state, {
      kind: 'wire.draft_update',
      nowMs: 2000,
      msg: {
        v: 1,
        type: 'draft.update',
        epoch: 1,
        draft_id: 'drf-1',
        revision: 2,
        seq: 1,
        state: 'accepted',
        recipient_label: 'atlas',
        project_label: 'release',
        body: 'Ship it',
        actions: [],
        token: '',
        request_id: 'drf_aaa',
        message_id: 'msg-reconciled-1',
      },
    }).state;
    expect(state.drafts[0].state).toBe('accepted');
    expect(state.drafts[0].messageId).toBe('msg-reconciled-1');
  });
});
