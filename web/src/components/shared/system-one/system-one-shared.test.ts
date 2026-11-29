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
 * Component and unit tests for J16-1 shared System One components:
 * - `<scion-system-one-spec-editor>`
 * - `<scion-system-one-instance-picker>`
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import {
  DEFAULT_MAX_SPEC_BYTES,
  checkSpecJson,
  classifyProjectInstances,
  type InstancesLoadedDetail,
  type ScionSystemOneInstancePicker,
  type ScionSystemOneSpecEditor,
} from './index.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-system-one-spec-editor', () => {
  let fetchSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    fetchSpy = vi.spyOn(globalThis, 'fetch');
  });

  afterEach(() => {
    fetchSpy.mockRestore();
    document.body.innerHTML = '';
  });

  it('validates JSON object shape and UTF-8 byte cap cleanly in checkSpecJson', () => {
    expect(checkSpecJson('')).toEqual({ kind: 'empty', bytes: 0 });
    expect(checkSpecJson('   ')).toEqual({ kind: 'empty', bytes: 0 });

    const valid = checkSpecJson('{"dialect":"system_one","spec":{"version":1}}');
    expect(valid.kind).toBe('ok');
    expect(valid.bytes).toBeGreaterThan(0);

    expect(checkSpecJson('{bad json').kind).toBe('parse_error');
    expect(checkSpecJson('["not","an","object"]').kind).toBe('not_object');
    expect(checkSpecJson('null').kind).toBe('not_object');
    expect(checkSpecJson('42').kind).toBe('not_object');

    const oversized = `{"a":"${'x'.repeat(64)}"}`;
    const sizeRes = checkSpecJson(oversized, 32);
    expect(sizeRes.kind).toBe('too_large');
    if (sizeRes.kind === 'too_large') {
      expect(sizeRes.maxBytes).toBe(32);
      expect(sizeRes.bytes).toBeGreaterThan(32);
    }
    expect(DEFAULT_MAX_SPEC_BYTES).toBe(16 * 1024);
  });

  it('renders value, emits bubbling/composed value-changed, enforces readonly, and makes zero network calls', async () => {
    const el = document.createElement('scion-system-one-spec-editor') as ScionSystemOneSpecEditor;
    el.value = '{"spec":{"version":1}}';
    document.body.appendChild(el);
    await el.updateComplete;

    const ta = el.shadowRoot!.querySelector('[data-spec-textarea]') as HTMLTextAreaElement;
    expect(ta.value).toBe('{"spec":{"version":1}}');
    expect(el.shadowRoot!.querySelector('[data-spec-parse-status="ok"]')).not.toBeNull();

    const received: Array<{ value: string; bubbles: boolean; composed: boolean }> = [];
    document.body.addEventListener('value-changed', (ev) => {
      const ce = ev as CustomEvent<{ value: string }>;
      received.push({ value: ce.detail.value, bubbles: ce.bubbles, composed: ce.composed });
    });

    ta.value = '{"spec":{"version":2}}';
    ta.dispatchEvent(new Event('input'));
    await el.updateComplete;

    expect(received).toHaveLength(1);
    expect(received[0]).toEqual({
      value: '{"spec":{"version":2}}',
      bubbles: true,
      composed: true,
    });

    // Readonly disables edits and does not emit value-changed
    el.readonly = true;
    await el.updateComplete;
    expect(ta.hasAttribute('readonly')).toBe(true);
    ta.value = '{"spec":{"version":3}}';
    ta.dispatchEvent(new Event('input'));
    await el.updateComplete;
    expect(received).toHaveLength(1);

    // Zero network calls across mount, edit, and readonly updates
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('renders client parse feedback and host-mapped server .errors by path, line, and column with zero network calls', async () => {
    const el = document.createElement('scion-system-one-spec-editor') as ScionSystemOneSpecEditor;
    el.value = '{broken';
    document.body.appendChild(el);
    await el.updateComplete;

    const clientErr = el.shadowRoot!.querySelector('[data-spec-client-error]');
    expect(clientErr).not.toBeNull();
    expect(clientErr!.getAttribute('data-spec-parse-status')).toBe('parse_error');

    // Non-object JSON
    el.value = '[]';
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-spec-parse-status="not_object"]')).not.toBeNull();

    // Policy-style server error with path + line + column
    el.value = '{"spec":{"version":1}}';
    el.errors = {
      path: 'spec.binding.instance',
      line: 1,
      column: 18,
      message: 'instance is not allowlisted for this project',
    };
    await el.updateComplete;

    const serverErr = el.shadowRoot!.querySelector('[data-spec-server-error]')!;
    expect(serverErr).not.toBeNull();
    expect(serverErr.querySelector('[data-spec-error-path]')?.textContent).toBe(
      'spec.binding.instance'
    );
    expect(serverErr.querySelector('[data-spec-error-pos]')?.textContent).toBe('1:18');
    expect(serverErr.querySelector('[data-spec-error-message]')?.textContent).toBe(
      'instance is not allowlisted for this project'
    );

    // Trigger-style server error with line/column only (no path)
    el.errors = { line: 3, column: 4, message: 'unknown question primitive' };
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-spec-error-path]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-spec-error-pos]')?.textContent).toBe('3:4');
    expect(el.shadowRoot!.querySelector('[data-spec-error-message]')?.textContent).toBe(
      'unknown question primitive'
    );

    expect(fetchSpy).not.toHaveBeenCalled();
  });
});

describe('scion-system-one-instance-picker', () => {
  let fetchSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    fetchSpy = vi.spyOn(globalThis, 'fetch');
  });

  afterEach(() => {
    fetchSpy.mockRestore();
    document.body.innerHTML = '';
  });

  it('classifies discovered, enabled, allowlisted, and usable states accurately', () => {
    const classified = classifyProjectInstances(
      [
        { name: 'usable-inst', adapter: 'gemini', model: 'flash', enabled: true },
        { name: 'disabled-allow', adapter: 'gemini', enabled: false },
        { name: 'enabled-unlisted', adapter: 'jevwire', enabled: true },
      ],
      ['usable-inst', 'disabled-allow', 'allowlist-only']
    );

    const byName = Object.fromEntries(classified.map((c) => [c.name, c]));
    expect(byName['usable-inst']).toMatchObject({
      discovered: true,
      enabled: true,
      allowlisted: true,
      usable: true,
    });
    expect(byName['disabled-allow']).toMatchObject({
      discovered: true,
      enabled: false,
      allowlisted: true,
      usable: false,
    });
    expect(byName['enabled-unlisted']).toMatchObject({
      discovered: true,
      enabled: true,
      allowlisted: false,
      usable: false,
    });
    expect(byName['allowlist-only']).toMatchObject({
      discovered: false,
      enabled: undefined,
      allowlisted: true,
      usable: false,
    });
  });

  it('calls ONLY the two project System One endpoints, distinguishes states, emits instances-loaded and value-changed', async () => {
    const requestedUrls: string[] = [];
    fetchSpy.mockImplementation((input) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      requestedUrls.push(url);
      if (url.endsWith('/system-one/available-instances')) {
        return Promise.resolve(
          jsonResponse({
            projectId: 'proj-1',
            instances: [
              { name: 'gemini-main', adapter: 'gemini', model: '2.5-flash', enabled: true },
              { name: 'gemini-off', adapter: 'gemini', enabled: false },
              { name: 'other-enabled', adapter: 'jevwire', enabled: true },
            ],
          })
        );
      }
      if (url.endsWith('/system-one/instances')) {
        return Promise.resolve(
          jsonResponse({
            projectId: 'proj-1',
            instances: ['gemini-main', 'gemini-off'],
          })
        );
      }
      return Promise.resolve(jsonResponse({ error: 'unexpected route' }, 500));
    });

    const el = document.createElement(
      'scion-system-one-instance-picker'
    ) as ScionSystemOneInstancePicker;
    el.projectId = 'proj-1';

    let loadedDetail: InstancesLoadedDetail | null = null;
    el.addEventListener('instances-loaded', (ev) => {
      loadedDetail = (ev as CustomEvent<InstancesLoadedDetail>).detail;
    });
    const valueChanges: Array<string | undefined> = [];
    el.addEventListener('value-changed', (ev) => {
      valueChanges.push((ev as CustomEvent<{ value: string | undefined }>).detail.value);
    });

    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(loadedDetail).not.toBeNull();
    });
    await el.updateComplete;

    // Calls ONLY the two authorized project endpoints (no admin, no provider/test/probe)
    expect(requestedUrls.sort()).toEqual([
      '/api/v1/projects/proj-1/system-one/available-instances',
      '/api/v1/projects/proj-1/system-one/instances',
    ]);
    expect(loadedDetail).toEqual({ total: 3, usable: 1 });

    const usableOpt = el.shadowRoot!.querySelector('[data-instance-option="gemini-main"]')!;
    expect(usableOpt.getAttribute('data-usable')).toBe('true');
    expect(usableOpt.getAttribute('data-allowlisted')).toBe('true');
    expect(usableOpt.getAttribute('data-enabled')).toBe('true');

    const disabledOpt = el.shadowRoot!.querySelector('[data-instance-option="gemini-off"]')!;
    expect(disabledOpt.getAttribute('data-usable')).toBe('false');
    expect(disabledOpt.getAttribute('data-enabled')).toBe('false');
    expect(disabledOpt.getAttribute('data-allowlisted')).toBe('true');

    const unlistedOpt = el.shadowRoot!.querySelector('[data-instance-option="other-enabled"]')!;
    expect(unlistedOpt.getAttribute('data-usable')).toBe('false');
    expect(unlistedOpt.getAttribute('data-allowlisted')).toBe('false');

    // Selection emits value-changed; clearing emits undefined
    const select = el.shadowRoot!.querySelector('[data-instance-select]') as HTMLSelectElement;
    select.value = 'gemini-main';
    select.dispatchEvent(new Event('sl-change'));
    select.value = '';
    select.dispatchEvent(new Event('sl-change'));
    expect(valueChanges).toEqual(['gemini-main', undefined]);
  });

  it('handles 403 and 404 with neutral hint, emits {total:0, usable:0}, and preserves an inaccessible current value', async () => {
    for (const status of [403, 404]) {
      fetchSpy.mockImplementation(() =>
        Promise.resolve(jsonResponse({ error: 'not available' }, status))
      );

      const el = document.createElement(
        'scion-system-one-instance-picker'
      ) as ScionSystemOneInstancePicker;
      el.projectId = 'proj-1';
      el.value = 'hidden-prod-instance';

      let loadedDetail: InstancesLoadedDetail | null = null;
      el.addEventListener('instances-loaded', (ev) => {
        loadedDetail = (ev as CustomEvent<InstancesLoadedDetail>).detail;
      });

      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(loadedDetail).not.toBeNull();
      });
      await el.updateComplete;

      expect(loadedDetail).toEqual({ total: 0, usable: 0 });
      const hint = el.shadowRoot!.querySelector('[data-instance-hint]');
      expect(hint?.textContent).toContain('No usable instance / not authorized to view instances');

      // Inaccessible current value is preserved as an explicit option, never dropped
      const preserved = el.shadowRoot!.querySelector('[data-instance-option-preserved]');
      expect(preserved).not.toBeNull();
      expect(preserved!.getAttribute('value')).toBe('hidden-prod-instance');
      expect(preserved!.textContent).toContain('current (not visible to you)');
      expect(el.value).toBe('hidden-prod-instance');

      // Readonly mode also preserves inaccessible current value
      el.readonly = true;
      await el.updateComplete;
      expect(el.shadowRoot!.querySelector('[data-instance-current-value]')?.textContent).toBe(
        'hidden-prod-instance'
      );
      expect(el.shadowRoot!.querySelector('[data-instance-not-visible]')?.textContent).toContain(
        'current (not visible to you)'
      );

      document.body.innerHTML = '';
      fetchSpy.mockReset();
    }
  });

  it('handles empty instance lists cleanly with neutral hint and preserves custom current value', async () => {
    fetchSpy.mockImplementation((input) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      if (url.endsWith('/system-one/available-instances')) {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
      }
      return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
    });

    const el = document.createElement(
      'scion-system-one-instance-picker'
    ) as ScionSystemOneInstancePicker;
    el.projectId = 'proj-1';
    el.value = 'custom-ref';

    let loadedDetail: InstancesLoadedDetail | null = null;
    el.addEventListener('instances-loaded', (ev) => {
      loadedDetail = (ev as CustomEvent<InstancesLoadedDetail>).detail;
    });

    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(loadedDetail).not.toBeNull();
    });
    await el.updateComplete;

    expect(loadedDetail).toEqual({ total: 0, usable: 0 });
    expect(el.shadowRoot!.querySelector('[data-instance-hint]')?.textContent).toContain(
      'No usable instance configured for this project'
    );
    expect(
      el.shadowRoot!.querySelector('[data-instance-option-preserved]')?.getAttribute('value')
    ).toBe('custom-ref');
  });
});
