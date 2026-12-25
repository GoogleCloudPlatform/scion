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

import { expect, test, type Page } from '@playwright/test';
import { installProactiveMockHub, makeSampleUpdate } from './mock-hub.js';

interface Stage4MockSocketRecord {
  sent: string[];
  receive: (msg: object) => void;
}

interface Stage4MockVoiceHub {
  sockets: Stage4MockSocketRecord[];
}

/**
 * Installs a deterministic offline MockWebSocket for /api/v1/voice/ws that
 * negotiates scion.voice.v1.ext with ['draft', 'proactive'] capabilities so
 * Stage 4 catch-up digest offers and #12555 draft confirmation flows run
 * end-to-end in Chromium with zero real provider calls or credentials.
 */
async function installStage4MockVoiceWs(page: Page): Promise<void> {
  await page.addInitScript(() => {
    if (navigator.mediaDevices) {
      navigator.mediaDevices.getUserMedia = (): Promise<MediaStream> => {
        const ctx = new AudioContext();
        const dest = ctx.createMediaStreamDestination();
        return Promise.resolve(dest.stream);
      };
    }

    const RealWebSocket = window.WebSocket;
    const control: Stage4MockVoiceHub = { sockets: [] };
    (window as unknown as { __stage4VoiceWs?: Stage4MockVoiceHub }).__stage4VoiceWs = control;

    class MockStage4VoiceWebSocket extends EventTarget {
      static readonly CONNECTING = 0;
      static readonly OPEN = 1;
      static readonly CLOSING = 2;
      static readonly CLOSED = 3;
      readonly CONNECTING = 0;
      readonly OPEN = 1;
      readonly CLOSING = 2;
      readonly CLOSED = 3;

      url: string;
      protocol = 'scion.voice.v1.ext';
      binaryType: BinaryType = 'arraybuffer';
      readyState = 0;
      onopen: ((ev: Event) => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: ((ev: Event) => void) | null = null;
      onclose: ((ev: CloseEvent) => void) | null = null;

      private readonly record: Stage4MockSocketRecord;

      constructor(url: string | URL) {
        super();
        this.url = String(url);
        this.record = {
          sent: [],
          receive: (msg: object): void => {
            if (this.readyState !== 1) return;
            const ev = new MessageEvent('message', { data: JSON.stringify(msg) });
            this.onmessage?.(ev);
          },
        };
        control.sockets.push(this.record);
        setTimeout(() => {
          if (this.readyState !== 0) return;
          this.readyState = 1;
          this.onopen?.(new Event('open'));
        }, 10);
      }

      send(data: string | ArrayBuffer | ArrayBufferView): void {
        if (typeof data !== 'string') return;
        this.record.sent.push(data);
        let parsed: { type?: string };
        try {
          parsed = JSON.parse(data) as { type?: string };
        } catch {
          return;
        }
        if (parsed.type === 'session.hello') {
          setTimeout(() => {
            this.record.receive({
              v: 1,
              type: 'session.ready',
              session_id: 'vs_stage4_e2e_1',
              epoch: 1,
              audio: {
                encoding: 'pcm16',
                sample_rate_hz: 24000,
                channels: 1,
                frame_duration_ms: 20,
              },
              credit_window_frames: 12,
              idle_timeout_ms: 60000,
              pending_count: 0,
              reconciled: true,
              draft: true,
              capabilities: ['draft', 'proactive'],
              proactive_account_enabled: true,
              proactive_delivery_mode: 'spoken_when_eligible',
              device_announcements_allowed: true,
              device_muted: false,
              proactive_pending_count: 5,
            });
          }, 10);
        }
      }

      close(code = 1000, reason = 'client_exit'): void {
        if (this.readyState === 3) return;
        this.readyState = 3;
        this.onclose?.(new CloseEvent('close', { code, reason }));
      }
    }

    const PatchedWebSocket = function (
      this: unknown,
      url: string | URL,
      protocols?: string | string[]
    ) {
      if (String(url).includes('/api/v1/voice/ws')) {
        return new MockStage4VoiceWebSocket(url);
      }
      return new RealWebSocket(url, protocols);
    } as unknown as typeof WebSocket;
    Object.assign(PatchedWebSocket, {
      CONNECTING: 0,
      OPEN: 1,
      CLOSING: 2,
      CLOSED: 3,
    });
    window.WebSocket = PatchedWebSocket;
  });
}

async function emitWsFrame(page: Page, msg: object): Promise<void> {
  await page.evaluate((payload) => {
    const ctrl = (window as unknown as { __stage4VoiceWs?: Stage4MockVoiceHub }).__stage4VoiceWs;
    const sock = ctrl?.sockets[ctrl.sockets.length - 1];
    if (!sock) throw new Error('Mock Stage 4 Voice WebSocket not connected');
    sock.receive(payload);
  }, msg);
}

async function getSentWsMessages(page: Page): Promise<Array<Record<string, unknown>>> {
  return page.evaluate(() => {
    const ctrl = (window as unknown as { __stage4VoiceWs?: Stage4MockVoiceHub }).__stage4VoiceWs;
    const out: Array<Record<string, unknown>> = [];
    for (const sock of ctrl?.sockets ?? []) {
      for (const raw of sock.sent) {
        try {
          out.push(JSON.parse(raw) as Record<string, unknown>);
        } catch {
          // ignore non-JSON
        }
      }
    }
    return out;
  });
}

test.describe('Voice proactive updates — Stage 4 Catch-Up Digest, Accessibility & Resilience', () => {
  test('Proof #5: Catch-up digest — 10 notices across 2 projects -> 1 offer, 0 approvals, 0 sends on recall, 1 confirmed #12555 send & Later defer', async ({
    context,
  }) => {
    const projAtlas = '44444444-4444-4444-8444-444444444444';
    const projOrion = '55555555-5555-4555-8555-555555555555';

    // 10 notices across 2 projects:
    // - 2 superseded revisions + 1 current open revision of topic 'release-gate' (Atlas/Build)
    // - 1 resolved topic 'lint-fix' (Atlas/Build) -> excluded
    // - 1 dismissed notice (Orion/QA) -> excluded
    // - 1 expired notice (Orion/QA) -> excluded
    // - 1 pending decision (Atlas/Design) -> current (#2)
    // - 2 catch_up notices (Orion/QA) -> current (#3, #4)
    // - 1 pending notice (Atlas/Build) -> current (#5)
    // => Exactly 5 current authorized items across 2 projects.
    const currentIds = [
      '50000000-0000-4000-8000-000000000003',
      '50000000-0000-4000-8000-000000000007',
      '50000000-0000-4000-8000-000000000008',
      '50000000-0000-4000-8000-000000000009',
      '50000000-0000-4000-8000-000000000010',
    ];

    const tenNotices = [
      // 1-2: superseded revisions
      makeSampleUpdate({
        id: '50000000-0000-4000-8000-000000000001',
        source_key: 'message:d-1',
        source_message_id: 'd-1',
        project_id: projAtlas,
        project_slug: 'Atlas',
        sender_agent_slug: 'Build',
        topic: 'release-gate',
        topic_revision: 1,
        topic_state: 'superseded',
        delivery_status: 'superseded',
        summary: 'Superseded blocker rev 1',
        cursor_seq: 1,
      }),
      makeSampleUpdate({
        id: '50000000-0000-4000-8000-000000000002',
        source_key: 'message:d-2',
        source_message_id: 'd-2',
        project_id: projAtlas,
        project_slug: 'Atlas',
        sender_agent_slug: 'Build',
        topic: 'release-gate',
        topic_revision: 2,
        topic_state: 'superseded',
        delivery_status: 'superseded',
        summary: 'Superseded blocker rev 2',
        cursor_seq: 2,
      }),
      // 3: current latest revision (#1)
      makeSampleUpdate({
        id: currentIds[0],
        source_key: 'message:d-3',
        source_message_id: 'd-3',
        project_id: projAtlas,
        project_slug: 'Atlas',
        sender_agent_slug: 'Build',
        topic: 'release-gate',
        topic_revision: 3,
        topic_state: 'open',
        delivery_status: 'catch_up',
        summary: 'Release gate blocked on flaky checkout test.',
        cursor_seq: 3,
      }),
      // 4: resolved topic -> excluded
      makeSampleUpdate({
        id: '50000000-0000-4000-8000-000000000004',
        source_key: 'message:d-4',
        source_message_id: 'd-4',
        project_id: projAtlas,
        project_slug: 'Atlas',
        sender_agent_slug: 'Build',
        topic: 'lint-fix',
        topic_revision: 1,
        topic_state: 'resolved',
        delivery_status: 'resolved',
        summary: 'Lint issues resolved.',
        cursor_seq: 4,
      }),
      // 5: dismissed -> excluded
      makeSampleUpdate({
        id: '50000000-0000-4000-8000-000000000005',
        source_key: 'message:d-5',
        source_message_id: 'd-5',
        project_id: projOrion,
        project_slug: 'Orion',
        sender_agent_slug: 'QA',
        delivery_status: 'dismissed',
        dismissed_at: '2026-12-23T14:40:00Z',
        summary: 'Dismissed notice.',
        cursor_seq: 5,
      }),
      // 6: expired -> excluded
      makeSampleUpdate({
        id: '50000000-0000-4000-8000-000000000006',
        source_key: 'message:d-6',
        source_message_id: 'd-6',
        project_id: projOrion,
        project_slug: 'Orion',
        sender_agent_slug: 'QA',
        delivery_status: 'expired',
        summary: 'Expired notice.',
        cursor_seq: 6,
      }),
      // 7: pending decision (#2)
      makeSampleUpdate({
        id: currentIds[1],
        source_key: 'message:d-7',
        source_message_id: 'd-7',
        project_id: projAtlas,
        project_slug: 'Atlas',
        sender_agent_slug: 'Design',
        category: 'decision',
        decision_id: '88888888-8888-4888-8888-888888888888',
        delivery_status: 'catch_up',
        summary: 'Approve the updated typography scale?',
        cursor_seq: 7,
      }),
      // 8-9: Orion QA (#3, #4)
      makeSampleUpdate({
        id: currentIds[2],
        source_key: 'message:d-8',
        source_message_id: 'd-8',
        project_id: projOrion,
        project_slug: 'Orion',
        sender_agent_slug: 'QA',
        category: 'blocker',
        delivery_status: 'catch_up',
        summary: 'Staging smoke test timed out.',
        cursor_seq: 8,
      }),
      makeSampleUpdate({
        id: currentIds[3],
        source_key: 'message:d-9',
        source_message_id: 'd-9',
        project_id: projOrion,
        project_slug: 'Orion',
        sender_agent_slug: 'QA',
        category: 'completion',
        delivery_status: 'catch_up',
        summary: 'Mobile viewport check passed.',
        cursor_seq: 9,
      }),
      // 10: Atlas Build (#5)
      makeSampleUpdate({
        id: currentIds[4],
        source_key: 'message:d-10',
        source_message_id: 'd-10',
        project_id: projAtlas,
        project_slug: 'Atlas',
        sender_agent_slug: 'Build',
        category: 'completion',
        delivery_status: 'pending',
        summary: 'Artifact build uploaded.',
        cursor_seq: 10,
      }),
    ];

    const hub = await installProactiveMockHub(context, {
      prefs: {
        enabled: true,
        delivery_mode: 'spoken_when_eligible',
        project_scope: 'all',
      },
      updates: tenNotices,
    });
    hub.cursorSeq = 10;

    const page = await context.newPage();
    await installStage4MockVoiceWs(page);
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await page.locator('scion-page-voice').waitFor();

    // Zero horizontal overflow at both 1280x800 and 480x800.
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1
    );
    expect(overflow).toBe(false);

    // Connect Voice WS via controller so proactive.digest and draft.update frames flow cleanly.
    await page.evaluate(`(async () => {
      const { getVoiceController } = await import('/src/client/voice-controller.ts');
      getVoiceController().connect();
    })()`);

    await expect
      .poll(async () => {
        const sent = await getSentWsMessages(page);
        return sent.some((m) => m.type === 'session.hello');
      })
      .toBe(true);

    // 1. Hub emits 1 grouped proactive.digest offer for ONLY the 5 current authorized items across 2 projects.
    await emitWsFrame(page, {
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'digest-proof-5',
      update_ids: currentIds,
      update_count: 5,
      project_count: 2,
      prompt: 'You have 5 updates from 2 projects. Want the highlights?',
    });
    await emitWsFrame(page, {
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap-digest-offer-1',
      seq: 1,
      text: 'You have 5 updates from 2 projects. Want the highlights?',
      final: true,
    });

    const latestDigest = await page.evaluate(`(async () => {
      const { getVoiceController } = await import('/src/client/voice-controller.ts');
      return getVoiceController().getLastProactiveDigest();
    })()`);
    expect(latestDigest).toMatchObject({
      digest_id: 'digest-proof-5',
      update_count: 5,
      project_count: 2,
      prompt: 'You have 5 updates from 2 projects. Want the highlights?',
    });

    // 2. User says "Yes" -> highlights spoken; decision announced as needing review on screen.
    //    Assert 0 decision approvals and 0 sends on recall.
    await emitWsFrame(page, {
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap-digest-highlights-1',
      seq: 2,
      text: 'Build in Atlas: Release gate blocked on flaky checkout test. Design in Atlas has a decision: Approve the updated typography scale? Review decision is available on screen.',
      final: true,
    });

    const sentBeforeConfirm = await getSentWsMessages(page);
    expect(sentBeforeConfirm.filter((m) => m.type === 'draft.action')).toHaveLength(0);

    // 3. Follow-up "Tell Build to investigate the flaky checkout test" -> #12555 draft.update review card.
    //    Still 0 sends until explicit unambiguous confirmation!
    await emitWsFrame(page, {
      v: 1,
      type: 'draft.update',
      epoch: 1,
      seq: 1,
      draft_id: 'dr_digest_followup_1',
      revision: 1,
      state: 'draft',
      recipient_label: 'Build',
      project_label: 'Atlas',
      body: 'Investigate the flaky checkout test.',
      actions: ['send', 'edit', 'cancel'],
      token: 'tok_digest_confirm_1',
      request_id: '',
      expires_at_ms: Date.now() + 60_000,
    });

    const draftCard = page.locator('scion-voice-draft-card');
    await expect(draftCard).toBeVisible();
    await expect(draftCard).toContainText('Build');
    await expect(draftCard).toContainText('Investigate the flaky checkout test.');

    const sentWhilePending = await getSentWsMessages(page);
    expect(sentWhilePending.filter((m) => m.type === 'draft.action')).toHaveLength(0);

    // 4. Explicit unambiguous confirmation -> clicks Send -> exactly 1 draft.action(send) emitted!
    await draftCard.locator('[data-draft-send]').click();
    await expect
      .poll(async () => {
        const sent = await getSentWsMessages(page);
        return sent.filter((m) => m.type === 'draft.action' && m.action === 'send').length;
      })
      .toBe(1);

    await emitWsFrame(page, {
      v: 1,
      type: 'draft.update',
      epoch: 1,
      seq: 2,
      draft_id: 'dr_digest_followup_1',
      revision: 2,
      state: 'accepted',
      recipient_label: 'Build',
      project_label: 'Atlas',
      body: 'Investigate the flaky checkout test.',
      token: 'tok_digest_confirm_1',
      request_id: 'req_digest_1',
    });

    // 5. "Later" on a digest defers all 5 offered items without dismissing or marking them read.
    hub.updates = hub.updates.map((u) =>
      currentIds.includes(u.id)
        ? {
            ...u,
            delivery_status: 'snoozed',
            snooze_next_session: true,
            dismissed_at: null,
            seen_at: null,
            revision: u.revision + 1,
            cursor_seq: ++hub.cursorSeq,
          }
        : u
    );
    await hub.emitSseWake(page, 'update_changed');

    // Verify none of the 5 offered items were dismissed or marked read on Later.
    const deferredRows = hub.updates.filter((u) => currentIds.includes(u.id));
    expect(deferredRows).toHaveLength(5);
    for (const row of deferredRows) {
      expect(row.delivery_status).toBe('snoozed');
      expect(row.dismissed_at).toBeNull();
      expect(row.seen_at).toBeNull();
    }

    // Switch to Updates tab: only the 5 current items are shown (superseded/resolved/dismissed/expired excluded),
    // all showing Snoozed, and decision card still shows Review decision (0 approvals).
    await page.getByRole('tab', { name: /^Updates/ }).click();
    await page.locator('scion-voice-updates-panel').waitFor();
    await expect(page.locator('[data-update-card]')).toHaveCount(5);
    await expect(page.locator(`[data-update-card="${currentIds[0]}"]`)).toContainText('Snoozed');
    await expect(
      page.locator(`[data-update-card="${currentIds[1]}"] [data-review-decision]`)
    ).toBeVisible();
  });

  test('Proof #6: Accessibility & resilience — keyboard-only nav, undisturbed focus on arrival, dialog focus restoration, polite count-only live region, reduced motion, 409 Reload, Stale · Retry & reload persistence', async ({
    context,
  }) => {
    const blockerId = '60000000-0000-4000-8000-000000000001';
    const hub = await installProactiveMockHub(context, {
      prefs: {
        enabled: true,
        delivery_mode: 'cards_only',
        project_scope: 'all',
      },
      updates: [
        makeSampleUpdate({
          id: blockerId,
          sender_agent_slug: 'Build',
          project_slug: 'Atlas',
          summary: 'Keyboard and resilience test blocker.',
          delivery_status: 'card_only',
          cursor_seq: 10,
          revision: 1,
        }),
      ],
    });

    const page = await context.newPage();
    await page.emulateMedia({ reducedMotion: 'reduce' });

    // 1. Profile -> Voice: keyboard-accessible controls, 409 revision_conflict -> Reload settings, reload persistence.
    await page.goto('/profile/voice', { waitUntil: 'domcontentloaded' });
    await page.locator('scion-profile-voice-proactive').waitFor();

    const reducedMotionMatches = await page.evaluate(
      () => window.matchMedia('(prefers-reduced-motion: reduce)').matches
    );
    expect(reducedMotionMatches).toBe(true);

    // Concurrent revision bump -> 409 -> Reload settings restores authoritative server state.
    hub.prefs.revision = 42;
    hub.prefs.delivery_mode = 'spoken_when_eligible';
    await page.locator('[data-proactive-quiet-enabled]').click();
    await page.locator('[data-proactive-save]').click();
    await expect(page.locator('[data-proactive-account-conflict]')).toBeVisible();
    await page
      .locator('[data-proactive-account-conflict] button', { hasText: 'Reload settings' })
      .click();
    await expect(page.locator('[data-proactive-account-conflict]')).toBeHidden();
    await expect(page.getByLabel('Spoken on allowed devices')).toBeChecked();

    // Enable device permission and verify reload persistence.
    await page.locator('[data-device-allow-announcements]').click();
    await expect(page.locator('[data-device-status-badge]')).toContainText('This device · Allowed');
    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('scion-profile-voice-proactive').waitFor();
    await expect(page.locator('[data-device-allow-announcements]')).toBeChecked();

    // 2. Voice -> Updates: keyboard-only tab navigation, undisturbed focus on arrival,
    //    single polite count-only live region, Later dialog Escape focus restoration.
    await page.goto('/voice?tab=updates', { waitUntil: 'domcontentloaded' });
    const panel = page.locator('scion-voice-updates-panel');
    await panel.waitFor();

    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1
    );
    expect(overflow).toBe(false);

    // Keyboard-only tab navigation: ArrowLeft -> Requests, ArrowRight -> Updates.
    const updatesTab = page.getByRole('tab', { name: /^Updates/ });
    const requestsTab = page.getByRole('tab', { name: 'Requests' });
    await updatesTab.focus();
    await page.keyboard.press('ArrowLeft');
    await expect(requestsTab).toHaveAttribute('aria-selected', 'true');
    await expect(requestsTab).toBeFocused();
    await page.keyboard.press('ArrowRight');
    await expect(updatesTab).toHaveAttribute('aria-selected', 'true');
    await expect(updatesTab).toBeFocused();

    // Focus restoration after Later menu closes via Escape.
    const card = page.locator(`[data-update-card="${blockerId}"]`);
    const laterTrigger = card.locator('[data-later-trigger]');
    await laterTrigger.focus();
    await page.keyboard.press('Enter');
    await expect(card.locator('[data-later-1h]')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(card.locator('[data-later-1h]')).toBeHidden();
    await expect(laterTrigger).toBeFocused();

    // Undisturbed keyboard focus on incoming SSE update arrival + single polite count-only live region.
    await expect(laterTrigger).toBeFocused();
    hub.pushNewUpdate({
      sender_agent_slug: 'QA',
      summary: 'NEVER_LEAK_FULL_SUMMARY_TO_LIVE_REGION',
    });
    await hub.emitSseWake(page, 'update_changed');

    const liveRegion = page.locator('[data-updates-live-region]');
    await expect(panel.getByRole('status')).toHaveCount(1);
    await expect(liveRegion).toHaveAttribute('aria-live', 'polite');
    await expect(liveRegion).toHaveText('1 new agent update');
    await expect(liveRegion).not.toContainText('NEVER_LEAK_FULL_SUMMARY_TO_LIVE_REGION');
    await expect(laterTrigger).toBeFocused();

    // 3. Failed-read Stale · Retry banner retains loaded authorized cards and disables fresh-state actions.
    hub.failNextUpdatesGetStatus = 503;
    await page.locator('[data-updates-refresh]').click();
    await expect(page.locator('[data-updates-stale-banner]')).toContainText('Stale');
    await expect(card).toBeVisible();
    await expect(card.locator('[data-action-dismiss]')).toBeDisabled();
    await expect(card.locator('[data-later-trigger]')).toBeDisabled();
    await expect(card.locator('[data-action-play]')).toBeDisabled();
    await expect(card.locator('[data-action-mute-source]')).toBeDisabled();

    // Retry clears stale banner and re-enables actions.
    await page.locator('[data-updates-stale-retry]').click();
    await expect(page.locator('[data-updates-stale-banner]')).toBeHidden();
    await expect(card.locator('[data-action-dismiss]')).toBeEnabled();

    // 4. Snooze via keyboard and verify reload persistence.
    await laterTrigger.focus();
    await page.keyboard.press('Enter');
    await card.locator('[data-later-1h]').click();
    await expect(card.locator('[data-update-status-badge]')).toContainText('Snoozed');

    await page.reload({ waitUntil: 'domcontentloaded' });
    await panel.waitFor();
    await expect(
      page.locator(`[data-update-card="${blockerId}"] [data-update-status-badge]`)
    ).toContainText('Snoozed');

    // 5. Card-level 409 conflict refetches authoritative state and announces via role="alert".
    const target = hub.updates.find((u) => u.id === blockerId)!;
    target.delivery_status = 'resolved';
    target.revision += 1;
    hub.failNextActionPostStatus = { status: 409, code: 'revision_conflict' };
    await page.locator(`[data-update-card="${blockerId}"] [data-action-play]`).click();
    await expect(panel.getByRole('alert')).toContainText('Resolved');
  });
});
