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
  PROJECT_SYSTEM_ONE_INSTANCES_SETTINGS_ROUTE,
  SYSTEM_ONE_ADD_INSTANCE_CLI,
  SYSTEM_ONE_ASK_ADMIN_HINT,
  SYSTEM_ONE_NEUTRAL_REMEDIATION_HINT,
  SYSTEM_ONE_NO_USABLE_REASON_TEXT,
  SYSTEM_ONE_POOL_REPLACING_UNBOUND_HINT,
  SYSTEM_ONE_REACHABILITY_HINT,
  TRIGGER_SYSTEM_ONE_MAX_BYTES,
  buildProjectSystemOneInstancesSettingsPath,
  readSystemOneSpecInstance,
  readSystemOneSpecPool,
  writeSystemOneSpecInstance,
  type ScionTriggerWhereEditor,
  type WhereDialectRenderContext,
} from './where-editor.js';
import type {
  ScionSystemOneInstancePicker,
  ScionSystemOneSpecEditor,
} from '../shared/system-one/index.js';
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

    // Non-admitted row 1 renders dialect as read-only text (no sl-select), readonly spec editor, and CLI/API notice.
    const row1 = el.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(row1?.hasAttribute('data-where-non-admitted')).toBe(true);
    expect(row1?.querySelector('sl-select')).toBeNull();
    const dialectEl = el.shadowRoot?.querySelector('[data-where-dialect="1"]');
    expect(dialectEl?.hasAttribute('data-where-dialect-readonly')).toBe(true);
    expect(dialectEl?.textContent?.trim()).toBe('Dialect: system_one');

    const expr0Check = el.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    expect(expr0Check.hasAttribute('help-text')).toBe(false);

    const specEditor1 = el.shadowRoot?.querySelector(
      '[data-where-system-one-spec="1"]'
    ) as ScionSystemOneSpecEditor;
    expect(specEditor1).toBeTruthy();
    expect(specEditor1.readonly).toBe(true);
    expect(specEditor1.value).toBe(systemOneRule.expr);
    const notice1 = el.shadowRoot?.querySelector('[data-where-non-admitted-notice="1"]');
    expect(notice1?.textContent?.trim()).toBe(
      'This rule uses system_one; edit it with the CLI or API.'
    );

    // Attempting to emit value-changed on the non-admitted row must be ignored.
    specEditor1.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: 'tampered' }, bubbles: true })
    );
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
      const notice = el.shadowRoot?.querySelector('[data-where-non-admitted-notice="0"]');
      expect(notice?.textContent?.trim()).toBe(
        `This rule uses system_one (${expectedLabel}); edit it with the CLI or API.`
      );
      expect(notice?.textContent).not.toContain(token);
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
    const noticeUnknown = el.shadowRoot?.querySelector('[data-where-non-admitted-notice="0"]');
    expect(noticeUnknown?.textContent?.trim()).toBe(
      'This rule uses system_one; edit it with the CLI or API.'
    );
    expect(noticeUnknown?.textContent).not.toContain('raw_unknown_token');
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

  it('mounts spec-editor (maxBytes=4096) and instance-picker for admitted system_one, edits via components, and preserves untouched rows by reference (J16-2)', async () => {
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/system-one/available-instances')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              instances: [
                { name: 'triage', adapter: 'gemini', model: 'flash', enabled: true },
                { name: 'prod-s1', adapter: 'gemini', model: 'pro', enabled: true },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/system-one/instances')) {
        return Promise.resolve(
          new Response(JSON.stringify({ instances: ['triage', 'prod-s1'] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 404 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const celRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'cel',
      expr: 'event.attributes.env == "prod"',
    });
    const s1Rule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{\n  "inputs": ["event.type"],\n  "spec": {\n    "version": 1,\n    "binding": { "instance": "triage" },\n    "questions": []\n  }\n}',
    });

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-j16';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [celRule, s1Rule];
    document.body.appendChild(el);
    await el.updateComplete;

    let latest: TriggerMatchRuleSpec[] = el.rules;
    el.addEventListener('rules-changed', (e: Event) => {
      latest = (e as CustomEvent<{ rules: TriggerMatchRuleSpec[] }>).detail.rules;
    });

    // Base A's three per-row slots are wired for system_one.
    const badgeSlot = el.shadowRoot?.querySelector('slot[name="row-badge-1"]');
    const detailSlot = el.shadowRoot?.querySelector('slot[name="row-detail-1"]');
    const helpSlot = el.shadowRoot?.querySelector('slot[name="row-help-1"]');
    expect(badgeSlot?.querySelector('[data-where-dialect-badge="1"]')?.textContent?.trim()).toBe(
      'System One'
    );

    const specEditor = detailSlot?.querySelector(
      '[data-where-system-one-spec="1"]'
    ) as ScionSystemOneSpecEditor;
    expect(specEditor).toBeTruthy();
    await specEditor.updateComplete;
    expect(specEditor.readonly).toBe(false);
    expect(specEditor.maxBytes).toBe(TRIGGER_SYSTEM_ONE_MAX_BYTES);
    expect(specEditor.maxBytes).toBe(4096);
    expect(specEditor.shadowRoot?.querySelector('[data-spec-byte-count]')?.textContent).toContain(
      '/ 4096 B'
    );
    expect(specEditor.value).toBe(s1Rule.expr);

    const picker = helpSlot?.querySelector(
      '[data-where-system-one-picker="1"]'
    ) as ScionSystemOneInstancePicker;
    expect(picker).toBeTruthy();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-where-system-one-instances-hint="1"]')?.textContent
      ).toContain('2 usable System One instances allow-listed for this project.');
    });
    expect(picker.projectId).toBe('proj-j16');
    expect(picker.value).toBe('triage');
    expect(picker.readonly).toBe(false);
    expect(helpSlot?.querySelector('[data-where-system-one-hint="1"]')?.textContent?.trim()).toBe(
      SYSTEM_ONE_REACHABILITY_HINT
    );

    // Picker read ONLY the two allowed project endpoints (no provider calls).
    const calledUrls = fetchMock.mock.calls.map((c) => String(c[0]));
    expect(calledUrls.every((u) => u.includes('/api/v1/projects/proj-j16/system-one/'))).toBe(true);

    // 1. Editing spec JSON emits replacement S1 row and keeps untouched CEL row by reference.
    const nextSpec =
      '{"inputs":["event.type"],"spec":{"version":1,"binding":{"instance":"triage"},"questions":[{"id":"q1"}]}}';
    specEditor.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: nextSpec }, bubbles: true })
    );
    await el.updateComplete;
    expect(latest[0]).toBe(celRule);
    expect(latest[1]).toEqual({ dialect: 'system_one', expr: nextSpec });

    // 2. Picking a new instance binds spec.binding.instance in expr and keeps CEL row by reference.
    picker.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: 'prod-s1' }, bubbles: true })
    );
    await el.updateComplete;
    expect(latest[0]).toBe(celRule);
    expect(readSystemOneSpecInstance(latest[1]?.expr ?? '')).toBe('prod-s1');

    // 3. Clearing instance removes spec.binding.instance (unbound).
    picker.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: undefined }, bubbles: true })
    );
    await el.updateComplete;
    expect(readSystemOneSpecInstance(latest[1]?.expr ?? '')).toBeUndefined();
    expect(JSON.parse(latest[1]?.expr ?? '{}').spec.binding).toBeUndefined();

    // 4. Reorder S1 row up to index 0, then remove it.
    const s1BeforeMove = latest[1];
    (el.shadowRoot?.querySelector('[data-where-up="1"]') as HTMLElement).click();
    await el.updateComplete;
    expect(latest[0]).toBe(s1BeforeMove);
    expect(latest[1]).toBe(celRule);

    (el.shadowRoot?.querySelector('[data-where-remove="0"]') as HTMLElement).click();
    await el.updateComplete;
    expect(latest).toEqual([celRule]);
    expect(latest[0]).toBe(celRule);

    vi.restoreAllMocks();
  });

  it('maps hub invalid_rule errors into spec-editor and suppresses duplicate Base A row-error for system_one (J16-2)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(new Response(JSON.stringify({ instances: [] }), { status: 200 }))
    );

    const parsedErrors = parseTriggerRuleRowErrors({
      error: {
        code: 'invalid_rule',
        message: 'compile failed',
        details: {
          elements: [
            { element: 1, category: 'syntax', line: 1, column: 3, message: 'bad CEL syntax' },
            {
              element: 2,
              category: 'binding',
              path: 'spec.binding.instance',
              line: 2,
              column: 5,
              message: 'instance not allowlisted',
            },
          ],
        },
      },
    });

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-err';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [
      { dialect: 'cel', expr: 'bad ===' },
      { dialect: 'system_one', expr: '{"spec":{"version":1,"questions":[]}}' },
    ];
    el.rowErrors = parsedErrors;
    document.body.appendChild(el);
    await el.updateComplete;

    // CEL row 0 still renders Base A's row-error.
    const celErr = el.shadowRoot?.querySelector('[data-where-error="0"]');
    expect(celErr).toBeTruthy();
    expect(celErr?.textContent).toContain('bad CEL syntax');

    // System One row 1 suppresses Base A's duplicate row-error, keeps has-error on the row,
    // and displays the error with role="alert" EXACTLY ONCE inside spec-editor (UI-SH rev 3.2 §2d).
    const s1Row = el.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(s1Row?.classList.contains('has-error')).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-where-error="1"]')).toBeNull();
    const specEditor = el.shadowRoot?.querySelector(
      '[data-where-system-one-spec="1"]'
    ) as ScionSystemOneSpecEditor;
    await specEditor.updateComplete;
    expect(specEditor.errors).toEqual({
      path: 'spec.binding.instance',
      line: 2,
      column: 5,
      message: '[binding] instance not allowlisted',
    });
    const serverErrEl = specEditor.shadowRoot?.querySelector('[data-spec-server-error]');
    expect(serverErrEl).toBeTruthy();
    expect(serverErrEl?.getAttribute('role')).toBe('alert');
    expect(serverErrEl?.textContent).toContain('spec.binding.instance');
    expect(serverErrEl?.textContent).toContain('2:5');
    expect(serverErrEl?.textContent).toContain('[binding] instance not allowlisted');

    // Verify error text and role="alert" appear exactly once across the S1 row + nested spec-editor.
    const combinedS1Text = `${s1Row?.textContent ?? ''}\n${specEditor.shadowRoot?.textContent ?? ''}`;
    const occurrences = combinedS1Text.split('instance not allowlisted').length - 1;
    expect(occurrences).toBe(1);
    const alertCount =
      (s1Row?.querySelectorAll('[role="alert"]').length ?? 0) +
      (specEditor.shadowRoot?.querySelectorAll('[role="alert"]').length ?? 0);
    expect(alertCount).toBe(1);

    vi.restoreAllMocks();
  });

  it('tracks instances-loaded state in the host, suppresses redundant 0-total host hint, and resets on projectId change (J16-2 O3/O4)', async () => {
    let resolveNextProject!: (res: Response) => void;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string): Promise<Response> => {
        if (url.includes('proj-next')) {
          return new Promise<Response>((resolve) => {
            resolveNextProject = resolve;
          });
        }
        return Promise.resolve(new Response('{}', { status: 403 }));
      })
    );

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-hints';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [{ dialect: 'system_one', expr: '{"spec":{"version":1,"questions":[]}}' }];
    document.body.appendChild(el);
    await el.updateComplete;

    const picker = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="0"]'
    ) as ScionSystemOneInstancePicker;

    // 1. On 403 ({total: 0, usable: 0}), picker shows its neutral hint and host emits no contradictory hint (O3/SO-O1).
    await vi.waitFor(() => {
      expect(picker.shadowRoot?.querySelector('[data-instance-hint]')).toBeTruthy();
    });
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-instances-hint="0"]')).toBeNull();

    // 2. 3 total / 0 usable
    picker.dispatchEvent(
      new CustomEvent('instances-loaded', { detail: { total: 3, usable: 0 }, bubbles: true })
    );
    await el.updateComplete;
    expect(
      el.shadowRoot?.querySelector('[data-where-system-one-instances-hint="0"]')?.textContent
    ).toContain('0 of 3 enabled and allow-listed');

    // 3. 3 total / 1 usable
    picker.dispatchEvent(
      new CustomEvent('instances-loaded', { detail: { total: 3, usable: 1 }, bubbles: true })
    );
    await el.updateComplete;
    expect(
      el.shadowRoot?.querySelector('[data-where-system-one-instances-hint="0"]')?.textContent
    ).toContain('1 usable System One instance allow-listed');

    // 4. Changing projectId immediately resets the stale host hint before the new project loads (O4 / kills M3).
    el.projectId = 'proj-next';
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-instances-hint="0"]')).toBeNull();

    resolveNextProject(new Response(JSON.stringify({ instances: [] }), { status: 200 }));
    vi.restoreAllMocks();
  });

  it('keeps non-admitted system_one rows read-only across spec-editor and instance-picker and preserves unseen values on 403 (J16-2)', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response('{}', { status: 403 })));

    const s1Rule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{\n  "spec": {\n    "version": 1,\n    "binding": { "instance": "hidden-prod" },\n    "questions": []\n  }\n}',
    });
    const originalJson = JSON.stringify(s1Rule);

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-403';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: false, reason: 'not_granted' },
    ];
    el.rules = [s1Rule];
    document.body.appendChild(el);
    await el.updateComplete;

    let emitted = 0;
    el.addEventListener('rules-changed', () => {
      emitted++;
    });

    const row0 = el.shadowRoot?.querySelector('[data-where-row="0"]');
    expect(row0?.hasAttribute('data-where-non-admitted')).toBe(true);
    expect(row0?.querySelector('sl-select')).toBeNull();

    const specEditor = el.shadowRoot?.querySelector(
      '[data-where-system-one-spec="0"]'
    ) as ScionSystemOneSpecEditor;
    const picker = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="0"]'
    ) as ScionSystemOneInstancePicker;
    expect(specEditor.readonly).toBe(true);
    expect(picker.readonly).toBe(true);
    expect(picker.value).toBe('hidden-prod');

    await vi.waitFor(() => {
      expect(picker.shadowRoot?.querySelector('[data-instance-not-visible]')).toBeTruthy();
    });
    expect(picker.shadowRoot?.querySelector('[data-instance-current-value]')?.textContent).toBe(
      'hidden-prod'
    );

    // Attempting edits via value-changed on either component emits nothing and preserves reference/bytes.
    specEditor.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: '{}' }, bubbles: true })
    );
    picker.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: 'other' }, bubbles: true })
    );
    await el.updateComplete;
    expect(emitted).toBe(0);
    expect(el.rules[0]).toBe(s1Rule);
    expect(JSON.stringify(el.rules[0])).toBe(originalJson);

    vi.restoreAllMocks();
  });

  it('locks dialect selection for any custom readonly renderer (R1 general rule)', async () => {
    const celRule: TriggerMatchRuleSpec = Object.freeze({ dialect: 'cel', expr: 'event.x == 1' });
    const s1Rule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"spec":{"version":1,"questions":[]}}',
    });

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.dialectRenderers = {
      system_one: {
        readonly: true,
        body: () => html`<div data-readonly-custom>locked</div>`,
      },
    };
    el.rules = [celRule, s1Rule];
    document.body.appendChild(el);
    await el.updateComplete;

    let emitted = 0;
    el.addEventListener('rules-changed', () => {
      emitted++;
    });

    const row1 = el.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(row1?.querySelector('sl-select')).toBeNull();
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
  });

  it('reads and writes spec.binding.instance preserving style, replacing pool, and handling edge cases (O1/O2/N2/SO-N1)', () => {
    const envelope = '{"inputs":["event.type"],"spec":{"version":1,"questions":[]}}';
    expect(readSystemOneSpecInstance(envelope)).toBeUndefined();
    expect(readSystemOneSpecPool(envelope)).toBeUndefined();

    const bound = writeSystemOneSpecInstance(envelope, 'prod-s1');
    expect(readSystemOneSpecInstance(bound)).toBe('prod-s1');
    expect(bound.includes('\n')).toBe(false);
    expect(JSON.parse(bound).inputs).toEqual(['event.type']);

    const unbound = writeSystemOneSpecInstance(bound, undefined);
    expect(readSystemOneSpecInstance(unbound)).toBeUndefined();
    expect(unbound).toBe(envelope);

    // O1: compact ~3000 B envelope stays compact (<= 4096 B) when picking an instance, and clearing returns original bytes.
    const longInstructions = 'Check whether the incoming event requires escalation. '.repeat(55);
    const compactLarge = JSON.stringify({
      inputs: ['event.type', 'event.attributes'],
      spec: {
        version: 1,
        questions: [{ id: 'q1', type: 'binary', instructions: longInstructions }],
        output: { question: 'q1' },
      },
    });
    expect(compactLarge.includes('\n')).toBe(false);
    expect(new TextEncoder().encode(compactLarge).length).toBeGreaterThan(2800);
    expect(new TextEncoder().encode(compactLarge).length).toBeLessThan(3500);

    const compactPicked = writeSystemOneSpecInstance(compactLarge, 'prod-s1');
    expect(compactPicked.includes('\n')).toBe(false);
    expect(new TextEncoder().encode(compactPicked).length).toBeLessThanOrEqual(4096);
    expect(readSystemOneSpecInstance(compactPicked)).toBe('prod-s1');
    expect(writeSystemOneSpecInstance(compactPicked, undefined)).toBe(compactLarge);

    // O-A: compact ~2.2 KB+ deeply nested spec with a trailing newline stays compact (<= 4096 B) and keeps trailing '\n'.
    const deepQuestions = Array.from({ length: 8 }, (_, idx) => ({
      id: `q${idx + 1}`,
      type: 'choice',
      instructions: `Classify event severity bucket ${idx + 1}.`,
      options: [
        { id: 'low', label: 'Low', description: 'Routine event with no action needed.' },
        { id: 'medium', label: 'Medium', description: 'Needs triage within business hours.' },
        { id: 'high', label: 'High', description: 'Immediate on-call escalation required.' },
      ],
    }));
    const compactWithTrailingNewline = `${JSON.stringify({
      inputs: ['event.type', 'event.attributes'],
      spec: {
        version: 1,
        questions: deepQuestions,
        output: { question: 'q1' },
      },
    })}\n`;
    expect(new TextEncoder().encode(compactWithTrailingNewline).length).toBeGreaterThan(2000);
    const trailingPicked = writeSystemOneSpecInstance(compactWithTrailingNewline, 'prod-s1');
    expect(trailingPicked.endsWith('\n')).toBe(true);
    expect(trailingPicked.trim().includes('\n')).toBe(false);
    expect(new TextEncoder().encode(trailingPicked).length).toBeLessThanOrEqual(4096);
    expect(readSystemOneSpecInstance(trailingPicked)).toBe('prod-s1');
    expect(writeSystemOneSpecInstance(trailingPicked, undefined)).toBe(compactWithTrailingNewline);

    // O-1: CRLF trailing newline is preserved verbatim and round-trips on clear (kills MOA3).
    const compactWithCrlf = `${compactWithTrailingNewline.slice(0, -1)}\r\n`;
    const crlfPicked = writeSystemOneSpecInstance(compactWithCrlf, 'prod-s1');
    expect(crlfPicked.endsWith('\r\n')).toBe(true);
    expect(crlfPicked.trim().includes('\n')).toBe(false);
    expect(new TextEncoder().encode(crlfPicked).length).toBeLessThanOrEqual(4096);
    expect(writeSystemOneSpecInstance(crlfPicked, undefined)).toBe(compactWithCrlf);

    // Indented input keeps 2-space indentation.
    const prettyEnvelope = '{\n  "spec": {\n    "version": 1,\n    "questions": []\n  }\n}';
    const prettyPicked = writeSystemOneSpecInstance(prettyEnvelope, 'prod-s1');
    expect(prettyPicked.includes('\n  "spec"')).toBe(true);

    // O2 / R-2: picking an instance replaces binding.pool with { instance } and leaves every other key unchanged.
    const poolBound =
      '{"inputs":["event.type"],"spec":{"version":1,"binding":{"pool":"fast-pool"},"questions":[{"id":"q1","type":"binary","instructions":"Escalate?"}],"output":{"question":"q1"}}}';
    expect(readSystemOneSpecPool(poolBound)).toBe('fast-pool');
    expect(readSystemOneSpecInstance(poolBound)).toBeUndefined();
    const replacedPool = writeSystemOneSpecInstance(poolBound, 'prod-s1');
    const expectedPoolReplaced = JSON.parse(poolBound) as {
      inputs: string[];
      spec: Record<string, unknown>;
    };
    expectedPoolReplaced.spec['binding'] = { instance: 'prod-s1' };
    expect(JSON.parse(replacedPool)).toEqual(expectedPoolReplaced);
    expect('pool' in JSON.parse(replacedPool).spec.binding).toBe(false);

    // Bare spec object without outer "spec" wrapper.
    const bare = '{"version":1,"binding":{"instance":"bare-inst"},"questions":[]}';
    expect(readSystemOneSpecInstance(bare)).toBe('bare-inst');
    expect(readSystemOneSpecInstance(writeSystemOneSpecInstance(bare, 'bare-2'))).toBe('bare-2');

    // N2 / SO-N1 / N-B (kills M5 and M5d): invalid JSON, non-object spec, unrecognised root shape,
    // and no-op clears (including non-canonical indent-4 and whitespace-padded inputs) return expr unchanged.
    expect(writeSystemOneSpecInstance('{invalid', 'prod-s1')).toBe('{invalid');
    expect(writeSystemOneSpecInstance('', undefined)).toBe('');
    expect(writeSystemOneSpecInstance(envelope, undefined)).toBe(envelope);
    expect(writeSystemOneSpecInstance(poolBound, undefined)).toBe(poolBound);
    const indent4NoBinding = JSON.stringify({ spec: { version: 1, questions: [] } }, null, 4);
    expect(writeSystemOneSpecInstance(indent4NoBinding, undefined)).toBe(indent4NoBinding);
    const paddedNoBinding = '  { "spec": { "version": 1, "questions": [] } }  \n';
    expect(writeSystemOneSpecInstance(paddedNoBinding, undefined)).toBe(paddedNoBinding);
    const nonObjSpec = '{"spec":null,"inputs":["event.type"]}';
    expect(writeSystemOneSpecInstance(nonObjSpec, 'prod-s1')).toBe(nonObjSpec);
    const unrecognisedRoot = '{"form":"portable"}';
    expect(writeSystemOneSpecInstance(unrecognisedRoot, 'prod-s1')).toBe(unrecognisedRoot);
  });

  it('never renders Unbound on pool-bound specs (editable or readonly) and reveals picker via explicit control (J16-2 R1)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(new Response(JSON.stringify({ instances: [] }), { status: 200 }))
    );

    const collectDeepText = (root: Element | ShadowRoot | null | undefined): string => {
      if (!root) return '';
      let text = root.textContent ?? '';
      for (const node of Array.from(root.querySelectorAll('*'))) {
        if (node.shadowRoot) {
          text += `\n${collectDeepText(node.shadowRoot)}`;
        }
      }
      return text;
    };

    const poolRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"inputs":["event.type"],"spec":{"version":1,"binding":{"pool":"fast-pool"},"questions":[{"id":"q1","type":"binary","instructions":"Escalate?"}],"output":{"question":"q1"}}}',
    });

    // 1. Readonly / non-admitted pool-bound row: shows "Bound to pool fast-pool" only,
    //    no "replaces"/"picking" copy, no control, no picker, and never "Unbound" / "Resolved at evaluation".
    for (const mode of ['non-admitted', 'readonly'] as const) {
      document.body.innerHTML = '';
      const roEl = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
      roEl.projectId = 'proj-pool';
      roEl.admittedDialects =
        mode === 'non-admitted'
          ? [
              { dialect: 'cel', admitted: true },
              { dialect: 'system_one', admitted: false, reason: 'not_granted' },
            ]
          : [
              { dialect: 'cel', admitted: true },
              { dialect: 'system_one', admitted: true },
            ];
      roEl.readonly = mode === 'readonly';
      roEl.rules = [poolRule];
      document.body.appendChild(roEl);
      await roEl.updateComplete;

      const row = roEl.shadowRoot?.querySelector('[data-where-row="0"]');
      expect(row?.querySelector('scion-system-one-instance-picker')).toBeNull();
      expect(row?.querySelector('[data-where-use-instance="0"]')).toBeNull();
      expect(row?.querySelector('[data-where-keep-pool="0"]')).toBeNull();
      const hint = row?.querySelector('[data-where-system-one-pool-hint="0"]');
      expect(hint?.textContent?.trim()).toBe('Bound to pool fast-pool');
      expect(hint?.textContent).not.toContain('replaces');
      expect(hint?.textContent).not.toContain('picking');

      const deepText = collectDeepText(row);
      expect(deepText).not.toContain('Unbound');
      expect(deepText).not.toContain('Resolved at evaluation');
    }

    // 2. Editable (admitted) pool-bound row: collapsed default has no picker and no "Unbound";
    //    clicking "Use an instance instead" enters explicit REPLACING mode with "Keep pool".
    document.body.innerHTML = '';
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-pool';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [poolRule];
    document.body.appendChild(el);
    await el.updateComplete;

    let latest: TriggerMatchRuleSpec[] = el.rules;
    el.addEventListener('rules-changed', (e: Event): void => {
      latest = (e as CustomEvent<{ rules: TriggerMatchRuleSpec[] }>).detail.rules;
    });

    const row0 = el.shadowRoot?.querySelector('[data-where-row="0"]');
    expect(row0?.querySelector('scion-system-one-instance-picker')).toBeNull();
    expect(
      row0
        ?.querySelector('[data-where-system-one-pool-hint="0"]')
        ?.textContent?.replace(/\s+/g, ' ')
    ).toContain('Bound to pool fast-pool');
    const initialDeepText = collectDeepText(row0);
    expect(initialDeepText).not.toContain('Unbound');
    expect(initialDeepText).not.toContain('Resolved at evaluation');

    const revealBtn = row0?.querySelector('[data-where-use-instance="0"]') as HTMLElement;
    expect(revealBtn).toBeTruthy();
    expect(revealBtn.textContent?.trim()).toBe('Use an instance instead');

    revealBtn.click();
    await el.updateComplete;

    // R-1: revealed state shows arch's banner copy BEFORE the picker in DOM order, plus "Keep pool".
    const revealedHint = el.shadowRoot?.querySelector(
      '[data-where-system-one-pool-hint="0"]'
    ) as HTMLElement;
    const revealedPicker = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="0"]'
    ) as HTMLElement;
    expect(revealedHint?.textContent?.replace(/\s+/g, ' ')).toContain(
      'Pool fast-pool remains bound until you pick an instance, or Keep pool'
    );
    expect(
      revealedHint.compareDocumentPosition(revealedPicker) & Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy();
    const keepPoolBtn = el.shadowRoot?.querySelector('[data-where-keep-pool="0"]') as HTMLElement;
    expect(keepPoolBtn).toBeTruthy();
    expect(keepPoolBtn.textContent?.trim()).toBe('Keep pool');
    expect(revealedPicker).toBeTruthy();

    // O-2: flipping readonly on after reveal hides picker and controls, showing only "Bound to pool" (kills MR4).
    el.readonly = true;
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('scion-system-one-instance-picker')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-where-keep-pool="0"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-where-use-instance="0"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-where-system-one-pool-hint="0"]')?.textContent?.trim()
    ).toBe('Bound to pool fast-pool');
    expect(collectDeepText(el.shadowRoot?.querySelector('[data-where-row="0"]'))).not.toContain(
      'Unbound'
    );

    el.readonly = false;
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeTruthy();

    // R1-a: clicking "Keep pool" collapses back with spec untouched and no "Unbound".
    (el.shadowRoot?.querySelector('[data-where-keep-pool="0"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('scion-system-one-instance-picker')).toBeNull();
    expect(el.rules[0]).toBe(poolRule);
    expect(el.rules[0]?.expr).toBe(poolRule.expr);
    expect(collectDeepText(el.shadowRoot?.querySelector('[data-where-row="0"]'))).not.toContain(
      'Unbound'
    );

    // Reveal again and pick an instance -> replaces binding with {instance}, no pool.
    (el.shadowRoot?.querySelector('[data-where-use-instance="0"]') as HTMLElement).click();
    await el.updateComplete;
    const picker = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="0"]'
    ) as ScionSystemOneInstancePicker;
    expect(picker).toBeTruthy();
    picker.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: 'prod-s1' }, bubbles: true })
    );
    await el.updateComplete;

    const parsed = JSON.parse(latest[0]?.expr ?? '{}');
    const expectedFull = JSON.parse(poolRule.expr) as {
      inputs: string[];
      spec: Record<string, unknown>;
    };
    expectedFull.spec['binding'] = { instance: 'prod-s1' };
    expect(parsed).toEqual(expectedFull);
    expect('pool' in parsed.spec.binding).toBe(false);
    expect(el.shadowRoot?.querySelector('[data-where-system-one-pool-hint="0"]')).toBeNull();

    vi.restoreAllMocks();
  });

  it('keys pool-picker reveal state by step identity across reorder and remove (J16-2 R1-b)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(new Response(JSON.stringify({ instances: [] }), { status: 200 }))
    );

    const poolA: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"inputs":["event.type"],"spec":{"version":1,"binding":{"pool":"pool-a"},"questions":[]}}',
    });
    const poolB: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"inputs":["event.type"],"spec":{"version":1,"binding":{"pool":"pool-b"},"questions":[]}}',
    });

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-keying';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [poolA, poolB];
    document.body.appendChild(el);
    await el.updateComplete;

    // 1. Reveal A (row 0): A is revealed, B (row 1) is NOT revealed (kills global-flag mutant MK2).
    (el.shadowRoot?.querySelector('[data-where-use-instance="0"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="1"]')).toBeNull();

    // 2. Move A down to row 1: B (now row 0) stays collapsed, A (now row 1) stays revealed (kills index-keyed mutant MK1).
    (el.shadowRoot?.querySelector('[data-where-down="0"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="1"]')).toBeTruthy();

    // 3. Remove A (row 1): B (row 0) remains collapsed.
    (el.shadowRoot?.querySelector('[data-where-remove="1"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.rules).toEqual([poolB]);
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeNull();

    // 4. With [A, B], reveal B (row 1) and remove A (row 0): B (now row 0) stays revealed.
    el.rules = [poolA, poolB];
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-where-use-instance="1"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="1"]')).toBeTruthy();

    (el.shadowRoot?.querySelector('[data-where-remove="0"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.rules).toEqual([poolB]);
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeTruthy();

    // 5. Probe Q1 (kills KP2): reveal both A and B, then Keep pool on A -> A collapses while B stays revealed.
    el.rules = [poolA, poolB];
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-where-use-instance="0"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="1"]')).toBeTruthy();

    (el.shadowRoot?.querySelector('[data-where-keep-pool="0"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="0"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="1"]')).toBeTruthy();

    vi.restoreAllMocks();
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

  it('builds the System One instance settings link from the single route constant with URL encoding (#10187)', () => {
    expect(PROJECT_SYSTEM_ONE_INSTANCES_SETTINGS_ROUTE).toBe(
      '/projects/{projectId}/settings?tab=system-one-instances'
    );
    expect(buildProjectSystemOneInstancesSettingsPath('proj-1')).toBe(
      '/projects/proj-1/settings?tab=system-one-instances'
    );
    expect(buildProjectSystemOneInstancesSettingsPath('org/proj?a=1')).toBe(
      '/projects/org%2Fproj%3Fa%3D1/settings?tab=system-one-instances'
    );
    expect(buildProjectSystemOneInstancesSettingsPath('')).toBeNull();
    expect(buildProjectSystemOneInstancesSettingsPath('   ')).toBeNull();
  });

  it('shows permission-gated WHY/HOW hint, settings link, 404 neutral copy, and resets probe on project switch (#10187)', async () => {
    let availableStatus = 200;
    let resolveDeferred: ((res: Response) => void) | null = null;
    const serverBody = JSON.stringify({
      error: { message: '<img src=x onerror=alert(1)> raw-server-leak' },
      instances: [],
    });
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/projects/proj-member/system-one/available-instances')) {
        return new Promise<Response>((resolve) => {
          resolveDeferred = resolve;
        });
      }
      if (url.includes('/projects/proj-net-err/system-one/available-instances')) {
        return Promise.reject(new Error('network down'));
      }
      if (url.includes('/system-one/available-instances')) {
        return Promise.resolve(
          new Response(serverBody, {
            status: availableStatus,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 404 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    // 1. User WITH ActionManageSystemOneInstances (200 on available-instances) sees WHY, link, and CLI fix.
    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-admin';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: false, reason: 'no_usable_instance' },
    ];
    el.rules = [{ dialect: 'cel', expr: 'true' }];
    document.body.appendChild(el);
    await el.updateComplete;

    // Disabled dialect option still shows the closed DIAL reason.
    const s1Opt = el.shadowRoot?.querySelector(
      '[data-where-dialect="0"] sl-option[value="system_one"]'
    );
    expect(s1Opt?.hasAttribute('disabled')).toBe(true);
    expect(s1Opt?.textContent?.trim()).toBe('System One (no usable instance)');

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector(
          '[data-where-system-one-unavailable] [data-where-system-one-settings-link]'
        )
      ).toBeTruthy();
    });
    const adminBanner = el.shadowRoot?.querySelector('[data-where-system-one-unavailable]');
    expect(adminBanner?.textContent).toContain(SYSTEM_ONE_NO_USABLE_REASON_TEXT);
    expect(adminBanner?.textContent).toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);
    expect(adminBanner?.textContent).not.toContain(SYSTEM_ONE_ASK_ADMIN_HINT);
    expect(adminBanner?.textContent).not.toContain('raw-server-leak');
    expect(adminBanner?.querySelector('img')).toBeNull();

    const link = adminBanner?.querySelector(
      'a[data-where-system-one-settings-link]'
    ) as HTMLAnchorElement;
    expect(link).toBeTruthy();
    expect(link.getAttribute('href')).toBe(
      '/projects/proj-admin/settings?tab=system-one-instances'
    );

    // 2. Switching to a new project immediately resets the probe BEFORE the new response resolves
    //    and shows closed neutral copy (no link, no ask-admin) while pending (kills M3 & M8).
    el.projectId = 'proj-member';
    await el.updateComplete;
    const pendingBanner = el.shadowRoot?.querySelector('[data-where-system-one-unavailable]');
    expect(pendingBanner?.querySelector('[data-where-system-one-settings-link]')).toBeNull();
    expect(pendingBanner?.querySelector('a')).toBeNull();
    expect(pendingBanner?.textContent).toContain(SYSTEM_ONE_NO_USABLE_REASON_TEXT);
    expect(pendingBanner?.textContent).toContain(SYSTEM_ONE_NEUTRAL_REMEDIATION_HINT);
    expect(pendingBanner?.textContent).toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);
    expect(pendingBanner?.textContent).not.toContain(SYSTEM_ONE_ASK_ADMIN_HINT);

    // Resolve deferred probe with 403 -> member copy, no link, no CLI, no raw server text.
    await vi.waitFor(() => {
      expect(resolveDeferred).toBeTruthy();
    });
    resolveDeferred!(
      new Response(serverBody, { status: 403, headers: { 'Content-Type': 'application/json' } })
    );
    await new Promise((resolve) => setTimeout(resolve, 0));
    await el.updateComplete;

    const memberBanner = el.shadowRoot?.querySelector('[data-where-system-one-unavailable]');
    expect(memberBanner?.textContent).toContain(SYSTEM_ONE_NO_USABLE_REASON_TEXT);
    expect(memberBanner?.textContent).toContain(SYSTEM_ONE_ASK_ADMIN_HINT);
    expect(memberBanner?.textContent).not.toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);
    expect(memberBanner?.textContent).not.toContain('raw-server-leak');
    expect(memberBanner?.querySelector('a')).toBeNull();
    expect(memberBanner?.querySelector('[data-where-system-one-settings-link]')).toBeNull();

    // 3. 404 on available-instances (e.g. hub.system_one on, hub.message_policies off) -> closed neutral copy, no link (R2).
    availableStatus = 404;
    el.projectId = 'proj-404';
    await el.updateComplete;
    await vi.waitFor(() => {
      const urls = fetchMock.mock.calls.map((c) => String(c[0]));
      expect(
        urls.some((u) => u.includes('/projects/proj-404/system-one/available-instances'))
      ).toBe(true);
    });
    await new Promise((resolve) => setTimeout(resolve, 0));
    await el.updateComplete;

    const neutralBanner = el.shadowRoot?.querySelector('[data-where-system-one-unavailable]');
    expect(neutralBanner?.textContent).toContain(SYSTEM_ONE_NO_USABLE_REASON_TEXT);
    expect(neutralBanner?.textContent).toContain(SYSTEM_ONE_NEUTRAL_REMEDIATION_HINT);
    expect(neutralBanner?.textContent).toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);
    expect(neutralBanner?.textContent).not.toContain(SYSTEM_ONE_ASK_ADMIN_HINT);
    expect(neutralBanner?.textContent).not.toContain('raw-server-leak');
    expect(neutralBanner?.querySelector('a')).toBeNull();
    expect(neutralBanner?.querySelector('[data-where-system-one-settings-link]')).toBeNull();

    // 4. Network error on available-instances -> closed neutral copy, no link, no ask-admin, no raw error (kills M9).
    el.projectId = 'proj-net-err';
    await el.updateComplete;
    await vi.waitFor(() => {
      const urls = fetchMock.mock.calls.map((c) => String(c[0]));
      expect(
        urls.some((u) => u.includes('/projects/proj-net-err/system-one/available-instances'))
      ).toBe(true);
    });
    await new Promise((resolve) => setTimeout(resolve, 0));
    await el.updateComplete;

    const netErrBanner = el.shadowRoot?.querySelector('[data-where-system-one-unavailable]');
    expect(netErrBanner?.textContent).toContain(SYSTEM_ONE_NO_USABLE_REASON_TEXT);
    expect(netErrBanner?.textContent).toContain(SYSTEM_ONE_NEUTRAL_REMEDIATION_HINT);
    expect(netErrBanner?.textContent).toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);
    expect(netErrBanner?.textContent).not.toContain(SYSTEM_ONE_ASK_ADMIN_HINT);
    expect(netErrBanner?.textContent).not.toContain('network down');
    expect(netErrBanner?.querySelector('a')).toBeNull();
    expect(netErrBanner?.querySelector('[data-where-system-one-settings-link]')).toBeNull();

    // 5. Other non-admission reasons (experiment_off, not_granted) do NOT render the no_usable_instance banner.
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: false, reason: 'experiment_off' },
    ];
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-unavailable]')).toBeNull();

    vi.restoreAllMocks();
  });

  it('shows permission-gated remediation and settings link in where-editor empty and zero-usable instance states (#10187)', async () => {
    let availableStatus = 200;
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/system-one/available-instances')) {
        return Promise.resolve(
          new Response(
            JSON.stringify(
              availableStatus === 200
                ? { instances: [] }
                : { error: { message: 'forbidden-raw-server-text' } }
            ),
            { status: availableStatus, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/system-one/instances')) {
        return Promise.resolve(
          new Response(JSON.stringify({ instances: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 404 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-empty-admin';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [{ dialect: 'system_one', expr: '{"spec":{"version":1,"questions":[]}}' }];
    document.body.appendChild(el);
    await el.updateComplete;

    // 1. Empty state ({total: 0, usable: 0}) with manage permission -> WHY + link + CLI.
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector(
          '[data-where-system-one-remediation="0"] [data-where-system-one-settings-link]'
        )
      ).toBeTruthy();
    });
    const emptyAdminRem = el.shadowRoot?.querySelector('[data-where-system-one-remediation="0"]');
    expect(emptyAdminRem?.textContent).toContain(SYSTEM_ONE_NO_USABLE_REASON_TEXT);
    expect(emptyAdminRem?.textContent).toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);
    const emptyLink = emptyAdminRem?.querySelector(
      'a[data-where-system-one-settings-link]'
    ) as HTMLAnchorElement;
    expect(emptyLink.getAttribute('href')).toBe(
      '/projects/proj-empty-admin/settings?tab=system-one-instances'
    );

    // 2. Zero-usable state ({total: 2, usable: 0}) with manage permission -> count hint + link + CLI.
    const picker = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="0"]'
    ) as ScionSystemOneInstancePicker;
    picker.dispatchEvent(
      new CustomEvent('instances-loaded', { detail: { total: 2, usable: 0 }, bubbles: true })
    );
    await el.updateComplete;
    expect(
      el.shadowRoot?.querySelector('[data-where-system-one-instances-hint="0"]')?.textContent
    ).toContain('0 of 2 enabled and allow-listed');
    const zeroUsableRem = el.shadowRoot?.querySelector('[data-where-system-one-remediation="0"]');
    expect(
      zeroUsableRem?.querySelector('a[data-where-system-one-settings-link]')?.getAttribute('href')
    ).toBe('/projects/proj-empty-admin/settings?tab=system-one-instances');
    expect(zeroUsableRem?.textContent).toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);

    // 3. When usable > 0, remediation disappears.
    picker.dispatchEvent(
      new CustomEvent('instances-loaded', { detail: { total: 2, usable: 1 }, bubbles: true })
    );
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-where-system-one-remediation="0"]')).toBeNull();

    // 4. Member (403) when DIAL reports no_usable_instance -> row remediation shows Ask a project admin, NO link, NO CLI, NO raw text.
    availableStatus = 403;
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: false, reason: 'no_usable_instance' },
    ];
    el.projectId = 'proj-empty-member';
    await el.updateComplete;
    await vi.waitFor(() => {
      const rem = el.shadowRoot?.querySelector('[data-where-system-one-remediation="0"]');
      expect(rem?.textContent).toContain(SYSTEM_ONE_ASK_ADMIN_HINT);
    });
    await new Promise((resolve) => setTimeout(resolve, 0));
    await el.updateComplete;
    const memberRem = el.shadowRoot?.querySelector('[data-where-system-one-remediation="0"]');
    expect(memberRem?.textContent).toContain(SYSTEM_ONE_ASK_ADMIN_HINT);
    expect(memberRem?.textContent).not.toContain(SYSTEM_ONE_ADD_INSTANCE_CLI);
    expect(memberRem?.textContent).not.toContain('forbidden-raw-server-text');
    expect(memberRem?.querySelector('a')).toBeNull();
    expect(memberRem?.querySelector('[data-where-system-one-settings-link]')).toBeNull();

    vi.restoreAllMocks();
  });

  it('never shows row remediation to a non-admin member when system_one is admitted with an allowlisted instance (#10187 R1)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/system-one/available-instances')) {
          return Promise.resolve(
            new Response('{}', { status: 403, headers: { 'Content-Type': 'application/json' } })
          );
        }
        if (url.includes('/system-one/instances')) {
          return Promise.resolve(
            new Response(JSON.stringify({ instances: ['prod-judge'] }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return Promise.resolve(new Response('{}', { status: 404 }));
      })
    );

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-member-admitted';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [{ dialect: 'system_one', expr: '{"spec":{"version":1,"questions":[]}}' }];
    document.body.appendChild(el);
    await el.updateComplete;

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-where-system-one-instances-hint="0"]')
      ).toBeTruthy();
    });
    await new Promise((resolve) => setTimeout(resolve, 0));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-where-system-one-remediation="0"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-where-system-one-unavailable]')).toBeNull();
    expect(el.shadowRoot?.textContent ?? '').not.toContain(SYSTEM_ONE_ASK_ADMIN_HINT);

    vi.restoreAllMocks();
  });

  it('does not probe available-instances lazily when system_one is admitted or disabled for other reasons (#10187 M4)', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response('{}', { status: 200 }));
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-lazy';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [{ dialect: 'cel', expr: 'true' }];
    document.body.appendChild(el);
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(fetchMock).not.toHaveBeenCalled();

    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: false, reason: 'experiment_off' },
    ];
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(fetchMock).not.toHaveBeenCalled();

    vi.restoreAllMocks();
  });

  it('passes closed unboundHint to the picker in pool REPLACING mode and leaves it unset on non-pool rows (#10372)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/system-one/available-instances')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                instances: [{ name: 'prod-s1', adapter: 'gemini', model: 'pro', enabled: true }],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.includes('/system-one/instances')) {
          return Promise.resolve(
            new Response(JSON.stringify({ instances: ['prod-s1'] }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return Promise.resolve(new Response('{}', { status: 404 }));
      })
    );

    const collectDeepText = (root: Element | ShadowRoot | null | undefined): string => {
      if (!root) return '';
      let text = root.textContent ?? '';
      for (const node of Array.from(root.querySelectorAll('*'))) {
        if (node.shadowRoot) {
          text += `\n${collectDeepText(node.shadowRoot)}`;
        }
      }
      return text;
    };

    const nonPoolRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"inputs":["event.type"],"spec":{"version":1,"questions":[]}}',
    });
    const poolRule: TriggerMatchRuleSpec = Object.freeze({
      dialect: 'system_one',
      expr: '{"inputs":["event.type"],"spec":{"version":1,"binding":{"pool":"fast-pool"},"questions":[]}}',
    });

    const el = document.createElement('scion-trigger-where-editor') as ScionTriggerWhereEditor;
    el.projectId = 'proj-10372';
    el.admittedDialects = [
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ];
    el.rules = [nonPoolRule, poolRule];
    document.body.appendChild(el);
    await el.updateComplete;

    // 1. Non-pool row (row 0): unboundHint is UNSET, default picker copy renders unchanged.
    const picker0 = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="0"]'
    ) as ScionSystemOneInstancePicker;
    expect(picker0).toBeTruthy();
    await vi.waitFor(() => {
      expect(picker0.shadowRoot?.querySelector('[data-instance-unbound-hint]')).toBeTruthy();
    });
    expect(picker0.unboundHint).toBeUndefined();
    const row0DeepText = collectDeepText(el.shadowRoot?.querySelector('[data-where-row="0"]'));
    expect(row0DeepText).toContain('Unbound — resolved at evaluation from project allowlist');
    expect(row0DeepText).toContain('Resolved at evaluation from the project allowlist.');
    expect(row0DeepText).not.toContain(SYSTEM_ONE_POOL_REPLACING_UNBOUND_HINT);

    // 2. Pool-bound row (row 1) starts COLLAPSED with no picker.
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="1"]')).toBeNull();

    // 3. Entering REPLACING mode sets the closed unboundHint and removes contradictory copy.
    (el.shadowRoot?.querySelector('[data-where-use-instance="1"]') as HTMLElement).click();
    await el.updateComplete;
    const picker1 = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="1"]'
    ) as ScionSystemOneInstancePicker;
    expect(picker1).toBeTruthy();
    await vi.waitFor(() => {
      expect(picker1.shadowRoot?.querySelector('[data-instance-unbound-hint]')).toBeTruthy();
    });
    expect(picker1.unboundHint).toBe(SYSTEM_ONE_POOL_REPLACING_UNBOUND_HINT);

    const row1DeepText = collectDeepText(el.shadowRoot?.querySelector('[data-where-row="1"]'));
    expect(row1DeepText).toContain(
      'Pool fast-pool remains bound until you pick an instance, or Keep pool'
    );
    expect(row1DeepText).toContain(SYSTEM_ONE_POOL_REPLACING_UNBOUND_HINT);
    expect(row1DeepText).not.toContain('Unbound — resolved at evaluation');
    expect(row1DeepText).not.toContain('Resolved at evaluation from the project allowlist');
    expect(row1DeepText).not.toContain('Unbound');
    expect(
      picker1.shadowRoot?.querySelector('[data-instance-option-unbound]')?.textContent?.trim()
    ).toBe(SYSTEM_ONE_POOL_REPLACING_UNBOUND_HINT);

    // 4. Readonly mode leaves non-pool picker unboundHint unset and hides pool picker.
    el.readonly = true;
    await el.updateComplete;
    await picker0.updateComplete;
    expect(picker0.unboundHint).toBeUndefined();
    expect(collectDeepText(el.shadowRoot?.querySelector('[data-where-row="0"]'))).toContain(
      'Unbound (resolved at evaluation from project allowlist)'
    );
    expect(el.shadowRoot?.querySelector('[data-where-system-one-picker="1"]')).toBeNull();

    // 5. Picking an instance then clearing it transitions row 1 to a normal unbound non-pool row
    //    with unboundHint unset (restoring default picker copy).
    el.readonly = false;
    await el.updateComplete;
    const picker1Again = el.shadowRoot?.querySelector(
      '[data-where-system-one-picker="1"]'
    ) as ScionSystemOneInstancePicker;
    expect(picker1Again).toBeTruthy();
    picker1Again.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: 'prod-s1' }, bubbles: true })
    );
    await el.updateComplete;
    await picker1Again.updateComplete;
    expect(picker1Again.unboundHint).toBeUndefined();

    picker1Again.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: undefined }, bubbles: true })
    );
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(
        picker1Again.shadowRoot?.querySelector('[data-instance-unbound-hint]')?.textContent
      ).toContain('Resolved at evaluation from the project allowlist.');
    });
    expect(picker1Again.unboundHint).toBeUndefined();
    expect(
      picker1Again.shadowRoot?.querySelector('[data-instance-option-unbound]')?.textContent
    ).toContain('Unbound — resolved at evaluation from project allowlist');

    vi.restoreAllMocks();
  });
});
