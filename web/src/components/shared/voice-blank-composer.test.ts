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

// @vitest-environment happy-dom

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import './voice-draft-card.js';
import './voice-blank-composer.js';
import type { ScionVoiceDraftCard } from './voice-draft-card.js';
import type { ComposerAgentOption, ScionVoiceBlankComposer } from './voice-blank-composer.js';
import {
  createInitialVoiceDraftMachineState,
  reduceVoiceDraftState,
  selectActionCounters,
} from '../../client/voice-draft-reducer.js';
import type { DraftUpdateMessage, ToolResultMessage } from '../../client/voice-protocol.js';

interface RestorationFile {
  vectors: Array<{
    id: string;
    slice: string;
    initial_state: { connected: boolean; draft_granted: boolean; user_id: string };
    steps: Array<{
      event: {
        kind: string;
        msg?: Record<string, unknown>;
        actionId?: string;
        agentId?: string;
        body?: string;
        recipientLabel?: string;
        projectLabel?: string;
        offerDraftId?: string;
      };
      expect: {
        draft_id?: string;
        composer_phase?: string;
        notice?: string;
        notice_forbidden_substrings?: string[];
        ui_controls: {
          enabled: string[];
          disabled: string[];
          absent: string[];
          spinner_active: boolean;
        };
        focus_target: string;
        focus_forbidden?: string[];
      };
    }>;
  }>;
}

const SAMPLE_AGENTS: readonly ComposerAgentOption[] = [
  { id: '11111111-1111-1111-1111-111111111111', name: 'Build', projectLabel: 'Atlas' },
  { id: '22222222-2222-2222-2222-222222222222', name: 'OldAgent', projectLabel: 'Atlas' },
];

describe('<scion-voice-blank-composer>', () => {
  afterEach(() => {
    (document.activeElement as HTMLElement | null)?.blur?.();
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  async function mountComposer(
    opts: {
      agents?: readonly ComposerAgentOption[];
      loadAgents?: () => Promise<readonly ComposerAgentOption[]>;
      connected?: boolean;
      draftGranted?: boolean;
    } = {}
  ): Promise<ScionVoiceBlankComposer> {
    const el = document.createElement('scion-voice-blank-composer') as ScionVoiceBlankComposer;
    el.connected = opts.connected ?? true;
    el.draftGranted = opts.draftGranted ?? true;
    el.loadAgents = opts.loadAgents ?? (() => Promise.resolve(opts.agents ?? SAMPLE_AGENTS));
    el.composer = {
      phase: 'open',
      agentId: '',
      recipientLabel: '',
      projectLabel: '',
      body: '',
    };
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelector('[data-composer-recipient]')).not.toBeNull()
    );
    await el.updateComplete;
    return el;
  }

  it('starts strictly blank with zero preselection even when only 1 authorized agent exists, and shows project with each agent', async () => {
    const el = await mountComposer({
      agents: [{ id: 'only-1', name: 'Solo', projectLabel: 'Core' }],
    });
    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelectorAll('[data-composer-recipient] option').length).toBe(2)
    );
    const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-composer-recipient]')!;
    const textarea = el.shadowRoot!.querySelector<HTMLTextAreaElement>('[data-composer-body]')!;
    const sendBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-composer-send]')!;

    expect(select.value).toBe('');
    expect(textarea.value).toBe('');
    expect(sendBtn.getAttribute('aria-disabled')).toBe('true');
    expect(select.options[1].textContent).toContain('Solo');
    expect(select.options[1].textContent).toContain('Core');
    expect(el.shadowRoot!.querySelector('[data-draft-check-status]')).toBeNull();
  });

  it('enforces the 4096 UTF-8 byte cap with zero silent truncation and disables Send when exceeded', async () => {
    const el = await mountComposer();
    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelectorAll('[data-composer-recipient] option').length).toBe(3)
    );
    const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-composer-recipient]')!;
    const textarea = el.shadowRoot!.querySelector<HTMLTextAreaElement>('[data-composer-body]')!;
    const sendBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-composer-send]')!;

    // Verify no maxlength attribute that could silently truncate input.
    expect(textarea.getAttribute('maxlength')).toBeNull();

    select.value = SAMPLE_AGENTS[0].id;
    select.dispatchEvent(new Event('change'));

    // 1025 4-byte emoji = 4100 UTF-8 bytes (> 4096)
    const overText = '😀'.repeat(1025);
    textarea.value = overText;
    textarea.dispatchEvent(new Event('input'));
    await el.updateComplete;

    expect(textarea.value).toBe(overText); // zero silent truncation!
    expect(sendBtn.getAttribute('aria-disabled')).toBe('true');
    expect(
      el.shadowRoot!.querySelector('[data-composer-byte-count]')?.getAttribute('data-over-limit')
    ).toBe('true');
    expect(el.shadowRoot!.querySelector('[data-composer-error]')?.textContent).toContain('4,096');

    const submitted = vi.fn();
    el.addEventListener('voice-composer-submit', submitted);
    sendBtn.click();
    expect(submitted).not.toHaveBeenCalled();
  });

  it('handles Escape key and Stop waiting mid-submit without locking out Cancel', async () => {
    const el = await mountComposer();
    const canceled = vi.fn();
    el.addEventListener('voice-composer-cancel', canceled);

    el.composer = {
      phase: 'submitting',
      activeActionId: 'act_sub_1',
      agentId: SAMPLE_AGENTS[0].id,
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      body: 'In flight',
    };
    await el.updateComplete;

    const cancelBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-composer-cancel]')!;
    expect(cancelBtn.textContent?.trim()).toBe('Stop waiting');
    expect(cancelBtn.disabled).toBe(false);
    expect(cancelBtn.getAttribute('aria-disabled')).toBeNull();

    el.shadowRoot!.querySelector('[data-composer-card]')!.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })
    );
    expect(canceled).toHaveBeenCalledTimes(1);
  });

  it('shows error placeholder in recipient select and recovers on Retry when agent load fails', async () => {
    let shouldFail = true;
    const el = await mountComposer({
      loadAgents: () =>
        shouldFail ? Promise.reject(new Error('network')) : Promise.resolve(SAMPLE_AGENTS),
    });

    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelector('[data-composer-agents-error]')).not.toBeNull()
    );
    const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-composer-recipient]')!;
    expect(select.options.length).toBe(1);
    expect(select.options[0].textContent?.trim()).toBe("Couldn't load authorized agents");

    shouldFail = false;
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-composer-agents-retry]')!.click();
    await vi.waitFor(() => expect(select.options.length).toBe(3));
    expect(select.options[0].textContent?.trim()).toBe('Choose an authorized agent…');
  });

  it('shows Open conversation and Dismiss on unconfirmed with zero Check status button', async () => {
    const el = await mountComposer();
    el.composer = {
      phase: 'unconfirmed',
      agentId: '11111111-1111-1111-1111-111111111111',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      body: 'Uncertain msg',
      notice: 'Delivery unconfirmed. It may or may not have been sent.',
    };
    await el.updateComplete;

    const link = el.shadowRoot!.querySelector<HTMLAnchorElement>(
      '[data-composer-open-conversation]'
    );
    const dismissBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-composer-dismiss]');
    expect(link).not.toBeNull();
    expect(link!.getAttribute('href')).toBe('/agents/11111111-1111-1111-1111-111111111111');
    expect(dismissBtn).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-draft-check-status]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-composer-send]')).toBeNull();
  });

  it('replays all 4 W4 fixtures through the real reducer, draft card, and blank composer', async () => {
    const fixturePath = resolve(
      process.cwd(),
      '../pkg/voiceproto/testdata/draft_restoration_vectors.json'
    );
    const file = JSON.parse(readFileSync(fixturePath, 'utf8')) as RestorationFile;
    const w4Fixtures = file.vectors.filter((v) => v.slice === 'W4');
    expect(w4Fixtures.length).toBeGreaterThanOrEqual(4);

    for (const fx of w4Fixtures) {
      document.body.innerHTML = '';
      let state = createInitialVoiceDraftMachineState(1, fx.initial_state.user_id);

      let card: ScionVoiceDraftCard | null = null;
      const composerEl = document.createElement(
        'scion-voice-blank-composer'
      ) as ScionVoiceBlankComposer;
      composerEl.connected = fx.initial_state.connected;
      composerEl.draftGranted = fx.initial_state.draft_granted;
      composerEl.loadAgents = () => Promise.resolve(SAMPLE_AGENTS);
      composerEl.composer = state.composer;
      document.body.appendChild(composerEl);
      await composerEl.updateComplete;

      for (let i = 0; i < fx.steps.length; i++) {
        const step = fx.steps[i];
        const ev = step.event;
        switch (ev.kind) {
          case 'wire.draft_update':
            state = reduceVoiceDraftState(state, {
              kind: 'wire.draft_update',
              msg: ev.msg as unknown as DraftUpdateMessage,
              nowMs: 1000 + i * 100,
            }).state;
            break;
          case 'wire.tool_result':
            state = reduceVoiceDraftState(state, {
              kind: 'wire.tool_result',
              msg: ev.msg as unknown as ToolResultMessage,
            }).state;
            break;
          case 'user.composer_open':
            state = reduceVoiceDraftState(state, {
              kind: 'user.composer_open',
              ...(ev.offerDraftId ? { offerDraftId: ev.offerDraftId } : {}),
            }).state;
            break;
          case 'user.composer_submit':
            state = reduceVoiceDraftState(state, {
              kind: 'user.composer_submit',
              actionId: ev.actionId!,
              agentId: ev.agentId!,
              body: ev.body!,
              recipientLabel: ev.recipientLabel ?? '',
              ...(ev.projectLabel ? { projectLabel: ev.projectLabel } : {}),
              ...(ev.offerDraftId ? { offerDraftId: ev.offerDraftId } : {}),
              nowMs: 1000 + i * 100,
              connected: fx.initial_state.connected,
              draftGranted: fx.initial_state.draft_granted,
            }).state;
            break;
          case 'user.composer_cancel':
            state = reduceVoiceDraftState(state, { kind: 'user.composer_cancel' }).state;
            break;
        }

        if (state.drafts[0]) {
          if (!card) {
            card = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
            card.draft = state.drafts[0];
            document.body.appendChild(card);
          } else {
            card.draft = state.drafts[0];
          }
          await card.updateComplete;
        }
        composerEl.composer = state.composer;
        await composerEl.updateComplete;
        if (state.composer.phase === 'open') {
          await vi.waitFor(() =>
            expect(
              composerEl.shadowRoot!.querySelectorAll('[data-composer-recipient] option').length
            ).toBe(3)
          );
          await composerEl.updateComplete;
        }

        const ctrlMap: Record<string, HTMLElement | null> = {
          compose: card?.shadowRoot?.querySelector('[data-draft-compose]') ?? null,
          dismiss:
            composerEl.shadowRoot?.querySelector('[data-composer-dismiss]') ??
            card?.shadowRoot?.querySelector('[data-draft-dismiss]') ??
            null,
          send: card?.shadowRoot?.querySelector('[data-draft-send]') ?? null,
          edit: card?.shadowRoot?.querySelector('[data-draft-edit]') ?? null,
          cancel: card?.shadowRoot?.querySelector('[data-draft-cancel]') ?? null,
          check_status:
            composerEl.shadowRoot?.querySelector('[data-draft-check-status]') ??
            card?.shadowRoot?.querySelector('[data-draft-check-status]') ??
            null,
          composer_recipient_picker:
            composerEl.shadowRoot?.querySelector('[data-composer-recipient]') ?? null,
          composer_body: composerEl.shadowRoot?.querySelector('[data-composer-body]') ?? null,
          composer_send: composerEl.shadowRoot?.querySelector('[data-composer-send]') ?? null,
          composer_cancel: composerEl.shadowRoot?.querySelector('[data-composer-cancel]') ?? null,
          open_conversation:
            composerEl.shadowRoot?.querySelector('[data-composer-open-conversation]') ?? null,
        };

        const ui = step.expect.ui_controls;
        for (const name of ui.enabled) {
          const target = ctrlMap[name];
          expect(target, `${fx.id} step ${i}: enabled control ${name}`).not.toBeNull();
          expect(target!.getAttribute('aria-disabled')).not.toBe('true');
          expect((target as HTMLButtonElement).disabled ?? false).toBe(false);
        }
        for (const name of ui.disabled) {
          const target = ctrlMap[name];
          expect(target, `${fx.id} step ${i}: disabled control ${name}`).not.toBeNull();
          const isDisabled =
            target!.getAttribute('aria-disabled') === 'true' ||
            Boolean((target as HTMLButtonElement).disabled);
          expect(isDisabled, `${fx.id} step ${i}: ${name} should be disabled`).toBe(true);
        }
        for (const name of ui.absent) {
          expect(ctrlMap[name], `${fx.id} step ${i}: absent control ${name}`).toBeNull();
        }
        const spinnerPresent = Boolean(
          composerEl.shadowRoot?.querySelector('[data-composer-spinner]')
        );
        expect(spinnerPresent, `${fx.id} step ${i}: spinner`).toBe(ui.spinner_active);

        if (step.expect.focus_target === 'composer_recipient') {
          expect(composerEl.shadowRoot?.activeElement).toBe(
            composerEl.shadowRoot?.querySelector('[data-composer-recipient]')
          );
        }
      }

      // Sanity: drafts counter stays 0 across all W4 blank-composer flows.
      expect(selectActionCounters(state).drafts).toBe(0);
    }
  });

  it('W6: updates unconfirmed composer status from Delivery unconfirmed to Sent or Not sent with polite aria-live and zero focus move', async () => {
    const el = await mountComposer();
    el.composer = {
      phase: 'unconfirmed',
      unconfirmedActionId: 'act_w6_ui_1',
      lateStatus: 'delivery_unconfirmed',
      agentId: SAMPLE_AGENTS[0].id,
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      body: 'Slow confirm message',
      notice: 'Delivery unconfirmed. It may or may not have been sent.',
    };
    await el.updateComplete;

    const dismissBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-composer-dismiss]')!;
    dismissBtn.focus();
    expect(el.shadowRoot!.activeElement).toBe(dismissBtn);

    const notice = el.shadowRoot!.querySelector('[data-composer-notice]')!;
    expect(notice.getAttribute('role')).toBe('status');
    expect(notice.getAttribute('aria-live')).toBe('polite');
    expect(el.shadowRoot!.querySelector('[data-composer-heading]')?.textContent).toContain(
      'Delivery unconfirmed'
    );

    // Late accepted updates visible status to Sent without moving focus.
    el.composer = {
      ...el.composer,
      lateStatus: 'sent',
      notice: 'Message sent to Build · Atlas.',
    };
    await el.updateComplete;

    expect(
      el
        .shadowRoot!.querySelector('[data-composer-card]')
        ?.getAttribute('data-composer-late-status')
    ).toBe('sent');
    expect(el.shadowRoot!.querySelector('[data-composer-heading]')?.textContent).toContain('Sent');
    expect(el.shadowRoot!.querySelector('[data-composer-notice]')?.textContent).toContain(
      'Message sent to Build · Atlas.'
    );
    expect(el.shadowRoot!.querySelector('[data-composer-open-conversation]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-composer-send]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-draft-check-status]')).toBeNull();
    expect(el.shadowRoot!.activeElement).toBe(dismissBtn);

    // Late denied/ambiguous updates visible status to Not sent without moving focus.
    el.composer = {
      ...el.composer,
      lateStatus: 'not_sent',
      notice: 'Not sent.',
    };
    await el.updateComplete;

    expect(
      el
        .shadowRoot!.querySelector('[data-composer-card]')
        ?.getAttribute('data-composer-late-status')
    ).toBe('not_sent');
    expect(el.shadowRoot!.querySelector('[data-composer-heading]')?.textContent).toContain(
      'Not sent'
    );
    expect(el.shadowRoot!.querySelector('[data-composer-notice]')?.textContent).toContain(
      'Not sent.'
    );
    expect(el.shadowRoot!.querySelector('[data-composer-open-conversation]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-composer-dismiss]')).not.toBeNull();
    expect(el.shadowRoot!.activeElement).toBe(dismissBtn);
  });
});
