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
 * Shared types for server and client
 */

/**
 * User role enumeration
 */
export type UserRole = 'admin' | 'member' | 'viewer';

/**
 * Personal, non-admin-controlled user preferences (tz-refactor task 11,
 * design.md §3 A "Storage and API"). Present only on the authenticated
 * caller's own user object — `GET /auth/me` / `GET /api/v1/auth/me` — never
 * on a listing or another user's record.
 */
export type PresenceVisibility = 'shared_projects' | 'users_only' | 'hidden';

export interface PresencePreference {
  visibility?: PresenceVisibility | undefined;
}

export interface UserPreferences {
  /**
   * IANA display-timezone name, or `''`/absent for Auto (follow the
   * browser's zone). See `web/src/utils/time.ts`'s `effectiveTimeZone`.
   */
  timezone?: string | undefined;
  /**
   * Whether multi-decision cards start with each recommended choice
   * selected (ptone/scion#7842). Absent means off: recommended choices are
   * only outlined. See `web/src/client/decision-preferences.ts`.
   */
  preselectRecommendedChoices?: boolean | undefined;
  /**
   * User's preferred Voice Mode activation mode (ptone/scion#12328).
   * Defaults to 'push_to_talk' only when absent.
   */
  voiceMode?: 'push_to_talk' | 'toggle_talk' | 'hotword' | undefined;
  /**
   * User's bounded hotword phrase array (preserved across mode changes).
   */
  voiceHotwordPhrases?: string[] | undefined;
  /**
   * Toggle-talk turn boundaries (ptone/scion#12464). Absent means 'manual'.
   * 'auto' only takes effect while hub.voice_mode is enabled.
   */
  voiceTurnDetection?: 'manual' | 'auto' | undefined;
  /**
   * Nullable explicit on/off for spoken readback before sending (self-only,
   * ptone/scion#12763). Absent or null means on.
   */
  voiceConfirmBeforeSending?: boolean | null | undefined;
  /** Monotonic per-user preference revision (self-only); absent means 0. */
  voicePrefRevision?: number | undefined;
  /**
   * Scion-wide coarse presence visibility (ptone/scion#12774). Absent means
   * 'shared_projects' (opt-out).
   */
  presence?: PresencePreference | undefined;
  /**
   * User's preferred preset voice per voice provider (e.g. `{ gemini: 'Aoede', openai: 'alloy' }`).
   * Absent key or empty string means "Use Hub default" (ptone/scion#12373).
   */
  voicePresets?: Record<string, string> | undefined;
}

/**
 * Provider-agnostic normalized preset voice option returned by Hub voice
 * catalog endpoints (ptone/scion#12373).
 */
export interface PresetVoice {
  id: string;
  display_name: string;
  description?: string | undefined;
  locale?: string | undefined;
  gender?: string | undefined;
}

export type AdminVoiceCatalogStatus =
  | 'ready'
  | 'stale_cached'
  | 'missing_credentials'
  | 'provider_unconfigured'
  | 'fetch_failed';

export interface AdminVoiceCatalogResponse {
  provider: string;
  model: string;
  status: AdminVoiceCatalogStatus;
  stale: boolean;
  error_code: string;
  error_message: string;
  fetched_at?: string | undefined;
  voices: PresetVoice[];
  total_count: number;
  hub_default_voice: string;
  hub_voice_compatible: boolean;
}

export type UserVoiceCatalogStatus = 'ready' | 'stale_cached' | 'unavailable';

export type EffectiveVoiceSource = 'user' | 'hub' | 'provider_default';

export interface UserVoiceCatalogResponse {
  provider: string;
  model: string;
  status: UserVoiceCatalogStatus;
  stale: boolean;
  voices: PresetVoice[];
  total_count: number;
  hub_default_voice: string;
  user_voice: string;
  effective_voice: string;
  effective_source: EffectiveVoiceSource;
  user_voice_compatible: boolean;
  hub_voice_compatible: boolean;
  unavailable_reason: string;
  applies_at: string;
  /**
   * Hub policy: true when the Hub requires confirmation before sending. Absent
   * means unknown (never "not required"); only an explicit false is a
   * verified absence of the restriction.
   */
  confirm_hub_required?: boolean | undefined;
}

/**
 * User information
 */
export interface User {
  id: string;
  email: string;
  name: string;
  avatar?: string | undefined;
  role?: UserRole | undefined;
  preferences?: UserPreferences | undefined;
  /** Set only for a test identity web session (GET /auth/me). */
  testIdentity?: TestIdentitySessionInfo | undefined;
  /** True while a hub admin's browser session is in "View as member" mode (ptone/scion#8648). */
  viewAsMember?: boolean | undefined;
}

/** The testIdentity member of GET /auth/me for a test identity web session. */
export interface TestIdentitySessionInfo {
  /** The identity's expiry, ISO 8601. The session ends then. */
  expiresAt: string;
}

/**
 * The current user as returned by GET /auth/me. The client maps it to
 * {@link User}. name and avatar are legacy fallbacks that the client still
 * reads when displayName or avatarUrl is empty.
 */
export interface AuthMeResponse {
  id: string;
  email: string;
  displayName: string;
  name?: string;
  avatarUrl?: string;
  avatar?: string;
  role?: UserRole;
  preferences?: UserPreferences;
  testIdentity?: TestIdentitySessionInfo;
  viewAsMember?: boolean;
}

/**
 * Admin user information from the Hub API (GET /api/v1/users)
 */
export interface AdminUser {
  id: string;
  email: string;
  displayName: string;
  avatarUrl?: string;
  role: UserRole;
  /** deleting: a forced deletion of the user is in progress. */
  status: 'active' | 'suspended' | 'invited' | 'deleting';
  created: string;
  lastLogin?: string;
  lastSeen?: string;
  invitedBy?: string;
  inviteNote?: string;
  /** True when the user is managed by SCIM 2.0 provisioning (only set while SCIM is enabled). */
  scimManaged?: boolean;
  /** True when local reactivation is blocked by SCIM management (suspended non-privileged SCIM user). */
  scimReactivateBlocked?: boolean;
  _capabilities?: Capabilities;
}

/**
 * Group type enumeration
 */
export type GroupType = 'explicit' | 'project_agents';

/**
 * Group information from the Hub API (GET /api/v1/groups)
 */
export interface AdminGroup {
  id: string;
  name: string;
  slug: string;
  description?: string;
  groupType: GroupType;
  projectId?: string;
  parentId?: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  ownerId?: string;
  createdBy?: string;
  created: string;
  updated: string;
  /** True when the group is managed by SCIM 2.0 provisioning (only set while SCIM is enabled). */
  scimManaged?: boolean;
  _capabilities?: Capabilities;
}

/**
 * Group member information
 */
export interface GroupMember {
  groupId: string;
  memberType: 'user' | 'group' | 'agent';
  memberId: string;
  displayName?: string;
  role: 'member' | 'admin' | 'owner';
  addedAt: string;
  addedBy?: string;
}

/**
 * Initial page data passed from SSR to client
 */
export interface PageData {
  /** Current URL path */
  path: string;
  /** Page title */
  title: string;
  /** Current user (if authenticated) */
  user?: User | undefined;
  /** Additional page-specific data */
  data?: Record<string, unknown> | undefined;
  /** Hub profiling readiness_marks setting; present (true) only when on, for a signed-in user */
  readinessMarks?: boolean | undefined;
  /**
   * The `experiments` map of GET /api/v1/experiments, as the hub answered
   * the session user (ptone/scion#2489); present only for a signed-in shell
   */
  experiments?: Record<string, boolean> | undefined;
  /**
   * Hub-wide UI branding payload; present on both authenticated and anonymous
   * (/login, /invite) shells when server.hub.branding is customized.
   */
  branding?: PublicBranding | undefined;
}

/**
 * Resolved semantic color tokens (#RRGGBB) for one theme mode.
 */
export interface BrandingSemanticMode {
  bg?: string;
  bg_subtle?: string;
  surface?: string;
  surface_raised?: string;
  text?: string;
  text_secondary?: string;
  text_muted?: string;
  border?: string;
  primary?: string;
  primary_hover?: string;
  primary_active?: string;
  primary_text?: string;
}

export type AgentAvatarSelection = 'off' | 'pocket-bots' | 'mix';
export type AgentAvatarMotion = 'enabled' | 'disabled';

/**
 * Canonical resolved agent avatar assignment delivered by the Hub on agent
 * detail, list, compact graph, and chat member records when Hub agent avatars
 * are enabled. Note: Phase 1's local renderer types used `finish` for the
 * palette key; the Hub API uses `palette` canonically.
 */
export interface ResolvedAgentAvatar {
  family: string;
  version: string;
  body: string;
  palette: string;
  /** Optional inline portrait manifest scoped to this agent (template-bundled portrait). */
  manifest?: unknown;
}

/**
 * Public Hub branding payload delivered via __SCION_DATA__.branding and
 * GET /api/v1/settings/public. Contains zero boolean fields.
 */
export interface PublicBranding {
  name: string;
  shortName: string;
  subtitle?: string;
  attribution: 'shown' | 'hidden';
  corners?: 'default' | 'square' | 'rounded';
  fontSans?: string;
  agentAvatars?: AgentAvatarSelection;
  agentAvatarMotion?: AgentAvatarMotion;
  agentHarnessBadge?: 'off' | 'on';
  agentModelBadge?: 'off' | 'on';
  logoLight?: string;
  logoDark?: string;
  faviconUrl?: string;
  appleTouchIconUrl?: string;
  notificationIconUrl?: string;
  /**
   * Custom harness badge image URLs (/brand/harness/{name}?v={sha8}), keyed
   * by validated harness identifier. Delivered only on authenticated shells.
   */
  harnessIcons?: Record<string, string>;
  themeColor: string;
  paletteMode?: 'accent_only' | 'derived';
  cssText?: string;
  light?: BrandingSemanticMode;
  dark?: BrandingSemanticMode;
  scales?: Record<string, Record<string, string>>;
}

/**
 * Route definition for client-side routing
 */
export interface RouteConfig {
  path: string;
  component: string;
  action?: () => Promise<void>;
}

/**
 * Project status enumeration
 */
export type ProjectStatus = 'active' | 'inactive' | 'error';

/**
 * Project information from the Hub API
 */
/**
 * Project type enumeration
 */
export type ProjectType = 'linked' | 'hub-managed';

export interface GitHubAppProjectStatus {
  state: 'ok' | 'degraded' | 'error' | 'unchecked';
  error_code?: string;
  error_message?: string;
  last_token_mint?: string;
  last_error?: string;
  last_checked: string;
}

export interface GitHubTokenPermissions {
  contents?: string;
  pull_requests?: string;
  issues?: string;
  metadata?: string;
  checks?: string;
  actions?: string;
  /** Only "write" or absent: GitHub has no read level for workflows. */
  workflows?: string;
}

export interface GitHubInstallation {
  installation_id: number;
  account_login: string;
  account_type: string;
  app_id: number;
  repositories?: string[];
  status: string;
}

export interface ProjectGitHubInfo {
  project_id: string;
  app: {
    configured: boolean;
    slug: string;
    web_host: string;
    installation_url?: string;
  };
  remote: {
    owner: string;
    repo: string;
    on_app_host: boolean;
  };
  association: {
    installation_id: number | null;
    account_login: string;
    basis: 'admin_binding' | 'creator_push' | 'creator_pull' | null;
    write_allowed: boolean;
    bound_by?: string;
    bound_by_name?: string;
    bound_at?: string;
    authorized: boolean;
    verified: boolean;
    error_code: string;
    reason: string;
  };
  status: GitHubAppProjectStatus | null;
  permissions: {
    mode: 'default' | 'custom';
    app_grant_known: boolean;
    requested: Record<string, string>;
    app_granted: Record<string, string> | null;
    effective: Record<string, string>;
    capped: string[];
    cap_reasons: Record<string, string>;
  };
  triggers_readiness?: {
    ready: boolean;
    missing_events: string[];
    missing_permissions: string[];
    optional_missing_events?: string[];
    optional_missing_permissions?: string[];
    app_slug?: string;
    checked_at?: string;
    error?: string;
  };
  extra_repos?: {
    policy: 'project_admin' | 'hub_admin' | 'off';
    max: number;
    version: string;
    repos: Array<{
      repo: string;
      status:
        | 'ok'
        | 'not_in_installation'
        | 'owner_mismatch'
        | 'removed_from_installation'
        | 'creator_no_access';
      added_by?: string;
      added_at: string;
      removed_from_installation_at?: string;
    }>;
  };
  can: {
    bind: boolean;
    unbind: boolean;
    check: boolean;
    edit_permissions: boolean;
    edit_extra_repos: boolean;
    discover: boolean;
  };
}

export interface Project {
  id: string;
  name: string;
  slug?: string;
  path: string;
  gitRemote?: string;
  projectType?: ProjectType;
  status: ProjectStatus;
  labels?: Record<string, string>;
  defaultRuntimeBrokerId?: string;
  ownerId?: string;
  ownerName?: string;
  agentCount: number;
  /** Creation and last-update times, as the hub sends them. */
  created?: string;
  updated?: string;
  /** Older names for created / updated; read as a fallback. */
  createdAt?: string;
  updatedAt?: string;
  _capabilities?: Capabilities;
  sharedDirs?: SharedDir[];
  githubInstallationId?: number | undefined;
  githubPermissions?: GitHubTokenPermissions | undefined;
  githubAppStatus?: GitHubAppProjectStatus | undefined;
  cloudLogging?: boolean;
}

/**
 * Check whether a project is a shared-workspace git project.
 */
export function isSharedWorkspace(project: Project): boolean {
  return !!project.gitRemote && project.labels?.['scion.dev/workspace-mode'] === 'shared';
}

/**
 * Check whether a project gives each agent its own empty directory (#2703):
 * no git remote and a hub-owned workspace-mode label of per-agent, or the
 * raw empty-per-agent value (the hub's ResolveProjectSharingMode treats
 * both the same on a non-git project).
 */
export function isEmptyPerAgentWorkspace(project?: {
  gitRemote?: string | undefined;
  labels?: Record<string, string> | undefined;
}): boolean {
  if (!project) return false;
  if (project.gitRemote) return false;
  const mode = project.labels?.['scion.dev/workspace-mode'];
  return mode === 'per-agent' || mode === 'empty-per-agent';
}

/**
 * Check whether a project uses worktree-per-agent workspace mode.
 */
export function isWorktreeWorkspace(project: Project): boolean {
  return (
    !!project.gitRemote && project.labels?.['scion.dev/workspace-mode'] === 'worktree-per-agent'
  );
}

/**
 * Check whether a git project gives each agent its own clone. Matches the
 * hub's ResolveProjectSharingMode: every git project that is neither shared
 * nor worktree per agent, including an unlabelled or unknown one, gets a
 * clone per agent.
 */
export function isClonePerAgentWorkspace(project: Project): boolean {
  return !!project.gitRemote && !isSharedWorkspace(project) && !isWorktreeWorkspace(project);
}

/**
 * Icon and accessible label for a project's workspace mode, as shown in the
 * project list (#2917). Derived from the git remote, the project type and
 * the hub-owned scion.dev/workspace-mode label; no extra API data needed.
 */
export interface ProjectWorkspaceModeIcon {
  icon: string;
  label: string;
}

export function projectWorkspaceModeIcon(project: Project): ProjectWorkspaceModeIcon {
  if (project.gitRemote) {
    if (isSharedWorkspace(project)) {
      return { icon: 'git', label: 'Git repository, shared workspace' };
    }
    if (isWorktreeWorkspace(project)) {
      return { icon: 'git', label: 'Git repository, worktree per agent' };
    }
    // Unlabelled or unknown git modes get a clone per agent, as on the hub.
    return { icon: 'git', label: 'Git repository, clone per agent' };
  }
  if (isEmptyPerAgentWorkspace(project)) {
    return { icon: 'folder-plus', label: 'Empty directory per agent' };
  }
  if (project.projectType === 'linked') {
    return { icon: 'folder-symlink', label: 'Linked project directory' };
  }
  return { icon: 'folder-fill', label: 'Shared directory' };
}

/**
 * Exposed port registered by an agent for port forwarding.
 */
export interface ExposedPort {
  port: number;
  label?: string;
  host?: string;
  mode?: string;
  exposedAt: string;
  exposedBy: string;
}

/**
 * Agent lifecycle phase (from canonical agent state model)
 */
export type AgentPhase =
  | 'created'
  | 'provisioning'
  | 'cloning'
  | 'starting'
  | 'running'
  | 'stopping'
  | 'stopped'
  | 'suspended'
  | 'error';

/**
 * Message mode controlling an agent's messaging authorization scope
 */
export type MessageMode = 'none' | 'owner' | 'direct' | 'tree' | 'project' | 'hub';

// ---------------------------------------------------------------------------
// Cascade mode change types
// ---------------------------------------------------------------------------

/** Detail for a single agent affected by a cascade mode change. */
export interface CascadeAgentDetail {
  agent_id: string;
  agent_name: string;
  current_mode: MessageMode;
  new_mode: MessageMode;
}

/** Response from a cascade mode change (or dry-run preview). */
export interface CascadePreview {
  agent_id: string;
  mode: string;
  previous_mode: string;
  cascade?: {
    count: number;
    agent_ids: string[];
    details?: CascadeAgentDetail[];
  };
}

/** Present on agent LIST and DETAIL responses. Cheap: O(1) per agent. */
export interface AgentMessageability {
  /** Whether the viewer can send a message to this agent */
  canMessage: boolean;
  /** Whether this agent can send a message to the viewer */
  canReachViewer: boolean;
  /** Reason code when canMessage is false */
  reason?:
    | 'mode_none'
    | 'mode_owner_only'
    | 'mode_direct_no_edge'
    | 'mode_tree_outside'
    | 'mode_incompatible'
    | 'mode_none_sender'
    | 'missing_permission'
    | 'cross_project_disabled'
    | 'cross_project_sender_mode'
    | 'cross_project_target_mode'
    | 'cross_project_inbound_none'
    | 'cross_project_origin_not_member'
    | 'cross_project_untrusted_origin'
    | 'cross_project_surface_unsupported'
    | 'denied';
  /** Reason code when canReachViewer is false */
  replyReason?: string;
}

/**
 * Cross-project inbound policy for a project.
 * Controls which external agents may send messages to agents in this project.
 */
export type CrossProjectInboundPolicy = 'none' | 'members' | 'any';

/**
 * Messaging policy for a project (GET /api/v1/projects/{id}/messaging-policy).
 */
export interface ProjectMessagingPolicy {
  /** Configured inbound policy: "none", "members", "any" */
  crossProjectInbound: CrossProjectInboundPolicy;
  /** Optimistic concurrency revision */
  revision: number;
  /** Effective policy considering Hub switch state */
  effectiveCrossProjectInbound: CrossProjectInboundPolicy;
  /** Whether the Hub-level cross-project messaging is enabled */
  hubCrossProjectEnabled: boolean;
  /** Supported cross-project conversation kinds */
  capabilities?: {
    crossProjectConversationKinds: string[];
  };
}

/**
 * Hub-level messaging settings (GET /api/v1/admin/messaging).
 */
export interface HubMessagingSettings {
  cross_project_messaging_enabled: boolean;
  revision: number;
}

/** Present on agent DETAIL responses only. O(n) per agent — too costly for lists. */
export interface AgentMessageabilityDetail extends AgentMessageability {
  /** Count of agents this agent can directly reach */
  reachableAgentCount: number;
  /** Count of users this agent can reach */
  reachableUserCount: number;
}

/**
 * Agent runtime activity (only meaningful when phase=running)
 */
export type AgentActivity =
  | 'initializing'
  | 'working'
  | 'thinking'
  | 'executing'
  | 'waiting_for_input'
  | 'blocked'
  | 'idle'
  | 'completed'
  | 'limits_exceeded'
  | 'harness_error'
  | 'quota_exhausted'
  | 'degenerate_output'
  | 'stalled'
  | 'offline';

/**
 * Why a suspended agent was suspended (Go `state.SuspendReason`): `user` (a
 * user or other caller suspended it; only an explicit resume brings it back),
 * `self` (the agent suspended itself; only an explicit resume brings it back),
 * `idle` (the hub's idle policy), `stalled` (the hub's
 * auto_suspend_stalled policy), or `budget_exhausted` (the hub's tokenomics
 * suspend_and_pause breach policy; never auto-wakes and requires an explicit
 * resume after override, cap raise, or window rollover). The hub may wake an
 * agent it suspended for `idle` or `stalled` when new work arrives for it.
 */
export type AgentSuspendReason = 'user' | 'self' | 'idle' | 'stalled' | 'budget_exhausted';

/** Whether `reason` is a suspend reason this client knows. */
export function isKnownSuspendReason(reason: string | undefined): reason is AgentSuspendReason {
  return (
    reason === 'user' ||
    reason === 'self' ||
    reason === 'idle' ||
    reason === 'stalled' ||
    reason === 'budget_exhausted'
  );
}

/**
 * Contextual metadata for the current agent state
 */
export interface AgentDetail {
  toolName?: string;
  message?: string;
  taskSummary?: string;
  currentTurns?: number;
  currentModelCalls?: number;
  startedAt?: string;
}

/**
 * Whether an agent's terminal is accessible.
 * Terminal is available when the agent is in running or stopping phase
 * and not offline.
 */
export function isTerminalAvailable(agent: {
  phase?: AgentPhase;
  activity?: AgentActivity;
}): boolean {
  if (agent.activity === 'offline') return false;
  return agent.phase === 'running' || agent.phase === 'stopping';
}

/**
 * Whether an activity is retained across a transition to `phase === 'suspended'`
 * so UI surfaces can display e.g. `"suspended · completed"`. Mirrors Go
 * `state.Activity.IsRetainedOnSuspend`.
 */
export function isRetainedSuspendActivity(activity: string | undefined): boolean {
  const lower = activity?.toLowerCase();
  return (
    lower === 'idle' ||
    lower === 'completed' ||
    lower === 'harness_error' ||
    lower === 'quota_exhausted' ||
    lower === 'degenerate_output'
  );
}

/**
 * Whether an activity represents a terminal stop outcome that remains valid on
 * `phase === 'stopped'`. Mirrors Go `state.Activity.IsTerminal`.
 */
export function isTerminalActivity(activity: string | undefined): boolean {
  const lower = activity?.toLowerCase();
  return lower === 'crashed' || lower === 'limits_exceeded';
}

/**
 * Returns the display status string for an agent.
 * When the agent is running, shows the activity (e.g. 'thinking');
 * otherwise shows the lifecycle phase.
 */
export function getAgentDisplayStatus(agent: Agent): string {
  if (agent.phase === 'running' && agent.activity) {
    return agent.activity;
  }
  return agent.phase;
}

/**
 * Whether the agent is in a running lifecycle phase.
 */
export function isAgentRunning(agent: Agent): boolean {
  return agent.phase === 'running';
}

/**
 * The client-facing view of an agent's current or most recent async launch
 * (store.AgentLaunch, pkg/store/launch_view.go). The hub sends it on agent
 * reads and on SSE `created` and `status` events. It is absent when the
 * agent has never had an async launch, as after a synchronous create.
 */
export interface AgentLaunch {
  id: string;
  /**
   * The launch's own state. It stays `active` while a failed or stopped
   * create winds down, after the agent has left the in-flight phases.
   */
  state: 'active' | 'ended';
  /**
   * The hub's in-flight predicate (store.Agent.IsInFlight): the launch is
   * active and the agent is still in a pre-running phase. It is not the same
   * as `state === 'active'`; it is false in every phase an incomplete create
   * can be in.
   */
  active: boolean;
  /**
   * create | start | restart. A resume is a `start` launch. Start and
   * restart launches exist only where the hub runs starts asynchronously.
   */
  kind: string;
  /** The last step the broker reported, e.g. `claim` or `launching`. */
  step?: string;
  /** Failure code, e.g. `runtime_error`, `launch_timeout`, `broker_lost`. */
  error?: string;
  /**
   * The runtime cause behind a `runtime_error`, when the broker reported one
   * (ptone/scion#4666, ptone/scion#3935): `runtime_forbidden`,
   * `runtime_unauthorized`, or `gcp_permission_denied`.
   */
  cause?: string;
  /** succeeded | running_observed | failed | timed_out | lost | not_launched | superseded */
  endReason?: string;
  /**
   * The effective resting phase a start or restart launch began from
   * (omitted for a create launch). Used to distinguish a resume (start from
   * suspended) from a fresh start.
   */
  priorPhase?: AgentPhase;
  /**
   * The resume memory of a failed start (ptone/scion#4669): the resting
   * phase a later start or resume treats the agent as being in, sent only
   * when it differs from the agent's phase.
   */
  resumePhase?: AgentPhase;
  /** Present only while the launch is active. */
  deadline?: string;
  remainingSeconds?: number;
}

/** The agent fields the launch predicates read. */
export interface AgentLaunchFields {
  phase?: AgentPhase;
  launch?: AgentLaunch;
}

/**
 * Whether the hub is still launching the agent asynchronously. The hub
 * computes this as `launch.active` from its in-flight predicate
 * (store.Agent.IsInFlight), which already includes the phase check.
 */
export function isAgentLaunching(agent: AgentLaunchFields): boolean {
  return agent.launch?.active === true;
}

/**
 * Whether the agent is an async create that did not complete, mirroring the
 * hub's incomplete-create predicate (store.Agent.IsIncompleteCreate). The
 * hub refuses a start or resume of such an agent with 409
 * `agent_create_incomplete`; the way out is to delete it and create it again.
 */
export function isIncompleteCreate(agent: AgentLaunchFields): boolean {
  const launch = agent.launch;
  if (!launch || launch.kind !== 'create') return false;
  switch (agent.phase) {
    case 'suspended':
    case 'stopping':
    case 'stopped':
    case 'error':
      // The hub's wind-down arm is LaunchState == "active", which reaches
      // the web as `state`; `active` is always false in these phases.
      return launch.state === 'active' || !!launch.error;
    default:
      return false;
  }
}

/**
 * Whether the agent rests after a start or restart launch that failed
 * (design wave 3 D-c, ptone/scion#4669). Unlike an incomplete create, the hub
 * still accepts a start or resume of such an agent. A failed start launch
 * ends in a resting phase: stopped, error (with launch.resumePhase when the
 * agent rested in another phase before), or suspended. A launch the user
 * stopped (`launch_stopped`) is not a failure. The hub clears launch.error
 * only on a new launch or a running write, so a later synchronous start
 * keeps the old error while it runs through starting, provisioning and
 * cloning; those phases do not count.
 */
export function isFailedStartLaunch(agent: AgentLaunchFields): boolean {
  const launch = agent.launch;
  if (!launch || (launch.kind !== 'start' && launch.kind !== 'restart')) return false;
  if (launch.state !== 'ended' || !launch.error || launch.error === 'launch_stopped') return false;
  switch (agent.phase) {
    case 'stopped':
    case 'suspended':
    case 'error':
      return true;
    default:
      return false;
  }
}

/**
 * The resting phase the hub treats this agent as being in for a start or
 * resume (store.EffectiveRestingPhase, ptone/scion#4669): launch.resumePhase
 * when the hub reports a resume memory for a failed start (only sent for an
 * ended launch in phase error), else agent.phase.
 */
export function effectiveRestingPhase(agent: AgentLaunchFields): AgentPhase | undefined {
  if (agent.phase === 'error' && agent.launch?.resumePhase && agent.launch.state !== 'active') {
    return agent.launch.resumePhase;
  }
  return agent.phase;
}

/**
 * Confirmation copy shown before a best-effort resume of an error-phase
 * agent (POST /start with `{ forceResume: true }`). The agent's home
 * directory and harness session are usually still intact even after a host
 * crash, but the crash itself may have corrupted that state, so the resume
 * is best-effort rather than guaranteed.
 */
export const RESUME_BEST_EFFORT_CONFIRM_MESSAGE =
  'This agent stopped unexpectedly. Resume will try to continue its previous session from the saved home directory. This may fail or behave oddly if the crash corrupted session state. Start instead begins a fresh session with the original task.';

/**
 * A lifecycle action a caller can request for an agent from the UI.
 * `force-resume` posts to the same `/start` endpoint as `start`/`resume`,
 * but with a body asking the hub for a best-effort resume of an
 * error-phase agent's interrupted harness session (see
 * RESUME_BEST_EFFORT_CONFIRM_MESSAGE).
 */
export type AgentLifecycleAction =
  | 'start'
  | 'stop'
  | 'suspend'
  | 'force-suspend'
  | 'resume'
  | 'delete'
  | 'force-resume';

/**
 * Builds the fetch RequestInit for POSTing an agent lifecycle action.
 * `force-resume` and `force-suspend` send a JSON body; every other action
 * (including the plain `start` and `suspend`) posts with no body, matching
 * the Hub's existing `/start`, `/stop`, and `/suspend` handlers.
 */
export function lifecycleActionRequestInit(action: AgentLifecycleAction): RequestInit {
  if (action === 'force-resume') {
    return {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ forceResume: true }),
    };
  }
  if (action === 'force-suspend') {
    return {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ force: true }),
    };
  }
  return { method: 'POST' };
}

/**
 * Telemetry event filter configuration.
 */
export interface TelemetryEventsConfig {
  include?: string[];
  exclude?: string[];
}

/**
 * Telemetry attribute redaction and hashing configuration.
 */
export interface TelemetryAttributesConfig {
  redact?: string[];
  hash?: string[];
}

/**
 * Telemetry sampling configuration.
 */
export interface TelemetrySamplingConfig {
  default?: number;
  rates?: Record<string, number>;
}

/**
 * Telemetry filter configuration (event filtering, attribute redaction, sampling).
 */
export interface TelemetryFilterConfig {
  enabled?: boolean;
  events?: TelemetryEventsConfig;
  attributes?: TelemetryAttributesConfig;
  sampling?: TelemetrySamplingConfig;
}

/**
 * Cloud OTLP export configuration.
 */
export interface TelemetryCloudConfig {
  enabled?: boolean;
  endpoint?: string;
  protocol?: string;
  provider?: string;
}

/**
 * Hub telemetry reporting configuration.
 */
export interface TelemetryHubConfig {
  enabled?: boolean;
  report_interval?: string;
}

/**
 * Local debug telemetry output configuration. Accepted but ignored: no
 * component reads these keys today (ptone/scion#4103).
 */
export interface TelemetryLocalConfig {
  enabled?: boolean;
  file?: string;
  console?: boolean;
}

/**
 * Top-level telemetry configuration for an agent.
 */
export interface TelemetryConfig {
  enabled?: boolean;
  cloud?: TelemetryCloudConfig;
  hub?: TelemetryHubConfig;
  /** Accepted but ignored: no component reads telemetry.local (ptone/scion#4103). */
  local?: TelemetryLocalConfig;
  filter?: TelemetryFilterConfig;
}

/**
 * Broker-reported Kubernetes pod identity for the current run, populated
 * server-side on single-agent GET for privileged viewers only (ptone/scion#3935).
 */
export interface AgentKubernetesIdentity {
  namespace?: string;
  serviceAccountName?: string;
  gcpServiceAccount?: string;
  metadataMode?: 'assign' | 'passthrough' | 'block';
}

/**
 * Broker-reported effective run limits (and, for privileged viewers on a
 * current Kubernetes run, the resolved Kubernetes pod identity) projected
 * onto single-agent GET responses from store.AgentEffectiveConfig.
 */
export interface AgentEffectiveConfig {
  maxTurns?: number;
  maxModelCalls?: number;
  maxDuration?: string;
  limitsClampedBy?: string[];
  kubernetesIdentity?: AgentKubernetesIdentity;
}

/**
 * The agent's inline config: every key of api.ScionConfig
 * (pkg/api/types.go), as the hub returns it in appliedConfig.inlineConfig
 * and accepts it in the agent PATCH body's `config` object.
 */
export interface AgentInlineConfig {
  harness?: string;
  harness_config?: string;
  default_harness_config?: string;
  config_dir?: string;
  env?: Record<string, string>;
  volumes?: AgentVolumeMount[];
  detached?: boolean | null;
  command_args?: string[];
  task_flag?: string;
  model?: string;
  thinking_level?: number | null;
  kubernetes?: Record<string, unknown>;
  auth_selectedType?: string;
  resources?: AgentResourceSpec;
  image?: string;
  services?: AgentServiceSpec[];
  mcp_servers?: Record<string, AgentMCPServerConfig>;
  max_turns?: number;
  max_model_calls?: number;
  max_duration?: string;
  hub?: { endpoint?: string };
  telemetry?: TelemetryConfig;
  clone_depth?: string;
  sparse_paths?: string[];
  secrets?: AgentRequiredSecret[];
  skills?: AgentSkillReference[];
  agent_instructions?: string;
  system_prompt?: string;
  user?: string;
  task?: string;
  branch?: string;
  explicit_workspace?: boolean;
  empty_per_agent_workspace?: boolean;
}

export interface AgentVolumeMount {
  source?: string;
  target: string;
  read_only?: boolean;
  type?: string;
  [key: string]: unknown;
}

export interface AgentResourceSpec {
  requests?: { cpu?: string; memory?: string };
  limits?: { cpu?: string; memory?: string };
  disk?: string;
}

export interface AgentServiceSpec {
  name: string;
  command: string[];
  restart?: string;
  env?: Record<string, string>;
  ready_check?: { type: string; target: string; timeout: string };
}

export type MCPTransport = 'stdio' | 'sse' | 'streamable-http';
export type MCPScope = 'global' | 'project';

export interface AgentMCPServerConfig {
  transport: string;
  command?: string;
  args?: string[];
  env?: Record<string, string>;
  url?: string;
  headers?: Record<string, string>;
  scope?: string;
  disabled?: boolean;
}

export interface AgentRequiredSecret {
  key: string;
  description?: string;
  type?: string;
  target?: string;
  alternative_env_keys?: string[];
}

export interface AgentSkillReference {
  uri: string;
  as?: string;
  optional?: boolean;
  scope?: string;
}

export type SupportLevel = 'no' | 'partial' | 'yes';

export interface CapabilityField {
  support: SupportLevel;
  reason?: string;
}

export interface HarnessAdvancedCapabilities {
  harness: string;
  limits: {
    max_turns: CapabilityField;
    max_model_calls: CapabilityField;
    max_duration: CapabilityField;
  };
  telemetry: {
    enabled: CapabilityField;
    native_emitter: CapabilityField;
  };
  prompts: {
    system_prompt: CapabilityField;
    agent_instructions: CapabilityField;
  };
  auth: {
    api_key: CapabilityField;
    auth_file: CapabilityField;
    oauth_token: CapabilityField;
    vertex_ai: CapabilityField;
    bedrock?: CapabilityField;
  };
  resume?: CapabilityField;
  mcp?: {
    stdio: CapabilityField;
    sse: CapabilityField;
    streamable_http: CapabilityField;
    project_scope: CapabilityField;
  };
}

/**
 * The agent's applied configuration (store.AgentAppliedConfig,
 * pkg/store/models.go): what the hub dispatches at the agent's next start.
 */
export interface AgentAppliedConfig {
  image?: string;
  harnessConfig?: string;
  harnessAuth?: string;
  env?: Record<string, string>;
  model?: string;
  thinkingLevel?: number | null;
  profile?: string;
  runtimeTarget?: string;
  task?: string;
  attach?: boolean;
  branch?: string;
  workspace?: string;
  gitClone?: Record<string, unknown>;
  templateId?: string;
  templateHash?: string;
  templateSourceUrl?: string;
  templateSourceCommit?: string;
  harnessConfigId?: string;
  harnessConfigHash?: string;
  harnessConfigSource?: string;
  /** The harness type the hub resolved at create; absent on older agents. */
  harness?: string;
  /** The model size alias the agent was created with; absent for an explicit model ID or no model. */
  modelSize?: AgentModelSize;
  creatorName?: string;
  hubAccessScopes?: string[];
  agentRole?: string;
  inlineConfig?: AgentInlineConfig;
  noAuth?: boolean;
  gcpIdentity?: GCPIdentityConfig;
  /** The agent's pinned container timezone (IANA name), if any. */
  explicitTimezone?: string;
  /** True when explicitTimezone was adopted from a TZ an older hub saved in env. */
  explicitTimezoneLegacy?: boolean;
  explicitTimezoneUnpinned?: boolean;
  /** The requester's explicit inputs, which reincarnate re-derives from. */
  createInputs?: {
    inlineConfig?: AgentInlineConfig;
    harnessConfig?: string;
    harnessAuth?: string;
    profile?: string;
    thinkingLevel?: number | null;
    noAuth?: boolean;
    branch?: string;
    workspace?: string;
  };
}

/** Edit tier of an agent field (pkg/hub/agent_config_mutability.go). */
export type AgentEditTier = 'T0' | 'T1' | 'T2' | 'T3' | 'TX';

/** What happens to an edit of a field in the agent's current phase. */
export type AgentEditDisposition = 'immediate' | 'now' | 'held' | 'reincarnate' | 'locked';

/** One field's entry in AgentEditability. */
export interface AgentFieldEditState {
  tier: AgentEditTier;
  disposition: AgentEditDisposition;
  sessionSensitive?: boolean;
  /** "session" for a session-sensitive field of a suspended agent. */
  note?: string;
  /** Clearing the field takes effect only at the next reincarnation. */
  clearNeedsReincarnate?: boolean;
  /**
   * On a count limit: the agent's broker cannot apply Unlimited (0), so the
   * hub refuses a change to it (unlimitedCountLimits capability).
   */
  unlimitedUnsupported?: boolean;
  /**
   * On config.resources: the agent's broker does not apply a partial
   * resources sub-field removal at a start (needs both clearedFields and
   * clearedResourceSubfields), so leaving out a stored sub-field while
   * keeping others takes effect only at the next reincarnation. A whole-key
   * clear (resources: null) is governed by clearNeedsReincarnate instead.
   */
  subfieldClearUnsupported?: boolean;
  /** Why a locked field is locked. */
  reason?: string;
}

/**
 * Edits the hub holds for an agent until a start or a reincarnation applies
 * them (ptone/scion#3976): the raw present-key PATCH object (a null means
 * clear at apply) with who saved it and when.
 */
export interface AgentPendingConfig {
  config?: Record<string, unknown>;
  agentRole?: string;
  gcp_identity?: GCPIdentityConfig;
  savedBy?: string;
  savedByName?: string;
  savedAt?: string;
  baseGeneration?: number;
  baseStateVersion?: number;
}

/** Per-field editability of an agent for the caller (GET /api/v1/agents/{id}). */
export interface AgentEditability {
  phase: string;
  /** Keyed by wire key: "config.<json key>" or the top-level PATCH key. */
  fields: Record<string, AgentFieldEditState>;
}

/**
 * The agent PATCH response's disposition: the wire keys whose value the
 * request changed, grouped by when each edit takes effect. An unchanged
 * echo is in no list, except gcp_identity, which is listed under applied
 * whenever the request records a service-account assignment, the current
 * account included.
 */
export interface AgentUpdateDisposition {
  /** Keys that take effect at the next container creation (or at once, for metadata). */
  applied: string[];
  /**
   * Reserved for config edits held while a container is live and applied at
   * the next container creation after the current run. Always empty until
   * ptone/scion#3976.
   */
  held: string[];
  /** Keys stored now that take effect only at the next reincarnation. */
  heldForReincarnate: string[];
}

/** Old-to-new scalar field change reported on a reincarnation plan. */
export interface ReincarnateFieldChange {
  old?: string;
  new?: string;
  reason?: string;
}

/** Old-to-new map key diff (names only) reported on a reincarnation plan. */
export interface ReincarnateKeyDiff {
  added?: string[];
  removed?: string[];
  changed?: string[];
}

/** One held edit that a reincarnation skipped, with the hub's reason. */
export interface PendingSkippedEdit {
  key: string;
  reason: string;
}

/** Request body for POST /api/v1/agents/{id}/reincarnate. */
export interface ReincarnateAgentRequest {
  handoff?: string;
  dryRun?: boolean;
  targetBroker?: string;
  forceMove?: boolean;
  serviceAccount?: string;
  gcpIdentity?: GCPIdentityConfig;
  applyPending?: boolean;
  role?: string;
  image?: string;
  model?: string;
  thinkingLevel?: number;
  harnessAuth?: string;
  harnessConfig?: string;
}

/** Old-to-new diff returned by dry-run and live reincarnate requests. */
export interface ReincarnationPlan {
  template?: ReincarnateFieldChange;
  image?: ReincarnateFieldChange;
  harnessConfig?: ReincarnateFieldChange;
  model?: ReincarnateFieldChange;
  envKeys?: ReincarnateKeyDiff;
  branch?: string;
  warnings?: string[];
  patched?: string[];
  role?: ReincarnateFieldChange;
  serviceAccount?: ReincarnateFieldChange;
  thinkingLevel?: ReincarnateFieldChange;
  harnessAuth?: ReincarnateFieldChange;
  homeReset?: boolean;
  harness?: ReincarnateFieldChange;
  harnessName?: string;
  pendingApplied?: string[];
  pendingSkipped?: PendingSkippedEdit[];
}

/** Response body for POST /api/v1/agents/{id}/reincarnate (200 dry run, 202 live). */
export interface ReincarnateAgentResponse {
  agentId: string;
  reincarnationId?: string;
  generation: number;
  state: string;
  plan?: ReincarnationPlan;
  sourceBrokerId?: string;
  targetBrokerId?: string;
  transferMode?: string;
}

/** A model alias (pkg/config KnownModelAliases). */
export type AgentModelSize = 'auto' | 'small' | 'medium' | 'large' | 'extra-large';

/** The principal an {@link AgentAuthority} cause names. */
export interface AgentAuthorityPrincipal {
  /** "user" or "agent". */
  kind: string;
  /** Set only for a reader who may read that principal. */
  id?: string;
  deleted: boolean;
}

/**
 * An agent's authority state (ptone/scion#2143). `orphaned` and `revoked`
 * agents are denied every request that needs their delegation.
 */
export interface AgentAuthority {
  /** "live", "orphaned", "revoked" or "unrecorded". */
  state: string;
  cause?: string;
  principal?: AgentAuthorityPrincipal;
  since?: string;
}

/**
 * Agent automatic suspension policy.
 */
export type AgentSuspendPolicy = 'auto' | 'never';

/**
 * Build provenance and capability tokens reported by an agent container's
 * sciontool on initial startup (ptone/scion#6858).
 */
export interface AgentReportedRuntime {
  imageVersion?: string;
  imageRevision?: string;
  sciontoolVersion?: string;
  capabilities?: string[];
}

/**
 * Agent information from the Hub API
 */
export interface Agent {
  id: string;
  name: string;
  projectId: string;
  project?: string;
  /** The project's slug, resolved by the hub like `project`. */
  projectSlug?: string;
  template: string;
  phase: AgentPhase;
  activity?: AgentActivity;
  /**
   * Why a suspended agent was suspended; absent when none is recorded (an
   * agent that is not suspended, or one suspended before reasons were
   * recorded). Unknown future values are possible.
   */
  suspendReason?: string;
  /**
   * Automatic suspension policy ("auto" or "never"). Absent on older hubs;
   * treated as "auto" when absent or when lifecycle.never_suspend is off.
   */
  suspendPolicy?: AgentSuspendPolicy;
  detail?: AgentDetail;
  taskSummary?: string;
  message?: string;
  /** The async launch view; absent when the agent never had one. */
  launch?: AgentLaunch;
  lastSeen?: string;
  lastActivityEvent?: string;
  /** When the current activity began while running; absent when not running. Set on single-agent GET. */
  activitySince?: string;
  /** Hub-computed earliest instant the agent becomes due for idle auto-suspend; absent when ineligible or blocked. Set on single-agent GET. */
  idleSuspendAt?: string;
  /** Resolved Hub-managed agent avatar assignment when Hub agent avatars are enabled; omitted when off or pack missing. */
  avatar?: ResolvedAgentAvatar | undefined;
  // Backend sends "created"/"updated"; legacy frontend code uses "createdAt"/"updatedAt".
  // Accept both so existing pages and new API responses both work.
  created?: string;
  updated?: string;
  createdAt?: string;
  updatedAt?: string;
  /** Soft-deletion timestamp when the agent has been deleted; Go zero-time or absent when live. */
  deletedAt?: string;
  harnessConfig?: string;
  harnessAuth?: string;
  resolvedHarness?: string;
  harnessCapabilities?: HarnessAdvancedCapabilities;
  /**
   * The resolved harness identifier (e.g. "claude", "gemini-cli", or a custom
   * harness name), used for custom harness badge lookup. Set on list items
   * (full and compact), the single-agent GET and SSE created/status events.
   */
  harness?: string;
  /**
   * The harness vendor (pkg/harness Vendor): the model vendor of a
   * single-vendor harness ("anthropic", "google", "openai", "xai", "meta"),
   * the harness name of a multi-vendor one ("opencode", "copilot",
   * "hermes"). Absent for a custom or unresolved harness. Set on list
   * items (full and compact), the single-agent GET and SSE created/status
   * events.
   */
  harnessVendor?: string;
  /**
   * The model size alias the agent was created with; absent when it has
   * none. An SSE status event sends '' to clear it, so a merged row can
   * hold ''. Test for truthiness, not presence.
   */
  modelSize?: AgentModelSize | '';
  runtimeBrokerId?: string;
  runtimeBrokerName?: string;
  /**
   * Read-only pinned placement of an agent on a Runtime Broker (the
   * runtime target it was pinned to and the Runtime Broker serving it).
   * Absent for an unpinned (profile-based) agent.
   */
  pinnedRuntimeTarget?: PinnedRuntimeTarget;
  _capabilities?: Capabilities;

  // Labels and annotations
  labels?: Record<string, string>;
  annotations?: Record<string, string>;

  // Configuration tab fields
  slug?: string;
  image?: string;
  runtime?: string;
  createdBy?: string;
  ownerId?: string;
  // The creator's display name. Set on compact list items, which carry no
  // appliedConfig; full items carry it as appliedConfig.creatorName.
  creatorName?: string;
  appliedConfig?: AgentAppliedConfig;
  effectiveConfig?: AgentEffectiveConfig;

  // Ordered ancestor chain [root, ..., parent]; last entry is the direct
  // parent (user or spawning agent). Drives the lineage graph view.
  ancestry?: string[];

  // Status tab fields (limits tracking)
  currentTurns?: number;
  currentModelCalls?: number;
  startedAt?: string;
  connectionState?: string;
  // Most recent completed reincarnation timestamp (single-agent GET and full-view list responses).
  lastReincarnatedAt?: string;

  // Startup provenance & non-fatal warnings reported for the active run (ptone/scion#6858)
  reportedRuntime?: AgentReportedRuntime;
  reportedImageDigest?: string;
  startupWarnings?: string[];

  // Cloud Logging capability (from hub)
  cloudLogging?: boolean;

  // Port forwarding
  exposedPorts?: ExposedPort[];

  // Messaging authorization scope
  messageMode?: MessageMode;
  _messageability?: AgentMessageability | AgentMessageabilityDetail;

  // Children agent IDs (populated by some API responses)
  childrenIds?: string[];

  // Backend-driven delete lifecycle (ptone/scion#2483 §2.2). The hub always
  // sends this key on REST agents and SSE status deltas; an explicit `null`
  // means no delete is active and must clear any earlier value.
  deletion?: DeletionInfo | null;

  // The agent's authority state, computed by the hub at read
  // (ptone/scion#2143): always on the single-agent GET, and on list items
  // when the request carries include=authority. Absent means unknown.
  authority?: AgentAuthority | null;

  // Ceiling-optional role scopes granted by the agent's role that its
  // delegation chain ceiling currently withholds from minted tokens.
  // Read-only, present on the single-agent GET only when non-empty.
  withheldScopes?: string[];

  // Computed by the hub: provisioned but never asked to run
  // (ptone/scion#2929). Absent means false.
  provisionedOnly?: boolean;

  // Per-field editability for the caller; set on the single-agent GET only.
  editability?: AgentEditability;
  // Edits the hub holds for the agent (ptone/scion#3976); absent when empty or
  // when hub.agent_edit_held is off.
  pendingConfig?: AgentPendingConfig | null;
  // Applied config with pendingConfig overlaid; set on GET ?view=edit only.
  effectiveNextRun?: AgentAppliedConfig;
  // Optimistic-concurrency version; send it back with a PATCH.
  stateVersion?: number;

  // Effective Track 2 trajectory capture policy for this agent's project.
  // Present on single-agent GET only when experiment tokenomics.trajectory_capture is on.
  trajectory_capture?: TrajectoryCapturePolicyStatus;

  // Container TZ the agent's next start gets and the rung that supplies it
  // ("" with source "none" when no TZ is sent). Set on single-agent GET and
  // PATCH responses only for callers who may view the agent's env (ptone/scion#2767).
  resolvedTimezone?: string;
  timezoneSource?: AgentTimezoneSource;
}

/** Rung of the agent TZ chain that supplied `resolvedTimezone` (pkg/hub/agent_tz.go). */
export type AgentTimezoneSource =
  | 'explicit'
  | 'legacy'
  | 'user'
  | 'project'
  | 'hub'
  | 'broker'
  | 'progeny'
  | 'hub-default'
  | 'none'
  | (string & Record<never, never>);

/** Track 2 trajectory capture policy values (pkg/telemetrycontract). */
export type TrajectoryCapturePolicy = 'full' | 'metadata_only' | 'off';

/** Effective Track 2 trajectory capture policy status from the Hub. */
export interface TrajectoryCapturePolicyStatus {
  policy: TrajectoryCapturePolicy | (string & Record<never, never>);
  enforced_by_hub: boolean;
}

/** `DeletionInfo.state` values the hub publishes (`finalizing` reads as `deleting`). */
export type DeletionState = 'deleting' | 'failed' | 'held';

/**
 * Failure or hold codes on a deletion (pkg/store/deletion_view.go). Kept
 * open-ended so an unknown future code still renders its `error` text.
 */
export type DeletionCode =
  | 'runtime_error'
  | 'conflict'
  | 'placement_conflict'
  | 'in_doubt'
  | 'abandoned'
  | 'revoke_failed'
  | 'finalize_failed'
  | 'runtime_unavailable'
  | 'capture_pending'
  | (string & Record<never, never>);

/**
 * The hub's computed delete view for an agent (Go `store.DeletionInfo`).
 * While `deleting`, the engine renews `leaseExpiresAt` about every 20s; a
 * view whose lease passes without renewal reads as `failed`/`abandoned`.
 *
 * `code`, `error` and `claim` are sent to platform admins only
 * (ptone/scion#3122). Every other caller, and every SSE delta, gets the
 * generic view without them: same state, stage and timestamps.
 */
export interface DeletionInfo {
  state: DeletionState;
  code?: DeletionCode;
  error?: string;
  soft: boolean;
  claim?: number;
  startedAt: string;
  /** Set while `deleting`. */
  leaseExpiresAt?: string;
  /** Set on `failed`, except `in_doubt` and finalizing rows. */
  expiresAt?: string;
  /**
   * `finalizing` when the hub row's stored state is finalizing (teardown
   * has run; finalize is running or was interrupted), on both the deleting
   * and the failed view; absent otherwise. Such a row never expires from
   * view and blocks start until a retry or force (design note D4).
   */
  stage?: DeletionStage;
  /**
   * True when `state === 'held'` and the caller holds
   * `project.trajectory.force_delete` on the agent's project (ptone/scion#10611).
   */
  canForceDelete?: boolean;
}

/** `DeletionInfo.stage` values (open-ended for forward compatibility). */
export type DeletionStage = 'finalizing' | (string & Record<never, never>);

/**
 * The job keys the frontend reads from a template's agentConfig: the hub's
 * read-only snapshot of the template's own scion-agent.yaml (keys in
 * scion-agent.yaml spelling). The hub reads a template's job keys from it
 * (ptone/scion#4222). Partial subset of the Go `api.ScionConfig`.
 */
export interface TemplateAgentConfig {
  model?: string;
  thinking_level?: number | null;
  message_mode?: MessageMode;
}

/**
 * Per-template default overrides stored in Project Settings (`templateOverrides`, ptone/scion#7880).
 * Empty/null fields inherit from lower precedence tiers (project-wide default, template, hub).
 */
export interface ProjectTemplateOverride {
  harnessConfig?: string | undefined;
  model?: string | undefined;
  thinkingLevel?: number | null | undefined;
}

/**
 * Template information from the Hub API
 */
export interface Template {
  id: string;
  name: string;
  slug: string;
  displayName?: string;
  description?: string;
  harness: string;
  defaultHarnessConfig?: string;
  status: string;
  scope: string;
  scopeId?: string;
  contentHash?: string;
  /** URL the template was imported from, when it was imported. */
  sourceUrl?: string;
  /** Full 40-char git commit SHA the template files were imported from. */
  sourceCommit?: string;
  files?: TemplateFileInfo[];
  /** Read-only snapshot of the template's own scion-agent.yaml; see TemplateAgentConfig. */
  agentConfig?: TemplateAgentConfig;
  /** Preview of the template's optional declared avatar, populated on GET /api/v1/templates/{id}. */
  avatarPreview?: {
    mode: 'portrait' | 'pack_ref';
    resolved?: ResolvedAgentAvatar;
    manifest?: unknown;
    warnings?: string[];
    hubOff?: boolean;
  };
  /** Creation and last-update times, as the hub sends them. */
  created?: string;
  updated?: string;
  /** Older names for created / updated; kept optional for compatibility. */
  createdAt?: string;
  updatedAt?: string;
  _capabilities?: Capabilities;
}

export interface TemplateFileInfo {
  path: string;
  size: number;
  hash: string;
  mode?: string;
}

export interface HarnessConfigData {
  harness?: string;
  image?: string;
  user?: string;
  model?: string;
  args?: string[];
  env?: Record<string, string>;
}

export interface HarnessConfig {
  id: string;
  name: string;
  slug: string;
  displayName?: string;
  description?: string;
  harness: string;
  config?: HarnessConfigData;
  status: string;
  scope: string;
  scopeId?: string;
  contentHash?: string;
  sourceUrl?: string;
  /** Full 40-char git commit SHA the harness config files were imported from. */
  sourceCommit?: string;
  files?: TemplateFileInfo[];
  imageStatus?: string;
  imageStatusCheckedAt?: string;
  /**
   * Image the hub's image-build executor last built for this harness-config
   * (ptone/scion#4219). Operational state, not derived from config.yaml;
   * when set it is the image to show and check, in place of config.image.
   */
  builtImage?: string;
  /** Canonical package-relative path of a validated global package badge logo. */
  badgeLogoPath?: string;
  created?: string;
  updated?: string;
  _capabilities?: Capabilities;
}

/**
 * Runtime Broker status enumeration
 */
/**
 * Scope for environment variables and secrets
 */
export type ResourceScope = 'user' | 'project' | 'runtime_broker' | 'hub' | 'agent';

/**
 * Injection mode for environment variables
 */
export type InjectionMode = 'always' | 'as_needed';

/**
 * Environment variable from the Hub API (GET /api/v1/env)
 */
export interface EnvVar {
  id: string;
  key: string;
  value: string;
  scope: ResourceScope;
  scopeId: string;
  description?: string;
  sensitive: boolean;
  injectionMode: InjectionMode;
  secret: boolean;
  allowProgeny?: boolean;
  created: string;
  updated: string;
  createdBy?: string;
}

/**
 * Secret type enumeration
 */
export type SecretType = 'environment' | 'file' | 'on_demand';

/**
 * Secret metadata from the Hub API (GET /api/v1/secrets)
 * Note: secret values are never returned from the API
 */
export interface Secret {
  id: string;
  key: string;
  type: SecretType;
  target?: string;
  scope: ResourceScope;
  scopeId: string;
  description?: string;
  injectionMode?: InjectionMode;
  allowProgeny?: boolean;
  version: number;
  secretRef?: string;
  created: string;
  updated: string;
  createdBy?: string;
  updatedBy?: string;
}

/**
 * Agent-scoped secret supplied at agent creation time (behind hub.agent_secrets).
 * Mirrors hub.AgentSecretInput in pkg/hub/agent_create_secrets.go.
 */
export interface AgentSecretInput {
  key: string;
  value: string;
  encoding?: 'raw' | 'base64';
  type?: SecretType;
  target?: string;
  injectionMode?: InjectionMode;
  description?: string;
}

/**
 * Shared directory for a project (project-level shared filesystem between agents)
 */
export interface SharedDir {
  name: string;
  read_only?: boolean;
  in_workspace?: boolean;
  /**
   * Container path agents mount the dir at, computed by the hub's layout
   * authority. Present in GET /projects/{id}/shared-dirs responses only.
   */
  target?: string;
}

export type BrokerStatus = 'online' | 'offline' | 'degraded';

/**
 * Capabilities advertised by a Runtime Broker
 */
export interface BrokerCapabilities {
  webPty: boolean;
  sync: boolean;
  attach: boolean;
}

/** Stored descriptor of a Runtime Broker's single runtime target. */
export interface RuntimeTargetDescriptor {
  id: string;
  type: string;
  displayName?: string;
}

/**
 * The publishable configuration a Runtime Broker instance last
 * reported (Go `api.RuntimeTargetPresentation`, the frozen FC4-a
 * "published" set). It is read-only, shown as the instance's defaults for
 * new agents: not the configuration of any agent and not a check of cluster
 * permissions. Fields FC4-a never publishes (kubeconfig context, service
 * account policy, volume sources, secret targets, env values) have no field
 * here; a client must render only the fields named below.
 */
export interface RuntimeTargetPresentation {
  schemaVersion: number;
  key: string;
  name: string;
  target?: PresentedTarget;
  agentDefaults?: PresentedAgentDefaults;
}

/** The publishable part of an instance's runtime_target. */
export interface PresentedTarget {
  type: string;
  displayName?: string;
  namespace?: string;
  region?: string;
  gke?: boolean;
  priorityClassName?: string;
  sharedDirStorageClass?: string;
  sharedDirSize?: string;
  /** Tri-state: absent (or null) = unset; true and false are distinct. */
  safeToEvict?: boolean | null;
  sharedDirStorageBackend?: string;
  sharedDirStorageBackends?: Record<string, string>;
  homeStorageBackend?: string;
  /**
   * Kubernetes placement defaults (ptone/scion#5085). Optional: a Hub that
   * does not publish them sends none, and the card then shows no
   * Placement group.
   */
  nodeSelector?: Record<string, string>;
  tolerations?: PresentedToleration[];
  runtimeClassName?: string;
  /**
   * True only when the instance reports placement. Absent or false means
   * "not reported" (an older instance), not "no placement".
   */
  placementReported?: boolean;
}

/**
 * One Kubernetes toleration as presented. Only these four fields are ever
 * rendered; any other key on the object is ignored.
 */
export interface PresentedToleration {
  key?: string;
  /** "Equal" or "Exists"; empty means Equal. */
  operator?: string;
  /** Empty for Exists. */
  value?: string;
  /** NoSchedule, PreferNoSchedule, NoExecute, or empty for any effect. */
  effect?: string;
}

/** Resource quantities as the Hub sends them (Go `api.ResourceSpec`). */
export interface PresentedResourceSpec {
  requests?: { cpu?: string; memory?: string };
  limits?: { cpu?: string; memory?: string };
  disk?: string;
}

/** A volume mount's mount target, read-only flag and kind (never its source). */
export interface PresentedVolume {
  target: string;
  readOnly?: boolean;
  type?: string;
}

/** A secret declaration's key, kind and description (never a value or target). */
export interface PresentedSecretDecl {
  key: string;
  type?: string;
  description?: string;
}

/** One harness override; its environment is published as variable names only. */
export interface PresentedHarnessOverride {
  image?: string;
  imagePullPolicy?: string;
  authSelectedType?: string;
  user?: string;
  envKeys?: string[];
  volumes?: PresentedVolume[];
  resources?: PresentedResourceSpec;
}

/** The publishable part of an instance's agent_defaults. */
export interface PresentedAgentDefaults {
  defaultHarnessConfig?: string;
  imageRegistry?: string;
  cloneDepth?: string;
  sparsePaths?: string[];
  resources?: PresentedResourceSpec;
  volumes?: PresentedVolume[];
  secrets?: PresentedSecretDecl[];
  harnessOverrides?: Record<string, PresentedHarnessOverride>;
}

/** Read-only view of an agent's pinned placement (Hub `pinnedRuntimeTarget`). */
export interface PinnedRuntimeTarget {
  id: string;
  type: string;
  runtimeBrokerId: string;
}

/**
 * Runtime Broker information from the Hub API
 */
export interface RuntimeBroker {
  id: string;
  name: string;
  slug: string;
  version: string;
  status: BrokerStatus;
  connectionState: string;
  lastHeartbeat: string;
  capabilities?: BrokerCapabilities;
  /** Descriptor of the Runtime Broker's single runtime target. */
  runtimeTarget?: RuntimeTargetDescriptor;
  /** What the Runtime Broker instance last reported; absent when none was. */
  runtimeTargetPresentation?: RuntimeTargetPresentation;
  /** When the Hub last saw runtimeTargetPresentation ("as reported at"). */
  runtimeTargetPresentationObservedAt?: string;
  /**
   * True when the broker runs in the process that answered the request
   * (this server's co-located broker or one of its hosted instances).
   * Read-only and display-only; absent otherwise.
   */
  hostedByThisServer?: boolean;
  /**
   * The broker's version against the fleet hub version, compared by the
   * hub: match, mismatch or unknown. Absent for a plugin record or from an
   * older hub (shown as unknown).
   */
  versionStatus?: 'match' | 'mismatch' | 'unknown';
  autoProvide: boolean;
  /** Whether a hub administrator explicitly registered or approved this broker as admin-managed (ptone/scion#7829). */
  adminManaged?: boolean;
  /** Whether this broker is eligible for placement and attachment under broker_policy.admin_managed_only (true when the policy is off). */
  policyEligible?: boolean;
  endpoint?: string;
  labels?: Record<string, string>;
  createdBy?: string;
  createdByName?: string;
  /** Configured GCP host service account (Go JSON tag is snake_case). */
  gcp_host_service_account_email?: string;
  /** Configured GCP host project (read in snake_case; PATCH takes camelCase). */
  gcp_host_project_id?: string;
  /** Creation and last-update times, as the hub sends them. */
  created?: string;
  updated?: string;
  /** Older names for created / updated; read as a fallback. */
  createdAt?: string;
  updatedAt?: string;
  _capabilities?: Capabilities;
  /**
   * The broker's effective max_agents_per_broker ceiling (ptone/scion#2061
   * P2.2, design.md §5.6, §5.9). Mirrors Go
   * RuntimeBrokerWithCapabilities.AgentLimit (pkg/hub/response_types.go)
   * exactly — hand-written since there is no Go->TS generator (design.md
   * §6). Absent when unlimited, or when resolution didn't run or failed;
   * never 0 (a non-positive effective limit means unlimited).
   */
  agentLimit?: number;
  /**
   * The number of active max_agents_per_broker reservations held by this
   * broker. Absent only when resolution didn't run or failed. Unlike
   * agentLimit, it is still present (possibly non-zero) when the broker is
   * unlimited — agentLimit's absence there means "no cap", not "no count".
   */
  agentCount?: number;
  /**
   * The precedence step that produced agentLimit: "broker" | "entitlement" |
   * "hub_default" | "unlimited" | "not_enforced". This names the step, not
   * whether the result is a cap: when the effective limit is <= 0
   * (unlimited), agentLimit is absent but agentLimitSource is still
   * whichever step produced it ("broker" for a settings.maxAgents=0
   * override, "entitlement"/"hub_default" for a 0 binding or default).
   * "unlimited" itself means no limit definition or no quota service is
   * configured hub-wide — in that case resolution does not count either,
   * and all three fields (agentLimit/agentCount/agentLimitSource) are
   * absent together.
   *
   * "not_enforced" (design.md Amendment A1) means the P1b enforcement
   * switch is off: agentLimit keeps whatever the precedence steps resolved
   * (a cap, or absent when that resolves to unlimited, exactly as above),
   * but the value is informational only — it is not currently applied.
   * Renderers must show this visibly, not only in a tooltip.
   */
  agentLimitSource?: string;
  /**
   * Host identity state of a co-located broker: the configured GCP host
   * service account compared with the identity the host reports. Mirrors Go
   * store.HostIdentityStatus. observedEmail and observedAt are present only
   * for callers allowed to update the broker.
   */
  hostIdentity?: BrokerHostIdentity;
  /**
   * Where the broker places project storage, as it last reported it.
   * Mirrors Go api.BrokerWorkspaceStorage (pkg/api/workspace_storage.go).
   * Absent when the broker never reported it (an older broker).
   */
  workspaceStorage?: BrokerWorkspaceStorage;
}

/** Mirrors Go api.BrokerWorkspaceStorage (pkg/api/workspace_storage.go). */
export interface BrokerWorkspaceStorage {
  /** local, nfs, cloudrun-volume or gke-shared-volume. */
  backend: string;
  /** Set only for the nfs backend with a valid share. */
  nfs?: BrokerNFSWorkspaceStorage;
  /** Set only for the volume backends. */
  volume?: BrokerVolumeWorkspaceStorage;
  /** Where shared dirs are placed when that differs from backend; empty means with the workspace. */
  sharedDirs?: string;
  /** Where agent homes are placed: local or nfs; empty when the broker predates the field. */
  homes?: string;
}

/** Mirrors Go api.BrokerNFSWorkspaceStorage. */
export interface BrokerNFSWorkspaceStorage {
  server: string;
  export: string;
  subPathRoot: string;
  healthy: boolean;
  exportId?: string;
}

/** Mirrors Go api.BrokerVolumeWorkspaceStorage. */
export interface BrokerVolumeWorkspaceStorage {
  claimName?: string;
  subPathRoot: string;
}

/** Mirrors Go store.HostIdentityStatus (pkg/store/models.go). */
export interface BrokerHostIdentity {
  state:
    | 'unobserved'
    | 'unknown'
    | 'unset_detected'
    | 'match'
    | 'mismatch'
    | 'pinned_absent'
    | 'none';
  observedEmail?: string;
  observedAt?: string;
}

/**
 * General per-broker settings document (ptone/scion#2061 P2,
 * ptone/scion#2177). Mirrors the Go store.BrokerSettings JSON tags exactly
 * (pkg/store/models.go) — hand-written since there is no Go->TS generator
 * (design.md §6). undefined/absent means "inherit" (fall through to the
 * entitlement engine / hub-wide default); 0 means unlimited.
 */
export interface BrokerSettings {
  maxAgents?: number;
  kubernetesServiceAccountMappings?: Record<string, string>;
}

/**
 * The resolved value of one broker-settings key plus the precedence step
 * that produced it (design.md §5.2, §5.9). Mirrors Go EffectiveSetting
 * (pkg/hub/broker_settings_handlers.go).
 */
export interface EffectiveSetting {
  /** null only when resolution errored outright; source is then "" too.
   * Every other outcome, including "no quota configured" (source
   * "unlimited"), is a concrete number (0 = unlimited). */
  value: number | null;
  /** "broker" | "entitlement" | "hub_default" | "unlimited" | "not_enforced" | "" */
  source: string;
  /** Current active-reservation count for this key, the same value Reserve
   * counts against (shared via brokerCapacity, AC-P2-9/AC-P2-10). Omitted
   * when resolution failed or the key isn't quota-backed. */
  count?: number;
  /** What value/source would apply if this key's own broker override were
   * cleared (the entitlement engine: bindings, then the hub-wide default).
   * Populated in every state, including while an override is active, so the
   * UI can label "Use hub default (N)" correctly at exactly the moment an
   * admin is deciding whether to clear it. */
  inherited: InheritedSetting;
}

/**
 * EffectiveSetting.inherited's shape (design.md §5.6, review round 2 R2).
 * Mirrors Go InheritedSetting (pkg/hub/broker_settings_handlers.go).
 */
export interface InheritedSetting {
  /** null only when resolution errored; source is then "" too. */
  value: number | null;
  /** "entitlement" | "hub_default" | "unlimited" | "" */
  source: string;
}

/**
 * GET/PUT /api/v1/runtime-brokers/{id}/settings response (design.md §5.4).
 * Mirrors Go BrokerSettingsResponse (pkg/hub/broker_settings_handlers.go).
 */
export interface BrokerSettingsResponse {
  brokerId: string;
  /** Stored values only; a key absent here means "inherit". */
  settings: BrokerSettings;
  effective: {
    maxAgents: EffectiveSetting;
  };
  /** Optimistic concurrency revision; 0 when the broker has no settings row. */
  revision: number;
  updatedBy?: string;
  /** Absent when the broker has no settings row yet. */
  updated?: string;
  /** Per-key write permission for the caller. */
  _capabilities: {
    update: boolean;
    keys?: {
      maxAgents?: boolean;
      kubernetesServiceAccountMappings?: boolean;
    };
  };
}

// ---------------------------------------------------------------------------
// Messages (inbox)
// ---------------------------------------------------------------------------

/**
 * Message from the Hub API (GET /api/v1/messages or GET /api/v1/agents/{id}/messages)
 */
export interface Message {
  id: string;
  projectId: string;
  sender: string;
  senderId: string;
  recipient: string;
  recipientId: string;
  msg: string;
  /** True when `msg` is a server-truncated preview (e.g. `/interagent` list mode). */
  msgTruncated?: boolean;
  type: string;
  urgent?: boolean;
  broadcasted?: boolean;
  read?: boolean;
  agentId: string;
  createdAt: string;
  /** Channel the message was sent through (e.g. "web", "discord"). Phase 0 addition. */
  channel?: string;
  /** Group identifier for related messages. */
  groupId?: string;
  /** Dispatch state: "pending", "dispatched", or "failed". */
  dispatchState?: string;
  /** Reason for dispatch failure, if any. */
  dispatchFailureReason?: string;
  /**
   * Machine-readable dispatch failure code, e.g. "agent_unreachable"
   * (nc-delivery-unreachable). Only present on rows returned by the chat v2
   * send response; history rows fall back to matching the reason prefix.
   */
  dispatchFailureCode?: string;
  /** File attachment paths. */
  attachments?: string[];
  /** Arbitrary metadata attached to the message. */
  metadata?: Record<string, unknown>;
  /** Server-derived sender project ID for cross-project provenance. */
  senderProjectId?: string;
  /** Server-derived recipient project ID for cross-project provenance. */
  recipientProjectId?: string;
  /**
   * The user who authorized a message sent with an agent delegated
   * credential (.design/agent-delegation.md §14.5). The sender is still the
   * agent. Absent on every other message.
   */
  authorizingUserId?: string;
  /** The delegation grant of a message sent with an agent delegated credential. */
  delegationGrantId?: string;
  /**
   * Decision prompt decisions (messageType "decision-prompt"). Present only while
   * the web.decisions experiment is on: from the history side map
   * messageDecisions or inline on the live chat.message event.
   */
  decisions?: DecisionView[];
  /** The prompt's intro without the hub's markdown fallback. */
  decisionIntro?: string;
  /** "single" for one decision, "set" for 2 or more (one submit answers all). */
  answerMode?: DecisionAnswerMode;
  /** One-click answer carried by a "decision-response" message. */
  decisionResponse?: DecisionResponseView;
  /** Set submit carried by a "decision-response" message. */
  decisionResponseSet?: DecisionResponseSetView;
  /** Canonical conversation UUID, used for conversation-scoped routes such as reactions. */
  conversationId?: string;
  /** Aggregated emoji reactions on this message (present when web.chat_reactions is enabled and >=1 reaction exists). */
  reactions?: MessageReactions;
}

// ---------------------------------------------------------------------------
// Chat Reactions (mirror of pkg/store/models.go MessageReactions)
// ---------------------------------------------------------------------------

/** One actor who added an emoji reaction to a message. */
export interface ReactionActorView {
  kind: string;
  id: string;
  name: string;
  reactedAt: string;
  source?: string;
}

/** Aggregated state for one emoji on a message. */
export interface ReactionSummary {
  emoji: string;
  name: string;
  count: number;
  mine?: boolean;
  actors: ReactionActorView[];
}

/** Per-message reactions summary and monotonic revision. */
export interface MessageReactions {
  rev: number;
  items: ReactionSummary[];
}

// ---------------------------------------------------------------------------
// Decisions (mirror of pkg/hub/decisions_view.go)
// ---------------------------------------------------------------------------

export type DecisionAnswerMode = 'single' | 'set';

/** One option of a decision (pkg/messages Choice). */
export interface ChoiceOption {
  id: string;
  label: string;
  /** Inline markdown. */
  description?: string;
}

/** Optional free-form Other option of a decision (pkg/messages OtherOption). */
export interface OtherOption {
  label: string;
  /** Inline markdown. */
  description?: string;
  placeholder?: string;
}

/** The version that replaced a decision. */
export interface DecisionReplacedBy {
  rowId: string;
  messageId: string;
  version: number;
  at: string;
}

/** When, why, and by which agent a decision was withdrawn (DecisionWithdrawn). */
export interface DecisionWithdrawn {
  at: string;
  reason?: string;
  byName: string;
}

/** When, why, and by which user a decision was dismissed (DecisionDismissed). */
export interface DecisionDismissed {
  at: string;
  byUserId?: string;
  byName: string;
  reason?: string;
  surface: string;
  responseMessageId: string;
}

/** An answer as clients see it (AnswerView). */
export interface AnswerView {
  choiceId: string;
  label: string;
  otherText?: string;
  comment?: string;
  answeredByUserId?: string;
  answeredByName?: string;
  answeredByEmail?: string;
  /** "direct" or "agent_interpreted". */
  provenance: string;
  /** "answer", "confirm", "override", or "dismiss". */
  outcome?: string;
  dismissReason?: string;
  interpretedByAgentId?: string;
  sourceMessageId?: string;
  surface: string;
  responseMessageId: string;
  batchId?: string;
  matchedDefault?: boolean;
  previousChoiceLabel?: string;
  previousOtherText?: string;
  at: string;
}

export type DecisionAnswerView = AnswerView;

/** One version of a decision as clients see it (DecisionView). */
export interface DecisionView {
  rowId: string;
  messageId: string;
  key: string;
  ref: string;
  version: number;
  /** "pending", "decided", "replaced", "withdrawn", or "dismissed". */
  status: 'pending' | 'decided' | 'replaced' | 'withdrawn' | 'dismissed' | (string & {});
  askerAgentId: string;
  askerAgentName: string;
  /** Markdown. */
  question: string;
  defaultChoiceId?: string;
  choices: ChoiceOption[];
  other?: OtherOption;
  replacedBy?: DecisionReplacedBy;
  withdrawn?: DecisionWithdrawn;
  dismissed?: DecisionDismissed;
  /** Hub-computed RFC3339 timestamp when this decision reaches the dismiss minimum age. */
  dismissAvailableAt?: string;
  /** The effective answer; absent while pending, withdrawn, or dismissed. */
  decision?: AnswerView;
}

/** What a decision-response row of a one-click answer carries. */
export interface DecisionResponseView {
  rowId: string;
  ref: string;
  key: string;
  version: number;
  question: string;
  choiceId: string;
  label: string;
  otherText?: string;
  comment?: string;
  provenance: string;
  /** "answer", "confirm", "override", or "dismiss". */
  outcome?: string;
  dismissReason?: string;
  answeredByUserId?: string;
  answeredByName?: string;
  interpretedByAgentId?: string;
  promptMessageId: string;
  sourceMessageId?: string;
  previousChoiceLabel?: string;
  previousOtherText?: string;
}

/** One answer of a DecisionResponseSetView. */
export interface DecisionResponseSetAnswer {
  rowId: string;
  ref: string;
  key: string;
  version: number;
  question: string;
  choiceId: string;
  label: string;
  otherText?: string;
  provenance: string;
  outcome: string;
  dismissReason?: string;
  matchedDefault: boolean;
  answeredByUserId?: string;
  answeredByName?: string;
  interpretedByAgentId?: string;
  sourceMessageId?: string;
  promptMessageId?: string;
  previousChoiceLabel?: string;
  previousOtherText?: string;
}

/** What the decision-response row of a set submit carries, in position order. */
export interface DecisionResponseSetView {
  promptMessageId?: string;
  batchId: string;
  comment?: string;
  answers: DecisionResponseSetAnswer[];
}

/** Payload of the chat.decision.updated SSE event. */
export interface DecisionUpdatedEvent {
  decision: DecisionView;
  messageId: string;
  threadId: string;
}

// ---------------------------------------------------------------------------
// Notifications
// ---------------------------------------------------------------------------

/**
 * Notification from the Hub API (GET /api/v1/notifications)
 */
export interface Notification {
  id: string;
  subscriptionId: string;
  agentId: string;
  projectId: string;
  subscriberType: string;
  subscriberId: string;
  status: string;
  message: string;
  dispatched: boolean;
  acknowledged: boolean;
  createdAt: string;
  /** What produced the notification (for example "artifact_grant"); absent when not classified. */
  kind?: string;
  /** The kind of thing the notification is about (for example "artifact"); absent otherwise. */
  resourceType?: string;
  /** The id of the thing the notification is about; absent otherwise. */
  resourceId?: string;
  /**
   * Text another principal wrote, kept apart from `message`: for an
   * "artifact_review_summary" or "artifact_review_mention" row, the start of
   * the reviewer's summary note or comment. Render it as plain text only;
   * absent for other kinds.
   */
  excerpt?: string;
  /** Optional artifact version sequence for deep-linking (e.g. /v/{seq}). */
  versionSeq?: number;
  /** Optional 1-based CriticMarkup comment index for #comment-{index} anchors. */
  commentIndex?: number;
}

// ---------------------------------------------------------------------------
// Notification Subscriptions
// ---------------------------------------------------------------------------

/**
 * Subscription scope — watch a single agent or an entire project.
 */
export type SubscriptionScope = 'agent' | 'project';

/**
 * Notification subscription from the Hub API
 * (GET /api/v1/notifications/subscriptions)
 */
export interface Subscription {
  id: string;
  scope: SubscriptionScope;
  agentId?: string;
  agentSlug?: string;
  subscriberType: string;
  subscriberId: string;
  projectId: string;
  triggerActivities: string[];
  createdAt: string;
  createdBy: string;
}

// ---------------------------------------------------------------------------
// Access control capabilities
// ---------------------------------------------------------------------------

/**
 * Capabilities attached to API resource responses.
 * Each resource includes `_capabilities: { actions: [...] }` describing
 * what the current user is allowed to do with that resource.
 */
export interface Capabilities {
  actions: string[];
  /**
   * Project self-leave (ptone/scion#7494): on a project's `_capabilities`
   * only, and only while the hub's project-self-leave experiment is on.
   * True when a leave would remove at least one of the caller's direct
   * bindings. Absent means the action is not offered.
   */
  canLeave?: boolean;
  /**
   * Why a leave is blocked, when `canLeave` is false: a {@link LeaveBlockedReason}
   * (an unknown value is treated as no reason).
   */
  leaveBlockedReason?: string;
}

/** Values of `leaveBlockedReason` on project and membership capabilities. */
export type LeaveBlockedReason = 'last_owner' | 'group_derived';

/**
 * Membership-specific capabilities returned in the project members API
 * `_capabilities` field. Provides granular boolean flags indicating which
 * tiers of project membership the current user can manage.
 */
export interface MembershipCapabilities {
  canManageMembers: boolean;
  canManageAdmins: boolean;
  canManageOwners: boolean;
  canTransfer: boolean;
  actions: string[];
  /**
   * Per-operation membership capabilities (ptone/scion#2964). Optional for
   * compatibility with older servers: when absent, each falls back to tier
   * authority (`canManageMembers || canManageAdmins || canManageOwners`).
   */
  canAddMembers?: boolean;
  canEditMembers?: boolean;
  canRemoveMembers?: boolean;
  /**
   * Whether the actor may grant custom project roles
   * (ptone/scion#2529). Decided server-side by the same authority function
   * the members PUT uses; the UI never infers it from owner authority.
   * Optional: absent means false.
   */
  canManageCustomRoles?: boolean;
  /**
   * Whether the actor may remove custom project roles (role_binding.delete).
   * Optional: when absent, falls back to `canManageCustomRoles`.
   */
  canRemoveCustomRoles?: boolean;
  /** Project self-leave; same meaning as on {@link Capabilities}. */
  canLeave?: boolean;
  /** Why a leave is blocked; same meaning as on {@link Capabilities}. */
  leaveBlockedReason?: string;
}

/**
 * One project-scope role binding as returned by the project members API,
 * enriched with role and display names.
 */
export interface ProjectMemberBinding {
  id: string;
  roleDefinitionId: string;
  roleName: string;
  principalType: string;
  principalId: string;
  principalDisplayName?: string;
  scopeType: string;
  scopeId: string;
  createdAt: string;
  notBefore?: string;
  expiresAt?: string;
  /** 'direct' for direct bindings, otherwise the group it is inherited through. */
  source: string;
  sourceGroupName?: string;
  /** 'builtin' (owner/admin/member) or 'custom'. */
  roleKind?: 'builtin' | 'custom';
}

/**
 * One principal's project membership: the item type of
 * `GET /api/v1/projects/{id}/members?groupBy=principal` and the body of
 * `PUT /api/v1/projects/{id}/members/principals/{type}/{id}`.
 */
export interface ProjectMemberGroup {
  principalType: string;
  principalId: string;
  principalDisplayName?: string;
  /** User account status ('active', 'invited', 'suspended') for user principals. */
  principalStatus?: string;
  /** The built-in membership role name, or '' when the principal holds none. */
  builtInRoleName: string;
  /** Built-in binding first, then custom bindings by role name. */
  bindings: ProjectMemberBinding[];
  /** PUT responses only. */
  changed?: boolean;
}

/**
 * A project-scoped role the members dialog can offer, from
 * `GET /api/v1/projects/{id}/members/assignable-roles`. `grantable` is the
 * members PUT's decision for newly creating the role on a principal that
 * does not hold it (principal-agnostic, op=add).
 */
export interface AssignableProjectRole {
  id: string;
  name: string;
  description: string;
  roleKind: 'builtin' | 'custom';
  grantable: boolean;
  /** Empty when grantable; otherwise the PUT's refusal reason. */
  reason: string;
  denialCode?: string;
  details?: Record<string, unknown>;
}

/**
 * Check whether a capability set permits a specific action.
 * Returns false (fail-closed) when capabilities are undefined.
 */
export function can(capabilities: Capabilities | undefined, action: string): boolean {
  if (!capabilities) return false;
  return capabilities.actions.includes(action);
}

/**
 * Whether the viewer may run agent lifecycle actions (start, stop, suspend,
 * restart, restore).
 *
 * These are authorized server-side by `authorizeAgentLifecycle` with the
 * `agent.lifecycle` permission (ActionLifecycle). Project owners/admins hold
 * it for every agent in the project; other users get it on agents they own or
 * spawned. It is deliberately separate from `attach`, which gates terminal /
 * exec / env access and is NOT granted to owners/admins on other members'
 * agents, because those agents run with their owner's secrets
 * (miller79/scion#88).
 */
export function canLifecycle(capabilities: Capabilities | undefined): boolean {
  return can(capabilities, 'lifecycle');
}

/**
 * Whether the viewer may offer the message composer for an agent. Messaging is
 * authorized server-side by `authorizeAgentMessage` (a scope-level axis with no
 * per-agent capability), so the UI uses per-agent management capability as the
 * proxy: `lifecycle` (owners/admins and the agent's creator) or `attach`.
 * `_messageability` remains the authoritative per-agent signal where present.
 */
export function canMessageAgent(capabilities: Capabilities | undefined): boolean {
  return can(capabilities, 'lifecycle') || can(capabilities, 'attach');
}

/**
 * Check whether a capability set permits any of the given actions.
 * Returns false (fail-closed) when capabilities are undefined.
 */
export function canAny(capabilities: Capabilities | undefined, ...actions: string[]): boolean {
  if (!capabilities) return false;
  return actions.some((a) => capabilities.actions.includes(a));
}

/**
 * Generic wrapper for paginated list responses from the Hub API.
 *
 * Note: The Hub API returns list responses with named keys (e.g., `agents`,
 * `projects`) rather than a generic `items` key. This type is provided as a
 * convenience for new code. Existing components that parse `data.agents` etc.
 * continue to work — the important part is that each item now carries
 * `_capabilities` and the response includes scope-level capabilities.
 */
export interface ListResponse<T> {
  items: T[];
  _capabilities?: Capabilities;
  nextCursor?: string;
  totalCount?: number;
}

// ---------------------------------------------------------------------------
// GCP Identity types
// ---------------------------------------------------------------------------

export type GCPVerificationStatus = 'unverified' | 'verified' | 'failed';

export interface GCPServiceAccount {
  id: string;
  scope: string;
  scopeId: string;
  email: string;
  projectId: string;
  displayName: string;
  defaultScopes: string[];
  verified: boolean;
  verifiedAt: string | null;
  verificationStatus?: GCPVerificationStatus;
  verificationError?: string;
  createdBy: string;
  createdAt: string;
  managed?: boolean;
  managedBy?: string;
  _capabilities?: Capabilities;
  /**
   * The account's mapping state on the broker profile the list was asked
   * about (assignStatus, profile and broker query parameters). Absent when
   * not asked for, and from hubs that predate it.
   */
  assignStatus?: GCPServiceAccountAssignStatus;
  /** Advisory messages attached by the Hub on create, mint, or verify. */
  warnings?: string[];
  /**
   * On a mint response while hub.k8s_workload_identity_setup is on: the
   * roles/iam.workloadIdentityUser grants the Hub made or skipped on the new
   * account (pkg/api/workload_identity_binding.go).
   */
  workloadIdentityBindings?: WorkloadIdentityBinding[];
}

export type WorkloadIdentityBindingState = 'bound' | 'skipped' | 'failed';

/**
 * One entry of a GCP service account mint response's workloadIdentityBindings
 * (mirrors api.WorkloadIdentityBinding).
 */
export interface WorkloadIdentityBinding {
  pool?: string;
  namespace?: string;
  ksa?: string;
  member?: string;
  profiles?: string[];
  /** One of WorkloadIdentityBindingState; a newer hub may send others. */
  state: string;
  reason?: string;
  detail?: string;
  manualStep?: string;
}

/** Mapping state of a GCP service account on one broker profile (mirrors hub GCPServiceAccountAssignStatus). */
export type GCPServiceAccountAssignState =
  | 'mapped'
  | 'creatable'
  | 'not_mapped'
  | 'not_required'
  | 'unknown';

export interface GCPServiceAccountAssignStatus {
  /** One of GCPServiceAccountAssignState; a newer hub may send others. */
  state: string;
  /** Set only when state is unknown. */
  reason?: string;
  /** Human-readable; names no account or project. */
  message: string;
  brokerId?: string;
  brokerName?: string;
  profile?: string;
  namespace?: string;
}

/**
 * Mapping state of one Kubernetes broker profile for an account: the hub's
 * shared mapping decision, the one the dispatch refusal uses. 'mapped' and
 * 'not_mapped' need a complete, current report; otherwise the state is
 * 'unknown' with `unknownReason`. 'not_reported' means no report at all.
 */
export type GCPSAMappingState = 'mapped' | 'creatable' | 'not_mapped' | 'unknown' | 'not_reported';

export interface GCPServiceAccountProfileBinding {
  state: string;
  reason?: string;
  pool?: string;
  member?: string;
  manualStep?: string;
  stale?: boolean;
  staleReason?: string;
}

export interface GCPServiceAccountBindingTarget {
  pool?: string;
  namespace?: string;
  ksa?: string;
  member?: string;
  profiles?: string[];
  state: string;
  reason?: string;
  manualStep?: string;
  lastHeartbeat?: string;
  stale?: boolean;
  staleReason?: string;
}

/**
 * One Kubernetes broker profile's mapping for an account, from the status
 * view. Every field after `state` is absent in a report from an older broker.
 */
export interface GCPServiceAccountProfileMapping {
  brokerId: string;
  brokerName: string;
  profile: string;
  state: GCPSAMappingState;
  kubernetesServiceAccount?: string;
  namespace?: string;
  /** 'mapped' (explicit mapping), 'discovered' (annotation discovery), or 'created' (opt-in KSA creation). */
  source?: string;
  /** When the hub last stored or confirmed the profile's report. */
  reportedAt?: string;
  incomplete?: boolean;
  incompleteReason?: string;
  ambiguous?: boolean;
  /**
   * Why the state is 'unknown': 'report_missing', 'report_incomplete',
   * 'report_old_version', 'report_stale', 'runtime_unrecognized' or
   * 'ambiguous_mapping' (with `ambiguous` set).
   */
  unknownReason?: string;
  /** Present when hub.k8s_workload_identity_setup is enabled on the hub. */
  workloadIdentityBinding?: GCPServiceAccountProfileBinding;
}

/**
 * Per-account status view, as seen from one project:
 * GET /api/v1/projects/{pid}/gcp-service-accounts/{ref}/status.
 */
export interface GCPServiceAccountStatus {
  account: { id: string; displayName?: string; scope: string; email: string };
  verification: {
    status: GCPVerificationStatus;
    verified: boolean;
    verifiedAt?: string;
    error?: string;
  };
  mappings: GCPServiceAccountProfileMapping[];
  /** 'bound' | 'not_bound' | 'unknown'. */
  workloadIdentityBinding: {
    state: string;
    reason?: string;
    targets?: GCPServiceAccountBindingTarget[];
  };
  /** kind is 'project', 'profile' (with profile set) or 'hub'. */
  defaultFor: Array<{ kind: string; profile?: string }>;
  /** Already limited to agents the caller may see; names may be truncated. */
  agents: { count: number; names: string[] };
  /** code is 'not_verified', 'not_mapped', 'not_bound' or 'none'. */
  nextStep: { code: string; brokerName?: string; profile?: string; message: string };
}

export interface GCPMintQuotaInfo {
  project_minted: number;
  project_cap: number;
  hub_minted?: number;
  hub_cap?: number;
  global_minted: number;
  global_cap: number;
}

export interface GCPIdentityConfig {
  metadataMode: 'block' | 'passthrough' | 'assign';
  serviceAccountId?: string;
  serviceAccountEmail?: string;
  projectId?: string;
}

export interface GCPIdentityAssignment {
  metadataMode: 'block' | 'passthrough' | 'assign';
  serviceAccountId?: string;
}

// ---------------------------------------------------------------------------
// Policy types (mirrors Go store.Policy)
// ---------------------------------------------------------------------------

/**
 * Condition matching agents delegated from a specific principal.
 */
export interface DelegatedFromCondition {
  principalType: string;
  principalId: string;
}

/**
 * Optional conditional logic for policies.
 */
export interface PolicyConditions {
  labels?: Record<string, string>;
  validFrom?: string;
  validUntil?: string;
  sourceIps?: string[];
  delegatedFrom?: DelegatedFromCondition;
  delegatedFromGroup?: string;
}

// ---------------------------------------------------------------------------
// Skills
// ---------------------------------------------------------------------------

export type SkillScope = 'global' | 'project' | 'user';
export type SkillVersionStatus = 'draft' | 'published' | 'deprecated' | 'archived';

export interface Skill {
  id: string;
  name: string;
  slug: string;
  description?: string;
  tags?: string[];
  scope: SkillScope;
  scopeId?: string;
  status: string;
  ownerId?: string;
  createdBy?: string;
  created: string;
  updated: string;
  _capabilities?: Capabilities;
}

export interface SkillVersion {
  id: string;
  skillId: string;
  version: string;
  status: SkillVersionStatus;
  contentHash?: string;
  files?: SkillFile[];
  publisherId?: string;
  deprecationMessage?: string;
  replacementUri?: string;
  downloadCount: number;
  created: string;
}

export interface SkillFile {
  path: string;
  size: number;
  hash?: string;
  mode?: string;
}

export interface SkillUploadUrl {
  path: string;
  url: string;
  method: string;
  headers?: Record<string, string>;
  expires: string;
}

export interface SkillDownloadUrl {
  path: string;
  url: string;
  size: number;
  hash?: string;
}

// Skill Registry types (admin only)

export type SkillRegistryStatus = 'active' | 'disabled';
export type SkillRegistryTrustLevel = 'trusted' | 'pinned';
export type SkillRegistryType = 'hub' | 'gcp';

export interface SkillRegistry {
  id: string;
  name: string;
  endpoint: string;
  description?: string;
  type: SkillRegistryType;
  trustLevel: SkillRegistryTrustLevel;
  resolvePath?: string;
  status: SkillRegistryStatus;
  createdBy?: string;
  created: string;
  updated: string;
}

/**
 * Policy effect: allow or deny.
 */
export type PolicyEffect = 'allow' | 'deny';

/**
 * Access control policy from the Hub API.
 * Mirrors the Go `store.Policy` struct.
 */
export interface Policy {
  id: string;
  name: string;
  description?: string;
  scopeType: string;
  scopeId: string;
  resourceType: string;
  resourceId?: string;
  actions: string[];
  effect: PolicyEffect;
  conditions?: PolicyConditions;
  priority: number;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  created: string;
  updated: string;
  createdBy?: string;
}

/**
 * Minimal pre-start hook fields used by the inherited-hub indicator.
 */
export interface PreStartHookSummary {
  id: string;
  name: string;
  slug: string;
  scope: 'project' | 'hub';
  status: string;
}

/**
 * Pre-start hook from the Hub API (project- or hub-scoped).
 * Mirrors the Go `store.ProjectPreStartHook` struct.
 */
export interface PreStartHook extends PreStartHookSummary {
  /** Empty for hub-scoped hooks. */
  projectId?: string;
  description?: string;
  /** Raw script content. Bounded to 64 KB by the Hub API. */
  script: string;
  createdBy?: string;
  updatedBy?: string;
  created: string;
  updated: string;
}

// =============================================================================
// Session Metrics (DB-backed, from M3/M4 milestone)
// =============================================================================

/**
 * A single agent session metrics record.
 * Mirrors the Go `store.AgentSessionMetrics` struct.
 */
export interface AgentSessionMetrics {
  id: string;
  agentId: string;
  projectId: string;
  sessionId: string;
  startedAt: string;
  endedAt?: string;
  status?: string;
  turnCount?: number;
  model?: string;
  tokensInput?: number;
  tokensOutput?: number;
  tokensCached?: number;
  tokensReasoning?: number;
  toolCalls?: Record<string, ToolCallStats>;
  languages?: string[];
  createdAt: string;
}

/** Tool call statistics within a session. */
export interface ToolCallStats {
  calls: number;
  success: number;
  error: number;
}

/** Tool usage summary in aggregate responses. */
export interface ToolUsageSummary {
  name: string;
  calls: number;
  success: number;
  error: number;
}

/** Model usage summary in aggregate responses. */
export interface ModelUsageSummary {
  model: string;
  sessions: number;
}

/**
 * Aggregate session metrics for a single agent.
 * Response from GET /api/v1/agents/{id}/metrics/summary.
 */
export interface AgentMetricsSummary {
  agentId: string;
  totalSessions: number;
  totalTokensInput: number;
  totalTokensOutput: number;
  totalTokensCached: number;
  totalTokensReasoning: number;
  totalToolCalls: number;
  avgSessionDurationMs: number;
  avgTokensPerSession: number;
  mostUsedTools: ToolUsageSummary[];
  mostUsedModels: ModelUsageSummary[];
}

/**
 * Aggregate session metrics for a project.
 * Response from GET /api/v1/projects/{id}/metrics/summary.
 */
export interface ProjectSessionMetricsSummary {
  projectId: string;
  totalSessions: number;
  totalTokensInput: number;
  totalTokensOutput: number;
  totalTokensCached: number;
  totalTokensReasoning: number;
  activeAgents: number;
  mostUsedTools: ToolUsageSummary[];
  mostUsedModels: ModelUsageSummary[];
}

/**
 * Last terminal screen captured just before an agent was suspended (ptone/scion#8530).
 * Response from GET /api/v1/agents/{id}/screen and
 * GET /api/v1/projects/{projectId}/agents/{id}/screen.
 */
export interface AgentSuspendScreen {
  agentId: string;
  content: string;
  capturedAt: string;
  truncated: boolean;
  phase: string;
}

/**
 * Measurement status for Track 1 usage read responses (Tokenomics design §3.3).
 */
export type UsageMeasurementStatus =
  | 'measured'
  | 'partial'
  | 'calls_only'
  | 'unmeasured'
  | 'legacy_client'
  | 'stale';

/**
 * Per-bucket counts of events in the window where that bucket was NULL while
 * other events reported known values (mixed known+unknown).
 */
export interface AgentUsageBucketUnknownEvents {
  input?: number;
  output?: number;
  cache_read?: number;
  cache_write?: number;
  cache_write_1h?: number;
  reasoning?: number;
}

/**
 * Nullable canonical Track 1 token buckets (§3.1).
 * null means unknown (never fabricated as 0).
 */
export interface AgentUsageTokens {
  input: number | null;
  output: number | null;
  cache_read: number | null;
  cache_write: number | null;
  cache_write_1h: number | null;
  reasoning: number | null;
  summable_tokens: number | null;
  unknown_events?: AgentUsageBucketUnknownEvents;
  saturated?: boolean;
}

/**
 * Estimated USD cost fields embedded on usage read API responses when
 * `tokenomics.pricing` is enabled (C3). Omitted completely when pricing is off.
 * When present, `cost_usd_micros` is `null` if any event in the group is
 * unpriced or unmetered (all-or-nothing), while `cost_priced_subtotal_usd_micros`
 * still carries the priced subset.
 */
export interface UsageCostSummary {
  cost_usd_micros?: number | null;
  cost_priced_subtotal_usd_micros?: number;
  cost_unpriced_tokens?: number;
  cost_unpriced_events?: number;
}

/**
 * Per-model usage breakdown returned by GET /api/v1/agents/{id}/usage.
 */
export interface AgentUsageModelBreakdown extends UsageCostSummary {
  model: string;
  harness?: string;
  usage_source?: string;
  calls: number;
  error_calls: number;
  events: number;
  null_token_events: number;
  tokens: AgentUsageTokens;
}

/**
 * Compact per-run attribution summary returned by GET /api/v1/agents/{id}/usage.
 */
export interface AgentUsageRunSummary {
  run_id: string;
  generation: number;
  harness?: string;
  harness_config?: string;
  template?: string;
  created_at: string;
}

/**
 * Effective UTC query window for a usage read response.
 */
export interface AgentUsageWindow {
  since: string;
  until: string;
}

/**
 * Track 2 raw trajectory segment metadata returned by
 * GET /api/v1/agents/{id}/trajectory/segments (behind tokenomics.trajectory_capture).
 */
export interface TrajectorySegmentSummary {
  segment_id: string;
  run_id: string;
  harness: string;
  native_relative_path: string;
  artifact_kind: string;
  generation: number;
  byte_start: number;
  byte_end: number;
  raw_size: number;
  compressed_size: number;
  raw_sha256: string;
  compressed_sha256: string;
  incomplete_tail: boolean;
  session_id?: string;
  artifact_size?: number;
  artifact_sha256?: string;
  snapshot_method?: string;
  committed_at?: string;
}

export interface TrajectorySegmentsListResponse {
  agent_id: string;
  project_id: string;
  segments: TrajectorySegmentSummary[];
  next_cursor?: string;
}

export interface TrajectorySegmentDownloadLink {
  object_path: string;
  url: string;
  method: string;
  expires_at: string;
  content_type: string;
}

export interface TrajectorySegmentDownloadResponse {
  segment_id: string;
  object_path: string;
  url: string;
  method: string;
  expires_at: string;
  content_type: string;
  compressed_size: number;
  raw_sha256: string;
  compressed_sha256: string;
  manifest?: TrajectorySegmentDownloadLink;
}

/**
 * Run-level Track 2 ATIF conversion status values returned by
 * GET /api/v1/agents/{id}/trajectory/runs and .../runs/{runId}/sessions.
 */
export type TrajectoryConversionStatus =
  | 'converted'
  | 'parse_failed'
  | 'pending'
  | 'no_converter'
  | 'unknown'
  | (string & Record<never, never>);

/**
 * One run summary returned by GET /api/v1/agents/{id}/trajectory/runs
 * (behind tokenomics.trajectory_capture and project.trajectory.read).
 */
export interface TrajectoryRunSummary {
  run_id: string;
  harness?: string;
  conversion_status: TrajectoryConversionStatus;
  parser_version?: string;
  inventory_seq?: number;
  segment_count: number;
  raw_bytes: number;
  last_committed_at?: string;
}

export interface TrajectoryRunsListResponse {
  agent_id: string;
  project_id: string;
  runs: TrajectoryRunSummary[];
  next_cursor?: string;
  truncated?: boolean;
}

/**
 * One converted session summary returned by
 * GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions.
 */
export interface TrajectorySessionSummary {
  session_id: string;
  native_relative_path: string;
  is_subagent: boolean;
  parent_session_id: string | null;
  step_count: number;
  normalize_status: string;
  parse_error_count: number;
  first_error?: string;
  has_atif: boolean;
  parser_version: string;
  inventory_seq: number;
  atif_schema_version: string;
  file_format: string;
}

export interface TrajectoryRunSessionsResponse {
  agent_id: string;
  project_id: string;
  run_id: string;
  harness?: string;
  conversion_status: TrajectoryConversionStatus;
  parser_version?: string;
  inventory_seq?: number;
  atif_schema_version?: string;
  file_format?: string;
  converted_at?: string;
  attribution_conflicts?: number;
  attribution_incomplete?: boolean;
  failure_reason?: string;
  sessions: TrajectorySessionSummary[];
  next_cursor?: string;
}

/**
 * Audit-logged short-lived signed download URL response returned by
 * GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download.
 */
export interface TrajectorySessionATIFDownloadResponse {
  agent_id: string;
  run_id: string;
  session_id: string;
  parser_version: string;
  inventory_seq: number;
  atif_schema_version: string;
  file_format: string;
  content_encoding: string;
  url: string;
  method: string;
  expires_at: string;
  content_type: string;
}

/**
 * Track 1 operational token usage summary for a single agent.
 * Response from GET /api/v1/agents/{id}/usage (behind tokenomics.usage_ledger).
 */
export interface AgentUsageResponse extends UsageCostSummary {
  agent_id: string;
  project_id: string;
  window: AgentUsageWindow;
  calls: number;
  error_calls: number;
  events: number;
  null_token_events: number;
  tokens: AgentUsageTokens;
  by_model: AgentUsageModelBreakdown[];
  runs?: AgentUsageRunSummary[];
  measurement_status: UsageMeasurementStatus;
  as_of: string;
  last_receipt_at: string | null;
}

/**
 * Scope reference returned by scoped usage summary APIs
 * (GET /api/v1/projects/{id}/usage, /users/{id}/usage, /me/usage, /usage).
 */
export interface UsageScopeRef {
  kind: string;
  id?: string;
}

/**
 * One grouped aggregation row in ScopedUsageResponse.
 */
export interface UsageGroupRow extends UsageCostSummary {
  bucket_start?: string;
  project_id?: string;
  user_id?: string;
  agent_id?: string;
  harness?: string;
  model?: string;
  calls: number;
  error_calls: number;
  events: number;
  null_token_events: number;
  tokens: AgentUsageTokens;
}

/**
 * Track 1 scoped operational token usage summary (P2.1a).
 * Response from GET /api/v1/projects/{id}/usage, /users/{id}/usage, /me/usage, /usage
 * (behind tokenomics.usage_ledger).
 */
export interface ScopedUsageResponse extends UsageCostSummary {
  scope: UsageScopeRef;
  window: AgentUsageWindow & { granularity: 'hour' | 'day' };
  group_by?: string[];
  calls: number;
  error_calls: number;
  events: number;
  null_token_events: number;
  tokens: AgentUsageTokens;
  groups?: UsageGroupRow[];
  truncated: boolean;
  measurement_status: UsageMeasurementStatus;
  unmeasured_agents: number;
  stale_agents: number;
  as_of: string;
  last_receipt_at: string | null;
}

// ---------------------------------------------------------------------------
// Tokenomics Pricing Admin API DTOs (behind tokenomics.pricing, C2)
// ---------------------------------------------------------------------------

/** Canonical service tier values accepted by pricing overrides and lookups. */
export type PricingServiceTier = 'default' | 'priority' | 'flex';

/** One Hub-managed operator pricing override (pkg/store/pricing_config.go). */
export interface PricingOverride {
  id: string;
  model_key: string;
  provider: string;
  service_tier: string;
  context_tier_threshold_tokens: number;
  effective_from: string;
  effective_to?: string | null;
  input_per_1m: string;
  output_per_1m: string;
  cache_read_per_1m?: string | null;
  cache_write_5m_per_1m?: string | null;
  cache_write_1h_per_1m?: string | null;
  speed_multiplier?: string | null;
  priority: number;
  pricing_source: string;
  notes?: string;
  created_by?: string;
  created_at: string;
  updated_at: string;
}

/** Request payload for POST/PUT /api/v1/admin/pricing/overrides. */
export interface PricingOverrideRequest {
  model_key: string;
  provider: string;
  service_tier: string;
  context_tier_threshold_tokens: number;
  effective_from: string;
  effective_to?: string | null;
  input_per_1m: string;
  output_per_1m: string;
  cache_read_per_1m?: string | null;
  cache_write_5m_per_1m?: string | null;
  cache_write_1h_per_1m?: string | null;
  speed_multiplier?: string | null;
  priority?: number;
  pricing_source?: string;
  notes?: string;
}

/** Response from GET /api/v1/admin/pricing/overrides. */
export interface ListPricingOverridesResponse {
  overrides: PricingOverride[];
  total_count: number;
  pricing_revision: number;
  config_error?: string;
}

/** One Hub-managed operator model alias (pkg/store/pricing_config.go). */
export interface PricingAlias {
  id: string;
  alias: string;
  model_key: string;
  notes?: string;
  created_by?: string;
  created_at: string;
  updated_at: string;
}

/** Request payload for POST/PUT /api/v1/admin/pricing/aliases. */
export interface PricingAliasRequest {
  alias: string;
  model_key: string;
  notes?: string;
}

/** Response from GET /api/v1/admin/pricing/aliases. */
export interface ListPricingAliasesResponse {
  aliases: PricingAlias[];
  total_count: number;
  pricing_revision: number;
  config_error?: string;
}

/** Matched price row returned by catalog lookup and quote (pkg/pricing/catalog.go). */
export interface PricingPriceRow {
  model_key: string;
  provider: string;
  service_tier: string;
  context_tier_threshold_tokens: number;
  effective_from?: string;
  effective_to?: string | null;
  input: string;
  output: string;
  cache_read: string | null;
  cache_write_5m: string | null;
  cache_write_1h: string | null;
  speed_multiplier?: string | null;
  pricing_source: string;
  priority: number;
}

/** Resolution outcome from GET /api/v1/admin/pricing/catalog?model=... */
export interface PricingCatalogResolution {
  status: string;
  canonical_model?: string;
  snapshot_date?: string;
  source?: string;
  reason?: string;
  row?: PricingPriceRow | null;
}

/** Response from GET /api/v1/admin/pricing/catalog. */
export interface PricingCatalogResponse {
  snapshot_dates: string[];
  active_snapshot_date?: string;
  pricing_revision: number;
  config_error?: string;
  resolution?: PricingCatalogResolution | null;
}

/** Request payload for POST /api/v1/admin/pricing/quote. */
export interface PricingQuoteRequest {
  model: string;
  at?: string;
  service_tier?: string;
  calls?: number;
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  cache_write_1h_tokens?: number;
  context_input_total?: number;
  reported_cost_micros?: number;
  reported_cost_currency?: string;
}

/** Response from POST /api/v1/admin/pricing/quote. */
export interface PricingQuoteResponse {
  pricing_revision: number;
  config_error?: string;
  cost_source: string;
  unpriced_reason?: string;
  malformed?: boolean;
  canonical_model?: string;
  matched_row?: PricingPriceRow | null;
  summable_tokens: number;
  unpriced_tokens?: number;
  total_cost_usd?: string;
  input_cost_usd?: string;
  output_cost_usd?: string;
  cache_read_cost_usd?: string;
  cache_write_5m_cost_usd?: string;
  cache_write_1h_cost_usd?: string;
  cache_savings_usd?: string;
  cost_usd_nanos?: number | null;
  cost_usd_micros?: number | null;
}

/** Single field value change on a modified row in a pricing config import diff. */
export interface PricingImportFieldChange {
  field: string;
  old: string;
  new: string;
  zero_rate?: boolean;
}

/** Field-level changes for one modified row in a pricing config import diff. */
export interface PricingImportRowChange {
  key: string;
  changes: PricingImportFieldChange[];
}

/** Single field value on an added row in a pricing config import diff. */
export interface PricingImportAddedField {
  field: string;
  value: string;
  zero_rate?: boolean;
}

/** Key fields (such as rates) for one added row in a pricing config import diff. */
export interface PricingImportAddedRow {
  key: string;
  fields: PricingImportAddedField[];
}

/** Per-section diff returned by POST /api/v1/admin/pricing/import. */
export interface PricingImportDiffSection {
  added: number;
  changed: number;
  removed: number;
  unchanged: number;
  added_keys?: string[];
  changed_keys?: string[];
  removed_keys?: string[];
  added_details?: PricingImportAddedRow[];
  changed_details?: PricingImportRowChange[];
  zero_rate_keys?: string[];
}

/** Full diff summary returned by POST /api/v1/admin/pricing/import. */
export interface PricingImportDiff {
  overrides: PricingImportDiffSection;
  aliases: PricingImportDiffSection;
}

/** Response from POST /api/v1/admin/pricing/import (dry_run=true or apply). */
export interface PricingImportResponse {
  dry_run: boolean;
  previous_revision: number;
  pricing_revision: number;
  diff: PricingImportDiff;
}

/** Located validation problem returned in error.details.problems on 400. */
export interface PricingImportProblem {
  location: string;
  message: string;
}

/**
 * Nullable canonical Track 1 token totals returned by HubRollupSource on
 * dashboard endpoints (summary, tokens, metrics-summary).
 */
export interface DashboardTokenUnknownEvents {
  input?: number;
  output?: number;
  cacheRead?: number;
  cacheWrite?: number;
  cacheWrite1h?: number;
  reasoning?: number;
}

export interface DashboardTokenTotals {
  input: number | null;
  output: number | null;
  cacheRead: number | null;
  cacheWrite: number | null;
  cacheWrite1h: number | null;
  reasoning: number | null;
  summableTokens: number | null;
  cacheHitRate: number | null;
  cacheHitRatePartial?: boolean;
  unknownEvents?: DashboardTokenUnknownEvents;
  saturated?: boolean;
}

/**
 * Track 1 measurement coverage summary returned by HubRollupSource on
 * dashboard endpoints.
 */
export interface DashboardMeasurement {
  status: UsageMeasurementStatus;
  unmeasuredAgents: number;
  staleAgents: number;
  lastReceiptAt?: string;
}

/**
 * Time-series point whose value may be unknown (JSON null), such as daily
 * cache hit rate when tokens are unmeasured or the denominator is zero.
 */
export interface NullableFloatPoint {
  timestamp: string;
  value: number | null;
  partial?: boolean;
}
