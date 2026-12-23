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
import {
  VoiceMemoryApiError,
  clearVoiceMemory,
  createVoiceMemory,
  deleteVoiceMemory,
  isVoiceMemoryApiError,
  listVoiceMemory,
  setVoiceMemoryPaused,
  updateVoiceMemory,
  type VoiceMemoryEntry,
} from './voice-memory-api.js';

function sampleEntry(overrides: Partial<VoiceMemoryEntry> = {}): VoiceMemoryEntry {
  return {
    id: 'entry-1',
    scope: 'global',
    scope_label: 'Global',
    kind: 'alias',
    key: 'release team',
    value: 'Atlas',
    display_text: 'By release team I mean Atlas',
    ref_kind: 'none',
    source_kind: 'web_manual',
    pinned: false,
    revision: 1,
    access_status: 'active',
    created_at: '2026-12-22T10:00:00Z',
    updated_at: '2026-12-22T10:00:00Z',
    ...overrides,
  };
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('voice-memory-api', () => {
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('lists voice memory via GET /api/v1/voice/memory', async () => {
    const entry = sampleEntry();
    fetchMock.mockResolvedValueOnce(
      jsonResponse({
        memory_version: 3,
        paused: false,
        limit: 20,
        startup_limit: 5,
        entries: [entry],
      })
    );

    const res = await listVoiceMemory();
    expect(res.memory_version).toBe(3);
    expect(res.entries).toHaveLength(1);
    expect(res.entries[0].key).toBe('release team');
    expect(fetchMock).toHaveBeenCalledWith(
      '/api/v1/voice/memory',
      expect.objectContaining({ credentials: 'include' })
    );
  });

  it('creates memory with Content-Type: application/json, never sends source_kind, and enforces scope/project_id rules', async () => {
    fetchMock.mockResolvedValueOnce(jsonResponse({ entry: sampleEntry(), memory_version: 4 }, 201));

    await createVoiceMemory({
      kind: 'alias',
      key: 'release team',
      value: 'Atlas',
      display_text: 'By release team I mean Atlas',
      scope: 'global',
      project_id: 'should-be-omitted',
      proposal_id: 'prop-1',
      proposal_memory_version: 3,
      // @ts-expect-error runtime guard test: source_kind must never be transmitted
      source_kind: 'voice_confirmed',
    });

    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(init.method).toBe('POST');
    expect((init.headers as Record<string, string>)['Content-Type']).toBe('application/json');
    const sent = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(sent.source_kind).toBeUndefined();
    expect(sent.scope).toBe('global');
    expect(sent.project_id).toBeUndefined();
    expect(sent.proposal_id).toBe('prop-1');
    expect(sent.proposal_memory_version).toBe(3);
  });

  it('sends project_id iff scope === project and forwards replace_entry_id + replace_revision', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse(
        {
          entry: sampleEntry({ scope: 'project', project_id: 'proj-1', project_label: 'Alpha' }),
          memory_version: 5,
        },
        201
      )
    );

    await createVoiceMemory({
      kind: 'alias',
      key: 'release team',
      value: 'Atlas',
      display_text: 'By release team I mean Atlas',
      scope: 'project',
      project_id: 'proj-1',
      replace_entry_id: 'old-entry',
      replace_revision: 2,
    });

    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    const sent = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(sent.scope).toBe('project');
    expect(sent.project_id).toBe('proj-1');
    expect(sent.replace_entry_id).toBe('old-entry');
    expect(sent.replace_revision).toBe(2);
  });

  it('updates memory via PATCH with expected_revision and omits project_id when switching to global', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse({ entry: sampleEntry({ revision: 2 }), memory_version: 6 })
    );

    await updateVoiceMemory('entry-1', {
      expected_revision: 1,
      display_text: 'Updated text',
      scope: 'global',
      project_id: 'should-drop',
      clear_expires_at: true,
    });

    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/voice/memory/entry-1');
    expect(init.method).toBe('PATCH');
    expect((init.headers as Record<string, string>)['Content-Type']).toBe('application/json');
    const sent = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(sent.expected_revision).toBe(1);
    expect(sent.scope).toBe('global');
    expect(sent.project_id).toBeUndefined();
    expect(sent.clear_expires_at).toBe(true);
  });

  it('deletes, clears, and pauses memory via the remaining 3 endpoints', async () => {
    fetchMock.mockResolvedValueOnce(jsonResponse({ deleted_id: 'entry-1', memory_version: 7 }));
    const del = await deleteVoiceMemory('entry-1');
    expect(del.deleted_id).toBe('entry-1');
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/voice/memory/entry-1');
    expect((fetchMock.mock.calls[0][1] as RequestInit).method).toBe('DELETE');

    fetchMock.mockResolvedValueOnce(jsonResponse({ deleted_count: 3, memory_version: 8 }));
    const cleared = await clearVoiceMemory();
    expect(cleared.deleted_count).toBe(3);
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/voice/memory/clear');
    expect(JSON.parse((fetchMock.mock.calls[1][1] as RequestInit).body as string)).toEqual({
      confirm: true,
    });

    fetchMock.mockResolvedValueOnce(jsonResponse({ paused: true, memory_version: 9 }));
    const paused = await setVoiceMemoryPaused(true);
    expect(paused.paused).toBe(true);
    expect(fetchMock.mock.calls[2][0]).toBe('/api/v1/voice/memory/pause');
    expect((fetchMock.mock.calls[2][1] as RequestInit).method).toBe('PUT');
    expect(JSON.parse((fetchMock.mock.calls[2][1] as RequestInit).body as string)).toEqual({
      paused: true,
    });
  });

  it('parses all typed error categories including entries, existing_entry, and current_entry', async () => {
    const existing = sampleEntry({ id: 'existing-1' });
    const current = sampleEntry({ id: 'entry-1', revision: 4, display_text: 'Newer server copy' });

    const cases: Array<{
      status: number;
      body: Record<string, unknown>;
      expectedCode: VoiceMemoryApiError['code'];
      assertExtra?: (err: VoiceMemoryApiError) => void;
    }> = [
      {
        status: 409,
        body: { error: { code: 'proposal_invalidated', message: 'Expired' } },
        expectedCode: 'proposal_invalidated',
      },
      {
        status: 409,
        body: { error: { code: 'memory_paused', message: 'Paused' } },
        expectedCode: 'memory_paused',
      },
      {
        status: 409,
        body: {
          error: { code: 'memory_limit_reached', message: 'Limit reached' },
          limit: 20,
          entries: [existing],
        },
        expectedCode: 'memory_limit_reached',
        assertExtra: (err) => {
          expect(err.limit).toBe(20);
          expect(err.entries).toHaveLength(1);
          expect(err.entries?.[0].id).toBe('existing-1');
        },
      },
      {
        status: 409,
        body: {
          error: { code: 'memory_duplicate_key', message: 'Duplicate' },
          existing_entry: existing,
        },
        expectedCode: 'memory_duplicate_key',
        assertExtra: (err) => {
          expect(err.existingEntry?.id).toBe('existing-1');
        },
      },
      {
        status: 409,
        body: {
          error: { code: 'version_conflict', message: 'Conflict' },
          current_entry: current,
        },
        expectedCode: 'version_conflict',
        assertExtra: (err) => {
          expect(err.currentEntry?.revision).toBe(4);
          expect(err.currentEntry?.display_text).toBe('Newer server copy');
        },
      },
      {
        status: 404,
        body: { error: { code: 'not_found', message: 'Not found' } },
        expectedCode: 'not_found',
      },
      {
        status: 404,
        body: {
          error: { code: 'replace_target_not_found', message: 'Target gone' },
          entries: [existing],
        },
        expectedCode: 'replace_target_not_found',
        assertExtra: (err) => {
          expect(err.entries).toHaveLength(1);
        },
      },
      {
        status: 422,
        body: { error: { code: 'invalid_memory_entry', message: 'Secrets blocked' } },
        expectedCode: 'invalid_memory_entry',
      },
      {
        status: 503,
        body: { error: { code: 'memory_unavailable', message: 'Storage down' } },
        expectedCode: 'memory_unavailable',
      },
    ];

    for (const tc of cases) {
      fetchMock.mockResolvedValueOnce(jsonResponse(tc.body, tc.status));
      let caught: unknown;
      try {
        await listVoiceMemory();
      } catch (err) {
        caught = err;
      }
      expect(isVoiceMemoryApiError(caught)).toBe(true);
      const apiErr = caught as VoiceMemoryApiError;
      expect(apiErr.status).toBe(tc.status);
      expect(apiErr.code).toBe(tc.expectedCode);
      tc.assertExtra?.(apiErr);
    }
  });
});
