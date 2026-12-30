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
    capabilities: ['spoken_confirm_v1', 'continuity', 'draft'],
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
    expect(formatSessionErrorMessage('playback_lease_lost')).toContain('stopped on this tab');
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

  describe('playback ownership copy evidence', () => {
    async function connectWith(ready: Partial<SessionReadyMessage>) {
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
      sockets[0].receiveJson(makeReadyEnvelope(ready));
      await connectP;
      return { controller, socket: sockets[0] };
    }

    const lease = (o: object) => ({ v: 1, type: 'playback.lease', epoch: 1, ...o });

    it('single PWA resume: owner ready shows no elsewhere and no announcement', async () => {
      const { controller } = await connectWith({ playback_owner: true });
      const st = controller.getState();
      expect(st.playbackOwner).toBe(true);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBeFalsy();
      controller.destroyForTests();
    });

    it('hidden / audio unavailable: non-owner ready is unknown, not elsewhere', async () => {
      const { controller } = await connectWith({
        playback_owner: false,
        playback_lease_generation: 7,
      });
      const st = controller.getState();
      expect(st.playbackOwner).toBe(false);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseGeneration).toBe(7);
      controller.destroyForTests();
    });

    it('release with zero owner: no elsewhere claim and no moved announcement', async () => {
      const { controller, socket } = await connectWith({ playback_owner: true });
      socket.receiveJson(lease({ owner: true, generation: 3, reason: 'claimed' }));
      socket.receiveJson(lease({ owner: false, generation: 3, reason: 'released' }));
      const st = controller.getState();
      expect(st.playbackOwner).toBe(false);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).not.toContain('another tab');
      controller.destroyForTests();
    });

    it('expired lease without holder evidence is not elsewhere', async () => {
      const { controller, socket } = await connectWith({ playback_owner: true });
      socket.receiveJson(lease({ owner: false, generation: 2, reason: 'expired' }));
      expect(controller.getState().playbackActiveElsewhere).toBe(false);
      controller.destroyForTests();
    });

    it('stale same-client generation does not revoke ownership', async () => {
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 5,
      });
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'taken_over' }));
      const st = controller.getState();
      expect(st.playbackOwner).toBe(true);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseGeneration).toBe(5);
      expect(st.playbackLeaseAnnouncement).toBeFalsy();
      controller.destroyForTests();
    });

    /** Resolves the next GET /api/v1/voice/continuity with the given lease body, on demand. */
    function holdStatusFetch(): { respond: (lease: object) => Promise<void> } {
      const pending: Array<(r: Response) => void> = [];
      vi.stubGlobal(
        'fetch',
        vi.fn(() => new Promise<Response>((resolve) => pending.push(resolve)))
      );
      return {
        respond: async (lease) => {
          const resolve = pending.shift();
          resolve?.(
            new Response(
              JSON.stringify({
                degraded: false,
                continuation_verified: false,
                playback_lease: lease,
              }),
              { status: 200 }
            )
          );
          await new Promise((r) => setTimeout(r, 0));
        },
      };
    }

    it('takeover with a confirmed current holder shows elsewhere and announces once', async () => {
      const fetchHold = holdStatusFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      socket.receiveJson(
        lease({
          owner: false,
          generation: 4,
          reason: 'taken_over',
          holder_label: 'another tab or device',
        })
      );
      // Neutral until the status check answers.
      let st = controller.getState();
      expect(st.playbackOwner).toBe(false);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('');
      await fetchHold.respond({ owner: false, active_elsewhere: true, generation: 4 });
      st = controller.getState();
      expect(st.playbackActiveElsewhere).toBe(true);
      expect(st.playbackLeaseAnnouncement).toBe('Another tab or device has audio control.');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('takeover label with no live holder stays neutral after the status check', async () => {
      const fetchHold = holdStatusFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      socket.receiveJson(
        lease({
          owner: false,
          generation: 4,
          reason: 'taken_over',
          holder_label: 'another tab or device',
        })
      );
      await fetchHold.respond({ owner: false, active_elsewhere: false, generation: 4 });
      const st = controller.getState();
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('takeover followed by release before the check stays neutral', async () => {
      const fetchHold = holdStatusFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'taken_over' }));
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'released' }));
      // First (now stale) response still reports a holder at the same generation.
      await fetchHold.respond({ owner: false, active_elsewhere: true, generation: 4 });
      const st = controller.getState();
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('delayed status response for an older generation does not overwrite newer ownership', async () => {
      const fetchHold = holdStatusFetch();
      const { controller, socket } = await connectWith({
        playback_owner: false,
        playback_lease_generation: 3,
      });
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      socket.receiveJson(lease({ owner: true, generation: 4, reason: 'claimed' }));
      await fetchHold.respond({ owner: false, active_elsewhere: true, generation: 3 });
      const st = controller.getState();
      expect(st.playbackOwner).toBe(true);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseGeneration).toBe(4);
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('same-generation release during the fetch is not overwritten by the response', async () => {
      const fetchHold = holdStatusFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 4,
      });
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'released' }));
      await fetchHold.respond({ owner: true, active_elsewhere: false, generation: 4 });
      expect(controller.getState().playbackOwner).toBe(false);
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('late status fetch from a prior session is ignored after reconnect ready', async () => {
      const fetchHold = holdStatusFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 4,
      });
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      socket.receiveJson(
        makeReadyEnvelope({ epoch: 2, playback_owner: false, playback_lease_generation: 5 })
      );
      await fetchHold.respond({ owner: true, active_elsewhere: false, generation: 4 });
      const st = controller.getState();
      expect(st.playbackOwner).toBe(false);
      expect(st.playbackLeaseGeneration).toBe(5);
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    /** Like holdStatusFetch, but each response is a full body or a bare status. */
    function holdRawFetch(): { respond: (status: number, body?: object) => Promise<void> } {
      const pending: Array<(r: Response) => void> = [];
      vi.stubGlobal(
        'fetch',
        vi.fn(() => new Promise<Response>((resolve) => pending.push(resolve)))
      );
      return {
        respond: async (status, body) => {
          pending.shift()?.(new Response(body ? JSON.stringify(body) : '', { status }));
          await new Promise((r) => setTimeout(r, 0));
        },
      };
    }

    it('delayed 503 overtaken by a socket claim keeps ownership and announcement', async () => {
      const raw = holdRawFetch();
      const { controller, socket } = await connectWith({
        playback_owner: false,
        playback_lease_generation: 3,
      });
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      socket.receiveJson(lease({ owner: true, generation: 4, reason: 'claimed' }));
      await raw.respond(503);
      const st = controller.getState();
      expect(st.playbackOwner).toBe(true);
      expect(st.continuityDegraded).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('Audio active on this tab.');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('delayed degraded 200 overtaken by a socket claim keeps ownership', async () => {
      const raw = holdRawFetch();
      const { controller, socket } = await connectWith({
        playback_owner: false,
        playback_lease_generation: 3,
      });
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      socket.receiveJson(lease({ owner: true, generation: 4, reason: 'claimed' }));
      await raw.respond(200, {
        degraded: true,
        continuation_verified: false,
        playback_lease: { owner: false, active_elsewhere: false, generation: 3 },
      });
      const st = controller.getState();
      expect(st.playbackOwner).toBe(true);
      expect(st.continuityDegraded).toBe(false);
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('current 503 fails closed and clears holder evidence', async () => {
      const raw = holdRawFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'taken_over' }));
      await raw.respond(200, {
        degraded: false,
        continuation_verified: false,
        playback_lease: { owner: false, active_elsewhere: true, generation: 4 },
      });
      expect(controller.getState().playbackLeaseAnnouncement).toContain('audio control');
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      await raw.respond(503);
      const st = controller.getState();
      expect(st.continuityDegraded).toBe(true);
      expect(st.playbackOwner).toBe(false);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('fresh same-generation status with no holder clears the holder announcement', async () => {
      const raw = holdRawFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'taken_over' }));
      await raw.respond(200, {
        degraded: false,
        continuation_verified: false,
        playback_lease: { owner: false, active_elsewhere: true, generation: 4 },
      });
      expect(controller.getState().playbackActiveElsewhere).toBe(true);
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      await raw.respond(200, {
        degraded: false,
        continuation_verified: false,
        playback_lease: { owner: false, active_elsewhere: false, generation: 4 },
      });
      const st = controller.getState();
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    const statusBody = (l: object) => ({
      degraded: false,
      continuation_verified: false,
      playback_lease: l,
    });

    it('fresh HTTP elsewhere after a socket claim clears the owner announcement', async () => {
      const raw = holdRawFetch();
      const { controller, socket } = await connectWith({
        playback_owner: false,
        playback_lease_generation: 3,
      });
      socket.receiveJson(lease({ owner: true, generation: 4, reason: 'claimed' }));
      expect(controller.getState().playbackLeaseAnnouncement).toBe('Audio active on this tab.');
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      await raw.respond(200, statusBody({ owner: false, active_elsewhere: true, generation: 4 }));
      const st = controller.getState();
      expect(st.playbackOwner).toBe(false);
      expect(st.playbackActiveElsewhere).toBe(true);
      expect(st.playbackLeaseAnnouncement).toBe('');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('fresh HTTP local after confirmed elsewhere clears the holder announcement', async () => {
      const raw = holdRawFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'taken_over' }));
      await raw.respond(200, statusBody({ owner: false, active_elsewhere: true, generation: 4 }));
      expect(controller.getState().playbackLeaseAnnouncement).toContain('audio control');
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      await raw.respond(200, statusBody({ owner: true, active_elsewhere: false, generation: 4 }));
      const st = controller.getState();
      expect(st.playbackOwner).toBe(true);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('unchanged fresh status keeps the existing announcement', async () => {
      const raw = holdRawFetch();
      const { controller, socket } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      socket.receiveJson(lease({ owner: false, generation: 4, reason: 'taken_over' }));
      await raw.respond(200, statusBody({ owner: false, active_elsewhere: true, generation: 4 }));
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      await raw.respond(200, statusBody({ owner: false, active_elsewhere: true, generation: 4 }));
      expect(controller.getState().playbackLeaseAnnouncement).toBe(
        'Another tab or device has audio control.'
      );
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('status response with a null playback_lease does not throw or change ownership', async () => {
      const raw = holdRawFetch();
      const { controller } = await connectWith({
        playback_owner: true,
        playback_lease_generation: 3,
      });
      void controller.refreshContinuityStatus();
      await new Promise((r) => setTimeout(r, 0));
      await raw.respond(200, {
        degraded: false,
        continuation_verified: false,
        playback_lease: null,
        replay_offered_reply_ids: ['reply-null-lease'],
      });
      const st = controller.getState();
      // The rest of the response is still applied (a throw would be swallowed).
      expect(st.replayOfferedReplyIds).toContain('reply-null-lease');
      expect(st.playbackOwner).toBe(true);
      expect(st.playbackLeaseGeneration).toBe(3);
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });

    it('playback_lease_lost error clears a stale announcement and stays neutral', async () => {
      holdStatusFetch();
      const { controller, socket } = await connectWith({ playback_owner: true });
      socket.receiveJson({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'playback_lease_lost',
        message: 'lost',
      });
      const st = controller.getState();
      expect(st.playbackOwner).toBe(false);
      expect(st.playbackActiveElsewhere).toBe(false);
      expect(st.playbackLeaseAnnouncement).toBe('');
      controller.destroyForTests();
      vi.unstubAllGlobals();
    });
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
    // session.ready carries no holder evidence, so a non-owner is unknown.
    expect(controller.getState().playbackActiveElsewhere).toBe(false);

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
    // The lease message alone is not proof of a current holder.
    expect(controller.getState().playbackActiveElsewhere).toBe(false);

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
});
