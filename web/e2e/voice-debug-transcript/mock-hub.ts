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
 * Offline simulated Hub and synthetic fixtures for `ptone/scion#12597` Slice 3.
 * Zero raw audio, zero live credentials, zero paid calls, zero incident data.
 */

import type { BrowserContext, Page, WebSocketRoute } from '@playwright/test';
import type {
  VoiceDebugTranscriptEntry,
  VoiceDebugTranscriptFieldKey,
  VoiceDebugTranscriptStatus,
} from '../../src/client/voice-debug-transcript-types.js';
import { EXPORT_NON_EXPIRY_NOTICE } from '../../src/client/voice-debug-transcript-types.js';

const BASE_MS = Date.now();
export const NOW = new Date(BASE_MS).toISOString();
export const CAPTURE_EXPIRES_AT = new Date(BASE_MS + 15 * 60_000).toISOString();
export const RETENTION_EXPIRES_AT = new Date(BASE_MS + 30 * 60_000).toISOString();
export const EXTENDED_CAPTURE_EXPIRES_AT = new Date(BASE_MS + 60 * 60_000).toISOString();
export const EXTENDED_RETENTION_EXPIRES_AT = new Date(BASE_MS + 120 * 60_000).toISOString();

export const SYNTHETIC_FIXTURES: readonly VoiceDebugTranscriptEntry[] = [
  // Scenario (a): Offer answered instead of read aloud (attempt 1 rejected, attempt 2 retry)
  {
    entry_id: 'ent_offer_a1',
    log_session_id: 'vdt_e2e_1',
    turn_group_key: 'vt_offer_a',
    attempt_seq: 1,
    entry_kind: 'catchup_offer',
    created_at: '2026-12-23T05:01:00Z',
    expires_at: RETENTION_EXPIRES_AT,
    conn_ref: 'vref-e2e0001',
    turn_ref: 'vt-offer01',
    play_ref: 'vp-offer01',
    user_input_transcription: { status: 'unavailable', reason: 'not_enabled', text: null },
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
  },
  {
    entry_id: 'ent_offer_a2',
    log_session_id: 'vdt_e2e_1',
    turn_group_key: 'vt_offer_a',
    attempt_seq: 2,
    entry_kind: 'play_retry',
    created_at: '2026-12-23T05:01:12Z',
    expires_at: RETENTION_EXPIRES_AT,
    conn_ref: 'vref-e2e0001',
    turn_ref: 'vt-offer01',
    play_ref: 'vp-offer02',
    user_input_transcription: { status: 'skipped', reason: 'not_applicable', text: null },
    translation: { status: 'unavailable', reason: 'not_supported', text: null },
    intended_speech: {
      status: 'ok',
      source: 'synthesis_input',
      text: 'Want to hear 2 more replies?',
    },
    provider_output_transcript: {
      status: 'ok',
      text: 'Want to hear 2 more replies?',
      verify_outcome: 'ok',
      invariant_override: 'none',
      provider_family: 'gemini',
    },
    browser_playback_status: {
      cue_playback: { status: 'ok' },
      speech_playback: { status: 'ok' },
      playback_ack_received: true,
    },
  },
  // Scenario (b): Overlapping turn 1 (ok input transcript) + turn 2 (partial input transcript)
  {
    entry_id: 'ent_overlap_b1',
    log_session_id: 'vdt_e2e_1',
    turn_group_key: 'vt_overlap_b1',
    attempt_seq: 1,
    entry_kind: 'ordinary_turn',
    created_at: '2026-12-23T05:02:00Z',
    expires_at: RETENTION_EXPIRES_AT,
    conn_ref: 'vref-e2e0001',
    turn_ref: 'vt-overlap1',
    user_input_transcription: { status: 'ok', text: 'Check build status for alpha.' },
    translation: { status: 'unavailable', reason: 'not_supported', text: null },
    intended_speech: {
      status: 'ok',
      source: 'synthesis_input',
      text: 'Sent to alpha.',
    },
    provider_output_transcript: {
      status: 'ok',
      text: 'Sent to alpha.',
      verify_outcome: 'ok',
      provider_family: 'gemini',
    },
    browser_playback_status: {
      cue_playback: { status: 'skipped', reason: 'non_verbal_cue' },
      speech_playback: { status: 'ok' },
      playback_ack_received: true,
    },
  },
  {
    entry_id: 'ent_overlap_b2',
    log_session_id: 'vdt_e2e_1',
    turn_group_key: 'vt_overlap_b2',
    attempt_seq: 1,
    entry_kind: 'ordinary_turn',
    created_at: '2026-12-23T05:02:04Z',
    expires_at: RETENTION_EXPIRES_AT,
    conn_ref: 'vref-e2e0001',
    turn_ref: 'vt-overlap2',
    user_input_transcription: {
      status: 'partial',
      reason: 'truncated_max_bytes',
      text: 'And also summarize the...',
      truncated: true,
    },
    translation: { status: 'unavailable', reason: 'not_supported', text: null },
    intended_speech: {
      status: 'ok',
      source: 'caption_only',
      text: 'Summary queued.',
    },
    provider_output_transcript: {
      status: 'empty',
      reason: 'provider_empty',
      text: null,
      verify_outcome: 'transcript_missing',
      provider_family: 'gemini',
    },
    browser_playback_status: {
      cue_playback: { status: 'ok' },
      speech_playback: { status: 'failed', reason: 'audio_context_failed' },
      playback_ack_received: false,
    },
  },
];

export interface MockDebugHubState {
  status: VoiceDebugTranscriptStatus;
  entries: VoiceDebugTranscriptEntry[];
  failNextStartStatus: number | null;
  failNextStopStatus: number | null;
  delayNextStopMs: number;
  failNextDeleteStatus: number | null;
  failNextExportStatus: number | null;
  startCalls: number;
  stopCalls: number;
  deleteCalls: number;
  exportCalls: number;
  statusCalls: number;
  extendDeadlineOnNextStatus: boolean;
}

export class MockDebugHub {
  readonly state: MockDebugHubState = {
    status: {
      active: false,
      log_session_id: null,
      started_at: null,
      capture_expires_at: null,
      expires_at: null,
      stopped_at: null,
      stop_reason: null,
      entry_count: 0,
      storage_cap_reached: false,
      provider_family: 'gemini',
      capture_window_label: 'Policy-configured capture cutoff (pending final policy)',
      retention_window_label: 'Policy-configured retention cutoff (pending final policy)',
      policy_pending: true,
    },
    entries: [],
    failNextStartStatus: null,
    failNextStopStatus: null,
    delayNextStopMs: 0,
    failNextDeleteStatus: null,
    failNextExportStatus: null,
    startCalls: 0,
    stopCalls: 0,
    deleteCalls: 0,
    exportCalls: 0,
    statusCalls: 0,
    extendDeadlineOnNextStatus: false,
  };

  readonly sockets: WebSocketRoute[] = [];

  attachWebSocket(ws: WebSocketRoute): void {
    this.sockets.push(ws);
    ws.onMessage((raw) => {
      if (typeof raw !== 'string') return;
      const msg = JSON.parse(raw) as { type?: string };
      if (msg.type === 'session.hello') {
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            capabilities: ['spoken_confirm_v1'],
            session_id: 'vs_dt_1',
            epoch: 1,
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: 24000,
              channels: 1,
              frame_duration_ms: 20,
            },
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
          })
        );
      }
    });
  }

  async installOnContext(context: BrowserContext): Promise<void> {
    await context.addInitScript(() => {
      window.__SCION_FEATURES__ = {
        'hub.voice_mode': true,
        'hub.voice_debug_transcript': true,
      };
      // Track getUserMedia calls so tests can assert zero mic activation.
      const w = window as unknown as { __getUserMediaCalls?: number };
      w.__getUserMediaCalls = 0;
      const fakeGetUserMedia = (): Promise<MediaStream> => {
        w.__getUserMediaCalls = (w.__getUserMediaCalls ?? 0) + 1;
        return Promise.reject(new Error('getUserMedia blocked in offline debug-transcript test'));
      };
      Object.defineProperty(navigator, 'mediaDevices', {
        configurable: true,
        value: { getUserMedia: fakeGetUserMedia },
      });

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

    await context.route('**/api/**', (route) => route.fulfill({ json: {} }));
    await context.route('**/auth/me', (route) =>
      route.fulfill({
        json: { id: 'user-1', email: 'owner@example.test', displayName: 'Owner', role: 'member' },
      })
    );
    await context.route('**/api/v1/settings/public', (route) => route.fulfill({ json: {} }));
    await context.route('**/api/v1/experiments', (route) =>
      route.fulfill({
        json: {
          experiments: {
            'hub.voice_mode': true,
            'hub.voice_debug_transcript': true,
          },
        },
      })
    );
    await context.route('**/api/v1/system/status', (route) =>
      route.fulfill({ json: { complete: true } })
    );
    await context.route('**/api/v1/delegate/replies', (route) =>
      route.fulfill({ json: { replies: [] } })
    );
    await context.route('**/api/v1/delegate/interactions', (route) =>
      route.fulfill({ json: { dispatches: [], completedReplies: [] } })
    );
    await context.route('**/api/v1/voice/voices', (route) =>
      route.fulfill({
        json: {
          provider: 'gemini',
          status: 'ready',
          voices: [],
          effective_voice: '',
          effective_source: 'provider_default',
        },
      })
    );

    await context.route('**/api/v1/voice/debug-transcripts/status', (route) => {
      this.state.statusCalls++;
      const payload = { ...this.state.status };
      if (this.state.extendDeadlineOnNextStatus) {
        this.state.extendDeadlineOnNextStatus = false;
        payload.capture_expires_at = EXTENDED_CAPTURE_EXPIRES_AT;
        payload.expires_at = EXTENDED_RETENTION_EXPIRES_AT;
      }
      return route.fulfill({
        status: 200,
        headers: { 'Cache-Control': 'no-store, private' },
        json: payload,
      });
    });

    await context.route('**/api/v1/voice/debug-transcripts/start', (route) => {
      this.state.startCalls++;
      if (this.state.failNextStartStatus !== null) {
        const code = this.state.failNextStartStatus;
        this.state.failNextStartStatus = null;
        return route.fulfill({
          status: code,
          json: {
            error: {
              message:
                code === 503
                  ? 'Could not start transcript log: server storage encryption is unavailable.'
                  : 'Start failed.',
            },
          },
        });
      }
      this.state.entries = [...SYNTHETIC_FIXTURES];
      this.state.status = {
        ...this.state.status,
        active: true,
        log_session_id: 'vdt_e2e_1',
        started_at: NOW,
        capture_expires_at: CAPTURE_EXPIRES_AT,
        expires_at: RETENTION_EXPIRES_AT,
        stopped_at: null,
        stop_reason: null,
        entry_count: this.state.entries.length,
      };
      return route.fulfill({
        status: 200,
        headers: { 'Cache-Control': 'no-store, private' },
        json: this.state.status,
      });
    });

    await context.route('**/api/v1/voice/debug-transcripts/stop', async (route) => {
      this.state.stopCalls++;
      if (this.state.delayNextStopMs > 0) {
        const ms = this.state.delayNextStopMs;
        this.state.delayNextStopMs = 0;
        await new Promise((r) => setTimeout(r, ms));
      }
      if (this.state.failNextStopStatus !== null) {
        const code = this.state.failNextStopStatus;
        this.state.failNextStopStatus = null;
        return route.fulfill({
          status: code,
          json: {
            error: {
              message: 'Local reporting stopped, but server stop is not yet confirmed.',
            },
          },
        });
      }
      this.state.status = {
        ...this.state.status,
        active: false,
        stopped_at: '2026-12-23T05:03:00Z',
        stop_reason: 'user_stopped',
      };
      return route.fulfill({
        status: 200,
        headers: { 'Cache-Control': 'no-store, private' },
        json: this.state.status,
      });
    });

    await context.route('**/api/v1/voice/debug-transcripts/entries', (route) => {
      return route.fulfill({
        status: 200,
        headers: { 'Cache-Control': 'no-store, private' },
        json: {
          log_session_id: this.state.status.log_session_id,
          expires_at: this.state.status.expires_at,
          entries: this.state.entries,
        },
      });
    });

    await context.route('**/api/v1/voice/debug-transcripts/sessions/*', (route) => {
      if (route.request().method() !== 'DELETE') return route.fallback();
      this.state.deleteCalls++;
      if (this.state.failNextDeleteStatus !== null) {
        const code = this.state.failNextDeleteStatus;
        this.state.failNextDeleteStatus = null;
        return route.fulfill({
          status: code,
          json: { error: { message: 'Could not delete debug transcript log. Try again.' } },
        });
      }
      const deletedCount = this.state.entries.length;
      this.state.entries = [];
      this.state.status = {
        ...this.state.status,
        active: false,
        log_session_id: null,
        started_at: null,
        capture_expires_at: null,
        expires_at: null,
        stopped_at: null,
        stop_reason: null,
        entry_count: 0,
      };
      return route.fulfill({
        status: 200,
        headers: { 'Cache-Control': 'no-store, private' },
        json: { deleted: true, deleted_entries: deletedCount },
      });
    });

    await context.route('**/api/v1/voice/debug-transcripts/export', (route) => {
      this.state.exportCalls++;
      if (this.state.failNextExportStatus !== null) {
        const code = this.state.failNextExportStatus;
        this.state.failNextExportStatus = null;
        return route.fulfill({
          status: code,
          json: { error: { message: 'Selected entries expired.' } },
        });
      }
      const req = route.request().postDataJSON() as {
        entry_ids?: string[];
        redact_fields?: VoiceDebugTranscriptFieldKey[];
      };
      const idSet = new Set(req.entry_ids ?? []);
      const redactSet = new Set(req.redact_fields ?? []);
      const filtered = this.state.entries
        .filter((e) => idSet.has(e.entry_id))
        .map((e) => {
          const copy: Record<string, unknown> = { ...e };
          for (const field of redactSet) {
            delete copy[field];
          }
          return copy;
        });
      return route.fulfill({
        status: 200,
        headers: {
          'Cache-Control': 'no-store, private',
          'X-Content-Type-Options': 'nosniff',
          'Content-Disposition': 'attachment; filename="voice-debug-transcript-vdt_e2e_1.json"',
        },
        json: {
          exported_at: NOW,
          redacted_fields: Array.from(redactSet).sort(),
          notice: EXPORT_NON_EXPIRY_NOTICE,
          entries: filtered,
        },
      });
    });

    await context.routeWebSocket('**/api/v1/voice/ws', (ws) => this.attachWebSocket(ws));
  }
}

export async function openVoicePage(page: Page): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await page.locator('scion-page-voice').waitFor();
  await page.locator('scion-voice-debug-transcript-panel').waitFor();
}
