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

import type {
  JiraAccessLevel,
  JiraLinkState,
  JiraLinkStatus,
  JiraProjectBinding,
  JiraServiceAccount,
  JiraServiceAccountState,
} from '../admin/admin-jira-types.js';

export const WRITE_JIRA_WORK_SCOPE = 'write:jira-work';

export function hasWriteJiraWorkScope(account?: JiraServiceAccount | null): boolean {
  if (!account || !Array.isArray(account.granted_scopes)) return false;
  return account.granted_scopes.includes(WRITE_JIRA_WORK_SCOPE);
}

export function formatJiraAccessLevel(level?: JiraAccessLevel | null): string {
  if (level === 'read_write') return 'Read-write';
  if (level === 'read') return 'Read';
  return '—';
}

export interface JiraLinkPillInfo {
  stateKey: JiraLinkState | 'auth_failed';
  variant: 'success' | 'warning' | 'danger';
  label: string;
  message: string;
}

export function getEffectiveJiraLinkPill(
  linkState?: JiraLinkState | null,
  asaState?: JiraServiceAccountState | null
): JiraLinkPillInfo {
  if (asaState === 'auth_failed') {
    return {
      stateKey: 'auth_failed',
      variant: 'danger',
      label: 'Auth failed',
      message:
        'The assigned Atlassian service account failed authentication. A hub admin must verify or rotate its credentials in Admin → Integrations → Jira.',
    };
  }
  switch (linkState) {
    case 'ok':
      return {
        stateKey: 'ok',
        variant: 'success',
        label: 'OK',
        message:
          'Linked and all bound Jira projects are reachable by the Atlassian service account.',
      };
    case 'binding_lost':
      return {
        stateKey: 'binding_lost',
        variant: 'danger',
        label: 'Binding lost',
        message:
          'One or more bound Jira projects are no longer visible to the assigned Atlassian service account. Grant the Atlassian service account a role in Jira or remove the affected bindings, then run Verify.',
      };
    case 'site_mismatch':
      return {
        stateKey: 'site_mismatch',
        variant: 'danger',
        label: 'Site mismatch',
        message:
          'The hub Jira Cloud site changed or was disconnected. Re-add each Jira project key to re-verify it on the current site, or remove stale bindings.',
      };
    case 'unverified':
    default:
      return {
        stateKey: 'unverified',
        variant: 'warning',
        label: 'Unverified',
        message:
          'This link has not been verified yet. Add a Jira project binding or run Verify to confirm access.',
      };
  }
}

export const PREVIOUS_SITE_BINDING_GUIDANCE =
  'This binding was verified on a previous Jira site. Re-add the key to re-verify it on the current site, or remove it.';

export function getBindingErrorCode(
  binding: JiraProjectBinding,
  status?: JiraLinkStatus | null
): string | null {
  if (binding.site_mismatch) return 'site_mismatch';
  if (binding.error_code) return binding.error_code;
  const fromMap = status?.bindings?.[binding.jira_project_id];
  return fromMap || null;
}

export function formatJiraBindingError(code: string): string {
  switch (code) {
    case 'jira_project_not_visible':
      return 'Not visible to the assigned Atlassian service account';
    case 'site_mismatch':
      return PREVIOUS_SITE_BINDING_GUIDANCE;
    case 'asa_auth_failed':
      return 'Atlassian service account authentication failed';
    default:
      return code;
  }
}

export function formatJiraLinkApiError(code?: string, fallbackMessage?: string): string {
  switch (code) {
    case 'jira_project_not_visible':
      return 'The assigned Atlassian service account cannot access that Jira project. A Jira admin must grant this Atlassian service account a project role in that Jira project before it can be bound.';
    case 'invalid_jira_project_key':
      return (
        fallbackMessage ||
        'Invalid Jira project key. Enter an uppercase Jira project key (for example, ENG).'
      );
    case 'site_changed':
      return 'The Jira site changed while verifying; try again.';
    case 'asa_not_found':
      return 'The selected Atlassian service account no longer exists. Refresh the list and select another Atlassian service account.';
    case 'access_level_not_allowed':
      return 'Read-write access requires the write:jira-work scope on the selected Atlassian service account.';
    case 'jira_site_not_configured':
      return 'Jira Cloud site is not configured with a resolved Cloud ID.';
    case 'jira_link_not_assigned':
      return 'No Atlassian service account is assigned to this project yet.';
    case 'version_conflict':
      return 'This Jira project link was modified concurrently. Refresh and try again.';
    case 'asa_auth_failed':
      return 'Atlassian rejected the OAuth credentials for this Atlassian service account.';
    case 'invalid_scope':
      return 'Atlassian rejected the requested OAuth scope for this Atlassian service account.';
    case 'atlassian_timeout':
      return 'Timed out contacting Atlassian. Try again in a moment.';
    case 'atlassian_network_error':
      return 'Could not reach Atlassian over the network. Check hub connectivity and try again.';
    case 'atlassian_upstream_error':
      return 'Atlassian returned an upstream error. Try again in a moment.';
    default:
      return fallbackMessage || 'Jira link request failed.';
  }
}

export function formatSharedWithSummary(sharedWith: string[], hiddenCount: number): string | null {
  const names = Array.isArray(sharedWith) ? sharedWith.filter(Boolean) : [];
  const hidden = Math.max(0, Number.isFinite(hiddenCount) ? hiddenCount : 0);
  if (names.length === 0 && hidden === 0) return null;
  if (names.length === 0) {
    return `${hidden} other ${hidden === 1 ? 'project' : 'projects'}`;
  }
  const base = names.join(', ');
  return hidden > 0 ? `${base} (+${hidden} more)` : base;
}
