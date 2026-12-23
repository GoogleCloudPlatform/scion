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

import { BASE_TIME, connectVoice, installMockContinuityHub, openVoice } from './mock-hub.js';

test.describe('Voice Mode Continuity Acceptance (ptone/scion#12550)', () => {
  test('1. Failover mid-send reconciles accepted intent with zero duplicate send and mic stays off', async ({
    page,
  }) => {
    const hub = await installMockContinuityHub(page, { playbackOwner: true });
    await openVoice(page, hub, { claimPlayback: true });

    // Hub A commits pre-dispatch intent, then dies before tool.result arrives.
    hub.send({
      type: 'turn.committed',
      request_id: 'req-failover-accepted',
      utterance_id: 'utt-failover-1',
      stage: 'committed',
      created_at: new Date().toISOString(),
    });

    const intentCard = page.locator('[data-continuity-intent="req-failover-accepted"]');
    await expect(intentCard).toBeVisible();
    await expect(intentCard).toContainText('Still checking delivery');

    // Simulate Hub A crash / network drop.
    hub.drop();
    await expect(page.locator('.state-pill')).toContainText('Mic off');

    // Reconnect to simulated Hub B returning reconciled accepted intent.
    hub.unresolvedIntentsOnReady = [
      {
        request_id: 'req-failover-accepted',
        utterance_id: 'utt-failover-1',
        stage: 'accepted',
        target_agent_slug: 'atlas',
        target_project_slug: 'release',
        message_id: 'msg-persisted-100',
        created_at: BASE_TIME,
        reconcile_deadline_at: '2026-12-23T22:00:30Z',
      },
    ];
    await connectVoice(page, hub);

    // Intent card settles into a single accepted dispatch card; zero automatic input.start/end.
    await expect(intentCard).toHaveCount(0);
    const dispatch = page.locator('[data-dispatch-message-id="msg-persisted-100"]');
    await expect(dispatch).toBeVisible();
    await expect(dispatch).toContainText('Sent to atlas');
    await expect(page.locator('.state-pill')).toContainText('Mic off');
    expect(hub.received.filter((m) => m.type === 'input.start')).toHaveLength(0);
    expect(hub.received.filter((m) => m.type === 'input.end')).toHaveLength(0);
  });

  test('2. Unconfirmed send past 30s deadline shows unified copy and 5m duplicate warning', async ({
    page,
  }) => {
    const hub = await installMockContinuityHub(page, { playbackOwner: true });
    const expiredCreatedAt = new Date(Date.now() - 40_000).toISOString();
    const expiredDeadlineAt = new Date(Date.now() - 10_000).toISOString();
    hub.unresolvedIntentsOnReady = [
      {
        request_id: 'req-unconfirmed-1',
        utterance_id: 'utt-unconfirmed-1',
        stage: 'dispatching',
        target_agent_slug: 'atlas',
        created_at: expiredCreatedAt,
        reconcile_deadline_at: expiredDeadlineAt,
      },
    ];

    await openVoice(page, hub);

    const intentCard = page.locator('[data-continuity-intent="req-unconfirmed-1"]');
    await expect(intentCard).toBeVisible();
    await expect(intentCard).toHaveAttribute('data-intent-stage', 'unconfirmed');
    await expect(intentCard).toHaveAttribute('role', 'alert');
    await expect(intentCard).toContainText(
      'Delivery unconfirmed. It may or may not have been sent. Check the conversation before sending again.'
    );

    const dupWarning = page.locator('[data-duplicate-send-warning="true"]');
    await expect(dupWarning).toBeVisible();
    await expect(dupWarning).toHaveAttribute('role', 'alert');
    await expect(dupWarning).toContainText(
      'A previous message may have already been sent. Check the conversation to avoid duplicates.'
    );
  });

  test('3. Two-tab playback ownership: Listen here takeover and non-stealing remote loss', async ({
    page,
  }) => {
    const hub = await installMockContinuityHub(page, {
      playbackOwner: false,
      playbackLeaseGeneration: 3,
    });
    await openVoice(page, hub, { claimPlayback: false });

    const pill = page.locator('[data-playback-pill]');
    await expect(pill).toBeVisible();
    await expect(pill).toHaveAttribute('data-playback-owner', 'false');
    await expect(pill).toContainText('Audio playing on another tab or device');

    const listenHereBtn = page.locator('[data-listen-here]');
    await expect(listenHereBtn).toBeVisible();
    await expect(listenHereBtn).toContainText('Listen here');

    // Non-owner receives reply card: text card renders, zero auto-play.
    hub.send({
      type: 'reply.card',
      message_id: 'reply-non-owner-1',
      sender: 'atlas',
      project: 'release',
      summary: 'Checks finished.',
      arrival_seq: 1,
      playback_state: 'pending',
    });
    await expect(page.locator('[data-reply-card="reply-non-owner-1"]')).toBeVisible();

    // Click "Listen here" -> claims lease and keeps focus on status pill.
    await listenHereBtn.click();
    await expect(pill).toHaveAttribute('data-playback-owner', 'true');
    await expect(pill).toContainText('Audio active on this tab');
    await expect(listenHereBtn).toHaveCount(0);
    expect(
      hub.received.filter((m) => m.type === 'playback.claim' && m.action === 'claim')
    ).toHaveLength(1);

    // Focus Copy diagnostics button, then simulate remote takeover -> must NOT steal focus!
    const copyBtn = page.locator('[data-copy-diagnostics]');
    await copyBtn.focus();
    hub.send({
      type: 'playback.lease',
      owner: false,
      generation: 5,
      reason: 'taken_over',
      holder_label: 'another tab or device',
    });
    await expect(pill).toHaveAttribute('data-playback-owner', 'false');
    await expect(listenHereBtn).toBeVisible();
    await expect(copyBtn).toBeFocused();
    await expect(page.locator('[data-playback-lease-announcer]')).toContainText(
      'Audio moved to another tab or device.'
    );
  });

  test('4. Interrupted reply offers Play again without auto-play and activates via keyboard Enter', async ({
    page,
  }) => {
    const hub = await installMockContinuityHub(page, { playbackOwner: true });
    await openVoice(page, hub);

    hub.send({
      type: 'reply.card',
      message_id: 'reply-replay-1',
      sender: 'atlas',
      project: 'release',
      summary: 'Release candidate is ready.',
      arrival_seq: 1,
      playback_state: 'interrupted',
      replay_offered: true,
      prior_attempt: true,
    });

    const card = page.locator('[data-reply-card="reply-replay-1"]');
    await expect(card).toBeVisible();
    await expect(card).toHaveAttribute('data-replay-offered', '');
    await expect(page.locator('[data-reply-status="reply-replay-1"]')).toContainText('Interrupted');

    const playAgainBtn = page.locator('[data-reply-play-button="reply-replay-1"]');
    await expect(playAgainBtn).toHaveText('Play again');

    // Keyboard activation with Enter triggers card.action(selected).
    await playAgainBtn.focus();
    await page.keyboard.press('Enter');
    await expect
      .poll(
        () =>
          hub.received.filter(
            (m) =>
              m.type === 'card.action' &&
              m.action === 'selected' &&
              m.message_id === 'reply-replay-1'
          ).length
      )
      .toBe(1);
  });

  test('5. Storage unavailable shows explicit role="alert" banner and keeps existing cards readable', async ({
    page,
  }) => {
    const hub = await installMockContinuityHub(page, {
      continuityDegraded: true,
      initialHttpStatus: {
        status: 503,
        body: {
          code: 'storage_unavailable',
          message: 'Voice continuity storage is temporarily unavailable.',
          degraded_features: ['send_intent', 'reconciliation', 'playback_lease'],
        },
      },
      pendingReplies: [
        {
          messageId: 'reply-existing-1',
          senderAgentSlug: 'atlas',
          projectId: 'release',
          body: 'Existing reply stays readable.',
          state: 'pending',
          createdAt: BASE_TIME,
        },
      ],
    });
    await openVoice(page, hub);

    const degradedBanner = page.locator('[data-continuity-degraded="true"]');
    await expect(degradedBanner).toBeVisible();
    await expect(degradedBanner).toHaveAttribute('role', 'alert');
    await expect(degradedBanner).toContainText(
      'Voice continuity storage is temporarily unavailable. Sending messages and automatic audio playback are paused until storage recovers.'
    );
    await expect(page.locator('[data-reply-card="reply-existing-1"]')).toBeVisible();
  });

  test('6. Accessibility, reduced motion, zero horizontal overflow, and reload persistence', async ({
    page,
  }) => {
    await page.emulateMedia({ reducedMotion: 'reduce' });
    const hub = await installMockContinuityHub(page, {
      playbackOwner: false,
      playbackLeaseGeneration: 2,
      continuationId: 'vc_reload_persist_001',
    });
    await openVoice(page, hub);

    // Emit a checking intent so the spinner renders under reduced motion.
    hub.send({
      type: 'turn.committed',
      request_id: 'req-rm-1',
      stage: 'committed',
      created_at: new Date().toISOString(),
    });
    const indicator = page.locator('.continuity-checking-indicator');
    await expect(indicator).toBeVisible();
    const animationName = await indicator.evaluate((el) => getComputedStyle(el).animationName);
    expect(animationName).toBe('none');

    // Zero horizontal overflow at current viewport (1280x800 or 390x844).
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - document.documentElement.clientWidth
    );
    expect(overflow).toBeLessThanOrEqual(1);

    // Verify continuation_id persisted in sessionStorage across page reload, with mic off.
    const storedBefore = await page.evaluate(() =>
      window.sessionStorage.getItem('scion-voice-continuation-id')
    );
    expect(storedBefore).toBe('vc_reload_persist_001');

    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('scion-page-voice').waitFor();
    const storedAfter = await page.evaluate(() =>
      window.sessionStorage.getItem('scion-voice-continuation-id')
    );
    expect(storedAfter).toBe('vc_reload_persist_001');
    await expect(page.locator('.state-pill')).toContainText('Mic off');
    // Reload triggered GET /api/v1/voice/continuity with X-Voice-Continuation header.
    await expect
      .poll(() => hub.continuityRequests.some((r) => r.continuation === 'vc_reload_persist_001'))
      .toBe(true);
  });
});
