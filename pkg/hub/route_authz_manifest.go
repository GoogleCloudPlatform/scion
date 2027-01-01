// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hub

// routeAuthzManifest declares the authorization posture for every route
// registered in registerRoutes(). This variable is a lint-only artifact: it
// is not referenced at runtime by any Go code. Its sole consumer is
// hack/check-route-authz-manifest.sh, which lexically extracts the keys and
// compares them against the route registrations in server.go.
//
// Authorization postures:
//
//	public         — No authentication required (health checks, setup callbacks).
//	auth-flow      — Part of the authentication flow itself; skipped by auth middleware.
//	authenticated  — Requires valid user/agent session (via UnifiedAuthMiddleware).
//	admin          — Requires admin role (inline admin-role guard in handler).
//	workstation    — Requires workstation mode (requireWorkstation middleware).
//	workstation-admin — Workstation mode and a hub admin permission check.
//	broker-hmac    — Authenticated via runtime broker HMAC signature.
//	webhook        — Authenticated via webhook signature (e.g. GitHub X-Hub-Signature-256).
//	agent-token    — Authenticated via agent JWT token.
//	oidc-public    — Public OIDC metadata endpoints (no auth, conditionally registered).
//	scim-token     — Authenticated via SCIM 2.0 bearer token (UnifiedAuthMiddleware Step 0).
//
// When adding a new route:
//  1. Add its handler to registerRoutes() in server.go.
//  2. Add a manifest entry here declaring its authz posture.
//  3. Run make check-route-authz-manifest to verify.
//
// See hack/LINT-CONVENTIONS.md and ptone/scion#598.
//
//nolint:unused // Lint-only artifact: consumed by hack/check-route-authz-manifest.sh, not Go code.
var routeAuthzManifest = map[string]string{
	// ── Health and metrics ──────────────────────────────────────────────
	"/healthz": "public",        // No auth — health check
	"/readyz":  "public",        // No auth — readiness probe
	"/metrics": "authenticated", // Prometheus metrics — requires session

	// ── Authentication flow (skipped by UnifiedAuthMiddleware) ──────────
	"/api/v1/auth/login":                        "auth-flow", // Web frontend OAuth token exchange
	"/api/v1/auth/token":                        "auth-flow", // OAuth code exchange (unified)
	"/api/v1/auth/refresh":                      "auth-flow", // Token refresh
	"/api/v1/auth/validate":                     "auth-flow", // Token validation
	"/api/v1/auth/logout":                       "auth-flow", // Logout
	"/api/v1/auth/providers":                    "auth-flow", // OAuth provider discovery for CLI login
	"/api/v1/auth/cli/authorize":                "auth-flow", // CLI OAuth authorization URL
	"/api/v1/auth/cli/token":                    "auth-flow", // CLI OAuth token exchange
	"/api/v1/auth/cli/device":                   "auth-flow", // CLI device flow initiation
	"/api/v1/auth/cli/device/token":             "auth-flow", // CLI device flow token polling
	"/api/v1/auth/integrations/google/exchange": "auth-flow", // GE Google credential exchange — unauthenticated

	// ── Auth-adjacent (require session despite living under /auth) ──────
	"/api/v1/auth/me":            "authenticated", // "Who am I?" — requires valid session
	"/api/v1/auth/tokens":        "authenticated", // API token management — requires user session
	"/api/v1/auth/tokens/":       "authenticated", // API token by ID — requires user session
	"/api/v1/auth/invite/redeem": "authenticated", // Invite redemption — requires user session
	"/api/v1/auth/admin-status":  "authenticated", // Admin status check — requires valid session
	"/api/v1/auth/scopes":        "authenticated", // Auth scopes — requires valid session
	// User access credential for a peer hub — session or UAT with federation_token:mint; 404 while the experiment is off
	"POST /api/v1/auth/federation-token": "authenticated",

	// ── Authorization ──────────────────────────────────────────────────
	"/api/v1/authz/explain": "authenticated", // Authorization explain — requires valid session

	// ── Agents ─────────────────────────────────────────────────────────
	"/api/v1/agents":  "authenticated", // List/create agents
	"/api/v1/agents/": "authenticated", // Agent by ID

	// ── Projects ───────────────────────────────────────────────────────
	"/api/v1/projects":          "authenticated", // List/create projects
	"/api/v1/projects/register": "authenticated", // Project registration
	"/api/v1/projects/import":   "authenticated", // Project template bundle import
	"/api/v1/projects/":         "authenticated", // Project routes (by-id, nested resources)

	// ── Runtime brokers ────────────────────────────────────────────────
	"/api/v1/runtime-brokers":         "authenticated", // List/create runtime brokers
	"/api/v1/runtime-brokers/":        "authenticated", // Runtime broker routes
	"/api/v1/runtime-brokers/connect": "broker-hmac",   // WebSocket control channel — broker HMAC
	"/api/v1/attachment-deliveries/":  "broker-hmac",   // Attachment delivery capability redemption (broker credential, one 404)
	"/api/v1/apps/snapshots/":         "broker-hmac",   // Scion Application snapshot manifest & blob download URLs (broker HMAC)

	// ── Templates ──────────────────────────────────────────────────────
	"/api/v1/templates":  "authenticated", // List/create templates
	"/api/v1/templates/": "authenticated", // Template by ID

	// ── GCP service accounts ───────────────────────────────────────────
	"/api/v1/gcp-service-accounts":      "authenticated", // List GCP service accounts
	"/api/v1/gcp-service-accounts/":     "authenticated", // GCP service account by ID
	"/api/v1/gcp-service-accounts/mint": "authenticated", // Mint GCP service account credentials

	// ── Skills ─────────────────────────────────────────────────────────
	"/api/v1/skills":                    "authenticated", // List/create skills
	"/api/v1/skills/":                   "authenticated", // Skill by ID
	"/api/v1/skills/discover-directory": "authenticated", // Skill directory discovery

	// ── Skill registries ───────────────────────────────────────────────
	"/api/v1/skill-registries":  "authenticated", // List/create skill registries
	"/api/v1/skill-registries/": "authenticated", // Skill registry by ID

	// ── Harness configs ────────────────────────────────────────────────
	"/api/v1/harness-configs":  "authenticated", // List/create harness configs
	"/api/v1/harness-configs/": "authenticated", // Harness config by ID

	// ── Pre-start hooks (hub-scoped) ───────────────────────────────────
	"/api/v1/pre-start-hooks":  "authenticated", // List/create pre-start hooks
	"/api/v1/pre-start-hooks/": "authenticated", // Pre-start hook by ID

	// ── Users ──────────────────────────────────────────────────────────
	"/api/v1/users":  "authenticated", // List/create users
	"/api/v1/users/": "authenticated", // User by ID

	// ── Environment variables and secrets ──────────────────────────────
	"/api/v1/env":      "authenticated", // List/create env vars
	"/api/v1/env/":     "authenticated", // Env var by key
	"/api/v1/secrets":  "authenticated", // List/create secrets
	"/api/v1/secrets/": "authenticated", // Secret by key
	// Caller's own pending secrets (agent-written, awaiting approval);
	// session-only, own user ID only (resolveEnvSecretAccess).
	"/api/v1/pending-secrets":  "authenticated",
	"/api/v1/pending-secrets/": "authenticated",

	// ── Usage ──────────────────────────────────────────────────────────
	"/api/v1/usage/me":         "authenticated", // Caller's own quota usage (distinct from /api/v1/me/usage token usage)
	"/api/v1/me/usage":         "authenticated", // Caller's own Track 1 token usage (behind tokenomics.usage_ledger)
	"/api/v1/me/usage/budgets": "authenticated", // Caller's own token budgets (behind tokenomics.usage_ledger + tokenomics.token_budgets)
	"/api/v1/usage":            "admin",         // Global Track 1 token usage — hub.metrics.read (behind tokenomics.usage_ledger)

	// ── Session metrics ────────────────────────────────────────────────
	"/api/v1/metrics/session/": "authenticated", // Session metrics (DB-backed)

	// ── Groups and policies (hub permissions) ──────────────────────────
	"/api/v1/groups":    "authenticated", // List/create groups
	"/api/v1/groups/":   "authenticated", // Group routes
	"/api/v1/policies":  "authenticated", // List/create policies
	"/api/v1/policies/": "authenticated", // Policy routes

	// ── Principal resolution ───────────────────────────────────────────
	"/api/v1/users/me/groups": "authenticated", // My groups
	"/api/v1/principals/":     "authenticated", // Principal routes

	// ── Project visitor's own grants ───────────────────────────────────
	"/api/v1/users/me/visitor-grants": "authenticated", // Own visitor grants (visitor only; 404 for anyone else)
	"/api/v1/users/me/visitor-dms":    "authenticated", // Own DMs with agents (visitor only; 404 for anyone else)

	// ── User-scoped injected skills ────────────────────────────────────
	"/api/v1/users/me/injected-skills":  "authenticated", // List/create user injected skills
	"/api/v1/users/me/injected-skills/": "authenticated", // User injected skill by ID
	"/api/v1/users/me/templates":        "authenticated", // User-scoped templates
	"/api/v1/users/me/templates/":       "authenticated", // User-scoped template by ID

	// ── Agent delegation grants the caller issued ──────────────────────
	"/api/v1/users/me/delegations":            "authenticated", // GET: caller's issued grants; session/dev credential only (requireSessionCredentialFor)
	"/api/v1/users/me/delegations/revoke-all": "authenticated", // POST: revoke every grant the caller issued; session/dev credential only (requireSessionCredentialFor)

	// ── User-scoped terminal workspace ─────────────────────────────────
	"/api/v1/users/me/terminal-workspace": "authenticated", // GET/PUT: caller's own list; session/dev credential only (requireSessionCredentialFor)

	// ── User-scoped execution container registration ─────────────────────
	"/api/v1/users/me/exec-container": "authenticated", // GET/PUT/DELETE: caller's own registration; session/dev credential only (requireSessionCredentialFor)

	// ── Personal live-agent delegate (behind hub.voice_mode, ptone/scion#12181) ──
	"/api/v1/delegate":                           "authenticated", // GET: caller's own stable personal delegate; live active user standing
	"/api/v1/delegate/messages":                  "authenticated", // POST: outbound delegate-to-agent send; AuthorizeUserToAgent against caller's live identity
	"/api/v1/delegate/replies":                   "authenticated", // GET: caller's pending delegate replies; live recheck of owner standing and target access
	"/api/v1/delegate/replies/bulk-dismiss":      "authenticated", // POST: snapshot or explicit-ID bulk dismissal of caller's pending replies; session-only + live target recheck
	"/api/v1/delegate/replies/":                  "authenticated", // POST /{id}/ack: mark reply presented or acknowledged; owner-only + live target recheck
	"/api/v1/delegate/interactions":              "authenticated", // GET: caller's bounded 7d reload history (accepted dispatches + completed replies); live per-item target access recheck
	"/api/v1/delegate/interactions/clear-played": "authenticated", // POST: hide caller's previously played replies from Voice history; session-only + live target recheck
	"/api/v1/delegate/sources/":                  "authenticated", // GET /{message_id}: reopened voice recall source (reply or outbound view with body); live recheck of owner standing and target access

	// ── Profile decisions roll-up ──────────────────────────────────────
	"/api/v1/users/me/decisions":             "authenticated", // GET: caller's decisions across member projects; session or scoped UAT (project:read + inbox:read for DMs)
	"/api/v1/users/me/decisions/suggestions": "authenticated", // GET: caller's decision filter suggestions across member projects; session or scoped UAT (project:read + inbox:read for DMs)

	// ── Profile secret requests roll-up ────────────────────────────────
	"/api/v1/users/me/secret-requests": "authenticated", // GET: caller's open/resolved secret requests across member projects and DMs; interactive session only

	// ── Profile command requests roll-up ───────────────────────────────
	"/api/v1/users/me/command-requests": "authenticated", // GET: caller's open/resolved command requests as named approver; interactive session only

	// ── Profile inbox summary ──────────────────────────────────────────
	"/api/v1/users/me/inbox/summary":   "authenticated", // GET: caller's inbox summary across categories; session or UAT with inbox:read
	"/api/v1/users/me/messages/stream": "authenticated", // GET (SSE): caller's best-effort inbox message stream; session, UAT (inbox:read + REST conversation scopes), or project visitor (federation.project_visitors); gated by hub.mcp_server

	// ── Voice Mode WebSocket, user preset voice catalog, continuity, proactive & memory APIs ──
	"/api/v1/voice/ws":                                     "authenticated", // GET (WebSocket): interactive human session only; strict same-origin check; gated by hub.voice_mode
	"GET /api/v1/voice/voices":                             "authenticated", // GET: interactive human session only; sanitized preset voice catalog; gated by hub.voice_mode
	"GET /api/v1/voice/continuity":                         "authenticated", // GET: interactive human session only; owner-scoped voice continuity status; gated by hub.voice_mode
	"GET /api/v1/voice/proactive/preferences":              "authenticated", // GET: interactive human session only; proactive update preferences; gated by hub.voice_mode
	"PUT /api/v1/voice/proactive/preferences":              "authenticated", // PUT: interactive human session only; revisioned proactive update preferences; gated by hub.voice_mode
	"GET /api/v1/voice/proactive/devices/{installationId}": "authenticated", // GET: interactive human session only; per-browser-profile proactive device permission; gated by hub.voice_mode
	"PUT /api/v1/voice/proactive/devices/{installationId}": "authenticated", // PUT: interactive human session only; revisioned per-browser-profile proactive device permission; gated by hub.voice_mode
	"GET /api/v1/voice/updates":                            "authenticated", // GET: interactive human session only; cursor-paginated live-reverified proactive updates; gated by hub.voice_mode
	"POST /api/v1/voice/updates/{id}/action":               "authenticated", // POST: interactive human session only; revisioned proactive update triage action; gated by hub.voice_mode
	"GET /api/v1/voice/source-ref/{liveMessageId}":         "authenticated", // GET: interactive human session only; live re-authorization of cross-conversation source reference before Live-to-chat navigation; gated by hub.voice_mode
	"GET /api/v1/voice/memory":                             "authenticated", // GET: interactive human session only; caller's own voice memory; gated by hub.voice_mode
	"POST /api/v1/voice/memory":                            "authenticated", // POST: interactive human session only; create/replace caller's own voice memory; gated by hub.voice_mode
	"PATCH /api/v1/voice/memory/{id}":                      "authenticated", // PATCH: interactive human session only; update caller's own voice memory; gated by hub.voice_mode
	"DELETE /api/v1/voice/memory/{id}":                     "authenticated", // DELETE: interactive human session only; forget caller's own voice memory; gated by hub.voice_mode
	"POST /api/v1/voice/memory/clear":                      "authenticated", // POST: interactive human session only; clear caller's own voice memory; gated by hub.voice_mode
	"PUT /api/v1/voice/memory/pause":                       "authenticated", // PUT: interactive human session only; pause/resume caller's own voice memory; gated by hub.voice_mode
	"GET /api/v1/voice/debug-transcripts/status":           "authenticated", // GET: interactive human session only; owner-scoped voice debug transcript; gated by hub.voice_mode and hub.voice_debug_transcript
	"POST /api/v1/voice/debug-transcripts/start":           "authenticated", // POST: interactive human session only; owner-scoped voice debug transcript; gated by hub.voice_mode and hub.voice_debug_transcript
	"POST /api/v1/voice/debug-transcripts/stop":            "authenticated", // POST: interactive human session only; owner-scoped voice debug transcript; gated by hub.voice_mode and hub.voice_debug_transcript
	"GET /api/v1/voice/debug-transcripts/entries":          "authenticated", // GET: interactive human session only; owner-scoped voice debug transcript; gated by hub.voice_mode and hub.voice_debug_transcript
	"POST /api/v1/voice/debug-transcripts/export":          "authenticated", // POST: interactive human session only; owner-scoped voice debug transcript; gated by hub.voice_mode and hub.voice_debug_transcript
	"DELETE /api/v1/voice/debug-transcripts/sessions/{id}": "authenticated", // DELETE: interactive human session only; owner-scoped voice debug transcript; gated by hub.voice_mode and hub.voice_debug_transcript
	"DELETE /api/v1/voice/debug-transcripts":               "authenticated", // DELETE: interactive human session only; owner-scoped voice debug transcript; gated by hub.voice_mode and hub.voice_debug_transcript

	// ── Hub-scoped injected skills ─────────────────────────────────────
	"/api/v1/hub/settings/injected-skills": "authenticated", // GET: authenticated (any user), PUT: admin (role check in handler)

	// ── Broker registration ────────────────────────────────────────────
	"/api/v1/brokers":      "authenticated", // List/register brokers — requires session
	"/api/v1/brokers/join": "auth-flow",     // Broker join — uses join token, in isUnauthenticatedEndpoint
	"/api/v1/brokers/":     "authenticated", // Broker by ID routes

	// ── Broker plugin endpoints ────────────────────────────────────────
	"/api/v1/broker/inbound":                   "broker-hmac", // Broker inbound messages — broker HMAC
	"/api/v1/broker/inbound/routed":            "broker-hmac", // Broker inbound routed messages — broker HMAC
	"/api/v1/broker/inbound/attachments":       "broker-hmac", // Broker attachment upload — broker HMAC; sender authorized in handler
	"/api/v1/broker/inbound/attachments/check": "broker-hmac", // Broker attachment check — broker HMAC; writes nothing
	"/api/v1/broker/callback":                  "broker-hmac", // Broker callback delivery — broker HMAC
	"/api/v1/broker/projects":                  "broker-hmac", // Broker project listing — broker HMAC

	// ── Admin system endpoints ─────────────────────────────────────────
	"/api/v1/admin/maintenance":                                            "admin",         // Maintenance mode — requires admin role
	"/api/v1/admin/maintenance/operations":                                 "admin",         // Maintenance operations
	"/api/v1/admin/maintenance/operations/":                                "admin",         // Maintenance operation by ID
	"/api/v1/admin/maintenance/migrations/":                                "admin",         // Maintenance migrations
	"/api/v1/admin/attachments/backfill":                                   "admin",         // Legacy attachment backfill into artifact service
	"/api/v1/admin/maintenance/check-updates":                              "admin",         // Check for updates
	"/api/v1/admin/maintenance/update-available":                           "admin",         // Update availability status
	"/api/v1/admin/maintenance/restart":                                    "admin",         // Restart hub
	"/api/v1/admin/maintenance/update-status":                              "admin",         // Update status (version, installer, last update)
	"/api/v1/admin/maintenance/auto-update":                                "admin",         // Daily auto-update setting
	"/api/v1/admin/maintenance/releases":                                   "admin",         // Release catalog per channel
	"GET /api/v1/cli-releases/manifest":                                    "authenticated", // Hub-hosted CLI release manifest (behind hub.cli_releases)
	"GET /api/v1/cli-releases/{tag}/SHA256SUMS":                            "authenticated", // Hub-hosted CLI release SHA256SUMS (behind hub.cli_releases)
	"GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}":                    "authenticated", // Hub-hosted CLI release archive download (behind hub.cli_releases)
	"GET /api/v1/admin/maintenance/cli-releases":                           "admin",         // Admin inspect CLI release hosting config and catalog (behind hub.cli_releases)
	"PUT /api/v1/admin/maintenance/cli-releases/config":                    "admin",         // Admin update CLI release hosting config (behind hub.cli_releases)
	"POST /api/v1/admin/maintenance/cli-releases/mirror":                   "admin",         // Admin trigger GitHub CLI release mirror (behind hub.cli_releases)
	"POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}": "admin",         // Admin upload CLI release archive (behind hub.cli_releases)
	"DELETE /api/v1/admin/maintenance/cli-releases/{tag}":                  "admin",         // Admin delete CLI release (behind hub.cli_releases)
	"/api/v1/admin/scheduler":                                              "admin",         // Scheduler status
	"/api/v1/admin/allow-list":                                             "admin",         // Allow list management
	"/api/v1/admin/allow-list/":                                            "admin",         // Allow list by email
	"/api/v1/admin/federated-workloads":                                    "admin",         // Federated workload registration and listing
	"/api/v1/admin/federated-workloads/":                                   "admin",         // Federated workload read by ID
	"/api/v1/admin/users/invite/bulk":                                      "admin",         // Bulk user invite
	"/api/v1/admin/users/invite":                                           "admin",         // User invite
	"/api/v1/admin/users/{userId}/identities":                              "admin",         // Admin list user's linked external identities (hub.multi_identity)
	"/api/v1/admin/users/{userId}/identities/{id}":                         "admin",         // Admin unlink user's external identity (hub.multi_identity, session-only)
	"/api/v1/admin/users/merge/preview":                                    "admin",         // Admin duplicate-user merge preview (hub.multi_identity, user.merge, session-only)
	"/api/v1/admin/users/merge/commit":                                     "admin",         // Admin duplicate-user merge commit (hub.multi_identity, user.merge, session-only)
	"/api/v1/admin/users/merges":                                           "admin",         // Admin list completed user merges (hub.multi_identity)
	"/api/v1/admin/invites":                                                "admin",         // List invites
	"/api/v1/admin/invites/":                                               "admin",         // Invite by ID
	"/api/v1/admin/server-config/schema":                                   "admin",         // Server config schema
	"/api/v1/admin/server-config/sections/":                                "admin",         // Server config section reset
	"/api/v1/admin/server-config":                                          "admin",         // Server config
	"/api/v1/admin/branding/normalize-asset":                               "admin",         // Branding image upload normalisation (session only)
	"GET /api/v1/admin/branding/harness-icons":                             "admin",         // Branding custom harness icons list (session only)
	"GET /api/v1/admin/branding/harness-icons/{key}":                       "admin",         // Branding custom harness icon read (session only)
	"PUT /api/v1/admin/branding/harness-icons/{key}":                       "admin",         // Branding custom harness icon override write (session only)
	"DELETE /api/v1/admin/branding/harness-icons/{key}":                    "admin",         // Branding custom harness icon override delete (session only)
	"/api/v1/admin/project-defaults":                                       "admin",         // Project defaults
	"/api/v1/admin/agents/reset-auth-all":                                  "admin",         // Reset all agent auth
	"/api/v1/admin/gcp-quota":                                              "admin",         // GCP quota management
	"/api/v1/admin/delegation-adoption":                                    "admin",         // Delegation-provenance adoption status
	"/api/v1/admin/delegation-adoption/previews":                           "admin",         // Delegation-provenance adoption preview
	"/api/v1/admin/delegation-adoption/commits":                            "admin",         // Delegation-provenance adoption commit
	"/api/v1/admin/lifecycle-hooks":                                        "admin",         // Lifecycle hooks
	"/api/v1/admin/lifecycle-hooks/":                                       "admin",         // Lifecycle hook by ID
	"/api/v1/admin/validate-resources":                                     "admin",         // Validate resources
	"/api/v1/admin/integrations":                                           "admin",         // Integrations management
	"/api/v1/admin/integrations/teams/manifest":                            "admin",         // Teams manifest download
	"/api/v1/admin/integrations/":                                          "admin",         // Integration by name
	"/api/v1/admin/diagnostics/logs/stream":                                "admin",         // Diagnostics log stream
	"/api/v1/admin/diagnostics/logs":                                       "admin",         // Diagnostics logs
	"/api/v1/admin/health/summary":                                         "admin",         // Health summary
	"/api/v1/admin/orphaned-agents":                                        "admin",         // Orphaned and revoked agents (session only)
	"/api/v1/admin/runtime-orphans":                                        "admin",         // Runtime objects with no hub agent (session only)
	"/api/v1/admin/messaging":                                              "admin",         // Admin messaging
	"/api/v1/admin/messaging/divergence":                                   "admin",         // Admin messaging divergence check
	"/api/v1/admin/experiments":                                            "admin",         // Admin experiment overrides
	"/api/v1/admin/profiling":                                              "admin",         // Admin profiling switches (session only)
	"/api/v1/admin/chat-retention":                                         "admin",         // Admin chat retention settings (session only)
	"GET /api/v1/admin/voice":                                              "admin",         // Read Hub Voice Mode provider settings
	"PUT /api/v1/admin/voice":                                              "admin",         // Update Hub Voice Mode provider settings (session only)
	"DELETE /api/v1/admin/voice":                                           "admin",         // Reset Hub Voice Mode provider settings (session only)
	"GET /api/v1/admin/voice/voices":                                       "admin",         // Read Hub Voice Mode preset voice catalog
	"POST /api/v1/admin/voice/voices/refresh":                              "admin",         // Force refresh Hub Voice Mode preset voice catalog (session only)
	"/api/v1/admin/decision-retention":                                     "admin",         // Admin decision retention settings (session only)
	"/api/v1/admin/system-one/adapters":                                    "admin",         // System One provider adapter capabilities (session only; 404 when hub.system_one is off)
	"/api/v1/admin/system-one/instances":                                   "admin",         // System One provider instances (session only; 404 when hub.system_one is off)
	"/api/v1/admin/system-one/instances/":                                  "admin",         // System One provider instance by name, probe, and allowlisting projects (session only; 404 when hub.system_one is off)
	"/api/v1/admin/conduit/grant-keys/rotate":                              "admin",         // POST: rotate the conduit grant signing key; returns kids and timestamps only; 404 when hub.conduit is off
	"/api/v1/admin/conduit/grant-keys/revoke":                              "admin",         // POST {kid}: revoke a conduit grant key at once; returns the kid only; 404 when hub.conduit is off
	"/api/v1/admin/keys/status":                                            "admin",         // GET: this instance's server key status report (IDs, deadlines, counts; never key material); platform admin only; 404 when server.secret_rotation is off
	"/api/v1/admin/limits":                                                 "admin",         // Admin limits
	"/api/v1/admin/limits/":                                                "admin",         // Admin limit by ID
	"/api/v1/admin/entitlements/":                                          "admin",         // Admin entitlement by ID
	"/api/v1/admin/quota-weights":                                          "admin",         // Hub-wide operational quota weight schedule (behind tokenomics.operational_quotas)
	"/api/v1/admin/pricing/overrides":                                      "admin",         // Hub pricing overrides (behind tokenomics.pricing)
	"/api/v1/admin/pricing/overrides/":                                     "admin",         // Hub pricing override by ID (behind tokenomics.pricing)
	"/api/v1/admin/pricing/aliases":                                        "admin",         // Hub pricing aliases (behind tokenomics.pricing)
	"/api/v1/admin/pricing/aliases/":                                       "admin",         // Hub pricing alias by ID (behind tokenomics.pricing)
	"/api/v1/admin/pricing/catalog":                                        "admin",         // Hub pricing catalog lookup (behind tokenomics.pricing)
	"/api/v1/admin/pricing/quote":                                          "admin",         // Hub pricing quote preview (behind tokenomics.pricing)
	"/api/v1/admin/pricing/export":                                         "admin",         // Hub pricing config export (behind tokenomics.pricing)
	"/api/v1/admin/pricing/import":                                         "admin",         // Hub pricing config import (behind tokenomics.pricing)
	"GET /api/v1/avatars/catalog":                                          "authenticated", // Installed portable avatar pack catalog
	"GET /api/v1/avatars/packs/{id}/export":                                "authenticated", // Portable avatar pack export
	"GET /api/v1/admin/avatar-packs":                                       "admin",         // Admin list installed avatar packs
	"POST /api/v1/admin/avatar-packs/stage":                                "admin",         // Admin stage & validate avatar pack
	"POST /api/v1/admin/avatar-packs/install":                              "admin",         // Admin install staged avatar pack
	"DELETE /api/v1/admin/avatar-packs/{id}":                               "admin",         // Admin remove custom avatar pack version
	"GET /api/v1/admin/artifact-build-packs":                               "admin",         // Admin list Hub-wide HTML artifact build packs
	"POST /api/v1/admin/artifact-build-packs/validate":                     "admin",         // Admin validate HTML artifact build pack archive
	"POST /api/v1/admin/artifact-build-packs/install":                      "admin",         // Admin install HTML artifact build pack archive
	"POST /api/v1/admin/artifact-build-packs/{id}/{version}/retire":        "admin",         // Admin retire HTML artifact build pack version
	"GET /api/v1/admin/artifact-build-packs/{id}/{version}/export":         "admin",         // Admin export HTML artifact build pack version
	"/api/v1/admin/usage":                                                  "admin",         // Admin usage
	"/api/v1/admin/usage/":                                                 "admin",         // Admin usage by limit
	"/api/v1/admin/roles":                                                  "admin",         // Admin roles
	"/api/v1/admin/roles/":                                                 "admin",         // Admin role by ID
	"/api/v1/admin/roles/export":                                           "admin",         // Admin roles export
	"/api/v1/admin/roles/import":                                           "admin",         // Admin roles import
	"/api/v1/admin/role-bindings":                                          "admin",         // Admin role bindings
	"/api/v1/admin/role-bindings/replace":                                  "admin",         // Admin role binding atomic replace
	"/api/v1/admin/role-bindings/":                                         "admin",         // Admin role binding by ID
	"/api/v1/admin/permissions":                                            "admin",         // Admin permissions
	"/api/v1/admin/access-constraints":                                     "admin",         // Admin access constraints
	"/api/v1/admin/access-constraints/":                                    "admin",         // Admin access constraint by ID
	"/api/v1/admin/access-constraint-previews":                             "admin",         // Admin access constraint previews
	"/api/v1/admin/access-constraint-previews/":                            "admin",         // Admin access constraint preview by ID
	"/api/v1/admin/effective-access":                                       "admin",         // Admin effective access
	"/api/v1/admin/effective-permissions":                                  "admin",         // Admin effective permissions

	// ── Access constraint audit (method-scoped) ────────────────────────
	"GET /api/v1/admin/access-constraints/{id}/audit": "admin", // Constraint audit history — hub.audit.read (super-admin) via Decide in handler; denials return 404

	// ── Metrics dashboard (route guard: hub.metrics.read) ──────────────
	"/api/v1/metrics/":                "admin", // Hub-wide metrics dashboard — hub.metrics.read
	"/api/v1/admin/metrics-dashboard": "admin", // Legacy metrics dashboard path — hub.metrics.read

	// ── Notifications ──────────────────────────────────────────────────
	"/api/v1/notifications":  "authenticated", // List notifications
	"/api/v1/notifications/": "authenticated", // Notification routes

	// ── Messages ───────────────────────────────────────────────────────
	"/api/v1/messages":              "authenticated", // List messages
	"/api/v1/messages/":             "authenticated", // Message routes
	"/api/v1/message-channels":      "authenticated", // Message channels
	"/api/v1/conversations":         "authenticated", // List/create conversations
	"/api/v1/conversations/":        "authenticated", // Conversation routes (GET, DELETE/archive/unarchive behind hub.conversation_lifecycle, messages, reactions behind web.chat_reactions, watch, default-agent, participants, leave, attachment download)
	"/api/v1/conversations/resolve": "authenticated", // Resolve a conversation reference
	"/api/v1/conversations/bulk":    "authenticated", // Bulk archive/delete inactive conversations (behind hub.conversation_lifecycle)
	"/api/v1/thread-groups":         "authenticated", // List/create thread groups
	"/api/v1/thread-groups/":        "authenticated", // Thread group routes

	// ── Cross-project messaging ────────────────────────────────────────
	"/api/v1/messaging/capabilities":    "authenticated", // Messaging feature capabilities
	"/api/v1/messaging/targets/resolve": "authenticated", // Resolve a message target

	// ── Native chat (conditionally registered) ─────────────────────────
	"/api/v1/chat/prefs":                 "authenticated", // Chat preferences
	"/api/v1/chat/spaces":                "authenticated", // Chat spaces
	"/api/v1/chat/spaces/":               "authenticated", // Chat space routes
	"/api/v1/chat/conversations/":        "authenticated", // Chat conversation routes
	"/api/v1/chat/topics/":               "authenticated", // Chat topic routes
	"/api/v1/chat/dms":                   "authenticated", // Chat direct messages
	"/api/v1/chat/unread-count":          "authenticated", // Chat unread conversation count
	"/api/v1/chat/user-prefs":            "authenticated", // Chat user preferences
	"/api/v1/chat/presence":              "authenticated", // Chat presence
	"/api/v1/presence":                   "authenticated", // POST: Scion-wide user presence lease upsert (session-only, non-federated, active user; 404 while hub.user_presence is off)
	"/api/v1/presence/offline":           "authenticated", // POST: Scion-wide user presence client lease clear on unload (session-only, non-federated, active user; 404 while hub.user_presence is off)
	"/api/v1/chat/search":                "authenticated", // Chat search
	"/api/v1/decisions/":                 "authenticated", // Decision prompt decisions (read, answer)
	"/api/v1/decision-prompts/":          "authenticated", // Decision prompt set answers and dismissal
	"/api/v1/desktops/":                  "authenticated", // Project Desktops by id: get, delete, participants, control, stream (project-access checked in handler)
	"/api/v1/secret-requests/":           "authenticated", // Secret request card read, fulfill, and dismiss (session-only; agent.read / agent.attach)
	"/api/v1/command-requests/":          "authenticated", // Command request read, approve, and dismiss (session-only; recipient / named approver; 404 when hub.command_requests is off)
	"/api/v1/chat/stars":                 "authenticated", // Caller's starred messages in one conversation; 404 when the experiment is off
	"/api/v1/chat/stars/":                "authenticated", // Star state, star detail, star add/remove (caller's own); 404 when the experiment is off
	"/api/v1/chat/starred-conversations": "authenticated", // Caller's conversations with starred messages (the Starred rail); 404 when the experiment is off
	"/api/v1/chat/attachments":           "authenticated", // Chat attachments (agents: POST upload and GET probe only, chatAttachmentRoute)
	"/api/v1/chat/attachments/":          "authenticated", // Chat attachment by ID (never agents)

	// ── gs:// link fetch (native chat) ─────────────────────────────────
	"/api/v1/gcs/object": "authenticated", // GET: user identity only (handler); access derived from message readability, never client-supplied SA

	// ── Conduit (hub.conduit experiment) ───────────────────────────────
	"/api/v1/conduit/grant-keys":    "authenticated", // GET: public grant verification keys only; any signed-in identity; 404 when the experiment is off
	"/api/v1/desktop-guest/redeem":  "auth-flow",     // POST: one-use desktop guest bootstrap exchanged for a workload token; credential verified against the live launch in the handler (isDesktopGuestRequest); 404 unless hub.conduit and hub.desktops are on
	"/api/v1/desktop-guest/refresh": "auth-flow",     // POST: rotates a live desktop guest workload token after re-verifying the launch binding; same gating
	"/api/v1/conduit":               "agent-token",   // GET (WebSocket): conduit sessions; agent JWT (own agent row, agent:port:forward) or runtime broker HMAC (the shared /runtime-brokers/connect verifier; carries broker RPCs); 404 when the experiment is off

	// ── Artifacts ─────────────────────────────────────────────────────
	"/api/v1/artifacts":         "authenticated", // Artifact collection (publish; ?mine=1 list filtered per row); service checks artifact.* through artifacts.Host; 404 when artifacts are disabled
	"/api/v1/artifacts/":        "authenticated", // Artifact by ID; service checks artifact.* through artifacts.Host; 404 when artifacts are disabled
	"/api/v1/artifacts/shared/": "public",        // GET/HEAD: share-link read; the service resolves the link token in the path (hashed, one lookup) and answers 303 to the view route; rate limited; no session used; 404 when artifacts are disabled
	"/api/v1/artifacts/view/":   "public",        // GET/HEAD: one version's files under a short-lived view capability in the path, verified by the service on every request (no session used); 404 when artifacts are disabled

	// ── Port page view (hub.port_view experiment) ─────────────────────
	"/api/v1/portview/": "public", // ANY: an agent's exposed port served on the short-lived page link in the path, checked with the user's port access on every request (no session used for access); 404 when the experiment is off

	// ── Agent GCP identity ─────────────────────────────────────────────
	"/api/v1/agent/gcp-token":          "agent-token", // Agent GCP access token
	"/api/v1/agent/gcp-identity-token": "agent-token", // Agent GCP identity token
	"POST /api/v1/agent/secrets":       "agent-token", // Agent secret fetch
	"GET /api/v1/agent/hub":            "agent-token", // Agent hub metadata (hub_id)
	"/api/v1/agent/decisions":          "agent-token", // Agent decision list (self-scoped; 404 when web.decisions is off)
	"/api/v1/agent/decisions/":         "agent-token", // Agent decision show, interpreted answers, and withdraw (self-scoped; 404 when web.decisions is off)
	"/api/v1/agent/secret-requests":    "agent-token", // Agent secret-request list (self-scoped; 404 when hub.agent_secrets is off)
	"/api/v1/agent/secret-requests/":   "agent-token", // Agent secret-request withdraw (self-scoped; 404 when hub.agent_secrets is off)
	"/api/v1/agent/command-requests":   "agent-token", // Agent command-request list (self-scoped; 404 when hub.command_requests is off)
	"/api/v1/agent/command-requests/":  "agent-token", // Agent command-request withdraw (self-scoped; 404 when hub.command_requests is off)

	// ── Public settings ────────────────────────────────────────────────
	"/api/v1/settings/public":       "authenticated", // Public settings — requires session despite name
	"GET /api/v1/test-infra/status": "public",        // Test-identity gate status for the web banner — no auth (ptone/scion#4240)
	"POST /api/v1/csp-reports":      "public",        // Browser policy reports for the web pages — no auth, rate limited, log only (ptone/scion#5912)
	"/api/v1/experiments":           "authenticated", // Resolved experiment map — any signed-in identity (#2217)
	"GET /api/v1/scm/providers":     "authenticated", // Built-in SaaS SCM provider host table (ptone/scion#1421)
	"/api/v1/profiling":             "authenticated", // Profiling switches the web client acts on — any signed-in identity

	// ── GitHub App integration (method-scoped) ────────────────────────
	"GET /api/v1/github-app":                                "authenticated", // Get GitHub App config
	"PUT /api/v1/github-app":                                "authenticated", // Update GitHub App config
	"GET /api/v1/github-app/installations":                  "authenticated", // List GitHub App installations
	"POST /api/v1/github-app/installations":                 "authenticated", // Create GitHub App installation
	"GET /api/v1/github-app/installations/":                 "authenticated", // Get GitHub App installation by ID
	"PUT /api/v1/github-app/installations/":                 "authenticated", // Update GitHub App installation by ID
	"DELETE /api/v1/github-app/installations/":              "authenticated", // Delete GitHub App installation by ID
	"POST /api/v1/github-app/installations/discover":        "authenticated", // GitHub App discovery
	"POST /api/v1/github-app/sync-permissions":              "authenticated", // GitHub App permission sync
	"GET /api/v1/github-app/repo-routing":                   "authenticated", // List GitHub App trigger repo routing
	"PUT /api/v1/github-app/repo-routing/{owner}/{repo}":    "authenticated", // Set GitHub App trigger repo primary project
	"DELETE /api/v1/github-app/repo-routing/{owner}/{repo}": "authenticated", // Delete GitHub App trigger repo primary project
	"GET /api/v1/trigger-presets":                           "authenticated", // List trigger rule preset schemas (stateless; 404 when no preset source kind is enabled)
	"POST /api/v1/trigger-presets/compile":                  "authenticated", // Compile trigger rule preset form (optional project_id authorizes project read; 404 when no preset source kind is enabled)
	"GET /api/v1/message-policy-presets":                    "authenticated", // List built-in message policy presets (stateless; 404 when hub.message_policies is off)

	// ── Jira Cloud integration (method-scoped, gated by hub.jira_integration) ──
	"GET /api/v1/jira":                               "authenticated", // Get Jira Cloud site config and readiness
	"PUT /api/v1/jira":                               "authenticated", // Update Jira Cloud site config
	"DELETE /api/v1/jira":                            "authenticated", // Disconnect Jira Cloud site config
	"POST /api/v1/jira/webhook-secret/rotate":        "authenticated", // Rotate Jira Cloud webhook signing secret
	"GET /api/v1/jira/links":                         "authenticated", // List all Jira-linked Scion projects (admin overview)
	"GET /api/v1/jira/service-accounts":              "authenticated", // List Hub-pool Jira Atlassian service accounts
	"POST /api/v1/jira/service-accounts":             "authenticated", // Register a Hub-pool Jira Atlassian service account
	"PUT /api/v1/jira/service-accounts/{id}":         "authenticated", // Update a Hub-pool Jira Atlassian service account
	"DELETE /api/v1/jira/service-accounts/{id}":      "authenticated", // Delete a Hub-pool Jira Atlassian service account
	"POST /api/v1/jira/service-accounts/{id}/verify": "authenticated", // Verify a Hub-pool Jira Atlassian service account

	// ── SCIM 2.0 provisioning admin control plane (gated by hub.scim_provisioning, super-admin only) ──
	"GET /api/v1/admin/scim/config":              "authenticated", // Get effective SCIM 2.0 provisioning config
	"PUT /api/v1/admin/scim/config":              "authenticated", // Update SCIM 2.0 provisioning config (session only)
	"GET /api/v1/admin/scim/tokens":              "authenticated", // List SCIM 2.0 bearer token metadata
	"POST /api/v1/admin/scim/tokens":             "authenticated", // Create a SCIM 2.0 bearer token (session only)
	"POST /api/v1/admin/scim/tokens/{id}/revoke": "authenticated", // Revoke a SCIM 2.0 bearer token (session only)
	"DELETE /api/v1/admin/scim/tokens/{id}":      "authenticated", // Delete a SCIM 2.0 bearer token (session only)

	// ── SCIM 2.0 provisioning protocol surface (gated by hub.scim_provisioning + SCIMConfig.Enabled, SCIM bearer token only) ──
	"GET /scim/v2/ServiceProviderConfig": "scim-token", // SCIM 2.0 ServiceProviderConfig discovery
	"GET /scim/v2/ResourceTypes":         "scim-token", // SCIM 2.0 ResourceTypes discovery list
	"GET /scim/v2/ResourceTypes/{id}":    "scim-token", // SCIM 2.0 ResourceType discovery by ID
	"GET /scim/v2/Schemas":               "scim-token", // SCIM 2.0 Schemas discovery list
	"GET /scim/v2/Schemas/{id}":          "scim-token", // SCIM 2.0 Schema discovery by URN
	"GET /scim/v2/Users":                 "scim-token", // SCIM 2.0 list/filter human users
	"POST /scim/v2/Users":                "scim-token", // SCIM 2.0 provision human user
	"GET /scim/v2/Users/{id}":            "scim-token", // SCIM 2.0 get human user by ID
	"PUT /scim/v2/Users/{id}":            "scim-token", // SCIM 2.0 replace human user
	"PATCH /scim/v2/Users/{id}":          "scim-token", // SCIM 2.0 patch human user / offboard
	"DELETE /scim/v2/Users/{id}":         "scim-token", // SCIM 2.0 delete or deactivate human user
	"GET /scim/v2/Groups":                "scim-token", // SCIM 2.0 list/filter eligible groups
	"POST /scim/v2/Groups":               "scim-token", // SCIM 2.0 create group
	"GET /scim/v2/Groups/{id}":           "scim-token", // SCIM 2.0 get eligible group by ID
	"PUT /scim/v2/Groups/{id}":           "scim-token", // SCIM 2.0 replace eligible group & user members
	"PATCH /scim/v2/Groups/{id}":         "scim-token", // SCIM 2.0 patch eligible group & user members
	"DELETE /scim/v2/Groups/{id}":        "scim-token", // SCIM 2.0 delete eligible group

	// ── Hub test identities (test_identity.issue; 404 unless enabled) ──
	"POST /api/v1/test-identities":                     "authenticated", // Issue a test identity
	"GET /api/v1/test-identities":                      "authenticated", // List test identities
	"POST /api/v1/test-identities/{id}/token":          "authenticated", // Re-issue a test identity token
	"POST /api/v1/test-identities/{id}/web-login-code": "authenticated", // Mint a test identity web-login code
	"DELETE /api/v1/test-identities/{id}":              "authenticated", // Delete a test identity
	"POST /api/v1/test-identities/cleanup":             "authenticated", // Issuer-scoped cleanup of expired test identities
	"GET /api/v1/test-identities/provenance":           "authenticated", // Provenance of one resource
	"POST /api/v1/test-identities/admin":               "authenticated", // Issue an admin-kind test identity
	"POST /api/v1/test-identities/admin/revoke-all":    "authenticated", // Revoke every admin-kind test identity
	"GET /api/v1/test-identities/admin/{id}/residue":   "authenticated", // Residue report of an admin-kind test identity
	"POST /api/v1/test-identity-delegations":           "authenticated", // Create a workload issuer delegation (session only)
	"GET /api/v1/test-identity-delegations":            "authenticated", // List workload issuer delegations (session only)
	"DELETE /api/v1/test-identity-delegations/{id}":    "authenticated", // Revoke a workload issuer delegation (session only)

	// ── Platform account linking ───────────────────────────────────────
	"/api/v1/telegram/link":        "authenticated", // Telegram account linking
	"/api/v1/telegram/link/verify": "authenticated", // Telegram link verification
	"/api/v1/telegram/link/status": "authenticated", // Telegram link status
	"/api/v1/discord/link":         "authenticated", // Discord account linking
	"/api/v1/discord/link/verify":  "authenticated", // Discord link verification
	"/api/v1/discord/link/status":  "authenticated", // Discord link status
	"/api/v1/teams/link":           "authenticated", // Teams account linking
	"/api/v1/teams/link/verify":    "authenticated", // Teams link verification
	"/api/v1/teams/link/status":    "authenticated", // Teams link status
	"/api/v1/slack/link":           "authenticated", // Slack account linking
	"/api/v1/slack/link/verify":    "authenticated", // Slack link verification
	"/api/v1/slack/link/status":    "authenticated", // Slack link status

	// ── Resource import ────────────────────────────────────────────────
	"/api/v1/resources/import":   "authenticated", // Resource import (templates + harness-configs)
	"/api/v1/resources/discover": "authenticated", // Resource discovery

	// ── Webhooks ───────────────────────────────────────────────────────
	"/api/v1/webhooks/github":                         "webhook",       // GitHub webhook — signature verification
	"/api/v1/webhooks/jira":                           "webhook",       // Jira Cloud webhook — signature verification
	"/api/v1/hooks/{id}":                              "webhook",       // Generic webhook ingress — dual-posture HMAC or hub_token (webhook_endpoint.send)
	"/github-app/setup":                               "public",        // GitHub App post-install callback — browser redirect
	"/oauth/authorize":                                "public",        // MCP OAuth 2.1 authorization entry point — browser redirect
	"/api/v1/mcp-oauth/protected-resource-metadata":   "public",        // MCP OAuth 2.1 RFC 9728 PRM
	"/api/v1/mcp-oauth/authorization-server-metadata": "public",        // MCP OAuth 2.1 RFC 8414 AS metadata
	"/api/v1/mcp-oauth/token":                         "public",        // MCP OAuth 2.1 token exchange endpoint
	"/api/v1/mcp-oauth/register":                      "public",        // MCP OAuth 2.1 RFC 7591 dynamic client registration endpoint
	"/api/v1/mcp-oauth/revoke":                        "public",        // MCP OAuth 2.1 RFC 7009 token revocation endpoint
	"/api/v1/oauth/consent/{id}":                      "authenticated", // MCP OAuth 2.1 interactive human consent API
	"/api/v1/users/me/oauth-grants":                   "authenticated", // MCP OAuth 2.1 list caller's own connected-app grants
	"/api/v1/users/me/oauth-grants/{id}":              "authenticated", // MCP OAuth 2.1 revoke caller's own connected-app grant
	"/api/v1/mcp/connection-info":                     "authenticated", // Sanitized non-secret MCP connection info for authenticated interactive users
	"/api/v1/users/me/identities":                     "authenticated", // Multi-identity: list caller's linked identities (hub.multi_identity)
	"/api/v1/users/me/identities/link/start":          "authenticated", // Multi-identity: start Google OIDC PKCE link flow (hub.multi_identity, session-only + step-up)
	"/api/v1/users/me/identities/{id}/primary":        "authenticated", // Multi-identity: promote linked identity to primary (hub.multi_identity, session-only)
	"/api/v1/users/me/identities/{id}":                "authenticated", // Multi-identity: unlink non-last linked identity (hub.multi_identity, session-only + step-up)
	"/api/v1/users/me/merge/start":                    "authenticated", // Multi-identity: start self-service merge OIDC verification (hub.multi_identity, session-only + step-up)
	"/api/v1/users/me/merge/preview":                  "authenticated", // Multi-identity: preview self-service merge via POST ticketId (hub.multi_identity, session-only)
	"/api/v1/users/me/merge/commit":                   "authenticated", // Multi-identity: commit self-service merge (hub.multi_identity, session-only + step-up)

	// ── Workstation-only system endpoints ──────────────────────────────
	"/api/v1/system/identity":             "workstation-admin", // System identity
	"/api/v1/system/status":               "workstation",       // System status
	"/api/v1/system/check":                "workstation",       // System check
	"/api/v1/system/runtime":              "workstation",       // System runtime
	"/api/v1/system/init":                 "workstation",       // System init
	"/api/v1/system/images/pull":          "workstation",       // Image pull
	"/api/v1/system/images/build":         "workstation",       // Image build
	"/api/v1/system/apple-dns":            "workstation",       // Apple DNS helper
	"/api/v1/system/registry":             "workstation",       // System registry
	"/api/v1/system/workstation-settings": "workstation-admin", // Workstation settings
	"/api/v1/system/welcome/preview":      "workstation-admin", // Welcome project preview
	"/api/v1/system/welcome/install":      "workstation-admin", // Welcome project install
	"/api/v1/system/welcome/skip":         "workstation-admin", // Welcome project skip

	// ── Workstation-only filesystem endpoints ──────────────────────────
	"/api/v1/system/fs/list":          "workstation", // Filesystem listing
	"/api/v1/system/fs/mkdir":         "workstation", // Filesystem mkdir
	"/api/v1/system/fs/validate-path": "workstation", // Filesystem path validation

	// ── OIDC Identity Provider (conditionally registered) ──────────────
	"GET /.well-known/openid-configuration": "oidc-public", // OIDC discovery document
	"GET /.well-known/jwks.json":            "oidc-public", // OIDC JSON Web Key Set
	"POST /api/v1/agent/identity-token":     "agent-token", // Agent OIDC identity token
}
