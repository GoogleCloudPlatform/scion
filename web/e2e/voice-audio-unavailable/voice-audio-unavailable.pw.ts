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
 * "Audio unavailable." rendering when no selected provider can speak
 * (ptone/scion#13056 Slice 5, isolated pre-S3 slice). Both Hub shapes are
 * covered: the separate final status span (S1) and the status appended to a
 * limitation (S2). The status appears once per affected turn, never earns
 * speech credit and never raises an alert. Offline, synthetic wire only.
 * Receipt outcome proof that needs the real Hub waits for S3.
 */

import { AxeBuilder } from '@axe-core/playwright';
import { expect, test, type Page } from '@playwright/test';
import {
  NOW,
  PRIOR_ANSWER_TIME,
  UNAVAILABLE,
  installMockHub,
  openVoice,
  sendCue,
  sendReply,
  type MockDirectAnswersHub,
} from './mock-hub.js';

/** Existing labels the browser shows for turns without a playback id. */
const CAPTION_ONLY = /Written|Caption only/;
const SPEECH_CREDIT = /Spoken|Completed|Playing|Playback unconfirmed|Played/;

const user = {
  type: 'caption.update',
  speaker: 'user',
  span_id: 'sp_u',
  seq: 1,
  text: 'Synthetic question.',
  final: true,
  utterance_id: 'utt_1',
};
const answer = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_a',
  seq: 2,
  text: 'Synthetic authorized answer.',
  final: true,
  utterance_id: 'utt_1',
  outcome_kind: 'direct_answer',
};
const separateStatus = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_unavail',
  seq: 3,
  text: UNAVAILABLE,
  final: true,
  utterance_id: 'utt_1',
};
const appendedStatus = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_lim',
  seq: 3,
  text: `Synthetic limitation. ${UNAVAILABLE}`,
  final: true,
  utterance_id: 'utt_1',
  outcome_kind: 'limitation',
};

async function assertNoHorizontalOverflow(page: Page): Promise<void> {
  const overflow = await page.evaluate(() => {
    const vw = document.documentElement.clientWidth;
    return document.documentElement.scrollWidth - vw;
  });
  expect(overflow).toBeLessThanOrEqual(0);
}

async function unavailableCount(page: Page): Promise<number> {
  // Counts rendered occurrences across the whole voice page (shadow DOM pierced),
  // including the screen-reader announcer.
  return page.locator('scion-page-voice').evaluate((host, text) => {
    const body = host.shadowRoot?.textContent ?? '';
    return body.split(text).length - 1;
  }, UNAVAILABLE);
}

async function expectNoCreditOrSideEffects(page: Page, hub: MockDirectAnswersHub): Promise<void> {
  await expect(page.locator('[role="alert"]')).toHaveCount(0);
  await expect(page.locator('.caption-item', { hasText: SPEECH_CREDIT })).toHaveCount(0);
  await expect(page.locator('[data-feed-item="dispatch"]')).toHaveCount(0);
  const types = hub.received.map((m) => m.type);
  expect(types).not.toContain('card.action');
}

async function expectA11y(page: Page): Promise<void> {
  await assertNoHorizontalOverflow(page);
  const axe = await new AxeBuilder({ page }).include('scion-page-voice').analyze();
  expect(axe.passes.length).toBeGreaterThan(0);
  expect(axe.violations).toEqual([]);
}

test.describe('voice "Audio unavailable." status (ptone/scion#13056 S5)', () => {
  test('separate status span: once, caption-only label kept, announced once, focus unchanged', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    const heading = page.locator('[data-feed-heading]');
    await heading.focus();

    hub.send(user);
    hub.send(answer);
    hub.send(separateStatus);

    const status = page.locator('[data-caption-span="sp_unavail"]');
    await expect(status).toContainText(UNAVAILABLE);
    const ans = page.locator('[data-caption-span="sp_a"]');
    await expect(ans).toContainText('Synthetic authorized answer.');
    await expect(ans).toContainText(CAPTION_ONLY);
    await expect(status).not.toContainText(SPEECH_CREDIT);
    await expect(page.locator('[data-voice-announcer]')).toHaveText(UNAVAILABLE);
    expect(await unavailableCount(page)).toBe(2); // one visible caption + one polite announcer
    await expect(page.locator('.caption-item', { hasText: UNAVAILABLE })).toHaveCount(1);
    await expect(heading).toBeFocused();
    await expectNoCreditOrSideEffects(page, hub);
    expect(hub.received.map((m) => m.type)).not.toContain('playback.ack');
    await expectA11y(page);
  });

  test('appended status on a limitation: once, Written label, no alert', async ({ page }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    hub.send(user);
    hub.send(appendedStatus);

    const cap = page.locator('[data-caption-span="sp_lim"]');
    await expect(cap).toContainText(`Synthetic limitation. ${UNAVAILABLE}`);
    await expect(cap).toContainText('Written');
    await expect(page.locator('.caption-item', { hasText: UNAVAILABLE })).toHaveCount(1);
    await expect(page.locator('[data-voice-announcer]')).toHaveText(
      `Synthetic limitation. ${UNAVAILABLE}`
    );
    await expectNoCreditOrSideEffects(page, hub);
    await expectA11y(page);
  });

  test('verified recall (answer.source, no outcome_kind): answer kept, both spans Caption only, one status, no speech ack', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    const verifiedAnswer = { ...answer, text: 'Your last answer was: an hour and a half.' };
    delete (verifiedAnswer as { outcome_kind?: string }).outcome_kind;

    hub.send(user);
    hub.send(verifiedAnswer);
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_1',
      state: 'verified',
      answer_kind: 'direct',
      as_of: NOW,
      sources: [
        {
          ref: 'a1',
          kind: 'assistant',
          label: 'Assistant',
          recorded_at: PRIOR_ANSWER_TIME,
          card_ref: { kind: 'assistant', span_id: 'sp_prior' },
        },
      ],
    });
    hub.send(separateStatus);

    const ans = page.locator('[data-caption-span="sp_a"]');
    const status = page.locator('[data-caption-span="sp_unavail"]');
    await expect(ans).toContainText('Your last answer was: an hour and a half.');
    await expect(ans).toContainText('Caption only');
    await expect(status).toContainText(UNAVAILABLE);
    await expect(status).toContainText('Caption only');
    await expect(page.locator('.caption-item', { hasText: UNAVAILABLE })).toHaveCount(1);
    await expect(page.locator('[data-spoken-summary]')).toHaveCount(0);
    await expect(page.locator('[data-outcome-kind="direct_answer"]')).toHaveCount(0);
    await expectNoCreditOrSideEffects(page, hub);
    expect(hub.received.map((m) => m.type)).not.toContain('playback.ack');
  });

  test('redelivery of the same span never duplicates the status', async ({ page }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(user);
    hub.send(answer);
    hub.send(separateStatus);
    hub.send(separateStatus);

    await expect(page.locator('.caption-item', { hasText: UNAVAILABLE })).toHaveCount(1);
  });

  test('nonverbal cue then status: cue is acknowledged but never credits the answer', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(user);
    hub.send(answer);
    sendCue(hub);
    hub.send(separateStatus);

    await expect(page.locator('[data-caption-span="sp_unavail"]')).toContainText(UNAVAILABLE);
    await expect
      .poll(() =>
        hub.received.some(
          (m) => m.type === 'playback.ack' && m.playback_id === 'pb_cue' && m.status === 'completed'
        )
      )
      .toBe(true);
    expect(
      hub.received.filter(
        (m) =>
          m.type === 'playback.ack' && !(m.playback_id === 'pb_cue' && m.status === 'completed')
      )
    ).toEqual([]);
    await expect(page.locator('[data-caption-span="sp_a"]')).toContainText(CAPTION_ONLY);
    await expect(page.locator('.caption-item', { hasText: UNAVAILABLE })).toHaveCount(1);
    await expectNoCreditOrSideEffects(page, hub);
  });

  test('interrupted turn shows Interrupted and no status; a later affected turn shows it once', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(user);
    hub.send({ ...answer, interrupted: true });

    await expect(page.locator('[data-caption-span="sp_a"]')).toContainText('Interrupted');
    expect(await unavailableCount(page)).toBe(0);

    hub.send({ ...user, span_id: 'sp_u2', seq: 4, utterance_id: 'utt_2' });
    hub.send({ ...answer, span_id: 'sp_a2', seq: 5, utterance_id: 'utt_2' });
    hub.send({ ...separateStatus, span_id: 'sp_unavail2', seq: 6, utterance_id: 'utt_2' });
    await expect(page.locator('.caption-item', { hasText: UNAVAILABLE })).toHaveCount(1);
    await expect(page.locator('[data-caption-span="sp_a"]')).toContainText('Interrupted');
  });

  test('truth-pin: a verified-style answer without a playback id is Written, never Spoken, with or without the status', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(user);
    hub.send(answer);

    // No status sent: a missing playback id alone is not a failure and earns no credit.
    const ans = page.locator('[data-caption-span="sp_a"]');
    await expect(ans).toContainText(CAPTION_ONLY);
    expect(await unavailableCount(page)).toBe(0);

    hub.send(separateStatus);
    await expect(ans).toContainText(CAPTION_ONLY);
    await expect(ans).not.toContainText(SPEECH_CREDIT);
    await expect(page.locator('.caption-item', { hasText: UNAVAILABLE })).toHaveCount(1);
  });

  test('positive control: provider speech with a playback id is credited and has no status', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(user);
    hub.send({ ...answer, playback_id: 'pb_reply', generation: 1 });
    sendReply(hub);

    await expect(page.locator('[data-caption-span="sp_a"]')).toContainText(/Spoken|Completed/);
    expect(await unavailableCount(page)).toBe(0);
  });
});
