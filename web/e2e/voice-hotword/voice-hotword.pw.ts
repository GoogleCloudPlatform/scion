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

interface FixtureRunResult {
  id: string;
  sensitivity: 'standard' | 'sensitive';
  triggered: boolean;
  triggerSample16k: number | null;
  totalSamples16k: number;
}

interface LabWindow extends Window {
  __HOTWORD_LAB__: {
    isHotwordEngineLoaded(): boolean;
    configureSherpaWorker(): Promise<void>;
    setHotwordPreferences(phrases: string[], available?: boolean): void;
    runWasmFixture(
      fixtureId: string,
      sensitivity: 'standard' | 'sensitive'
    ): Promise<FixtureRunResult>;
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

test.describe('VM-3C-hotword Slice 1 — isolated loopback browser lab', () => {
  test('loads lazily, makes zero external requests, and renders all 5 UI states at desktop & compact widths', async ({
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
      { name: 'desktop', width: 1280, height: 800 },
      { name: 'compact', width: 390, height: 844 },
    ] as const;

    const a11ySummary: Array<{
      viewport: string;
      state: string;
      toolbarAriaLabel: string | null;
      statusText: string | null;
      hasHorizontalOverflow: boolean;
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
          const panel = voiceHost?.shadowRoot?.querySelector('[data-voice-hotword-panel]');
          return {
            toolbarAriaLabel: micBtn?.getAttribute('aria-label') ?? null,
            statusText: panel?.textContent?.replace(/\s+/g, ' ').trim() ?? null,
            hasHorizontalOverflow: document.documentElement.scrollWidth > window.innerWidth,
          };
        });

        expect(info.hasHorizontalOverflow).toBe(false);
        if (st === 'disarmed') {
          expect(info.statusText).toContain('Enable hotword on this device');
          expect(info.statusText).toContain(
            "Your microphone listens locally for 'Hey Scion'. Live receives audio only after activation."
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
          expect(info.statusText).toContain('Use manual activation');
        }

        a11ySummary.push({ viewport: vp.name, state: st, ...info });

        if (outDir) {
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

  test('runs real sherpa-onnx WASM Standard vs. Sensitive matrix against frozen synthetic fixtures', async ({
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

    const results: FixtureRunResult[] = [];
    const summary: Record<
      'standard' | 'sensitive',
      {
        positives: number;
        hits: number;
        misses: number;
        negatives: number;
        falseActivations: number;
        rejected: number;
      }
    > = {
      standard: {
        positives: POSITIVES.length,
        hits: 0,
        misses: 0,
        negatives: NEGATIVES.length,
        falseActivations: 0,
        rejected: 0,
      },
      sensitive: {
        positives: POSITIVES.length,
        hits: 0,
        misses: 0,
        negatives: NEGATIVES.length,
        falseActivations: 0,
        rejected: 0,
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
        const isPos = (POSITIVES as readonly string[]).includes(id);
        if (isPos) {
          if (r.triggered) summary[sensitivity].hits++;
          else summary[sensitivity].misses++;
        } else {
          if (r.triggered) summary[sensitivity].falseActivations++;
          else summary[sensitivity].rejected++;
        }
      }
    }

    // Core sanity assertions matching frozen P55 baseline:
    // p3 ("Hey Scion ask the build agent what failed.") triggers in standard; p9 never triggers.
    const p3Std = results.find((r) => r.id === 'p3' && r.sensitivity === 'standard');
    const p9Std = results.find((r) => r.id === 'p9' && r.sensitivity === 'standard');
    expect(p3Std?.triggered).toBe(true);
    expect(p9Std?.triggered).toBe(false);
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
