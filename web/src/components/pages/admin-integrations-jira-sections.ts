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

export interface JiraAdminSection {
  id: string;
  tag: string;
  load: () => Promise<unknown>;
}

/**
 * Ordered section registry for Admin → Integrations → Jira.
 * Phase A1 ships Site and Webhook; Phase A2 adds Atlassian service accounts;
 * Phase A3 adds Linked projects.
 */
export const JIRA_ADMIN_SECTIONS: readonly JiraAdminSection[] = [
  {
    id: 'site',
    tag: 'scion-admin-jira-site-config',
    load: () => import('../admin/admin-jira-site-config.js'),
  },
  {
    id: 'webhook',
    tag: 'scion-admin-jira-webhook',
    load: () => import('../admin/admin-jira-webhook.js'),
  },
  {
    id: 'service-accounts',
    tag: 'scion-admin-jira-service-accounts',
    load: () => import('../admin/admin-jira-service-accounts.js'),
  },
  {
    id: 'linked-projects',
    tag: 'scion-admin-jira-links',
    load: () => import('../admin/admin-jira-links.js'),
  },
];
