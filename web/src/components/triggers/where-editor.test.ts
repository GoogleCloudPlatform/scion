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

import { describe, it, expect, afterEach } from 'vitest';
import './where-editor.js';
import type { ScionTriggerWhereEditor } from './where-editor.js';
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

    const options = Array.from(
      el.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['cel']);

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
});
