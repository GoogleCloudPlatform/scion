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
 * Project settings page component
 *
 * Displays project-scoped templates, environment variables, secrets, and danger-zone actions (delete).
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type {
  PageData,
  Project,
  ProjectTemplateOverride,
  Template,
  RuntimeBroker,
  BrokerProfile,
  GCPServiceAccount,
  GCPServiceAccountProfileMapping,
  GCPServiceAccountStatus,
  PreStartHook,
  PreStartHookSummary,
  CrossProjectInboundPolicy,
  ProjectMessagingPolicy,
} from '../../shared/types.js';
import { can, canAny } from '../../shared/types.js';
import { current, projectTrail, projectsRoot, type Named } from '../../client/crumbs.js';
import { brokerPolicyStyles, renderPolicyBlockedTag } from '../shared/broker-policy-badges.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { projectDisplayName, projectLabelNow } from '../../client/project-label.js';
import '../shared/breadcrumb.js';
import { readSettingsSaveError, type SettingsConflict } from '../../shared/settings-save-errors.js';
import { projectVisitorsVisible } from '../../shared/project-visitors.js';
import { isBrokerKubernetesOnly } from '../../shared/runtime-kind.js';
import { KUBERNETES_BLOCK_HINT } from '../../shared/gcp-identity-state.js';
import { projectServiceAccountListUrl } from '../../shared/gcp-sa-assign-status.js';
import { saDetailPath, saStatusUrl } from '../../shared/gcp-service-account-urls.js';
import {
  BROKER_DEFAULTS_FIELD,
  brokerCollectionProblem,
  brokerErrorsFromBody,
  brokerMapFromRows,
  brokerOptionsForRow,
  brokerRowProblem,
  brokerRowsFromMap,
  brokersMissingDefault,
  effectiveIdentityForBroker,
  isBrokerDefaultMessage,
  knownFlatBrokers,
  sameBrokerMap,
  serviceAccountOptionsForBroker,
  splitBrokerWarnings,
  type BrokerDefaultRow,
  type BrokerEffectiveIdentity,
  type BrokerMessages,
  type KnownFlatBroker,
} from '../../shared/gcp-broker-defaults.js';
import {
  PROFILE_DEFAULTS_FIELD,
  effectiveIdentityForProfile,
  knownProfiles,
  mapFromRows,
  profileErrorsFromBody,
  profileOptionsForRow,
  profilesMissingDefault,
  rowProblem,
  rowsFromMap,
  sameProfileMap,
  serviceAccountOptionsForProfile,
  splitProfileWarnings,
  type EffectiveIdentity,
  type KnownProfile,
  type ProfileDefaultRow,
  type ProfileMessages,
} from '../../shared/gcp-profile-defaults.js';
import {
  MAX_TEMPLATE_OVERRIDES,
  TEMPLATE_OVERRIDES_FIELD,
  normalizeTemplateSlug,
  sameTemplateOverrideMap,
  templateOverrideCollectionProblem,
  templateOverrideMapFromRows,
  templateOverrideModelMismatchHint,
  templateOverrideRowProblem,
  templateOverrideRowsFromMap,
  type TemplateOverrideModelSelection,
  type TemplateOverrideRow,
} from '../../shared/template-overrides.js';
import {
  accessConstraintsEnabled,
  FEATURE_FLAGS_CHANGED_EVENT,
  projectSshKeyEnabled,
  projectTemplateOverridesEnabled,
  scmMultiProviderEnabled,
  tokenBudgetsEnabled,
  trajectoryCaptureEnabled,
} from '../../utils/feature-flags.js';
import { detectScmProvider, scmProviderIcon } from '../../shared/scm.js';
import {
  projectRemoteTransport,
  resolveProjectCloneUrl,
  type UpdateProjectGitRemoteResponse,
} from '../../client/git-remote.js';
import type { UsageBudgetEntry, UsageBudgetsResponse } from '../../shared/usage-budgets.js';
import { normalizeModelAlias } from '../../shared/model-utils.js';
import { KNOWN_HARNESS_NAMES, harnessDisplayName } from '../../shared/harness-utils.js';
import type { AccessBoundarySummary } from '../../shared/access-boundaries.js';
import type { BoundarySummaryGroup } from '../shared/boundary-summary-notice.js';
import { apiFetch, apiFetchAllPages, extractApiError } from '../../client/api.js';
import { stateManager } from '../../client/state.js';
import { getPublicSettings } from '../../client/server-feature-flags.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import '../shared/boundary-summary-notice.js';
import '../shared/env-var-list.js';
import '../shared/secret-list.js';
import '../shared/shared-dir-list.js';
import '../shared/project-members-editor.js';
import '../shared/project-visitors-editor.js';
import '../shared/gcp-service-account-list.js';
import type { SAListChangedDetail } from '../shared/gcp-service-account-list.js';
import '../shared/scheduled-event-list.js';
import '../shared/subscription-manager.js';
import '../shared/schedule-list.js';
import '../shared/resource-list.js';
import '../shared/resource-import.js';
import '../shared/injected-skills-panel.js';
import '../shared/pre-start-hook-list.js';
import '../shared/token-budgets-panel.js';
import '../shared/project-git-remote-dialog.js';
import type {
  ProjectRemoteUpdatedDetail,
  ScionProjectGitRemoteDialog,
} from '../shared/project-git-remote-dialog.js';
import {
  fetchProjectGitHub,
  getProjectGitHubVisibility,
  setProjectGitHubVisibility,
} from '../../client/project-github.js';
import { showToast } from '../../utils/toast.js';
import { copyToClipboard, showCopyFailedToast } from '../../utils/clipboard.js';
import { showConfirm } from '../shared/confirm-dialog.js';
import { formatRelative } from '../../utils/time.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { navigateTo, replaceSearch } from '../../client/navigation.js';
import {
  leaveVisibility,
  PROJECT_NO_ACCESS_MESSAGE,
  PROJECT_NO_ACCESS_TITLE,
} from '../../client/project-leave.js';
import '../shared/project-leave-dialog.js';
import type { ProjectLeftDetail, ScionProjectLeaveDialog } from '../shared/project-leave-dialog.js';
import type { ScionProjectMembersEditor } from '../shared/project-members-editor.js';
import { visibleInterval } from '../../client/visible-interval.js';

interface ProjectResourceSpec {
  requests?: { cpu?: string | undefined; memory?: string | undefined };
  limits?: { cpu?: string | undefined; memory?: string | undefined };
  disk?: string;
}

interface TrajectoryCapturePolicyStatus {
  policy: 'full' | 'metadata_only' | 'off';
  enforced_by_hub: boolean;
}

interface ProjectSettings {
  defaultTemplate?: string | undefined;
  defaultHarnessConfig?: string | undefined;
  defaultHarnessAuth?: string | undefined;
  telemetryEnabled?: boolean | null | undefined;
  trajectoryCapture?: string | undefined;
  trajectory_capture?: TrajectoryCapturePolicyStatus | undefined;
  usageUnmeasuredPolicy?: string | undefined;
  autoExposePortsEnabled?: boolean | null | undefined;
  activeProfile?: string | undefined;
  /** null clears (inherit), 0 is Unlimited, n >= 1 a limit. */
  defaultMaxTurns?: number | null | undefined;
  defaultMaxModelCalls?: number | null | undefined;
  defaultMaxDuration?: string | undefined;
  defaultResources?: ProjectResourceSpec | undefined;
  defaultGCPIdentityMode?: string | undefined;
  defaultGCPIdentityServiceAccountID?: string | undefined;
  defaultGCPIdentityServiceAccountIDByProfile?: Record<string, string> | undefined;
  defaultGCPIdentityServiceAccountIDByBroker?: Record<string, string> | undefined;
  defaultModel?: string | undefined;
  defaultThinkingLevel?: number | null | undefined;
  templateOverrides?: Record<string, ProjectTemplateOverride> | undefined;
  maxAgentRole?: string | undefined;
  defaultAgentRole?: string | undefined;
  revision?: number | undefined;
  expected_revision?: number | undefined;
}

/**
 * The tooltip of the hub fallback indicator (ptone/scion#3925). The hub
 * value is the last fallback, not the value an agent is sure to get: a
 * template or harness config can set its own, which wins, so the page never
 * calls it the value in effect.
 */
export function hubFallbackTooltip(displayValue: string): string {
  return `Hub fallback: ${displayValue}. A template or harness config can set its own value, which wins over it.`;
}

/** The tooltip when the hub does not report its fallback (hubDefault "unknown"). */
export const HUB_FALLBACK_UNKNOWN_TOOLTIP =
  'This hub could not report its fallback for this setting; it may still have one. A template or harness config can also set its own value.';

interface ResolvedHubSetting {
  projectSet: boolean;
  projectValue: string | null;
  hubDefault: 'present' | 'absent' | 'unknown';
  hubValue: any;
  ceiling?: number | string | null;
  lockedBy?: string | null;
  effective?: unknown;
  storedValue?: unknown;
}

interface ResolvedProjectSettings {
  project: ProjectSettings;
  settings: Record<string, ResolvedHubSetting>;
  revision?: number | undefined;
}

interface HarnessConfigEntry {
  id: string;
  name: string;
  slug: string;
  displayName?: string;
  harness: string;
  scope: string;
}

interface RuntimeBrokerWithProvider extends RuntimeBroker {
  localPath?: string;
}

/** A stored project count limit as page state: null (inherit), 0 or n. */
export function countLimitOrNull(v: number | null | undefined): number | null {
  return typeof v === 'number' && Number.isInteger(v) && v >= 0 ? v : null;
}

/** Whether a settings PUT warning is about the default count limits. */
export function isCountLimitWarning(w: string): boolean {
  return /^(defaultMaxTurns|defaultMaxModelCalls)\b/.test(w);
}

/** isCountLimitWarning for a warning of unknown type: only a string can be one. */
function isCountLimitWarningValue(w: unknown): w is string {
  return typeof w === 'string' && isCountLimitWarning(w);
}

/**
 * The number input's text as a count limit. Empty is Inherit (null); a
 * positive integer is a limit; anything else is an error and changes
 * nothing, so a typo never clears a stored limit.
 */
export function parseCountLimitInput(text: string): { value: number | null; error?: string } {
  const t = text.trim();
  if (t === '') return { value: null };
  if (/^[1-9]\d*$/.test(t)) return { value: parseInt(t, 10) };
  if (/^0+$/.test(t)) {
    return { value: null, error: 'For no limit, tick Unlimited; a limit must be greater than 0.' };
  }
  return { value: null, error: 'Must be a whole number greater than 0, or Unlimited.' };
}

const LABEL_DEFAULT_BRANCH = 'scion.dev/default-branch';
const MAX_PROJECT_SLUG_LENGTH = 63;

/**
 * Derive a project slug the same way the hub's api.Slugify does: strip accents,
 * lowercase, collapse non-alphanumerics to single hyphens, trim hyphens and
 * cap the length at MAX_PROJECT_SLUG_LENGTH.
 */
export function slugifyProjectName(raw: string): string {
  return raw
    .normalize('NFD')
    .replace(/\p{Mn}/gu, '')
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, MAX_PROJECT_SLUG_LENGTH)
    .replace(/-+$/, '');
}

/**
 * Client-side validation for project name edits mirroring CLI `scion project rename`.
 */
export function validateProjectNameInput(raw: string): string | null {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return 'Project name cannot be empty.';
  }
  if (slugifyProjectName(trimmed) === '') {
    return 'Project name must contain at least one letter or digit.';
  }
  return null;
}

/**
 * Client-side validation for scion.dev/default-branch mirroring pkg/gitref.ValidBranch.
 * Empty/whitespace-only input is valid and clears the label back to the implicit "main" fallback.
 */
export function validateDefaultBranchInput(raw: string): string | null {
  const name = raw.trim();
  if (name === '') return null;
  if (name.length > 200) {
    return 'Branch name must be 200 characters or fewer.';
  }
  if (name.includes('..')) {
    return "Branch name cannot contain '..'.";
  }
  if (name.includes('@{')) {
    return "Branch name cannot contain '@{'.";
  }
  if (name.includes('//')) {
    return "Branch name cannot contain '//'.";
  }
  if (!/^[A-Za-z0-9]/.test(name)) {
    return 'Branch name must start with a letter or digit.';
  }
  if (/[^A-Za-z0-9._/-]/.test(name)) {
    return "Branch name may only contain letters, digits, '.', '_', '/', and '-'.";
  }
  if (name.endsWith('/') || name.endsWith('.') || name.endsWith('.lock')) {
    return "Branch name cannot end with '/', '.', or '.lock'.";
  }
  for (const part of name.split('/')) {
    if (part.startsWith('.') || part.endsWith('.lock')) {
      return "Path components cannot start with '.' or end with '.lock'.";
    }
  }
  if (name === 'HEAD') {
    return "'HEAD' is reserved and cannot be used as a branch name.";
  }
  if (/^[0-9a-fA-F]{40}$|^[0-9a-fA-F]{64}$/.test(name)) {
    return 'A 40- or 64-character hex string is ambiguous with a commit hash.';
  }
  return null;
}

@customElement('scion-page-project-settings')
export class ScionPageProjectSettings extends LitElement {
  /** Re-renders absolute times when the display timezone changes. */
  readonly _zone = new DisplayZoneController(this);

  @property({ type: Object })
  pageData: PageData | null = null;

  @property({ type: String })
  projectId = '';

  @state()
  private loading = true;

  @state()
  private project: Project | null = null;

  @state()
  private error: string | null = null;

  /**
   * The project answered 404: it is gone, or the user no longer has access
   * (left it, or was removed). Rendered as a no-access state.
   */
  @state()
  private noAccess = false;

  /**
   * `?transfer=1`: open the members editor's transfer ownership dialog once
   * loaded. Cleared after that first open, so it never opens again.
   */
  @state()
  private openTransferOnLoad = false;

  /**
   * `?action=change-remote`: open the change git remote dialog once loaded.
   * Cleared after that first open, so a reload or Back does not re-open it.
   */
  @state()
  private openChangeRemoteOnLoad = false;

  @state()
  private remoteUpdatedResult: UpdateProjectGitRemoteResponse | null = null;

  @state()
  private copiedNextStepsCmd = false;

  private nextStepsCopiedTimer: ReturnType<typeof setTimeout> | null = null;

  private pendingSecretPrefill: {
    key: string;
    type?: string;
    target?: string;
    description?: string;
  } | null = null;

  private pendingEnvVarPrefill: {
    key: string;
    description?: string;
    sensitive: boolean;
  } | null = null;

  @state()
  private deleteLoading = false;

  @state()
  private settings: ProjectSettings = {};

  @state()
  private settingsLoading = true;

  @state()
  private settingsSaving = false;

  @state()
  private settingsError: string | null = null;

  @state()
  private settingsSuccess: string | null = null;

  @state()
  private projectNameInput = '';

  @state()
  private projectNameSaving = false;

  @state()
  private projectNameError: string | null = null;

  @state()
  private projectNameSuccess: string | null = null;

  @state()
  private defaultBranchInput = '';

  @state()
  private defaultBranchSaving = false;

  @state()
  private defaultBranchError: string | null = null;

  @state()
  private defaultBranchSuccess: string | null = null;

  @state()
  private settingsRevision: number | null = null;

  @state()
  private settingsConflict: { message: string; conflicted: SettingsConflict[] } | null = null;

  @state()
  private activeConfigTab = 'general';

  @state()
  private activeResourcesTab = 'env-vars';

  @state()
  private activeMembersTab = 'members';

  @state()
  private activeSchedulesTab = 'events';

  /** Active hub-scoped pre-start hook, used for the "inherited from hub" banner. */
  @state()
  private hubHook: PreStartHookSummary | null = null;

  @state()
  private dropdownTemplates: Template[] = [];

  /** The Default Template list failed to load (the saved value is kept). */
  @state()
  private dropdownTemplatesLoadFailed = false;

  @state()
  private harnessConfigs: HarnessConfigEntry[] = [];

  @state()
  private configDefaultTemplate = '';

  @state()
  private configDefaultHarnessConfig = '';

  @state()
  private configDefaultHarnessAuth = '';

  @state()
  private configTelemetryEnabled: boolean | null = null;

  @state()
  private configTrajectoryCapture = '';

  @state()
  private trajectoryCaptureStatus: TrajectoryCapturePolicyStatus | null = null;

  @state()
  private configUsageUnmeasuredPolicy = '';

  @state()
  private tokenBudgetsFlagEnabled = tokenBudgetsEnabled();

  @state()
  private projectBudgets: UsageBudgetEntry[] = [];

  @state()
  private projectBudgetsLoading = false;

  @state()
  private projectBudgetsError: string | null = null;

  @state()
  private configAutoExposePortsEnabled: boolean | null = null;

  @state()
  private hubTelemetryDefault: boolean | null = null;

  @state()
  private hubAutoExposePortsDefault: boolean | null = null;

  /** Per-setting hub default info from the resolved endpoint. */
  @state()
  private resolvedSettings: Record<string, ResolvedHubSetting> = {};

  // Default agent limits. A count limit is null (inherit: no project
  // value), 0 (Unlimited) or a limit n >= 1. The loaded values decide
  // whether a save sends the field: an untouched count limit is left out,
  // so a save never changes it.
  @state()
  private configDefaultMaxTurns: number | null = null;

  @state()
  private configDefaultMaxModelCalls: number | null = null;

  private loadedDefaultMaxTurns: number | null = null;
  private loadedDefaultMaxModelCalls: number | null = null;

  /** Per count-limit input error (by annotation key); a save is refused while any is set. */
  @state()
  private countLimitErrors: Record<string, string> = {};

  /** The last save's warnings about the count limits (Unlimited on an older broker). */
  @state()
  private countLimitWarnings: string[] = [];

  @state()
  private configDefaultMaxDuration = '';

  // Default resources
  @state()
  private configDefaultResCpuReq = '';

  @state()
  private configDefaultResMemReq = '';

  @state()
  private configDefaultResCpuLim = '';

  @state()
  private configDefaultResMemLim = '';

  @state()
  private configDefaultResDisk = '';

  // Default GCP identity
  @state()
  private configDefaultGCPIdentityMode = '';

  @state()
  private configDefaultGCPIdentitySAID = '';

  /**
   * Per-profile default service account rows
   * (defaultGCPIdentityServiceAccountIDByProfile, ptone/scion#3947).
   */
  @state()
  private profileDefaultRows: ProfileDefaultRow[] = [];

  /** The stored map the rows were loaded from, to tell whether they changed. */
  private profileDefaultsStored: Record<string, string> = {};

  private profileDefaultRowKey = 0;

  /** Inline errors from the last failed save, by profile and for the map. */
  @state()
  private profileDefaultErrors: ProfileMessages = { byProfile: {}, general: [] };

  /** Warnings from the last successful save, by profile and the rest. */
  @state()
  private profileDefaultWarnings: ProfileMessages = { byProfile: {}, general: [] };

  /**
   * Per-broker default service account rows for flat Runtime Brokers
   * (defaultGCPIdentityServiceAccountIDByBroker, ptone/scion#8185).
   */
  @state()
  private brokerDefaultRows: BrokerDefaultRow[] = [];

  /** The stored per-broker map the rows were loaded from, to tell whether they changed. */
  private brokerDefaultsStored: Record<string, string> = {};

  private brokerDefaultRowKey = 0;

  /** Inline errors from the last failed save, by broker ID and for the map. */
  @state()
  private brokerDefaultErrors: BrokerMessages = { byBroker: {}, general: [] };

  /** Warnings from the last successful save, by broker ID and for the map. */
  @state()
  private brokerDefaultWarnings: BrokerMessages = { byBroker: {}, general: [] };

  private readonly boundOnFeatureFlagsChanged = (): void => {
    const nextBudgets = tokenBudgetsEnabled();
    if (nextBudgets !== this.tokenBudgetsFlagEnabled) {
      this.tokenBudgetsFlagEnabled = nextBudgets;
      if (nextBudgets && this.projectId) {
        void this.loadProjectBudgets();
      } else if (!nextBudgets) {
        this.projectBudgets = [];
        this.projectBudgetsError = null;
      }
    }
    this.requestUpdate();
  };

  // Agent authorization
  @state()
  private configMaxAgentRole = '';

  @state()
  private configDefaultAgentRole = '';

  @state()
  private defaultModelSelection: '' | 'small' | 'medium' | 'large' | 'extra-large' | 'other' = '';

  @state()
  private defaultCustomModelId = '';

  @state()
  private defaultThinkingLevel: number | null = null;

  @state()
  private templateOverrideRows: TemplateOverrideRow[] = [];

  private templateOverrideRowKey = 0;

  @state()
  private copiedDefaultSAEmail = false;

  @state()
  private gcpServiceAccounts: GCPServiceAccount[] = [];

  /** Shared per-account cache for GET .../gcp-service-accounts/{id}/status. */
  private saStatusCache = new Map<
    string,
    | { state: 'loading' }
    | { state: 'loaded'; status: GCPServiceAccountStatus }
    | { state: 'forbidden' }
    | { state: 'error' }
  >();

  private saStatusGeneration = 0;

  @state()
  private saStatusVersion = 0;

  // Runtime Brokers (providers)
  @state()
  private brokers: RuntimeBrokerWithProvider[] = [];

  @state()
  private brokersLoading = false;

  @state()
  private brokersError: string | null = null;

  // Add Broker modal state
  @state()
  private addBrokerModalOpen = false;

  @state()
  private candidateBrokers: RuntimeBroker[] = [];

  @state()
  private candidateBrokersLoading = false;

  @state()
  private candidateBrokersError: string | null = null;

  @state()
  private linkingBrokerId: string | null = null;

  @state()
  private linkBrokerError: string | null = null;

  readonly _dialogKeyboard = new DialogKeyboardController(this);

  // Access boundary state
  @state()
  private boundaryGroups: BoundarySummaryGroup[] = [];

  @state()
  private boundaryLoading = false;

  @state()
  private boundaryError = '';

  // Cross-project messaging policy
  @state()
  private messagingPolicy: ProjectMessagingPolicy | null = null;

  @state()
  private messagingPolicySaving = false;

  @state()
  private messagingPolicyError: string | null = null;

  @state()
  private messagingPolicySuccess: string | null = null;

  private stopBrokerRelativeTimeTick: (() => void) | null = null;

  static override styles = [
    brokerPolicyStyles,
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .header {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        margin-bottom: 2rem;
      }

      .header sl-icon {
        color: var(--scion-primary, #3b82f6);
        font-size: 1.5rem;
      }

      .header h1 {
        font-size: 1.5rem;
        font-weight: 700;
        color: var(--scion-text, #1e293b);
        margin: 0;
      }

      .section {
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius-lg, 0.75rem);
        padding: 1.5rem;
        margin-bottom: 1.5rem;
      }

      .section h2 {
        font-size: 1.125rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.25rem 0;
      }

      .section p {
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
        margin: 0 0 1rem 0;
      }

      .section-header {
        display: flex;
        align-items: flex-start;
        justify-content: space-between;
        gap: 1rem;
      }

      .section-header-text {
        flex: 1;
      }

      .template-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .template-item {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.75rem 1rem;
        background: var(--scion-bg-subtle, #f8fafc);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      .template-item sl-icon {
        color: var(--scion-primary, #3b82f6);
        font-size: 1.125rem;
        flex-shrink: 0;
      }

      .template-info {
        flex: 1;
        min-width: 0;
      }

      .template-name {
        font-weight: 600;
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
      }

      .template-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        margin-top: 0.125rem;
      }

      .template-badge {
        font-size: 0.6875rem;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text-muted, #64748b);
        border: 1px solid var(--scion-border, #e2e8f0);
        white-space: nowrap;
      }

      .empty-templates {
        text-align: center;
        padding: 2rem 1rem;
        color: var(--scion-text-muted, #64748b);
        font-size: 0.875rem;
      }

      .empty-templates sl-icon {
        font-size: 2rem;
        margin-bottom: 0.5rem;
        display: block;
      }

      .sync-status {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.75rem 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        font-size: 0.8125rem;
        margin-bottom: 1rem;
      }

      .sync-status.error {
        background: var(--sl-color-danger-50, #fef2f2);
        color: var(--sl-color-danger-700, #b91c1c);
        border: 1px solid var(--sl-color-danger-200, #fecaca);
      }

      .sync-status.success {
        background: var(--sl-color-success-50, #f0fdf4);
        color: var(--sl-color-success-700, #15803d);
        border: 1px solid var(--sl-color-success-200, #bbf7d0);
      }

      .sync-status.syncing {
        background: var(--sl-color-primary-50, #eff6ff);
        color: var(--sl-color-primary-700, #1d4ed8);
        border: 1px solid var(--sl-color-primary-200, #bfdbfe);
      }

      .danger-section {
        border-color: var(--sl-color-danger-200, #fecaca);
      }

      .danger-section h2 {
        color: var(--sl-color-danger-600, #dc2626);
      }

      .leave-blocked-reason {
        color: var(--sl-color-warning-700, #b45309);
      }

      .delete-area + .delete-area {
        margin-top: 1rem;
      }

      .delete-area {
        display: flex;
        align-items: flex-start;
        justify-content: space-between;
        gap: 1.5rem;
        padding-top: 1rem;
        border-top: 1px solid var(--scion-border, #e2e8f0);
      }

      .delete-info {
        flex: 1;
      }

      .delete-info h3 {
        font-size: 0.9375rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.25rem 0;
      }

      .delete-info p {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
        margin: 0;
      }

      .delete-actions {
        flex-shrink: 0;
        display: flex;
        flex-direction: column;
        align-items: flex-end;
        gap: 0.75rem;
      }

      .loading-state {
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        padding: 4rem 2rem;
        color: var(--scion-text-muted, #64748b);
      }

      .loading-state sl-spinner {
        font-size: 2rem;
        margin-bottom: 1rem;
      }

      .error-state {
        text-align: center;
        padding: 3rem 2rem;
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--sl-color-danger-200, #fecaca);
        border-radius: var(--scion-radius-lg, 0.75rem);
      }

      .error-state > sl-icon {
        font-size: 3rem;
        color: var(--sl-color-danger-500, #ef4444);
        margin-bottom: 1rem;
      }

      .error-state h2 {
        font-size: 1.25rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.5rem 0;
      }

      .error-state p {
        color: var(--scion-text-muted, #64748b);
        margin: 0 0 1rem 0;
      }

      .error-details {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.875rem;
        background: var(--scion-bg-subtle, #f1f5f9);
        padding: 0.75rem 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        color: var(--sl-color-danger-700, #b91c1c);
        margin-bottom: 1rem;
      }

      .conflict-banner {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        padding: 0.75rem 1rem;
        margin-top: 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        background: var(--sl-color-warning-50, #fffbeb);
        border: 1px solid var(--sl-color-warning-200, #fde68a);
        color: var(--sl-color-warning-800, #92400e);
        font-size: 0.875rem;
      }

      .conflict-banner-title {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-weight: 600;
      }

      .conflict-banner-title sl-icon {
        font-size: 1rem;
      }

      .conflict-banner-actions {
        display: flex;
        gap: 0.5rem;
        margin-top: 0.25rem;
      }

      sl-tab-group {
        --indicator-color: var(--scion-primary, #3b82f6);
      }

      sl-tab-group::part(base) {
        background: transparent;
      }

      sl-tab-panel::part(base) {
        padding: 1.5rem 0 0 0;
      }

      .config-form {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .config-field {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .config-field label {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
      }

      .config-field .field-help {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }

      .config-field .field-help-error {
        color: var(--sl-color-danger-600, #dc2626);
      }

      .project-name-row,
      .default-branch-row {
        display: flex;
        align-items: flex-end;
        gap: 0.5rem;
      }

      .project-name-row sl-input,
      .default-branch-row sl-input {
        flex: 1;
      }

      .git-remote-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        flex-wrap: wrap;
        padding: 0.625rem 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }

      .git-remote-info {
        display: flex;
        flex-direction: column;
        gap: 0.35rem;
        min-width: 0;
        flex: 1;
      }

      .git-remote-value {
        font-family: var(--scion-font-mono);
        font-size: 0.875rem;
        color: var(--scion-text);
        word-break: break-all;
      }

      .git-remote-badges {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.4rem;
      }

      .git-remote-provider-badge {
        display: inline-flex;
        align-items: center;
        gap: 0.3rem;
        padding: 0.1rem 0.45rem;
        border-radius: var(--scion-radius-full);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        font-size: 0.75rem;
        color: var(--scion-text-secondary);
      }

      .remote-next-steps-banner {
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
        padding: 0.875rem 1rem;
        border-radius: var(--scion-radius);
        background: var(--scion-primary-50);
        border: 1px solid var(--scion-primary-200);
        color: var(--scion-text);
      }

      .next-steps-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
      }

      .next-steps-title {
        display: flex;
        align-items: center;
        gap: 0.4rem;
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .next-steps-actions {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.5rem;
      }

      .next-steps-link {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
        padding: 0.35rem 0.65rem;
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        color: var(--scion-text);
        font-size: 0.8125rem;
        font-weight: 500;
        text-decoration: none;
      }

      .next-steps-link:hover {
        background: var(--scion-bg-subtle);
        border-color: var(--scion-border-hover);
      }

      .next-steps-cmd-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        padding: 0.45rem 0.65rem;
        border-radius: var(--scion-radius-sm);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
      }

      .next-steps-cmd-row code {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
        word-break: break-all;
      }

      .config-field .field-help-success {
        color: var(--scion-success-text);
      }

      .config-actions {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        justify-content: flex-end;
        padding-top: 0.5rem;
      }

      .config-status {
        font-size: 0.8125rem;
      }

      .config-status.error {
        color: var(--sl-color-danger-600, #dc2626);
      }

      .config-status.success {
        color: var(--sl-color-success-600, #16a34a);
      }

      /* Hub-default indicator: shown next to labels when a setting inherits from hub */
      .hub-indicator-icon {
        font-size: 0.75rem;
        color: var(--sl-color-neutral-500, #64748b);
        vertical-align: middle;
        margin-left: 0.25rem;
        cursor: help;
      }

      .profile-default-rows,
      .broker-default-rows {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .profile-default-row,
      .broker-default-row {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .profile-default-inputs,
      .broker-default-inputs {
        display: grid;
        grid-template-columns: minmax(8rem, 1fr) minmax(12rem, 2fr) auto;
        gap: 0.5rem;
        align-items: end;
      }

      .template-overrides-section {
        margin-top: 0.5rem;
        padding-top: 1rem;
        border-top: 1px solid var(--scion-border);
      }

      .template-override-rows {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .template-override-row {
        display: flex;
        flex-direction: column;
        gap: 0.35rem;
        padding: 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }

      .template-override-inputs {
        display: grid;
        grid-template-columns:
          minmax(9rem, 1.2fr) minmax(9rem, 1.2fr) minmax(9rem, 1.2fr) minmax(5.5rem, 0.7fr)
          auto;
        gap: 0.5rem;
        align-items: end;
      }

      .template-override-cell {
        display: flex;
        flex-direction: column;
        gap: 0.35rem;
      }

      .template-override-meta {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.5rem;
      }

      .template-override-hint {
        color: var(--scion-text-muted);
        font-size: 0.8125rem;
      }

      @media (max-width: 768px) {
        .template-override-inputs {
          grid-template-columns: 1fr;
        }
      }

      .profile-effective,
      .broker-effective {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
        margin-top: 0.5rem;
      }

      .profile-effective-title,
      .broker-effective-title {
        font-size: 0.8125rem;
        font-weight: 600;
      }

      .profile-effective-table,
      .broker-effective-table {
        border-collapse: collapse;
        font-size: 0.8125rem;
      }

      .profile-effective-table th,
      .profile-effective-table td,
      .broker-effective-table th,
      .broker-effective-table td {
        text-align: left;
        padding: 0.25rem 0.5rem;
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }

      .effective-identity-cell {
        display: inline-flex;
        align-items: center;
        gap: 0.5rem;
        flex-wrap: wrap;
      }

      .effective-sa-link {
        color: var(--scion-primary);
        text-decoration: none;
        font-weight: 500;
      }

      .effective-sa-link:hover {
        text-decoration: underline;
      }

      .config-field.hub-inherited {
        border-left: 2px solid var(--sl-color-primary-300, #93c5fd);
        padding-left: 0.5rem;
      }

      .config-field.hub-inherited > label {
        color: var(--sl-color-neutral-600, #475569);
      }

      .done-footer {
        display: flex;
        justify-content: flex-start;
        margin-top: 1rem;
      }

      .status-message.warning {
        background: var(--scion-badge-warning-bg, #fef3c7);
        color: var(--scion-warning-text, #92400e);
        border: 1px solid var(--scion-warning-border, #fcd34d);
      }

      /* Runtime Brokers tab */
      .broker-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .broker-item {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.75rem 1rem;
        background: var(--scion-bg-subtle, #f8fafc);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      .broker-status-dot {
        width: 10px;
        height: 10px;
        border-radius: 50%;
        flex-shrink: 0;
      }

      .broker-status-dot.online {
        background: var(--sl-color-success-600, #16a34a);
      }
      .broker-status-dot.offline {
        background: var(--scion-text-disabled, #94a3b8);
      }
      .broker-status-dot.degraded {
        background: var(--sl-color-yellow-500, #eab308);
      }

      .broker-info {
        flex: 1;
        min-width: 0;
      }

      .broker-name-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-wrap: wrap;
      }

      .broker-name {
        font-weight: 600;
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
      }

      .broker-default-badge {
        font-size: 0.6875rem;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        background: var(--scion-primary, #3b82f6);
        color: var(--scion-primary-text, #ffffff);
        white-space: nowrap;
      }

      .broker-meta-row {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        margin-top: 0.25rem;
        display: flex;
        flex-wrap: wrap;
        gap: 0.25rem 0.75rem;
      }

      .broker-profiles {
        display: flex;
        flex-wrap: wrap;
        gap: 0.25rem;
        margin-top: 0.375rem;
      }

      .broker-profile-badge {
        font-size: 0.6875rem;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text-muted, #64748b);
        border: 1px solid var(--scion-border, #e2e8f0);
        white-space: nowrap;
      }

      .broker-profile-badge.available {
        background: var(--sl-color-success-50, #f0fdf4);
        border-color: var(--sl-color-success-200, #86efac);
        color: var(--sl-color-success-700, #166534);
      }

      .broker-actions {
        display: flex;
        align-items: center;
        gap: 0.25rem;
        flex-shrink: 0;
      }

      .empty-brokers {
        text-align: center;
        padding: 2rem 1rem;
        color: var(--scion-text-muted, #64748b);
        font-size: 0.875rem;
      }

      .empty-brokers sl-icon {
        font-size: 2rem;
        margin-bottom: 0.5rem;
        display: block;
      }

      .brokers-header {
        display: flex;
        align-items: flex-start;
        justify-content: space-between;
        gap: 1rem;
        margin-bottom: 1rem;
      }

      .brokers-header-text {
        flex: 1;
        min-width: 0;
      }

      .brokers-description {
        margin: 0;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .brokers-non-owner-hint {
        margin: 0.375rem 0 0 0;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .empty-brokers-action {
        margin-top: 0.75rem;
      }

      .add-broker-dialog::part(panel) {
        max-width: 36rem;
        width: 100%;
      }

      .add-broker-error {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.625rem 0.75rem;
        margin-bottom: 0.75rem;
        font-size: 0.8125rem;
        color: var(--sl-color-danger-700);
        background: var(--sl-color-danger-50);
        border: 1px solid var(--sl-color-danger-200);
        border-radius: var(--scion-radius);
      }

      .add-broker-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .add-broker-row {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.75rem 1rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }

      .add-broker-row.disabled {
        opacity: 0.7;
      }

      .add-broker-target-badge {
        font-size: 0.6875rem;
        padding: 0.125rem 0.5rem;
        border-radius: var(--scion-radius-full);
        background: var(--scion-surface);
        color: var(--scion-text-muted);
        border: 1px solid var(--scion-border);
        white-space: nowrap;
      }

      .add-broker-disabled-hint {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        margin-top: 0.25rem;
      }

      .add-broker-empty {
        text-align: center;
        padding: 1.5rem 1rem;
        color: var(--scion-text-muted);
        font-size: 0.875rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    if (!this.projectId && typeof window !== 'undefined') {
      const match = window.location.pathname.match(/\/projects\/([^/]+)/);
      if (match) {
        this.projectId = match[1];
      }
    }
    // Deep-link a specific Resources tab via ?tab= (e.g. ?tab=templates), used by
    // the resource detail pages' "back" links.
    if (typeof window !== 'undefined') {
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
      const params = new URLSearchParams(window.location.search);
      const tab = params.get('tab');
      if (tab) {
        this.activeResourcesTab = tab;
      }
      const configTab = params.get('configTab');
      if (
        configTab === 'general' ||
        configTab === 'auth-security' ||
        configTab === 'limits' ||
        configTab === 'resources' ||
        configTab === 'brokers'
      ) {
        this.activeConfigTab = configTab;
      }
      // The leave dialog's Transfer ownership link from the project page.
      // Only that param is removed from the URL once read, so a reload or
      // Back does not open the dialog again.
      if (params.has('transfer')) {
        this.openTransferOnLoad = params.get('transfer') === '1';
        params.delete('transfer');
        replaceSearch(params);
      }
      if (params.get('action') === 'change-remote') {
        this.activeConfigTab = 'general';
        this.openChangeRemoteOnLoad = true;
        params.delete('action');
        replaceSearch(params);
      }
      // Deep-link prefill from post-import setup checklist banner (ptone/scion#1174).
      // Deferred until loadProject() finishes and mounts the resource lists.
      const addSecret = params.get('addSecret');
      if (addSecret) {
        this.activeResourcesTab = 'secrets';
        const secretType = params.get('secretType') || undefined;
        const secretTarget = params.get('secretTarget') || undefined;
        const secretDesc = params.get('secretDesc') || undefined;
        params.delete('addSecret');
        params.delete('secretType');
        params.delete('secretTarget');
        params.delete('secretDesc');
        replaceSearch(params);
        const prefill: {
          key: string;
          type?: string;
          target?: string;
          description?: string;
        } = { key: addSecret };
        if (secretType) prefill.type = secretType;
        if (secretTarget) prefill.target = secretTarget;
        if (secretDesc) prefill.description = secretDesc;
        this.pendingSecretPrefill = prefill;
      }
      const addEnvVar = params.get('addEnvVar');
      if (addEnvVar) {
        this.activeResourcesTab = 'env-vars';
        const envDesc = params.get('envDesc') || undefined;
        params.delete('addEnvVar');
        params.delete('envDesc');
        replaceSearch(params);
        const prefill: {
          key: string;
          description?: string;
          sensitive: boolean;
        } = { key: addEnvVar, sensitive: true };
        if (envDesc) prefill.description = envDesc;
        this.pendingEnvVarPrefill = prefill;
      }
    }
    this.tokenBudgetsFlagEnabled = tokenBudgetsEnabled();
    void this.loadProject();
    void this.loadHubPreStartHook();
    void this.loadDropdownTemplates();
    void this.loadResolvedSettings();
    void this.loadHarnessConfigs();
    void this.loadBrokers();
    void this.loadGCPServiceAccounts();
    void this.loadMessagingPolicy();
    if (this.tokenBudgetsFlagEnabled) {
      void this.loadProjectBudgets();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof window !== 'undefined') {
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }
    this.stopBrokerRelativeTimeTick?.();
    this.stopBrokerRelativeTimeTick = null;
    if (this.nextStepsCopiedTimer !== null) {
      clearTimeout(this.nextStepsCopiedTimer);
      this.nextStepsCopiedTimer = null;
    }
  }

  override updated(changed: PropertyValues): void {
    super.updated(changed);
    if (changed.has('projectId')) {
      this.saStatusGeneration++;
      this.saStatusCache.clear();
    }
    this.syncReferencedSAStatuses();
  }

  private async loadProject(): Promise<void> {
    this.loading = true;
    this.error = null;
    this.noAccess = false;

    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}`);

      if (response.status === 404) {
        this.noAccess = true;
        this.project = null;
        return;
      }
      if (!response.ok) {
        throw new Error(
          await extractApiError(response, `HTTP ${response.status}: ${response.statusText}`)
        );
      }

      this.project = (await response.json()) as Project;
      this.projectNameInput = this.project.name ?? '';
      this.projectNameError = null;
      this.projectNameSuccess = null;
      this.defaultBranchInput = this.project.labels?.[LABEL_DEFAULT_BRANCH] ?? '';
      this.defaultBranchError = null;
      this.defaultBranchSuccess = null;
      dispatchPageTitle(this, 'Settings', this.project.name || this.projectId);
      // The template/harness-config import forms prefill their URL from the
      // project's git remote (passed as the gitRemote property).
      if (this.project.gitRemote) {
        if (
          canAny(this.project._capabilities, 'update', 'delete', 'manage') &&
          getProjectGitHubVisibility(this.projectId) === undefined
        ) {
          void fetchProjectGitHub(this.projectId);
        }
      } else {
        setProjectGitHubVisibility(this.projectId, false);
      }
      // Load access boundaries affecting this project
      void this.loadBoundaries();
    } catch (err) {
      console.error('Failed to load project:', err);
      this.error = err instanceof Error ? err.message : 'Failed to load project';
    } finally {
      this.loading = false;
      if (this.project && (this.pendingSecretPrefill || this.pendingEnvVarPrefill)) {
        void this.applyPendingChecklistPrefill();
      }
      if (
        this.openChangeRemoteOnLoad &&
        this.project?.gitRemote &&
        can(this.project._capabilities, 'update')
      ) {
        this.openChangeRemoteOnLoad = false;
        void this.openGitRemoteDialog();
      }
    }
  }

  private async applyPendingChecklistPrefill(): Promise<void> {
    await this.updateComplete;
    if (this.pendingSecretPrefill) {
      const prefill = this.pendingSecretPrefill;
      this.pendingSecretPrefill = null;
      const list = this.shadowRoot?.querySelector('scion-secret-list') as
        | (HTMLElement & {
            openCreateDialogWithPrefill?: (p: {
              key?: string;
              type?: string;
              target?: string;
              description?: string;
            }) => void;
          })
        | null;
      list?.openCreateDialogWithPrefill?.(prefill);
    }
    if (this.pendingEnvVarPrefill) {
      const prefill = this.pendingEnvVarPrefill;
      this.pendingEnvVarPrefill = null;
      const list = this.shadowRoot?.querySelector('scion-env-var-list') as
        | (HTMLElement & {
            openCreateDialogWithPrefill?: (p: {
              key?: string;
              description?: string;
              sensitive?: boolean;
            }) => void;
          })
        | null;
      list?.openCreateDialogWithPrefill?.(prefill);
    }
  }

  private async loadBoundaries(): Promise<void> {
    if (!accessConstraintsEnabled()) return;
    this.boundaryLoading = true;
    this.boundaryError = '';

    try {
      // suppressAccessDeniedToast: access constraints are admin-only. A
      // project owner without access_constraint.read gets an empty section,
      // which is the intended degraded state — no toast needed.
      const res = await apiFetch(
        `/api/v1/admin/access-constraints?scopeType=project&scopeId=${encodeURIComponent(this.projectId)}`,
        { suppressAccessDeniedToast: true }
      );

      const items: AccessBoundarySummary[] = res.ok
        ? (((await res.json()) as { items: AccessBoundarySummary[] }).items ?? [])
        : [];

      this.boundaryGroups = [
        {
          label: 'Boundaries affecting this project',
          items,
          filterUrl: `/admin/access-boundaries?scopeType=project&scopeId=${encodeURIComponent(this.projectId)}`,
        },
      ];
    } catch (err) {
      console.error('Failed to load boundaries for project:', err);
      this.boundaryError = err instanceof Error ? err.message : 'Failed to load access constraints';
    } finally {
      this.boundaryLoading = false;
    }
  }

  // ---------------------------------------------------------------------------
  // Cross-project messaging policy
  // ---------------------------------------------------------------------------

  private async loadMessagingPolicy(): Promise<void> {
    this.messagingPolicyError = null;
    try {
      const res = await apiFetch(`/api/v1/projects/${this.projectId}/messaging-policy`);
      if (res.ok) {
        this.messagingPolicy = (await res.json()) as ProjectMessagingPolicy;
      }
    } catch {
      // Non-critical — section won't render
    }
  }

  private async saveMessagingPolicy(value: CrossProjectInboundPolicy): Promise<void> {
    if (!this.messagingPolicy) return;
    const previous = this.messagingPolicy.crossProjectInbound;
    this.messagingPolicy = { ...this.messagingPolicy, crossProjectInbound: value }; // optimistic
    this.messagingPolicySaving = true;
    this.messagingPolicyError = null;
    this.messagingPolicySuccess = null;
    try {
      const res = await apiFetch(`/api/v1/projects/${this.projectId}/messaging-policy`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          crossProjectInbound: value,
          expectedRevision: this.messagingPolicy.revision,
        }),
      });
      if (res.status === 409) {
        this.messagingPolicy = { ...this.messagingPolicy, crossProjectInbound: previous }; // revert
        await this.loadMessagingPolicy();
        this.messagingPolicyError = 'Settings were modified by another user. Refreshing...';
        return;
      }
      if (!res.ok) {
        throw new Error(await extractApiError(res, 'Failed to save'));
      }
      this.messagingPolicy = (await res.json()) as ProjectMessagingPolicy;
      this.messagingPolicySuccess = 'Messaging policy saved.';
    } catch (err) {
      this.messagingPolicyError = err instanceof Error ? err.message : 'Failed to save policy';
      this.messagingPolicy = { ...this.messagingPolicy, crossProjectInbound: previous }; // revert
    } finally {
      this.messagingPolicySaving = false;
    }
  }

  /**
   * Members, and, while the federation.project_visitors experiment is on
   * and the caller holds project.manage_visitors, a Visitors tab beside it
   * (ptone/scion#4603). Without the Visitors tab the section is unchanged.
   */
  private renderMembersSection() {
    const project = this.project!;
    const readOnly = !canAny(project._capabilities, 'update', 'manage');
    const description =
      'Users and groups with access to this project. Each member holds at most one built-in tier (owner, admin or member) and may also hold custom project roles.';
    if (!projectVisitorsVisible(project._capabilities)) {
      return html`
        <scion-project-members-editor
          projectId=${project.id}
          projectName=${project.name}
          currentUserId=${this.pageData?.user?.id ?? ''}
          ?openTransferOnLoad=${this.openTransferOnLoad}
          ?readOnly=${readOnly}
          compact
          sectionTitle="Members"
          sectionDescription=${description}
          @scion-project-left=${(e: CustomEvent<ProjectLeftDetail>) => this.onProjectLeft(e)}
          @scion-transfer-opened-on-load=${() => {
            this.openTransferOnLoad = false;
          }}
        ></scion-project-members-editor>
      `;
    }
    return html`
      <div class="section" data-members-section>
        <sl-tab-group
          @sl-tab-show=${(e: CustomEvent) => {
            this.activeMembersTab = (e.detail as { name: string }).name;
          }}
        >
          <sl-tab slot="nav" panel="members" ?active=${this.activeMembersTab === 'members'}
            >Members</sl-tab
          >
          <sl-tab slot="nav" panel="visitors" ?active=${this.activeMembersTab === 'visitors'}
            >Visitors</sl-tab
          >
          <sl-tab-panel name="members">
            <scion-project-members-editor
              projectId=${project.id}
              projectName=${project.name}
              currentUserId=${this.pageData?.user?.id ?? ''}
              ?openTransferOnLoad=${this.openTransferOnLoad}
              ?readOnly=${readOnly}
              sectionTitle="Members"
              sectionDescription=${description}
              @scion-project-left=${(e: CustomEvent<ProjectLeftDetail>) => this.onProjectLeft(e)}
              @scion-transfer-opened-on-load=${() => {
                this.openTransferOnLoad = false;
              }}
            ></scion-project-members-editor>
          </sl-tab-panel>
          <sl-tab-panel name="visitors">
            <scion-project-visitors-editor
              projectId=${project.id}
              userId=${this.pageData?.user?.id ?? ''}
            ></scion-project-visitors-editor>
          </sl-tab-panel>
        </sl-tab-group>
      </div>
    `;
  }

  private renderMessagingPolicySection() {
    // Hide the section until policy data is loaded, if the endpoint is unavailable,
    // or when cross-project messaging is disabled by Hub administrators.
    if (!this.messagingPolicy || !this.messagingPolicy.hubCrossProjectEnabled) {
      return nothing;
    }

    const canEdit = can(this.project?._capabilities, 'manage');
    const policy = this.messagingPolicy;
    const currentValue = policy.crossProjectInbound;

    const policyLabels: Record<CrossProjectInboundPolicy, string> = {
      none: 'No external agents',
      members: 'Agents created by this project’s members',
      any: 'Agents from any project on this Hub',
    };

    const policyHelp: Record<CrossProjectInboundPolicy, string> = {
      none: 'No agents from other projects can send messages to agents in this project.',
      members:
        'Accepts messages from agents in other projects whose originating user is a current member of this project, including members via groups.',
      any: 'Accepts messages from eligible agents in any project on this Hub.',
    };

    return html`
      <div class="section">
        <h2>Cross-Project Messaging</h2>
        <p>
          Controls which external agents can send messages to agents in this project. This is an
          inbound policy &mdash; replies from your agents to other projects require Hub mode and the
          destination project&rsquo;s consent.
        </p>

        ${this.messagingPolicyError
          ? html`<div
              class="config-status error"
              style="margin-bottom: 0.75rem; font-size: 0.8125rem;"
            >
              ${this.messagingPolicyError}
            </div>`
          : ''}
        ${this.messagingPolicySuccess
          ? html`<div
              class="config-status success"
              style="margin-bottom: 0.75rem; font-size: 0.8125rem;"
            >
              ${this.messagingPolicySuccess}
            </div>`
          : ''}

        <sl-radio-group
          label="Inbound policy"
          value=${currentValue}
          @sl-change=${(e: Event) => {
            if (!canEdit) return;
            const value = (e.target as HTMLInputElement).value as CrossProjectInboundPolicy;
            void this.saveMessagingPolicy(value);
          }}
        >
          ${(['none', 'members', 'any'] as CrossProjectInboundPolicy[]).map(
            (value) => html`
              <sl-radio-button value=${value} ?disabled=${!canEdit || this.messagingPolicySaving}>
                ${policyLabels[value]}
              </sl-radio-button>
            `
          )}
        </sl-radio-group>

        <p
          style="margin-top: 0.75rem; font-size: 0.8125rem; color: var(--scion-text-muted, #64748b);"
        >
          ${policyHelp[currentValue]}
        </p>

        ${!canEdit
          ? html`
              <p
                style="margin-top: 0.5rem; font-size: 0.8125rem; color: var(--scion-text-muted, #64748b); font-style: italic;"
              >
                Only project owners can change the messaging policy.
              </p>
            `
          : ''}
        ${currentValue !== 'none'
          ? html`
              <p
                style="margin-top: 0.5rem; font-size: 0.8125rem; color: var(--scion-text-muted, #64748b);"
              >
                Choosing &ldquo;${policyLabels[currentValue]}&rdquo; can admit external messages to
                existing project-mode agents. It does not grant those agents external send
                authority. Replying requires their own Hub mode and the peer project&rsquo;s
                consent.
              </p>
            `
          : ''}
      </div>
    `;
  }

  /**
   * Loads the active hub-scoped pre-start hook for the inherited indicator.
   * This is best-effort: if the endpoint is forbidden or unavailable the banner
   * simply does not render.
   */
  private async loadHubPreStartHook(): Promise<void> {
    try {
      const response = await apiFetch('/api/v1/pre-start-hooks?status=active&limit=1');
      if (!response.ok) {
        this.hubHook = null;
        return;
      }
      const data = (await response.json()) as { hooks?: PreStartHook[] } | PreStartHook[];
      const hooks = Array.isArray(data) ? data : data.hooks || [];
      // Filter client-side as well, so the banner stays correct even if the
      // endpoint ignores the status query parameter.
      this.hubHook = hooks.find((h) => h.status === 'active') ?? null;
    } catch {
      this.hubHook = null;
    }
  }

  /** Refresh the templates list component (e.g. after an import). */
  private refreshTemplatesList(): void {
    const list = this.shadowRoot?.querySelector('#templates-resource-list') as
      | import('../shared/resource-list.js').ScionResourceList
      | null;
    void list?.load();
  }

  private refreshHarnessConfigsList(): void {
    const list = this.shadowRoot?.querySelector('#harness-configs-resource-list') as
      | import('../shared/resource-list.js').ScionResourceList
      | null;
    void list?.load();
  }

  private async loadDropdownTemplates(): Promise<void> {
    try {
      const params = new URLSearchParams({
        projectId: this.projectId,
        status: 'active',
        limit: '100',
      });
      this.dropdownTemplates = await apiFetchAllPages<Template>(
        `/api/v1/templates?${params.toString()}`,
        'templates'
      );
      this.dropdownTemplatesLoadFailed = false;
    } catch (err) {
      console.error('Failed to load dropdown templates:', err);
      this.dropdownTemplatesLoadFailed = true;
    }
  }

  private async loadProjectBudgets(): Promise<void> {
    if (!this.tokenBudgetsFlagEnabled || !this.projectId) return;
    const projectId = this.projectId;
    this.projectBudgetsLoading = true;
    this.projectBudgetsError = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(projectId)}/usage/budgets`,
        {
          suppressAccessDeniedToast: true,
        }
      );
      if (!this.isConnected || this.projectId !== projectId || !this.tokenBudgetsFlagEnabled)
        return;
      if (res.status === 404) {
        this.projectBudgets = [];
        return;
      }
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }
      const data = (await res.json()) as UsageBudgetsResponse;
      this.projectBudgets = data.budgets ?? [];
    } catch (err) {
      if (!this.isConnected) return;
      this.projectBudgetsError =
        err instanceof Error ? err.message : 'Failed to load project token budgets';
    } finally {
      if (this.isConnected) {
        this.projectBudgetsLoading = false;
      }
    }
  }

  /**
   * Loads project settings via the resolved endpoint, which includes per-setting
   * hub default information. Falls back to the plain /settings endpoint if the
   * resolved endpoint returns 404 (older hub without the endpoint).
   */
  private async loadResolvedSettings(): Promise<void> {
    this.settingsLoading = true;
    try {
      const resolvedResponse = await apiFetch(
        `/api/v1/projects/${this.projectId}/settings/resolved`
      );

      if (resolvedResponse.ok) {
        const resolved = (await resolvedResponse.json()) as ResolvedProjectSettings;
        // Use the project sub-object for form state — this is the same payload
        // as GET /settings, so the PUT path is unchanged.
        this.settings = resolved.project || {};
        this.resolvedSettings = resolved.settings || {};
        this.settingsRevision =
          typeof resolved.revision === 'number'
            ? resolved.revision
            : typeof resolved.project?.revision === 'number'
              ? resolved.project.revision
              : null;
        this.trajectoryCaptureStatus = this.settings.trajectory_capture ?? null;

        // Extract telemetry hub default from the resolved response, replacing
        // the separate /api/v1/settings/public fetch.
        const telEntry = this.resolvedSettings['scion.io/telemetry-enabled'];
        if (telEntry?.hubDefault === 'present' && telEntry.hubValue != null) {
          this.hubTelemetryDefault = telEntry.hubValue as boolean;
        } else {
          this.hubTelemetryDefault = null;
        }

        // Extract auto-expose ports hub default from the resolved response.
        const apeEntry = this.resolvedSettings['scion.io/auto-expose-ports-enabled'];
        if (apeEntry?.hubDefault === 'present' && apeEntry.hubValue != null) {
          this.hubAutoExposePortsDefault = apeEntry.hubValue as boolean;
        } else {
          this.hubAutoExposePortsDefault = null;
        }
      } else if (resolvedResponse.status === 404) {
        // Backward compatibility: older hub without the resolved endpoint.
        // Fall back to the plain settings endpoint with generic placeholders.
        console.warn(
          '[project-settings] /settings/resolved returned 404, falling back to /settings'
        );
        const fallbackResponse = await apiFetch(`/api/v1/projects/${this.projectId}/settings`);
        if (fallbackResponse.ok) {
          this.settings = (await fallbackResponse.json()) as ProjectSettings;
        }
        this.settingsRevision =
          typeof this.settings.revision === 'number' ? this.settings.revision : null;
        this.resolvedSettings = {};
        this.trajectoryCaptureStatus = this.settings.trajectory_capture ?? null;
        // Also try loading telemetry default from public settings
        void this.loadHubTelemetryDefaultFallback();
      } else {
        // Other error — try the plain endpoint as fallback
        const fallbackResponse = await apiFetch(`/api/v1/projects/${this.projectId}/settings`);
        if (fallbackResponse.ok) {
          this.settings = (await fallbackResponse.json()) as ProjectSettings;
        }
        this.settingsRevision =
          typeof this.settings.revision === 'number' ? this.settings.revision : null;
        this.resolvedSettings = {};
      }
      this.settingsConflict = null;

      // Populate form state from settings (same as before)
      this.configDefaultTemplate = this.settings.defaultTemplate || '';
      this.configDefaultHarnessConfig = this.settings.defaultHarnessConfig || '';
      this.configDefaultHarnessAuth = this.settings.defaultHarnessAuth || '';
      this.configTelemetryEnabled = this.settings.telemetryEnabled ?? null;
      this.configTrajectoryCapture = this.settings.trajectoryCapture || '';
      if (!this.trajectoryCaptureStatus && this.settings.trajectory_capture) {
        this.trajectoryCaptureStatus = this.settings.trajectory_capture;
      }
      this.configUsageUnmeasuredPolicy = this.settings.usageUnmeasuredPolicy || '';
      this.configAutoExposePortsEnabled = this.settings.autoExposePortsEnabled ?? null;
      this.configDefaultMaxTurns = countLimitOrNull(this.settings.defaultMaxTurns);
      this.configDefaultMaxModelCalls = countLimitOrNull(this.settings.defaultMaxModelCalls);
      this.loadedDefaultMaxTurns = this.configDefaultMaxTurns;
      this.loadedDefaultMaxModelCalls = this.configDefaultMaxModelCalls;
      // Reloaded values replace any edit, so its input errors and the last
      // save's warnings no longer apply.
      this.countLimitErrors = {};
      this.countLimitWarnings = [];
      this.configDefaultMaxDuration = this.settings.defaultMaxDuration || '';
      const res = this.settings.defaultResources;
      this.configDefaultResCpuReq = res?.requests?.cpu || '';
      this.configDefaultResMemReq = res?.requests?.memory || '';
      this.configDefaultResCpuLim = res?.limits?.cpu || '';
      this.configDefaultResMemLim = res?.limits?.memory || '';
      this.configDefaultResDisk = res?.disk || '';
      this.configDefaultGCPIdentityMode = this.settings.defaultGCPIdentityMode || '';
      this.configDefaultGCPIdentitySAID = this.settings.defaultGCPIdentityServiceAccountID || '';
      this.loadProfileDefaultRows(this.settings.defaultGCPIdentityServiceAccountIDByProfile);
      this.loadBrokerDefaultRows(this.settings.defaultGCPIdentityServiceAccountIDByBroker);
      this.configMaxAgentRole = this.settings.maxAgentRole || '';
      this.configDefaultAgentRole = this.settings.defaultAgentRole || '';
      if (this.settings.defaultModel) {
        const dm = normalizeModelAlias(this.settings.defaultModel);
        if (['small', 'medium', 'large', 'extra-large'].includes(dm)) {
          this.defaultModelSelection = dm as 'small' | 'medium' | 'large' | 'extra-large';
        } else {
          this.defaultModelSelection = 'other';
          this.defaultCustomModelId = this.settings.defaultModel;
        }
      } else {
        this.defaultModelSelection = '';
      }
      // The API accepts 1-100 (null clears); a value outside it is clamped,
      // so a save never sends one the API refuses.
      const tl = this.settings.defaultThinkingLevel;
      this.defaultThinkingLevel = typeof tl === 'number' ? Math.min(100, Math.max(1, tl)) : null;
      this.loadTemplateOverrideRows(this.settings.templateOverrides);
    } catch (err) {
      console.error('Failed to load project settings:', err);
    } finally {
      this.settingsLoading = false;
    }
  }

  /** Whether the hub operator has locked telemetry on for all agents. */
  private isTelemetryLockedByHub(): boolean {
    return this.resolvedSettings?.['scion.io/telemetry-enabled']?.lockedBy === 'hub';
  }

  /** Whether a stored project telemetry=false is overridden by hub enforcement. */
  private isTelemetryShadowedDisabled(): boolean {
    if (!this.isTelemetryLockedByHub()) return false;
    const entry = this.resolvedSettings?.['scion.io/telemetry-enabled'];
    return entry?.storedValue === false || this.configTelemetryEnabled === false;
  }

  /** Whether the Hub opt-out lock forces trajectory capture to full. */
  private isTrajectoryCaptureLockedByHub(): boolean {
    return (
      this.trajectoryCaptureStatus?.enforced_by_hub === true ||
      this.resolvedSettings?.['scion.io/trajectory-capture']?.lockedBy === 'hub'
    );
  }

  /** Whether a stored project trajectory capture opt-out is overridden by Hub policy. */
  private isTrajectoryCaptureShadowedOptOut(): boolean {
    if (!this.isTrajectoryCaptureLockedByHub()) return false;
    const entry = this.resolvedSettings?.['scion.io/trajectory-capture'];
    const stored =
      typeof entry?.storedValue === 'string' ? entry.storedValue : this.configTrajectoryCapture;
    return stored === 'metadata_only' || stored === 'off';
  }

  /** Fallback for loading hub telemetry default when /settings/resolved is unavailable. */
  private async loadHubTelemetryDefaultFallback(): Promise<void> {
    const settings = await getPublicSettings();
    if (settings) {
      this.hubTelemetryDefault = settings.telemetryEnabled ?? false;
    }
  }

  /**
   * Returns a formatted hub fallback hint string for a given annotation key,
   * or null if no hub value is available for display.
   *
   * Used to populate placeholder text on text/number inputs and to label the
   * empty option on select inputs.
   */
  private hubHint(annotationKey: string): string | null {
    const entry = this.resolvedSettings[annotationKey];
    if (!entry || entry.hubDefault !== 'present' || entry.hubValue == null) {
      return null;
    }
    return `Hub fallback: ${entry.hubValue}`;
  }

  /**
   * Returns a select-option label incorporating the hub fallback value,
   * or a generic fallback label when no hub value is available.
   */
  private hubSelectLabel(annotationKey: string, fallbackLabel: string): string {
    const entry = this.resolvedSettings[annotationKey];
    if (entry?.hubDefault === 'present' && entry.hubValue != null) {
      return `Use hub fallback (${entry.hubValue})`;
    }
    return fallbackLabel;
  }

  /**
   * Returns true when a setting is currently using its hub default — i.e. not
   * explicitly set at the project level while a hub default is present.
   */
  private isHubDefault(annotationKey: string): boolean {
    const entry = this.resolvedSettings[annotationKey];
    return !!entry && !entry.projectSet && entry.hubDefault === 'present';
  }

  private hubCeiling(annotationKey: string): number | string | null {
    const c = this.resolvedSettings?.[annotationKey]?.ceiling;
    if (typeof c === 'number' && c > 0) return c;
    if (typeof c === 'string' && c.trim() !== '') return c.trim();
    return null;
  }

  /**
   * A project default count limit: a number input plus an Unlimited box,
   * as on the agent Edit page. Empty with the box clear is Inherit (null);
   * the box sends 0 (Unlimited); a positive integer is a limit
   * (ptone/scion#3925). When a hub ceiling is active, Unlimited is hidden
   * and the input carries `max` + a "Hub ceiling: N" helper note.
   */
  private renderCountLimitField(
    label: string,
    annotationKey: string,
    value: number | null,
    set: (v: number | null) => void,
    help: string,
    canEdit: boolean
  ) {
    const unlimited = value === 0;
    const rawCeiling = this.hubCeiling(annotationKey);
    const maxCeiling = typeof rawCeiling === 'number' ? rawCeiling : null;
    const ceilingNote = maxCeiling !== null ? ` Hub ceiling: ${maxCeiling}.` : '';
    const storedUnlimitedOverridden = unlimited && maxCeiling !== null;
    return html`<div
      class="config-field ${this.isHubDefault(annotationKey) ? 'hub-inherited' : ''}"
    >
      <label>${label} ${this.renderHubIndicator(annotationKey)}</label>
      <sl-input
        type="number"
        inputmode="numeric"
        max=${maxCeiling !== null ? String(maxCeiling) : nothing}
        placeholder=${unlimited && maxCeiling === null
          ? 'Unlimited'
          : this.hubHint(annotationKey) || 'Inherit'}
        .value=${value && value > 0 ? String(value) : ''}
        ?disabled=${!canEdit || (unlimited && maxCeiling === null)}
        @sl-input=${(e: Event) => {
          const rawInput = (e.target as HTMLInputElement).value;
          const parsed = parseCountLimitInput(rawInput);
          const errors = { ...this.countLimitErrors };
          if (maxCeiling !== null && /^0+$/.test(rawInput.trim())) {
            errors[annotationKey] =
              `Unlimited (0) is not allowed while a hub ceiling (${maxCeiling}) is set.`;
          } else if (parsed.error) {
            // Keep the current value: an invalid entry never clears a stored limit.
            errors[annotationKey] = parsed.error;
          } else if (maxCeiling !== null && parsed.value !== null && parsed.value > maxCeiling) {
            errors[annotationKey] = `Must be at most the hub ceiling (${maxCeiling}).`;
          } else {
            delete errors[annotationKey];
            set(parsed.value);
          }
          this.countLimitErrors = errors;
        }}
      ></sl-input>
      ${maxCeiling === null
        ? html`<sl-checkbox
            size="small"
            class="unlimited"
            ?checked=${unlimited}
            ?disabled=${!canEdit}
            @sl-change=${(e: Event) => {
              const errors = { ...this.countLimitErrors };
              delete errors[annotationKey];
              this.countLimitErrors = errors;
              set((e.target as HTMLInputElement).checked ? 0 : null);
            }}
            >Unlimited</sl-checkbox
          >`
        : nothing}
      ${this.countLimitErrors[annotationKey]
        ? html`<span class="field-help count-limit-error" style="color: var(--sl-color-danger-600);"
            >${this.countLimitErrors[annotationKey]}</span
          >`
        : html`<span class="field-help"
            >${help}${ceilingNote}${storedUnlimitedOverridden
              ? ' Stored Unlimited is overridden by the hub ceiling.'
              : ''}</span
          >`}
    </div>`;
  }

  /**
   * Renders a small hub-default indicator icon with a tooltip showing the
   * inherited hub value. Returns `nothing` when the setting is overridden at
   * the project level or when no hub default exists.
   */
  private renderHubIndicator(annotationKey: string) {
    const entry = this.resolvedSettings[annotationKey];
    if (entry && !entry.projectSet && entry.hubDefault === 'unknown') {
      return html`
        <sl-tooltip content=${HUB_FALLBACK_UNKNOWN_TOOLTIP}>
          <sl-icon name="building" class="hub-indicator-icon hub-fallback-unknown"></sl-icon>
        </sl-tooltip>
      `;
    }
    if (!entry || entry.projectSet || entry.hubDefault !== 'present') {
      return nothing;
    }
    let displayValue = 'set';
    if (entry.hubValue != null) {
      if (typeof entry.hubValue === 'boolean') {
        displayValue = entry.hubValue ? 'enabled' : 'disabled';
      } else {
        displayValue = String(entry.hubValue);
      }
    }
    return html`
      <sl-tooltip content=${hubFallbackTooltip(displayValue)}>
        <sl-icon name="building" class="hub-indicator-icon"></sl-icon>
      </sl-tooltip>
    `;
  }

  /**
   * Whether every runtime broker linked to this project (the same list shown
   * on the Brokers tab) is reliably known to be Kubernetes: at least one
   * linked broker, and every one of them registers only "kubernetes"
   * profiles. This deliberately does not guess — a project with no linked
   * broker, a broker with no profile info, or a mix of runtime types across
   * its brokers, all read as false here.
   */
  private get projectIsKubernetesOnly(): boolean {
    if (this.brokers.length === 0) return false;
    return this.brokers.every((b) => isBrokerKubernetesOnly(b));
  }

  /**
   * Short explanation rendered into the GCP identity select's `help-text`
   * slot when this project's linked brokers are reliably Kubernetes-only:
   * what a Block default means there (ptone/scion#4077).
   *
   * Rendered as a slotted child of the `<sl-select>` (not a sibling
   * `aria-describedby` reference) because the element that receives focus is
   * the `role="combobox"` input inside Shoelace's shadow root, which an
   * attribute on the host cannot reach across the shadow boundary. Shoelace
   * wires its own `help-text` slot to that combobox's `aria-describedby`
   * internally.
   */
  private renderKubernetesBlockHint(): TemplateResult | typeof nothing {
    if (!this.projectIsKubernetesOnly) return nothing;
    return html`<div slot="help-text">${KUBERNETES_BLOCK_HINT}</div>`;
  }

  /**
   * The default picker's field help. On a Kubernetes-bound project the
   * generic "Block prevents access" does not hold (the pod's service account
   * can still get a federated token), so Block is left to the help-text slot
   * (KUBERNETES_BLOCK_HINT).
   */
  private get gcpIdentityFieldHelp(): string {
    if (this.projectIsKubernetesOnly) {
      return (
        'Controls the GCP identity of new agents. "Passthrough" allows host identity, "Assign" ' +
        'binds a specific service account, and "Block" works as described above.'
      );
    }
    return (
      'Controls GCP metadata server access for new agents. "Block" prevents access, ' +
      '"Passthrough" allows host identity, "Assign" binds a specific service account.'
    );
  }

  /**
   * Describes the hub default GCP identity this project inherits while its
   * own setting is "inherit". For "assign" it names the service account (the
   * mode alone doesn't say which identity agents get); for "passthrough" it
   * notes that the hub default only takes effect on the embedded broker.
   */
  private renderInheritedGCPIdentityHint() {
    if (this.configDefaultGCPIdentityMode) {
      return nothing;
    }
    const mode = this.resolvedSettings['scion.io/default-gcp-identity-mode'];
    if (!mode || mode.hubDefault !== 'present' || !mode.hubValue) {
      return nothing;
    }
    if (mode.hubValue === 'assign') {
      const saEntry = this.resolvedSettings['scion.io/default-gcp-identity-service-account-id'];
      const saID =
        saEntry?.hubDefault === 'present' && saEntry.hubValue != null
          ? String(saEntry.hubValue)
          : '';
      // No service account configured: the consumption-side ladder falls
      // through to "Block" the same way an unverified one does; the
      // help-text slot says what Block means on Kubernetes.
      if (!saID && this.projectIsKubernetesOnly) {
        return html`<span class="field-help"
          >Inherited from hub: the hub default is "Assign", but no service account is configured, so
          it falls back to "Block".</span
        >`;
      }
      const sa = this.gcpServiceAccounts.find((s) => s.id === saID);
      const saLabel = sa ? sa.email : saID;
      return html`<span class="field-help"
        >Inherited from hub: agents are assigned
        ${saLabel || 'the hub default service account'}.</span
      >`;
    }
    if (mode.hubValue === 'passthrough') {
      if (this.projectIsKubernetesOnly) {
        // This rung only ever reaches passthrough for a local container
        // runtime (docker/podman) on the hub's own embedded broker
        // (hubDefaultPassthroughAllowed + hubDefaultRuntimeAllowed,
        // pkg/hub/default_gcp_identity.go, ptone/scion#2186) — Kubernetes is
        // never in that allowed set, embedded broker or not. When denied,
        // Phase 1 (ptone/scion#2338) leaves the identity unset rather than
        // writing an explicit "block", so the broker applies its own
        // Kubernetes default (passthrough). For a confirmed Kubernetes-bound
        // project that denial is unconditional, so this is informational,
        // not a rejection warning.
        return html`<span class="field-help"
          >Inherited from hub: passthrough only reaches a local container runtime (docker/podman) on
          the hub's own embedded broker — Kubernetes is never eligible, so here no identity is
          explicitly set, and this project's Kubernetes runtime applies its own default
          automatically.</span
        >`;
      }
      return html`<span class="field-help"
        >Inherited from hub: passthrough applies only to agents on the hub's embedded broker; agents
        on other brokers get "Block".</span
      >`;
    }
    return nothing;
  }

  private loadProfileDefaultRows(map: Record<string, string> | null | undefined): void {
    this.profileDefaultsStored = { ...(map ?? {}) };
    this.profileDefaultRows = rowsFromMap(map, () => ++this.profileDefaultRowKey);
  }

  /** Whether the per-profile rows differ from the stored map. */
  private get profileDefaultsDirty(): boolean {
    const rows = this.profileDefaultRows;
    const complete = mapFromRows(rows);
    // An incomplete row is an edit even though it maps to nothing yet.
    if (Object.keys(complete).length !== rows.length) return true;
    return !sameProfileMap(complete, this.profileDefaultsStored);
  }

  /** The profiles this project's linked brokers report. */
  private get knownBrokerProfiles(): KnownProfile[] {
    return knownProfiles(this.brokers);
  }

  private updateProfileDefaultRow(key: number, patch: Partial<ProfileDefaultRow>): void {
    this.profileDefaultRows = this.profileDefaultRows.map((row) =>
      row.key === key ? { ...row, ...patch } : row
    );
  }

  private addProfileDefaultRow(): void {
    const free = profileOptionsForRow(
      { key: -1, profile: '', serviceAccountId: '' },
      this.profileDefaultRows,
      this.knownBrokerProfiles
    );
    this.profileDefaultRows = [
      ...this.profileDefaultRows,
      {
        key: ++this.profileDefaultRowKey,
        profile: free.length === 1 ? (free[0] ?? '') : '',
        serviceAccountId: '',
      },
    ];
  }

  private removeProfileDefaultRow(key: number): void {
    this.profileDefaultRows = this.profileDefaultRows.filter((row) => row.key !== key);
  }

  private serviceAccountLabel(id: string): string {
    const sa = this.gcpServiceAccounts.find((s) => s.id === id);
    return sa ? sa.displayName || sa.email : id;
  }

  /** The hub default mode and account, when the resolved endpoint reports them. */
  private get hubGCPIdentityDefault(): { mode: string; serviceAccountId: string } {
    const mode = this.resolvedSettings['scion.io/default-gcp-identity-mode'];
    const sa = this.resolvedSettings['scion.io/default-gcp-identity-service-account-id'];
    return {
      mode: mode?.hubDefault === 'present' && mode.hubValue ? String(mode.hubValue) : '',
      serviceAccountId: sa?.hubDefault === 'present' && sa.hubValue ? String(sa.hubValue) : '',
    };
  }

  private effectiveIdentitySourceSuffix(
    source: (EffectiveIdentity | BrokerEffectiveIdentity)['source']
  ): string {
    switch (source) {
      case 'broker':
        return " (this broker's default)";
      case 'profile':
        return " (this profile's default)";
      case 'project':
        return ' (project default)';
      case 'hub':
        return ' (hub default)';
      default:
        return '';
    }
  }

  private describeEffectiveIdentity(
    e: EffectiveIdentity | BrokerEffectiveIdentity,
    kubernetes: boolean
  ): string {
    const what =
      e.mode === 'assign'
        ? `Assign ${this.serviceAccountLabel(e.serviceAccountId)}`
        : e.mode === 'passthrough'
          ? 'Passthrough'
          : e.mode === 'block'
            ? 'Block'
            : kubernetes
              ? 'No identity set (the Kubernetes runtime applies its default)'
              : 'No identity set (the runtime applies its default)';
    return `${what}${this.effectiveIdentitySourceSuffix(e.source)}`;
  }

  private serviceAccountDetailHref(saId: string): string | null {
    const sa = this.gcpServiceAccounts.find((s) => s.id === saId);
    if (sa) return saDetailPath(sa);
    const cached = this.saStatusCache.get(saId);
    if (cached?.state === 'loaded' && cached.status?.account?.id) {
      const acct = cached.status.account;
      return saDetailPath({
        id: acct.id,
        scope: acct.scope,
        scopeId: acct.scope === 'project' ? this.projectId : '',
      });
    }
    if (this.projectId) {
      return saDetailPath({ id: saId, scope: 'project', scopeId: this.projectId });
    }
    return null;
  }

  private summarizeMappingStates(
    mappings: readonly GCPServiceAccountProfileMapping[]
  ): 'mapped' | 'creatable' | 'not_mapped' | 'unknown' | null {
    if (mappings.length === 0) return null;
    if (mappings.some((m) => m.state === 'not_mapped')) return 'not_mapped';
    if (mappings.some((m) => m.state === 'unknown' || m.state === 'not_reported')) return 'unknown';
    if (mappings.some((m) => m.state === 'creatable')) return 'creatable';
    if (mappings.every((m) => m.state === 'mapped')) return 'mapped';
    return 'unknown';
  }

  private effectiveMappingState(
    saId: string,
    predicate: (m: GCPServiceAccountProfileMapping) => boolean
  ): 'mapped' | 'creatable' | 'not_mapped' | 'unknown' | 'error' | null {
    // Reference reactive version so Lit tracks cache updates during render.
    void this.saStatusVersion;
    const entry = this.saStatusCache.get(saId);
    if (!entry || entry.state === 'loading' || entry.state === 'forbidden') return null;
    if (entry.state === 'error') return 'error';
    const list = Array.isArray(entry.status?.mappings) ? entry.status.mappings : [];
    return this.summarizeMappingStates(list.filter(predicate));
  }

  private renderEffectiveMappingBadge(
    state: 'mapped' | 'creatable' | 'not_mapped' | 'unknown' | 'error' | null
  ): TemplateResult | typeof nothing {
    if (!state) return nothing;
    switch (state) {
      case 'mapped':
        return html`<sl-badge
          class="effective-mapping-badge"
          data-mapping-state="mapped"
          variant="success"
          >Mapped</sl-badge
        >`;
      case 'creatable':
        return html`<sl-badge
          class="effective-mapping-badge"
          data-mapping-state="creatable"
          variant="primary"
          >KSA created at start</sl-badge
        >`;
      case 'not_mapped':
        return html`<sl-badge
          class="effective-mapping-badge"
          data-mapping-state="not_mapped"
          variant="warning"
          >Not mapped</sl-badge
        >`;
      case 'unknown':
        return html`<sl-badge
          class="effective-mapping-badge"
          data-mapping-state="unknown"
          variant="neutral"
          >Unknown</sl-badge
        >`;
      case 'error':
        return html`<sl-badge
          class="effective-mapping-badge"
          data-mapping-state="error"
          variant="danger"
          >Status error</sl-badge
        >`;
    }
  }

  private renderEffectiveIdentity(
    e: EffectiveIdentity | BrokerEffectiveIdentity,
    kubernetes: boolean,
    mappingPredicate: (m: GCPServiceAccountProfileMapping) => boolean
  ): TemplateResult | string {
    if (e.mode !== 'assign' || !e.serviceAccountId) {
      return this.describeEffectiveIdentity(e, kubernetes);
    }
    const label = this.serviceAccountLabel(e.serviceAccountId);
    const href = this.serviceAccountDetailHref(e.serviceAccountId);
    const saNode = href
      ? html`<a class="effective-sa-link" href=${href}>${label}</a>`
      : html`${label}`;
    const suffix = this.effectiveIdentitySourceSuffix(e.source);
    const badge = this.renderEffectiveMappingBadge(
      this.effectiveMappingState(e.serviceAccountId, mappingPredicate)
    );
    return html`<span class="effective-identity-cell"
      ><span>Assign ${saNode}${suffix}</span>${badge}</span
    >`;
  }

  private syncReferencedSAStatuses(): void {
    const projectId = this.projectId;
    if (!projectId) return;

    const project = {
      mode: this.configDefaultGCPIdentityMode,
      serviceAccountId:
        this.configDefaultGCPIdentityMode === 'assign' ? this.configDefaultGCPIdentitySAID : '',
    };
    const hub = this.hubGCPIdentityDefault;
    const referenced = new Set<string>();

    const profileMap = mapFromRows(this.profileDefaultRows);
    const knownProfileNames = new Set(this.knownBrokerProfiles.map((p) => p.name));
    const profileNames = [
      ...this.knownBrokerProfiles.map((p) => p.name),
      ...this.profileDefaultRows
        .filter((r) => r.profile && !knownProfileNames.has(r.profile))
        .map((r) => r.profile),
    ];
    for (const name of profileNames) {
      const eff = effectiveIdentityForProfile(name, profileMap, project, hub);
      if (eff.mode === 'assign' && eff.serviceAccountId) {
        referenced.add(eff.serviceAccountId);
      }
    }

    const brokerMap = brokerMapFromRows(this.brokerDefaultRows);
    const knownBrokerIds = new Set(this.knownFlatProjectBrokers.map((b) => b.id));
    const brokerIds = [
      ...this.knownFlatProjectBrokers.map((b) => b.id),
      ...this.brokerDefaultRows
        .filter((r) => r.brokerId && !knownBrokerIds.has(r.brokerId))
        .map((r) => r.brokerId),
    ];
    for (const id of brokerIds) {
      const eff = effectiveIdentityForBroker(id, brokerMap, project, hub);
      if (eff.mode === 'assign' && eff.serviceAccountId) {
        referenced.add(eff.serviceAccountId);
      }
    }

    const generation = this.saStatusGeneration;
    for (const saId of referenced) {
      if (this.saStatusCache.has(saId)) continue;
      const pending: { state: 'loading' } = { state: 'loading' };
      this.saStatusCache.set(saId, pending);
      void this.fetchSAStatus(projectId, saId, generation, pending);
    }
  }

  private async fetchSAStatus(
    projectId: string,
    saId: string,
    generation: number,
    pending: { state: 'loading' }
  ): Promise<void> {
    const isCurrent = (): boolean =>
      this.isConnected &&
      generation === this.saStatusGeneration &&
      this.projectId === projectId &&
      this.saStatusCache.get(saId) === pending;

    try {
      const response = await apiFetch(saStatusUrl(projectId, saId), {
        suppressAccessDeniedToast: true,
      });
      if (!isCurrent()) {
        return;
      }
      if (response.status === 401 || response.status === 403) {
        this.saStatusCache.set(saId, { state: 'forbidden' });
      } else if (!response.ok) {
        this.saStatusCache.set(saId, { state: 'error' });
      } else {
        const status = (await response.json()) as GCPServiceAccountStatus;
        if (!isCurrent()) {
          return;
        }
        this.saStatusCache.set(saId, { state: 'loaded', status });
      }
    } catch {
      if (!isCurrent()) {
        return;
      }
      this.saStatusCache.set(saId, { state: 'error' });
    }
    this.saStatusVersion++;
  }

  private loadBrokerDefaultRows(map: Record<string, string> | null | undefined): void {
    this.brokerDefaultsStored = { ...(map ?? {}) };
    this.brokerDefaultRows = brokerRowsFromMap(map, () => ++this.brokerDefaultRowKey);
  }

  /** Whether the per-broker rows differ from the stored map. */
  private get brokerDefaultsDirty(): boolean {
    const rows = this.brokerDefaultRows;
    const complete = brokerMapFromRows(rows);
    if (Object.keys(complete).length !== rows.length) return true;
    return !sameBrokerMap(complete, this.brokerDefaultsStored);
  }

  /** The flat Runtime Brokers linked to / providing to this project. */
  private get knownFlatProjectBrokers(): KnownFlatBroker[] {
    return knownFlatBrokers(this.brokers);
  }

  private updateBrokerDefaultRow(key: number, patch: Partial<BrokerDefaultRow>): void {
    this.brokerDefaultRows = this.brokerDefaultRows.map((row) =>
      row.key === key ? { ...row, ...patch } : row
    );
  }

  private addBrokerDefaultRow(): void {
    const free = brokerOptionsForRow(
      { key: -1, brokerId: '', serviceAccountId: '' },
      this.brokerDefaultRows,
      this.knownFlatProjectBrokers
    );
    this.brokerDefaultRows = [
      ...this.brokerDefaultRows,
      {
        key: ++this.brokerDefaultRowKey,
        brokerId: free.length === 1 ? (free[0]?.id ?? '') : '',
        serviceAccountId: '',
      },
    ];
  }

  private removeBrokerDefaultRow(key: number): void {
    this.brokerDefaultRows = this.brokerDefaultRows.filter((row) => row.key !== key);
  }

  private renderBrokerDefaultMessages(
    messages: readonly string[],
    kind: 'error' | 'warning'
  ): TemplateResult[] {
    return messages.map((m) =>
      kind === 'error'
        ? html`<span class="field-help field-help-error broker-default-error" role="alert"
            >${m}</span
          >`
        : html`<sl-alert class="broker-default-warning" variant="warning" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            ${m}
          </sl-alert>`
    );
  }

  private get knownTemplateSlugs(): Set<string> {
    const out = new Set<string>();
    for (const t of this.dropdownTemplates) {
      const slug = normalizeTemplateSlug(t.slug || t.name);
      if (slug) out.add(slug);
    }
    return out;
  }

  private loadTemplateOverrideRows(
    map: Record<string, ProjectTemplateOverride> | null | undefined
  ): void {
    this.templateOverrideRows = templateOverrideRowsFromMap(
      map,
      this.knownTemplateSlugs,
      () => ++this.templateOverrideRowKey
    );
  }

  private get templateOverridesDirty(): boolean {
    const rows = this.templateOverrideRows;
    if (rows.some((row) => templateOverrideRowProblem(row, rows) !== '')) {
      return true;
    }
    return !sameTemplateOverrideMap(
      templateOverrideMapFromRows(rows),
      this.settings?.templateOverrides
    );
  }

  private addTemplateOverrideRow(): void {
    if (this.templateOverrideRows.length >= MAX_TEMPLATE_OVERRIDES) return;
    const usedSlugs = new Set(
      this.templateOverrideRows.map((r) => normalizeTemplateSlug(r.slug)).filter(Boolean)
    );
    const nextCatalog = this.dropdownTemplates.find((t) => {
      const s = normalizeTemplateSlug(t.slug || t.name);
      return s !== '' && !usedSlugs.has(s);
    });
    const hasCatalogOptions = Boolean(nextCatalog);
    this.templateOverrideRows = [
      ...this.templateOverrideRows,
      {
        key: ++this.templateOverrideRowKey,
        slug: nextCatalog ? normalizeTemplateSlug(nextCatalog.slug || nextCatalog.name) : '',
        customSlug: !hasCatalogOptions,
        harnessConfig: '',
        modelSelection: '',
        customModel: '',
        thinkingLevelText: '',
      },
    ];
  }

  private updateTemplateOverrideRow(
    key: number,
    patch: Partial<Omit<TemplateOverrideRow, 'key'>>
  ): void {
    this.templateOverrideRows = this.templateOverrideRows.map((row) =>
      row.key === key ? { ...row, ...patch } : row
    );
  }

  private removeTemplateOverrideRow(key: number): void {
    this.templateOverrideRows = this.templateOverrideRows.filter((row) => row.key !== key);
  }

  /**
   * Project-level per-template overrides editor (ptone/scion#7880),
   * shown only when `hub.project_template_overrides` is enabled.
   */
  private renderTemplateOverrides(canEdit: boolean): TemplateResult | typeof nothing {
    if (!projectTemplateOverridesEnabled()) return nothing;

    const rows = this.templateOverrideRows;
    const dirty = this.templateOverridesDirty;
    const collectionErr = dirty ? templateOverrideCollectionProblem(rows) : '';
    const canAdd = canEdit && rows.length < MAX_TEMPLATE_OVERRIDES;

    return html`
      <div
        class="config-field template-overrides-section"
        data-field=${TEMPLATE_OVERRIDES_FIELD}
        data-testid="project-template-overrides-section"
      >
        <label id="template-overrides-label">Template Overrides</label>
        <span class="field-help"
          >Override harness config, model, or thinking level for specific templates in this project
          without modifying the templates. Empty fields inherit from the project defaults
          above.</span
        >
        ${rows.length > 0
          ? html`
              <div
                class="template-override-rows"
                role="group"
                aria-labelledby="template-overrides-label"
              >
                ${rows.map((row) => this.renderTemplateOverrideRow(row, canEdit, dirty))}
              </div>
            `
          : html`<span class="field-help template-overrides-empty"
              >No per-template overrides configured. All templates inherit the project defaults
              above.</span
            >`}
        ${collectionErr
          ? html`<span class="field-help field-help-error template-override-error" role="alert"
              >${collectionErr}</span
            >`
          : nothing}
        <div>
          <sl-button
            class="template-override-add"
            size="small"
            ?disabled=${!canAdd}
            @click=${() => this.addTemplateOverrideRow()}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            Add template override
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderTemplateOverrideRow(
    row: TemplateOverrideRow,
    canEdit: boolean,
    dirty: boolean
  ): TemplateResult {
    const rows = this.templateOverrideRows;
    const known = this.knownTemplateSlugs;
    const normalizedSlug = normalizeTemplateSlug(row.slug);
    const usedByOther = new Set(
      rows
        .filter((r) => r.key !== row.key)
        .map((r) => normalizeTemplateSlug(r.slug))
        .filter(Boolean)
    );
    const catalogOptions = this.dropdownTemplates.filter((t) => {
      const s = normalizeTemplateSlug(t.slug || t.name);
      return s !== '' && (!usedByOther.has(s) || s === normalizedSlug);
    });
    const slugMissingFromCatalog =
      !this.dropdownTemplatesLoadFailed &&
      known.size > 0 &&
      normalizedSlug !== '' &&
      !known.has(normalizedSlug);

    const allowedHarnessConfigs = this.harnessConfigs.filter(
      (hc) => hc.name.toLowerCase() !== 'shell'
    );
    const hcInCatalog =
      !row.harnessConfig ||
      allowedHarnessConfigs.some((hc) => hc.name === row.harnessConfig) ||
      (allowedHarnessConfigs.length === 0 &&
        (KNOWN_HARNESS_NAMES as readonly string[]).includes(row.harnessConfig));

    const problem = dirty ? templateOverrideRowProblem(row, rows) : '';
    const mismatchHint = templateOverrideModelMismatchHint(row, this.dropdownTemplates);

    return html`
      <div class="template-override-row" data-template-slug=${normalizedSlug}>
        <div class="template-override-inputs">
          <div class="template-override-cell">
            ${row.customSlug
              ? html`
                  <sl-input
                    class="template-override-slug-input"
                    size="small"
                    label="Template slug"
                    placeholder="e.g. developer"
                    .value=${row.slug}
                    ?disabled=${!canEdit}
                    @sl-input=${(e: Event) => {
                      this.updateTemplateOverrideRow(row.key, {
                        slug: (e.target as HTMLInputElement).value,
                      });
                    }}
                  ></sl-input>
                `
              : html`
                  <sl-select
                    class="template-override-slug-select"
                    size="small"
                    label="Template"
                    placeholder="Select template"
                    value=${row.slug}
                    ?disabled=${!canEdit}
                    @sl-change=${(e: Event) => {
                      const val = (e.target as HTMLSelectElement).value;
                      if (val === '__custom__') {
                        this.updateTemplateOverrideRow(row.key, { customSlug: true, slug: '' });
                      } else {
                        this.updateTemplateOverrideRow(row.key, { slug: val });
                      }
                    }}
                  >
                    ${catalogOptions.map((t) => {
                      const slug = normalizeTemplateSlug(t.slug || t.name);
                      return html`<sl-option value=${slug}
                        >${t.displayName ? `${t.displayName} (${slug})` : slug}</sl-option
                      >`;
                    })}
                    ${normalizedSlug && !known.has(normalizedSlug)
                      ? html`<sl-option value=${row.slug}>${row.slug}</sl-option>`
                      : nothing}
                    <sl-option value="__custom__">Other (custom slug)…</sl-option>
                  </sl-select>
                `}
          </div>

          <div class="template-override-cell">
            <sl-select
              class="template-override-harness-select"
              size="small"
              label="Harness Config"
              placeholder="Inherit"
              clearable
              value=${row.harnessConfig}
              ?disabled=${!canEdit}
              @sl-change=${(e: Event) => {
                this.updateTemplateOverrideRow(row.key, {
                  harnessConfig: (e.target as HTMLSelectElement).value,
                });
              }}
            >
              ${allowedHarnessConfigs.length > 0
                ? allowedHarnessConfigs.map(
                    (hc) => html`
                      <sl-option value=${hc.name}>
                        ${hc.displayName || hc.name}
                        ${hc.harness ? html` <small>(${hc.harness})</small>` : ''}
                      </sl-option>
                    `
                  )
                : KNOWN_HARNESS_NAMES.map(
                    (name) => html`<sl-option value=${name}>${harnessDisplayName(name)}</sl-option>`
                  )}
              ${!hcInCatalog
                ? html`<sl-option value=${row.harnessConfig}>${row.harnessConfig}</sl-option>`
                : nothing}
            </sl-select>
          </div>

          <div class="template-override-cell">
            <sl-select
              class="template-override-model-select"
              size="small"
              label="Model"
              placeholder="Inherit"
              clearable
              value=${row.modelSelection}
              ?disabled=${!canEdit}
              @sl-change=${(e: Event) => {
                const val = (e.target as HTMLSelectElement).value as TemplateOverrideModelSelection;
                this.updateTemplateOverrideRow(row.key, {
                  modelSelection: val,
                  customModel: val === 'other' ? row.customModel : '',
                });
              }}
            >
              <sl-option value="small">Small</sl-option>
              <sl-option value="medium">Medium</sl-option>
              <sl-option value="large">Large</sl-option>
              <sl-option value="extra-large">Extra Large</sl-option>
              <sl-option value="other">Other (specify)</sl-option>
            </sl-select>
            ${row.modelSelection === 'other'
              ? html`
                  <sl-input
                    class="template-override-custom-model"
                    size="small"
                    label="Model ID"
                    placeholder="e.g. claude-opus-4-8"
                    .value=${row.customModel}
                    ?disabled=${!canEdit}
                    @sl-input=${(e: Event) => {
                      this.updateTemplateOverrideRow(row.key, {
                        customModel: (e.target as HTMLInputElement).value,
                      });
                    }}
                  ></sl-input>
                `
              : nothing}
          </div>

          <div class="template-override-cell">
            <sl-input
              class="template-override-thinking-input"
              size="small"
              type="number"
              min="1"
              max="100"
              step="1"
              label="Thinking"
              placeholder="Inherit"
              clearable
              .value=${row.thinkingLevelText}
              ?disabled=${!canEdit}
              @sl-input=${(e: Event) => {
                this.updateTemplateOverrideRow(row.key, {
                  thinkingLevelText: (e.target as HTMLInputElement).value,
                });
              }}
            ></sl-input>
          </div>

          <sl-icon-button
            class="template-override-remove"
            name="trash"
            label="Remove template override"
            ?disabled=${!canEdit}
            @click=${() => this.removeTemplateOverrideRow(row.key)}
          ></sl-icon-button>
        </div>

        ${slugMissingFromCatalog || problem || mismatchHint
          ? html`
              <div class="template-override-meta">
                ${slugMissingFromCatalog
                  ? html`<sl-badge class="template-override-missing-badge" variant="warning"
                      >Template not found</sl-badge
                    >`
                  : nothing}
                ${problem
                  ? html`<span
                      class="field-help field-help-error template-override-row-error"
                      role="alert"
                      >${problem}</span
                    >`
                  : nothing}
                ${mismatchHint
                  ? html`<span class="template-override-hint">${mismatchHint}</span>`
                  : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  /**
   * The per-broker default service account editor for flat Runtime Brokers
   * (ptone/scion#8185).
   */
  private renderBrokerDefaults(canEdit: boolean): TemplateResult | typeof nothing {
    const rows = this.brokerDefaultRows;
    const known = this.knownFlatProjectBrokers;
    const knownIds = new Set(known.map((b) => b.id));
    const errors = this.brokerDefaultErrors;
    const warnings = this.brokerDefaultWarnings;
    const missing = brokersMissingDefault(rows, known);
    const dirty = this.brokerDefaultsDirty;
    const canAdd =
      canEdit &&
      rows.length < 64 &&
      brokerOptionsForRow({ key: -1, brokerId: '', serviceAccountId: '' }, rows, known).length > 0;
    const project = {
      mode: this.configDefaultGCPIdentityMode,
      serviceAccountId:
        this.configDefaultGCPIdentityMode === 'assign' ? this.configDefaultGCPIdentitySAID : '',
    };
    const hub = this.hubGCPIdentityDefault;
    const currentMap = brokerMapFromRows(rows);
    const effectiveBrokers: KnownFlatBroker[] = [
      ...known,
      ...rows
        .filter((r) => r.brokerId && !knownIds.has(r.brokerId))
        .map((r) => ({ id: r.brokerId, name: r.brokerId, targetLabel: '', kubernetes: false })),
    ];

    return html`
      <div class="config-field broker-defaults" data-field=${BROKER_DEFAULTS_FIELD}>
        <label id="broker-defaults-label">Per Runtime Broker default service accounts</label>
        <span class="field-help"
          >A default for one flat Runtime Broker wins over the project default above for agents
          placed on that broker when no identity is explicitly chosen. Legacy profile-based brokers
          use per-profile defaults below. Only verified service accounts are offered.</span
        >
        ${rows.length > 0
          ? html`
              <div class="broker-default-rows" role="group" aria-labelledby="broker-defaults-label">
                ${rows.map((row) => this.renderBrokerDefaultRow(row, canEdit, dirty))}
              </div>
            `
          : html`<span class="field-help broker-defaults-empty"
              >No per-broker defaults. Every flat Runtime Broker uses the project default.</span
            >`}
        ${this.renderBrokerDefaultMessages(errors.general, 'error')}
        ${this.renderBrokerDefaultMessages(warnings.general, 'warning')}
        ${missing.length > 0
          ? html`<sl-alert class="broker-default-sibling-warning" variant="warning" open>
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${missing.length === 1
                ? html`Kubernetes Runtime Broker "${missing[0].name}" has no per-broker default
                  while another flat broker has one, so its agents use the project default. That
                  identity may not be mapped on that broker's cluster.`
                : html`Kubernetes Runtime Brokers ${missing.map((b) => `"${b.name}"`).join(', ')}
                  have no per-broker default while another flat broker has one, so their agents use
                  the project default. That identity may not be mapped on those clusters.`}
            </sl-alert>`
          : nothing}
        <div>
          <sl-button
            class="broker-default-add"
            size="small"
            ?disabled=${!canAdd}
            @click=${() => this.addBrokerDefaultRow()}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            Add Runtime Broker default
          </sl-button>
        </div>
        ${effectiveBrokers.length > 0
          ? html`
              <div class="broker-effective">
                <span class="broker-effective-title"
                  >Effective default identity per flat Runtime Broker</span
                >
                <table class="broker-effective-table">
                  <thead>
                    <tr>
                      <th scope="col">Runtime Broker</th>
                      <th scope="col">New agents get</th>
                    </tr>
                  </thead>
                  <tbody>
                    ${effectiveBrokers.map(
                      (b) => html`
                        <tr data-broker=${b.id}>
                          <td>${b.name}</td>
                          <td>
                            ${this.renderEffectiveIdentity(
                              effectiveIdentityForBroker(b.id, currentMap, project, hub),
                              b.kubernetes,
                              (m) => m.brokerId === b.id
                            )}
                          </td>
                        </tr>
                      `
                    )}
                  </tbody>
                </table>
                <span class="field-help"
                  >For agents on flat Runtime Brokers that choose no identity. Unsaved edits are
                  included.</span
                >
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderBrokerDefaultRow(
    row: BrokerDefaultRow,
    canEdit: boolean,
    dirty: boolean
  ): TemplateResult {
    const rows = this.brokerDefaultRows;
    const known = this.knownFlatProjectBrokers;
    const problem = brokerRowProblem(row, rows);
    const rowErrors = row.brokerId ? (this.brokerDefaultErrors.byBroker[row.brokerId] ?? []) : [];
    const rowWarnings = row.brokerId
      ? (this.brokerDefaultWarnings.byBroker[row.brokerId] ?? [])
      : [];
    const options = brokerOptionsForRow(row, rows, known);
    const saOptions = serviceAccountOptionsForBroker(this.gcpServiceAccounts, row.brokerId);
    const savedSAMissing =
      row.serviceAccountId !== '' && !saOptions.some((sa) => sa.id === row.serviceAccountId);
    const linked = known.some((b) => b.id === row.brokerId);
    const selectedLabel = known.find((b) => b.id === row.brokerId)?.name || row.brokerId;
    return html`
      <div class="broker-default-row" data-broker=${row.brokerId}>
        <div class="broker-default-inputs">
          <sl-select
            class="broker-default-broker"
            label="Runtime Broker"
            placeholder="Select a flat Runtime Broker"
            value=${row.brokerId}
            ?disabled=${!canEdit}
            @sl-change=${(e: Event) => {
              this.updateBrokerDefaultRow(row.key, {
                brokerId: (e.target as HTMLSelectElement).value,
              });
            }}
          >
            ${options.map((opt) => {
              const note = opt.stale
                ? html` <small>(not linked to this project)</small>`
                : opt.targetLabel
                  ? html` <small>(${opt.targetLabel})</small>`
                  : nothing;
              return html`<sl-option value=${opt.id}>${opt.name}${note}</sl-option>`;
            })}
          </sl-select>
          <sl-select
            class="broker-default-sa"
            label="Service account"
            placeholder="Select a verified service account"
            value=${row.serviceAccountId}
            ?disabled=${!canEdit}
            @sl-change=${(e: Event) => {
              this.updateBrokerDefaultRow(row.key, {
                serviceAccountId: (e.target as HTMLSelectElement).value,
              });
            }}
          >
            ${saOptions.map(
              (sa) => html`
                <sl-option value=${sa.id}>
                  ${sa.displayName || sa.email}
                  <small>(${sa.email})</small>${sa.scope === 'hub' ? ' (Hub)' : ''}
                </sl-option>
              `
            )}
            ${savedSAMissing
              ? html`<sl-option value=${row.serviceAccountId}
                  >${row.serviceAccountId}
                  <small>(not a verified account in this project)</small></sl-option
                >`
              : nothing}
          </sl-select>
          <sl-icon-button
            class="broker-default-remove"
            name="trash"
            label=${row.brokerId
              ? `Remove the default for Runtime Broker ${selectedLabel}`
              : 'Remove this row'}
            ?disabled=${!canEdit}
            @click=${() => this.removeBrokerDefaultRow(row.key)}
          ></sl-icon-button>
        </div>
        ${row.brokerId && !linked
          ? html`<span class="field-help"
              >Runtime Broker "${row.brokerId}" is no longer linked to this project.</span
            >`
          : nothing}
        ${problem && dirty
          ? html`<span class="field-help field-help-error broker-default-problem">${problem}</span>`
          : nothing}
        ${this.renderBrokerDefaultMessages(rowErrors, 'error')}
        ${this.renderBrokerDefaultMessages(rowWarnings, 'warning')}
      </div>
    `;
  }

  private renderProfileDefaultMessages(
    messages: readonly string[],
    kind: 'error' | 'warning'
  ): TemplateResult[] {
    return messages.map((m) =>
      kind === 'error'
        ? html`<span class="field-help field-help-error profile-default-error" role="alert"
            >${m}</span
          >`
        : html`<sl-alert class="profile-default-warning" variant="warning" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            ${m}
          </sl-alert>`
    );
  }

  /**
   * The per-profile default service account editor and the identity each
   * known profile resolves to (ptone/scion#3947).
   */
  private renderProfileDefaults(canEdit: boolean): TemplateResult {
    const rows = this.profileDefaultRows;
    const known = this.knownBrokerProfiles;
    const knownNames = new Set(known.map((p) => p.name));
    const errors = this.profileDefaultErrors;
    const warnings = this.profileDefaultWarnings;
    const missing = profilesMissingDefault(rows, known);
    const dirty = this.profileDefaultsDirty;
    const canAdd =
      canEdit &&
      profileOptionsForRow({ key: -1, profile: '', serviceAccountId: '' }, rows, known).length > 0;
    const project = {
      mode: this.configDefaultGCPIdentityMode,
      serviceAccountId:
        this.configDefaultGCPIdentityMode === 'assign' ? this.configDefaultGCPIdentitySAID : '',
    };
    const hub = this.hubGCPIdentityDefault;
    const currentMap = mapFromRows(rows);
    // The effective view lists every reported profile, plus any profile a
    // row names that no broker reports.
    const effectiveProfiles: KnownProfile[] = [
      ...known,
      ...rows
        .filter((r) => r.profile && !knownNames.has(r.profile))
        .map((r) => ({ name: r.profile, types: [], kubernetes: false })),
    ];

    return html`
      <div class="config-field profile-defaults" data-field=${PROFILE_DEFAULTS_FIELD}>
        <label id="profile-defaults-label">Per-profile default service accounts</label>
        <span class="field-help"
          >A default for one runtime profile wins over the project default above for agents that run
          under that profile and choose no identity. Only verified service accounts are
          offered.</span
        >
        ${rows.length > 0
          ? html`
              <div
                class="profile-default-rows"
                role="group"
                aria-labelledby="profile-defaults-label"
              >
                ${rows.map((row) => this.renderProfileDefaultRow(row, canEdit, dirty))}
              </div>
            `
          : html`<span class="field-help profile-defaults-empty"
              >No per-profile defaults. Every profile uses the project default.</span
            >`}
        ${this.renderProfileDefaultMessages(errors.general, 'error')}
        ${this.renderProfileDefaultMessages(warnings.general, 'warning')}
        ${missing.length > 0
          ? html`<sl-alert class="profile-default-sibling-warning" variant="warning" open>
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${missing.length === 1
                ? html`Kubernetes profile "${missing[0]}" has no per-profile default while another
                  profile has one, so its agents use the project default. That identity may not be
                  mapped on that profile's cluster.`
                : html`Kubernetes profiles ${missing.map((p) => `"${p}"`).join(', ')} have no
                  per-profile default while another profile has one, so their agents use the project
                  default. That identity may not be mapped on those clusters.`}
            </sl-alert>`
          : nothing}
        <div>
          <sl-button
            class="profile-default-add"
            size="small"
            ?disabled=${!canAdd}
            @click=${() => this.addProfileDefaultRow()}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            Add profile default
          </sl-button>
        </div>
        ${effectiveProfiles.length > 0
          ? html`
              <div class="profile-effective">
                <span class="profile-effective-title">Effective default identity per profile</span>
                <table class="profile-effective-table">
                  <thead>
                    <tr>
                      <th scope="col">Profile</th>
                      <th scope="col">New agents get</th>
                    </tr>
                  </thead>
                  <tbody>
                    ${effectiveProfiles.map(
                      (p) => html`
                        <tr data-profile=${p.name}>
                          <td>${p.name}</td>
                          <td>
                            ${this.renderEffectiveIdentity(
                              effectiveIdentityForProfile(p.name, currentMap, project, hub),
                              p.kubernetes,
                              (m) => m.profile === p.name
                            )}
                          </td>
                        </tr>
                      `
                    )}
                  </tbody>
                </table>
                <span class="field-help"
                  >For agents that choose no identity. Unsaved edits are included.</span
                >
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderProfileDefaultRow(
    row: ProfileDefaultRow,
    canEdit: boolean,
    dirty: boolean
  ): TemplateResult {
    const rows = this.profileDefaultRows;
    const known = this.knownBrokerProfiles;
    const problem = rowProblem(row, rows);
    const rowErrors = row.profile ? (this.profileDefaultErrors.byProfile[row.profile] ?? []) : [];
    const rowWarnings = row.profile
      ? (this.profileDefaultWarnings.byProfile[row.profile] ?? [])
      : [];
    const options = profileOptionsForRow(row, rows, known);
    const saOptions = serviceAccountOptionsForProfile(this.gcpServiceAccounts, row.profile);
    const savedSAMissing =
      row.serviceAccountId !== '' && !saOptions.some((sa) => sa.id === row.serviceAccountId);
    const reported = known.some((k) => k.name === row.profile);
    return html`
      <div class="profile-default-row" data-profile=${row.profile}>
        <div class="profile-default-inputs">
          <sl-select
            class="profile-default-profile"
            label="Profile"
            placeholder="Select a profile"
            value=${row.profile}
            ?disabled=${!canEdit}
            @sl-change=${(e: Event) => {
              this.updateProfileDefaultRow(row.key, {
                profile: (e.target as HTMLSelectElement).value,
              });
            }}
          >
            ${options.map((name) => {
              const p = known.find((k) => k.name === name);
              const note = p
                ? p.types.length > 0
                  ? html` <small>(${p.types.join(', ')})</small>`
                  : nothing
                : html` <small>(not reported by any broker)</small>`;
              return html`<sl-option value=${name}>${name}${note}</sl-option>`;
            })}
          </sl-select>
          <sl-select
            class="profile-default-sa"
            label="Service account"
            placeholder="Select a verified service account"
            value=${row.serviceAccountId}
            ?disabled=${!canEdit}
            @sl-change=${(e: Event) => {
              this.updateProfileDefaultRow(row.key, {
                serviceAccountId: (e.target as HTMLSelectElement).value,
              });
            }}
          >
            ${saOptions.map(
              (sa) => html`
                <sl-option value=${sa.id}>
                  ${sa.displayName || sa.email}
                  <small>(${sa.email})</small>${sa.scope === 'hub' ? ' (Hub)' : ''}
                </sl-option>
              `
            )}
            ${savedSAMissing
              ? html`<sl-option value=${row.serviceAccountId}
                  >${row.serviceAccountId}
                  <small>(not a verified account in this project)</small></sl-option
                >`
              : nothing}
          </sl-select>
          <sl-icon-button
            class="profile-default-remove"
            name="trash"
            label=${row.profile
              ? `Remove the default for profile ${row.profile}`
              : 'Remove this row'}
            ?disabled=${!canEdit}
            @click=${() => this.removeProfileDefaultRow(row.key)}
          ></sl-icon-button>
        </div>
        ${row.profile && !reported && known.length > 0
          ? html`<span class="field-help"
              >No broker linked to this project reports profile "${row.profile}".</span
            >`
          : nothing}
        ${problem && dirty
          ? html`<span class="field-help field-help-error profile-default-problem"
              >${problem}</span
            >`
          : nothing}
        ${this.renderProfileDefaultMessages(rowErrors, 'error')}
        ${this.renderProfileDefaultMessages(rowWarnings, 'warning')}
      </div>
    `;
  }

  private async loadHarnessConfigs(): Promise<void> {
    try {
      const response = await apiFetch(
        `/api/v1/harness-configs?status=active&projectId=${encodeURIComponent(this.projectId)}&limit=100`
      );
      if (response.ok) {
        const data = (await response.json()) as { harnessConfigs?: HarnessConfigEntry[] };
        this.harnessConfigs = data.harnessConfigs || [];
      }
    } catch (err) {
      console.error('Failed to load harness configs:', err);
    }
  }

  private async loadGCPServiceAccounts(): Promise<void> {
    try {
      const response = await apiFetch(
        // No assignStatus: the project default applies to every runtime
        // profile, so there is no single target to report a mapping for.
        projectServiceAccountListUrl(this.projectId, null)
      );
      if (response.ok) {
        const data = (await response.json()) as { items?: GCPServiceAccount[] };
        this.gcpServiceAccounts = (data.items || []).filter((sa) => sa.verified);
      }
    } catch (err) {
      console.error('Failed to load GCP service accounts:', err);
    }
  }

  /**
   * Handles `sa-list-changed` events from `<scion-gcp-service-account-list>`.
   * Updates the local `gcpServiceAccounts` state used by the "Default Service
   * Account" dropdown so it reflects additions, verifications, and deletions
   * without requiring a full page reload.
   */
  private handleSAListChanged(e: CustomEvent<SAListChangedDetail>): void {
    const { action, account } = e.detail;

    if (action === 'deleted') {
      this.gcpServiceAccounts = this.gcpServiceAccounts.filter((sa) => sa.id !== account.id);
      this.saStatusCache.delete(account.id);
      this.saStatusVersion++;
      // Clear the default SA selection if the deleted account was selected.
      if (this.configDefaultGCPIdentitySAID === account.id) {
        this.configDefaultGCPIdentitySAID = '';
      }
      return;
    }

    // Refresh cached mapping status when an account is added or re-verified.
    if (this.saStatusCache.delete(account.id)) {
      this.saStatusVersion++;
    }

    // Only add verified accounts to the dropdown
    if (!account.verified) return;

    // Dedupe by id — replace if exists, append if new
    const exists = this.gcpServiceAccounts.some((sa) => sa.id === account.id);
    if (exists) {
      this.gcpServiceAccounts = this.gcpServiceAccounts.map((sa) =>
        sa.id === account.id ? account : sa
      );
    } else {
      this.gcpServiceAccounts = [...this.gcpServiceAccounts, account];
    }
  }

  /** A failed save's message, announced to screen readers (role="alert"). */
  private renderSettingsError(): TemplateResult | typeof nothing {
    if (!this.settingsError) return nothing;
    return html`<span class="config-status error" role="alert">${this.settingsError}</span>`;
  }

  private renderSettingsConflictBanner(): TemplateResult | typeof nothing {
    if (!this.settingsConflict) return nothing;
    return html`
      <div class="conflict-banner" role="alert" data-conflict-banner="project_settings">
        <div class="conflict-banner-title">
          <sl-icon name="exclamation-triangle"></sl-icon>
          Project settings have been changed since you loaded this page
        </div>
        <div>
          Reload to see the latest values, then make your changes again. Unsaved edits on this page
          will be discarded.
        </div>
        <div class="conflict-banner-actions">
          <sl-button
            size="small"
            variant="warning"
            @click=${() => {
              this.settingsConflict = null;
              this.settingsError = null;
              this.settingsSuccess = null;
              void this.loadResolvedSettings();
            }}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Reload
          </sl-button>
        </div>
      </div>
    `;
  }

  private async handleSaveConfig(): Promise<void> {
    this.settingsError = null;
    this.settingsSuccess = null;
    this.settingsConflict = null;
    this.profileDefaultErrors = { byProfile: {}, general: [] };
    this.profileDefaultWarnings = { byProfile: {}, general: [] };
    this.brokerDefaultErrors = { byBroker: {}, general: [] };
    this.brokerDefaultWarnings = { byBroker: {}, general: [] };

    this.countLimitWarnings = [];
    if (Object.keys(this.countLimitErrors).length > 0) {
      this.settingsError =
        'Fix the default count limits: each must be a whole number greater than 0, Unlimited, or empty.';
      return;
    }

    const profileDefaultsDirty = this.profileDefaultsDirty;
    if (
      profileDefaultsDirty &&
      this.profileDefaultRows.some((row) => rowProblem(row, this.profileDefaultRows))
    ) {
      this.settingsError = 'Complete or remove the incomplete per-profile default rows.';
      return;
    }

    const brokerDefaultsDirty = this.brokerDefaultsDirty;
    if (brokerDefaultsDirty) {
      if (this.brokerDefaultRows.some((row) => brokerRowProblem(row, this.brokerDefaultRows))) {
        this.settingsError = 'Complete or remove the incomplete per-broker default rows.';
        return;
      }
      const collectionErr = brokerCollectionProblem(this.brokerDefaultRows);
      if (collectionErr) {
        this.settingsError = collectionErr;
        return;
      }
    }

    // Preserve contract: when hub.project_template_overrides is off, never send
    // templateOverrides so stored entries stay intact and the Hub's 412
    // experiment_disabled write check is never triggered.
    const templateOverridesDirty = projectTemplateOverridesEnabled() && this.templateOverridesDirty;
    if (templateOverridesDirty) {
      if (
        this.templateOverrideRows.some((row) =>
          templateOverrideRowProblem(row, this.templateOverrideRows)
        )
      ) {
        this.settingsError = 'Fix or remove the invalid template override rows before saving.';
        return;
      }
      const collectionErr = templateOverrideCollectionProblem(this.templateOverrideRows);
      if (collectionErr) {
        this.settingsError = collectionErr;
        return;
      }
    }

    this.settingsSaving = true;

    try {
      // Build default resources if any field is set
      let defaultResources: ProjectResourceSpec | undefined;
      if (
        this.configDefaultResCpuReq ||
        this.configDefaultResMemReq ||
        this.configDefaultResCpuLim ||
        this.configDefaultResMemLim ||
        this.configDefaultResDisk
      ) {
        defaultResources = {};
        if (this.configDefaultResCpuReq || this.configDefaultResMemReq) {
          defaultResources.requests = {
            cpu: this.configDefaultResCpuReq || undefined,
            memory: this.configDefaultResMemReq || undefined,
          };
        }
        if (this.configDefaultResCpuLim || this.configDefaultResMemLim) {
          defaultResources.limits = {
            cpu: this.configDefaultResCpuLim || undefined,
            memory: this.configDefaultResMemLim || undefined,
          };
        }
        if (this.configDefaultResDisk) {
          defaultResources.disk = this.configDefaultResDisk;
        }
      }

      const defaultModel =
        this.defaultModelSelection === 'other'
          ? this.defaultCustomModelId
          : this.defaultModelSelection;

      // The PUT keeps any field the body leaves out, so every field this
      // page manages is sent: "" / {} clears it, and null resets a
      // tri-state field (telemetry, auto-expose, thinking level) to inherit.
      // The count limits are sent only when changed: null for inherit, 0
      // for Unlimited, n for a limit (ptone/scion#3925).
      // activeProfile, which this page does not manage, is left out so a
      // save keeps it. The per-profile service account map is replaced as a
      // whole when present, so it is sent only when its rows changed ({}
      // clears it); otherwise it is left out and kept as stored.
      const body: ProjectSettings = {
        defaultTemplate: this.configDefaultTemplate || '',
        defaultHarnessConfig: this.configDefaultHarnessConfig || '',
        defaultHarnessAuth: this.configDefaultHarnessAuth || '',
        defaultModel: defaultModel || '',
        autoExposePortsEnabled: this.configAutoExposePortsEnabled,
        defaultMaxDuration: this.configDefaultMaxDuration || '',
        defaultResources: defaultResources ?? {},
        defaultThinkingLevel: this.defaultThinkingLevel,
        defaultGCPIdentityMode: this.configDefaultGCPIdentityMode || '',
        defaultGCPIdentityServiceAccountID:
          this.configDefaultGCPIdentityMode === 'assign'
            ? this.configDefaultGCPIdentitySAID || ''
            : '',
        maxAgentRole: this.configMaxAgentRole || '',
        defaultAgentRole: this.configDefaultAgentRole || '',
      };
      if (!this.isTelemetryLockedByHub()) {
        body.telemetryEnabled = this.configTelemetryEnabled;
      }
      if (trajectoryCaptureEnabled() && !this.isTrajectoryCaptureLockedByHub()) {
        body.trajectoryCapture = this.configTrajectoryCapture || '';
      }
      if (tokenBudgetsEnabled()) {
        body.usageUnmeasuredPolicy = this.configUsageUnmeasuredPolicy || '';
      }
      if (this.configDefaultMaxTurns !== this.loadedDefaultMaxTurns) {
        body.defaultMaxTurns = this.configDefaultMaxTurns;
      }
      if (this.configDefaultMaxModelCalls !== this.loadedDefaultMaxModelCalls) {
        body.defaultMaxModelCalls = this.configDefaultMaxModelCalls;
      }
      if (profileDefaultsDirty) {
        body.defaultGCPIdentityServiceAccountIDByProfile = mapFromRows(this.profileDefaultRows);
      }
      if (brokerDefaultsDirty) {
        body.defaultGCPIdentityServiceAccountIDByBroker = brokerMapFromRows(this.brokerDefaultRows);
      }
      if (templateOverridesDirty) {
        body.templateOverrides = templateOverrideMapFromRows(this.templateOverrideRows);
      }
      if (this.settingsRevision !== null) {
        body.expected_revision = this.settingsRevision;
      }

      const response = await apiFetch(`/api/v1/projects/${this.projectId}/settings`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });

      if (!response.ok) {
        const saveErr = await readSettingsSaveError(response.clone());
        if (saveErr.kind === 'conflict') {
          this.settingsConflict = {
            message:
              saveErr.message || 'Project settings changed concurrently; reload and save again.',
            conflicted: saveErr.conflicted,
          };
          return;
        }
        if (profileDefaultsDirty || brokerDefaultsDirty) {
          try {
            const errBody: unknown = await response.clone().json();
            if (profileDefaultsDirty) {
              this.profileDefaultErrors = profileErrorsFromBody(errBody);
            }
            if (brokerDefaultsDirty) {
              this.brokerDefaultErrors = brokerErrorsFromBody(
                errBody,
                this.knownFlatProjectBrokers
              );
            }
          } catch {
            // Not JSON: the page-level message below still reports it.
          }
        }
        throw new Error(await extractApiError(response, `Failed to save: HTTP ${response.status}`));
      }

      const saved = (await response.json()) as ProjectSettings & {
        revision?: unknown;
        warnings?: unknown;
      };
      const { warnings, revision, ...savedSettings } = saved;
      if (typeof revision === 'number') {
        this.settingsRevision = revision;
      }
      this.settings = savedSettings;
      this.loadProfileDefaultRows(savedSettings.defaultGCPIdentityServiceAccountIDByProfile);
      this.loadBrokerDefaultRows(savedSettings.defaultGCPIdentityServiceAccountIDByBroker);
      this.loadTemplateOverrideRows(savedSettings.templateOverrides);
      // The saved values are the new baseline, so the next save compares
      // against them and sends only what changes after this one.
      this.configDefaultMaxTurns = countLimitOrNull(savedSettings.defaultMaxTurns);
      this.configDefaultMaxModelCalls = countLimitOrNull(savedSettings.defaultMaxModelCalls);
      this.loadedDefaultMaxTurns = this.configDefaultMaxTurns;
      this.loadedDefaultMaxModelCalls = this.configDefaultMaxModelCalls;
      const allWarnings: unknown[] = Array.isArray(warnings) ? warnings : [];
      this.countLimitWarnings = allWarnings.filter(isCountLimitWarningValue);
      const otherWarnings = allWarnings.filter(
        (w): w is string => typeof w === 'string' && !isCountLimitWarning(w)
      );
      const brokerWarnings = otherWarnings.filter(isBrokerDefaultMessage);
      const profileAndGeneralWarnings = otherWarnings.filter((w) => !isBrokerDefaultMessage(w));
      this.brokerDefaultWarnings = splitBrokerWarnings(
        brokerWarnings,
        this.knownFlatProjectBrokers
      );
      this.profileDefaultWarnings = splitProfileWarnings(profileAndGeneralWarnings);
      const warningCount =
        Object.values(this.brokerDefaultWarnings.byBroker).flat().length +
        this.brokerDefaultWarnings.general.length +
        Object.values(this.profileDefaultWarnings.byProfile).flat().length +
        this.profileDefaultWarnings.general.length +
        this.countLimitWarnings.length;
      this.settingsSuccess =
        warningCount > 0
          ? 'Configuration saved, with warnings (see above).'
          : 'Configuration saved.';
    } catch (err) {
      console.error('Failed to save project settings:', err);
      this.settingsError = err instanceof Error ? err.message : 'Failed to save settings';
    } finally {
      this.settingsSaving = false;
    }
  }

  private async handleDeleteProject(event?: MouseEvent): Promise<void> {
    const projectName = this.project?.name || this.projectId;

    if (
      !event?.altKey &&
      !(await showConfirm(
        `Are you sure you want to delete "${projectName}"?\n\nThe Hub refuses to delete a project that still has agents; delete its agents first.\n\nThis action cannot be undone.`
      ))
    ) {
      return;
    }

    this.deleteLoading = true;

    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}`, {
        method: 'DELETE',
      });

      if (!response.ok && response.status !== 204) {
        throw new Error(
          await extractApiError(response, `Failed to delete project: HTTP ${response.status}`)
        );
      }

      if (response.status === 200) {
        const body = (await response.json().catch(() => null)) as {
          storageKept?: Array<{ code?: string; message?: string }>;
        } | null;
        const keptMessages = (body?.storageKept ?? [])
          .map((item) => item.message?.trim() ?? '')
          .filter((msg) => msg.length > 0);
        if (keptMessages.length > 0) {
          showToast(`Project "${projectName}" deleted. ${keptMessages.join(' ')}`, 'warning');
        }
      }

      // Navigate back to projects list
      navigateTo('/projects');
    } catch (err) {
      console.error('Failed to delete project:', err);
      showToast(err instanceof Error ? err.message : 'Failed to delete project');
    } finally {
      this.deleteLoading = false;
    }
  }

  private projectNamed(allowPending: boolean): Named | null {
    const id = this.projectId.trim();
    if (!id) return null;
    if (this.project) {
      return {
        id,
        label: projectDisplayName(this.project, id),
      };
    }
    const cached = projectLabelNow(id);
    return allowPending ? cached : { id: cached.id, label: cached.label };
  }

  private ancestorCrumbs(allowPending: boolean) {
    const project = this.projectNamed(allowPending);
    return project ? projectTrail(project) : [projectsRoot()];
  }

  override render() {
    if (this.loading) {
      return this.renderLoading();
    }

    if (this.error || !this.project) {
      return this.renderError();
    }

    const projectLabel = projectDisplayName(this.project);
    const backLabel = projectLabel || 'Project';
    const crumbs = [...this.ancestorCrumbs(false), current('Settings', false)];

    return html`
      <scion-breadcrumb .crumbs=${crumbs}></scion-breadcrumb>

      <div class="header">
        <sl-icon name="gear"></sl-icon>
        <h1>${backLabel} Settings</h1>
      </div>

      ${this.renderConfigSection()} ${this.renderMembersSection()} ${this.renderResourcesSection()}
      ${this.renderMessagingPolicySection()}
      ${accessConstraintsEnabled()
        ? html`
            <scion-boundary-summary-notice
              label="Access constraints affecting this project"
              .groups=${this.boundaryGroups}
              ?loading=${this.boundaryLoading}
              error=${this.boundaryError}
              filterUrl="/admin/access-boundaries?scopeType=project&scopeId=${encodeURIComponent(
                this.projectId
              )}"
            ></scion-boundary-summary-notice>
          `
        : nothing}
      ${this.pageData?.user
        ? html`
            <scion-subscription-manager
              .projectId=${this.project.id}
              compact
            ></scion-subscription-manager>
          `
        : ''}
      ${this.renderSchedulesSection()}
      ${can(this.project._capabilities, 'delete') ||
      leaveVisibility(this.project._capabilities).kind !== 'hidden'
        ? html`
            <div class="section danger-section">
              <h2>Danger Zone</h2>
              <p>Irreversible actions that affect this project and its resources.</p>
              ${this.renderLeaveRow()}
              ${can(this.project._capabilities, 'delete') ? this.renderDeleteRow() : nothing}
            </div>
          `
        : html`
            <div class="section">
              <h2>Permissions</h2>
              <p>You don't have permission to modify this project.</p>
            </div>
          `}

      <div class="done-footer">
        <sl-button variant="default" href="/projects/${encodeURIComponent(this.projectId)}">
          <sl-icon slot="prefix" name="arrow-left"></sl-icon>
          Back to ${backLabel}
        </sl-button>
      </div>
    `;
  }

  private renderConfigSection() {
    const canEdit = canAny(this.project!._capabilities, 'update', 'manage');

    if (this.settingsLoading) {
      return html`
        <div class="section">
          <h2>Configuration</h2>
          <p>Project configuration and agent defaults.</p>
          <div style="text-align: center; padding: 1rem;"><sl-spinner></sl-spinner></div>
        </div>
      `;
    }

    return html`
      <div class="section">
        <h2>Configuration</h2>
        <p>Project configuration and agent defaults.</p>

        <sl-tab-group
          @sl-tab-show=${(e: CustomEvent) => {
            this.activeConfigTab = (e.detail as { name: string }).name;
          }}
        >
          <sl-tab slot="nav" panel="general" ?active=${this.activeConfigTab === 'general'}
            >General</sl-tab
          >
          <sl-tab
            slot="nav"
            panel="auth-security"
            ?active=${this.activeConfigTab === 'auth-security'}
            >Auth &amp; Security</sl-tab
          >
          <sl-tab slot="nav" panel="limits" ?active=${this.activeConfigTab === 'limits'}
            >Limits</sl-tab
          >
          <sl-tab slot="nav" panel="resources" ?active=${this.activeConfigTab === 'resources'}
            >Agent Resources</sl-tab
          >
          <sl-tab slot="nav" panel="brokers" ?active=${this.activeConfigTab === 'brokers'}
            >Runtime Brokers</sl-tab
          >

          <sl-tab-panel name="general">
            <div class="config-form">
              ${this.renderProjectNameField()} ${this.renderGitRemoteField()}
              ${this.renderRemoteNextStepsBanner()} ${this.renderDefaultBranchField()}
              <div
                class="config-field ${this.isHubDefault('scion.io/default-template')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Default Template ${this.renderHubIndicator('scion.io/default-template')}</label
                >
                <sl-select
                  placeholder=${this.hubSelectLabel(
                    'scion.io/default-template',
                    'None (use server default)'
                  )}
                  clearable
                  value=${this.configDefaultTemplate}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    this.configDefaultTemplate = (e.target as HTMLSelectElement).value;
                  }}
                >
                  ${this.dropdownTemplates.map(
                    (t) => html` <sl-option value=${t.name}>${t.displayName || t.name}</sl-option> `
                  )}
                </sl-select>
                ${this.dropdownTemplatesLoadFailed
                  ? html`<span class="field-help field-help-error"
                      >Could not load
                      templates.${this.configDefaultTemplate
                        ? ` The saved default (${this.configDefaultTemplate}) is kept.`
                        : ''}
                      Reload the page to try again.</span
                    >`
                  : html`<span class="field-help"
                      >Template used when creating agents without specifying one.</span
                    >`}
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-harness-config')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Default Harness Config
                  ${this.renderHubIndicator('scion.io/default-harness-config')}</label
                >
                <sl-select
                  placeholder=${this.hubSelectLabel(
                    'scion.io/default-harness-config',
                    'None (use server default)'
                  )}
                  clearable
                  value=${this.configDefaultHarnessConfig}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    this.configDefaultHarnessConfig = (e.target as HTMLSelectElement).value;
                  }}
                >
                  ${this.harnessConfigs.length > 0
                    ? this.harnessConfigs.map(
                        (hc) => html`
                          <sl-option value=${hc.name}>
                            ${hc.displayName || hc.name}
                            ${hc.harness ? html` <small>(${hc.harness})</small>` : ''}
                          </sl-option>
                        `
                      )
                    : // Fallback: all known/installable harnesses (incl. opt-in), not the default-install set.
                      KNOWN_HARNESS_NAMES.map(
                        (name) => html`
                          <sl-option value=${name}>${harnessDisplayName(name)}</sl-option>
                        `
                      )}
                </sl-select>
                <span class="field-help"
                  >Harness configuration used by default for new agents.</span
                >
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-model')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label>Default Model ${this.renderHubIndicator('scion.io/default-model')}</label>
                <sl-select
                  placeholder="use harness default"
                  clearable
                  value=${this.defaultModelSelection}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    const val = (e.target as HTMLSelectElement).value as
                      | ''
                      | 'small'
                      | 'medium'
                      | 'large'
                      | 'extra-large'
                      | 'other';
                    this.defaultModelSelection = val;
                    if (val !== 'other') this.defaultCustomModelId = '';
                  }}
                >
                  <sl-option value="small">Small</sl-option>
                  <sl-option value="medium">Medium</sl-option>
                  <sl-option value="large">Large</sl-option>
                  <sl-option value="extra-large">Extra Large</sl-option>
                  <sl-option value="other">Other (specify)</sl-option>
                </sl-select>
                <span class="field-help">Default model alias or ID used for new agents.</span>
              </div>

              ${this.defaultModelSelection === 'other'
                ? html`
                    <div class="config-field">
                      <label>Model ID</label>
                      <sl-input
                        placeholder="e.g. claude-opus-4-8"
                        .value=${this.defaultCustomModelId}
                        ?disabled=${!canEdit}
                        @sl-input=${(e: Event) => {
                          this.defaultCustomModelId = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>
                    </div>
                  `
                : ''}

              <div
                class="config-field ${this.isHubDefault('scion.io/default-thinking-level')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Default Thinking Level
                  ${this.renderHubIndicator('scion.io/default-thinking-level')}${this
                    .defaultThinkingLevel !== null
                    ? html` <span style="font-weight:normal;color:var(--sl-color-neutral-500)"
                        >(${this.defaultThinkingLevel})</span
                      >`
                    : ''}</label
                >
                <div style="display:flex;align-items:center;gap:0.75rem">
                  <sl-range
                    min="1"
                    max="100"
                    step="1"
                    .value=${this.defaultThinkingLevel ?? 50}
                    ?disabled=${this.defaultThinkingLevel === null || !canEdit}
                    style="flex:1"
                    @sl-input=${(e: Event) => {
                      this.defaultThinkingLevel = (
                        e.target as HTMLInputElement & { value: number }
                      ).value;
                    }}
                  ></sl-range>
                  <sl-checkbox
                    ?checked=${this.defaultThinkingLevel !== null}
                    ?disabled=${!canEdit}
                    @sl-change=${(e: Event) => {
                      this.defaultThinkingLevel = (
                        e.target as HTMLInputElement & { checked: boolean }
                      ).checked
                        ? 50
                        : null;
                    }}
                    >Set</sl-checkbox
                  >
                </div>
                <span
                  class="field-help"
                  style="display:flex;justify-content:space-between;margin-top:0.25rem"
                >
                  <span>0 = minimal reasoning</span>
                  <span>${this.defaultThinkingLevel === null ? 'Using harness default' : ''}</span>
                  <span>100 = maximum reasoning</span>
                </span>
              </div>

              ${this.renderTemplateOverrides(canEdit)}

              <div
                class="config-field ${this.isHubDefault('scion.io/telemetry-enabled')
                  ? 'hub-inherited'
                  : ''}"
                data-testid="project-telemetry-field"
              >
                <label>Telemetry ${this.renderHubIndicator('scion.io/telemetry-enabled')}</label>
                <sl-select
                  data-testid="project-telemetry-select"
                  value=${this.isTelemetryLockedByHub()
                    ? 'enabled'
                    : this.configTelemetryEnabled === true
                      ? 'enabled'
                      : this.configTelemetryEnabled === false
                        ? 'disabled'
                        : 'inherit'}
                  help-text=${this.isTelemetryLockedByHub()
                    ? this.isTelemetryShadowedDisabled()
                      ? 'Required by hub operator. Project setting (Disabled) is overridden.'
                      : 'Required by hub operator'
                    : nothing}
                  ?disabled=${!canEdit || this.isTelemetryLockedByHub()}
                  @sl-change=${(e: Event) => {
                    if (this.isTelemetryLockedByHub()) return;
                    const val = (e.target as HTMLSelectElement).value;
                    this.configTelemetryEnabled =
                      val === 'enabled' ? true : val === 'disabled' ? false : null;
                  }}
                >
                  <sl-option value="inherit"
                    >Use hub default
                    (${this.hubTelemetryDefault === null
                      ? '…'
                      : this.hubTelemetryDefault
                        ? 'enabled'
                        : 'disabled'})</sl-option
                  >
                  <sl-option value="enabled">Enabled</sl-option>
                  <sl-option value="disabled">Disabled</sl-option>
                </sl-select>
                ${this.isTelemetryLockedByHub()
                  ? nothing
                  : html`<span class="field-help"
                      >Controls telemetry for agents in this project. "Use hub default" inherits the
                      server-level setting.</span
                    >`}
              </div>

              ${trajectoryCaptureEnabled()
                ? html`<div class="config-field" data-testid="project-trajectory-capture-field">
                    <label>Trajectory Capture</label>
                    <sl-select
                      data-testid="project-trajectory-capture-select"
                      value=${this.isTrajectoryCaptureLockedByHub()
                        ? 'full'
                        : this.configTrajectoryCapture || 'full'}
                      help-text=${this.isTrajectoryCaptureLockedByHub()
                        ? this.isTrajectoryCaptureShadowedOptOut()
                          ? 'Enforced by Hub policy. Stored project opt-out is overridden.'
                          : 'Enforced by Hub policy'
                        : nothing}
                      ?disabled=${!canEdit || this.isTrajectoryCaptureLockedByHub()}
                      @sl-change=${(e: Event) => {
                        if (this.isTrajectoryCaptureLockedByHub()) return;
                        this.configTrajectoryCapture = (e.target as HTMLSelectElement).value;
                      }}
                    >
                      <sl-option value="full">Full (default)</sl-option>
                      <sl-option value="metadata_only">Metadata only</sl-option>
                      <sl-option value="off">Off</sl-option>
                    </sl-select>
                    ${this.isTrajectoryCaptureLockedByHub()
                      ? nothing
                      : html`<span class="field-help"
                          >Controls raw harness trajectory capture for agents in this project.
                          Defaults to Full.</span
                        >`}
                  </div>`
                : nothing}

              <div
                class="config-field ${this.isHubDefault('scion.io/auto-expose-ports-enabled')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Auto-Expose Ports
                  ${this.renderHubIndicator('scion.io/auto-expose-ports-enabled')}</label
                >
                <sl-select
                  value=${this.configAutoExposePortsEnabled === true
                    ? 'enabled'
                    : this.configAutoExposePortsEnabled === false
                      ? 'disabled'
                      : 'inherit'}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    const val = (e.target as HTMLSelectElement).value;
                    this.configAutoExposePortsEnabled =
                      val === 'enabled' ? true : val === 'disabled' ? false : null;
                  }}
                >
                  <sl-option value="inherit"
                    >Use hub default
                    (${this.hubAutoExposePortsDefault === null
                      ? '…'
                      : this.hubAutoExposePortsDefault
                        ? 'enabled'
                        : 'disabled'})</sl-option
                  >
                  <sl-option value="enabled">Enabled</sl-option>
                  <sl-option value="disabled">Disabled</sl-option>
                </sl-select>
                <span class="field-help"
                  >Automatically detect and expose listening TCP ports in agent containers. "Use hub
                  default" inherits the server-level setting.</span
                >
              </div>
            </div>
          </sl-tab-panel>

          <sl-tab-panel name="auth-security">
            <div class="config-form">
              <div
                class="config-field ${this.isHubDefault('scion.io/default-harness-auth')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Default Harness Auth
                  ${this.renderHubIndicator('scion.io/default-harness-auth')}</label
                >
                <sl-select
                  placeholder=${this.hubSelectLabel(
                    'scion.io/default-harness-auth',
                    'None (use server default)'
                  )}
                  clearable
                  value=${this.configDefaultHarnessAuth}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    this.configDefaultHarnessAuth = (e.target as HTMLSelectElement).value;
                  }}
                >
                  <sl-option value="api-key">Provider API Key</sl-option>
                  <sl-option value="oauth-token">OAuth Token</sl-option>
                  <sl-option value="auth-file">Harness credential file</sl-option>
                  <sl-option value="vertex-ai">Vertex Model Garden</sl-option>
                  <sl-option value="none">No Authentication</sl-option>
                </sl-select>
                <span class="field-help"
                  >Default authentication type for new agents in this project.</span
                >
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-agent-role')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Default Agent Role
                  ${this.renderHubIndicator('scion.io/default-agent-role')}</label
                >
                <sl-select
                  placeholder=${this.hubSelectLabel(
                    'scion.io/default-agent-role',
                    'Full (default)'
                  )}
                  clearable
                  value=${this.configDefaultAgentRole}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    this.configDefaultAgentRole = (e.target as HTMLSelectElement).value;
                  }}
                >
                  <sl-option value="none">None — No hub access</sl-option>
                  <sl-option value="readonly">Read-only — Read-only access</sl-option>
                  <sl-option value="baseline">Baseline — Standard access</sl-option>
                  <sl-option value="full">Full — Full access</sl-option>
                </sl-select>
                <span class="field-help"
                  >Role assigned to new agents when not explicitly specified.</span
                >
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/max-agent-role')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Maximum Agent Role ${this.renderHubIndicator('scion.io/max-agent-role')}</label
                >
                <sl-select
                  placeholder=${this.hubSelectLabel('scion.io/max-agent-role', 'Full (default)')}
                  clearable
                  value=${this.configMaxAgentRole}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    this.configMaxAgentRole = (e.target as HTMLSelectElement).value;
                  }}
                >
                  <sl-option value="none">None — No hub access</sl-option>
                  <sl-option value="readonly">Read-only — Read-only access</sl-option>
                  <sl-option value="baseline">Baseline — Standard access</sl-option>
                  <sl-option value="full">Full — Full access (admin only)</sl-option>
                </sl-select>
                <span class="field-help"
                  >Caps the maximum role agents in this project can receive.</span
                >
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-gcp-identity-mode')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Default Service Account
                  ${this.renderHubIndicator('scion.io/default-gcp-identity-mode')}</label
                >
                <sl-select
                  value=${this.configDefaultGCPIdentityMode || 'inherit'}
                  ?disabled=${!canEdit}
                  @sl-change=${(e: Event) => {
                    const val = (e.target as HTMLSelectElement).value;
                    this.configDefaultGCPIdentityMode = val === 'inherit' ? '' : val;
                    if (val !== 'assign') {
                      this.configDefaultGCPIdentitySAID = '';
                    }
                  }}
                >
                  <sl-option value="inherit"
                    >${this.hubSelectLabel(
                      'scion.io/default-gcp-identity-mode',
                      this.projectIsKubernetesOnly
                        ? 'None (default to passthrough)'
                        : 'None (default to block)'
                    )}</sl-option
                  >
                  <sl-option value="block">Block</sl-option>
                  <sl-option value="passthrough">Passthrough</sl-option>
                  <sl-option value="assign">Assign Service Account</sl-option>
                  ${this.renderKubernetesBlockHint()}
                </sl-select>
                <span class="field-help">${this.gcpIdentityFieldHelp}</span>
                ${this.renderInheritedGCPIdentityHint()}
              </div>

              ${this.configDefaultGCPIdentityMode === 'assign'
                ? html`
                    <div class="config-field">
                      <label>Service Account</label>
                      <div style="display: flex; align-items: center; gap: 0.25rem;">
                        ${this.configDefaultGCPIdentitySAID
                          ? html`
                              <sl-tooltip
                                content=${this.copiedDefaultSAEmail ? 'Copied!' : 'Copy email'}
                              >
                                <sl-icon-button
                                  name=${this.copiedDefaultSAEmail
                                    ? 'clipboard-check'
                                    : 'clipboard'}
                                  label="Copy service account email"
                                  style="font-size: 1rem;"
                                  @click=${() => {
                                    const sa = this.gcpServiceAccounts.find(
                                      (s) => s.id === this.configDefaultGCPIdentitySAID
                                    );
                                    if (!sa) return;
                                    void copyToClipboard(sa.email).then((ok) => {
                                      if (!ok) {
                                        showCopyFailedToast();
                                        return;
                                      }
                                      this.copiedDefaultSAEmail = true;
                                      setTimeout(() => {
                                        this.copiedDefaultSAEmail = false;
                                      }, 1500);
                                    });
                                  }}
                                ></sl-icon-button>
                              </sl-tooltip>
                            `
                          : ''}
                        <sl-select
                          style="flex: 1;"
                          placeholder="Select a verified service account"
                          clearable
                          value=${this.configDefaultGCPIdentitySAID}
                          ?disabled=${!canEdit}
                          @sl-change=${(e: Event) => {
                            this.configDefaultGCPIdentitySAID = (
                              e.target as HTMLSelectElement
                            ).value;
                            this.copiedDefaultSAEmail = false;
                          }}
                        >
                          ${this.gcpServiceAccounts.length > 0
                            ? this.gcpServiceAccounts.map(
                                (sa) => html`
                                  <sl-option value=${sa.id}>
                                    ${sa.displayName || sa.email}
                                    <small>(${sa.email})</small>${sa.scope === 'hub'
                                      ? ' (Hub)'
                                      : ''}
                                  </sl-option>
                                `
                              )
                            : html`<sl-option value="" disabled
                                >No verified service accounts available</sl-option
                              >`}
                        </sl-select>
                      </div>
                      <span class="field-help"
                        >The GCP service account to assign to new agents by default. Only verified
                        accounts are shown. This default applies to any runtime profile that has no
                        default of its own, so no mapping state is shown here; the agent create and
                        configure pickers show it for the agent's Kubernetes profile.</span
                      >
                    </div>
                  `
                : ''}
              ${this.renderBrokerDefaults(canEdit)} ${this.renderProfileDefaults(canEdit)}
            </div>
          </sl-tab-panel>

          <sl-tab-panel name="limits">
            <div class="config-form">
              <span class="field-help" style="display: block; margin-bottom: 0.25rem;"
                >Applied to new agents unless overridden by template or agent config. Turn and
                model-call limits are cooperative budget guardrails, not a security boundary.</span
              >

              ${this.renderCountLimitField(
                'Default Max Turns',
                'scion.io/default-max-turns',
                this.configDefaultMaxTurns,
                (v) => (this.configDefaultMaxTurns = v),
                'Maximum conversation turns per agent.',
                canEdit
              )}
              ${this.renderCountLimitField(
                'Default Max Model Calls',
                'scion.io/default-max-model-calls',
                this.configDefaultMaxModelCalls,
                (v) => (this.configDefaultMaxModelCalls = v),
                'Maximum LLM API calls per agent.',
                canEdit
              )}
              ${this.countLimitWarnings.map(
                (w) =>
                  html`<div
                    class="field-help count-limit-warning"
                    style="color: var(--sl-color-warning-700);"
                  >
                    ${w}
                  </div>`
              )}

              <div
                class="config-field ${this.isHubDefault('scion.io/default-max-duration')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Default Max Duration
                  ${this.renderHubIndicator('scion.io/default-max-duration')}</label
                >
                <sl-input
                  type="text"
                  placeholder=${this.hubHint('scion.io/default-max-duration') || 'e.g. 2h, 30m'}
                  .value=${this.configDefaultMaxDuration}
                  ?disabled=${!canEdit}
                  @sl-input=${(e: Event) => {
                    this.configDefaultMaxDuration = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
                <span class="field-help"
                  >Maximum execution time (Go duration
                  format).${this.hubCeiling('scion.io/default-max-duration')
                    ? ` Hub ceiling: ${this.hubCeiling('scion.io/default-max-duration')}.`
                    : ''}</span
                >
              </div>

              ${this.tokenBudgetsFlagEnabled
                ? html`
                    <div class="config-field" data-testid="project-unmeasured-policy-field">
                      <label>Unmeasured Harness Policy</label>
                      <sl-select
                        data-testid="project-unmeasured-policy-select"
                        value=${this.configUsageUnmeasuredPolicy || 'allow'}
                        ?disabled=${!canEdit}
                        @sl-change=${(e: Event) => {
                          this.configUsageUnmeasuredPolicy = (e.target as HTMLSelectElement).value;
                        }}
                      >
                        <sl-option value="allow">Allow (default)</sl-option>
                        <sl-option value="deny">Deny</sl-option>
                      </sl-select>
                      <span class="field-help"
                        >Controls whether agents using an unmeasured harness (or windows with
                        unpriced metered events on USD cost budgets) may launch when an active
                        blocking budget cap applies. <strong>Allow</strong> proceeds with a coverage
                        warning; <strong>Deny</strong> refuses launches until measured or priced
                        (notify-only shadow caps and shell execution containers are
                        unaffected).</span
                      >
                    </div>

                    <div
                      style="margin-top: 1.25rem;"
                      data-testid="project-settings-token-budgets-section"
                    >
                      <scion-token-budgets-panel
                        heading="Project Budgets"
                        emptyMessage="No project budgets configured."
                        .budgets=${this.projectBudgets}
                        .unmeasuredPolicy=${this.settings?.usageUnmeasuredPolicy || 'allow'}
                        ?loading=${this.projectBudgetsLoading}
                        .error=${this.projectBudgetsError}
                        ?canOverride=${canEdit}
                        overrideEndpointBase="/api/v1/projects/${encodeURIComponent(
                          this.projectId
                        )}/usage/budgets"
                        @budgets-refresh=${() => this.loadProjectBudgets()}
                      ></scion-token-budgets-panel>
                    </div>
                  `
                : nothing}
            </div>
          </sl-tab-panel>

          <sl-tab-panel name="resources">
            <div class="config-form">
              <span class="field-help" style="display: block; margin-bottom: 0.25rem;"
                >Default resource requests and limits for new agents.</span
              >

              <div
                class="config-field ${this.isHubDefault('scion.io/default-resources-cpu-request')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >CPU Request
                  ${this.renderHubIndicator('scion.io/default-resources-cpu-request')}</label
                >
                <sl-input
                  type="text"
                  placeholder=${this.hubHint('scion.io/default-resources-cpu-request') ||
                  'e.g. 500m, 1'}
                  .value=${this.configDefaultResCpuReq}
                  ?disabled=${!canEdit}
                  @sl-input=${(e: Event) => {
                    this.configDefaultResCpuReq = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-resources-memory-request')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Memory Request
                  ${this.renderHubIndicator('scion.io/default-resources-memory-request')}</label
                >
                <sl-input
                  type="text"
                  placeholder=${this.hubHint('scion.io/default-resources-memory-request') ||
                  'e.g. 512Mi, 1Gi'}
                  .value=${this.configDefaultResMemReq}
                  ?disabled=${!canEdit}
                  @sl-input=${(e: Event) => {
                    this.configDefaultResMemReq = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-resources-cpu-limit')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >CPU Limit
                  ${this.renderHubIndicator('scion.io/default-resources-cpu-limit')}</label
                >
                <sl-input
                  type="text"
                  placeholder=${this.hubHint('scion.io/default-resources-cpu-limit') || 'e.g. 1, 2'}
                  .value=${this.configDefaultResCpuLim}
                  ?disabled=${!canEdit}
                  @sl-input=${(e: Event) => {
                    this.configDefaultResCpuLim = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-resources-memory-limit')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label
                  >Memory Limit
                  ${this.renderHubIndicator('scion.io/default-resources-memory-limit')}</label
                >
                <sl-input
                  type="text"
                  placeholder=${this.hubHint('scion.io/default-resources-memory-limit') ||
                  'e.g. 1Gi, 2Gi'}
                  .value=${this.configDefaultResMemLim}
                  ?disabled=${!canEdit}
                  @sl-input=${(e: Event) => {
                    this.configDefaultResMemLim = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
              </div>

              <div
                class="config-field ${this.isHubDefault('scion.io/default-resources-disk')
                  ? 'hub-inherited'
                  : ''}"
              >
                <label>Disk ${this.renderHubIndicator('scion.io/default-resources-disk')}</label>
                <sl-input
                  type="text"
                  placeholder=${this.hubHint('scion.io/default-resources-disk') || 'e.g. 10Gi'}
                  .value=${this.configDefaultResDisk}
                  ?disabled=${!canEdit}
                  @sl-input=${(e: Event) => {
                    this.configDefaultResDisk = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
              </div>
            </div>
          </sl-tab-panel>

          <sl-tab-panel name="brokers"> ${this.renderBrokersContent()} </sl-tab-panel>
        </sl-tab-group>

        ${canEdit && this.activeConfigTab !== 'brokers'
          ? html`
              ${this.renderSettingsConflictBanner()}
              <div class="config-actions">
                ${this.renderSettingsError()}
                ${this.settingsSuccess
                  ? html`<span class="config-status success">${this.settingsSuccess}</span>`
                  : ''}
                <sl-button
                  variant="primary"
                  size="small"
                  ?loading=${this.settingsSaving}
                  ?disabled=${this.settingsSaving}
                  @click=${() => this.handleSaveConfig()}
                >
                  Save Configuration
                </sl-button>
              </div>
            `
          : ''}
      </div>
    `;
  }

  private renderResourcesSection() {
    const canEdit = canAny(this.project!._capabilities, 'update', 'manage');
    if (!canEdit) return '';

    const effectiveResourcesTab =
      this.activeResourcesTab === 'system-one-instances' ? 'env-vars' : this.activeResourcesTab;

    return html`
      <div class="section" id="project-resources-section">
        <h2>Project Resources</h2>
        <p>Project-scoped resources available to agents.</p>

        <sl-tab-group
          id="project-resources-tabs"
          @sl-tab-show=${(e: CustomEvent) => {
            this.activeResourcesTab = (e.detail as { name: string }).name;
          }}
        >
          <sl-tab slot="nav" panel="env-vars" ?active=${effectiveResourcesTab === 'env-vars'}
            >Environment Variables</sl-tab
          >
          <sl-tab slot="nav" panel="secrets" ?active=${effectiveResourcesTab === 'secrets'}
            >Secrets</sl-tab
          >
          <sl-tab slot="nav" panel="shared-dirs" ?active=${effectiveResourcesTab === 'shared-dirs'}
            >Shared Directories</sl-tab
          >
          <sl-tab slot="nav" panel="templates" ?active=${effectiveResourcesTab === 'templates'}
            >Templates</sl-tab
          >
          <sl-tab
            slot="nav"
            panel="harness-configs"
            ?active=${effectiveResourcesTab === 'harness-configs'}
            >Harness Configs</sl-tab
          >
          <sl-tab
            slot="nav"
            panel="pre-start-hooks"
            ?active=${effectiveResourcesTab === 'pre-start-hooks'}
            >Pre-Start Hooks</sl-tab
          >
          <sl-tab slot="nav" panel="gcp-sa" ?active=${effectiveResourcesTab === 'gcp-sa'}
            >GCP Service Accounts</sl-tab
          >
          <sl-tab slot="nav" panel="skills" ?active=${effectiveResourcesTab === 'skills'}
            >Skills</sl-tab
          >

          <sl-tab-panel name="env-vars">
            <scion-env-var-list
              scope="project"
              scopeId=${this.projectId}
              apiBasePath="/api/v1/projects/${this.projectId}"
            ></scion-env-var-list>
          </sl-tab-panel>

          <sl-tab-panel name="secrets">
            <scion-secret-list
              scope="project"
              scopeId=${this.projectId}
              apiBasePath="/api/v1/projects/${this.projectId}"
            ></scion-secret-list>
          </sl-tab-panel>

          <sl-tab-panel name="shared-dirs">
            <scion-shared-dir-list
              projectId=${this.projectId}
              apiBasePath="/api/v1/projects/${this.projectId}"
            ></scion-shared-dir-list>
          </sl-tab-panel>

          <sl-tab-panel name="templates"> ${this.renderTemplatesContent()} </sl-tab-panel>

          <sl-tab-panel name="harness-configs">
            ${this.renderHarnessConfigsContent()}
          </sl-tab-panel>

          <sl-tab-panel name="pre-start-hooks"> ${this.renderPreStartHooksContent()} </sl-tab-panel>

          <sl-tab-panel name="gcp-sa">
            <scion-gcp-service-account-list
              scope="project"
              scopeId=${this.projectId}
              @sa-list-changed=${this.handleSAListChanged}
            ></scion-gcp-service-account-list>
          </sl-tab-panel>

          <sl-tab-panel name="skills">
            <scion-injected-skills-panel
              scope="project"
              scopeId=${this.projectId}
            ></scion-injected-skills-panel>
          </sl-tab-panel>
        </sl-tab-group>
      </div>
    `;
  }

  private renderTemplatesContent() {
    const canSync = canAny(this.project!._capabilities, 'update', 'manage');
    return html`
      <div class="section-header" style="margin-bottom: 1rem;">
        <div class="section-header-text">
          <p style="margin: 0;">Project-scoped agent templates imported into the Hub.</p>
        </div>
      </div>
      <scion-resource-import
        kind="template"
        scope="project"
        .scopeId=${this.projectId}
        ?canImport=${canSync}
        allowWorkspace
        gitRemote=${this.project?.gitRemote ?? ''}
        @resource-changed=${() => {
          this.refreshTemplatesList();
          void this.loadDropdownTemplates();
        }}
      ></scion-resource-import>
      <scion-resource-list
        id="templates-resource-list"
        kind="template"
        scope="project"
        .scopeId=${this.projectId}
        detailBasePath="/projects/${this.projectId}"
        ?canClone=${canSync}
        ?canDelete=${can(this.project!._capabilities, 'delete') ||
        can(this.project!._capabilities, 'manage')}
        ?cloneFromGlobal=${canSync}
        @resource-changed=${() => {
          this.refreshTemplatesList();
          void this.loadDropdownTemplates();
        }}
      ></scion-resource-list>
    `;
  }

  private renderHarnessConfigsContent() {
    const canSync = canAny(this.project!._capabilities, 'update', 'manage');
    return html`
      <div class="section-header" style="margin-bottom: 1rem;">
        <div class="section-header-text">
          <p style="margin: 0;">
            Project-scoped harness configurations imported into the Hub. Open one to browse and edit
            its files.
          </p>
        </div>
      </div>
      <scion-resource-import
        kind="harness-config"
        scope="project"
        .scopeId=${this.projectId}
        ?canImport=${canSync}
        allowWorkspace
        gitRemote=${this.project?.gitRemote ?? ''}
        @resource-changed=${() => this.refreshHarnessConfigsList()}
      ></scion-resource-import>
      <scion-resource-list
        id="harness-configs-resource-list"
        kind="harness-config"
        scope="project"
        .scopeId=${this.projectId}
        detailBasePath="/projects/${this.projectId}"
        ?canClone=${canSync}
        ?canDelete=${can(this.project!._capabilities, 'delete') ||
        can(this.project!._capabilities, 'manage')}
        ?cloneFromGlobal=${canSync}
        @resource-changed=${() => this.refreshHarnessConfigsList()}
      ></scion-resource-list>
    `;
  }

  private renderPreStartHooksContent() {
    const canEdit = can(this.project!._capabilities, 'manage_pre_start_hooks');
    return html`
      <div class="section-header" style="margin-bottom: 1rem;">
        <div class="section-header-text">
          <p style="margin: 0;">
            Project-scoped pre-start scripts staged before each agent container starts. A project
            hook overrides the hub-wide default.
          </p>
        </div>
      </div>
      <scion-pre-start-hook-list
        apiBasePath="/api/v1/projects/${this.projectId}"
        ?readonly=${!canEdit}
        .inheritedHook=${this.hubHook}
      ></scion-pre-start-hook-list>
    `;
  }

  private renderSchedulesSection() {
    return html`
      <div class="section">
        <h2>Schedules</h2>
        <p>Manage scheduled and recurring events for this project.</p>

        <sl-tab-group
          @sl-tab-show=${(e: CustomEvent) => {
            if (e.target !== e.currentTarget) return;
            this.activeSchedulesTab = (e.detail as { name: string }).name;
          }}
        >
          <sl-tab slot="nav" panel="events" ?active=${this.activeSchedulesTab === 'events'}
            >Events</sl-tab
          >
          <sl-tab slot="nav" panel="recurring" ?active=${this.activeSchedulesTab === 'recurring'}
            >Recurring</sl-tab
          >

          <sl-tab-panel name="events">
            <scion-scheduled-event-list .projectId=${this.project!.id}></scion-scheduled-event-list>
          </sl-tab-panel>

          <sl-tab-panel name="recurring">
            <scion-schedule-list .projectId=${this.project!.id}></scion-schedule-list>
          </sl-tab-panel>
        </sl-tab-group>
      </div>
    `;
  }

  private async loadBrokers(): Promise<void> {
    this.brokersLoading = true;
    this.brokersError = null;
    try {
      const response = await apiFetch(`/api/v1/runtime-brokers?projectId=${this.projectId}`);
      if (!response.ok) {
        throw new Error(await extractApiError(response, 'Failed to load brokers'));
      }
      const data = (await response.json()) as { brokers: RuntimeBrokerWithProvider[] };
      this.brokers = data.brokers || [];

      // Start relative time refresh if we have brokers. The fetch can resolve
      // after the page was disconnected; do not start a timer nobody stops.
      if (this.isConnected && this.brokers.length > 0 && !this.stopBrokerRelativeTimeTick) {
        this.stopBrokerRelativeTimeTick = visibleInterval(() => this.requestUpdate(), 15_000);
      }
    } catch (err) {
      console.error('Failed to load brokers:', err);
      this.brokersError = err instanceof Error ? err.message : 'Failed to load brokers';
    } finally {
      this.brokersLoading = false;
    }
  }

  private renderProjectNameField(): TemplateResult | typeof nothing {
    if (!this.project) return nothing;
    const canUpdate = can(this.project._capabilities, 'update');
    const stored = (this.project.name ?? '').trim();
    const trimmed = this.projectNameInput.trim();
    const clientError = validateProjectNameInput(this.projectNameInput);
    const unchanged = trimmed === stored;
    const derivedSlug = clientError === null ? slugifyProjectName(trimmed) : '';
    const slugWillChange = derivedSlug !== '' && derivedSlug !== this.project.slug;

    return html`
      <div class="config-field project-name-field" data-testid="project-name-field">
        <div class="project-name-row">
          <sl-input
            label="Project Name"
            placeholder="Project name"
            .value=${this.projectNameInput}
            ?disabled=${!canUpdate || this.projectNameSaving}
            @sl-input=${(e: Event): void => {
              this.projectNameInput = (e.target as HTMLInputElement).value;
              this.projectNameError = null;
              this.projectNameSuccess = null;
            }}
            @keydown=${(e: KeyboardEvent): void => {
              if (
                e.key === 'Enter' &&
                canUpdate &&
                !this.projectNameSaving &&
                !unchanged &&
                clientError === null
              ) {
                e.preventDefault();
                void this.handleSaveProjectName();
              }
            }}
          ></sl-input>
          ${canUpdate
            ? html`
                <sl-button
                  variant="primary"
                  size="small"
                  ?loading=${this.projectNameSaving}
                  ?disabled=${this.projectNameSaving || unchanged || clientError !== null}
                  @click=${(): void => {
                    void this.handleSaveProjectName();
                  }}
                >
                  Save
                </sl-button>
              `
            : nothing}
        </div>
        ${clientError
          ? html`<span class="field-help field-help-error" role="alert">${clientError}</span>`
          : this.projectNameError
            ? html`<span class="field-help field-help-error" role="alert"
                >${this.projectNameError}</span
              >`
            : this.projectNameSuccess
              ? html`<span class="field-help field-help-success" role="status"
                  >${this.projectNameSuccess}</span
                >`
              : slugWillChange
                ? html`<span class="field-help"
                    >Slug will update from <code>${this.project.slug}</code> to
                    <code>${derivedSlug}</code>. New agents will use the updated slug; running
                    agents keep the old slug until restarted.</span
                  >`
                : html`<span class="field-help"
                    >Display name for this project (slug: <code>${this.project.slug}</code>).
                    Renaming updates the project slug for new agents.</span
                  >`}
      </div>
    `;
  }

  private async handleSaveProjectName(): Promise<void> {
    if (!this.project) return;
    const clientError = validateProjectNameInput(this.projectNameInput);
    if (clientError) {
      this.projectNameError = clientError;
      return;
    }

    const trimmed = this.projectNameInput.trim();
    const newSlug = slugifyProjectName(trimmed);
    const previousSlug = this.project.slug;
    this.projectNameSaving = true;
    this.projectNameError = null;
    this.projectNameSuccess = null;

    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          name: trimmed,
          slug: newSlug,
        }),
      });
      if (!response.ok) {
        const fallback =
          response.status === 409
            ? 'A project with this name or slug already exists.'
            : 'Failed to update project name';
        throw new Error(await extractApiError(response, fallback));
      }
      const updated = (await response.json()) as Project;
      // Prefer _capabilities from the PATCH response when present; fall back to current
      // project capabilities when the response omits them.
      const caps = updated._capabilities ?? this.project?._capabilities;
      this.project = caps ? { ...updated, _capabilities: caps } : updated;
      this.projectNameInput = this.project.name ?? '';
      stateManager.seedProjects([this.project]);
      dispatchPageTitle(this, 'Settings', this.project.name || this.projectId);
      this.projectNameSuccess =
        previousSlug && this.project.slug && this.project.slug !== previousSlug
          ? `Project renamed to ${this.project.name} (slug: ${this.project.slug}).`
          : `Project renamed to ${this.project.name}.`;
    } catch (err) {
      this.projectNameError = err instanceof Error ? err.message : 'Failed to update project name';
    } finally {
      this.projectNameSaving = false;
    }
  }

  private renderGitRemoteField(): TemplateResult | typeof nothing {
    if (!this.project?.gitRemote) return nothing;
    const canUpdate = can(this.project._capabilities, 'update');
    const cloneUrl = resolveProjectCloneUrl(this.project);
    const transport = projectRemoteTransport(this.project);
    const detectedProvider = scmMultiProviderEnabled()
      ? detectScmProvider(cloneUrl || this.project.gitRemote)
      : null;

    return html`
      <div class="config-field git-remote-field" data-testid="git-remote-field">
        <label>Git Remote</label>
        <div class="git-remote-row">
          <div class="git-remote-info">
            <span class="git-remote-value" data-testid="git-remote-value">
              ${cloneUrl || this.project.gitRemote}
            </span>
            <div class="git-remote-badges">
              ${detectedProvider
                ? html`
                    <span class="git-remote-provider-badge" data-testid="git-remote-provider-badge">
                      <sl-icon name=${scmProviderIcon(detectedProvider.provider)}></sl-icon>
                      ${detectedProvider.displayName}
                    </span>
                  `
                : nothing}
              <sl-badge variant="neutral" data-testid="git-remote-transport-badge">
                ${transport.toUpperCase()}
              </sl-badge>
            </div>
          </div>
          ${canUpdate
            ? html`
                <sl-button
                  variant="default"
                  size="small"
                  data-testid="change-remote-btn"
                  @click=${() => void this.openGitRemoteDialog()}
                >
                  Change Remote…
                </sl-button>
              `
            : nothing}
        </div>
        <span class="field-help">
          Repository cloned for agents and bound to project credentials.
        </span>
      </div>
      ${canUpdate
        ? html`
            <scion-project-git-remote-dialog
              .project=${this.project}
              @project-remote-updated=${(e: CustomEvent<ProjectRemoteUpdatedDetail>) =>
                this.handleProjectRemoteUpdated(e)}
            ></scion-project-git-remote-dialog>
          `
        : nothing}
    `;
  }

  private renderRemoteNextStepsBanner(): TemplateResult | typeof nothing {
    const res = this.remoteUpdatedResult;
    if (!res || !this.projectId) return nothing;

    const encodedId = encodeURIComponent(this.projectId);
    const gh = res.githubApp;
    const willKeepGitHubApp = gh.previouslyAssociated && !gh.willUnbind;
    const hasActiveGitHubApp = willKeepGitHubApp || gh.newInstallationId != null;

    const showGitHubLink = res.next.provider === 'github' && (!hasActiveGitHubApp || gh.willUnbind);
    const showSshLink =
      projectSshKeyEnabled() &&
      res.next.transport === 'ssh' &&
      (!res.scm.sshKeyConfigured || !res.scm.sshHostPinned);
    const showSecretsLink =
      scmMultiProviderEnabled() &&
      res.next.transport === 'https' &&
      !hasActiveGitHubApp &&
      (res.scm.matchingSecretKeys?.length ?? 0) === 0;
    const isLinkedWorktree =
      res.workspace.projectType === 'linked' && res.workspace.sharingMode === 'worktree-per-agent';
    const showLocalCmd = isLinkedWorktree || Boolean(res.workspace.localCheckoutPath);

    if (!showGitHubLink && !showSshLink && !showSecretsLink && !showLocalCmd) {
      return nothing;
    }

    const setUrlCmd = `git remote set-url origin ${res.next.cloneUrl}`;

    return html`
      <div class="remote-next-steps-banner" role="status" data-testid="remote-next-steps-banner">
        <div class="next-steps-header">
          <span class="next-steps-title">
            <sl-icon name="check-circle"></sl-icon>
            Git remote updated — Next steps
          </span>
          <sl-button
            size="small"
            variant="text"
            data-testid="dismiss-next-steps-btn"
            @click=${() => {
              this.remoteUpdatedResult = null;
            }}
          >
            Dismiss
          </sl-button>
        </div>

        <div class="next-steps-actions">
          ${showGitHubLink
            ? html`
                <a
                  class="next-steps-link"
                  href=${`/projects/${encodedId}/integrations/github`}
                  data-testid="next-step-github-link"
                >
                  <sl-icon name="github"></sl-icon>
                  Open GitHub Integration →
                </a>
              `
            : nothing}
          ${showSshLink
            ? html`
                <a
                  class="next-steps-link"
                  href=${`/projects/${encodedId}/integrations/scm`}
                  data-testid="next-step-scm-link"
                >
                  <sl-icon name="key"></sl-icon>
                  Configure SSH Key / Host Pin →
                </a>
              `
            : nothing}
          ${showSecretsLink
            ? html`
                <a
                  class="next-steps-link"
                  href=${`/projects/${encodedId}/settings?tab=secrets`}
                  data-testid="next-step-secrets-link"
                  @click=${() => {
                    this.activeResourcesTab = 'secrets';
                  }}
                >
                  <sl-icon name="shield-lock"></sl-icon>
                  Manage Project Secrets →
                </a>
              `
            : nothing}
        </div>

        ${showLocalCmd
          ? html`
              <div class="next-steps-cmd-row" data-testid="next-step-local-cmd">
                <code>${setUrlCmd}</code>
                <sl-button
                  size="small"
                  variant="default"
                  data-testid="next-step-copy-cmd-btn"
                  @click=${() => void this.copyNextStepsCommand(setUrlCmd)}
                >
                  <sl-icon
                    slot="prefix"
                    name=${this.copiedNextStepsCmd ? 'check' : 'copy'}
                  ></sl-icon>
                  ${this.copiedNextStepsCmd ? 'Copied' : 'Copy'}
                </sl-button>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private async openGitRemoteDialog(): Promise<void> {
    await this.updateComplete;
    const dialog = this.shadowRoot?.querySelector<ScionProjectGitRemoteDialog>(
      'scion-project-git-remote-dialog'
    );
    dialog?.show(this.project);
  }

  private handleProjectRemoteUpdated(e: CustomEvent<ProjectRemoteUpdatedDetail>): void {
    const { response, project: returned } = e.detail;
    if (returned) {
      const caps = returned._capabilities ?? this.project?._capabilities;
      this.project = caps ? { ...returned, _capabilities: caps } : returned;
    } else if (this.project) {
      const nextLabels: Record<string, string> = {
        ...(this.project.labels ?? {}),
        'scion.dev/clone-url': response.next.cloneUrl,
      };
      if (response.next.sourceUrl) {
        nextLabels['scion.dev/source-url'] = response.next.sourceUrl;
      }
      if (response.next.defaultBranch) {
        nextLabels[LABEL_DEFAULT_BRANCH] = response.next.defaultBranch;
      }
      this.project = {
        ...this.project,
        gitRemote: response.next.gitRemote,
        labels: nextLabels,
      };
    }
    this.defaultBranchInput = this.project?.labels?.[LABEL_DEFAULT_BRANCH] ?? '';
    this.remoteUpdatedResult = response;
    if (this.projectId && canAny(this.project?._capabilities, 'update', 'delete', 'manage')) {
      void fetchProjectGitHub(this.projectId);
    }
  }

  private async copyNextStepsCommand(cmd: string): Promise<void> {
    const ok = await copyToClipboard(cmd);
    if (!ok) {
      showCopyFailedToast();
      return;
    }
    this.copiedNextStepsCmd = true;
    if (this.nextStepsCopiedTimer !== null) {
      clearTimeout(this.nextStepsCopiedTimer);
    }
    this.nextStepsCopiedTimer = setTimeout(() => {
      this.copiedNextStepsCmd = false;
      this.nextStepsCopiedTimer = null;
    }, 2000);
  }

  private renderDefaultBranchField(): TemplateResult | typeof nothing {
    if (!this.project?.gitRemote) return nothing;
    const canUpdate = can(this.project._capabilities, 'update');
    const stored = (this.project.labels?.[LABEL_DEFAULT_BRANCH] ?? '').trim();
    const trimmed = this.defaultBranchInput.trim();
    const clientError = validateDefaultBranchInput(this.defaultBranchInput);
    const unchanged = trimmed === stored;

    return html`
      <div class="config-field default-branch-field" data-testid="default-branch-field">
        <div class="default-branch-row">
          <sl-input
            label="Default Branch"
            placeholder="main"
            .value=${this.defaultBranchInput}
            ?disabled=${!canUpdate || this.defaultBranchSaving}
            clearable
            @sl-input=${(e: Event): void => {
              this.defaultBranchInput = (e.target as HTMLInputElement).value;
              this.defaultBranchError = null;
              this.defaultBranchSuccess = null;
            }}
            @sl-clear=${(): void => {
              this.defaultBranchInput = '';
              this.defaultBranchError = null;
              this.defaultBranchSuccess = null;
            }}
            @keydown=${(e: KeyboardEvent): void => {
              if (
                e.key === 'Enter' &&
                canUpdate &&
                !this.defaultBranchSaving &&
                !unchanged &&
                clientError === null
              ) {
                e.preventDefault();
                void this.handleSaveDefaultBranch();
              }
            }}
          ></sl-input>
          ${canUpdate
            ? html`
                <sl-button
                  variant="primary"
                  size="small"
                  ?loading=${this.defaultBranchSaving}
                  ?disabled=${this.defaultBranchSaving || unchanged || clientError !== null}
                  @click=${(): void => {
                    void this.handleSaveDefaultBranch();
                  }}
                >
                  Save
                </sl-button>
              `
            : nothing}
        </div>
        ${clientError
          ? html`<span class="field-help field-help-error" role="alert">${clientError}</span>`
          : this.defaultBranchError
            ? html`<span class="field-help field-help-error" role="alert"
                >${this.defaultBranchError}</span
              >`
            : this.defaultBranchSuccess
              ? html`<span class="field-help field-help-success" role="status"
                  >${this.defaultBranchSuccess}</span
                >`
              : html`<span class="field-help"
                  >Branch cloned for new agents (defaults to <code>main</code> when empty). Existing
                  agents and an already-cloned shared workspace keep their current branch.</span
                >`}
      </div>
    `;
  }

  private async handleSaveDefaultBranch(): Promise<void> {
    if (!this.project?.gitRemote) return;
    const clientError = validateDefaultBranchInput(this.defaultBranchInput);
    if (clientError) {
      this.defaultBranchError = clientError;
      return;
    }

    const trimmed = this.defaultBranchInput.trim();
    this.defaultBranchSaving = true;
    this.defaultBranchError = null;
    this.defaultBranchSuccess = null;

    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          labels: {
            [LABEL_DEFAULT_BRANCH]: trimmed || null,
          },
        }),
      });
      if (!response.ok) {
        throw new Error(await extractApiError(response, 'Failed to update default branch'));
      }
      const updated = (await response.json()) as Project;
      // Prefer _capabilities from the PATCH response when present; fall back to current
      // project capabilities when the response omits them.
      const caps = updated._capabilities ?? this.project?._capabilities;
      this.project = caps ? { ...updated, _capabilities: caps } : updated;
      this.defaultBranchInput = this.project.labels?.[LABEL_DEFAULT_BRANCH] ?? '';
      this.defaultBranchSuccess = trimmed
        ? `Default branch saved (${trimmed}).`
        : 'Default branch cleared (defaults to main).';
    } catch (err) {
      this.defaultBranchError =
        err instanceof Error ? err.message : 'Failed to update default branch';
    } finally {
      this.defaultBranchSaving = false;
    }
  }

  private async handleSetDefaultBroker(brokerId: string): Promise<void> {
    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ defaultRuntimeBrokerId: brokerId }),
      });
      if (!response.ok) {
        throw new Error(await extractApiError(response, 'Failed to set default broker'));
      }
      const updated = (await response.json()) as Project;
      // Prefer _capabilities from the PATCH response when present; fall back to current
      // project capabilities when the response omits them.
      const caps = updated._capabilities ?? this.project?._capabilities;
      this.project = caps ? { ...updated, _capabilities: caps } : updated;
    } catch (err) {
      console.error('Failed to set default broker:', err);
    }
  }

  private async handleRemoveBroker(brokerId: string, brokerName: string): Promise<void> {
    const confirmed = await showConfirm(`Remove broker "${brokerName}" from this project?`);
    if (!confirmed) return;

    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}/providers/${brokerId}`, {
        method: 'DELETE',
      });
      if (!response.ok && response.status !== 204) {
        throw new Error(await extractApiError(response, 'Failed to remove broker'));
      }
      // If we removed the default broker, clear it from the project
      if (this.project?.defaultRuntimeBrokerId === brokerId) {
        this.project = { ...this.project, defaultRuntimeBrokerId: '' };
      }
      await this.loadBrokers();
    } catch (err) {
      console.error('Failed to remove broker:', err);
    }
  }

  private formatRelativeTime(dateString: string): string {
    if (Number.isNaN(new Date(dateString).getTime())) return '\u2014';
    return formatRelative(dateString);
  }

  private isBrokerLinkable(broker: RuntimeBroker): boolean {
    return can(broker._capabilities, 'update') && broker.policyEligible !== false;
  }

  private sortCandidateBrokers(brokers: RuntimeBroker[]): RuntimeBroker[] {
    const rank = (b: RuntimeBroker): number => {
      if (this.isBrokerLinkable(b)) {
        return b.status === 'online' ? 0 : 1;
      }
      return 2;
    };
    return [...brokers].sort((a, b) => {
      const diff = rank(a) - rank(b);
      if (diff !== 0) return diff;
      return a.name.localeCompare(b.name);
    });
  }

  private candidateBrokerTargetType(broker: RuntimeBroker): string {
    if (broker.runtimeTarget?.type) {
      return broker.runtimeTarget.type;
    }
    if (broker.profiles && broker.profiles.length > 0) {
      const types = Array.from(new Set(broker.profiles.map((p) => p.type).filter(Boolean)));
      return types.join(', ');
    }
    return '';
  }

  private candidateBrokerDisabledReason(broker: RuntimeBroker): string {
    if (broker.policyEligible === false) {
      return 'Blocked by broker policy';
    }
    if (!can(broker._capabilities, 'update')) {
      return 'Requires broker owner or admin permission to link';
    }
    return '';
  }

  private openAddBrokerModal(): void {
    this.addBrokerModalOpen = true;
    this.linkBrokerError = null;
    this.candidateBrokersError = null;
    void this.loadCandidateBrokers();
  }

  private closeAddBrokerModal(): void {
    this.addBrokerModalOpen = false;
    this.linkBrokerError = null;
    this.candidateBrokersError = null;
  }

  private async loadCandidateBrokers(): Promise<void> {
    this.candidateBrokersLoading = true;
    this.candidateBrokersError = null;
    try {
      const response = await apiFetch('/api/v1/runtime-brokers');
      if (!response.ok) {
        throw new Error(await extractApiError(response, 'Failed to load runtime brokers'));
      }
      const data = (await response.json()) as { brokers?: RuntimeBroker[] };
      const linkedIds = new Set(this.brokers.map((b) => b.id));
      const unlinked = (data.brokers || []).filter((b) => !linkedIds.has(b.id));
      this.candidateBrokers = this.sortCandidateBrokers(unlinked);
    } catch (err) {
      this.candidateBrokersError =
        err instanceof Error ? err.message : 'Failed to load runtime brokers';
    } finally {
      this.candidateBrokersLoading = false;
    }
  }

  private async refreshProject(): Promise<void> {
    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}`);
      if (!response.ok) return;
      const updated = (await response.json()) as Project;
      const caps = updated._capabilities ?? this.project?._capabilities;
      this.project = caps ? { ...updated, _capabilities: caps } : updated;
    } catch {
      // Non-fatal: the linked broker list has already refreshed.
    }
  }

  private async handleLinkBroker(brokerId: string): Promise<void> {
    this.linkingBrokerId = brokerId;
    this.linkBrokerError = null;
    try {
      const response = await apiFetch(`/api/v1/projects/${this.projectId}/providers`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ brokerId }),
      });
      if (!response.ok) {
        this.linkBrokerError = await extractApiError(response, 'Failed to link runtime broker');
        return;
      }
      this.candidateBrokers = this.candidateBrokers.filter((b) => b.id !== brokerId);
      this.addBrokerModalOpen = false;
      await Promise.all([this.loadBrokers(), this.refreshProject()]);
    } catch (err) {
      this.linkBrokerError = err instanceof Error ? err.message : 'Failed to link runtime broker';
    } finally {
      this.linkingBrokerId = null;
    }
  }

  private renderAddBrokerModal() {
    return html`
      <sl-dialog
        class="add-broker-dialog"
        label="Add Runtime Broker"
        data-testid="add-broker-dialog"
        ?open=${this.addBrokerModalOpen}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeAddBrokerModal();
        }}
      >
        ${this.linkBrokerError
          ? html`
              <div class="add-broker-error" role="alert" data-testid="add-broker-link-error">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.linkBrokerError}</span>
              </div>
            `
          : nothing}
        ${this.candidateBrokersLoading
          ? html`<div class="add-broker-empty"><sl-spinner></sl-spinner></div>`
          : this.candidateBrokersError
            ? html`
                <div class="add-broker-error" role="alert" data-testid="add-broker-load-error">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>${this.candidateBrokersError}</span>
                </div>
              `
            : this.candidateBrokers.length === 0
              ? html`
                  <div class="add-broker-empty" data-testid="add-broker-empty">
                    No additional Runtime Brokers are available to link.
                  </div>
                `
              : html`
                  <div class="add-broker-list" data-testid="add-broker-list">
                    ${this.candidateBrokers.map((broker) => this.renderCandidateBrokerRow(broker))}
                  </div>
                `}
        <sl-button slot="footer" variant="default" @click=${() => this.closeAddBrokerModal()}>
          Close
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderCandidateBrokerRow(broker: RuntimeBroker) {
    const linkable = this.isBrokerLinkable(broker);
    const targetType = this.candidateBrokerTargetType(broker);
    const disabledReason = this.candidateBrokerDisabledReason(broker);
    const isLinking = this.linkingBrokerId === broker.id;

    return html`
      <div
        class="add-broker-row ${linkable ? '' : 'disabled'}"
        data-testid="add-broker-row"
        data-broker-id=${broker.id}
        data-linkable=${linkable ? 'true' : 'false'}
      >
        <span class="broker-status-dot ${broker.status}"></span>
        <div class="broker-info">
          <div class="broker-name-row">
            <span class="broker-name">${broker.name}</span>
            ${targetType
              ? html`<span class="add-broker-target-badge" data-testid="add-broker-target-type"
                  >${targetType}</span
                >`
              : nothing}
            ${renderPolicyBlockedTag(broker)}
          </div>
          <div class="broker-meta-row">
            <span>${broker.status}</span>
            ${broker.version ? html`<span>v${broker.version}</span>` : nothing}
          </div>
          ${!linkable && disabledReason
            ? html`<div class="add-broker-disabled-hint" data-testid="add-broker-disabled-hint">
                ${disabledReason}
              </div>`
            : nothing}
        </div>
        <div class="broker-actions">
          ${linkable
            ? html`
                <sl-button
                  size="small"
                  variant="primary"
                  data-testid="link-broker-button"
                  ?loading=${isLinking}
                  ?disabled=${this.linkingBrokerId !== null}
                  @click=${() => this.handleLinkBroker(broker.id)}
                >
                  Link
                </sl-button>
              `
            : html`
                <sl-tooltip content=${disabledReason}>
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="link-broker-button"
                    disabled
                  >
                    Link
                  </sl-button>
                </sl-tooltip>
              `}
        </div>
      </div>
    `;
  }

  private renderBrokersContent() {
    if (this.brokersLoading) {
      return html`<div class="empty-brokers"><sl-spinner></sl-spinner></div>`;
    }

    if (this.brokersError) {
      return html`
        <div class="sync-status error">
          <sl-icon name="exclamation-triangle"></sl-icon>
          ${this.brokersError}
        </div>
      `;
    }

    const canEdit = canAny(this.project?._capabilities, 'update', 'manage');

    return html`
      <div class="brokers-header">
        <div class="brokers-header-text">
          <p class="brokers-description">
            Runtime Brokers provide access to container runtime environments.
          </p>
          ${!canEdit
            ? html`
                <p class="brokers-non-owner-hint" data-testid="brokers-non-owner-hint">
                  Ask a project owner to add or remove Runtime Brokers.
                </p>
              `
            : nothing}
        </div>
        ${canEdit
          ? html`
              <sl-button
                variant="primary"
                size="small"
                data-testid="add-broker-button"
                @click=${() => this.openAddBrokerModal()}
              >
                <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                Add Broker
              </sl-button>
            `
          : nothing}
      </div>
      ${this.brokers.length === 0
        ? html`
            <div class="empty-brokers" data-testid="empty-brokers">
              <sl-icon name="hdd-rack"></sl-icon>
              <p>No runtime brokers are registered for this project.</p>
              ${canEdit
                ? html`
                    <div class="empty-brokers-action">
                      <sl-button
                        variant="primary"
                        size="small"
                        data-testid="empty-add-broker-button"
                        @click=${() => this.openAddBrokerModal()}
                      >
                        <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                        Add Broker
                      </sl-button>
                    </div>
                  `
                : nothing}
            </div>
          `
        : html`
            <div class="broker-list">
              ${this.brokers.map((broker) => this.renderBrokerItem(broker))}
            </div>
          `}
      ${canEdit ? this.renderAddBrokerModal() : nothing}
    `;
  }

  private renderBrokerItem(broker: RuntimeBrokerWithProvider) {
    const isDefault = this.project?.defaultRuntimeBrokerId === broker.id;
    const canEdit = canAny(this.project!._capabilities, 'update', 'manage');

    return html`
      <div class="broker-item">
        <span class="broker-status-dot ${broker.status}"></span>
        <div class="broker-info">
          <div class="broker-name-row">
            <span class="broker-name">${broker.name}</span>
            ${isDefault ? html`<span class="broker-default-badge">Default</span>` : ''}
            ${renderPolicyBlockedTag(broker)}
          </div>
          <div class="broker-meta-row">
            <span>${broker.status}</span>
            <span>Last seen: ${this.formatRelativeTime(broker.lastHeartbeat)}</span>
            ${broker.version ? html`<span>v${broker.version}</span>` : ''}
          </div>
          ${broker.profiles && broker.profiles.length > 0
            ? html`
                <div class="broker-profiles">
                  ${broker.profiles.map(
                    (p: BrokerProfile) => html`
                      <span class="broker-profile-badge ${p.available ? 'available' : ''}"
                        >${p.name} (${p.type})</span
                      >
                    `
                  )}
                </div>
              `
            : ''}
        </div>
        ${canEdit
          ? html`
              <div class="broker-actions">
                ${!isDefault
                  ? html`
                      <sl-tooltip content="Set as default">
                        <sl-icon-button
                          name="star"
                          label="Set as default"
                          @click=${() => this.handleSetDefaultBroker(broker.id)}
                        ></sl-icon-button>
                      </sl-tooltip>
                    `
                  : html`
                      <sl-tooltip content="Default broker">
                        <sl-icon-button
                          name="star-fill"
                          label="Default broker"
                          style="color: var(--scion-primary, #3b82f6);"
                          disabled
                        ></sl-icon-button>
                      </sl-tooltip>
                    `}
                <sl-tooltip content="Remove broker">
                  <sl-icon-button
                    name="trash"
                    label="Remove"
                    style="color: var(--sl-color-danger-600, #dc2626);"
                    @click=${() => this.handleRemoveBroker(broker.id, broker.name)}
                  ></sl-icon-button>
                </sl-tooltip>
              </div>
            `
          : ''}
      </div>
    `;
  }

  private renderLoading() {
    return html`
      <scion-breadcrumb .crumbs=${this.ancestorCrumbs(true)}></scion-breadcrumb>
      <div class="loading-state">
        <sl-spinner></sl-spinner>
        <p>Loading settings...</p>
      </div>
    `;
  }

  /**
   * The Danger Zone's Leave this project row (ptone/scion#7494), above
   * Delete, offered as the project's capabilities say.
   */
  private renderLeaveRow(): TemplateResult | typeof nothing {
    const leave = leaveVisibility(this.project?._capabilities);
    if (leave.kind === 'hidden') return nothing;
    return html`
      <div class="delete-area" data-leave-row>
        <div class="delete-info">
          <h3>Leave this project</h3>
          <p>
            Remove your own roles in this project. You'll see what leaving changes before you
            confirm.
          </p>
          ${leave.kind === 'blocked'
            ? html`<p class="leave-blocked-reason" data-leave-blocked>${leave.reason}</p>`
            : nothing}
        </div>
        <div class="delete-actions">
          <sl-button
            variant="danger"
            outline
            size="small"
            data-leave-project
            ?disabled=${leave.kind === 'blocked'}
            @click=${() => this.openLeaveDialog()}
          >
            <sl-icon slot="prefix" name="box-arrow-right"></sl-icon>
            Leave Project
          </sl-button>
        </div>
      </div>
      <scion-project-leave-dialog
        projectId=${this.projectId}
        projectName=${this.project?.name ?? ''}
        ?transferAvailable=${can(this.project?._capabilities, 'manage')}
        @scion-project-left=${(e: CustomEvent<ProjectLeftDetail>) => this.onProjectLeft(e)}
        @scion-leave-transfer-ownership=${() => void this.openTransferFromLeave()}
      ></scion-project-leave-dialog>
    `;
  }

  private renderDeleteRow(): TemplateResult {
    return html`
      <div class="delete-area">
        <div class="delete-info">
          <h3>Delete this project</h3>
          <p>
            Permanently remove this project and its configuration. A project that still has agents
            cannot be deleted; delete its agents first. This action cannot be undone.
          </p>
        </div>
        <div class="delete-actions">
          <sl-button
            data-delete-project
            variant="danger"
            size="small"
            ?loading=${this.deleteLoading}
            ?disabled=${this.deleteLoading}
            @click=${(e: MouseEvent) => this.handleDeleteProject(e)}
          >
            <sl-icon slot="prefix" name="trash"></sl-icon>
            Delete Project
          </sl-button>
        </div>
      </div>
    `;
  }

  private openLeaveDialog(): void {
    if (leaveVisibility(this.project?._capabilities).kind !== 'enabled') return;
    const dialog = this.shadowRoot?.querySelector<ScionProjectLeaveDialog>(
      'scion-project-leave-dialog'
    );
    void dialog?.show();
  }

  /** After a leave that kept access, reload: the capabilities may have changed. */
  private onProjectLeft(e: CustomEvent<ProjectLeftDetail>): void {
    if (e.detail.result.remainingAccess !== 'none') void this.loadProject();
  }

  /** The leave dialog's Transfer ownership link: the members editor's transfer dialog. */
  private async openTransferFromLeave(): Promise<void> {
    this.activeMembersTab = 'members';
    // Let the members tab render and become visible before scrolling to it.
    await this.updateComplete;
    const editor = this.shadowRoot?.querySelector<ScionProjectMembersEditor>(
      'scion-project-members-editor'
    );
    editor?.scrollIntoView({ block: 'start' });
    editor?.openTransferOwnership();
  }

  private renderError() {
    if (this.noAccess) {
      return html`
        <scion-breadcrumb .crumbs=${[projectsRoot()]}></scion-breadcrumb>

        <div class="error-state" data-project-no-access>
          <sl-icon name="exclamation-triangle"></sl-icon>
          <h2>${PROJECT_NO_ACCESS_TITLE}</h2>
          <p>${PROJECT_NO_ACCESS_MESSAGE}</p>
        </div>
      `;
    }
    return html`
      <scion-breadcrumb .crumbs=${this.ancestorCrumbs(false)}></scion-breadcrumb>

      <div class="error-state">
        <sl-icon name="exclamation-triangle"></sl-icon>
        <h2>Failed to Load Settings</h2>
        <p>There was a problem loading this project.</p>
        <div class="error-details">${this.error || 'Project not found'}</div>
        <sl-button variant="primary" @click=${() => this.loadProject()}>
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Retry
        </sl-button>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-project-settings': ScionPageProjectSettings;
  }
}
