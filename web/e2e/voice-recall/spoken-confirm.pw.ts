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
 * Web browser acceptance for live spoken sending (ptone/scion#12763, slice 1b).
 * Offline: a scripted mock Hub and synthetic identifiers only. This shows what
 * the browser renders and sends; it is a mock-Hub trace and NOT evidence of
 * integrated Hub dispatch. Set SCION_CAPTURE_DIR to also save private
 * screenshots (never committed).
 */

import { AxeBuilder } from '@axe-core/playwright';
import { expect, test, type Page, type TestInfo } from '@playwright/test';
import { caption, installMockHub, openVoice, patchSubprotocol, type MockHub } from './mock-hub.js';

const CAPTURE_DIR = process.env.SCION_CAPTURE_DIR ?? '';

async function capture(page: Page, testInfo: TestInfo, name: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  const width = testInfo.project.name.replace(/\D+/g, '') || 'x';
  // The Live page scrolls inside the shell; a tall viewport shows the whole feed.
  const original = page.viewportSize();
  if (original) await page.setViewportSize({ width: original.width, height: 2400 });
  await page.screenshot({ path: `${CAPTURE_DIR}/${name}-${width}.png`, fullPage: true });
  if (original) await page.setViewportSize(original);
}

const BYPASS = [
  'scion-voice-blank-composer',
  'scion-voice-draft-card',
  '[data-composer-send]',
  '[data-draft-send]',
  '[data-draft-edit]',
  '[data-ask-update]',
  'textarea',
].join(',');

async function liveSendControls(page: Page): Promise<number> {
  return page.evaluate((selector) => {
    const root = document.querySelector('scion-page-voice')?.shadowRoot;
    if (!root) return -1;
    const labelled = Array.from(root.querySelectorAll('button')).filter((b) =>
      /^send$|save changes|compose message|for an update/i.test((b.textContent ?? '').trim())
    );
    return root.querySelectorAll(selector).length + labelled.length;
  }, BYPASS);
}

function scriptReadbackAndReceipt(hub: MockHub): void {
  hub.send(caption('user', 'Tell Scout in Atlas the build passed.', 'sp_user_1'));
  hub.send(
    caption(
      'assistant',
      'To Scout in Atlas. Message: the build passed. Say send it or confirm send to send, or cancel or stop to cancel.',
      'sp_asst_1'
    )
  );
  hub.send(caption('user', 'Send it.', 'sp_user_2'));
  hub.send({
    type: 'tool.result',
    request_id: 'req_spoken_1',
    utterance_id: 'utt_2',
    outcome: 'accepted',
    message_id: 'msg_spoken_1',
    recipient: 'Scout',
    project: 'Atlas',
  });
  hub.send(caption('assistant', 'Sent to Scout in Atlas.', 'sp_asst_2'));
}

test.describe('Live has no manual send path', () => {
  test('active readback and receipt view: no composer, picker, editor, Save changes, Send or ask-for-update', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    scriptReadbackAndReceipt(hub);
    await expect(page.locator('[data-feed-history] > summary')).toBeVisible();
    await expect(page.locator('[data-feed-item="dispatch"]')).toHaveCount(1);
    expect(await liveSendControls(page)).toBe(0);
    await page.locator('[data-voice-options-toggle]').click();
    await expect(page.locator('[data-open-chat]')).toBeVisible();
    // The browser advertised the spoken protocol and never the draft capability.
    const hello = hub.received.find((m) => m.type === 'session.hello') as {
      capabilities?: string[];
    };
    expect(hello.capabilities).toContain('spoken_confirm_v1');
    expect(hello.capabilities).not.toContain('draft');
    expect(hub.received.filter((m) => m.type === 'draft.action')).toHaveLength(0);
    expect(hub.received.filter((m) => m.type === 'input.start')).toHaveLength(0);
  });

  test('Chat handoff stops Live, clears captions, keeps Chat drafts and passes no text in the URL', async ({
    page,
  }, testInfo) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    scriptReadbackAndReceipt(hub);
    await page.locator('[data-voice-options-toggle]').click();
    await expect(page.locator('[data-open-chat]')).toBeVisible();
    await page.evaluate(() => localStorage.setItem('synthetic-chat-draft', 'my unsent draft'));
    await capture(page, testInfo, 'chat-handoff-before');

    await page.locator('[data-open-chat]').click();
    await expect(page).toHaveURL(/\/chat$/);
    expect(new URL(page.url()).search).toBe('');
    const handoff = await page.evaluate<{
      captions: number;
      micState: string;
      connection: string;
      draft: string | null;
    }>(`(async () => {
      const m = await import('/src/client/voice-controller.ts');
      const s = m.getVoiceController().getState();
      return {
        captions: s.captions.length,
        micState: s.micState,
        connection: s.connectionState,
        draft: localStorage.getItem('synthetic-chat-draft'),
      };
    })()`);
    expect(handoff.captions).toBe(0);
    expect(handoff.micState).toBe('mic_off');
    expect(handoff.connection).not.toBe('connected');
    expect(handoff.draft).toBe('my unsent draft');
    await capture(page, testInfo, 'chat-handoff-after');
  });
});

test.describe('hands-free capture armed before the exchange', () => {
  test('readback and receipt appear on an already-listening session with zero taps', async ({
    page,
  }, testInfo) => {
    const hub = await installMockHub(page, { capabilities: ['auto_turns'] });
    await page.goto('/voice', { waitUntil: 'domcontentloaded' });
    await page.locator('scion-page-voice').waitFor();
    await patchSubprotocol(page, hub);
    // Setup only (not part of the journey): hands-free preference and arming the mic once.
    await page.evaluate(`(async () => {
      const ev = await import('/src/client/voice-events.ts');
      ev.setVoicePreferences({ mode: 'toggle_talk' });
      ev.setVoiceTurnDetection('auto');
      const m = await import('/src/client/voice-controller.ts');
      await m.getVoiceController().toggleTalk();
    })()`);
    await expect
      .poll(() =>
        page.evaluate(
          `import('/src/client/voice-controller.ts').then((m) => m.getVoiceController().getState().micState)`
        )
      )
      .toBe('on_device');
    await expect(page.locator('scion-page-voice .state-pill')).not.toContainText('Mic off');

    // From here on: no clicks, no keys, no taps.
    hub.send(caption('user', 'Tell Scout in Atlas the build passed.', 'sp_user_1'));
    hub.send(
      caption(
        'assistant',
        'To Scout in Atlas. Message: the build passed. Say send it or confirm send to send, or cancel or stop to cancel.',
        'sp_asst_1'
      )
    );
    await expect(page.locator('scion-page-voice')).toContainText('To Scout in Atlas');
    await capture(page, testInfo, 'live-handsfree-armed-readback');

    hub.send(caption('user', 'Send it.', 'sp_user_2'));
    hub.send({
      type: 'tool.result',
      request_id: 'req_spoken_1',
      utterance_id: 'utt_2',
      outcome: 'accepted',
      message_id: 'msg_spoken_1',
      recipient: 'Scout',
      project: 'Atlas',
    });
    hub.send(caption('assistant', 'Sent to Scout in Atlas.', 'sp_asst_2'));
    await expect(page.locator('[data-feed-history] > summary')).toBeVisible();
    await expect(page.locator('[data-feed-item="dispatch"]')).toHaveCount(1);
    await expect(page.locator('scion-page-voice .state-pill')).not.toContainText('Mic off');
    expect(await liveSendControls(page)).toBe(0);
    await capture(page, testInfo, 'live-handsfree-receipt');
    expect(hub.received.filter((m) => m.type === 'draft.action')).toHaveLength(0);
  });
});

test.describe('new browser on a Hub without spoken_confirm_v1', () => {
  test('says so, offers no send path and sends no input', async ({ page }, testInfo) => {
    const hub = await installMockHub(page, { spokenConfirm: false });
    await openVoice(page, hub);
    await expect(page.locator('[data-spoken-unsupported-notice]')).toContainText(
      "can't confirm spoken sends"
    );
    expect(await liveSendControls(page)).toBe(0);
    expect(hub.received.filter((m) => m.type === 'input.start')).toHaveLength(0);
    expect(hub.received.filter((m) => m.type === 'draft.action')).toHaveLength(0);
    await capture(page, testInfo, 'live-legacy-hub-notice');
  });
});

interface ProfileOptions {
  preferences?: Record<string, unknown>;
  policy?: { confirm_hub_required?: boolean } | 'fail';
  patchStatus?: number;
}

async function openProfile(
  page: Page,
  opts: ProfileOptions
): Promise<{ patches: Array<Record<string, unknown>> }> {
  const hub = await installMockHub(page);
  void hub;
  let preferences = { ...(opts.preferences ?? {}) };
  const patches: Array<Record<string, unknown>> = [];
  await page.route('**/auth/me', (route) =>
    route.fulfill({
      json: { id: 'user-1', email: 'owner@example.test', displayName: 'Owner', preferences },
    })
  );
  await page.route('**/api/v1/voice/voices', (route) =>
    opts.policy === 'fail'
      ? route.fulfill({ status: 500, json: { error: { message: 'unavailable' } } })
      : route.fulfill({ json: { provider: 'gemini', voices: [], ...(opts.policy ?? {}) } })
  );
  await page.route('**/api/v1/users/user-1', async (route) => {
    if (route.request().method() !== 'PATCH') return route.fulfill({ json: {} });
    const body = route.request().postDataJSON() as { preferences: Record<string, unknown> };
    patches.push(body.preferences);
    if (opts.patchStatus && opts.patchStatus !== 200) {
      return route.fulfill({
        status: opts.patchStatus,
        json: {
          error: {
            message: 'voice preference revision is stale',
            details: { reason: 'preference_revision_conflict' },
          },
        },
      });
    }
    preferences = {
      ...preferences,
      voiceConfirmBeforeSending: body.preferences.voiceConfirmBeforeSending,
      voicePrefRevision: Number(preferences.voicePrefRevision ?? 0) + 1,
    };
    return route.fulfill({ json: { id: 'user-1', preferences } });
  });
  await page.goto('/profile/voice', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('scion-profile-voice-confirm [data-voice-confirm]')).toBeVisible();
  return { patches };
}

test.describe('Profile -> Voice -> Confirm before sending', () => {
  test('default on, with the nearby-voice disclosure and no warning', async ({
    page,
  }, testInfo) => {
    const { patches } = await openProfile(page, {});
    const card = page.locator('scion-profile-voice-confirm [data-voice-confirm]');
    await expect(card).toContainText('Read the recipient and message aloud');
    await expect(card).toContainText('someone nearby or a recording could be mistaken for you');
    await expect(page.locator('[data-effective="on"]')).toBeVisible();
    await expect(page.locator('[data-voice-confirm-warning]')).toHaveCount(0);
    expect(patches).toHaveLength(0);
    // Page-wide scan; only the new card's findings are asserted here.
    const axe = await new AxeBuilder({ page }).analyze();
    const ours = axe.violations.filter((v) =>
      v.nodes.some((n) => JSON.stringify(n.target).includes('scion-profile-voice-confirm'))
    );
    expect(ours).toEqual([]);
    await capture(page, testInfo, 'profile-confirm-on');
  });

  test('opting out shows one warning, needs acknowledgment, and saves only after the Hub acknowledges', async ({
    page,
  }, testInfo) => {
    const { patches } = await openProfile(page, {
      preferences: { voicePrefRevision: 3 },
      policy: { confirm_hub_required: false },
    });
    await page.locator('[data-voice-confirm-off]').check();
    await expect(page.locator('[data-voice-confirm-warning-text]')).toContainText(
      'A verified request can send immediately. Someone nearby or a recording could be mistaken for you.'
    );
    await expect(page.locator('[data-voice-confirm-confirm-off]')).toBeDisabled();
    await capture(page, testInfo, 'profile-confirm-optout-warning');
    await page.locator('[data-voice-confirm-ack]').check();
    await page.locator('[data-voice-confirm-confirm-off]').click();
    await expect(page.locator('[data-voice-confirm-saved]')).toBeVisible();
    expect(patches).toEqual([
      {
        voiceConfirmBeforeSending: false,
        voiceConfirmExpectedRevision: 3,
        voiceConfirmOptOutAck: 'voice-confirm-off-v1',
      },
    ]);
    await expect(page.locator('[data-effective="off"]')).toBeVisible();
    await capture(page, testInfo, 'profile-confirm-off-acknowledged');
  });

  test('Hub-forced confirmation is announced and the saved off is preserved', async ({
    page,
  }, testInfo) => {
    await openProfile(page, {
      preferences: { voiceConfirmBeforeSending: false, voicePrefRevision: 5 },
      policy: { confirm_hub_required: true },
    });
    const effective = page.locator('[data-effective="forced_on_saved_off"]');
    await expect(effective).toContainText('This Hub requires confirmation before sending.');
    await expect(effective).toHaveAttribute('role', 'status');
    await expect(page.locator('[data-voice-confirm-off]')).toBeChecked();
    await capture(page, testInfo, 'profile-confirm-hub-forced-on');
  });

  test('saved off with an unverifiable Hub policy is never shown as effective off', async ({
    page,
  }, testInfo) => {
    await openProfile(page, {
      preferences: { voiceConfirmBeforeSending: false, voicePrefRevision: 5 },
      policy: {},
    });
    await expect(page.locator('[data-effective="saved_off_unverified"]')).toContainText(
      'Saved preference: Off. Couldn’t verify whether this Hub requires confirmation.'
    );
    await capture(page, testInfo, 'profile-confirm-policy-unknown');
  });

  test('a revision conflict is shown inline and nothing is claimed saved', async ({ page }) => {
    await openProfile(page, { preferences: { voicePrefRevision: 1 }, patchStatus: 409 });
    await page.locator('[data-voice-confirm-off]').check();
    await page.locator('[data-voice-confirm-ack]').check();
    await page.locator('[data-voice-confirm-confirm-off]').click();
    await expect(page.locator('[data-voice-confirm-error]')).toContainText(
      'changed in another session'
    );
    await expect(page.locator('[data-voice-confirm-saved]')).toHaveCount(0);
  });
});
