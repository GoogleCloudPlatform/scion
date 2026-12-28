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

import { expect, test } from '@playwright/test';
import { installProactiveMockHub, makeSampleUpdate } from './mock-hub.js';

test.describe('Voice proactive updates — Stage 1 card-only UX', () => {
  test('Profile -> Voice: Account opt-in, separate This device card, Save/Cancel, reload persistence, 409 Reload & 500 Retry', async ({
    context,
  }) => {
    const hub = await installProactiveMockHub(context);
    const page = await context.newPage();

    await page.goto('/profile/voice', { waitUntil: 'domcontentloaded' });
    await page.locator('scion-profile-voice-proactive').waitFor();

    // Account section renders; Allow this device lives inside Delivery mode (disabled for Cards only).
    const accountCard = page.locator('[data-section="proactive-account"]');
    const deviceCard = page.locator('[data-section="proactive-device"]');
    await expect(accountCard).toBeVisible();
    await expect(deviceCard).toBeVisible();
    await expect(page.locator('[data-device-allow-announcements]')).toBeDisabled();
    await expect(accountCard).toContainText(
      'Agents you allow can send you updates even if you haven’t spoken before.'
    );
    await expect(accountCard).toContainText('Select a verified time zone to enable quiet hours');
    await expect(deviceCard).toContainText('This device · Cards only');
    await expect(deviceCard).toContainText(
      'Applies only to this browser on this device. Never copied to other devices or accounts.'
    );

    // Zero horizontal overflow at both 1280x800 and 480x800.
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1
    );
    expect(overflow).toBe(false);

    // Toggle Account opt-in, then Cancel discards draft.
    const enableToggle = page.locator('[data-proactive-enabled]');
    await enableToggle.click();
    await expect(enableToggle).toBeChecked();
    await page.locator('[data-proactive-cancel]').click();
    await expect(enableToggle).not.toBeChecked();

    // Enable Account opt-in, pick All projects + verified timezone, fail once with 500 -> Retry -> Save succeeds.
    await enableToggle.click();
    await page.getByLabel('All projects').click();
    await page.locator('#proactive-quiet-tz').selectOption('America/New_York');
    await expect(page.locator('[data-proactive-tz-status]')).toContainText('Verified time zone');

    hub.failNextPrefsPutStatus = 500;
    await page.locator('[data-proactive-save]').click();
    await expect(page.locator('[data-proactive-account-error]')).toBeVisible();

    await page.locator('[data-proactive-account-error] button', { hasText: 'Retry' }).click();
    await expect(page.locator('[data-proactive-account-saved]')).toBeVisible();

    // Simulate concurrent edit -> 409 revision_conflict -> Reload settings.
    hub.prefs.revision = 99;
    hub.prefs.delivery_mode = 'spoken_when_eligible';
    await page.getByLabel('Cards only').click();
    await page.locator('[data-proactive-quiet-enabled]').click();
    await page.locator('[data-proactive-save]').click();
    await expect(page.locator('[data-proactive-account-conflict]')).toBeVisible();
    await page
      .locator('[data-proactive-account-conflict] button', { hasText: 'Reload settings' })
      .click();
    await expect(page.locator('[data-proactive-account-conflict]')).toBeHidden();
    await expect(page.getByLabel('Spoken on allowed devices')).toBeChecked();

    // Enable This device permission independently and verify reload persistence.
    await page.locator('[data-device-allow-announcements]').click();
    await expect(page.locator('[data-device-status-badge]')).toContainText('This device · Allowed');

    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('scion-profile-voice-proactive').waitFor();
    await expect(page.locator('[data-proactive-enabled]')).toBeChecked();
    await expect(page.locator('[data-device-allow-announcements]')).toBeChecked();
    await expect(page.locator('[data-device-status-badge]')).toContainText('This device · Allowed');
  });

  test('Voice -> Updates: count badge, Later, Dismiss + Undo, Mute source, Open thread, Stale banner & 409 refetch', async ({
    context,
  }) => {
    const decisionUpdate = makeSampleUpdate({
      id: '77777777-7777-4777-8777-777777777777',
      sender_agent_slug: 'Design',
      project_slug: 'Atlas',
      category: 'decision',
      decision_id: '88888888-8888-4888-8888-888888888888',
      summary: 'Approve the updated typography scale?',
      delivery_status: 'pending',
      cursor_seq: 11,
    });
    const hub = await installProactiveMockHub(context, {
      updates: [makeSampleUpdate(), decisionUpdate],
    });
    const page = await context.newPage();

    await page.goto('/voice?tab=updates', { waitUntil: 'domcontentloaded' });
    const panel = page.locator('scion-voice-updates-panel');
    await panel.waitFor();

    // Zero horizontal overflow.
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1
    );
    expect(overflow).toBe(false);

    // Viewing unseen cards sends mark_seen, drops unread count badge to 0, and keeps strictly 1 status region.
    await expect
      .poll(() => hub.actionRequests.filter((r) => r.body.action === 'mark_seen').length)
      .toBe(2);
    await expect(page.locator('[data-voice-strip-updates-badge]')).toBeHidden();
    await expect(panel.getByRole('status')).toHaveCount(1);
    await expect(panel.getByRole('status')).toHaveText('');

    // Tab keyboard accessibility: ArrowLeft switches to Requests, ArrowRight returns to Updates with ?tab=updates.
    const updatesTab = page.getByRole('tab', { name: /^Updates/ });
    const requestsTab = page.getByRole('tab', { name: 'Requests' });
    await updatesTab.focus();
    await page.keyboard.press('ArrowLeft');
    await expect(requestsTab).toHaveAttribute('aria-selected', 'true');
    await expect(requestsTab).toBeFocused();
    await page.keyboard.press('ArrowRight');
    await expect(updatesTab).toHaveAttribute('aria-selected', 'true');
    await expect(page).toHaveURL(/tab=updates/);

    const blockerCard = page.locator('[data-update-card="11111111-1111-4111-8111-111111111111"]');
    await expect(blockerCard).toContainText('Build · Atlas');
    await expect(blockerCard).toContainText('Blocker');
    await expect(blockerCard.locator('[data-update-status-badge]')).toContainText(
      'No auto-announcement'
    );
    await expect(blockerCard.locator('[data-action-mute-source]')).toContainText(
      'Mute updates from Build'
    );
    const scopeHint = blockerCard.locator('[data-card-action-scope]');
    await expect(scopeHint).toBeVisible();
    await expect(scopeHint).toHaveText(
      'Dismiss hides just this update. Mute stops future cards and announcements from this agent on all your devices.'
    );
    const scopeId = await scopeHint.getAttribute('id');
    expect(scopeId).toBeTruthy();
    await expect(blockerCard.locator('[data-action-dismiss]')).toHaveAttribute(
      'aria-describedby',
      scopeId!
    );
    await expect(blockerCard.locator('[data-action-mute-source]')).toHaveAttribute(
      'aria-describedby',
      scopeId!
    );

    const decCard = page.locator('[data-update-card="77777777-7777-4777-8777-777777777777"]');
    await expect(decCard.locator('[data-update-status-badge]')).toContainText(
      'Pending · No auto-announcement'
    );
    await expect(decCard.locator('[data-review-decision]')).toBeVisible();
    await expect(blockerCard.locator('[data-open-thread]')).toHaveAttribute(
      'href',
      /returnTo=%2Fvoice%3Ftab%3Dupdates/
    );

    // Later menu: open, Escape restores focus, then snooze 1 hour.
    const laterTrigger = blockerCard.locator('[data-later-trigger]');
    await laterTrigger.click();
    await expect(blockerCard.locator('[data-later-1h]')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(blockerCard.locator('[data-later-1h]')).toBeHidden();
    await laterTrigger.click();
    await blockerCard.locator('[data-later-1h]').click();
    await expect(blockerCard.locator('[data-update-status-badge]')).toContainText('Snoozed');

    // Dismiss + Undo restores card to card_only and keeps strictly 1 status region.
    await blockerCard.locator('[data-action-dismiss]').click();
    await expect(page.locator('[data-dismiss-toast]')).toContainText(
      'Update dismissed (this item only)'
    );
    await expect(panel.getByRole('status')).toHaveCount(1);
    await expect(blockerCard).toBeHidden();
    await page.locator('[data-undo-dismiss]').click();
    await expect(blockerCard).toBeVisible();
    await expect(blockerCard.locator('[data-update-status-badge]')).toContainText(
      'No auto-announcement'
    );

    // Mute updates from Build updates account muted_agent_ids, shows confirmation banner + /profile/voice link, and announces once.
    await blockerCard.locator('[data-action-mute-source]').click();
    await expect
      .poll(() => hub.prefs.muted_agent_ids)
      .toContain('33333333-3333-4333-8333-333333333333');
    const muteNotice = page.locator('[data-mute-source-notice]');
    await expect(muteNotice).toBeVisible();
    await expect(muteNotice).toContainText('Updates from Build (Atlas) muted on all your devices.');
    await expect(muteNotice.locator('[data-mute-manage-link]')).toHaveAttribute(
      'href',
      '/profile/voice'
    );
    await expect(muteNotice.locator('[data-mute-manage-link]')).toHaveText(
      'Manage in Profile → Voice'
    );
    await expect(panel.getByRole('status')).toHaveCount(1);
    await expect(panel.getByRole('status')).toHaveText(
      'Updates from Build (Atlas) muted on all your devices.'
    );

    // 409 conflict on action refetches and announces updated state via role="alert".
    const target = hub.updates.find((u) => u.id === '11111111-1111-4111-8111-111111111111')!;
    target.delivery_status = 'resolved';
    target.revision += 1;
    hub.failNextActionPostStatus = { status: 409, code: 'action_conflict' };
    await blockerCard.locator('[data-action-dismiss]').click();
    await expect(panel.getByRole('alert')).toContainText('Resolved');

    // Failed refresh retains loaded cards with Stale · Retry banner and disables fresh-state actions.
    hub.failNextUpdatesGetStatus = 503;
    await page.locator('[data-updates-refresh]').click();
    await expect(page.locator('[data-updates-stale-banner]')).toContainText('Stale');
    await expect(decCard).toBeVisible();
    await expect(decCard.locator('[data-action-dismiss]')).toBeDisabled();
    await expect(decCard.locator('[data-later-trigger]')).toBeDisabled();
    await expect(decCard.locator('[data-action-play]')).toBeDisabled();
    await expect(decCard.locator('[data-action-mute-source]')).toBeDisabled();

    // Retry clears stale banner and re-enables actions.
    await page.locator('[data-updates-stale-retry]').click();
    await expect(page.locator('[data-updates-stale-banner]')).toBeHidden();
    await expect(decCard.locator('[data-action-dismiss]')).toBeEnabled();
  });

  test('Toolbar: cross-tab Mute sync + Retry sync on 500, System default output fallback, Listen here, polite count-only live region & reduced motion', async ({
    context,
  }) => {
    const hub = await installProactiveMockHub(context, { disableSetSinkId: true });
    const tabA = await context.newPage();
    const tabB = await context.newPage();

    await tabA.emulateMedia({ reducedMotion: 'reduce' });
    await tabA.goto('/voice?tab=updates', { waitUntil: 'domcontentloaded' });
    await tabB.goto('/voice?tab=updates', { waitUntil: 'domcontentloaded' });
    await tabA.locator('scion-voice-updates-panel').waitFor();
    await tabB.locator('scion-voice-updates-panel').waitFor();

    // Without setSinkId, output selector shows disabled "System default output" with tooltip.
    const outputSelect = tabA.locator('[data-voice-output-select]');
    await expect(outputSelect).toBeDisabled();
    await expect(outputSelect).toContainText('System default output');
    await expect(outputSelect).toHaveAttribute('title', /does not support selecting/i);

    // Mute updates on this device syncs across tabs immediately; 500 shows "Muted here · Retry sync".
    hub.failNextDevicePutStatus = 500;
    const muteA = tabA
      .locator('[data-voice-toolbar-strip]')
      .getByRole('button', { name: 'Mute updates on this device' });
    await muteA.click();

    await expect(
      tabA
        .locator('[data-voice-toolbar-strip]')
        .getByRole('button', { name: 'Mute updates on this device', pressed: true })
    ).toBeVisible();
    await expect(
      tabB
        .locator('[data-voice-toolbar-strip]')
        .getByRole('button', { name: 'Mute updates on this device', pressed: true })
    ).toBeVisible();
    await expect(tabA.locator('[data-voice-strip-retry-sync]')).toContainText(
      'Muted here · Retry sync'
    );
    await expect(tabB.locator('[data-voice-strip-retry-sync]')).toContainText(
      'Muted here · Retry sync'
    );

    // Retry sync succeeds and clears the badge on both tabs.
    await tabA.locator('[data-voice-strip-retry-sync]').click();
    await expect(tabA.locator('[data-voice-strip-retry-sync]')).toBeHidden();
    await expect(tabB.locator('[data-voice-strip-retry-sync]')).toBeHidden();

    // Unmute, enable device permission, simulate connected session + sibling tab playback claim -> Listen here.
    await muteA.click();
    await expect(
      tabA
        .locator('[data-voice-toolbar-strip]')
        .getByRole('button', { name: 'Mute updates on this device', pressed: false })
    ).toBeVisible();
    await tabA.evaluate(`(async () => {
      const [{ getVoiceProactiveStore }, { publishVoiceChromeSnapshot }] = await Promise.all([
        import('/src/client/voice-proactive.ts'),
        import('/src/client/voice-events.ts'),
      ]);
      const st = getVoiceProactiveStore();
      st.applyDevicePermissionFromServer(
        {
          owner_user_id: 'user-1',
          installation_id: st.getState().installationId,
          device_label: 'This device',
          allow_announcements: true,
          muted: false,
          revision: st.getState().deviceRevision + 1,
        },
        true
      );
      publishVoiceChromeSnapshot({
        micState: 'mic_off',
        connectionState: 'connected',
        localListening: false,
        pendingReplyCount: 0,
        playbackActive: false,
        errorMessage: null,
      });
      st.setPlaybackOwnerElsewhere(true);
    })()`);
    const listenHereBtn = tabA.locator('[data-voice-listen-here]');
    await expect(listenHereBtn).toBeVisible();
    await expect(listenHereBtn).toHaveText('Listen here');
    await listenHereBtn.click();
    await expect(listenHereBtn).toBeHidden();

    // Incoming update via real SSE wake announces polite count-only change without full summary or stealing focus.
    const updatesTabBtn = tabA.locator('[data-voice-tab="updates"]');
    await updatesTabBtn.focus();
    await expect(updatesTabBtn).toBeFocused();
    hub.pushNewUpdate({
      sender_agent_slug: 'QA',
      summary: 'Do not spam this verbose summary into aria-live',
    });
    await hub.emitSseWake(tabA, 'update_changed');
    const liveRegion = tabA.locator('[data-updates-live-region]');
    await expect(liveRegion).toHaveText('1 new agent update');
    await expect(liveRegion).not.toContainText('verbose summary');
    await expect(updatesTabBtn).toBeFocused();
    await expect(tabA.locator('scion-voice-updates-panel').getByRole('status')).toHaveCount(1);

    await tabB.close();
  });

  test('Pagination: >50 non-archived rows display and count newest unseen row on initial load and SSE wake', async ({
    context,
  }) => {
    const manyUpdates = Array.from({ length: 55 }, (_, i) => {
      const n = i + 1;
      return makeSampleUpdate({
        id: `aaaa0000-0000-4000-8000-${String(n).padStart(12, '0')}`,
        source_key: `message:bulk-${n}`,
        source_message_id: `bulk-${n}`,
        sender_agent_slug: `Build-${n}`,
        summary: `Update summary #${n}`,
        cursor_seq: n,
        created_at: new Date(Date.UTC(2026, 11, 23, 13, 0, n)).toISOString(),
        seen_at: n <= 50 ? '2026-12-23T13:00:00Z' : null,
        delivery_status: 'card_only',
      });
    });

    const hub = await installProactiveMockHub(context, { updates: manyUpdates });
    hub.cursorSeq = 55;
    const page = await context.newPage();

    // Open /voice on Requests tab first so toolbar unread count reflects all 5 unseen rows past row 50.
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await page.locator('scion-page-voice').waitFor();
    await expect(page.locator('[data-voice-strip-updates-badge]')).toContainText('5 updates');

    // Switch to Updates tab: newest row (Build-55) is displayed at the top, and unseen rows get marked seen.
    await page.getByRole('tab', { name: /^Updates/ }).click();
    await page.locator('scion-voice-updates-panel').waitFor();
    const newestCard = page.locator('[data-update-card="aaaa0000-0000-4000-8000-000000000055"]');
    await expect(newestCard).toBeVisible();
    await expect(newestCard).toContainText('Build-55');
    await expect(page.locator('[data-voice-strip-updates-badge]')).toBeHidden();

    // Push row 56 via real SSE wake: displayed immediately and polite count-only live region updates.
    hub.pushNewUpdate({
      sender_agent_slug: 'Build-56',
      summary: 'Fresh update after multi-page load',
    });
    await hub.emitSseWake(page, 'update_changed');
    await expect(page.locator('[data-voice-updates-list]')).toContainText('Build-56');
    await expect(page.locator('[data-updates-live-region]')).toHaveText('1 new agent update');
  });

  test('Mute scope copy: long names wrap without overflow, missing metadata falls back, distinct statuses & no notice on mute failure', async ({
    context,
  }) => {
    const longAgent = 'very-long-continuous-release-verification-agent-name-without-spaces';
    const longProject = 'enterprise-platform-observability-pipeline-project-slug';
    const longCardUpdate = makeSampleUpdate({
      id: '22222222-2222-4222-8222-222222222221',
      sender_agent_slug: longAgent,
      project_slug: longProject,
      delivery_status: 'catch_up',
      cursor_seq: 11,
    });
    const missingMetaUpdate = makeSampleUpdate({
      id: '22222222-2222-4222-8222-222222222222',
      sender_agent_slug: '',
      project_slug: '',
      delivery_status: 'card_only',
      cursor_seq: 12,
    });
    const unknownStatusUpdate = makeSampleUpdate({
      id: '22222222-2222-4222-8222-222222222223',
      sender_agent_slug: 'QA',
      project_slug: 'Orion',
      delivery_status: 'unrecognized_status' as never,
      cursor_seq: 13,
    });
    const hub = await installProactiveMockHub(context, {
      updates: [longCardUpdate, missingMetaUpdate, unknownStatusUpdate],
    });
    const page = await context.newPage();

    await page.goto('/voice?tab=updates', { waitUntil: 'domcontentloaded' });
    const panel = page.locator('scion-voice-updates-panel');
    await panel.waitFor();

    // Distinct status badges.
    const longCard = page.locator('[data-update-card="22222222-2222-4222-8222-222222222221"]');
    const missingCard = page.locator('[data-update-card="22222222-2222-4222-8222-222222222222"]');
    const unknownCard = page.locator('[data-update-card="22222222-2222-4222-8222-222222222223"]');

    await expect(longCard.locator('[data-update-status-badge]')).toContainText('Catch-up');
    await expect(missingCard.locator('[data-update-status-badge]')).toContainText(
      'No auto-announcement'
    );
    await expect(unknownCard.locator('[data-update-status-badge]')).toContainText('Status unknown');

    // Missing metadata falls back cleanly to "this agent".
    await expect(missingCard.locator('[data-action-mute-source]')).toContainText(
      'Mute updates from this agent'
    );
    await expect(missingCard.locator('[data-card-action-scope]')).toBeVisible();

    // Long agent & project names wrap cleanly without horizontal overflow (including at 480px mobile).
    const longMuteBtn = longCard.locator('[data-action-mute-source]');
    await expect(longMuteBtn).toContainText(`Mute updates from ${longAgent}`);
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1
    );
    expect(overflow).toBe(false);
    const cardBox = await longCard.boundingBox();
    const btnBox = await longMuteBtn.boundingBox();
    expect(cardBox).toBeTruthy();
    expect(btnBox).toBeTruthy();
    expect(btnBox!.x + btnBox!.width).toBeLessThanOrEqual(cardBox!.x + cardBox!.width + 1);

    // Mute failure shows no success notice and does not announce success.
    hub.failNextActionPostStatus = { status: 409, code: 'action_conflict' };
    await missingCard.locator('[data-action-mute-source]').click();
    await expect(panel.getByRole('alert')).toBeVisible();
    await expect(page.locator('[data-mute-source-notice]')).toBeHidden();
    await expect(panel.getByRole('status')).toHaveText('');
  });
});
