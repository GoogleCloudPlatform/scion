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
import { html } from 'lit';
import './where-editor.js';
import {
  SYSTEM_ONE_REACHABILITY_HINT,
  type ScionTriggerWhereEditor,
  type WhereDialectRenderContext,
} from './where-editor.js';
import {
  formatTriggerDialectReason,
  parseTriggerDialectCapabilities,
  parseTriggerRuleRowErrors,
  type TriggerDialectCapability,
  type TriggerMatchRuleSpec,
} from './types.js';

describe('scion-trigger-where-editor', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('shows Types-only note when empty and adds/reorders/removes rows', async () => {
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-where-empty]')).toBeTruthy();

    let latest: TriggerMatchRuleSpec[] = [];
    el.addEventListener('rules-changed', (e: Event) => {
      latest = (e as CustomEvent<{ rules: TriggerMatchRuleSpec[] }>).detail.rules;
    });

    const addBtn = el.shadowRoot?.querySelector('[data-add-where-rule]') as HTMLElement;
    addBtn.click();
    await el.updateComplete;
    expect(latest).toEqual([{ dialect: 'cel', expr: '' }]);

    // Set expression on row 0 and add row 1
    const expr0 = el.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    expr0.value = 'first == true';
    expr0.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    addBtn.click();
    await el.updateComplete;
    const expr1 = el.shadowRoot?.querySelector('[data-where-expr="1"]') as HTMLTextAreaElement;
    expr1.value = 'second == true';
    expr1.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    expect(latest.map((r) => r.expr)).toEqual(['first == true', 'second == true']);

    // Move row 1 up
    const moveUp1 = el.shadowRoot?.querySelector('[data-where-up="1"]') as HTMLElement;
    moveUp1.click();
    await el.updateComplete;
    expect(latest.map((r) => r.expr)).toEqual(['second == true', 'first == true']);

    // Remove row 0
    const remove0 = el.shadowRoot?.querySelector('[data-where-remove="0"]') as HTMLElement;
    remove0.click();
    await el.updateComplete;
    expect(latest.map((r) => r.expr)).toEqual(['first == true']);
  });

  it('shows only admitted dialects in per-row select', async () => {
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.rules = [{ dialect: 'cel', expr: 'true' }];
    document.body.appendChild(el);
    await el.updateComplete;

    const options = Array.from(
      el.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['cel']);
  });

  it('parses 400 invalid_rule per-element errors (1-based) and renders them safely as text', async () => {
    const parsed = parseTriggerRuleRowErrors({
      error: {
        code: 'invalid_rule',
        message: 'syntax error',
        details: {
          field: 'match',
          elements: [
            {
              element: 2,
              category: 'syntax',
              message: '<script>alert(1)</script> unexpected token',
              line: 1,
              column: 14,
            },
          ],
        },
      },
    });

    expect(parsed[1]).toEqual({
      category: 'syntax',
      message: '<script>alert(1)</script> unexpected token',
      line: 1,
      column: 14,
      dialect: undefined,
      reason: undefined,
    });

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.rules = [
      { dialect: 'cel', expr: 'true' },
      { dialect: 'cel', expr: 'bad ===' },
    ];
    el.rowErrors = parsed;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-where-error="0"]')).toBeNull();
    const errEl = el.shadowRoot?.querySelector('[data-where-error="1"]');
    expect(errEl).toBeTruthy();
    expect(errEl?.textContent).toContain('1:14');
    expect(errEl?.textContent).toContain('[syntax]');
    expect(errEl?.textContent).toContain('<script>alert(1)</script>');
    expect(errEl?.querySelector('script')).toBeNull();
  });

  it('hides mutation controls in readonly mode', async () => {
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.readonly = true;
    el.rules = [{ dialect: 'cel', expr: 'true' }];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-add-where-rule]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-where-remove="0"]')).toBeNull();
  });

  it('renders non-admitted dialects read-only, preserves them on edit/reorder, and allows explicit removal (J16c)', async () => {
    const systemOneRule: TriggerMatchRuleSpec = {
      dialect: 'system_one',
      expr: 'match {\n  severity >= "high"\n}',
    };
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.rules = [
      { dialect: 'cel', expr: 'event.attributes.a == "1"' },
      { ...systemOneRule },
      { dialect: 'cel', expr: 'event.attributes.b == "2"' },
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    let emittedCount = 0;
    let latest: TriggerMatchRuleSpec[] = el.rules;
    el.addEventListener('rules-changed', (e: Event) => {
      emittedCount++;
      latest = (e as CustomEvent<{ rules: TriggerMatchRuleSpec[] }>).detail.rules;
    });

    // Non-admitted row 1 renders dialect as read-only text (no sl-select), readonly textarea, and CLI/API help-text.
    const row1 = el.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(row1?.hasAttribute('data-where-non-admitted')).toBe(true);
    expect(row1?.querySelector('sl-select')).toBeNull();
    const dialectEl = el.shadowRoot?.querySelector('[data-where-dialect="1"]');
    expect(dialectEl?.hasAttribute('data-where-dialect-readonly')).toBe(true);
    expect(dialectEl?.textContent?.trim()).toBe('Dialect: system_one');

    const expr0Check = el.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    expect(expr0Check.hasAttribute('help-text')).toBe(false);

    const expr1 = el.shadowRoot?.querySelector('[data-where-expr="1"]') as HTMLTextAreaElement;
    expect(expr1.hasAttribute('readonly')).toBe(true);
    expect(expr1.value).toBe(systemOneRule.expr);
    expect(expr1.getAttribute('help-text')).toBe(
      'This rule uses system_one; edit it with the CLI or API.'
    );

    // Attempting to emit sl-input on the non-admitted row must be ignored.
    expr1.value = 'tampered';
    expr1.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    expect(emittedCount).toBe(0);
    expect(el.rules[1]).toEqual(systemOneRule);

    // Editing admitted row 0 preserves row 1 byte-identical.
    const expr0 = el.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    expr0.value = 'event.attributes.a == "edited"';
    expr0.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    expect(latest).toEqual([
      { dialect: 'cel', expr: 'event.attributes.a == "edited"' },
      systemOneRule,
      { dialect: 'cel', expr: 'event.attributes.b == "2"' },
    ]);

    // Reordering row 2 up moves it ahead of system_one while keeping system_one intact.
    (el.shadowRoot?.querySelector('[data-where-up="2"]') as HTMLElement).click();
    await el.updateComplete;
    expect(latest).toEqual([
      { dialect: 'cel', expr: 'event.attributes.a == "edited"' },
      { dialect: 'cel', expr: 'event.attributes.b == "2"' },
      systemOneRule,
    ]);

    // Explicitly removing system_one (now at index 2) removes it.
    (el.shadowRoot?.querySelector('[data-where-remove="2"]') as HTMLElement).click();
    await el.updateComplete;
    expect(latest).toEqual([
      { dialect: 'cel', expr: 'event.attributes.a == "edited"' },
      { dialect: 'cel', expr: 'event.attributes.b == "2"' },
    ]);
  });

  it('offers only dialects with admitted=true for new rows while keeping non-admitted rows read-only', async () => {
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: false, reason: 'experiment_off' },
    ];
    el.rules = [
      { dialect: 'cel', expr: 'true' },
      { dialect: 'system_one', expr: '{"question":"q"}' },
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const enabledOptions = Array.from(
      el.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option:not([disabled])') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(enabledOptions).toEqual(['cel']);

    const disabledS1 = el.shadowRoot?.querySelector(
      '[data-where-dialect="0"] sl-option[value="system_one"]'
    );
    expect(disabledS1?.hasAttribute('disabled')).toBe(true);
    expect(disabledS1?.textContent?.trim()).toBe('System One (experiment off)');

    const row1 = el.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(row1?.hasAttribute('data-where-non-admitted')).toBe(true);
    expect(row1?.querySelector('sl-select')).toBeNull();

    // When system_one is admitted, both cel and system_one appear in the select.
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    await el.updateComplete;
    const optionsBoth = Array.from(
      el.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(optionsBoth).toEqual(['cel', 'system_one']);
  });

  it('parses trigger dialect capabilities, drops unknown reasons, and rejects malformed payloads', () => {
    expect(
      parseTriggerDialectCapabilities([
        { dialect: 'cel', admitted: true },
        { dialect: 'system_one', admitted: false, reason: 'not_granted' },
        { dialect: 'other_a', admitted: false, reason: 'experiment_off' },
        { dialect: 'other_b', admitted: false, reason: 'no_usable_instance' },
      ])
    ).toEqual([
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: false, reason: 'not_granted' },
      { dialect: 'other_a', admitted: false, reason: 'experiment_off' },
      { dialect: 'other_b', admitted: false, reason: 'no_usable_instance' },
    ]);

    // Unknown reason strings are stripped so arbitrary text can never be echoed.
    expect(
      parseTriggerDialectCapabilities([
        { dialect: 'system_one', admitted: false, reason: '<img src=x> instance prod-secret' },
      ])
    ).toEqual([{ dialect: 'system_one', admitted: false }]);

    // Malformed payloads return null so callers fall back safely.
    expect(parseTriggerDialectCapabilities([{ dialect: '', admitted: true }])).toBeNull();
    expect(parseTriggerDialectCapabilities([{ dialect: 'cel', admitted: 'yes' }])).toBeNull();
    expect(parseTriggerDialectCapabilities([null])).toBeNull();
    expect(parseTriggerDialectCapabilities({ dialects: [] })).toBeNull();
  });

  it('renders mapped reason labels for known tokens and omits unknown reasons', async () => {
    expect(formatTriggerDialectReason('not_granted')).toBe('not granted for this project');
    expect(formatTriggerDialectReason('experiment_off')).toBe('experiment off');
    expect(formatTriggerDialectReason('no_usable_instance')).toBe('no usable instance');
    expect(formatTriggerDialectReason('bogus_reason')).toBeUndefined();
    expect(formatTriggerDialectReason('toString')).toBeUndefined();
    expect(formatTriggerDialectReason(undefined)).toBeUndefined();

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.rules = [{ dialect: 'system_one', expr: '{"question":"q"}' }];
    document.body.appendChild(el);

    for (const [token, expectedLabel] of [
      ['not_granted', 'not granted for this project'],
      ['experiment_off', 'experiment off'],
      ['no_usable_instance', 'no usable instance'],
    ] as const) {
      el.admittedDialects = [
        { dialect: 'cel', admitted: true },
        { dialect: 'system_one', admitted: false, reason: token },
      ];
      await el.updateComplete;
      const ta = el.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
      expect(ta.getAttribute('help-text')).toBe(
        `This rule uses system_one (${expectedLabel}); edit it with the CLI or API.`
      );
      expect(ta.getAttribute('help-text')).not.toContain(token);
    }

    // Unknown reason must never be rendered raw.
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      {
        dialect: 'system_one',
        admitted: false,
        reason: 'raw_unknown_token' as unknown as TriggerDialectCapability['reason'],
      },
    ];
    await el.updateComplete;
    const taUnknown = el.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    expect(taUnknown.getAttribute('help-text')).toBe(
      'This rule uses system_one; edit it with the CLI or API.'
    );
    expect(taUnknown.getAttribute('help-text')).not.toContain('raw_unknown_token');
  });

  it('renders non-admitted system_one as a disabled dialect option with closed reason labels and never echoes unknown reasons (J16-0)', async () => {
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.rules = [{ dialect: 'cel', expr: 'true' }];
    document.body.appendChild(el);

    let emitted = 0;
    el.addEventListener('rules-changed', () => {
      emitted++;
    });

    for (const [token, expectedLabel] of [
      ['not_granted', 'not granted for this project'],
      ['experiment_off', 'experiment off'],
      ['no_usable_instance', 'no usable instance'],
    ] as const) {
      el.admittedDialects = [
        { dialect: 'cel', admitted: true },
        { dialect: 'system_one', admitted: false, reason: token },
      ];
      await el.updateComplete;

      const enabled = Array.from(
        el.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option:not([disabled])') ?? []
      ).map((o) => o.getAttribute('value'));
      expect(enabled).toEqual(['cel']);

      const s1Opt = el.shadowRoot?.querySelector(
        '[data-where-dialect="0"] sl-option[value="system_one"]'
      );
      expect(s1Opt).toBeTruthy();
      expect(s1Opt?.hasAttribute('disabled')).toBe(true);
      expect(s1Opt?.textContent?.trim()).toBe(`System One (${expectedLabel})`);
      expect(s1Opt?.textContent).not.toContain(token);
    }

    // Unknown or absent reasons must render no reason text (never raw).
    for (const rawReason of [undefined, 'raw_unknown_token', '<img src=x>', 'toString']) {
      el.admittedDialects = [
        { dialect: 'cel', admitted: true },
        {
          dialect: 'system_one',
          admitted: false,
          ...(rawReason !== undefined
            ? { reason: rawReason as unknown as TriggerDialectCapability['reason'] }
            : {}),
        },
      ];
      await el.updateComplete;

      const s1Opt = el.shadowRoot?.querySelector(
        '[data-where-dialect="0"] sl-option[value="system_one"]'
      );
      expect(s1Opt).toBeTruthy();
      expect(s1Opt?.hasAttribute('disabled')).toBe(true);
      expect(s1Opt?.textContent?.trim()).toBe('System One');
      if (rawReason) {
        expect(s1Opt?.textContent).not.toContain(rawReason);
      }
    }

    // Synthetic selection of a disabled non-admitted dialect must be ignored.
    const sel = el.shadowRoot?.querySelector('[data-where-dialect="0"]') as HTMLSelectElement;
    sel.value = 'system_one';
    sel.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;
    expect(emitted).toBe(0);
    expect(el.rules[0]?.dialect).toBe('cel');
  });

  it('keeps the system_one stub read-only with badge, detail, and help slots even when admitted (J16-0)', async () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    const systemOneRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{\n  "question": "is_urgent",\n  "instance": "triage"\n}',
    });
    const originalJson = JSON.stringify(systemOneRule);

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [systemOneRule];
    document.body.appendChild(el);
    await el.updateComplete;

    let emitted = 0;
    el.addEventListener('rules-changed', () => {
      emitted++;
    });

    // Base A's three per-row slots are wired for system_one, and the dialect select is locked (R1).
    const row0 = el.shadowRoot?.querySelector('[data-where-row="0"]');
    expect(row0?.hasAttribute('data-where-non-admitted')).toBe(true);
    expect(row0?.querySelector('sl-select')).toBeNull();
    const dialectPill = el.shadowRoot?.querySelector('[data-where-dialect="0"]');
    expect(dialectPill?.hasAttribute('data-where-dialect-readonly')).toBe(true);

    const badgeSlot = el.shadowRoot?.querySelector('slot[name="row-badge-0"]');
    const detailSlot = el.shadowRoot?.querySelector('slot[name="row-detail-0"]');
    const helpSlot = el.shadowRoot?.querySelector('slot[name="row-help-0"]');
    expect(badgeSlot?.querySelector('[data-where-dialect-badge="0"]')?.textContent?.trim()).toBe(
      'System One'
    );
    expect(detailSlot?.querySelector('[data-system-one-stub="0"]')).toBeTruthy();
    expect(helpSlot?.querySelector('[data-where-system-one-hint="0"]')?.textContent?.trim()).toBe(
      SYSTEM_ONE_REACHABILITY_HINT
    );

    // O1: Every expr/input control anywhere in the row (body + detail + help) must be readonly
    // and live solely in the detail stub — an editable body textarea (mutant M8) must fail.
    const allRowExprControls = Array.from(
      row0?.querySelectorAll('[data-where-expr="0"], sl-textarea, textarea, input') ?? []
    ) as HTMLTextAreaElement[];
    expect(allRowExprControls.length).toBe(1);
    expect(detailSlot?.contains(allRowExprControls[0])).toBe(true);
    for (const ctrl of allRowExprControls) {
      expect(ctrl.hasAttribute('readonly')).toBe(true);
      expect(ctrl.value).toBe(systemOneRule.expr);

      ctrl.value = '{"question":"tampered"}';
      ctrl.dispatchEvent(new Event('sl-input', { bubbles: true }));
      ctrl.dispatchEvent(new Event('input', { bubbles: true }));
      ctrl.dispatchEvent(new Event('sl-change', { bubbles: true }));
    }
    await el.updateComplete;

    expect(emitted).toBe(0);
    expect(el.rules[0]).toBe(systemOneRule);
    expect(JSON.stringify(el.rules[0])).toBe(originalJson);
    expect(fetchSpy).not.toHaveBeenCalled();

    vi.restoreAllMocks();
  });

  it('locks dialect selection for stubbed system_one even when DIAL admits it (R1)', async () => {
    const celRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'cel',
      expr: 'event.x == 1',
    });
    const s1Rule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"question":"q"}',
    });

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [celRule, s1Rule];
    document.body.appendChild(el);
    await el.updateComplete;

    let emitted = 0;
    let latest: TriggerMatchRuleSpec[] = el.rules;
    el.addEventListener('rules-changed', (e: Event) => {
      emitted++;
      latest = (e as CustomEvent<{ rules: TriggerMatchRuleSpec[] }>).detail.rules;
    });

    // 1. Existing admitted S1 row has no sl-select (locked display-only pill).
    const row1 = el.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(row1?.querySelector('sl-select')).toBeNull();
    const s1Dialect = el.shadowRoot?.querySelector('[data-where-dialect="1"]') as HTMLElement;
    expect(s1Dialect.hasAttribute('data-where-dialect-readonly')).toBe(true);
    // Synthetic sl-change on the locked S1 dialect element must emit nothing.
    (s1Dialect as unknown as { value: string }).value = 'cel';
    s1Dialect.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;
    expect(emitted).toBe(0);
    expect(el.rules[1]).toBe(s1Rule);

    // 2. CEL row cannot switch to system_one while stubbed (option is disabled and sl-change rejected).
    const enabledOnCel = Array.from(
      el.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option:not([disabled])') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(enabledOnCel).toEqual(['cel']);

    const s1Option = el.shadowRoot?.querySelector(
      '[data-where-dialect="0"] sl-option[value="system_one"]'
    );
    expect(s1Option?.hasAttribute('disabled')).toBe(true);
    expect(s1Option?.textContent?.trim()).toBe('System One (editor not yet available)');

    const celSelect = el.shadowRoot?.querySelector('[data-where-dialect="0"]') as HTMLSelectElement;
    celSelect.value = 'system_one';
    celSelect.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;
    expect(emitted).toBe(0);
    expect(el.rules[0]).toBe(celRule);
    expect(el.rules[1]).toBe(s1Rule);

    // 3. Adding a new row creates a cel row, and its enabled options exclude system_one while stubbed.
    (el.shadowRoot?.querySelector('[data-add-where-rule]') as HTMLElement).click();
    await el.updateComplete;
    expect(emitted).toBe(1);
    expect(latest[2]).toEqual({ dialect: 'cel', expr: '' });
    expect(latest[0]).toBe(celRule);
    expect(latest[1]).toBe(s1Rule);
    const enabledOnNew = Array.from(
      el.shadowRoot?.querySelectorAll('[data-where-dialect="2"] sl-option:not([disabled])') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(enabledOnNew).toEqual(['cel']);
  });

  it('omits unknown dialect names from select options while preserving existing rows read-only (N2)', async () => {
    const unknownRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'experimental_foo',
      expr: 'raw-spec',
    });
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'experimental_foo', admitted: true },
      { dialect: 'unknown_bar', admitted: false, reason: 'not_granted' },
    ];
    el.rules = [{ dialect: 'cel', expr: 'true' }, unknownRule];
    document.body.appendChild(el);
    await el.updateComplete;

    const allOptions = Array.from(
      el.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(allOptions).toEqual(['cel']);
    expect(el.shadowRoot?.querySelector('[data-where-dialect="0"]')?.textContent).not.toContain(
      'experimental_foo'
    );
    expect(el.shadowRoot?.querySelector('[data-where-dialect="0"]')?.textContent).not.toContain(
      'unknown_bar'
    );

    // Existing row with unknown dialect stays read-only and unrewritten.
    const row1 = el.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(row1?.hasAttribute('data-where-non-admitted')).toBe(true);
    expect(row1?.querySelector('sl-select')).toBeNull();
    expect(el.rules[1]).toBe(unknownRule);
  });

  it('preserves a system_one row byte-identically (deep + reference equality) across add, reorder, and remove of other rows (J16-0)', async () => {
    const celA: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'cel',
      expr: 'event.attributes.env == "prod"',
    });
    const systemOneRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{\n  "question":  "escalate?",\n  "options": ["yes", "no"]\n}',
    });
    const celB: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'cel',
      expr: 'event.attributes.team == "core"',
    });
    const originalS1Json = JSON.stringify(systemOneRule);

    for (const admitted of [false, true]) {
      document.body.innerHTML = '';
      const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
      el.admittedDialects = [
        { dialect: 'cel', admitted: true },
        admitted
          ? { dialect: 'system_one', admitted: true }
          : { dialect: 'system_one', admitted: false, reason: 'not_granted' },
      ];
      el.rules = [celA, systemOneRule, celB];
      document.body.appendChild(el);
      await el.updateComplete;

      let latest: TriggerMatchRuleSpec[] = el.rules;
      el.addEventListener('rules-changed', (e: Event) => {
        latest = (e as CustomEvent<{ rules: TriggerMatchRuleSpec[] }>).detail.rules;
      });

      // 1. Add a new row -> system_one stays at index 1 by exact reference and bytes.
      (el.shadowRoot?.querySelector('[data-add-where-rule]') as HTMLElement).click();
      await el.updateComplete;
      expect(latest.length).toBe(4);
      expect(latest[1]).toBe(systemOneRule);
      expect(latest[1]).toEqual(systemOneRule);
      expect(JSON.stringify(latest[1])).toBe(originalS1Json);

      // 2. Reorder celB (index 2) up across system_one -> system_one moves to index 2 by exact reference and bytes.
      (el.shadowRoot?.querySelector('[data-where-up="2"]') as HTMLElement).click();
      await el.updateComplete;
      expect(latest[2]).toBe(systemOneRule);
      expect(latest[2]).toEqual(systemOneRule);
      expect(JSON.stringify(latest[2])).toBe(originalS1Json);

      // 3. Remove celA (index 0) -> system_one shifts to index 1 by exact reference and bytes.
      (el.shadowRoot?.querySelector('[data-where-remove="0"]') as HTMLElement).click();
      await el.updateComplete;
      expect(latest[1]).toBe(systemOneRule);
      expect(latest[1]).toEqual(systemOneRule);
      expect(JSON.stringify(latest[1])).toBe(originalS1Json);

      // 4. Changing admittedDialects never rewrites existing rows.
      el.admittedDialects = [
        { dialect: 'cel', admitted: true },
        { dialect: 'system_one', admitted: false, reason: 'experiment_off' },
      ];
      await el.updateComplete;
      expect(el.rules[1]).toBe(systemOneRule);
      expect(JSON.stringify(el.rules[1])).toBe(originalS1Json);
    }
  });

  it('exposes the dialectRenderers seam so J16-2 can mount System One components without changing the host', async () => {
    const celRule: TriggerMatchRuleSpec = Object.freeze({ dialect: 'cel', expr: 'true' });
    const s1Rule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"question":"q"}',
    });
    const seenContexts: WhereDialectRenderContext[] = [];

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-42';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [celRule, s1Rule];
    el.rowErrors = {
      1: { path: '$.question', line: 1, column: 2, message: 'question required' },
    };
    el.dialectRenderers = {
      system_one: {
        badge: ({ index }) => html`<span data-custom-s1-badge=${index}>Custom S1</span>`,
        body: () => html``,
        detail: (ctx) => {
          seenContexts.push(ctx);
          return html`
            <button
              type="button"
              data-custom-s1-edit=${ctx.index}
              @click=${() => ctx.onChange({ ...ctx.step, expr: '{"question":"updated"}' })}
            >
              ${ctx.error?.path ?? 'ok'}
            </button>
          `;
        },
        help: ({ projectId, index }) =>
          html`<span data-custom-s1-picker=${index}>${projectId}</span>`,
      },
    };
    document.body.appendChild(el);
    await el.updateComplete;

    let latest: TriggerMatchRuleSpec[] = el.rules;
    el.addEventListener('rules-changed', (e: Event) => {
      latest = (e as CustomEvent<{ rules: TriggerMatchRuleSpec[] }>).detail.rules;
    });

    expect(el.shadowRoot?.querySelector('[data-custom-s1-badge="1"]')?.textContent).toBe(
      'Custom S1'
    );
    expect(el.shadowRoot?.querySelector('[data-custom-s1-picker="1"]')?.textContent).toBe(
      'proj-42'
    );
    expect(seenContexts[0]?.projectId).toBe('proj-42');
    expect(seenContexts[0]?.error?.path).toBe('$.question');

    // Editing through the seam updates only the S1 row and keeps untouched CEL row by reference.
    (el.shadowRoot?.querySelector('[data-custom-s1-edit="1"]') as HTMLButtonElement).click();
    await el.updateComplete;
    expect(latest[0]).toBe(celRule);
    expect(latest[1]).toEqual({ dialect: 'system_one', expr: '{"question":"updated"}' });
  });
});
