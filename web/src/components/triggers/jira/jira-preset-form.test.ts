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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { FormAuthoringOutput } from '../source-extensions.js';
import type { ScionJiraPresetForm } from './jira-preset-form.js';

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

const SAMPLE_PRESETS = [
  {
    id: 'jira.asa_mentioned',
    source: 'jira',
    version: 1,
    title: 'ASA Mentioned',
    description: 'Fires when the Jira service account is mentioned',
    fields: [
      {
        name: 'account_id',
        type: 'string',
        required: true,
        help: 'Atlassian accountId to match in mentions',
      },
      {
        name: 'project_key',
        type: 'string',
        required: false,
        help: 'Optional Jira project key filter',
      },
    ],
    action_kinds: ['dispatch_agent', 'message'],
  },
  {
    id: 'jira.status_changed',
    source: 'jira',
    version: 1,
    title: 'Status Changed',
    description: 'Fires when an issue transitions to a specific status',
    fields: [
      {
        name: 'status',
        type: 'string',
        required: true,
        help: 'Target status name',
        options: { source: 'jira.statuses' },
      },
      {
        name: 'project_key',
        type: 'string',
        required: false,
        help: 'Optional Jira project key filter',
      },
    ],
    action_kinds: ['dispatch_agent', 'message'],
  },
];

describe('ScionJiraPresetForm', () => {
  let el: ScionJiraPresetForm | null = null;

  beforeAll(async () => {
    await import('./jira-preset-form.js');
  });

  afterEach(() => {
    el?.remove();
    el = null;
    vi.restoreAllMocks();
  });

  it('pre-selects presetId, sends project_id to compile, and treats account_id as optional when project_id is set', async () => {
    const compileRequests: unknown[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse({ presets: SAMPLE_PRESETS });
      }
      if (p === '/api/v1/trigger-presets/compile' && init?.method === 'POST') {
        compileRequests.push(JSON.parse(typeof init.body === 'string' ? init.body : '{}'));
        return jsonResponse({
          match: {
            types: ['jira.comment.created'],
            rules: [{ dialect: 'cel', expr: "'asa-acc-1' in event.lists.mentions" }],
          },
          subject: { mode: 'reuse', expr: 'event.subject' },
          form: { preset: 'jira.asa_mentioned', version: 1, fields: {} },
          suggested_actions: [
            { type: 'dispatch_agent', template: 'default', task: 'Handle mention' },
          ],
        });
      }
      return jsonResponse({}, 404);
    });

    const outputs: FormAuthoringOutput[] = [];
    el = document.createElement('scion-jira-preset-form') as ScionJiraPresetForm;
    el.projectId = 'proj-1';
    el.presetId = 'jira.asa_mentioned';
    el.compileDebounceMs = 0;
    el.onFormChange = (out) => outputs.push(out);
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(outputs.length).toBe(1);
    });

    expect(compileRequests).toEqual([
      {
        preset: 'jira.asa_mentioned',
        project_id: 'proj-1',
        fields: {},
      },
    ]);
    expect(outputs[0]).toMatchObject({
      types: ['jira.comment.created'],
      rules: [{ dialect: 'cel', expr: "'asa-acc-1' in event.lists.mentions" }],
      subject: { mode: 'reuse', expr: 'event.subject' },
      valid: true,
    });

    // Re-rendering without user/compile changes does not re-emit onFormChange.
    el.requestUpdate();
    await el.updateComplete;
    expect(outputs.length).toBe(1);
  });

  it('falls back to free-text sl-input for options.source fields and surfaces compile errors', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse({ presets: SAMPLE_PRESETS });
      }
      if (p === '/api/v1/trigger-presets/compile' && init?.method === 'POST') {
        return jsonResponse(
          {
            error: {
              message: 'invalid preset fields',
              details: {
                fields: [{ field: 'status', message: 'must not contain control characters' }],
              },
            },
          },
          400
        );
      }
      return jsonResponse({}, 404);
    });

    const outputs: FormAuthoringOutput[] = [];
    el = document.createElement('scion-jira-preset-form') as ScionJiraPresetForm;
    el.projectId = 'proj-1';
    el.presetId = 'jira.status_changed';
    el.compileDebounceMs = 0;
    el.onFormChange = (out) => outputs.push(out);
    document.body.appendChild(el);

    // Initially missing required `status` field -> invalid without hitting compile
    await vi.waitFor(() => {
      expect(outputs.length).toBe(1);
      expect(outputs[0].valid).toBe(false);
    });

    const statusInput = el.shadowRoot?.querySelector(
      '[data-jira-preset-field="status"] sl-input'
    ) as HTMLInputElement;
    expect(statusInput).not.toBeNull();
    statusInput.value = 'In Review';
    statusInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));

    await vi.waitFor(() => {
      expect(outputs.length).toBe(2);
      expect(outputs[1].valid).toBe(false);
      expect(outputs[1].errors).toContain('status: must not contain control characters');
    });

    expect(
      el.shadowRoot?.querySelector('[data-jira-preset-field="status"] .field-error')?.textContent
    ).toBe('must not contain control characters');
  });
});
