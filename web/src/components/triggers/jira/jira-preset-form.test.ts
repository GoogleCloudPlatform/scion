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
  {
    id: 'jira.label_added',
    source: 'jira',
    version: 1,
    title: 'Label Added',
    description: 'Fires when a label is added to an issue',
    fields: [
      {
        name: 'label',
        type: 'string',
        required: true,
        help: 'Label name',
        options: { source: 'jira.labels' },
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

  it('parses top-level array presets, pre-selects presetId, sends project_id to compile, and treats account_id as optional when project_id is set', async () => {
    const compileRequests: unknown[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse(SAMPLE_PRESETS);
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
    el.onFormChange = (out) => {
      outputs.push(out);
      // Simulate ScionTriggerList echoing form back into initialForm — must not loop!
      el!.initialForm = out.form;
    };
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

    // Self-echoed initialForm and re-render do not loop or re-emit onFormChange.
    el.requestUpdate();
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 20));
    expect(outputs.length).toBe(1);
  });

  it('rehydrates on Edit A -> Edit B (same and different presets) and resets fields on Edit -> Create without remounting', async () => {
    const compileRequests: Array<{ preset: string; fields: Record<string, unknown> }> = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse(SAMPLE_PRESETS);
      }
      if (p === '/api/v1/trigger-presets/compile' && init?.method === 'POST') {
        const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
          preset: string;
          fields: Record<string, unknown>;
        };
        compileRequests.push(body);
        return jsonResponse({
          match: { types: ['jira.issue.updated'], rules: [{ dialect: 'cel', expr: 'true' }] },
          form: { preset: body.preset, version: 1, fields: body.fields },
        });
      }
      return jsonResponse({}, 404);
    });

    const outputs: FormAuthoringOutput[] = [];
    el = document.createElement('scion-jira-preset-form') as ScionJiraPresetForm;
    el.projectId = 'proj-1';
    el.compileDebounceMs = 0;
    el.initialForm = {
      preset: 'jira.status_changed',
      version: 1,
      fields: { status: 'In Progress' },
    };
    el.onFormChange = (out) => outputs.push(out);
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(compileRequests.length).toBe(1);
    });
    expect(compileRequests[0]).toMatchObject({
      preset: 'jira.status_changed',
      fields: { status: 'In Progress' },
    });

    // Edit A -> Edit B (same preset, different field value) without remounting
    el.initialForm = {
      preset: 'jira.status_changed',
      version: 1,
      fields: { status: 'Done' },
    };
    await vi.waitFor(() => {
      expect(compileRequests.length).toBe(2);
    });
    expect(compileRequests[1]).toMatchObject({
      preset: 'jira.status_changed',
      fields: { status: 'Done' },
    });
    const statusInput = el.shadowRoot?.querySelector(
      '[data-jira-preset-field="status"] sl-input'
    ) as HTMLInputElement;
    expect(statusInput.value).toBe('Done');

    // Edit B -> Edit C (different preset) without remounting
    el.initialForm = {
      preset: 'jira.label_added',
      version: 1,
      fields: { label: 'urgent' },
    };
    await vi.waitFor(() => {
      expect(compileRequests.length).toBe(3);
    });
    expect(compileRequests[2]).toMatchObject({
      preset: 'jira.label_added',
      fields: { label: 'urgent' },
    });

    // Edit -> Create with same preset resets fields to defaults (missing required label -> valid: false)
    const countBeforeCreate = outputs.length;
    el.presetId = 'jira.label_added';
    el.initialForm = undefined;
    await vi.waitFor(() => {
      expect(outputs.length).toBeGreaterThan(countBeforeCreate);
    });
    const lastOut = outputs[outputs.length - 1];
    expect(lastOut.valid).toBe(false);
    const labelInput = el.shadowRoot?.querySelector(
      '[data-jira-preset-field="label"] sl-input'
    ) as HTMLInputElement;
    expect(labelInput.value).toBe('');
  });

  it('emits valid: false when GET /api/v1/trigger-presets?source=jira returns 404 or empty array', async () => {
    for (const response of [jsonResponse({}, 404), jsonResponse([])]) {
      el?.remove();
      vi.restoreAllMocks();
      vi.spyOn(globalThis, 'fetch').mockImplementation(() => response);

      const outputs: FormAuthoringOutput[] = [];
      el = document.createElement('scion-jira-preset-form') as ScionJiraPresetForm;
      el.projectId = 'proj-1';
      el.onFormChange = (out) => outputs.push(out);
      document.body.appendChild(el);

      await vi.waitFor(() => {
        expect(outputs.length).toBe(1);
      });
      expect(outputs[0].valid).toBe(false);
      expect(outputs[0].errors && outputs[0].errors.length).toBeGreaterThan(0);
    }
  });

  it('falls back to free-text sl-input for options.source fields and surfaces compile errors', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse(SAMPLE_PRESETS);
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
    el.onFormChange = (out) => {
      outputs.push(out);
    };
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
