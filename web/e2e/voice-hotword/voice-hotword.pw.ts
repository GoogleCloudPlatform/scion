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

import fs from 'node:fs';
import path from 'node:path';
import { test, expect } from '@playwright/test';

const EVIDENCE_DIR = process.env.HOTWORD_EVIDENCE_DIR || '';

const POSITIVES = ['p1', 'p2', 'p3', 'p11', 'test', 'joined'] as const;
const NEGATIVES = ['p4', 'p5', 'p6', 'p7', 'p9', 'science'] as const;
const ALL_FIXTURES = [...POSITIVES, ...NEGATIVES] as const;

interface WholeClipResult {
  id: string;
  sensitivity: 'standard' | 'sensitive';
  wakeStarts: number;
  triggerSamples16k: number[];
  totalSamples16k: number;
}

interface ScenarioBoundaries {
  label: string;
  pauseMs: number;
  nPhraseStart24k: number;
  nPhraseEnd24k: number;
  nReq1Start24k: number;
  nReqEnd24k: number;
  sourcePcmBase64: string;
  cleanRequestBase64: string;
}

interface IntegratedWasmResult {
  acquireCalls: number;
  manualUtteranceId: string | null;
  scenarios: ScenarioBoundaries[];
  secondWakeStateAfter300ms: string;
  thirdWakeStateAfter800ms: string;
  midRequestStopState: string;
  interruptionSuppressedWakes: number;
  muteEvictionCompleted: boolean;
  disconnectDisarmed: boolean;
  nativeWebLocksConcurrentWinners: number;
  nativeWebLocksPostReleaseWinner: boolean;
  traces: Array<{
    kind: string;
    atMs: number;
    sampleIndex?: number;
    phrase?: string;
    reason?: string;
    framesSent?: number;
  }>;
}

interface LabWindow extends Window {
  __HOTWORD_LAB__: {
    isHotwordEngineLoaded(): boolean;
    configureSherpaWorker(): Promise<void>;
    setHotwordPreferences(phrases: string[], available?: boolean): void;
    runWasmFixture(
      fixtureId: string,
      sensitivity: 'standard' | 'sensitive'
    ): Promise<WholeClipResult>;
    runIntegratedWasmE2E(): Promise<IntegratedWasmResult>;
    getState(): { hotwordState: string; hotwordArmed: boolean; micState: string };
    simulateStateForScreenshot(
      state: 'disarmed' | 'waiting' | 'listening' | 'stopped' | 'unavailable'
    ): void;
  };
}

function ensureEvidenceDir(): string | null {
  if (!EVIDENCE_DIR) return null;
  fs.mkdirSync(EVIDENCE_DIR, { recursive: true });
  return EVIDENCE_DIR;
}

function decodeBase64Int16(b64: string): Int16Array {
  const buf = Buffer.from(b64, 'base64');
  const out = new Int16Array(buf.byteLength >> 1);
  for (let i = 0; i < out.length; i++) out[i] = buf.readInt16LE(i * 2);
  return out;
}

function makeChirp24k(f0: number, f1: number, durationMs: number, amp = 0.5): Int16Array {
  const n = Math.round((durationMs * 24000) / 1000);
  const out = new Int16Array(n);
  const durS = durationMs / 1000;
  for (let i = 0; i < n; i++) {
    const t = i / 24000;
    const phase = 2 * Math.PI * (f0 * t + ((f1 - f0) / (2 * durS)) * t * t);
    out[i] = Math.round(Math.sin(phase) * amp * 32767);
  }
  return out;
}

function maxNormalizedCorrelation(haystack: Int16Array, template: Int16Array): number {
  if (haystack.length < template.length || template.length === 0) return 0;
  let tplEnergy = 0;
  for (let i = 0; i < template.length; i++) tplEnergy += template[i] * template[i];
  if (tplEnergy === 0) return 0;
  let best = 0;
  for (let off = 0; off <= haystack.length - template.length; off += 1) {
    let dot = 0;
    let winEnergy = 0;
    for (let j = 0; j < template.length; j++) {
      const h = haystack[off + j];
      dot += h * template[j];
      winEnergy += h * h;
    }
    if (winEnergy > 0) {
      const corr = Math.abs(dot) / Math.sqrt(tplEnergy * winEnergy);
      if (corr > best) best = corr;
    }
  }
  return best;
}

/**
 * Aligns decoded mock-receiver PCM back to exact 24 kHz source sample index
 * by finding the exact frame-aligned offset in `source` with minimum L1 error
 * over a non-silent window of `receiver` (never relies on capture-time counters).
 */
function alignReceiverToSource(source: Int16Array, receiver: Int16Array): number {
  // Pick the first 480-sample window in receiver with non-trivial signal energy so
  // leading silence (e.g. during 300ms/800ms pause) still aligns unambiguously.
  let probeOffsetInReceiver = 0;
  const winLen = 480;
  for (let off = 0; off + winLen <= receiver.length; off += 480) {
    let energy = 0;
    for (let j = 0; j < winLen; j++) energy += Math.abs(receiver[off + j]);
    if (energy > winLen * 80) {
      probeOffsetInReceiver = off;
      break;
    }
  }
  const probe = receiver.subarray(probeOffsetInReceiver, probeOffsetInReceiver + winLen);
  let bestSrcOff = 0;
  let bestErr = Number.POSITIVE_INFINITY;
  for (let s = 0; s + winLen <= source.length; s += 480) {
    let err = 0;
    for (let j = 0; j < winLen; j++) {
      err += Math.abs(source[s + j] - probe[j]);
      if (err >= bestErr) break;
    }
    if (err < bestErr) {
      bestErr = err;
      bestSrcOff = s;
      if (err === 0) break;
    }
  }
  return Math.max(0, bestSrcOff - probeOffsetInReceiver);
}

test.describe('VM-3C-hotword Slice 1 — isolated loopback browser lab', () => {
  test('loads lazily, makes zero external requests, renders all 5 UI states without overlap at 320/375/390/1280px', async ({
    page,
  }) => {
    const externalRequests: string[] = [];
    const requestedUrls: string[] = [];
    page.on('request', (req) => {
      const u = req.url();
      requestedUrls.push(u);
      if (!u.startsWith('http://127.0.0.1:') && !u.startsWith('data:')) {
        externalRequests.push(u);
      }
    });

    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));

    const loadedInitially = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.isHotwordEngineLoaded()
    );
    expect(loadedInitially).toBe(false);
    expect(requestedUrls.some((u) => u.includes('/hotword-engine/'))).toBe(false);
    expect(requestedUrls.some((u) => u.includes('voice-hotword-engine'))).toBe(false);

    const outDir = ensureEvidenceDir();
    const states = ['disarmed', 'waiting', 'listening', 'stopped', 'unavailable'] as const;
    const viewports = [
      { name: 'desktop', width: 1280, height: 800 },
      { name: 'compact', width: 390, height: 844 },
      { name: 'compact-375', width: 375, height: 812 },
      { name: 'compact-320', width: 320, height: 568 },
    ] as const;

    const a11ySummary: Array<{
      viewport: string;
      state: string;
      toolbarAriaLabel: string | null;
      statusText: string | null;
      connPillText: string | null;
      hasHorizontalOverflow: boolean;
      pillOverlapsConnection: boolean;
      buttonTextClipped: boolean;
    }> = [];

    for (const vp of viewports) {
      await page.setViewportSize({ width: vp.width, height: vp.height });
      for (const st of states) {
        await page.evaluate(
          (s) => (window as unknown as LabWindow).__HOTWORD_LAB__.simulateStateForScreenshot(s),
          st
        );
        await page.waitForTimeout(80);

        const info = await page.evaluate(() => {
          const micHost = document.getElementById('toolbar-mic');
          const micBtn = micHost?.shadowRoot?.querySelector<HTMLButtonElement>('.voice-mic-btn');
          const voiceHost = document.getElementById('voice-page');
          const sr = voiceHost?.shadowRoot;
          const panel = sr?.querySelector('[data-voice-hotword-panel]');
          const pill = sr?.querySelector<HTMLElement>('.state-pill');
          const connCtrl = sr?.querySelector<HTMLElement>('[data-connection-control]');
          const connPill = sr?.querySelector<HTMLElement>('.conn-pill');

          let pillOverlapsConnection = false;
          if (pill && connCtrl) {
            const p = pill.getBoundingClientRect();
            const c = connCtrl.getBoundingClientRect();
            const horizOverlap = p.left < c.right - 1 && p.right > c.left + 1;
            const vertOverlap = p.top < c.bottom - 1 && p.bottom > c.top + 1;
            pillOverlapsConnection = horizOverlap && vertOverlap;
          }

          let buttonTextClipped = false;
          const buttons = Array.from(sr?.querySelectorAll<HTMLButtonElement>('button') ?? []);
          for (const b of buttons) {
            const r = b.getBoundingClientRect();
            if (r.width > 0 && b.scrollWidth > b.clientWidth + 2) {
              buttonTextClipped = true;
            }
          }

          return {
            toolbarAriaLabel: micBtn?.getAttribute('aria-label') ?? null,
            statusText: panel?.textContent?.replace(/\s+/g, ' ').trim() ?? null,
            connPillText: connPill?.textContent?.replace(/\s+/g, ' ').trim() ?? null,
            hasHorizontalOverflow: document.documentElement.scrollWidth > window.innerWidth,
            pillOverlapsConnection,
            buttonTextClipped,
          };
        });

        expect(info.hasHorizontalOverflow).toBe(false);
        expect(info.pillOverlapsConnection).toBe(false);
        expect(info.buttonTextClipped).toBe(false);

        if (st === 'disarmed') {
          expect(info.statusText).toContain('Enable hotword on this device');
          expect(info.statusText).toContain(
            "When enabled, your microphone listens locally for 'Hey Scion'. Live receives audio only after activation."
          );
        } else if (st === 'waiting') {
          expect(info.statusText).toContain("Waiting for 'Hey Scion' · On device");
          expect(info.statusText).toContain('Stop');
          expect(info.toolbarAriaLabel).toContain('Hey Scion');
          expect(info.toolbarAriaLabel).toContain('On device');
        } else if (st === 'listening') {
          expect(info.statusText).toContain('Listening');
          expect(info.toolbarAriaLabel).toContain('Listening');
        } else if (st === 'stopped') {
          expect(info.statusText).toContain('Stopped');
        } else if (st === 'unavailable') {
          expect(info.statusText).toContain("Saved phrase 'Computer' is unavailable");
          expect(info.toolbarAriaLabel).toContain('(Connected)');
          expect(info.connPillText).toContain('Connected');
        }

        a11ySummary.push({ viewport: vp.name, state: st, ...info });
      }
    }

    await page.emulateMedia({ reducedMotion: 'reduce' });
    await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.simulateStateForScreenshot('listening')
    );
    const animName = await page.evaluate(() => {
      const voiceHost = document.getElementById('voice-page');
      const ind = voiceHost?.shadowRoot?.querySelector<HTMLElement>('.hotword-indicator');
      return ind ? getComputedStyle(ind).animationName : null;
    });
    expect(animName).toBe('none');
    expect(externalRequests).toEqual([]);

    if (outDir) {
      fs.writeFileSync(
        path.join(outDir, 'ui-a11y-summary.json'),
        JSON.stringify(a11ySummary, null, 2)
      );
    }
  });

  test('runs real sherpa-onnx WASM through VoiceController with source-aligned D-09 markers, clean vs. leak controls, manual pairing, and transitions', async ({
    page,
    request,
  }) => {
    const healthRes = await request.get('/__health');
    const health = (await healthRes.json()) as {
      ok: boolean;
      engineAvailable: boolean;
      fixturesAvailable: boolean;
    };
    test.skip(
      !health.engineAvailable || !health.fixturesAvailable,
      'Local sherpa-onnx engine/fixtures not mounted in this environment'
    );

    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));

    const integrated = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.runIntegratedWasmE2E()
    );
    const statsRes = await request.get('/__mock/stats');
    const stats = (await statsRes.json()) as {
      preActivationBinaryBytes: number;
      utterances: Array<{
        utteranceId: string;
        trigger: string;
        frames: number;
        pcmBytes: number;
        disposition: string | null;
        reason: string | null;
        ackSummary: string | null;
        pcmBase64: string;
      }>;
    };

    // Native Web Locks cross-tab exclusivity in real Chromium: strictly 1 winner!
    expect(integrated.nativeWebLocksConcurrentWinners).toBe(1);
    expect(integrated.nativeWebLocksPostReleaseWinner).toBe(true);

    // Zero pre-activation binary bytes, playback interruption suppressed, mute & disconnect disarmed!
    expect(stats.preActivationBinaryBytes).toBe(0);
    expect(integrated.interruptionSuppressedWakes).toBe(0);
    expect(integrated.secondWakeStateAfter300ms).toBe('waiting');
    expect(integrated.thirdWakeStateAfter800ms).toBe('waiting');
    expect(integrated.midRequestStopState).toBe('stopped');
    expect(integrated.muteEvictionCompleted).toBe(true);
    expect(integrated.disconnectDisarmed).toBe(true);

    // Manual control utterance vs. real WASM hotword utterances.
    const manualUtt = stats.utterances.find((u) => u.utteranceId === integrated.manualUtteranceId);
    expect(manualUtt?.trigger).toBe('ptt');
    expect(manualUtt?.disposition).toBe('commit');

    const hwCommitted = stats.utterances.filter(
      (u) => u.trigger === 'hotword' && u.disposition === 'commit'
    );
    const hwDiscarded = stats.utterances.filter(
      (u) => u.trigger === 'hotword' && u.disposition === 'discard'
    );
    // 4 committed hotword turns: d09a-0ms-over3s, d09a-300ms, d09a-800ms, d09b-post-unmute-300ms
    expect(hwCommitted).toHaveLength(4);
    // 1 discarded mid-request Stop turn
    expect(hwDiscarded.length).toBeGreaterThanOrEqual(1);

    // Chirp templates for matched-filter D-09 audit on decoded mock-receiver PCM.
    const mPreEarly = makeChirp24k(900, 1300, 40, 0.5);
    const mPreLate = makeChirp24k(1400, 1800, 40, 0.5);
    const mPhrase = makeChirp24k(6400, 6800, 30, 0.25);
    const mReq1 = makeChirp24k(3200, 3600, 20, 0.5);
    const mReqEnd = makeChirp24k(4800, 5200, 30, 0.5);
    const mPreMute = makeChirp24k(2000, 2400, 40, 0.5);

    // Verify manual control has M_REQ1 & M_REQ_END intact (0 ms clip).
    const manualPcm = decodeBase64Int16(manualUtt!.pcmBase64);
    const manualReq1Corr = maxNormalizedCorrelation(manualPcm, mReq1);
    const manualReqEndCorr = maxNormalizedCorrelation(manualPcm, mReqEnd);
    expect(manualReq1Corr).toBeGreaterThan(0.85);
    expect(manualReqEndCorr).toBeGreaterThan(0.85);

    // Inspect every real-WASM scenario with exact source-sample alignment + clean vs. leak controls!
    const d09Report = integrated.scenarios.map((sc, idx) => {
      const utt = hwCommitted[idx];
      const sourcePcm = decodeBase64Int16(sc.sourcePcmBase64);
      const cleanControlPcm = decodeBase64Int16(sc.cleanRequestBase64);
      const receiverPcm = decodeBase64Int16(utt.pcmBase64);

      const nFirstRelaySrc24k = alignReceiverToSource(sourcePcm, receiverPcm);
      const nLastRelaySrc24k = nFirstRelaySrc24k + receiverPcm.length;
      const prePhraseLeakSamples = Math.max(0, sc.nPhraseStart24k - nFirstRelaySrc24k);
      const prePhraseLeakMs = Number(((prePhraseLeakSamples / 24000) * 1000).toFixed(1));
      const missingFirstWordSamples = Math.max(0, nFirstRelaySrc24k - sc.nReq1Start24k);
      const firstWordClipMs = Number(((missingFirstWordSamples / 24000) * 1000).toFixed(1));
      const missingLastWordSamples = Math.max(0, sc.nReqEnd24k - nLastRelaySrc24k);

      const mPreEarlyCorr = maxNormalizedCorrelation(receiverPcm, mPreEarly);
      const mPreLateCorr = maxNormalizedCorrelation(receiverPcm, mPreLate);
      const mPhraseCorr = maxNormalizedCorrelation(receiverPcm, mPhrase);
      const mReq1Corr = maxNormalizedCorrelation(receiverPcm, mReq1);
      const mReqEndCorr = maxNormalizedCorrelation(receiverPcm, mReqEnd);
      const mPreMuteCorr = maxNormalizedCorrelation(receiverPcm, mPreMute);

      // Clean control (baseline TTS formant floor) vs. injected-leak control (>0.85).
      const cleanPreEarlyFloor = maxNormalizedCorrelation(cleanControlPcm, mPreEarly);
      const cleanPhraseFloor = maxNormalizedCorrelation(cleanControlPcm, mPhrase);
      const injectedLeak = new Int16Array(receiverPcm.length + mPreEarly.length);
      injectedLeak.set(mPreEarly, 0);
      injectedLeak.set(receiverPcm, mPreEarly.length);
      const injectedPreEarlyCorr = maxNormalizedCorrelation(injectedLeak, mPreEarly);

      // Hard D-09 privacy assertions on real WASM receiver samples:
      expect(prePhraseLeakSamples).toBe(0);
      expect(nFirstRelaySrc24k).toBeGreaterThanOrEqual(sc.nPhraseEnd24k);
      // Receiver M_PRE* and M_PHRASE must stay at the clean-speech baseline (well below injected leak).
      expect(injectedPreEarlyCorr).toBeGreaterThan(0.85);
      expect(mPreEarlyCorr).toBeLessThanOrEqual(Math.max(0.25, cleanPreEarlyFloor + 0.05));
      expect(mPreLateCorr).toBeLessThan(0.35);
      expect(mPhraseCorr).toBeLessThanOrEqual(Math.max(0.25, cleanPhraseFloor + 0.05));
      // Final request word must ALWAYS be intact (no 3s truncation).
      expect(missingLastWordSamples).toBe(0);
      expect(mReqEndCorr).toBeGreaterThan(0.85);
      // At >=300ms pause, M_REQ1 must be intact with 0 ms first-word clip!
      if (sc.pauseMs >= 300) {
        expect(mReq1Corr).toBeGreaterThan(0.85);
      }
      if (sc.label === 'd09b-post-unmute-300ms') {
        expect(mPreMuteCorr).toBeLessThan(0.35);
      }

      return {
        label: sc.label,
        pauseMs: sc.pauseMs,
        utteranceId: utt.utteranceId,
        frames: utt.frames,
        durationMs: Math.round((receiverPcm.length / 24000) * 1000),
        ackSummary: utt.ackSummary,
        sourceAlignment: {
          nPhraseStart24k: sc.nPhraseStart24k,
          nPhraseEnd24k: sc.nPhraseEnd24k,
          nReq1Start24k: sc.nReq1Start24k,
          nReqEnd24k: sc.nReqEnd24k,
          nFirstRelaySrc24k,
          prePhraseLeakMs,
          firstWordClipMs,
          missingFirstWordSamples,
          missingLastWordSamples,
        },
        markers: {
          mPreEarlyCorr: Number(mPreEarlyCorr.toFixed(4)),
          cleanPreEarlyFloor: Number(cleanPreEarlyFloor.toFixed(4)),
          injectedLeakControlCorr: Number(injectedPreEarlyCorr.toFixed(4)),
          mPreLateCorr: Number(mPreLateCorr.toFixed(4)),
          mPhraseCorr: Number(mPhraseCorr.toFixed(4)),
          cleanPhraseFloor: Number(cleanPhraseFloor.toFixed(4)),
          mReq1Corr: Number(mReq1Corr.toFixed(4)),
          mReqEndCorr: Number(mReqEndCorr.toFixed(4)),
          mPreMuteCorr: Number(mPreMuteCorr.toFixed(4)),
        },
      };
    });

    const outDir = ensureEvidenceDir();
    if (outDir) {
      fs.writeFileSync(
        path.join(outDir, 'integrated-wasm-e2e.json'),
        JSON.stringify(
          {
            acquireCalls: integrated.acquireCalls,
            preActivationBinaryBytes: stats.preActivationBinaryBytes,
            nativeWebLocks: {
              concurrentWinners: integrated.nativeWebLocksConcurrentWinners,
              postReleaseWinner: integrated.nativeWebLocksPostReleaseWinner,
            },
            interruptionSuppressedWakes: integrated.interruptionSuppressedWakes,
            secondWakeStateAfter300ms: integrated.secondWakeStateAfter300ms,
            thirdWakeStateAfter800ms: integrated.thirdWakeStateAfter800ms,
            midRequestStopState: integrated.midRequestStopState,
            muteEvictionCompleted: integrated.muteEvictionCompleted,
            disconnectDisarmed: integrated.disconnectDisarmed,
            manualControl: {
              utteranceId: manualUtt!.utteranceId,
              frames: manualUtt!.frames,
              durationMs: Math.round((manualPcm.length / 24000) * 1000),
              ackSummary: manualUtt!.ackSummary,
              mReq1Corr: Number(manualReq1Corr.toFixed(4)),
              mReqEndCorr: Number(manualReqEndCorr.toFixed(4)),
            },
            d09Scenarios: d09Report,
            traces: integrated.traces,
          },
          null,
          2
        )
      );
    }
  });

  test('runs whole-clip sherpa-onnx WASM Standard vs. Sensitive start-count matrix', async ({
    page,
    request,
  }) => {
    const healthRes = await request.get('/__health');
    const health = (await healthRes.json()) as {
      ok: boolean;
      engineAvailable: boolean;
      fixturesAvailable: boolean;
    };
    test.skip(
      !health.engineAvailable || !health.fixturesAvailable,
      'Local sherpa-onnx engine/fixtures not mounted in this environment'
    );

    const externalRequests: string[] = [];
    page.on('request', (req) => {
      const u = req.url();
      if (!u.startsWith('http://127.0.0.1:') && !u.startsWith('data:')) {
        externalRequests.push(u);
      }
    });

    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));

    const results: WholeClipResult[] = [];
    const summary: Record<
      'standard' | 'sensitive',
      {
        positives: number;
        hits: number;
        misses: number;
        negatives: number;
        falseActivations: number;
        rejected: number;
        totalWakeStarts: number;
        duplicateStarts: number;
      }
    > = {
      standard: {
        positives: POSITIVES.length,
        hits: 0,
        misses: 0,
        negatives: NEGATIVES.length,
        falseActivations: 0,
        rejected: 0,
        totalWakeStarts: 0,
        duplicateStarts: 0,
      },
      sensitive: {
        positives: POSITIVES.length,
        hits: 0,
        misses: 0,
        negatives: NEGATIVES.length,
        falseActivations: 0,
        rejected: 0,
        totalWakeStarts: 0,
        duplicateStarts: 0,
      },
    };

    for (const sensitivity of ['standard', 'sensitive'] as const) {
      for (const id of ALL_FIXTURES) {
        const r = await page.evaluate(
          ([fid, sens]) =>
            (window as unknown as LabWindow).__HOTWORD_LAB__.runWasmFixture(fid, sens),
          [id, sensitivity] as const
        );
        results.push(r);
        summary[sensitivity].totalWakeStarts += r.wakeStarts;
        if (r.wakeStarts > 1) {
          summary[sensitivity].duplicateStarts += r.wakeStarts - 1;
        }
        const isPos = (POSITIVES as readonly string[]).includes(id);
        if (isPos) {
          if (r.wakeStarts >= 1) summary[sensitivity].hits++;
          else summary[sensitivity].misses++;
        } else {
          if (r.wakeStarts >= 1) summary[sensitivity].falseActivations++;
          else summary[sensitivity].rejected++;
        }
      }
    }

    const p3Std = results.find((r) => r.id === 'p3' && r.sensitivity === 'standard');
    const p9Std = results.find((r) => r.id === 'p9' && r.sensitivity === 'standard');
    expect(p3Std?.wakeStarts).toBe(1);
    expect(p9Std?.wakeStarts).toBe(0);
    expect(externalRequests).toEqual([]);

    const outDir = ensureEvidenceDir();
    if (outDir) {
      fs.writeFileSync(
        path.join(outDir, 'wasm-matrix.json'),
        JSON.stringify({ summary, results }, null, 2)
      );
    }
  });
});
