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
  JiraBindingState,
  JiraLinkState,
  JiraLinkStatus,
  JiraProjectBinding,
  JiraServiceAccount,
  JiraServiceAccountState,
} from '../admin/admin-jira-types.js';

export const WRITE_JIRA_WORK_SCOPE = 'write:jira-work';

export const PREVIOUS_SITE_BINDING_GUIDANCE =
  'This binding was verified on a previous Jira site. Re-add the key to re-verify it on the current site, or remove it.';

export const REPROOF_REQUIRED_BINDING_GUIDANCE =
  'Not yet verified with the currently assigned Atlassian service account — click Verify (or re-add the key).';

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
  variant: 'success' | 'warning' | 'danger' | 'neutral';
  label: string;
  message: string;
}

export function getBindingLastErrorCode(
  binding: JiraProjectBinding,
  status?: JiraLinkStatus | null
): string | null {
  if (binding.last_error_code) return binding.last_error_code;
  if (binding.error_code) return binding.error_code;
  const fromMap = status?.bindings?.[binding.jira_project_id];
  return fromMap || null;
}

export function getEffectiveBindingState(
  binding: JiraProjectBinding,
  status?: JiraLinkStatus | null
): JiraBindingState {
  if (
    binding.state === 'site_mismatch' ||
    binding.state === 'reproof_required' ||
    binding.state === 'proof_failed' ||
    binding.state === 'ok'
  ) {
    return binding.state;
  }
  if (binding.site_mismatch) return 'site_mismatch';
  if (getBindingLastErrorCode(binding, status)) return 'proof_failed';
  return 'ok';
}

export function getBindingErrorCode(
  binding: JiraProjectBinding,
  status?: JiraLinkStatus | null
): string | null {
  const state = getEffectiveBindingState(binding, status);
  if (state === 'site_mismatch') return 'site_mismatch';
  const err = getBindingLastErrorCode(binding, status);
  if (err) return err;
  if (state === 'reproof_required') return 'reproof_required';
  if (state === 'proof_failed') return 'proof_failed';
  return null;
}

export function getEffectiveJiraLinkPill(
  linkState?: JiraLinkState | null,
  asaState?: JiraServiceAccountState | null,
  bindings?: JiraProjectBinding[] | null,
  status?: JiraLinkStatus | null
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
    case 'no_bindings':
      return {
        stateKey: 'no_bindings',
        variant: 'neutral',
        label: 'No bindings',
        message:
          'Linked to an Atlassian service account, but no Jira projects are bound yet. Add a Jira project key to bind one.',
      };
    case 'ok': {
      const list = Array.isArray(bindings) ? bindings : [];
      if (list.length > 0) {
        const okCount = list.filter((b) => getEffectiveBindingState(b, status) === 'ok').length;
        if (okCount < list.length) {
          return {
            stateKey: 'ok',
            variant: 'success',
            label: 'OK',
            message: `${okCount} of ${list.length} bindings verified on the current site.`,
          };
        }
      }
      return {
        stateKey: 'ok',
        variant: 'success',
        label: 'OK',
        message: 'Linked and bound Jira projects are verified on the current site.',
      };
    }
    case 'reproof_required':
      return {
        stateKey: 'reproof_required',
        variant: 'warning',
        label: 'Re-proof required',
        message:
          'Bindings have not yet been verified with the currently assigned Atlassian service account. Click Verify (or re-add the Jira project keys).',
      };
    case 'proof_failed':
      return {
        stateKey: 'proof_failed',
        variant: 'danger',
        label: 'Proof failed',
        message:
          'One or more bound Jira projects are not visible to the assigned Atlassian service account. Grant the Atlassian service account a role in Jira or remove the affected bindings, then run Verify.',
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

export function formatJiraBindingError(code: string): string {
  switch (code) {
    case 'jira_project_not_visible':
      return 'Not visible to the assigned Atlassian service account';
    case 'site_mismatch':
      return PREVIOUS_SITE_BINDING_GUIDANCE;
    case 'reproof_required':
      return REPROOF_REQUIRED_BINDING_GUIDANCE;
    case 'asa_auth_failed':
      return 'Atlassian service account authentication failed';
    default:
      return code;
  }
}

export interface JiraLinkApiErrorDetails {
  jira_project_key?: string;
  existing_jira_project_key?: string;
  existing_key?: string;
  cloud_id?: string;
}

export function formatJiraLinkApiError(
  code?: string,
  fallbackMessage?: string,
  details?: JiraLinkApiErrorDetails,
  context?: { newKey?: string }
): string {
  switch (code) {
    case 'previous_site_binding_conflict': {
      const oldKey =
        details?.jira_project_key || details?.existing_jira_project_key || details?.existing_key;
      const newKey = context?.newKey;
      if (oldKey && newKey) {
        return `Jira project ${newKey} has the same project ID as ${oldKey}, which was bound on the previous Jira site. Remove ${oldKey} first, then add ${newKey}.`;
      }
      if (oldKey) {
        return `This Jira project has the same project ID as ${oldKey}, which was bound on the previous Jira site. Remove ${oldKey} first, then try again.`;
      }
      return (
        fallbackMessage ||
        'This Jira project has the same project ID as a binding from the previous Jira site. Remove the previous-site binding first, then try again.'
      );
    }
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
