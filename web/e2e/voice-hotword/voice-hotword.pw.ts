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
import type { ExpandedCorpusSummary, IntegratedWasmResult } from './lab-entry.js';
import type { InPageMockStats } from './in-page-mock-receiver.js';

const EVIDENCE_DIR = process.env.HOTWORD_EVIDENCE_DIR || '';

interface LabWindow extends Window {
  __HOTWORD_LAB__: {
    isHotwordEngineLoaded(): boolean;
    isMockLocalOnlyVerified(): boolean;
    configureSherpaWorker(): Promise<void>;
    enableSyntheticMicForVisibleControls(): void;
    feedVisibleSyntheticWakeAndRequest(): Promise<void>;
    feedVisibleSyntheticManualSpeech(): Promise<void>;
    triggerVisibleDisarmUnavailable(): void;
    setHotwordPreferences(phrases: string[], available?: boolean): void;
    runExpandedCorpusForSetting(
      sensitivity: 'standard' | 'sensitive'
    ): Promise<ExpandedCorpusSummary>;
    runIntegratedWasmE2E(
      boundaryMode?: 'now' | 'validated_phrase_end'
    ): Promise<IntegratedWasmResult>;
    getState(): { hotwordState: string; hotwordArmed: boolean; micState: string };
    getMockStats(): InPageMockStats;
    simulateStateForScreenshot(
      state:
        | 'disarmed'
        | 'preparing'
        | 'waiting'
        | 'listening'
        | 'receipt'
        | 'stopped'
        | 'unavailable'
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

function alignReceiverToSource(source: Int16Array, receiver: Int16Array): number {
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

test.describe('VM-3C-hotword Slice 2 — in-page mock lab, hardening & expanded offline proofs', () => {
  test('loads lazily, makes zero external/WS audio requests, renders all Slice 2 UI states cleanly across 320/375/390/1280px', async ({
    page,
  }) => {
    const externalRequests: string[] = [];
    const requestedUrls: string[] = [];
    const wsUrls: string[] = [];
    page.on('request', (req) => {
      const u = req.url();
      requestedUrls.push(u);
      if (
        !u.startsWith('http://127.0.0.1:') &&
        !u.startsWith('blob:http://127.0.0.1:') &&
        !u.startsWith('data:')
      ) {
        externalRequests.push(u);
      }
    });
    page.on('websocket', (ws) => {
      if (!ws.url().startsWith('ws://127.0.0.1:24678/')) {
        wsUrls.push(ws.url());
      }
    });

    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));

    const [loadedInitially, localOnlyVerified] = await page.evaluate(() => [
      (window as unknown as LabWindow).__HOTWORD_LAB__.isHotwordEngineLoaded(),
      (window as unknown as LabWindow).__HOTWORD_LAB__.isMockLocalOnlyVerified(),
    ]);
    expect(loadedInitially).toBe(false);
    expect(localOnlyVerified).toBe(true);
    expect(requestedUrls.some((u) => u.includes('/hotword-engine/'))).toBe(false);
    expect(requestedUrls.some((u) => u.includes('voice-hotword-engine'))).toBe(false);

    const outDir = ensureEvidenceDir();
    const states = [
      'disarmed',
      'preparing',
      'waiting',
      'listening',
      'receipt',
      'stopped',
      'unavailable',
    ] as const;
    const viewports = [
      { name: 'desktop-1280', width: 1280, height: 800 },
      { name: 'compact-390', width: 390, height: 844 },
      { name: 'compact-375', width: 375, height: 812 },
      { name: 'compact-320', width: 320, height: 568 },
    ] as const;

    const a11ySummary: Array<{
      viewport: string;
      state: string;
      toolbarAriaLabel: string | null;
      statusText: string | null;
      receiptText: string | null;
      promiseText: string | null;
      hasLiveSendWarning: boolean;
      receiptAbovePage: boolean;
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
        await page.waitForTimeout(60);

        const info = await page.evaluate(() => {
          const micHost = document.getElementById('toolbar-mic');
          const micBtn = micHost?.shadowRoot?.querySelector<HTMLButtonElement>('.voice-mic-btn');
          const voiceHost = document.getElementById('voice-page');
          const sr = voiceHost?.shadowRoot;
          const panel = sr?.querySelector('[data-voice-hotword-panel]');
          const pill = sr?.querySelector<HTMLElement>('.state-pill');
          const connCtrl = sr?.querySelector<HTMLElement>('[data-connection-control]');
          const receiptCard = document.querySelector<HTMLElement>('[data-lab-receipt-panel]');
          const receiptEl = document.querySelector<HTMLElement>('[data-lab-receipt-status]');
          const promiseEl = document.querySelector<HTMLElement>('[data-lab-promise]');
          const fullShadowText = sr?.textContent ?? '';

          let pillOverlapsConnection = false;
          if (pill && connCtrl) {
            const p = pill.getBoundingClientRect();
            const c = connCtrl.getBoundingClientRect();
            const horizOverlap = p.left < c.right - 1 && p.right > c.left + 1;
            const vertOverlap = p.top < c.bottom - 1 && p.bottom > c.top + 1;
            pillOverlapsConnection = horizOverlap && vertOverlap;
          }

          let buttonTextClipped = false;
          const buttons = [
            ...Array.from(sr?.querySelectorAll<HTMLButtonElement>('button') ?? []),
            ...Array.from(document.querySelectorAll<HTMLButtonElement>('.lab-btn')),
          ];
          for (const b of buttons) {
            const r = b.getBoundingClientRect();
            if (r.width > 0 && b.scrollWidth > b.clientWidth + 2) {
              buttonTextClipped = true;
            }
          }

          const receiptAbovePage =
            Boolean(receiptCard && voiceHost) &&
            receiptCard!.getBoundingClientRect().top < voiceHost!.getBoundingClientRect().top;

          return {
            toolbarAriaLabel: micBtn?.getAttribute('aria-label') ?? null,
            statusText: panel?.textContent?.replace(/\s+/g, ' ').trim() ?? null,
            receiptText: receiptEl?.textContent?.replace(/\s+/g, ' ').trim() ?? null,
            promiseText: promiseEl?.textContent?.replace(/\s+/g, ' ').trim() ?? null,
            hasLiveSendWarning: fullShadowText.includes('Spoken requests may send immediately'),
            receiptAbovePage,
            hasHorizontalOverflow: document.documentElement.scrollWidth > window.innerWidth,
            pillOverlapsConnection,
            buttonTextClipped,
          };
        });

        expect(info.hasHorizontalOverflow).toBe(false);
        expect(info.pillOverlapsConnection).toBe(false);
        expect(info.buttonTextClipped).toBe(false);
        expect(info.hasLiveSendWarning).toBe(false);
        expect(info.receiptAbovePage).toBe(true);
        expect(info.promiseText).toContain(
          "This test listens for 'Hey Scion' on this device. No audio leaves this browser. Nothing will be sent."
        );

        if (st === 'disarmed') {
          expect(info.statusText).toContain('Enable hotword on this device');
          expect(info.statusText).toContain('Standard');
          expect(info.statusText).toContain('Sensitive');
          expect(info.statusText).toContain(
            'Sensitive may hear you more often. Similar words can wake it too.'
          );
        } else if (st === 'preparing') {
          expect(info.statusText).toContain('Preparing…');
          expect(info.statusText).toContain('Cancel');
        } else if (st === 'waiting') {
          expect(info.statusText).toContain("Waiting for 'Hey Scion' · On device");
          expect(info.statusText).toContain('Stop');
          expect(info.toolbarAriaLabel).toContain('Hey Scion');
          expect(info.toolbarAriaLabel).toContain('On device');
        } else if (st === 'listening') {
          expect(info.statusText).toContain('Listening');
          expect(info.statusText).toContain('Pause when finished or select Stop.');
          expect(info.statusText).not.toContain('Sending your request to Live');
          expect(info.toolbarAriaLabel).toContain('Listening');
        } else if (st === 'receipt') {
          expect(info.statusText).toContain("Waiting for 'Hey Scion' · On device");
          expect(info.receiptText).toContain('Test request captured · Nothing sent');
        } else if (st === 'stopped') {
          expect(info.statusText).toContain('Stopped');
        } else if (st === 'unavailable') {
          expect(info.statusText).toContain("Saved phrase 'Computer' is unavailable");
          expect(info.statusText).toContain('Use manual activation');
        }

        if (
          outDir &&
          (st === 'disarmed' ||
            st === 'preparing' ||
            st === 'waiting' ||
            st === 'listening' ||
            st === 'receipt')
        ) {
          await page.screenshot({
            path: path.join(outDir, `hotword-s2-${vp.name}-${st}.png`),
            fullPage: true,
          });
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
    expect(wsUrls).toEqual([]);

    if (outDir) {
      fs.writeFileSync(
        path.join(outDir, 'ui-a11y-s2-summary.json'),
        JSON.stringify(a11ySummary, null, 2)
      );
    }
  });

  test('exercises real visible page controls bound to InPageMockReceiver (hotword, Clear during replay, disarm-unavailable purge, and manual mode) with zero network audio', async ({
    page,
    request,
  }) => {
    const healthRes = await request.get('/__health');
    const health = (await healthRes.json()) as {
      ok: boolean;
      engineAvailable: boolean;
      fixturesAvailable: boolean;
      syntheticAvailable: boolean;
      wsRelayDisabled: boolean;
    };
    test.skip(
      !health.engineAvailable || !health.fixturesAvailable || !health.syntheticAvailable,
      'Local sherpa-onnx engine, frozen fixtures, or synthetic corpus not mounted'
    );
    expect(health.wsRelayDisabled).toBe(true);

    const wsUrls: string[] = [];
    const nonGetRequests: string[] = [];
    page.on('websocket', (ws) => {
      if (!ws.url().startsWith('ws://127.0.0.1:24678/')) {
        wsUrls.push(ws.url());
      }
    });
    page.on('request', (req) => {
      if (req.method() !== 'GET' && req.method() !== 'HEAD') {
        nonGetRequests.push(`${req.method()} ${req.url()}`);
      }
    });

    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));

    // Configure real sherpa-onnx worker + synthetic mic on the REAL bound singleton.
    await page.evaluate(async () => {
      const lab = (window as unknown as LabWindow).__HOTWORD_LAB__;
      lab.enableSyntheticMicForVisibleControls();
      await lab.configureSherpaWorker();
    });

    // Wait for <scion-page-voice> to mount and render its real Enable button, then click it.
    await page.waitForFunction(() =>
      Boolean(
        document
          .getElementById('voice-page')
          ?.shadowRoot?.querySelector<HTMLButtonElement>('[data-voice-hotword-arm]')
      )
    );
    await page.waitForTimeout(100);
    await page.locator('scion-page-voice [data-voice-hotword-arm]').click();
    await page.waitForFunction(
      () => (window as unknown as LabWindow).__HOTWORD_LAB__.getState().hotwordState === 'waiting',
      undefined,
      { timeout: 15_000 }
    );

    // Feed synthetic "Hey Scion" + "what's in my Inbox?" into the bound singleton.
    await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.feedVisibleSyntheticWakeAndRequest()
    );

    // Verify visible receipt & replay button, and confirm NO pcmBase64 is exposed in mic stats.
    await expect(page.locator('[data-lab-receipt-status]')).toContainText(
      'Test request captured · Nothing sent'
    );
    await expect(page.locator('[data-lab-play-replay]')).toBeEnabled();
    const statsAfterHotword = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.getMockStats()
    );
    expect(statsAfterHotword.boundSocketCount).toBeGreaterThanOrEqual(1);
    expect(statsAfterHotword.preActivationBinaryBytes).toBe(0);
    expect(statsAfterHotword.hasLatestReplay).toBe(true);
    expect(
      'pcmBase64' in (statsAfterHotword.utterances[0] as unknown as Record<string, unknown>)
    ).toBe(false);

    // Click Play last test request, then immediately click Clear while replay is active ->
    // must stop playback, clear all PCM copies, end suppression, and allow a subsequent wake!
    await page.locator('[data-lab-play-replay]').click();
    await page.locator('[data-lab-clear-replay]').click();
    await expect(page.locator('[data-lab-play-replay]')).toBeDisabled();
    const statsAfterClear = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.getMockStats()
    );
    expect(statsAfterClear.hasLatestReplay).toBe(false);
    expect(statsAfterClear.isReplayActive).toBe(false);

    // Wait past acoustic hangover (400 ms) and confirm a second wake works cleanly after Clear.
    await page.waitForTimeout(450);
    await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.feedVisibleSyntheticWakeAndRequest()
    );
    await expect(page.locator('[data-lab-play-replay]')).toBeEnabled();

    // Disarm via 'unavailable' while replay is held -> MUST clear replay (not only 'stopped').
    await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.triggerVisibleDisarmUnavailable()
    );
    await expect(page.locator('[data-lab-play-replay]')).toBeDisabled();
    const statsAfterUnavail = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.getMockStats()
    );
    expect(statsAfterUnavail.hasLatestReplay).toBe(false);
    expect(statsAfterUnavail.isReplayActive).toBe(false);

    // Verify manual activation in the same bound mock shell produces a fresh commit
    // with replay enabled, and that disconnect (socket.close) and pagehide erase it
    // regardless of hotword arming.
    const countBeforeManual = statsAfterUnavail.utterances.length;
    await page.evaluate(() => {
      const voiceHost = document.getElementById('voice-page');
      const manualBtn = voiceHost?.shadowRoot?.querySelector<HTMLButtonElement>(
        '[data-voice-hotword-manual]'
      );
      manualBtn?.click();
    });
    await page.waitForTimeout(50);
    const runManualTurn = async () => {
      await page.evaluate(async () => {
        const micBtn = document
          .getElementById('toolbar-mic')
          ?.shadowRoot?.querySelector<HTMLButtonElement>('.voice-mic-btn');
        micBtn?.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, isPrimary: true }));
        await new Promise((r) => setTimeout(r, 80));
        await (window as unknown as LabWindow).__HOTWORD_LAB__.feedVisibleSyntheticManualSpeech();
        await new Promise((r) => setTimeout(r, 120));
        micBtn?.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, isPrimary: true }));
        await new Promise((r) => setTimeout(r, 120));
      });
    };
    await runManualTurn();
    const statsAfterManual1 = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.getMockStats()
    );
    expect(statsAfterManual1.utterances.length).toBe(countBeforeManual + 1);
    const lastManual1 = statsAfterManual1.utterances[statsAfterManual1.utterances.length - 1];
    expect(lastManual1.trigger).toBe('ptt');
    expect(lastManual1.disposition).toBe('commit');
    expect(statsAfterManual1.hasLatestReplay).toBe(true);
    await expect(page.locator('[data-lab-play-replay]')).toBeEnabled();

    // Disconnect (closes mock socket) while disarmed -> MUST erase manual replay.
    await page.locator('scion-page-voice [data-connection-control] button').click();
    await expect(page.locator('[data-lab-play-replay]')).toBeDisabled();
    const statsAfterManualDisc = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.getMockStats()
    );
    expect(statsAfterManualDisc.hasLatestReplay).toBe(false);
    expect(statsAfterManualDisc.isReplayActive).toBe(false);

    // Reconnect, commit another fresh manual turn, then fire pagehide -> MUST erase replay.
    await page.locator('scion-page-voice [data-connection-control] button').click();
    await page.waitForTimeout(80);
    await runManualTurn();
    const statsAfterManual2 = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.getMockStats()
    );
    expect(statsAfterManual2.utterances.length).toBe(countBeforeManual + 2);
    expect(statsAfterManual2.hasLatestReplay).toBe(true);
    await expect(page.locator('[data-lab-play-replay]')).toBeEnabled();

    await page.evaluate(() => window.dispatchEvent(new Event('pagehide')));
    await expect(page.locator('[data-lab-play-replay]')).toBeDisabled();
    const statsAfterPageHide = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.getMockStats()
    );
    expect(statsAfterPageHide.hasLatestReplay).toBe(false);
    expect(statsAfterPageHide.isReplayActive).toBe(false);

    expect(wsUrls).toEqual([]);
    expect(nonGetRequests).toEqual([]);
  });

  test('runs real sherpa-onnx WASM through VoiceController -> InPageMockReceiver (zero network audio) comparing now vs. validated_phrase_end clipping and full containment', async ({
    page,
    request,
  }) => {
    const healthRes = await request.get('/__health');
    const health = (await healthRes.json()) as {
      ok: boolean;
      engineAvailable: boolean;
      fixturesAvailable: boolean;
      syntheticAvailable: boolean;
    };
    test.skip(
      !health.engineAvailable || !health.fixturesAvailable || !health.syntheticAvailable,
      'Local sherpa-onnx engine, frozen fixtures, or synthetic corpus not mounted'
    );

    const wsUrls: string[] = [];
    const audioUploads: string[] = [];
    page.on('websocket', (ws) => {
      if (!ws.url().startsWith('ws://127.0.0.1:24678/')) {
        wsUrls.push(ws.url());
      }
    });
    page.on('request', (req) => {
      if (req.method() !== 'GET' && req.method() !== 'HEAD') {
        audioUploads.push(`${req.method()} ${req.url()}`);
      }
    });

    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));

    const mPreEarly = makeChirp24k(900, 1300, 40, 0.5);
    const mPreLate = makeChirp24k(1400, 1800, 40, 0.5);
    const mPhrase = makeChirp24k(6400, 6800, 30, 0.25);
    const mReq1 = makeChirp24k(3200, 3600, 20, 0.5);
    const mReqEnd = makeChirp24k(4800, 5200, 30, 0.5);
    const mPreMute = makeChirp24k(2000, 2400, 40, 0.5);

    const auditRun = (res: IntegratedWasmResult) => {
      expect(res.mockStats.boundSocketCount).toBeGreaterThanOrEqual(1);
      expect(res.mockStats.preActivationBinaryBytes).toBe(0);
      expect(res.nativeWebLocksConcurrentWinners).toBe(1);
      expect(res.nativeWebLocksPostReleaseWinner).toBe(true);
      expect(res.unavailableLocksBlockedMic).toBe(true);
      expect(res.tamperedAssetBlockedMic).toBe(true);
      expect(res.lateGrantStoppedImmediately).toBe(true);
      expect(res.captureFailureDisarmedCleanly).toBe(true);
      expect(res.secondWakeStateAfter300ms).toBe('waiting');
      expect(res.thirdWakeStateAfter800ms).toBe('waiting');
      expect(res.midRequestStopState).toBe('stopped');
      expect(res.silenceNotice, `last traces: ${JSON.stringify(res.traces.slice(-10))}`).toBe(
        "I didn't hear a request."
      );
      expect(res.replayClearedOnDisarm).toBe(true);
      expect(res.replaySuppressedWakes).toBe(0);
      expect(res.assistantSpeechSuppressedWakes).toBe(0);
      expect(res.sameTabNavKeptArmed).toBe(true);
      expect(res.speakerMuteKeptArmed).toBe(true);
      expect(res.muteEvictionCompleted).toBe(true);
      expect(res.disconnectDisarmed).toBe(true);

      const manualUtt = res.mockStats.utterances.find(
        (u) => u.utteranceId === res.manualUtteranceId
      );
      expect(manualUtt?.trigger).toBe('ptt');
      expect(manualUtt?.disposition, JSON.stringify(manualUtt)).toBe('commit');
      const manualPcm = decodeBase64Int16(res.committedPcmByUtteranceId[manualUtt!.utteranceId]);
      const manualReq1Corr = maxNormalizedCorrelation(manualPcm, mReq1);
      const manualReqEndCorr = maxNormalizedCorrelation(manualPcm, mReqEnd);
      expect(manualReq1Corr).toBeGreaterThan(0.85);
      expect(manualReqEndCorr).toBeGreaterThan(0.85);

      const hwCommitted = res.mockStats.utterances.filter(
        (u) => u.trigger === 'hotword' && u.disposition === 'commit'
      );
      expect(hwCommitted).toHaveLength(res.scenarios.length);

      const wakeTraces = res.traces.filter((t) => t.kind === 'wake');
      expect(wakeTraces.length).toBeGreaterThanOrEqual(res.scenarios.length);
      for (const wt of wakeTraces) {
        expect(wt.sourceSampleRateHz).toBe(24000);
        expect(wt.detectorSampleRateHz).toBe(16000);
        expect(typeof wt.sourceSampleIndex).toBe('number');
        expect(typeof wt.detectorSampleIndex).toBe('number');
      }

      const d09Scenarios = res.scenarios.map((sc, idx) => {
        const utt = hwCommitted[idx];
        const sourcePcm = decodeBase64Int16(sc.sourcePcmBase64);
        const cleanControlPcm = decodeBase64Int16(sc.cleanRequestBase64);
        const receiverPcm = decodeBase64Int16(res.committedPcmByUtteranceId[utt.utteranceId]);

        const nFirstRelaySrc24k = alignReceiverToSource(sourcePcm, receiverPcm);
        const nLastRelaySrc24k = nFirstRelaySrc24k + receiverPcm.length;
        const prePhraseLeakSamples = Math.max(0, sc.nPhraseStart24k - nFirstRelaySrc24k);
        const phraseActiveOverlapSamples = Math.max(0, sc.nPhraseActiveEnd24k - nFirstRelaySrc24k);
        const missingFirstWordSamples = Math.max(0, nFirstRelaySrc24k - sc.nReq1Start24k);
        const firstWordClipMs = Number(((missingFirstWordSamples / 24000) * 1000).toFixed(1));
        const missingLastWordSamples = Math.max(0, sc.nReqEnd24k - nLastRelaySrc24k);

        const mPreEarlyCorr = maxNormalizedCorrelation(receiverPcm, mPreEarly);
        const mPreLateCorr = maxNormalizedCorrelation(receiverPcm, mPreLate);
        const mPhraseCorr = maxNormalizedCorrelation(receiverPcm, mPhrase);
        const mReq1Corr = maxNormalizedCorrelation(receiverPcm, mReq1);
        const mReqEndCorr = maxNormalizedCorrelation(receiverPcm, mReqEnd);
        const mPreMuteCorr = maxNormalizedCorrelation(receiverPcm, mPreMute);

        const cleanPreEarlyFloor = maxNormalizedCorrelation(cleanControlPcm, mPreEarly);
        const cleanPhraseFloor = maxNormalizedCorrelation(cleanControlPcm, mPhrase);
        const injectedLeak = new Int16Array(receiverPcm.length + mPreEarly.length);
        injectedLeak.set(mPreEarly, 0);
        injectedLeak.set(receiverPcm, mPreEarly.length);
        const injectedPreEarlyCorr = maxNormalizedCorrelation(injectedLeak, mPreEarly);

        expect(prePhraseLeakSamples).toBe(0);
        // Under default conservative 'now', zero active phrase overlap is guaranteed
        // even on stretched final syllables. Under synthetic 'validated_phrase_end'
        // (+120 ms heuristic), stretched final syllable overlap is recorded honestly.
        if (sc.boundaryMode === 'now' || sc.label !== 'inbox-stretched-final-0ms') {
          expect(phraseActiveOverlapSamples).toBe(0);
        }
        expect(injectedPreEarlyCorr).toBeGreaterThan(0.85);
        expect(mPreEarlyCorr).toBeLessThanOrEqual(Math.max(0.25, cleanPreEarlyFloor + 0.05));
        expect(mPreLateCorr).toBeLessThan(0.35);
        expect(mPhraseCorr).toBeLessThanOrEqual(Math.max(0.25, cleanPhraseFloor + 0.05));
        expect(missingLastWordSamples).toBe(0);
        expect(mReqEndCorr).toBeGreaterThan(0.85);
        if (
          sc.pauseMs >= 300 &&
          (sc.boundaryMode === 'validated_phrase_end' || sc.label.startsWith('d09'))
        ) {
          expect(mReq1Corr).toBeGreaterThan(0.85);
        }
        if (sc.label === 'd09b-post-unmute-300ms') {
          expect(mPreMuteCorr).toBeLessThan(0.35);
        }

        return {
          label: sc.label,
          sensitivity: sc.sensitivity,
          boundaryMode: sc.boundaryMode,
          pauseMs: sc.pauseMs,
          frames: utt.frames,
          durationMs: Math.round((receiverPcm.length / 24000) * 1000),
          ackSummary: utt.ackSummary,
          sourceAlignment: {
            nPhraseStart24k: sc.nPhraseStart24k,
            nPhraseActiveEnd24k: sc.nPhraseActiveEnd24k,
            nPhraseEnd24k: sc.nPhraseEnd24k,
            nReq1Start24k: sc.nReq1Start24k,
            nReqEnd24k: sc.nReqEnd24k,
            nFirstRelaySrc24k,
            prePhraseLeakSamples,
            phraseActiveOverlapSamples,
            missingFirstWordSamples,
            firstWordClipMs,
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

      return {
        boundaryMode: res.boundaryMode,
        acquireCalls: res.acquireCalls,
        preActivationBinaryBytes: res.mockStats.preActivationBinaryBytes,
        manualControl: {
          frames: manualUtt!.frames,
          durationMs: Math.round((manualPcm.length / 24000) * 1000),
          mReq1Corr: Number(manualReq1Corr.toFixed(4)),
          mReqEndCorr: Number(manualReqEndCorr.toFixed(4)),
        },
        containment: {
          nativeWebLocksConcurrentWinners: res.nativeWebLocksConcurrentWinners,
          nativeWebLocksPostReleaseWinner: res.nativeWebLocksPostReleaseWinner,
          unavailableLocksBlockedMic: res.unavailableLocksBlockedMic,
          tamperedAssetBlockedMic: res.tamperedAssetBlockedMic,
          lateGrantStoppedImmediately: res.lateGrantStoppedImmediately,
          captureFailureDisarmedCleanly: res.captureFailureDisarmedCleanly,
          silenceNotice: res.silenceNotice,
          replayClearedOnDisarm: res.replayClearedOnDisarm,
          replaySuppressedWakes: res.replaySuppressedWakes,
          assistantSpeechSuppressedWakes: res.assistantSpeechSuppressedWakes,
          sameTabNavKeptArmed: res.sameTabNavKeptArmed,
          speakerMuteKeptArmed: res.speakerMuteKeptArmed,
          muteEvictionCompleted: res.muteEvictionCompleted,
          disconnectDisarmed: res.disconnectDisarmed,
        },
        d09Scenarios,
      };
    };

    const baselineNow = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.runIntegratedWasmE2E('now')
    );
    // Reload a clean lab page before the second paired run so history/preference
    // mutations from the first run cannot cross-contaminate the comparison.
    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));
    const validatedBoundary = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.runIntegratedWasmE2E('validated_phrase_end')
    );

    const nowAudit = auditRun(baselineNow);
    const validatedAudit = auditRun(validatedBoundary);

    expect(wsUrls).toEqual([]);
    expect(audioUploads).toEqual([]);

    const nowP1P4 = nowAudit.d09Scenarios.find((s) => s.label === 'd09a-p1-p4-0ms-over3s')!;
    const valP1P4 = validatedAudit.d09Scenarios.find((s) => s.label === 'd09a-p1-p4-0ms-over3s')!;
    expect(valP1P4.sourceAlignment.missingFirstWordSamples).toBeLessThan(
      nowP1P4.sourceAlignment.missingFirstWordSamples
    );
    expect(valP1P4.sourceAlignment.missingFirstWordSamples).toBe(0);

    const outDir = ensureEvidenceDir();
    if (outDir) {
      fs.writeFileSync(
        path.join(outDir, 'integrated-wasm-s2-comparison.json'),
        JSON.stringify(
          {
            zeroNetworkAudioVerified: {
              wsConnections: wsUrls.length,
              nonGetRequests: audioUploads.length,
            },
            beforeNow: nowAudit,
            afterValidatedPhraseEnd: validatedAudit,
          },
          null,
          2
        )
      );
    }
  });

  test('runs expanded false-wake corpus (6 pos + 6 neg + 24 near matches + 10 min background/conversation + chime + replay) per setting in Chromium WASM', async ({
    page,
    request,
  }) => {
    const healthRes = await request.get('/__health');
    const health = (await healthRes.json()) as {
      ok: boolean;
      engineAvailable: boolean;
      fixturesAvailable: boolean;
      syntheticAvailable: boolean;
    };
    test.skip(
      !health.engineAvailable || !health.fixturesAvailable || !health.syntheticAvailable,
      'Local sherpa-onnx engine, frozen fixtures, or synthetic corpus not mounted'
    );

    const externalRequests: string[] = [];
    const wsUrls: string[] = [];
    page.on('request', (req) => {
      const u = req.url();
      if (
        !u.startsWith('http://127.0.0.1:') &&
        !u.startsWith('blob:http://127.0.0.1:') &&
        !u.startsWith('data:')
      ) {
        externalRequests.push(u);
      }
    });
    page.on('websocket', (ws) => {
      if (!ws.url().startsWith('ws://127.0.0.1:24678/')) {
        wsUrls.push(ws.url());
      }
    });

    await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
    await page.waitForFunction(() => Boolean((window as unknown as LabWindow).__HOTWORD_LAB__));

    const standard = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.runExpandedCorpusForSetting('standard')
    );
    const sensitive = await page.evaluate(() =>
      (window as unknown as LabWindow).__HOTWORD_LAB__.runExpandedCorpusForSetting('sensitive')
    );

    expect(standard.positives.hits).toBeGreaterThanOrEqual(5);
    expect(sensitive.positives.hits).toBe(6);
    expect(standard.duplicateStarts).toBe(0);
    expect(sensitive.duplicateStarts).toBe(0);
    expect(standard.chimeFalseStarts).toBe(0);
    expect(sensitive.chimeFalseStarts).toBe(0);
    expect(standard.localReplayFalseStarts).toBe(0);
    expect(sensitive.localReplayFalseStarts).toBe(0);
    expect(standard.nearMatches.total).toBeGreaterThanOrEqual(20);
    expect(sensitive.nearMatches.total).toBeGreaterThanOrEqual(20);
    expect(standard.backgroundConversation.minutes).toBe(10);
    expect(sensitive.backgroundConversation.minutes).toBe(10);
    expect(externalRequests).toEqual([]);
    expect(wsUrls).toEqual([]);

    const outDir = ensureEvidenceDir();
    if (outDir) {
      fs.writeFileSync(
        path.join(outDir, 'expanded-corpus-s2.json'),
        JSON.stringify({ standard, sensitive }, null, 2)
      );
    }
  });

  test('disables /__mock/stats PCM endpoint & WS relay, emits worker CSP, and blocks tampered runtime.js / kws.js sentinels before execution', async ({
    page,
    request,
  }) => {
    const statsRes = await request.get('/__mock/stats');
    expect(statsRes.status()).toBe(404);
    const healthRes = await request.get('/__health');
    const health = (await healthRes.json()) as {
      wsRelayDisabled: boolean;
      engineAvailable: boolean;
    };
    expect(health.wsRelayDisabled).toBe(true);

    const workerRes = await request.get('/hotword-worker.js');
    expect(workerRes.headers()['content-security-policy']).toContain("default-src 'none'");
    expect(workerRes.headers()['content-security-policy']).toContain("connect-src 'self' blob:");

    if (health.engineAvailable) {
      const rtRes = await request.get('/hotword-engine/runtime.js');
      expect(rtRes.headers()['content-security-policy']).toContain("default-src 'none'");

      await page.goto('/voice-hotword-lab.html', { waitUntil: 'domcontentloaded' });
      for (const tampered of ['runtime.js', 'kws.js'] as const) {
        const result = await page.evaluate(
          (asset) =>
            new Promise<{ sentinels: string[]; errorMessage: string | null }>((resolve) => {
              const sentinels: string[] = [];
              const w = new Worker(`/hotword-worker.js?tamperScript=${encodeURIComponent(asset)}`);
              w.onmessage = (ev: MessageEvent) => {
                const msg = ev.data as { type?: string; asset?: string; message?: string };
                if (msg.type === 'tamper_sentinel') {
                  sentinels.push(String(msg.asset ?? asset));
                } else if (msg.type === 'error') {
                  w.terminate();
                  resolve({ sentinels, errorMessage: msg.message ?? 'error' });
                } else if (msg.type === 'ready') {
                  w.terminate();
                  resolve({ sentinels, errorMessage: null });
                }
              };
            }),
          tampered
        );
        expect(result.sentinels).toEqual([]);
        expect(result.errorMessage).toContain(`Integrity check failed for ${tampered}`);
      }
    }
  });
});
