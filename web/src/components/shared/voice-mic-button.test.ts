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

import { afterEach, describe, expect, it } from 'vitest';
import { getVoiceToolbarPresentation, type ScionVoiceMicButton } from './voice-mic-button.js';
import './voice-mic-button.js';
import {
  publishVoiceChromeSnapshot,
  resetVoiceEventsStateForTests,
  type VoiceChromeSnapshot,
} from '../../client/voice-events.js';
import type { VoiceInputMeterView } from '../../client/voice-input-meter.js';

const meter = (over: Partial<VoiceInputMeterView> = {}): VoiceInputMeterView => ({
  status: 'active',
  bucket: 3,
  level: 0.5,
  deviceLabel: 'Desk Mic',
  warmingUp: false,
  ...over,
});

const snap = (over: Partial<VoiceChromeSnapshot> = {}): VoiceChromeSnapshot => ({
  micState: 'sending',
  connectionState: 'connected',
  localListening: false,
  pendingReplyCount: 0,
  playbackActive: false,
  errorMessage: null,
  inputMeter: meter(),
  ...over,
});

describe('toolbar mic glyph as input meter', () => {
  const mounted: ScionVoiceMicButton[] = [];
  afterEach(() => {
    while (mounted.length) mounted.pop()!.remove();
    resetVoiceEventsStateForTests();
  });

  async function mount() {
    const el = document.createElement('scion-voice-mic-button') as ScionVoiceMicButton;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;
    return el;
  }
  const btn = (el: ScionVoiceMicButton) =>
    el.shadowRoot!.querySelector<HTMLButtonElement>('.voice-mic-btn')!;
  const fillHeight = (el: ScionVoiceMicButton) =>
    Number(el.shadowRoot!.querySelector('.voice-mic-fill')!.getAttribute('height'));

  it('fills the capsule in proportion to level, keeping a single button', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ level: 0 }) }));
    await el.updateComplete;
    expect(fillHeight(el)).toBe(0);
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ level: 0.5 }) }));
    await el.updateComplete;
    expect(fillHeight(el)).toBeCloseTo(4, 5);
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ level: 1 }) }));
    await el.updateComplete;
    expect(fillHeight(el)).toBeCloseTo(8, 5);
    expect(el.shadowRoot!.querySelectorAll('.voice-mic-btn')).toHaveLength(1);
    expect(el.shadowRoot!.querySelector('.input-meter')).toBeNull();
    expect(el.shadowRoot!.querySelector('.voice-mic-glyph')?.getAttribute('aria-hidden')).toBe(
      'true'
    );
  });

  it('keeps the capture dot and button semantics at zero level', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ level: 0 }) }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector<HTMLElement>('.voice-status-dot')!.dataset.dotState).toBe(
      'capturing'
    );
    expect(btn(el).getAttribute('aria-pressed')).toBe('true');
    expect(btn(el).tagName).toBe('BUTTON');
  });

  it('exposes status text and device label without level in the accessible text', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(
      snap({ inputMeter: meter({ status: 'exact_zero', level: 0, bucket: 0 }) })
    );
    await el.updateComplete;
    const live = el.shadowRoot!.querySelector('[data-voice-meter-status]')!;
    expect(live.getAttribute('role')).toBe('status');
    expect(live.textContent?.trim()).toBe('No input detected');
    expect(btn(el).getAttribute('aria-label')).toContain('No input detected');
    expect(btn(el).getAttribute('title')).toContain('Desk Mic');
    expect(btn(el).getAttribute('data-input-status')).toBe('exact_zero');

    // A level change alone must not change the announced text.
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ status: 'active', level: 0.3 }) }));
    await el.updateComplete;
    const before = live.textContent;
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ status: 'active', level: 0.9 }) }));
    await el.updateComplete;
    expect(live.textContent).toBe(before);
  });

  it('announces nothing during warm-up but states muted immediately', () => {
    expect(
      getVoiceToolbarPresentation(
        snap({ inputMeter: meter({ status: 'no_frames', warmingUp: true }) })
      ).meterText
    ).toBe('');
    expect(
      getVoiceToolbarPresentation(snap({ inputMeter: meter({ status: 'muted', warmingUp: true }) }))
        .meterText
    ).toBe('Microphone muted');
  });

  it('falls back to the plain icon when not capturing or no meter, and never says silent', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(
      snap({ micState: 'mic_off', inputMeter: meter({ status: 'quiet' }) })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.voice-mic-glyph')).toBeNull();
    expect(el.shadowRoot!.querySelector('sl-icon')).not.toBeNull();
    publishVoiceChromeSnapshot(snap({ inputMeter: null }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.voice-mic-glyph')).toBeNull();
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ status: 'quiet', level: 0.1 }) }));
    await el.updateComplete;
    expect(btn(el).getAttribute('aria-label')?.toLowerCase()).not.toContain('silent');
  });

  it('clears the glyph level and warning as soon as capture stops', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ status: 'exact_zero', level: 0 }) }));
    await el.updateComplete;
    publishVoiceChromeSnapshot(snap({ micState: 'mic_off', inputMeter: null }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.voice-mic-glyph')).toBeNull();
    expect(btn(el).hasAttribute('data-input-status')).toBe(false);
    expect(el.shadowRoot!.querySelector('[data-voice-meter-status]')!.textContent?.trim()).toBe('');
  });

  it('shows no warning styling or outline change during warm-up, and never dashes the outline', async () => {
    const el = await mount();
    publishVoiceChromeSnapshot(
      snap({ inputMeter: meter({ status: 'no_frames', level: 0, warmingUp: true }) })
    );
    await el.updateComplete;
    expect(btn(el).hasAttribute('data-input-status')).toBe(false);
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ status: 'muted', warmingUp: true }) }));
    await el.updateComplete;
    expect(btn(el).getAttribute('data-input-status')).toBe('muted');
    const css = (
      customElements.get('scion-voice-mic-button') as unknown as {
        styles: { cssText: string };
      }
    ).styles.cssText;
    expect(css).not.toContain('dashed');
  });

  it('fill transition matches the meter refresh cadence (no double smoothing)', async () => {
    const { INPUT_FILL_TRANSITION_MS, INPUT_METER_REFRESH_MS } =
      await import('../../client/voice-input-meter.js');
    const css = (
      customElements.get('scion-voice-mic-button') as unknown as { styles: { cssText: string } }
    ).styles.cssText;
    const fill = /\.voice-mic-fill\s*\{[^}]*\}/.exec(css)![0];
    expect(INPUT_FILL_TRANSITION_MS).toBe(INPUT_METER_REFRESH_MS);
    expect(fill).toContain('y 50ms linear');
    expect(fill).toContain('height 50ms linear');
    expect(css).toMatch(/prefers-reduced-motion[\s\S]*\.voice-mic-fill\s*\{\s*transition: none/);
  });

  it('uses a distinct clip-path id per instance', async () => {
    const a = await mount();
    const b = await mount();
    publishVoiceChromeSnapshot(snap({ inputMeter: meter({ level: 0.5 }) }));
    await a.updateComplete;
    await b.updateComplete;
    const idOf = (el: ScionVoiceMicButton) => el.shadowRoot!.querySelector('clipPath')!.id;
    expect(idOf(a)).not.toBe(idOf(b));
    for (const el of [a, b]) {
      expect(el.shadowRoot!.querySelector('.voice-mic-fill')!.getAttribute('clip-path')).toBe(
        `url(#${idOf(el)})`
      );
    }
  });
});
