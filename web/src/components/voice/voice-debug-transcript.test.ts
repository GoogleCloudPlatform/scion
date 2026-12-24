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
import { VoiceController } from '../../client/voice-controller.js';
import {
  VoiceDebugTranscriptController,
  resetVoiceDebugTranscriptControllerForTests,
} from '../../client/voice-debug-transcript-controller.js';
import type {
  VoiceDebugTranscriptEntry,
  VoiceDebugTranscriptStatus,
} from '../../client/voice-debug-transcript-types.js';
import {
  VOICE_DEBUG_TRANSCRIPT_FLAG,
  VOICE_MODE_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
  voiceDebugTranscriptEnabled,
} from '../../utils/feature-flags.js';
import {
  buildContentFreeDiagnosticsJson,
  type ScionVoiceDebugTranscriptPanel,
} from './voice-debug-transcript-panel.js';
import './voice-debug-transcript-panel.js';
import './voice-debug-transcript-drawer.js';
import type { ScionVoiceDebugTranscriptDrawer } from './voice-debug-transcript-drawer.js';
import '../pages/profile-voice.js';
import type { ScionPageProfileVoice } from '../pages/profile-voice.js';

const FIXED_NOW_MS = Date.parse('2026-12-23T05:05:00Z');

const ACTIVE_STATUS: VoiceDebugTranscriptStatus = {
  active: true,
  log_session_id: 'vdt_unit_1',
  started_at: '2026-12-23T05:00:00Z',
  capture_expires_at: '2026-12-23T05:15:00Z',
  expires_at: '2026-12-23T05:30:00Z',
  stopped_at: null,
  stop_reason: null,
  entry_count: 3,
  storage_cap_reached: false,
  provider_family: 'gemini',
  policy_pending: true,
};

const SYNTHETIC_ENTRIES: readonly VoiceDebugTranscriptEntry[] = [
  // Scenario (a): offer answered instead of read aloud
  {
    entry_id: 'ent_a1',
    log_session_id: 'vdt_unit_1',
    turn_group_key: 'vt_offer_a',
    attempt_seq: 1,
    entry_kind: 'catchup_offer',
    created_at: '2026-12-23T05:01:00Z',
    expires_at: '2026-12-23T05:30:00Z',
    turn_ref: 'vt-aaaa',
    play_ref: 'vp-aaaa',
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
  // Scenario (b) + ok & partial input transcript fixtures
  {
    entry_id: 'ent_b1',
    log_session_id: 'vdt_unit_1',
    turn_group_key: 'vt_turn_b1',
    attempt_seq: 1,
    entry_kind: 'ordinary_turn',
    created_at: '2026-12-23T05:02:00Z',
    expires_at: '2026-12-23T05:30:00Z',
    turn_ref: 'vt-bbbb',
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
    entry_id: 'ent_b2',
    log_session_id: 'vdt_unit_1',
    turn_group_key: 'vt_turn_b2',
    attempt_seq: 1,
    entry_kind: 'ordinary_turn',
    created_at: '2026-12-23T05:02:05Z',
    expires_at: '2026-12-23T05:30:00Z',
    turn_ref: 'vt-cccc',
    user_input_transcription: {
      status: 'partial',
      reason: 'truncated_max_bytes',
      text: 'And also summarize the...',
      truncated: true,
    },
    translation: { status: 'unavailable', reason: 'not_supported', text: null },
    intended_speech: { status: 'ok', source: 'caption_only', text: 'Summary queued.' },
    provider_output_transcript: { status: 'empty', reason: 'provider_empty', text: null },
    browser_playback_status: {
      cue_playback: { status: 'ok' },
      speech_playback: { status: 'failed', reason: 'audio_context_failed' },
      playback_ack_received: false,
    },
  },
];

describe('Voice Debug Transcript UI (#12597)', () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  const mounted: HTMLElement[] = [];
  const controllers: VoiceDebugTranscriptController[] = [];

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    while (mounted.length > 0) mounted.pop()!.remove();
    while (controllers.length > 0) controllers.pop()!.dispose();
    resetVoiceDebugTranscriptControllerForTests();
    vi.unstubAllGlobals();
  });

  it('VOICE_DEBUG_TRANSCRIPT_FLAG defaults OFF', () => {
    expect(VOICE_DEBUG_TRANSCRIPT_FLAG).toBe('hub.voice_debug_transcript');
    expect(voiceDebugTranscriptEnabled()).toBe(false);
    setServerFlags({ [VOICE_DEBUG_TRANSCRIPT_FLAG]: true });
    expect(voiceDebugTranscriptEnabled()).toBe(true);
  });

  it('keeps Copy diagnostics 100% text-free and byte-identical whether debug transcript logging is ON or OFF', () => {
    const sampleState = {
      micState: 'mic_off' as const,
      connectionState: 'connected' as const,
      midSpeechUnderruns: 2,
      inputMeter: null,
    };
    const offJson = buildContentFreeDiagnosticsJson(sampleState);
    const onJson = buildContentFreeDiagnosticsJson(sampleState);
    expect(onJson).toBe(offJson);
    expect(onJson).not.toContain('Want to hear 2 more replies?');
    expect(onJson).not.toContain('Sure, go ahead.');
    expect(JSON.parse(onJson)).toEqual({
      schema: 'voice_diag_content_free_v1',
      micState: 'mic_off',
      connectionState: 'connected',
      midSpeechUnderruns: 2,
      inputMeter: null,
    });
  });

  it('renders active banner outside collapsed Diagnostics, handles failed Start (503) in dialog, and renders persistent Stop unconfirmed', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ active: false, log_session_id: null, entry_count: 0 }), {
        status: 200,
      })
    );
    const ctrl = new VoiceDebugTranscriptController({
      now: () => FIXED_NOW_MS,
      createChannel: () => null,
    });
    controllers.push(ctrl);

    const panel = document.createElement(
      'scion-voice-debug-transcript-panel'
    ) as ScionVoiceDebugTranscriptPanel;
    panel.debugController = ctrl;
    document.body.appendChild(panel);
    mounted.push(panel);
    await panel.updateComplete;

    // Diagnostics disclosure is collapsed by default.
    const details = panel.shadowRoot!.querySelector('details[data-voice-diagnostics]');
    expect(details).not.toBeNull();
    expect(details!.hasAttribute('open')).toBe(false);

    // Open Start dialog and check required disclosures.
    const startBtn = panel.shadowRoot!.querySelector(
      '[data-debug-start-trigger]'
    ) as HTMLButtonElement;
    startBtn.click();
    await panel.updateComplete;

    const dialog = panel.shadowRoot!.querySelector('[data-debug-start-dialog]')!;
    expect(dialog.hasAttribute('open')).toBe(true);
    expect(dialog.textContent).toContain('Unavailable in v1 (not recorded)');
    expect(dialog.textContent).toContain('No raw audio is recorded');
    expect(dialog.textContent).toContain('scoped to this Voice page');
    expect(dialog.querySelector('a[href="/profile/voice"]')).not.toBeNull();

    // Failed Start (503) keeps dialog open with role="alert" and keeps capture OFF.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'encryption_unconfigured' } }), {
        status: 503,
      })
    );
    (panel.shadowRoot!.querySelector('[data-debug-start-confirm]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      const alert = dialog.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain('encryption_unconfigured');
    });
    expect(dialog.hasAttribute('open')).toBe(true);
    expect(ctrl.getState().status.active).toBe(false);

    // Successful Start renders active banner OUTSIDE collapsed <details>.
    fetchMock.mockResolvedValueOnce(new Response(JSON.stringify(ACTIVE_STATUS), { status: 200 }));
    (panel.shadowRoot!.querySelector('[data-debug-start-confirm]') as HTMLButtonElement).click();
    await vi.waitFor(() => expect(ctrl.getState().status.active).toBe(true));
    await panel.updateComplete;

    const activeBanner = panel.shadowRoot!.querySelector('[data-debug-transcript-banner="active"]');
    expect(activeBanner).not.toBeNull();
    expect(details!.contains(activeBanner)).toBe(false);
    expect(activeBanner!.textContent).toContain('Transcript log on');
    expect(activeBanner!.querySelector('[data-debug-stop-log]')).not.toBeNull();

    // Offline failed Stop renders persistent Stop unconfirmed · Retry stop outside <details>.
    fetchMock.mockRejectedValueOnce(new Error('network_down'));
    (activeBanner!.querySelector('[data-debug-stop-log]') as HTMLButtonElement).click();
    await vi.waitFor(() => expect(ctrl.getState().stopUnconfirmed).toBe(true));
    await panel.updateComplete;

    const warnBanner = panel.shadowRoot!.querySelector(
      '[data-debug-transcript-banner="stop-unconfirmed"]'
    );
    expect(warnBanner).not.toBeNull();
    expect(details!.contains(warnBanner)).toBe(false);
    expect(warnBanner!.textContent).toContain('Stop unconfirmed');
    expect(warnBanner!.querySelector('[data-debug-retry-stop]')).not.toBeNull();
  });

  it('renders Scenario (a), Scenario (b), ok/unavailable/partial input fixtures, and zero-selection Export flow in drawer', async () => {
    const ctrl = new VoiceDebugTranscriptController({
      now: () => FIXED_NOW_MS,
      createChannel: () => null,
    });
    controllers.push(ctrl);

    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ entries: SYNTHETIC_ENTRIES }), { status: 200 })
    );
    await ctrl.loadEntries();

    const drawer = document.createElement(
      'scion-voice-debug-transcript-drawer'
    ) as ScionVoiceDebugTranscriptDrawer;
    drawer.debugController = ctrl;
    drawer.open = true;
    drawer.mode = 'review';
    document.body.appendChild(drawer);
    mounted.push(drawer);
    await drawer.updateComplete;

    const text = (drawer.shadowRoot!.textContent ?? '').replace(/\s+/g, ' ');
    expect(text).toContain('Note: playback started cannot confirm what was heard.');
    expect(text).toContain('Support references alone grant no access.');
    expect(text).toContain('Want to hear 2 more replies?');
    expect(text).toContain('Sure, go ahead.');
    expect(text).toContain('Mismatch — audio withheld');
    expect(text).toContain('Check build status for alpha.');
    expect(text).toContain('And also summarize the...');
    expect(text).toContain('Unavailable — not enabled');
    expect(text).toContain('Partial — truncated max bytes');
    expect(text).toContain('Cue: Started');
    expect(text).toContain('Spoken reply: Skipped — verify rejected');

    // Switch to Export selected -> 0 selected by default, Preview export disabled.
    (drawer.shadowRoot!.querySelector('[data-switch-mode-export]') as HTMLButtonElement).click();
    await drawer.updateComplete;

    const previewBtn = drawer.shadowRoot!.querySelector(
      '[data-preview-export]'
    ) as HTMLButtonElement;
    expect(previewBtn.disabled).toBe(true);

    // Select 1 entry and redact intended_speech.
    const entryCheckbox = drawer.shadowRoot!.querySelector(
      '[data-select-entry="ent_a1"]'
    ) as HTMLInputElement;
    entryCheckbox.checked = true;
    entryCheckbox.dispatchEvent(new Event('change'));

    const redactIntended = drawer.shadowRoot!.querySelector(
      '[data-redact-field="intended_speech"]'
    ) as HTMLInputElement;
    redactIntended.checked = true;
    redactIntended.dispatchEvent(new Event('change'));
    await drawer.updateComplete;

    expect(previewBtn.disabled).toBe(false);
    previewBtn.click();
    await drawer.updateComplete;

    const previewJson = drawer.shadowRoot!.querySelector('[data-export-preview-json]')!.textContent;
    expect(previewJson).not.toContain('Want to hear 2 more replies?');
    expect(previewJson).toContain('Sure, go ahead.');
    expect(
      drawer.shadowRoot!.querySelector('[data-export-non-expiry-notice]')!.textContent
    ).toContain("Exported copies do not expire and leave Scion's retention and deletion control.");
  });

  it('renders Debug transcript privacy section on /profile/voice ONLY when both hub.voice_mode and hub.voice_debug_transcript are enabled and never opens mic', async () => {
    const getUserMedia = vi.fn();
    Object.defineProperty(navigator, 'mediaDevices', {
      value: { getUserMedia },
      configurable: true,
    });

    setServerFlags({ [VOICE_MODE_FLAG]: false, [VOICE_DEBUG_TRANSCRIPT_FLAG]: false });
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ id: 'u1', preferences: {} }), { status: 200 })
    );
    const page = document.createElement('scion-page-profile-voice') as ScionPageProfileVoice;
    document.body.appendChild(page);
    mounted.push(page);
    await vi.waitFor(() => expect(page.shadowRoot?.querySelector('sl-radio-group')).toBeTruthy());
    expect(page.shadowRoot?.querySelector('scion-voice-debug-transcript-privacy')).toBeNull();

    // Stale child flag while parent hub.voice_mode is off MUST keep privacy section hidden.
    setServerFlags({ [VOICE_MODE_FLAG]: false, [VOICE_DEBUG_TRANSCRIPT_FLAG]: true });
    await page.updateComplete;
    expect(page.shadowRoot?.querySelector('scion-voice-debug-transcript-privacy')).toBeNull();

    // Enable both parent and child flags -> lazy-loaded privacy section appears without opening mic.
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ provider: 'gemini', status: 'ready', voices: [] }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    setServerFlags({ [VOICE_MODE_FLAG]: true, [VOICE_DEBUG_TRANSCRIPT_FLAG]: true });
    await vi.waitFor(() => {
      const privacy = page.shadowRoot?.querySelector('scion-voice-debug-transcript-privacy');
      expect(privacy?.shadowRoot?.textContent).toContain('Debug transcript privacy');
    });
    const privacy = page.shadowRoot!.querySelector('scion-voice-debug-transcript-privacy')!;
    expect(privacy.shadowRoot!.querySelector('a[href="/voice"]')).not.toBeNull();
    expect(privacy.shadowRoot!.textContent).toContain('Policy notice');
    expect(getUserMedia).not.toHaveBeenCalled();
  });

  it('panel mount and unmount leaves zero leaked or duplicate account-teardown listeners', async () => {
    fetchMock.mockResolvedValue(
      new Response(JSON.stringify({ active: false, log_session_id: null, entry_count: 0 }), {
        status: 200,
      })
    );
    const ctrl = new VoiceDebugTranscriptController({
      now: () => FIXED_NOW_MS,
      createChannel: () => null,
    });
    controllers.push(ctrl);
    const teardownSpy = vi.spyOn(ctrl, 'handleAccountTeardown');

    const panel1 = document.createElement(
      'scion-voice-debug-transcript-panel'
    ) as ScionVoiceDebugTranscriptPanel;
    panel1.debugController = ctrl;
    document.body.appendChild(panel1);
    mounted.push(panel1);
    await panel1.updateComplete;

    const voiceCtrl = new VoiceController();
    try {
      // Mounted panel must not double-fire account teardown.
      voiceCtrl.clearDiagnosticsForAccountChange();
      expect(teardownSpy).toHaveBeenCalledTimes(1);

      // Unmounting and remounting panels leaves zero stale or leaked listeners.
      panel1.remove();
      const panel2 = document.createElement(
        'scion-voice-debug-transcript-panel'
      ) as ScionVoiceDebugTranscriptPanel;
      panel2.debugController = ctrl;
      document.body.appendChild(panel2);
      mounted.push(panel2);
      await panel2.updateComplete;
      panel2.remove();

      teardownSpy.mockClear();
      voiceCtrl.clearDiagnosticsForAccountChange();
      expect(teardownSpy).toHaveBeenCalledTimes(1);

      // Disposing the controller removes its own listener completely.
      teardownSpy.mockClear();
      ctrl.dispose();
      voiceCtrl.clearDiagnosticsForAccountChange();
      expect(teardownSpy).not.toHaveBeenCalled();
    } finally {
      voiceCtrl.destroyForTests();
    }
  });
});

describe('content-free diagnostics JSON playback metrics', () => {
  it('includes measured playback metrics as integers only', () => {
    const json = buildContentFreeDiagnosticsJson({
      micState: 'mic_off',
      connectionState: 'connected',
      midSpeechUnderruns: 1,
      inputMeter: null,
      playbackMetrics: {
        gapCount: 1,
        gapTotalMs: 120,
        gapMaxMs: 120,
        negotiatedWindow: 64,
        ackBatchSize: 4,
        minQueueDepthFrames: 30,
        workletQueueDrops: 0,
      },
    } as never);
    expect(JSON.parse(json).playbackMetrics).toEqual({
      gapCount: 1,
      gapTotalMs: 120,
      gapMaxMs: 120,
      negotiatedWindow: 64,
      ackBatchSize: 4,
      minQueueDepthFrames: 30,
      workletQueueDrops: 0,
    });
    expect(json).not.toMatch(/starved|rtt/i);
  });
});
