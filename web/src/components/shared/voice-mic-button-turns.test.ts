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

const controller = vi.hoisted(() => ({
  toggleTalk: vi.fn(() => Promise.resolve()),
  cancelActiveInput: vi.fn(),
  micOff: vi.fn(),
}));

vi.mock('../../client/voice-controller-loader.js', () => ({
  getLoadedVoiceControllerModule: () => ({ getVoiceController: () => controller }),
  loadVoiceController: () => Promise.resolve({ getVoiceController: () => controller }),
}));

import {
  getVoiceToolbarPresentation,
  getVoiceTurnAnnouncement,
  VOICE_LONG_MESSAGE_TEXT,
  type ScionVoiceMicButton,
} from './voice-mic-button.js';
import './voice-mic-button.js';
import {
  publishVoiceChromeSnapshot,
  resetVoiceEventsStateForTests,
  setVoicePreferences,
  type VoiceChromeSnapshot,
} from '../../client/voice-events.js';

const snap = (over: Partial<VoiceChromeSnapshot> = {}): VoiceChromeSnapshot => ({
  micState: 'on_device',
  connectionState: 'connected',
  localListening: false,
  pendingReplyCount: 0,
  playbackActive: false,
  errorMessage: null,
  turnPhase: 'listening',
  pendingTurns: 0,
  micOffReason: null,
  longMessageWarning: false,
  ...over,
});

const off = (over: Partial<VoiceChromeSnapshot> = {}) =>
  snap({ micState: 'mic_off', turnPhase: 'idle', ...over });

describe('hands-free presentation', () => {
  it('shows waiting vs speech on the dot only, with no changing toolbar text', () => {
    const pres = (s: VoiceChromeSnapshot) =>
      getVoiceToolbarPresentation(s, undefined, 'toggle_talk');
    const waiting = pres(snap());
    expect(waiting.dotState).toBe('waiting');
    expect(waiting.ariaLabel).toContain('listening for speech');
    const hearing = pres(snap({ micState: 'sending', turnPhase: 'hearing' }));
    expect(hearing.dotState).toBe('capturing');
    expect(hearing.ariaLabel).toContain('hearing speech');
    expect(pres(snap({ micState: 'sending', turnPhase: 'finalizing' })).dotState).toBe('capturing');
    // End of utterance with a reply pending returns to waiting.
    const pending = pres(snap({ pendingTurns: 1 }));
    expect(pending.dotState).toBe('waiting');
    for (const p of [waiting, hearing, pending]) expect(p.turnLabel).toBe('');
  });

  it('keeps connection and off dot states', () => {
    const pres = (s: VoiceChromeSnapshot) =>
      getVoiceToolbarPresentation(s, undefined, 'toggle_talk');
    expect(pres(off({ connectionState: 'connected' })).dotState).toBe('connected');
    expect(pres(off({ connectionState: 'disconnected' })).dotState).toBe('disconnected');
  });

  it('shows no hands-free status in manual toggle or push-to-talk use', () => {
    for (const mode of ['toggle_talk', 'push_to_talk'] as const) {
      const p = getVoiceToolbarPresentation(
        snap({ micState: 'sending', turnPhase: 'idle' }),
        undefined,
        mode
      );
      expect(p.handsFree).toBe(false);
      expect(p.turnLabel).toBe('');
      expect(p.ariaLabel).not.toContain('Hands-free');
    }
    expect(
      getVoiceToolbarPresentation(
        snap({ micState: 'sending', turnPhase: 'idle' }),
        undefined,
        'toggle_talk'
      ).ariaLabel
    ).toContain('Click or press Space to stop');
  });

  it('shows why the mic stopped on its own', () => {
    const p = getVoiceToolbarPresentation(
      off({ micOffReason: 'Microphone stopped because the tab was hidden.' }),
      undefined,
      'toggle_talk'
    );
    expect(p.turnLabel).toBe('Microphone stopped because the tab was hidden.');
    expect(p.handsFree).toBe(false);
    expect(p.iconName).toBe('mic-mute');
  });

  it('shows no text for processing after the mic is turned off', () => {
    expect(
      getVoiceToolbarPresentation(off({ pendingTurns: 2 }), undefined, 'toggle_talk').turnLabel
    ).toBe('');
  });

  it('states the finish-and-stop action in the accessible label', () => {
    const p = getVoiceToolbarPresentation(snap(), undefined, 'toggle_talk');
    expect(p.ariaLabel).toContain('finish and stop');
    expect(p.capturing).toBe(true);
  });

  it('warns about a long message only while hands-free listening', () => {
    expect(
      getVoiceToolbarPresentation(
        snap({ micState: 'sending', turnPhase: 'hearing', longMessageWarning: true }),
        undefined,
        'toggle_talk'
      ).longMessageText
    ).toBe(VOICE_LONG_MESSAGE_TEXT);
    expect(
      getVoiceToolbarPresentation(off({ longMessageWarning: true }), undefined, 'toggle_talk')
        .longMessageText
    ).toBe('');
  });
});

describe('turn announcements', () => {
  it('announces listening start, processing, completion, warning and stop with reason', () => {
    expect(getVoiceTurnAnnouncement(off(), snap())).toMatch(/^Listening/);
    expect(getVoiceTurnAnnouncement(snap(), snap({ pendingTurns: 1 }))).toBe(
      'Processing your request'
    );
    expect(getVoiceTurnAnnouncement(snap({ pendingTurns: 1 }), snap())).toBe('Finished processing');
    expect(
      getVoiceTurnAnnouncement(
        snap({ micState: 'sending', turnPhase: 'hearing' }),
        snap({ micState: 'sending', turnPhase: 'hearing', longMessageWarning: true })
      )
    ).toBe(VOICE_LONG_MESSAGE_TEXT);
    expect(
      getVoiceTurnAnnouncement(snap(), off({ micOffReason: 'Stopped: the message was too long.' }))
    ).toBe('Stopped: the message was too long.');
    expect(getVoiceTurnAnnouncement(snap(), off())).toBe('Microphone off');
  });

  it('stays quiet for utterance boundaries and for non-hands-free use', () => {
    const hearing = snap({ micState: 'sending', turnPhase: 'hearing' });
    expect(getVoiceTurnAnnouncement(snap(), hearing)).toBe('');
    expect(getVoiceTurnAnnouncement(hearing, snap())).toBe('');
    const manualOn = snap({ micState: 'sending', turnPhase: 'idle' });
    expect(getVoiceTurnAnnouncement(off(), manualOn)).toBe('');
    expect(getVoiceTurnAnnouncement(manualOn, off())).toBe('');
  });
});

describe('<scion-voice-mic-button> hands-free controls', () => {
  const mounted: ScionVoiceMicButton[] = [];
  afterEach(() => {
    while (mounted.length) mounted.pop()!.remove();
    resetVoiceEventsStateForTests();
    vi.clearAllMocks();
  });

  async function mount() {
    setVoicePreferences({ mode: 'toggle_talk' });
    const el = document.createElement('scion-voice-mic-button') as ScionVoiceMicButton;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;
    return el;
  }
  const q = (el: ScionVoiceMicButton, sel: string) =>
    el.shadowRoot!.querySelector<HTMLElement>(sel);

  it('renders only the single mic control while hands-free (no Finish, Cancel or Stop buttons)', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(snap());
    await el.updateComplete;
    const buttons = el.shadowRoot!.querySelectorAll('button');
    expect(buttons).toHaveLength(1);
    expect(buttons[0].classList.contains('voice-mic-btn')).toBe(true);
    expect(q(el, '[data-voice-finish]')).toBeNull();
    expect(q(el, '[data-voice-cancel]')).toBeNull();
    expect(q(el, '[data-voice-turn-label]')).toBeNull();
    expect(q(el, '.voice-status-dot')?.getAttribute('data-dot-state')).toBe('waiting');
    expect(buttons[0].getAttribute('aria-label')).toContain('Escape');
    expect(buttons[0].getAttribute('aria-pressed')).toBe('true');
  });

  it('does not render hands-free status for a manual toggle turn', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(snap({ micState: 'sending', turnPhase: 'idle' }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelectorAll('button')).toHaveLength(1);
    expect(q(el, '[data-voice-turn-label]')).toBeNull();
  });

  it('a mic tap finishes once; Escape discards without a finish', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(snap());
    await el.updateComplete;
    q(el, '.voice-mic-btn')!.click();
    expect(controller.toggleTalk).toHaveBeenCalledTimes(1);
    expect(controller.cancelActiveInput).not.toHaveBeenCalled();
    q(el, '.voice-mic-btn')!.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, composed: true })
    );
    expect(controller.cancelActiveInput).toHaveBeenCalledWith('cancel');
    expect(controller.toggleTalk).toHaveBeenCalledTimes(1);
  });

  it('updates the polite live region on transitions and shows the stop reason on return', async () => {
    const el = await mount();
    const live = () => q(el, '[data-voice-turn-announcement]')!;
    expect(live().getAttribute('aria-live')).toBe('polite');
    publishVoiceChromeSnapshot(snap());
    await el.updateComplete;
    expect(live().textContent).toMatch(/Listening/);
    publishVoiceChromeSnapshot(snap({ pendingTurns: 1 }));
    await el.updateComplete;
    expect(live().textContent).toBe('Processing your request');
    publishVoiceChromeSnapshot(snap({ pendingTurns: 1, longMessageWarning: true }));
    await el.updateComplete;
    expect(q(el, '[data-voice-long-message]')?.textContent).toContain('recording stops at 1:50');
    expect(live().textContent).toBe(VOICE_LONG_MESSAGE_TEXT);
    const reason = 'Microphone turned off after 5 minutes of silence.';
    publishVoiceChromeSnapshot(off({ micOffReason: reason }));
    await el.updateComplete;
    expect(live().textContent).toBe(reason);
    expect(q(el, '[data-voice-turn-label]')?.textContent?.trim()).toBe(reason);
  });

  it('keeps the meter glyph and meter status region while hands-free', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(
      snap({
        inputMeter: {
          status: 'active',
          bucket: 3,
          level: 0.5,
          deviceLabel: 'Desk Mic',
          warmingUp: false,
        },
      })
    );
    await el.updateComplete;
    expect(q(el, '.voice-mic-glyph')).not.toBeNull();
    expect(q(el, '[data-voice-meter-status]')?.textContent).not.toBe('');
    expect(q(el, '.voice-mic-fill')?.getAttribute('height')).toBe('4');
  });
});
