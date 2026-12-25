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

import { describe, it, expect, afterEach, vi } from 'vitest';
import './reincarnate-dialog.js';
import type { ScionReincarnateDialog, ReincarnateChoiceDetail } from './reincarnate-dialog.js';
import {
  REINCARNATE_CONFIRM_MESSAGE,
  REINCARNATE_CUSTOM_INSTRUCTIONS_DELIMITER,
  REINCARNATE_CUSTOM_INSTRUCTIONS_HEADER,
  REINCARNATE_CUSTOM_INSTRUCTIONS_MAX_LENGTH,
  REINCARNATE_PREPARE_MESSAGE,
  buildReincarnatePrepareMessage,
  reincarnatePrepareAvailability,
} from '../../shared/agent-reincarnate.js';
import type { Agent } from '../../shared/types.js';

function makeAgent(overrides: Partial<Agent> = {}): Agent {
  return {
    id: 'agent-1',
    name: 'worker-1',
    projectId: 'proj-1',
    template: 'default',
    phase: 'running',
    messageMode: 'project',
    _capabilities: { actions: ['read', 'lifecycle', 'message'] },
    ...overrides,
  };
}

describe('reincarnatePrepareAvailability', () => {
  it('returns available for a running messageable agent', () => {
    expect(reincarnatePrepareAvailability(makeAgent({ phase: 'running' }))).toEqual({
      available: true,
      reason: '',
    });
  });

  it('returns available for hub-suspended and user-suspended agents', () => {
    expect(
      reincarnatePrepareAvailability(makeAgent({ phase: 'suspended', suspendReason: 'idle' }))
    ).toEqual({ available: true, reason: '' });
    expect(
      reincarnatePrepareAvailability(makeAgent({ phase: 'suspended', suspendReason: 'user' }))
    ).toEqual({ available: true, reason: '' });
    expect(reincarnatePrepareAvailability(makeAgent({ phase: 'suspended' }))).toEqual({
      available: true,
      reason: '',
    });
  });

  it('returns unavailable for shell agents', () => {
    expect(reincarnatePrepareAvailability(makeAgent({ harnessConfig: 'shell' }))).toEqual({
      available: false,
      reason: "Shell agents can't receive messages.",
    });
    expect(
      reincarnatePrepareAvailability(makeAgent({ appliedConfig: { harnessConfig: 'shell' } }))
    ).toEqual({
      available: false,
      reason: "Shell agents can't receive messages.",
    });
  });

  it('returns unavailable when messageMode is none or messaging is denied', () => {
    expect(reincarnatePrepareAvailability(makeAgent({ messageMode: 'none' }))).toEqual({
      available: false,
      reason: "This agent can't receive messages.",
    });

    const denied = reincarnatePrepareAvailability(
      makeAgent({
        _messageability: { canMessage: false, canReachViewer: false, reason: 'missing_permission' },
      })
    );
    expect(denied.available).toBe(false);
    expect(denied.reason).toContain('permission');

    expect(
      reincarnatePrepareAvailability(makeAgent({ _capabilities: { actions: ['read'] } }))
    ).toEqual({
      available: false,
      reason: "This agent can't receive messages.",
    });
  });

  it.each(['stopped', 'halted', 'error', 'created'] as const)(
    'returns unavailable for %s phase',
    (phase) => {
      expect(reincarnatePrepareAvailability(makeAgent({ phase }))).toEqual({
        available: false,
        reason: 'The agent must be running to prepare its own handoff. Use Reincarnate now.',
      });
    }
  );

  it('returns unavailable while an agent is launching', () => {
    const res = reincarnatePrepareAvailability(
      makeAgent({
        phase: 'provisioning',
        launch: {
          state: 'provisioning',
          kind: 'start',
          startedAt: '2026-11-28T12:00:00Z',
        },
      })
    );
    expect(res.available).toBe(false);
    expect(res.reason).toContain('must be running');
  });

  it('includes the five-step handoff contract in REINCARNATE_PREPARE_MESSAGE', () => {
    expect(REINCARNATE_PREPARE_MESSAGE).toContain('scion reincarnate --handoff-template');
    expect(REINCARNATE_PREPARE_MESSAGE).toContain('scion reincarnate --dry-run');
    expect(REINCARNATE_PREPARE_MESSAGE).toContain('scion reincarnate --handoff-file <file>');
  });
});

describe('buildReincarnatePrepareMessage', () => {
  it('returns REINCARNATE_PREPARE_MESSAGE unchanged for undefined, empty, or whitespace-only input', () => {
    expect(buildReincarnatePrepareMessage()).toBe(REINCARNATE_PREPARE_MESSAGE);
    expect(buildReincarnatePrepareMessage('')).toBe(REINCARNATE_PREPARE_MESSAGE);
    expect(buildReincarnatePrepareMessage('   \n\t\r\n  ')).toBe(REINCARNATE_PREPARE_MESSAGE);
  });

  it('appends non-empty custom instructions after a clear delimiter without altering fixed text', () => {
    const result = buildReincarnatePrepareMessage('  Finish the unit tests first.  ');
    expect(result.startsWith(REINCARNATE_PREPARE_MESSAGE + '\n\n')).toBe(true);
    const suffix = result.slice(REINCARNATE_PREPARE_MESSAGE.length);
    expect(suffix).toBe(
      `\n\n${REINCARNATE_CUSTOM_INSTRUCTIONS_DELIMITER}\n**${REINCARNATE_CUSTOM_INSTRUCTIONS_HEADER}**\n\nFinish the unit tests first.`
    );
  });

  it('preserves multi-line instructions and normalizes CRLF line endings', () => {
    const input = 'Line one\r\n\r\n- Bullet A\r- Bullet B\n';
    const result = buildReincarnatePrepareMessage(input);
    expect(result).toBe(
      `${REINCARNATE_PREPARE_MESSAGE}\n\n${REINCARNATE_CUSTOM_INSTRUCTIONS_DELIMITER}\n**${REINCARNATE_CUSTOM_INSTRUCTIONS_HEADER}**\n\nLine one\n\n- Bullet A\n- Bullet B`
    );
  });

  it('preserves custom text containing the delimiter, header, or replacement metacharacters verbatim', () => {
    const tricky = [
      REINCARNATE_CUSTOM_INSTRUCTIONS_DELIMITER,
      REINCARNATE_CUSTOM_INSTRUCTIONS_HEADER,
      'Keep $& and $1 intact.',
    ].join('\n');
    const result = buildReincarnatePrepareMessage(tricky);
    expect(result.startsWith(REINCARNATE_PREPARE_MESSAGE)).toBe(true);
    const expectedPrefix = `${REINCARNATE_PREPARE_MESSAGE}\n\n${REINCARNATE_CUSTOM_INSTRUCTIONS_DELIMITER}\n**${REINCARNATE_CUSTOM_INSTRUCTIONS_HEADER}**\n\n`;
    expect(result.slice(expectedPrefix.length)).toBe(tricky);
  });

  it('bounds long custom instructions to REINCARNATE_CUSTOM_INSTRUCTIONS_MAX_LENGTH', () => {
    const longText = 'x'.repeat(REINCARNATE_CUSTOM_INSTRUCTIONS_MAX_LENGTH + 500);
    const result = buildReincarnatePrepareMessage(longText);
    const expectedPrefix = `${REINCARNATE_PREPARE_MESSAGE}\n\n${REINCARNATE_CUSTOM_INSTRUCTIONS_DELIMITER}\n**${REINCARNATE_CUSTOM_INSTRUCTIONS_HEADER}**\n\n`;
    expect(result.startsWith(expectedPrefix)).toBe(true);
    expect(result.slice(expectedPrefix.length)).toHaveLength(
      REINCARNATE_CUSTOM_INSTRUCTIONS_MAX_LENGTH
    );
    expect(result.length).toBeLessThan(16000);
  });
});

describe('scion-reincarnate-dialog', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  async function mount(
    props: Partial<ScionReincarnateDialog> = {}
  ): Promise<ScionReincarnateDialog> {
    const el = document.createElement('scion-reincarnate-dialog') as ScionReincarnateDialog;
    el.open = true;
    el.agentName = 'worker-1';
    el.prepareAvailable = true;
    el.prepareUnavailableReason = '';
    el.busy = false;
    Object.assign(el, props);
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('renders dialog heading, both options, and defaults to Reincarnate now', async () => {
    const el = await mount();
    const dialog = el.shadowRoot!.querySelector('sl-dialog')!;
    expect(dialog.getAttribute('label')).toBe('Reincarnate worker-1');

    const nowOpt = el.shadowRoot!.querySelector('[data-testid="reincarnate-now"]')!;
    const prepareOpt = el.shadowRoot!.querySelector('[data-testid="reincarnate-prepare"]')!;
    expect(nowOpt.textContent).toContain('Reincarnate now');
    expect(nowOpt.textContent).toContain(REINCARNATE_CONFIRM_MESSAGE);
    expect(prepareOpt.textContent).toContain('Ask the agent to prepare');
    expect(prepareOpt.hasAttribute('disabled')).toBe(false);

    const onChoice = vi.fn();
    el.addEventListener('reincarnate-choice', (e) =>
      onChoice((e as CustomEvent<ReincarnateChoiceDetail>).detail)
    );
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-confirm"]')!.click();
    expect(onChoice).toHaveBeenCalledWith({ mode: 'now' });
  });

  it('emits prepare mode when Ask the agent to prepare is selected', async () => {
    const el = await mount();
    const onChoice = vi.fn();
    el.addEventListener('reincarnate-choice', (e) =>
      onChoice((e as CustomEvent<ReincarnateChoiceDetail>).detail)
    );

    const prepareOpt = el.shadowRoot!.querySelector<HTMLElement>(
      '[data-testid="reincarnate-prepare"]'
    )!;
    prepareOpt.click();
    await el.updateComplete;

    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-confirm"]')!.click();
    expect(onChoice).toHaveBeenCalledWith({ mode: 'prepare' });
  });

  it('disables Ask the agent to prepare and displays the reason when unavailable', async () => {
    const el = await mount({
      prepareAvailable: false,
      prepareUnavailableReason: "Shell agents can't receive messages.",
    });
    const prepareOpt = el.shadowRoot!.querySelector('[data-testid="reincarnate-prepare"]')!;
    expect(prepareOpt.hasAttribute('disabled')).toBe(true);
    const reason = el.shadowRoot!.querySelector('[data-testid="reincarnate-prepare-reason"]')!;
    expect(reason.textContent?.trim()).toBe("Shell agents can't receive messages.");
  });

  it('emits reincarnate-cancel on Cancel and ignores bubbled sl-hide from nested elements', async () => {
    const el = await mount();
    const onCancel = vi.fn();
    el.addEventListener('reincarnate-cancel', onCancel);

    // Bubbled sl-hide from a child inside sl-dialog must NOT cancel the dialog.
    const nested = el.shadowRoot!.querySelector('[data-testid="reincarnate-now"]')!;
    nested.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    expect(onCancel).not.toHaveBeenCalled();

    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-cancel"]')!.click();
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  it('shows the custom instructions textarea only when Ask the agent to prepare is selected', async () => {
    const el = await mount();
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-custom-instructions"]')
    ).toBeNull();

    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-prepare"]')!.click();
    await el.updateComplete;

    const textarea = el.shadowRoot!.querySelector<HTMLElement>(
      '[data-testid="reincarnate-custom-instructions"]'
    );
    expect(textarea).not.toBeNull();
    expect(textarea!.tagName.toLowerCase()).toBe('sl-textarea');
    expect(textarea!.getAttribute('label')).toBe('Custom instructions (optional)');
    expect(textarea!.getAttribute('maxlength')).toBe(
      String(REINCARNATE_CUSTOM_INSTRUCTIONS_MAX_LENGTH)
    );
    // Keep textarea outside sl-radio-group so arrow keys and sl-change do not collide.
    expect(textarea!.closest('sl-radio-group')).toBeNull();

    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-now"]')!.click();
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-custom-instructions"]')
    ).toBeNull();
  });

  it('emits customInstructions on prepare confirm, omits on whitespace-only or now mode, and resets on reopen', async () => {
    const el = await mount();
    const onChoice = vi.fn();
    el.addEventListener('reincarnate-choice', (e) =>
      onChoice((e as CustomEvent<ReincarnateChoiceDetail>).detail)
    );

    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-prepare"]')!.click();
    await el.updateComplete;

    const textarea = el.shadowRoot!.querySelector<HTMLElement & { value: string }>(
      '[data-testid="reincarnate-custom-instructions"]'
    )!;

    // Whitespace-only input omits customInstructions.
    textarea.value = '   \n  ';
    textarea.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-confirm"]')!.click();
    expect(onChoice).toHaveBeenLastCalledWith({ mode: 'prepare' });

    // Non-empty multi-line input is emitted with prepare mode.
    textarea.value = 'Finish tests\nNote open PR';
    textarea.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-confirm"]')!.click();
    expect(onChoice).toHaveBeenLastCalledWith({
      mode: 'prepare',
      customInstructions: 'Finish tests\nNote open PR',
    });

    // Switching to Reincarnate now never sends customInstructions.
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-now"]')!.click();
    await el.updateComplete;
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-confirm"]')!.click();
    expect(onChoice).toHaveBeenLastCalledWith({ mode: 'now' });

    // Reopening the dialog resets customInstructions.
    el.open = false;
    await el.updateComplete;
    el.open = true;
    await el.updateComplete;
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-prepare"]')!.click();
    await el.updateComplete;
    const freshTextarea = el.shadowRoot!.querySelector<HTMLElement & { value: string }>(
      '[data-testid="reincarnate-custom-instructions"]'
    )!;
    expect(freshTextarea.value).toBe('');
  });

  it('does not switch mode to now when typing "now" in custom instructions and firing sl-change', async () => {
    const el = await mount();
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-prepare"]')!.click();
    await el.updateComplete;

    const textarea = el.shadowRoot!.querySelector<HTMLElement & { value: string }>(
      '[data-testid="reincarnate-custom-instructions"]'
    )!;
    textarea.value = 'now';
    textarea.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    textarea.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-custom-instructions"]')
    ).not.toBeNull();
  });

  it('tracks visualViewport and scrolls custom instructions into view while open (ptone/scion#10858)', async () => {
    const listeners = new Map<string, Set<() => void>>();
    const vv = {
      height: 844,
      offsetTop: 0,
      addEventListener(type: string, fn: () => void) {
        if (!listeners.has(type)) listeners.set(type, new Set());
        listeners.get(type)!.add(fn);
      },
      removeEventListener(type: string, fn: () => void) {
        listeners.get(type)?.delete(fn);
      },
    };
    vi.stubGlobal('visualViewport', vv);
    try {
      const el = await mount({ open: true });
      expect(el.style.getPropertyValue('--scion-dialog-vv-height')).toBe('844px');
      expect(el.style.getPropertyValue('--scion-dialog-vv-top')).toBe('0px');

      el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-prepare"]')!.click();
      await el.updateComplete;

      const textarea = el.shadowRoot!.querySelector<HTMLElement>(
        '[data-testid="reincarnate-custom-instructions"]'
      )!;
      const scrollSpy = vi.spyOn(textarea, 'scrollIntoView').mockImplementation(() => {});
      textarea.dispatchEvent(new FocusEvent('focusin', { bubbles: true, composed: true }));
      expect(scrollSpy).toHaveBeenCalledWith({ block: 'nearest', inline: 'nearest' });

      vv.height = 350;
      vv.offsetTop = 28;
      for (const fn of listeners.get('resize') ?? []) fn();
      expect(el.style.getPropertyValue('--scion-dialog-vv-height')).toBe('350px');
      expect(el.style.getPropertyValue('--scion-dialog-vv-top')).toBe('28px');

      el.open = false;
      await el.updateComplete;
      expect(el.style.getPropertyValue('--scion-dialog-vv-height')).toBe('');
      expect(el.style.getPropertyValue('--scion-dialog-vv-top')).toBe('');
      expect((listeners.get('resize')?.size ?? 0) + (listeners.get('scroll')?.size ?? 0)).toBe(0);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('renders dry-run plan with pendingApplied, pendingSkipped with reasons, role/SA changes, and warnings', async () => {
    const el = await mount({
      hidePrepare: true,
      plan: {
        role: { old: 'baseline', new: 'readonly' },
        serviceAccount: { old: 'block', new: 'sa@proj.iam.gserviceaccount.com' },
        pendingApplied: ['agentRole', 'config.system_prompt'],
        pendingSkipped: [
          {
            key: 'gcp_identity',
            reason: 'self-reincarnation cannot apply held role or GCP identity edits',
          },
        ],
        warnings: ['Held gcp_identity was skipped.'],
      },
    });

    expect(el.shadowRoot!.querySelector('sl-radio-group')).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-confirm-message"]')?.textContent
    ).toContain(REINCARNATE_CONFIRM_MESSAGE);
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-plan-role"]')?.textContent
    ).toContain('baseline → readonly');
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-plan-service-account"]')?.textContent
    ).toContain('block → sa@proj.iam.gserviceaccount.com');

    const applied = el.shadowRoot!.querySelector('[data-testid="reincarnate-plan-applied"]')!;
    expect(applied.textContent).toContain('Agent role');
    expect(applied.textContent).toContain('agentRole');
    expect(applied.textContent).toContain('System prompt');
    expect(applied.textContent).toContain('config.system_prompt');

    const skipped = el.shadowRoot!.querySelector('[data-testid="reincarnate-plan-skipped"]')!;
    expect(skipped.textContent).toContain('GCP Identity');
    expect(skipped.textContent).toContain('gcp_identity');
    expect(skipped.textContent).toContain(
      'self-reincarnation cannot apply held role or GCP identity edits'
    );

    const warnings = el.shadowRoot!.querySelector('[data-testid="reincarnate-plan-warnings"]')!;
    expect(warnings.textContent).toContain('Held gcp_identity was skipped.');

    const onChoice = vi.fn();
    el.addEventListener('reincarnate-choice', (e) =>
      onChoice((e as CustomEvent<ReincarnateChoiceDetail>).detail)
    );
    el.shadowRoot!.querySelector<HTMLElement>('[data-testid="reincarnate-confirm"]')!.click();
    expect(onChoice).toHaveBeenCalledWith({ mode: 'now' });
  });

  it('disables confirm while planLoading is true and renders planError when dry-run fails', async () => {
    const el = await mount({ planLoading: true });
    expect(el.shadowRoot!.querySelector('[data-testid="reincarnate-plan-loading"]')).not.toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-confirm"]')!.hasAttribute('disabled')
    ).toBe(true);

    el.planLoading = false;
    el.planError = 'Hub unavailable';
    await el.updateComplete;
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-plan-error"]')?.textContent
    ).toContain('Hub unavailable');
    expect(
      el.shadowRoot!.querySelector('[data-testid="reincarnate-confirm"]')!.hasAttribute('disabled')
    ).toBe(false);
  });
});
