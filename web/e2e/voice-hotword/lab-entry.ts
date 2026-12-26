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
 * Isolated loopback lab entry module for VM-3C-hotword Playwright verification.
 *
 * Mounts the real <scion-voice-mic-button> + <scion-page-voice> + VoiceController,
 * registers the sherpa-onnx Worker detector ONLY in this loopback lab, and exposes
 * deterministic test hooks on window.__HOTWORD_LAB__ for offline fixture sweeps
 * and UI state screenshots.
 */

import '@shoelace-style/shoelace/dist/themes/light.css';
import '@shoelace-style/shoelace/dist/components/icon/icon.js';
import '@shoelace-style/shoelace/dist/components/button/button.js';
import '@shoelace-style/shoelace/dist/components/badge/badge.js';
import '@shoelace-style/shoelace/dist/components/alert/alert.js';
import '@shoelace-style/shoelace/dist/components/input/input.js';
import '@shoelace-style/shoelace/dist/components/radio/radio.js';
import '@shoelace-style/shoelace/dist/components/radio-group/radio-group.js';
import '@shoelace-style/shoelace/dist/components/details/details.js';
import { setBasePath } from '@shoelace-style/shoelace/dist/utilities/base-path.js';

import { setServerFlags, VOICE_MODE_FLAG } from '../../src/utils/feature-flags.js';
import {
  publishVoiceChromeSnapshot,
  setVoiceCapabilities,
  setVoicePreferences,
} from '../../src/client/voice-events.js';
import { getVoiceController } from '../../src/client/voice-controller.js';
import {
  getLoadedVoiceHotwordEngineModule,
  loadVoiceHotwordEngine,
} from '../../src/client/voice-hotword-loader.js';
import type { HotwordSensitivity } from '../../src/client/voice-hotword-engine.js';
import '../../src/components/shared/voice-mic-button.js';
import '../../src/components/pages/voice.js';

setBasePath('/shoelace');
setServerFlags({ [VOICE_MODE_FLAG]: true });
setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

const controller = getVoiceController();

interface LabApi {
  isHotwordEngineLoaded(): boolean;
  configureSherpaWorker(): Promise<void>;
  setHotwordPreferences(phrases: string[], available?: boolean): void;
  setSensitivity(sensitivity: HotwordSensitivity): void;
  runWasmFixture(
    fixtureId: string,
    sensitivity: HotwordSensitivity
  ): Promise<{
    id: string;
    sensitivity: HotwordSensitivity;
    triggered: boolean;
    triggerSample16k: number | null;
    totalSamples16k: number;
  }>;
  getState(): ReturnType<typeof controller.getState>;
  arm(): Promise<void>;
  disarm(): void;
  simulateStateForScreenshot(
    state: 'disarmed' | 'waiting' | 'listening' | 'stopped' | 'unavailable'
  ): void;
}

const labApi: LabApi = {
  isHotwordEngineLoaded: () => getLoadedVoiceHotwordEngineModule() !== null,

  async configureSherpaWorker(): Promise<void> {
    const mod = await loadVoiceHotwordEngine();
    controller.setHotwordDetectorFactory(
      () => new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' })
    );
  },

  setHotwordPreferences(phrases: string[], available = true): void {
    setVoiceCapabilities({ hotwordAvailable: available, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: phrases });
  },

  setSensitivity(sensitivity: HotwordSensitivity): void {
    controller.setHotwordSensitivity(sensitivity);
  },

  async runWasmFixture(fixtureId: string, sensitivity: HotwordSensitivity) {
    const mod = await loadVoiceHotwordEngine();
    const detector = new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' });
    try {
      await detector.init({ phrase: 'Hey Scion', sensitivity });
      const res = await fetch(`/hotword-fixtures/${fixtureId}.pcm`);
      if (!res.ok) throw new Error(`Fixture ${fixtureId} not found (${res.status})`);
      const pcm16 = new Int16Array(await res.arrayBuffer());
      const padded = new Float32Array(pcm16.length + 16000);
      for (let i = 0; i < pcm16.length; i++) {
        padded[4000 + i] = pcm16[i] / 32768;
      }
      let triggerSample16k: number | null = null;
      for (let off = 0; off < padded.length; off += 320) {
        const frame = padded.subarray(off, Math.min(off + 320, padded.length));
        const hit = await detector.process(frame);
        if (hit) {
          triggerSample16k = hit.sampleIndex ?? off + frame.length;
          break;
        }
      }
      return {
        id: fixtureId,
        sensitivity,
        triggered: triggerSample16k !== null,
        triggerSample16k,
        totalSamples16k: pcm16.length,
      };
    } finally {
      detector.dispose();
    }
  },

  getState: () => controller.getState(),
  arm: () => controller.armHotword(),
  disarm: () => controller.disarmHotword('stop'),

  simulateStateForScreenshot(state) {
    const page = document.getElementById('voice-page') as unknown as {
      voiceState: Record<string, unknown>;
      requestUpdate(): void;
    };
    if (!page) return;
    if (state === 'unavailable') {
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: ['Computer'] });
      page.voiceState = {
        ...controller.getState(),
        hotwordState: 'unavailable',
        hotwordArmed: false,
        localListening: false,
        micState: 'mic_off',
      };
      publishVoiceChromeSnapshot({
        micState: 'mic_off',
        connectionState: 'connected',
        localListening: false,
        pendingReplyCount: 0,
        playbackActive: false,
        errorMessage: null,
      });
    } else {
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });
      const micState =
        state === 'listening' ? 'sending' : state === 'waiting' ? 'on_device' : 'mic_off';
      const localListening = state === 'waiting';
      page.voiceState = {
        ...controller.getState(),
        connectionState: 'connected',
        hotwordState: state,
        hotwordArmed: state === 'waiting' || state === 'listening',
        localListening,
        micState,
      };
      publishVoiceChromeSnapshot({
        micState,
        connectionState: 'connected',
        localListening,
        pendingReplyCount: 0,
        playbackActive: false,
        errorMessage: null,
      });
    }
    page.requestUpdate();
  },
};

(window as unknown as { __HOTWORD_LAB__: LabApi }).__HOTWORD_LAB__ = labApi;
