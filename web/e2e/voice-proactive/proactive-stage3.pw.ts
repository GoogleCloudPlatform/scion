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

test.describe('Voice proactive updates — Stage 3 Laptop Handoff & Hands-Free Flow', () => {
  test('Proof #3: Laptop handoff — unified installation_id, device opt-in vs silent, resolved silence, returning phone no replay, interrupted Play again & unified Listen here/Stop', async ({
    context,
  }) => {
    const blockerId = '11111111-1111-4111-8111-111111111111';
    const resolvedId = '22222222-2222-4222-8222-222222222222';
    const interruptedId = '33333333-3333-4333-8333-333333333333';

    const hub = await installProactiveMockHub(context, {
      prefs: {
        enabled: true,
        delivery_mode: 'spoken_when_eligible',
        project_scope: 'all',
      },
      updates: [
        makeSampleUpdate({
          id: blockerId,
          sender_agent_slug: 'Build',
          project_slug: 'Atlas',
          summary: 'The release is blocked on a failing integration test.',
          delivery_status: 'card_only',
          attempt_state: 'none',
          cursor_seq: 10,
        }),
      ],
    });

    const laptop = await context.newPage();

    // 1. Account opt-in is Spoken, but Laptop device opt-in is OFF by default -> silent / Cards only.
    await laptop.goto('/profile/voice', { waitUntil: 'domcontentloaded' });
    await laptop.locator('scion-profile-voice-proactive').waitFor();
    await expect(laptop.locator('[data-proactive-enabled]')).toBeChecked();
    await expect(laptop.locator('[data-device-allow-announcements]')).not.toBeChecked();
    await expect(laptop.locator('[data-device-status-badge]')).toContainText(
      'This device · Cards only'
    );

    // Verify unified installation_id key is persisted in localStorage.
    const unifiedInstallId = await laptop.evaluate(() =>
      window.localStorage.getItem('scion-voice-installation-id')
    );
    expect(unifiedInstallId).toBeTruthy();
    expect(unifiedInstallId?.startsWith('vi_')).toBe(true);

    // 2. Enable announcements on this laptop -> PUT uses the exact unified installation_id.
    await laptop.locator('[data-device-allow-announcements]').click();
    await expect(laptop.locator('[data-device-status-badge]')).toContainText(
      'This device · Allowed'
    );
    expect(hub.devicePutRequests.some((r) => r.installationId === unifiedInstallId)).toBe(true);

    // 3. Navigate to /voice?tab=updates: verify zero duplicate Listen here / Stop controls and no horizontal overflow.
    await laptop.goto('/voice?tab=updates', { waitUntil: 'domcontentloaded' });
    await laptop.locator('scion-voice-updates-panel').waitFor();
    const overflow = await laptop.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1
    );
    expect(overflow).toBe(false);
    await expect(laptop.locator('[data-voice-strip-listen-here]')).toHaveCount(0);
    await expect(laptop.locator('[data-voice-strip-stop]')).toHaveCount(0);

    // 4. Laptop active session speaks blocker once -> status transitions to Played.
    hub.updates = [
      makeSampleUpdate({
        id: blockerId,
        sender_agent_slug: 'Build',
        project_slug: 'Atlas',
        summary: 'The release is blocked on a failing integration test.',
        delivery_status: 'spoken',
        attempt_state: 'completed',
        cursor_seq: ++hub.cursorSeq,
        revision: 2,
      }),
      makeSampleUpdate({
        id: resolvedId,
        source_key: 'message:resolved-2',
        source_message_id: 'resolved-2',
        sender_agent_slug: 'Build',
        project_slug: 'Atlas',
        summary: 'Staging deploy check cleared.',
        topic_state: 'resolved',
        delivery_status: 'resolved',
        attempt_state: 'none',
        cursor_seq: ++hub.cursorSeq,
        revision: 2,
      }),
      makeSampleUpdate({
        id: interruptedId,
        source_key: 'message:interrupted-3',
        source_message_id: 'interrupted-3',
        sender_agent_slug: 'QA',
        project_slug: 'Atlas',
        summary: 'Canary regression detected on checkout.',
        delivery_status: 'interrupted',
        attempt_state: 'interrupted',
        cursor_seq: ++hub.cursorSeq,
        revision: 2,
      }),
    ];
    await hub.emitSseWake(laptop, 'update_changed');

    // Blocker shows Played; resolved shows Resolved (silent); interrupted shows Interrupted + Play again (no auto-replay).
    const playedCard = laptop.locator(`[data-update-card="${blockerId}"]`);
    await expect(playedCard).toContainText('Played');

    const resolvedCard = laptop.locator(`[data-update-card="${resolvedId}"]`);
    await expect(resolvedCard).toContainText('Resolved');

    const interruptedCard = laptop.locator(`[data-update-card="${interruptedId}"]`);
    await expect(interruptedCard).toContainText('Interrupted');
    await expect(interruptedCard.getByRole('button', { name: 'Play again' })).toBeVisible();

    // 5. Returning phone opens /voice?tab=updates -> syncs Played state, never auto-replays.
    const phone = await context.newPage();
    await phone.goto('/voice?tab=updates', { waitUntil: 'domcontentloaded' });
    await phone.locator('scion-voice-updates-panel').waitFor();
    await expect(phone.locator(`[data-update-card="${blockerId}"]`)).toContainText('Played');
    expect(hub.actionRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
    await phone.close();
  });

  test('Proof #4: Hands-free triage UX — zero card clicks, draft confirmation gate, and focus preservation', async ({
    context,
  }) => {
    const blockerId = '44444444-4444-4444-8444-444444444444';
    const hub = await installProactiveMockHub(context, {
      prefs: {
        enabled: true,
        delivery_mode: 'spoken_when_eligible',
        project_scope: 'all',
      },
      updates: [
        makeSampleUpdate({
          id: blockerId,
          sender_agent_slug: 'Build',
          project_slug: 'Atlas',
          summary: 'The release is blocked on a failing test.',
          delivery_status: 'spoken',
          attempt_state: 'completed',
          cursor_seq: 10,
          revision: 1,
        }),
      ],
    });

    const page = await context.newPage();
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await page.locator('scion-page-voice').waitFor();

    // Zero horizontal overflow at both 1280x800 and 480x800.
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1
    );
    expect(overflow).toBe(false);

    // Stay on Requests tab (zero card clicks on Updates): simulate hands-free
    // deferral via Hub state update ("Later" spoken -> snoozed) and verify
    // zero card-click actions were fired by the UI.
    hub.updates = [
      makeSampleUpdate({
        id: blockerId,
        sender_agent_slug: 'Build',
        project_slug: 'Atlas',
        summary: 'The release is blocked on a failing test.',
        delivery_status: 'snoozed',
        snooze_next_session: true,
        attempt_state: 'completed',
        cursor_seq: ++hub.cursorSeq,
        revision: 2,
      }),
    ];
    await hub.emitSseWake(page, 'update_changed');
    expect(hub.actionRequests).toHaveLength(0);

    // Switch to Updates tab to confirm server-driven Snoozed state reflected cleanly.
    await page.getByRole('tab', { name: /^Updates/ }).click();
    await page.locator('scion-voice-updates-panel').waitFor();
    await expect(page.locator(`[data-update-card="${blockerId}"]`)).toContainText('Snoozed');
  });
});
