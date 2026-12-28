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
 * Manage Access dialog for Project Desktops (ptone/scion#12809).
 *
 * - Opens on Current participants, with Invite participant alongside.
 * - Owners and Hub admins may manage access while observing.
 * - Displays human display names and agent slugs only (never raw UUIDs).
 * - Uses one role selector (Viewer / Operator) per non-Owner participant.
 * - Keeps ownership strictly separate from that selector: a distinct, confirmed
 *   ownership action grants ownership (administration rights) or, only while
 *   the roster shows another Owner, demotes or removes an Owner. The Hub stays
 *   authoritative: 409 last_owner_required refreshes the roster, preserves the
 *   current Owner and never reports success.
 * - Previews effective outcomes for promotion, demotion, removal, and invites;
 *   rereads authoritative desktop state after every mutation and surfaces
 *   502 host_revocation_unconfirmed / 409 last_owner_required / 403 honestly.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { isDesktopOwner } from './delete-access.js';
import {
  formatActiveOperatorName,
  formatDesktopRole,
  formatPrincipalDisplayName,
  type DesktopApiErrorBody,
  type DesktopParticipant,
  type DesktopRole,
  type DesktopSummary,
} from './types.js';

export type ManageAccessTab = 'participants' | 'invite';

export interface EligibleProjectMember {
  principalId: string;
  principalKind: 'human' | 'agent';
  displayName: string;
}

interface ParsedAccessError {
  status: number;
  code: string;
  message: string;
}

interface PendingRoleChange {
  participant: DesktopParticipant;
  targetRole: 'viewer' | 'operator';
}

interface PendingOwnershipChange {
  participant: DesktopParticipant;
  action: 'grant' | 'demote';
}

/** Exact user-facing text for 409 last_owner_required (ptone/scion#12812). */
export const LAST_OWNER_REQUIRED_MESSAGE =
  'Assign another eligible owner before removing or changing this owner.';

interface MembersGroupItem {
  principalType?: string;
  principalId?: string;
  principalDisplayName?: string;
}

interface AgentListItem {
  id?: string;
  slug?: string;
  name?: string;
}

async function parseAccessApiError(res: Response, fallback: string): Promise<ParsedAccessError> {
  try {
    const body = (await res.json()) as DesktopApiErrorBody;
    return {
      status: res.status,
      code: body.error?.code ?? '',
      message: body.error?.message || fallback,
    };
  } catch {
    return { status: res.status, code: '', message: fallback };
  }
}

@customElement('scion-desktop-manage-access-dialog')
export class ScionDesktopManageAccessDialog extends LitElement {
  @property({ type: Boolean })
  open = false;

  @property({ type: String })
  projectId = '';

  @property({ type: Object })
  desktop: DesktopSummary | null = null;

  @property({ type: String })
  currentUserId = '';

  @property({ type: Boolean })
  isAdmin = false;

  @state() private activeTab: ManageAccessTab = 'participants';
  @state() private busy = false;
  @state() private feedbackError: ParsedAccessError | null = null;
  @state() private feedbackNotice: string | null = null;

  @state() private pendingRoleChange: PendingRoleChange | null = null;
  @state() private pendingRemoval: DesktopParticipant | null = null;
  @state() private pendingOwnershipChange: PendingOwnershipChange | null = null;

  @state() private eligibleMembers: EligibleProjectMember[] = [];
  @state() private membersLoading = false;
  @state() private membersError: string | null = null;
  @state() private selectedInviteKey = '';
  @state() private selectedInviteRole: 'viewer' | 'operator' = 'viewer';

  readonly _dialogKeyboard = new DialogKeyboardController(this);

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      sl-dialog::part(panel) {
        width: min(40rem, 94vw);
      }

      .tabs {
        display: flex;
        gap: 0.25rem;
        border-bottom: 1px solid var(--scion-border);
        margin-bottom: 1rem;
      }

      .tab-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.5rem 0.875rem;
        border: none;
        border-bottom: 2px solid transparent;
        background: transparent;
        color: var(--scion-text-muted);
        font: inherit;
        font-size: 0.875rem;
        font-weight: 500;
        cursor: pointer;
      }

      .tab-btn[aria-selected='true'] {
        color: var(--scion-primary-600);
        border-bottom-color: var(--scion-primary-600);
      }

      .tab-btn:focus-visible {
        outline: 2px solid var(--scion-primary-500);
        outline-offset: -2px;
        border-radius: var(--scion-radius);
      }

      .banner {
        display: flex;
        align-items: flex-start;
        gap: 0.5rem;
        padding: 0.625rem 0.875rem;
        margin-bottom: 0.875rem;
        border-radius: var(--scion-radius);
        font-size: 0.8125rem;
        border: 1px solid var(--scion-border);
        background: var(--scion-bg-subtle);
        color: var(--scion-text);
      }

      .banner.danger {
        background: var(--scion-danger-50);
        border-color: var(--scion-danger-200);
        color: var(--scion-danger-800);
      }

      .banner.warning {
        background: var(--scion-warning-50);
        border-color: var(--scion-warning-200);
        color: var(--scion-warning-800);
      }

      .banner.info {
        background: var(--scion-primary-50);
        border-color: var(--scion-primary-200);
        color: var(--scion-primary-800);
      }

      .banner.success {
        background: var(--scion-success-50);
        border-color: var(--scion-success-200);
        color: var(--scion-success-800);
      }

      .banner sl-icon {
        flex-shrink: 0;
        margin-top: 0.125rem;
      }

      .participant-rows {
        list-style: none;
        margin: 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
      }

      .participant-card {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        padding: 0.75rem 0.875rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }

      .participant-top {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
      }

      .participant-identity {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
        min-width: 0;
      }

      .participant-name-line {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .participant-meta-line {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .participant-controls {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-shrink: 0;
      }

      .role-select,
      .member-select {
        padding: 0.375rem 0.625rem;
        font: inherit;
        font-size: 0.8125rem;
        color: var(--scion-text);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }

      .role-select:focus-visible,
      .member-select:focus-visible {
        outline: 2px solid var(--scion-primary-500);
        outline-offset: 1px;
      }

      .owner-protected {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .preview-box {
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
        padding: 0.75rem 0.875rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-warning-200);
        background: var(--scion-warning-50);
        color: var(--scion-warning-800);
        font-size: 0.8125rem;
      }

      .preview-box.danger {
        border-color: var(--scion-danger-200);
        background: var(--scion-danger-50);
        color: var(--scion-danger-800);
      }

      .preview-box.info {
        border-color: var(--scion-primary-200);
        background: var(--scion-primary-50);
        color: var(--scion-primary-800);
      }

      .preview-actions {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
      }

      .invite-form {
        display: flex;
        flex-direction: column;
        gap: 0.875rem;
      }

      .field-group {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .field-label {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .field-help {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .dialog-footer {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
        margin-top: 1rem;
      }

      .empty-hint {
        padding: 1.25rem;
        text-align: center;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }
    `,
  ];

  override willUpdate(changed: PropertyValues): void {
    if (changed.has('open') && this.open) {
      this.activeTab = 'participants';
      this.feedbackError = null;
      this.feedbackNotice = null;
      this.pendingRoleChange = null;
      this.pendingRemoval = null;
      this.selectedInviteKey = '';
      this.selectedInviteRole = 'viewer';
      void this.loadEligibleMembers();
    }
  }

  private emitClose(): void {
    if (this.busy) return;
    this.dispatchEvent(new CustomEvent('manage-access-close', { bubbles: true, composed: true }));
  }

  private emitAccessChanged(): void {
    this.dispatchEvent(
      new CustomEvent('desktop-access-changed', { bubbles: true, composed: true })
    );
  }

  private async loadEligibleMembers(): Promise<void> {
    if (!this.projectId) return;
    this.membersLoading = true;
    this.membersError = null;
    try {
      const [membersRes, agentsRes] = await Promise.all([
        apiFetch(
          `/api/v1/projects/${encodeURIComponent(this.projectId)}/members?groupBy=principal&limit=500&offset=0`,
          { authErrors: 'caller' }
        ),
        apiFetch(`/api/v1/projects/${encodeURIComponent(this.projectId)}/agents`, {
          authErrors: 'caller',
        }).catch(() => null),
      ]);

      const found = new Map<string, EligibleProjectMember>();

      if (membersRes.ok) {
        const data = (await membersRes.json()) as { items?: MembersGroupItem[] };
        for (const item of data.items ?? []) {
          if (item.principalType !== 'user' || !item.principalId) continue;
          found.set(`human:${item.principalId}`, {
            principalId: item.principalId,
            principalKind: 'human',
            displayName: formatPrincipalDisplayName(item.principalDisplayName, 'human'),
          });
        }
      } else {
        const err = await parseAccessApiError(
          membersRes,
          `Unable to load project members (${membersRes.status})`
        );
        this.membersError = err.message;
      }

      if (agentsRes && agentsRes.ok) {
        const data = (await agentsRes.json()) as { agents?: AgentListItem[] };
        for (const ag of data.agents ?? []) {
          if (!ag.id) continue;
          found.set(`agent:${ag.id}`, {
            principalId: ag.id,
            principalKind: 'agent',
            displayName: formatPrincipalDisplayName(ag.slug || ag.name, 'agent'),
          });
        }
      }

      this.eligibleMembers = Array.from(found.values()).sort((a, b) =>
        a.displayName.localeCompare(b.displayName)
      );
    } catch (err) {
      this.membersError = err instanceof Error ? err.message : 'Unable to load project members';
      this.eligibleMembers = [];
    } finally {
      this.membersLoading = false;
    }
  }

  private getInvitableMembers(): EligibleProjectMember[] {
    const existingIds = new Set((this.desktop?.participants ?? []).map((p) => p.principal_id));
    const callerIsOwner = isDesktopOwner(this.currentUserId, this.desktop?.participants);
    return this.eligibleMembers.filter((m) => {
      if (existingIds.has(m.principalId)) return false;
      // Preserve admin self-enrollment prohibition when managing as non-owner admin.
      if (!callerIsOwner && m.principalKind === 'human' && m.principalId === this.currentUserId) {
        return false;
      }
      return true;
    });
  }

  private getParticipantActivity(p: DesktopParticipant): {
    label: string;
    variant: 'success' | 'warning' | 'neutral';
  } {
    if (
      this.desktop?.control_state === 'active' &&
      !this.desktop.control_paused &&
      this.desktop.active_operator_id === p.principal_id
    ) {
      return { label: 'Operating', variant: 'success' };
    }
    if (
      this.desktop?.control_state === 'transferring' &&
      this.desktop.pending_operator_id === p.principal_id
    ) {
      return { label: 'Transferring', variant: 'warning' };
    }
    if (p.principal_id === this.currentUserId) {
      return { label: 'Observing', variant: 'neutral' };
    }
    return { label: 'Not operating', variant: 'neutral' };
  }

  private formatErrorGuidance(err: ParsedAccessError): string {
    if (err.status === 502 || err.code === 'host_revocation_unconfirmed') {
      return `Enforcement pending on desktop host (${err.status}): ${err.message}`;
    }
    if (err.code === 'last_owner_required') {
      return LAST_OWNER_REQUIRED_MESSAGE;
    }
    if (err.status === 409) {
      return `Protected owner requirement: ${err.message}`;
    }
    if (err.status === 403) {
      return `Permission denied: ${err.message}`;
    }
    return err.message;
  }

  private describeRoleChangePreview(change: PendingRoleChange): {
    tone: 'info' | 'warning';
    text: string;
  } {
    const name = formatPrincipalDisplayName(
      change.participant.display_name,
      change.participant.principal_kind
    );
    if (change.targetRole === 'operator') {
      return {
        tone: 'info',
        text: `Promote ${name} to Operator. They will be able to watch and take control when free. Promotion never takes control automatically.`,
      };
    }

    const isDriving =
      this.desktop?.control_state === 'active' &&
      !this.desktop.control_paused &&
      this.desktop.active_operator_id === change.participant.principal_id;
    const otherDriving =
      this.desktop?.control_state === 'active' &&
      !this.desktop.control_paused &&
      Boolean(this.desktop.active_operator_id) &&
      this.desktop.active_operator_id !== change.participant.principal_id;

    if (isDriving) {
      return {
        tone: 'warning',
        text: `Demote ${name} to Viewer. Their input will be fenced immediately, held keys released, pending handoffs canceled, and control paused. Watch remains available.`,
      };
    }
    if (otherDriving && this.desktop) {
      const driverName = formatActiveOperatorName(this.desktop);
      return {
        tone: 'warning',
        text: `Demote ${name} to Viewer. Any pending handoffs or requests for ${name} will be canceled and input fenced. Watch remains available and ${driverName} will keep control.`,
      };
    }
    return {
      tone: 'warning',
      text: `Demote ${name} to Viewer. Any pending handoffs or requests for ${name} will be canceled and input fenced. Watch remains available.`,
    };
  }

  private handleRoleSelectChange(p: DesktopParticipant, nextRole: string): void {
    if (nextRole !== 'viewer' && nextRole !== 'operator') return;
    this.feedbackError = null;
    this.feedbackNotice = null;
    this.pendingRemoval = null;
    this.pendingOwnershipChange = null;
    if (nextRole === p.role) {
      this.pendingRoleChange = null;
      return;
    }
    this.pendingRoleChange = { participant: p, targetRole: nextRole };
  }

  private async confirmRoleChange(): Promise<void> {
    if (!this.desktop || !this.pendingRoleChange || this.busy) return;
    const { participant, targetRole } = this.pendingRoleChange;
    const name = formatPrincipalDisplayName(participant.display_name, participant.principal_kind);
    this.busy = true;
    this.feedbackError = null;
    this.feedbackNotice = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/participants`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            principal_id: participant.principal_id,
            principal_kind: participant.principal_kind,
            role: targetRole,
          }),
          authErrors: 'caller',
        }
      );
      if (!res.ok) {
        this.feedbackError = await parseAccessApiError(
          res,
          `Failed to update role (${res.status})`
        );
        this.emitAccessChanged();
        return;
      }
      this.pendingRoleChange = null;
      this.feedbackNotice = `Updated ${name} to ${formatDesktopRole(targetRole)}.`;
      this.emitAccessChanged();
    } catch (err) {
      this.feedbackError = {
        status: 0,
        code: 'network_error',
        message: err instanceof Error ? err.message : 'Failed to update role',
      };
    } finally {
      this.busy = false;
    }
  }

  private requestRemoveParticipant(p: DesktopParticipant): void {
    this.feedbackError = null;
    this.feedbackNotice = null;
    this.pendingRoleChange = null;
    this.pendingOwnershipChange = null;
    this.pendingRemoval = p;
  }

  /** True when the roster shows at least one other eligible Owner besides `p`. */
  private hasAnotherOwner(p: DesktopParticipant): boolean {
    return (this.desktop?.participants ?? []).some(
      (o) => o.role === 'owner' && o.principal_id !== p.principal_id
    );
  }

  private requestOwnershipChange(p: DesktopParticipant, action: 'grant' | 'demote'): void {
    this.feedbackError = null;
    this.feedbackNotice = null;
    this.pendingRoleChange = null;
    this.pendingRemoval = null;
    this.pendingOwnershipChange = { participant: p, action };
  }

  private describeOwnershipChange(change: PendingOwnershipChange): string {
    const name = formatPrincipalDisplayName(
      change.participant.display_name,
      change.participant.principal_kind
    );
    if (change.action === 'grant') {
      return `Grant ownership to ${name}. Ownership grants administration rights on this desktop: ${name} will be able to manage access, change roles, transfer ownership and delete the desktop. Granting ownership never takes or moves control.`;
    }
    return `Remove ownership from ${name}, who becomes an Operator. Ownership grants administration rights; ${name} will no longer be able to manage access or delete this desktop. Control is unaffected. The hub refuses this while ${name} is the only eligible owner.`;
  }

  /**
   * Applies a confirmed ownership change. A 409 last_owner_required answer
   * means the roster was stale: the roster is reread, the current Owner is
   * preserved as the hub reports it, and no success is shown.
   */
  private async confirmOwnershipChange(): Promise<void> {
    if (!this.desktop || !this.pendingOwnershipChange || this.busy) return;
    const { participant, action } = this.pendingOwnershipChange;
    const name = formatPrincipalDisplayName(participant.display_name, participant.principal_kind);
    const targetRole: DesktopRole = action === 'grant' ? 'owner' : 'operator';
    this.busy = true;
    this.feedbackError = null;
    this.feedbackNotice = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/participants`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            principal_id: participant.principal_id,
            principal_kind: participant.principal_kind,
            role: targetRole,
          }),
          authErrors: 'caller',
        }
      );
      if (!res.ok) {
        this.feedbackError = await parseAccessApiError(
          res,
          `Failed to change ownership (${res.status})`
        );
        this.pendingOwnershipChange = null;
        this.emitAccessChanged();
        return;
      }
      this.pendingOwnershipChange = null;
      this.feedbackNotice =
        action === 'grant'
          ? `Granted ownership to ${name}.`
          : `Removed ownership from ${name}; they are now an Operator.`;
      this.emitAccessChanged();
    } catch (err) {
      this.feedbackError = {
        status: 0,
        code: 'network_error',
        message: err instanceof Error ? err.message : 'Failed to change ownership',
      };
    } finally {
      this.busy = false;
    }
  }

  private async confirmRemoveParticipant(): Promise<void> {
    if (!this.desktop || !this.pendingRemoval || this.busy) return;
    const target = this.pendingRemoval;
    const name = formatPrincipalDisplayName(target.display_name, target.principal_kind);
    this.busy = true;
    this.feedbackError = null;
    this.feedbackNotice = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/participants/${encodeURIComponent(target.principal_id)}`,
        {
          method: 'DELETE',
          authErrors: 'caller',
        }
      );
      if (!res.ok) {
        this.feedbackError = await parseAccessApiError(
          res,
          `Failed to remove desktop access (${res.status})`
        );
        this.pendingRemoval = null;
        this.emitAccessChanged();
        return;
      }
      this.pendingRemoval = null;
      this.feedbackNotice = `Removed desktop access for ${name}.`;
      this.emitAccessChanged();
    } catch (err) {
      this.feedbackError = {
        status: 0,
        code: 'network_error',
        message: err instanceof Error ? err.message : 'Failed to remove desktop access',
      };
    } finally {
      this.busy = false;
    }
  }

  private getSelectedInviteMember(): EligibleProjectMember | undefined {
    if (!this.selectedInviteKey) return undefined;
    return this.getInvitableMembers().find(
      (m) => `${m.principalKind}:${m.principalId}` === this.selectedInviteKey
    );
  }

  private async handleInviteSubmit(e: Event): Promise<void> {
    e.preventDefault();
    if (!this.desktop || this.busy) return;
    const member = this.getSelectedInviteMember();
    if (!member) {
      this.feedbackError = {
        status: 400,
        code: 'invalid_input',
        message: 'Select an eligible project member to invite.',
      };
      return;
    }
    this.busy = true;
    this.feedbackError = null;
    this.feedbackNotice = null;
    try {
      const res = await apiFetch(
        `/api/v1/desktops/${encodeURIComponent(this.desktop.id)}/participants`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            principal_id: member.principalId,
            principal_kind: member.principalKind,
            role: this.selectedInviteRole,
          }),
          authErrors: 'caller',
        }
      );
      if (!res.ok) {
        this.feedbackError = await parseAccessApiError(
          res,
          `Failed to grant desktop access (${res.status})`
        );
        this.emitAccessChanged();
        return;
      }
      const roleLabel = formatDesktopRole(this.selectedInviteRole);
      this.selectedInviteKey = '';
      this.selectedInviteRole = 'viewer';
      this.activeTab = 'participants';
      this.feedbackNotice = `Granted ${member.displayName} desktop-only ${roleLabel} access.`;
      this.emitAccessChanged();
    } catch (err) {
      this.feedbackError = {
        status: 0,
        code: 'network_error',
        message: err instanceof Error ? err.message : 'Failed to grant desktop access',
      };
    } finally {
      this.busy = false;
    }
  }

  private renderParticipantsTab(): TemplateResult {
    const participants = this.desktop?.participants ?? [];
    const watchOnly = this.desktop?.watch_only === true;

    if (participants.length === 0) {
      return html`<div class="empty-hint">No participants on this desktop.</div>`;
    }

    return html`
      ${watchOnly
        ? html`
            <div class="banner info" role="status" data-testid="manage-access-watch-only-note">
              <sl-icon name="eye"></sl-icon>
              <span>
                This desktop is Watch only. Control prompts are disabled regardless of participant
                role.
              </span>
            </div>
          `
        : nothing}
      <ul class="participant-rows" data-testid="manage-access-participants-list">
        ${participants.map((p) => {
          const displayName = formatPrincipalDisplayName(p.display_name, p.principal_kind);
          const isOwner = p.role === 'owner';
          const isSelf = p.principal_id === this.currentUserId;
          const activity = this.getParticipantActivity(p);
          const rolePending =
            this.pendingRoleChange?.participant.principal_id === p.principal_id
              ? this.pendingRoleChange
              : null;
          const removePending = this.pendingRemoval?.principal_id === p.principal_id;
          const ownershipPending =
            this.pendingOwnershipChange?.participant.principal_id === p.principal_id
              ? this.pendingOwnershipChange
              : null;
          const selectedValue: DesktopRole = rolePending ? rolePending.targetRole : p.role;

          return html`
            <li
              class="participant-card"
              data-testid="manage-access-participant-row"
              data-principal-kind=${p.principal_kind}
            >
              <div class="participant-top">
                <div class="participant-identity">
                  <span class="participant-name-line">
                    <sl-icon name=${p.principal_kind === 'agent' ? 'robot' : 'person'}></sl-icon>
                    <span data-testid="manage-access-participant-name">${displayName}</span>
                    ${isSelf ? html`<sl-badge variant="neutral">You</sl-badge>` : nothing}
                  </span>
                  <span class="participant-meta-line">
                    <sl-badge variant="neutral" data-testid="manage-access-participant-role">
                      ${formatDesktopRole(p.role)}
                    </sl-badge>
                    <sl-badge
                      variant=${activity.variant}
                      data-testid="manage-access-participant-activity"
                    >
                      ${activity.label}
                    </sl-badge>
                  </span>
                </div>

                <div class="participant-controls">
                  ${isOwner
                    ? this.hasAnotherOwner(p)
                      ? html`
                          <sl-button
                            size="small"
                            variant="default"
                            data-testid="manage-access-demote-owner-btn"
                            ?disabled=${this.busy}
                            @click=${(): void => this.requestOwnershipChange(p, 'demote')}
                          >
                            <sl-icon slot="prefix" name="shield-x"></sl-icon>
                            Remove ownership
                          </sl-button>
                          <sl-button
                            size="small"
                            variant="danger"
                            outline
                            data-testid="manage-access-remove-btn"
                            ?disabled=${this.busy}
                            @click=${(): void => this.requestRemoveParticipant(p)}
                          >
                            <sl-icon slot="prefix" name="trash"></sl-icon>
                            Remove
                          </sl-button>
                        `
                      : html`
                          <span
                            class="owner-protected"
                            data-testid="manage-access-owner-protected"
                            title=${LAST_OWNER_REQUIRED_MESSAGE}
                          >
                            <sl-icon name="shield-lock"></sl-icon>
                            Protected owner
                          </span>
                        `
                    : html`
                        <select
                          class="role-select"
                          aria-label=${`Desktop role for ${displayName}`}
                          data-testid="manage-access-role-select"
                          .value=${selectedValue}
                          ?disabled=${this.busy}
                          @change=${(e: Event): void => {
                            this.handleRoleSelectChange(p, (e.target as HTMLSelectElement).value);
                          }}
                        >
                          <option value="viewer" ?selected=${selectedValue === 'viewer'}>
                            Viewer (observes)
                          </option>
                          <option value="operator" ?selected=${selectedValue === 'operator'}>
                            Operator (observes &amp; can operate)
                          </option>
                        </select>

                        ${p.principal_kind === 'human'
                          ? html`
                              <sl-button
                                size="small"
                                variant="default"
                                data-testid="manage-access-grant-owner-btn"
                                ?disabled=${this.busy}
                                @click=${(): void => this.requestOwnershipChange(p, 'grant')}
                              >
                                <sl-icon slot="prefix" name="shield-check"></sl-icon>
                                Make owner
                              </sl-button>
                            `
                          : nothing}

                        <sl-button
                          size="small"
                          variant="danger"
                          outline
                          data-testid="manage-access-remove-btn"
                          ?disabled=${this.busy}
                          @click=${(): void => this.requestRemoveParticipant(p)}
                        >
                          <sl-icon slot="prefix" name="trash"></sl-icon>
                          Remove
                        </sl-button>
                      `}
                </div>
              </div>

              ${ownershipPending
                ? html`
                    <div
                      class="preview-box ${ownershipPending.action === 'grant'
                        ? 'info'
                        : 'warning'}"
                      role="alert"
                      data-testid="manage-access-ownership-confirm"
                      data-ownership-action=${ownershipPending.action}
                    >
                      <span>${this.describeOwnershipChange(ownershipPending)}</span>
                      <div class="preview-actions">
                        <sl-button
                          size="small"
                          variant="default"
                          ?disabled=${this.busy}
                          @click=${(): void => {
                            this.pendingOwnershipChange = null;
                          }}
                        >
                          Cancel
                        </sl-button>
                        <sl-button
                          size="small"
                          variant=${ownershipPending.action === 'grant' ? 'primary' : 'warning'}
                          data-testid="manage-access-ownership-confirm-btn"
                          ?loading=${this.busy}
                          @click=${(): void => {
                            void this.confirmOwnershipChange();
                          }}
                        >
                          ${ownershipPending.action === 'grant'
                            ? 'Grant ownership'
                            : 'Remove ownership'}
                        </sl-button>
                      </div>
                    </div>
                  `
                : nothing}
              ${rolePending
                ? (() => {
                    const preview = this.describeRoleChangePreview(rolePending);
                    return html`
                      <div
                        class="preview-box ${preview.tone}"
                        role="status"
                        data-testid="manage-access-role-preview"
                      >
                        <span>${preview.text}</span>
                        <div class="preview-actions">
                          <sl-button
                            size="small"
                            variant="default"
                            ?disabled=${this.busy}
                            @click=${(): void => {
                              this.pendingRoleChange = null;
                            }}
                          >
                            Cancel
                          </sl-button>
                          <sl-button
                            size="small"
                            variant=${rolePending.targetRole === 'viewer' ? 'warning' : 'primary'}
                            data-testid="manage-access-role-confirm-btn"
                            ?loading=${this.busy}
                            @click=${(): void => {
                              void this.confirmRoleChange();
                            }}
                          >
                            Confirm ${formatDesktopRole(rolePending.targetRole)}
                          </sl-button>
                        </div>
                      </div>
                    `;
                  })()
                : nothing}
              ${removePending
                ? html`
                    <div
                      class="preview-box danger"
                      role="alert"
                      data-testid="manage-access-remove-confirm"
                    >
                      <span>
                        Remove desktop access for <strong>${displayName}</strong>? This disconnects
                        all of their open views on this desktop without changing project or
                        conversation
                        membership.${activity.label === 'Operating'
                          ? ' Active control will be paused.'
                          : ''}
                      </span>
                      <div class="preview-actions">
                        <sl-button
                          size="small"
                          variant="default"
                          ?disabled=${this.busy}
                          @click=${(): void => {
                            this.pendingRemoval = null;
                          }}
                        >
                          Cancel
                        </sl-button>
                        <sl-button
                          size="small"
                          variant="danger"
                          data-testid="manage-access-remove-confirm-btn"
                          ?loading=${this.busy}
                          @click=${(): void => {
                            void this.confirmRemoveParticipant();
                          }}
                        >
                          Remove desktop access
                        </sl-button>
                      </div>
                    </div>
                  `
                : nothing}
            </li>
          `;
        })}
      </ul>
    `;
  }

  private renderInviteTab(): TemplateResult {
    const invitable = this.getInvitableMembers();
    const selectedMember = this.getSelectedInviteMember();

    return html`
      <div class="banner info" data-testid="manage-access-invite-scope-note">
        <sl-icon name="info-circle"></sl-icon>
        <span>
          Desktop-only access: inviting a project member grants access to this desktop only and does
          not change project roles or conversation membership.
        </span>
      </div>

      ${this.membersError
        ? html`
            <div class="banner danger" role="alert" data-testid="manage-access-members-error">
              <sl-icon name="exclamation-triangle"></sl-icon>
              <span>${this.membersError}</span>
            </div>
          `
        : nothing}
      ${this.membersLoading
        ? html`
            <div class="empty-hint" data-testid="manage-access-members-loading">
              <sl-spinner></sl-spinner> Loading eligible project members…
            </div>
          `
        : invitable.length === 0
          ? html`
              <div class="empty-hint" data-testid="manage-access-no-invitable">
                All eligible project members already have access to this desktop.
              </div>
            `
          : html`
              <form
                class="invite-form"
                @submit=${(e: Event): void => {
                  void this.handleInviteSubmit(e);
                }}
              >
                <div class="field-group">
                  <label class="field-label" for="invite-member-select">
                    Eligible project member
                  </label>
                  <select
                    id="invite-member-select"
                    class="member-select"
                    data-testid="manage-access-invite-member-select"
                    .value=${this.selectedInviteKey}
                    ?disabled=${this.busy}
                    @change=${(e: Event): void => {
                      this.selectedInviteKey = (e.target as HTMLSelectElement).value;
                      this.feedbackError = null;
                    }}
                  >
                    <option value="" ?selected=${this.selectedInviteKey === ''}>
                      Select a project member…
                    </option>
                    ${invitable.map((m) => {
                      const key = `${m.principalKind}:${m.principalId}`;
                      return html`
                        <option value=${key} ?selected=${this.selectedInviteKey === key}>
                          ${m.displayName} (${m.principalKind === 'agent' ? 'Agent' : 'Member'})
                        </option>
                      `;
                    })}
                  </select>
                </div>

                <div class="field-group">
                  <label class="field-label" for="invite-role-select">Desktop role</label>
                  <select
                    id="invite-role-select"
                    class="role-select"
                    data-testid="manage-access-invite-role-select"
                    .value=${this.selectedInviteRole}
                    ?disabled=${this.busy}
                    @change=${(e: Event): void => {
                      const val = (e.target as HTMLSelectElement).value;
                      if (val === 'viewer' || val === 'operator') {
                        this.selectedInviteRole = val;
                      }
                    }}
                  >
                    <option value="viewer" ?selected=${this.selectedInviteRole === 'viewer'}>
                      Viewer — observes only (default)
                    </option>
                    <option value="operator" ?selected=${this.selectedInviteRole === 'operator'}>
                      Operator — observes and can operate
                    </option>
                  </select>
                  <span class="field-help">
                    Ownership is a separate action on Current participants. Inviting never transfers
                    active control.
                  </span>
                </div>

                ${selectedMember
                  ? html`
                      <div
                        class="preview-box info"
                        role="status"
                        data-testid="manage-access-invite-preview"
                      >
                        <span>
                          ${this.selectedInviteRole === 'operator'
                            ? `Grant ${selectedMember.displayName} desktop-only Operator access. They will be able to watch and take control when free (inviting never takes control). Project and conversation membership will not change.`
                            : `Grant ${selectedMember.displayName} desktop-only Viewer access. They will be able to watch this desktop without operating it. Project and conversation membership will not change.`}
                        </span>
                      </div>
                    `
                  : nothing}

                <div class="preview-actions">
                  <sl-button
                    size="small"
                    variant="primary"
                    type="submit"
                    data-testid="manage-access-invite-submit-btn"
                    ?disabled=${!selectedMember || this.busy}
                    ?loading=${this.busy}
                  >
                    <sl-icon slot="prefix" name="person-plus"></sl-icon>
                    Grant desktop access
                  </sl-button>
                </div>
              </form>
            `}
    `;
  }

  override render(): TemplateResult {
    const participantCount = this.desktop?.participants?.length ?? 0;

    return html`
      <sl-dialog
        label="Manage access"
        data-testid="desktop-manage-access-dialog"
        ?open=${this.open}
        @sl-hide=${(e: Event): void => {
          if (e.target !== e.currentTarget) return;
          this.emitClose();
        }}
      >
        <div class="tabs" role="tablist" aria-label="Manage access sections">
          <button
            type="button"
            role="tab"
            class="tab-btn"
            data-testid="manage-access-tab-participants"
            aria-selected=${String(this.activeTab === 'participants')}
            @click=${(): void => {
              this.activeTab = 'participants';
              this.feedbackError = null;
            }}
          >
            <sl-icon name="people"></sl-icon>
            Current participants (${participantCount})
          </button>
          <button
            type="button"
            role="tab"
            class="tab-btn"
            data-testid="manage-access-tab-invite"
            aria-selected=${String(this.activeTab === 'invite')}
            @click=${(): void => {
              this.activeTab = 'invite';
              this.feedbackError = null;
              this.pendingRoleChange = null;
              this.pendingRemoval = null;
              if (this.eligibleMembers.length === 0 && !this.membersLoading) {
                void this.loadEligibleMembers();
              }
            }}
          >
            <sl-icon name="person-plus"></sl-icon>
            Invite participant
          </button>
        </div>

        ${this.feedbackError
          ? html`
              <div
                class="banner ${this.feedbackError.status === 502 ? 'warning' : 'danger'}"
                role="alert"
                data-testid="manage-access-error"
                data-error-status=${String(this.feedbackError.status)}
                data-error-code=${this.feedbackError.code}
              >
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.formatErrorGuidance(this.feedbackError)}</span>
              </div>
            `
          : nothing}
        ${this.feedbackNotice
          ? html`
              <div class="banner success" role="status" data-testid="manage-access-notice">
                <sl-icon name="check-circle"></sl-icon>
                <span>${this.feedbackNotice}</span>
              </div>
            `
          : nothing}

        <div role="tabpanel">
          ${this.activeTab === 'participants'
            ? this.renderParticipantsTab()
            : this.renderInviteTab()}
        </div>

        <div class="dialog-footer">
          <sl-button
            size="small"
            variant="default"
            data-testid="manage-access-close-btn"
            ?disabled=${this.busy}
            @click=${(): void => this.emitClose()}
          >
            Close
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-desktop-manage-access-dialog': ScionDesktopManageAccessDialog;
  }
}
