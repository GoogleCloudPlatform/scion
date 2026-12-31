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
 * Feature flag utilities.
 *
 * Resolution order, highest first:
 * 1. Values already in `window.__SCION_FEATURES__` before the first
 *    `setServerFlags()` call ("pinned") — only `setFeatureFlag('web.native_chat*')`
 *    in production, and E2E init scripts otherwise.
 * 2. The hub-wide value from `GET /api/v1/experiments`, applied at boot
 *    through `setServerFlags()` (signed-in users only).
 * 3. localStorage override for development (key: `scion:feature:<name>`),
 *    which still applies to names the server did not send and on page loads
 *    where the experiments fetch fails.
 * 4. The compiled `DEFAULT_ON_FLAGS` below, used when the fetch fails.
 *
 * Default is `false` (flag off) when not found in any source.
 */

declare global {
  interface Window {
    __SCION_FEATURES__?: Record<string, boolean>;
  }
}

/**
 * Feature flags that are ON by default (Phase 5+).
 * These can still be disabled via the server (the experiments map or
 * `setFeatureFlag()`) or a localStorage override.
 *
 * Entries stay string literals (not the exported constants below), because a
 * Go-side consistency test extracts this set with a regex that only sees
 * literals.
 */
const DEFAULT_ON_FLAGS = new Set([
  'federation.project_visitors',
  'hub.agent_edit_held',
  'hub.agent_secrets',
  'hub.artifact_archive',
  'hub.artifacts_open_review_check',
  'hub.artifacts_review_drafts',
  'hub.attachment_artifacts',
  'hub.chat_retention',
  'hub.code_span_mentions',
  'hub.decision_retention',
  'hub.effective_permissions',
  'hub.exec_schedules',
  'hub.system_one',
  'hub.user_delete_force_cascade',
  'hub.view_as_member',
  'lifecycle.idle_suspend',
  'lifecycle.never_suspend',
  'web.agent_edit',
  'web.artifact_manage_access',
  'web.decisions',
  'web.inbox_dashboard',
  'web.native_chat',
  'web.profile_display_name',
  'web.terminal_key_bar',
]);

/**
 * The window event sent after the flag bag changes (server flags applied, or
 * a flag set), so mounted components can re-read flags they depend on.
 */
export const FEATURE_FLAGS_CHANGED_EVENT = 'scion-feature-flags-changed';

function announceFlagsChanged(): void {
  if (typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(new Event(FEATURE_FLAGS_CHANGED_EVENT));
  }
}

/**
 * Snapshot of `window.__SCION_FEATURES__` taken the first time
 * {@link setServerFlags} runs. Keys present here are "pinned" and are never
 * overwritten by a later `setServerFlags()` call, so a value written before
 * boot (an E2E init script, or `setFeatureFlag`) always wins over the server.
 * Taken lazily so tests can set the bag before calling `setServerFlags()`.
 */
let pinned: Record<string, boolean> | null = null;

/** Flag names for which the localStorage-shadowed-by-server notice has already been logged this page load. */
const shadowLogged = new Set<string>();

/**
 * Apply the hub-wide experiment map fetched from `GET /api/v1/experiments`
 * to the feature-flag bag. Call this once at boot, after the fetch resolves.
 *
 * Keys already present in `window.__SCION_FEATURES__` before the first call
 * ("pinned") are left untouched, so E2E-pinned and `setFeatureFlag`-written
 * values keep beating the server.
 */
export function setServerFlags(flags: Record<string, boolean>): void {
  if (typeof window === 'undefined') return;
  if (!flags || typeof flags !== 'object' || Array.isArray(flags)) return;
  const wasVoiceEnabled = voiceModeEnabled();
  const current = window.__SCION_FEATURES__ ?? {};
  if (pinned === null) pinned = { ...current };
  const next = { ...current };
  for (const [name, value] of Object.entries(flags)) {
    if (Object.prototype.hasOwnProperty.call(pinned, name)) continue;
    next[name] = value;
  }
  window.__SCION_FEATURES__ = next;
  announceFlagsChanged();
  const isVoiceEnabled = voiceModeEnabled();
  if (wasVoiceEnabled !== isVoiceEnabled && typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(
      new CustomEvent('scion:voice-experiment-changed', { detail: { enabled: isVoiceEnabled } })
    );
  }
}

/**
 * @internal test-only: clears the pinned snapshot and the shadowed-override
 * log dedup between tests.
 */
export function resetServerFlagStateForTests(): void {
  pinned = null;
  shadowLogged.clear();
}

/**
 * Check whether a feature flag is enabled.
 *
 * @param name - Dot-separated flag name (e.g. "web.native_chat")
 * @returns true if the flag is enabled, false otherwise
 */
export function isFeatureEnabled(name: string): boolean {
  // 1 & 2. Pinned and server-applied values share one bag: setServerFlags()
  // never overwrites a pinned key, so whichever is present here already
  // reflects the right precedence.
  if (typeof window !== 'undefined' && window.__SCION_FEATURES__) {
    const value = window.__SCION_FEATURES__[name];
    if (typeof value === 'boolean') {
      warnIfShadowed(name);
      return value;
    }
  }

  // 3. Check localStorage override (dev convenience). Wrap even the `typeof`
  // check in try/catch because sandboxed documents throw SecurityError when
  // reading the `window.localStorage` getter.
  try {
    if (typeof localStorage !== 'undefined') {
      const stored = localStorage.getItem(`scion:feature:${name}`);
      if (stored === 'true') return true;
      if (stored === 'false') return false;
    }
  } catch {
    // localStorage not available (e.g. SSR or sandboxed iframe)
  }

  // 4. Default: on for flags in DEFAULT_ON_FLAGS, off otherwise
  return DEFAULT_ON_FLAGS.has(name);
}

/**
 * Logs one `console.info` per flag per page load when a localStorage dev
 * override exists for a name that the bag (pinned or server) already
 * resolves, so a developer relying on a stale devtools override is not left
 * confused about why it no longer applies.
 */
function warnIfShadowed(name: string): void {
  if (shadowLogged.has(name)) return;
  try {
    if (typeof localStorage === 'undefined') return;
    const stored = localStorage.getItem(`scion:feature:${name}`);
    if (stored !== 'true' && stored !== 'false') return;
  } catch {
    return;
  }
  shadowLogged.add(name);
  console.info(
    `[feature-flags] localStorage override for "${name}" is shadowed by the server/pinned value.`
  );
}

/**
 * Override a feature flag from the server-published settings.
 *
 * Writes into the same `window.__SCION_FEATURES__` bag read by
 * {@link isFeatureEnabled}, so the value takes precedence over both the
 * localStorage dev override and the compiled default. Call this at boot,
 * before any routing decision.
 *
 * @param name - Dot-separated flag name (e.g. "web.native_chat")
 * @param enabled - The server-authoritative value
 */
export function setFeatureFlag(name: string, enabled: boolean): void {
  if (typeof window === 'undefined') return;
  const wasVoiceEnabled = name === VOICE_MODE_FLAG ? voiceModeEnabled() : false;
  window.__SCION_FEATURES__ = { ...window.__SCION_FEATURES__, [name]: enabled };
  announceFlagsChanged();
  if (name === VOICE_MODE_FLAG) {
    const isVoiceEnabled = voiceModeEnabled();
    if (wasVoiceEnabled !== isVoiceEnabled && typeof window.dispatchEvent === 'function') {
      window.dispatchEvent(
        new CustomEvent('scion:voice-experiment-changed', { detail: { enabled: isVoiceEnabled } })
      );
    }
  }
}

// ---------------------------------------------------------------------------
// Feature flag constants and helpers
//
// Keep declarations sorted alphabetically by constant name (and keep each
// `*Enabled()` helper directly below its `*_FLAG` constant) so concurrent PRs
// adding flags land in different places instead of conflicting at EOF.
// Keep `DEFAULT_ON_FLAGS` above sorted alphabetically as well.
// Run `npx vitest run src/utils/feature-flags.test.ts` to verify ordering.
// ---------------------------------------------------------------------------

/**
 * Access constraints management UI (hub.access_constraints, ptone/scion#9080):
 * gates the Access Constraints admin nav item, /admin/access-boundaries* pages,
 * and cross-links/notices. Presentation only: the hub enforces the experiment
 * on /api/v1/admin/access-constraints* and /api/v1/admin/access-constraint-previews*
 * (404 while off) while any stored constraints remain unconditionally enforced.
 * Default OFF.
 */
export const ACCESS_CONSTRAINTS_FLAG = 'hub.access_constraints';

/** Whether Access Constraints UI surfaces are enabled in this session. */
export function accessConstraintsEnabled(): boolean {
  return isFeatureEnabled(ACCESS_CONSTRAINTS_FLAG);
}

/**
 * Admin-managed Runtime Brokers only (hub.admin_managed_brokers): shows the
 * Runtime Broker Policy section in Admin > Access Settings > Agent & Broker Access. Presentation only:
 * the hub enforces broker_policy.admin_managed_only and experiment gating on
 * save and at runtime. Default OFF.
 */
export const ADMIN_MANAGED_BROKERS_FLAG = 'hub.admin_managed_brokers';

/**
 * Edit agent page (ptone/scion#3952): the by-tier grouping of its fields
 * and the tier summary strip. The page and its by-function view are always
 * available. Default ON.
 */
export const AGENT_EDIT_FLAG = 'web.agent_edit';

/**
 * Held config edits for running agents (hub.agent_edit_held, ptone/scion#3976,
 * ptone/scion#3977): shows the Held-edits card and Discard action on the agent
 * detail Configuration tab. Presentation only: the hub enforces the experiment
 * on PATCH, GET ?view=edit, and DELETE /pending-config. Default ON.
 */
export const AGENT_EDIT_HELD_FLAG = 'hub.agent_edit_held';

/** Whether held-edits UI surfaces are enabled in this session. */
export function agentEditHeldEnabled(): boolean {
  return isFeatureEnabled(AGENT_EDIT_HELD_FLAG);
}

/**
 * Agent limit ceilings (agent_policy.limit_ceilings, ptone/scion#9371):
 * shows the Admin Server Config Agent Limit Ceilings panel and ceiling hints.
 * Presentation only: Hub enforces ceilings on create/PUT/dispatch and returns
 * ceilings in resolved settings only while enabled. Default OFF.
 */
export const AGENT_LIMIT_CEILINGS_FLAG = 'agent_policy.limit_ceilings';

/** Whether the Agent Limit Ceilings admin UI is enabled in this session. */
export function agentLimitCeilingsEnabled(): boolean {
  return isFeatureEnabled(AGENT_LIMIT_CEILINGS_FLAG);
}

/**
 * Agent-scoped secrets (hub.agent_secrets, ptone/scion#8742): shows the
 * Secrets management tab on the agent detail and edit pages, the Secrets
 * tab inside Additional Options on the create-agent page, and secret-request
 * cards and standalone page. Presentation only: the hub enforces the
 * experiment on every agent-scope secret route, create-time secrets field,
 * and secret-request route. Default ON.
 */
export const AGENT_SECRETS_FLAG = 'hub.agent_secrets';

/** Whether agent-scoped secrets UI surfaces are enabled in this session. */
export function agentSecretsEnabled(): boolean {
  return isFeatureEnabled(AGENT_SECRETS_FLAG);
}

/**
 * Interactive artifact apps (hub.artifacts_apps, ptone/scion#12159): enables
 * the negotiated scion.app.v1 bridge, trusted action confirmation dialog,
 * private request/result panel, and app-version review isolation on opted-in
 * HTML artifacts. Presentation only: the hub enforces the experiment on every
 * /api/v1/artifacts/{id}/app/* route (404 while off). Independent of
 * hub.artifacts_html_reviews. Default OFF.
 */
export const ARTIFACTS_APPS_FLAG = 'hub.artifacts_apps';

/** Whether interactive artifact apps UI surfaces are enabled in this session. */
export function artifactsAppsEnabled(): boolean {
  return isFeatureEnabled(ARTIFACTS_APPS_FLAG);
}

/**
 * Interactive reviews for HTML artifacts (ptone/scion#11659): enables the
 * HTML review toolbar, discussion gutter, sandboxed iframe bridge, private
 * pending comments, and atomic submission on HTML artifacts. Presentation
 * only: the hub checks the experiment on every html-discussion route.
 * Default OFF.
 */
export const ARTIFACTS_HTML_REVIEWS_FLAG = 'hub.artifacts_html_reviews';

/**
 * Live artifact version detection and safe in-place hot reload
 * (hub.artifacts_live_refresh, ptone/scion#12794): enables the viewer-controlled
 * Live toggle, visibility-gated SSE subscription to /api/v1/artifacts/{id}/changes,
 * quiet vN available indicators, and deferred in-place reload with interactive-app
 * remount and autoConfirm reset. Presentation only: the hub enforces the
 * experiment on GET /api/v1/artifacts/{id}/changes (404 while off). Default OFF.
 */
export const ARTIFACTS_LIVE_REFRESH_FLAG = 'hub.artifacts_live_refresh';

/** Whether live artifact version detection and hot-reload UI is enabled in this session. */
export function artifactsLiveRefreshEnabled(): boolean {
  return isFeatureEnabled(ARTIFACTS_LIVE_REFRESH_FLAG);
}

/**
 * Open review check (ptone/scion#6849): Review mode on the artifact page
 * reports that a review is open, and an edit publish the hub refuses with
 * 409 review_open shows a dialog with Wait and Publish anyway. Presentation
 * only: the hub checks the experiment on the review-session routes and on
 * each publish that adds a version to an artifact with a published version.
 * Default OFF.
 */
export const ARTIFACTS_OPEN_REVIEW_CHECK_FLAG = 'hub.artifacts_open_review_check';

/**
 * Durable artifact review drafts (ptone/scion#7116, ptone/scion#8470): saves
 * in-progress reviews as private per-reviewer drafts on the hub and offers to
 * resume them across browser sessions or devices. Presentation only: the hub
 * checks the experiment on every review-draft route. Default OFF.
 */
export const ARTIFACTS_REVIEW_DRAFTS_FLAG = 'hub.artifacts_review_drafts';

/**
 * Artifact review @mentions (ptone/scion#5114): enables mention autocomplete
 * inside the review comment dialog and submit-time mention notifications.
 * Presentation only: the hub checks the experiment on review finalize.
 * Default OFF.
 */
export const ARTIFACTS_REVIEW_MENTIONS_FLAG = 'hub.artifacts_review_mentions';

/**
 * Artifact review requests (ptone/scion#9296, ptone/scion#9306): enables the
 * Request review dialog, reviewer banner and dismiss dialog on artifact detail,
 * the "Review requested" badge, and the Requested of me list filter. Presentation
 * only: the hub checks the experiment on every review-request route and list field.
 * Default OFF.
 */
export const ARTIFACTS_REVIEW_REQUESTS_FLAG = 'hub.artifacts_review_requests';

/**
 * HTML artifact build packs (hub.artifact_build_packs, ptone/scion#13231):
 * enables the Hub-wide and project-private portable build-pack catalog admin
 * surfaces. Presentation only: the hub enforces the experiment on every
 * build-pack route (404 while off). Default OFF.
 */
export const ARTIFACT_BUILD_PACKS_FLAG = 'hub.artifact_build_packs';

/** Whether HTML artifact build-pack catalog admin UI is enabled in this session. */
export function artifactBuildPacksEnabled(): boolean {
  return isFeatureEnabled(ARTIFACT_BUILD_PACKS_FLAG);
}

/**
 * Manage access dialog (ptone/scion#7107): one Manage access button and
 * dialog on the artifact page instead of Share, Grant review access and
 * Retention…. Presentation only: every change goes through the existing
 * routes, which the hub decides. Default ON.
 */
export const ARTIFACT_MANAGE_ACCESS_FLAG = 'web.artifact_manage_access';

/**
 * Feature flag for attachments stored via the artifact backend, including
 * attachment references (`scion://attachment/<id>`) and saving attachments
 * as artifacts (ptone/scion#4595, ptone/scion#4599). Default OFF.
 */
export const ATTACHMENT_ARTIFACTS_FLAG = 'hub.attachment_artifacts';

/**
 * Automatic end-of-day agent shut-off (hub.auto_shutoff, GoogleCloudPlatform/scion#4789):
 * shows the Automatic End-of-Day Shut-off controls inside Admin > Operations Settings >
 * Lifecycle & Retention > Agent Lifecycle. Presentation only: the hub enforces
 * `hub.auto_shutoff` on the daily scheduler sweep and rejects enabling or changing
 * `server.hub.auto_shutoff_*` settings with 412 `experiment_disabled` while off.
 * Default OFF.
 */
export const AUTO_SHUTOFF_FLAG = 'hub.auto_shutoff';

/** Whether Automatic End-of-Day Shut-off UI controls are enabled in this session. */
export function autoShutoffEnabled(): boolean {
  return isFeatureEnabled(AUTO_SHUTOFF_FLAG);
}

/**
 * Native chat emoji reactions (web.chat_reactions, ptone/scion#1039):
 * shows reaction chips under messages and the add-reaction toolbar picker.
 * Presentation only: the hub enforces the experiment on all reaction routes,
 * read enrichment, and history rows (404 experiment_disabled while off).
 * Default OFF.
 */
export const CHAT_REACTIONS_FLAG = 'web.chat_reactions';

/** Whether native chat emoji reactions UI is enabled in this session. */
export function chatReactionsEnabled(): boolean {
  return isFeatureEnabled(CHAT_REACTIONS_FLAG);
}

/**
 * Chat message retention (hub.chat_retention): the Chat retention panel in
 * Admin > Server Config and the history divider at the top of a thread
 * whose older messages the retention policy removed. Presentation only: the
 * hub checks the experiment in the settings API, the sweep and the history
 * marker. Default ON.
 */
export const CHAT_RETENTION_FLAG = 'hub.chat_retention';

/**
 * Conversation chat trigger source (hub.chat_triggers, ptone/scion#10048,
 * ptone/scion#10050): enables the Chat source kind and typed facts field
 * palette in the Triggers editor. Presentation only: the hub enforces
 * `hub.triggers` + `hub.chat_triggers` server-side. Default OFF.
 */
export const CHAT_TRIGGERS_FLAG = 'hub.chat_triggers';

/**
 * Code-span mentions (hub.code_span_mentions, ptone/scion#8783): promotes
 * standalone single-mention inline code spans (such as `` `@coordinator` ``)
 * to mention pills when the token resolves to a known project agent or human
 * member, and includes them in Reply all. Presentation only: the hub enforces
 * notification dispatch, routing, and translation under the same flag.
 * Default OFF.
 */
export const CODE_SPAN_MENTIONS_FLAG = 'hub.code_span_mentions';

/** Whether standalone inline code-span mentions are enabled in this session. */
export function codeSpanMentionsEnabled(): boolean {
  return isFeatureEnabled(CODE_SPAN_MENTIONS_FLAG);
}

/**
 * Human-approved command execution (hub.command_requests, ptone/scion#9278):
 * shows inline command-request cards in chat and the standalone
 * /command-requests/:id page. Presentation only: the hub enforces the
 * experiment on every command-request route and command-run dispatch.
 * Default OFF.
 */
export const COMMAND_REQUESTS_FLAG = 'hub.command_requests';

/** Whether command-request UI surfaces are enabled in this session. */
export function commandRequestsEnabled(): boolean {
  return isFeatureEnabled(COMMAND_REQUESTS_FLAG);
}

/**
 * Conversation lifecycle (hub.conversation_lifecycle, ptone/scion#9841):
 * shows DM row menus (Archive/Unarchive, Export, Delete), thread
 * Archive/Unarchive, the collapsed Archived disclosure in the chat rail, and
 * the archived-conversation banner. Presentation only: the hub enforces the
 * experiment on `/api/v1/conversations` lifecycle routes and `?archived=`.
 * Default OFF.
 */
export const CONVERSATION_LIFECYCLE_FLAG = 'hub.conversation_lifecycle';

/** Whether conversation lifecycle UI surfaces are enabled in this session. */
export function conversationLifecycleEnabled(): boolean {
  return isFeatureEnabled(CONVERSATION_LIFECYCLE_FLAG);
}

/**
 * Custom default user role (hub.custom_default_user_role): shows eligible
 * custom system-scope roles in the Default User Role selector on Admin > Server
 * Config and documents custom-role behavior. Presentation only: the hub
 * enforces eligibility, CanDelegate, and experiment gating on save and at
 * runtime. Default OFF.
 */
export const CUSTOM_DEFAULT_USER_ROLE_FLAG = 'hub.custom_default_user_role';

/**
 * Decisions (web.decisions, ptone/scion#8223): interactive decision cards in
 * chat conversations, inline answering, the project and profile Decisions
 * pages, the Decisions header and profile-nav badges, the Profile Settings
 * Decisions card, and the coalesced decisions_waiting bell notification.
 * Presentation only: every hub check is server-side. Default OFF.
 */
export const DECISIONS_FLAG = 'web.decisions';

/**
 * Whether Decisions surfaces (chat cards, project and profile Decisions pages,
 * header/nav badges, Profile Settings card, and bell notifications) are
 * enabled in this browser session.
 */
export function decisionsEnabled(): boolean {
  return isFeatureEnabled(DECISIONS_FLAG);
}

/**
 * Decision retention (hub.decision_retention, ptone/scion#8984): the Decision
 * retention panel in Admin > Server Config and the retention notice on Made
 * views. Presentation only: the hub checks the experiment on the settings API,
 * maintenance operations, and background sweep. Default ON.
 */
export const DECISION_RETENTION_FLAG = 'hub.decision_retention';

/**
 * Project Desktops (hub.desktops, ptone/scion#12795): enables the project
 * Desktops list and authenticated live RFB viewer/control surface. Presentation
 * only: the hub enforces both `hub.desktops` (404 when off) and per-project
 * `scion.dev/desktops=true` eligibility (403 when ineligible) server-side.
 * Default OFF.
 */
export const DESKTOPS_FLAG = 'hub.desktops';

/**
 * Effective permissions viewer (hub.effective_permissions, ptone/scion#8439):
 * shows the two-tab Roles dialog (Effective roles + Effective permissions) on
 * the admin Users page. Presentation only: the hub gates GET/HEAD
 * /api/v1/admin/effective-permissions with requireExperiment (404 while off).
 * Default OFF.
 */
export const EFFECTIVE_PERMISSIONS_FLAG = 'hub.effective_permissions';

/**
 * Execution containers (hub.exec_containers, ptone/scion#8812 / #8819):
 * shows the Execution container card in Profile Settings, the Execution
 * container (shell) harness option in New Agent, and the Execution container
 * badge on the agent detail page. Presentation only: the hub enforces the
 * experiment on shell agent creation and GET/PUT /api/v1/users/me/exec-container.
 * Default OFF.
 */
export const EXEC_CONTAINERS_FLAG = 'hub.exec_containers';

/** Whether execution container UI surfaces are enabled in this session. */
export function execContainersEnabled(): boolean {
  return isFeatureEnabled(EXEC_CONTAINERS_FLAG);
}

/**
 * Scheduled command execution (hub.exec_schedules, ptone/scion#7886):
 * offers the `exec` event type in the recurring schedule and one-shot
 * scheduled event create dialogs. Presentation only: the hub checks
 * `hub.exec_schedules` (and conduit exec control) on create, PATCH, and
 * resume. Default ON.
 */
export const EXEC_SCHEDULES_FLAG = 'hub.exec_schedules';

/** Whether authoring `exec` schedules and events is offered in this session. */
export function execSchedulesEnabled(): boolean {
  return isFeatureEnabled(EXEC_SCHEDULES_FLAG);
}

/**
 * GitHub App events as triggers (hub.github_triggers, ptone/scion#836):
 * gates GitHub trigger authoring, readiness reporting, and admin repository
 * routing UI surfaces. Requires `hub.triggers` to be enabled as well: the hub
 * checks both flags server-side, while the web flag affects presentation only.
 * Default OFF.
 */
export const GITHUB_TRIGGERS_FLAG = 'hub.github_triggers';

/** Whether GitHub App trigger UI surfaces are enabled in this session. */
export function githubTriggersEnabled(): boolean {
  return triggersEnabled() && isFeatureEnabled(GITHUB_TRIGGERS_FLAG);
}

/**
 * Hub-hosted CLI binary releases (hub.cli_releases, ptone/scion#12743):
 * shows the authenticated "Download CLI" dialog in the profile navigation
 * when hosting is active, and the CLI Releases section on Admin Maintenance.
 * Presentation only: the hub enforces the experiment on /api/v1/cli-releases/*
 * and /api/v1/admin/maintenance/cli-releases* (404 while off). Default OFF.
 */
export const HUB_CLI_RELEASES_FLAG = 'hub.cli_releases';

/** Whether Hub CLI Releases UI surfaces are enabled in this session. */
export function hubCliReleasesEnabled(): boolean {
  return isFeatureEnabled(HUB_CLI_RELEASES_FLAG);
}

/**
 * Idle suspend and auto-wake (lifecycle.idle_suspend, ptone/scion#7826):
 * offers "Keep suspended" on an agent the hub suspended (reason idle or
 * stalled), which converts it to a user suspension. Presentation only: the
 * hub checks the experiment before converting. Default ON.
 */
export const IDLE_SUSPEND_FLAG = 'lifecycle.idle_suspend';

/** Whether idle-suspend UI surfaces are enabled in this session. */
export function idleSuspendEnabled(): boolean {
  return isFeatureEnabled(IDLE_SUSPEND_FLAG);
}

/**
 * Top-level Inbox dashboard (web.inbox_dashboard, ptone/scion#8962):
 * gates the Profile Inbox page, Inbox nav section/badge, and bell discovery
 * link. Presentation only: the hub enforces the experiment on
 * GET /api/v1/users/me/inbox/summary (404 while off) and user.*.inbox SSE
 * invalidation hints. Default OFF.
 */
export const INBOX_DASHBOARD_FLAG = 'web.inbox_dashboard';

/** Whether the Inbox dashboard UI surfaces are enabled in this session. */
export function isInboxDashboardEnabled(): boolean {
  return isFeatureEnabled(INBOX_DASHBOARD_FLAG);
}

/**
 * Jira Cloud integration (hub.jira_integration, ptone/scion#10054):
 * gates the Admin -> Integrations -> Jira tab and Project Settings Jira card.
 * Presentation only: the hub enforces the experiment on /api/v1/jira* (404 while off).
 * Default OFF.
 */
export const JIRA_INTEGRATION_FLAG = 'hub.jira_integration';

/** Whether Jira Cloud integration UI surfaces are enabled in this session. */
export function jiraIntegrationEnabled(): boolean {
  return isFeatureEnabled(JIRA_INTEGRATION_FLAG);
}

/**
 * Jira Cloud events as triggers (hub.jira_triggers, ptone/scion#10057):
 * gates Jira trigger authoring, source card, event columns/detail, and field
 * palette UI surfaces. Requires `hub.triggers` and `hub.jira_integration` as
 * well: the hub enforces all three flags server-side, while the web flag
 * affects presentation only. Default OFF.
 */
export const JIRA_TRIGGERS_FLAG = 'hub.jira_triggers';

/** Whether Jira Cloud trigger UI surfaces are enabled in this session. */
export function jiraTriggersEnabled(): boolean {
  return triggersEnabled() && jiraIntegrationEnabled() && isFeatureEnabled(JIRA_TRIGGERS_FLAG);
}

/**
 * Workload Identity setup for minted service accounts
 * (hub.k8s_workload_identity_setup, ptone/scion#3329 phase 5): shows the
 * per-target Workload Identity binding lines in the service account mint
 * dialog and the Workload Identity binding column and per-target details in
 * the service account status view. Presentation only: the hub checks the
 * experiment server-side before making any IAM grant or reading IAM policy.
 * Default OFF.
 */
export const K8S_WORKLOAD_IDENTITY_SETUP_FLAG = 'hub.k8s_workload_identity_setup';

/** Whether Workload Identity setup UI surfaces are enabled in this session. */
export function k8sWorkloadIdentitySetupEnabled(): boolean {
  return isFeatureEnabled(K8S_WORKLOAD_IDENTITY_SETUP_FLAG);
}

/**
 * Native MCP client OAuth login and verification flow (hub.mcp_client_auth,
 * ptone/scion#10066): gates the private per-agent MCP auth review page
 * (`/agents/:id/mcp-auth`). Presentation only: the hub enforces the experiment
 * on all `/api/v1/agents/:id/mcp-auth/*` endpoints (404 while off).
 * Default OFF.
 */
export const MCP_CLIENT_AUTH_FLAG = 'hub.mcp_client_auth';

/** Whether the private MCP client auth review UI is enabled in this session. */
export function mcpClientAuthEnabled(): boolean {
  return isFeatureEnabled(MCP_CLIENT_AUTH_FLAG);
}

/**
 * MCP OAuth 2.1 Authorization Server (hub.mcp_oauth, ptone/scion#11964):
 * gates the Settings -> Connected MCP Apps UI for managing authorized MCP
 * clients. Requires `hub.mcp_server` as well: the hub enforces both
 * experiments on all MCP OAuth and grant-management routes (404 while off).
 * Presentation only. Default OFF.
 */
export const MCP_OAUTH_FLAG = 'hub.mcp_oauth';

/** Whether MCP OAuth Connected Apps UI surfaces are enabled in this session. */
export function mcpOAuthEnabled(): boolean {
  return mcpServerEnabled() && isFeatureEnabled(MCP_OAUTH_FLAG);
}

/**
 * MCP server (hub.mcp_server, ptone/scion#8137): exposes the server-layer
 * MCP server experiment flag for UI presentation alongside `hub.mcp_oauth`.
 * Presentation only. Default OFF.
 */
export const MCP_SERVER_FLAG = 'hub.mcp_server';

/** Whether the MCP server experiment is enabled in this session. */
export function mcpServerEnabled(): boolean {
  return isFeatureEnabled(MCP_SERVER_FLAG);
}

/**
 * Project message policies (hub.message_policies, ptone/scion#8047):
 * exposes the message-policies experiment flag for UI presentation.
 * Presentation only: the hub enforces the experiment (404 when off) and
 * permissions on every /api/v1/projects/{id}/message-policies* route.
 * Default OFF.
 */
export const MESSAGE_POLICIES_FLAG = 'hub.message_policies';

/** Whether project message policies UI surfaces are enabled in this session. */
export function messagePoliciesEnabled(): boolean {
  return isFeatureEnabled(MESSAGE_POLICIES_FLAG);
}

/**
 * Multi-identity user profiles (hub.multi_identity, ptone/scion#12661):
 * gates the Profile Settings Linked Identities card and self-service merge
 * flow, the Admin > Access Settings > Sign-in self-service merge toggle, and
 * the Admin > Users linked-identities inspection, merge modal, and merge
 * history views. Presentation only: the hub enforces the experiment (404 while
 * off) on all /api/v1/users/me/identities*, /api/v1/users/me/merge*, and
 * /api/v1/admin/users/*identities|merge* routes. Default OFF.
 */
export const MULTI_IDENTITY_FLAG = 'hub.multi_identity';

/** Whether Multi-Identity UI surfaces are enabled in this session. */
export function multiIdentityEnabled(): boolean {
  return isFeatureEnabled(MULTI_IDENTITY_FLAG);
}

/**
 * Never-suspend agents (lifecycle.never_suspend, ptone/scion#9178):
 * gates the Never suspend create checkbox, badge, edit toggle, force-suspend
 * confirmation dialog, and hub-wide agent list Traits pill. Presentation
 * only: the hub enforces the experiment on create, PATCH, suspend, and
 * auto-suspend sweeps. Default ON.
 */
export const NEVER_SUSPEND_FLAG = 'lifecycle.never_suspend';

/** Whether Never-suspend UI surfaces are enabled in this session. */
export function neverSuspendEnabled(): boolean {
  return isFeatureEnabled(NEVER_SUSPEND_FLAG);
}

/**
 * User presence trigger source (hub.presence_triggers, ptone/scion#12774):
 * gates the built-in user_presence trigger source kind and debounced
 * user_presence.online / user_presence.offline edge events. Presentation only:
 * the hub enforces hub.presence_triggers (alongside hub.triggers and
 * hub.user_presence) on trigger authoring and fire evaluation. Default OFF.
 */
export const PRESENCE_TRIGGERS_FLAG = 'hub.presence_triggers';

/** Whether the user_presence trigger source UI is enabled in this session. */
export function presenceTriggersEnabled(): boolean {
  return isFeatureEnabled(PRESENCE_TRIGGERS_FLAG);
}

/**
 * Editable profile display name (web.profile_display_name, ptone/scion#11176):
 * shows the Profile section and Display name field in Profile > Settings.
 * Presentation only: Hub validation, auditing, and live-row freshness apply
 * unconditionally. Default ON.
 */
export const PROFILE_DISPLAY_NAME_FLAG = 'web.profile_display_name';

/** Whether the Profile > Settings display name editor is enabled in this session. */
export function profileDisplayNameEnabled(): boolean {
  return isFeatureEnabled(PROFILE_DISPLAY_NAME_FLAG);
}

/**
 * Scion Applications (project.applications, ptone/scion#11027):
 * shows the Application Binding Card and Upgrade/Rollback/Detach dialogs on
 * project detail, and the "From application (git)…" option in New Project.
 * Presentation only: the hub enforces project.applications (and
 * project.template_bundles) on /api/v1/projects/{id}/app* and
 * /api/v1/projects/import with application.bind (404 while off). Default OFF.
 */
export const PROJECT_APPLICATIONS_FLAG = 'project.applications';

/** Whether Scion Application UI surfaces are enabled in this session. */
export function projectApplicationsEnabled(): boolean {
  return isFeatureEnabled(PROJECT_APPLICATIONS_FLAG);
}

/**
 * Project SSH git keys (git.project_ssh_key, ptone/scion#1421):
 * shows the Project -> Settings -> Git access card for SSH deploy keys and
 * pinned known_hosts, and the SSH remote hint on project creation. Presentation
 * only: the hub enforces git.project_ssh_key on /api/v1/projects/{id}/git/*
 * (404 while off) and on SSH git operations. Default OFF.
 */
export const PROJECT_SSH_KEY_FLAG = 'git.project_ssh_key';

/** Whether project SSH git key UI surfaces are enabled in this session. */
export function projectSshKeyEnabled(): boolean {
  return isFeatureEnabled(PROJECT_SSH_KEY_FLAG);
}

/**
 * Project template bundles (project.template_bundles, ptone/scion#1174):
 * shows the Export Template wizard on project detail, the "From exported
 * template…" inspection panel on New Project, and the post-import setup
 * checklist banner. Presentation only: the hub enforces project.template_bundles
 * on /api/v1/projects/{id}/export*, /api/v1/projects/import, and
 * /api/v1/projects/{id}/import-checklist (404 while off). Default OFF.
 */
export const PROJECT_TEMPLATE_BUNDLES_FLAG = 'project.template_bundles';

/** Whether project template bundle UI surfaces are enabled in this session. */
export function projectTemplateBundlesEnabled(): boolean {
  return isFeatureEnabled(PROJECT_TEMPLATE_BUNDLES_FLAG);
}

/**
 * Project per-template overrides (hub.project_template_overrides, ptone/scion#7880):
 * shows the Template Overrides editor on Project Settings and resolves per-template
 * override placeholders on Create Agent. Presentation only: the hub enforces
 * hub.project_template_overrides on GET/PUT /api/v1/projects/{id}/settings and
 * during agent config derivation. Default OFF.
 */
export const PROJECT_TEMPLATE_OVERRIDES_FLAG = 'hub.project_template_overrides';

/** Whether project per-template override UI surfaces are enabled in this session. */
export function projectTemplateOverridesEnabled(): boolean {
  return isFeatureEnabled(PROJECT_TEMPLATE_OVERRIDES_FLAG);
}

/**
 * SCIM 2.0 provisioning (hub.scim_provisioning): gates the
 * Admin -> Integrations -> SCIM tab for SCIM configuration and bearer token
 * management. Presentation only: the hub enforces the experiment on
 * /scim/v2/* and /api/v1/admin/scim/* (404 while off). Default OFF.
 */
export const SCIM_PROVISIONING_FLAG = 'hub.scim_provisioning';

/** Whether SCIM 2.0 provisioning admin UI surfaces are enabled in this session. */
export function scimProvisioningEnabled(): boolean {
  return isFeatureEnabled(SCIM_PROVISIONING_FLAG);
}

/**
 * Multi-provider SCM (scm.multi_provider, ptone/scion#1421):
 * enables GitLab, Azure DevOps, and Bitbucket presentation in remote display,
 * template/harness-config import, source refresh/commit links, and project
 * creation hints. Presentation only: the hub enforces scm.multi_provider on
 * GET /api/v1/scm/providers, import host policy, and git credential resolution.
 * Default OFF.
 */
export const SCM_MULTI_PROVIDER_FLAG = 'scm.multi_provider';

/** Whether multi-provider SCM UI surfaces are enabled in this session. */
export function scmMultiProviderEnabled(): boolean {
  return isFeatureEnabled(SCM_MULTI_PROVIDER_FLAG);
}

/**
 * System One provider administration (hub.system_one, ptone/scion#8044 / #8779):
 * gates the System One Providers admin navigation entry and page. Presentation
 * only: the hub enforces the experiment (404 when off) and admin permissions on
 * every /api/v1/admin/system-one/* route. Default ON.
 */
export const SYSTEM_ONE_FLAG = 'hub.system_one';

/** Whether System One admin UI surfaces are enabled in this session. */
export function systemOneEnabled(): boolean {
  return isFeatureEnabled(SYSTEM_ONE_FLAG);
}

/**
 * Hub-enforced telemetry (agent_policy.telemetry_enforcement, ptone/scion#9370):
 * shows the Admin Server Config "Enforce telemetry for all agents" toggle
 * (or a mismatch warning when stored while the experiment is off).
 * Presentation only: Hub enforces telemetry on create/PATCH/PUT/dispatch only
 * while the experiment is enabled. Default OFF.
 */
export const TELEMETRY_ENFORCEMENT_FLAG = 'agent_policy.telemetry_enforcement';

/** Whether Hub-enforced telemetry admin UI is enabled in this session. */
export function telemetryEnforcementEnabled(): boolean {
  return isFeatureEnabled(TELEMETRY_ENFORCEMENT_FLAG);
}

/**
 * Terminal touch key bar (web.terminal_key_bar, ptone/scion#9338):
 * shows an on-screen key bar below the terminal on touch-primary devices,
 * with a collapse toggle inside the bar. Presentation only. Default OFF.
 */
export const TERMINAL_KEY_BAR_FLAG = 'web.terminal_key_bar';

/**
 * Tokenomics operational quotas (tokenomics.operational_quotas,
 * ptone/scion#13114): shows weighted weekly operational quota pacing on
 * Profile Budgets and `llm_units` visibility in Admin Quotas. Requires
 * `tokenomics.usage_ledger` and `tokenomics.token_budgets` as well: the hub
 * enforces all three experiments on quota-weights and weighted budget routes
 * (404 while off). Presentation only. Default OFF.
 */
export const TOKENOMICS_OPERATIONAL_QUOTAS_FLAG = 'tokenomics.operational_quotas';

/** Whether Tokenomics operational quota UI surfaces are enabled in this session. */
export function operationalQuotasEnabled(): boolean {
  return (
    usageLedgerEnabled() &&
    tokenBudgetsEnabled() &&
    isFeatureEnabled(TOKENOMICS_OPERATIONAL_QUOTAS_FLAG)
  );
}

/**
 * Tokenomics pricing (tokenomics.pricing, ptone/scion#9266):
 * shows the Admin Pricing page (/admin/pricing) and estimated USD cost
 * displays across agent, project, user/profile, and metrics usage views.
 * Presentation only: the hub enforces `tokenomics.pricing` on all
 * /api/v1/admin/pricing/* routes (404 while off) and omits cost fields from
 * usage API responses while off. Default OFF.
 */
export const TOKENOMICS_PRICING_FLAG = 'tokenomics.pricing';

/** Whether Tokenomics pricing UI surfaces are enabled in this session. */
export function tokenomicsPricingEnabled(): boolean {
  return isFeatureEnabled(TOKENOMICS_PRICING_FLAG);
}

/**
 * Tokenomics raw-token budgets (tokenomics.token_budgets, ptone/scion#9243):
 * shows raw-token limits/entitlements in Admin Quotas, project/user/group
 * budget status and override controls, and the project unmeasured-harness
 * policy setting. Requires `tokenomics.usage_ledger` as well: the hub enforces
 * both experiments on every budget route and settings field (404 while off).
 * Presentation only. Default OFF.
 */
export const TOKENOMICS_TOKEN_BUDGETS_FLAG = 'tokenomics.token_budgets';

/** Whether Tokenomics raw-token budget UI surfaces are enabled in this session. */
export function tokenBudgetsEnabled(): boolean {
  return usageLedgerEnabled() && isFeatureEnabled(TOKENOMICS_TOKEN_BUDGETS_FLAG);
}

/**
 * Tokenomics Track 2 trajectory capture (tokenomics.trajectory_capture,
 * ptone/scion#9250): shows trajectory capture policy controls in project
 * settings, the Hub opt-out lock toggle in admin server configuration, and
 * the Trajectory tab on the agent detail page for users who also hold
 * project.trajectory.read. Presentation only: the hub enforces the experiment
 * and permissions on capture policy read/write endpoints, segment prepare/commit
 * routes, and trajectory segment list/download routes (404 while off, 403
 * without permission). Default OFF.
 */
export const TOKENOMICS_TRAJECTORY_CAPTURE_FLAG = 'tokenomics.trajectory_capture';

/** Whether Tokenomics Track 2 trajectory capture UI surfaces are enabled in this session. */
export function trajectoryCaptureEnabled(): boolean {
  return isFeatureEnabled(TOKENOMICS_TRAJECTORY_CAPTURE_FLAG);
}

/**
 * Tokenomics Track 1 usage ledger (tokenomics.usage_ledger, ptone/scion#9235):
 * shows the Usage panel on the agent detail page. Presentation only: the hub
 * enforces the experiment on GET /api/v1/agents/{id}/usage (404 while off) and
 * on ingest/attribution routes. Default OFF.
 */
export const TOKENOMICS_USAGE_LEDGER_FLAG = 'tokenomics.usage_ledger';

/** Whether the Tokenomics usage ledger UI surfaces are enabled in this session. */
export function usageLedgerEnabled(): boolean {
  return isFeatureEnabled(TOKENOMICS_USAGE_LEDGER_FLAG);
}

/**
 * Triggers and webhook endpoints (hub.triggers, ptone/scion#8064):
 * gates the Project Triggers page (/projects/:id/triggers) and the Triggers
 * header button on Project Detail. Presentation only: the hub enforces
 * `hub.triggers` on all webhook-endpoint, trigger, trigger-event, and
 * trigger-fire routes (404 while off). Default OFF.
 */
export const TRIGGERS_FLAG = 'hub.triggers';

/** Whether the Project Triggers UI is enabled in this session. */
export function triggersEnabled(): boolean {
  return isFeatureEnabled(TRIGGERS_FLAG);
}

/**
 * Force user delete (ptone/scion#2143): the admin users page offers to
 * force-delete a user who has agents and shows a deletion in
 * progress. Presentation only: the hub checks the experiment on the force
 * request and on the deletion resource. Default ON.
 */
export const USER_DELETE_FORCE_CASCADE_FLAG = 'hub.user_delete_force_cascade';

/**
 * Scion-wide user presence (hub.user_presence, ptone/scion#12774): gates the
 * Profile Settings presence visibility card and app-wide presence reporting.
 * Presentation only: the hub enforces `hub.user_presence` on
 * `/api/v1/presence*` and `/api/v1/projects/{projectId}/presence` (404 while
 * off). Default OFF.
 */
export const USER_PRESENCE_FLAG = 'hub.user_presence';

/** Whether Scion-wide user presence UI surfaces are enabled in this session. */
export function userPresenceEnabled(): boolean {
  return isFeatureEnabled(USER_PRESENCE_FLAG);
}

/**
 * View as member session toggle (hub.view_as_member, ptone/scion#8648):
 * shows the "View as member" switch in the profile sidebar for hub admins.
 * Presentation only: the hub enforces the experiment on enter; exit and the
 * active-mode banner are always available regardless of this flag. Default OFF.
 */
export const VIEW_AS_MEMBER_FLAG = 'hub.view_as_member';

/**
 * Voice debug transcript log (hub.voice_debug_transcript, ptone/scion#12597):
 * gates the opt-in per-user Voice debug transcript controls on /voice and the
 * read-only privacy statement section on /profile/voice. Presentation only:
 * the hub enforces both `hub.voice_mode` and `hub.voice_debug_transcript` on
 * `/api/v1/voice/debug-transcripts/*` (404 while off). Default OFF.
 */
export const VOICE_DEBUG_TRANSCRIPT_FLAG = 'hub.voice_debug_transcript';

/** Whether the opt-in Voice debug transcript UI is enabled in this session. */
export function voiceDebugTranscriptEnabled(): boolean {
  return isFeatureEnabled(VOICE_DEBUG_TRANSCRIPT_FLAG);
}

/**
 * Voice Mode (hub.voice_mode, ptone/scion#12200): gates the push-to-talk
 * Voice view (/voice), header mode switcher entry, and Profile -> Voice ->
 * Memory surfaces. Presentation only: the hub enforces `hub.voice_mode` on
 * GET /api/v1/voice/ws, /api/v1/voice/memory*, and server-side
 * Permissions-Policy headers. Default OFF.
 */
export const VOICE_MODE_FLAG = 'hub.voice_mode';

/** Whether Voice Mode UI surfaces are enabled in this session. */
export function voiceModeEnabled(): boolean {
  return isFeatureEnabled(VOICE_MODE_FLAG);
}

/**
 * Welcome project (hub.welcome_project): the Welcome project step of the
 * workstation setup wizard. Presentation only: the hub checks the
 * experiment on the welcome preview, install and skip routes. Default OFF.
 */
export const WELCOME_PROJECT_FLAG = 'hub.welcome_project';

/**
 * In-place shared-to-clone-per-agent workspace migration
 * (hub.workspace_migration, ptone/scion#10857): shows the "Migrate to Git
 * (clone per agent)..." project header action, migration dialog, progress
 * stepper, and post-migration banners. Presentation only: the hub enforces
 * the experiment on /api/v1/projects/{id}/workspace-migrations* (404 while
 * off). Default OFF.
 */
export const WORKSPACE_MIGRATION_FLAG = 'hub.workspace_migration';

/** Whether workspace migration UI surfaces are enabled in this session. */
export function workspaceMigrationEnabled(): boolean {
  return isFeatureEnabled(WORKSPACE_MIGRATION_FLAG);
}
