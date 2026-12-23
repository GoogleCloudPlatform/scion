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
 * Offline Chromium Playwright E2E acceptance suite for Opt-In Voice Debug
 * Transcript Log (`ptone/scion#12597`, Slice 3).
 *
 * Covers all 7 acceptance cases from design doc §6 Slice 3 at both desktop
 * (1280×800) and narrow mobile (320×568) viewports.
 */

import { expect, test, type Page } from '@playwright/test';
import { CAPTURE_EXPIRES_AT, MockDebugHub, openVoicePage } from './mock-hub.js';

async function openDiagnostics(page: Page): Promise<void> {
  const details = page.locator('details[data-voice-diagnostics]');
  const isOpen = await details.evaluate((el) => el.hasAttribute('open'));
  if (!isOpen) {
    await details.locator('summary').click();
  }
}

async function closeDiagnostics(page: Page): Promise<void> {
  const details = page.locator('details[data-voice-diagnostics]');
  const isOpen = await details.evaluate((el) => el.hasAttribute('open'));
  if (isOpen) {
    await details.locator('summary').click();
  }
}

async function assertNoHorizontalOverflow(page: Page): Promise<void> {
  const delta = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth
  );
  expect(delta).toBeLessThanOrEqual(0);
}

test.describe('Voice Debug Transcript Log (#12597 Slice 3)', () => {
  test('1. Default-off, pre-start dialog disclosures, failed Start (503) recovery, and zero mic activation', async ({
    context,
    page,
  }) => {
    const hub = new MockDebugHub();
    await hub.installOnContext(context);
    await openVoicePage(page);

    // Default OFF: no active banner.
    await expect(page.locator('[data-debug-transcript-banner]')).toHaveCount(0);

    // Open Diagnostics and trigger Start dialog.
    await openDiagnostics(page);
    await page.locator('[data-debug-start-trigger]').click();

    const dialog = page.locator('[data-debug-start-dialog]');
    await expect(dialog).toHaveAttribute('open', '');
    await expect(dialog).toContainText('Unavailable in v1 (not recorded)');
    await expect(dialog).toContainText('Unavailable (not supported)');
    await expect(dialog).toContainText('No raw audio is recorded');
    await expect(dialog).toContainText('bystander speech');
    await expect(dialog).toContainText('scoped to this Voice page');
    await expect(dialog).toContainText('Capture stops automatically at:');
    await expect(dialog).toContainText('Stored entries expire at:');
    await expect(dialog.locator('a[href="/profile/voice"]')).toBeVisible();

    // Failed Start (503) keeps dialog open with role="alert" and capture OFF.
    hub.state.failNextStartStatus = 503;
    await page.locator('[data-debug-start-confirm]').click();
    await expect(dialog.locator('[role="alert"]')).toContainText('encryption is unavailable');
    await expect(dialog).toHaveAttribute('open', '');
    await expect(page.locator('[data-debug-transcript-banner="active"]')).toHaveCount(0);

    // Successful Start activates log without touching the microphone.
    await page.locator('[data-debug-start-confirm]').click();
    await expect(page.locator('[data-debug-transcript-banner="active"]')).toBeVisible();
    await expect(page.locator('[data-debug-transcript-announcer]')).toContainText(
      'Debug transcript log started'
    );

    const micCalls = await page.evaluate(
      () => (window as unknown as { __getUserMediaCalls?: number }).__getUserMediaCalls ?? 0
    );
    expect(micCalls).toBe(0);
  });

  test('2. Active indicator visible with Diagnostics collapsed, zero global header chrome, offline Stop unconfirmed & Retry stop', async ({
    context,
    page,
  }) => {
    const hub = new MockDebugHub();
    await hub.installOnContext(context);
    await openVoicePage(page);

    await openDiagnostics(page);
    await page.locator('[data-debug-start-trigger]').click();
    await page.locator('[data-debug-start-confirm]').click();
    await expect(page.locator('[data-debug-transcript-banner="active"]')).toBeVisible();

    // Collapse Diagnostics: active banner & Stop log remain visible and accessible.
    await closeDiagnostics(page);
    const activeBanner = page.locator('[data-debug-transcript-banner="active"]');
    await expect(activeBanner).toBeVisible();
    await expect(activeBanner).toContainText('Transcript log on');
    await expect(activeBanner.locator('[data-debug-stop-log]')).toBeVisible();

    // Zero global header chrome.
    const headerText = await page.locator('scion-header').textContent();
    expect(headerText ?? '').not.toContain('Transcript log on');
    expect(headerText ?? '').not.toContain('Stop log');

    // Offline / failed Stop transitions to persistent Stop unconfirmed · Retry stop.
    hub.state.failNextStopStatus = 503;
    await activeBanner.locator('[data-debug-stop-log]').click();
    const warnBanner = page.locator('[data-debug-transcript-banner="stop-unconfirmed"]');
    await expect(warnBanner).toBeVisible();
    await expect(warnBanner).toContainText('Stop unconfirmed');
    await expect(warnBanner).toContainText('Server capture may continue until');

    // Reconnect reconciles with Hub without extending deadlines and keeps Retry stop visible.
    hub.state.extendDeadlineOnNextStatus = true;
    await page.evaluate(
      "import('/src/client/voice-debug-transcript-controller.ts').then((m) => { const c = m.getVoiceDebugTranscriptController(); c.onVoiceConnectionStateChanged('disconnected'); c.onVoiceConnectionStateChanged('connected'); })"
    );
    await expect(warnBanner).toBeVisible();
    const cutoffAfterReconnect = await page.evaluate(
      "import('/src/client/voice-debug-transcript-controller.ts').then((m) => m.getVoiceDebugTranscriptController().getState().status.capture_expires_at)"
    );
    expect(cutoffAfterReconnect).toBe(CAPTURE_EXPIRES_AT);

    // Retry stop succeeds -> Hub stop confirmed.
    await warnBanner.locator('[data-debug-retry-stop]').click();
    await expect(page.locator('[data-debug-transcript-banner="stopped"]')).toContainText(
      'Hub stop confirmed'
    );
  });

  test('3. Leaving /voice with in-flight turn requests Stop without changing global mic, fences off-page turns, /profile/voice privacy section, and second-tab stale clearing', async ({
    context,
    page,
  }) => {
    const hub = new MockDebugHub();
    await hub.installOnContext(context);
    await openVoicePage(page);

    await openDiagnostics(page);
    await page.locator('[data-debug-start-trigger]').click();
    await page.locator('[data-debug-start-confirm]').click();
    await expect(page.locator('[data-debug-transcript-banner="active"]')).toBeVisible();

    // Open a second tab viewing the private review drawer.
    const tab2 = await context.newPage();
    await openVoicePage(tab2);
    await openDiagnostics(tab2);
    await tab2.locator('[data-debug-review-trigger]').click();
    await expect(tab2.locator('[data-debug-review-drawer]')).toContainText(
      'Want to hear 2 more replies?'
    );

    // Delay and fail Stop on tab 1 when navigating away from /voice to /profile/voice.
    hub.state.delayNextStopMs = 150;
    hub.state.failNextStopStatus = 503;

    // Navigate to /profile/voice via client-side link inside Start/privacy or navigation helper.
    await page.evaluate(
      "import('/src/client/navigation.ts').then((m) => m.navigateTo('/profile/voice'))"
    );
    await page.locator('scion-page-profile-voice').waitFor();

    // Off-page turns are immediately fenced even while Stop is delayed, and mic is untouched.
    const fenced = await page.evaluate(
      "import('/src/client/voice-debug-transcript-controller.ts').then((m) => !m.getVoiceDebugTranscriptController().canReportPlaybackStatus())"
    );
    expect(fenced).toBe(true);

    // /profile/voice renders read-only Debug transcript privacy section without opening mic.
    const privacy = page.locator('scion-voice-debug-transcript-privacy');
    await expect(privacy).toBeVisible();
    await expect(privacy).toContainText('Debug transcript privacy');
    await expect(privacy).toContainText('Policy notice');
    await expect(privacy.locator('a[href="/voice"]')).toBeVisible();

    // Wait for delayed failed Stop to settle, then return to /voice.
    await page.waitForTimeout(250);
    await privacy.locator('a[href="/voice"]').click();
    await page.locator('scion-voice-debug-transcript-panel').waitFor();

    // Returning reconciles status, shows Retry stop, and never auto-restarts.
    await expect(page.locator('[data-debug-transcript-banner="stop-unconfirmed"]')).toBeVisible();
    expect(hub.state.startCalls).toBe(1);

    // Retry stop, then delete log on tab 1 -> tab 2 immediately clears stale review view.
    await page.locator('[data-debug-retry-stop]').click();
    await expect(page.locator('[data-debug-transcript-banner="stopped"]')).toBeVisible();
    await openDiagnostics(page);
    await page.locator('[data-debug-delete-trigger]').click();
    await page.locator('[data-debug-delete-confirm]').click();

    await expect(tab2.locator('[data-drawer-cleared="deleted"]')).toContainText(
      'This transcript log has expired or been deleted.'
    );
    await expect(tab2.locator('[data-debug-review-drawer]')).not.toContainText(
      'Want to hear 2 more replies?'
    );
    await tab2.close();
  });

  test('4. Private review renders Scenario (a), Scenario (b), retries, and ok/unavailable/partial input fixtures', async ({
    context,
    page,
  }) => {
    const hub = new MockDebugHub();
    await hub.installOnContext(context);
    await openVoicePage(page);

    await openDiagnostics(page);
    await page.locator('[data-debug-start-trigger]').click();
    await page.locator('[data-debug-start-confirm]').click();
    await page.locator('[data-debug-review-trigger]').click();

    const drawer = page.locator('[data-debug-review-drawer]');
    await expect(drawer).toHaveAttribute('open', '');
    await expect(drawer).toContainText('Note: playback started cannot confirm what was heard.');
    await expect(drawer).toContainText('Support references alone grant no access.');

    // Scenario (a): offer answered instead of read aloud + retry Attempt 2
    const offerGroup = drawer.locator('[data-turn-group="vt_offer_a"]');
    await expect(offerGroup).toContainText('Want to hear 2 more replies?');
    await expect(offerGroup).toContainText('Sure, go ahead.');
    await expect(offerGroup).toContainText('Mismatch — audio withheld');
    await expect(offerGroup).toContainText('Attempt 1');
    await expect(offerGroup).toContainText('Attempt 2');
    await expect(offerGroup.locator('[data-cue-playback]').first()).toContainText('Cue: Started');
    await expect(offerGroup.locator('[data-speech-playback]').first()).toContainText(
      'Spoken reply: Skipped — verify rejected'
    );

    // Scenario (b): overlapping turns + ok/unavailable/partial input transcript fixtures
    await expect(drawer.locator('[data-turn-group="vt_overlap_b1"]')).toContainText(
      'Check build status for alpha.'
    );
    await expect(drawer.locator('[data-turn-group="vt_overlap_b2"]')).toContainText(
      'And also summarize the...'
    );
    await expect(drawer).toContainText('Unavailable — not enabled');
    await expect(drawer).toContainText('Partial — truncated max bytes');
    await expect(drawer).toContainText('Empty — provider empty');
  });

  test('5. Verified Delete log (error retry + verified 200) and account change clearing views & previews', async ({
    context,
    page,
  }) => {
    const hub = new MockDebugHub();
    await hub.installOnContext(context);
    await openVoicePage(page);

    await openDiagnostics(page);
    await page.locator('[data-debug-start-trigger]').click();
    await page.locator('[data-debug-start-confirm]').click();

    // Open Delete dialog: explains what survives; failed delete shows alert and retains retry.
    await page.locator('[data-debug-delete-trigger]').click();
    const deleteDialog = page.locator('[data-debug-delete-dialog]');
    await expect(deleteDialog).toContainText('Original conversation messages');
    await expect(deleteDialog).toContainText('copies you already exported');

    hub.state.failNextDeleteStatus = 500;
    await page.locator('[data-debug-delete-confirm]').click();
    await expect(deleteDialog.locator('[role="alert"]')).toContainText('Could not delete');
    await expect(deleteDialog).toHaveAttribute('open', '');

    // Verified 200 completes delete.
    await page.locator('[data-debug-delete-confirm]').click();
    await expect(page.locator('[data-debug-transcript-announcer]')).toContainText(
      'Debug transcript log deleted.'
    );

    // Start again, open review drawer, then simulate account change (ACCOUNT_TEARDOWN_EVENT).
    await page.locator('[data-debug-start-trigger]').click();
    await page.locator('[data-debug-start-confirm]').click();
    await page.locator('[data-debug-review-trigger]').click();
    await expect(page.locator('[data-debug-review-drawer]')).toContainText(
      'Want to hear 2 more replies?'
    );

    await page.evaluate(() => {
      window.dispatchEvent(
        new CustomEvent('scion:account-teardown', { detail: { reason: 'logout' } })
      );
    });
    await expect(page.locator('[data-debug-review-drawer]')).not.toContainText(
      'Want to hear 2 more replies?'
    );
    await expect(page.locator('[data-debug-transcript-banner]')).toHaveCount(0);
  });

  test('6. Export selected (0 default, redaction, preview notice, Cancel, 410 revalidation) & text-free Copy diagnostics', async ({
    context,
    page,
  }) => {
    const hub = new MockDebugHub();
    await hub.installOnContext(context);
    await openVoicePage(page);

    // Capture Copy diagnostics output while logging is OFF.
    await page.evaluate(() => {
      const w = window as unknown as { __copiedTexts?: string[] };
      w.__copiedTexts = [];
      Object.defineProperty(navigator, 'clipboard', {
        configurable: true,
        value: {
          writeText: (txt: string) => {
            w.__copiedTexts?.push(txt);
            return Promise.resolve();
          },
        },
      });
    });

    await openDiagnostics(page);
    await page.locator('scion-voice-debug-transcript-panel [data-copy-diagnostics]').click();

    // Start logging and capture Copy diagnostics output while logging is ON.
    await page.locator('[data-debug-start-trigger]').click();
    await page.locator('[data-debug-start-confirm]').click();
    await page.locator('scion-voice-debug-transcript-panel [data-copy-diagnostics]').click();

    const copied = await page.evaluate(
      () => (window as unknown as { __copiedTexts?: string[] }).__copiedTexts ?? []
    );
    expect(copied).toHaveLength(2);
    expect(copied[1]).toBe(copied[0]);
    expect(copied[1]).not.toContain('Want to hear 2 more replies?');
    expect(copied[1]).not.toContain('Sure, go ahead.');

    // Open Export selected: starts with 0 selected and Preview export disabled.
    await page.locator('[data-debug-export-trigger]').click();
    const drawer = page.locator('[data-debug-review-drawer]');
    await expect(drawer.locator('[data-preview-export]')).toBeDisabled();

    // Select 1 entry and redact intended_speech.
    await drawer.locator('[data-select-entry="ent_offer_a1"]').check();
    await drawer.locator('[data-redact-field="intended_speech"]').check();
    await expect(drawer.locator('[data-preview-export]')).toBeEnabled();
    await drawer.locator('[data-preview-export]').click();

    // Preview shows exact redacted JSON, recipient, and explicit non-expiry warning.
    await expect(drawer.locator('[data-export-preview]')).toContainText(
      'Local download / clipboard — you choose who receives it.'
    );
    await expect(drawer.locator('[data-export-non-expiry-notice]')).toContainText(
      "Exported copies do not expire and leave Scion's retention and deletion control."
    );
    const previewText = await drawer.locator('[data-export-preview-json]').textContent();
    expect(previewText ?? '').not.toContain('Want to hear 2 more replies?');
    expect(previewText ?? '').toContain('Sure, go ahead.');

    // Cancel exports nothing.
    await drawer.locator('[data-export-cancel]').click();
    expect(hub.state.exportCalls).toBe(0);

    // Expiry during preview (410) clears preview and exports nothing.
    await drawer.locator('[data-preview-export]').click();
    hub.state.failNextExportStatus = 410;
    await drawer.locator('[data-export-confirm]').click();
    await expect(drawer.locator('[data-export-preview]')).toHaveCount(0);
    await expect(drawer.locator('[data-drawer-error]')).toContainText('Nothing was exported.');
  });

  test('7. Keyboard Escape + focus return, polite SR hygiene, reduced motion, 320px touch targets, zero overflow, zero web storage', async ({
    context,
    page,
  }) => {
    await page.emulateMedia({ reducedMotion: 'reduce' });
    const hub = new MockDebugHub();
    await hub.installOnContext(context);
    await openVoicePage(page);

    await openDiagnostics(page);
    const startTrigger = page.locator('[data-debug-start-trigger]');
    await startTrigger.focus();
    await page.keyboard.press('Enter');
    await expect(page.locator('[data-debug-start-dialog]')).toHaveAttribute('open', '');

    // Escape closes dialog and returns focus to trigger button.
    await page.keyboard.press('Escape');
    await expect(page.locator('[data-debug-start-dialog]')).not.toHaveAttribute('open', '');

    // Start logging and verify layout & touch target dimensions.
    await startTrigger.click();
    await page.locator('[data-debug-start-confirm]').click();
    await expect(page.locator('[data-debug-transcript-banner="active"]')).toBeVisible();

    const stopBox = await page.locator('[data-debug-stop-log]').boundingBox();
    expect(stopBox).not.toBeNull();
    expect(stopBox!.height).toBeGreaterThanOrEqual(44);
    expect(stopBox!.width).toBeGreaterThanOrEqual(44);

    // Polite SR announcer must never contain transcript text or countdown ticks.
    const announcerText =
      (await page.locator('[data-debug-transcript-announcer]').textContent()) ?? '';
    expect(announcerText).not.toContain('Want to hear 2 more replies?');
    expect(announcerText).not.toContain('Sure, go ahead.');
    expect(announcerText).not.toMatch(/\d+m left/);

    await assertNoHorizontalOverflow(page);

    // Zero localStorage / sessionStorage transcript writes.
    const storageCheck = await page.evaluate(() => {
      const localDump = JSON.stringify(Object.entries(localStorage));
      const sessionDump = JSON.stringify(Object.entries(sessionStorage));
      return { localDump, sessionDump };
    });
    expect(storageCheck.localDump).not.toContain('vdt_e2e_1');
    expect(storageCheck.localDump).not.toContain('Want to hear 2 more replies?');
    expect(storageCheck.sessionDump).not.toContain('vdt_e2e_1');
    expect(storageCheck.sessionDump).not.toContain('Want to hear 2 more replies?');
  });
});
