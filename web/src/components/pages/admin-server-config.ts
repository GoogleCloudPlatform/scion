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
 * Admin server configuration page.
 *
 * Full settings editor for ~/.scion/settings.yaml. Organized into
 * tabs matching the top-level sections of the settings schema.
 * Saves changes back to disk and reloads applicable runtime settings.
 */

import { LitElement, html, css, nothing } from 'lit';
import type { PropertyValues, TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { autoResizeTextareaStyles } from '../shared/styles.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { getPublicSettings, invalidatePublicSettings } from '../../client/server-feature-flags.js';
import { stateManager } from '../../client/state.js';
import { canManageExperiments, type AdminStatus } from '../../lib/admin-permissions.js';
import { KNOWN_HARNESS_NAMES, harnessDisplayName } from '../../shared/harness-utils.js';
import { normalizeModelAlias } from '../../shared/model-utils.js';
import { isKubernetesRuntimeType } from '../../shared/runtime-kind.js';
import type { PageData, RuntimeBroker, GCPServiceAccount } from '../../shared/types.js';
import { formatInstantWithZone, isValidTimeZone } from '../../utils/time.js';
import { isHttpUrl } from '../../utils/http-url.js';
import '../shared/timezone-picker.js';
import type { UpdateStatus } from './admin-maintenance-update-card.js';
import type { TimezoneChangeDetail } from '../shared/timezone-picker.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import {
  fieldErrorMessages,
  genericSaveErrorText,
  readSettingsSaveError,
  sectionPathsFromSchema,
} from '../../shared/settings-save-errors.js';
import {
  dirtySectionsPayload,
  filterPayloadToScope,
  revisionsFromMetadata,
} from '../../shared/settings-dirty.js';
import { diffPayload } from '../../shared/settings-diff.js';
import type {
  SettingsConflict,
  SettingsFieldError,
  SettingsSkippedKey,
} from '../../shared/settings-save-errors.js';
import {
  renderFieldErrorMessages,
  renderSectionErrorSummary,
  settingsErrorStyles,
} from '../shared/settings-error-views.js';
import './admin-experiments.js';
import './admin-chat-retention.js';
import './admin-decision-retention.js';
import { showConfirm } from '../shared/confirm-dialog.js';
import {
  issuesAt,
  parseQuantity,
  validateResourceSpec,
  type QuantityIssues,
  type ResourceSpecInput,
} from '../../shared/resource-quantity.js';
import {
  validateK8sRuntimeFields,
  validateK8sRuntimeFieldsAt,
  type K8sRuntimeFields,
  type PlacementIssue,
  type Toleration,
} from '../../shared/k8s-placement.js';
import {
  type ImageRegistryProvenance,
  imageRegistryBadgeLines,
  profileInheritedHint,
} from './image-registry-provenance.js';
import {
  type EnvKeyValue,
  envValueFor,
  formatEnvValue,
  hasInEffect,
  isLayer1Only,
} from './admin-server-config-env-values.js';
import {
  envBadgeStyles,
  readOnlyFieldStyles,
  renderEnvBadge as envBadgeView,
  renderEnvLockBadge,
  renderEnvBadgeUnder as envBadgeUnderView,
  renderEnvValueLine as envValueLineView,
  renderKeysEnvBadge,
} from '../shared/env-badge-views.js';
import {
  ADMIN_MANAGED_BROKERS_FLAG,
  AGENT_LIMIT_CEILINGS_FLAG,
  AUTO_SHUTOFF_FLAG,
  TELEMETRY_ENFORCEMENT_FLAG,
  TOKENOMICS_TRAJECTORY_CAPTURE_FLAG,
  agentLimitCeilingsEnabled,
  telemetryEnforcementEnabled,
  trajectoryCaptureEnabled,
  CUSTOM_DEFAULT_USER_ROLE_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  MCP_OAUTH_FLAG,
  MCP_SERVER_FLAG,
  isFeatureEnabled,
  multiIdentityEnabled,
} from '../../utils/feature-flags.js';

/** GET /api/v1/admin/server-config returns this in place of each secret. */
const MASKED_VALUE = '********';

/** True when obj has a key whose value is not undefined (null counts). */
function hasDefinedValue(obj: Record<string, unknown>): boolean {
  return Object.values(obj).some((v) => v !== undefined);
}

/**
 * Sets obj[key] to a tri-state switch value only when it differs from the
 * loaded one; null (Use default) is sent as null, which clears the stored
 * key (ptone/scion#3724).
 */
function putTriState(
  obj: Record<string, unknown>,
  key: string,
  value: boolean | null,
  loaded: boolean | null
): void {
  if (value !== loaded) obj[key] = value;
}

/**
 * Deep-merges src into dst (plain objects only; src wins for other values).
 * Used to combine the Layer-1 and Layer-0 parts of a workstation save.
 */
function mergePayload(dst: Record<string, unknown>, src: Record<string, unknown>): void {
  for (const [k, v] of Object.entries(src)) {
    const d = dst[k];
    if (
      d &&
      v &&
      typeof d === 'object' &&
      typeof v === 'object' &&
      !Array.isArray(d) &&
      !Array.isArray(v)
    ) {
      mergePayload(d as Record<string, unknown>, v as Record<string, unknown>);
    } else {
      dst[k] = v;
    }
  }
}

/**
 * True when a value (or anything nested in it) is the masked placeholder.
 * The save payload omits raw config blocks that still contain it: they are
 * the unedited GET value, and an omitted block keeps its stored value.
 */
export function containsMaskedValue(v: unknown): boolean {
  if (v === MASKED_VALUE) return true;
  if (Array.isArray(v)) return v.some(containsMaskedValue);
  if (v && typeof v === 'object') return Object.values(v).some(containsMaskedValue);
  return false;
}

// ── Type definitions matching the Go API response ──

/** GCP identity minting quota from GET /api/v1/admin/gcp-quota. */
interface GCPQuotaSummary {
  minting_configured: boolean;
  gcp_project_id?: string;
  global_minted: number;
  global_cap: number;
  per_project_cap: number;
  projects?: { project_id: string; project_name: string; minted: number }[];
}

interface V1CORSConfig {
  enabled?: boolean;
  allowed_origins?: string[];
  allowed_methods?: string[];
  allowed_headers?: string[];
  max_age?: number;
}

interface V1ServerHubConfig {
  port?: number;
  host?: string;
  public_url?: string;
  monitoring_dashboard_url?: string;
  /** Read-only on this page (shown with content_url_status). */
  content_url?: string;
  read_timeout?: string;
  write_timeout?: string;
  cors?: V1CORSConfig;
  admin_emails?: string[];
  soft_delete_retention?: string;
  soft_delete_retain_files?: boolean;
  auto_suspend_stalled?: boolean;
  stalled_threshold?: string;
  auto_suspend_idle?: boolean;
  idle_suspend_after?: string;
  auto_shutoff_enabled?: boolean;
  auto_shutoff_time?: string;
  auto_shutoff_timezone?: string;
  auto_shutoff_exempt_projects?: string[];
  start_claim_lease_ttl?: string;
  start_max_duration?: string;
  start_unconfirmed_hold?: string;
  start_create_unconfirmed_hold?: string;
  gcp_iam_check_mode?: string;
  gcp_iam_deny_unknown_policy?: string;
  observability?: V1ServerHubObservabilityConfig;
  uploads?: V1ServerHubUploadsConfig;
}

/**
 * Hub upload limits, chunk sizing, and resumable session quotas
 * (server.hub.uploads, ptone/scion#9619 & #8654). Omitted keys keep their
 * stored value; null resets a key to its default.
 */
interface V1ServerHubUploadsConfig {
  max_attachment_size?: number | null;
  max_workspace_file_size?: number | null;
  chunk_bytes?: number | null;
  session_idle_ttl?: string | null;
  session_max_lifetime?: string | null;
  max_sessions_per_user?: number | null;
  max_pending_bytes_per_user?: number | null;
  max_pending_bytes_hub?: number | null;
}

/**
 * Hub-level artifact service settings (DB-only Layer-1 section `artifacts`).
 * Omitted keys use their compiled defaults; null clears a stored key.
 */
interface ArtifactsSettings {
  max_file_bytes?: number | null;
  max_bundle_bytes?: number | null;
  max_files?: number | null;
  default_retention_days?: number | null;
  link_default_ttl_hours?: number | null;
  link_max_ttl_hours?: number | null;
  gc_grace_hours?: number | null;
  remote_images_enabled?: boolean | null;
  remote_image_max_count?: number | null;
  remote_image_max_bytes?: number | null;
  remote_image_fetch_timeout_s?: number | null;
  remote_image_total_budget_s?: number | null;
}

/**
 * The hub's own metrics and trace export switches
 * (server.hub.observability, ptone/scion#4914). Absent means unset: the
 * hub keeps the rule that applied before the switch existed. null in a save
 * clears a stored switch.
 */
interface V1ServerHubObservabilityConfig {
  metrics_enabled?: boolean | null;
  tracing_enabled?: boolean | null;
}

interface V1RuntimeTargetConfig extends K8sRuntimeFields {
  type?: string;
  display_name?: string;
  context?: string;
  namespace?: string;
  [key: string]: unknown;
}

interface V1RuntimeBrokerInstanceConfig {
  key?: string;
  name?: string;
  runtime_target?: V1RuntimeTargetConfig;
  agent_defaults?: Record<string, unknown>;
  [key: string]: unknown;
}

interface V1BrokerConfig {
  enabled?: boolean;
  port?: number;
  host?: string;
  read_timeout?: string;
  write_timeout?: string;
  hub_endpoint?: string;
  container_hub_endpoint?: string;
  broker_id?: string;
  broker_name?: string;
  broker_nickname?: string;
  broker_token?: string;
  auto_provide?: boolean;
  cors?: V1CORSConfig;
  instances?: V1RuntimeBrokerInstanceConfig[];
}

interface V1DatabaseConfig {
  driver?: string;
  url?: string;
}

interface V1AuthConfig {
  dev_mode?: boolean;
  dev_token?: string;
  dev_token_file?: string;
  authorized_domains?: string[];
  user_access_mode?: string;
  default_user_role?: string;
  allow_self_service_merge?: boolean;
}

interface V1OAuthProviderConfig {
  client_id?: string;
  client_secret?: string;
}

interface V1OAuthClientConfig {
  google?: V1OAuthProviderConfig;
  github?: V1OAuthProviderConfig;
}

interface V1OAuthConfig {
  web?: V1OAuthClientConfig;
  cli?: V1OAuthClientConfig;
  device?: V1OAuthClientConfig;
}

interface V1StorageConfig {
  provider?: string;
  bucket?: string;
  local_path?: string;
  region?: string;
  endpoint?: string;
  force_path_style?: boolean;
}

interface V1SecretsConfig {
  backend?: string;
  gcp_project_id?: string;
  gcp_credentials?: string;
  gcp_replication_locations?: string[];
}

interface V1NotificationChannelConfig {
  type: string;
  params?: Record<string, string>;
  filter_types?: string[];
  filter_urgent_only?: boolean;
}

interface V1MessageBrokerConfig {
  enabled?: boolean;
  type?: string;
}

interface V1NativeChatConfig {
  /** Absent means enabled — native chat is default-on. */
  enabled?: boolean;
}

interface V1ServerMCPOAuthStaticClientConfig {
  client_id?: string;
  client_name?: string;
  redirect_uris?: string[];
  allowed_scopes?: string[];
}

interface V1ServerMCPOAuthConfig {
  static_clients?: V1ServerMCPOAuthStaticClientConfig[];
}

interface V1ServerMCPConfig {
  enabled?: boolean;
  host?: string;
  port?: number;
  path?: string;
  public_url?: string;
  allowed_origins?: string[];
  max_streams_per_principal?: number;
  stream_wait?: string;
  oauth?: V1ServerMCPOAuthConfig;
}

interface MCPStaticClientDraft {
  client_id: string;
  client_name: string;
  redirect_uris_text: string;
  allowed_scopes: string[];
}

const MCP_OAUTH_SCOPES: ReadonlyArray<{ value: string; label: string }> = [
  { value: 'mcp:messaging:read', label: 'mcp:messaging:read (read-only)' },
  { value: 'mcp:messaging', label: 'mcp:messaging (read & send)' },
  { value: 'mcp:artifact:read', label: 'mcp:artifact:read (artifact read & app previews)' },
  {
    value: 'mcp:artifact:invoke',
    label:
      'mcp:artifact:invoke (interactive app actions & own history; requires mcp:artifact:read)',
  },
];

interface V1GitHubAppConfig {
  app_id?: number;
  api_base_url?: string;
  webhooks_enabled?: boolean;
  installation_url?: string;
}

interface V1ServerConfig {
  mode?: string;
  log_level?: string;
  hub?: V1ServerHubConfig;
  broker?: V1BrokerConfig;
  database?: V1DatabaseConfig;
  auth?: V1AuthConfig;
  oauth?: V1OAuthConfig;
  storage?: V1StorageConfig;
  secrets?: V1SecretsConfig;
  notification_channels?: V1NotificationChannelConfig[];
  message_broker?: V1MessageBrokerConfig;
  native_chat?: V1NativeChatConfig;
  mcp?: V1ServerMCPConfig;
  github_app?: V1GitHubAppConfig;
}

interface V1TelemetryCloudConfig {
  enabled?: boolean;
  endpoint?: string;
  protocol?: string;
  headers?: Record<string, string>;
  provider?: string;
  gcp_project_id?: string;
  cloud_logging?: boolean;
}

interface V1TelemetryHubConfig {
  enabled?: boolean;
  report_interval?: string;
}

/** telemetry.local: accepted but ignored (ptone/scion#4103); no UI edits it. */
interface V1TelemetryLocalConfig {
  enabled?: boolean;
  file?: string;
  console?: boolean;
}

interface V1TelemetryTrajectoryConfig {
  allow_project_opt_out?: boolean;
}

interface V1TelemetryConfig {
  enabled?: boolean;
  enforced?: boolean;
  trajectory?: V1TelemetryTrajectoryConfig;
  cloud?: V1TelemetryCloudConfig;
  hub?: V1TelemetryHubConfig;
  local?: V1TelemetryLocalConfig;
}

// Keys match CloudRunConfig JSON tags in pkg/config/settings_v1.go.
interface V1CloudRunConfig {
  project_id?: string;
  location?: string;
}

// Keys match V1CloudRunInstancesConfig JSON tags in
// pkg/config/settings_v1.go.
interface V1CloudRunInstancesConfig {
  project_id?: string;
  region?: string;
}

// The two Cloud Run fields the runtime editor shows. Each maps to a
// different block and key depending on the runtime type.
type CloudRunEditorField = 'project' | 'region';

interface V1RuntimeConfig {
  type?: string;
  host?: string;
  context?: string;
  namespace?: string;
  sync?: string;
  gke?: boolean;
  list_all_namespaces?: boolean;
  env?: Record<string, string>;
  cloudrun?: V1CloudRunConfig;
  cloudrun_instances?: V1CloudRunInstancesConfig;
  safe_to_evict?: boolean;
  // Kubernetes placement and identity (ptone/scion#6580).
  node_selector?: Record<string, string>;
  tolerations?: Toleration[];
  runtime_class_name?: string;
  kubernetes_service_account_mappings?: Record<string, string>;
  kubernetes_block_service_account?: string;
  priority_class_name?: string;
  shared_dir_storage_class?: string;
  shared_dir_size?: string;
}

// Sets or clears one key in a runtime's Cloud Run block, and drops the
// block when it becomes empty.
function setCloudRunKey<B extends 'cloudrun' | 'cloudrun_instances'>(
  rt: V1RuntimeConfig,
  block: B,
  key: keyof NonNullable<V1RuntimeConfig[B]>,
  value: string
): void {
  const next: Record<string, string> = { ...rt[block] };
  if (value) {
    next[key as string] = value;
  } else {
    delete next[key as string];
  }
  if (Object.keys(next).length > 0) {
    rt[block] = next;
  } else {
    delete rt[block];
  }
}

interface V1ProfileConfig {
  runtime?: string;
  default_template?: string;
  default_harness_config?: string;
  image_registry?: string;
  env?: Record<string, string>;
  resources?: ResourceSpec;
  safe_to_evict?: boolean;
  shared_dir_storage_class?: string;
  shared_dir_size?: string;
  [key: string]: unknown;
}

interface ResourceSpec {
  requests?: { cpu?: string; memory?: string };
  limits?: { cpu?: string; memory?: string };
  disk?: string;
}

interface ServerConfigResponse {
  scion_version?: string;
  scion_commit?: string;
  scion_build_time?: string;
  schema_version: string;
  active_profile?: string;
  default_template?: string;
  default_harness_config?: string;
  default_harness_auth?: string;
  image_registry?: string;
  workspace_path?: string;
  server?: V1ServerConfig;
  telemetry?: V1TelemetryConfig;
  runtimes?: Record<string, V1RuntimeConfig>;
  harness_configs?: Record<string, unknown>;
  profiles?: Record<string, unknown>;
  default_max_turns?: number;
  default_max_model_calls?: number;
  default_max_duration?: string;
  default_resources?: ResourceSpec;
  default_model?: string;
  default_thinking_level?: number | null;
  default_max_agent_role?: string;
  default_agent_role?: string;
  default_installation_agent_role?: string;
  default_runtime_broker?: string;
  default_timezone?: string;
  default_gcp_identity_mode?: string;
  default_gcp_identity_service_account_id?: string;

  auto_expose_ports?: { enabled?: boolean };

  quotas?: { enforce_broker_quotas?: boolean };

  agent_secrets?: { user_scope_only?: boolean };

  broker_policy?: { admin_managed_only?: boolean };

  agent_limits?: { max_turns?: number; max_model_calls?: number; max_duration?: string };

  artifacts?: ArtifactsSettings;

  home_storage?: {
    homes?: string;
    homes_options?: {
      leaf?: string;
      stop_grace_seconds?: number;
      termination_wait_seconds?: number;
      skeleton_max_bytes?: number;
    };
  };

  project_storage_homes_eligibility?: {
    eligible: boolean;
    experiment_enabled: boolean;
  };

  // Settings-DB metadata (DB-backed hubs, any driver; absent when the hub has no operational settings)
  settings_tier?: 'db' | 'file';
  // True on workstation hubs: Layer-0 and file-only settings are editable and
  // the PUT writes them to settings.yaml. False on hosted hubs.
  layer0_editable?: boolean;
  env_overrides?: string[];
  /** Per env_overrides key: the environment value (masked) and whether it is in effect. */
  env_values?: Record<string, EnvKeyValue>;
  /**
   * The value this node runs with for a server key that start-up sets
   * (a workstation default or a start flag), where it differs from the
   * value shown (ptone/scion#3722). A secret key never has an entry.
   */
  running_values?: Record<string, RunningKeyValue>;
  public_url_status?: PublicURLStatus;
  content_url_status?: ContentURLStatus;
  observability_export?: HubObservabilityExport;
  /** Where the image_registry in effect comes from (read-only, ptone/scion#3916). */
  image_registry_provenance?: ImageRegistryProvenance;
  section_metadata?: Record<string, SectionMetadataInfo>;
  superseded_keys?: Record<string, SupersededKeyInfo[]>;
  default_user_role_warning?: DefaultUserRoleWarning;
  telemetry_enforced_warning?: string;
  eligible_default_roles?: EligibleDefaultRole[];
  ineligible_default_roles?: IneligibleDefaultRole[];
}

interface DefaultUserRoleWarning {
  code: string;
  configured_role: string;
  effective_role: string;
  message: string;
}

interface EligibleDefaultRole {
  id: string;
  name: string;
  description?: string;
}

interface IneligibleDefaultRole {
  id: string;
  name: string;
  description?: string;
  reason: string;
  blocking_permissions?: string[];
}

interface HarnessConfigEntry {
  id: string;
  name: string;
  slug: string;
  displayName?: string;
  harness: string;
  scope: string;
}

/** A changed key that was saved but is not in use, with the reason. */
type SkippedKey = SettingsSkippedKey;

interface ReloadResult {
  applied?: string[];
  requires_restart?: string[];
  // DB-backed saves: the changed Layer-1 keys (koanf paths), split into
  // those applied to the running hub and those that take effect only after
  // a hub restart (registry restart_required flag).
  applied_keys?: string[];
  pending_restart?: string[];
  // Changed keys that were saved but are not in use (for example a
  // notification channel that fails validation), each with a reason. They
  // are not in applied_keys (ptone/scion#4466).
  skipped?: SkippedKey[];
  // Workstation hubs: the settings.yaml changes applied live (also listed
  // in applied, next to the section names).
  file_applied?: string[];
  error?: string;
}

/** One running_values entry: the running value and its source ("startup"). */
interface RunningKeyValue {
  value: unknown;
  source: string;
}

/**
 * How the hub resolved its endpoint (server.hub.public_url) at startup
 * (ptone/scion#3905). The endpoint is restart-required, so after a save the
 * value in effect can differ from the stored value until the next restart.
 */
interface PublicURLStatus {
  effective: string;
  source: string; // "env" | "flag" | "database" | "file" | a fallback label
}

/**
 * What the hub does with server.hub.content_url as applied (read-only,
 * ptone/scion#7107): in effect, or why it is ignored.
 */
export interface ContentURLStatus {
  state: string; // "unset" | "in_effect" | "ignored_invalid" | "refused_same_host" | "ignored_same_site" | "ignored_agent_endpoint_host"
  effective?: string; // the content host in use, for in_effect
  override_key?: string; // server.hub.content_url_allow_same_site, for ignored_same_site
}

/** The badge and one-line reason the page shows for a content URL status. */
export function contentUrlStatusText(st: ContentURLStatus): {
  badge: string;
  variant: 'success' | 'neutral' | 'warning' | 'danger';
  reason: string;
} {
  const hubOrigin = 'shared artifacts stay on the hub origin';
  switch (st.state) {
    case 'unset':
      return { badge: 'Not set', variant: 'neutral', reason: `No content host; ${hubOrigin}.` };
    case 'in_effect':
      return {
        badge: 'In effect',
        variant: 'success',
        reason: `Shared artifacts are served from ${st.effective ?? 'the content host'}.`,
      };
    case 'ignored_invalid':
      return {
        badge: 'Ignored',
        variant: 'warning',
        reason: `The value is invalid; ${hubOrigin}.`,
      };
    case 'refused_same_host':
      return {
        badge: 'Refused',
        variant: 'danger',
        reason: `The value is on the hub's own host name; ${hubOrigin}.`,
      };
    case 'ignored_same_site':
      return {
        badge: 'Ignored',
        variant: 'danger',
        reason: `The value shares the hub's registrable domain, so it is not a separate security origin for cookies; ${hubOrigin}. Use a content host on a different registrable domain, or set ${st.override_key ?? 'server.hub.content_url_allow_same_site'}.`,
      };
    case 'ignored_agent_endpoint_host':
      return {
        badge: 'Ignored',
        variant: 'warning',
        reason: `The value is on the host name of server.hub.agent_endpoint; ${hubOrigin}.`,
      };
    default:
      return { badge: 'Unknown', variant: 'neutral', reason: `Unrecognised state "${st.state}".` };
  }
}

/** The export project of the hub's own metrics and traces, as resolved at startup. */
interface HubExportProject {
  id?: string;
  source?: string; // "env" | "file" | "metadata"; absent when none resolved
  detail?: string; // why no project resolved
}

/** The startup state of one hub exporter (pkg/observability/hubexport.Decision). */
interface HubExportDecision {
  exporter: string;
  setting: boolean | null;
  enabled: boolean;
  basis: string; // "setting" | "legacy" | "no_project" | "exporter_error"
  reason: string;
  project?: HubExportProject;
}

/**
 * The hub's own metrics and trace exporters as started, and the export
 * project with its source (ptone/scion#4914). Read-only: the export project
 * is not a settings key.
 */
interface HubObservabilityExport {
  project?: HubExportProject;
  metrics?: HubExportDecision;
  tracing?: HubExportDecision;
}

/** Per-section provenance metadata from the settings-db GET response (DB-backed hubs). */
interface SectionMetadataInfo {
  source: string; // "db" | "file" | "default"
  revision?: number;
  updated_at?: string;
  updated_by?: string;
  origin?: string; // "seeded" | "managed" (DB mode only)
}

/** A bootstrap-material key whose value differs from the DB value in a managed section. */
interface SupersededKeyInfo {
  key: string;
  source: string; // "seed_env" | "yaml" | "server_env" | "default"
}

/** Conflict info from a 409 revision_conflict response. */
interface ConflictInfo {
  message: string;
  conflicted: SettingsConflict[];
  // Keys of the sections saved before the conflict (ptone/scion#4467).
  appliedKeys: string[];
  pendingRestart: string[];
  skipped: SkippedKey[];
}

/**
 * Mapping from koanf keys (as reported by env_overrides in the settings-db
 * GET response) to human-readable field labels. Keys present here get a
 * per-field badge; keys not in this map still appear in the warning banner
 * with their raw koanf path.
 */
const KOANF_KEY_LABELS: Record<string, string> = {
  // access section
  'server.hub.admin_emails': 'Admin Emails',
  'server.auth.user_access_mode': 'User Access Mode',
  'server.auth.default_user_role': 'Default User Role',
  'server.auth.authorized_domains': 'Authorized Domains',
  'server.auth.allow_self_service_merge': 'Self-Service Account Merge',
  // lifecycle section
  'server.hub.auto_suspend_stalled': 'Auto-Suspend Stalled Agents',
  'server.hub.stalled_threshold': 'Stalled Threshold',
  'server.hub.auto_suspend_idle': 'Auto-Suspend Idle Agents',
  'server.hub.idle_suspend_after': 'Idle Suspend After',
  'server.hub.auto_shutoff_enabled': 'Automatic End-of-Day Shut-off',
  'server.hub.auto_shutoff_time': 'End-of-Day Shut-off Time',
  'server.hub.auto_shutoff_timezone': 'End-of-Day Shut-off Timezone',
  'server.hub.auto_shutoff_exempt_projects': 'End-of-Day Shut-off Exempt Projects',
  'server.hub.start_claim_lease_ttl': 'Start Claim Lease',
  'server.hub.start_max_duration': 'Start Deadline',
  'server.hub.start_unconfirmed_hold': 'Unconfirmed Start Hold',
  'server.hub.start_create_unconfirmed_hold': 'Unconfirmed Create Hold',
  'server.hub.soft_delete_retention': 'Soft Delete Retention',
  'server.hub.soft_delete_retain_files': 'Retain Files on Soft Delete',
  // gcp iam section
  'server.hub.gcp_iam_check_mode': 'IAM Check Mode',
  'server.hub.gcp_iam_deny_unknown_policy': 'Deny Policy Fallback',
  // hub_observability section
  'server.hub.observability.metrics_enabled': 'Hub Metrics Export',
  'server.hub.observability.tracing_enabled': 'Hub Trace Export',
  // uploads section
  'server.hub.uploads.max_attachment_size': 'Uploads: Max Attachment Size',
  'server.hub.uploads.max_workspace_file_size': 'Uploads: Max Workspace File Size',
  'server.hub.uploads.chunk_bytes': 'Uploads: Chunk Size',
  'server.hub.uploads.session_idle_ttl': 'Uploads: Session Idle TTL',
  'server.hub.uploads.session_max_lifetime': 'Uploads: Session Max Lifetime',
  'server.hub.uploads.max_sessions_per_user': 'Uploads: Max Sessions Per User',
  'server.hub.uploads.max_pending_bytes_per_user': 'Uploads: Max Pending Bytes Per User',
  'server.hub.uploads.max_pending_bytes_hub': 'Uploads: Max Pending Bytes (Hub)',
  // auto_expose_ports section
  'auto_expose_ports.enabled': 'Auto-Expose Ports Enabled',
  // quotas section
  'quotas.enforce_broker_quotas': 'Enforce Broker Agent Quotas',
  // agent_secrets section
  'agent_secrets.user_scope_only': 'Agent Secrets: Profile Scope Only',
  // broker_policy section
  'broker_policy.admin_managed_only': 'Runtime Broker Policy: Admin-Managed Only',
  // agent_limits section
  'agent_limits.max_turns': 'Agent Limit Ceilings: Max Turns',
  'agent_limits.max_model_calls': 'Agent Limit Ceilings: Max Model Calls',
  'agent_limits.max_duration': 'Agent Limit Ceilings: Max Duration',
  // home_storage section
  'home_storage.homes': 'Agent Home Storage: Backend',
  'home_storage.homes_options.leaf': 'Agent Home Storage: Leaf Mode',
  'home_storage.homes_options.stop_grace_seconds': 'Agent Home Storage: Stop Grace Seconds',
  'home_storage.homes_options.termination_wait_seconds':
    'Agent Home Storage: Termination Wait Seconds',
  'home_storage.homes_options.skeleton_max_bytes': 'Agent Home Storage: Skeleton Max Bytes',
  // artifacts section
  artifacts: 'Artifacts',
  'artifacts.default_retention_days': 'Artifacts: Default Retention (days)',
  'artifacts.gc_grace_hours': 'Artifacts: Blob GC Grace Period (hours)',
  'artifacts.link_default_ttl_hours': 'Artifacts: Default Share Link TTL (hours)',
  'artifacts.link_max_ttl_hours': 'Artifacts: Max Share Link TTL (hours)',
  'artifacts.max_file_bytes': 'Artifacts: Max File Size (bytes)',
  'artifacts.max_bundle_bytes': 'Artifacts: Max Bundle Size (bytes)',
  'artifacts.max_files': 'Artifacts: Max Files Per Version',
  'artifacts.remote_images_enabled': 'Artifacts: Fetch Remote Images',
  'artifacts.remote_image_max_count': 'Artifacts: Max Remote Images Per Version',
  'artifacts.remote_image_max_bytes': 'Artifacts: Max Remote Image Size (bytes)',
  'artifacts.remote_image_fetch_timeout_s': 'Artifacts: Remote Image Fetch Timeout (seconds)',
  'artifacts.remote_image_total_budget_s': 'Artifacts: Remote Image Total Budget (seconds)',
  // telemetry section
  'telemetry.enabled': 'Telemetry Enabled',
  'telemetry.cloud.enabled': 'Cloud Export Enabled',
  'telemetry.cloud.endpoint': 'Cloud Export Endpoint',
  'telemetry.cloud.protocol': 'Cloud Export Protocol',
  'telemetry.cloud.provider': 'Cloud Export Provider',
  'telemetry.cloud.gcp_project_id': 'GCP Project ID',
  'telemetry.cloud.cloud_logging': 'Cloud Logging',
  'telemetry.hub.enabled': 'Hub Reporting Enabled',
  'telemetry.hub.report_interval': 'Hub Report Interval',
  // agent_defaults section
  default_template: 'Default Template',
  default_harness_config: 'Default Harness Config',
  default_harness_auth: 'Default Harness Auth',
  default_max_turns: 'Default Max Turns',
  default_max_model_calls: 'Default Max Model Calls',
  default_max_duration: 'Default Max Duration',
  default_resources: 'Default Resources',
  default_model: 'Default Model',
  default_thinking_level: 'Default Thinking Level',
  default_max_agent_role: 'Default Maximum Agent Role',
  default_agent_role: 'Default Agent Role',
  default_installation_agent_role: 'Default Installation Agent Role',
  default_runtime_broker: 'Default Runtime Broker',
  default_timezone: 'Default Timezone',
  default_gcp_identity_mode: 'Default GCP Identity Mode',
  default_gcp_identity_service_account_id: 'Default GCP Identity Service Account',
  // endpoints section
  'server.hub.public_url': 'Public URL',
  'server.hub.monitoring_dashboard_url': 'Monitoring Dashboard URL',
  image_registry: 'Image Registry',
  // github_app section
  'server.github_app': 'GitHub App',
  'server.github_app.app_id': 'GitHub App ID',
  'server.github_app.api_base_url': 'GitHub App API Base URL',
  'server.github_app.webhooks_enabled': 'GitHub App Webhooks',
  'server.github_app.installation_url': 'GitHub App Installation URL',
  'server.github_app.private_key_path': 'GitHub App Private Key Path',
  // mcp section
  'server.mcp.enabled': 'MCP Server Enabled',
  'server.mcp.path': 'MCP Server Path',
  'server.mcp.public_url': 'MCP Public URL',
  'server.mcp.allowed_origins': 'MCP Allowed Origins',
  'server.mcp.max_streams_per_principal': 'MCP Max Streams Per Principal',
  'server.mcp.stream_wait': 'MCP Stream Wait',
  'server.mcp.oauth': 'MCP OAuth',
  'server.mcp.oauth.static_clients': 'MCP OAuth Static Clients',
  // notifications section
  'server.notification_channels': 'Notification Channels',
  // runtimes / profiles / harness_configs section
  runtimes: 'Runtimes',
  profiles: 'Profiles',
  harness_configs: 'Harness Configs',
};

/** Fallback Layer-1 key list, used until the schema endpoint answers. */
const STATIC_LAYER1_KEYS: Set<string> = new Set(Object.keys(KOANF_KEY_LABELS));

/** 422 codes for a save that named keys it could not persist; nothing was saved. */
const KEYS_REJECTED_CODES = new Set([
  'unpersisted_keys_rejected',
  'unclassified_keys_rejected',
  'hub_owned_keys_rejected',
  'unsaved_keys_rejected',
]);

/** Why a field is read-only: hosted Layer-0, env-overridden Layer-0, workstation flag-managed, or read only at startup (DB-backed hubs). */
type ReadOnlyReason = 'bootstrap' | 'env' | 'flag' | 'startup';

/** The agent start timing keys under server.hub (lifecycle section). */
type StartTimingKey =
  | 'start_claim_lease_ttl'
  | 'start_max_duration'
  | 'start_unconfirmed_hold'
  | 'start_create_unconfirmed_hold';

/**
 * The agent start timing fields, in display order, with the coded default
 * and the allowed range from the settings schema (ptone/scion#3925).
 */
export const START_TIMINGS: ReadonlyArray<{
  key: StartTimingKey;
  defaultValue: string;
  hint: string;
}> = [
  {
    key: 'start_claim_lease_ttl',
    defaultValue: '90s',
    hint: 'Lease of the claim each agent start holds; renewed every third of it. 30s to 5m.',
  },
  {
    key: 'start_max_duration',
    defaultValue: '12m',
    hint: 'Hard deadline on any agent start, including a wait for another hub node. At least 11m.',
  },
  {
    key: 'start_unconfirmed_hold',
    defaultValue: '17m',
    hint: 'Longest time a start with an unknown outcome blocks other starts of the agent. At least 16m.',
  },
  {
    key: 'start_create_unconfirmed_hold',
    defaultValue: '16m',
    hint: "The same hold for a new agent's create-and-start. 16m up to the unconfirmed start hold.",
  },
];

function emptyStartTimings(): Record<StartTimingKey, string> {
  return {
    start_claim_lease_ttl: '',
    start_max_duration: '',
    start_unconfirmed_hold: '',
    start_create_unconfirmed_hold: '',
  };
}

function startTimingsFrom(hub: V1ServerHubConfig): Record<StartTimingKey, string> {
  const out = emptyStartTimings();
  for (const t of START_TIMINGS) out[t.key] = hub[t.key] || '';
  return out;
}

/** koanf path of the project default scratchpad toggle (ptone/scion#3837). */
const SCRATCHPAD_KEY = 'project_defaults.default_scratchpad';

/** The Agent Defaults sub-tabs, in order, with their labels. */
type AgentDefaultsTab = 'general' | 'limits' | 'resources';
const AGENT_DEFAULTS_TABS: ReadonlyArray<readonly [AgentDefaultsTab, string]> = [
  ['general', 'General'],
  ['limits', 'Limits'],
  ['resources', 'Resources'],
];

/**
 * The panel name of an Agent Defaults sub-tab. It is prefixed so it never
 * equals a top-level panel name (the top-level General panel is
 * "general"), and the panels bind active as well as the tabs, so the
 * selected sub-tab shows without waiting for the tab group to initialise
 * (ptone/scion#4109).
 */
export function agentDefaultsPanelName(tab: AgentDefaultsTab): string {
  return `agent-defaults-${tab}`;
}

/** The sub-tab of an Agent Defaults panel name; an unknown name is General. */
function agentDefaultsTabFromPanel(panel: string): AgentDefaultsTab {
  const tab = AGENT_DEFAULTS_TABS.find(([t]) => agentDefaultsPanelName(t) === panel);
  return tab ? tab[0] : 'general';
}

/**
 * The hub's direct Cloud Logging switch. The hub reads it only at startup,
 * from SCION_CLOUD_LOGGING or settings.yaml, before the settings database is
 * opened; a database-backed hub refuses a changed value (ptone/scion#5664),
 * so the page shows it read-only there and never sends it.
 */
const CLOUD_LOGGING_KEY = 'telemetry.cloud.cloud_logging';

/** The koanf key of the hub's public URL. */
const PUBLIC_URL_KEY = 'server.hub.public_url';
const HUB_METRICS_ENABLED_KEY = 'server.hub.observability.metrics_enabled';
const HUB_TRACING_ENABLED_KEY = 'server.hub.observability.tracing_enabled';

type HubUploadFieldKey = keyof V1ServerHubUploadsConfig;

interface HubUploadFieldSpec {
  key: HubUploadFieldKey;
  label: string;
  kind: 'int' | 'duration';
  defaultLabel: string;
  placeholder: string;
  hint: string;
  min?: number;
  max?: number;
}

/**
 * Editable fields under `server.hub.uploads` (Layer-1 section `uploads`).
 * `max_workspace_file_size` intentionally omits a hard-coded `max` attribute
 * so its upper bound stays data-driven / enforced by the server.
 */
const HUB_UPLOAD_FIELDS: readonly HubUploadFieldSpec[] = [
  {
    key: 'max_attachment_size',
    label: 'Max Attachment Size (bytes)',
    kind: 'int',
    defaultLabel: '10 MiB (default)',
    placeholder: '10485760',
    hint: '0–104857600 bytes (default 10 MiB).',
    min: 0,
    max: 104857600,
  },
  {
    key: 'max_workspace_file_size',
    label: 'Max Workspace File Size (bytes)',
    kind: 'int',
    defaultLabel: '50 MiB (default)',
    placeholder: '52428800',
    hint: 'Maximum single workspace/shared-dir file size in bytes (default 50 MiB; validated by server).',
    min: 0,
  },
  {
    key: 'chunk_bytes',
    label: 'Chunk Size (bytes)',
    kind: 'int',
    defaultLabel: '8 MiB (default)',
    placeholder: '8388608',
    hint: '1048576–16777216 bytes (1 MiB–16 MiB, default 8 MiB).',
    min: 1048576,
    max: 16777216,
  },
  {
    key: 'session_idle_ttl',
    label: 'Session Idle TTL',
    kind: 'duration',
    defaultLabel: '1h (default)',
    placeholder: '1h',
    hint: 'Go duration between 5m and 24h (default 1h).',
  },
  {
    key: 'session_max_lifetime',
    label: 'Session Max Lifetime',
    kind: 'duration',
    defaultLabel: '24h (default)',
    placeholder: '24h',
    hint: 'Go duration ≥ Session Idle TTL and ≤ 7d (default 24h).',
  },
  {
    key: 'max_sessions_per_user',
    label: 'Max Sessions Per User',
    kind: 'int',
    defaultLabel: '4 (default)',
    placeholder: '4',
    hint: '1–64 concurrent upload sessions per user (default 4).',
    min: 1,
    max: 64,
  },
  {
    key: 'max_pending_bytes_per_user',
    label: 'Max Pending Bytes Per User',
    kind: 'int',
    defaultLabel: '2 GiB (default)',
    placeholder: '2147483648',
    hint: '≥ 1 byte (default 2 GiB). Warns if below the largest per-file limit.',
    min: 1,
  },
  {
    key: 'max_pending_bytes_hub',
    label: 'Max Pending Bytes (Hub)',
    kind: 'int',
    defaultLabel: '16 GiB (default)',
    placeholder: '17179869184',
    hint: '≥ Max Pending Bytes Per User (default 16 GiB).',
    min: 1,
  },
];

function emptyHubUploads(): Record<HubUploadFieldKey, string> {
  return {
    max_attachment_size: '',
    max_workspace_file_size: '',
    chunk_bytes: '',
    session_idle_ttl: '',
    session_max_lifetime: '',
    max_sessions_per_user: '',
    max_pending_bytes_per_user: '',
    max_pending_bytes_hub: '',
  };
}

function hubUploadsFrom(uploads?: V1ServerHubUploadsConfig): Record<HubUploadFieldKey, string> {
  const out = emptyHubUploads();
  if (!uploads) return out;
  for (const field of HUB_UPLOAD_FIELDS) {
    const val = uploads[field.key];
    if (field.kind === 'int' && typeof val === 'number' && Number.isFinite(val)) {
      out[field.key] = String(val);
    } else if (field.kind === 'duration' && typeof val === 'string' && val.trim()) {
      out[field.key] = val.trim();
    }
  }
  return out;
}

type ArtifactFieldKey = keyof ArtifactsSettings;

interface ArtifactFieldSpec {
  key: ArtifactFieldKey;
  label: string;
  kind: 'bool' | 'int';
  defaultLabel: string;
  placeholder?: string;
  hint: string;
  min?: number;
  max?: number;
}

/**
 * Editable fields of the DB-only `artifacts` section (matching
 * `opsettings.ArtifactsSettings` and its compiled defaults).
 */
const ARTIFACT_FIELDS: readonly ArtifactFieldSpec[] = [
  {
    key: 'default_retention_days',
    label: 'Default Retention (days)',
    kind: 'int',
    defaultLabel: '0 — keep forever (default)',
    placeholder: '0',
    hint: 'Days to keep newly created artifacts when no expiry is set. 0 keeps forever; leave empty for default (0). Applies going forward only — existing artifacts with no expiry are unaffected.',
    min: 0,
  },
  {
    key: 'gc_grace_hours',
    label: 'Blob GC Grace Period (hours)',
    kind: 'int',
    defaultLabel: '168 h / 7 days (default)',
    placeholder: '168',
    hint: 'Hours unreferenced blobs are kept before garbage collection (≥ 24; default 168 / 7 days).',
    min: 24,
  },
  {
    key: 'link_default_ttl_hours',
    label: 'Default Share Link TTL (hours)',
    kind: 'int',
    defaultLabel: '168 h / 7 days (default)',
    placeholder: '168',
    hint: 'Default lifetime for share links without an explicit expiry (≥ 1, ≤ Max Share Link TTL; default 168).',
    min: 1,
  },
  {
    key: 'link_max_ttl_hours',
    label: 'Max Share Link TTL (hours)',
    kind: 'int',
    defaultLabel: '720 h / 30 days (default)',
    placeholder: '720',
    hint: 'Maximum lifetime allowed for share links (≥ Default Share Link TTL; default 720).',
    min: 1,
  },
  {
    key: 'max_file_bytes',
    label: 'Max File Size (bytes)',
    kind: 'int',
    defaultLabel: '32 MiB (default)',
    placeholder: '33554432',
    hint: 'Maximum size of a single file in an artifact version (≥ 1, ≤ Max Bundle Size; default 32 MiB).',
    min: 1,
  },
  {
    key: 'max_bundle_bytes',
    label: 'Max Bundle Size (bytes)',
    kind: 'int',
    defaultLabel: '256 MiB (default)',
    placeholder: '268435456',
    hint: 'Maximum total size of all files in one artifact version (≥ Max File Size; default 256 MiB).',
    min: 1,
  },
  {
    key: 'max_files',
    label: 'Max Files Per Version',
    kind: 'int',
    defaultLabel: '200 (default)',
    placeholder: '200',
    hint: 'Maximum number of files in one artifact version (≥ 1; default 200).',
    min: 1,
  },
  {
    key: 'remote_images_enabled',
    label: 'Fetch Remote Images',
    kind: 'bool',
    defaultLabel: 'Enabled (default)',
    hint: 'Fetch remote images referenced by markdown artifacts at publish time (default enabled).',
  },
  {
    key: 'remote_image_max_count',
    label: 'Max Remote Images Per Version',
    kind: 'int',
    defaultLabel: '32 (default)',
    placeholder: '32',
    hint: 'Maximum remote images fetched for one version (≥ 1, ≤ Max Files; default 32).',
    min: 1,
  },
  {
    key: 'remote_image_max_bytes',
    label: 'Max Remote Image Size (bytes)',
    kind: 'int',
    defaultLabel: '5 MiB (default)',
    placeholder: '5242880',
    hint: 'Maximum size of one fetched remote image (≥ 1, ≤ Max File Size; default 5 MiB).',
    min: 1,
  },
  {
    key: 'remote_image_fetch_timeout_s',
    label: 'Remote Image Fetch Timeout (seconds)',
    kind: 'int',
    defaultLabel: '10 s (default)',
    placeholder: '10',
    hint: 'Per-image fetch timeout in seconds (1–60, ≤ Total Budget; default 10).',
    min: 1,
    max: 60,
  },
  {
    key: 'remote_image_total_budget_s',
    label: 'Remote Image Total Budget (seconds)',
    kind: 'int',
    defaultLabel: '30 s (default)',
    placeholder: '30',
    hint: 'Total time budget for fetching all remote images in one version (1–60, ≥ Fetch Timeout; default 30).',
    min: 1,
    max: 60,
  },
];

function emptyArtifactsSettings(): Record<ArtifactFieldKey, string> {
  return {
    max_file_bytes: '',
    max_bundle_bytes: '',
    max_files: '',
    default_retention_days: '',
    link_default_ttl_hours: '',
    link_max_ttl_hours: '',
    gc_grace_hours: '',
    remote_images_enabled: '',
    remote_image_max_count: '',
    remote_image_max_bytes: '',
    remote_image_fetch_timeout_s: '',
    remote_image_total_budget_s: '',
  };
}

function artifactsSettingsFrom(art?: ArtifactsSettings): Record<ArtifactFieldKey, string> {
  const out = emptyArtifactsSettings();
  if (!art) return out;
  for (const field of ARTIFACT_FIELDS) {
    const val = art[field.key];
    if (field.kind === 'bool' && typeof val === 'boolean') {
      out[field.key] = val ? 'true' : 'false';
    } else if (field.kind === 'int' && typeof val === 'number' && Number.isFinite(val)) {
      out[field.key] = String(val);
    }
  }
  return out;
}

/**
 * Validates edited `artifacts` fields against the same range and cross-field
 * rules enforced by `opsettings.ArtifactsSettings.Resolve`.
 */
function validateArtifactsSettings(values: Record<ArtifactFieldKey, string>): string[] {
  const errors: string[] = [];
  const parsed: Partial<Record<ArtifactFieldKey, number>> = {};

  for (const field of ARTIFACT_FIELDS) {
    if (field.kind !== 'int') continue;
    const raw = values[field.key].trim();
    if (raw === '') continue;
    const num = Number(raw);
    if (!Number.isInteger(num)) {
      errors.push(`${field.label} must be a whole number.`);
      continue;
    }
    if (field.min !== undefined && num < field.min) {
      errors.push(`${field.label} must be at least ${field.min}.`);
      continue;
    }
    if (field.max !== undefined && num > field.max) {
      errors.push(`${field.label} must be at most ${field.max}.`);
      continue;
    }
    parsed[field.key] = num;
  }

  const maxFile = parsed.max_file_bytes ?? 33554432;
  const maxBundle = parsed.max_bundle_bytes ?? 268435456;
  if (maxFile > maxBundle) {
    errors.push('Max File Size cannot exceed Max Bundle Size.');
  }

  const linkDefault = parsed.link_default_ttl_hours ?? 168;
  const linkMax = parsed.link_max_ttl_hours ?? 720;
  if (linkDefault > linkMax) {
    errors.push('Default Share Link TTL cannot exceed Max Share Link TTL.');
  }

  const maxFiles = parsed.max_files ?? 200;
  if (parsed.remote_image_max_count !== undefined && parsed.remote_image_max_count > maxFiles) {
    errors.push('Max Remote Images Per Version cannot exceed Max Files Per Version.');
  }
  if (parsed.remote_image_max_bytes !== undefined && parsed.remote_image_max_bytes > maxFile) {
    errors.push('Max Remote Image Size cannot exceed Max File Size.');
  }

  const fetchTimeout = parsed.remote_image_fetch_timeout_s ?? 10;
  const totalBudget = parsed.remote_image_total_budget_s ?? 30;
  if (totalBudget < fetchTimeout) {
    errors.push('Remote Image Total Budget cannot be less than Remote Image Fetch Timeout.');
  }

  return errors;
}

/**
 * Workstation fields that `scion server start` overrides at every start
 * (workstation defaults and flags such as --enable-runtime-broker,
 * --dev-auth, --host, --storage-bucket), so a settings.yaml value has no
 * effect. Shown read-only on workstation hubs. server.broker.host is not
 * listed: --host sets only the hub and web listeners, and the runtime
 * broker uses server.broker.host (see WORKSTATION_BROKER_HOST_DEFAULT).
 */
const WORKSTATION_FLAG_MANAGED_KEYS: Set<string> = new Set([
  'server.broker.enabled',
  'server.hub.host',
  'server.auth.dev_mode',
  'server.storage.provider',
  'server.secrets.backend',
]);

/**
 * Runtime broker listen host on a workstation hub when server.broker.host is
 * unset. An empty value or 0.0.0.0 counts as unset (applyServerListenHosts
 * in cmd/server_foreground.go).
 */
const WORKSTATION_BROKER_HOST_DEFAULT = '127.0.0.1';

/** Whether a server.broker.host value counts as unset in workstation mode. */
const isUnsetBrokerHost = (host: string): boolean => host === '' || host === '0.0.0.0';

/** Safe own-property check that won't match inherited keys on user-controlled objects. */
const hasOwn = (obj: Record<string, unknown>, key: string): boolean =>
  Object.prototype.hasOwnProperty.call(obj, key);

/**
 * Storage overrides the hub no longer accepts on runtime and profile entries
 * (server.project_storage places every agent's storage; a node-local
 * directory is a volumes: entry). Dropped when settings are loaded, so a
 * save never sends them back and is refused.
 */
const REMOVED_STORAGE_OVERRIDE_KEYS = [
  'shared_dir_storage_backend',
  'shared_dir_storage_backends',
  'home_storage_backend',
  'home_storage_leaf',
];

// Runtime fields docker, podman and Kubernetes share; a switch between them
// keeps them.
const CONTAINER_HOST_KEYS = ['host', 'context'] as const;

// Kubernetes-only runtime fields, cleared when a runtime switches to a
// non-Kubernetes container type (docker, podman) or to Cloud Run, and hidden
// on the card of a non-Kubernetes container type.
const KUBERNETES_ONLY_RUNTIME_KEYS = [
  'namespace',
  'gke',
  'list_all_namespaces',
  'safe_to_evict',
  'node_selector',
  'tolerations',
  'runtime_class_name',
  'kubernetes_service_account_mappings',
  'kubernetes_block_service_account',
  'priority_class_name',
  'shared_dir_storage_class',
  'shared_dir_size',
] as const;

// Container and Kubernetes runtime fields, cleared when a runtime switches
// to Cloud Run.
const CONTAINER_RUNTIME_KEYS = [...CONTAINER_HOST_KEYS, ...KUBERNETES_ONLY_RUNTIME_KEYS];

/**
 * Whether a runtime type is a container type that is not Kubernetes (docker,
 * podman): set, not a Cloud Run type and not a Kubernetes type. An empty type
 * is not one, since an untyped entry can be Kubernetes by its name.
 */
function isNonKubernetesContainerType(type: string): boolean {
  return (
    type !== '' &&
    type !== 'cloudrun' &&
    type !== 'cloudrun-instances' &&
    !isKubernetesRuntimeType(type)
  );
}

/**
 * Whether the shared-dir PVC fields are hidden for a runtime type: a
 * non-Kubernetes container type (the predicate above) or a Cloud Run type.
 * A runtime card renders the fields in its Kubernetes-only block, which both
 * leave out; a profile card applies this to the type of its runtime.
 */
function hidesSharedDirFields(type: string): boolean {
  if (type === 'cloudrun' || type === 'cloudrun-instances') return true;
  return isNonKubernetesContainerType(type);
}

// A quantity is positive when it has no leading "-" and a non-zero digit
// before any exponent or suffix. Read from the text, not a float: 1e-400 is
// positive for the hub but underflows to 0 as a number.
const POSITIVE_QUANTITY = /^[+]?[0-9.]*[1-9]/;

/**
 * The inline error for a shared_dir_size value, or null when it is valid:
 * empty (unset) or a positive Kubernetes quantity, the hub's rule
 * (config.ValidateSharedDirSize). The text names the field, never the value.
 */
export function sharedDirSizeError(value: string): string | null {
  if (!value) return null;
  if (parseQuantity(value) !== null && POSITIVE_QUANTITY.test(value)) return null;
  return 'shared_dir_size must be a positive Kubernetes quantity, such as 10Gi or 1Ti.';
}

/**
 * The runtime entry keys a switch to type clears: the container and
 * Kubernetes fields and the other Cloud Run block when switching to a Cloud
 * Run type; the Kubernetes-only fields and both Cloud Run blocks when
 * switching to a non-Kubernetes container type (docker, podman), which keeps
 * host and context; both Cloud Run blocks otherwise (a Kubernetes type or no
 * type).
 */
export function runtimeTypeSwitchKeys(type: string): string[] {
  if (type === 'cloudrun') return [...CONTAINER_RUNTIME_KEYS, 'cloudrun_instances'];
  if (type === 'cloudrun-instances') return [...CONTAINER_RUNTIME_KEYS, 'cloudrun'];
  if (isNonKubernetesContainerType(type)) {
    return [...KUBERNETES_ONLY_RUNTIME_KEYS, 'cloudrun', 'cloudrun_instances'];
  }
  return ['cloudrun', 'cloudrun_instances'];
}

/** The keys of rt holding a value that a switch to type would clear. */
export function runtimeTypeSwitchClears(rt: object, type: string): string[] {
  const entry = rt as Record<string, unknown>;
  return runtimeTypeSwitchKeys(type).filter((k) => {
    const v = entry[k];
    if (v === undefined || v === null || v === '') return false;
    // false is unset for the switches; safe_to_evict false is a value.
    if (v === false && k !== 'safe_to_evict') return false;
    if (typeof v === 'object' && Object.keys(v).length === 0) return false;
    return true;
  });
}

export function stripRemovedStorageOverrides<T extends object>(
  entries: Record<string, T>
): Record<string, T> {
  for (const entry of Object.values(entries)) {
    if (entry && typeof entry === 'object') {
      for (const key of REMOVED_STORAGE_OVERRIDE_KEYS) {
        delete (entry as Record<string, unknown>)[key];
      }
    }
  }
  return entries;
}

const RUNTIME_BROKER_INSTANCE_KEY_RE = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

const INSTANCE_KUBERNETES_ONLY_TARGET_KEYS = [
  'context',
  'namespace',
  'kubeconfig',
  'kubernetes_block_service_account',
  'shared_dir_storage_class',
  'shared_dir_size',
  'priority_class_name',
  'runtime_class_name',
  'kubernetes_service_account_mappings',
  'gke',
  'safe_to_evict',
  'node_selector',
  'tolerations',
] as const;

const INSTANCE_CLOUDRUN_ONLY_TARGET_KEYS = [
  'project_id',
  'region',
  'service_account',
  'network',
  'subnetwork',
  'credentials_file',
] as const;

function stripInstanceRemovedStorageOverrides(
  instances: V1RuntimeBrokerInstanceConfig[]
): V1RuntimeBrokerInstanceConfig[] {
  for (const inst of instances) {
    const rt = inst?.runtime_target;
    if (rt && typeof rt === 'object') {
      for (const key of REMOVED_STORAGE_OVERRIDE_KEYS) {
        delete rt[key];
      }
    }
  }
  return instances;
}

// ── Scoped settings layout (admin-nav split) ──

/**
 * Page scope determining which tabs, sections, save payload keys, save
 * blockers, and extra loaders are active on a settings page.
 *
 * Subclasses (Access Settings, Operations Settings) inherit the entire form
 * engine and override `scope`.
 */
export type ServerConfigScope = 'configuration' | 'access' | 'operations';

export interface ServerConfigBlocker {
  id: string;
  className: string;
  message: string;
}

export interface ServerConfigSectionDef {
  /** Unique stable section identifier across all scopes. */
  id: string;
  /** Renders the section DOM inside its tab panel. */
  render: (host: ScionPageAdminServerConfig) => TemplateResult | typeof nothing;
  /**
   * Dotted koanf keys or prefixes owned by this section for scoped save
   * filtering (both DB mode and file mode). Empty for sections that persist
   * through their own endpoint.
   */
  payloadKeys: readonly string[];
  /**
   * Optional additional koanf keys owned by this section for page-top banner
   * scoping (e.g. read-only or separate-endpoint keys that are not in
   * `payloadKeys`, such as `project_defaults.scratchpad`).
   */
  bannerKeys?: readonly string[];
  /** Save blockers owned by this section. */
  blockers?: ReadonlyArray<(host: ScionPageAdminServerConfig) => ServerConfigBlocker[]>;
  /** Extra async loaders run once on connect when this section is in scope. */
  loads?: ReadonlyArray<(host: ScionPageAdminServerConfig) => Promise<void>>;
  /**
   * Extra async loaders run on initial load and whenever the page reloads
   * config (e.g. Reset), when this section is in scope.
   */
  reloadLoads?: ReadonlyArray<(host: ScionPageAdminServerConfig) => Promise<void>>;
  /** Optional callback run when client feature flags change while this section is in scope. */
  onFlagsChanged?: (host: ScionPageAdminServerConfig, customDefaultRoleTurnedOn: boolean) => void;
  /** Optional visibility predicate for the section. Defaults to true. */
  visible?: (host: ScionPageAdminServerConfig) => boolean;
}

export interface ServerConfigTabDef {
  id: string;
  label: string;
  sections: readonly ServerConfigSectionDef[];
  /** Optional visibility predicate for the whole tab (e.g. Experiments). */
  visible?: (host: ScionPageAdminServerConfig) => boolean;
  /**
   * When true, every section on the tab persists through its own API so the
   * page-level Save & Reload / Reset bar is hidden while this tab is active.
   */
  ownSave?: boolean;
}

export interface ServerConfigPageMeta {
  icon: string;
  title: string;
  shortTitle: string;
  description: string;
  showVersionHeader: boolean;
  showMovedNotice: boolean;
  /**
   * When true, page-top env-override / superseded / deprecated-env banners
   * also include keys not claimed by any scope in SERVER_CONFIG_LAYOUT so no
   * override or deprecation warning disappears.
   */
  claimUnownedBannerKeys?: boolean;
}

export const SERVER_CONFIG_PAGE_META: Record<ServerConfigScope, ServerConfigPageMeta> = {
  configuration: {
    icon: 'sliders',
    title: 'Server Configuration',
    shortTitle: 'Server Config',
    description:
      'How the hub is built: mode and endpoints, defaults for agents and projects, runtimes, brokers and storage. Some changes take effect immediately; others require a server restart.',
    showVersionHeader: false,
    showMovedNotice: true,
    claimUnownedBannerKeys: true,
  },
  access: {
    icon: 'key',
    title: 'Access Settings',
    shortTitle: 'Access Settings',
    description:
      'Who can sign in to this hub, and what agents and Runtime Brokers are allowed to reach. Saving here updates only the settings on this page.',
    showVersionHeader: false,
    showMovedNotice: false,
  },
  operations: {
    icon: 'toggles',
    title: 'Operations Settings',
    shortTitle: 'Operations Settings',
    description:
      'How the running hub behaves over time: agent lifecycle, retention, observability and experiment rollout. Saving here updates only the settings on this page.',
    showVersionHeader: true,
    showMovedNotice: false,
  },
};

const LIFECYCLE_PAYLOAD_KEYS: readonly string[] = [
  'server.hub.soft_delete_retention',
  'server.hub.soft_delete_retain_files',
  'server.hub.auto_suspend_stalled',
  'server.hub.stalled_threshold',
  'server.hub.auto_suspend_idle',
  'server.hub.idle_suspend_after',
  'server.hub.auto_shutoff_enabled',
  'server.hub.auto_shutoff_time',
  'server.hub.auto_shutoff_timezone',
  'server.hub.auto_shutoff_exempt_projects',
  ...START_TIMINGS.map((t) => `server.hub.${t.key}`),
];

interface HubProjectSummary {
  id: string;
  name?: string;
  slug?: string;
}

const HUB_PROJECTS_PAGE_SIZE = 200;
const HUB_PROJECTS_MAX_PAGES = 10;
const AUTO_SHUTOFF_TIME_RE = /^([01]\d|2[0-3]):[0-5]\d$/;
const NON_PORTABLE_AUTO_SHUTOFF_TIMEZONES = new Set([
  'Local',
  'localtime',
  'posixrules',
  'Factory',
]);

function isValidAutoShutoffTimezone(tz: string): boolean {
  if (tz.length === 0 || tz.length > 64) return false;
  if (tz.trim() !== tz) return false;
  if (
    NON_PORTABLE_AUTO_SHUTOFF_TIMEZONES.has(tz) ||
    tz.startsWith('right/') ||
    tz.startsWith('posix/')
  ) {
    return false;
  }
  return isValidTimeZone(tz);
}

function sameStringList(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

function formatHubProjectLabel(project: HubProjectSummary): string {
  const name = project.name?.trim() || '';
  const slug = project.slug?.trim() || '';
  if (name && slug && slug !== name) return `${name} (${slug})`;
  if (name && name !== project.id) return `${name} (${project.id})`;
  return name || slug || project.id;
}

export const SERVER_CONFIG_LAYOUT: Record<ServerConfigScope, readonly ServerConfigTabDef[]> = {
  configuration: [
    {
      id: 'general',
      label: 'General',
      sections: [
        {
          id: 'general.core',
          render: (host) => host.renderGeneralCoreSection(),
          payloadKeys: ['server.mode', 'server.log_level', 'image_registry', 'active_profile'],
        },
        {
          id: 'hub.api_server',
          render: (host) => host.renderHubApiServerSection(),
          payloadKeys: [
            'server.hub.port',
            'server.hub.host',
            'server.hub.public_url',
            'server.hub.monitoring_dashboard_url',
            'server.hub.read_timeout',
            'server.hub.write_timeout',
            'server.notification_channels',
          ],
          bannerKeys: ['server.hub.content_url'],
        },
        {
          id: 'hub.message_broker',
          render: (host) => host.renderMessageBrokerSection(),
          payloadKeys: ['server.message_broker'],
        },
        {
          id: 'hub.native_chat',
          render: (host) => host.renderNativeChatSection(),
          payloadKeys: ['server.native_chat'],
        },
        {
          id: 'hub.mcp',
          render: (host) => host.renderMCPSection(),
          payloadKeys: [
            'server.mcp.enabled',
            'server.mcp.host',
            'server.mcp.port',
            'server.mcp.path',
            'server.mcp.public_url',
            'server.mcp.allowed_origins',
            'server.mcp.max_streams_per_principal',
            'server.mcp.stream_wait',
            'server.mcp.oauth',
            'server.mcp.oauth.static_clients',
          ],
        },
      ],
    },
    {
      id: 'agent-defaults',
      label: 'Agent Defaults',
      sections: [
        {
          id: 'general.agent_defaults',
          render: (host) => host.renderAgentDefaultsSection(),
          payloadKeys: [
            'default_template',
            'default_harness_config',
            'default_harness_auth',
            'default_model',
            'default_thinking_level',
            'default_agent_role',
            'default_max_agent_role',
            'default_runtime_broker',
            'default_timezone',
            'default_gcp_identity_mode',
            'default_gcp_identity_service_account_id',
            'workspace_path',
            'telemetry.enabled',
            'telemetry.enforced',
            'telemetry.trajectory',
            'auto_expose_ports',
            'default_max_turns',
            'default_max_model_calls',
            'default_max_duration',
            'default_resources',
          ],
          blockers: [(host) => host.getResourceQuantityBlockers()],
          loads: [
            (host) => host.loadHarnessConfigs(),
            (host) => host.loadRuntimeBrokers(),
            (host) => host.loadHubGCPServiceAccounts(),
          ],
        },
        {
          id: 'general.agent_limits',
          render: (host) => host.renderAgentLimitsSection(),
          payloadKeys: ['agent_limits'],
        },
        {
          id: 'general.project_defaults',
          render: (host) => host.renderProjectDefaultsSection(),
          payloadKeys: [],
          bannerKeys: [SCRATCHPAD_KEY],
          reloadLoads: [(host) => host.loadProjectDefaults()],
        },
        {
          id: 'general.quotas',
          render: (host) => host.renderQuotasSection(),
          payloadKeys: ['quotas'],
        },
      ],
    },
    {
      id: 'broker',
      label: 'Runtime Broker',
      sections: [
        {
          id: 'broker.config',
          render: (host) => host.renderBrokerConfigSection(),
          payloadKeys: [
            'server.broker.enabled',
            'server.broker.port',
            'server.broker.host',
            'server.broker.hub_endpoint',
            'server.broker.container_hub_endpoint',
            'server.broker.broker_name',
            'server.broker.broker_nickname',
            'server.broker.auto_provide',
          ],
        },
        {
          id: 'broker.instances',
          render: (host) => host.renderBrokerInstancesSection(),
          payloadKeys: ['server.broker.instances'],
          blockers: [(host) => host.getBrokerInstanceBlockers()],
        },
      ],
    },
    {
      id: 'runtimes-profiles',
      label: 'Harness Configs',
      sections: [
        {
          id: 'runtimes_profiles.harness_configs',
          render: (host) => host.renderHarnessConfigsSection(),
          payloadKeys: ['harness_configs'],
          blockers: [(host) => host.getHarnessConfigBlockers()],
        },
      ],
    },
    {
      id: 'data',
      label: 'Data & Storage',
      sections: [
        {
          id: 'data.database',
          render: (host) => host.renderDatabaseSection(),
          payloadKeys: ['server.database'],
        },
        {
          id: 'data.storage',
          render: (host) => host.renderStorageSection(),
          payloadKeys: ['server.storage'],
        },
        {
          id: 'data.secrets',
          render: (host) => host.renderSecretsBackendSection(),
          payloadKeys: ['server.secrets'],
        },
        {
          id: 'hub.uploads',
          render: (host) => host.renderHubUploadsSection(),
          payloadKeys: ['server.hub.uploads'],
        },
        {
          id: 'hub.artifacts',
          render: (host) => host.renderArtifactsSection(),
          payloadKeys: ['artifacts'],
          blockers: [(host) => host.getArtifactsBlockers()],
        },
        {
          id: 'data.home_storage',
          render: (host) => host.renderHomeStorageSection(),
          payloadKeys: ['home_storage'],
        },
      ],
    },
  ],
  access: [
    {
      id: 'signin',
      label: 'Sign-in',
      sections: [
        {
          id: 'auth.access',
          render: (host) => host.renderAuthAccessSection(),
          payloadKeys: [
            'server.auth.user_access_mode',
            'server.auth.default_user_role',
            'server.auth.allow_self_service_merge',
          ],
          onFlagsChanged: (host, customDefaultRoleTurnedOn) => {
            if (customDefaultRoleTurnedOn) {
              void host.refreshDefaultUserRoles();
            }
          },
        },
        {
          id: 'auth.admin_emails',
          render: (host) => host.renderAdminEmailsSection(),
          payloadKeys: ['server.hub.admin_emails'],
        },
        {
          id: 'auth.oauth',
          render: (host) => host.renderAuthOAuthSection(),
          payloadKeys: ['server.oauth'],
        },
        {
          id: 'auth.dev',
          render: (host) => host.renderAuthDevSection(),
          payloadKeys: [
            'server.auth.dev_mode',
            'server.auth.dev_token',
            'server.auth.authorized_domains',
          ],
        },
        {
          id: 'auth.federation_link',
          render: (host) => host.renderFederationLinkCard(),
          payloadKeys: [],
        },
      ],
    },
    {
      id: 'agent-access',
      label: 'Agent & Broker Access',
      sections: [
        {
          id: 'general.agent_secrets',
          render: (host) => host.renderAgentSecretsSection(),
          payloadKeys: ['agent_secrets'],
        },
        {
          id: 'hub.cross_project_messaging',
          render: (host) => host.renderCrossProjectMessagingSection(),
          payloadKeys: [],
          loads: [(host) => host.loadMessagingSettings()],
        },
        {
          id: 'general.broker_policy',
          render: (host) => host.renderBrokerPolicySection(),
          payloadKeys: ['broker_policy'],
        },
      ],
    },
    {
      id: 'gcp-identity',
      label: 'GCP Identity',
      sections: [
        {
          id: 'gcp.iam',
          render: (host) => host.renderGcpIamSection(),
          payloadKeys: ['server.hub.gcp_iam_check_mode', 'server.hub.gcp_iam_deny_unknown_policy'],
        },
        {
          id: 'gcp.quota',
          render: (host) => host.renderGcpQuotaSection(),
          payloadKeys: [],
        },
      ],
    },
  ],
  operations: [
    {
      id: 'lifecycle',
      label: 'Lifecycle & Retention',
      sections: [
        {
          id: 'hub.lifecycle',
          render: (host) => host.renderAgentLifecycleSection(),
          payloadKeys: LIFECYCLE_PAYLOAD_KEYS,
          blockers: [(host): ServerConfigBlocker[] => host.getAutoShutoffBlockers()],
          loads: [(host): Promise<void> => host.loadHubProjects()],
          onFlagsChanged: (host): void => {
            host.handleAutoShutoffFlagChanged();
          },
        },
        {
          id: 'hub.chat_retention',
          render: (host) => host.renderChatRetentionSection(),
          payloadKeys: [],
        },
        {
          id: 'hub.decision_retention',
          render: (host) => host.renderDecisionRetentionSection(),
          payloadKeys: [],
        },
      ],
    },
    {
      id: 'observability',
      label: 'Observability',
      sections: [
        {
          id: 'telemetry.cloud',
          render: (host) => host.renderTelemetryCloudSection(),
          payloadKeys: ['telemetry.cloud'],
        },
        {
          id: 'telemetry.hub',
          render: (host) => host.renderTelemetryHubSection(),
          payloadKeys: ['telemetry.hub'],
        },
        {
          id: 'hub.observability',
          render: (host) => host.renderHubObservabilitySection(),
          payloadKeys: ['server.hub.observability'],
        },
      ],
    },
    {
      id: 'experiments',
      label: 'Experiments',
      visible: (host) => host.canUpdateExperiments,
      ownSave: true,
      sections: [
        {
          id: 'experiments',
          render: (host) => host.renderExperimentsSection(),
          payloadKeys: [],
        },
      ],
    },
  ],
};

/** Union of all payloadKeys and bannerKeys across every scope in SERVER_CONFIG_LAYOUT. */
function allLayoutBannerKeys(): string[] {
  const keys: string[] = [];
  for (const tabs of Object.values(SERVER_CONFIG_LAYOUT)) {
    for (const tab of tabs) {
      for (const sec of tab.sections) {
        for (const k of sec.payloadKeys) keys.push(k);
        if (sec.bannerKeys) {
          for (const k of sec.bannerKeys) keys.push(k);
        }
      }
    }
  }
  return keys;
}

@customElement('scion-page-admin-server-config')
export class ScionPageAdminServerConfig extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  /** Page data from the router (provides current user id for admin-status lookup). */
  @property({ type: Object }) pageData?: PageData;

  /** Page scope controlling which tabs, sections, saves, blockers and loads apply. */
  protected readonly scope: ServerConfigScope = 'configuration';

  /** Re-renders absolute times when the display timezone changes. */
  readonly _zone = new DisplayZoneController(this);

  @state() protected adminStatus: AdminStatus | null = null;
  @state() private loading = true;
  @state() private saving = false;
  @state() private error: string | null = null;
  @state() private successMessage: string | null = null;
  @state() private activeTab = 'general';
  @state() private reloadResult: ReloadResult | null = null;

  // ── Read-only server build info ──
  @state() private scionVersion = '';
  @state() private scionCommit = '';
  @state() private scionBuildTime = '';

  /**
   * Running version and effective channel from GET
   * /api/v1/admin/maintenance/update-status, or null when it is not loaded.
   * Updates are managed on the Maintenance page only; this page shows them.
   */
  @state() private updateStatus: UpdateStatus | null = null;

  // ── Form state (mirrors settings.yaml) ──

  // General
  @state() private activeProfile = '';
  @state() private defaultTemplate = '';
  @state() private defaultHarnessConfig = '';
  @state() private harnessConfigSelection = '';
  @state() private customHarnessConfig = '';
  @state() private defaultHarnessAuth = '';
  @state() private harnessConfigs: HarnessConfigEntry[] = [];
  @state() private imageRegistry = '';
  @state() private workspacePath = '';

  // Default agent limits
  @state() private defaultMaxTurns = 0;
  @state() private defaultMaxModelCalls = 0;
  @state() private defaultMaxDuration = '';
  // Hub agent limit ceilings (DB-only agent_limits section; 0/empty = no ceiling)
  @state() private agentLimitMaxTurns = 0;
  @state() private agentLimitMaxModelCalls = 0;
  @state() private agentLimitMaxDuration = '';
  private loadedAgentLimitMaxTurns = 0;
  private loadedAgentLimitMaxModelCalls = 0;
  private loadedAgentLimitMaxDuration = '';
  // Hub live agent home storage override (DB-only home_storage section)
  @state() private homeStorageHomes = '';
  @state() private homeStorageLeaf = '';
  @state() private homeStorageStopGraceSeconds = 0;
  @state() private homeStorageTerminationWaitSeconds = 0;
  @state() private homeStorageSkeletonMaxBytes = 0;
  @state() private projectStorageHomesEligibility: {
    eligible: boolean;
    experiment_enabled: boolean;
  } | null = null;
  private loadedHomeStorageHomes = '';
  private loadedHomeStorageLeaf = '';
  private loadedHomeStorageStopGraceSeconds = 0;
  private loadedHomeStorageTerminationWaitSeconds = 0;
  private loadedHomeStorageSkeletonMaxBytes = 0;
  @state() private defaultResCpuReq = '';
  @state() private defaultResMemReq = '';
  @state() private defaultResCpuLim = '';
  @state() private defaultResMemLim = '';
  @state() private defaultResDisk = '';

  // Default agent model settings
  @state() private defaultModel = '';
  @state() private defaultModelSelection:
    | ''
    | 'auto'
    | 'small'
    | 'medium'
    | 'large'
    | 'extra-large'
    | 'other' = '';
  @state() private defaultCustomModelId = '';
  @state() private defaultThinkingLevel: number | null = null;

  // Agent authorization
  @state() private defaultMaxAgentRole = '';
  @state() private defaultAgentRole = '';
  @state() private defaultInstallationAgentRole = '';
  @state() private defaultRuntimeBroker = '';
  // The loaded default runtime broker (as shown, see
  // normalizeDefaultRuntimeBroker); a save sends the key only when the
  // form value differs from it.
  private loadedDefaultRuntimeBroker = '';
  @state() private runtimeBrokers: RuntimeBroker[] = [];
  @state() private runtimeBrokersLoaded = false;
  // Agent container timezone (agent_defaults.default_timezone). Empty means UTC.
  @state() private defaultTimezone = '';

  private get defaultTimezoneInvalid(): boolean {
    return this.defaultTimezone !== '' && !isValidTimeZone(this.defaultTimezone);
  }

  // Default GCP identity (hub-wide fallback)
  @state() private defaultGCPIdentityMode = '';
  @state() private defaultGCPIdentitySAID = '';
  /** Account as loaded from the server; used to detect admin edits. */
  private loadedGCPIdentitySAID = '';
  @state() private hubGCPServiceAccounts: GCPServiceAccount[] = [];

  // Agent defaults sub-tab
  @state() private agentDefaultsTab: AgentDefaultsTab = 'general';

  // Project defaults
  @state() private scratchpadEnabled = true;
  @state() private scratchpadApiAvailable = true;
  @state() private scratchpadLoading = false;
  @state() private projectDefaultsRevision: number | null = null;
  @state() private scratchpadError: string | null = null;
  @state() private scratchpadConflict: ConflictInfo | null = null;

  // Server
  @state() private serverMode = '';
  @state() private logLevel = '';

  // Hub Server
  @state() private hubPort = 0;
  @state() private hubHost = '';
  @state() private hubPublicUrl = '';
  @state() private hubMonitoringDashboardUrl = '';
  /**
   * The monitoring dashboard URL as loaded, and whether the user edited the
   * field: a save sends the key only when it was edited and changed, so an
   * untouched form never writes (or materialises) it.
   */
  private loadedMonitoringDashboardUrl = '';
  private monitoringDashboardUrlTouched = false;
  @state() private hubReadTimeout = '';
  @state() private hubWriteTimeout = '';
  @state() private hubAdminEmails = '';
  @state() private hubSoftDeleteRetention = '';
  @state() private hubSoftDeleteRetainFiles = false;
  private loadedHubSoftDeleteRetainFiles = false;
  @state() private hubAutoSuspendStalled = false;
  private loadedHubAutoSuspendStalled = false;
  @state() private hubStalledThreshold = '';
  @state() private hubAutoSuspendIdle = false;
  private loadedHubAutoSuspendIdle = false;
  @state() private hubIdleSuspendAfter = '';
  // Automatic end-of-day agent shut-off (server.hub.auto_shutoff_*, lifecycle section).
  // Sent only when changed from loaded values so untouched carried-forward values
  // never interfere with unrelated lifecycle saves.
  @state() private hubAutoShutoffEnabled = false;
  private loadedHubAutoShutoffEnabled = false;
  @state() private hubAutoShutoffTime = '';
  private loadedHubAutoShutoffTime = '';
  @state() private hubAutoShutoffTimezone = '';
  private loadedHubAutoShutoffTimezone = '';
  @state() private hubAutoShutoffExemptProjects: string[] = [];
  private loadedHubAutoShutoffExemptProjects: string[] = [];
  @state() private availableProjects: HubProjectSummary[] = [];
  @state() private availableProjectsLoaded = false;
  @state() private availableProjectsTruncated = false;
  @state() private availableProjectsError: string | null = null;

  private get autoShutoffDirty(): boolean {
    return (
      this.hubAutoShutoffEnabled !== this.loadedHubAutoShutoffEnabled ||
      this.hubAutoShutoffTime !== this.loadedHubAutoShutoffTime ||
      this.hubAutoShutoffTimezone !== this.loadedHubAutoShutoffTimezone ||
      !sameStringList(this.hubAutoShutoffExemptProjects, this.loadedHubAutoShutoffExemptProjects)
    );
  }

  private get autoShutoffTimeError(): string | null {
    const value = this.hubAutoShutoffTime;
    if (value === '') {
      if (this.hubAutoShutoffEnabled) {
        return 'End-of-day shut-off time is required when automatic shut-off is enabled.';
      }
      return null;
    }
    if (!AUTO_SHUTOFF_TIME_RE.test(value)) {
      return 'Must be a valid 24-hour time in HH:MM format (00:00 to 23:59).';
    }
    return null;
  }

  private get autoShutoffTimezoneError(): string | null {
    const value = this.hubAutoShutoffTimezone;
    if (value === '') {
      if (this.hubAutoShutoffEnabled) {
        return 'End-of-day shut-off timezone is required when automatic shut-off is enabled.';
      }
      return null;
    }
    if (!isValidAutoShutoffTimezone(value)) {
      return `"${value}" is not a recognized portable IANA timezone (e.g. America/Edmonton, UTC).`;
    }
    return null;
  }
  // Agent start timing (server.hub.start_*, lifecycle section;
  // ptone/scion#3925). "" is unset: the hub's coded default applies.
  @state() private hubStartTimings: Record<StartTimingKey, string> = emptyStartTimings();
  // The start timings as loaded: the settings.yaml save sends only the
  // ones that differ (buildFilePayload).
  private loadedStartTimings: Record<StartTimingKey, string> = emptyStartTimings();
  @state() private hubGcpIamCheckMode = 'off';
  @state() private hubGcpIamDenyUnknownPolicy = 'fail-open';
  /** The GCP permission-check values as loaded, so a save sends only a changed key. */
  private loadedGcpIamCheckMode = 'off';
  private loadedGcpIamDenyUnknownPolicy = 'fail-open';

  // Runtime Broker
  @state() private brokerEnabled = false;
  @state() private brokerPort = 0;
  @state() private brokerHost = '';
  @state() private brokerHubEndpoint = '';
  @state() private brokerContainerHubEndpoint = '';
  @state() private brokerName = '';
  @state() private brokerNickname = '';
  @state() private brokerAutoProvide = true; // absent means on
  private loadedBrokerAutoProvide = true;
  @state() private brokerInstances: V1RuntimeBrokerInstanceConfig[] = [];
  private loadedBrokerInstances: V1RuntimeBrokerInstanceConfig[] = [];
  @state() private brokerInstancesTouched = false;
  private brokerInstanceRowIds: number[] = [];
  private loadedBrokerInstanceRowIds = new Set<number>();
  private nextBrokerInstanceRowId = 1;
  private brokerInstanceNodeSelectorRows = new Map<number, Array<[string, string]>>();

  // Database
  @state() private dbDriver = '';
  @state() private dbUrl = '';

  // Auth
  @state() private authDevMode = false;
  @state() private authDevToken = '';
  @state() private authAuthorizedDomains = '';
  @state() private authUserAccessMode = 'open';
  private loadedAuthUserAccessMode = 'open';
  @state() private authDefaultUserRole = 'member';
  private loadedAuthDefaultUserRole = 'member';
  @state() private authAllowSelfServiceMerge: boolean | null = null;
  private loadedAuthAllowSelfServiceMerge: boolean | null = null;
  @state() private defaultUserRoleWarning: DefaultUserRoleWarning | null = null;
  @state() private eligibleDefaultRoles: EligibleDefaultRole[] = [];
  @state() private ineligibleDefaultRoles: IneligibleDefaultRole[] = [];
  private customDefaultRoleFlagEnabled = false;
  private autoShutoffFlagEnabled = false;

  // Storage
  @state() private storageProvider = '';
  @state() private storageBucket = '';
  @state() private storageLocalPath = '';
  @state() private storageRegion = '';
  @state() private storageEndpoint = '';
  @state() private storageForcePathStyle = false;

  // Secrets
  @state() private secretsBackend = '';
  @state() private secretsGCPProjectId = '';
  @state() private secretsGCPReplicationLocations = '';

  // Tri-state switches (ptone/scion#3724, ptone/scion#3913): null means the
  // key is unset (GET left it out), so the hub's default applies. Each has a
  // loaded copy; a save sends a switch only when it differs from the loaded
  // value, as null when the user chose "Use default". An untouched unset
  // switch is therefore never written as an explicit false.

  // Auto-expose ports
  @state() private autoExposePortsEnabled: boolean | null = null;
  private loadedAutoExposePortsEnabled: boolean | null = null;

  // Quotas (unset means enforced)
  @state() private enforceBrokerQuotas: boolean | null = null;
  private loadedEnforceBrokerQuotas: boolean | null = null;

  // Agent Secrets (unset means permissive)
  @state() private agentSecretsUserScopeOnly: boolean | null = null;
  private loadedAgentSecretsUserScopeOnly: boolean | null = null;

  // Runtime Broker Policy (unset means permissive)
  @state() private brokerPolicyAdminManagedOnly: boolean | null = null;
  private loadedBrokerPolicyAdminManagedOnly: boolean | null = null;

  // Telemetry
  @state() private telemetryEnabled: boolean | null = null;
  private loadedTelemetryEnabled: boolean | null = null;
  @state() private telemetryEnforced = false;
  private loadedTelemetryEnforced = false;
  @state() private telemetryEnforcedWarning = '';
  @state() private telemetryTrajectoryAllowProjectOptOut = true;
  private loadedTelemetryTrajectoryAllowProjectOptOut = true;
  @state() private telemetryCloudEnabled: boolean | null = null;
  private loadedTelemetryCloudEnabled: boolean | null = null;
  @state() private telemetryCloudEndpoint = '';
  @state() private telemetryCloudProtocol = '';
  @state() private telemetryCloudProvider = '';
  @state() private telemetryCloudGcpProjectId = '';
  @state() private telemetryCloudCloudLogging: boolean | null = null;
  private loadedTelemetryCloudCloudLogging: boolean | null = null;
  @state() private telemetryHubEnabled: boolean | null = null;
  private loadedTelemetryHubEnabled: boolean | null = null;
  @state() private telemetryHubReportInterval = '';

  // Message Broker
  @state() private messageBrokerEnabled = false;
  @state() private messageBrokerType = '';

  // Native Chat — default ON, matching the server's absent-means-enabled rule.
  @state() private nativeChatEnabled = true;
  private loadedNativeChatEnabled = true;

  // MCP Server (server.mcp.*) — host/port are Layer-0; hub_endpoint is never API-writable.
  @state() private mcpEnabled = false;
  @state() private mcpHost = '';
  @state() private mcpPort: number | null = null;
  @state() private mcpPath = '';
  @state() private mcpPublicUrl = '';
  @state() private mcpAllowedOrigins = '';
  @state() private mcpMaxStreamsPerPrincipal = '';
  @state() private mcpStreamWait = '';
  @state() private mcpStaticClients: MCPStaticClientDraft[] = [];
  private loadedMcpEnabled = false;
  private loadedMcpPath = '';
  private loadedMcpPublicUrl = '';
  private loadedMcpAllowedOrigins = '';
  private loadedMcpMaxStreamsPerPrincipal = '';
  private loadedMcpStreamWait = '';
  private loadedMcpStaticClientsJson = '[]';
  /**
   * The Layer-0 / file-only part of the save payload as built right after
   * the form was populated. A workstation save sends only the leaves that
   * differ from it (see buildLayer0Payload), so an untouched form sends no
   * Layer-0 leaves, whatever defaults the form filled in.
   */
  private layer0Snapshot: Record<string, unknown> = {};
  /**
   * DB-tier (and workstation) Layer-1 payload as loaded, and each section's
   * revision at load (ptone/scion#3922): a save sends only the sections the
   * user changed, each guarded by its revision. null in the file tier.
   */
  private layer1Baseline: Record<string, unknown> | null = null;
  private loadedRevisions: Record<string, number> = {};

  // Cross-project agent messaging (from admin/messaging API, not server-config)
  @state() private crossProjectMessagingEnabled = false;
  @state() private crossProjectMessagingRevision = 0;
  @state() private crossProjectMessagingLoading = false;
  @state() private crossProjectMessagingError: string | null = null;
  @state() private crossProjectMessagingSuccess: string | null = null;

  // GCP Identity Quota
  @state() private gcpQuotaLoading = false;
  @state() private gcpQuotaData: GCPQuotaSummary | null = null;

  // Runtimes, Profiles & Harness Configs
  @state() private runtimes: Record<string, V1RuntimeConfig> = {};
  // The runtimes as loaded. A save sends null for each key the form
  // removed from a loaded entry, because the hub keeps a key a sent entry
  // leaves out (ptone/scion#6580).
  private loadedRuntimes: Record<string, V1RuntimeConfig> = {};
  @state() private profiles: Record<string, V1ProfileConfig> = {};
  @state() private harnessConfigsMap: Record<string, unknown> = {};
  @state() private harnessConfigsRaw: Record<string, string> = {};
  @state() private newRuntimeName = '';
  @state() private newProfileName = '';
  @state() private newHarnessConfigName = '';
  @state() private harnessConfigErrors: Record<string, string> = {};

  // Keep raw data for sections we don't fully edit
  private rawConfig: ServerConfigResponse | null = null;

  // ── Settings-DB metadata (DB-backed hubs, any driver) ──
  @state() private envOverrides: string[] = [];
  @state() private envValues: Record<string, EnvKeyValue> = {};
  @state() private runningValues: Record<string, RunningKeyValue> = {};
  @state() private publicUrlStatus: PublicURLStatus | null = null;
  /** Stored server.hub.content_url and its status; read-only here (ptone/scion#7107). */
  @state() private hubContentUrl = '';
  @state() private contentUrlStatus: ContentURLStatus | null = null;
  @state() private imageRegistryProvenance: ImageRegistryProvenance | null = null;
  @state() private observabilityExport: HubObservabilityExport | null = null;

  // ── Hub observability export switches (ptone/scion#4914) ──
  // null = unset (the earlier rule applies). Sent only when changed.
  @state() private hubMetricsEnabled: boolean | null = null;
  @state() private hubTracingEnabled: boolean | null = null;
  private loadedHubMetricsEnabled: boolean | null = null;
  private loadedHubTracingEnabled: boolean | null = null;

  // ── Hub uploads (server.hub.uploads, ptone/scion#9619 & #8654) ──
  // Empty string = unset (hub default). Sent only when changed; cleared = null.
  @state() private hubUploads: Record<HubUploadFieldKey, string> = emptyHubUploads();
  private loadedHubUploads: Record<HubUploadFieldKey, string> = emptyHubUploads();

  // ── Hub artifacts (DB-only Layer-1 section `artifacts`) ──
  // Empty string = unset (compiled default). Sent only when changed; cleared = null.
  @state() private artifactsSettings: Record<ArtifactFieldKey, string> = emptyArtifactsSettings();
  private loadedArtifactsSettings: Record<ArtifactFieldKey, string> = emptyArtifactsSettings();
  @state() private sectionMetadata: Record<string, SectionMetadataInfo> | null = null;
  @state() private ignoredKeysNotice: string[] | null = null;
  // Warnings the last save returned (accepted values worth a look, such
  // as a memory value without a unit).
  @state() private saveWarningsNotice: string[] | null = null;
  @state() private supersededKeys: Record<string, SupersededKeyInfo[]> | null = null;
  @state() private resetConfirmSection: string | null = null;
  @state() private resettingSection = false;

  // ── Structured save errors (§3.6) ──
  // Validation entries from a failed save, each mapped to a koanf key when
  // the server named a field (ptone/scion#3923).
  @state() private validationErrors: SettingsFieldError[] | null = null;
  @state() private conflictInfo: ConflictInfo | null = null;
  @state() private safetyNetKeys: string[] | null = null;

  // ── Layer-aware rendering state ──
  private settingsTier: 'db' | 'file' = 'file';
  private layer0Editable = false;
  private layer1Keys: Set<string> = new Set(STATIC_LAYER1_KEYS);
  // Settings section -> koanf paths from the schema endpoint, used to map a
  // validation error's section-relative path to a form field.
  private sectionKoanfPaths: Record<string, string[]> | undefined;
  private envKeys: Set<string> = new Set();

  static override styles = css`
    ${keyboardSafeDialogStyles}
    ${autoResizeTextareaStyles}

    ${settingsErrorStyles}
    ${envBadgeStyles}
    ${readOnlyFieldStyles}

    :host {
      display: block;
    }

    .header {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      margin-bottom: 1.5rem;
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

    .header-description {
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
      margin: 0 0 1.5rem 0;
    }

    sl-tab-group {
      --indicator-color: var(--scion-primary, #3b82f6);
    }

    sl-tab-group::part(base) {
      background: transparent;
    }

    sl-tab::part(base) {
      font-size: 0.875rem;
      color: var(--scion-text-muted, #64748b);
      padding: 0.75rem 1rem;
    }

    sl-tab::part(base):hover {
      color: var(--scion-text, #1e293b);
    }

    sl-tab[active]::part(base) {
      color: var(--scion-primary, #3b82f6);
    }

    sl-tab-panel::part(base) {
      padding: 1.5rem 0;
    }

    .section {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.5rem;
      margin-bottom: 1.5rem;
    }

    .section-title {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0 0 1rem 0;
      padding-bottom: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    .runtime-card {
      margin-bottom: 1rem;
    }

    .runtime-card::part(base) {
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
    }

    .runtime-card::part(header) {
      padding: 0.75rem 1rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      background: rgba(0, 0, 0, 0.02);
    }

    .add-entry-row {
      display: flex;
      gap: 0.5rem;
      align-items: center;
      margin-top: 0.5rem;
    }

    .add-entry-row sl-input {
      flex: 1;
      max-width: 20rem;
    }

    .form-grid {
      display: grid;
      grid-template-columns: 1fr 1fr;
      gap: 1rem;
    }

    @media (max-width: 768px) {
      .form-grid {
        grid-template-columns: 1fr;
      }
    }

    .form-field {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .form-field.full-width {
      grid-column: 1 / -1;
    }

    .form-field label {
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text, #1e293b);
    }

    .form-field .hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    .default-user-role-help p,
    .default-user-role-help ul {
      margin: 0 0 0.375rem 0;
    }

    .default-user-role-help ul {
      padding-left: 1.25rem;
    }

    .agent-defaults-tabs sl-tab-group {
      --indicator-color: var(--scion-primary, #3b82f6);
    }

    .agent-defaults-tabs sl-tab::part(base) {
      font-size: 0.8125rem;
      padding: 0.5rem 0.75rem;
    }

    .agent-defaults-tabs sl-tab-panel::part(base) {
      padding: 1rem 0 0 0;
    }

    .version-info {
      display: flex;
      flex-wrap: wrap;
      gap: 1.5rem;
    }

    .version-item {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
    }

    .start-timings,
    .auto-shutoff {
      margin-top: 1.25rem;
    }

    .start-timings .subsection-label,
    .auto-shutoff .subsection-label {
      display: block;
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
    }

    .auto-shutoff .form-grid {
      margin-top: 0.75rem;
    }

    .exempt-projects-control {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .exempt-projects-picker-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .exempt-projects-picker-row sl-select {
      flex: 1;
    }

    .exempt-projects-tags {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .exempt-projects-load-warning {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .sr-label-control::part(form-control-label) {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .version-label {
      font-size: 0.75rem;
      font-weight: 500;
      color: var(--scion-text-muted, #64748b);
      text-transform: uppercase;
      letter-spacing: 0.025em;
    }

    .version-value {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .version-value code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.8125rem;
      background: var(--scion-bg, #f8fafc);
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .version-summary {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: 0.5rem 1rem;
      margin-bottom: 0.75rem;
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .version-summary a {
      color: var(--sl-color-primary-600, #2563eb);
      text-decoration: none;
    }

    .version-summary a:hover {
      text-decoration: underline;
    }

    sl-input::part(base),
    sl-select::part(combobox),
    sl-textarea::part(base) {
      font-size: 0.875rem;
      border-color: var(--scion-border, #e2e8f0);
      background: var(--scion-surface, #ffffff);
    }

    /* This local override replaces the app-wide --sl-input-font-size-*
       variable with a fixed value, which would otherwise defeat the
       pointer:coarse 16px floor (see pkg/hub/web.go / web/index.html) on
       touch — re-floor it here too, desktop unchanged. */
    @media (pointer: coarse) {
      sl-input::part(base),
      sl-select::part(combobox),
      sl-textarea::part(base) {
        font-size: max(16px, 0.875rem);
      }
    }

    sl-input::part(input),
    sl-textarea::part(textarea) {
      color: var(--scion-text, #1e293b);
    }

    sl-switch {
      --sl-color-primary-600: var(--scion-primary, #3b82f6);
    }

    .actions {
      display: flex;
      align-items: center;
      gap: 1rem;
      padding: 1rem 0;
      border-top: 1px solid var(--scion-border, #e2e8f0);
      margin-top: 1rem;
    }

    .actions sl-button::part(base) {
      font-size: 0.875rem;
    }

    .status-message {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      margin-bottom: 1rem;
    }

    .status-message.success {
      background: var(--scion-success-bg, #dcfce7);
      color: var(--scion-success-text, #166534);
      border: 1px solid var(--scion-success-border, #86efac);
    }

    .status-message.error {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border: 1px solid var(--scion-error-border, #fca5a5);
    }

    .status-message.warning {
      background: var(--scion-warning-bg, #fefce8);
      color: var(--scion-warning-text, #854d0e);
      border: 1px solid var(--scion-warning-border, #fde047);
    }

    .reload-info {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      margin-top: 0.5rem;
    }

    .reload-info .applied {
      color: var(--scion-success-text, #166534);
    }

    .reload-info .restart {
      color: var(--scion-warning-text, #92400e);
    }

    .reload-info .skipped {
      color: var(--scion-warning-text, #92400e);
    }

    .reload-info .skipped ul {
      margin: 0.25rem 0 0;
      padding-left: 1.25rem;
    }

    .loading-container {
      display: flex;
      justify-content: center;
      align-items: center;
      padding: 4rem;
    }

    .masked-value {
      color: var(--scion-text-muted, #64748b);
      font-style: italic;
      font-size: 0.8125rem;
    }

    /* ── Settings-DB: env-override banner ── */

    .env-override-banner {
      margin-bottom: 1.5rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--sl-color-warning-50, #fffbeb);
      border: 1px solid var(--sl-color-warning-200, #fde68a);
      color: var(--sl-color-warning-800, #92400e);
      font-size: 0.875rem;
    }

    .env-override-banner summary {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.75rem 1rem;
      font-weight: 600;
      cursor: pointer;
      list-style: none;
    }

    .env-override-banner summary::-webkit-details-marker {
      display: none;
    }

    .env-override-banner summary .disclosure-arrow {
      font-size: 0.625rem;
      transition: transform 150ms ease;
    }

    .env-override-banner[open] summary .disclosure-arrow {
      transform: rotate(90deg);
    }

    .env-override-banner summary sl-icon {
      font-size: 1rem;
    }

    .env-override-banner-keys {
      padding: 0 1rem 0.75rem;
      font-size: 0.8125rem;
      line-height: 1.8;
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: 0.25rem;
    }

    .env-override-banner-keys code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.75rem;
      background: var(--sl-color-warning-100, #fef3c7);
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm);
    }

    /* ── Settings-DB: section metadata caption ── */

    .section-meta {
      display: flex;
      flex-wrap: wrap;
      gap: 0.75rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      margin-top: -0.5rem;
      margin-bottom: 0.75rem;
    }

    .section-meta-item {
      display: flex;
      align-items: center;
      gap: 0.25rem;
    }

    .section-meta-item sl-icon {
      font-size: 0.75rem;
    }

    /* ── Settings-DB: seeded section caption ── */

    .seeded-caption {
      font-size: 0.8125rem;
      font-style: italic;
      color: var(--scion-text-muted, #64748b);
      margin-top: -0.5rem;
      margin-bottom: 0.75rem;
    }

    /* ── Settings-DB: section header with reset button ── */

    .section-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      margin: 0 0 1rem 0;
      padding-bottom: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    .section-header h3 {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0;
    }

    /* ── Settings-DB: superseded key badge ── */

    .superseded-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: 0.6875rem;
      font-weight: 500;
      color: var(--sl-color-primary-700, #1d4ed8);
      background: var(--sl-color-primary-50, #eff6ff);
      border: 1px solid var(--sl-color-primary-200, #bfdbfe);
      padding: 0.125rem 0.5rem;
      border-radius: 9999px;
      white-space: nowrap;
      cursor: help;
    }

    .superseded-badge sl-icon {
      font-size: 0.75rem;
    }

    /* ── Settings-DB: superseded keys page-top panel ── */

    .superseded-panel {
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--sl-color-primary-50, #eff6ff);
      border: 1px solid var(--sl-color-primary-200, #bfdbfe);
      color: var(--sl-color-primary-800, #1e40af);
      font-size: 0.8125rem;
    }

    .superseded-panel-title {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-weight: 600;
      margin-bottom: 0.5rem;
    }

    .superseded-panel-title sl-icon {
      font-size: 1rem;
    }

    .superseded-panel-list {
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .superseded-panel-list li {
      padding: 0.25rem 0;
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .superseded-panel-list code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.75rem;
      background: var(--sl-color-primary-100, #dbeafe);
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm);
    }

    .superseded-source {
      font-size: 0.6875rem;
      color: var(--sl-color-primary-600, #2563eb);
    }

    /* ── Settings-DB: reset confirm dialog ── */

    .reset-confirm-text {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
      line-height: 1.5;
    }

    /* ── Settings-DB: ignored keys notice ── */

    .ignored-keys-notice {
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--sl-color-neutral-50, #f8fafc);
      border: 1px solid var(--sl-color-neutral-200, #e2e8f0);
      color: var(--sl-color-neutral-700, #334155);
      font-size: 0.8125rem;
      margin-bottom: 1rem;
    }

    .k8s-placement {
      margin-top: 0.75rem;
    }
    .k8s-placement summary {
      cursor: pointer;
      font-weight: 600;
      margin-bottom: 0.5rem;
    }
    .k8s-row {
      display: flex;
      gap: 0.5rem;
      align-items: center;
      margin-bottom: 0.25rem;
    }
    .k8s-row sl-input,
    .k8s-row sl-select {
      flex: 1;
    }

    .field-warning {
      display: block;
      color: var(--sl-color-warning-700, #a16207);
    }

    .save-warnings-notice ul {
      margin: 0.25rem 0 0;
      padding-left: 1.25rem;
    }

    .ignored-keys-notice code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.75rem;
      background: var(--sl-color-neutral-100, #f1f5f9);
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm);
    }

    /* ── Structured error handling (§3.6) ── */

    .conflict-banner {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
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

    .safety-net-notice {
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--sl-color-neutral-50, #f8fafc);
      border: 1px solid var(--sl-color-neutral-200, #e2e8f0);
      color: var(--sl-color-neutral-700, #334155);
      font-size: 0.8125rem;
    }

    .safety-net-notice code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.75rem;
      background: var(--sl-color-neutral-100, #f1f5f9);
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm);
    }

    .validation-errors {
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-error-bg, #fef2f2);
      border: 1px solid var(--scion-error-border, #fca5a5);
      color: var(--scion-error-text, #991b1b);
      font-size: 0.875rem;
    }

    .validation-errors-title {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-weight: 600;
      margin-bottom: 0.5rem;
    }

    .validation-errors-title sl-icon {
      font-size: 1rem;
    }

    .validation-errors-section {
      margin-top: 0.5rem;
    }

    .validation-errors-section-name {
      font-weight: 600;
      font-size: 0.8125rem;
      margin-bottom: 0.25rem;
    }

    .validation-errors-list {
      list-style: none;
      padding: 0;
      margin: 0 0 0 0.5rem;
      font-size: 0.8125rem;
    }

    .validation-errors-list li {
      padding: 0.125rem 0;
    }

    .validation-errors-list li code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.75rem;
      background: rgba(0, 0, 0, 0.05);
      padding: 0.125rem 0.375rem;
      border-radius: var(--scion-radius-sm);
      margin-right: 0.25rem;
    }

    .conflict-banner-sections code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.75rem;
    }

    .conflict-saved {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .conflict-saved ul {
      margin: 0.25rem 0 0;
      padding-left: 1.25rem;
    }

    .conflict-saved code {
      font-family: var(--sl-font-mono, monospace);
      font-size: 0.75rem;
    }
    .moved-notice {
      display: flex;
      align-items: flex-start;
      gap: 0.75rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1.25rem;
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
    }

    .moved-notice sl-icon {
      color: var(--scion-primary, #3b82f6);
      flex-shrink: 0;
      margin-top: 0.15rem;
    }

    .moved-notice-body {
      flex: 1;
    }

    .moved-notice-body ul {
      margin: 0.35rem 0 0;
      padding-left: 1.25rem;
    }

    .moved-notice-body li {
      margin-top: 0.2rem;
    }

    .moved-notice-body a {
      color: var(--scion-primary, #3b82f6);
      text-decoration: none;
      font-weight: 500;
    }

    .moved-notice-body a:hover {
      text-decoration: underline;
    }

    .actions-scope-hint {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      margin-left: 0.25rem;
    }

    .federation-link-card {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 1rem 1.25rem;
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      margin-bottom: 1.5rem;
    }

    .federation-link-card sl-icon {
      font-size: 1.25rem;
      color: var(--scion-primary, #3b82f6);
      flex-shrink: 0;
    }

    .federation-link-card-body {
      flex: 1;
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .federation-link-card-desc {
      margin-top: 0.15rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
    }
  `;

  private get pageMeta(): ServerConfigPageMeta {
    return SERVER_CONFIG_PAGE_META[this.scope];
  }

  private get scopeTabs(): readonly ServerConfigTabDef[] {
    return SERVER_CONFIG_LAYOUT[this.scope];
  }

  private get visibleTabs(): ServerConfigTabDef[] {
    return this.scopeTabs.filter((tab) => !tab.visible || tab.visible(this));
  }

  private get inScopeSections(): ServerConfigSectionDef[] {
    const out: ServerConfigSectionDef[] = [];
    for (const tab of this.scopeTabs) {
      for (const sec of tab.sections) {
        out.push(sec);
      }
    }
    return out;
  }

  private get inScopePayloadKeys(): string[] {
    const keys: string[] = [];
    for (const sec of this.inScopeSections) {
      for (const k of sec.payloadKeys) {
        keys.push(k);
      }
    }
    return keys;
  }

  private get inScopeBannerKeys(): string[] {
    const keys: string[] = [];
    for (const sec of this.inScopeSections) {
      for (const k of sec.payloadKeys) {
        keys.push(k);
      }
      if (sec.bannerKeys) {
        for (const k of sec.bannerKeys) {
          keys.push(k);
        }
      }
    }
    return keys;
  }

  private isKeyInScope(koanfKey: string): boolean {
    const matches = (keys: readonly string[]) =>
      keys.some((k) => koanfKey === k || koanfKey.startsWith(`${k}.`));
    if (matches(this.inScopeBannerKeys)) return true;
    if (this.pageMeta.claimUnownedBannerKeys && !matches(allLayoutBannerKeys())) return true;
    return false;
  }

  private get needsAdminStatus(): boolean {
    return (
      this.pageMeta.showVersionHeader ||
      this.scopeTabs.some(
        (tab) => Boolean(tab.visible) || tab.sections.some((sec) => Boolean(sec.visible))
      )
    );
  }

  private get inScopeBlockers(): ServerConfigBlocker[] {
    const seen = new Set<string>();
    const out: ServerConfigBlocker[] = [];
    for (const sec of this.inScopeSections) {
      if (sec.visible && !sec.visible(this)) continue;
      if (!sec.blockers) continue;
      for (const fn of sec.blockers) {
        for (const blocker of fn(this)) {
          if (seen.has(blocker.id)) continue;
          seen.add(blocker.id);
          out.push(blocker);
        }
      }
    }
    return out;
  }

  /** @internal */
  get canUpdateExperiments(): boolean {
    return canManageExperiments(this.adminStatus);
  }

  /** @internal */
  get isSuperAdmin(): boolean {
    return this.adminStatus?.isSuperAdmin === true;
  }

  private ensureValidActiveTab(): void {
    const tabs = this.visibleTabs;
    if (tabs.length === 0) return;
    if (!tabs.some((t) => t.id === this.activeTab)) {
      this.activeTab = tabs[0].id;
    }
  }

  private readonly onFlagsChanged = (): void => {
    const nowEnabled = isFeatureEnabled(CUSTOM_DEFAULT_USER_ROLE_FLAG);
    const turnedOn = !this.customDefaultRoleFlagEnabled && nowEnabled;
    this.customDefaultRoleFlagEnabled = nowEnabled;
    this.requestUpdate();
    for (const sec of this.inScopeSections) {
      sec.onFlagsChanged?.(this, turnedOn);
    }
  };

  private selectMainTab(tabId: string): void {
    this.activeTab = tabId;
    const group = this.shadowRoot?.querySelector('sl-tab-group[data-main-tabs]') as
      | (HTMLElement & { show?: (panel: string) => void })
      | null;
    group?.show?.(tabId);
  }

  /** @internal */
  handleAutoShutoffFlagChanged(): void {
    const nowEnabled = isFeatureEnabled(AUTO_SHUTOFF_FLAG);
    const turnedOn = !this.autoShutoffFlagEnabled && nowEnabled;
    const turnedOff = this.autoShutoffFlagEnabled && !nowEnabled;
    this.autoShutoffFlagEnabled = nowEnabled;
    if (turnedOn) {
      void this.loadHubProjects();
    } else if (turnedOff) {
      this.hubAutoShutoffEnabled = this.loadedHubAutoShutoffEnabled;
      this.hubAutoShutoffTime = this.loadedHubAutoShutoffTime;
      this.hubAutoShutoffTimezone = this.loadedHubAutoShutoffTimezone;
      this.hubAutoShutoffExemptProjects = [...this.loadedHubAutoShutoffExemptProjects];
    }
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.activeTab = this.visibleTabs[0]?.id ?? 'general';
    this.customDefaultRoleFlagEnabled = isFeatureEnabled(CUSTOM_DEFAULT_USER_ROLE_FLAG);
    this.autoShutoffFlagEnabled = isFeatureEnabled(AUTO_SHUTOFF_FLAG);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFlagsChanged);
    void this.loadConfig();
    this.runScopedLoads();
  }

  private runScopedLoads(): void {
    const ran = new Set<(host: ScionPageAdminServerConfig) => Promise<void>>();
    for (const sec of this.inScopeSections) {
      if (!sec.loads) continue;
      for (const loader of sec.loads) {
        if (ran.has(loader)) continue;
        ran.add(loader);
        void loader(this);
      }
    }
    if (this.pageMeta.showVersionHeader) {
      void this.loadUpdateStatus();
    }
    if (this.needsAdminStatus) {
      void this.loadPermissions();
    }
  }

  private async loadPermissions(): Promise<void> {
    const userId = this.pageData?.user?.id ?? stateManager.getCurrentUserId();
    if (!userId) {
      this.adminStatus = null;
      this.ensureValidActiveTab();
      return;
    }
    try {
      const status = await loadAdminStatus(userId);
      if (!this.isConnected) return;
      this.adminStatus = status;
      this.ensureValidActiveTab();
    } catch {
      if (!this.isConnected) return;
      this.adminStatus = null;
      this.ensureValidActiveTab();
    }
  }

  override updated(changedProperties: PropertyValues): void {
    super.updated(changedProperties);
    if (changedProperties.has('pageData') && this.needsAdminStatus) {
      void this.loadPermissions();
    }
  }

  override disconnectedCallback(): void {
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFlagsChanged);
    super.disconnectedCallback();
  }

  /** @internal */
  async refreshDefaultUserRoles(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/admin/server-config');
      if (!res.ok || !this.isConnected) return;
      const data = (await res.json()) as ServerConfigResponse;
      if (!this.isConnected) return;
      this.defaultUserRoleWarning = data.default_user_role_warning ?? null;
      this.eligibleDefaultRoles = Array.isArray(data.eligible_default_roles)
        ? data.eligible_default_roles
        : [];
      this.ineligibleDefaultRoles = Array.isArray(data.ineligible_default_roles)
        ? data.ineligible_default_roles
        : [];
    } catch {
      // Leave current role lists intact if background refresh fails.
    }
  }

  private async loadConfig(): Promise<void> {
    this.loading = true;
    this.error = null;
    this.ignoredKeysNotice = null;
    this.saveWarningsNotice = null;
    try {
      const promises: Promise<unknown>[] = [
        apiFetch('/api/v1/admin/server-config'),
        this.loadSchemaKeys(),
      ];
      const ranReloadLoads = new Set<(host: ScionPageAdminServerConfig) => Promise<void>>();
      for (const sec of this.inScopeSections) {
        if (!sec.reloadLoads) continue;
        for (const loader of sec.reloadLoads) {
          if (ranReloadLoads.has(loader)) continue;
          ranReloadLoads.add(loader);
          promises.push(loader(this));
        }
      }
      const [res] = (await Promise.all(promises)) as [Response, ...unknown[]];
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to load server configuration');
        return;
      }
      const data = (await res.json()) as ServerConfigResponse;
      this.rawConfig = data;
      this.populateForm(data);
      this.layer0Snapshot = this.buildLayer0Candidate();
      // The baseline is taken after every field is loaded, so an unchanged
      // form compares equal section by section.
      if (this.settingsTier === 'db') {
        this.layer1Baseline = this.buildLayer1Payload();
        this.loadedRevisions = revisionsFromMetadata(data.section_metadata);
      } else {
        this.layer1Baseline = null;
        this.loadedRevisions = {};
      }
    } catch (e) {
      this.error = 'Failed to connect to server';
    } finally {
      this.loading = false;
    }
  }

  /** @internal */
  async loadProjectDefaults(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/admin/project-defaults');
      if (res.status === 501) {
        this.scratchpadApiAvailable = false;
        return;
      }
      if (!res.ok) return;
      const data = (await res.json()) as {
        default_scratchpad?: boolean;
        revision?: number;
      };
      this.scratchpadEnabled = data.default_scratchpad !== false;
      this.projectDefaultsRevision = typeof data.revision === 'number' ? data.revision : null;
      this.scratchpadConflict = null;
      this.scratchpadError = null;
      this.scratchpadApiAvailable = true;
    } catch {
      this.scratchpadApiAvailable = false;
    }
  }

  private async saveScratchpadDefault(enabled: boolean): Promise<void> {
    const previous = this.scratchpadEnabled;
    this.scratchpadEnabled = enabled;
    this.scratchpadLoading = true;
    this.scratchpadError = null;
    this.scratchpadConflict = null;
    try {
      const payload: { default_scratchpad: boolean; expected_revision?: number } = {
        default_scratchpad: enabled,
      };
      if (this.projectDefaultsRevision !== null) {
        payload.expected_revision = this.projectDefaultsRevision;
      }
      const res = await apiFetch('/api/v1/admin/project-defaults', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (!res.ok) {
        this.scratchpadEnabled = previous;
        const err = await readSettingsSaveError(res, {
          sectionKoanfPaths: this.sectionKoanfPaths ?? undefined,
          defaultSection: 'project_defaults',
        });
        if (err.kind === 'conflict') {
          this.scratchpadConflict = {
            message: err.message || 'Project defaults changed concurrently; reload and save again.',
            conflicted: err.conflicted,
            appliedKeys: err.appliedKeys,
            pendingRestart: err.pendingRestart,
            skipped: err.skipped,
          };
          return;
        }
        this.scratchpadError = genericSaveErrorText(
          err,
          `Failed to save project defaults: HTTP ${res.status}`
        );
        return;
      }
      const data = (await res.json()) as {
        default_scratchpad?: boolean;
        revision?: number;
      };
      this.scratchpadEnabled = data.default_scratchpad ?? enabled;
      if (typeof data.revision === 'number') {
        this.projectDefaultsRevision = data.revision;
      }
    } catch {
      this.scratchpadEnabled = previous;
      this.scratchpadError = 'Failed to save project defaults.';
    } finally {
      this.scratchpadLoading = false;
    }
  }

  private async loadSchemaKeys(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/admin/server-config/schema');
      if (!res.ok) return;
      const data = (await res.json()) as {
        sections?: Record<string, { koanf_paths?: string[] }>;
      };
      if (data.sections) {
        const keys = Object.values(data.sections).flatMap((s) => s.koanf_paths ?? []);
        if (keys.length > 0) this.layer1Keys = new Set(keys);
      }
      this.sectionKoanfPaths = sectionPathsFromSchema(data);
    } catch {
      // Fall back to STATIC_LAYER1_KEYS (already the default)
    }
  }

  private populateForm(data: ServerConfigResponse): void {
    // Server build info
    this.scionVersion = data.scion_version || '';
    this.scionCommit = data.scion_commit || '';
    this.scionBuildTime = data.scion_build_time || '';

    // General
    this.activeProfile = data.active_profile || '';
    this.defaultTemplate = data.default_template || '';
    this.defaultHarnessConfig = data.default_harness_config || '';
    this.syncHarnessConfigSelection();
    this.defaultHarnessAuth = data.default_harness_auth || '';
    this.imageRegistry = data.image_registry || '';
    this.workspacePath = data.workspace_path || '';

    // Default agent limits
    this.defaultMaxTurns = data.default_max_turns || 0;
    this.defaultMaxModelCalls = data.default_max_model_calls || 0;
    this.defaultMaxDuration = data.default_max_duration || '';
    // Hub agent limit ceilings
    this.agentLimitMaxTurns = data.agent_limits?.max_turns || 0;
    this.agentLimitMaxModelCalls = data.agent_limits?.max_model_calls || 0;
    this.agentLimitMaxDuration = data.agent_limits?.max_duration || '';
    this.loadedAgentLimitMaxTurns = this.agentLimitMaxTurns;
    this.loadedAgentLimitMaxModelCalls = this.agentLimitMaxModelCalls;
    this.loadedAgentLimitMaxDuration = this.agentLimitMaxDuration;
    // Hub live agent home storage override
    this.homeStorageHomes = data.home_storage?.homes || '';
    this.homeStorageLeaf = data.home_storage?.homes_options?.leaf || '';
    this.homeStorageStopGraceSeconds = data.home_storage?.homes_options?.stop_grace_seconds || 0;
    this.homeStorageTerminationWaitSeconds =
      data.home_storage?.homes_options?.termination_wait_seconds || 0;
    this.homeStorageSkeletonMaxBytes = data.home_storage?.homes_options?.skeleton_max_bytes || 0;
    this.loadedHomeStorageHomes = this.homeStorageHomes;
    this.loadedHomeStorageLeaf = this.homeStorageLeaf;
    this.loadedHomeStorageStopGraceSeconds = this.homeStorageStopGraceSeconds;
    this.loadedHomeStorageTerminationWaitSeconds = this.homeStorageTerminationWaitSeconds;
    this.loadedHomeStorageSkeletonMaxBytes = this.homeStorageSkeletonMaxBytes;
    this.projectStorageHomesEligibility = data.project_storage_homes_eligibility ?? null;
    const defRes = data.default_resources;
    this.defaultResCpuReq = defRes?.requests?.cpu || '';
    this.defaultResMemReq = defRes?.requests?.memory || '';
    this.defaultResCpuLim = defRes?.limits?.cpu || '';
    this.defaultResMemLim = defRes?.limits?.memory || '';
    this.defaultResDisk = defRes?.disk || '';

    // Default model settings
    this.defaultModel = data.default_model || '';
    if (this.defaultModel) {
      const dm = normalizeModelAlias(this.defaultModel);
      if (['auto', 'small', 'medium', 'large', 'extra-large'].includes(dm)) {
        this.defaultModelSelection = dm as 'auto' | 'small' | 'medium' | 'large' | 'extra-large';
        this.defaultCustomModelId = '';
      } else {
        this.defaultModelSelection = 'other';
        this.defaultCustomModelId = this.defaultModel;
      }
    } else {
      this.defaultModelSelection = '';
      this.defaultCustomModelId = '';
    }
    // A stored 0 is not a valid level (the server rejects it); show it as
    // unset so a save sends null instead of failing (ptone/scion#3898).
    this.defaultThinkingLevel = data.default_thinking_level || null;
    this.defaultMaxAgentRole = data.default_max_agent_role || '';
    this.defaultAgentRole = data.default_agent_role || '';
    this.defaultInstallationAgentRole = data.default_installation_agent_role || '';
    this.defaultRuntimeBroker = data.default_runtime_broker || '';
    this.loadedDefaultRuntimeBroker = this.defaultRuntimeBroker;
    this.normalizeDefaultRuntimeBroker();
    this.defaultTimezone = data.default_timezone || '';
    this.defaultGCPIdentityMode = data.default_gcp_identity_mode || '';
    this.defaultGCPIdentitySAID = data.default_gcp_identity_service_account_id || '';
    this.loadedGCPIdentitySAID = this.defaultGCPIdentitySAID;

    // Server. Every field is assigned on each load, from an empty block
    // when GET left one out, so a reload after a save that removed a
    // sub-block shows it as unset instead of the values from before the
    // save (ptone/scion#3724).
    const srv = data.server ?? {};
    this.serverMode = srv.mode || '';
    this.logLevel = srv.log_level || '';

    // Hub
    const hubBlock = srv.hub ?? {};
    this.hubPort = hubBlock.port || 0;
    this.hubHost = hubBlock.host || '';
    this.hubPublicUrl = hubBlock.public_url || '';
    this.hubMonitoringDashboardUrl = hubBlock.monitoring_dashboard_url || '';
    this.hubContentUrl = hubBlock.content_url || '';
    this.loadedMonitoringDashboardUrl = this.hubMonitoringDashboardUrl;
    this.monitoringDashboardUrlTouched = false;
    this.hubReadTimeout = hubBlock.read_timeout || '';
    this.hubWriteTimeout = hubBlock.write_timeout || '';
    this.hubAdminEmails = (hubBlock.admin_emails || []).join(', ');
    this.hubSoftDeleteRetention = hubBlock.soft_delete_retention || '';
    this.hubSoftDeleteRetainFiles = hubBlock.soft_delete_retain_files || false;
    this.loadedHubSoftDeleteRetainFiles = this.hubSoftDeleteRetainFiles;
    this.hubAutoSuspendStalled = hubBlock.auto_suspend_stalled || false;
    this.loadedHubAutoSuspendStalled = this.hubAutoSuspendStalled;
    this.hubStalledThreshold = hubBlock.stalled_threshold || '';
    this.hubAutoSuspendIdle = hubBlock.auto_suspend_idle || false;
    this.loadedHubAutoSuspendIdle = this.hubAutoSuspendIdle;
    this.hubIdleSuspendAfter = hubBlock.idle_suspend_after || '';
    this.hubAutoShutoffEnabled = hubBlock.auto_shutoff_enabled || false;
    this.loadedHubAutoShutoffEnabled = this.hubAutoShutoffEnabled;
    this.hubAutoShutoffTime = hubBlock.auto_shutoff_time || '';
    this.loadedHubAutoShutoffTime = this.hubAutoShutoffTime;
    this.hubAutoShutoffTimezone = hubBlock.auto_shutoff_timezone || '';
    this.loadedHubAutoShutoffTimezone = this.hubAutoShutoffTimezone;
    this.hubAutoShutoffExemptProjects = Array.isArray(hubBlock.auto_shutoff_exempt_projects)
      ? hubBlock.auto_shutoff_exempt_projects.filter((id): id is string => typeof id === 'string')
      : [];
    this.loadedHubAutoShutoffExemptProjects = [...this.hubAutoShutoffExemptProjects];
    this.hubStartTimings = startTimingsFrom(hubBlock);
    this.loadedStartTimings = { ...this.hubStartTimings };
    this.hubGcpIamCheckMode = hubBlock.gcp_iam_check_mode || 'off';
    this.hubGcpIamDenyUnknownPolicy = hubBlock.gcp_iam_deny_unknown_policy || 'fail-open';
    this.loadedGcpIamCheckMode = this.hubGcpIamCheckMode;
    this.loadedGcpIamDenyUnknownPolicy = this.hubGcpIamDenyUnknownPolicy;

    // Broker
    const brokerBlock = srv.broker ?? {};
    this.brokerEnabled = brokerBlock.enabled || false;
    this.brokerPort = brokerBlock.port || 0;
    this.brokerHost = brokerBlock.host || '';
    this.brokerHubEndpoint = brokerBlock.hub_endpoint || '';
    this.brokerContainerHubEndpoint = brokerBlock.container_hub_endpoint || '';
    this.brokerName = brokerBlock.broker_name || '';
    this.brokerNickname = brokerBlock.broker_nickname || '';
    // Absent means on (the server auto-provides when the key is unset).
    this.brokerAutoProvide = brokerBlock.auto_provide ?? true;
    this.loadedBrokerAutoProvide = this.brokerAutoProvide;
    const rawInstances = Array.isArray(brokerBlock.instances)
      ? stripInstanceRemovedStorageOverrides(
          JSON.parse(JSON.stringify(brokerBlock.instances)) as V1RuntimeBrokerInstanceConfig[]
        )
      : [];
    this.brokerInstances = rawInstances;
    this.loadedBrokerInstances = JSON.parse(
      JSON.stringify(rawInstances)
    ) as V1RuntimeBrokerInstanceConfig[];
    this.brokerInstancesTouched = false;
    this.brokerInstanceNodeSelectorRows.clear();
    this.brokerInstanceRowIds = rawInstances.map(() => this.nextBrokerInstanceRowId++);
    this.loadedBrokerInstanceRowIds = new Set(this.brokerInstanceRowIds);

    // Database
    const dbBlock = srv.database ?? {};
    this.dbDriver = dbBlock.driver || '';
    this.dbUrl = dbBlock.url || '';

    // Auth
    const authBlock = srv.auth ?? {};
    this.authDevMode = authBlock.dev_mode || false;
    this.authDevToken = authBlock.dev_token || '';
    this.authAuthorizedDomains = (authBlock.authorized_domains || []).join(', ');
    this.authUserAccessMode = authBlock.user_access_mode || 'open';
    this.loadedAuthUserAccessMode = this.authUserAccessMode;
    this.authDefaultUserRole = authBlock.default_user_role || 'member';
    this.loadedAuthDefaultUserRole = this.authDefaultUserRole;
    this.authAllowSelfServiceMerge =
      typeof authBlock.allow_self_service_merge === 'boolean'
        ? authBlock.allow_self_service_merge
        : null;
    this.loadedAuthAllowSelfServiceMerge = this.authAllowSelfServiceMerge;
    this.defaultUserRoleWarning = data.default_user_role_warning ?? null;
    this.eligibleDefaultRoles = Array.isArray(data.eligible_default_roles)
      ? data.eligible_default_roles
      : [];
    this.ineligibleDefaultRoles = Array.isArray(data.ineligible_default_roles)
      ? data.ineligible_default_roles
      : [];

    // Storage
    const storageBlock = srv.storage ?? {};
    this.storageProvider = storageBlock.provider || '';
    this.storageBucket = storageBlock.bucket || '';
    this.storageLocalPath = storageBlock.local_path || '';
    this.storageRegion = storageBlock.region || '';
    this.storageEndpoint = storageBlock.endpoint || '';
    this.storageForcePathStyle = storageBlock.force_path_style || false;

    // Secrets
    const secretsBlock = srv.secrets ?? {};
    this.secretsBackend = secretsBlock.backend || '';
    this.secretsGCPProjectId = secretsBlock.gcp_project_id || '';
    this.secretsGCPReplicationLocations = (secretsBlock.gcp_replication_locations || []).join(', ');

    // Message Broker
    const mbBlock = srv.message_broker ?? {};
    this.messageBrokerEnabled = mbBlock.enabled || false;
    this.messageBrokerType = mbBlock.type || '';

    // Native Chat — an absent section or an absent key means enabled.
    this.nativeChatEnabled = srv.native_chat?.enabled ?? true;
    this.loadedNativeChatEnabled = this.nativeChatEnabled;

    // MCP Server (host/port Layer-0; hub_endpoint is never API-writable).
    const mcpBlock = srv.mcp ?? {};
    this.mcpEnabled = mcpBlock.enabled || false;
    this.mcpHost = mcpBlock.host || '';
    this.mcpPort = mcpBlock.port || null;
    this.mcpPath = mcpBlock.path || '';
    this.mcpPublicUrl = mcpBlock.public_url || '';
    this.mcpAllowedOrigins = (mcpBlock.allowed_origins || []).join('\n');
    this.mcpMaxStreamsPerPrincipal =
      mcpBlock.max_streams_per_principal !== undefined && mcpBlock.max_streams_per_principal !== 0
        ? String(mcpBlock.max_streams_per_principal)
        : '';
    this.mcpStreamWait = mcpBlock.stream_wait || '';
    this.mcpStaticClients = (mcpBlock.oauth?.static_clients || []).map((c) => ({
      client_id: c.client_id || '',
      client_name: c.client_name || '',
      redirect_uris_text: (c.redirect_uris || []).join('\n'),
      allowed_scopes: [...(c.allowed_scopes || [])],
    }));
    this.loadedMcpEnabled = this.mcpEnabled;
    this.loadedMcpPath = this.mcpPath;
    this.loadedMcpPublicUrl = this.mcpPublicUrl;
    this.loadedMcpAllowedOrigins = this.mcpAllowedOrigins;
    this.loadedMcpMaxStreamsPerPrincipal = this.mcpMaxStreamsPerPrincipal;
    this.loadedMcpStreamWait = this.mcpStreamWait;
    this.loadedMcpStaticClientsJson = JSON.stringify(this.serializeMcpStaticClients());

    // Telemetry
    const tel = data.telemetry;
    this.telemetryEnabled = tel?.enabled ?? null;
    this.telemetryEnforced = tel?.enforced === true;
    this.telemetryEnforcedWarning = data.telemetry_enforced_warning || '';
    this.telemetryTrajectoryAllowProjectOptOut = tel?.trajectory?.allow_project_opt_out ?? true;
    this.telemetryCloudEnabled = tel?.cloud?.enabled ?? null;
    this.telemetryCloudEndpoint = tel?.cloud?.endpoint || '';
    this.telemetryCloudProtocol = tel?.cloud?.protocol || '';
    this.telemetryCloudProvider = tel?.cloud?.provider || '';
    this.telemetryCloudGcpProjectId = tel?.cloud?.gcp_project_id || '';
    this.telemetryCloudCloudLogging = tel?.cloud?.cloud_logging ?? null;
    this.telemetryHubEnabled = tel?.hub?.enabled ?? null;
    this.telemetryHubReportInterval = tel?.hub?.report_interval || '';
    this.loadedTelemetryEnabled = this.telemetryEnabled;
    // When telemetry_enforced_warning is present, the DB row carries an
    // invalid stored enforced=true (e.g. with enabled=false). Treat loaded as
    // true so leaving the switch unchecked while enabling telemetry sends
    // enforced:false and clears the stray flag instead of silently arming it.
    this.loadedTelemetryEnforced = this.telemetryEnforced || Boolean(this.telemetryEnforcedWarning);
    this.loadedTelemetryTrajectoryAllowProjectOptOut = this.telemetryTrajectoryAllowProjectOptOut;
    this.loadedTelemetryCloudEnabled = this.telemetryCloudEnabled;
    this.loadedTelemetryCloudCloudLogging = this.telemetryCloudCloudLogging;
    this.loadedTelemetryHubEnabled = this.telemetryHubEnabled;

    // Auto-expose ports
    this.autoExposePortsEnabled = data.auto_expose_ports?.enabled ?? null;
    this.loadedAutoExposePortsEnabled = this.autoExposePortsEnabled;

    // Quotas — absent means enforced (fail-safe default).
    this.enforceBrokerQuotas = data.quotas?.enforce_broker_quotas ?? null;
    this.loadedEnforceBrokerQuotas = this.enforceBrokerQuotas;

    // Agent Secrets — absent means permissive (agents may write project scope).
    this.agentSecretsUserScopeOnly = data.agent_secrets?.user_scope_only ?? null;
    this.loadedAgentSecretsUserScopeOnly = this.agentSecretsUserScopeOnly;

    // Runtime Broker Policy — absent means permissive (members may register brokers).
    this.brokerPolicyAdminManagedOnly = data.broker_policy?.admin_managed_only ?? null;
    this.loadedBrokerPolicyAdminManagedOnly = this.brokerPolicyAdminManagedOnly;

    // Hub observability export switches — absent means unset.
    const obs = data.server?.hub?.observability;
    this.hubMetricsEnabled = obs?.metrics_enabled ?? null;
    this.hubTracingEnabled = obs?.tracing_enabled ?? null;
    this.loadedHubMetricsEnabled = this.hubMetricsEnabled;
    this.loadedHubTracingEnabled = this.hubTracingEnabled;

    // Hub uploads — absent means unset (hub default).
    this.hubUploads = hubUploadsFrom(data.server?.hub?.uploads);
    this.loadedHubUploads = { ...this.hubUploads };

    // Hub artifacts (DB-only Layer-1 section) — absent means unset (compiled defaults).
    this.artifactsSettings = artifactsSettingsFrom(data.artifacts);
    this.loadedArtifactsSettings = { ...this.artifactsSettings };

    // Runtimes, profiles, harness_configs — deep-copy into editable state
    this.runtimes = data.runtimes
      ? stripRemovedStorageOverrides(
          JSON.parse(JSON.stringify(data.runtimes)) as Record<string, V1RuntimeConfig>
        )
      : {};
    this.k8sRows.clear();
    this.loadedRuntimes = JSON.parse(JSON.stringify(this.runtimes)) as Record<
      string,
      V1RuntimeConfig
    >;
    this.profiles = data.profiles
      ? stripRemovedStorageOverrides(
          JSON.parse(JSON.stringify(data.profiles)) as Record<string, V1ProfileConfig>
        )
      : {};
    this.harnessConfigsMap = data.harness_configs
      ? (JSON.parse(JSON.stringify(data.harness_configs)) as Record<string, unknown>)
      : {};
    // Initialize raw strings from parsed objects for textarea binding
    const rawStrings: Record<string, string> = {};
    for (const [k, v] of Object.entries(this.harnessConfigsMap)) {
      try {
        rawStrings[k] = JSON.stringify(v, null, 2);
      } catch {
        rawStrings[k] = String(v);
      }
    }
    this.harnessConfigsRaw = rawStrings;
    this.harnessConfigErrors = {};

    // Settings-DB metadata (DB-backed hubs, any driver; absent when the hub has no operational settings)
    this.settingsTier = data.settings_tier || 'file';
    this.layer0Editable = data.layer0_editable === true;
    this.envOverrides = data.env_overrides || [];
    this.envKeys = new Set(this.envOverrides);
    this.envValues = data.env_values || {};
    this.runningValues = data.running_values || {};
    this.publicUrlStatus = data.public_url_status || null;
    this.contentUrlStatus = data.content_url_status || null;
    this.imageRegistryProvenance = data.image_registry_provenance || null;
    this.observabilityExport = data.observability_export || null;
    this.sectionMetadata = data.section_metadata || null;
    this.supersededKeys = data.superseded_keys || null;
  }

  /** @internal */
  async loadHarnessConfigs(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/harness-configs?status=active&scope=global&limit=100');
      if (res.ok) {
        const data = (await res.json()) as { harnessConfigs?: HarnessConfigEntry[] };
        this.harnessConfigs = data.harnessConfigs || [];
        this.syncHarnessConfigSelection();
      }
    } catch {
      // Non-critical — dropdown falls back to hardcoded options
    }
  }

  /** @internal */
  async loadRuntimeBrokers(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/runtime-brokers?limit=200');
      if (res.ok) {
        const data = (await res.json()) as { brokers?: RuntimeBroker[] } | RuntimeBroker[];
        this.runtimeBrokers = Array.isArray(data) ? data : data.brokers || [];
        this.runtimeBrokersLoaded = true;
        this.normalizeDefaultRuntimeBroker();
      }
    } catch {
      // Non-critical — dropdown falls back to free-text input
    }
  }

  /**
   * Shows a stored default runtime broker given by name or slug as the
   * broker's ID, so the dropdown selection matches. The ID is display
   * only: when the value was not edited, the loaded value moves along with
   * it, so a save does not rewrite the operator's name or slug as an ID
   * (ptone/scion#3913).
   */
  /**
   * Reports whether the configured hub default runtime broker does not match
   * any currently registered broker (exact id, or case-insensitive name/slug).
   */
  private get isDefaultRuntimeBrokerDangling(): boolean {
    const current = this.defaultRuntimeBroker.trim();
    if (!current) return false;
    if (!this.runtimeBrokersLoaded && this.runtimeBrokers.length === 0) return false;
    const lower = current.toLowerCase();
    return !this.runtimeBrokers.some(
      (b) =>
        b.id === current ||
        (b.name && b.name.toLowerCase() === lower) ||
        (b.slug && b.slug.toLowerCase() === lower)
    );
  }

  private normalizeDefaultRuntimeBroker(): void {
    const current = this.defaultRuntimeBroker;
    if (!current || this.runtimeBrokers.length === 0) return;
    const lower = current.toLowerCase();
    const match = this.runtimeBrokers.find(
      (b) =>
        b.id === current ||
        (b.name && b.name.toLowerCase() === lower) ||
        (b.slug && b.slug.toLowerCase() === lower)
    );
    if (match && match.id !== current) {
      if (current === this.loadedDefaultRuntimeBroker) {
        this.loadedDefaultRuntimeBroker = match.id;
      }
      this.defaultRuntimeBroker = match.id;
    }
  }

  // Hub-scoped service accounts, for the "Assign Service Account" option of
  // the hub-wide default GCP identity mode. Scoped to "hub" only — a
  // hub-wide default naming a project-scoped account would silently fail
  // reachability checks in every project but the one that owns it.
  /** @internal */
  async loadHubGCPServiceAccounts(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/gcp-service-accounts?scope=hub');
      if (res.ok) {
        const data = (await res.json()) as { items?: GCPServiceAccount[] };
        this.hubGCPServiceAccounts = (data.items || []).filter((sa) => sa.verified);
      }
    } catch {
      // Non-critical — dropdown falls back to an empty list
    }
  }

  /** @internal */
  async loadHubProjects(): Promise<void> {
    if (!isFeatureEnabled(AUTO_SHUTOFF_FLAG)) return;
    const collected: HubProjectSummary[] = [];
    const seenIds = new Set<string>();
    const seenCursors = new Set<string>();
    let cursor = '';
    let truncated = false;
    let loadError: string | null = null;
    try {
      for (let page = 0; page < HUB_PROJECTS_MAX_PAGES; page++) {
        const params = new URLSearchParams({ limit: String(HUB_PROJECTS_PAGE_SIZE) });
        if (cursor) params.set('cursor', cursor);
        const res = await apiFetch(`/api/v1/projects?${params.toString()}`, {
          suppressAccessDeniedToast: true,
        });
        if (!res.ok) {
          loadError =
            res.status === 403
              ? 'You do not have permission to list projects. Existing exemptions are preserved.'
              : `Could not load the full project list (HTTP ${res.status}). Existing exemptions are preserved.`;
          cursor = '';
          break;
        }
        const data = (await res.json()) as
          | { projects?: HubProjectSummary[]; nextCursor?: string }
          | HubProjectSummary[];
        const items = Array.isArray(data)
          ? data
          : Array.isArray(data?.projects)
            ? data.projects
            : [];
        if (items.length === 0) {
          cursor = '';
          break;
        }
        for (const item of items) {
          if (!item || typeof item.id !== 'string' || !item.id || seenIds.has(item.id)) continue;
          seenIds.add(item.id);
          collected.push({
            id: item.id,
            ...(typeof item.name === 'string' ? { name: item.name } : {}),
            ...(typeof item.slug === 'string' ? { slug: item.slug } : {}),
          });
        }
        const nextCursor =
          !Array.isArray(data) && typeof data?.nextCursor === 'string' ? data.nextCursor : '';
        if (!nextCursor || seenCursors.has(nextCursor)) {
          cursor = '';
          break;
        }
        seenCursors.add(nextCursor);
        cursor = nextCursor;
      }
      truncated = loadError === null && cursor !== '';
    } catch {
      loadError = 'Could not load the project list. Existing exemptions are preserved.';
    }
    if (!this.isConnected) return;
    collected.sort((a, b) => formatHubProjectLabel(a).localeCompare(formatHubProjectLabel(b)));
    this.availableProjects = collected;
    this.availableProjectsTruncated = truncated;
    this.availableProjectsError = loadError;
    this.availableProjectsLoaded = true;
  }

  private syncHarnessConfigSelection(): void {
    const value = this.defaultHarnessConfig;
    if (!value) {
      this.harnessConfigSelection = '';
      this.customHarnessConfig = '';
      return;
    }
    const knownNames = this.harnessConfigs.map((hc) => hc.name);
    const available: readonly string[] = knownNames.length > 0 ? knownNames : KNOWN_HARNESS_NAMES;
    if (available.includes(value)) {
      this.harnessConfigSelection = value;
      this.customHarnessConfig = '';
    } else {
      this.harnessConfigSelection = '__other__';
      this.customHarnessConfig = value;
    }
  }

  private get resolvedHarnessConfig(): string {
    return this.harnessConfigSelection === '__other__'
      ? this.customHarnessConfig.trim()
      : this.harnessConfigSelection;
  }

  /** The default resources as the form would send them. */
  private get defaultResourcesInput(): ResourceSpecInput {
    return {
      requests: { cpu: this.defaultResCpuReq, memory: this.defaultResMemReq },
      limits: { cpu: this.defaultResCpuLim, memory: this.defaultResMemLim },
      disk: this.defaultResDisk,
    };
  }

  /**
   * Resource quantity findings for default_resources and every profile's
   * resources (the same rules as the hub's save check, ptone/scion#6581).
   */
  private get resourceQuantityIssues(): QuantityIssues {
    const all: QuantityIssues = { errors: [], warnings: [] };
    const add = (path: string, spec: ResourceSpecInput | undefined): void => {
      const r = validateResourceSpec(path, spec);
      all.errors.push(...r.errors);
      all.warnings.push(...r.warnings);
    };
    add('default_resources', this.defaultResourcesInput);
    for (const [name, profile] of Object.entries(this.profiles)) {
      add(`profiles.${name}.resources`, profile.resources);
      const overrides = profile['harness_overrides'] as
        | Record<string, { resources?: ResourceSpecInput }>
        | undefined;
      for (const [harness, ho] of Object.entries(overrides ?? {})) {
        add(`profiles.${name}.harness_overrides.${harness}.resources`, ho?.resources);
      }
    }
    // shared_dir_size on the entries that show it (ptone/scion#2649).
    const sharedDirSize = (path: string, value: string | undefined): void => {
      const message = sharedDirSizeError(value ?? '');
      if (message) all.errors.push({ path, message });
    };
    for (const [name, rt] of Object.entries(this.runtimes)) {
      if (hidesSharedDirFields(rt.type || '')) continue;
      sharedDirSize(`runtimes.${name}.shared_dir_size`, rt.shared_dir_size);
    }
    for (const [name, profile] of Object.entries(this.profiles)) {
      if (hidesSharedDirFields(this.profileRuntimeType(profile))) continue;
      sharedDirSize(`profiles.${name}.shared_dir_size`, profile.shared_dir_size);
    }
    return all;
  }

  /** The type of the runtime a profile names; empty when unset, unknown or untyped. */
  private profileRuntimeType(profile: V1ProfileConfig): string {
    const name = profile.runtime;
    if (!name || !hasOwn(this.runtimes, name)) return '';
    return this.runtimes[name]?.type || '';
  }

  private get hasResourceQuantityErrors(): boolean {
    return this.resourceQuantityIssues.errors.length > 0;
  }

  /** Inline resource quantity errors and warnings for one field path. */
  private renderQuantityIssues(path: string): typeof nothing | TemplateResult {
    const { errors, warnings } = issuesAt(this.resourceQuantityIssues, path);
    if (errors.length === 0 && warnings.length === 0) return nothing;
    return html`${errors.map(
      (m) => html`<span class="field-error" data-quantity-error=${path}>${m}</span>`
    )}${warnings.map(
      (m) => html`<span class="hint field-warning" data-quantity-warning=${path}>${m}</span>`
    )}`;
  }

  private get hasHarnessConfigErrors(): boolean {
    return Object.keys(this.harnessConfigErrors).length > 0;
  }

  /**
   * Hosted DB-backed hubs only accept Layer-1 keys, so everything else is
   * read-only there. Workstation hubs (layer0_editable) also write Layer-0
   * and file-only keys to settings.yaml, so only env-pinned keys are locked.
   */
  private get layer1Only(): boolean {
    return isLayer1Only(this.settingsTier, this.layer0Editable);
  }

  private readOnlyReason(koanfKey: string): ReadOnlyReason | null {
    if (koanfKey === CLOUD_LOGGING_KEY && this.settingsTier === 'db') return 'startup';
    if (this.layer1Only) {
      return this.layer1Keys.has(koanfKey) ? null : 'bootstrap';
    }
    if (!this.layer1Keys.has(koanfKey) && this.envKeys.has(koanfKey)) return 'env';
    // On a workstation hub these are overridden at every start by the
    // workstation defaults and server start flags, so editing them in
    // settings.yaml has no effect.
    if (this.layer0Editable && WORKSTATION_FLAG_MANAGED_KEYS.has(koanfKey)) return 'flag';
    return null;
  }

  /**
   * Agent-default fields the hub cannot save yet (ptone/scion#3067): shown
   * read-only with a note, and never sent in a save payload.
   */
  private renderUnsavableField(displayValue: string): ReturnType<typeof html> {
    return html`<span class="read-only-value">${displayValue || '—'}</span>
      <span class="hint"
        >Not editable here yet: the hub cannot save this setting (ptone/scion#3067).</span
      >`;
  }

  private renderReadOnlyBadge(reason: ReadOnlyReason): ReturnType<typeof html> {
    const text =
      reason === 'startup'
        ? '🔒 Read at startup from settings.yaml or SCION_CLOUD_LOGGING'
        : reason === 'bootstrap'
          ? '🔒 Managed via deployment configuration'
          : reason === 'flag'
            ? '🔒 Set by workstation startup defaults / server flags'
            : null;
    if (text === null) return renderEnvLockBadge();
    return html`<span class="read-only-badge">${text}</span>`;
  }

  /**
   * Runtime broker host. On a workstation hub an unset value (empty or
   * 0.0.0.0) shows the address the broker binds to instead. An env-pinned
   * value shows as loaded, with no effective hint: the page does not see
   * the environment value.
   */
  private renderBrokerHostField(): ReturnType<typeof html> {
    const onInput = (e: Event) => {
      this.brokerHost = (e.target as HTMLInputElement).value;
    };
    if (!this.layer0Editable) {
      return this.renderFieldValue(
        'server.broker.host',
        this.brokerHost || '0.0.0.0',
        html`<sl-input value=${this.brokerHost || '0.0.0.0'} @sl-input=${onInput}></sl-input>`
      );
    }
    if (this.readOnlyReason('server.broker.host') === 'env') {
      return this.renderFieldValue('server.broker.host', this.brokerHost, html``);
    }
    const unset = isUnsetBrokerHost(this.brokerHost);
    return html`${this.renderFieldValue(
      'server.broker.host',
      unset ? WORKSTATION_BROKER_HOST_DEFAULT : this.brokerHost,
      html`<sl-input
        value=${this.brokerHost}
        placeholder=${WORKSTATION_BROKER_HOST_DEFAULT}
        @sl-input=${onInput}
      ></sl-input>`
    )}${unset && !this.runningValues['server.broker.host']
      ? html`<span class="hint broker-host-effective"
          >Effective: ${WORKSTATION_BROKER_HOST_DEFAULT} (empty or 0.0.0.0 counts as unset)</span
        >`
      : ''}`;
  }

  private renderFieldValue(
    koanfKey: string,
    displayValue: string,
    editableTemplate: ReturnType<typeof html>
  ): ReturnType<typeof html> {
    const reason = this.readOnlyReason(koanfKey);
    // A read-only Layer-0 field whose key the environment sets on this node.
    // A masked entry carries no in-effect state, so it keeps the field's
    // plain rendering (hasInEffect).
    const found = reason ? envValueFor(this.envValues, [koanfKey]) : null;
    const env = found && hasInEffect(found.ev) ? found : null;
    if (reason && env && env.ev.in_effect) {
      // The value in effect is the environment value; a stored value that
      // differs is shown only as a secondary line, and only when one exists.
      return html`${this.renderReadOnlyBadge(reason)}${this.envBadgeTemplate()}<span
          class="read-only-value env-value-primary"
          >${formatEnvValue(env.ev) || '—'}</span
        >${env.ev.saved_differs
          ? this.renderSavedNotInEffect(displayValue)
          : nothing}${this.renderFieldErrors(koanfKey)}`;
    }
    if (reason && env) {
      // The environment sets the Layer-0 key, but a start-up default or flag
      // wins on this node. The value shown is only the configured one
      // (settings.yaml or the default), labelled so it does not read as the
      // value in effect.
      const configuredLabel = html`<span class="hint env-value-configured-label"
        >Configured value (settings.yaml or default), not the value in effect:</span
      >`;
      return html`${reason === 'env'
          ? nothing
          : this.renderReadOnlyBadge(reason)}${this.envBadgeTemplate(
          false
        )}${this.renderRunningValueLine(koanfKey)}${configuredLabel}<span class="read-only-value"
          >${displayValue || '—'}</span
        >${this.renderEnvValueLine(env.ev)}${this.renderFieldErrors(koanfKey)}`;
    }
    if (reason) {
      const running = this.renderRunningValueLine(koanfKey);
      return html`${this.renderReadOnlyBadge(reason)}${running}${running === nothing
          ? nothing
          : html`<span class="hint env-value-configured-label"
              >Configured value (settings.yaml or default), not the value in effect:</span
            >`}<span class="read-only-value">${displayValue || '—'}</span>${this.renderFieldErrors(
          koanfKey
        )}`;
    }
    // A key whose environment value is in effect is not superseded by the
    // saved value, whatever superseded_keys says.
    const own = envValueFor(this.envValues, [koanfKey]);
    const envInEffect = own !== null && hasInEffect(own.ev) && own.ev.in_effect;
    return html`${envInEffect
      ? nothing
      : this.renderSupersededBadge(koanfKey)}${editableTemplate}${this.renderRunningValueLine(
      koanfKey
    )}${this.renderFieldErrors(koanfKey)}`;
  }

  /**
   * The value this node runs with for a key start-up sets (a workstation
   * default or a start flag), when the server reports that it differs from
   * the value shown (running_values, ptone/scion#3722). Nothing otherwise.
   */
  private renderRunningValueLine(koanfKey: string): typeof nothing | ReturnType<typeof html> {
    const rv = this.runningValues[koanfKey];
    if (!rv) return nothing;
    const text = formatEnvValue({ value: rv.value }) || '—';
    return html`<span class="env-value-in-effect running-value-in-effect"
      >In effect on this node: <code>${text}</code> (start-up default or flag)</span
    >`;
  }

  /**
   * A switch for a tri-state boolean setting (ptone/scion#3724). While the
   * key is unset (value null) the switch is drawn as unsetChecked and the
   * hint says it is not set; toggling an unset switch back to that state
   * leaves it unset, and "Use default" unsets a set switch. The save sends
   * the key only when it differs from the loaded value (putTriState).
   */
  private renderTriStateSwitch(opts: {
    key: string;
    label: string;
    value: boolean | null;
    loaded: boolean | null;
    unsetChecked: boolean;
    unsetLabel: string;
    set: (v: boolean | null) => void;
  }): ReturnType<typeof html> {
    const { key, label, value, loaded, unsetChecked, unsetLabel, set } = opts;
    const onToggle = (on: boolean) => set(loaded === null && on === unsetChecked ? null : on);
    const display = value === null ? unsetLabel : value ? 'Enabled' : 'Disabled';
    return this.renderFieldValue(
      key,
      display,
      html`${this.renderEnvBadge(key)}<sl-switch
          data-tristate=${key}
          ?checked=${value ?? unsetChecked}
          @sl-change=${(e: Event) => onToggle((e.target as HTMLInputElement).checked)}
          >${label}</sl-switch
        >${value !== null
          ? html`<sl-button
              size="small"
              variant="text"
              data-tristate-default=${key}
              @click=${() => set(null)}
              >Use default</sl-button
            >`
          : html`<span class="hint" data-tristate-unset=${key}>${unsetLabel}</span>`}`
    );
  }

  /**
   * Service account value to save, or undefined to leave it out of the
   * payload. The account only applies in "assign" mode, so it is cleared
   * when the admin picks another mode in the form.
   *
   * When the mode itself is read-only (env-pinned or deployment-managed),
   * the form mode is not the effective mode (the account field follows
   * effectiveGCPIdentityMode), so the form mode must not drive clearing
   * (ptone/scion#2720). In that case the account is sent only when the
   * admin edited it. An unchanged account is left out, so the server
   * neither clears it nor re-checks it on unrelated saves. In the db tier
   * both GCP keys are in one settings section and lock together, so this
   * branch is file-tier (env-pinned) in practice.
   */
  private gcpIdentitySAIDForPayload(ok: (key: string) => boolean): string | undefined {
    const said = this.defaultGCPIdentitySAID || '';
    if (!ok('default_gcp_identity_mode')) {
      return said === this.loadedGCPIdentitySAID ? undefined : said;
    }
    return this.defaultGCPIdentityMode === 'assign' ? said : '';
  }

  /** The hub default GCP identity mode (Layer-1). */
  private get effectiveGCPIdentityMode(): string {
    return this.defaultGCPIdentityMode;
  }

  private buildLayer1Payload(): Record<string, unknown> {
    const payload: Record<string, unknown> = {};
    const ok = (key: string) => this.readOnlyReason(key) === null;

    // General — only Layer-1 top-level keys
    if (ok('default_template')) payload.default_template = this.defaultTemplate;
    if (ok('default_harness_config')) payload.default_harness_config = this.resolvedHarnessConfig;
    if (ok('default_harness_auth')) payload.default_harness_auth = this.defaultHarnessAuth || '';
    if (ok('image_registry')) payload.image_registry = this.imageRegistry;

    // Default agent limits
    if (ok('default_max_turns')) payload.default_max_turns = this.defaultMaxTurns;
    if (ok('default_max_model_calls')) payload.default_max_model_calls = this.defaultMaxModelCalls;
    if (ok('default_max_duration')) payload.default_max_duration = this.defaultMaxDuration;

    if (
      ok('default_resources') &&
      (this.defaultResCpuReq ||
        this.defaultResMemReq ||
        this.defaultResCpuLim ||
        this.defaultResMemLim ||
        this.defaultResDisk)
    ) {
      const defaultResources: Record<string, unknown> = {};
      if (this.defaultResCpuReq || this.defaultResMemReq) {
        defaultResources.requests = {
          cpu: this.defaultResCpuReq || undefined,
          memory: this.defaultResMemReq || undefined,
        };
      }
      if (this.defaultResCpuLim || this.defaultResMemLim) {
        defaultResources.limits = {
          cpu: this.defaultResCpuLim || undefined,
          memory: this.defaultResMemLim || undefined,
        };
      }
      if (this.defaultResDisk) defaultResources.disk = this.defaultResDisk;
      payload.default_resources = defaultResources;
    } else if (ok('default_resources')) {
      // The server keeps an omitted key, so all-empty resources are sent
      // as null to clear the stored value (ptone/scion#3719).
      payload.default_resources = null;
    }

    // Default model settings
    if (ok('default_model')) {
      const resolvedModel =
        this.defaultModelSelection === 'other'
          ? this.defaultCustomModelId.trim()
          : this.defaultModelSelection;
      payload.default_model = resolvedModel || '';
    }
    // An unset level is sent as null, which clears it; the server rejects
    // 0 rather than treating it as a clear (ptone/scion#3898).
    if (ok('default_thinking_level')) {
      payload.default_thinking_level = this.defaultThinkingLevel ?? null;
    }
    if (ok('default_max_agent_role')) {
      payload.default_max_agent_role = this.defaultMaxAgentRole || '';
    }
    if (ok('default_agent_role')) {
      payload.default_agent_role = this.defaultAgentRole || '';
    }
    if (
      ok('default_runtime_broker') &&
      this.defaultRuntimeBroker !== this.loadedDefaultRuntimeBroker
    ) {
      payload.default_runtime_broker = this.defaultRuntimeBroker || '';
    }
    if (ok('default_timezone')) {
      payload.default_timezone = this.defaultTimezone || '';
    }
    if (ok('default_gcp_identity_mode')) {
      payload.default_gcp_identity_mode = this.defaultGCPIdentityMode || '';
    }
    if (ok('default_gcp_identity_service_account_id')) {
      const said = this.gcpIdentitySAIDForPayload(ok);
      if (said !== undefined) payload.default_gcp_identity_service_account_id = said;
    }

    const server: Record<string, unknown> = {};

    // Hub — only Layer-1 hub fields
    const hub: Record<string, unknown> = {};
    if (ok('server.hub.public_url')) hub.public_url = this.hubPublicUrl;
    this.addMonitoringDashboardUrl(hub, ok);
    if (ok('server.hub.admin_emails')) {
      hub.admin_emails = this.hubAdminEmails
        ? this.hubAdminEmails
            .split(',')
            .map((s) => s.trim())
            .filter(Boolean)
        : [];
    }
    if (ok('server.hub.soft_delete_retention'))
      hub.soft_delete_retention = this.hubSoftDeleteRetention;
    if (
      ok('server.hub.soft_delete_retain_files') &&
      this.hubSoftDeleteRetainFiles !== this.loadedHubSoftDeleteRetainFiles
    )
      hub.soft_delete_retain_files = this.hubSoftDeleteRetainFiles;
    if (
      ok('server.hub.auto_suspend_stalled') &&
      this.hubAutoSuspendStalled !== this.loadedHubAutoSuspendStalled
    )
      hub.auto_suspend_stalled = this.hubAutoSuspendStalled;
    if (ok('server.hub.stalled_threshold')) hub.stalled_threshold = this.hubStalledThreshold;
    if (
      ok('server.hub.auto_suspend_idle') &&
      this.hubAutoSuspendIdle !== this.loadedHubAutoSuspendIdle
    )
      hub.auto_suspend_idle = this.hubAutoSuspendIdle;
    if (ok('server.hub.idle_suspend_after')) hub.idle_suspend_after = this.hubIdleSuspendAfter;
    this.addHubAutoShutoff(hub, ok);
    for (const t of START_TIMINGS) {
      if (ok(`server.hub.${t.key}`)) hub[t.key] = this.hubStartTimings[t.key];
    }
    // The GCP permission-check keys are sent only when changed: each change
    // is checked and recorded by the server.
    if (
      ok('server.hub.gcp_iam_check_mode') &&
      this.hubGcpIamCheckMode !== this.loadedGcpIamCheckMode
    )
      hub.gcp_iam_check_mode = this.hubGcpIamCheckMode;
    if (
      ok('server.hub.gcp_iam_deny_unknown_policy') &&
      this.hubGcpIamDenyUnknownPolicy !== this.loadedGcpIamDenyUnknownPolicy
    )
      hub.gcp_iam_deny_unknown_policy = this.hubGcpIamDenyUnknownPolicy;
    this.addHubObservability(hub, ok);
    this.addHubUploads(hub, ok);
    if (Object.keys(hub).length > 0) server.hub = hub;

    // Auth — only Layer-1 auth fields. Defaulted selects are sent only when
    // changed from the loaded value so an unrelated access save does not pin
    // the displayed default (ptone/scion#5575).
    const auth: Record<string, unknown> = {};
    if (
      ok('server.auth.user_access_mode') &&
      this.authUserAccessMode !== this.loadedAuthUserAccessMode
    ) {
      auth.user_access_mode = this.authUserAccessMode;
    }
    if (
      ok('server.auth.default_user_role') &&
      this.authDefaultUserRole !== this.loadedAuthDefaultUserRole
    ) {
      auth.default_user_role = this.authDefaultUserRole;
    }
    if (ok('server.auth.authorized_domains')) {
      auth.authorized_domains = this.authAuthorizedDomains
        ? this.authAuthorizedDomains
            .split(',')
            .map((s) => s.trim())
            .filter(Boolean)
        : [];
    }
    if (ok('server.auth.allow_self_service_merge')) {
      putTriState(
        auth,
        'allow_self_service_merge',
        this.authAllowSelfServiceMerge,
        this.loadedAuthAllowSelfServiceMerge
      );
    }
    if (Object.keys(auth).length > 0) server.auth = auth;

    // Broker, database, storage, secrets, message_broker, native_chat —
    // all Layer-0, omitted

    // MCP Server (Layer-1 fields only; host/port are Layer-0 and hub_endpoint is never API-writable).
    const mcpL1 = this.buildMcpLayer1Block(ok);
    if (Object.keys(mcpL1).length > 0) server.mcp = mcpL1;

    // Preserve notification channels from raw config
    // (server.oauth is Layer-0 / secrets stack — excluded from DB payload;
    // server.github_app is managed under Integrations → GitHub and omitted
    // here so the server keeps what it has stored).
    // A block still holding a masked secret is the unedited GET value: omit
    // it so the server keeps what it has stored.
    const ncDb = this.rawConfig?.server?.notification_channels;
    if (ncDb && !containsMaskedValue(ncDb)) {
      server.notification_channels = ncDb;
    }

    if (Object.keys(server).length > 0) payload.server = server;

    // Telemetry — all Layer-1. The tri-state switches go in only when
    // changed (see putTriState).
    if (ok('telemetry.enabled')) {
      const telemetry: Record<string, unknown> = {};
      putTriState(telemetry, 'enabled', this.telemetryEnabled, this.loadedTelemetryEnabled);
      if (
        (telemetryEnforcementEnabled() &&
          this.telemetryEnforced !== this.loadedTelemetryEnforced) ||
        (Boolean(this.telemetryEnforcedWarning) && !this.telemetryEnforced)
      ) {
        telemetry.enforced = this.telemetryEnforced;
      }
      if (
        trajectoryCaptureEnabled() &&
        this.telemetryTrajectoryAllowProjectOptOut !==
          this.loadedTelemetryTrajectoryAllowProjectOptOut
      ) {
        telemetry.trajectory = {
          allow_project_opt_out: this.telemetryTrajectoryAllowProjectOptOut,
        };
      }
      if (ok('telemetry.cloud.enabled')) {
        const cloud: Record<string, unknown> = {
          endpoint: this.telemetryCloudEndpoint,
          protocol: this.telemetryCloudProtocol,
          provider: this.telemetryCloudProvider,
          // null clears a stored project ID; an omitted key would keep it,
          // because telemetry is merged key by key (ptone/scion#3717).
          gcp_project_id: this.telemetryCloudGcpProjectId || null,
        };
        putTriState(cloud, 'enabled', this.telemetryCloudEnabled, this.loadedTelemetryCloudEnabled);
        // cloud_logging is never sent here: the hub reads it only at
        // startup, and a database-backed hub refuses a changed value
        // (ptone/scion#5664).
        telemetry.cloud = cloud;
      }
      if (ok('telemetry.hub.enabled')) {
        const hub: Record<string, unknown> = {
          report_interval: this.telemetryHubReportInterval,
        };
        putTriState(hub, 'enabled', this.telemetryHubEnabled, this.loadedTelemetryHubEnabled);
        telemetry.hub = hub;
      }
      payload.telemetry = telemetry;
    }

    // Auto-expose ports, quotas, agent secrets — Layer-1 tri-state switches.
    this.putTriStateSections(payload, ok);

    // Harness configs — always send edited state (including empty objects) so
    // the backend can distinguish "no change" from "cleared".
    if (ok('harness_configs')) payload.harness_configs = this.harnessConfigsMap;

    return payload;
  }

  /**
   * Adds the auto_expose_ports, quotas and agent_secrets sections, each
   * only when its switch differs from the loaded value: null (Use default)
   * clears the stored key, and an untouched unset switch is not written as
   * an explicit false (ptone/scion#3724). ok is the caller's editability
   * check.
   */
  private putTriStateSections(
    payload: Record<string, unknown>,
    ok: (key: string) => boolean
  ): void {
    const sections: Array<[string, string, string, boolean | null, boolean | null]> = [
      [
        'auto_expose_ports',
        'enabled',
        'auto_expose_ports.enabled',
        this.autoExposePortsEnabled,
        this.loadedAutoExposePortsEnabled,
      ],
      [
        'quotas',
        'enforce_broker_quotas',
        'quotas.enforce_broker_quotas',
        this.enforceBrokerQuotas,
        this.loadedEnforceBrokerQuotas,
      ],
      [
        'agent_secrets',
        'user_scope_only',
        'agent_secrets.user_scope_only',
        this.agentSecretsUserScopeOnly,
        this.loadedAgentSecretsUserScopeOnly,
      ],
      [
        'broker_policy',
        'admin_managed_only',
        'broker_policy.admin_managed_only',
        this.brokerPolicyAdminManagedOnly,
        this.loadedBrokerPolicyAdminManagedOnly,
      ],
    ];
    for (const [section, field, key, value, loaded] of sections) {
      if (!ok(key)) continue;
      const block: Record<string, unknown> = {};
      putTriState(block, field, value, loaded);
      if (Object.keys(block).length > 0) payload[section] = block;
    }
  }

  private addAgentLimitsToPayload(payload: Record<string, unknown>): void {
    const duration = this.agentLimitMaxDuration.trim();
    const changed =
      this.agentLimitMaxTurns !== this.loadedAgentLimitMaxTurns ||
      this.agentLimitMaxModelCalls !== this.loadedAgentLimitMaxModelCalls ||
      duration !== this.loadedAgentLimitMaxDuration.trim();
    if (!changed) return;
    const block: Record<string, unknown> = {};
    if (this.agentLimitMaxTurns > 0) block.max_turns = this.agentLimitMaxTurns;
    if (this.agentLimitMaxModelCalls > 0) block.max_model_calls = this.agentLimitMaxModelCalls;
    if (duration) block.max_duration = duration;
    // Send explicit null for a full clear so it is never dropped as an empty
    // object, and carry expected_revisions.agent_limits for optimistic CAS.
    payload.agent_limits = Object.keys(block).length > 0 ? block : null;
    const expectedRevisions =
      (payload.expected_revisions as Record<string, number> | undefined) ?? {};
    expectedRevisions.agent_limits = this.loadedRevisions['agent_limits'] ?? 0;
    payload.expected_revisions = expectedRevisions;
  }

  private addHomeStorageToPayload(payload: Record<string, unknown>): void {
    const changed =
      this.homeStorageHomes !== this.loadedHomeStorageHomes ||
      this.homeStorageLeaf !== this.loadedHomeStorageLeaf ||
      this.homeStorageStopGraceSeconds !== this.loadedHomeStorageStopGraceSeconds ||
      this.homeStorageTerminationWaitSeconds !== this.loadedHomeStorageTerminationWaitSeconds ||
      this.homeStorageSkeletonMaxBytes !== this.loadedHomeStorageSkeletonMaxBytes;
    if (!changed) return;
    const opts: Record<string, unknown> = {};
    if (this.homeStorageLeaf) opts.leaf = this.homeStorageLeaf;
    if (this.homeStorageStopGraceSeconds > 0) {
      opts.stop_grace_seconds = this.homeStorageStopGraceSeconds;
    }
    if (this.homeStorageTerminationWaitSeconds > 0) {
      opts.termination_wait_seconds = this.homeStorageTerminationWaitSeconds;
    }
    if (this.homeStorageSkeletonMaxBytes > 0) {
      opts.skeleton_max_bytes = this.homeStorageSkeletonMaxBytes;
    }
    const block: Record<string, unknown> = {};
    if (this.homeStorageHomes) block.homes = this.homeStorageHomes;
    if (Object.keys(opts).length > 0) block.homes_options = opts;
    // Send explicit null for a full clear so it is never dropped as an empty
    // object, and carry expected_revisions.home_storage for optimistic CAS.
    payload.home_storage = Object.keys(block).length > 0 ? block : null;
    const expectedRevisions =
      (payload.expected_revisions as Record<string, number> | undefined) ?? {};
    expectedRevisions.home_storage = this.loadedRevisions['home_storage'] ?? 0;
    payload.expected_revisions = expectedRevisions;
  }

  /**
   * Adds the hub observability export switches to a hub payload block, each
   * only when it changed: a switch stays unset until an admin sets it, and
   * null (Use default) clears a stored switch so the earlier rule applies
   * again. Both apply at the next hub restart (ptone/scion#4914).
   */
  private addHubObservability(hub: Record<string, unknown>, ok: (key: string) => boolean): void {
    const obs: Record<string, unknown> = {};
    if (ok(HUB_METRICS_ENABLED_KEY) && this.hubMetricsEnabled !== this.loadedHubMetricsEnabled) {
      obs.metrics_enabled = this.hubMetricsEnabled;
    }
    if (ok(HUB_TRACING_ENABLED_KEY) && this.hubTracingEnabled !== this.loadedHubTracingEnabled) {
      obs.tracing_enabled = this.hubTracingEnabled;
    }
    if (Object.keys(obs).length > 0) hub.observability = obs;
  }

  /**
   * Adds changed `server.hub.uploads` fields to a hub payload block:
   * omitted keys keep their stored value, and clearing a field sends `null`
   * to reset it to its default.
   */
  private addHubUploads(hub: Record<string, unknown>, ok: (key: string) => boolean): void {
    const uploads: Record<string, unknown> = {};
    for (const field of HUB_UPLOAD_FIELDS) {
      const fullKey = `server.hub.uploads.${field.key}`;
      if (!ok(fullKey)) continue;
      const cur = this.hubUploads[field.key].trim();
      const prev = this.loadedHubUploads[field.key].trim();
      if (cur === prev) continue;
      if (cur === '') {
        uploads[field.key] = null;
      } else if (field.kind === 'int') {
        const parsed = Number(cur);
        uploads[field.key] = Number.isFinite(parsed) ? Math.trunc(parsed) : cur;
      } else {
        uploads[field.key] = cur;
      }
    }
    if (Object.keys(uploads).length > 0) hub.uploads = uploads;
  }

  /**
   * Adds changed server.hub.auto_shutoff_* fields to a hub payload block.
   * Untouched fields are omitted so unrelated lifecycle saves never send or
   * revalidate carried-forward values.
   */
  private addHubAutoShutoff(hub: Record<string, unknown>, ok: (key: string) => boolean): void {
    if (!isFeatureEnabled(AUTO_SHUTOFF_FLAG)) {
      if (
        ok('server.hub.auto_shutoff_enabled') &&
        this.loadedHubAutoShutoffEnabled &&
        !this.hubAutoShutoffEnabled
      ) {
        hub.auto_shutoff_enabled = false;
      }
      return;
    }
    if (
      ok('server.hub.auto_shutoff_enabled') &&
      this.hubAutoShutoffEnabled !== this.loadedHubAutoShutoffEnabled
    ) {
      hub.auto_shutoff_enabled = this.hubAutoShutoffEnabled;
    }
    if (
      ok('server.hub.auto_shutoff_time') &&
      this.hubAutoShutoffTime !== this.loadedHubAutoShutoffTime
    ) {
      hub.auto_shutoff_time = this.hubAutoShutoffTime;
    }
    if (
      ok('server.hub.auto_shutoff_timezone') &&
      this.hubAutoShutoffTimezone !== this.loadedHubAutoShutoffTimezone
    ) {
      hub.auto_shutoff_timezone = this.hubAutoShutoffTimezone;
    }
    if (
      ok('server.hub.auto_shutoff_exempt_projects') &&
      !sameStringList(this.hubAutoShutoffExemptProjects, this.loadedHubAutoShutoffExemptProjects)
    ) {
      hub.auto_shutoff_exempt_projects = [...this.hubAutoShutoffExemptProjects];
    }
  }

  /**
   * Adds server.hub.monitoring_dashboard_url to a hub payload block only
   * when the user edited the field and the trimmed value differs from the
   * loaded one. A cleared field is sent as "", which clears the setting.
   */
  private addMonitoringDashboardUrl(
    hub: Record<string, unknown>,
    ok: (key: string) => boolean
  ): void {
    if (!ok('server.hub.monitoring_dashboard_url') || !this.monitoringDashboardUrlTouched) return;
    const value = this.hubMonitoringDashboardUrl.trim();
    if (value === this.loadedMonitoringDashboardUrl) return;
    hub.monitoring_dashboard_url = value;
  }

  /**
   * The PUT body for the current hub: hosted DB-backed hubs get Layer-1
   * keys only; workstation hubs get the Layer-1 payload plus the Layer-0 /
   * file-only part, both with explicit empties ("", false, []) so a cleared
   * field is cleared rather than kept. A hub without DB-backed settings
   * keeps the legacy file payload.
   */
  private buildSavePayload(): Record<string, unknown> {
    if (this.settingsTier !== 'db') {
      return filterPayloadToScope(
        this.buildFilePayload(),
        this.inScopePayloadKeys,
        this.sectionKoanfPaths
      );
    }
    let payload = this.buildLayer1Payload();
    // Only the sections changed since load, each whole, with the revision
    // read at load (0 for a section with no stored row): a section another
    // admin changed meanwhile answers 409 instead of being overwritten
    // (ptone/scion#3922). Without the schema mapping the full payload is
    // sent, as before.
    if (this.layer1Baseline && this.sectionKoanfPaths) {
      const dirty = dirtySectionsPayload(
        payload,
        this.layer1Baseline,
        this.sectionKoanfPaths,
        this.loadedRevisions
      );
      payload = dirty.payload;
      if (Object.keys(dirty.expectedRevisions).length > 0) {
        payload.expected_revisions = dirty.expectedRevisions;
      }
    }
    // agent_limits and artifacts are DB-only with no KoanfPaths, so they are
    // attached after dirtySectionsPayload (which would otherwise drop empty
    // clears and omit their expected_revisions entries).
    this.addAgentLimitsToPayload(payload);
    this.addArtifactsToPayload(payload);
    this.addHomeStorageToPayload(payload);
    if (this.layer0Editable) mergePayload(payload, this.buildLayer0Payload());
    return filterPayloadToScope(payload, this.inScopePayloadKeys, this.sectionKoanfPaths);
  }

  private addArtifactsToPayload(payload: Record<string, unknown>): void {
    const block: Record<string, unknown> = {};
    for (const field of ARTIFACT_FIELDS) {
      const cur = this.artifactsSettings[field.key].trim();
      const prev = this.loadedArtifactsSettings[field.key].trim();
      if (cur === prev) continue;
      if (cur === '') {
        block[field.key] = null;
      } else if (field.kind === 'bool') {
        block[field.key] = cur === 'true';
      } else {
        const parsed = Number(cur);
        block[field.key] = Number.isFinite(parsed) ? Math.trunc(parsed) : cur;
      }
    }
    if (Object.keys(block).length === 0) return;
    payload.artifacts = block;
    const expectedRevisions =
      (payload.expected_revisions as Record<string, number> | undefined) ?? {};
    expectedRevisions.artifacts = this.loadedRevisions['artifacts'] ?? 0;
    payload.expected_revisions = expectedRevisions;
  }

  private get artifactsValidationErrors(): string[] {
    if (this.settingsTier !== 'db') return [];
    return validateArtifactsSettings(this.artifactsSettings);
  }

  private get hasArtifactsErrors(): boolean {
    return this.artifactsValidationErrors.length > 0;
  }

  /**
   * Layer-0 and file-only fields for a workstation save: only the leaves the
   * user changed since the form was populated (layer0Snapshot), a field
   * changed to empty sent as "" / false / []. Unchanged fields, including
   * every default the form filled in for a key GET omitted, are not sent.
   */
  private buildLayer0Payload(): Record<string, unknown> {
    return diffPayload(this.buildLayer0Candidate(), this.layer0Snapshot);
  }

  /**
   * Every editable Layer-0 / file-only field with its current form value.
   * Masked secrets still showing "********" are left out so the stored
   * value is kept.
   */
  private buildLayer0Candidate(): Record<string, unknown> {
    const payload: Record<string, unknown> = {};
    const ok = (key: string) => this.readOnlyReason(key) === null;
    const list = (v: string) =>
      v
        ? v
            .split(',')
            .map((x) => x.trim())
            .filter(Boolean)
        : [];

    if (ok('active_profile')) payload.active_profile = this.activeProfile || '';
    if (ok('workspace_path')) payload.workspace_path = this.workspacePath || '';

    const server: Record<string, unknown> = {};
    if (ok('server.mode')) server.mode = this.serverMode || '';
    if (ok('server.log_level')) server.log_level = this.logLevel || '';

    const hub: Record<string, unknown> = {};
    if (ok('server.hub.port')) hub.port = this.hubPort || 0;
    if (ok('server.hub.host')) hub.host = this.hubHost || '';
    if (ok('server.hub.read_timeout')) hub.read_timeout = this.hubReadTimeout || '';
    if (ok('server.hub.write_timeout')) hub.write_timeout = this.hubWriteTimeout || '';
    if (Object.keys(hub).length > 0) server.hub = hub;

    const broker: Record<string, unknown> = {};
    if (ok('server.broker.enabled')) broker.enabled = this.brokerEnabled;
    if (ok('server.broker.port')) broker.port = this.brokerPort || 0;
    if (ok('server.broker.host')) broker.host = this.brokerHost || '';
    if (ok('server.broker.hub_endpoint')) broker.hub_endpoint = this.brokerHubEndpoint || '';
    if (ok('server.broker.container_hub_endpoint'))
      broker.container_hub_endpoint = this.brokerContainerHubEndpoint || '';
    if (ok('server.broker.broker_name')) broker.broker_name = this.brokerName || '';
    if (ok('server.broker.broker_nickname')) broker.broker_nickname = this.brokerNickname || '';
    if (ok('server.broker.auto_provide') && this.brokerAutoProvide !== this.loadedBrokerAutoProvide)
      broker.auto_provide = this.brokerAutoProvide;
    const layer0BrokerInstances = this.brokerInstancesForPayload(ok);
    if (layer0BrokerInstances !== undefined) broker.instances = layer0BrokerInstances;
    if (Object.keys(broker).length > 0) server.broker = broker;

    const database: Record<string, unknown> = {};
    if (ok('server.database.driver')) database.driver = this.dbDriver || '';
    if (ok('server.database.url') && this.dbUrl !== '********') database.url = this.dbUrl || '';
    if (Object.keys(database).length > 0) server.database = database;

    const auth: Record<string, unknown> = {};
    if (ok('server.auth.dev_mode')) auth.dev_mode = this.authDevMode;
    if (ok('server.auth.dev_token') && this.authDevToken !== '********')
      auth.dev_token = this.authDevToken || '';
    if (Object.keys(auth).length > 0) server.auth = auth;

    const storage: Record<string, unknown> = {};
    if (ok('server.storage.provider')) storage.provider = this.storageProvider || '';
    if (ok('server.storage.bucket')) storage.bucket = this.storageBucket || '';
    if (ok('server.storage.local_path')) storage.local_path = this.storageLocalPath || '';
    if (ok('server.storage.region')) storage.region = this.storageRegion || '';
    if (ok('server.storage.endpoint')) storage.endpoint = this.storageEndpoint || '';
    if (ok('server.storage.force_path_style'))
      storage.force_path_style = this.storageForcePathStyle;
    if (Object.keys(storage).length > 0) server.storage = storage;

    const secrets: Record<string, unknown> = {};
    if (ok('server.secrets.backend')) secrets.backend = this.secretsBackend || '';
    if (ok('server.secrets.gcp_project_id'))
      secrets.gcp_project_id = this.secretsGCPProjectId || '';
    if (ok('server.secrets.gcp_replication_locations'))
      secrets.gcp_replication_locations = list(this.secretsGCPReplicationLocations);
    if (Object.keys(secrets).length > 0) server.secrets = secrets;

    if (ok('server.message_broker.enabled')) {
      const mb: Record<string, unknown> = { enabled: this.messageBrokerEnabled };
      if (ok('server.message_broker.type')) mb.type = this.messageBrokerType || '';
      server.message_broker = mb;
    }
    if (ok('server.native_chat.enabled')) {
      server.native_chat = { enabled: this.nativeChatEnabled };
    }
    const mcpL0: Record<string, unknown> = {};
    if (ok('server.mcp.host')) mcpL0.host = this.mcpHost || '';
    if (ok('server.mcp.port') && this.mcpPort !== null) mcpL0.port = this.mcpPort;
    if (Object.keys(mcpL0).length > 0) server.mcp = mcpL0;
    const oauth = this.rawConfig?.server?.oauth;
    if (oauth && !containsMaskedValue(oauth)) server.oauth = oauth;

    if (Object.keys(server).length > 0) payload.server = server;
    return payload;
  }

  private buildFilePayload(): Record<string, unknown> {
    const payload: Record<string, unknown> = {};
    const ok = (key: string) => this.readOnlyReason(key) === null;

    // General — send "" (not `|| undefined`) so clearing a field reaches
    // the backend as an explicit empty string, which deletes the key from
    // settings.yaml. An omitted key means "no change". See ptone/scion#860
    // and ptone/scion#2535.
    if (ok('active_profile')) payload.active_profile = this.activeProfile || '';
    if (ok('default_template')) payload.default_template = this.defaultTemplate || '';
    if (ok('default_harness_config'))
      payload.default_harness_config = this.resolvedHarnessConfig || '';
    if (ok('image_registry')) payload.image_registry = this.imageRegistry || '';
    if (ok('workspace_path')) payload.workspace_path = this.workspacePath || '';

    // Default agent limits — send zero/empty values so the backend can clear
    // the field (delete from settings.yaml). Using `|| undefined` here would
    // convert 0/"" to undefined, omitting the key from JSON and preventing
    // the user from resetting a limit to null. See ptone/scion#860.
    if (ok('default_max_turns')) payload.default_max_turns = this.defaultMaxTurns;
    if (ok('default_max_model_calls')) payload.default_max_model_calls = this.defaultMaxModelCalls;
    if (ok('default_max_duration')) payload.default_max_duration = this.defaultMaxDuration;
    if (
      ok('default_resources') &&
      (this.defaultResCpuReq ||
        this.defaultResMemReq ||
        this.defaultResCpuLim ||
        this.defaultResMemLim ||
        this.defaultResDisk)
    ) {
      const defaultResources: Record<string, unknown> = {};
      if (this.defaultResCpuReq || this.defaultResMemReq) {
        defaultResources.requests = {
          cpu: this.defaultResCpuReq || undefined,
          memory: this.defaultResMemReq || undefined,
        };
      }
      if (this.defaultResCpuLim || this.defaultResMemLim) {
        defaultResources.limits = {
          cpu: this.defaultResCpuLim || undefined,
          memory: this.defaultResMemLim || undefined,
        };
      }
      if (this.defaultResDisk) defaultResources.disk = this.defaultResDisk;
      payload.default_resources = defaultResources;
    }

    // Default model settings
    if (ok('default_model')) {
      const resolvedModel =
        this.defaultModelSelection === 'other'
          ? this.defaultCustomModelId.trim()
          : this.defaultModelSelection;
      payload.default_model = resolvedModel || '';
    }
    // An unset level is sent as null, which clears it; the server rejects
    // 0 rather than treating it as a clear (ptone/scion#3898).
    if (ok('default_thinking_level')) {
      payload.default_thinking_level = this.defaultThinkingLevel ?? null;
    }
    if (ok('default_max_agent_role')) {
      payload.default_max_agent_role = this.defaultMaxAgentRole || '';
    }
    if (ok('default_agent_role')) {
      payload.default_agent_role = this.defaultAgentRole || '';
    }
    if (
      ok('default_runtime_broker') &&
      this.defaultRuntimeBroker !== this.loadedDefaultRuntimeBroker
    ) {
      payload.default_runtime_broker = this.defaultRuntimeBroker || '';
    }
    // Sent unconditionally (not `|| undefined`): an explicit "" clears the
    // field server-side (admin_settings.go's `DefaultTimezone *string`
    // check), matching the default-agent-limits precedent above
    // (ptone/scion#860). `|| undefined` would omit the key on clear and
    // leave the stored value unchanged.
    if (ok('default_timezone')) {
      payload.default_timezone = this.defaultTimezone || '';
    }
    // GCP identity defaults: same "" = delete contract. The service account
    // only applies in "assign" mode, so it is cleared for any other mode
    // (mirrors buildLayer1Payload).
    if (ok('default_gcp_identity_mode')) {
      payload.default_gcp_identity_mode = this.defaultGCPIdentityMode || '';
    }
    if (ok('default_gcp_identity_service_account_id')) {
      const said = this.gcpIdentitySAIDForPayload(ok);
      if (said !== undefined) payload.default_gcp_identity_service_account_id = said;
    }

    // Server — file mode deep-merges each server section, so an omitted
    // field keeps its stored value. Send every shown field, a cleared one
    // as "" / 0 / [] (explicit empties delete the key), so clearing a field
    // in the form still clears it in settings.yaml (ptone/scion#2938).
    // Masked secrets still showing "********" are left out to keep them.
    const server: Record<string, unknown> = {};
    if (ok('server.mode')) server.mode = this.serverMode || '';
    if (ok('server.log_level')) server.log_level = this.logLevel || '';

    // Hub server
    const hub: Record<string, unknown> = {};
    if (ok('server.hub.port')) hub.port = this.hubPort || 0;
    if (ok('server.hub.host')) hub.host = this.hubHost || '';
    if (ok('server.hub.public_url')) hub.public_url = this.hubPublicUrl || '';
    this.addMonitoringDashboardUrl(hub, ok);
    if (ok('server.hub.read_timeout')) hub.read_timeout = this.hubReadTimeout || '';
    if (ok('server.hub.write_timeout')) hub.write_timeout = this.hubWriteTimeout || '';
    if (ok('server.hub.admin_emails')) {
      hub.admin_emails = this.hubAdminEmails
        ? this.hubAdminEmails
            .split(',')
            .map((s) => s.trim())
            .filter(Boolean)
        : [];
    }
    if (ok('server.hub.soft_delete_retention'))
      hub.soft_delete_retention = this.hubSoftDeleteRetention || '';
    if (
      ok('server.hub.soft_delete_retain_files') &&
      this.hubSoftDeleteRetainFiles !== this.loadedHubSoftDeleteRetainFiles
    )
      hub.soft_delete_retain_files = this.hubSoftDeleteRetainFiles;
    if (
      ok('server.hub.auto_suspend_stalled') &&
      this.hubAutoSuspendStalled !== this.loadedHubAutoSuspendStalled
    )
      hub.auto_suspend_stalled = this.hubAutoSuspendStalled;
    if (ok('server.hub.stalled_threshold')) hub.stalled_threshold = this.hubStalledThreshold;
    if (
      ok('server.hub.auto_suspend_idle') &&
      this.hubAutoSuspendIdle !== this.loadedHubAutoSuspendIdle
    )
      hub.auto_suspend_idle = this.hubAutoSuspendIdle;
    if (ok('server.hub.idle_suspend_after')) hub.idle_suspend_after = this.hubIdleSuspendAfter;
    this.addHubAutoShutoff(hub, ok);
    // Only a start timing the user changed is sent: a settings.yaml save
    // that sends any start key is range-checked on the merged values, so
    // sending them all would let a stored out-of-range value block an
    // unrelated save (ptone/scion#3925).
    for (const t of START_TIMINGS) {
      const v = this.hubStartTimings[t.key];
      if (ok(`server.hub.${t.key}`) && v !== this.loadedStartTimings[t.key]) hub[t.key] = v;
    }
    if (
      ok('server.hub.gcp_iam_check_mode') &&
      this.hubGcpIamCheckMode !== this.loadedGcpIamCheckMode
    )
      hub.gcp_iam_check_mode = this.hubGcpIamCheckMode;
    if (
      ok('server.hub.gcp_iam_deny_unknown_policy') &&
      this.hubGcpIamDenyUnknownPolicy !== this.loadedGcpIamDenyUnknownPolicy
    )
      hub.gcp_iam_deny_unknown_policy = this.hubGcpIamDenyUnknownPolicy;
    this.addHubObservability(hub, ok);
    this.addHubUploads(hub, ok);
    server.hub = hub;

    // Broker
    const broker: Record<string, unknown> = {};
    if (ok('server.broker.enabled')) broker.enabled = this.brokerEnabled;
    if (ok('server.broker.port')) broker.port = this.brokerPort || 0;
    if (ok('server.broker.host')) broker.host = this.brokerHost || '';
    if (ok('server.broker.hub_endpoint')) broker.hub_endpoint = this.brokerHubEndpoint || '';
    if (ok('server.broker.container_hub_endpoint'))
      broker.container_hub_endpoint = this.brokerContainerHubEndpoint || '';
    if (ok('server.broker.broker_name')) broker.broker_name = this.brokerName || '';
    if (ok('server.broker.broker_nickname')) broker.broker_nickname = this.brokerNickname || '';
    if (ok('server.broker.auto_provide') && this.brokerAutoProvide !== this.loadedBrokerAutoProvide)
      broker.auto_provide = this.brokerAutoProvide;
    const fileBrokerInstances = this.brokerInstancesForPayload(ok);
    if (fileBrokerInstances !== undefined) broker.instances = fileBrokerInstances;
    server.broker = broker;

    // Database
    const database: Record<string, unknown> = {};
    if (ok('server.database.driver')) database.driver = this.dbDriver || '';
    if (ok('server.database.url') && this.dbUrl !== '********') database.url = this.dbUrl || '';
    server.database = database;

    // Auth
    const auth: Record<string, unknown> = {};
    if (ok('server.auth.dev_mode')) auth.dev_mode = this.authDevMode;
    if (ok('server.auth.dev_token') && this.authDevToken !== '********')
      auth.dev_token = this.authDevToken || '';
    if (ok('server.auth.authorized_domains')) {
      auth.authorized_domains = this.authAuthorizedDomains
        ? this.authAuthorizedDomains
            .split(',')
            .map((s) => s.trim())
            .filter(Boolean)
        : [];
    }
    if (
      ok('server.auth.user_access_mode') &&
      this.authUserAccessMode !== this.loadedAuthUserAccessMode
    ) {
      auth.user_access_mode = this.authUserAccessMode || '';
    }
    if (
      ok('server.auth.default_user_role') &&
      this.authDefaultUserRole !== this.loadedAuthDefaultUserRole
    ) {
      auth.default_user_role = this.authDefaultUserRole || '';
    }
    if (ok('server.auth.allow_self_service_merge')) {
      putTriState(
        auth,
        'allow_self_service_merge',
        this.authAllowSelfServiceMerge,
        this.loadedAuthAllowSelfServiceMerge
      );
    }
    server.auth = auth;

    // Storage
    const storage: Record<string, unknown> = {};
    if (ok('server.storage.provider')) storage.provider = this.storageProvider || '';
    if (ok('server.storage.bucket')) storage.bucket = this.storageBucket || '';
    if (ok('server.storage.local_path')) storage.local_path = this.storageLocalPath || '';
    if (ok('server.storage.region')) storage.region = this.storageRegion || '';
    if (ok('server.storage.endpoint')) storage.endpoint = this.storageEndpoint || '';
    if (ok('server.storage.force_path_style'))
      storage.force_path_style = this.storageForcePathStyle;
    server.storage = storage;

    // Secrets
    const secrets: Record<string, unknown> = {};
    if (ok('server.secrets.backend')) secrets.backend = this.secretsBackend || '';
    if (ok('server.secrets.gcp_project_id'))
      secrets.gcp_project_id = this.secretsGCPProjectId || '';
    if (ok('server.secrets.gcp_replication_locations')) {
      secrets.gcp_replication_locations = this.secretsGCPReplicationLocations
        ? this.secretsGCPReplicationLocations
            .split(',')
            .map((s) => s.trim())
            .filter(Boolean)
        : [];
    }
    server.secrets = secrets;

    // Message Broker
    if (ok('server.message_broker.enabled')) {
      server.message_broker = {
        enabled: this.messageBrokerEnabled,
        type: ok('server.message_broker.type') ? this.messageBrokerType || '' : undefined,
      };
    }

    // Native Chat
    if (
      ok('server.native_chat.enabled') &&
      this.nativeChatEnabled !== this.loadedNativeChatEnabled
    ) {
      server.native_chat = { enabled: this.nativeChatEnabled };
    }

    // MCP Server (file mode — omit hub_endpoint, which is never API-writable).
    const mcpFile: Record<string, unknown> = this.buildMcpLayer1Block(ok);
    if (ok('server.mcp.host') && this.mcpHost) mcpFile.host = this.mcpHost;
    if (ok('server.mcp.port') && this.mcpPort !== null) mcpFile.port = this.mcpPort;
    if (Object.keys(mcpFile).length > 0) server.mcp = mcpFile;

    // Preserve notification channels and OAuth from raw config
    // (server.github_app is managed under Integrations → GitHub and omitted
    // here so the server keeps what it has stored).
    // A block still holding a masked secret is the unedited GET value: omit
    // it so the server keeps what it has stored (file mode merges the server
    // section key by key).
    const ncFile = this.rawConfig?.server?.notification_channels;
    if (ncFile && !containsMaskedValue(ncFile)) {
      server.notification_channels = ncFile;
    }
    const oauthFile = this.rawConfig?.server?.oauth;
    if (oauthFile && !containsMaskedValue(oauthFile)) {
      server.oauth = oauthFile;
    }

    payload.server = server;

    // Telemetry. The tri-state switches go in only when changed; the file
    // save merges telemetry key by key, so an omitted key is kept.
    const telemetry: Record<string, unknown> = {};
    if (ok('telemetry.enabled')) {
      putTriState(telemetry, 'enabled', this.telemetryEnabled, this.loadedTelemetryEnabled);
    }
    if (ok('telemetry.cloud.enabled')) {
      const cloud: Record<string, unknown> = {
        endpoint: ok('telemetry.cloud.endpoint')
          ? this.telemetryCloudEndpoint || undefined
          : undefined,
        protocol: ok('telemetry.cloud.protocol')
          ? this.telemetryCloudProtocol || undefined
          : undefined,
        provider: ok('telemetry.cloud.provider')
          ? this.telemetryCloudProvider || undefined
          : undefined,
        gcp_project_id: ok('telemetry.cloud.gcp_project_id')
          ? this.telemetryCloudGcpProjectId || undefined
          : undefined,
      };
      putTriState(cloud, 'enabled', this.telemetryCloudEnabled, this.loadedTelemetryCloudEnabled);
      if (ok('telemetry.cloud.cloud_logging')) {
        putTriState(
          cloud,
          'cloud_logging',
          this.telemetryCloudCloudLogging,
          this.loadedTelemetryCloudCloudLogging
        );
      }
      // An all-empty block is left out, so settings.yaml gets no empty
      // cloud: {} section.
      if (hasDefinedValue(cloud)) telemetry.cloud = cloud;
    }
    if (ok('telemetry.hub.enabled')) {
      const hub: Record<string, unknown> = {
        report_interval: ok('telemetry.hub.report_interval')
          ? this.telemetryHubReportInterval || undefined
          : undefined,
      };
      putTriState(hub, 'enabled', this.telemetryHubEnabled, this.loadedTelemetryHubEnabled);
      if (hasDefinedValue(hub)) telemetry.hub = hub;
    }
    if (Object.keys(telemetry).length > 0) {
      payload.telemetry = telemetry;
    }

    // Auto-expose ports, quotas, agent secrets (tri-state switches)
    this.putTriStateSections(payload, ok);

    // Harness configs — always send edited state (including empty objects) so
    // the backend can distinguish "no change" from "cleared".
    if (ok('harness_configs')) payload.harness_configs = this.harnessConfigsMap;

    return payload;
  }

  private clearSaveErrors(): void {
    this.error = null;
    this.successMessage = null;
    this.reloadResult = null;
    this.ignoredKeysNotice = null;
    this.saveWarningsNotice = null;
    this.validationErrors = null;
    this.conflictInfo = null;
    this.safetyNetKeys = null;
  }

  private async handleSave(): Promise<void> {
    this.saving = true;
    this.clearSaveErrors();

    try {
      // A workstation hub splits the full payload itself: Layer-1 keys go to
      // the DB, the rest to settings.yaml.
      const payload = this.buildSavePayload();
      if (Object.keys(payload).filter((k) => k !== 'expected_revisions').length === 0) {
        this.successMessage = 'No changes to save';
        return;
      }
      const res = await apiFetch('/api/v1/admin/server-config', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });

      if (!res.ok) {
        await this.handleSaveError(res);
        return;
      }
      // The save can change what GET /api/v1/settings/public returns (chat
      // toggle, telemetry and auto-expose defaults, hub agent defaults,
      // agent_secrets.user_scope_only); drop this tab's cached copy.
      invalidatePublicSettings();
      void getPublicSettings();

      const result = (await res.json()) as {
        reload?: ReloadResult;
        ignored_keys?: string[];
        warnings?: string[];
      };
      this.reloadResult = result.reload ?? null;
      const ignoredKeys =
        result.ignored_keys && result.ignored_keys.length > 0 ? result.ignored_keys : null;

      // Reload the form with fresh data
      await this.loadConfig();
      this.successMessage = 'Settings saved successfully';
      // Restore ignored_keys notice after loadConfig clears it
      this.ignoredKeysNotice = ignoredKeys;
      this.saveWarningsNotice =
        result.warnings && result.warnings.length > 0 ? result.warnings : null;
    } catch {
      this.error = 'Failed to save settings';
    } finally {
      this.saving = false;
    }
  }

  private async handleSaveError(res: Response): Promise<void> {
    // Both envelopes the hub sends are read here: flat {error: "<code>",
    // ...} and the writeError helper's nested {error: {code, message,
    // details}} (see shared/settings-save-errors.ts, ptone/scion#3923). A
    // body that is not JSON, or JSON that is not an object (null, a bare
    // string/number, an array), classifies as generic with no message, so
    // it shows 'Failed to save settings'.
    const err = await readSettingsSaveError(res, { sectionKoanfPaths: this.sectionKoanfPaths });

    switch (err.kind) {
      case 'validation':
        this.validationErrors = err.fieldErrors;
        this.scrollToFirstError();
        return;

      case 'conflict':
        this.conflictInfo = {
          message: err.message || 'Settings have been changed since you loaded this page.',
          conflicted: err.conflicted,
          appliedKeys: err.appliedKeys,
          pendingRestart: err.pendingRestart,
          skipped: err.skipped,
        };
        return;

      case 'layer0':
        this.safetyNetKeys = err.keys;
        console.log('[admin-server-config] layer0_rejected — bootstrap keys in payload:', err.keys);
        return;

      case 'generic':
        if (KEYS_REJECTED_CODES.has(err.code)) {
          // Nothing was saved; name the offending keys, as the docs say.
          const message = err.message || 'Some settings could not be saved.';
          this.error = err.keys.length > 0 ? `${message} Keys: ${err.keys.join(', ')}` : message;
          return;
        }
        // Generic message, plus the server's message text when it sent
        // one (flat body.message or nested body.error.message).
        this.error = genericSaveErrorText(err, 'Failed to save settings');
    }
  }

  /** Inline validation and deployment-managed messages for one field. */
  private renderFieldErrors(koanfKey: string): typeof nothing | ReturnType<typeof html> {
    const messages = fieldErrorMessages(this.validationErrors, koanfKey);
    const layer0Keys = this.safetyNetKeys ?? [];
    const layer0 = layer0Keys.some((k) => k === koanfKey || k.startsWith(`${koanfKey}.`));
    if (messages.length === 0 && !layer0) return nothing;
    // No role="alert" here: the section summary and the page banner already
    // announce the errors.
    return html`${renderFieldErrorMessages(messages, koanfKey)}${layer0
      ? html`<span class="field-error" data-field-error=${koanfKey}
          ><code>${koanfKey}</code> is managed by deployment configuration and cannot be changed
          here.</span
        >`
      : nothing}`;
  }

  /**
   * Validation entries for a settings section: those the server reported
   * under the section, and those whose key is one of its koanf paths.
   */
  private sectionValidationErrors(sectionName: string): SettingsFieldError[] {
    if (!this.validationErrors) return [];
    const paths = this.sectionKoanfPaths?.[sectionName] ?? [];
    return this.validationErrors.filter(
      (e) =>
        e.section === sectionName ||
        (e.key !== null && paths.some((p) => e.key === p || e.key!.startsWith(`${p}.`)))
    );
  }

  private renderSectionErrorSummary(sectionName: string): typeof nothing | ReturnType<typeof html> {
    return renderSectionErrorSummary(this.sectionValidationErrors(sectionName), sectionName);
  }

  private scrollToFirstError(): void {
    requestAnimationFrame(() => {
      const el = this.shadowRoot?.querySelector('.validation-errors');
      el?.scrollIntoView({ behavior: 'smooth', block: 'start' });
    });
  }

  override render() {
    const meta = this.pageMeta;
    return html`
      <div class="header">
        <sl-icon name=${meta.icon}></sl-icon>
        <h1>${meta.title}</h1>
      </div>
      <p class="header-description">${meta.description}</p>

      ${this.loading ? nothing : this.renderEnvOverrideBanner()} ${this.renderSupersededPanel()}
      ${this.renderConflictBanner()} ${this.renderValidationErrors()}
      ${this.renderSafetyNetNotice()} ${this.renderIgnoredKeysNotice()}
      ${this.renderSaveWarningsNotice()} ${this.renderResetConfirmDialog()}
      ${this.error ? html`<div class="status-message error">${this.error}</div>` : nothing}
      ${this.successMessage
        ? html`<div class="status-message success">
            ${this.successMessage} ${this.reloadResult ? this.renderReloadInfo() : nothing}
          </div>`
        : nothing}
      ${this.loading
        ? html`<div class="loading-container"><sl-spinner></sl-spinner></div>`
        : this.renderForm()}
    `;
  }

  // ── Settings-DB UI helpers ──

  /**
   * Renders a warning banner when the serving node reports env-var overrides
   * on Layer-1 settings keys. Lists affected fields in human-readable form.
   */
  private renderEnvOverrideBanner(): typeof nothing | ReturnType<typeof html> {
    const scopedOverrides = this.envOverrides.filter((key) => this.isKeyInScope(key));
    if (scopedOverrides.length === 0) return nothing;
    return html`
      <details class="env-override-banner">
        <summary>
          <span class="disclosure-arrow">&#9654;</span>
          <sl-icon name="exclamation-triangle"></sl-icon>
          Some settings are overridden by environment variables on this node
        </summary>
        <div class="env-override-banner-keys">
          ${scopedOverrides.map((key) => html`<code>${KOANF_KEY_LABELS[key] || key}</code>`)}
        </div>
      </details>
    `;
  }

  /**
   * Renders an inline badge on form fields whose koanf key(s) appear in
   * env_overrides. Pass one or more koanf keys; badge renders if any match.
   */
  private renderEnvBadge(...koanfKeys: string[]): typeof nothing | ReturnType<typeof html> {
    return renderKeysEnvBadge(this.envOverrides, this.envValues, koanfKeys);
  }

  /**
   * The environment value of a Layer-0 field. In effect: the primary
   * "In effect on this node" line, and the control below holds the saved
   * value, which is not in effect here. Not in effect: a secondary line
   * noting that a start-up default or flag wins.
   */
  private renderEnvValueLine(ev: EnvKeyValue): ReturnType<typeof html> {
    return envValueLineView(ev);
  }

  /**
   * The stored settings.yaml value of a read-only Layer-0 field whose
   * environment value is in effect, labelled as not in effect. Callers show
   * it only when the server reports saved_differs.
   */
  private renderSavedNotInEffect(displayValue: string): ReturnType<typeof html> {
    return html`<span class="hint env-value-saved"
      >settings.yaml value, not in effect on this node: <code>${displayValue || '—'}</code></span
    >`;
  }

  /**
   * The stored content URL, read-only, with the status the hub reports for
   * it (content_url_status): a badge and a one-line reason. Not shown when
   * the hub reports no status.
   */
  private renderContentUrlStatus(): typeof nothing | ReturnType<typeof html> {
    const st = this.contentUrlStatus;
    if (!st) return nothing;
    const t = contentUrlStatusText(st);
    return html`<div class="form-field full-width content-url-status">
      <label>Content URL</label>
      <span class="hint">Read-only here; set through the server-config API</span>
      <span class="read-only-value">${this.hubContentUrl || '—'}</span>
      <sl-badge variant=${t.variant}>${t.badge}</sl-badge>
      <span class="hint content-url-status-reason">${t.reason}</span>
    </div>`;
  }

  /**
   * The hub URL in effect on this hub and where it came from, as resolved at
   * startup.
   */
  private renderPublicUrlInEffect(): typeof nothing | ReturnType<typeof html> {
    const st = this.publicUrlStatus;
    if (!st || !st.effective) return nothing;
    return html`<span class="hint public-url-in-effect"
      >In effect: <code>${st.effective}</code> (from ${st.source})</span
    >`;
  }

  /**
   * The one image_registry badge, from the server's provenance: when
   * SCION_IMAGE_REGISTRY sets the hub-wide value, and every Runtime Broker
   * whose SCION_IMAGE_REGISTRY overrides it for its agents (ptone/scion#3916).
   */
  private renderImageRegistryBadge(): typeof nothing | ReturnType<typeof html> {
    const lines = imageRegistryBadgeLines(this.imageRegistryProvenance);
    if (lines.length === 0) return nothing;
    return html`
      <span class="env-badge image-registry-badge">
        <sl-icon name="exclamation-triangle"></sl-icon>
        ${lines.map((l, i) => html`${i > 0 ? html`<br />` : nothing}${l}`)}
      </span>
    `;
  }

  /** What a profile without a saved image_registry inherits, and from where. */
  private renderProfileInheritedHint(
    name: string,
    saved: string | undefined
  ): typeof nothing | ReturnType<typeof html> {
    const hint = profileInheritedHint(this.imageRegistryProvenance, name, saved);
    return hint ? html`<span class="hint image-registry-inherited">${hint}</span>` : nothing;
  }

  /**
   * The env-override badge shared by renderEnvBadge and renderEnvBadgeUnder.
   * inEffect false (the server reports that a start-up default or flag wins
   * over the environment value) says so instead of claiming an override.
   */
  private envBadgeTemplate(inEffect = true): ReturnType<typeof html> {
    return envBadgeView(inEffect);
  }

  /**
   * Renders the env-override badge for a Layer-0 map-valued section whose
   * env_overrides entries are leaf keys under the section.
   */
  private renderEnvBadgeUnder(prefix: string): typeof nothing | ReturnType<typeof html> {
    return envBadgeUnderView(this.envOverrides, this.envValues, prefix);
  }

  /**
   * Renders per-section origin caption. Seeded sections show a tracking message;
   * managed sections show source/revision/updated_by/updated_at metadata.
   */
  private renderSectionMeta(sectionName: string): typeof nothing | ReturnType<typeof html> {
    if (!this.sectionMetadata) return nothing;
    const meta = this.sectionMetadata[sectionName];
    if (!meta) return nothing;

    if (this.settingsTier === 'db' && meta.origin === 'seeded') {
      return html`<div class="seeded-caption">
        Tracking deployment configuration — will re-sync on restart until edited
      </div>`;
    }

    const sourceLabel =
      meta.source === 'db' ? 'Database' : meta.source === 'file' ? 'File' : 'Default';
    const sourceIcon =
      meta.source === 'db' ? 'database' : meta.source === 'file' ? 'file-earmark' : 'gear';

    return html`
      <div class="section-meta">
        <span class="section-meta-item">
          <sl-icon name=${sourceIcon}></sl-icon>
          Source: ${sourceLabel}${meta.revision ? html` (rev ${meta.revision})` : nothing}
        </span>
        ${meta.updated_by
          ? html`<span class="section-meta-item">
              <sl-icon name="person"></sl-icon>
              ${meta.updated_by}
            </span>`
          : nothing}
        ${meta.updated_at
          ? html`<span class="section-meta-item">
              <sl-icon name="clock"></sl-icon>
              ${formatInstantWithZone(meta.updated_at) || meta.updated_at}
            </span>`
          : nothing}
      </div>
    `;
  }

  /** Returns true if the given koanf key is superseded in a managed section. */
  private isSuperseded(koanfKey: string): boolean {
    if (!this.supersededKeys) return false;
    return Object.values(this.supersededKeys).some((keys) =>
      keys.some((sk) => sk.key === koanfKey)
    );
  }

  /** Renders a blue ⓘ badge next to a superseded field. */
  private renderSupersededBadge(koanfKey: string): typeof nothing | ReturnType<typeof html> {
    if (!this.isSuperseded(koanfKey)) return nothing;
    return html`<span
      class="superseded-badge"
      title="A deployment-provided value differs and is superseded by this database value"
    >
      <sl-icon name="info-circle"></sl-icon>
      ⓘ Superseded
    </span>`;
  }

  /** Renders the page-top panel listing all superseded keys in the current page scope. */
  private renderSupersededPanel(): typeof nothing | ReturnType<typeof html> {
    if (!this.supersededKeys) return nothing;
    const allKeys: { section: string; key: string; source: string }[] = [];
    for (const [section, keys] of Object.entries(this.supersededKeys)) {
      for (const sk of keys) {
        if (this.isKeyInScope(sk.key)) {
          allKeys.push({ section, key: sk.key, source: sk.source });
        }
      }
    }
    if (allKeys.length === 0) return nothing;

    const sourceLabel = (s: string) => {
      switch (s) {
        case 'seed_env':
          return 'SCION_SEED_*';
        case 'yaml':
          return 'settings.yaml';
        case 'server_env':
          return 'SCION_SERVER_*';
        case 'default':
          return 'built-in default';
        default:
          return s;
      }
    };

    return html`
      <div class="superseded-panel">
        <div class="superseded-panel-title">
          <sl-icon name="info-circle"></sl-icon>
          Deployment values superseded by database settings
        </div>
        <ul class="superseded-panel-list">
          ${allKeys.map(
            (sk) => html`
              <li>
                <code>${KOANF_KEY_LABELS[sk.key] || sk.key}</code>
                <span class="superseded-source">(from ${sourceLabel(sk.source)})</span>
              </li>
            `
          )}
        </ul>
      </div>
    `;
  }

  /** Returns true if a section is managed and can be reset to bootstrap. */
  private canResetSection(sectionName: string): boolean {
    if (this.settingsTier !== 'db' || !this.sectionMetadata) return false;
    const meta = this.sectionMetadata[sectionName];
    return meta?.origin === 'managed';
  }

  /** Handles the per-section "Reset to bootstrap" action. */
  private async handleResetSection(sectionName: string): Promise<void> {
    this.resettingSection = true;
    try {
      const resp = await apiFetch(
        `/api/v1/admin/server-config/sections/${encodeURIComponent(sectionName)}`,
        { method: 'DELETE' }
      );
      if (!resp.ok) {
        const errText = await resp.text();
        this.error = `Reset failed: ${errText}`;
        return;
      }
      // Like a save, a reset can change GET /api/v1/settings/public.
      invalidatePublicSettings();
      void getPublicSettings();
      this.resetConfirmSection = null;
      await this.loadConfig();
      this.successMessage = `Section "${sectionName}" has been reset to deployment configuration.`;
    } catch (e) {
      this.error = `Reset failed: ${e instanceof Error ? e.message : String(e)}`;
    } finally {
      this.resettingSection = false;
    }
  }

  /**
   * Renders a section header with title and optional "Reset to bootstrap" button
   * for managed sections in DB mode.
   */
  private renderSectionHeader(title: string, sectionName?: string): ReturnType<typeof html> {
    return html`${this.renderSectionHeaderTitle(title, sectionName)}${sectionName
      ? this.renderSectionErrorSummary(sectionName)
      : nothing}`;
  }

  private renderSectionHeaderTitle(title: string, sectionName?: string): ReturnType<typeof html> {
    if (sectionName && this.canResetSection(sectionName)) {
      return html`
        <div class="section-header">
          <h3>${title}</h3>
          <sl-button
            size="small"
            variant="default"
            ?loading=${this.resettingSection && this.resetConfirmSection === sectionName}
            @click=${() => {
              this.resetConfirmSection = sectionName;
            }}
          >
            <sl-icon slot="prefix" name="arrow-counterclockwise"></sl-icon>
            Reset to bootstrap
          </sl-button>
        </div>
      `;
    }
    return html`<h3 class="section-title">${title}</h3>`;
  }

  /**
   * Human-readable field list for stored sections whose fields span multiple
   * UI cards, shown in the Reset to bootstrap confirmation dialog.
   */
  private static readonly SECTION_RESET_FIELDS: Record<string, string> = {
    access: 'User Access Mode, Default User Role, Admin Emails, and Authorized Domains',
  };

  /** Renders the reset confirmation dialog. */
  private renderResetConfirmDialog(): typeof nothing | ReturnType<typeof html> {
    if (!this.resetConfirmSection) return nothing;
    const affectedFields =
      ScionPageAdminServerConfig.SECTION_RESET_FIELDS[this.resetConfirmSection];
    return html`
      <sl-dialog
        label="Reset to Bootstrap"
        ?open=${!!this.resetConfirmSection}
        @sl-request-close=${() => {
          this.resetConfirmSection = null;
        }}
      >
        <div class="reset-confirm-text">
          This will revert the <strong>${this.resetConfirmSection}</strong> section${affectedFields
            ? html` (${affectedFields})`
            : nothing}
          to its deployment-provided values. Any admin-set values in this section will be lost.
          Continue?
        </div>
        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.resetConfirmSection = null;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          ?loading=${this.resettingSection}
          @click=${() => {
            if (this.resetConfirmSection) {
              void this.handleResetSection(this.resetConfirmSection);
            }
          }}
        >
          Reset
        </sl-button>
      </sl-dialog>
    `;
  }

  /**
   * Renders a non-blocking notice when the PUT response reports that some
   * submitted fields were not persisted (ignored_keys).
   */
  private renderIgnoredKeysNotice(): typeof nothing | ReturnType<typeof html> {
    if (!this.ignoredKeysNotice || this.ignoredKeysNotice.length === 0) return nothing;
    return html`
      <div class="ignored-keys-notice">
        <strong>Note:</strong> Some submitted fields were not persisted:
        ${this.ignoredKeysNotice.map((k) => html` <code>${k}</code>`)}
      </div>
    `;
  }

  /** Renders the warnings the last save returned; the save went through. */
  private renderSaveWarningsNotice(): typeof nothing | ReturnType<typeof html> {
    if (!this.saveWarningsNotice || this.saveWarningsNotice.length === 0) return nothing;
    return html`
      <div class="ignored-keys-notice save-warnings-notice">
        <strong>Saved with warnings:</strong>
        <ul>
          ${this.saveWarningsNotice.map((w) => html`<li>${w}</li>`)}
        </ul>
      </div>
    `;
  }

  private renderValidationErrors(): typeof nothing | ReturnType<typeof html> {
    if (!this.validationErrors || this.validationErrors.length === 0) return nothing;
    // Group by the section the server named; entries without one (a nested
    // validation_error naming no field) are listed under "General".
    const groups = new Map<string, SettingsFieldError[]>();
    for (const e of this.validationErrors) {
      const name = e.section ?? 'General';
      const list = groups.get(name) ?? [];
      list.push(e);
      groups.set(name, list);
    }
    return html`
      <div class="validation-errors" role="alert">
        <div class="validation-errors-title">
          <sl-icon name="exclamation-circle"></sl-icon>
          Some settings could not be saved due to validation errors
        </div>
        ${[...groups.entries()].map(
          ([section, errors]) => html`
            <div class="validation-errors-section">
              <div class="validation-errors-section-name">${section}</div>
              <ul class="validation-errors-list">
                ${errors.map(
                  (err) => html`
                    <li>
                      ${err.key || err.path ? html`<code>${err.key ?? err.path}</code>` : nothing}
                      ${err.message}
                    </li>
                  `
                )}
              </ul>
            </div>
          `
        )}
      </div>
    `;
  }

  /**
   * The saved keys of a settings save, as the success notice and the 409
   * conflict banner both list them: applied to the running hub now, saved
   * but taking effect only after a restart, and saved but not in use. One
   * renderer, so the two cannot drift apart. An empty list renders nothing.
   */
  private renderSavedKeyLists(
    applied: string[],
    pending: string[],
    skipped: SkippedKey[]
  ): ReturnType<typeof html> {
    return html`
      ${applied.length > 0
        ? html`<div class="applied applied-keys">Applied now: ${applied.join(', ')}</div>`
        : nothing}
      ${pending.length > 0
        ? html`<div class="restart pending-restart">
            Saved; applies after restart: ${pending.join(', ')}
          </div>`
        : nothing}
      ${skipped.length > 0
        ? html`<div class="skipped skipped-keys">
            Saved but not applied:
            <ul>
              ${skipped.map((s) => html`<li><code>${s.key}</code>: ${s.reason}</li>`)}
            </ul>
          </div>`
        : nothing}
    `;
  }

  /**
   * The keys the sections written before a 409 conflict saved
   * (ptone/scion#4467): those sections stay saved, so a restart-required key
   * among them must still be shown.
   */
  private renderConflictSavedKeys(c: ConflictInfo): typeof nothing | ReturnType<typeof html> {
    if (c.appliedKeys.length === 0 && c.pendingRestart.length === 0 && c.skipped.length === 0) {
      return nothing;
    }
    return html`
      <div class="conflict-saved">
        <div>Changes to the other sections were saved before the conflict:</div>
        ${this.renderSavedKeyLists(c.appliedKeys, c.pendingRestart, c.skipped)}
      </div>
    `;
  }

  private renderConflictBanner(): typeof nothing | ReturnType<typeof html> {
    if (!this.conflictInfo) return nothing;
    return html`
      <div class="conflict-banner">
        <div class="conflict-banner-title">
          <sl-icon name="exclamation-triangle"></sl-icon>
          Settings have been changed since you loaded this page
        </div>
        <div>
          Reload to see the latest values, then make your changes again. Unsaved edits on this page
          are discarded.
        </div>
        ${this.conflictInfo.conflicted.length > 0
          ? html`<div class="conflict-banner-sections">
              Changed: ${this.conflictInfo.conflicted.map((c) => html` <code>${c.section}</code>`)}
            </div>`
          : nothing}
        ${this.renderConflictSavedKeys(this.conflictInfo)}
        <div class="conflict-banner-actions">
          <sl-button
            size="small"
            variant="warning"
            @click=${() => {
              // Drop every save error and refetch, so the form shows only
              // server state (populateForm resets each field).
              this.clearSaveErrors();
              void this.loadConfig();
            }}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Reload
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderScratchpadConflictBanner(): typeof nothing | ReturnType<typeof html> {
    if (!this.scratchpadConflict) return nothing;
    return html`
      <div class="conflict-banner" role="alert" data-conflict-banner="project_defaults">
        <div class="conflict-banner-title">
          <sl-icon name="exclamation-triangle"></sl-icon>
          Project defaults have been changed since you loaded this page
        </div>
        <div>Reload to see the latest value, then try your change again.</div>
        ${this.scratchpadConflict.conflicted.length > 0
          ? html`<div class="conflict-banner-sections">
              Changed:
              ${this.scratchpadConflict.conflicted.map((c) => html` <code>${c.section}</code>`)}
            </div>`
          : nothing}
        <div class="conflict-banner-actions">
          <sl-button
            size="small"
            variant="warning"
            @click=${() => {
              this.scratchpadConflict = null;
              this.scratchpadError = null;
              void this.loadProjectDefaults();
            }}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Reload
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderSafetyNetNotice(): typeof nothing | ReturnType<typeof html> {
    if (!this.safetyNetKeys || this.safetyNetKeys.length === 0) return nothing;
    return html`
      <div class="safety-net-notice">
        <strong>Unexpected error:</strong> The following bootstrap settings were included in the
        save request but cannot be changed here:
        ${this.safetyNetKeys.map((k) => html` <code>${k}</code>`)}
        <br />
        <span style="font-size: 0.75rem; color: var(--scion-text-muted, #64748b);">
          These settings are managed via deployment configuration (settings.yaml / env). This error
          should not normally occur — check the browser console for details.
        </span>
      </div>
    `;
  }

  private renderReloadInfo() {
    const r = this.reloadResult;
    if (!r) return nothing;
    // With the key-level lists, the section-level applied list is replaced
    // by them; only the settings.yaml changes applied live keep the line.
    const keyLevel = r.applied_keys !== undefined || r.pending_restart !== undefined;
    const reloaded = keyLevel ? (r.file_applied ?? []) : (r.applied ?? []);
    return html`
      <div class="reload-info">
        ${reloaded.length > 0
          ? html`<div class="applied">Reloaded: ${reloaded.join(', ')}</div>`
          : nothing}
        ${this.renderSavedKeyLists(r.applied_keys ?? [], r.pending_restart ?? [], r.skipped ?? [])}
        ${r.requires_restart && r.requires_restart.length > 0
          ? html`<div class="restart">Requires restart: ${r.requires_restart.join(', ')}</div>`
          : nothing}
        ${r.error ? html`<div class="error">Reload error: ${r.error}</div>` : nothing}
      </div>
    `;
  }

  /** @internal */
  getHarnessConfigBlockers(): ServerConfigBlocker[] {
    if (!this.hasHarnessConfigErrors) return [];
    return [
      {
        id: 'harness-config',
        className: 'error',
        message:
          'Cannot save: one or more harness config entries contain invalid JSON. Fix the errors on the Runtimes & Profiles tab before saving.',
      },
    ];
  }

  /** @internal */
  getPlacementBlockers(): ServerConfigBlocker[] {
    if (!this.hasPlacementErrors) return [];
    return [
      {
        id: 'placement',
        className: 'error placement-blocked',
        message: `Cannot save: fix the Kubernetes placement values marked as invalid (${this.placementIssues.errors.map((e) => e.path).join(', ')}).`,
      },
    ];
  }

  /** @internal */
  getBrokerInstanceBlockers(): ServerConfigBlocker[] {
    if (!this.hasBrokerInstanceErrors) return [];
    return [
      {
        id: 'broker-instances',
        className: 'error broker-instances-blocked',
        message: `Cannot save: fix the Runtime Broker instance values marked as invalid (${this.brokerInstanceIssues.errors.map((e) => e.path).join(', ')}).`,
      },
    ];
  }

  /** @internal */
  getResourceQuantityBlockers(): ServerConfigBlocker[] {
    if (!this.hasResourceQuantityErrors) return [];
    return [
      {
        id: 'resource-quantity',
        className: 'error resource-quantity-blocked',
        message: `Cannot save: fix the resource values marked as invalid (${this.resourceQuantityIssues.errors.map((e) => e.path).join(', ')}).`,
      },
    ];
  }

  /** @internal */
  getArtifactsBlockers(): ServerConfigBlocker[] {
    if (!this.hasArtifactsErrors) return [];
    return [
      {
        id: 'artifacts',
        className: 'error artifacts-blocked',
        message:
          'Cannot save: fix the Artifacts settings errors on the Data & Storage tab before saving.',
      },
    ];
  }

  /** @internal */
  getAutoShutoffBlockers(): ServerConfigBlocker[] {
    if (!isFeatureEnabled(AUTO_SHUTOFF_FLAG)) return [];
    if (!this.autoShutoffDirty) return [];
    if (this.autoShutoffTimeError === null && this.autoShutoffTimezoneError === null) return [];
    return [
      {
        id: 'auto-shutoff',
        className: 'error auto-shutoff-blocked',
        message:
          'Cannot save: fix the Automatic End-of-Day Shut-off validation errors before saving.',
      },
    ];
  }

  private renderMovedNotice() {
    return html`
      <div class="moved-notice" data-moved-settings-notice data-github-app-moved-notice>
        <sl-icon name="info-circle"></sl-icon>
        <div class="moved-notice-body">
          <strong>Some settings have moved.</strong> Server Config now covers how the hub is built.
          <ul>
            <li>
              Sign-in (Authentication, Admin Emails), GCP Identity, Agent Secrets, Cross-Project
              Agent Messaging, and Runtime Broker Policy &rarr;
              <a href="/admin/access-settings">Access Settings</a>
            </li>
            <li>
              Agent Lifecycle, Chat and Decision retention, Telemetry (Cloud Export &amp; Hub
              Reporting), Hub Observability Export, and Experiments &rarr;
              <a href="/admin/operations-settings">Operations Settings</a>
            </li>
            <li>
              GitHub App &rarr;
              <a href="/admin/integrations/github">Integrations &rarr; GitHub</a>
            </li>
          </ul>
        </div>
      </div>
    `;
  }

  private renderForm() {
    const meta = this.pageMeta;
    const tabs = this.visibleTabs;
    const effectiveActiveTab = tabs.some((t) => t.id === this.activeTab)
      ? this.activeTab
      : (tabs[0]?.id ?? this.activeTab);
    const activeTabDef = tabs.find((t) => t.id === effectiveActiveTab);
    const blockers = this.inScopeBlockers;

    return html`
      ${meta.showVersionHeader ? this.renderVersionInfo() : nothing}
      ${meta.showMovedNotice ? this.renderMovedNotice() : nothing}

      <sl-tab-group
        data-main-tabs
        @sl-tab-show=${(e: CustomEvent) => {
          // The nested Agent Defaults tab group's sl-tab-show bubbles here;
          // only this group's own events select a top-level tab
          // (ptone/scion#4109).
          if (e.target !== e.currentTarget) return;
          this.activeTab = (e.detail as { name: string }).name;
        }}
      >
        ${tabs.map(
          (tab) => html`
            <sl-tab slot="nav" panel=${tab.id} ?active=${effectiveActiveTab === tab.id}
              >${tab.label}</sl-tab
            >
          `
        )}
        ${tabs.map(
          (tab) => html`
            <sl-tab-panel name=${tab.id}>
              ${tab.sections
                .filter((sec) => !sec.visible || sec.visible(this))
                .map((sec) => sec.render(this))}
            </sl-tab-panel>
          `
        )}
      </sl-tab-group>

      ${!activeTabDef?.ownSave
        ? html`
            ${blockers.map(
              (b) =>
                html`<div class=${b.className} style="margin-bottom:0.75rem;">${b.message}</div>`
            )}
            <div class="actions">
              <sl-button
                variant="primary"
                ?loading=${this.saving}
                ?disabled=${blockers.length > 0}
                @click=${() => {
                  void this.handleSave();
                }}
              >
                Save & Reload
              </sl-button>
              <sl-button
                variant="default"
                @click=${() => {
                  void this.loadConfig();
                }}
              >
                Reset
              </sl-button>
              <span class="actions-scope-hint">Saves only ${meta.shortTitle} sections</span>
            </div>
          `
        : nothing}
    `;
  }

  // ── Tab renderers ──

  /**
   * The read-only "Scion version: X (channel)" line. The version and channel
   * come from update-status; before it loads, or when it cannot be read, the
   * version falls back to the server-config build info and no channel is shown.
   */
  private renderVersionSummary() {
    const version = this.updateStatus?.current.version || this.scionVersion;
    const channel = this.updateStatus?.channel.effective ?? '';
    return html`
      <div class="version-summary">
        ${version
          ? html`<span class="version-line"
              >Scion version: <strong>${version}</strong>${channel
                ? html` (${channel})`
                : nothing}</span
            >`
          : nothing}
        ${this.isSuperAdmin
          ? html`<a class="manage-updates-link" href="/admin/maintenance"
              >Manage updates in Maintenance &rarr;</a
            >`
          : nothing}
      </div>
    `;
  }

  private renderVersionInfo() {
    return html`
      <div class="section">
        <h3 class="section-title">Scion Server Version</h3>
        ${this.renderVersionSummary()}
        ${this.scionCommit || this.scionBuildTime
          ? html`<div class="version-info">
              ${this.scionCommit
                ? html`<div class="version-item">
                    <span class="version-label">Git Commit</span>
                    <span class="version-value"><code>${this.scionCommit}</code></span>
                  </div>`
                : nothing}
              ${this.scionBuildTime
                ? html`<div class="version-item">
                    <span class="version-label">Build Time</span>
                    <span class="version-value" title=${this.scionBuildTime}
                      >${formatInstantWithZone(this.scionBuildTime) || this.scionBuildTime}</span
                    >
                  </div>`
                : nothing}
            </div>`
          : nothing}
      </div>
    `;
  }

  /** @internal */
  renderGeneralCoreSection() {
    return html`
      <!-- Card 1: General -->
      <div class="section">
        <h3 class="section-title">General</h3>
        <div class="form-grid">
          <div class="form-field">
            <label>Server Mode</label>
            <span class="hint">Operating mode: workstation or production</span>
            ${this.renderFieldValue(
              'server.mode',
              this.serverMode || 'workstation',
              html`<sl-select
                value=${this.serverMode || 'workstation'}
                @sl-change=${(e: Event) => {
                  this.serverMode = (e.target as HTMLSelectElement).value;
                }}
              >
                <sl-option value="workstation">Workstation</sl-option>
                <sl-option value="production">Production</sl-option>
              </sl-select>`
            )}
          </div>
          <div class="form-field">
            <label>Log Level</label>
            ${this.renderFieldValue(
              'server.log_level',
              this.logLevel || 'info',
              html`<sl-select
                value=${this.logLevel || 'info'}
                @sl-change=${(e: Event) => {
                  this.logLevel = (e.target as HTMLSelectElement).value;
                }}
              >
                <sl-option value="debug">Debug</sl-option>
                <sl-option value="info">Info</sl-option>
                <sl-option value="warn">Warn</sl-option>
                <sl-option value="error">Error</sl-option>
              </sl-select>`
            )}
          </div>
          <div class="form-field full-width">
            <label>Image Registry</label>
            <span class="hint"
              >Container image registry for agent images (e.g., ghcr.io/myorg)</span
            >
            ${this.renderFieldValue(
              'image_registry',
              this.imageRegistry,
              html`${this.renderImageRegistryBadge()}<sl-input
                  value=${this.imageRegistry}
                  placeholder="ghcr.io/myorg"
                  @sl-input=${(e: Event) => {
                    this.imageRegistry = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Active Profile</label>
            <span class="hint">Default runtime profile for agents</span>
            ${this.renderFieldValue(
              'active_profile',
              this.activeProfile,
              html`<sl-input
                value=${this.activeProfile}
                placeholder="default"
                @sl-input=${(e: Event) => {
                  this.activeProfile = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderAgentDefaultsSection() {
    return html`
      <!-- Card 2: Agent Defaults with sub-tabs -->
      <div class="section">
        ${this.renderSectionHeader('Agent Defaults', 'agent_defaults')}
        ${this.renderSectionMeta('agent_defaults')}
        <div class="agent-defaults-tabs">
          <sl-tab-group
            class="agent-defaults-tab-group"
            @sl-tab-show=${(e: CustomEvent) => {
              if (e.target !== e.currentTarget) return;
              this.agentDefaultsTab = agentDefaultsTabFromPanel(
                (e.detail as { name: string }).name
              );
            }}
          >
            ${AGENT_DEFAULTS_TABS.map(
              ([tab, label]) =>
                html`<sl-tab
                  slot="nav"
                  panel=${agentDefaultsPanelName(tab)}
                  ?active=${this.agentDefaultsTab === tab}
                  >${label}</sl-tab
                >`
            )}

            <sl-tab-panel
              name=${agentDefaultsPanelName('general')}
              ?active=${this.agentDefaultsTab === 'general'}
            >
              <div class="form-grid">
                <div class="form-field">
                  <label>Default Template</label>
                  ${this.renderFieldValue(
                    'default_template',
                    this.defaultTemplate,
                    html`${this.renderEnvBadge('default_template')}<sl-input
                        value=${this.defaultTemplate}
                        placeholder="default"
                        @sl-input=${(e: Event) => {
                          this.defaultTemplate = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>`
                  )}
                </div>
                <div class="form-field">
                  <label>Default Harness Config</label>
                  ${this.renderFieldValue(
                    'default_harness_config',
                    this.resolvedHarnessConfig,
                    html`${this.renderEnvBadge('default_harness_config')}
                      <sl-select
                        .value=${this.harnessConfigSelection}
                        @sl-change=${(e: Event) => {
                          this.harnessConfigSelection = (e.target as HTMLSelectElement).value;
                          if (this.harnessConfigSelection !== '__other__') {
                            this.customHarnessConfig = '';
                          }
                        }}
                      >
                        <sl-option value="">None</sl-option>
                        ${this.harnessConfigs.length > 0
                          ? this.harnessConfigs.map(
                              (hc) => html`
                                <sl-option value=${hc.name}>
                                  ${hc.displayName || hc.name}
                                  ${hc.harness ? html` <small>(${hc.harness})</small>` : ''}
                                </sl-option>
                              `
                            )
                          : KNOWN_HARNESS_NAMES.map(
                              (name) => html`
                                <sl-option value=${name}>${harnessDisplayName(name)}</sl-option>
                              `
                            )}
                        <sl-option value="__other__">Other (specify)</sl-option>
                      </sl-select>`
                  )}
                </div>
                ${this.harnessConfigSelection === '__other__'
                  ? html`
                      <div class="form-field">
                        <label>Custom Harness Config Name</label>
                        <sl-input
                          value=${this.customHarnessConfig}
                          placeholder="e.g. my-custom-harness"
                          @sl-input=${(e: Event) => {
                            this.customHarnessConfig = (e.target as HTMLInputElement).value;
                          }}
                        ></sl-input>
                        <span class="hint"
                          >Name of the harness config directory (from
                          .scion/harness-configs/).</span
                        >
                      </div>
                    `
                  : nothing}
                <div class="form-field">
                  <label>Default Harness Auth</label>
                  <span class="hint"
                    >Default authentication type for new agents when not explicitly specified. Can
                    be overridden per-project.</span
                  >
                  ${this.settingsTier === 'db'
                    ? this.renderFieldValue(
                        'default_harness_auth',
                        this.defaultHarnessAuth
                          ? {
                              'api-key': 'Provider API Key',
                              'oauth-token': 'OAuth Token',
                              'auth-file': 'Harness credential file',
                              'vertex-ai': 'Vertex Model Garden',
                              bedrock: 'AWS Bedrock',
                              none: 'No Authentication',
                            }[this.defaultHarnessAuth] || this.defaultHarnessAuth
                          : 'None',
                        html`${this.renderEnvBadge('default_harness_auth')}<sl-select
                            placeholder="None"
                            clearable
                            value=${this.defaultHarnessAuth}
                            @sl-change=${(e: Event) => {
                              this.defaultHarnessAuth = (e.target as HTMLSelectElement).value;
                            }}
                          >
                            <sl-option value="api-key">Provider API Key</sl-option>
                            <sl-option value="oauth-token">OAuth Token</sl-option>
                            <sl-option value="auth-file">Harness credential file</sl-option>
                            <sl-option value="vertex-ai">Vertex Model Garden</sl-option>
                            <sl-option value="bedrock">AWS Bedrock</sl-option>
                            <sl-option value="none">No Authentication</sl-option>
                          </sl-select>`
                      )
                    : this.renderUnsavableField(
                        this.defaultHarnessAuth
                          ? {
                              'api-key': 'Provider API Key',
                              'oauth-token': 'OAuth Token',
                              'auth-file': 'Harness credential file',
                              'vertex-ai': 'Vertex Model Garden',
                              bedrock: 'AWS Bedrock',
                              none: 'No Authentication',
                            }[this.defaultHarnessAuth] || this.defaultHarnessAuth
                          : 'None'
                      )}
                </div>
                <div class="form-field full-width">
                  <label>Workspace Path</label>
                  <span class="hint">Override default workspace path for agent worktrees</span>
                  ${this.renderFieldValue(
                    'workspace_path',
                    this.workspacePath,
                    html`<sl-input
                      value=${this.workspacePath}
                      @sl-input=${(e: Event) => {
                        this.workspacePath = (e.target as HTMLInputElement).value;
                      }}
                    ></sl-input>`
                  )}
                </div>
                <div class="form-field full-width">
                  ${this.renderTriStateSwitch({
                    key: 'telemetry.enabled',
                    label: 'Enable Telemetry',
                    value: this.telemetryEnabled,
                    loaded: this.loadedTelemetryEnabled,
                    unsetChecked: false,
                    unsetLabel: 'Not set (default applies)',
                    set: (v) => {
                      this.telemetryEnabled = v;
                      if (v !== true) {
                        this.telemetryEnforced = false;
                      }
                    },
                  })}
                  <span class="hint">Default opt-in state for new agents</span>
                </div>
                ${telemetryEnforcementEnabled()
                  ? html`<div class="form-field full-width">
                      <sl-switch
                        data-testid="telemetry-enforced-switch"
                        ?checked=${this.telemetryEnforced}
                        ?disabled=${this.telemetryEnabled !== true || this.settingsTier === 'file'}
                        @sl-change=${(e: Event) => {
                          this.telemetryEnforced = (e.target as HTMLInputElement).checked;
                        }}
                      >
                        Enforce telemetry for all agents
                      </sl-switch>
                      <span class="hint"
                        >Prevent projects and requesters from disabling telemetry. Requires Enable
                        Telemetry to be turned on.</span
                      >
                      ${this.telemetryEnforcedWarning
                        ? html`<sl-alert
                            variant="warning"
                            open
                            data-testid="telemetry-enforced-warning"
                            style="margin-top: 0.5rem"
                          >
                            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                            ${this.telemetryEnforcedWarning}
                          </sl-alert>`
                        : nothing}
                    </div>`
                  : this.telemetryEnforced || this.telemetryEnforcedWarning
                    ? html`<div class="form-field full-width">
                        ${this.telemetryEnforced
                          ? html`<sl-alert
                              variant="warning"
                              open
                              data-testid="telemetry-enforcement-mismatch"
                            >
                              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                              <code>telemetry.enforced</code> is stored as <strong>true</strong>,
                              but experiment <code>${TELEMETRY_ENFORCEMENT_FLAG}</code> is off.
                              Hub-enforced telemetry is not currently active. Enable the experiment
                              on <a href="/admin/experiments">Admin &gt; Experiments</a> to activate
                              enforcement.
                            </sl-alert>`
                          : nothing}
                        ${this.telemetryEnforcedWarning
                          ? html`<sl-alert
                              variant="warning"
                              open
                              data-testid="telemetry-enforced-warning"
                              style="margin-top: 0.5rem"
                            >
                              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                              ${this.telemetryEnforcedWarning}
                            </sl-alert>`
                          : nothing}
                      </div>`
                    : nothing}
                ${trajectoryCaptureEnabled()
                  ? html`<div class="form-field full-width">
                      <sl-switch
                        data-testid="telemetry-trajectory-allow-opt-out-switch"
                        ?checked=${this.telemetryTrajectoryAllowProjectOptOut}
                        ?disabled=${this.settingsTier === 'file'}
                        @sl-change=${(e: Event) => {
                          this.telemetryTrajectoryAllowProjectOptOut = (
                            e.target as HTMLInputElement
                          ).checked;
                        }}
                      >
                        Allow projects to opt out of trajectory capture
                      </sl-switch>
                      <span class="hint"
                        >When turned off, all projects are locked to full trajectory capture and
                        cannot lower their setting to metadata-only or off.</span
                      >
                    </div>`
                  : !this.telemetryTrajectoryAllowProjectOptOut
                    ? html`<div class="form-field full-width">
                        <sl-alert
                          variant="warning"
                          open
                          data-testid="telemetry-trajectory-opt-out-mismatch"
                        >
                          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                          <code>telemetry.trajectory.allow_project_opt_out</code> is stored as
                          <strong>false</strong>, but experiment
                          <code>${TOKENOMICS_TRAJECTORY_CAPTURE_FLAG}</code> is off. Enable the
                          experiment on <a href="/admin/experiments">Admin &gt; Experiments</a> to
                          activate trajectory capture policy enforcement.
                        </sl-alert>
                      </div>`
                    : nothing}
                <div class="form-field full-width">
                  ${this.renderTriStateSwitch({
                    key: 'auto_expose_ports.enabled',
                    label: 'Enable Auto-Expose Ports',
                    value: this.autoExposePortsEnabled,
                    loaded: this.loadedAutoExposePortsEnabled,
                    unsetChecked: false,
                    unsetLabel: 'Not set (default applies)',
                    set: (v) => (this.autoExposePortsEnabled = v),
                  })}
                  <span class="hint"
                    >Automatically detect and expose listening TCP ports in agent containers</span
                  >
                </div>
                <div class="form-field">
                  <label>Default Model</label>
                  ${this.renderFieldValue(
                    'default_model',
                    this.defaultModel || '—',
                    html`${this.renderEnvBadge('default_model')}<sl-select
                        placeholder="use harness default"
                        clearable
                        value=${this.defaultModelSelection}
                        @sl-change=${(e: Event) => {
                          const val = (e.target as HTMLSelectElement).value as
                            | ''
                            | 'auto'
                            | 'small'
                            | 'medium'
                            | 'large'
                            | 'extra-large'
                            | 'other';
                          this.defaultModelSelection = val;
                          if (val !== 'other') this.defaultCustomModelId = '';
                        }}
                      >
                        <sl-option value="auto">Auto</sl-option>
                        <sl-option value="small">Small</sl-option>
                        <sl-option value="medium">Medium</sl-option>
                        <sl-option value="large">Large</sl-option>
                        <sl-option value="extra-large">Extra Large</sl-option>
                        <sl-option value="other">Other (specify)</sl-option>
                      </sl-select>`
                  )}
                </div>
                ${this.defaultModelSelection === 'other'
                  ? html`
                      <div class="form-field">
                        <label>Model ID</label>
                        <sl-input
                          placeholder="e.g. claude-opus-4-8"
                          .value=${this.defaultCustomModelId}
                          @sl-input=${(e: Event) => {
                            this.defaultCustomModelId = (e.target as HTMLInputElement).value;
                          }}
                        ></sl-input>
                      </div>
                    `
                  : nothing}
                <div class="form-field full-width">
                  <label
                    >Default Thinking
                    Level${this.defaultThinkingLevel !== null
                      ? html` <span style="font-weight:normal;color:var(--sl-color-neutral-500)"
                          >(${this.defaultThinkingLevel})</span
                        >`
                      : ''}</label
                  >
                  ${this.renderFieldValue(
                    'default_thinking_level',
                    this.defaultThinkingLevel !== null
                      ? String(this.defaultThinkingLevel)
                      : 'Not set',
                    html`${this.renderEnvBadge('default_thinking_level')}
                      <div style="display:flex;align-items:center;gap:0.75rem">
                        <sl-range
                          min="1"
                          max="100"
                          step="1"
                          .value=${this.defaultThinkingLevel ?? 50}
                          ?disabled=${this.defaultThinkingLevel === null}
                          style="flex:1"
                          @sl-input=${(e: Event) => {
                            this.defaultThinkingLevel = (
                              e.target as HTMLInputElement & { value: number }
                            ).value;
                          }}
                        ></sl-range>
                        <sl-checkbox
                          ?checked=${this.defaultThinkingLevel !== null}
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
                        class="hint"
                        style="display:flex;justify-content:space-between;margin-top:0.25rem"
                      >
                        <span>1 = minimal reasoning</span>
                        <span
                          >${this.defaultThinkingLevel === null
                            ? 'Using harness default'
                            : ''}</span
                        >
                        <span>100 = maximum reasoning</span>
                      </span>`
                  )}
                </div>
                <div class="form-field">
                  <label>Default Agent Role</label>
                  <span class="hint"
                    >Role assigned to new agents when not explicitly specified. Can be overridden
                    per-project.</span
                  >
                  ${this.renderFieldValue(
                    'default_agent_role',
                    this.defaultAgentRole || 'Full (default)',
                    html`${this.renderEnvBadge('default_agent_role')}<sl-select
                        placeholder="Full (default)"
                        clearable
                        value=${this.defaultAgentRole}
                        @sl-change=${(e: Event) => {
                          this.defaultAgentRole = (e.target as HTMLSelectElement).value;
                        }}
                      >
                        <sl-option value="none">None — No hub access</sl-option>
                        <sl-option value="readonly">Read-only — Read-only access</sl-option>
                        <sl-option value="baseline">Baseline — Standard access</sl-option>
                        <sl-option value="full">Full — Full access</sl-option>
                      </sl-select>`
                  )}
                </div>
                <div class="form-field">
                  <label>Default Maximum Agent Role</label>
                  <span class="hint"
                    >Default maximum role for agents in new projects. Can be overridden
                    per-project.</span
                  >
                  ${this.renderFieldValue(
                    'default_max_agent_role',
                    this.defaultMaxAgentRole || 'Full (default)',
                    html`${this.renderEnvBadge('default_max_agent_role')}<sl-select
                        placeholder="Full (default)"
                        clearable
                        value=${this.defaultMaxAgentRole}
                        @sl-change=${(e: Event) => {
                          this.defaultMaxAgentRole = (e.target as HTMLSelectElement).value;
                        }}
                      >
                        <sl-option value="none">None — No hub access</sl-option>
                        <sl-option value="readonly">Read-only — Read-only access</sl-option>
                        <sl-option value="baseline">Baseline — Standard access</sl-option>
                        <sl-option value="full">Full — Full access</sl-option>
                      </sl-select>`
                  )}
                </div>
                <div class="form-field">
                  <label>Default Installation Agent Role</label>
                  <span class="hint"
                    >Default role for GitHub installation-token trigger agents when agentRole is
                    omitted. Can be overridden per-project.</span
                  >
                  ${this.renderUnsavableField(
                    this.defaultInstallationAgentRole || 'Baseline (default)'
                  )}
                </div>
                <div class="form-field">
                  <label>Default Runtime Broker</label>
                  <span class="hint"
                    >Hub-level default broker for projects without a project-level default.</span
                  >
                  ${this.renderFieldValue(
                    'default_runtime_broker',
                    this.defaultRuntimeBroker || 'None',
                    this.runtimeBrokers.length > 0
                      ? html`${this.renderEnvBadge('default_runtime_broker')}<sl-select
                            placeholder="None (auto-select)"
                            clearable
                            value=${this.defaultRuntimeBroker}
                            @sl-change=${(e: Event) => {
                              this.defaultRuntimeBroker = (e.target as HTMLSelectElement).value;
                            }}
                          >
                            ${this.runtimeBrokers.map(
                              (b) =>
                                html`<sl-option value=${b.id}>${b.name} (${b.status})</sl-option>`
                            )}
                          </sl-select>`
                      : html`${this.renderEnvBadge('default_runtime_broker')}<sl-input
                            value=${this.defaultRuntimeBroker}
                            placeholder="broker ID, name, or slug"
                            clearable
                            @sl-change=${(e: Event) => {
                              this.defaultRuntimeBroker = (e.target as HTMLInputElement).value;
                            }}
                          ></sl-input>`
                  )}
                  ${this.isDefaultRuntimeBrokerDangling
                    ? html`<sl-alert
                        variant="warning"
                        open
                        data-testid="default-runtime-broker-dangling-warning"
                        style="margin-top: 0.5rem"
                      >
                        <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                        Configured broker <code>${this.defaultRuntimeBroker.trim()}</code> no longer
                        exists. Agent creation will fall back to automatic selection until cleared
                        or updated.
                      </sl-alert>`
                    : nothing}
                </div>
                <div class="form-field">
                  <label>Default Timezone</label>
                  <span class="hint"
                    >Timezone (<code>TZ</code>) for agent containers that have no pinned timezone
                    and no <code>TZ</code> environment variable. Empty means UTC. Does not affect
                    how times are displayed.</span
                  >
                  ${this.renderFieldValue(
                    'default_timezone',
                    this.defaultTimezone || 'UTC (default)',
                    html`${this.renderEnvBadge('default_timezone')}<scion-timezone-picker
                        label="Default Timezone"
                        placeholder="Search for a timezone..."
                        empty-label="UTC"
                        .value=${this.defaultTimezone}
                        @timezone-change=${(e: CustomEvent<TimezoneChangeDetail>) => {
                          this.defaultTimezone = e.detail.timezone;
                        }}
                      ></scion-timezone-picker>`
                  )}
                  ${this.defaultTimezoneInvalid
                    ? html`<div class="error">
                        "${this.defaultTimezone}" is not a recognized timezone. Saving will be
                        rejected.
                      </div>`
                    : nothing}
                </div>
                <div class="form-field">
                  <label>Default GCP Identity Mode</label>
                  <span class="hint"
                    >Hub-wide fallback GCP metadata mode for new agents, applied when neither the
                    agent create request nor the project's default GCP identity setting names one.
                    Passthrough set here applies only to agents on the hub's embedded broker; agents
                    on any other broker get the runtime default: Block, or Passthrough on the
                    Kubernetes runtime. Block set here applies on every runtime, Kubernetes
                    included. Assign requires a verified hub-scoped service account and
                    gcpIamCheckMode=enforce.</span
                  >
                  ${this.renderFieldValue(
                    'default_gcp_identity_mode',
                    this.defaultGCPIdentityMode ||
                      'None (runtime default: Block; Passthrough on Kubernetes)',
                    html`${this.renderEnvBadge('default_gcp_identity_mode')}<sl-select
                        placeholder="None (runtime default: Block; Passthrough on Kubernetes)"
                        clearable
                        value=${this.defaultGCPIdentityMode}
                        @sl-change=${(e: Event) => {
                          const val = (e.target as HTMLSelectElement).value;
                          this.defaultGCPIdentityMode = val;
                          if (val !== 'assign') {
                            this.defaultGCPIdentitySAID = '';
                          }
                        }}
                      >
                        <sl-option value="block">Block</sl-option>
                        <sl-option value="passthrough">Passthrough</sl-option>
                        <sl-option value="assign">Assign Service Account</sl-option>
                      </sl-select>`
                  )}
                </div>
                ${this.effectiveGCPIdentityMode === 'assign'
                  ? html`
                      <div class="form-field">
                        <label>Default GCP Identity Service Account</label>
                        <span class="hint"
                          >Hub-scoped service account assigned to new agents when no project or
                          request-level identity is set. Only verified hub-scoped accounts are
                          shown. This default applies to any project and runtime profile that has no
                          default of its own, so no mapping state is shown here; the agent create
                          and configure pickers show it for the agent's Kubernetes profile.</span
                        >
                        ${this.renderFieldValue(
                          'default_gcp_identity_service_account_id',
                          this.defaultGCPIdentitySAID || 'None',
                          html`${this.renderEnvBadge(
                              'default_gcp_identity_service_account_id'
                            )}<sl-select
                              placeholder="Select a verified hub-scoped service account"
                              clearable
                              value=${this.defaultGCPIdentitySAID}
                              @sl-change=${(e: Event) => {
                                this.defaultGCPIdentitySAID = (e.target as HTMLSelectElement).value;
                              }}
                            >
                              ${this.hubGCPServiceAccounts.length > 0
                                ? this.hubGCPServiceAccounts.map(
                                    (sa) => html`
                                      <sl-option value=${sa.id}>
                                        ${sa.displayName || sa.email}
                                        <small>(${sa.email})</small>
                                      </sl-option>
                                    `
                                  )
                                : html`<sl-option value="" disabled
                                    >No verified hub-scoped service accounts available</sl-option
                                  >`}
                            </sl-select>`
                        )}
                      </div>
                    `
                  : nothing}
              </div>
            </sl-tab-panel>

            <sl-tab-panel
              name=${agentDefaultsPanelName('limits')}
              ?active=${this.agentDefaultsTab === 'limits'}
            >
              <div class="form-grid">
                <div class="form-field">
                  <label>Default Max Turns</label>
                  <span class="hint">Maximum conversation turns for new agents</span>
                  ${this.renderFieldValue(
                    'default_max_turns',
                    this.defaultMaxTurns ? String(this.defaultMaxTurns) : '',
                    html`${this.renderEnvBadge('default_max_turns')}<sl-input
                        type="number"
                        value=${this.defaultMaxTurns ? String(this.defaultMaxTurns) : ''}
                        placeholder="No limit"
                        @sl-input=${(e: Event) => {
                          this.defaultMaxTurns =
                            parseInt((e.target as HTMLInputElement).value) || 0;
                        }}
                      ></sl-input>`
                  )}
                </div>
                <div class="form-field">
                  <label>Default Max Model Calls</label>
                  <span class="hint">Maximum LLM API calls for new agents</span>
                  ${this.renderFieldValue(
                    'default_max_model_calls',
                    this.defaultMaxModelCalls ? String(this.defaultMaxModelCalls) : '',
                    html`${this.renderEnvBadge('default_max_model_calls')}<sl-input
                        type="number"
                        value=${this.defaultMaxModelCalls ? String(this.defaultMaxModelCalls) : ''}
                        placeholder="No limit"
                        @sl-input=${(e: Event) => {
                          this.defaultMaxModelCalls =
                            parseInt((e.target as HTMLInputElement).value) || 0;
                        }}
                      ></sl-input>`
                  )}
                </div>
                <div class="form-field full-width">
                  <label>Default Max Duration</label>
                  <span class="hint">Maximum execution time (Go duration, e.g. 2h, 30m)</span>
                  ${this.renderFieldValue(
                    'default_max_duration',
                    this.defaultMaxDuration,
                    html`${this.renderEnvBadge('default_max_duration')}<sl-input
                        value=${this.defaultMaxDuration}
                        placeholder="e.g. 2h, 30m"
                        @sl-input=${(e: Event) => {
                          this.defaultMaxDuration = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>`
                  )}
                </div>
              </div>
            </sl-tab-panel>

            <sl-tab-panel
              name=${agentDefaultsPanelName('resources')}
              ?active=${this.agentDefaultsTab === 'resources'}
            >
              ${this.renderFieldValue(
                'default_resources',
                [
                  this.defaultResCpuReq,
                  this.defaultResMemReq,
                  this.defaultResCpuLim,
                  this.defaultResMemLim,
                  this.defaultResDisk,
                ]
                  .filter(Boolean)
                  .join(', '),
                html`${this.renderEnvBadge('default_resources')}
                  <div class="form-grid">
                    <div class="form-field">
                      <label>CPU Request</label>
                      <sl-input
                        value=${this.defaultResCpuReq}
                        placeholder="e.g. 500m, 1"
                        @sl-input=${(e: Event) => {
                          this.defaultResCpuReq = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>
                      ${this.renderQuantityIssues('default_resources.requests.cpu')}
                    </div>
                    <div class="form-field">
                      <label>Memory Request</label>
                      <sl-input
                        value=${this.defaultResMemReq}
                        placeholder="e.g. 512Mi, 1Gi"
                        @sl-input=${(e: Event) => {
                          this.defaultResMemReq = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>
                      ${this.renderQuantityIssues('default_resources.requests.memory')}
                    </div>
                    <div class="form-field">
                      <label>CPU Limit</label>
                      <sl-input
                        value=${this.defaultResCpuLim}
                        placeholder="e.g. 1, 2"
                        @sl-input=${(e: Event) => {
                          this.defaultResCpuLim = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>
                      ${this.renderQuantityIssues('default_resources.limits.cpu')}
                    </div>
                    <div class="form-field">
                      <label>Memory Limit</label>
                      <sl-input
                        value=${this.defaultResMemLim}
                        placeholder="e.g. 1Gi, 2Gi"
                        @sl-input=${(e: Event) => {
                          this.defaultResMemLim = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>
                      ${this.renderQuantityIssues('default_resources.limits.memory')}
                    </div>
                    <div class="form-field full-width">
                      <label>Disk</label>
                      <sl-input
                        value=${this.defaultResDisk}
                        placeholder="e.g. 10Gi"
                        @sl-input=${(e: Event) => {
                          this.defaultResDisk = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>
                      ${this.renderQuantityIssues('default_resources.disk')}
                    </div>
                  </div>`
              )}
            </sl-tab-panel>
          </sl-tab-group>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderProjectDefaultsSection() {
    if (!this.scratchpadApiAvailable) return nothing;
    return html`
      <!-- Card 3: Project Default Settings -->
      <div class="section" data-section="project_defaults">
        <h3 class="section-title">Project Default Settings</h3>
        ${this.renderScratchpadConflictBanner()}
        ${this.scratchpadError
          ? html`<div class="status-message error" role="alert" style="margin-bottom: 0.75rem">
              ${this.scratchpadError}
            </div>`
          : nothing}
        <div class="form-grid">
          <div class="form-field full-width">
            <sl-switch
              ?checked=${this.scratchpadEnabled}
              ?disabled=${this.scratchpadLoading}
              @sl-change=${(e: Event) => {
                const checked = (e.target as HTMLInputElement).checked;
                void this.saveScratchpadDefault(checked);
              }}
              >Enable default scratchpad shared directory</sl-switch
            >
            <span class="hint"
              >When enabled, new projects automatically get a shared scratchpad directory for
              inter-agent communication.</span
            >
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderQuotasSection() {
    return html`
      <!-- Card 4: Quotas -->
      <div class="section">
        <h3 class="section-title">Quotas</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderTriStateSwitch({
              key: 'quotas.enforce_broker_quotas',
              label: 'Enforce broker agent quotas',
              value: this.enforceBrokerQuotas,
              loaded: this.loadedEnforceBrokerQuotas,
              unsetChecked: true,
              unsetLabel: 'Not set (default: on)',
              set: (v) => (this.enforceBrokerQuotas = v),
            })}
            <span class="hint"
              >When off, agents can be started on a broker beyond its max_agents_per_broker cap.
              Usage is still counted. Manage the per-broker cap from
              <a href="/admin/quotas">Admin &gt; Quotas</a>.</span
            >
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderAgentSecretsSection() {
    return html`
      <!-- Card: Agent Secrets -->
      <div class="section">
        <h3 class="section-title">Agent Secrets</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderTriStateSwitch({
              key: 'agent_secrets.user_scope_only',
              label: 'Restrict agent-written secrets to profile scope',
              value: this.agentSecretsUserScopeOnly,
              loaded: this.loadedAgentSecretsUserScopeOnly,
              unsetChecked: false,
              unsetLabel: 'Not set (default: off)',
              set: (v) => (this.agentSecretsUserScopeOnly = v),
            })}
            <span class="hint"
              >When on, agents (including Capture Auth) can only store secrets in the user's
              profile. Project-scope writes from agents are rejected. Existing project secrets are
              not removed. Users can still manage project secrets.</span
            >
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderAgentLimitsSection() {
    if (this.settingsTier !== 'db') {
      return nothing;
    }
    const expEnabled = agentLimitCeilingsEnabled();
    const hasStoredCeilings =
      this.loadedAgentLimitMaxTurns > 0 ||
      this.loadedAgentLimitMaxModelCalls > 0 ||
      this.loadedAgentLimitMaxDuration.trim() !== '';
    if (!expEnabled) {
      if (!hasStoredCeilings) {
        return nothing;
      }
      return html`
        <div class="section" data-section="agent-limits-mismatch">
          <h3 class="section-title">Agent Limit Ceilings</h3>
          <sl-alert variant="warning" open data-agent-limits-mismatch>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            <code>agent_limits</code> ceilings are stored, but experiment
            <code>${AGENT_LIMIT_CEILINGS_FLAG}</code> is off. Run-limit ceilings are not currently
            enforced. Enable the experiment on
            <a href="/admin/experiments">Admin &gt; Experiments</a> to activate enforcement.
          </sl-alert>
        </div>
      `;
    }
    return html`
      <!-- Card: Agent Limit Ceilings -->
      <div class="section" data-section="agent-limits">
        ${this.renderSectionHeader('Agent Limit Ceilings', 'agent_limits')}
        ${this.renderSectionMeta('agent_limits')}
        <p class="hint" style="margin: 0 0 1rem 0;">
          Upper bounds enforced across all projects and agents. Setting a ceiling disables
          &ldquo;Unlimited&rdquo; for that limit. Turn and model-call limits are cooperative budget
          guardrails (tracked by in-container harness hooks), not a security boundary.
        </p>
        <div class="form-grid">
          <div class="form-field">
            <sl-input
              label="Max Turns Ceiling"
              help-text="Maximum conversation turns allowed per run (empty = no ceiling)"
              type="number"
              min="0"
              data-field="agent_limits.max_turns"
              value=${this.agentLimitMaxTurns ? String(this.agentLimitMaxTurns) : ''}
              placeholder="No ceiling"
              @sl-input=${(e: Event) => {
                const raw = parseInt((e.target as HTMLInputElement).value, 10);
                this.agentLimitMaxTurns = Number.isFinite(raw) && raw > 0 ? raw : 0;
              }}
            ></sl-input>
          </div>
          <div class="form-field">
            <sl-input
              label="Max Model Calls Ceiling"
              help-text="Maximum LLM API calls allowed per run (empty = no ceiling)"
              type="number"
              min="0"
              data-field="agent_limits.max_model_calls"
              value=${this.agentLimitMaxModelCalls ? String(this.agentLimitMaxModelCalls) : ''}
              placeholder="No ceiling"
              @sl-input=${(e: Event) => {
                const raw = parseInt((e.target as HTMLInputElement).value, 10);
                this.agentLimitMaxModelCalls = Number.isFinite(raw) && raw > 0 ? raw : 0;
              }}
            ></sl-input>
          </div>
          <div class="form-field full-width">
            <sl-input
              label="Max Duration Ceiling"
              help-text="Maximum run duration allowed (Go duration, e.g. 4h, 30m; empty = no ceiling)"
              data-field="agent_limits.max_duration"
              value=${this.agentLimitMaxDuration}
              placeholder="No ceiling (e.g. 4h, 30m)"
              @sl-input=${(e: Event) => {
                this.agentLimitMaxDuration = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderHomeStorageSection() {
    if (this.settingsTier !== 'db') {
      return nothing;
    }
    const eligible = this.projectStorageHomesEligibility?.eligible === true;
    const expEnabled = this.projectStorageHomesEligibility?.experiment_enabled === true;
    const hasStored =
      this.loadedHomeStorageHomes !== '' ||
      this.loadedHomeStorageLeaf !== '' ||
      this.loadedHomeStorageStopGraceSeconds > 0 ||
      this.loadedHomeStorageTerminationWaitSeconds > 0 ||
      this.loadedHomeStorageSkeletonMaxBytes > 0;
    if (!eligible && !hasStored) {
      return nothing;
    }
    const effectiveStopGrace =
      this.homeStorageStopGraceSeconds > 0 ? this.homeStorageStopGraceSeconds : 30;
    const effectiveTermWait =
      this.homeStorageTerminationWaitSeconds > 0 ? this.homeStorageTerminationWaitSeconds : 15;
    const windowTotal = effectiveStopGrace + effectiveTermWait;
    const windowWarning = windowTotal >= 90;
    return html`
      <!-- Card: Agent Home Storage -->
      <div class="section" data-section="home-storage">
        ${this.renderSectionHeader('Agent Home Storage', 'home_storage')}
        ${this.renderSectionMeta('home_storage')}
        <p class="hint" style="margin: 0 0 1rem 0;">
          Live Hub override pushed to Kubernetes Runtime Brokers for newly created agents (no
          restart required). Existing agents keep their recorded <code>home-storage.json</code> (no
          migration), so switching with running agents is safe.
        </p>
        ${!expEnabled
          ? html`
              <sl-alert
                variant="warning"
                open
                data-home-storage-experiment-off
                style="margin-bottom: 1rem;"
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                Experiment <code>hub.k8s_nfs_home</code> is off on this Hub. Persistent NFS homes
                cannot be enabled until the experiment is turned on in
                <a href="/admin/experiments">Admin &gt; Experiments</a>.
              </sl-alert>
            `
          : nothing}
        ${!eligible && hasStored
          ? html`
              <sl-alert
                variant="warning"
                open
                data-home-storage-ineligible
                style="margin-bottom: 1rem;"
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                This Hub&rsquo;s <code>server.project_storage</code> does not have
                <code>backend: nfs</code> with a claim-backed share (<code>shares[0].pv_name</code>
                ). Persistent NFS homes cannot be selected; you can switch back to Local or Inherit
                broker config.
              </sl-alert>
            `
          : nothing}
        <div class="form-grid">
          <div class="form-field">
            <sl-select
              label="Agent Home Backend"
              help-text="Where newly created Kubernetes agent homes live"
              data-field="home_storage.homes"
              value=${this.homeStorageHomes}
              @sl-change=${(e: Event) => {
                this.homeStorageHomes = (e.target as HTMLSelectElement).value;
              }}
            >
              <sl-option value="">Inherit broker config</sl-option>
              <sl-option value="local">Local (ephemeral pod home)</sl-option>
              <sl-option value="nfs" ?disabled=${!eligible || !expEnabled}>
                Persistent NFS (shared export)
              </sl-option>
            </sl-select>
          </div>
          <div class="form-field">
            <sl-select
              label="NFS Leaf Provisioning Mode"
              help-text="How a new NFS home directory is created (default: pod)"
              data-field="home_storage.homes_options.leaf"
              value=${this.homeStorageLeaf}
              @sl-change=${(e: Event) => {
                this.homeStorageLeaf = (e.target as HTMLSelectElement).value;
              }}
            >
              <sl-option value="">Inherit / default (pod)</sl-option>
              <sl-option value="pod">pod (init container)</sl-option>
              <sl-option value="broker">broker (host NFS mount)</sl-option>
            </sl-select>
          </div>
          <div class="form-field">
            <sl-input
              label="Stop Grace Seconds"
              help-text="Pod termination grace period for NFS homes (0 or empty = default 30s)"
              type="number"
              min="0"
              data-field="home_storage.homes_options.stop_grace_seconds"
              value=${this.homeStorageStopGraceSeconds
                ? String(this.homeStorageStopGraceSeconds)
                : ''}
              placeholder="30 (default)"
              @sl-input=${(e: Event) => {
                const raw = parseInt((e.target as HTMLInputElement).value, 10);
                this.homeStorageStopGraceSeconds = Number.isFinite(raw) && raw > 0 ? raw : 0;
              }}
            ></sl-input>
          </div>
          <div class="form-field">
            <sl-input
              label="Termination Wait Seconds"
              help-text="Extra wait beyond grace for a previous pod to stop (0 or empty = default 15s)"
              type="number"
              min="0"
              data-field="home_storage.homes_options.termination_wait_seconds"
              value=${this.homeStorageTerminationWaitSeconds
                ? String(this.homeStorageTerminationWaitSeconds)
                : ''}
              placeholder="15 (default)"
              @sl-input=${(e: Event) => {
                const raw = parseInt((e.target as HTMLInputElement).value, 10);
                this.homeStorageTerminationWaitSeconds = Number.isFinite(raw) && raw > 0 ? raw : 0;
              }}
            ></sl-input>
          </div>
          <div class="form-field full-width">
            <sl-input
              label="Skeleton Max Bytes"
              help-text="Cap on image home skeleton copied into a new NFS home (0 or empty = default 256 MiB / 268435456)"
              type="number"
              min="0"
              data-field="home_storage.homes_options.skeleton_max_bytes"
              value=${this.homeStorageSkeletonMaxBytes
                ? String(this.homeStorageSkeletonMaxBytes)
                : ''}
              placeholder="268435456 (256 MiB default)"
              @sl-input=${(e: Event) => {
                const raw = parseInt((e.target as HTMLInputElement).value, 10);
                this.homeStorageSkeletonMaxBytes = Number.isFinite(raw) && raw > 0 ? raw : 0;
              }}
            ></sl-input>
          </div>
        </div>
        ${windowWarning
          ? html`
              <sl-alert
                variant="warning"
                open
                data-home-storage-window-warning
                style="margin-top: 1rem;"
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <code>stop_grace_seconds + termination_wait_seconds</code> is ${windowTotal}s (&ge;
                90s). Starts that wait for a previous pod may exceed the Hub&rsquo;s 90s rolling
                start window (120s broker request timeout).
              </sl-alert>
            `
          : nothing}
      </div>
    `;
  }

  /** @internal */
  renderBrokerPolicySection() {
    const expEnabled = isFeatureEnabled(ADMIN_MANAGED_BROKERS_FLAG);
    if (!expEnabled) {
      if (this.brokerPolicyAdminManagedOnly !== true) {
        return nothing;
      }
      return html`
        <div class="section" data-section="broker-policy-mismatch">
          <h3 class="section-title">Runtime Broker Policy</h3>
          <sl-alert variant="warning" open data-broker-policy-mismatch>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            <code>broker_policy.admin_managed_only</code> is stored as <strong>true</strong>, but
            experiment <code>${ADMIN_MANAGED_BROKERS_FLAG}</code> is off. The admin-managed-only
            Runtime Broker policy is not currently enforced. Enable the experiment on
            <a href="/admin/experiments">Admin &gt; Experiments</a> to activate enforcement.
          </sl-alert>
        </div>
      `;
    }
    return html`
      <!-- Card: Runtime Broker Policy -->
      <div class="section" data-section="broker-policy">
        <h3 class="section-title">Runtime Broker Policy</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderTriStateSwitch({
              key: 'broker_policy.admin_managed_only',
              label: 'Require admin-managed Runtime Brokers only',
              value: this.brokerPolicyAdminManagedOnly,
              loaded: this.loadedBrokerPolicyAdminManagedOnly,
              unsetChecked: false,
              unsetLabel: 'Not set (default: off)',
              set: (v) => (this.brokerPolicyAdminManagedOnly = v),
            })}
            <span class="hint"
              >When on, only hub administrators may register new Runtime Brokers (using
              <code>--admin-managed</code>), non-approved brokers cannot be registered or used for
              new workloads, and existing agents on non-approved brokers cannot be started, resumed,
              restarted, or woken. Embedded and auto-provide brokers remain eligible.</span
            >
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderMessageBrokerSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Message Broker</h3>
        <div class="form-grid">
          <div class="form-field">
            ${this.renderFieldValue(
              'server.message_broker.enabled',
              this.messageBrokerEnabled ? 'Enabled' : 'Disabled',
              html`<sl-switch
                ?checked=${this.messageBrokerEnabled}
                @sl-change=${(e: Event) => {
                  this.messageBrokerEnabled = (e.target as HTMLInputElement).checked;
                }}
                >Enable Message Broker</sl-switch
              >`
            )}
          </div>
          <div class="form-field">
            <label>Type</label>
            ${this.renderFieldValue(
              'server.message_broker.type',
              this.messageBrokerType || 'inprocess',
              html`<sl-select
                value=${this.messageBrokerType || 'inprocess'}
                @sl-change=${(e: Event) => {
                  this.messageBrokerType = (e.target as HTMLSelectElement).value;
                }}
              >
                <sl-option value="inprocess">In-Process</sl-option>
              </sl-select>`
            )}
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderNativeChatSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Native Chat</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderFieldValue(
              'server.native_chat.enabled',
              this.nativeChatEnabled ? 'Enabled' : 'Disabled',
              html`<sl-switch
                ?checked=${this.nativeChatEnabled}
                @sl-change=${(e: Event) => {
                  this.nativeChatEnabled = (e.target as HTMLInputElement).checked;
                }}
                >Enable native chat</sl-switch
              >`
            )}
            <span class="hint"
              >When enabled, the chat interface is available in the web UI and the chat API
              endpoints are active. Requires a server restart to take effect.</span
            >
          </div>
        </div>
      </div>
    `;
  }

  private parseMcpList(raw: string): string[] {
    return raw
      .split(/[\n,]/)
      .map((s) => s.trim())
      .filter(Boolean);
  }

  private serializeMcpStaticClients(): V1ServerMCPOAuthStaticClientConfig[] {
    return this.mcpStaticClients.map((c) => {
      const entry: V1ServerMCPOAuthStaticClientConfig = {
        client_id: c.client_id.trim(),
        redirect_uris: c.redirect_uris_text
          .split('\n')
          .map((u) => u.trim())
          .filter(Boolean),
      };
      const name = c.client_name.trim();
      if (name) entry.client_name = name;
      if (c.allowed_scopes.length > 0) entry.allowed_scopes = [...c.allowed_scopes];
      return entry;
    });
  }

  private buildMcpLayer1Block(ok: (key: string) => boolean): Record<string, unknown> {
    const mcp: Record<string, unknown> = {};
    if (ok('server.mcp.enabled') && this.mcpEnabled !== this.loadedMcpEnabled) {
      mcp.enabled = this.mcpEnabled;
    }
    if (ok('server.mcp.path') && this.mcpPath.trim() !== this.loadedMcpPath.trim()) {
      mcp.path = this.mcpPath.trim();
    }
    if (
      ok('server.mcp.public_url') &&
      this.mcpPublicUrl.trim() !== this.loadedMcpPublicUrl.trim()
    ) {
      mcp.public_url = this.mcpPublicUrl.trim();
    }
    if (
      ok('server.mcp.allowed_origins') &&
      this.mcpAllowedOrigins.trim() !== this.loadedMcpAllowedOrigins.trim()
    ) {
      mcp.allowed_origins = this.parseMcpList(this.mcpAllowedOrigins);
    }
    if (
      ok('server.mcp.max_streams_per_principal') &&
      this.mcpMaxStreamsPerPrincipal.trim() !== this.loadedMcpMaxStreamsPerPrincipal.trim()
    ) {
      const trimmed = this.mcpMaxStreamsPerPrincipal.trim();
      if (trimmed === '') {
        mcp.max_streams_per_principal = null;
      } else {
        const parsed = Number(trimmed);
        mcp.max_streams_per_principal = Number.isFinite(parsed) ? Math.trunc(parsed) : trimmed;
      }
    }
    if (
      ok('server.mcp.stream_wait') &&
      this.mcpStreamWait.trim() !== this.loadedMcpStreamWait.trim()
    ) {
      mcp.stream_wait = this.mcpStreamWait.trim();
    }
    if (ok('server.mcp.oauth.static_clients')) {
      const serialized = this.serializeMcpStaticClients();
      if (JSON.stringify(serialized) !== this.loadedMcpStaticClientsJson) {
        mcp.oauth = { static_clients: serialized };
      }
    }
    return mcp;
  }

  private addMcpStaticClient(): void {
    this.mcpStaticClients = [
      ...this.mcpStaticClients,
      {
        client_id: '',
        client_name: '',
        redirect_uris_text: '',
        allowed_scopes: [],
      },
    ];
  }

  private removeMcpStaticClient(idx: number): void {
    this.mcpStaticClients = this.mcpStaticClients.filter((_, i) => i !== idx);
  }

  private updateMcpStaticClient(idx: number, patch: Partial<MCPStaticClientDraft>): void {
    this.mcpStaticClients = this.mcpStaticClients.map((c, i) =>
      i === idx ? { ...c, ...patch } : c
    );
  }

  private toggleMcpStaticClientScope(idx: number, scope: string, checked: boolean): void {
    const client = this.mcpStaticClients[idx];
    if (!client) return;
    const next = checked
      ? Array.from(new Set([...client.allowed_scopes, scope]))
      : client.allowed_scopes.filter((s) => s !== scope);
    this.updateMcpStaticClient(idx, { allowed_scopes: next });
  }

  /** @internal */
  renderMCPSection() {
    if (!isFeatureEnabled(MCP_SERVER_FLAG)) return nothing;
    const oauthVisible = isFeatureEnabled(MCP_OAUTH_FLAG);
    const oauthReadOnly = this.readOnlyReason('server.mcp.oauth.static_clients') !== null;

    return html`
      <div class="section" data-section-id="hub.mcp">
        ${this.renderSectionHeader('MCP Server', 'mcp')} ${this.renderSectionMeta('mcp')}
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderFieldValue(
              'server.mcp.enabled',
              this.mcpEnabled ? 'Enabled' : 'Disabled',
              html`<sl-switch
                data-mcp-field="enabled"
                ?checked=${this.mcpEnabled}
                @sl-change=${(e: Event) => {
                  this.mcpEnabled = (e.target as HTMLInputElement).checked;
                }}
                >Enable MCP server listener</sl-switch
              >`
            )}
            <span class="hint"
              >Equivalent to <code>--enable-mcp</code>. Requires a server restart to take effect.
              Standalone <code>hub_endpoint</code> is configured via <code>settings.yaml</code> or
              <code>SCION_SERVER_MCP_HUBENDPOINT</code> and is never writable via the API.</span
            >
          </div>
          <div class="form-field">
            <label>Listen Host</label>
            <span class="hint">Bootstrap setting; requires restart</span>
            ${this.renderFieldValue(
              'server.mcp.host',
              this.mcpHost || '0.0.0.0',
              html`<sl-input
                data-mcp-field="host"
                value=${this.mcpHost}
                placeholder="Defaults to server.hub.host"
                @sl-input=${(e: Event) => {
                  this.mcpHost = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Listen Port</label>
            <span class="hint">Bootstrap setting; requires restart</span>
            ${this.renderFieldValue(
              'server.mcp.port',
              String(this.mcpPort ?? 9820),
              html`<sl-input
                data-mcp-field="port"
                type="number"
                value=${this.mcpPort !== null ? String(this.mcpPort) : ''}
                placeholder="9820"
                @sl-input=${(e: Event) => {
                  const raw = (e.target as HTMLInputElement).value.trim();
                  this.mcpPort = raw === '' ? null : Number(raw);
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Endpoint Path</label>
            <span class="hint">Requires restart</span>
            ${this.renderFieldValue(
              'server.mcp.path',
              this.mcpPath || '/mcp',
              html`<sl-input
                data-mcp-field="path"
                value=${this.mcpPath}
                placeholder="/mcp"
                @sl-input=${(e: Event) => {
                  this.mcpPath = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Public URL</label>
            <span class="hint"
              >HTTPS or loopback HTTP; no query or fragment. Requires restart.</span
            >
            ${this.renderFieldValue(
              'server.mcp.public_url',
              this.mcpPublicUrl || '—',
              html`<sl-input
                data-mcp-field="public_url"
                value=${this.mcpPublicUrl}
                placeholder="https://mcp.example.com"
                @sl-input=${(e: Event) => {
                  this.mcpPublicUrl = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Max Streams Per Principal</label>
            <span class="hint">Non-negative integer (default 8). Requires restart.</span>
            ${this.renderFieldValue(
              'server.mcp.max_streams_per_principal',
              this.mcpMaxStreamsPerPrincipal || '8',
              html`<sl-input
                data-mcp-field="max_streams_per_principal"
                type="number"
                min="0"
                value=${this.mcpMaxStreamsPerPrincipal}
                placeholder="8"
                @sl-input=${(e: Event) => {
                  this.mcpMaxStreamsPerPrincipal = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Stream Wait</label>
            <span class="hint"
              >Go duration &gt; 0 and &le; 55s (default 30s). Requires restart.</span
            >
            ${this.renderFieldValue(
              'server.mcp.stream_wait',
              this.mcpStreamWait || '30s',
              html`<sl-input
                data-mcp-field="stream_wait"
                value=${this.mcpStreamWait}
                placeholder="30s"
                @sl-input=${(e: Event) => {
                  this.mcpStreamWait = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field full-width">
            <label>Allowed Origins</label>
            <span class="hint"
              >Comma- or newline-separated browser Origin values accepted on MCP requests. Requires
              restart.</span
            >
            ${this.renderFieldValue(
              'server.mcp.allowed_origins',
              this.mcpAllowedOrigins || '—',
              html`<sl-textarea
                data-mcp-field="allowed_origins"
                rows="3"
                value=${this.mcpAllowedOrigins}
                placeholder="https://app.example.com"
                @sl-input=${(e: Event) => {
                  this.mcpAllowedOrigins = (e.target as HTMLTextAreaElement).value;
                }}
              ></sl-textarea>`
            )}
          </div>
        </div>

        ${oauthVisible
          ? html`
              <div class="subsection" data-mcp-oauth-static-clients style="margin-top:1.25rem;">
                <div
                  style="display:flex;align-items:center;justify-content:space-between;margin-bottom:0.5rem;"
                >
                  <div>
                    <h4 style="margin:0;font-size:0.95rem;">OAuth 2.1 Static Clients</h4>
                    <span class="hint"
                      >Preregistered public PKCE (S256) clients. Changes apply immediately without
                      restarting the Hub.</span
                    >
                  </div>
                  ${!oauthReadOnly
                    ? html`<sl-button
                        size="small"
                        variant="default"
                        data-add-mcp-static-client
                        @click=${() => this.addMcpStaticClient()}
                      >
                        <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                        Add Static Client
                      </sl-button>`
                    : nothing}
                </div>
                ${this.mcpStaticClients.length === 0
                  ? html`<p class="hint">No static OAuth clients configured.</p>`
                  : this.mcpStaticClients.map(
                      (client, idx) => html`
                        <sl-card
                          class="runtime-card"
                          data-mcp-static-client-card=${String(idx)}
                          style="margin-top:0.75rem;"
                        >
                          <div
                            slot="header"
                            style="display:flex;align-items:center;justify-content:space-between;"
                          >
                            <div style="display:flex;align-items:center;gap:0.5rem;">
                              <strong
                                >${client.client_name ||
                                client.client_id ||
                                `Client #${idx + 1}`}</strong
                              >
                              ${client.client_id && client.client_name
                                ? html`<code>${client.client_id}</code>`
                                : nothing}
                            </div>
                            ${!oauthReadOnly
                              ? html`<sl-button
                                  size="small"
                                  variant="danger"
                                  data-remove-mcp-static-client=${String(idx)}
                                  @click=${() => this.removeMcpStaticClient(idx)}
                                >
                                  <sl-icon slot="prefix" name="trash"></sl-icon>
                                  Remove
                                </sl-button>`
                              : nothing}
                          </div>
                          <div class="form-grid">
                            <div class="form-field">
                              <label>Client ID</label>
                              <sl-input
                                data-mcp-client-field="client_id"
                                value=${client.client_id}
                                placeholder="e.g. claude-desktop"
                                ?disabled=${oauthReadOnly}
                                @sl-input=${(e: Event) => {
                                  this.updateMcpStaticClient(idx, {
                                    client_id: (e.target as HTMLInputElement).value,
                                  });
                                }}
                              ></sl-input>
                            </div>
                            <div class="form-field">
                              <label>Client Name</label>
                              <sl-input
                                data-mcp-client-field="client_name"
                                value=${client.client_name}
                                placeholder="Display name on consent screen"
                                ?disabled=${oauthReadOnly}
                                @sl-input=${(e: Event) => {
                                  this.updateMcpStaticClient(idx, {
                                    client_name: (e.target as HTMLInputElement).value,
                                  });
                                }}
                              ></sl-input>
                            </div>
                            <div class="form-field full-width">
                              <label>Redirect URIs</label>
                              <span class="hint"
                                >One URI per line (HTTPS or RFC 8252 loopback HTTP; no
                                fragment).</span
                              >
                              <sl-textarea
                                data-mcp-client-field="redirect_uris"
                                rows="2"
                                value=${client.redirect_uris_text}
                                placeholder="http://127.0.0.1:8765/callback"
                                ?disabled=${oauthReadOnly}
                                @sl-input=${(e: Event) => {
                                  this.updateMcpStaticClient(idx, {
                                    redirect_uris_text: (e.target as HTMLTextAreaElement).value,
                                  });
                                }}
                              ></sl-textarea>
                            </div>
                            <div class="form-field full-width">
                              <label>Allowed Scopes</label>
                              <span class="hint"
                                >Leave all unchecked to permit all supported MCP OAuth scopes.</span
                              >
                              <div style="display:flex;gap:1rem;flex-wrap:wrap;margin-top:0.25rem;">
                                ${MCP_OAUTH_SCOPES.map(
                                  (s) => html`
                                    <sl-checkbox
                                      data-mcp-client-scope=${s.value}
                                      ?checked=${client.allowed_scopes.includes(s.value)}
                                      ?disabled=${oauthReadOnly}
                                      @sl-change=${(e: Event) => {
                                        this.toggleMcpStaticClientScope(
                                          idx,
                                          s.value,
                                          (e.target as HTMLInputElement).checked
                                        );
                                      }}
                                      >${s.label}</sl-checkbox
                                    >
                                  `
                                )}
                              </div>
                            </div>
                          </div>
                        </sl-card>
                      `
                    )}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  /** @internal */
  renderHubApiServerSection() {
    return html`
      <div class="section">
        ${this.renderSectionHeader('Hub API Server', 'endpoints')}
        ${this.renderSectionMeta('endpoints')}
        <div class="form-grid">
          <div class="form-field">
            <label>Port</label>
            <span class="hint">Requires restart</span>
            ${this.renderFieldValue(
              'server.hub.port',
              String(this.hubPort || 9810),
              html`<sl-input
                type="number"
                value=${String(this.hubPort || 9810)}
                @sl-input=${(e: Event) => {
                  this.hubPort = parseInt((e.target as HTMLInputElement).value) || 0;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Host</label>
            <span class="hint">Requires restart</span>
            ${this.renderFieldValue(
              'server.hub.host',
              this.hubHost || '0.0.0.0',
              html`<sl-input
                value=${this.hubHost || '0.0.0.0'}
                @sl-input=${(e: Event) => {
                  this.hubHost = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field full-width">
            <label>Public URL</label>
            <span class="hint"
              >The Hub URL for agents, invite links and integrations. Applies after a restart.</span
            >
            ${this.renderFieldValue(
              PUBLIC_URL_KEY,
              this.hubPublicUrl,
              html`<sl-input
                value=${this.hubPublicUrl}
                placeholder="https://hub.example.com"
                @sl-input=${(e: Event) => {
                  this.hubPublicUrl = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}${this.renderPublicUrlInEffect()}
          </div>
          <div class="form-field full-width">
            <label>Monitoring Dashboard URL</label>
            <span class="hint"
              >Optional. The Health page links to this dashboard; leave empty for no link</span
            >
            ${this.renderFieldValue(
              'server.hub.monitoring_dashboard_url',
              this.hubMonitoringDashboardUrl,
              html`${this.renderEnvBadge('server.hub.monitoring_dashboard_url')}<sl-input
                  value=${this.hubMonitoringDashboardUrl}
                  placeholder="https://console.cloud.google.com/monitoring/dashboards/..."
                  @sl-input=${(e: Event) => {
                    this.hubMonitoringDashboardUrl = (e.target as HTMLInputElement).value;
                    this.monitoringDashboardUrlTouched = true;
                  }}
                ></sl-input>
                ${isHttpUrl(this.hubMonitoringDashboardUrl.trim()) ||
                this.hubMonitoringDashboardUrl.trim() === ''
                  ? nothing
                  : html`<span class="hint monitoring-url-invalid"
                      >Must be an absolute http:// or https:// URL</span
                    >`}`
            )}
          </div>
          ${this.renderContentUrlStatus()}
          <div class="form-field">
            <label>Read Timeout</label>
            ${this.renderFieldValue(
              'server.hub.read_timeout',
              this.hubReadTimeout || '30s',
              html`<sl-input
                value=${this.hubReadTimeout || '30s'}
                placeholder="30s"
                @sl-input=${(e: Event) => {
                  this.hubReadTimeout = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Write Timeout</label>
            ${this.renderFieldValue(
              'server.hub.write_timeout',
              this.hubWriteTimeout || '60s',
              html`<sl-input
                value=${this.hubWriteTimeout || '60s'}
                placeholder="60s"
                @sl-input=${(e: Event) => {
                  this.hubWriteTimeout = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field full-width">
            <span class="hint" data-admin-emails-moved-hint
              >Admin Emails moved to
              <a href="/admin/access-settings">Access Settings &rarr; Sign-in</a>.</span
            >
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderAgentLifecycleSection() {
    return html`
      <div class="section">
        ${this.renderSectionHeader('Agent Lifecycle', 'lifecycle')}
        ${this.renderSectionMeta('lifecycle')}
        <div class="form-grid">
          <div class="form-field">
            <label>Soft Delete Retention</label>
            <span class="hint"
              >How long soft-deleted agents are retained (e.g., 72h). Empty disables
              soft-delete.</span
            >
            ${this.renderFieldValue(
              'server.hub.soft_delete_retention',
              this.hubSoftDeleteRetention || '—',
              html`${this.renderEnvBadge('server.hub.soft_delete_retention')}<sl-input
                  value=${this.hubSoftDeleteRetention}
                  placeholder="72h"
                  @sl-input=${(e: Event) => {
                    this.hubSoftDeleteRetention = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
          <div class="form-field">
            ${this.renderFieldValue(
              'server.hub.soft_delete_retain_files',
              this.hubSoftDeleteRetainFiles ? 'Enabled' : 'Disabled',
              html`${this.renderEnvBadge('server.hub.soft_delete_retain_files')}<sl-switch
                  ?checked=${this.hubSoftDeleteRetainFiles}
                  @sl-change=${(e: Event) => {
                    this.hubSoftDeleteRetainFiles = (e.target as HTMLInputElement).checked;
                  }}
                  >Retain files on soft delete</sl-switch
                >`
            )}
          </div>
          <div class="form-field">
            ${this.renderFieldValue(
              'server.hub.auto_suspend_stalled',
              this.hubAutoSuspendStalled ? 'Enabled' : 'Disabled',
              html`${this.renderEnvBadge('server.hub.auto_suspend_stalled')}<sl-switch
                  ?checked=${this.hubAutoSuspendStalled}
                  @sl-change=${(e: Event) => {
                    this.hubAutoSuspendStalled = (e.target as HTMLInputElement).checked;
                  }}
                  >Auto-suspend stalled agents</sl-switch
                >`
            )}
            <span class="hint"
              >When enabled, agents detected as stalled are automatically suspended (container
              stopped, session preserved for resume).</span
            >
          </div>
          <div class="form-field">
            <label>Stalled Threshold</label>
            <span class="hint"
              >Duration before marking agents as stalled (e.g. 5m, 10m, 30m). Minimum 2m.</span
            >
            ${this.renderFieldValue(
              'server.hub.stalled_threshold',
              this.hubStalledThreshold || '5m (default)',
              html`${this.renderEnvBadge('server.hub.stalled_threshold')}<sl-input
                  value=${this.hubStalledThreshold}
                  placeholder="5m"
                  @sl-input=${(e: Event) => {
                    this.hubStalledThreshold = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
          <div class="form-field">
            ${this.renderFieldValue(
              'server.hub.auto_suspend_idle',
              this.hubAutoSuspendIdle ? 'Enabled' : 'Disabled',
              html`${this.renderEnvBadge('server.hub.auto_suspend_idle')}<sl-switch
                  ?checked=${this.hubAutoSuspendIdle}
                  @sl-change=${(e: Event) => {
                    this.hubAutoSuspendIdle = (e.target as HTMLInputElement).checked;
                  }}
                  >Auto-suspend idle agents</sl-switch
                >`
            )}
            <span class="hint" data-testid="auto-suspend-idle-hint"
              >When enabled, agents that report idle or completed (or a harness error) for longer
              than Idle Suspend After are suspended (container stopped, session preserved). A
              message, mention, notification or scheduled message for an agent the hub suspended
              resumes it. Takes effect only while the lifecycle.idle_suspend experiment is on. An
              idle suspend that does not finish is completed or abandoned by the hub
              automatically.</span
            >
          </div>
          <div class="form-field">
            <label>Idle Suspend After</label>
            <span class="hint" data-testid="idle-suspend-after-hint"
              >How long an agent stays idle or completed before it is suspended (e.g. 15m, 1h).
              Minimum 5m; a shorter value is ignored and the 15m default applies.</span
            >
            ${this.renderFieldValue(
              'server.hub.idle_suspend_after',
              this.hubIdleSuspendAfter || '15m (default)',
              html`${this.renderEnvBadge('server.hub.idle_suspend_after')}<sl-input
                  value=${this.hubIdleSuspendAfter}
                  placeholder="15m"
                  @sl-input=${(e: Event) => {
                    this.hubIdleSuspendAfter = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
        </div>
        ${this.renderAutoShutoff()} ${this.renderStartTimings()}
      </div>
    `;
  }

  private async handleDisableStoredAutoShutoff(): Promise<void> {
    if (this.saving || !this.loadedHubAutoShutoffEnabled) return;
    this.saving = true;
    this.clearSaveErrors();
    try {
      const payload: Record<string, unknown> = {
        server: { hub: { auto_shutoff_enabled: false } },
      };
      if (this.settingsTier === 'db' && this.loadedRevisions['lifecycle'] !== undefined) {
        payload.expected_revisions = { lifecycle: this.loadedRevisions['lifecycle'] };
      }
      const res = await apiFetch('/api/v1/admin/server-config', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (!res.ok) {
        await this.handleSaveError(res);
        return;
      }
      invalidatePublicSettings();
      void getPublicSettings();
      const result = (await res.json()) as {
        reload?: ReloadResult;
        ignored_keys?: string[];
        warnings?: string[];
      };
      this.reloadResult = result.reload ?? null;
      const ignoredKeys =
        result.ignored_keys && result.ignored_keys.length > 0 ? result.ignored_keys : null;
      await this.loadConfig();
      this.successMessage = 'Settings saved successfully';
      this.ignoredKeysNotice = ignoredKeys;
      this.saveWarningsNotice =
        result.warnings && result.warnings.length > 0 ? result.warnings : null;
    } catch {
      this.error = 'Failed to save settings';
    } finally {
      this.saving = false;
    }
  }

  private renderAutoShutoff(): ReturnType<typeof html> | typeof nothing {
    if (!isFeatureEnabled(AUTO_SHUTOFF_FLAG)) {
      if (this.loadedHubAutoShutoffEnabled !== true) {
        return nothing;
      }
      const canOpenExperimentsTab = this.visibleTabs.some((t) => t.id === 'experiments');
      const canDisable = this.readOnlyReason('server.hub.auto_shutoff_enabled') === null;
      return html`<div class="auto-shutoff" data-testid="auto-shutoff-mismatch">
        <label class="subsection-label">Automatic End-of-Day Shut-off</label>
        <sl-alert variant="warning" open data-auto-shutoff-mismatch>
          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
          <code>server.hub.auto_shutoff_enabled</code> is stored as <strong>true</strong>, but
          experiment <code>${AUTO_SHUTOFF_FLAG}</code> is off. Automatic end-of-day agent shut-off
          is not currently active. Enable the experiment on
          <strong>Admin &gt; Operations Settings &gt; Experiments</strong> to activate daily
          shut-off, or disable the stored setting below.
          ${canOpenExperimentsTab || canDisable
            ? html`<div
                class="auto-shutoff-mismatch-actions"
                style="display:flex;gap:0.5rem;margin-top:0.5rem;flex-wrap:wrap;"
              >
                ${canOpenExperimentsTab
                  ? html`<sl-button
                      size="small"
                      variant="default"
                      data-open-experiments-tab
                      @click=${(): void => {
                        this.selectMainTab('experiments');
                      }}
                      >Open Experiments tab</sl-button
                    >`
                  : nothing}
                ${canDisable
                  ? html`<sl-button
                      size="small"
                      variant="warning"
                      data-disable-auto-shutoff
                      ?loading=${this.saving}
                      @click=${(): void => {
                        void this.handleDisableStoredAutoShutoff();
                      }}
                      >Disable automatic shut-off</sl-button
                    >`
                  : nothing}
              </div>`
            : nothing}
        </sl-alert>
      </div>`;
    }
    const projectById = new Map<string, HubProjectSummary>(
      this.availableProjects.map((p) => [p.id, p])
    );
    const exemptSet = new Set(this.hubAutoShutoffExemptProjects);
    const selectableProjects = this.availableProjects.filter((p) => !exemptSet.has(p.id));
    const exemptDisplay =
      this.hubAutoShutoffExemptProjects.length === 0
        ? 'None'
        : this.hubAutoShutoffExemptProjects
            .map((id) => {
              const p = projectById.get(id);
              return p ? formatHubProjectLabel(p) : id;
            })
            .join(', ');
    const pickerPlaceholder = !this.availableProjectsLoaded
      ? 'Loading projects...'
      : this.availableProjects.length === 0 && this.availableProjectsError
        ? 'Project list unavailable'
        : selectableProjects.length === 0
          ? this.availableProjects.length === 0
            ? 'No projects available'
            : 'All loaded projects exempted'
          : 'Select a project to exempt...';

    return html`<div class="auto-shutoff" data-testid="auto-shutoff-subsection">
      <label class="subsection-label">Automatic End-of-Day Shut-off</label>
      <span class="hint" data-testid="auto-shutoff-hint"
        >Stop-only compute cost saver: automatically stops running agents once per local calendar
        day at the configured time and timezone, and never auto-starts or auto-wakes them. Agents in
        exempt projects are left running.</span
      >
      <div class="form-grid">
        <div class="form-field full-width">
          ${this.renderFieldValue(
            'server.hub.auto_shutoff_enabled',
            this.hubAutoShutoffEnabled ? 'Enabled' : 'Disabled',
            html`${this.renderEnvBadge('server.hub.auto_shutoff_enabled')}<sl-switch
                data-field="server.hub.auto_shutoff_enabled"
                ?checked=${this.hubAutoShutoffEnabled}
                @sl-change=${(e: Event): void => {
                  this.hubAutoShutoffEnabled = (e.target as HTMLInputElement).checked;
                }}
                >Enable automatic end-of-day agent shut-off</sl-switch
              >`
          )}
        </div>
        <div class="form-field">
          <label>End-of-Day Shut-off Time</label>
          <span class="hint"
            >Local 24-hour time in <code>HH:MM</code> format (<code>00:00</code> to
            <code>23:59</code>, e.g. <code>17:00</code>). Required when enabled.</span
          >
          ${this.renderFieldValue(
            'server.hub.auto_shutoff_time',
            this.hubAutoShutoffTime || 'Not set',
            html`${this.renderEnvBadge('server.hub.auto_shutoff_time')}<sl-input
                class="sr-label-control"
                data-field="server.hub.auto_shutoff_time"
                label="End-of-Day Shut-off Time"
                type="text"
                inputmode="numeric"
                .value=${this.hubAutoShutoffTime}
                placeholder="17:00"
                clearable
                @sl-input=${(e: Event): void => {
                  this.hubAutoShutoffTime = (e.target as HTMLInputElement).value;
                }}
                @sl-clear=${(): void => {
                  this.hubAutoShutoffTime = '';
                }}
              ></sl-input>`
          )}
          ${this.autoShutoffTimeError
            ? this.autoShutoffDirty
              ? html`<div class="field-error" data-client-error="server.hub.auto_shutoff_time">
                  ${this.autoShutoffTimeError}
                </div>`
              : html`<div
                  class="hint field-warning"
                  data-client-warning="server.hub.auto_shutoff_time"
                >
                  ${this.autoShutoffTimeError}
                </div>`
            : nothing}
        </div>
        <div class="form-field">
          <label>End-of-Day Shut-off Timezone</label>
          <span class="hint"
            >Portable IANA timezone name (e.g. <code>America/Edmonton</code>, <code>UTC</code>) used
            to evaluate the shut-off time. Required when enabled.</span
          >
          ${this.renderFieldValue(
            'server.hub.auto_shutoff_timezone',
            this.hubAutoShutoffTimezone || 'Not set',
            html`${this.renderEnvBadge('server.hub.auto_shutoff_timezone')}<scion-timezone-picker
                data-field="server.hub.auto_shutoff_timezone"
                label="End-of-Day Shut-off Timezone"
                hide-label
                placeholder="Search for a timezone (e.g. America/Edmonton, UTC)..."
                .value=${this.hubAutoShutoffTimezone}
                @timezone-change=${(e: CustomEvent<TimezoneChangeDetail>): void => {
                  this.hubAutoShutoffTimezone = e.detail.timezone;
                }}
              ></scion-timezone-picker>`
          )}
          ${this.autoShutoffTimezoneError
            ? this.autoShutoffDirty
              ? html`<div class="field-error" data-client-error="server.hub.auto_shutoff_timezone">
                  ${this.autoShutoffTimezoneError}
                </div>`
              : html`<div
                  class="hint field-warning"
                  data-client-warning="server.hub.auto_shutoff_timezone"
                >
                  ${this.autoShutoffTimezoneError}
                </div>`
            : nothing}
        </div>
        <div class="form-field full-width">
          <label>End-of-Day Shut-off Exempt Projects</label>
          <span class="hint" data-testid="exempt-projects-hint"
            >Projects whose running agents are skipped by automatic end-of-day shut-off. Leave empty
            to apply to all
            projects.${this.availableProjectsTruncated
              ? ' Showing the first 2,000 projects; previously stored exemptions remain preserved.'
              : ''}</span
          >
          ${this.renderFieldValue(
            'server.hub.auto_shutoff_exempt_projects',
            exemptDisplay,
            html`${this.renderEnvBadge('server.hub.auto_shutoff_exempt_projects')}
              <div
                class="exempt-projects-control"
                data-field="server.hub.auto_shutoff_exempt_projects"
              >
                <div class="exempt-projects-picker-row">
                  <sl-select
                    class="sr-label-control"
                    data-exempt-project-picker
                    label="End-of-Day Shut-off Exempt Projects"
                    placeholder=${pickerPlaceholder}
                    hoist
                    ?disabled=${selectableProjects.length === 0}
                    .value=${''}
                    @sl-change=${(e: Event): void => {
                      const sel = e.target as HTMLElement & { value?: string };
                      const id = typeof sel.value === 'string' ? sel.value : '';
                      if (id && !this.hubAutoShutoffExemptProjects.includes(id)) {
                        this.hubAutoShutoffExemptProjects = [
                          ...this.hubAutoShutoffExemptProjects,
                          id,
                        ];
                      }
                      sel.value = '';
                    }}
                  >
                    ${selectableProjects.map(
                      (project) =>
                        html`<sl-option value=${project.id}
                          >${formatHubProjectLabel(project)}</sl-option
                        >`
                    )}
                  </sl-select>
                </div>
                ${this.availableProjectsError
                  ? html`<div
                      class="hint field-warning exempt-projects-load-warning"
                      data-testid="exempt-projects-load-warning"
                    >
                      <span>${this.availableProjectsError}</span>
                      <sl-button
                        size="small"
                        variant="text"
                        data-action="retry-load-projects"
                        @click=${(): void => {
                          void this.loadHubProjects();
                        }}
                        >Retry</sl-button
                      >
                    </div>`
                  : nothing}
                ${this.hubAutoShutoffExemptProjects.length > 0
                  ? html`<div
                      class="exempt-projects-tags"
                      role="list"
                      aria-label="Exempt projects"
                      data-testid="exempt-projects-tags"
                    >
                      ${this.hubAutoShutoffExemptProjects.map((id) => {
                        const project = projectById.get(id);
                        let chipLabel: string;
                        let isUnknown = false;
                        if (project) {
                          chipLabel = formatHubProjectLabel(project);
                        } else if (!this.availableProjectsLoaded) {
                          chipLabel = id;
                        } else if (this.availableProjectsError) {
                          chipLabel = `${id} (project list unavailable)`;
                          isUnknown = true;
                        } else if (this.availableProjectsTruncated) {
                          chipLabel = id;
                          isUnknown = true;
                        } else {
                          chipLabel = `${id} (not found)`;
                          isUnknown = true;
                        }
                        return html`<sl-tag
                          role="listitem"
                          size="small"
                          variant=${isUnknown ? 'warning' : 'neutral'}
                          removable
                          data-exempt-project=${id}
                          data-unknown-exempt-project=${isUnknown ? id : nothing}
                          @sl-remove=${(): void => {
                            this.hubAutoShutoffExemptProjects =
                              this.hubAutoShutoffExemptProjects.filter((item) => item !== id);
                          }}
                          >${chipLabel}</sl-tag
                        >`;
                      })}
                      <sl-button
                        size="small"
                        variant="text"
                        data-action="clear-exempt-projects"
                        @click=${(): void => {
                          this.hubAutoShutoffExemptProjects = [];
                        }}
                        >Clear all</sl-button
                      >
                    </div>`
                  : nothing}
              </div>`
          )}
        </div>
      </div>
    </div>`;
  }

  /** @internal */
  renderChatRetentionSection() {
    return html`<scion-admin-chat-retention></scion-admin-chat-retention>`;
  }

  /** @internal */
  renderDecisionRetentionSection() {
    return html`<scion-admin-decision-retention></scion-admin-decision-retention>`;
  }

  /** @internal */
  renderExperimentsSection() {
    return html`
      <scion-admin-experiments
        .active=${this.activeTab === 'experiments'}
      ></scion-admin-experiments>
    `;
  }

  /**
   * Agent start timing (server.hub.start_*, ptone/scion#3925): the start
   * claim lease, the start deadline and the holds for a start whose outcome
   * is unknown. Empty means the hub's coded default; the hub validates the
   * ranges on save.
   */
  private renderStartTimings(): ReturnType<typeof html> {
    return html`<div class="start-timings">
      <label class="subsection-label">Agent Start</label>
      <span class="hint"
        >Timing of agent starts across hub nodes. Leave a field empty to use the default.</span
      >
      <div class="form-grid">
        ${START_TIMINGS.map((t) => {
          const key = `server.hub.${t.key}`;
          const value = this.hubStartTimings[t.key];
          return html`<div class="form-field" data-start-timing=${t.key}>
            <label>${KOANF_KEY_LABELS[key]}</label>
            <span class="hint">${t.hint}</span>
            ${this.renderFieldValue(
              key,
              value || `${t.defaultValue} (default)`,
              html`${this.renderEnvBadge(key)}<sl-input
                  value=${value}
                  placeholder=${t.defaultValue}
                  @sl-input=${(e: Event): void => {
                    this.hubStartTimings = {
                      ...this.hubStartTimings,
                      [t.key]: (e.target as HTMLInputElement).value,
                    };
                  }}
                ></sl-input>`
            )}
          </div>`;
        })}
      </div>
    </div>`;
  }

  /**
   * Hub upload limits, chunk sizing, and resumable session quotas
   * (`server.hub.uploads`, Layer-1 section `uploads`).
   */
  /** @internal */
  renderHubUploadsSection(): ReturnType<typeof html> {
    return html`
      <div class="section" data-section="uploads">
        ${this.renderSectionHeader('Uploads', 'uploads')} ${this.renderSectionMeta('uploads')}
        <p class="hint" style="margin: 0 0 1rem 0;">
          Per-file upload limits, chunk sizing, and resumable session quotas. Leave a field empty to
          use the hub default. Changes apply live across all replicas.
        </p>
        <div class="form-grid">
          ${HUB_UPLOAD_FIELDS.map((field) => {
            const fullKey = `server.hub.uploads.${field.key}`;
            const val = this.hubUploads[field.key];
            const display = val || field.defaultLabel;
            return html`
              <div class="form-field">
                <label>${field.label}</label>
                <span class="hint">${field.hint}</span>
                ${this.renderFieldValue(
                  fullKey,
                  display,
                  html`${this.renderEnvBadge(fullKey)}<sl-input
                      data-field=${fullKey}
                      type=${field.kind === 'int' ? 'number' : 'text'}
                      min=${field.min !== undefined ? String(field.min) : nothing}
                      max=${field.max !== undefined ? String(field.max) : nothing}
                      value=${val}
                      placeholder=${field.placeholder}
                      @sl-input=${(e: Event): void => {
                        this.hubUploads = {
                          ...this.hubUploads,
                          [field.key]: (e.target as HTMLInputElement).value,
                        };
                      }}
                    ></sl-input>`
                )}
              </div>
            `;
          })}
        </div>
      </div>
    `;
  }

  /**
   * Hub artifact service settings (DB-only Layer-1 section `artifacts`).
   */
  /** @internal */
  renderArtifactsSection(): ReturnType<typeof html> | typeof nothing {
    if (this.settingsTier !== 'db') return nothing;
    const validationErrors = this.artifactsValidationErrors;
    return html`
      <div class="section" data-section="artifacts">
        ${this.renderSectionHeader('Artifacts', 'artifacts')} ${this.renderSectionMeta('artifacts')}
        <p class="hint" style="margin: 0 0 1rem 0;">
          Artifact retention, share link lifetimes, size limits, and remote image fetching. Leave a
          field empty to use the hub default. Changes apply live without restart. Retention changes
          apply going forward only: existing artifacts with no expiry are unaffected.
        </p>
        ${validationErrors.length > 0
          ? html`
              <sl-alert
                variant="danger"
                open
                data-artifacts-validation-error
                style="margin-bottom: 1rem;"
              >
                <ul style="margin: 0; padding-left: 1.25rem;">
                  ${validationErrors.map((msg) => html`<li>${msg}</li>`)}
                </ul>
              </sl-alert>
            `
          : nothing}
        <div class="form-grid">
          ${ARTIFACT_FIELDS.map((field) => {
            const fullKey = `artifacts.${field.key}`;
            const val = this.artifactsSettings[field.key];
            return html`
              <div class="form-field">
                ${field.kind === 'bool'
                  ? html`
                      <sl-select
                        data-field=${fullKey}
                        label=${field.label}
                        value=${val}
                        @sl-change=${(e: Event): void => {
                          this.artifactsSettings = {
                            ...this.artifactsSettings,
                            [field.key]: (e.target as HTMLSelectElement).value,
                          };
                        }}
                      >
                        <sl-option value="">${field.defaultLabel}</sl-option>
                        <sl-option value="true">Enabled</sl-option>
                        <sl-option value="false">Disabled</sl-option>
                      </sl-select>
                    `
                  : html`
                      <sl-input
                        data-field=${fullKey}
                        label=${field.label}
                        type="number"
                        min=${field.min !== undefined ? String(field.min) : nothing}
                        max=${field.max !== undefined ? String(field.max) : nothing}
                        value=${val}
                        placeholder=${field.placeholder ?? nothing}
                        @sl-input=${(e: Event): void => {
                          this.artifactsSettings = {
                            ...this.artifactsSettings,
                            [field.key]: (e.target as HTMLInputElement).value,
                          };
                        }}
                      ></sl-input>
                    `}
                <span class="hint">${field.hint}</span>
              </div>
            `;
          })}
        </div>
      </div>
    `;
  }

  /**
   * The hub's own metrics and trace export: one switch per exporter (applies
   * after a restart) and, read-only, the exporters as started with the
   * export project and its source (ptone/scion#4914). The export project is
   * not editable here.
   */
  /** @internal */
  renderHubObservabilitySection(): ReturnType<typeof html> {
    return html`
      <div class="section hub-observability">
        ${this.renderSectionHeader('Hub Observability Export', 'hub_observability')}
        ${this.renderSectionMeta('hub_observability')}
        <div class="form-grid">
          ${this.renderHubExportSwitch('metrics')} ${this.renderHubExportSwitch('tracing')}
          <div class="form-field full-width">
            <label>Export Project</label>
            ${this.renderHubExportProject()}
          </div>
        </div>
      </div>
    `;
  }

  private renderHubExportSwitch(exporter: 'metrics' | 'tracing'): ReturnType<typeof html> {
    const isMetrics = exporter === 'metrics';
    const key = isMetrics ? HUB_METRICS_ENABLED_KEY : HUB_TRACING_ENABLED_KEY;
    const value = isMetrics ? this.hubMetricsEnabled : this.hubTracingEnabled;
    const loaded = isMetrics ? this.loadedHubMetricsEnabled : this.loadedHubTracingEnabled;
    const running = this.observabilityExport?.[exporter];
    const set = (v: boolean | null) => {
      if (isMetrics) this.hubMetricsEnabled = v;
      else this.hubTracingEnabled = v;
    };
    // An unset switch is drawn in the state the earlier rule gave at
    // startup, or off when the hub did not report it; the label next to
    // the toggle says the switch is unset either way.
    const unsetChecked = running?.enabled ?? false;
    const checked = value ?? unsetChecked;
    // Toggling a switch that is not stored back to the state it showed
    // while unset leaves it unset, so toggling twice sends nothing.
    const onToggle = (on: boolean) => set(loaded === null && on === unsetChecked ? null : on);
    const defaultRule = isMetrics
      ? 'on when SCION_SERVER_HUB_GCPPROJECTID is set'
      : 'on when SCION_TRACING_ENABLED and SCION_SERVER_HUB_GCPPROJECTID are set';
    const defaultLabel = running
      ? `Default (${running.enabled ? 'on' : 'off'})`
      : 'Default (state not reported)';
    const display = value === null ? defaultLabel : value ? 'Enabled' : 'Disabled';
    return html`<div class="form-field full-width">
      ${this.renderFieldValue(
        key,
        display,
        html`${this.renderEnvBadge(key)}<sl-switch
            class="hub-export-switch"
            data-key=${key}
            ?checked=${checked}
            @sl-change=${(e: Event) => onToggle((e.target as HTMLInputElement).checked)}
            >${isMetrics ? 'Export hub metrics' : 'Export hub traces'}</sl-switch
          >${value !== null
            ? html`<sl-button
                size="small"
                variant="text"
                class="hub-export-default"
                data-key=${key}
                @click=${() => set(null)}
                >Use default</sl-button
              >`
            : html`<span class="hint hub-export-default-state" data-key=${key}
                >${defaultLabel}</span
              >`}`
      )}
      <span class="hint hub-export-restart" data-key=${key}
        >${value === null ? `Not set: ${defaultRule}. ` : ''}Applies after restart.</span
      >
      ${running
        ? html`<span class="hint hub-export-in-effect" data-key=${key}
            >In effect: ${running.enabled ? 'on' : 'off'} (${running.reason})</span
          >`
        : nothing}
    </div>`;
  }

  /** The export project resolved at startup and its source; read-only. */
  private renderHubExportProject(): ReturnType<typeof html> {
    const project = this.observabilityExport?.project;
    if (!this.observabilityExport) {
      return html`<span class="hint hub-export-project">Not reported by this hub.</span>`;
    }
    if (!project?.id) {
      return html`<span class="read-only-value hub-export-project">None resolved</span>
        <span class="hint">${project?.detail ?? ''}</span>
        <span class="hint hub-export-project-remedy"
          >Set SCION_SERVER_HUB_GCPPROJECTID or server.hub.gcp_project_id in settings.yaml, or run
          on Google Cloud. Not editable here.</span
        >`;
    }
    return html`<span class="read-only-value hub-export-project"
        ><code>${project.id}</code> (source: ${project.source})</span
      >
      <span class="hint"
        >SCION_SERVER_HUB_GCPPROJECTID or server.hub.gcp_project_id in settings.yaml when set, else
        the project of the Google Cloud metadata server. Not editable here.</span
      >`;
  }

  /** @internal */
  renderCrossProjectMessagingSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Cross-Project Agent Messaging</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            <sl-switch
              ?checked=${this.crossProjectMessagingEnabled}
              ?disabled=${this.crossProjectMessagingLoading}
              @sl-change=${(e: Event) => {
                const enabled = (e.target as HTMLInputElement & { checked: boolean }).checked;
                void this.saveCrossProjectMessaging(enabled);
              }}
              >Allow agent messaging across projects</sl-switch
            >
            <span class="hint">
              When enabled, agents in Hub mode can send direct messages to agents in other projects
              on this Hub. The sender needs Hub mode; each destination project independently chooses
              whether to accept external messages. Disabling takes effect for new cross-project
              checks and delayed deliveries. Already delivered messages are not recalled.
            </span>
            ${this.crossProjectMessagingError
              ? html`<div class="status-message error" style="margin-top: 0.5rem">
                  ${this.crossProjectMessagingError}
                </div>`
              : nothing}
            ${this.crossProjectMessagingSuccess
              ? html`<div class="status-message success" style="margin-top: 0.5rem">
                  ${this.crossProjectMessagingSuccess}
                </div>`
              : nothing}
            <span class="hint" style="margin-top: 0.25rem; font-size: 0.6875rem">
              Revision: ${this.crossProjectMessagingRevision}
            </span>
          </div>
        </div>
      </div>
    `;
  }

  // ── Runtimes & Profiles tab ──

  // ── Runtimes section ──

  /** @internal */
  renderRuntimesSection() {
    const runtimeNames = Object.keys(this.runtimes);
    const runtimeReadOnly = this.readOnlyReason('runtimes');
    return html`
      <div class="section">
        ${this.renderSectionHeader('Runtimes', 'runtimes')} ${this.renderSectionMeta('runtimes')}
        ${runtimeReadOnly ? html`${this.renderReadOnlyBadge(runtimeReadOnly)}` : nothing}
        ${runtimeNames.length === 0
          ? html`<p class="hint">No runtimes configured.</p>`
          : runtimeNames.map((name) => this.renderRuntimeEntry(name, !!runtimeReadOnly))}
        ${!runtimeReadOnly
          ? html`
              <div class="add-entry-row">
                <sl-input
                  size="small"
                  placeholder="Runtime name (e.g. docker, cloudrun-prod)"
                  value=${this.newRuntimeName}
                  @sl-input=${(e: Event) => {
                    this.newRuntimeName = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
                <sl-button
                  size="small"
                  variant="default"
                  ?disabled=${!this.newRuntimeName.trim() ||
                  hasOwn(this.runtimes, this.newRuntimeName.trim())}
                  @click=${() => this.addRuntime()}
                >
                  <sl-icon slot="prefix" name="plus-circle"></sl-icon>
                  Add Runtime
                </sl-button>
              </div>
              ${hasOwn(this.runtimes, this.newRuntimeName.trim())
                ? html`<small class="hint" style="color:var(--sl-color-danger-600);"
                    >A runtime named "${this.newRuntimeName.trim()}" already exists.</small
                  >`
                : nothing}
            `
          : nothing}
      </div>
    `;
  }

  private renderRuntimeEntry(name: string, readOnly: boolean) {
    const rt = this.runtimes[name];
    if (!rt) return nothing;
    const isCloudRun = rt.type === 'cloudrun' || rt.type === 'cloudrun-instances';
    // Docker and podman cards leave out the Kubernetes-only fields, the ones a
    // switch to that type clears (ptone/scion#2649).
    const hideK8sFields = isNonKubernetesContainerType(rt.type || '');
    return html`
      <sl-card class="runtime-card">
        <div slot="header" style="display:flex;align-items:center;justify-content:space-between;">
          <strong>${name}</strong>
          ${!readOnly
            ? html`<sl-button
                size="small"
                variant="danger"
                @click=${() => this.removeRuntime(name)}
              >
                <sl-icon slot="prefix" name="trash"></sl-icon>
                Remove
              </sl-button>`
            : nothing}
        </div>
        <div class="form-grid">
          <div class="form-field">
            <label>Type</label>
            <sl-select
              value=${rt.type || ''}
              ?disabled=${readOnly}
              @sl-change=${(e: Event) => {
                void this.changeRuntimeType(name, e.target as HTMLSelectElement);
              }}
            >
              <sl-option value="docker">docker</sl-option>
              <sl-option value="podman">podman</sl-option>
              <sl-option value="kubernetes">kubernetes</sl-option>
              <sl-option value="cloudrun">cloudrun</sl-option>
              <sl-option value="cloudrun-instances">cloudrun-instances</sl-option>
            </sl-select>
          </div>
          <div class="form-field">
            <label>Sync</label>
            <sl-input
              value=${rt.sync || ''}
              placeholder="e.g. mutagen"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateRuntimeField(name, 'sync', (e.target as HTMLInputElement).value);
              }}
            ></sl-input>
          </div>
          ${!isCloudRun
            ? html`
                <div class="form-field">
                  <label>Host</label>
                  <sl-input
                    value=${rt.host || ''}
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      this.updateRuntimeField(name, 'host', (e.target as HTMLInputElement).value);
                    }}
                  ></sl-input>
                </div>
                <div class="form-field">
                  <label>Context</label>
                  <sl-input
                    value=${rt.context || ''}
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      this.updateRuntimeField(
                        name,
                        'context',
                        (e.target as HTMLInputElement).value
                      );
                    }}
                  ></sl-input>
                </div>
                ${hideK8sFields
                  ? nothing
                  : html`
                      <div class="form-field">
                        <label>Namespace</label>
                        <sl-input
                          value=${rt.namespace || ''}
                          ?disabled=${readOnly}
                          @sl-input=${(e: Event) => {
                            this.updateRuntimeField(
                              name,
                              'namespace',
                              (e.target as HTMLInputElement).value
                            );
                          }}
                        ></sl-input>
                      </div>
                      ${this.renderSharedDirFields(
                        `runtimes.${name}`,
                        rt.shared_dir_storage_class,
                        rt.shared_dir_size,
                        readOnly,
                        (field, value) => this.updateRuntimeField(name, field, value)
                      )}
                      <div class="form-field">
                        <sl-switch
                          ?checked=${rt.gke || false}
                          ?disabled=${readOnly}
                          @sl-change=${(e: Event) => {
                            this.updateRuntimeBool(
                              name,
                              'gke',
                              (e.target as HTMLInputElement).checked
                            );
                          }}
                          >GKE cluster</sl-switch
                        >
                        <span class="hint">Enable GKE-specific features</span>
                      </div>
                      <div class="form-field">
                        <sl-switch
                          ?checked=${rt.list_all_namespaces || false}
                          ?disabled=${readOnly}
                          @sl-change=${(e: Event) => {
                            this.updateRuntimeBool(
                              name,
                              'list_all_namespaces',
                              (e.target as HTMLInputElement).checked
                            );
                          }}
                          >List all namespaces</sl-switch
                        >
                        <span class="hint">List agents across all namespaces</span>
                      </div>
                      <div class="form-field">
                        <label>Safe to Evict</label>
                        <span class="hint"
                          >Kubernetes only. false adds the cluster-autoscaler safe-to-evict: "false"
                          annotation to agent pods; true adds nothing. A profile's value wins.</span
                        >
                        ${this.renderSafeToEvictSelect(rt.safe_to_evict, readOnly, (v) =>
                          this.updateRuntimeSafeToEvict(name, v)
                        )}
                        ${this.renderSafeToEvictIgnored(this.isKubernetesRuntime(name))}
                      </div>
                    `}
              `
            : html`
                <div class="form-field">
                  <label>GCP Project</label>
                  <sl-input
                    value=${this.cloudRunFieldValue(rt, 'project')}
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      this.updateRuntimeCloudRun(
                        name,
                        'project',
                        (e.target as HTMLInputElement).value
                      );
                    }}
                  ></sl-input>
                </div>
                <div class="form-field">
                  <label>GCP Region</label>
                  <sl-input
                    value=${this.cloudRunFieldValue(rt, 'region')}
                    placeholder="e.g. us-central1"
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      this.updateRuntimeCloudRun(
                        name,
                        'region',
                        (e.target as HTMLInputElement).value
                      );
                    }}
                  ></sl-input>
                </div>
              `}
        </div>
        ${this.isKubernetesRuntime(name) ? this.renderK8sPlacement(name, rt, readOnly) : nothing}
      </sl-card>
    `;
  }

  // Key/value rows being edited, per runtime and map field, so a row with
  // an empty or duplicate key can exist while it is typed. The runtime's
  // map is rebuilt from the rows on every edit (rows with an empty key are
  // left out). Cleared on load.
  private k8sRows = new Map<string, Array<[string, string]>>();

  private mapRows(
    name: string,
    field: 'node_selector' | 'kubernetes_service_account_mappings'
  ): Array<[string, string]> {
    const id = `${name}\u0000${field}`;
    let rows = this.k8sRows.get(id);
    if (!rows) {
      rows = Object.entries(this.runtimes[name]?.[field] ?? {});
      this.k8sRows.set(id, rows);
    }
    return rows;
  }

  private setMapRows(
    name: string,
    field: 'node_selector' | 'kubernetes_service_account_mappings',
    rows: Array<[string, string]>
  ): void {
    this.k8sRows.set(`${name}\u0000${field}`, rows);
    const map: Record<string, string> = {};
    for (const [k, v] of rows) if (k !== '') map[k] = v;
    this.setRuntimeValue(name, field, Object.keys(map).length > 0 ? map : undefined);
  }

  /** Sets or removes one key of a runtime entry. */
  private setRuntimeValue(name: string, field: keyof V1RuntimeConfig, value: unknown): void {
    const updated = { ...this.runtimes };
    const rt = { ...updated[name] } as Record<string, unknown>;
    if (value === undefined || value === '') {
      delete rt[field];
    } else {
      rt[field] = value;
    }
    updated[name] = rt;
    this.runtimes = updated;
  }

  /**
   * Placement and identity problems of every Kubernetes runtime entry, as
   * the hub's save check sees them: a problem in a field the form changed
   * (or on a new entry) is an error and blocks Save; one in a field still
   * as loaded is a warning, as the hub accepts it with a save warning.
   */
  private get placementIssues(): { errors: PlacementIssue[]; warnings: PlacementIssue[] } {
    const errors: PlacementIssue[] = [];
    const warnings: PlacementIssue[] = [];
    for (const [name, rt] of Object.entries(this.runtimes)) {
      if (!this.isKubernetesRuntime(name)) continue;
      const loaded = hasOwn(this.loadedRuntimes, name) ? this.loadedRuntimes[name] : undefined;
      for (const issue of validateK8sRuntimeFields(name, rt)) {
        const field = issue.path.slice(`runtimes.${name}.`.length) as keyof V1RuntimeConfig;
        const same =
          loaded !== undefined && JSON.stringify(loaded[field]) === JSON.stringify(rt[field]);
        (same ? warnings : errors).push(issue);
      }
    }
    for (const [name, rows] of this.k8sRows) {
      const [rtName, field] = name.split('\u0000');
      if (!hasOwn(this.runtimes, rtName) || !this.isKubernetesRuntime(rtName)) continue;
      const keys = rows.map(([k]) => k);
      if (keys.some((k, i) => k === '' && rows[i][1] !== '')) {
        errors.push({
          path: `runtimes.${rtName}.${field}`,
          message: 'a row has a value but no key',
        });
      }
      if (new Set(keys.filter((k) => k !== '')).size !== keys.filter((k) => k !== '').length) {
        errors.push({ path: `runtimes.${rtName}.${field}`, message: 'the same key appears twice' });
      }
    }
    return { errors, warnings };
  }

  private get hasPlacementErrors(): boolean {
    return this.placementIssues.errors.length > 0;
  }

  /** Inline placement errors and warnings for one runtime field. */
  private renderPlacementIssues(path: string): typeof nothing | TemplateResult {
    const { errors, warnings } = this.placementIssues;
    const e = errors.filter((i) => i.path === path);
    const w = warnings.filter((i) => i.path === path);
    if (e.length === 0 && w.length === 0) return nothing;
    return html`${e.map(
      (i) => html`<span class="field-error" data-placement-error=${path}>${i.message}</span>`
    )}${w.map(
      (i) =>
        html`<span class="hint field-warning" data-placement-warning=${path}
          >${i.message} (stored value; the hub saves it with a warning)</span
        >`
    )}`;
  }

  /** The Kubernetes placement and identity fields of a kubernetes runtime entry. */
  private renderK8sPlacement(name: string, rt: V1RuntimeConfig, readOnly: boolean): TemplateResult {
    const p = `runtimes.${name}`;
    const tolerations = rt.tolerations ?? [];
    // Event handlers read the list as it is when they run, not as rendered,
    // so two edits between renders both apply.
    const currentTolerations = (): Toleration[] =>
      (this.runtimes[name]?.tolerations ?? []).map((x) => ({ ...x }));
    const setTolerations = (next: Toleration[]) =>
      this.setRuntimeValue(name, 'tolerations', next.length > 0 ? next : undefined);
    const mapEditor = (
      field: 'node_selector' | 'kubernetes_service_account_mappings',
      keyPlaceholder: string,
      valuePlaceholder: string
    ) => {
      const rows = this.mapRows(name, field);
      return html`<div class="k8s-rows" data-k8s-field=${field}>
        ${rows.map(
          ([k, v], i) =>
            html`<div class="k8s-row">
              <sl-input
                class="k8s-key"
                size="small"
                value=${k}
                placeholder=${keyPlaceholder}
                ?disabled=${readOnly}
                @sl-input=${(e: Event) => {
                  const next = this.mapRows(name, field).map((r) => [...r] as [string, string]);
                  next[i][0] = (e.target as HTMLInputElement).value;
                  this.setMapRows(name, field, next);
                }}
              ></sl-input>
              <sl-input
                class="k8s-value"
                size="small"
                value=${v}
                placeholder=${valuePlaceholder}
                ?disabled=${readOnly}
                @sl-input=${(e: Event) => {
                  const next = this.mapRows(name, field).map((r) => [...r] as [string, string]);
                  next[i][1] = (e.target as HTMLInputElement).value;
                  this.setMapRows(name, field, next);
                }}
              ></sl-input>
              ${!readOnly
                ? html`<sl-icon-button
                    class="k8s-remove"
                    name="x-lg"
                    label="Remove"
                    @click=${() =>
                      this.setMapRows(
                        name,
                        field,
                        this.mapRows(name, field).filter((_, j) => j !== i)
                      )}
                  ></sl-icon-button>`
                : nothing}
            </div>`
        )}
        ${!readOnly
          ? html`<sl-button
              class="k8s-add"
              size="small"
              @click=${() => this.setMapRows(name, field, [...this.mapRows(name, field), ['', '']])}
              >Add</sl-button
            >`
          : nothing}
      </div>`;
    };
    const textField = (
      field: 'runtime_class_name' | 'kubernetes_block_service_account' | 'priority_class_name',
      label: string,
      placeholder: string,
      hint: string
    ) =>
      html`<div class="form-field">
        <label>${label}</label>
        <sl-input
          class="k8s-${field}"
          value=${rt[field] ?? ''}
          placeholder=${placeholder}
          ?disabled=${readOnly}
          @sl-input=${(e: Event) =>
            this.setRuntimeValue(name, field, (e.target as HTMLInputElement).value)}
        ></sl-input>
        <span class="hint">${hint}</span>
        ${this.renderPlacementIssues(`${p}.${field}`)}
      </div>`;
    return html`<details class="k8s-placement" ?open=${this.k8sSectionHasValues(rt)}>
      <summary>Kubernetes placement and identity</summary>
      <div class="form-grid">
        <div class="form-field full-width">
          <label>Node selector</label>
          <span class="hint">Node labels agent pods must match (label key to value).</span>
          ${mapEditor('node_selector', 'e.g. scion.dev/pool', 'e.g. agents')}
          ${this.renderPlacementIssues(`${p}.node_selector`)}
        </div>
        <div class="form-field full-width">
          <label>Tolerations</label>
          <span class="hint">Taints agent pods tolerate. Exists matches any value.</span>
          <div class="k8s-rows" data-k8s-field="tolerations">
            ${tolerations.map(
              (t, i) =>
                html`<div class="k8s-row">
                  <sl-input
                    class="tol-key"
                    size="small"
                    value=${t.key ?? ''}
                    placeholder="key"
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      const next = currentTolerations();
                      const v = (e.target as HTMLInputElement).value;
                      if (v) next[i].key = v;
                      else delete next[i].key;
                      setTolerations(next);
                    }}
                  ></sl-input>
                  <sl-select
                    class="tol-operator"
                    size="small"
                    value=${t.operator || 'Equal'}
                    ?disabled=${readOnly}
                    @sl-change=${(e: Event) => {
                      const next = currentTolerations();
                      next[i].operator = (e.target as HTMLSelectElement).value;
                      if (next[i].operator === 'Exists') delete next[i].value;
                      setTolerations(next);
                    }}
                  >
                    <sl-option value="Equal">Equal</sl-option>
                    <sl-option value="Exists">Exists</sl-option>
                  </sl-select>
                  <sl-input
                    class="tol-value"
                    size="small"
                    value=${t.value ?? ''}
                    placeholder="value"
                    ?disabled=${readOnly || t.operator === 'Exists'}
                    @sl-input=${(e: Event) => {
                      const next = currentTolerations();
                      const v = (e.target as HTMLInputElement).value;
                      if (v) next[i].value = v;
                      else delete next[i].value;
                      setTolerations(next);
                    }}
                  ></sl-input>
                  <sl-select
                    class="tol-effect"
                    size="small"
                    value=${t.effect || 'any'}
                    ?disabled=${readOnly}
                    @sl-change=${(e: Event) => {
                      const next = currentTolerations();
                      const v = (e.target as HTMLSelectElement).value;
                      if (v && v !== 'any') next[i].effect = v;
                      else delete next[i].effect;
                      setTolerations(next);
                    }}
                  >
                    <sl-option value="any">any effect</sl-option>
                    <sl-option value="NoSchedule">NoSchedule</sl-option>
                    <sl-option value="PreferNoSchedule">PreferNoSchedule</sl-option>
                    <sl-option value="NoExecute">NoExecute</sl-option>
                  </sl-select>
                  ${!readOnly
                    ? html`<sl-icon-button
                        class="k8s-remove"
                        name="x-lg"
                        label="Remove"
                        @click=${() =>
                          setTolerations(currentTolerations().filter((_, j) => j !== i))}
                      ></sl-icon-button>`
                    : nothing}
                </div>`
            )}
            ${!readOnly
              ? html`<sl-button
                  class="k8s-add"
                  size="small"
                  @click=${() => setTolerations([...currentTolerations(), { operator: 'Equal' }])}
                  >Add</sl-button
                >`
              : nothing}
          </div>
          ${this.renderPlacementIssues(`${p}.tolerations`)}
        </div>
        ${textField(
          'runtime_class_name',
          'Runtime class',
          'e.g. gvisor',
          'RuntimeClass for agent pods. A profile that sets one wins.'
        )}
        ${textField(
          'priority_class_name',
          'Priority class',
          'e.g. agents-default',
          'PriorityClass for agent pods; it must exist on the cluster.'
        )}
        <div class="form-field full-width">
          <label>Service account mappings</label>
          <span class="hint"
            >GCP service account to Kubernetes ServiceAccount (Workload Identity), for GCP identity
            mode Assign.</span
          >
          ${mapEditor(
            'kubernetes_service_account_mappings',
            'name@project.iam.gserviceaccount.com',
            'Kubernetes ServiceAccount'
          )}
          ${this.renderPlacementIssues(`${p}.kubernetes_service_account_mappings`)}
        </div>
        ${textField(
          'kubernetes_block_service_account',
          'Block service account',
          'e.g. agent-block',
          'Kubernetes ServiceAccount a pod runs as in GCP identity mode Block.'
        )}
      </div>
    </details>`;
  }

  /** Whether any Kubernetes placement or identity field holds a value (the section starts open then). */
  private k8sSectionHasValues(rt: V1RuntimeConfig): boolean {
    return (
      Object.keys(rt.node_selector ?? {}).length > 0 ||
      (rt.tolerations ?? []).length > 0 ||
      !!rt.runtime_class_name ||
      !!rt.priority_class_name ||
      Object.keys(rt.kubernetes_service_account_mappings ?? {}).length > 0 ||
      !!rt.kubernetes_block_service_account
    );
  }

  /**
   * Changes a runtime's type. When the switch would clear fields that hold
   * a value (switching to or from Cloud Run clears the other group's
   * fields), the fields are named and the change is confirmed first;
   * Cancel puts the select back.
   */
  private async changeRuntimeType(name: string, select: HTMLSelectElement): Promise<void> {
    const value = select.value;
    const rt = this.runtimes[name];
    if (!rt || (rt.type || '') === value) return;
    const cleared = runtimeTypeSwitchClears(rt, value);
    if (cleared.length > 0) {
      const ok = await showConfirm(
        `Changing runtime "${name}" to ${value} clears these fields:\n${cleared.join(', ')}\n\nThey are removed when you save.`,
        { title: 'Change runtime type?', confirmText: 'Change type' }
      );
      if (!ok) {
        select.value = rt.type || '';
        this.requestUpdate();
        return;
      }
    }
    this.updateRuntimeField(name, 'type', value);
  }

  private updateRuntimeField(name: string, field: keyof V1RuntimeConfig, value: string): void {
    const updated = { ...this.runtimes };
    const rt = { ...updated[name] };
    if (value) {
      (rt as Record<string, unknown>)[field] = value;
    } else {
      delete (rt as Record<string, unknown>)[field];
    }
    // When switching type, clear fields that belong to the other type group
    // so stale values don't persist in the payload.
    if (field === 'type') {
      for (const key of runtimeTypeSwitchKeys(value)) {
        delete (rt as Record<string, unknown>)[key];
        // Drop the rows being edited for a cleared map field, so a switch
        // back starts from the entry's (now empty) map.
        this.k8sRows.delete(`${name}\u0000${key}`);
      }
    }
    updated[name] = rt;
    this.runtimes = updated;
  }

  /**
   * Tri-state select for safe_to_evict: empty (unset, inherit), "false" or
   * "true". Unset and true add nothing to the pod; only false annotates it.
   */
  private renderSafeToEvictSelect(
    value: boolean | undefined,
    readOnly: boolean,
    onChange: (v: boolean | undefined) => void
  ): TemplateResult {
    const current = value === false ? 'false' : value === true ? 'true' : '';
    return html`<sl-select
      class="safe-to-evict"
      placeholder="Not set"
      clearable
      value=${current}
      ?disabled=${readOnly}
      @sl-change=${(e: Event) => {
        const v = (e.target as HTMLSelectElement).value;
        onChange(v === 'false' ? false : v === 'true' ? true : undefined);
      }}
    >
      <sl-option value="false">false</sl-option>
      <sl-option value="true">true</sl-option>
    </sl-select>`;
  }

  /**
   * Whether a runtime entry is a Kubernetes runtime, using the same rule as
   * the settings validation: its type, or its name when no type is set, is
   * kubernetes, k8s or remote.
   */
  private isKubernetesRuntime(name: string): boolean {
    const rt = this.runtimes[name];
    return isKubernetesRuntimeType(rt?.type || name);
  }

  /** Label shown under the safe_to_evict select when it would be ignored. */
  private renderSafeToEvictIgnored(isKubernetes: boolean): TemplateResult | typeof nothing {
    if (isKubernetes) return nothing;
    return html`<span class="hint safe-to-evict-ignored"
      >Ignored: this runtime is not Kubernetes.</span
    >`;
  }

  /**
   * The shared-dir PVC inputs of a runtime or profile entry (ptone/scion#2649).
   * path is the entry's koanf path (runtimes.NAME or profiles.NAME); an empty
   * input removes the key through update.
   */
  private renderSharedDirFields(
    path: string,
    storageClass: string | undefined,
    size: string | undefined,
    readOnly: boolean,
    update: (field: 'shared_dir_storage_class' | 'shared_dir_size', value: string) => void
  ): TemplateResult {
    return html`
      <div class="form-field">
        <label>Shared dir storage class</label>
        <sl-input
          class="shared-dir-storage-class"
          value=${storageClass || ''}
          placeholder="e.g. standard-rwx"
          ?disabled=${readOnly}
          @sl-input=${(e: Event) => {
            update('shared_dir_storage_class', (e.target as HTMLInputElement).value);
          }}
        ></sl-input>
        <span class="hint">Kubernetes only. Empty uses the cluster default.</span>
      </div>
      <div class="form-field">
        <label>Shared dir size</label>
        <sl-input
          class="shared-dir-size"
          value=${size || ''}
          placeholder="e.g. 10Gi"
          ?disabled=${readOnly}
          @sl-input=${(e: Event) => {
            update('shared_dir_size', (e.target as HTMLInputElement).value);
          }}
        ></sl-input>
        <span class="hint">Kubernetes only. A Kubernetes quantity, such as 10Gi or 1Ti.</span>
        ${this.renderQuantityIssues(`${path}.shared_dir_size`)}
      </div>
    `;
  }

  private updateRuntimeSafeToEvict(name: string, value: boolean | undefined): void {
    const updated = { ...this.runtimes };
    const rt = { ...updated[name] };
    if (value === undefined) {
      delete rt.safe_to_evict;
    } else {
      rt.safe_to_evict = value;
    }
    updated[name] = rt;
    this.runtimes = updated;
  }

  private updateProfileSafeToEvict(name: string, value: boolean | undefined): void {
    const updated = { ...this.profiles };
    const profile = { ...updated[name] };
    if (value === undefined) {
      delete profile.safe_to_evict;
    } else {
      profile.safe_to_evict = value;
    }
    updated[name] = profile;
    this.profiles = updated;
  }

  private updateRuntimeBool(
    name: string,
    field: 'gke' | 'list_all_namespaces',
    value: boolean
  ): void {
    const updated = { ...this.runtimes };
    updated[name] = { ...updated[name], [field]: value };
    this.runtimes = updated;
  }

  // The hub reads cloudrun-instances runtimes from cloudrun_instances
  // (project_id, region) and cloudrun runtimes from cloudrun
  // (project_id, location).
  private cloudRunFieldValue(rt: V1RuntimeConfig, field: CloudRunEditorField): string {
    if (rt.type === 'cloudrun-instances') {
      const ci = rt.cloudrun_instances;
      return (field === 'project' ? ci?.project_id : ci?.region) || '';
    }
    const cr = rt.cloudrun;
    return (field === 'project' ? cr?.project_id : cr?.location) || '';
  }

  private updateRuntimeCloudRun(name: string, field: CloudRunEditorField, value: string): void {
    const updated = { ...this.runtimes };
    const rt = { ...updated[name] };
    if (rt.type === 'cloudrun-instances') {
      setCloudRunKey(
        rt,
        'cloudrun_instances',
        field === 'project' ? 'project_id' : 'region',
        value
      );
    } else {
      setCloudRunKey(rt, 'cloudrun', field === 'project' ? 'project_id' : 'location', value);
    }
    updated[name] = rt;
    this.runtimes = updated;
  }

  private addRuntime(): void {
    const name = this.newRuntimeName.trim();
    if (!name || hasOwn(this.runtimes, name)) return;
    this.runtimes = { ...this.runtimes, [name]: { type: 'docker' } };
    this.newRuntimeName = '';
  }

  private removeRuntime(name: string): void {
    const updated = { ...this.runtimes };
    delete updated[name];
    this.runtimes = updated;
  }

  // ── Profiles section ──

  /** @internal */
  renderProfilesSection() {
    const profileNames = Object.keys(this.profiles);
    const profileReadOnly = this.readOnlyReason('profiles');
    const runtimeNames = Object.keys(this.runtimes);
    return html`
      <div class="section">
        ${this.renderSectionHeader('Profiles', 'profiles')} ${this.renderSectionMeta('profiles')}
        ${profileReadOnly ? html`${this.renderReadOnlyBadge(profileReadOnly)}` : nothing}
        ${profileNames.length === 0
          ? html`<p class="hint">No profiles configured.</p>`
          : profileNames.map((name) =>
              this.renderProfileEntry(name, runtimeNames, !!profileReadOnly)
            )}
        ${!profileReadOnly
          ? html`
              <div class="add-entry-row">
                <sl-input
                  size="small"
                  placeholder="Profile name (e.g. default, production)"
                  value=${this.newProfileName}
                  @sl-input=${(e: Event) => {
                    this.newProfileName = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
                <sl-button
                  size="small"
                  variant="default"
                  ?disabled=${!this.newProfileName.trim() ||
                  hasOwn(this.profiles, this.newProfileName.trim())}
                  @click=${() => this.addProfile()}
                >
                  <sl-icon slot="prefix" name="plus-circle"></sl-icon>
                  Add Profile
                </sl-button>
              </div>
              ${hasOwn(this.profiles, this.newProfileName.trim())
                ? html`<small class="hint" style="color:var(--sl-color-danger-600);"
                    >A profile named "${this.newProfileName.trim()}" already exists.</small
                  >`
                : nothing}
            `
          : nothing}
      </div>
    `;
  }

  private renderProfileEntry(name: string, runtimeNames: string[], readOnly: boolean) {
    const profile = this.profiles[name];
    if (!profile) return nothing;
    return html`
      <sl-card class="runtime-card">
        <div slot="header" style="display:flex;align-items:center;justify-content:space-between;">
          <strong>${name}</strong>
          ${!readOnly
            ? html`<sl-button
                size="small"
                variant="danger"
                @click=${() => this.removeProfile(name)}
              >
                <sl-icon slot="prefix" name="trash"></sl-icon>
                Remove
              </sl-button>`
            : nothing}
        </div>
        <div class="form-grid">
          <div class="form-field">
            <label>Runtime</label>
            <span class="hint">Which named runtime this profile uses</span>
            <sl-select
              value=${profile.runtime || ''}
              ?disabled=${readOnly}
              @sl-change=${(e: Event) => {
                this.updateProfileField(name, 'runtime', (e.target as HTMLSelectElement).value);
              }}
            >
              ${runtimeNames.map((rt) => html`<sl-option value=${rt}>${rt}</sl-option>`)}
            </sl-select>
          </div>
          <div class="form-field">
            <label>Image Registry</label>
            <sl-input
              value=${profile.image_registry || ''}
              placeholder="Override image registry"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileField(
                  name,
                  'image_registry',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
            ${this.renderProfileInheritedHint(name, profile.image_registry)}
          </div>
          <div class="form-field">
            <label>Default Template</label>
            <sl-input
              value=${profile.default_template || ''}
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileField(
                  name,
                  'default_template',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
          </div>
          <div class="form-field">
            <label>Default Harness Config</label>
            <sl-input
              value=${profile.default_harness_config || ''}
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileField(
                  name,
                  'default_harness_config',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
          </div>
          <div class="form-field">
            <label>Safe to Evict</label>
            <span class="hint"
              >Kubernetes only. false adds the cluster-autoscaler safe-to-evict: "false" annotation
              to agent pods; true adds nothing. Empty uses the runtime's value.</span
            >
            ${this.renderSafeToEvictSelect(profile.safe_to_evict, readOnly, (v) =>
              this.updateProfileSafeToEvict(name, v)
            )}
            ${this.renderSafeToEvictIgnored(
              !profile.runtime ||
                !(profile.runtime in this.runtimes) ||
                this.isKubernetesRuntime(profile.runtime)
            )}
          </div>
          ${hidesSharedDirFields(this.profileRuntimeType(profile))
            ? nothing
            : this.renderSharedDirFields(
                `profiles.${name}`,
                profile.shared_dir_storage_class,
                profile.shared_dir_size,
                readOnly,
                (field, value) => this.updateProfileField(name, field, value)
              )}
          <div class="form-field">
            <label>CPU Request</label>
            <sl-input
              value=${profile.resources?.requests?.cpu || ''}
              placeholder="e.g. 500m"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileResourceTier(
                  name,
                  'requests',
                  'cpu',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
            ${this.renderQuantityIssues(`profiles.${name}.resources.requests.cpu`)}
          </div>
          <div class="form-field">
            <label>Memory Request</label>
            <sl-input
              value=${profile.resources?.requests?.memory || ''}
              placeholder="e.g. 512Mi"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileResourceTier(
                  name,
                  'requests',
                  'memory',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
            ${this.renderQuantityIssues(`profiles.${name}.resources.requests.memory`)}
          </div>
          <div class="form-field">
            <label>CPU Limit</label>
            <sl-input
              value=${profile.resources?.limits?.cpu || ''}
              placeholder="e.g. 2000m"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileResourceTier(
                  name,
                  'limits',
                  'cpu',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
            ${this.renderQuantityIssues(`profiles.${name}.resources.limits.cpu`)}
          </div>
          <div class="form-field">
            <label>Memory Limit</label>
            <sl-input
              value=${profile.resources?.limits?.memory || ''}
              placeholder="e.g. 4Gi"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileResourceTier(
                  name,
                  'limits',
                  'memory',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
            ${this.renderQuantityIssues(`profiles.${name}.resources.limits.memory`)}
          </div>
          <div class="form-field">
            <label>Disk</label>
            <sl-input
              value=${profile.resources?.disk || ''}
              placeholder="e.g. 20Gi"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateProfileDisk(name, (e.target as HTMLInputElement).value);
              }}
            ></sl-input>
            ${this.renderQuantityIssues(`profiles.${name}.resources.disk`)}
          </div>
        </div>
      </sl-card>
    `;
  }

  private updateProfileField(name: string, field: string, value: string): void {
    const updated = { ...this.profiles };
    const profile = { ...updated[name] };
    if (value) {
      profile[field] = value;
    } else {
      delete profile[field];
    }
    updated[name] = profile;
    this.profiles = updated;
  }

  /** Update a cpu or memory field within a profile's resource requests or limits. */
  private updateProfileResourceTier(
    name: string,
    tier: 'requests' | 'limits',
    field: 'cpu' | 'memory',
    value: string
  ): void {
    const updated = { ...this.profiles };
    const profile = { ...updated[name] };
    const existing: { cpu?: string; memory?: string } = {
      ...(profile.resources?.[tier] || {}),
    };
    if (value) {
      existing[field] = value;
    } else {
      delete existing[field];
    }
    const res: ResourceSpec = { ...(profile.resources || {}) };
    if (Object.keys(existing).length > 0) {
      res[tier] = existing;
    } else {
      delete res[tier];
    }
    this.setProfileResources(updated, profile, name, res);
  }

  /** Update a profile's disk resource field. */
  private updateProfileDisk(name: string, value: string): void {
    const updated = { ...this.profiles };
    const profile = { ...updated[name] };
    const res: ResourceSpec = { ...(profile.resources || {}) };
    if (value) {
      res.disk = value;
    } else {
      delete res.disk;
    }
    this.setProfileResources(updated, profile, name, res);
  }

  /** Assign resources to a profile, deleting the key if the object is empty. */
  private setProfileResources(
    updated: Record<string, V1ProfileConfig>,
    profile: V1ProfileConfig,
    name: string,
    res: ResourceSpec
  ): void {
    if (Object.keys(res).length > 0) {
      profile.resources = res;
    } else {
      delete profile.resources;
    }
    updated[name] = profile;
    this.profiles = updated;
  }

  private addProfile(): void {
    const name = this.newProfileName.trim();
    if (!name || hasOwn(this.profiles, name)) return;
    const runtimeNames = Object.keys(this.runtimes);
    this.profiles = {
      ...this.profiles,
      [name]: { runtime: runtimeNames[0] || '' },
    };
    this.newProfileName = '';
  }

  private removeProfile(name: string): void {
    const updated = { ...this.profiles };
    delete updated[name];
    this.profiles = updated;
  }

  // ── Harness Configs section ──

  /** @internal */
  renderHarnessConfigsSection() {
    const configNames = Object.keys(this.harnessConfigsMap);
    const hcReadOnly = this.readOnlyReason('harness_configs');
    return html`
      <div class="section">
        ${this.renderSectionHeader('Harness Configs', 'harness_configs')}
        ${this.renderSectionMeta('harness_configs')}
        ${hcReadOnly ? html`${this.renderReadOnlyBadge(hcReadOnly)}` : nothing}
        ${configNames.length === 0
          ? html`<p class="hint">No harness configs configured.</p>`
          : configNames.map((name) => this.renderHarnessConfigEntry(name, !!hcReadOnly))}
        ${!hcReadOnly
          ? html`
              <div class="add-entry-row">
                <sl-input
                  size="small"
                  placeholder="Config name (e.g. claude-code, aider)"
                  value=${this.newHarnessConfigName}
                  @sl-input=${(e: Event) => {
                    this.newHarnessConfigName = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>
                <sl-button
                  size="small"
                  variant="default"
                  ?disabled=${!this.newHarnessConfigName.trim() ||
                  hasOwn(this.harnessConfigsMap, this.newHarnessConfigName.trim())}
                  @click=${() => this.addHarnessConfig()}
                >
                  <sl-icon slot="prefix" name="plus-circle"></sl-icon>
                  Add Harness Config
                </sl-button>
              </div>
              ${hasOwn(this.harnessConfigsMap, this.newHarnessConfigName.trim())
                ? html`<small class="hint" style="color:var(--sl-color-danger-600);"
                    >A config named "${this.newHarnessConfigName.trim()}" already exists.</small
                  >`
                : nothing}
            `
          : nothing}
      </div>
    `;
  }

  private renderHarnessConfigEntry(name: string, readOnly: boolean) {
    const rawStr = this.harnessConfigsRaw[name] ?? '';
    const jsonError = this.harnessConfigErrors[name];
    return html`
      <sl-card class="runtime-card">
        <div slot="header" style="display:flex;align-items:center;justify-content:space-between;">
          <strong>${name}</strong>
          ${!readOnly
            ? html`<sl-button
                size="small"
                variant="danger"
                @click=${() => this.removeHarnessConfig(name)}
              >
                <sl-icon slot="prefix" name="trash"></sl-icon>
                Remove
              </sl-button>`
            : nothing}
        </div>
        <div class="form-field full-width">
          <label>Configuration (JSON)</label>
          <sl-textarea
            rows="8"
            resize="auto"
            value=${rawStr}
            ?disabled=${readOnly}
            style="font-family: monospace; font-size: 0.8125rem;${jsonError
              ? ' --sl-input-border-color: var(--sl-color-danger-600);'
              : ''}"
            @sl-input=${(e: Event) => {
              this.updateHarnessConfigJson(name, (e.target as HTMLTextAreaElement).value);
            }}
          ></sl-textarea>
          ${jsonError
            ? html`<small class="hint" style="color:var(--sl-color-danger-600);"
                >Invalid JSON: ${jsonError}</small
              >`
            : nothing}
        </div>
      </sl-card>
    `;
  }

  private updateHarnessConfigJson(name: string, jsonStr: string): void {
    // Always store raw input so the textarea preserves the user's text
    this.harnessConfigsRaw = { ...this.harnessConfigsRaw, [name]: jsonStr };
    try {
      const parsed: unknown = JSON.parse(jsonStr);
      const updated = { ...this.harnessConfigsMap };
      updated[name] = parsed;
      this.harnessConfigsMap = updated;
      // Clear any previous error
      const errors = { ...this.harnessConfigErrors };
      delete errors[name];
      this.harnessConfigErrors = errors;
    } catch (e) {
      // Store the error for display — parsed map keeps last valid value
      this.harnessConfigErrors = {
        ...this.harnessConfigErrors,
        [name]: e instanceof Error ? e.message : 'Invalid JSON',
      };
    }
  }

  private addHarnessConfig(): void {
    const name = this.newHarnessConfigName.trim();
    if (!name || hasOwn(this.harnessConfigsMap, name)) return;
    const defaultValue = { harness: 'claude-code' };
    this.harnessConfigsMap = {
      ...this.harnessConfigsMap,
      [name]: defaultValue,
    };
    this.harnessConfigsRaw = {
      ...this.harnessConfigsRaw,
      [name]: JSON.stringify(defaultValue, null, 2),
    };
    this.newHarnessConfigName = '';
  }

  private removeHarnessConfig(name: string): void {
    const updated = { ...this.harnessConfigsMap };
    delete updated[name];
    this.harnessConfigsMap = updated;
    // Clear raw string and any associated validation error
    const raw = { ...this.harnessConfigsRaw };
    delete raw[name];
    this.harnessConfigsRaw = raw;
    if (hasOwn(this.harnessConfigErrors, name)) {
      const errors = { ...this.harnessConfigErrors };
      delete errors[name];
      this.harnessConfigErrors = errors;
    }
  }

  /** @internal */
  renderBrokerConfigSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Runtime Broker</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderFieldValue(
              'server.broker.enabled',
              this.brokerEnabled ? 'Enabled' : 'Disabled',
              html`<sl-switch
                ?checked=${this.brokerEnabled}
                @sl-change=${(e: Event) => {
                  this.brokerEnabled = (e.target as HTMLInputElement).checked;
                }}
                >Enable Runtime Broker</sl-switch
              >`
            )}
            <span class="hint">Requires restart</span>
          </div>
          <div class="form-field">
            <label>Port</label>
            <span class="hint">Requires restart</span>
            ${this.renderFieldValue(
              'server.broker.port',
              String(this.brokerPort || 9800),
              html`<sl-input
                type="number"
                value=${String(this.brokerPort || 9800)}
                @sl-input=${(e: Event) => {
                  this.brokerPort = parseInt((e.target as HTMLInputElement).value) || 0;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Host</label>
            <span class="hint">Requires restart</span>
            ${this.renderBrokerHostField()}
          </div>
          <div class="form-field full-width">
            <label>Hub Endpoint</label>
            <span class="hint"
              >Hub API endpoint for status reporting (when Hub not co-located)</span
            >
            ${this.renderFieldValue(
              'server.broker.hub_endpoint',
              this.brokerHubEndpoint || '—',
              html`<sl-input
                value=${this.brokerHubEndpoint}
                placeholder="https://hub.example.com"
                @sl-input=${(e: Event) => {
                  this.brokerHubEndpoint = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field full-width">
            <label>Container Hub Endpoint</label>
            <span class="hint"
              >Override Hub URL injected into agent containers (e.g.,
              host.containers.internal)</span
            >
            ${this.renderFieldValue(
              'server.broker.container_hub_endpoint',
              this.brokerContainerHubEndpoint || '—',
              html`<sl-input
                value=${this.brokerContainerHubEndpoint}
                @sl-input=${(e: Event) => {
                  this.brokerContainerHubEndpoint = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Broker Name</label>
            ${this.renderFieldValue(
              'server.broker.broker_name',
              this.brokerName || '—',
              html`<sl-input
                value=${this.brokerName}
                @sl-input=${(e: Event) => {
                  this.brokerName = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Broker Nickname</label>
            ${this.renderFieldValue(
              'server.broker.broker_nickname',
              this.brokerNickname || '—',
              html`<sl-input
                value=${this.brokerNickname}
                @sl-input=${(e: Event) => {
                  this.brokerNickname = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field full-width">
            ${this.renderFieldValue(
              'server.broker.auto_provide',
              this.brokerAutoProvide ? 'Enabled' : 'Disabled',
              html`<sl-switch
                ?checked=${this.brokerAutoProvide}
                @sl-change=${(e: Event) => {
                  this.brokerAutoProvide = (e.target as HTMLInputElement).checked;
                }}
                >Auto-provide to hub projects</sl-switch
              >`
            )}
          </div>
        </div>
      </div>
    `;
  }

  private brokerInstancesForPayload(
    ok: (key: string) => boolean
  ): V1RuntimeBrokerInstanceConfig[] | null | undefined {
    if (!ok('server.broker.instances') || !this.brokerInstancesTouched) {
      return undefined;
    }
    if (this.brokerInstances.length === 0) {
      return this.loadedBrokerInstances.length > 0 ? null : undefined;
    }
    if (JSON.stringify(this.brokerInstances) === JSON.stringify(this.loadedBrokerInstances)) {
      return undefined;
    }
    return this.brokerInstances;
  }

  private brokerInstanceMapRows(rowId: number, rt: V1RuntimeTargetConfig): Array<[string, string]> {
    let rows = this.brokerInstanceNodeSelectorRows.get(rowId);
    if (!rows) {
      rows = Object.entries(rt.node_selector ?? {});
      this.brokerInstanceNodeSelectorRows.set(rowId, rows);
    }
    return rows;
  }

  private setBrokerInstanceMapRows(
    idx: number,
    rowId: number,
    rows: Array<[string, string]>
  ): void {
    this.brokerInstanceNodeSelectorRows.set(rowId, rows);
    const map: Record<string, string> = {};
    for (const [k, v] of rows) if (k !== '') map[k] = v;
    this.updateBrokerInstanceTargetValue(
      idx,
      'node_selector',
      Object.keys(map).length > 0 ? map : undefined
    );
  }

  private isLoadedBrokerInstanceRow(idx: number): boolean {
    const rowId = this.brokerInstanceRowIds[idx];
    return rowId !== undefined && this.loadedBrokerInstanceRowIds.has(rowId);
  }

  private updateBrokerInstanceTopField(idx: number, field: 'key' | 'name', value: string): void {
    if (field === 'key' && this.isLoadedBrokerInstanceRow(idx)) {
      return;
    }
    const next = this.brokerInstances.map((inst, i) =>
      i === idx ? { ...inst, [field]: value } : inst
    );
    this.brokerInstances = next;
    this.brokerInstancesTouched = true;
  }

  private updateBrokerInstanceTargetValue(idx: number, field: string, value: unknown): void {
    if (field === 'namespace' && this.isLoadedBrokerInstanceRow(idx)) {
      return;
    }
    const next = this.brokerInstances.map((inst, i) => {
      if (i !== idx) return inst;
      const rt: V1RuntimeTargetConfig = { ...(inst.runtime_target ?? { type: 'docker' }) };
      if (value === undefined || value === '') {
        delete rt[field];
      } else {
        rt[field] = value;
      }
      return { ...inst, runtime_target: rt };
    });
    this.brokerInstances = next;
    this.brokerInstancesTouched = true;
  }

  private async changeBrokerInstanceType(
    idx: number,
    rowId: number,
    select: HTMLSelectElement
  ): Promise<void> {
    const nextType = select.value;
    const inst = this.brokerInstances[idx];
    if (!inst) return;
    const prevType = inst.runtime_target?.type || '';
    if (this.loadedBrokerInstanceRowIds.has(rowId)) {
      select.value = prevType;
      return;
    }
    if (prevType === nextType) return;

    const rt = inst.runtime_target ?? {};
    const keysToDrop: string[] = [];
    if (nextType === 'docker') {
      keysToDrop.push(
        ...INSTANCE_KUBERNETES_ONLY_TARGET_KEYS,
        ...INSTANCE_CLOUDRUN_ONLY_TARGET_KEYS
      );
    } else if (isKubernetesRuntimeType(nextType)) {
      keysToDrop.push(...INSTANCE_CLOUDRUN_ONLY_TARGET_KEYS);
    } else if (nextType === 'cloudrun') {
      keysToDrop.push(...INSTANCE_KUBERNETES_ONLY_TARGET_KEYS);
    }

    const cleared = keysToDrop.filter((k) => {
      const v = rt[k];
      if (v === undefined || v === null || v === '') return false;
      if (v === false && k !== 'safe_to_evict') return false;
      if (typeof v === 'object' && Object.keys(v).length === 0) return false;
      return true;
    });

    if (cleared.length > 0) {
      const label = inst.key || inst.name || `#${idx + 1}`;
      const confirmed = await showConfirm(
        `Changing instance "${label}" to ${nextType} clears these runtime_target fields:\n${cleared.join(', ')}\n\nThey are removed when you save.`,
        { title: 'Change runtime target type?', confirmText: 'Change type' }
      );
      if (!confirmed) {
        select.value = prevType;
        return;
      }
    }

    const updatedRt: V1RuntimeTargetConfig = { ...(inst.runtime_target ?? {}), type: nextType };
    for (const k of keysToDrop) {
      delete updatedRt[k];
    }
    if (nextType !== 'kubernetes') {
      this.brokerInstanceNodeSelectorRows.delete(rowId);
    }

    const next = this.brokerInstances.map((item, i) =>
      i === idx ? { ...item, runtime_target: updatedRt } : item
    );
    this.brokerInstances = next;
    this.brokerInstancesTouched = true;
  }

  private addBrokerInstance(): void {
    const newInst: V1RuntimeBrokerInstanceConfig = {
      key: '',
      name: '',
      runtime_target: { type: 'docker' },
    };
    this.brokerInstances = [...this.brokerInstances, newInst];
    this.brokerInstanceRowIds = [...this.brokerInstanceRowIds, this.nextBrokerInstanceRowId++];
    this.brokerInstancesTouched = true;
  }

  private removeBrokerInstance(idx: number): void {
    const rowId = this.brokerInstanceRowIds[idx];
    if (rowId !== undefined) {
      this.brokerInstanceNodeSelectorRows.delete(rowId);
      this.loadedBrokerInstanceRowIds.delete(rowId);
    }
    this.brokerInstances = this.brokerInstances.filter((_, i) => i !== idx);
    this.brokerInstanceRowIds = this.brokerInstanceRowIds.filter((_, i) => i !== idx);
    this.brokerInstancesTouched = true;
  }

  private get brokerInstanceIssues(): { errors: PlacementIssue[]; warnings: PlacementIssue[] } {
    const errors: PlacementIssue[] = [];
    const warnings: PlacementIssue[] = [];
    if (this.readOnlyReason('server.broker.instances') !== null || !this.brokerInstancesTouched) {
      return { errors, warnings };
    }
    const seenKeys = new Set<string>();
    this.brokerInstances.forEach((inst, i) => {
      const p = `server.broker.instances[${i}]`;
      const key = inst.key ?? '';
      if (!key || !RUNTIME_BROKER_INSTANCE_KEY_RE.test(key)) {
        errors.push({
          path: `${p}.key`,
          message:
            'instance key is required (lowercase letters, digits, hyphens; must start and end with alphanumeric, max 63 chars)',
        });
      } else if (seenKeys.has(key)) {
        errors.push({
          path: `${p}.key`,
          message: `duplicate instance key "${key}"`,
        });
      } else {
        seenKeys.add(key);
      }

      if (!inst.name || !inst.name.trim()) {
        errors.push({
          path: `${p}.name`,
          message: 'name is required',
        });
      }

      const rt = inst.runtime_target;
      const rtType = rt?.type ?? '';
      if (!rtType) {
        errors.push({
          path: `${p}.runtime_target.type`,
          message: 'runtime_target.type is required',
        });
        return;
      }

      if (isKubernetesRuntimeType(rtType) && rt) {
        const loadedRt = this.loadedBrokerInstances.find((x) => x.key === key)?.runtime_target;
        const rtPrefix = `${p}.runtime_target`;
        for (const issue of validateK8sRuntimeFieldsAt(rtPrefix, rt)) {
          const field = issue.path.slice(`${rtPrefix}.`.length) as keyof K8sRuntimeFields;
          const same =
            loadedRt !== undefined && JSON.stringify(loadedRt[field]) === JSON.stringify(rt[field]);
          (same ? warnings : errors).push(issue);
        }

        const rowId = this.brokerInstanceRowIds[i];
        const rows =
          rowId !== undefined ? this.brokerInstanceNodeSelectorRows.get(rowId) : undefined;
        if (rows) {
          const keys = rows.map(([k]) => k);
          if (keys.some((k, rIdx) => k === '' && rows[rIdx][1] !== '')) {
            errors.push({
              path: `${rtPrefix}.node_selector`,
              message: 'a row has a value but no key',
            });
          }
          if (new Set(keys.filter((k) => k !== '')).size !== keys.filter((k) => k !== '').length) {
            errors.push({
              path: `${rtPrefix}.node_selector`,
              message: 'the same key appears twice',
            });
          }
        }
      }
    });
    return { errors, warnings };
  }

  private get hasBrokerInstanceErrors(): boolean {
    return this.brokerInstanceIssues.errors.length > 0;
  }

  private renderBrokerInstanceIssues(path: string): typeof nothing | TemplateResult {
    const { errors, warnings } = this.brokerInstanceIssues;
    const e = errors.filter((i) => i.path === path);
    const w = warnings.filter((i) => i.path === path);
    if (e.length === 0 && w.length === 0) return nothing;
    return html`${e.map(
      (i) => html`<span class="field-error" data-broker-instance-error=${path}>${i.message}</span>`
    )}${w.map(
      (i) =>
        html`<span class="hint field-warning" data-broker-instance-warning=${path}
          >${i.message} (stored value; the hub saves it with a warning)</span
        >`
    )}`;
  }

  private instanceK8sPlacementHasValues(rt: V1RuntimeTargetConfig): boolean {
    return (
      Object.keys(rt.node_selector ?? {}).length > 0 ||
      (rt.tolerations ?? []).length > 0 ||
      !!rt.runtime_class_name
    );
  }

  private formatIneligibleRoleReason(role: IneligibleDefaultRole): string {
    if (role.blocking_permissions && role.blocking_permissions.length > 0) {
      return `unsupported permissions: ${role.blocking_permissions.join(', ')}`;
    }
    return role.reason || 'not eligible';
  }

  private renderDefaultUserRoleControl() {
    const customDefaultRoleEnabled = isFeatureEnabled(CUSTOM_DEFAULT_USER_ROLE_FLAG);
    const eligibleRoles = customDefaultRoleEnabled ? this.eligibleDefaultRoles : [];
    const ineligibleRoles = customDefaultRoleEnabled ? this.ineligibleDefaultRoles : [];
    const isBuiltinRole =
      !this.authDefaultUserRole ||
      this.authDefaultUserRole === 'member' ||
      this.authDefaultUserRole === 'viewer';
    const hasUnavailableConfiguredRole =
      !isBuiltinRole &&
      !eligibleRoles.some((r) => r.name === this.authDefaultUserRole) &&
      !ineligibleRoles.some((r) => r.name === this.authDefaultUserRole);

    return html`
      ${this.renderFieldValue(
        'server.auth.default_user_role',
        this.authDefaultUserRole,
        html`${this.renderEnvBadge('server.auth.default_user_role')}<sl-select
            class="default-user-role-select"
            value=${this.authDefaultUserRole}
            @sl-change=${(e: Event) => {
              this.authDefaultUserRole = (e.target as HTMLSelectElement).value;
            }}
          >
            <sl-option value="member">Member</sl-option>
            <sl-option value="viewer">Viewer</sl-option>
            ${eligibleRoles.length > 0 || ineligibleRoles.length > 0 || hasUnavailableConfiguredRole
              ? html`<sl-divider></sl-divider>`
              : nothing}
            ${eligibleRoles.map(
              (role) => html`
                <sl-option value=${role.name}>
                  ${role.name}${role.description ? ` — ${role.description}` : ''}
                </sl-option>
              `
            )}
            ${ineligibleRoles.map((role) => {
              const optionValue =
                role.name === 'member' || role.name === 'viewer'
                  ? `ineligible:${role.id}`
                  : role.name;
              return html`
                <sl-option value=${optionValue} disabled>
                  ${role.name} (ineligible: ${this.formatIneligibleRoleReason(role)})
                </sl-option>
              `;
            })}
            ${hasUnavailableConfiguredRole
              ? html`
                  <sl-option value=${this.authDefaultUserRole} disabled>
                    ${this.authDefaultUserRole} (unavailable)
                  </sl-option>
                `
              : nothing}
          </sl-select>`
      )}
      ${ineligibleRoles.length > 0
        ? html`
            <div class="hint default-user-role-ineligible" style="margin-top: 0.5rem">
              <p>
                <strong>Ineligible custom system roles</strong> (cannot be selected as default user
                role; edit on <a href="/admin/roles">Admin &gt; Roles</a>):
              </p>
              <ul>
                ${ineligibleRoles.map(
                  (role) => html`
                    <li>
                      <code>${role.name}</code>:
                      ${role.blocking_permissions && role.blocking_permissions.length > 0
                        ? html`unsupported permissions:
                          ${role.blocking_permissions.map(
                            (perm, idx) => html`${idx > 0 ? ', ' : ''}<code>${perm}</code>`
                          )}`
                        : role.reason || 'not eligible'}
                    </li>
                  `
                )}
              </ul>
            </div>
          `
        : nothing}
      ${this.defaultUserRoleWarning
        ? html`<sl-alert
            class="default-user-role-warning"
            variant="warning"
            open
            style="margin-top: 0.75rem"
          >
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            <strong>Fallback active:</strong> ${this.defaultUserRoleWarning.message}
          </sl-alert>`
        : nothing}
    `;
  }

  /** @internal */
  renderBrokerInstancesSection() {
    const readOnlyReason = this.readOnlyReason('server.broker.instances');
    const readOnly = readOnlyReason !== null;
    return html`
      <div class="section" data-broker-instances-section>
        <h3 class="section-title">Runtime Broker Instances</h3>
        <p class="hint" style="margin-top:-0.5rem;margin-bottom:0.75rem;">
          Runtime Broker instances configured under <code>server.broker.instances</code>. Each
          instance registers one Runtime Broker for a single runtime target. Requires restart.
        </p>
        ${readOnlyReason ? html`${this.renderReadOnlyBadge(readOnlyReason)}` : nothing}
        ${this.renderEnvBadgeUnder('server.broker.instances')}
        ${this.renderFieldErrors('server.broker.instances')}
        ${this.brokerInstances.length === 0
          ? html`<p class="hint">No Runtime Broker instances configured.</p>`
          : this.brokerInstances.map((inst, idx) =>
              this.renderBrokerInstanceCard(inst, idx, readOnly)
            )}
        ${!readOnly
          ? html`
              <div class="add-entry-row">
                <sl-button
                  size="small"
                  variant="default"
                  data-add-broker-instance
                  @click=${() => this.addBrokerInstance()}
                >
                  <sl-icon slot="prefix" name="plus-circle"></sl-icon>
                  Add Instance
                </sl-button>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderBrokerInstanceCard(
    inst: V1RuntimeBrokerInstanceConfig,
    idx: number,
    readOnly: boolean
  ) {
    const rowId = this.brokerInstanceRowIds[idx] ?? idx;
    const isSavedInstance = this.loadedBrokerInstanceRowIds.has(rowId);
    const identityLocked = readOnly || isSavedInstance;
    const loadedRt = isSavedInstance
      ? this.loadedBrokerInstances.find((x) => x.key === inst.key)?.runtime_target
      : undefined;
    const rt = inst.runtime_target ?? { type: 'docker' };
    const rtType = rt.type || 'docker';
    const isK8s = isKubernetesRuntimeType(rtType);
    const p = `server.broker.instances[${idx}]`;
    const title = inst.name || inst.key || `Instance #${idx + 1}`;
    return html`
      <sl-card class="runtime-card" data-broker-instance-card=${inst.key || String(idx)}>
        <div slot="header" style="display:flex;align-items:center;justify-content:space-between;">
          <div style="display:flex;align-items:center;gap:0.5rem;">
            <strong>${title}</strong>
            ${inst.key && inst.name ? html`<code>${inst.key}</code>` : nothing}
          </div>
          ${!readOnly
            ? html`<sl-button
                size="small"
                variant="danger"
                data-remove-broker-instance
                @click=${() => this.removeBrokerInstance(idx)}
              >
                <sl-icon slot="prefix" name="trash"></sl-icon>
                Remove
              </sl-button>`
            : nothing}
        </div>
        <div class="form-grid">
          <div class="form-field">
            <label>Instance Key</label>
            <sl-input
              data-instance-field="key"
              value=${inst.key || ''}
              placeholder="e.g. local-docker, cluster-a-agents"
              ?disabled=${identityLocked}
              @sl-input=${(e: Event) => {
                this.updateBrokerInstanceTopField(idx, 'key', (e.target as HTMLInputElement).value);
              }}
            ></sl-input>
            <span class="hint">
              ${isSavedInstance
                ? 'Fixed once saved (remove and add a new instance to replace).'
                : 'Immutable local instance key (lowercase letters, digits, hyphens).'}
            </span>
            ${this.renderBrokerInstanceIssues(`${p}.key`)} ${this.renderFieldErrors(`${p}.key`)}
          </div>
          <div class="form-field">
            <label>Broker Name</label>
            <sl-input
              data-instance-field="name"
              value=${inst.name || ''}
              placeholder="e.g. Workstation Docker"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateBrokerInstanceTopField(
                  idx,
                  'name',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
            <span class="hint">Runtime Broker name registered with the Hub.</span>
            ${this.renderBrokerInstanceIssues(`${p}.name`)} ${this.renderFieldErrors(`${p}.name`)}
          </div>
          <div class="form-field">
            <label>Runtime Target Type</label>
            <sl-select
              data-instance-field="type"
              value=${rtType}
              ?disabled=${identityLocked}
              @sl-change=${(e: Event) => {
                void this.changeBrokerInstanceType(idx, rowId, e.target as HTMLSelectElement);
              }}
            >
              <sl-option value="docker">docker</sl-option>
              <sl-option value="kubernetes">kubernetes</sl-option>
              ${rtType !== 'docker' && rtType !== 'kubernetes'
                ? html`<sl-option value=${rtType}>${rtType}</sl-option>`
                : nothing}
            </sl-select>
            <span class="hint">
              ${isSavedInstance
                ? 'Fixed once saved (changing target type requires a new instance key).'
                : 'Runtime target substrate for this instance.'}
            </span>
            ${this.renderBrokerInstanceIssues(`${p}.runtime_target.type`)}
            ${this.renderFieldErrors(`${p}.runtime_target.type`)}
          </div>
          <div class="form-field">
            <label>Display Name</label>
            <sl-input
              data-instance-field="display_name"
              value=${rt.display_name || ''}
              placeholder="e.g. Cluster A"
              ?disabled=${readOnly}
              @sl-input=${(e: Event) => {
                this.updateBrokerInstanceTargetValue(
                  idx,
                  'display_name',
                  (e.target as HTMLInputElement).value
                );
              }}
            ></sl-input>
            <span class="hint">Optional target label shown in picker and broker views.</span>
          </div>
          ${isK8s
            ? html`
                <div class="form-field">
                  <label>Context</label>
                  <sl-input
                    data-instance-field="context"
                    value=${rt.context || ''}
                    placeholder="e.g. gke_project_region_cluster"
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      this.updateBrokerInstanceTargetValue(
                        idx,
                        'context',
                        (e.target as HTMLInputElement).value
                      );
                    }}
                  ></sl-input>
                  <span class="hint">
                    ${isSavedInstance
                      ? 'Kubernetes context from kubeconfig (must resolve to the same cluster UID; add a new instance key to target another cluster).'
                      : 'Kubernetes context from kubeconfig (leave empty for current/in-cluster).'}
                  </span>
                  ${isSavedInstance && (rt.context || '') !== (loadedRt?.context || '')
                    ? html`<span
                        class="hint field-warning"
                        data-broker-instance-identity-warning="context"
                        >Pointing context at a different cluster changes target identity and causes
                        startup refusal; add a new instance key unless this context resolves to the
                        same cluster UID.</span
                      >`
                    : nothing}
                </div>
                <div class="form-field">
                  <label>Namespace</label>
                  <sl-input
                    data-instance-field="namespace"
                    value=${rt.namespace || ''}
                    placeholder="e.g. agents"
                    ?disabled=${identityLocked}
                    @sl-input=${(e: Event) => {
                      this.updateBrokerInstanceTargetValue(
                        idx,
                        'namespace',
                        (e.target as HTMLInputElement).value
                      );
                    }}
                  ></sl-input>
                  <span class="hint">
                    ${isSavedInstance
                      ? 'Fixed once saved (namespace is part of target identity; add a new instance key to target another namespace).'
                      : 'Kubernetes namespace for agent pods.'}
                  </span>
                </div>
              `
            : nothing}
        </div>
        ${isK8s ? this.renderBrokerInstanceK8sPlacement(idx, rowId, rt, readOnly) : nothing}
      </sl-card>
    `;
  }

  private renderBrokerInstanceK8sPlacement(
    idx: number,
    rowId: number,
    rt: V1RuntimeTargetConfig,
    readOnly: boolean
  ): TemplateResult {
    const p = `server.broker.instances[${idx}].runtime_target`;
    const tolerations = rt.tolerations ?? [];
    const currentTolerations = (): Toleration[] =>
      (this.brokerInstances[idx]?.runtime_target?.tolerations ?? []).map((x) => ({ ...x }));
    const setTolerations = (next: Toleration[]) =>
      this.updateBrokerInstanceTargetValue(idx, 'tolerations', next.length > 0 ? next : undefined);
    const rows = this.brokerInstanceMapRows(rowId, rt);

    return html`<details class="k8s-placement" ?open=${this.instanceK8sPlacementHasValues(rt)}>
      <summary>Kubernetes placement</summary>
      <p class="hint" style="margin:0 0 0.75rem 0;">
        Kubernetes only. Applies to every agent started on this Runtime Broker instance on its next
        start.
      </p>
      <div class="form-grid">
        <div class="form-field full-width">
          <label>Node selector</label>
          <span class="hint">Node labels agent pods must match (label key to value).</span>
          <div class="k8s-rows" data-k8s-field="node_selector">
            ${rows.map(
              ([k, v], i) =>
                html`<div class="k8s-row">
                  <sl-input
                    class="k8s-key"
                    size="small"
                    value=${k}
                    placeholder="e.g. scion.dev/pool"
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      const next = this.brokerInstanceMapRows(rowId, rt).map(
                        (r) => [...r] as [string, string]
                      );
                      next[i][0] = (e.target as HTMLInputElement).value;
                      this.setBrokerInstanceMapRows(idx, rowId, next);
                    }}
                  ></sl-input>
                  <sl-input
                    class="k8s-value"
                    size="small"
                    value=${v}
                    placeholder="e.g. agents"
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      const next = this.brokerInstanceMapRows(rowId, rt).map(
                        (r) => [...r] as [string, string]
                      );
                      next[i][1] = (e.target as HTMLInputElement).value;
                      this.setBrokerInstanceMapRows(idx, rowId, next);
                    }}
                  ></sl-input>
                  ${!readOnly
                    ? html`<sl-icon-button
                        class="k8s-remove"
                        name="x-lg"
                        label="Remove"
                        @click=${() =>
                          this.setBrokerInstanceMapRows(
                            idx,
                            rowId,
                            this.brokerInstanceMapRows(rowId, rt).filter((_, j) => j !== i)
                          )}
                      ></sl-icon-button>`
                    : nothing}
                </div>`
            )}
            ${!readOnly
              ? html`<sl-button
                  class="k8s-add"
                  size="small"
                  @click=${() =>
                    this.setBrokerInstanceMapRows(idx, rowId, [
                      ...this.brokerInstanceMapRows(rowId, rt),
                      ['', ''],
                    ])}
                  >Add</sl-button
                >`
              : nothing}
          </div>
          ${this.renderBrokerInstanceIssues(`${p}.node_selector`)}
          ${this.renderFieldErrors(`${p}.node_selector`)}
        </div>
        <div class="form-field full-width">
          <label>Tolerations</label>
          <span class="hint">Taints agent pods tolerate. Exists matches any value.</span>
          <div class="k8s-rows" data-k8s-field="tolerations">
            ${tolerations.map(
              (t, i) =>
                html`<div class="k8s-row">
                  <sl-input
                    class="tol-key"
                    size="small"
                    value=${t.key ?? ''}
                    placeholder="key"
                    ?disabled=${readOnly}
                    @sl-input=${(e: Event) => {
                      const next = currentTolerations();
                      const v = (e.target as HTMLInputElement).value;
                      if (v) next[i].key = v;
                      else delete next[i].key;
                      setTolerations(next);
                    }}
                  ></sl-input>
                  <sl-select
                    class="tol-operator"
                    size="small"
                    value=${t.operator || 'Equal'}
                    ?disabled=${readOnly}
                    @sl-change=${(e: Event) => {
                      const next = currentTolerations();
                      next[i].operator = (e.target as HTMLSelectElement).value;
                      if (next[i].operator === 'Exists') delete next[i].value;
                      setTolerations(next);
                    }}
                  >
                    <sl-option value="Equal">Equal</sl-option>
                    <sl-option value="Exists">Exists</sl-option>
                  </sl-select>
                  <sl-input
                    class="tol-value"
                    size="small"
                    value=${t.value ?? ''}
                    placeholder="value"
                    ?disabled=${readOnly || t.operator === 'Exists'}
                    @sl-input=${(e: Event) => {
                      const next = currentTolerations();
                      const v = (e.target as HTMLInputElement).value;
                      if (v) next[i].value = v;
                      else delete next[i].value;
                      setTolerations(next);
                    }}
                  ></sl-input>
                  <sl-select
                    class="tol-effect"
                    size="small"
                    value=${t.effect || 'any'}
                    ?disabled=${readOnly}
                    @sl-change=${(e: Event) => {
                      const next = currentTolerations();
                      const v = (e.target as HTMLSelectElement).value;
                      if (v && v !== 'any') next[i].effect = v;
                      else delete next[i].effect;
                      setTolerations(next);
                    }}
                  >
                    <sl-option value="any">any effect</sl-option>
                    <sl-option value="NoSchedule">NoSchedule</sl-option>
                    <sl-option value="PreferNoSchedule">PreferNoSchedule</sl-option>
                    <sl-option value="NoExecute">NoExecute</sl-option>
                  </sl-select>
                  ${!readOnly
                    ? html`<sl-icon-button
                        class="k8s-remove"
                        name="x-lg"
                        label="Remove"
                        @click=${() =>
                          setTolerations(currentTolerations().filter((_, j) => j !== i))}
                      ></sl-icon-button>`
                    : nothing}
                </div>`
            )}
            ${!readOnly
              ? html`<sl-button
                  class="k8s-add"
                  size="small"
                  @click=${() => setTolerations([...currentTolerations(), { operator: 'Equal' }])}
                  >Add</sl-button
                >`
              : nothing}
          </div>
          ${this.renderBrokerInstanceIssues(`${p}.tolerations`)}
          ${this.renderFieldErrors(`${p}.tolerations`)}
        </div>
        <div class="form-field">
          <label>Runtime class</label>
          <sl-input
            class="k8s-runtime_class_name"
            value=${rt.runtime_class_name ?? ''}
            placeholder="e.g. gvisor"
            ?disabled=${readOnly}
            @sl-input=${(e: Event) =>
              this.updateBrokerInstanceTargetValue(
                idx,
                'runtime_class_name',
                (e.target as HTMLInputElement).value
              )}
          ></sl-input>
          <span class="hint">Set sandbox RuntimeClasses such as gVisor here, not on agents.</span>
          ${this.renderBrokerInstanceIssues(`${p}.runtime_class_name`)}
          ${this.renderFieldErrors(`${p}.runtime_class_name`)}
        </div>
      </div>
    </details>`;
  }

  /** @internal */
  renderDatabaseSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Database</h3>
        <div class="form-grid">
          <div class="form-field">
            <label>Driver</label>
            <span class="hint">Requires restart</span>
            ${this.renderFieldValue(
              'server.database.driver',
              this.dbDriver || 'sqlite',
              html`<sl-select
                value=${this.dbDriver || 'sqlite'}
                @sl-change=${(e: Event) => {
                  this.dbDriver = (e.target as HTMLSelectElement).value;
                }}
              >
                <sl-option value="sqlite">SQLite</sl-option>
                <sl-option value="postgres">PostgreSQL</sl-option>
              </sl-select>`
            )}
          </div>
          <div class="form-field">
            <label>URL</label>
            <span class="hint"
              >Requires restart. ${this.dbUrl === '********' ? 'Value is masked.' : ''}</span
            >
            ${this.renderFieldValue(
              'server.database.url',
              this.dbUrl === '********' ? '********' : this.dbUrl || '—',
              html`<sl-input
                value=${this.dbUrl}
                placeholder="Path or connection string"
                @sl-input=${(e: Event) => {
                  this.dbUrl = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderStorageSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Storage</h3>
        <div class="form-grid">
          <div class="form-field">
            <label>Provider</label>
            ${this.renderFieldValue(
              'server.storage.provider',
              this.storageProvider || 'local',
              html`<sl-select
                value=${this.storageProvider || 'local'}
                @sl-change=${(e: Event) => {
                  this.storageProvider = (e.target as HTMLSelectElement).value;
                }}
              >
                <sl-option value="local">Local</sl-option>
                <sl-option value="gcs">Google Cloud Storage</sl-option>
                <sl-option value="s3">S3-Compatible</sl-option>
              </sl-select>`
            )}
          </div>
          <div class="form-field">
            <label>Bucket</label>
            ${this.renderFieldValue(
              'server.storage.bucket',
              this.storageBucket || '—',
              html`<sl-input
                value=${this.storageBucket}
                @sl-input=${(e: Event) => {
                  this.storageBucket = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          ${this.storageProvider === 's3'
            ? html`
                <div class="form-field">
                  <label>Region</label>
                  ${this.renderFieldValue(
                    'server.storage.region',
                    this.storageRegion || '—',
                    html`<sl-input
                      class="storage-region"
                      value=${this.storageRegion}
                      placeholder="us-east-1"
                      @sl-input=${(e: Event) => {
                        this.storageRegion = (e.target as HTMLInputElement).value;
                      }}
                    ></sl-input>`
                  )}
                </div>
                <div class="form-field">
                  <label>Endpoint</label>
                  ${this.renderFieldValue(
                    'server.storage.endpoint',
                    this.storageEndpoint || '—',
                    html`<sl-input
                      class="storage-endpoint"
                      value=${this.storageEndpoint}
                      placeholder="https://minio.internal:9000"
                      @sl-input=${(e: Event) => {
                        this.storageEndpoint = (e.target as HTMLInputElement).value;
                      }}
                    ></sl-input>`
                  )}
                </div>
                <div class="form-field full-width">
                  ${this.renderFieldValue(
                    'server.storage.force_path_style',
                    this.storageForcePathStyle ? 'Enabled' : 'Disabled',
                    html`<sl-switch
                      class="storage-force-path-style"
                      ?checked=${this.storageForcePathStyle}
                      @sl-change=${(e: Event) => {
                        this.storageForcePathStyle = (e.target as HTMLInputElement).checked;
                      }}
                      >Force Path Style</sl-switch
                    >`
                  )}
                </div>
              `
            : ''}
          <div class="form-field full-width">
            <label>Local Path</label>
            ${this.renderFieldValue(
              'server.storage.local_path',
              this.storageLocalPath || '—',
              html`<sl-input
                value=${this.storageLocalPath}
                @sl-input=${(e: Event) => {
                  this.storageLocalPath = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderSecretsBackendSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Secrets Backend</h3>
        <div class="form-grid">
          <div class="form-field">
            <label>Backend</label>
            <span class="hint">Requires restart</span>
            ${this.renderFieldValue(
              'server.secrets.backend',
              this.secretsBackend || 'local',
              html`<sl-select
                value=${this.secretsBackend || 'local'}
                @sl-change=${(e: Event) => {
                  this.secretsBackend = (e.target as HTMLSelectElement).value;
                }}
              >
                <sl-option value="local">Local</sl-option>
                <sl-option value="gcpsm">GCP Secret Manager</sl-option>
              </sl-select>`
            )}
          </div>
          <div class="form-field">
            <label>GCP Project ID</label>
            ${this.renderFieldValue(
              'server.secrets.gcp_project_id',
              this.secretsGCPProjectId || '—',
              html`<sl-input
                value=${this.secretsGCPProjectId}
                @sl-input=${(e: Event) => {
                  this.secretsGCPProjectId = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          ${this.secretsBackend === 'gcpsm'
            ? html`<div class="form-field full-width">
                <label>GCP Replication Locations</label>
                <span class="hint"
                  >Comma-separated GCP regions for Secret Manager replication. Leave empty for
                  automatic (global) replication. Required when org policy
                  constraints/gcp.resourceLocations restricts global resources.</span
                >
                ${this.renderFieldValue(
                  'server.secrets.gcp_replication_locations',
                  this.secretsGCPReplicationLocations,
                  html`${this.renderEnvBadge('server.secrets.gcp_replication_locations')}<sl-input
                      value=${this.secretsGCPReplicationLocations}
                      placeholder="e.g. northamerica-northeast1, us-east1"
                      @sl-input=${(e: Event) => {
                        this.secretsGCPReplicationLocations = (e.target as HTMLInputElement).value;
                      }}
                    ></sl-input>`
                )}
              </div>`
            : ''}
        </div>
      </div>
    `;
  }

  /** @internal */
  renderAuthAccessSection() {
    return html`
      <div class="section">
        ${this.renderSectionHeader('User Access Mode', 'access')}
        ${this.renderSectionMeta('access')}
        <div class="form-grid">
          <div class="form-field full-width">
            <label>Access Mode</label>
            <span class="hint"
              >Controls who can log in to this hub. Takes effect immediately (hot-reloaded).</span
            >
            ${this.renderFieldValue(
              'server.auth.user_access_mode',
              this.authUserAccessMode,
              html`${this.renderEnvBadge('server.auth.user_access_mode')}<sl-select
                  value=${this.authUserAccessMode}
                  @sl-change=${(e: Event) => {
                    this.authUserAccessMode = (e.target as HTMLSelectElement).value;
                  }}
                >
                  <sl-option value="open">Open (all authenticated users)</sl-option>
                  <sl-option value="domain_restricted"
                    >Domain Restricted (authorized domains only)</sl-option
                  >
                  <sl-option value="invite_only"
                    >Invite Only (allow list + authorized domains)</sl-option
                  >
                </sl-select>`
            )}
            ${this.authUserAccessMode === 'invite_only'
              ? html`<sl-alert variant="warning" open style="margin-top: 0.75rem">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  Only emails on the <strong>Allow List</strong> (and admin emails) will be able to
                  log in. Manage the allow list from the <a href="/admin/users">Users page</a>.
                  ${this.authAuthorizedDomains
                    ? html`<br /><br />Authorized domains are also enforced — users must match both
                        the allow list <em>and</em> an authorized domain.`
                    : ''}
                </sl-alert>`
              : ''}
          </div>
          <div class="form-field full-width">
            <label>Default User Role</label>
            <div class="hint default-user-role-help">
              <p>
                <strong>Default role for new users.</strong> Applies when a user first signs in,
                including invited and allow-listed users (their role is assigned at first sign-in,
                not when the invite is created). Changing it does not affect users who have already
                signed in. Users listed in Admin Emails are always admins.
              </p>
              <ul>
                <li>
                  <strong>Member:</strong> can create projects, and works in any project they are
                  added to.
                </li>
                <li>
                  <strong>Viewer:</strong> the same as Member, but
                  <strong>cannot create projects</strong> (including cloning). Viewers can still be
                  added to projects and work there according to their project role.
                </li>
                ${isFeatureEnabled(CUSTOM_DEFAULT_USER_ROLE_FLAG)
                  ? html`
                      <li>
                        <strong>Custom system roles:</strong> eligible custom system-scope roles can
                        be selected instead of Member or Viewer. A custom default role replaces the
                        built-in <code>hub-member</code> grant rather than adding to it. If a
                        configured custom role is removed or becomes ineligible, new users fall back
                        to Member.
                      </li>
                    `
                  : nothing}
              </ul>
              <p>
                This is also the role given to an admin who is removed from Admin Emails. Change an
                individual user's role on <a href="/admin/users">Admin &gt; Users</a>.
              </p>
            </div>
            ${this.renderDefaultUserRoleControl()}
          </div>
          ${multiIdentityEnabled()
            ? html`
                <div class="form-field full-width" data-testid="allow-self-service-merge-field">
                  ${this.renderTriStateSwitch({
                    key: 'server.auth.allow_self_service_merge',
                    label: 'Allow self-service account merge',
                    value: this.authAllowSelfServiceMerge,
                    loaded: this.loadedAuthAllowSelfServiceMerge,
                    unsetChecked: true,
                    unsetLabel: 'Not set (default: on)',
                    set: (v) => (this.authAllowSelfServiceMerge = v),
                  })}
                  <span class="hint"
                    >When on, users can merge duplicate Google profiles from Profile &gt; Settings
                    after proving control of both accounts. Disabling takes effect immediately and
                    blocks any in-flight self-service merge tickets; hub administrators can still
                    merge users from <a href="/admin/users">Admin &gt; Users</a>.</span
                  >
                </div>
              `
            : nothing}
        </div>
      </div>
    `;
  }

  /** @internal */
  renderAdminEmailsSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Admin Emails</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            <label>Admin Emails</label>
            <span class="hint"
              >Comma-separated list of email addresses to auto-promote to admin. Saved together with
              User Access Mode and Authorized Domains; Reset to bootstrap on User Access Mode also
              resets it.</span
            >
            ${this.renderFieldValue(
              'server.hub.admin_emails',
              this.hubAdminEmails,
              html`${this.renderEnvBadge('server.hub.admin_emails')}<sl-input
                  value=${this.hubAdminEmails}
                  placeholder="admin@example.com, ops@example.com"
                  @sl-input=${(e: Event) => {
                    this.hubAdminEmails = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderFederationLinkCard() {
    return html`
      <div class="federation-link-card" data-federation-link-card>
        <sl-icon name="globe"></sl-icon>
        <div class="federation-link-card-body">
          <strong>External identity issuers and visitor grants</strong>
          <div class="federation-link-card-desc">
            OIDC / JWT trusted issuers and project visitor grants are configured on Federation.
          </div>
        </div>
        <sl-button href="/admin/federation" size="small" variant="default">
          Open Federation
        </sl-button>
      </div>
    `;
  }

  /** @internal */
  renderAuthDevSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Development Auth</h3>
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderFieldValue(
              'server.auth.dev_mode',
              this.authDevMode ? 'Enabled' : 'Disabled',
              html`<sl-switch
                ?checked=${this.authDevMode}
                @sl-change=${(e: Event) => {
                  this.authDevMode = (e.target as HTMLInputElement).checked;
                }}
                >Enable Dev Auth</sl-switch
              >`
            )}
            <span class="hint">Requires restart. NOT for production use.</span>
          </div>
          <div class="form-field full-width">
            <label>Developer Token</label>
            <span class="hint"
              >${this.authDevToken === '********'
                ? 'Value is masked. Clear to auto-generate.'
                : 'Leave empty to auto-generate.'}</span
            >
            ${this.renderFieldValue(
              'server.auth.dev_token',
              this.authDevToken === '********' ? '********' : this.authDevToken || '—',
              html`<sl-input
                value=${this.authDevToken}
                @sl-input=${(e: Event) => {
                  this.authDevToken = (e.target as HTMLInputElement).value;
                }}
              ></sl-input>`
            )}
          </div>
          <div class="form-field full-width">
            <label>Authorized Domains</label>
            <span class="hint"
              >Comma-separated list of email domains allowed to authenticate (empty = all)</span
            >
            ${this.renderFieldValue(
              'server.auth.authorized_domains',
              this.authAuthorizedDomains || '—',
              html`${this.renderEnvBadge('server.auth.authorized_domains')}<sl-input
                  value=${this.authAuthorizedDomains}
                  placeholder="example.com, corp.example.com"
                  @sl-input=${(e: Event) => {
                    this.authAuthorizedDomains = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderAuthOAuthSection() {
    return html`
      <div class="section">
        <h3 class="section-title">OAuth Providers</h3>
        <p class="hint" style="margin: 0 0 1rem 0">
          OAuth client credentials are managed via the settings file or environment variables.
          Secrets are masked in this view.
        </p>
        ${this.renderOAuthDisplay()}
      </div>
    `;
  }

  private renderOAuthDisplay() {
    const oauth = this.rawConfig?.server?.oauth;
    if (!oauth) {
      return html`<p class="hint">No OAuth providers configured.</p>`;
    }

    const renderProvider = (label: string, cfg?: V1OAuthClientConfig) => {
      if (!cfg) return nothing;
      const providers: { name: string; p: V1OAuthProviderConfig | undefined }[] = [
        { name: 'Google', p: cfg.google },
        { name: 'GitHub', p: cfg.github },
      ];
      const configured = providers.filter((p) => p.p?.client_id);
      if (configured.length === 0) return nothing;

      return html`
        <div style="margin-bottom: 1rem">
          <strong style="font-size: 0.875rem">${label}</strong>
          ${configured.map(
            (p) => html`
              <div style="margin-left: 1rem; font-size: 0.8125rem; color: var(--scion-text-muted)">
                ${p.name}: ${p.p?.client_id || ''} / <span class="masked-value">********</span>
              </div>
            `
          )}
        </div>
      `;
    };

    return html`
      ${renderProvider('Web', oauth.web)} ${renderProvider('CLI', oauth.cli)}
      ${renderProvider('Device', oauth.device)}
    `;
  }

  /** @internal */
  renderTelemetryCloudSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Cloud Export (OTLP)</h3>
        <p class="hint" data-telemetry-shared-note style="margin: 0 0 1rem 0">
          Stored in the <code>telemetry</code> section, shared with
          <a href="/admin/server-config">Server Config &rarr; Agent Defaults</a>.
        </p>
        <div class="form-grid">
          <div class="form-field full-width">
            ${this.renderTriStateSwitch({
              key: 'telemetry.cloud.enabled',
              label: 'Enable Cloud Export',
              value: this.telemetryCloudEnabled,
              loaded: this.loadedTelemetryCloudEnabled,
              unsetChecked: false,
              unsetLabel: 'Not set (default applies)',
              set: (v) => (this.telemetryCloudEnabled = v),
            })}
          </div>
          <div class="form-field full-width">
            <label>Endpoint</label>
            ${this.renderFieldValue(
              'telemetry.cloud.endpoint',
              this.telemetryCloudEndpoint || '—',
              html`${this.renderEnvBadge('telemetry.cloud.endpoint')}<sl-input
                  value=${this.telemetryCloudEndpoint}
                  placeholder="https://otel-collector.example.com:4317"
                  @sl-input=${(e: Event) => {
                    this.telemetryCloudEndpoint = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>Protocol</label>
            ${this.renderFieldValue(
              'telemetry.cloud.protocol',
              this.telemetryCloudProtocol || 'grpc',
              html`${this.renderEnvBadge('telemetry.cloud.protocol')}<sl-select
                  value=${this.telemetryCloudProtocol || 'grpc'}
                  @sl-change=${(e: Event) => {
                    this.telemetryCloudProtocol = (e.target as HTMLSelectElement).value;
                  }}
                >
                  <sl-option value="grpc">gRPC</sl-option>
                  <sl-option value="http/protobuf">HTTP/Protobuf</sl-option>
                  <sl-option value="http/json">HTTP/JSON</sl-option>
                </sl-select>`
            )}
          </div>
          <div class="form-field">
            <label>Provider</label>
            ${this.renderFieldValue(
              'telemetry.cloud.provider',
              this.telemetryCloudProvider || '—',
              html`${this.renderEnvBadge('telemetry.cloud.provider')}<sl-input
                  value=${this.telemetryCloudProvider}
                  placeholder="e.g., gcp"
                  @sl-input=${(e: Event) => {
                    this.telemetryCloudProvider = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
          <div class="form-field">
            <label>GCP Project ID</label>
            ${this.renderFieldValue(
              'telemetry.cloud.gcp_project_id',
              this.telemetryCloudGcpProjectId || '—',
              html`${this.renderEnvBadge('telemetry.cloud.gcp_project_id')}<sl-input
                  value=${this.telemetryCloudGcpProjectId}
                  placeholder="e.g., my-gcp-project"
                  @sl-input=${(e: Event) => {
                    this.telemetryCloudGcpProjectId = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
          <div class="form-field">
            ${this.renderTriStateSwitch({
              key: 'telemetry.cloud.cloud_logging',
              label: 'Enable Cloud Logging',
              value: this.telemetryCloudCloudLogging,
              loaded: this.loadedTelemetryCloudCloudLogging,
              unsetChecked: false,
              unsetLabel: 'Not set (default applies)',
              set: (v) => (this.telemetryCloudCloudLogging = v),
            })}
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderTelemetryHubSection() {
    return html`
      <div class="section">
        <h3 class="section-title">Hub Reporting</h3>
        <div class="form-grid">
          <div class="form-field">
            ${this.renderTriStateSwitch({
              key: 'telemetry.hub.enabled',
              label: 'Enable Hub Reporting',
              value: this.telemetryHubEnabled,
              loaded: this.loadedTelemetryHubEnabled,
              unsetChecked: false,
              unsetLabel: 'Not set (default applies)',
              set: (v) => (this.telemetryHubEnabled = v),
            })}
          </div>
          <div class="form-field">
            <label>Report Interval</label>
            ${this.renderFieldValue(
              'telemetry.hub.report_interval',
              this.telemetryHubReportInterval || '—',
              html`${this.renderEnvBadge('telemetry.hub.report_interval')}<sl-input
                  value=${this.telemetryHubReportInterval}
                  placeholder="30s"
                  @sl-input=${(e: Event) => {
                    this.telemetryHubReportInterval = (e.target as HTMLInputElement).value;
                  }}
                ></sl-input>`
            )}
          </div>
        </div>
      </div>
    `;
  }

  // ── GCP Identity Tab ──

  /** @internal */
  renderGcpIamSection() {
    return html`
      <div class="section">
        <h3 class="section-title">IAM Permission Checking</h3>
        <div class="form-grid">
          <div class="form-field">
            <label>IAM Check Mode</label>
            ${this.renderFieldValue(
              'server.hub.gcp_iam_check_mode',
              this.hubGcpIamCheckMode,
              html`${this.renderEnvBadge('server.hub.gcp_iam_check_mode')}<sl-select
                  value=${this.hubGcpIamCheckMode}
                  @sl-change=${(e: Event) => {
                    this.hubGcpIamCheckMode = (e.target as HTMLSelectElement).value;
                  }}
                >
                  <sl-option value="off">Off (policy-only gating)</sl-option>
                  <sl-option value="enforce">Enforce (IAM actAs check required)</sl-option>
                </sl-select>`
            )}
            <div class="help-text">
              Controls whether GCP IAM actAs permission is verified when assigning a service account
              to an agent. When "off", assignment is gated by Hub policy only. When "enforce", the
              caller must also have iam.serviceAccounts.actAs on the target service account.
            </div>
          </div>
          <div class="form-field">
            <label>Deny Policy Fallback</label>
            ${this.renderFieldValue(
              'server.hub.gcp_iam_deny_unknown_policy',
              this.hubGcpIamDenyUnknownPolicy,
              html`${this.renderEnvBadge('server.hub.gcp_iam_deny_unknown_policy')}<sl-select
                  value=${this.hubGcpIamDenyUnknownPolicy}
                  @sl-change=${(e: Event) => {
                    this.hubGcpIamDenyUnknownPolicy = (e.target as HTMLSelectElement).value;
                  }}
                >
                  <sl-option value="fail-open">Fail Open (recommended)</sl-option>
                  <sl-option value="fail-closed">Fail Closed</sl-option>
                </sl-select>`
            )}
            <div class="help-text">
              Controls behavior when IAM deny policies cannot be fully evaluated (e.g., the Hub
              service account lacks org-level permissions to read deny policies). "Fail open" treats
              allow-granted results as allowed even when deny evaluation is inconclusive. "Fail
              closed" denies access when deny policies cannot be verified. Only applies when IAM
              Check Mode is "enforce".
            </div>
          </div>
        </div>
      </div>
    `;
  }

  /** @internal */
  renderGcpQuotaSection() {
    return html`
      <div class="section">
        <h3 class="section-title">GCP Service Account Minting</h3>
        ${this.gcpQuotaLoading
          ? html`<div style="text-align: center; padding: 1rem;"><sl-spinner></sl-spinner></div>`
          : this.gcpQuotaData
            ? this.renderGCPQuotaContent()
            : html`<p style="color: var(--scion-text-muted);">
                  Click "Load Quota" to fetch current minting statistics.
                </p>
                <sl-button size="small" @click=${() => this.loadGCPQuota()}>
                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                  Load Quota
                </sl-button>`}
      </div>
    `;
  }

  private renderGCPQuotaContent() {
    const q = this.gcpQuotaData!;

    if (!q.minting_configured) {
      return html`
        <p style="color: var(--scion-text-muted);">
          GCP service account minting is not configured on this Hub. The Hub mints in its own GCP
          project: detected automatically from the metadata server when running on GCP, or set with
          <code>SCION_SERVER_HUB_GCPPROJECTID</code>. To enable minting, grant the Hub's service
          account <code>roles/iam.serviceAccountAdmin</code> on that project.
        </p>
      `;
    }

    return html`
      <div class="form-grid">
        <div class="form-field">
          <label>GCP Project</label>
          <span style="font-size: 0.875rem; font-family: monospace;">${q.gcp_project_id}</span>
        </div>
        <div class="form-field">
          <label>Global Minted</label>
          <span style="font-size: 0.875rem;">
            ${q.global_minted}${q.global_cap > 0 ? ` / ${q.global_cap}` : ' (no limit)'}
          </span>
        </div>
        <div class="form-field">
          <label>Per-Project Cap</label>
          <span style="font-size: 0.875rem;">
            ${q.per_project_cap > 0 ? q.per_project_cap : 'Unlimited'}
          </span>
        </div>
        <div class="form-field">
          <label>Global Cap</label>
          <span style="font-size: 0.875rem;">
            ${q.global_cap > 0 ? q.global_cap : 'Unlimited'}
          </span>
        </div>
      </div>

      ${q.projects && q.projects.length > 0
        ? html`
            <h3 class="section-title" style="margin-top: 1.5rem;">Per-Project Usage</h3>
            <div style="display: flex; flex-direction: column; gap: 0.5rem;">
              ${q.projects.map(
                (p) => html`
                  <div
                    style="display: flex; align-items: center; gap: 0.75rem; padding: 0.75rem; background: var(--scion-bg-subtle, #f8fafc); border: 1px solid var(--scion-border, #e2e8f0); border-radius: var(--scion-radius, 0.5rem);"
                  >
                    <sl-icon name="folder"></sl-icon>
                    <div style="flex: 1;">
                      <strong>${p.project_name}</strong>
                    </div>
                    <span style="font-size: 0.875rem; font-weight: 500;">
                      ${p.minted} minted${q.per_project_cap > 0 ? ` / ${q.per_project_cap}` : ''}
                    </span>
                  </div>
                `
              )}
            </div>
          `
        : html`
            <p style="color: var(--scion-text-muted); margin-top: 1rem;">
              No service accounts have been minted yet.
            </p>
          `}

      <div style="margin-top: 1rem;">
        <sl-button size="small" @click=${() => this.loadGCPQuota()}>
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
      </div>
    `;
  }

  private async loadGCPQuota(): Promise<void> {
    this.gcpQuotaLoading = true;
    try {
      const res = await apiFetch('/api/v1/admin/gcp-quota');
      if (res.ok) {
        this.gcpQuotaData = (await res.json()) as GCPQuotaSummary;
      }
    } catch {
      // Non-critical
    } finally {
      this.gcpQuotaLoading = false;
    }
  }

  // ── GitHub App Tab ──

  // ── Cross-project messaging (admin/messaging API) ──

  /** @internal */
  async loadMessagingSettings(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/admin/messaging');
      if (res.ok) {
        const data = (await res.json()) as {
          cross_project_messaging_enabled?: boolean;
          revision?: number;
        };
        this.crossProjectMessagingEnabled = data.cross_project_messaging_enabled ?? false;
        this.crossProjectMessagingRevision = data.revision ?? 0;
      }
    } catch {
      // Non-critical — the toggle defaults to off
    }
  }

  private async saveCrossProjectMessaging(enabled: boolean): Promise<void> {
    const previous = this.crossProjectMessagingEnabled;
    this.crossProjectMessagingEnabled = enabled; // optimistic
    this.crossProjectMessagingLoading = true;
    this.crossProjectMessagingError = null;
    this.crossProjectMessagingSuccess = null;

    try {
      const res = await apiFetch('/api/v1/admin/messaging', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          cross_project_messaging_enabled: enabled,
          expected_revision: this.crossProjectMessagingRevision,
        }),
      });

      if (res.status === 409) {
        this.crossProjectMessagingError =
          'Settings were changed by another administrator. Reloading current values.';
        this.crossProjectMessagingEnabled = previous; // revert
        await this.loadMessagingSettings();
        return;
      }

      if (!res.ok) {
        this.crossProjectMessagingError = await extractApiError(
          res,
          'Failed to update cross-project messaging setting'
        );
        this.crossProjectMessagingEnabled = previous; // revert
        return;
      }

      const data = (await res.json()) as {
        cross_project_messaging_enabled?: boolean;
        revision?: number;
      };
      this.crossProjectMessagingEnabled = data.cross_project_messaging_enabled ?? enabled;
      this.crossProjectMessagingRevision = data.revision ?? this.crossProjectMessagingRevision;
      this.crossProjectMessagingSuccess = enabled
        ? 'Cross-project messaging enabled.'
        : 'Cross-project messaging disabled.';
    } catch {
      this.crossProjectMessagingError = 'Failed to update cross-project messaging setting';
      this.crossProjectMessagingEnabled = previous; // revert
    } finally {
      this.crossProjectMessagingLoading = false;
    }
  }

  // ── Update status (read-only) ──

  /**
   * Loads the running version and effective channel for the read-only
   * version line. A failure leaves updateStatus null: the line then shows the
   * server-config version without a channel, and never guesses one.
   */
  private async loadUpdateStatus(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/admin/maintenance/update-status');
      if (!res.ok) return;
      const data = (await res.json()) as Partial<UpdateStatus> | null;
      if (data?.current && typeof data.current.version === 'string' && data.channel) {
        this.updateStatus = data as UpdateStatus;
      }
    } catch {
      // Keep the server-config fallback.
    }
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-server-config': ScionPageAdminServerConfig;
  }
}
