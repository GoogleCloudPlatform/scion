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
 * <scion-agent-config-form> (ptone/scion#3972), edit mode: touched-only emission,
 * clear = inherit (null), Unlimited = 0, mutability display from the hub's
 * editability, and source-labelled placeholders.
 */

import { describe, it, expect, beforeAll, afterEach } from 'vitest';
import { cssDeclaration, elementStyleRules } from '../pages/__fixtures__/css-rules.js';

import type { AgentEditability, AgentFieldEditState } from '../../shared/types.js';
import type { ScionAgentConfigForm } from './agent-config-form.js';

beforeAll(async () => {
  await import('./agent-config-form.js');
});

afterEach(() => {
  document.body.innerHTML = '';
});

const NOW: AgentFieldEditState = { tier: 'T1', disposition: 'now', clearNeedsReincarnate: true };

function editability(
  phase: string,
  fields: Record<string, AgentFieldEditState> = {}
): AgentEditability {
  return {
    phase,
    fields: {
      'config.model': { ...NOW, sessionSensitive: true },
      'config.max_turns': NOW,
      'config.max_duration': NOW,
      ...fields,
    },
  };
}

async function mount(props: Partial<ScionAgentConfigForm> = {}): Promise<ScionAgentConfigForm> {
  const el = document.createElement('scion-agent-config-form');
  // The Edit page's field set; the full set is covered in create mode.
  el.fieldKeys = ['config.model', 'config.max_turns', 'config.max_duration'];
  el.editability = editability('stopped');
  Object.assign(el, props);
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function q<T extends Element = HTMLElement>(el: ScionAgentConfigForm, sel: string): T {
  const found = el.shadowRoot!.querySelector<T>(sel);
  if (!found) throw new Error(`not found: ${sel}`);
  return found;
}

function field(el: ScionAgentConfigForm, key: string): HTMLElement {
  return q(el, `.field[data-key="${key}"]`);
}

async function type(el: ScionAgentConfigForm, key: string, value: string): Promise<void> {
  const input = field(el, key).querySelector('sl-input') as HTMLInputElement;
  input.value = value;
  input.dispatchEvent(new Event('sl-input'));
  await el.updateComplete;
}

async function clear(el: ScionAgentConfigForm, key: string): Promise<void> {
  (field(el, key).querySelector('sl-button.clear') as HTMLElement).click();
  await el.updateComplete;
}

async function setUnlimited(el: ScionAgentConfigForm, key: string, on: boolean): Promise<void> {
  const box = field(el, key).querySelector('sl-checkbox') as HTMLInputElement;
  box.checked = on;
  box.dispatchEvent(new Event('sl-change'));
  await el.updateComplete;
}

describe('scion-agent-config-form emission', () => {
  it('emits nothing for an untouched form, even with stored values', async () => {
    const el = await mount({ values: { model: 'opus', max_turns: 20, max_duration: '1h' } });
    expect(el.collectConfigPatch()).toEqual({});
    expect(el.touchedKeys).toEqual([]);
  });

  it('emits only the touched field', async () => {
    const el = await mount({ values: { model: 'opus', max_turns: 20 } });
    await type(el, 'config.max_turns', '50');
    expect(el.collectConfigPatch()).toEqual({ max_turns: 50 });
    await type(el, 'config.model', ' sonnet ');
    expect(el.collectConfigPatch()).toEqual({ max_turns: 50, model: 'sonnet' });
  });

  it('counts re-entering the shown value as a touch', async () => {
    const el = await mount({ values: { max_turns: 20 } });
    await type(el, 'config.max_turns', '20');
    expect(el.collectConfigPatch()).toEqual({ max_turns: 20 });
  });

  it('sends null for Clear (inherit), never 0', async () => {
    const el = await mount({ values: { model: 'opus', max_turns: 20, max_duration: '1h' } });
    await clear(el, 'config.max_turns');
    await clear(el, 'config.model');
    await clear(el, 'config.max_duration');
    expect(el.collectConfigPatch()).toEqual({ max_turns: null, model: null, max_duration: null });
  });

  it('sends null when the user empties a field', async () => {
    const el = await mount({ values: { max_duration: '1h' } });
    await type(el, 'config.max_duration', '');
    expect(el.collectConfigPatch()).toEqual({ max_duration: null });
  });

  it('sends 0 for Unlimited, and unchecking it without typing is untouched again', async () => {
    const el = await mount({ values: { max_turns: 20 } });
    await setUnlimited(el, 'config.max_turns', true);
    expect(el.collectConfigPatch()).toEqual({ max_turns: 0 });
    expect(field(el, 'config.max_turns').querySelector('sl-input')!.hasAttribute('disabled')).toBe(
      true
    );
    await setUnlimited(el, 'config.max_turns', false);
    expect(el.collectConfigPatch()).toEqual({});
  });

  it('sends "0" for Unlimited on a duration, which is a string field', async () => {
    const el = await mount({ values: { max_duration: '1h' } });
    await setUnlimited(el, 'config.max_duration', true);
    expect(el.collectConfigPatch()).toEqual({ max_duration: '0' });
  });

  it('typing after Clear sends the typed value', async () => {
    const el = await mount();
    await clear(el, 'config.max_turns');
    await type(el, 'config.max_turns', '7');
    expect(el.collectConfigPatch()).toEqual({ max_turns: 7 });
  });

  it('reset forgets every edit and fires agent-config-change', async () => {
    const el = await mount();
    const seen: string[][] = [];
    el.addEventListener('agent-config-change', (e) =>
      seen.push((e as CustomEvent<{ touched: string[] }>).detail.touched)
    );
    await type(el, 'config.max_turns', '7');
    el.reset();
    expect(el.collectConfigPatch()).toEqual({});
    expect(seen).toEqual([['config.max_turns'], []]);
  });

  it('validates limits', async () => {
    const el = await mount();
    await type(el, 'config.max_turns', '-3');
    await type(el, 'config.max_duration', 'soon');
    expect(el.validate()).toHaveLength(2);
    await type(el, 'config.max_turns', '3');
    await type(el, 'config.max_duration', '1h30m');
    expect(el.validate()).toEqual([]);
  });
});

describe('scion-agent-config-form stored Unlimited count limit', () => {
  function unlimitedBox(el: ScionAgentConfigForm, key: string): HTMLElement {
    return field(el, key).querySelector('sl-checkbox.unlimited') as HTMLElement;
  }

  it('shows a stored 0 as Unlimited and sends nothing untouched', async () => {
    const el = await mount({ values: { max_turns: 0 } });
    const f = field(el, 'config.max_turns');
    const input = f.querySelector('sl-input') as HTMLInputElement;
    expect(unlimitedBox(el, 'config.max_turns').hasAttribute('checked')).toBe(true);
    expect(input.value).toBe('');
    expect(input.getAttribute('placeholder')).toBe('Unlimited');
    expect(input.hasAttribute('disabled')).toBe(true);
    expect(el.collectConfigPatch()).toEqual({});
  });

  it('offers Clear on a stored 0 and sends null for it, as for unchecking it', async () => {
    const cleared = await mount({ values: { max_turns: 0 } });
    expect(
      field(cleared, 'config.max_turns').querySelector('sl-button.clear')!.hasAttribute('disabled')
    ).toBe(false);
    await clear(cleared, 'config.max_turns');
    expect(cleared.collectConfigPatch()).toEqual({ max_turns: null });
    document.body.innerHTML = '';

    const unchecked = await mount({ values: { max_turns: 0 } });
    await setUnlimited(unchecked, 'config.max_turns', false);
    expect(unchecked.collectConfigPatch()).toEqual({ max_turns: null });
  });

  it('does not show an absent count limit as Unlimited', async () => {
    const el = await mount({ values: {} });
    expect(unlimitedBox(el, 'config.max_turns').hasAttribute('checked')).toBe(false);
    expect(
      field(el, 'config.max_turns').querySelector('sl-button.clear')!.hasAttribute('disabled')
    ).toBe(true);
  });
});

describe('scion-agent-config-form unlimitedUnsupported', () => {
  const UNSUPPORTED = editability('stopped', {
    'config.max_turns': { ...NOW, unlimitedUnsupported: true },
  });

  it('keeps a stored 0 shown as Unlimited, with the control disabled and the reason', async () => {
    const el = await mount({ values: { max_turns: 0 }, editability: UNSUPPORTED });
    const f = field(el, 'config.max_turns');
    const box = f.querySelector('sl-checkbox.unlimited')!;
    expect(box.hasAttribute('checked')).toBe(true);
    expect(box.hasAttribute('disabled')).toBe(true);
    expect((f.querySelector('sl-input') as HTMLInputElement).getAttribute('placeholder')).toBe(
      'Unlimited'
    );
    expect(f.querySelector('[data-testid="unlimited-unsupported"]')!.textContent).toContain(
      'cannot apply Unlimited over an inherited limit, or it has no runtime broker'
    );
    expect(el.collectConfigPatch()).toEqual({});
    // Clear stays available: a clear is not refused on such a broker.
    expect(f.querySelector('sl-button.clear')!.hasAttribute('disabled')).toBe(false);
    await clear(el, 'config.max_turns');
    expect(el.collectConfigPatch()).toEqual({ max_turns: null });
  });

  it('disables Unlimited on a set value, and leaves the value editable', async () => {
    const el = await mount({ values: { max_turns: 20 }, editability: UNSUPPORTED });
    const f = field(el, 'config.max_turns');
    expect(f.querySelector('sl-checkbox.unlimited')!.hasAttribute('checked')).toBe(false);
    expect(f.querySelector('sl-checkbox.unlimited')!.hasAttribute('disabled')).toBe(true);
    expect(f.querySelector('[data-testid="unlimited-unsupported"]')).not.toBeNull();
    await type(el, 'config.max_turns', '30');
    expect(el.collectConfigPatch()).toEqual({ max_turns: 30 });
  });

  it('gives the reason on a held count limit too', async () => {
    const el = await mount({
      values: { max_turns: 20 },
      editability: editability('running', {
        'config.max_turns': { ...NOW, disposition: 'held', unlimitedUnsupported: true },
      }),
    });
    const f = field(el, 'config.max_turns');
    expect(f.dataset.disposition).toBe('held');
    expect(f.querySelector('sl-checkbox.unlimited')!.hasAttribute('disabled')).toBe(true);
    expect(f.querySelector('[data-testid="unlimited-unsupported"]')!.textContent).toContain(
      'cannot apply Unlimited over an inherited limit, or it has no runtime broker'
    );
  });

  it('only affects the field the hub flags', async () => {
    const el = await mount({
      values: { max_turns: 0, max_duration: '0' },
      editability: UNSUPPORTED,
    });
    const d = field(el, 'config.max_duration');
    expect(d.querySelector('sl-checkbox.unlimited')!.hasAttribute('disabled')).toBe(false);
    expect(d.querySelector('[data-testid="unlimited-unsupported"]')).toBeNull();
    document.body.innerHTML = '';

    const plain = await mount({ values: { max_turns: 0 } });
    const f = field(plain, 'config.max_turns');
    expect(f.querySelector('sl-checkbox.unlimited')!.hasAttribute('disabled')).toBe(false);
    expect(f.querySelector('[data-testid="unlimited-unsupported"]')).toBeNull();
  });
});

describe('scion-agent-config-form mutability display', () => {
  it('locks a field the hub reports locked, shows the reason, and never emits it', async () => {
    const el = await mount({
      editability: editability('running', {
        'config.max_turns': {
          ...NOW,
          disposition: 'locked',
          reason: 'Editing a running agent is not available yet.',
        },
      }),
    });
    const f = field(el, 'config.max_turns');
    expect(f.dataset.disposition).toBe('locked');
    expect(f.querySelector('sl-input')!.hasAttribute('disabled')).toBe(true);
    expect(f.querySelector('sl-button.clear')!.hasAttribute('disabled')).toBe(true);
    expect(f.querySelector('[data-testid="locked-reason"]')!.textContent).toContain(
      'Editing a running agent is not available yet.'
    );
    expect(f.querySelector('sl-icon[name="lock"]')).not.toBeNull();

    // Even a draft that reached a locked field is not sent.
    await type(el, 'config.max_turns', '9');
    expect(el.collectConfigPatch()).toEqual({});
  });

  it('locks a field with no editability entry in edit mode', async () => {
    const el = await mount({ editability: { phase: 'stopped', fields: {} } });
    expect(field(el, 'config.model').dataset.disposition).toBe('locked');
  });

  it('treats every field as editable now in create mode', async () => {
    const el = await mount({ mode: 'create', editability: null });
    for (const key of ['config.model', 'config.max_turns', 'config.max_duration']) {
      expect(field(el, key).dataset.disposition).toBe('now');
    }
    expect(el.shadowRoot!.querySelector('[data-testid="tier-summary"]')).toBeNull();
  });

  it('shows a held badge and a needs-reincarnation badge', async () => {
    const el = await mount({
      editability: editability('running', {
        'config.model': { ...NOW, disposition: 'held' },
        'config.max_turns': { ...NOW, disposition: 'reincarnate' },
      }),
    });
    expect(field(el, 'config.model').textContent).toContain('Held — applies at next start');
    expect(field(el, 'config.max_turns').textContent).toContain('Needs reincarnation');
    expect(
      field(el, 'config.model').querySelector('sl-icon[name="hourglass-split"]')
    ).not.toBeNull();
  });

  it('locks a field the harness does not support', async () => {
    const el = await mount({
      harnessCapabilities: {
        harness: 'generic',
        limits: {
          max_turns: { support: 'no', reason: 'generic has no turn limit' },
          max_model_calls: { support: 'no' },
          max_duration: { support: 'yes' },
        },
      } as never,
    });
    expect(field(el, 'config.max_turns').dataset.disposition).toBe('locked');
    expect(field(el, 'config.max_turns').textContent).toContain('generic has no turn limit');
    expect(field(el, 'config.max_duration').dataset.disposition).toBe('now');
  });

  it('says when an edit applies, by phase', async () => {
    const suspended = await mount({ editability: editability('suspended') });
    expect(field(suspended, 'config.max_turns').textContent).toContain('Applies at resume');
    document.body.innerHTML = '';

    const session = await mount({
      editability: editability('suspended', {
        'config.model': { ...NOW, sessionSensitive: true, note: 'session' },
      }),
    });
    expect(field(session, 'config.model').textContent).toContain('the conversation continues');
    document.body.innerHTML = '';

    const stopped = await mount();
    expect(field(stopped, 'config.max_turns').textContent).toContain('Applies at next start');
  });

  it('warns that a clear of turns applies at the next reincarnation, but not Unlimited', async () => {
    const el = await mount({ values: { max_turns: 20 } });
    expect(el.shadowRoot!.querySelector('[data-testid="clear-note"]')).toBeNull();
    await clear(el, 'config.max_turns');
    expect(
      field(el, 'config.max_turns').querySelector('[data-testid="clear-note"]')!.textContent
    ).toContain('Clearing takes effect at the next reincarnation');
    // Unlimited (0) is a value the next start applies (unlimitedCountLimits).
    await setUnlimited(el, 'config.max_turns', true);
    expect(el.collectConfigPatch()).toEqual({ max_turns: 0 });
    expect(field(el, 'config.max_turns').querySelector('[data-testid="clear-note"]')).toBeNull();
  });

  it('says a held clear of turns stays pending as a whole until a reincarnation, not Unlimited', async () => {
    const el = await mount({ values: { max_turns: 20 } });
    await clear(el, 'config.max_turns');
    // The agent starts running: the drafted clear is now a held edit.
    el.editability = editability('running', {
      'config.max_turns': { ...NOW, disposition: 'held' },
    });
    await el.updateComplete;
    const note = () =>
      field(el, 'config.max_turns').querySelector('[data-testid="clear-note"]')!.textContent;
    expect(note()).toContain('Clearing is held as a whole until a reincarnation');
    expect(note()).not.toContain('next start');
    // Unlimited (0) is a value the next start applies (unlimitedCountLimits).
    await setUnlimited(el, 'config.max_turns', true);
    expect(field(el, 'config.max_turns').querySelector('[data-testid="clear-note"]')).toBeNull();
  });

  it('does not warn for Unlimited duration, which applies at the next start', async () => {
    const el = await mount({ values: { max_duration: '1h' } });
    await setUnlimited(el, 'config.max_duration', true);
    expect(field(el, 'config.max_duration').querySelector('[data-testid="clear-note"]')).toBeNull();
    await clear(el, 'config.max_duration');
    expect(
      field(el, 'config.max_duration').querySelector('[data-testid="clear-note"]')!.textContent
    ).toContain('Clearing takes effect at the next reincarnation');
  });

  it('summarizes the fields by disposition', async () => {
    const el = await mount({
      editability: editability('running', {
        'config.model': { ...NOW, disposition: 'locked', reason: 'r' },
        'config.max_turns': { ...NOW, disposition: 'locked', reason: 'r' },
      }),
    });
    const chips = Array.from(el.shadowRoot!.querySelectorAll('[data-testid="tier-summary"] .chip'));
    expect(chips.map((c) => c.textContent!.trim().replace(/\s+/g, ' '))).toEqual([
      '1 apply at next start',
      '2 locked',
    ]);
  });

  it('groups fields by function', async () => {
    const el = await mount();
    const groups = Array.from(el.shadowRoot!.querySelectorAll('section.group')).map((g) => ({
      tab: (g as HTMLElement).dataset.tab,
      keys: Array.from(g.querySelectorAll('.field')).map((f) => (f as HTMLElement).dataset.key),
    }));
    expect(groups).toEqual([
      { tab: 'general', keys: ['config.model'] },
      { tab: 'limits', keys: ['config.max_turns', 'config.max_duration'] },
    ]);
  });
});

describe('scion-agent-config-form stored Unlimited', () => {
  it.each(['0', '0s', '0m', '0h', '0ms', '0us', '0µs', '0ns', '0h0m0s'])(
    'shows a stored %j duration as Unlimited, untouched',
    async (maxDuration) => {
      const el = await mount({ values: { max_duration: maxDuration, max_turns: 5 } });
      const f = field(el, 'config.max_duration');
      const input = f.querySelector('sl-input') as HTMLInputElement;
      expect(input.value).toBe('');
      expect(input.getAttribute('placeholder')).toBe('Unlimited');
      expect(input.hasAttribute('disabled')).toBe(true);
      expect(f.querySelector('sl-checkbox')!.hasAttribute('checked')).toBe(true);
      expect(f.querySelector('[data-testid="edited"]')).toBeNull();
      expect(el.collectConfigPatch()).toEqual({});
      expect(el.validate()).toEqual([]);
    }
  );

  it.each(['0', '0s', '0h0m0s'])(
    'unchecking a stored Unlimited (%j) clears it (inherit)',
    async (maxDuration) => {
      const el = await mount({ values: { max_duration: maxDuration } });
      await setUnlimited(el, 'config.max_duration', false);
      expect(el.collectConfigPatch()).toEqual({ max_duration: null });
      const input = field(el, 'config.max_duration').querySelector('sl-input') as HTMLInputElement;
      expect(input.hasAttribute('disabled')).toBe(false);
    }
  );

  it('shows a positive duration as stored text rather than Unlimited', async () => {
    const el = await mount({ values: { max_duration: '0h1m' } });
    const f = field(el, 'config.max_duration');
    const input = f.querySelector('sl-input') as HTMLInputElement;
    expect(input.value).toBe('0h1m');
    expect(input.hasAttribute('disabled')).toBe(false);
    expect(f.querySelector('sl-checkbox')!.hasAttribute('checked')).toBe(false);
  });

  it('a stored count limit is shown as its number', async () => {
    const el = await mount({ values: { max_turns: 5 } });
    expect(
      (field(el, 'config.max_turns').querySelector('sl-input') as HTMLInputElement).value
    ).toBe('5');
    expect(
      field(el, 'config.max_turns').querySelector('sl-checkbox')!.hasAttribute('checked')
    ).toBe(false);
  });
});

describe('scion-agent-config-form placeholders', () => {
  it('shows an unset field blank with a source-labelled placeholder', async () => {
    const el = await mount({
      values: {},
      placeholders: {
        'config.model': { value: 'claude-opus', source: 'resolved when the agent was created' },
        'config.max_turns': { source: 'the template or hub defaults' },
      },
    });
    const model = field(el, 'config.model').querySelector('sl-input') as HTMLInputElement;
    expect(model.value).toBe('');
    expect(model.getAttribute('placeholder')).toBe(
      'claude-opus (resolved when the agent was created)'
    );
    expect(
      field(el, 'config.max_turns').querySelector('sl-input')!.getAttribute('placeholder')
    ).toBe('Inherited from the template or hub defaults');
  });

  it('shows a stored value as the value', async () => {
    const el = await mount({ values: { max_turns: 12 } });
    expect(
      (field(el, 'config.max_turns').querySelector('sl-input') as HTMLInputElement).value
    ).toBe('12');
  });
});

describe('scion-agent-config-form edit-mode field set', () => {
  it('renders only the fields named by fieldKeys', async () => {
    const el = await mount();
    const keys = Array.from(el.shadowRoot!.querySelectorAll('.field')).map(
      (f) => (f as HTMLElement).dataset.key
    );
    expect(keys).toEqual(['config.model', 'config.max_turns', 'config.max_duration']);
  });

  it('without fieldKeys, renders every field in edit mode, the edit-only ones included', async () => {
    const el = await mount({ fieldKeys: null });
    const keys = Array.from(el.shadowRoot!.querySelectorAll('.field')).map(
      (f) => (f as HTMLElement).dataset.key
    );
    for (const key of [
      'name',
      'config.task',
      'projectId',
      'branch',
      'autoExpose',
      'explicitTimezone',
      'agentRole',
      'messageMode',
      'config.env',
      'labels',
      'config.auth_selectedType',
    ]) {
      expect(keys).toContain(key);
    }
    // The GCP identity field renders only with the page's picker state.
    expect(keys).not.toContain('gcp_identity');
  });
});

describe('scion-agent-config-form does not echo an untouched auth type (ptone/scion#4013)', () => {
  async function mountAuth(): Promise<ScionAgentConfigForm> {
    return mount({
      fieldKeys: ['config.auth_selectedType'],
      values: { auth_selectedType: 'none' },
      editability: editability('created', { 'config.auth_selectedType': NOW }),
    });
  }

  it('sends nothing for a stored "none" the user did not change', async () => {
    const el = await mountAuth();
    const select = field(el, 'config.auth_selectedType').querySelector('sl-select') as
      | (HTMLElement & { value: string })
      | null;
    expect(select!.value).toBe('none');
    expect(el.collectConfigPatch()).toEqual({});

    // Touches come only from user events: a value that reaches the
    // control without one is not sent.
    select!.value = 'api-key';
    await el.updateComplete;
    expect(el.collectConfigPatch()).toEqual({});
  });

  it('sends a changed auth type', async () => {
    const el = await mountAuth();
    const select = field(el, 'config.auth_selectedType').querySelector(
      'sl-select'
    ) as HTMLElement & {
      value: string;
    };
    select.value = 'api-key';
    select.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(el.collectConfigPatch()).toEqual({ auth_selectedType: 'api-key' });
  });

  it('offers and collects bedrock auth type', async () => {
    const el = await mountAuth();
    const select = field(el, 'config.auth_selectedType').querySelector(
      'sl-select'
    ) as HTMLElement & {
      value: string;
    };
    const values = Array.from(select.querySelectorAll('sl-option')).map((opt) =>
      opt.getAttribute('value')
    );
    expect(values).toContain('bedrock');
    select.value = 'bedrock';
    select.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;
    expect(el.collectConfigPatch()).toEqual({ auth_selectedType: 'bedrock' });
  });
});

describe('scion-agent-config-form limitCeilings', () => {
  it('sets max, hides Unlimited, and shows Hub ceiling helper when ceilings are active', async () => {
    const el = await mount({
      mode: 'create',
      fieldKeys: null,
      limitCeilings: { max_turns: 50, max_duration: '2h' },
    });

    const turnsField = field(el, 'config.max_turns');
    const turnsInput = turnsField.querySelector('sl-input')!;
    expect(turnsInput.getAttribute('max')).toBe('50');
    expect(turnsField.querySelector('sl-checkbox.unlimited')).toBeNull();
    expect(turnsField.querySelector('[data-testid="limit-ceiling"]')?.textContent).toContain(
      'Hub ceiling: 50.'
    );
    expect(turnsField.textContent).toContain('cooperative budget guardrail');

    // No ceiling on max_model_calls -> Unlimited checkbox stays visible.
    const callsField = field(el, 'config.max_model_calls');
    expect(callsField.querySelector('sl-checkbox.unlimited')).not.toBeNull();
    expect(callsField.querySelector('[data-testid="limit-ceiling"]')).toBeNull();

    // Ceiling on max_duration -> Unlimited hidden and helper shown.
    const durField = field(el, 'config.max_duration');
    expect(durField.querySelector('sl-checkbox.unlimited')).toBeNull();
    expect(durField.querySelector('[data-testid="limit-ceiling"]')?.textContent).toContain(
      'Hub ceiling: 2h.'
    );
  });
});

describe('scion-agent-config-form auto-resize textarea scrollability (#650)', () => {
  it('caps auto-resizing prompt and task textareas and enables vertical scrolling', () => {
    const rules = elementStyleRules('scion-agent-config-form');
    const textareaRule = rules.get("sl-textarea[resize='auto']::part(textarea)");
    expect(textareaRule).toBeDefined();
    expect(cssDeclaration(textareaRule, 'max-height')).toBeTruthy();
    expect(cssDeclaration(textareaRule, 'overflow-y')).toBe('auto');

    const adjusterRule = rules.get("sl-textarea[resize='auto']::part(textarea-adjuster)");
    expect(cssDeclaration(adjusterRule, 'max-height')).toBeTruthy();
  });

  it('renders prompt textareas with resize="auto"', async () => {
    const el = await mount({
      mode: 'create',
      fieldKeys: null,
      harnessCapabilities: {
        prompts: {
          system_prompt: { support: 'yes' },
          agent_instructions: { support: 'yes' },
        },
      },
    });
    const sysPrompt = field(el, 'config.system_prompt').querySelector('sl-textarea');
    expect(sysPrompt?.getAttribute('resize')).toBe('auto');
    const instructions = field(el, 'config.agent_instructions').querySelector('sl-textarea');
    expect(instructions?.getAttribute('resize')).toBe('auto');
  });
});
