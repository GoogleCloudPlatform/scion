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
import type { FormAuthoringOutput } from '../source-extensions.js';
import './agent-lifecycle-preset-form.js';
import type { ScionAgentLifecyclePresetForm } from './agent-lifecycle-preset-form.js';
import { resetAgentLifecycleAvailabilityForTests } from './availability.js';
import type { AgentLifecycleTriggerPresetSchema } from './types.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const LIFECYCLE_PRESET_CATALOG: AgentLifecycleTriggerPresetSchema[] = [
  {
    id: 'agent_lifecycle.agent_stalled',
    source: 'agent_lifecycle',
    version: 1,
    title: 'Agent stalled',
    description: 'Fires when an agent transitions to stalled activity.',
    fields: [
      {
        name: 'agent_slug',
        type: 'string',
        required: false,
        help: 'Optional agent slug filter.',
      },
      {
        name: 'label',
        type: 'string',
        required: false,
        help: 'Optional key=value label filter.',
      },
    ],
    action_kinds: ['message'],
  },
  {
    id: 'agent_lifecycle.agent_errored',
    source: 'agent_lifecycle',
    version: 1,
    title: 'Agent errored',
    description: 'Fires when an agent stops with an error.',
    fields: [
      {
        name: 'agent_slug',
        type: 'string',
        required: false,
        help: 'Optional agent slug filter.',
      },
      {
        name: 'label',
        type: 'string',
        required: false,
        help: 'Optional key=value label filter.',
      },
    ],
    action_kinds: ['message'],
  },
  {
    id: 'agent_lifecycle.agent_stopped',
    source: 'agent_lifecycle',
    version: 1,
    title: 'Agent stopped',
    description: 'Fires when an agent stops.',
    fields: [
      {
        name: 'agent_slug',
        type: 'string',
        required: false,
        help: 'Optional agent slug filter.',
      },
      {
        name: 'label',
        type: 'string',
        required: false,
        help: 'Optional key=value label filter.',
      },
    ],
    action_kinds: ['message'],
  },
];

describe('<scion-agent-lifecycle-preset-form>', () => {
  beforeEach(() => {
    resetAgentLifecycleAvailabilityForTests();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
    resetAgentLifecycleAvailabilityForTests();
  });

  it('renders presets and optional agent_slug/label fields, omits blank fields, and compiles on change', async () => {
    const compileRequests: Array<{ preset: string; fields: Record<string, unknown> }> = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const u = new URL(url, 'http://localhost');
      const p = u.pathname + u.search;
      if (p === '/api/v1/trigger-presets?source=agent_lifecycle') {
        return Promise.resolve(jsonResponse(LIFECYCLE_PRESET_CATALOG));
      }
      if (p === '/api/v1/trigger-presets/compile' && init?.method === 'POST') {
        const bodyText = typeof init.body === 'string' ? init.body : '';
        const req = JSON.parse(bodyText) as {
          preset: string;
          fields: Record<string, unknown>;
        };
        compileRequests.push(req);
        const stage = req.preset.split('.')[1]?.replace(/^agent_/, '') || 'stalled';
        const slugVal =
          typeof req.fields['agent_slug'] === 'string' ? req.fields['agent_slug'] : '';
        return Promise.resolve(
          jsonResponse({
            match: {
              types: [`agent.${stage}`],
              rules: slugVal
                ? [
                    {
                      dialect: 'cel',
                      expr: `event.attributes.agent_slug == "${slugVal}"`,
                    },
                  ]
                : [],
            },
            subject: { mode: 'new' },
            form: {
              preset: req.preset,
              version: 1,
              fields: req.fields,
            },
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const outputs: FormAuthoringOutput[] = [];
    const el = document.createElement(
      'scion-agent-lifecycle-preset-form'
    ) as ScionAgentLifecyclePresetForm;
    el.projectId = 'proj-1';
    el.compileDebounceMs = 0;
    el.onFormChange = (out) => outputs.push(out);
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="agent-lifecycle-preset-form"]')
      ).not.toBeNull();
    });

    // All three presets rendered in selector
    const optionValues = Array.from(
      el.shadowRoot?.querySelectorAll('[data-agent-lifecycle-preset-select] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(optionValues).toEqual([
      'agent_lifecycle.agent_stalled',
      'agent_lifecycle.agent_errored',
      'agent_lifecycle.agent_stopped',
    ]);

    // Initial compile omits blank optional fields
    await vi.waitFor(() => {
      expect(compileRequests.length).toBeGreaterThanOrEqual(1);
    });
    expect(compileRequests[0]).toEqual({
      preset: 'agent_lifecycle.agent_stalled',
      fields: {},
    });
    expect(outputs[outputs.length - 1]?.valid).toBe(true);
    expect(outputs[outputs.length - 1]?.types).toEqual(['agent.stalled']);

    // Populate optional agent_slug and label fields
    const slugInput = el.shadowRoot?.querySelector(
      '[data-agent-lifecycle-preset-field="agent_slug"] sl-input'
    ) as HTMLInputElement | null;
    const labelInput = el.shadowRoot?.querySelector(
      '[data-agent-lifecycle-preset-field="label"] sl-input'
    ) as HTMLInputElement | null;
    expect(slugInput).not.toBeNull();
    expect(labelInput).not.toBeNull();

    slugInput!.value = '  worker-1  ';
    slugInput!.dispatchEvent(new Event('sl-input', { bubbles: true }));
    labelInput!.value = 'role=dev';
    labelInput!.dispatchEvent(new Event('sl-input', { bubbles: true }));

    await vi.waitFor(() => {
      const lastReq = compileRequests[compileRequests.length - 1];
      expect(lastReq?.fields).toEqual({ agent_slug: 'worker-1', label: 'role=dev' });
    });

    // Switch preset to agent_lifecycle.agent_errored
    const presetSelect = el.shadowRoot?.querySelector(
      '[data-agent-lifecycle-preset-select]'
    ) as HTMLSelectElement | null;
    presetSelect!.value = 'agent_lifecycle.agent_errored';
    presetSelect!.dispatchEvent(new Event('sl-change', { bubbles: true }));

    await vi.waitFor(() => {
      expect(outputs[outputs.length - 1]?.types).toEqual(['agent.errored']);
    });

    // Zero experiment flag text anywhere in rendered shadow DOM
    const renderedText = el.shadowRoot?.textContent ?? '';
    expect(renderedText.toLowerCase()).not.toContain('lifecycle' + '_triggers');
    expect(renderedText.toLowerCase()).not.toContain('hub.triggers');
  });

  it('reuses cached presets from availability probe without issuing a duplicate GET', async () => {
    resetAgentLifecycleAvailabilityForTests({ available: true, presets: LIFECYCLE_PRESET_CATALOG });

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/trigger-presets/compile') && init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse({
            match: { types: ['agent.stopped'], rules: [] },
            form: { preset: 'agent_lifecycle.agent_stopped', version: 1, fields: {} },
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement(
      'scion-agent-lifecycle-preset-form'
    ) as ScionAgentLifecyclePresetForm;
    el.projectId = 'proj-1';
    el.presetId = 'agent_lifecycle.agent_stopped';
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="agent-lifecycle-preset-form"]')
      ).not.toBeNull();
    });

    const getCalls = fetchSpy.mock.calls.filter(([input]) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      return url.includes('/trigger-presets?source=agent_lifecycle');
    });
    expect(getCalls).toHaveLength(0);
  });

  it('surfaces compile field errors and marks output invalid on 400', async () => {
    resetAgentLifecycleAvailabilityForTests({ available: true, presets: LIFECYCLE_PRESET_CATALOG });

    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse(
        {
          error: {
            message: 'preset validation failed',
            details: {
              fields: [{ field: 'label', code: 'invalid', message: 'must be key=value' }],
            },
          },
        },
        400
      )
    );

    const outputs: FormAuthoringOutput[] = [];
    const el = document.createElement(
      'scion-agent-lifecycle-preset-form'
    ) as ScionAgentLifecyclePresetForm;
    el.projectId = 'proj-1';
    el.compileDebounceMs = 0;
    el.onFormChange = (out) => outputs.push(out);
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="agent-lifecycle-preset-compile-error"]')
      ).not.toBeNull();
    });

    expect(outputs[outputs.length - 1]?.valid).toBe(false);
    const labelErr = el.shadowRoot?.querySelector(
      '[data-agent-lifecycle-preset-field="label"] .field-error'
    )?.textContent;
    expect(labelErr).toContain('must be key=value');
  });
});
