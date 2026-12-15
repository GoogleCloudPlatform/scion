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
  clearSourceExtensionsForTests,
  getEventColumns,
  getEventDetail,
  getFormAuthoring,
  getRegisteredSourceKinds,
  getSourceKind,
} from '../source-extensions.js';
import '../trigger-list.js';
import type { ScionTriggerList } from '../trigger-list.js';
import type { TriggerEventSummary } from '../types.js';
import {
  getCachedAgentLifecyclePresets,
  isAgentLifecycleAvailable,
  probeAgentLifecycleAvailability,
  resetAgentLifecycleAvailabilityForTests,
} from './availability.js';
import agentLifecycleFieldPalette from './field-palette.json';
import {
  AGENT_LIFECYCLE_PRESET_IDS,
  AGENT_LIFECYCLE_SOURCE_KIND,
  registerAgentLifecycleExtensions,
} from './register.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const LIFECYCLE_PRESET_CATALOG = [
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
    description: 'Fires when an agent stops with an error or fails to launch.',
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

describe('agent_lifecycle trigger source registration (hub-gated)', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    resetAgentLifecycleAvailabilityForTests();
    registerAgentLifecycleExtensions();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
    resetAgentLifecycleAvailabilityForTests();
    clearSourceExtensionsForTests();
  });

  it('defaults to unavailable and omits agent_lifecycle from source kinds when hub returns 404 or []', async () => {
    expect(isAgentLifecycleAvailable()).toBe(false);
    expect(getSourceKind(AGENT_LIFECYCLE_SOURCE_KIND)).toBeUndefined();
    expect(
      getRegisteredSourceKinds().find((k) => k.sourceKind === AGENT_LIFECYCLE_SOURCE_KIND)
    ).toBeUndefined();
    expect(getFormAuthoring(AGENT_LIFECYCLE_SOURCE_KIND)).toBeUndefined();

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(jsonResponse({}, 404));
    await probeAgentLifecycleAvailability();
    expect(isAgentLifecycleAvailable()).toBe(false);
    expect(getSourceKind(AGENT_LIFECYCLE_SOURCE_KIND)).toBeUndefined();

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(jsonResponse([]));
    await probeAgentLifecycleAvailability();
    expect(isAgentLifecycleAvailable()).toBe(false);
    expect(getSourceKind(AGENT_LIFECYCLE_SOURCE_KIND)).toBeUndefined();
  });

  it('enables agent_lifecycle and caches presets when hub reports non-empty catalog', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(jsonResponse(LIFECYCLE_PRESET_CATALOG));
    await probeAgentLifecycleAvailability();

    expect(isAgentLifecycleAvailable()).toBe(true);
    expect(getCachedAgentLifecyclePresets()?.map((p) => p.id)).toEqual([
      'agent_lifecycle.agent_stalled',
      'agent_lifecycle.agent_errored',
      'agent_lifecycle.agent_stopped',
    ]);

    const kind = getSourceKind(AGENT_LIFECYCLE_SOURCE_KIND);
    expect(kind).toBeDefined();
    expect(kind?.label).toBe('Agent lifecycle');
    expect(kind?.sourceIdMode).toBe('none');
    expect(kind?.presetIds).toEqual(AGENT_LIFECYCLE_PRESET_IDS);
    expect(kind?.fieldPalette).toEqual(agentLifecycleFieldPalette);

    const formAuth = getFormAuthoring(AGENT_LIFECYCLE_SOURCE_KIND);
    expect(formAuth).toBeDefined();
    expect(formAuth?.label).toBe('Preset');
    expect(getEventDetail(AGENT_LIFECYCLE_SOURCE_KIND)).toBeDefined();
    expect(getEventColumns(AGENT_LIFECYCLE_SOURCE_KIND).map((c) => c.header)).toEqual([
      'Agent',
      'Stage',
      'Transition',
    ]);
  });

  it('deduplicates concurrent probes and re-probes after the first probe settles', async () => {
    let resolveFirstFetch!: (res: Response) => void;
    const firstFetchPromise = new Promise<Response>((resolve) => {
      resolveFirstFetch = resolve;
    });

    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockReturnValueOnce(firstFetchPromise)
      .mockResolvedValueOnce(jsonResponse(LIFECYCLE_PRESET_CATALOG));

    const probeA = probeAgentLifecycleAvailability();
    const probeB = probeAgentLifecycleAvailability();
    expect(probeB).toBe(probeA);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    resolveFirstFetch(jsonResponse([]));
    const [resA, resB] = await Promise.all([probeA, probeB]);
    expect(resA).toEqual([]);
    expect(resB).toEqual([]);
    expect(isAgentLifecycleAvailable()).toBe(false);

    const resAfter = await probeAgentLifecycleAvailability();
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(isAgentLifecycleAvailable()).toBe(true);
    expect(resAfter.map((p) => p.id)).toEqual(AGENT_LIFECYCLE_PRESET_IDS);
    expect(getCachedAgentLifecyclePresets()?.map((p) => p.id)).toEqual(AGENT_LIFECYCLE_PRESET_IDS);
  });

  it('appears in scion-trigger-list source picker ONLY when hub catalog returns presets', async () => {
    // 1. Hub returns empty catalog -> option absent
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/trigger-presets?source=agent_lifecycle')) {
        return Promise.resolve(jsonResponse([]));
      }
      if (url.includes('/triggers/dialects')) {
        return Promise.resolve(jsonResponse({ dialects: [{ dialect: 'cel', admitted: true }] }));
      }
      return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
    });

    const elDisabled = document.createElement('scion-trigger-list') as ScionTriggerList;
    elDisabled.projectId = 'proj-1';
    document.body.appendChild(elDisabled);
    await vi.waitFor(() => {
      expect(elDisabled.shadowRoot?.querySelector('[data-trigger-source-kind]')).not.toBeNull();
    });
    elDisabled.openCreateDialog();
    await elDisabled.updateComplete;

    const disabledOptions = Array.from(
      elDisabled.shadowRoot?.querySelectorAll('[data-trigger-source-kind] sl-option') ?? []
    ).map((opt) => opt.getAttribute('value'));
    expect(disabledOptions).not.toContain('agent_lifecycle');
    elDisabled.remove();
    vi.restoreAllMocks();
    resetAgentLifecycleAvailabilityForTests();

    // 2. Hub returns presets -> option appears with label "Agent lifecycle" and hides source.id
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/trigger-presets?source=agent_lifecycle')) {
        return Promise.resolve(jsonResponse(LIFECYCLE_PRESET_CATALOG));
      }
      if (url.includes('/triggers/dialects')) {
        return Promise.resolve(jsonResponse({ dialects: [{ dialect: 'cel', admitted: true }] }));
      }
      return Promise.resolve(
        jsonResponse({
          triggers: [
            {
              id: 'tr-lc-1',
              projectId: 'proj-1',
              name: 'watch-stalled',
              description: '',
              status: 'active',
              source: { kind: 'agent_lifecycle', id: 'proj-1' },
              match: { types: ['agent.stalled'], rules: [] },
              subject: { mode: 'new' },
              actions: [{ type: 'message', target: 'coord', body: 'Stalled' }],
              revision: 1,
              fireCount: 0,
              errorCount: 0,
              createdAt: '2026-12-14T00:00:00Z',
              updatedAt: '2026-12-14T00:00:00Z',
            },
          ],
          totalCount: 1,
        })
      );
    });

    const elEnabled = document.createElement('scion-trigger-list') as ScionTriggerList;
    elEnabled.projectId = 'proj-1';
    document.body.appendChild(elEnabled);

    await vi.waitFor(() => {
      const opts = Array.from(
        elEnabled.shadowRoot?.querySelectorAll('[data-trigger-source-kind] sl-option') ?? []
      );
      expect(opts.some((o) => o.getAttribute('value') === 'agent_lifecycle')).toBe(true);
    });

    // Rules table formats source label cleanly as "Agent lifecycle"
    const rowMeta = elEnabled.shadowRoot?.querySelector(
      '[data-trigger-row="tr-lc-1"] .rule-meta'
    )?.textContent;
    expect(rowMeta?.trim()).toBe('Agent lifecycle');

    // Opening create dialog for agent_lifecycle hides source.id input (sourceIdMode: 'none')
    elEnabled.openCreateDialog('agent_lifecycle');
    await elEnabled.updateComplete;
    expect(elEnabled.shadowRoot?.querySelector('[data-trigger-source-id]')).toBeNull();
  });

  it('renders agent_lifecycle event columns as plain text from hub attributes', () => {
    resetAgentLifecycleAvailabilityForTests({ available: true, presets: LIFECYCLE_PRESET_CATALOG });
    const cols = getEventColumns(AGENT_LIFECYCLE_SOURCE_KIND);
    const ev: TriggerEventSummary = {
      id: 'ev-1',
      projectId: 'proj-1',
      source: { kind: 'agent_lifecycle', id: 'proj-1' },
      type: 'agent.stalled',
      subject: 'agent:ag-1',
      dedupKey: 'outbox-1',
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      receivedAt: '2026-12-14T05:00:00Z',
      attributes: {
        agent_id: 'ag-1',
        agent_slug: 'worker-alpha',
        stage: 'stalled',
        transition: 'activity_changed',
      },
    };
    expect(cols.map((c) => c.render(ev))).toEqual(['worker-alpha', 'stalled', 'activity_changed']);
  });

  it('exposes typed event.agent.* and event.cause.* facts alongside attributes and lists in fieldPalette', () => {
    resetAgentLifecycleAvailabilityForTests({ available: true, presets: LIFECYCLE_PRESET_CATALOG });
    const reg = getSourceKind(AGENT_LIFECYCLE_SOURCE_KIND);
    expect(reg?.fieldPalette).toEqual(agentLifecycleFieldPalette);

    const factPaths = (reg?.fieldPalette?.facts ?? []).map((f) => f.path);
    expect(factPaths).toContain('event.agent.id');
    expect(factPaths).toContain('event.agent.slug');
    expect(factPaths).toContain('event.agent.stage');
    expect(factPaths).toContain('event.cause.depth');
    expect(factPaths).toContain('event.cause.fire_id');
    expect(factPaths).toContain('event.cause.trigger_id');
    expect(factPaths).toHaveLength(14);

    // Existing attributes, eventTypes, and lists are preserved.
    expect(reg?.fieldPalette?.eventTypes).toHaveLength(8);
    expect(reg?.fieldPalette?.attributes).toHaveLength(14);
    expect(reg?.fieldPalette?.lists?.map((l) => l.path)).toEqual(['event.lists.labels']);
  });
});
