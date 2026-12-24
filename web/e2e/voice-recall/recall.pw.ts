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
 * Voice Mode recall browser acceptance (design §8.8; B1 plus the mandatory
 * send-guard and revocation-race cases). Provider = simulator only: every
 * server message is scripted by mock-hub.ts. Evidence is DOM text and
 * counters; no screenshots, raw conversation or audio are captured.
 */

import { AxeBuilder } from '@axe-core/playwright';
import { expect, test, type Page } from '@playwright/test';
import {
  ASK,
  FEED_SUBPROTOCOL,
  REPLY_SOURCE,
  answerSource,
  caption,
  connectVoice,
  installMockHub,
  openVoice,
  type MockHub,
} from './mock-hub.js';

const QUESTION = 'When did the designer say the report would be ready?';
const ANSWER = 'The designer expected it by three.';

const turn = (page: Page) => page.locator('[data-feed-item="standalone-turn"]');
const block = (page: Page) => page.getByRole('group', { name: 'Answer source' });

function sendAnswer(hub: MockHub, extra: Record<string, unknown> = {}): void {
  hub.send(caption('user', QUESTION, 'sp_user'));
  hub.send(
    answerSource('verified', {
      answer_kind: 'recall',
      sources: [REPLY_SOURCE],
      ask_update: ASK,
      ...extra,
    })
  );
  hub.send(caption('assistant', ANSWER, 'sp_asst'));
}

async function noHorizontalOverflow(page: Page): Promise<void> {
  const overflow = await page.evaluate(() => {
    const host = document.querySelector('scion-page-voice');
    const root = host?.shadowRoot;
    const group = root?.querySelector('[data-answer-state]') as HTMLElement | null;
    const vw = document.documentElement.clientWidth;
    const rect = group?.getBoundingClientRect();
    return {
      docScroll: document.documentElement.scrollWidth - vw,
      right: rect ? rect.right - vw : 0,
      inner: group ? group.scrollWidth - group.clientWidth : 0,
    };
  });
  expect(overflow.docScroll).toBeLessThanOrEqual(0);
  expect(overflow.right).toBeLessThanOrEqual(0);
  expect(overflow.inner).toBeLessThanOrEqual(0);
}

test.describe('voice recall', () => {
  test('B1 verified answer: caption, source line, listener time, mentions, no send card', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub);

    await expect(turn(page).getByText(ANSWER)).toBeVisible();
    await expect(block(page)).toBeVisible();
    // Reply time is rendered in the listener's zone (America/New_York): 22:10Z.
    await expect(block(page).locator('.source-line')).toHaveText(
      'Designer · Alpha · today at 17:10'
    );
    await expect(block(page).locator('[data-source-exact-time]')).toContainText(
      'Dec 22, 2026, 17:10 (America/New_York)'
    );
    // Mentioned time is shown separately, as their words.
    await expect(block(page).locator('[data-source-mentions]')).toContainText('“by three”');
    await expect(block(page).locator('[data-source-mentions]')).toContainText('not checked');
    await expect(
      block(page).getByRole('button', { name: 'Ask Designer · Alpha for an update' })
    ).toBeEnabled();

    // A direct answer is never a send: no dispatch/receipt card, nothing sent.
    await expect(page.locator('[data-feed-item="dispatch"]')).toHaveCount(0);
    await expect(page.getByText(/Accepted|Sent to/i)).toHaveCount(0);
    expect(
      hub.received.filter((m) => m.type === 'card.action' && m.action === 'ask_update')
    ).toHaveLength(0);
    await noHorizontalOverflow(page);
  });

  test('checking appears only for a delayed read and is replaced by the answer', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    // A fast read never shows "Checking the Hub".
    hub.send(answerSource('checking', { utterance_id: 'utt_fast' }));
    hub.send(answerSource('verified', { utterance_id: 'utt_fast', sources: [REPLY_SOURCE] }));
    await page.waitForTimeout(600);
    await expect(page.getByText('Checking the Hub…')).toHaveCount(0);

    // A slow read shows it after the debounce, announced once in the live region.
    hub.send(answerSource('checking'));
    await expect(page.getByText('Checking the Hub…')).toBeVisible();
    await expect(page.locator('[data-voice-announcer]')).toHaveText('Checking the Hub');
    hub.send(answerSource('verified', { sources: [REPLY_SOURCE] }));
    await expect(page.getByText('Checking the Hub…')).toHaveCount(0);
    await expect(block(page).first()).toBeVisible();
  });

  test('terminal state is final: late checking and a later verified are ignored', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(answerSource('unavailable'));
    hub.send(answerSource('checking'));
    hub.send(answerSource('verified', { sources: [REPLY_SOURCE] }));
    await page.waitForTimeout(500);
    await expect(page.locator('[data-answer-state="unavailable"]')).toBeVisible();
    await expect(page.locator('[data-answer-state="checking"]')).toHaveCount(0);
    await expect(page.locator('[data-answer-source]')).toHaveCount(0);
  });

  test('access changed: stale source details and answer text are not shown (revocation race)', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(caption('user', QUESTION, 'sp_user'));
    hub.send(answerSource('checking'));
    hub.send(answerSource('access_changed', { answer_kind: 'recall' }));
    // Late frames of the same utterance that lost the race on the Hub side.
    hub.send(answerSource('verified', { sources: [REPLY_SOURCE], ask_update: ASK }));
    hub.send(caption('assistant', ANSWER, 'sp_asst'));

    await expect(block(page)).toContainText('That source is no longer available to you.');
    await expect(turn(page).getByText(QUESTION)).toBeVisible();
    await expect(page.getByText(ANSWER)).toHaveCount(0);
    await expect(page.getByText('Designer · Alpha')).toHaveCount(0);
    await expect(page.getByText('by three')).toHaveCount(0);
    await expect(page.locator('[data-ask-update]')).toHaveCount(0);
    await expect(page.locator('[data-voice-announcer]')).toHaveText(
      'That source is no longer available to you.'
    );
  });

  test('verified answer then access changed: source text and caption are withdrawn', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub);
    await expect(block(page)).toContainText('Designer · Alpha');
    hub.send(answerSource('access_changed'));
    await expect(block(page)).toContainText('That source is no longer available to you.');
    await expect(page.getByText(ANSWER)).toHaveCount(0);
    await expect(page.getByText('Designer · Alpha')).toHaveCount(0);
    await expect(page.getByText('by three')).toHaveCount(0);
    await expect(page.locator('[data-ask-update]')).toHaveCount(0);
  });

  test('timeout and fallback states keep the answer text and offer Ask', async ({ page }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(caption('assistant', 'That is taking too long.', 'sp_t'));
    hub.send(answerSource('lookup_timeout', { ask_update: ASK }));
    await expect(
      turn(page).locator('.item-body', { hasText: 'That is taking too long.' })
    ).toBeVisible();
    await expect(block(page)).toContainText("Couldn't check the Hub right now.");
    await expect(
      page.getByRole('button', { name: /Ask Designer · Alpha for an update/ })
    ).toBeVisible();

    hub.send(
      answerSource('unverified_fallback', {
        utterance_id: 'utt_2',
        sources: [{ ...REPLY_SOURCE, heard: 'unheard' }],
      })
    );
    await expect(page.getByText('Summary unavailable')).toBeVisible();
    await expect(page.getByText('Not heard yet')).toBeVisible();
  });

  test('Ask for an update: double click sends exactly once and settles on the receipt', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub);
    const ask = page.getByRole('button', { name: 'Ask Designer · Alpha for an update' });
    await ask.dblclick();
    await expect.poll(() => hub.actions('ask_update').length).toBe(1);
    expect(hub.actions('ask_update')[0]).toMatchObject({ action_id: 'act_1' });
    // The client never supplies a destination.
    expect(Object.keys(hub.actions('ask_update')[0]).sort()).toEqual([
      'action',
      'action_id',
      'epoch',
      'type',
      'v',
    ]);
    await expect(page.getByRole('button', { name: 'Asking Designer · Alpha…' })).toBeVisible();

    hub.send({
      type: 'tool.result',
      request_id: 'req_ask_act_1',
      action_id: 'act_1',
      outcome: 'accepted',
      message_id: 'msg_ask',
      recipient: 'designer',
      project: 'alpha',
    });
    await expect(
      page.getByRole('button', { name: 'Update requested from Designer · Alpha' })
    ).toBeVisible();
    await expect(
      page.locator('[data-feed-item="dispatch"][data-dispatch-message-id="msg_ask"]')
    ).toBeVisible();
    await page
      .getByRole('button', { name: 'Update requested from Designer · Alpha' })
      .click({ force: true });
    await page.getByRole('button', { name: 'View message' }).click();
    expect(hub.actions('ask_update')).toHaveLength(1);
  });

  test('Ask for an update: reversed receipts for two actions settle the correct buttons and missing action_id fails safe', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(
      answerSource('verified', {
        utterance_id: 'utt_a',
        sources: [REPLY_SOURCE],
        ask_update: { action_id: 'act_a', label: 'Designer · Alpha' },
      })
    );
    hub.send(
      answerSource('verified', {
        utterance_id: 'utt_b',
        sources: [
          {
            ...REPLY_SOURCE,
            ref: 's2',
            label: 'Reviewer · Beta',
            agent: 'reviewer',
            project: 'beta',
          },
        ],
        ask_update: { action_id: 'act_b', label: 'Reviewer · Beta' },
      })
    );

    await page.locator('[data-ask-update="act_a"]').click();
    await page.locator('[data-ask-update="act_b"]').click();
    await expect.poll(() => hub.actions('ask_update').length).toBe(2);
    await expect(page.locator('[data-ask-update="act_a"]')).toHaveAttribute(
      'data-ask-state',
      'pending'
    );
    await expect(page.locator('[data-ask-update="act_b"]')).toHaveAttribute(
      'data-ask-state',
      'pending'
    );

    // A receipt without action_id (older Hub or speech send) must not settle either button.
    hub.send({
      type: 'tool.result',
      request_id: 'req_speech',
      outcome: 'accepted',
      message_id: 'msg_speech',
      recipient: 'ops',
      project: 'gamma',
    });
    await expect(page.locator('[data-ask-update="act_a"]')).toHaveAttribute(
      'data-ask-state',
      'pending'
    );
    await expect(page.locator('[data-ask-update="act_b"]')).toHaveAttribute(
      'data-ask-state',
      'pending'
    );

    // Second action's receipt arrives first.
    hub.send({
      type: 'tool.result',
      request_id: 'req_ask_act_b',
      action_id: 'act_b',
      outcome: 'accepted',
      message_id: 'msg_b',
      recipient: 'reviewer',
      project: 'beta',
    });
    await expect(page.locator('[data-ask-update="act_b"]')).toHaveAttribute(
      'data-ask-state',
      'requested'
    );
    await expect(page.locator('[data-ask-update="act_a"]')).toHaveAttribute(
      'data-ask-state',
      'pending'
    );

    // First action's receipt arrives second.
    hub.send({
      type: 'tool.result',
      request_id: 'req_ask_act_a',
      action_id: 'act_a',
      outcome: 'accepted',
      message_id: 'msg_a',
      recipient: 'designer',
      project: 'alpha',
    });
    await expect(page.locator('[data-ask-update="act_a"]')).toHaveAttribute(
      'data-ask-state',
      'requested'
    );
  });

  test('Ask for an update: a reconnect after an unconfirmed send never resends', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub);
    await page.getByRole('button', { name: 'Ask Designer · Alpha for an update' }).click();
    await expect.poll(() => hub.actions('ask_update').length).toBe(1);

    hub.drop();
    await expect(
      page.getByRole('button', { name: "Couldn't confirm the request was sent" })
    ).toBeVisible();
    await connectVoice(page, hub);
    await expect.poll(() => hub.sockets.length).toBe(2);
    const unknown = page.getByRole('button', { name: "Couldn't confirm the request was sent" });
    await unknown.click({ force: true });
    await page.keyboard.press('Enter');
    await page.waitForTimeout(300);
    expect(hub.actions('ask_update')).toHaveLength(1);
  });

  test('Ask for an update is disabled offline and sends nothing on reconnect', async ({
    page,
    context,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub);
    hub.drop();
    await expect(page.locator('[data-ask-offline]')).toHaveText('Reconnect to ask');
    await expect(page.locator('[data-ask-update]')).toBeDisabled();
    await context.setOffline(true);
    await context.setOffline(false);
    await connectVoice(page, hub);
    await expect(page.locator('[data-ask-update]')).toBeEnabled();
    expect(hub.actions('ask_update')).toHaveLength(0);
  });

  test('keyboard only: Ask reachable and operable, focus stays on the control', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub);
    const ask = page.getByRole('button', { name: 'Ask Designer · Alpha for an update' });
    await ask.focus();
    await page.keyboard.press('Enter');
    await expect.poll(() => hub.actions('ask_update').length).toBe(1);
    await expect(page.getByRole('button', { name: 'Asking Designer · Alpha…' })).toBeFocused();
  });

  test('live region announces a live answer once; accessibility scan is clean', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    await expect(page.locator('[data-voice-announcer]')).toHaveCount(1);
    sendAnswer(hub);
    await expect(page.locator('[data-voice-announcer]')).toHaveText(
      `Answer: ${ANSWER}. Source: Designer · Alpha, today at 17:10.`
    );
    const results = await new AxeBuilder({ page }).include('scion-page-voice').analyze();
    expect(results.passes.length).toBeGreaterThan(0);
    expect(results.violations.map((v) => v.id)).toEqual([]);
  });

  test('reduced motion: no spinner', async ({ page }) => {
    await page.emulateMedia({ reducedMotion: 'reduce' });
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    hub.send(answerSource('checking'));
    await expect(page.getByText('Checking the Hub…')).toBeVisible();
    await expect(page.locator('.checking-spinner')).toBeHidden();
  });

  test('narrow widths: answer block fits and controls are touch sized', async ({ page }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub, {
      sources: [
        {
          ...REPLY_SOURCE,
          label: 'A-very-long-agent-name-designer-team · Alpha-project-with-long-name',
          mentions: ['by three o’clock tomorrow afternoon latest'],
        },
      ],
      ask_update: { action_id: 'act_1', label: 'A-very-long-agent-name-designer-team · Alpha' },
    });
    await expect(block(page)).toBeVisible();
    await noHorizontalOverflow(page);
    const box = await page.locator('[data-ask-update]').boundingBox();
    expect(box!.height).toBeGreaterThanOrEqual(44);
  });

  test('reload: answer blocks are gone, nothing autoplays or takes focus, restored cards are inert', async ({
    page,
  }) => {
    const completed = [
      {
        messageId: 'msg_hist_1',
        senderAgentSlug: 'designer',
        projectSlug: 'alpha',
        body: 'Report will be ready by three.',
        state: 'acknowledged',
        ackReason: 'completed',
        createdAt: '2026-12-22T22:10:00Z',
      },
    ];
    const hub = await installMockHub(page, {
      capabilities: ['recall_focus_v1'],
      completedReplies: completed,
    });
    await openVoice(page, hub);
    sendAnswer(hub);
    await expect(block(page)).toBeVisible();

    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('scion-page-voice').waitFor();
    await expect(page.locator('[data-reply-card="msg_hist_1"]')).toBeVisible();
    await expect(page.locator('[data-answer-state]')).toHaveCount(0);
    await expect(page.locator('[data-in-focus]')).toHaveCount(0);
    // Not connected: no Discuss control yet, and no live-region announcement.
    await expect(page.locator('[data-discuss]')).toHaveCount(0);
    await expect(page.locator('[data-voice-announcer]')).toHaveText('');

    const before = hub.received.length;
    await connectVoice(page, hub);
    await expect(page.locator('[data-discuss="msg_hist_1"]')).toBeVisible();
    await expect(
      page.getByRole('button', { name: 'Use for follow-up', pressed: true })
    ).toHaveCount(0);
    await expect(page.locator('[data-in-focus]')).toHaveCount(0);
    // Restoration and connect alone send no focus, select or playback ack.
    const sentSince = hub.received.slice(before).map((m) => `${m.type}:${m.action ?? ''}`);
    expect(sentSince.filter((s) => /focus|selected|playback\.ack|input\./.test(s))).toEqual([]);
  });

  test('Use for follow-up on a restored history card focuses silently and can be cleared', async ({
    page,
  }) => {
    const hub = await installMockHub(page, {
      capabilities: ['recall_focus_v1'],
      completedReplies: [
        {
          messageId: 'msg_hist_1',
          senderAgentSlug: 'designer',
          projectSlug: 'alpha',
          body: 'Report will be ready by three.',
          state: 'acknowledged',
          ackReason: 'completed',
          createdAt: '2026-12-22T22:10:00Z',
        },
      ],
    });
    await openVoice(page, hub);
    const discuss = page.getByRole('button', { name: 'Use for follow-up' });
    await discuss.focus();
    await page.keyboard.press('Enter');
    await expect.poll(() => hub.actions('focus').length).toBe(1);
    expect(hub.actions('focus')[0]).toMatchObject({ message_id: 'msg_hist_1' });
    await expect(
      page.getByRole('button', { name: 'Use for follow-up', pressed: true })
    ).toBeVisible();
    await expect(page.locator('[data-in-focus]')).toHaveText('Using this reply');
    await expect(page.locator('[data-focus-bar]')).toContainText(
      'Using this reply: designer · alpha'
    );
    // Silent: no playback or selection traffic.
    expect(
      hub.received.filter((m) => m.type === 'playback.ack' || m.action === 'selected')
    ).toHaveLength(0);

    await page.locator('[data-clear-focus-bar]').click();
    await expect.poll(() => hub.actions('clear_focus').length).toBe(1);
    await expect(page.locator('[data-in-focus]')).toHaveCount(0);

    // A Hub refusal resets focus with polite copy, without a global error banner, and can be dismissed.
    await discuss.click();
    hub.send({ type: 'session.error', code: 'focus_unavailable', message: 'x', recoverable: true });
    await expect(page.getByText("Couldn't use this reply.")).toBeVisible();
    await expect(
      page.getByRole('button', { name: 'Use for follow-up', pressed: true })
    ).toHaveCount(0);
    await expect(page.locator('.error-banner')).toHaveCount(0);
    const clearActionsBefore = hub.actions('clear_focus').length;
    await page.locator('[data-dismiss-focus-notice]').click();
    await expect(page.getByText("Couldn't use this reply.")).toHaveCount(0);
    expect(hub.actions('clear_focus')).toHaveLength(clearActionsBefore);
  });

  test('without the recall subprotocol the new controls never render', async ({ page }) => {
    const hub = await installMockHub(page, {
      subprotocol: FEED_SUBPROTOCOL,
      completedReplies: [
        {
          messageId: 'msg_hist_1',
          senderAgentSlug: 'designer',
          body: 'x',
          state: 'acknowledged',
          ackReason: 'completed',
          createdAt: '2026-12-22T22:10:00Z',
        },
      ],
    });
    await openVoice(page, hub);
    await expect(page.locator('[data-reply-card="msg_hist_1"]')).toBeVisible();
    await expect(page.locator('[data-discuss]')).toHaveCount(0);
    sendAnswer(hub);
    await expect(page.locator('[data-ask-update]')).toBeDisabled();
    await page.locator('[data-ask-update]').click({ force: true });
    expect(hub.actions('ask_update')).toHaveLength(0);
  });

  test('without recall_focus_v1 capability: focus control is hidden and activation sends no traffic', async ({
    page,
  }) => {
    const hub = await installMockHub(page, {
      completedReplies: [
        {
          messageId: 'msg_hist_1',
          senderAgentSlug: 'designer',
          projectSlug: 'alpha',
          body: 'Report will be ready by three.',
          state: 'acknowledged',
          ackReason: 'completed',
          createdAt: '2026-12-22T22:10:00Z',
        },
      ],
    });
    await openVoice(page, hub);
    await expect(page.locator('[data-reply-card="msg_hist_1"]')).toBeVisible();
    await expect(page.locator('[data-discuss]')).toHaveCount(0);
    await expect(page.locator('[data-in-focus]')).toHaveCount(0);
    await expect(page.locator('[data-focus-bar]')).toHaveCount(0);

    const before = hub.received.length;
    await page.evaluate(
      "import('/src/client/voice-controller.ts').then((m) => { const c = m.getVoiceController(); c.focusCard('msg_hist_1'); c.clearFocus(); })"
    );
    await expect(page.locator('[data-in-focus]')).toHaveCount(0);
    await expect(page.locator('[data-focus-bar]')).toHaveCount(0);
    expect(hub.received.slice(before)).toEqual([]);
    expect(hub.actions('focus')).toHaveLength(0);
    expect(hub.actions('clear_focus')).toHaveLength(0);
    expect(
      hub.received.filter(
        (m) =>
          m.type === 'playback.ack' ||
          m.type === 'input.start' ||
          m.type === 'draft.action' ||
          m.action === 'selected' ||
          m.action === 'ask_update'
      )
    ).toHaveLength(0);
  });

  test('reconnect without recall_focus_v1 clears stale focus state and hides focus controls', async ({
    page,
  }) => {
    const hub = await installMockHub(page, {
      capabilities: ['recall_focus_v1'],
      completedReplies: [
        {
          messageId: 'msg_hist_1',
          senderAgentSlug: 'designer',
          projectSlug: 'alpha',
          body: 'Report will be ready by three.',
          state: 'acknowledged',
          ackReason: 'completed',
          createdAt: '2026-12-22T22:10:00Z',
        },
      ],
    });
    await openVoice(page, hub);
    const discuss = page.getByRole('button', { name: 'Use for follow-up' });
    await discuss.click();
    await expect.poll(() => hub.actions('focus').length).toBe(1);
    await expect(page.locator('[data-in-focus]')).toHaveText('Using this reply');
    await expect(page.locator('[data-focus-bar]')).toContainText(
      'Using this reply: designer · alpha'
    );

    hub.setCapabilities([]);
    hub.drop();
    await connectVoice(page, hub);

    await expect(page.locator('[data-discuss]')).toHaveCount(0);
    await expect(page.locator('[data-in-focus]')).toHaveCount(0);
    await expect(page.locator('[data-focus-bar]')).toHaveCount(0);

    const focusBefore = hub.actions('focus').length;
    const clearBefore = hub.actions('clear_focus').length;
    await page.evaluate(
      "import('/src/client/voice-controller.ts').then((m) => { const c = m.getVoiceController(); c.focusCard('msg_hist_1'); c.clearFocus(); })"
    );
    await expect(page.locator('[data-in-focus]')).toHaveCount(0);
    expect(hub.actions('focus')).toHaveLength(focusBefore);
    expect(hub.actions('clear_focus')).toHaveLength(clearBefore);
  });

  test('microphone is never started by the new controls', async ({ page }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);
    sendAnswer(hub);
    await page.getByRole('button', { name: 'Ask Designer · Alpha for an update' }).click();
    await expect.poll(() => hub.actions('ask_update').length).toBe(1);
    expect(hub.received.filter((m) => m.type === 'input.start')).toHaveLength(0);
    await expect(page.locator('[data-connection]')).toHaveAttribute('data-connection', 'connected');
  });

  test('W3 Spoken summary + Read full reply S7 disclosure (textContent only, Esc/Close focus return, axe clean)', async ({
    page,
  }) => {
    const xssBody =
      '<script>window.__w3xss=1</script><img src=x onerror="window.__w3xss=2">Original verbatim reply: we chose teal.';
    const hub = await installMockHub(page, {
      sources: {
        msg_9: {
          status: 200,
          body: {
            messageId: 'msg_9',
            kind: 'reply',
            delegateId: 'd1',
            conversationId: 'c1',
            agentId: 'a1',
            agentSlug: 'designer',
            speaker: 'designer',
            recipient: 'you',
            projectSlug: 'alpha',
            body: xssBody,
            recordedAt: '2026-12-22T22:10:00Z',
            heard: 'played',
            replyState: 'acknowledged',
            verifiedLink: true,
            parentStatus: 'verified',
          },
        },
      },
    });
    await openVoice(page, hub);
    sendAnswer(hub);

    // "Spoken summary" and matching caption render once.
    const summaryItem = turn(page).locator('[data-spoken-summary]');
    await expect(summaryItem).toHaveCount(1);
    await expect(summaryItem).toContainText('Spoken summary');
    await expect(summaryItem).toContainText(ANSWER);

    const opener = block(page).getByRole('button', { name: 'Read full reply' });
    await expect(opener).toBeVisible();
    await opener.focus();
    await page.keyboard.press('Enter');

    const disclosure = page.getByRole('region', { name: 'Original reply' });
    await expect(disclosure).toBeVisible();
    const bodyEl = disclosure.locator('[data-source-disclosure-body]');
    await expect(bodyEl).toHaveText(xssBody);
    const childCount = await bodyEl.evaluate((el) => el.childElementCount);
    expect(childCount).toBe(0);
    await noHorizontalOverflow(page);

    const openerBox = await opener.boundingBox();
    expect(openerBox!.height).toBeGreaterThanOrEqual(44);
    const closeBtn = disclosure.getByRole('button', { name: 'Close' });
    const closeBox = await closeBtn.boundingBox();
    expect(closeBox!.height).toBeGreaterThanOrEqual(44);

    const axe = await new AxeBuilder({ page }).include('scion-page-voice').analyze();
    expect(axe.passes.length).toBeGreaterThan(0);
    expect(axe.violations.map((v) => v.id)).toEqual([]);

    // Esc closes disclosure and restores focus to opener.
    await page.keyboard.press('Escape');
    await expect(disclosure).toHaveCount(0);
    await expect(opener).toBeFocused();

    // Reopen and Close button restores focus to opener.
    await opener.click();
    await expect(disclosure).toBeVisible();
    await closeBtn.click();
    await expect(disclosure).toHaveCount(0);
    await expect(opener).toBeFocused();
  });

  test('W3 S7 unavailable (404), expired (410), and revoked/missing-parent states render clean copy', async ({
    page,
  }) => {
    const hub = await installMockHub(page, {
      sources: {
        msg_unavail: {
          status: 404,
          body: { error: { code: 'source_unavailable', message: 'Source is not available' } },
        },
        msg_expired: {
          status: 410,
          body: { error: { code: 'source_expired', message: 'Source expired' } },
        },
        msg_revoked: {
          status: 200,
          body: {
            messageId: 'msg_revoked',
            kind: 'reply',
            delegateId: 'd1',
            conversationId: 'c1',
            agentId: 'a1',
            agentSlug: 'designer',
            speaker: 'designer',
            recipient: 'you',
            projectSlug: 'alpha',
            body: 'Status update: waiting on review.',
            recordedAt: '2026-12-20T18:00:00Z',
            heard: 'expired_unheard',
            replyState: 'revoked',
            revoked: true,
            verifiedLink: false,
            parentStatus: 'missing_parent',
          },
        },
      },
    });
    await openVoice(page, hub);

    hub.send(
      answerSource('verified', {
        utterance_id: 'utt_unavail',
        sources: [
          { ...REPLY_SOURCE, ref: 's_u', card_ref: { message_id: 'msg_unavail', kind: 'reply' } },
        ],
      })
    );
    hub.send(
      answerSource('verified', {
        utterance_id: 'utt_expired',
        sources: [
          { ...REPLY_SOURCE, ref: 's_e', card_ref: { message_id: 'msg_expired', kind: 'reply' } },
        ],
      })
    );
    hub.send(
      answerSource('verified', {
        utterance_id: 'utt_revoked',
        sources: [
          { ...REPLY_SOURCE, ref: 's_r', card_ref: { message_id: 'msg_revoked', kind: 'reply' } },
        ],
      })
    );

    await page.locator('[data-read-full-reply="msg_unavail"]').click();
    await expect(page.locator('[data-source-disclosure-state="unavailable"]')).toContainText(
      'That source is no longer available to you.'
    );
    await expect(page.locator('[data-source-disclosure-body]')).toHaveCount(0);

    await page.locator('[data-read-full-reply="msg_expired"]').click();
    await expect(page.locator('[data-source-disclosure-state="expired"]')).toContainText(
      'The original is older than 7 days and is no longer kept.'
    );
    await expect(page.locator('[data-source-disclosure-body]')).toHaveCount(0);

    await page.locator('[data-read-full-reply="msg_revoked"]').click();
    await expect(page.locator('[data-source-disclosure-revoked]')).toContainText(
      'Expired before you heard it'
    );
    await expect(page.locator('[data-source-disclosure-missing-parent]')).toContainText(
      'Not linked to a request'
    );
    await expect(page.locator('[data-source-disclosure-body]')).toHaveText(
      'Status update: waiting on review.'
    );
  });

  test('W3 full read uses source card as visible transcript with playback indicator and immediate Stop; distinct speech stays accessible', async ({
    page,
  }) => {
    const fullText = 'First we clarified scope, then shared a riddle, and chose teal.';
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    hub.send({
      type: 'reply.card',
      message_id: 'msg_live_1',
      sender: 'designer',
      project: 'alpha',
      summary: fullText,
      arrival_seq: 1,
      playback_state: 'playing',
    });
    hub.send({
      type: 'playback.start',
      playback_id: 'pb_live_1',
      stream_id: 1,
      generation: 1,
      message_ids: ['msg_live_1'],
      kind: 'reply',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
    });
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_live_1',
      seq: 1,
      text: fullText,
      final: true,
      playback_id: 'pb_live_1',
      generation: 1,
    });

    const card = page.locator('[data-reply-card="msg_live_1"]');
    await expect(card.locator('[data-playback-transcript="source"]')).toHaveText(
      'Original transcript'
    );
    await expect(card.locator('.caption-item')).toHaveCount(0);
    await expect(card.locator('[data-reply-body="msg_live_1"]')).toHaveText(fullText);

    // Immediate Stop cancels playback without starting capture.
    await card.locator('[data-reply-stop-button="msg_live_1"]').click();
    await expect
      .poll(() => hub.received.filter((m) => m.type === 'session.cancel').length)
      .toBeGreaterThanOrEqual(1);
    expect(hub.received.filter((m) => m.type === 'input.start')).toHaveLength(0);

    // Distinct spoken summary on a second card stays accessible alongside preserved written card.
    hub.send({
      type: 'reply.card',
      message_id: 'msg_live_2',
      sender: 'reviewer',
      project: 'beta',
      summary: fullText,
      arrival_seq: 2,
      playback_state: 'completed',
    });
    hub.send({
      type: 'playback.start',
      playback_id: 'pb_live_2',
      stream_id: 2,
      generation: 2,
      message_ids: ['msg_live_2'],
      kind: 'reply',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
    });
    hub.send({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_live_2',
      seq: 1,
      text: 'Summary: clarified scope, riddle, teal.',
      final: true,
      playback_id: 'pb_live_2',
      generation: 2,
    });

    const card2 = page.locator('[data-reply-card="msg_live_2"]');
    await expect(card2.locator('[data-reply-body="msg_live_2"]')).toHaveText(fullText);
    await expect(card2.locator('.caption-item')).toHaveCount(1);
    await expect(card2.locator('.caption-item')).toContainText(
      'Summary: clarified scope, riddle, teal.'
    );
  });

  test('W3 toolbar Stop and checking-row Stop restore keyboard focus on Enter and Space', async ({
    page,
  }) => {
    const hub = await installMockHub(page);
    await openVoice(page, hub);

    // 1. Toolbar Stop via Enter -> focus moves to Mute button.
    hub.send({
      type: 'playback.start',
      playback_id: 'pb_focus_enter',
      stream_id: 1,
      generation: 1,
      kind: 'assistant',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
    });
    const toolbarStop = page.locator('[data-voice-strip-stop]');
    await expect(toolbarStop).toBeVisible();
    await expect(toolbarStop).toContainText('Stop playback');
    await expect(page.locator('.status-bar [data-voice-stop]')).toHaveCount(0);
    await toolbarStop.focus();
    await page.keyboard.press('Enter');
    await expect(toolbarStop).toHaveCount(0);
    await expect(page.locator('[data-voice-strip-mute]')).toBeFocused();

    // 2. Toolbar Stop via Space -> focus moves to Mute button.
    hub.send({
      type: 'playback.start',
      playback_id: 'pb_focus_space',
      stream_id: 2,
      generation: 2,
      kind: 'assistant',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
    });
    await expect(toolbarStop).toBeVisible();
    await toolbarStop.focus();
    await page.keyboard.press('Space');
    await expect(toolbarStop).toHaveCount(0);
    await expect(page.locator('[data-voice-strip-mute]')).toBeFocused();

    // 3. Checking-row Stop via Enter -> focus moves to feed heading.
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_focus_enter',
      state: 'checking',
      sources: [],
    });
    const checkingStop = page.locator('[data-answer-state="checking"] [data-voice-stop]');
    await expect(checkingStop).toBeVisible();
    await expect(checkingStop).toHaveText('Stop checking');
    await checkingStop.focus();
    await page.keyboard.press('Enter');
    await expect(checkingStop).toHaveCount(0);
    await expect(page.locator('[data-voice-feed-heading]')).toBeFocused();

    // 4. Checking-row Stop via Space -> focus moves to feed heading.
    hub.send({
      type: 'answer.source',
      utterance_id: 'utt_focus_space',
      state: 'checking',
      sources: [],
    });
    await expect(checkingStop).toBeVisible();
    await checkingStop.focus();
    await page.keyboard.press('Space');
    await expect(checkingStop).toHaveCount(0);
    await expect(page.locator('[data-voice-feed-heading]')).toBeFocused();
  });

  for (const vp of [
    { name: 'desktop', width: 1280, height: 800 },
    { name: 'mobile-320', width: 320, height: 700 },
  ]) {
    test(`W3 + ReplyRenderer (${vp.name}): summary -> full -> failure -> retry full -> Stop with late summary rejection`, async ({
      page,
    }) => {
      await page.setViewportSize({ width: vp.width, height: vp.height });
      const hub = await installMockHub(page, {
        capabilities: ['recall_focus_v1', 'reply_renderer_v1', 'play_retry_v1'],
      });
      await openVoice(page, hub);

      const originalBody =
        'Deployment finished for `api-worker` (id 37a7a707-8a8a-48f6-9328-1596f072ef78). Note: check staging logs before Friday.';
      const summaryText =
        'The coordinator says deployment finished, and staging logs still need a check before Friday. Technical details are in the written reply.';
      const fullText =
        'Reply from coordinator. Deployment finished for api worker. Note: check staging logs before Friday. Technical details are in the written reply.';

      hub.send({
        type: 'reply.card',
        message_id: 'msg_rr_e2e',
        sender: 'coordinator',
        project: 'scion',
        summary: originalBody,
        arrival_seq: 1,
        playback_state: 'completed',
        has_summary: true,
        active_rendition: 'summary',
      });
      hub.send({
        type: 'playback.start',
        playback_id: 'pb_rr_e2e_sum',
        stream_id: 1,
        generation: 1,
        message_ids: ['msg_rr_e2e'],
        kind: 'reply',
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 1,
        rendition: 'summary',
      });
      hub.send({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'cap_rr_e2e_sum',
        seq: 1,
        text: summaryText,
        final: true,
        playback_id: 'pb_rr_e2e_sum',
        rendition: 'summary',
      });
      hub.send({
        type: 'playback.end',
        playback_id: 'pb_rr_e2e_sum',
        generation: 1,
        reason: 'completed',
        last_sent_seq: 1,
      });

      const card = page.locator('[data-reply-card="msg_rr_e2e"]');
      await expect(card.locator('[data-reply-original-body="msg_rr_e2e"]')).toHaveText(
        originalBody
      );
      await expect(card.locator('[data-caption-rendition-label="summary"]')).toHaveText(
        'Spoken summary'
      );

      // 1. Read full reply -> single action with rendition: 'full', summary not relabeled.
      const readFullBtn = card.locator('[data-reply-read-full-button="msg_rr_e2e"]');
      await readFullBtn.focus();
      await page.keyboard.press('Enter');
      await expect
        .poll(() =>
          hub
            .actions('selected')
            .filter((a) => a.message_id === 'msg_rr_e2e' && a.rendition === 'full')
        )
        .toHaveLength(1);
      const attempt1 = String(
        hub.actions('selected').find((a) => a.message_id === 'msg_rr_e2e' && a.rendition === 'full')
          ?.attempt_id
      );
      await expect(card.locator('[data-caption-rendition-label="full"]')).toHaveCount(0);

      // 2. Full read fails -> previous Spoken summary restored, single inline role="status" failure,
      //    Read full reply becomes "Try again".
      hub.send({
        type: 'reply.card',
        message_id: 'msg_rr_e2e',
        sender: 'coordinator',
        project: 'scion',
        summary: originalBody,
        arrival_seq: 1,
        playback_state: 'speech_failed',
        has_summary: true,
        attempt_id: attempt1,
      });
      await expect(card.locator('[data-caption-rendition-label="summary"]')).toHaveText(
        'Spoken summary'
      );
      const statusEl = card.locator('[data-reply-play-status="msg_rr_e2e"]');
      await expect(statusEl).toHaveAttribute('role', 'status');
      await expect(statusEl).toContainText('Audio still unavailable');
      await expect(page.locator('[data-card-play-announcer]')).not.toContainText(
        'Audio still unavailable'
      );
      await expect(readFullBtn).toHaveText('Try again');

      // 3. Retry full + late summary caption ignored.
      await readFullBtn.click();
      await expect
        .poll(() =>
          hub
            .actions('selected')
            .filter((a) => a.message_id === 'msg_rr_e2e' && a.rendition === 'full')
        )
        .toHaveLength(2);
      const attempt2 = String(
        hub
          .actions('selected')
          .filter((a) => a.message_id === 'msg_rr_e2e' && a.rendition === 'full')[1]?.attempt_id
      );

      hub.send({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'cap_rr_e2e_late_sum',
        seq: 9,
        text: 'STALE LATE SUMMARY',
        final: true,
        playback_id: 'pb_rr_e2e_sum',
        attempt_id: attempt1,
        rendition: 'summary',
      });
      await expect(card.locator('[data-caption-span="cap_rr_e2e_late_sum"]')).toHaveCount(0);

      // 4. Retry full plays -> single global Stop playback + card-local Stop playback.
      hub.send({
        type: 'playback.start',
        playback_id: 'pb_rr_e2e_full',
        stream_id: 2,
        generation: 2,
        message_ids: ['msg_rr_e2e'],
        kind: 'reply',
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 1,
        attempt_id: attempt2,
        rendition: 'full',
      });
      hub.send({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'cap_rr_e2e_full',
        seq: 1,
        text: fullText,
        final: false,
        playback_id: 'pb_rr_e2e_full',
        attempt_id: attempt2,
        rendition: 'full',
      });
      await expect(card.locator('[data-caption-rendition-label="full"]')).toHaveText(
        'Full reply caption'
      );
      await expect(page.locator('[data-voice-strip-stop]')).toHaveCount(1);
      const cardStop = card.locator('[data-reply-stop-button="msg_rr_e2e"]');
      await expect(cardStop).toBeVisible();

      // 5. Card-local Stop playback via Enter -> focus restored to Read full reply (initiating control).
      await cardStop.focus();
      await page.keyboard.press('Enter');
      await expect(cardStop).toHaveCount(0);
      await expect(readFullBtn).toBeFocused();
      await expect(card.locator('[data-reply-original-body="msg_rr_e2e"]')).toHaveText(
        originalBody
      );
    });
  }
});
