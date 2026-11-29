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
 * Tests for `<scion-github-unmatched-settings>` (M5.3b):
 * - Flag off -> renders nothing and makes zero requests
 * - Editable with server capability signal (`_capabilities.actions` includes `"configure"`):
 *   toggling + editing text saves via PUT /api/v1/projects/{id}/trigger-sources/github
 * - Read-only without `"configure"` capability: toggle and textarea disabled, Save hidden
 * - HTTP 403 on PUT locks controls to read-only (server-driven fallback)
 * - Public project naming copy (carry #22) is visible
 * - Byte limit (> 1024 UTF-8 bytes) disables Save
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';

import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import type { ProjectGitHubTriggerSettings } from './source-settings-types.js';
import type { ScionGithubUnmatchedSettings } from './github-unmatched-settings.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeSettings(
  overrides?: Partial<ProjectGitHubTriggerSettings>
): ProjectGitHubTriggerSettings {
  return {
    unmatched_command_reply: false,
    unmatched_command_text: '',
    readiness: { ready: true },
    routing: {
      primary_project: { id: 'proj-gh-1', name: 'api' },
      is_primary: true,
      other_projects: [],
      status: 'ok',
    },
    _capabilities: { actions: ['configure'] },
    ...overrides,
  };
}

describe('ScionGithubUnmatchedSettings (M5.3b)', () => {
  beforeAll(async () => {
    await import('./github-unmatched-settings.js');
  });

  beforeEach(() => {
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders nothing and makes zero requests when hub.github_triggers is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement(
      'scion-github-unmatched-settings'
    ) as ScionGithubUnmatchedSettings;
    el.projectId = 'proj-gh-1';
    el.appSlug = 'scion-bot';
    el.settings = makeSettings();
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="github-unmatched-settings"]')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('saves unmatched-reply toggle and custom text when server grants configure capability', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    let capturedBody: Record<string, unknown> | null = null;
    const fetchMock = vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
      const rawBody = typeof init?.body === 'string' ? init.body : '{}';
      capturedBody = JSON.parse(rawBody) as Record<string, unknown>;
      return Promise.resolve(
        jsonResponse(
          makeSettings({
            unmatched_command_reply: true,
            unmatched_command_text: 'See docs for supported commands.',
          })
        )
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement(
      'scion-github-unmatched-settings'
    ) as ScionGithubUnmatchedSettings;
    el.projectId = 'proj-gh-1';
    el.appSlug = 'scion-bot';
    el.settings = makeSettings();
    document.body.appendChild(el);
    await el.updateComplete;

    // Public naming copy (carry #22) is shown
    expect(
      el.shadowRoot!.querySelector('[data-testid="unmatched-public-project-note"]')?.textContent
    ).toContain('names this project publicly');

    const saveBtn = el.shadowRoot!.querySelector(
      '[data-testid="save-unmatched-settings-btn"]'
    ) as HTMLElement;
    expect(saveBtn).not.toBeNull();
    expect(saveBtn.hasAttribute('disabled')).toBe(true);

    // Toggle on and enter custom text
    const toggle = el.shadowRoot!.querySelector(
      '[data-testid="unmatched-reply-toggle"]'
    ) as HTMLInputElement;
    toggle.checked = true;
    toggle.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));

    const textarea = el.shadowRoot!.querySelector(
      '[data-testid="unmatched-reply-text"]'
    ) as HTMLTextAreaElement;
    textarea.value = 'See docs for supported commands.';
    textarea.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await el.updateComplete;

    expect(saveBtn.hasAttribute('disabled')).toBe(false);

    const changedEvents: ProjectGitHubTriggerSettings[] = [];
    el.addEventListener('github-trigger-settings-changed', (e) => {
      changedEvents.push(
        (e as CustomEvent<{ settings: ProjectGitHubTriggerSettings }>).detail.settings
      );
    });

    saveBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="unmatched-saved-notice"]')).not.toBeNull();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0][0])).toContain(
      '/api/v1/projects/proj-gh-1/trigger-sources/github'
    );
    expect((fetchMock.mock.calls[0][1] as RequestInit).method).toBe('PUT');
    expect(capturedBody).toEqual({
      unmatched_command_reply: true,
      unmatched_command_text: 'See docs for supported commands.',
    });
    expect(changedEvents).toHaveLength(1);
    expect(changedEvents[0].unmatched_command_reply).toBe(true);
  });

  it('renders read-only when server omits configure from _capabilities.actions', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement(
      'scion-github-unmatched-settings'
    ) as ScionGithubUnmatchedSettings;
    el.projectId = 'proj-gh-1';
    el.appSlug = 'scion-bot';
    el.settings = makeSettings({
      unmatched_command_reply: true,
      unmatched_command_text: 'Existing note',
      _capabilities: { actions: [] },
    });
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="unmatched-readonly-badge"]')).not.toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="unmatched-readonly-notice"]')
    ).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="save-unmatched-settings-btn"]')).toBeNull();

    const toggle = el.shadowRoot!.querySelector('[data-testid="unmatched-reply-toggle"]')!;
    const textarea = el.shadowRoot!.querySelector('[data-testid="unmatched-reply-text"]')!;
    expect(toggle.hasAttribute('disabled')).toBe(true);
    expect(textarea.hasAttribute('disabled')).toBe(true);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('locks controls to read-only if server returns 403 on PUT', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(jsonResponse({ error: { message: 'forbidden' } }, 403))
    );

    const el = document.createElement(
      'scion-github-unmatched-settings'
    ) as ScionGithubUnmatchedSettings;
    el.projectId = 'proj-gh-1';
    el.settings = makeSettings({ _capabilities: undefined });
    document.body.appendChild(el);
    await el.updateComplete;

    const toggle = el.shadowRoot!.querySelector(
      '[data-testid="unmatched-reply-toggle"]'
    ) as HTMLInputElement;
    toggle.checked = true;
    toggle.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await el.updateComplete;

    const saveBtn = el.shadowRoot!.querySelector(
      '[data-testid="save-unmatched-settings-btn"]'
    ) as HTMLElement;
    saveBtn.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="unmatched-save-error"]')).not.toBeNull();
    });
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="unmatched-readonly-badge"]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="save-unmatched-settings-btn"]')).toBeNull();
    expect(toggle.hasAttribute('disabled')).toBe(true);
  });

  it('disables Save when custom text exceeds 1024 UTF-8 bytes (ASCII and multibyte)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const el = document.createElement(
      'scion-github-unmatched-settings'
    ) as ScionGithubUnmatchedSettings;
    el.projectId = 'proj-gh-1';
    el.settings = makeSettings();
    document.body.appendChild(el);
    await el.updateComplete;

    const textarea = el.shadowRoot!.querySelector(
      '[data-testid="unmatched-reply-text"]'
    ) as HTMLTextAreaElement;
    const saveBtn = el.shadowRoot!.querySelector(
      '[data-testid="save-unmatched-settings-btn"]'
    ) as HTMLElement;
    const counter = (): Element | null =>
      el.shadowRoot!.querySelector('[data-testid="unmatched-byte-counter"]');

    // ASCII: 1025 bytes > 1024
    textarea.value = 'a'.repeat(1025);
    textarea.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await el.updateComplete;

    expect(saveBtn.hasAttribute('disabled')).toBe(true);
    expect(counter()?.classList.contains('over-limit')).toBe(true);

    // Multibyte UTF-8: 342 × '€' is 342 characters but 1026 bytes (> 1024)
    textarea.value = '€'.repeat(342);
    textarea.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await el.updateComplete;

    expect(saveBtn.hasAttribute('disabled')).toBe(true);
    expect(counter()?.classList.contains('over-limit')).toBe(true);
    expect(counter()?.textContent).toContain('1026 / 1024 bytes');
  });
});
