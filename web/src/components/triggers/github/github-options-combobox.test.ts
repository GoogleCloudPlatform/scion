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

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import type { ScionGithubOptionsCombobox } from './github-options-combobox.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function setGitHubTriggersFlag(on: boolean): void {
  setServerFlags({ 'hub.triggers': on, 'hub.github_triggers': on });
}

describe('scion-github-options-combobox (M5.2)', () => {
  beforeAll(async () => {
    await import('./github-options-combobox.js');
  }, 30_000);

  beforeEach(() => {
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    vi.restoreAllMocks();
    resetServerFlagStateForTests();
    document.body.innerHTML = '';
  });

  it('shows fetched options and emits value on selection', async () => {
    setGitHubTriggersFlag(true);
    const requestedUrls: string[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : (input as Request).url;
      requestedUrls.push(url);
      return Promise.resolve(
        jsonResponse({
          kind: 'commands_in_use',
          values: ['fix', 'plan', 'review'],
          truncated: false,
          fetched_at: '2026-11-29T12:00:00Z',
        })
      );
    });

    const el = document.createElement(
      'scion-github-options-combobox'
    ) as ScionGithubOptionsCombobox;
    el.projectId = 'proj-1';
    el.optionSource = 'github.commands_in_use';
    el.label = 'Command';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(requestedUrls).toEqual([
        '/api/v1/projects/proj-1/github/options?kind=commands_in_use',
      ]);
      expect(el.shadowRoot!.querySelector('sl-icon[name="chevron-down"]')).not.toBeNull();
    });

    const input = el.shadowRoot!.querySelector('[data-testid="combobox-input"]')!;
    input.dispatchEvent(new CustomEvent('sl-focus', { bubbles: true, composed: true }));
    await el.updateComplete;

    const options = Array.from(
      el.shadowRoot!.querySelectorAll<HTMLButtonElement>('[data-testid="combobox-option"]')
    );
    expect(options.map((b) => b.dataset['value'])).toEqual(['fix', 'plan', 'review']);

    let receivedValue = '';
    el.addEventListener('sl-input', (e: Event) => {
      receivedValue = (e.target as ScionGithubOptionsCombobox).value;
    });

    options[2].dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    await el.updateComplete;

    expect(el.value).toBe('review');
    expect(receivedValue).toBe('review');
    expect(el.shadowRoot!.querySelector('[data-testid="combobox-listbox"]')).toBeNull();
  });

  it('supports multi-value selection, free-text entry, and truncated hint for labels/branches', async () => {
    setGitHubTriggersFlag(true);
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        kind: 'labels',
        values: ['bug', 'agent:review'],
        truncated: true,
        fetched_at: '2026-11-29T12:00:00Z',
      })
    );

    const el = document.createElement(
      'scion-github-options-combobox'
    ) as ScionGithubOptionsCombobox;
    el.projectId = 'proj-2';
    el.optionSource = 'github.labels';
    el.multiple = true;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="combobox-truncated-hint"]')
      ).not.toBeNull();
    });

    const input = el.shadowRoot!.querySelector('[data-testid="combobox-input"]')!;
    input.dispatchEvent(new CustomEvent('sl-focus', { bubbles: true, composed: true }));
    await el.updateComplete;

    let latestValues: string[] = [];
    el.addEventListener('values-changed', (e: Event) => {
      latestValues = (e as CustomEvent<{ values: string[] }>).detail.values;
    });

    const opt = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-testid="combobox-option"][data-value="bug"]'
    )!;
    opt.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    await el.updateComplete;
    expect(latestValues).toEqual(['bug']);

    // Add a custom free-text label via Enter.
    (input as unknown as { value: string }).value = 'custom-label';
    input.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await el.updateComplete;
    expect(latestValues).toEqual(['bug', 'custom-label']);
  });

  it('falls back to free text when options API returns unavailable', async () => {
    setGitHubTriggersFlag(true);
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({
        kind: 'branches',
        values: [],
        error: 'unavailable',
      })
    );

    const el = document.createElement(
      'scion-github-options-combobox'
    ) as ScionGithubOptionsCombobox;
    el.projectId = 'proj-3';
    el.optionSource = 'github.branches';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="combobox-unavailable-hint"]')
      ).not.toBeNull();
    });

    const input = el.shadowRoot!.querySelector('[data-testid="combobox-input"]')!;
    input.dispatchEvent(new CustomEvent('sl-focus', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="combobox-listbox"]')).toBeNull();

    // Free text typing still works and emits sl-input.
    let typed = '';
    el.addEventListener('sl-input', (e: Event) => {
      typed = (e.target as ScionGithubOptionsCombobox).value;
    });
    (input as unknown as { value: string }).value = 'main';
    input.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    expect(typed).toBe('main');
  });

  it('makes no options request when hub.github_triggers flag is off', async () => {
    setGitHubTriggersFlag(false);
    const fetchSpy = vi.spyOn(globalThis, 'fetch');

    const el = document.createElement(
      'scion-github-options-combobox'
    ) as ScionGithubOptionsCombobox;
    el.projectId = 'proj-4';
    el.optionSource = 'github.labels';
    document.body.appendChild(el);

    await el.updateComplete;
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('commits typed multi-value draft on blur and via commitPendingDraft in both normal and unavailable modes (R2)', async () => {
    setGitHubTriggersFlag(true);
    let unavailable = false;
    vi.spyOn(globalThis, 'fetch').mockImplementation(() => {
      if (unavailable) {
        return Promise.resolve(
          jsonResponse({ kind: 'branches', values: [], error: 'unavailable' })
        );
      }
      return Promise.resolve(
        jsonResponse({ kind: 'branches', values: ['main', 'develop'], truncated: false })
      );
    });

    // Normal mode: typing without Enter then blurring commits the draft (including comma-separated)
    const normalEl = document.createElement(
      'scion-github-options-combobox'
    ) as ScionGithubOptionsCombobox;
    normalEl.projectId = 'proj-r2-normal';
    normalEl.optionSource = 'github.branches';
    normalEl.multiple = true;
    document.body.appendChild(normalEl);
    await vi.waitFor(() => {
      expect(normalEl.shadowRoot!.querySelector('sl-icon[name="chevron-down"]')).not.toBeNull();
    });

    let normalValues: string[] = [];
    normalEl.addEventListener('values-changed', (e: Event) => {
      normalValues = (e as CustomEvent<{ values: string[] }>).detail.values;
    });
    const normalInput = normalEl.shadowRoot!.querySelector('[data-testid="combobox-input"]')!;
    (normalInput as unknown as { value: string }).value = 'release, staging';
    normalInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    normalInput.dispatchEvent(new CustomEvent('sl-blur', { bubbles: true, composed: true }));
    await normalEl.updateComplete;
    expect(normalValues).toEqual(['release', 'staging']);
    expect(normalEl.value).toBe('');

    // Unavailable mode: typing without Enter then calling commitPendingDraft commits the draft
    unavailable = true;
    const unavailEl = document.createElement(
      'scion-github-options-combobox'
    ) as ScionGithubOptionsCombobox;
    unavailEl.projectId = 'proj-r2-unavail';
    unavailEl.optionSource = 'github.branches';
    unavailEl.multiple = true;
    document.body.appendChild(unavailEl);
    await vi.waitFor(() => {
      expect(
        unavailEl.shadowRoot!.querySelector('[data-testid="combobox-unavailable-hint"]')
      ).not.toBeNull();
    });

    let unavailValues: string[] = [];
    unavailEl.addEventListener('values-changed', (e: Event) => {
      unavailValues = (e as CustomEvent<{ values: string[] }>).detail.values;
    });
    const unavailInput = unavailEl.shadowRoot!.querySelector('[data-testid="combobox-input"]')!;
    (unavailInput as unknown as { value: string }).value = 'release';
    unavailInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    expect(unavailEl.commitPendingDraft()).toBe(true);
    await unavailEl.updateComplete;
    expect(unavailValues).toEqual(['release']);
    expect(unavailEl.value).toBe('');
  });
});
