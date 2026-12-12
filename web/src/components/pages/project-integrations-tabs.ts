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

export {
  legacyProjectIntegrationRedirect,
  parseProjectIntegrationsRoute,
} from '../../client/project-integration-routes.js';

export interface ProjectIntegrationTabContext {
  /** Caller has project owner/admin capabilities (`update`, `delete`, or `manage`). */
  canManageProject: boolean;
  /** Hub GitHub App is configured and the project's remote is on the App host. */
  canShowGitHub: boolean;
  /** `git.project_ssh_key` or `scm.multi_provider` experiment is enabled. */
  canShowSCM: boolean;
  /** `hub.jira_integration` is enabled and `GET /api/v1/projects/:id/jira` did not 404. */
  canShowJira: boolean;
  /** `hub.system_one` is enabled and caller has `manage_system_one_instances`. */
  canShowSystemOne: boolean;
}

export interface ProjectIntegrationTab {
  id: string;
  label: string;
  icon: string;
  tag: string;
  load: () => Promise<unknown>;
  visible: (ctx: ProjectIntegrationTabContext) => boolean;
}

/**
 * Client-side registry of Project → Integrations tabs.
 * Tab ids are reserved path segments under /projects/:id/integrations/<id>.
 * Adding an integration tab is one entry here plus one lazily loaded component.
 */
export const PROJECT_INTEGRATION_TABS: readonly ProjectIntegrationTab[] = [
  {
    id: 'github',
    label: 'GitHub',
    icon: 'github',
    tag: 'scion-page-project-github',
    load: () => import('./project-github.js'),
    visible: (ctx) => ctx.canManageProject && ctx.canShowGitHub,
  },
  {
    id: 'scm',
    label: 'Git & SCM',
    icon: 'git',
    tag: 'scion-project-git-access-card',
    load: () => import('../shared/project-git-access-card.js'),
    visible: (ctx) => ctx.canManageProject && ctx.canShowSCM,
  },
  {
    id: 'jira',
    label: 'Jira',
    icon: 'list-check',
    tag: 'scion-project-jira-card',
    load: () => import('../shared/project-jira-card.js'),
    visible: (ctx) => ctx.canManageProject && ctx.canShowJira,
  },
  {
    id: 'system',
    label: 'System Integrations',
    icon: 'cpu',
    tag: 'scion-project-system-integrations-tab',
    load: () => import('./project-integrations-system.js'),
    visible: (ctx) => ctx.canManageProject && ctx.canShowSystemOne,
  },
];

export const PROJECT_INTEGRATION_TAB_IDS = new Set(PROJECT_INTEGRATION_TABS.map((t) => t.id));

export function isProjectIntegrationTabId(segment: string): boolean {
  return PROJECT_INTEGRATION_TAB_IDS.has(segment);
}
