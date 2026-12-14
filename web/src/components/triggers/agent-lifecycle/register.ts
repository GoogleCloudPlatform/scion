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
 * Agent lifecycle source provider registration for Project Triggers.
 *
 * Registers the `agent_lifecycle` source kind (`sourceIdMode: 'none'`),
 * its hub-driven preset form-authoring pane (`<scion-agent-lifecycle-preset-form>`),
 * per-source event table columns, and event detail summary section.
 *
 * Visibility is strictly driven by the Hub's preset catalog response via
 * `probeAgentLifecycleAvailability()` — no browser-side toggle or flag check.
 */

import { html } from 'lit';
import {
  registerEventColumns,
  registerEventDetail,
  registerFormAuthoring,
  registerSourceKind,
  type EventColumnDef,
  type SourceFieldPalette,
} from '../source-extensions.js';
import { isAgentLifecycleAvailable, probeAgentLifecycleAvailability } from './availability.js';
import agentLifecycleFieldPalette from './field-palette.json';
import { AGENT_LIFECYCLE_PRESET_IDS, AGENT_LIFECYCLE_SOURCE_KIND } from './types.js';

export { AGENT_LIFECYCLE_PRESET_IDS, AGENT_LIFECYCLE_SOURCE_KIND };

export function getAgentLifecycleEventColumns(): EventColumnDef[] {
  return [
    {
      id: 'agent',
      header: 'Agent',
      render: (ev) => ev.attributes?.['agent_slug'] || ev.attributes?.['agent_id'] || '—',
    },
    {
      id: 'stage',
      header: 'Stage',
      render: (ev) => ev.attributes?.['stage'] || '—',
    },
    {
      id: 'transition',
      header: 'Transition',
      render: (ev) => ev.attributes?.['transition'] || '—',
    },
  ];
}

/**
 * Registers all `agent_lifecycle` trigger extensions.
 * Idempotent: safe to re-invoke in tests after clearing registries.
 */
export function registerAgentLifecycleExtensions(): void {
  const palette: SourceFieldPalette = agentLifecycleFieldPalette;

  registerSourceKind(AGENT_LIFECYCLE_SOURCE_KIND, {
    label: 'Agent lifecycle',
    sourceIdMode: 'none',
    defaultTypes: ['agent.stalled', 'agent.errored', 'agent.stopped'],
    presetIds: AGENT_LIFECYCLE_PRESET_IDS,
    fieldPalette: palette,
    isEnabled: () => isAgentLifecycleAvailable(),
    probe: async () => {
      await probeAgentLifecycleAvailability();
    },
    formatSourceLabel: () => 'Agent lifecycle',
  });

  registerFormAuthoring(AGENT_LIFECYCLE_SOURCE_KIND, {
    label: 'Preset',
    isEnabled: () => isAgentLifecycleAvailable(),
    load: () => import('./agent-lifecycle-preset-form.js'),
    render: (ctx) => html`
      <scion-agent-lifecycle-preset-form
        .projectId=${ctx.projectId}
        .presetId=${ctx.presetId ?? ''}
        .initialForm=${ctx.initialForm}
        .onFormChange=${ctx.onChange}
      ></scion-agent-lifecycle-preset-form>
    `,
  });

  registerEventColumns(AGENT_LIFECYCLE_SOURCE_KIND, {
    isEnabled: () => isAgentLifecycleAvailable(),
    columns: () => getAgentLifecycleEventColumns(),
  });

  registerEventDetail(AGENT_LIFECYCLE_SOURCE_KIND, {
    isEnabled: () => isAgentLifecycleAvailable(),
    load: () => import('./agent-lifecycle-event-detail.js'),
    render: (ev) => html`
      <scion-agent-lifecycle-event-detail .event=${ev}></scion-agent-lifecycle-event-detail>
    `,
  });
}

registerAgentLifecycleExtensions();
