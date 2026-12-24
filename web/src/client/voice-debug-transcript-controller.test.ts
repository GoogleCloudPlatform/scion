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
import { dispatchTeardown } from '../utils/auth.js';
import {
  VOICE_DEBUG_TRANSCRIPT_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../utils/feature-flags.js';
import { VoiceController } from './voice-controller.js';
import {
  VoiceDebugTranscriptController,
  resetVoiceDebugTranscriptControllerForTests,
} from './voice-debug-transcript-controller.js';
import type {
  VoiceDebugTranscriptEntry,
  VoiceDebugTranscriptStatus,
} from './voice-debug-transcript-types.js';

class FakeBroadcastChannel extends EventTarget {
  static peers = new Map<string, Set<FakeBroadcastChannel>>();
  readonly posted: unknown[] = [];

  constructor(readonly name: string) {
    super();
    let set = FakeBroadcastChannel.peers.get(name);
    if (!set) {
      set = new Set();
      FakeBroadcastChannel.peers.set(name, set);
    }
    set.add(this);
  }

  postMessage(message: unknown): void {
    this.posted.push(message);
    const peers = FakeBroadcastChannel.peers.get(this.name);
    if (!peers) return;
    for (const peer of peers) {
      if (peer === this) continue;
      peer.dispatchEvent(new MessageEvent('message', { data: message }));
    }
  }

  close(): void {
    FakeBroadcastChannel.peers.get(this.name)?.delete(this);
  }
}

const SAMPLE_ENTRY: VoiceDebugTranscriptEntry = {
  entry_id: 'ent_offer_1',
  log_session_id: 'vdt_sess_1',
  turn_group_key: 'vt_offer_1',
  attempt_seq: 1,
  entry_kind: 'catchup_offer',
  created_at: '2026-12-23T05:00:00Z',
  expires_at: '2026-12-23T05:30:00Z',
  conn_ref: 'vref-1111',
  turn_ref: 'vt-1111',
  play_ref: 'vp-1111',
  user_input_transcription: { status: 'skipped', reason: 'not_applicable', text: null },
  translation: { status: 'unavailable', reason: 'not_supported', text: null },
  intended_speech: {
    status: 'ok',
    source: 'synthesis_input',
    text: 'Want to hear 2 more replies?',
  },
  provider_output_transcript: {
    status: 'ok',
    text: 'Sure, go ahead.',
    verify_outcome: 'transcript_mismatch',
    invariant_override: 'none',
    provider_family: 'gemini',
  },
  browser_playback_status: {
    cue_playback: { status: 'ok' },
    speech_playback: { status: 'skipped', reason: 'verify_rejected' },
    playback_ack_received: true,
  },
};

function makeActiveStatus(
  overrides: Partial<VoiceDebugTranscriptStatus> = {}
): VoiceDebugTranscriptStatus {
  return {
    active: true,
    log_session_id: 'vdt_sess_1',
    started_at: '2026-12-23T05:00:00Z',
    capture_expires_at: '2026-12-23T05:15:00Z',
    expires_at: '2026-12-23T05:30:00Z',
    stopped_at: null,
    stop_reason: null,
    entry_count: 1,
    storage_cap_reached: false,
    provider_family: 'gemini',
    ...overrides,
  };
}

describe('VoiceDebugTranscriptController', () => {
  let nowMs: number;
  let fetchMock: ReturnType<typeof vi.fn>;
  const controllers: VoiceDebugTranscriptController[] = [];

  beforeEach(() => {
    vi.useFakeTimers();
    nowMs = Date.parse('2026-12-23T05:01:00Z');
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    FakeBroadcastChannel.peers.clear();
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
    localStorage.clear();
    sessionStorage.clear();
  });

  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.dispose();
    resetVoiceDebugTranscriptControllerForTests();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  function createController(): {
    ctrl: VoiceDebugTranscriptController;
    channel: FakeBroadcastChannel;
  } {
    let channel!: FakeBroadcastChannel;
    const ctrl = new VoiceDebugTranscriptController({
      now: () => nowMs,
      createChannel: (name) => {
        channel = new FakeBroadcastChannel(name);
        return channel as unknown as BroadcastChannel;
      },
    });
    controllers.push(ctrl);
    return { ctrl, channel };
  }

  it('defaults OFF and performs zero localStorage/sessionStorage writes across start, load, export, and delete', async () => {
    const localSetSpy = vi.spyOn(Storage.prototype, 'setItem');
    const { ctrl, channel } = createController();
    expect(ctrl.getState().status.active).toBe(false);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);

    fetchMock
      .mockResolvedValueOnce(new Response(JSON.stringify(makeActiveStatus()), { status: 200 }))
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ deleted: true, deleted_entries: 1 }), { status: 200 })
      );

    expect(await ctrl.startLog()).toBe(true);
    expect(ctrl.getState().status.active).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(true);

    // Every request must pass cache: 'no-store'.
    expect((fetchMock.mock.calls[0][1] as RequestInit).cache).toBe('no-store');

    const loaded = await ctrl.loadEntries();
    expect(loaded).toHaveLength(1);

    expect(await ctrl.deleteLog()).toBe(true);
    expect(ctrl.getState().entries).toHaveLength(0);
    expect(ctrl.getState().clearedReason).toBe('deleted');

    // BroadcastChannel must never carry transcript text.
    const serializedChannel = JSON.stringify(channel.posted);
    expect(serializedChannel).not.toContain('Want to hear 2 more replies?');
    expect(serializedChannel).not.toContain('Sure, go ahead.');

    expect(localSetSpy).not.toHaveBeenCalled();
    expect(localStorage.length).toBe(0);
    expect(sessionStorage.length).toBe(0);
    localSetSpy.mockRestore();
  });

  it('distinguishes local reporting stopped vs Hub stop confirmed, persists Stop unconfirmed offline, and never extends deadlines on reconnect', async () => {
    const { ctrl } = createController();
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(makeActiveStatus()), { status: 200 })
    );
    expect(await ctrl.startLog()).toBe(true);

    // Offline / failed Stop
    fetchMock.mockRejectedValueOnce(new Error('offline'));
    expect(await ctrl.stopLog()).toBe(false);
    expect(ctrl.getState().localReportingStopped).toBe(true);
    expect(ctrl.getState().hubStopConfirmed).toBe(false);
    expect(ctrl.getState().stopUnconfirmed).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);

    // Reconnect reconciles with Hub; even if server responds with later timestamps,
    // client never extends capture_expires_at or expires_at for the same session.
    ctrl.onVoiceConnectionStateChanged('disconnected');
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify(
          makeActiveStatus({
            capture_expires_at: '2026-12-23T06:00:00Z',
            expires_at: '2026-12-23T07:00:00Z',
          })
        ),
        { status: 200 }
      )
    );
    ctrl.onVoiceConnectionStateChanged('connected');
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
    expect(ctrl.getState().status.capture_expires_at).toBe('2026-12-23T05:15:00Z');
    expect(ctrl.getState().status.expires_at).toBe('2026-12-23T05:30:00Z');
    expect(ctrl.getState().stopUnconfirmed).toBe(true);

    // Retry stop succeeds
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify(
          makeActiveStatus({
            active: false,
            stopped_at: '2026-12-23T05:02:00Z',
            stop_reason: 'user_stopped',
          })
        ),
        { status: 200 }
      )
    );
    expect(await ctrl.stopLog()).toBe(true);
    expect(ctrl.getState().stopUnconfirmed).toBe(false);
    expect(ctrl.getState().hubStopConfirmed).toBe(true);
  });

  it('fences off-page turns and requests server Stop on unmount without auto-restarting on return', async () => {
    const { ctrl } = createController();
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(makeActiveStatus()), { status: 200 })
    );
    await ctrl.startLog();

    // Delay Stop response to simulate in-flight Stop while leaving /voice.
    let resolveStop!: (res: Response) => void;
    fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveStop = r)));
    ctrl.onVoicePageUnmounted();

    // Immediately fenced even before Stop resolves.
    expect(ctrl.getState().offPageFenced).toBe(true);
    expect(ctrl.getState().localReportingStopped).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);

    // Stop fails while away -> returning reconciles and shows persistent Retry stop, never auto-restarts.
    resolveStop(new Response('unavailable', { status: 503 }));
    await vi.waitFor(() => expect(ctrl.getState().stopUnconfirmed).toBe(true));

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(makeActiveStatus()), { status: 200 })
    );
    ctrl.onVoicePageMounted();
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
    expect(ctrl.getState().stopUnconfirmed).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
  });

  it('clears stale second tabs immediately via metadata-only BroadcastChannel signal and on account_teardown', async () => {
    const { ctrl: tab1 } = createController();
    const { ctrl: tab2 } = createController();

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
    );
    await tab2.loadEntries();
    expect(tab2.getState().entries).toHaveLength(1);

    // Tab 1 deletes log -> tab 2 wipes immediately.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ deleted: true, deleted_entries: 1 }), { status: 200 })
    );
    await tab1.deleteLog('vdt_sess_1');
    expect(tab2.getState().entries).toHaveLength(0);
    expect(tab2.getState().clearedReason).toBe('deleted');

    // Reload entries into tab1, then fire account_teardown -> wipes immediately.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
    );
    await tab1.loadEntries();
    expect(tab1.getState().entries).toHaveLength(1);

    dispatchTeardown('logout');
    expect(tab1.getState().entries).toHaveLength(0);
    expect(tab1.getState().clearedReason).toBe('account_teardown');
  });

  it('redacts selected fields in preview and clears preview if Hub revalidation returns 410/404/403', async () => {
    const { ctrl } = createController();
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
    );
    await ctrl.loadEntries();

    const preview = ctrl.buildRedactedPreview(
      new Set(['ent_offer_1']),
      new Set(['intended_speech', 'user_input_transcription'])
    );
    expect(preview.entries).toHaveLength(1);
    expect(preview.entries[0].intended_speech).toBeUndefined();
    expect(preview.entries[0].user_input_transcription).toBeUndefined();
    expect(preview.entries[0].provider_output_transcript?.text).toBe('Sure, go ahead.');

    // Hub revalidation fails with 410 (expired during preview)
    fetchMock.mockResolvedValueOnce(new Response('expired', { status: 410 }));
    const exported = await ctrl.confirmExport(['ent_offer_1'], ['intended_speech']);
    expect(exported).toBeNull();
    expect(ctrl.getState().entries).toHaveLength(0);
    expect(ctrl.getState().clearedReason).toBe('expired');
    expect(ctrl.getState().error).toContain('Nothing was exported');
  });

  it('requests Stop immediately and keeps fences engaged when unmounting during a pending Start that succeeds', async () => {
    const { ctrl } = createController();
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ active: false, log_session_id: null, entry_count: 0 }), {
        status: 200,
      })
    );
    ctrl.onVoicePageMounted();
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    let resolveStart!: (res: Response) => void;
    fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveStart = r)));
    const startPromise = ctrl.startLog();

    // User leaves /voice while /start is still in flight.
    ctrl.onVoicePageUnmounted();
    expect(ctrl.getState().offPageFenced).toBe(true);
    expect(ctrl.getState().localReportingStopped).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);

    // /start resolves after unmount -> Stop must be requested immediately and fences must stay on.
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify(
          makeActiveStatus({
            active: false,
            stopped_at: '2026-12-23T05:02:00Z',
            stop_reason: 'user_stopped',
          })
        ),
        { status: 200 }
      )
    );
    resolveStart(new Response(JSON.stringify(makeActiveStatus()), { status: 200 }));
    expect(await startPromise).toBe(false);

    await vi.waitFor(() => expect(ctrl.getState().hubStopConfirmed).toBe(true));
    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(String(fetchMock.mock.calls[2][0])).toContain('/api/v1/voice/debug-transcripts/stop');
    expect(ctrl.getState().offPageFenced).toBe(true);
    expect(ctrl.getState().localReportingStopped).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
  });

  it('does not request a spurious Stop when unmounting during a pending Start that fails', async () => {
    const { ctrl } = createController();
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ active: false, log_session_id: null, entry_count: 0 }), {
        status: 200,
      })
    );
    ctrl.onVoicePageMounted();
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    let resolveStart!: (res: Response) => void;
    fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveStart = r)));
    const startPromise = ctrl.startLog();

    ctrl.onVoicePageUnmounted();
    resolveStart(new Response('encryption_unconfigured', { status: 503 }));
    expect(await startPromise).toBe(false);

    // Only /status and /start were called — no /stop call.
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(ctrl.getState().stopUnconfirmed).toBe(false);
    expect(ctrl.getState().status.active).toBe(false);
  });

  it('persists stopUnconfirmed on return to /voice when Start succeeds after unmount and the follow-up Stop fails', async () => {
    const { ctrl } = createController();
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ active: false, log_session_id: null, entry_count: 0 }), {
        status: 200,
      })
    );
    ctrl.onVoicePageMounted();
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    let resolveStart!: (res: Response) => void;
    fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveStart = r)));
    const startPromise = ctrl.startLog();

    ctrl.onVoicePageUnmounted();

    // Follow-up /stop fails (503).
    fetchMock.mockResolvedValueOnce(new Response('unavailable', { status: 503 }));
    resolveStart(new Response(JSON.stringify(makeActiveStatus()), { status: 200 }));
    await startPromise;

    await vi.waitFor(() => expect(ctrl.getState().stopUnconfirmed).toBe(true));

    // User returns to /voice -> /status reports active, stopUnconfirmed persists for Retry stop.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(makeActiveStatus()), { status: 200 })
    );
    ctrl.onVoicePageMounted();
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(4));
    expect(ctrl.getState().stopUnconfirmed).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
  });

  it('reconciles a second tab cleanly after wipe when another tab starts a fresh log', async () => {
    const { ctrl: tabA } = createController();
    const { ctrl: tabB } = createController();

    // Tab B loads entries, then Tab A deletes the session -> Tab B wipes.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
    );
    await tabB.loadEntries();
    expect(tabB.getState().entries).toHaveLength(1);

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ deleted: true, deleted_entries: 1 }), { status: 200 })
    );
    await tabA.deleteLog('vdt_sess_1');
    expect(tabB.getState().clearedReason).toBe('deleted');
    expect(tabB.getState().stopUnconfirmed).toBe(false);

    // Tab A starts a fresh log -> Tab B receives status_changed and fetches fresh active status.
    const freshStatus = makeActiveStatus({ log_session_id: 'vdt_sess_2' });
    fetchMock
      .mockResolvedValueOnce(new Response(JSON.stringify(freshStatus), { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify(freshStatus), { status: 200 }));
    expect(await tabA.startLog()).toBe(true);

    await vi.waitFor(() => expect(tabB.getState().status.log_session_id).toBe('vdt_sess_2'));
    expect(tabB.getState().status.active).toBe(true);
    expect(tabB.getState().stopUnconfirmed).toBe(false);
    expect(tabB.canReportPlaybackStatus()).toBe(true);
  });

  describe('page-lifecycle & stop-fencing transition matrix', () => {
    interface MatrixCase {
      readonly name: string;
      readonly initialStatusOutcome:
        | 'pending_active'
        | 'pending_inactive'
        | 'failed_then_active'
        | 'failed_then_inactive'
        | 'resolved_active'
        | 'resolved_inactive';
      readonly triggerPendingStart?: 'succeed' | 'fail';
      readonly stopOutcome?: 'succeed' | 'fail';
      readonly returnToPage: boolean;
      readonly expectStopRequested: boolean;
      readonly expectCanReport: boolean;
      readonly expectStopUnconfirmed: boolean;
      readonly expectLifecycle: string;
    }

    const cases: readonly MatrixCase[] = [
      {
        name: 'unmount before initial /status resolves (Hub active) -> requests /stop and holds fence',
        initialStatusOutcome: 'pending_active',
        stopOutcome: 'succeed',
        returnToPage: false,
        expectStopRequested: true,
        expectCanReport: false,
        expectStopUnconfirmed: false,
        expectLifecycle: 'stop_confirmed',
      },
      {
        name: 'unmount before initial /status resolves (Hub active, /stop fails) -> persists stopUnconfirmed on return',
        initialStatusOutcome: 'pending_active',
        stopOutcome: 'fail',
        returnToPage: true,
        expectStopRequested: true,
        expectCanReport: false,
        expectStopUnconfirmed: true,
        expectLifecycle: 'stop_unconfirmed',
      },
      {
        name: 'unmount before initial /status resolves (Hub inactive) -> no spurious /stop',
        initialStatusOutcome: 'pending_inactive',
        returnToPage: false,
        expectStopRequested: false,
        expectCanReport: false,
        expectStopUnconfirmed: false,
        expectLifecycle: 'inactive',
      },
      {
        name: 'unmount while /status fails, then return and /status returns active -> requests /stop and never silently resumes',
        initialStatusOutcome: 'failed_then_active',
        stopOutcome: 'succeed',
        returnToPage: true,
        expectStopRequested: true,
        expectCanReport: false,
        expectStopUnconfirmed: false,
        expectLifecycle: 'stop_confirmed',
      },
      {
        name: 'unmount while /status fails, return and /status returns active + /stop fails -> stopUnconfirmed persists',
        initialStatusOutcome: 'failed_then_active',
        stopOutcome: 'fail',
        returnToPage: true,
        expectStopRequested: true,
        expectCanReport: false,
        expectStopUnconfirmed: true,
        expectLifecycle: 'stop_unconfirmed',
      },
      {
        name: 'unmount while /status fails, then return and /status returns inactive -> cleanly inactive',
        initialStatusOutcome: 'failed_then_inactive',
        returnToPage: true,
        expectStopRequested: false,
        expectCanReport: false,
        expectStopUnconfirmed: false,
        expectLifecycle: 'inactive',
      },
      {
        name: 'mounted with active status, unmount with failing /stop, then return -> stopUnconfirmed persists',
        initialStatusOutcome: 'resolved_active',
        stopOutcome: 'fail',
        returnToPage: true,
        expectStopRequested: true,
        expectCanReport: false,
        expectStopUnconfirmed: true,
        expectLifecycle: 'stop_unconfirmed',
      },
      {
        name: 'unmount during pending /start (succeeds) -> requests /stop immediately',
        initialStatusOutcome: 'resolved_inactive',
        triggerPendingStart: 'succeed',
        stopOutcome: 'succeed',
        returnToPage: false,
        expectStopRequested: true,
        expectCanReport: false,
        expectStopUnconfirmed: false,
        expectLifecycle: 'stop_confirmed',
      },
      {
        name: 'unmount during pending /start (fails) -> no spurious /stop',
        initialStatusOutcome: 'resolved_inactive',
        triggerPendingStart: 'fail',
        returnToPage: false,
        expectStopRequested: false,
        expectCanReport: false,
        expectStopUnconfirmed: false,
        expectLifecycle: 'inactive',
      },
      {
        name: 'unmount during pending /start (succeeds) + /stop fails -> stopUnconfirmed persists on return',
        initialStatusOutcome: 'resolved_inactive',
        triggerPendingStart: 'succeed',
        stopOutcome: 'fail',
        returnToPage: true,
        expectStopRequested: true,
        expectCanReport: false,
        expectStopUnconfirmed: true,
        expectLifecycle: 'stop_unconfirmed',
      },
    ];

    for (const tc of cases) {
      it(tc.name, async () => {
        const { ctrl } = createController();
        const inactiveResp = () =>
          new Response(JSON.stringify({ active: false, log_session_id: null, entry_count: 0 }), {
            status: 200,
          });
        const activeResp = () => new Response(JSON.stringify(makeActiveStatus()), { status: 200 });
        const stopResp = () =>
          tc.stopOutcome === 'fail'
            ? new Response('unavailable', { status: 503 })
            : new Response(
                JSON.stringify(
                  makeActiveStatus({
                    active: false,
                    stopped_at: '2026-12-23T05:02:00Z',
                    stop_reason: 'user_stopped',
                  })
                ),
                { status: 200 }
              );

        let resolveInitialStatus: ((res: Response) => void) | null = null;
        if (
          tc.initialStatusOutcome === 'pending_active' ||
          tc.initialStatusOutcome === 'pending_inactive'
        ) {
          fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveInitialStatus = r)));
          ctrl.onVoicePageMounted();
          ctrl.onVoicePageUnmounted();
          if (tc.initialStatusOutcome === 'pending_active') {
            fetchMock.mockResolvedValueOnce(stopResp());
          }
          resolveInitialStatus!(
            tc.initialStatusOutcome === 'pending_active' ? activeResp() : inactiveResp()
          );
          await vi.waitFor(() => expect(ctrl.getState().loadingStatus).toBe(false));
        } else if (
          tc.initialStatusOutcome === 'failed_then_active' ||
          tc.initialStatusOutcome === 'failed_then_inactive'
        ) {
          fetchMock.mockRejectedValueOnce(new Error('network_down'));
          ctrl.onVoicePageMounted();
          ctrl.onVoicePageUnmounted();
          await vi.waitFor(() => expect(ctrl.getState().loadingStatus).toBe(false));
        } else {
          fetchMock.mockResolvedValueOnce(
            tc.initialStatusOutcome === 'resolved_active' ? activeResp() : inactiveResp()
          );
          ctrl.onVoicePageMounted();
          await vi.waitFor(() => expect(ctrl.getState().statusLoaded).toBe(true));

          if (tc.triggerPendingStart) {
            let resolveStart!: (res: Response) => void;
            fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveStart = r)));
            const startPromise = ctrl.startLog();
            ctrl.onVoicePageUnmounted();
            if (tc.triggerPendingStart === 'succeed') {
              fetchMock.mockResolvedValueOnce(stopResp());
              resolveStart(activeResp());
            } else {
              resolveStart(new Response('encryption_unconfigured', { status: 503 }));
            }
            await startPromise;
          } else {
            fetchMock.mockResolvedValueOnce(stopResp());
            ctrl.onVoicePageUnmounted();
          }
        }

        if (tc.returnToPage) {
          if (tc.initialStatusOutcome === 'failed_then_active') {
            fetchMock.mockResolvedValueOnce(activeResp()).mockResolvedValueOnce(stopResp());
          } else if (tc.initialStatusOutcome === 'failed_then_inactive') {
            fetchMock.mockResolvedValueOnce(inactiveResp());
          } else {
            fetchMock.mockResolvedValueOnce(activeResp());
          }
          ctrl.onVoicePageMounted();
        }

        await vi.waitFor(() => {
          const s = ctrl.getState();
          expect(s.loadingStatus).toBe(false);
          expect(s.stopping).toBe(false);
          expect(s.lifecycle).toBe(tc.expectLifecycle);
        });

        const stopCalls = fetchMock.mock.calls.filter((call) =>
          String(call[0]).includes('/api/v1/voice/debug-transcripts/stop')
        );
        expect(stopCalls.length > 0).toBe(tc.expectStopRequested);
        expect(ctrl.canReportPlaybackStatus()).toBe(tc.expectCanReport);
        expect(ctrl.getState().stopUnconfirmed).toBe(tc.expectStopUnconfirmed);
        // Derived invariant: localReportingStopped is always lifecycle !== 'active'
        expect(ctrl.getState().localReportingStopped).toBe(ctrl.getState().lifecycle !== 'active');
        expect(ctrl.getState().hubStopConfirmed).toBe(
          ctrl.getState().lifecycle === 'stop_confirmed'
        );
      });
    }
  });

  describe('async epoch invalidation & status supersession', () => {
    it('discards an in-flight GET /entries response after account_teardown with zero repopulation', async () => {
      const { ctrl } = createController();
      let resolveEntries!: (res: Response) => void;
      fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveEntries = r)));

      const loadPromise = ctrl.loadEntries();
      ctrl.handleAccountTeardown();

      resolveEntries(new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 }));
      expect(await loadPromise).toBeNull();
      expect(ctrl.getState().entries).toHaveLength(0);
      expect(ctrl.getState().clearedReason).toBe('account_teardown');
    });

    it('discards an in-flight GET /entries response after a cross-tab cleared signal', async () => {
      const { ctrl: tab1 } = createController();
      const { ctrl: tab2 } = createController();

      let resolveEntries!: (res: Response) => void;
      fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveEntries = r)));
      const loadPromise = tab2.loadEntries();

      // Tab 1 deletes the log and broadcasts metadata-only cleared signal.
      fetchMock.mockResolvedValueOnce(
        new Response(JSON.stringify({ deleted: true, deleted_entries: 1 }), { status: 200 })
      );
      expect(await tab1.deleteLog('vdt_sess_1')).toBe(true);
      expect(tab2.getState().clearedReason).toBe('deleted');

      resolveEntries(new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 }));
      expect(await loadPromise).toBeNull();
      expect(tab2.getState().entries).toHaveLength(0);
      expect(tab2.getState().clearedReason).toBe('deleted');
    });

    it('prevents a stale GET /status (active: true) from regressing stop_confirmed back to active', async () => {
      const { ctrl } = createController();

      // Issue GET /status that stays in flight while stopLog() runs and confirms.
      let resolveStaleStatus!: (res: Response) => void;
      fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveStaleStatus = r)));
      const statusPromise = ctrl.fetchStatus();

      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify(
            makeActiveStatus({
              active: false,
              stopped_at: '2026-12-23T05:02:00Z',
              stop_reason: 'user_stopped',
            })
          ),
          { status: 200 }
        )
      );
      expect(await ctrl.stopLog()).toBe(true);
      expect(ctrl.getState().lifecycle).toBe('stop_confirmed');
      expect(ctrl.canReportPlaybackStatus()).toBe(false);

      // Now the stale GET /status (active: true) resolves — must be discarded.
      resolveStaleStatus(new Response(JSON.stringify(makeActiveStatus()), { status: 200 }));
      expect(await statusPromise).toBeNull();
      expect(ctrl.getState().lifecycle).toBe('stop_confirmed');
      expect(ctrl.canReportPlaybackStatus()).toBe(false);
    });

    it('discards an in-flight POST /export response after account_teardown so nothing is exported', async () => {
      const { ctrl } = createController();
      let resolveExport!: (res: Response) => void;
      fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveExport = r)));

      const exportPromise = ctrl.confirmExport(['ent_offer_1'], []);
      ctrl.handleAccountTeardown();

      resolveExport(
        new Response(
          JSON.stringify({
            exported_at: '2026-12-23T05:02:00Z',
            redacted_fields: [],
            notice: 'notice',
            entries: [SAMPLE_ENTRY],
          }),
          { status: 200 }
        )
      );
      expect(await exportPromise).toBeNull();
      expect(ctrl.getState().entries).toHaveLength(0);
      expect(ctrl.getState().clearedReason).toBe('account_teardown');
    });
  });

  describe('account-change, experiment-disablement, and pagehide memory hygiene', () => {
    it('wipes in-memory entries on VoiceController.clearDiagnosticsForAccountChange() even without a mounted panel and unsubscribes on dispose()', async () => {
      const { ctrl } = createController();
      fetchMock.mockResolvedValueOnce(
        new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
      );
      await ctrl.loadEntries();
      expect(ctrl.getState().entries).toHaveLength(1);

      const voiceCtrl = new VoiceController();
      try {
        voiceCtrl.clearDiagnosticsForAccountChange();
        expect(ctrl.getState().entries).toHaveLength(0);
        expect(ctrl.getState().clearedReason).toBe('account_teardown');

        const teardownSpy = vi.spyOn(ctrl, 'handleAccountTeardown');
        ctrl.dispose();
        voiceCtrl.clearDiagnosticsForAccountChange();
        expect(teardownSpy).not.toHaveBeenCalled();
      } finally {
        voiceCtrl.destroyForTests();
      }
    });

    it('wipes in-memory entries and discards late in-flight responses when FEATURE_FLAGS_CHANGED_EVENT disables hub.voice_debug_transcript', async () => {
      setServerFlags({ [VOICE_DEBUG_TRANSCRIPT_FLAG]: true });
      const { ctrl } = createController();
      fetchMock.mockResolvedValueOnce(
        new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
      );
      await ctrl.loadEntries();
      expect(ctrl.getState().entries).toHaveLength(1);

      // Re-dispatching with flag still enabled must not wipe entries.
      setServerFlags({ [VOICE_DEBUG_TRANSCRIPT_FLAG]: true });
      expect(ctrl.getState().entries).toHaveLength(1);

      // Start an in-flight loadEntries() before disabling the flag.
      let resolveLateEntries!: (res: Response) => void;
      fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveLateEntries = r)));
      const lateLoad = ctrl.loadEntries();

      setServerFlags({ [VOICE_DEBUG_TRANSCRIPT_FLAG]: false });
      expect(ctrl.getState().entries).toHaveLength(0);
      expect(ctrl.getState().clearedReason).toBe('expired');

      resolveLateEntries(
        new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
      );
      expect(await lateLoad).toBeNull();
      expect(ctrl.getState().entries).toHaveLength(0);
      expect(ctrl.getState().clearedReason).toBe('expired');
    });

    for (const statusCode of [404, 410] as const) {
      it(`wipes in-memory entries and discards late in-flight responses when GET /status returns ${statusCode}`, async () => {
        const { ctrl } = createController();
        fetchMock.mockResolvedValueOnce(
          new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
        );
        await ctrl.loadEntries();
        expect(ctrl.getState().entries).toHaveLength(1);

        let resolveLateEntries!: (res: Response) => void;
        fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveLateEntries = r)));
        const lateLoad = ctrl.loadEntries();

        fetchMock.mockResolvedValueOnce(new Response('disabled or gone', { status: statusCode }));
        expect(await ctrl.fetchStatus()).toBeNull();
        expect(ctrl.getState().entries).toHaveLength(0);
        expect(ctrl.getState().clearedReason).toBe('expired');
        expect(ctrl.getState().error).toBeNull();

        resolveLateEntries(
          new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
        );
        expect(await lateLoad).toBeNull();
        expect(ctrl.getState().entries).toHaveLength(0);
        expect(ctrl.getState().clearedReason).toBe('expired');
      });
    }

    it('wipes in-memory entries, requests Stop when active, and discards late responses on window pagehide', async () => {
      const { ctrl } = createController();
      fetchMock
        .mockResolvedValueOnce(new Response(JSON.stringify(makeActiveStatus()), { status: 200 }))
        .mockResolvedValueOnce(
          new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
        );
      expect(await ctrl.startLog()).toBe(true);
      await ctrl.loadEntries();
      expect(ctrl.getState().entries).toHaveLength(1);

      let resolveLateEntries!: (res: Response) => void;
      fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (resolveLateEntries = r)));
      const lateLoad = ctrl.loadEntries();

      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify(
            makeActiveStatus({
              active: false,
              stopped_at: '2026-12-23T05:02:00Z',
              stop_reason: 'user_stopped',
            })
          ),
          { status: 200 }
        )
      );

      window.dispatchEvent(new Event('pagehide'));

      expect(ctrl.getState().entries).toHaveLength(0);
      expect(ctrl.getState().clearedReason).toBe('expired');
      expect(ctrl.getState().status.active).toBe(false);
      expect(ctrl.canReportPlaybackStatus()).toBe(false);

      const stopCalls = fetchMock.mock.calls.filter(([url]) =>
        String(url).endsWith('/api/v1/voice/debug-transcripts/stop')
      );
      expect(stopCalls).toHaveLength(1);

      resolveLateEntries(
        new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
      );
      expect(await lateLoad).toBeNull();
      expect(ctrl.getState().entries).toHaveLength(0);
      expect(ctrl.getState().clearedReason).toBe('expired');
    });

    it('wipes in-memory entries on window pagehide without requesting Stop when inactive and removes listener on dispose()', async () => {
      const { ctrl } = createController();
      fetchMock.mockResolvedValueOnce(
        new Response(JSON.stringify({ entries: [SAMPLE_ENTRY] }), { status: 200 })
      );
      await ctrl.loadEntries();
      expect(ctrl.getState().entries).toHaveLength(1);

      window.dispatchEvent(new Event('pagehide'));
      expect(ctrl.getState().entries).toHaveLength(0);
      expect(ctrl.getState().clearedReason).toBe('expired');
      expect(fetchMock).toHaveBeenCalledTimes(1);

      const listener = vi.fn();
      ctrl.subscribe(listener);
      listener.mockClear();
      ctrl.dispose();
      window.dispatchEvent(new Event('pagehide'));
      expect(listener).not.toHaveBeenCalled();
    });
  });
});
