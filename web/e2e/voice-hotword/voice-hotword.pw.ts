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

interface IntegratedWasmResult {
  acquireCalls: number;
  traces: Array<{
    kind: string;
    atMs: number;
    sampleIndex?: number;
    phrase?: string;
    reason?: string;
    framesSent?: number;
  }>;
  secondWakeStateAfterTurn2: string;
  midRequestStopState: string;
  interruptionSuppressedWakes: number;
  mPreChirpDurationMs: number;
  mReqEndChirpDurationMs: number;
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

    // Lazy loading proof: hotword engine & WASM assets are NOT loaded on initial page load.
    const loadedInitially = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.isHotwordEngineLoaded()
    );
    expect(loadedInitially).toBe(false);
    expect(requestedUrls.some((u) => u.includes('/hotword-engine/'))).toBe(false);
    expect(requestedUrls.some((u) => u.includes('voice-hotword-engine'))).toBe(false);

    const outDir = ensureEvidenceDir();
    const states = ['disarmed', 'waiting', 'listening', 'stopped', 'unavailable'] as const;
    const viewports = [
      { name: 'desktop', width: 1280, height: 800, saveScreenshots: true },
      { name: 'compact', width: 390, height: 844, saveScreenshots: true },
      { name: 'compact-375', width: 375, height: 812, saveScreenshots: false },
      { name: 'compact-320', width: 320, height: 568, saveScreenshots: false },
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
          expect(info.statusText).toContain(
            "When enabled, your microphone listens locally for 'Hey Scion'."
          );
        } else if (st === 'unavailable') {
          expect(info.statusText).toContain("Saved phrase 'Computer' is unavailable");
          expect(info.statusText).toContain('Use manual activation');
          // Connection state must agree between toolbar ARIA and Live page!
          expect(info.toolbarAriaLabel).toContain('(Connected)');
          expect(info.connPillText).toContain('Connected');
        }

        a11ySummary.push({ viewport: vp.name, state: st, ...info });

        if (outDir && vp.saveScreenshots) {
          await page.screenshot({
            path: path.join(outDir, `hotword-${vp.name}-${st}.png`),
            fullPage: false,
          });
        }
      }
    }

    // Verify prefers-reduced-motion: reduce keeps listening indicator steady red (no animation).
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

  test('runs real sherpa-onnx WASM through VoiceController to decoded mock receiver (D-09, >3s, 2nd wake, stop, interruption)', async ({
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

    // Single mic stream across all wakes, zero pre-activation binary bytes!
    expect(integrated.acquireCalls).toBe(1);
    expect(stats.preActivationBinaryBytes).toBe(0);
    expect(integrated.interruptionSuppressedWakes).toBe(0);
    expect(integrated.secondWakeStateAfterTurn2).toBe('waiting');
    expect(integrated.midRequestStopState).toBe('stopped');

    // Turn 1 (> 3 s continuous request) & Turn 2 (second distinct wake without click) committed;
    // Turn 3 (mid-request Stop) discarded cleanly!
    const committed = stats.utterances.filter((u) => u.disposition === 'commit');
    const discarded = stats.utterances.filter((u) => u.disposition === 'discard');
    expect(committed.length).toBeGreaterThanOrEqual(2);
    expect(committed[0].trigger).toBe('hotword');
    expect(committed[0].ackSummary).toContain('Test acknowledgment:');
    // Turn 1 was > 3 seconds (at least 150 frames @ 20 ms).
    expect(committed[0].frames).toBeGreaterThanOrEqual(150);
    expect(discarded.length).toBeGreaterThanOrEqual(1);

    // Decode ACTUAL mock receiver PCM for Turn 1 and run matched-filter D-09 check!
    const rawBuf = Buffer.from(committed[0].pcmBase64, 'base64');
    const decodedPcm = new Int16Array(rawBuf.byteLength >> 1);
    for (let i = 0; i < decodedPcm.length; i++) {
      decodedPcm[i] = rawBuf.readInt16LE(i * 2);
    }
    const mPreTemplate = makeChirp24k(900, 1300, integrated.mPreChirpDurationMs);
    const mReqEndTemplate = makeChirp24k(4800, 5200, integrated.mReqEndChirpDurationMs);
    const mPreCorr = maxNormalizedCorrelation(decodedPcm, mPreTemplate);
    const mReqEndCorr = maxNormalizedCorrelation(decodedPcm, mReqEndTemplate);
    // Natural TTS formants in p3.pcm have ~0.28 baseline correlation with a 900->1300 Hz
    // chirp; a leaked M_PRE chirp correlates >0.85, so <0.45 cleanly proves absence.
    expect(mPreCorr).toBeLessThan(0.45);
    expect(mReqEndCorr).toBeGreaterThan(0.8);

    const outDir = ensureEvidenceDir();
    if (outDir) {
      fs.writeFileSync(
        path.join(outDir, 'integrated-wasm-e2e.json'),
        JSON.stringify(
          {
            acquireCalls: integrated.acquireCalls,
            preActivationBinaryBytes: stats.preActivationBinaryBytes,
            interruptionSuppressedWakes: integrated.interruptionSuppressedWakes,
            secondWakeStateAfterTurn2: integrated.secondWakeStateAfterTurn2,
            midRequestStopState: integrated.midRequestStopState,
            turn1DecodedSamples24k: decodedPcm.length,
            turn1DurationMs: Math.round((decodedPcm.length / 24000) * 1000),
            d09RealWasm: {
              mPreCorrelation: Number(mPreCorr.toFixed(4)),
              mReqEndCorrelation: Number(mReqEndCorr.toFixed(4)),
            },
            utterances: stats.utterances.map(({ pcmBase64: _omit, ...rest }) => rest),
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
