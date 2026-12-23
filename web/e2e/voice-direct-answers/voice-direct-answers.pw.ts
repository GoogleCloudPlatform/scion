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
 * Voice Mode direct answers, truthful limitations, prior-answer source
 * navigation, disconnected-before-render, and accessibility acceptance
 * (ptone/scion#12460 Slice P4). Offline only with mocked WebSocket responses.
 */

import { AxeBuilder } from '@axe-core/playwright';
import { expect, test, type Page } from '@playwright/test';
import {
  CHECKED_TIME,
  NOW,
  PRIOR_ANSWER_TIME,
  connectVoice,
  installMockHub,
  openVoice,
} from './mock-hub.js';

async function assertNoHorizontalOverflow(page: Page): Promise<void> {
  const overflow = await page.evaluate(() => {
    const host = document.querySelector('scion-page-voice');
    const root = host?.shadowRoot;
    const vw = document.documentElement.clientWidth;
    const turns = Array.from(root?.querySelectorAll<HTMLElement>('[data-feed-item]') ?? []);
    let maxRight = 0;
    let maxInner = 0;
    for (const el of turns) {
      const r = el.getBoundingClientRect();
      if (r.right - vw > maxRight) maxRight = r.right - vw;
      if (el.scrollWidth - el.clientWidth > maxInner) maxInner = el.scrollWidth - el.clientWidth;
    }
    return {
      docScroll: document.documentElement.scrollWidth - vw,
      maxRight,
      maxInner,
    };
  });
  expect(overflow.docScroll).toBeLessThanOrEqual(0);
  expect(overflow.maxRight).toBeLessThanOrEqual(1);
  expect(overflow.maxInner).toBeLessThanOrEqual(1);
}

test.describe('voice direct answers & accessibility (ptone/scion#12460 P4)', () => {
  test('inline direct answer & truthful limitation: zero false cards, no alert, polite aria-live without focus theft, no overflow', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    // Verify client advertised direct_answers capability in session.hello.
    const hello = hub.received.find((m) => m.type === 'session.hello');
    expect(hello?.capabilities).toContain('direct_answers');

    // Focus the feed heading so we can verify polite announcements never steal focus.
    const heading = page.locator('[data-feed-heading]');
    await heading.focus();
    await expect(heading).toBeFocused();

    // 1. Simple reasoning direct answer (no source badge, no Sent/Accepted card, no alert).
    hub.send({
      type: 'caption.update',
      speaker: 'user',
      span_id: 'sp_u1',
      seq: 1,
      text: 'How much time is there between two and three thirty?',
      final: true,
      utterance_id: 'utt_reason',
    });
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a1',
      seq: 2,
      text: 'An hour and a half.',
      final: true,
      utterance_id: 'utt_reason',
      outcome_kind: 'direct_answer',
    });

    await expect(page.locator('[data-caption-span="sp_a1"]')).toContainText('An hour and a half.');
    await expect(page.locator('[data-voice-announcer]')).toHaveText('An hour and a half.');
    // Focus must remain on the heading (no focus theft).
    await expect(heading).toBeFocused();
    await expect(page.locator('[data-feed-item="dispatch"]')).toHaveCount(0);
    await expect(page.locator('.answer-block')).toHaveCount(0);
    await expect(page.locator('[role="alert"]')).toHaveCount(0);
    await expect(page.getByText(/No message was dispatched|Accepted|Sent to/i)).toHaveCount(0);

    // 2. Truthful limitation for project count (neutral, caption-only Written badge, no Checking projects…).
    hub.send({
      type: 'caption.update',
      speaker: 'user',
      span_id: 'sp_u2',
      seq: 3,
      text: 'How many projects do I have?',
      final: true,
      utterance_id: 'utt_lim',
    });
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a2',
      seq: 4,
      text: 'I can’t check your project count from here.',
      final: true,
      utterance_id: 'utt_lim',
      outcome_kind: 'limitation',
    });

    const limCaption = page.locator('[data-caption-span="sp_a2"]');
    await expect(limCaption).toContainText('I can’t check your project count from here.');
    await expect(limCaption).toContainText('Written');
    await expect(page.locator('[data-voice-announcer]')).toHaveText(
      'I can’t check your project count from here.'
    );
    await expect(page.getByText('Checking projects…')).toHaveCount(0);
    await expect(page.locator('[role="alert"]')).toHaveCount(0);
    await expect(page.locator('[data-feed-item="dispatch"]')).toHaveCount(0);

    await assertNoHorizontalOverflow(page);

    const axe = await new AxeBuilder({ page }).include('scion-page-voice').analyze();
    expect(axe.passes.length).toBeGreaterThan(0);
    expect(axe.violations).toEqual([]);
  });

  test('prior assistant answer keyboard source navigation & Hub project count observation time', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    // Original assistant answer rendered in the active feed.
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_orig',
      seq: 1,
      text: 'An hour and a half.',
      final: true,
      utterance_id: 'utt_orig',
      outcome_kind: 'direct_answer',
    });

    // User asks "What was the last thing you told me?" -> links to sp_orig.
    hub.send({
      type: 'caption.update',
      speaker: 'user',
      span_id: 'sp_u_prior',
      seq: 2,
      text: 'What was the last thing you told me?',
      final: true,
      utterance_id: 'utt_prior',
    });
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a_prior',
      seq: 3,
      text: 'My last written answer was: An hour and a half.',
      final: true,
      utterance_id: 'utt_prior',
      outcome_kind: 'direct_answer',
    });
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_prior',
      state: 'verified',
      answer_kind: 'direct',
      as_of: NOW,
      sources: [
        {
          ref: 'a1',
          kind: 'assistant',
          label: 'Assistant',
          recorded_at: PRIOR_ANSWER_TIME,
          card_ref: { kind: 'assistant', span_id: 'sp_orig' },
        },
      ],
    });

    const sourceBtn = page.locator('[data-source-span-link="sp_orig"]');
    await expect(sourceBtn).toBeVisible();
    await expect(sourceBtn).toHaveText('Assistant · Today at 17:10');

    // Keyboard activation (focus + Enter) highlights original caption and announces politely.
    await sourceBtn.focus();
    await expect(sourceBtn).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(page.locator('[data-caption-span="sp_orig"]')).toHaveAttribute(
      'data-highlighted',
      ''
    );
    await expect(page.locator('[data-voice-announcer]')).toHaveText('Jumped to earlier answer.');

    // Verified project count shows "Checking projects…" during lookup, then "Hub · Checked at 17:12".
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_proj',
      state: 'checking',
      answer_kind: 'projects',
    });
    await expect(page.getByText('Checking projects…')).toBeVisible();
    await expect(page.locator('[data-voice-announcer]')).toHaveText('Checking projects');

    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_proj',
      seq: 4,
      text: 'You have access to 7 projects.',
      final: true,
      utterance_id: 'utt_proj',
      outcome_kind: 'direct_answer',
    });
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_proj',
      state: 'verified',
      answer_kind: 'projects',
      as_of: CHECKED_TIME,
      sources: [{ ref: 'h1', kind: 'hub', label: 'Hub' }],
    });

    await expect(page.getByText('Checking projects…')).toHaveCount(0);
    await expect(page.locator('[data-caption-span="sp_proj"]')).toContainText(
      'You have access to 7 projects.'
    );
    await expect(page.locator('[data-source-kind="hub"] .source-line')).toHaveText(
      'Hub · Checked at 17:12'
    );
    await assertNoHorizontalOverflow(page);
  });

  test('disconnected-before-render: unrendered caption is never linked as a source or claimed seen/heard', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    // Simulate server emitting a caption just as transport drops so the client never renders it.
    hub.drop();
    await expect(page.locator('[data-caption-span="sp_never_rendered"]')).toHaveCount(0);

    // Reconnect and ask "What was the last thing you told me?".
    await connectVoice(page, hub);
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_after_drop',
      seq: 1,
      text: 'My last written answer was: Hello there.',
      final: true,
      utterance_id: 'utt_after_drop',
      outcome_kind: 'direct_answer',
    });
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_after_drop',
      state: 'verified',
      answer_kind: 'direct',
      as_of: NOW,
      sources: [
        {
          ref: 'a1',
          kind: 'assistant',
          label: 'Assistant',
          recorded_at: PRIOR_ANSWER_TIME,
          card_ref: { kind: 'assistant', span_id: 'sp_never_rendered' },
        },
      ],
    });

    // Must NOT render a clickable source link for an unrendered span.
    await expect(page.locator('[data-source-span-link="sp_never_rendered"]')).toHaveCount(0);
    await expect(page.locator('[data-source-unavailable-link]')).toHaveText(
      'Earlier answer is not available in this view.'
    );
    await expect(page.getByText(/you saw|you heard/i)).toHaveCount(0);
  });

  test('stale project lookup clears on interruption and ignores late answer.source', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_stale',
      state: 'checking',
      answer_kind: 'projects',
    });
    await expect(page.getByText('Checking projects…')).toBeVisible();

    // User interrupts via micOff.
    await page.evaluate(
      "import('/src/client/voice-controller.ts').then((m) => m.getVoiceController().micOff())"
    );
    await expect(page.getByText('Checking projects…')).toHaveCount(0);

    // Late verified response for the superseded utterance is discarded.
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_stale',
      state: 'verified',
      answer_kind: 'projects',
      as_of: CHECKED_TIME,
      sources: [{ ref: 'h1', kind: 'hub', label: 'Hub' }],
    });
    await expect(page.locator('[data-source-kind="hub"]')).toHaveCount(0);
  });

  test('reduced motion respected and no automatic replay on page reload', async ({ page }) => {
    await page.emulateMedia({ reducedMotion: 'reduce' });
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_rm',
      seq: 1,
      text: 'An hour and a half.',
      final: true,
      utterance_id: 'utt_rm',
      outcome_kind: 'direct_answer',
    });
    await expect(page.locator('[data-caption-span="sp_rm"]')).toBeVisible();

    const transitionDurationSec = await page.evaluate(() => {
      const root = document.querySelector('scion-page-voice')?.shadowRoot;
      const el = root?.querySelector('[data-caption-span="sp_rm"]');
      return el ? Number.parseFloat(getComputedStyle(el).transitionDuration) : Number.NaN;
    });
    expect(transitionDurationSec).toBeLessThanOrEqual(0.001);

    // Reload page: in-session direct answers do not auto-replay and prior answer is unavailable.
    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('scion-page-voice').waitFor();
    await expect(page.locator('[data-caption-span="sp_rm"]')).toHaveCount(0);

    await connectVoice(page, hub);
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_reload_unavail',
      seq: 1,
      text: 'I can’t see an earlier answer in this conversation.',
      final: true,
      utterance_id: 'utt_reload',
      outcome_kind: 'limitation',
    });
    await expect(page.locator('[data-caption-span="sp_reload_unavail"]')).toContainText(
      'I can’t see an earlier answer in this conversation.'
    );
  });
});
