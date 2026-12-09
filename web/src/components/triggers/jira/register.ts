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
 * Jira Cloud source provider registration for Project Triggers (Phase D1).
 *
 * Registers:
 * - `jira` source kind (`sourceIdMode: 'none'`, interim `fieldPalette` from `field-palette.json`)
 * - `jira` source card (`<scion-jira-source-card>`, lazy-loaded)
 * - `jira` form-authoring preset pane (`<scion-jira-preset-form>`, lazy-loaded)
 * - `jira` event columns (`Issue`, `Project`, `Status`, `Actor`)
 * - `jira` event detail section (`<scion-jira-event-detail>`, lazy-loaded)
 *
 * All registrations are gated on `jiraTriggersEnabled()` (`hub.triggers` +
 * `hub.jira_integration` + `hub.jira_triggers`), so with any flag off zero
 * Jira Triggers UI renders and zero Jira trigger API calls are issued.
 */

import { html } from 'lit';
import { jiraTriggersEnabled } from '../../../utils/feature-flags.js';
import {
  registerEventColumns,
  registerEventDetail,
  registerFormAuthoring,
  registerSourceCard,
  registerSourceKind,
  type EventColumnDef,
  type SourceFieldPalette,
} from '../source-extensions.js';
import jiraFieldPalette from './field-palette.json';
import { JIRA_PRESET_IDS, JIRA_SOURCE_KIND } from './types.js';

export function getJiraEventColumns(): EventColumnDef[] {
  return [
    {
      id: 'issue_key',
      header: 'Issue',
      render: (ev) => ev.attributes?.['issue_key'] || '—',
    },
    {
      id: 'project_key',
      header: 'Project',
      render: (ev) => ev.attributes?.['project_key'] || '—',
    },
    {
      id: 'status',
      header: 'Status',
      render: (ev) => ev.attributes?.['status'] || '—',
    },
    {
      id: 'actor',
      header: 'Actor',
      render: (ev) => ev.attributes?.['actor_account_id'] || '—',
    },
  ];
}

/**
 * Registers all Jira trigger extensions.
 * Idempotent: safe to re-invoke in tests after clearing registries.
 */
export function registerJiraExtensions(): void {
  const palette: SourceFieldPalette = jiraFieldPalette;

  registerSourceKind(JIRA_SOURCE_KIND, {
    label: 'Jira',
    sourceIdMode: 'none',
    defaultTypes: ['jira.issue.created'],
    presetIds: JIRA_PRESET_IDS,
    fieldPalette: palette,
    isEnabled: () => jiraTriggersEnabled(),
  });

  registerSourceCard(JIRA_SOURCE_KIND, {
    isEnabled: () => jiraTriggersEnabled(),
    load: () => import('./jira-source-card.js'),
    render: (ctx) => html`
      <scion-jira-source-card
        .projectId=${ctx.projectId}
        .triggers=${ctx.triggers ?? []}
        .canCreateTrigger=${Boolean(ctx.canCreateTrigger)}
        .onNavigateToCreate=${ctx.onNavigateToCreate}
      ></scion-jira-source-card>
    `,
  });

  registerFormAuthoring(JIRA_SOURCE_KIND, {
    label: 'Preset',
    isEnabled: () => jiraTriggersEnabled(),
    load: () => import('./jira-preset-form.js'),
    render: (ctx) => html`
      <scion-jira-preset-form
        .projectId=${ctx.projectId}
        .presetId=${ctx.presetId ?? ''}
        .initialForm=${ctx.initialForm}
        .onFormChange=${ctx.onChange}
      ></scion-jira-preset-form>
    `,
  });

  registerEventColumns(JIRA_SOURCE_KIND, {
    isEnabled: () => jiraTriggersEnabled(),
    columns: () => getJiraEventColumns(),
  });

  registerEventDetail(JIRA_SOURCE_KIND, {
    isEnabled: () => jiraTriggersEnabled(),
    load: () => import('./jira-event-detail.js'),
    render: (ev) => html`<scion-jira-event-detail .event=${ev}></scion-jira-event-detail>`,
  });
}

registerJiraExtensions();
