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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { VoiceMemoryEntry } from '../../client/voice-memory-api.js';
import { stateManager } from '../../client/state.js';
import './profile-voice-memory.js';
import type { ScionProfileVoiceMemory } from './profile-voice-memory.js';

function makeEntry(overrides: Partial<VoiceMemoryEntry> = {}): VoiceMemoryEntry {
  return {
    id: 'e-1',
    scope: 'global',
    scope_label: 'Global',
    kind: 'alias',
    key: 'release team',
    value: 'Atlas',
    display_text: 'By release team I mean Atlas',
    ref_kind: 'none',
    source_kind: 'voice_confirmed',
    pinned: true,
    revision: 1,
    access_status: 'active',
    created_at: '2026-12-22T12:00:00Z',
    updated_at: '2026-12-22T12:00:00Z',
    ...overrides,
  };
}

function jsonResp(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function normText(node: Element | ShadowRoot | null | undefined): string {
  return (node?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

async function mountComponent(focusedEntryId = ''): Promise<ScionProfileVoiceMemory> {
  const el = document.createElement('scion-profile-voice-memory') as ScionProfileVoiceMemory;
  if (focusedEntryId) {
    el.focusedEntryId = focusedEntryId;
  }
  document.body.appendChild(el);
  await el.updateComplete;
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('[data-memory-state]')).not.toBeNull();
  });
  await el.updateComplete;
  return el;
}

describe('ScionProfileVoiceMemory', () => {
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it('renders Failed load state with role="alert" and Retry, never empty-state copy', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResp(
        { error: { code: 'memory_unavailable', message: "Couldn't load saved memory right now." } },
        503
      )
    );

    const el = await mountComponent();
    const errEl = el.shadowRoot?.querySelector('[data-memory-state="error"]');
    expect(errEl?.getAttribute('role')).toBe('alert');
    expect(errEl?.textContent).toContain("Couldn't load saved memory right now.");
    expect(el.shadowRoot?.querySelector('[data-memory-state="empty"]')).toBeNull();
    expect(el.shadowRoot?.textContent).not.toContain('No saved memories yet');

    // Retry succeeds into empty state
    fetchMock.mockResolvedValueOnce(
      jsonResp({ memory_version: 1, paused: false, limit: 20, startup_limit: 5, entries: [] })
    );
    (el.shadowRoot?.querySelector('[data-memory-retry]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-memory-state="empty"]')).not.toBeNull();
    });
    expect(normText(el.shadowRoot)).toContain(
      'No saved memories yet. Ask Voice Mode to remember an alias or preference, or add one here.'
    );
  });

  it('renders Paused state distinctly with exact banner, native aria-pressed toggle, and Resume button', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 4,
        paused: true,
        limit: 20,
        startup_limit: 5,
        entries: [makeEntry()],
      })
    );

    const el = await mountComponent();
    const toggle = el.shadowRoot?.querySelector('[data-pause-toggle]') as HTMLButtonElement;
    expect(toggle.tagName).toBe('BUTTON');
    expect(toggle.getAttribute('aria-pressed')).toBe('true');

    const banner = el.shadowRoot?.querySelector('[data-memory-state="paused"]');
    expect(normText(banner)).toContain(
      'Memory is paused. Voice Mode will not load or save personal memories until you resume. Your 1 saved entries are kept.'
    );

    fetchMock.mockResolvedValueOnce(jsonResp({ paused: false, memory_version: 5 }));
    (el.shadowRoot?.querySelector('[data-resume-memory]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(toggle.getAttribute('aria-pressed')).toBe('false');
    });
  });

  it('renders active list with Scope, Source, Pinned, and Unavailable project badge', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 2,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [
          makeEntry(),
          makeEntry({
            id: 'e-2',
            scope: 'project',
            project_id: 'p-1',
            project_label: 'Unavailable project',
            scope_label: 'Unavailable project',
            source_kind: 'web_manual',
            pinned: false,
            access_status: 'inaccessible',
          }),
        ],
      })
    );

    const el = await mountComponent();
    const text = el.shadowRoot?.textContent ?? '';
    expect(text).toContain('release team → Atlas');
    expect(text).toContain('Scope: Global');
    expect(text).toContain('Source: Saved from Voice');
    expect(text).toContain('Pinned');
    expect(text).toContain('Expires: Never');
    expect(text).toContain('Scope: Unavailable project');
    expect(text).toContain('Source: Added in Profile');
    expect(text).toContain('Access unavailable — not used in Voice Mode');
  });

  it('shows exact deletion-limit confirmation copy for Forget and Clear all', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 2,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [makeEntry()],
      })
    );

    const el = await mountComponent();

    // Forget dialog
    (el.shadowRoot?.querySelector('[data-forget-entry="e-1"]') as HTMLButtonElement).click();
    await el.updateComplete;
    const forgetDialog = el.shadowRoot?.querySelector('[data-forget-dialog]');
    expect(forgetDialog?.getAttribute('label')).toBe('Forget this memory?');
    expect(normText(forgetDialog)).toContain(
      'Voice Mode will stop using “release team → Atlas” immediately across all devices. Forgetting a memory does not delete the original conversation message or retroactively erase data already sent to a voice provider.'
    );
    (el.shadowRoot?.querySelector('[data-forget-cancel]') as HTMLButtonElement).click();
    await el.updateComplete;

    // Clear all dialog
    (el.shadowRoot?.querySelector('[data-clear-all]') as HTMLButtonElement).click();
    await el.updateComplete;
    const clearDialog = el.shadowRoot?.querySelector('[data-clear-dialog]');
    expect(clearDialog?.getAttribute('label')).toBe('Clear all saved memory?');
    expect(normText(clearDialog)).toContain(
      'This permanently removes all 1 saved memories from Voice Mode across all devices. Clearing memory does not delete original conversation messages or retroactively erase data already sent to a voice provider.'
    );
  });

  it('handles 409 version_conflict by preserving draft and showing both Latest saved and Your draft with Reload/Overwrite', async () => {
    const entry = makeEntry({ id: 'e-1', revision: 1, display_text: 'Original text' });
    fetchMock.mockResolvedValueOnce(
      jsonResp({ memory_version: 2, paused: false, limit: 20, startup_limit: 5, entries: [entry] })
    );

    const el = await mountComponent();

    // Open edit dialog (also triggers /api/v1/projects)
    fetchMock.mockResolvedValueOnce(jsonResp({ projects: [] }));
    (el.shadowRoot?.querySelector('[data-edit-entry="e-1"]') as HTMLButtonElement).click();
    await el.updateComplete;

    // Modify draft display_text
    const displayInput = el.shadowRoot?.querySelector('#vm-display') as HTMLInputElement;
    displayInput.value = 'My edited draft';
    displayInput.dispatchEvent(new Event('input'));
    await el.updateComplete;

    // Server returns 409 version_conflict
    const serverEntry = makeEntry({
      id: 'e-1',
      revision: 2,
      display_text: 'Server updated text',
    });
    fetchMock.mockResolvedValueOnce(
      jsonResp(
        {
          error: { code: 'version_conflict', message: 'Updated elsewhere' },
          current_entry: serverEntry,
        },
        409
      )
    );

    (el.shadowRoot?.querySelector('[data-editor-save]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-conflict-panel]')).not.toBeNull();
    });

    const latest = normText(el.shadowRoot?.querySelector('[data-conflict-latest]'));
    const draft = normText(el.shadowRoot?.querySelector('[data-conflict-draft]'));
    expect(latest).toContain('Server updated text');
    expect(latest).toContain('Scope: Global');
    expect(draft).toContain('My edited draft');
    expect(draft).toContain('Scope: Global');

    // Overwrite re-submits PATCH with expected_revision: 2
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        entry: makeEntry({ id: 'e-1', revision: 3, display_text: 'My edited draft' }),
        memory_version: 5,
      })
    );
    (el.shadowRoot?.querySelector('[data-conflict-overwrite]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-memory-editor-dialog]')?.hasAttribute('open')
      ).toBe(false);
    });

    const patchCall = fetchMock.mock.calls.find(
      (c) =>
        c[0] === '/api/v1/voice/memory/e-1' &&
        (c[1] as RequestInit)?.method === 'PATCH' &&
        (JSON.parse((c[1] as RequestInit).body as string) as { expected_revision?: number })
          .expected_revision === 2
    );
    expect(patchCall).toBeDefined();
  });

  it('clears stale content and offers NO overwrite on mid-edit 404 not_found', async () => {
    const entry = makeEntry({ id: 'e-1', revision: 1 });
    fetchMock.mockResolvedValueOnce(
      jsonResp({ memory_version: 2, paused: false, limit: 20, startup_limit: 5, entries: [entry] })
    );

    const el = await mountComponent();
    fetchMock.mockResolvedValueOnce(jsonResp({ projects: [] }));
    (el.shadowRoot?.querySelector('[data-edit-entry="e-1"]') as HTMLButtonElement).click();
    await el.updateComplete;

    fetchMock.mockResolvedValueOnce(
      jsonResp(
        { error: { code: 'not_found', message: 'This memory is no longer available.' } },
        404
      )
    );
    (el.shadowRoot?.querySelector('[data-editor-save]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-editor-unavailable]')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-editor-unavailable]')?.textContent).toContain(
      'This memory is no longer available.'
    );
    expect(el.shadowRoot?.querySelector('[data-conflict-overwrite]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-editor-save]')).toBeNull();
  });

  it('handles 20-entry limit replacement dialog without pre-selecting pinned entries', async () => {
    const pinnedEntry = makeEntry({ id: 'e-pinned', revision: 3, pinned: true });
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 10,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [pinnedEntry],
      })
    );

    const el = await mountComponent();
    fetchMock.mockResolvedValueOnce(jsonResp({ projects: [] }));
    (el.shadowRoot?.querySelector('[data-add-memory]') as HTMLButtonElement).click();
    await el.updateComplete;

    const keyInput = el.shadowRoot?.querySelector('#vm-key') as HTMLInputElement;
    const valInput = el.shadowRoot?.querySelector('#vm-value') as HTMLInputElement;
    keyInput.value = 'new key';
    keyInput.dispatchEvent(new Event('input'));
    valInput.value = 'new val';
    valInput.dispatchEvent(new Event('input'));
    await el.updateComplete;

    fetchMock.mockResolvedValueOnce(
      jsonResp(
        {
          error: { code: 'memory_limit_reached', message: 'Limit reached' },
          limit: 20,
          entries: [pinnedEntry],
        },
        409
      )
    );
    (el.shadowRoot?.querySelector('[data-editor-save]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-replace-dialog]')?.hasAttribute('open')).toBe(
        true
      );
    });

    const radios = el.shadowRoot?.querySelectorAll<HTMLInputElement>(
      'input[name="replace-memory-entry"]'
    );
    expect(radios?.length).toBe(1);
    expect(radios?.[0].checked).toBe(false);
    const confirmBtn = el.shadowRoot?.querySelector('[data-replace-confirm]') as HTMLButtonElement;
    expect(confirmBtn.disabled).toBe(true);

    // Select and submit replacement
    radios![0].checked = true;
    radios![0].dispatchEvent(new Event('change'));
    await el.updateComplete;
    expect(confirmBtn.disabled).toBe(false);

    fetchMock.mockResolvedValueOnce(
      jsonResp(
        { entry: makeEntry({ id: 'e-new', key: 'new key', value: 'new val' }), memory_version: 11 },
        201
      )
    );
    confirmBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-replace-dialog]')?.hasAttribute('open')).toBe(
        false
      );
    });

    const replaceCall = fetchMock.mock.calls.find(
      (c) =>
        c[0] === '/api/v1/voice/memory' &&
        (c[1] as RequestInit)?.method === 'POST' &&
        (JSON.parse((c[1] as RequestInit).body as string) as { replace_entry_id?: string })
          .replace_entry_id === 'e-pinned'
    );
    expect(replaceCall).toBeDefined();
    expect(
      (JSON.parse((replaceCall![1] as RequestInit).body as string) as { replace_revision?: number })
        .replace_revision
    ).toBe(3);
  });

  it('shows "This memory is no longer available." for a missing deep-linked entry', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 2,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [makeEntry()],
      })
    );

    const el = await mountComponent('missing-entry-id');
    const missingBanner = el.shadowRoot?.querySelector('[data-deep-link-missing]');
    expect(missingBanner?.getAttribute('role')).toBe('alert');
    expect(missingBanner?.textContent).toContain('This memory is no longer available.');
  });

  it('subscribes to SSE voice-memory-updated and discards stale responses with lower memory_version', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 5,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [makeEntry({ id: 'e-fresh', key: 'fresh', value: 'value' })],
      })
    );

    const el = await mountComponent();
    expect(el.shadowRoot?.textContent).toContain('fresh → value');

    // Trigger SSE update returning a stale version (4 < 5): must be discarded!
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 4,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [makeEntry({ id: 'e-stale', key: 'stale', value: 'old' })],
      })
    );
    stateManager.dispatchEvent(
      new CustomEvent('voice-memory-updated', { detail: { memory_version: 6, reason: 'updated' } })
    );

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(2);
    });
    await el.updateComplete;
    expect(el.shadowRoot?.textContent).toContain('fresh → value');
    expect(el.shadowRoot?.textContent).not.toContain('stale → old');
  });

  it('rejects empty custom expiry date with validation error and zero POST writes', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResp({
        memory_version: 1,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [],
      })
    );

    const el = await mountComponent();
    fetchMock.mockResolvedValueOnce(jsonResp({ projects: [] }));
    (el.shadowRoot?.querySelector('[data-add-memory]') as HTMLButtonElement).click();
    await el.updateComplete;

    const keyInput = el.shadowRoot?.querySelector('#vm-key') as HTMLInputElement;
    const valInput = el.shadowRoot?.querySelector('#vm-value') as HTMLInputElement;
    const expirySelect = el.shadowRoot?.querySelector('#vm-expiry') as HTMLSelectElement;
    keyInput.value = 'release team';
    keyInput.dispatchEvent(new Event('input'));
    valInput.value = 'Atlas';
    valInput.dispatchEvent(new Event('input'));
    expirySelect.value = 'custom';
    expirySelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-editor-save]') as HTMLButtonElement).click();
    await el.updateComplete;

    const alertText = normText(
      el.shadowRoot?.querySelector('[data-memory-editor-dialog] [role="alert"]')
    );
    expect(alertText).toContain('Please enter a valid expiry date.');
    const postCalls = fetchMock.mock.calls.filter(
      (c) => c[0] === '/api/v1/voice/memory' && (c[1] as RequestInit)?.method === 'POST'
    );
    expect(postCalls).toHaveLength(0);
  });
});
