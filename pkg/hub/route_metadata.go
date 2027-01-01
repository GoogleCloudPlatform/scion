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

import (
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
)

// RouteClassification categorizes routes by their authentication/authorization model.
type RouteClassification string

const (
	RoutePublic        RouteClassification = "public"        // No auth required
	RouteAuthenticated RouteClassification = "authenticated" // Identity required, no specific permission
	RoutePolicy        RouteClassification = "policy"        // Permission-checked via AuthzRequest/Decide
	RouteHubAdmin      RouteClassification = "hub-admin"     // Unscoped local platform admin only
	RouteWorkstation   RouteClassification = "workstation"   // Workstation token required
	RouteBrokerHMAC    RouteClassification = "broker-hmac"   // Broker HMAC authentication
	RouteAgentToken    RouteClassification = "agent-token"   // Agent JWT required
	RouteWebhook       RouteClassification = "webhook"       // Webhook signature verification
	RouteSCIM          RouteClassification = "scim"          // SCIM 2.0 bearer token required
)

// AgentStandingPolicy declares how delegation standing (agent_standing.go) is
// enforced for a RouteAgentToken route.
type AgentStandingPolicy string

const (
	// AgentStandingGuard enforces agentStandingForbidden in routeGuard for
	// every AgentIdentity caller before the handler runs. Use this for
	// agent-authenticated credential- or token-issuing routes.
	AgentStandingGuard AgentStandingPolicy = "guard"
	// AgentStandingHandler declares that the handler enforces delegation
	// standing itself (for example, when custom error mapping or per-item
	// admission applies). Still verified end-to-end by
	// TestAgentStanding_CredentialRoutesCoverage.
	AgentStandingHandler AgentStandingPolicy = "handler"
	// AgentStandingExempt declares that the route does not issue
	// credentials, tokens, or secrets; AgentStandingReason must explain why.
	AgentStandingExempt AgentStandingPolicy = "exempt"
)

// Route bearer target values (RouteMetadata.BearerTarget).
const (
	// routeBearerTargetNone keeps the route guard target {Type, ID: "hub"}.
	routeBearerTargetNone = ""
	// routeBearerTargetHubInstance makes the route guard check the
	// instance-level hub target hubScopedResource(Resource, "hub").
	routeBearerTargetHubInstance = "hub_instance"
	// routeBearerTargetHubCollection makes the route guard check a
	// collection-level request at the hub scope, with
	// hubCollectionEvidence(Permission).
	routeBearerTargetHubCollection = "hub_collection"
)

// routeGuardTarget returns the target and evidence the hub-admin route
// guard checks for a route that declares a Permission. A route opts in to a
// hub-level target through BearerTarget; without it the guard checks
// {Type: Resource, ID: "hub"}, which resolves to the hub scope only for the
// "hub" resource type. An unknown BearerTarget value returns ok=false, and
// the guard refuses the request as misconfigured.
func routeGuardTarget(meta RouteMetadata) (Resource, TargetScopeEvidence, bool) {
	switch meta.BearerTarget {
	case routeBearerTargetNone:
		return Resource{Type: meta.Resource, ID: "hub"}, TargetScopeEvidence{}, true
	case routeBearerTargetHubInstance:
		r := hubScopedResource(meta.Resource, "hub")
		r.ScopeKind = globalCatalogScopeKind(meta.Resource)
		return r, TargetScopeEvidence{}, true
	case routeBearerTargetHubCollection:
		r := Resource{Type: meta.Resource, ScopeKind: globalCatalogScopeKind(meta.Resource)}
		return r, hubCollectionEvidence(meta.Permission), true
	default:
		return Resource{}, TargetScopeEvidence{}, false
	}
}

// RouteMetadata describes the authorization requirements for a single route.
type RouteMetadata struct {
	// Pattern is the HTTP method+path registered on the mux (e.g., "GET /api/v1/agents").
	// For routes registered without a method prefix, Pattern is just the path.
	Pattern string

	// RouteID is a stable, unique identifier for this route (e.g., "agents.list", "projects.create").
	RouteID string

	// Classification determines which authorization model applies.
	Classification RouteClassification

	// Permission is the canonical permission ID required (from pkg/hub/permissions registry).
	// Only meaningful when Classification == RoutePolicy.
	Permission string

	// Resource is the resource type from the permission registry (e.g., "agent", "project").
	// Only meaningful when Classification == RoutePolicy.
	Resource string

	// Action is the action from the permission registry (e.g., "read", "create", "update").
	// Only meaningful when Classification == RoutePolicy.
	Action string

	// BearerTarget selects the hub-level target the RouteHubAdmin guard
	// checks for a route that declares a Permission (routeGuardTarget):
	// "" checks {Type: Resource, ID: "hub"}; "hub_instance" checks
	// hubScopedResource(Resource, "hub"); "hub_collection" checks a
	// collection-level request with hubCollectionEvidence(Permission).
	// It is set only on a route whose catalog operations admit a user
	// access token on the hub boundary, and never on a "hub" resource
	// route, whose target already resolves to the hub scope.
	BearerTarget string
	// SessionOnly, when set, is the catalog's session-only reason for the
	// route: the RouteHubAdmin guard refuses any credential other than an
	// interactive session or dev credential with a session-only refusal
	// (session_only_gate.go), before the permission decision.
	SessionOnly authzop.SessionOnlyReason
	// AlsoPermits lists further permissions the RouteHubAdmin guard
	// accepts in place of Permission, on the same target (the first
	// allowed decision admits the request). It is set only on a route whose
	// handler then checks the permission the request actually needs: POST
	// /api/v1/test-identities/admin admits test_identity.issue_super_admin
	// as well, so an issuer token scoped to exactly that capability reaches
	// the handler, which decides the requested kind's capability; POST
	// /api/v1/test-identities/{id}/web-login-code admits both admin kinds'
	// capabilities, and its handler requires the one the identity's kind
	// needs (WS4); POST /api/v1/test-identities/{id}/token admits both
	// admin kinds' capabilities so that an admin-scope workload delegation
	// reaches handleIssueTestAdminTokenThroughDelegation (X4b), while every
	// other caller gets 409 for an admin-kind identity or 404.
	AlsoPermits []string
	// VisitorMethods lists the HTTP methods on which the route admits a
	// visitor (a request whose identity is a *VisitorIdentity). routeGuard
	// refuses a visitor on every other method, and on every route whose
	// list is empty, with 403 and visitorRouteRefusalMessage, before the
	// handler runs (refuseVisitorRequest); an admitted visitor then passes
	// the classification's guard like any other identity. List only the
	// methods whose handler is safe for a visitor. validateVisitorRoutes
	// limits the list to authenticated and policy routes and to methods
	// the pattern serves. On a subtree pattern (one ending in "/") a
	// listed method admits a visitor only on the sub-paths
	// visitorAdmittedSubRoutes lists for the pattern and method, and only
	// when the sub-route's per-request check passes (admitVisitorSubRoute).
	VisitorMethods []string

	// AgentStanding declares how the agent delegation-standing check is
	// enforced on a RouteAgentToken route (AgentStandingGuard,
	// AgentStandingHandler, or AgentStandingExempt). Every RouteAgentToken
	// route must set it; validateAgentStandingRoutes refuses to start a
	// server otherwise. Non-RouteAgentToken routes must leave it empty.
	AgentStanding AgentStandingPolicy
	// AgentStandingReason documents why a RouteAgentToken route uses
	// AgentStandingHandler or AgentStandingExempt. Required for those two
	// policies and empty otherwise.
	AgentStandingReason string
}

// routeMetadataTable maps every registered mux pattern to its authorization metadata.
// Every route in registerRoutes() MUST have an entry here; the route coverage test
// enforces this invariant.
var routeMetadataTable = map[string]RouteMetadata{
	// -------------------------------------------------------------------------
	// Public: Health, metrics, and unauthenticated endpoints
	// -------------------------------------------------------------------------
	"/healthz": {
		Pattern: "/healthz", RouteID: "health.liveness",
		Classification: RoutePublic,
	},
	"/readyz": {
		Pattern: "/readyz", RouteID: "health.readiness",
		Classification: RoutePublic,
	},
	"/metrics": {
		Pattern: "/metrics", RouteID: "metrics.prometheus",
		Classification: RoutePublic,
	},

	// -------------------------------------------------------------------------
	// Public: Auth endpoints (login, token, providers, etc.)
	// -------------------------------------------------------------------------
	"/api/v1/auth/login": {
		Pattern: "/api/v1/auth/login", RouteID: "auth.login",
		Classification: RoutePublic,
	},
	"/api/v1/auth/token": {
		Pattern: "/api/v1/auth/token", RouteID: "auth.token",
		Classification: RoutePublic,
	},
	"/api/v1/auth/refresh": {
		Pattern: "/api/v1/auth/refresh", RouteID: "auth.refresh",
		Classification: RoutePublic,
	},
	"/api/v1/auth/validate": {
		Pattern: "/api/v1/auth/validate", RouteID: "auth.validate",
		Classification: RoutePublic,
	},
	// Logout accepts an authenticated session or succeeds idempotently without
	// one, matching isUnauthenticatedEndpoint in auth.go.
	"/api/v1/auth/logout": {
		Pattern: "/api/v1/auth/logout", RouteID: "auth.logout",
		Classification: RoutePublic,
	},
	"/api/v1/auth/providers": {
		Pattern: "/api/v1/auth/providers", RouteID: "auth.providers",
		Classification: RoutePublic,
	},
	"/api/v1/auth/integrations/google/exchange": {
		Pattern: "/api/v1/auth/integrations/google/exchange", RouteID: "auth.integrations.google.exchange",
		Classification: RoutePublic,
	},
	"/api/v1/auth/invite/redeem": {
		Pattern: "/api/v1/auth/invite/redeem", RouteID: "auth.invite.redeem",
		Classification: RoutePublic,
	},
	"/api/v1/auth/cli/authorize": {
		Pattern: "/api/v1/auth/cli/authorize", RouteID: "auth.cli.authorize",
		Classification: RoutePublic,
	},
	"/api/v1/auth/cli/token": {
		Pattern: "/api/v1/auth/cli/token", RouteID: "auth.cli.token",
		Classification: RoutePublic,
	},
	"/api/v1/auth/cli/device": {
		Pattern: "/api/v1/auth/cli/device", RouteID: "auth.cli.device",
		Classification: RoutePublic,
	},
	"/api/v1/auth/cli/device/token": {
		Pattern: "/api/v1/auth/cli/device/token", RouteID: "auth.cli.device.token",
		Classification: RoutePublic,
	},
	"/api/v1/settings/public": {
		Pattern: "/api/v1/settings/public", RouteID: "settings.public",
		Classification: RoutePublic,
	},
	"GET /api/v1/test-infra/status": {
		Pattern: "GET /api/v1/test-infra/status", RouteID: "testInfra.status",
		Classification: RoutePublic,
	},
	"POST /api/v1/csp-reports": {
		Pattern: "POST /api/v1/csp-reports", RouteID: "cspReports.create",
		Classification: RoutePublic,
	},
	"/github-app/setup": {
		Pattern: "/github-app/setup", RouteID: "github-app.setup",
		Classification: RoutePublic,
	},
	"/oauth/authorize": {
		Pattern: "/oauth/authorize", RouteID: "mcp-oauth.authorize",
		Classification: RoutePublic,
	},
	"/api/v1/mcp-oauth/protected-resource-metadata": {
		Pattern: "/api/v1/mcp-oauth/protected-resource-metadata", RouteID: "mcp-oauth.prm",
		Classification: RoutePublic,
	},
	"/api/v1/mcp-oauth/authorization-server-metadata": {
		Pattern: "/api/v1/mcp-oauth/authorization-server-metadata", RouteID: "mcp-oauth.as-metadata",
		Classification: RoutePublic,
	},
	"/api/v1/mcp-oauth/token": {
		Pattern: "/api/v1/mcp-oauth/token", RouteID: "mcp-oauth.token",
		Classification: RoutePublic,
	},
	"/api/v1/mcp-oauth/register": {
		Pattern: "/api/v1/mcp-oauth/register", RouteID: "mcp-oauth.register",
		Classification: RoutePublic,
	},
	"/api/v1/mcp-oauth/revoke": {
		Pattern: "/api/v1/mcp-oauth/revoke", RouteID: "mcp-oauth.revoke",
		Classification: RoutePublic,
	},
	"/api/v1/oauth/consent/{id}": {
		Pattern: "/api/v1/oauth/consent/{id}", RouteID: "mcp-oauth.consent",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/oauth-grants": {
		Pattern: "/api/v1/users/me/oauth-grants", RouteID: "mcp-oauth.grants.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/oauth-grants/{id}": {
		Pattern: "/api/v1/users/me/oauth-grants/{id}", RouteID: "mcp-oauth.grants.revoke",
		Classification: RouteAuthenticated,
	},
	"/api/v1/mcp/connection-info": {
		Pattern: "/api/v1/mcp/connection-info", RouteID: "mcp.connection-info",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/identities": {
		Pattern: "/api/v1/users/me/identities", RouteID: "users.me.identities.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/identities/link/start": {
		Pattern: "/api/v1/users/me/identities/link/start", RouteID: "users.me.identities.link.start",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/identities/{id}/primary": {
		Pattern: "/api/v1/users/me/identities/{id}/primary", RouteID: "users.me.identities.set_primary",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/identities/{id}": {
		Pattern: "/api/v1/users/me/identities/{id}", RouteID: "users.me.identities.unlink",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/merge/start": {
		Pattern: "/api/v1/users/me/merge/start", RouteID: "users.me.merge.start",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/merge/preview": {
		Pattern: "/api/v1/users/me/merge/preview", RouteID: "users.me.merge.preview",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/merge/commit": {
		Pattern: "/api/v1/users/me/merge/commit", RouteID: "users.me.merge.commit",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Public: OIDC discovery (method-prefixed)
	// -------------------------------------------------------------------------
	"GET /.well-known/openid-configuration": {
		Pattern: "GET /.well-known/openid-configuration", RouteID: "oidc.discovery",
		Classification: RoutePublic,
	},
	"GET /.well-known/jwks.json": {
		Pattern: "GET /.well-known/jwks.json", RouteID: "oidc.jwks",
		Classification: RoutePublic,
	},

	// -------------------------------------------------------------------------
	// Authenticated: User session endpoints
	// -------------------------------------------------------------------------
	"/api/v1/auth/me": {
		Pattern: "/api/v1/auth/me", RouteID: "auth.me",
		Classification: RouteAuthenticated,
		// handleAuthMe reads the caller's own profile. The pattern has no
		// method, so the mux serves every method, HEAD included; a
		// visitor is admitted on the reads only. The handler serves GET
		// and answers 405 to HEAD, as for any caller.
		VisitorMethods: []string{http.MethodGet, http.MethodHead},
	},
	"/api/v1/experiments": {
		Pattern: "/api/v1/experiments", RouteID: "experiments.resolved",
		Classification: RouteAuthenticated,
		// Visitors are admitted on GET only so standalone MCP servers can probe
		// ?name=hub.mcp_server with a visitor's credential; handleExperiments
		// refuses bare GET /api/v1/experiments for visitors with 403.
		VisitorMethods: []string{http.MethodGet},
	},
	"/api/v1/profiling": {
		Pattern: "/api/v1/profiling", RouteID: "profiling.client",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/scm/providers": {
		Pattern: "GET /api/v1/scm/providers", RouteID: "scm.providers.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/auth/admin-status": {
		Pattern: "/api/v1/auth/admin-status", RouteID: "auth.admin-status",
		Classification: RouteAuthenticated,
	},
	"/api/v1/auth/tokens": {
		Pattern: "/api/v1/auth/tokens", RouteID: "auth.tokens.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/auth/tokens/": {
		Pattern: "/api/v1/auth/tokens/", RouteID: "auth.tokens.byId",
		Classification: RouteAuthenticated,
	},
	"/api/v1/auth/scopes": {
		Pattern: "/api/v1/auth/scopes", RouteID: "auth.scopes",
		Classification: RouteAuthenticated,
	},
	// User access credential for a peer hub: the handler admits an
	// interactive session or a hub-boundary user access token carrying
	// federation_token:mint (handlers_federation_token.go).
	"POST /api/v1/auth/federation-token": {
		Pattern: "POST /api/v1/auth/federation-token", RouteID: "auth.federationToken",
		Classification: RouteAuthenticated,
	},
	"/api/v1/metrics/session/": {
		Pattern: "/api/v1/metrics/session/", RouteID: "metrics.session",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/groups": {
		Pattern: "/api/v1/users/me/groups", RouteID: "users.me.groups",
		Classification: RouteAuthenticated,
	},
	// A project visitor's own visitor grants (handleUserMeVisitorGrants):
	// GET only, and only for a visitor; any other identity gets 404.
	"/api/v1/users/me/visitor-grants": {
		Pattern: "/api/v1/users/me/visitor-grants", RouteID: "users.me.visitorGrants",
		Classification: RouteAuthenticated,
		VisitorMethods: []string{http.MethodGet},
	},
	// A project visitor's own DMs with agents (handleUserMeVisitorDMs):
	// GET only, and only for a visitor; any other identity gets 404.
	"/api/v1/users/me/visitor-dms": {
		Pattern: "/api/v1/users/me/visitor-dms", RouteID: "users.me.visitorDMs",
		Classification: RouteAuthenticated,
		VisitorMethods: []string{http.MethodGet},
	},
	"/api/v1/principals/": {
		Pattern: "/api/v1/principals/", RouteID: "principals.byId",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/injected-skills": {
		Pattern: "/api/v1/users/me/injected-skills", RouteID: "users.me.injectedSkills",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/injected-skills/": {
		Pattern: "/api/v1/users/me/injected-skills/", RouteID: "users.me.injectedSkills.byId",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/delegations": {
		Pattern: "/api/v1/users/me/delegations", RouteID: "users.me.delegations",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/delegations/revoke-all": {
		Pattern: "/api/v1/users/me/delegations/revoke-all", RouteID: "users.me.delegations.revokeAll",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/terminal-workspace": {
		Pattern: "/api/v1/users/me/terminal-workspace", RouteID: "users.me.terminalWorkspace",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/exec-container": {
		Pattern: "/api/v1/users/me/exec-container", RouteID: "users.me.execContainer",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate": {
		Pattern: "/api/v1/delegate", RouteID: "delegate.get",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate/messages": {
		Pattern: "/api/v1/delegate/messages", RouteID: "delegate.messages.send",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate/replies": {
		Pattern: "/api/v1/delegate/replies", RouteID: "delegate.replies.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate/replies/bulk-dismiss": {
		Pattern: "/api/v1/delegate/replies/bulk-dismiss", RouteID: "delegate.replies.bulkDismiss",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate/replies/": {
		Pattern: "/api/v1/delegate/replies/", RouteID: "delegate.replies.ack",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate/interactions": {
		Pattern: "/api/v1/delegate/interactions", RouteID: "delegate.interactions.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate/interactions/clear-played": {
		Pattern: "/api/v1/delegate/interactions/clear-played", RouteID: "delegate.interactions.clearPlayed",
		Classification: RouteAuthenticated,
	},
	"/api/v1/delegate/sources/": {
		Pattern: "/api/v1/delegate/sources/", RouteID: "delegate.sources.get",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/decisions": {
		Pattern: "/api/v1/users/me/decisions", RouteID: "users.me.decisions",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/decisions/suggestions": {
		Pattern: "/api/v1/users/me/decisions/suggestions", RouteID: "users.me.decisions.suggestions",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/secret-requests": {
		Pattern: "/api/v1/users/me/secret-requests", RouteID: "users.me.secretRequests",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/command-requests": {
		Pattern: "/api/v1/users/me/command-requests", RouteID: "users.me.commandRequests",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/inbox/summary": {
		Pattern: "/api/v1/users/me/inbox/summary", RouteID: "users.me.inbox.summary",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/messages/stream": {
		Pattern: "/api/v1/users/me/messages/stream", RouteID: "users.me.messages.stream",
		Classification: RouteAuthenticated,
		VisitorMethods: []string{http.MethodGet},
	},
	"/api/v1/users/me/templates": {
		Pattern: "/api/v1/users/me/templates", RouteID: "users.me.templates",
		Classification: RouteAuthenticated,
	},
	"/api/v1/users/me/templates/": {
		Pattern: "/api/v1/users/me/templates/", RouteID: "users.me.templates.byId",
		Classification: RouteAuthenticated,
	},
	"/api/v1/notifications": {
		Pattern: "/api/v1/notifications", RouteID: "notifications.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/notifications/": {
		Pattern: "/api/v1/notifications/", RouteID: "notifications.byId",
		Classification: RouteAuthenticated,
	},
	"/api/v1/messages": {
		Pattern: "/api/v1/messages", RouteID: "messages.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/messages/": {
		Pattern: "/api/v1/messages/", RouteID: "messages.byId",
		Classification: RouteAuthenticated,
	},
	"/api/v1/message-channels": {
		Pattern: "/api/v1/message-channels", RouteID: "messageChannels.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/conversations": {
		Pattern: "/api/v1/conversations", RouteID: "conversations.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/conversations/": {
		Pattern: "/api/v1/conversations/", RouteID: "conversations.byId",
		Classification: RouteAuthenticated,
		VisitorMethods: []string{http.MethodGet},
	},
	"/api/v1/conversations/resolve": {
		Pattern: "/api/v1/conversations/resolve", RouteID: "conversations.resolve",
		Classification: RouteAuthenticated,
	},
	"/api/v1/conversations/bulk": {
		Pattern: "/api/v1/conversations/bulk", RouteID: "conversations.bulk",
		Classification: RouteAuthenticated,
	},
	"/api/v1/thread-groups": {
		Pattern: "/api/v1/thread-groups", RouteID: "threadGroups.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/thread-groups/": {
		Pattern: "/api/v1/thread-groups/", RouteID: "threadGroups.byId",
		Classification: RouteAuthenticated,
	},

	// Cross-project messaging (Phase 3)
	"/api/v1/messaging/capabilities": {
		Pattern: "/api/v1/messaging/capabilities", RouteID: "messaging.capabilities",
		Classification: RouteAuthenticated,
	},
	"/api/v1/messaging/targets/resolve": {
		Pattern: "/api/v1/messaging/targets/resolve", RouteID: "messaging.targets.resolve",
		Classification: RouteAuthenticated,
	},

	"/api/v1/chat/user-prefs": {
		Pattern: "/api/v1/chat/user-prefs", RouteID: "chat.userPrefs",
		Classification: RouteAuthenticated,
	},
	"/api/v1/chat/presence": {
		Pattern: "/api/v1/chat/presence", RouteID: "chat.presence",
		Classification: RouteAuthenticated,
	},
	"/api/v1/presence": {
		Pattern: "/api/v1/presence", RouteID: "presence.update",
		Classification: RouteAuthenticated,
	},
	"/api/v1/presence/offline": {
		Pattern: "/api/v1/presence/offline", RouteID: "presence.offline",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Authenticated: Account linking
	// -------------------------------------------------------------------------
	"/api/v1/telegram/link": {
		Pattern: "/api/v1/telegram/link", RouteID: "telegram.link",
		Classification: RouteAuthenticated,
	},
	"/api/v1/telegram/link/verify": {
		Pattern: "/api/v1/telegram/link/verify", RouteID: "telegram.link.verify",
		Classification: RouteAuthenticated,
	},
	"/api/v1/telegram/link/status": {
		Pattern: "/api/v1/telegram/link/status", RouteID: "telegram.link.status",
		Classification: RouteAuthenticated,
	},
	"/api/v1/discord/link": {
		Pattern: "/api/v1/discord/link", RouteID: "discord.link",
		Classification: RouteAuthenticated,
	},
	"/api/v1/discord/link/verify": {
		Pattern: "/api/v1/discord/link/verify", RouteID: "discord.link.verify",
		Classification: RouteAuthenticated,
	},
	"/api/v1/discord/link/status": {
		Pattern: "/api/v1/discord/link/status", RouteID: "discord.link.status",
		Classification: RouteAuthenticated,
	},
	"/api/v1/teams/link": {
		Pattern: "/api/v1/teams/link", RouteID: "teams.link",
		Classification: RouteAuthenticated,
	},
	"/api/v1/teams/link/verify": {
		Pattern: "/api/v1/teams/link/verify", RouteID: "teams.link.verify",
		Classification: RouteAuthenticated,
	},
	"/api/v1/teams/link/status": {
		Pattern: "/api/v1/teams/link/status", RouteID: "teams.link.status",
		Classification: RouteAuthenticated,
	},
	"/api/v1/slack/link": {
		Pattern: "/api/v1/slack/link", RouteID: "slack.link",
		Classification: RouteAuthenticated,
	},
	"/api/v1/slack/link/verify": {
		Pattern: "/api/v1/slack/link/verify", RouteID: "slack.link.verify",
		Classification: RouteAuthenticated,
	},
	"/api/v1/slack/link/status": {
		Pattern: "/api/v1/slack/link/status", RouteID: "slack.link.status",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Policy: Agents
	// -------------------------------------------------------------------------
	"/api/v1/agents": {
		Pattern: "/api/v1/agents", RouteID: "agents.list",
		Classification: RoutePolicy,
		Permission:     "agent.read", Resource: "agent", Action: "read",
	},
	// -------------------------------------------------------------------------
	// Voice Mode WebSocket & user preset voice catalog (ptone/scion#12199, #12373)
	// Human interactive session only; gated by hub.voice_mode.
	// -------------------------------------------------------------------------
	"/api/v1/voice/ws": {
		Pattern: "/api/v1/voice/ws", RouteID: "voice.ws",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/voices": {
		Pattern: "GET /api/v1/voice/voices", RouteID: "voice.voices.list",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/continuity": {
		Pattern: "GET /api/v1/voice/continuity", RouteID: "voice.continuity.read",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/proactive/preferences": {
		Pattern: "GET /api/v1/voice/proactive/preferences", RouteID: "voice.proactive.preferences.get",
		Classification: RouteAuthenticated,
	},
	"PUT /api/v1/voice/proactive/preferences": {
		Pattern: "PUT /api/v1/voice/proactive/preferences", RouteID: "voice.proactive.preferences.put",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/proactive/devices/{installationId}": {
		Pattern: "GET /api/v1/voice/proactive/devices/{installationId}", RouteID: "voice.proactive.devices.get",
		Classification: RouteAuthenticated,
	},
	"PUT /api/v1/voice/proactive/devices/{installationId}": {
		Pattern: "PUT /api/v1/voice/proactive/devices/{installationId}", RouteID: "voice.proactive.devices.put",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/updates": {
		Pattern: "GET /api/v1/voice/updates", RouteID: "voice.updates.list",
		Classification: RouteAuthenticated,
	},
	"POST /api/v1/voice/updates/{id}/action": {
		Pattern: "POST /api/v1/voice/updates/{id}/action", RouteID: "voice.updates.action",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/source-ref/{liveMessageId}": {
		Pattern: "GET /api/v1/voice/source-ref/{liveMessageId}", RouteID: "voice.source_ref.get",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/memory": {
		Pattern: "GET /api/v1/voice/memory", RouteID: "voice.memory.list",
		Classification: RouteAuthenticated,
	},
	"POST /api/v1/voice/memory": {
		Pattern: "POST /api/v1/voice/memory", RouteID: "voice.memory.create",
		Classification: RouteAuthenticated,
	},
	"PATCH /api/v1/voice/memory/{id}": {
		Pattern: "PATCH /api/v1/voice/memory/{id}", RouteID: "voice.memory.update",
		Classification: RouteAuthenticated,
	},
	"DELETE /api/v1/voice/memory/{id}": {
		Pattern: "DELETE /api/v1/voice/memory/{id}", RouteID: "voice.memory.delete",
		Classification: RouteAuthenticated,
	},
	"POST /api/v1/voice/memory/clear": {
		Pattern: "POST /api/v1/voice/memory/clear", RouteID: "voice.memory.clear",
		Classification: RouteAuthenticated,
	},
	"PUT /api/v1/voice/memory/pause": {
		Pattern: "PUT /api/v1/voice/memory/pause", RouteID: "voice.memory.pause",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/debug-transcripts/status": {
		Pattern: "GET /api/v1/voice/debug-transcripts/status", RouteID: "voice.debugtranscript.status",
		Classification: RouteAuthenticated,
	},
	"POST /api/v1/voice/debug-transcripts/start": {
		Pattern: "POST /api/v1/voice/debug-transcripts/start", RouteID: "voice.debugtranscript.start",
		Classification: RouteAuthenticated,
	},
	"POST /api/v1/voice/debug-transcripts/stop": {
		Pattern: "POST /api/v1/voice/debug-transcripts/stop", RouteID: "voice.debugtranscript.stop",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/voice/debug-transcripts/entries": {
		Pattern: "GET /api/v1/voice/debug-transcripts/entries", RouteID: "voice.debugtranscript.entries",
		Classification: RouteAuthenticated,
	},
	"POST /api/v1/voice/debug-transcripts/export": {
		Pattern: "POST /api/v1/voice/debug-transcripts/export", RouteID: "voice.debugtranscript.export",
		Classification: RouteAuthenticated,
	},
	"DELETE /api/v1/voice/debug-transcripts/sessions/{id}": {
		Pattern: "DELETE /api/v1/voice/debug-transcripts/sessions/{id}", RouteID: "voice.debugtranscript.deletesession",
		Classification: RouteAuthenticated,
	},
	"DELETE /api/v1/voice/debug-transcripts": {
		Pattern: "DELETE /api/v1/voice/debug-transcripts", RouteID: "voice.debugtranscript.deleteall",
		Classification: RouteAuthenticated,
	},

	"/api/v1/agents/": {
		Pattern: "/api/v1/agents/", RouteID: "agents.byId",
		Classification: RoutePolicy,
		Permission:     "agent.read", Resource: "agent", Action: "read",
		// A visitor may only send a message: POST {agentId}/message
		// (visitorAdmittedSubRoutes).
		VisitorMethods: []string{http.MethodPost},
	},

	// -------------------------------------------------------------------------
	// Policy: Projects
	// -------------------------------------------------------------------------
	"/api/v1/projects": {
		Pattern: "/api/v1/projects", RouteID: "projects.list",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/projects/register": {
		Pattern: "/api/v1/projects/register", RouteID: "projects.register",
		Classification: RoutePolicy,
		// Register checks project.create (handleProjectRegister). Its
		// embedded-broker form is session-only.
		Permission: "project.create", Resource: "project", Action: "create",
	},
	"/api/v1/projects/import": {
		Pattern: "/api/v1/projects/import", RouteID: "projects.import",
		Classification: RoutePolicy,
		// Import checks project.create + owner grant (handleProjectImport)
		// behind the project.template_bundles experiment.
		Permission: "project.create", Resource: "project", Action: "create",
	},
	"/api/v1/projects/": {
		Pattern: "/api/v1/projects/", RouteID: "projects.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
		// A visitor may only send a message (POST
		// {projectId}/agents/{agentId}/message) and list and read the
		// project's agents in the visitor view (GET {projectId}/agents and
		// GET {projectId}/agents/{agentId}); see visitorAdmittedSubRoutes.
		VisitorMethods: []string{http.MethodGet, http.MethodPost},
	},

	// -------------------------------------------------------------------------
	// Policy: Runtime brokers
	// -------------------------------------------------------------------------
	"/api/v1/runtime-brokers": {
		Pattern: "/api/v1/runtime-brokers", RouteID: "runtimeBrokers.list",
		Classification: RoutePolicy,
		Permission:     "broker.read", Resource: "broker", Action: "read",
	},
	"/api/v1/runtime-brokers/": {
		Pattern: "/api/v1/runtime-brokers/", RouteID: "runtimeBrokers.byId",
		Classification: RoutePolicy,
		Permission:     "broker.read", Resource: "broker", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Policy: Templates
	// -------------------------------------------------------------------------
	"/api/v1/templates": {
		Pattern: "/api/v1/templates", RouteID: "templates.list",
		Classification: RoutePolicy,
		Permission:     "template.read", Resource: "template", Action: "read",
	},
	"/api/v1/templates/": {
		Pattern: "/api/v1/templates/", RouteID: "templates.byId",
		Classification: RoutePolicy,
		Permission:     "template.read", Resource: "template", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Policy: GCP service accounts
	// -------------------------------------------------------------------------
	"/api/v1/gcp-service-accounts": {
		Pattern: "/api/v1/gcp-service-accounts", RouteID: "gcpServiceAccounts.list",
		Classification: RoutePolicy,
		Permission:     "gcp_service_account.read", Resource: "gcp_service_account", Action: "read",
	},
	"/api/v1/gcp-service-accounts/mint": {
		Pattern: "/api/v1/gcp-service-accounts/mint", RouteID: "gcpServiceAccounts.mint",
		Classification: RoutePolicy,
		Permission:     "gcp_service_account.create", Resource: "gcp_service_account", Action: "create",
	},
	"/api/v1/gcp-service-accounts/": {
		Pattern: "/api/v1/gcp-service-accounts/", RouteID: "gcpServiceAccounts.byId",
		Classification: RoutePolicy,
		Permission:     "gcp_service_account.read", Resource: "gcp_service_account", Action: "read",
	},

	// gs:// link fetch: identity-only at the route level (any identity may
	// reach the handler); the handler itself requires a user identity and
	// derives every further check from the requested message, never from a
	// registry permission — see handleGCSObject.
	"/api/v1/gcs/object": {
		Pattern: "/api/v1/gcs/object", RouteID: "gcs.object",
		Classification: RouteAuthenticated,
	},

	// Conduit grant verification keys (public halves only), behind the
	// hub.conduit experiment. Any authenticated principal may read them.
	"/api/v1/conduit/grant-keys": {
		Pattern: "/api/v1/conduit/grant-keys", RouteID: "conduit.grant_keys",
		Classification: RouteAuthenticated,
	},
	// Trigger rule preset schemas and form compiler, open while any
	// preset-providing source is enabled. Mutates no state; compile with a
	// project_id authorizes project read in the handler.
	"GET /api/v1/trigger-presets": {
		Pattern: "GET /api/v1/trigger-presets", RouteID: "triggerPresets.list",
		Classification: RouteAuthenticated,
	},
	"POST /api/v1/trigger-presets/compile": {
		Pattern: "POST /api/v1/trigger-presets/compile", RouteID: "triggerPresets.compile",
		Classification: RouteAuthenticated,
	},
	// Built-in message policy presets catalog, gated behind
	// hub.message_policies (404 when off). Stateless and tenant-free.
	"GET /api/v1/message-policy-presets": {
		Pattern: "GET /api/v1/message-policy-presets", RouteID: "messagePolicyPresets.list",
		Classification: RouteAuthenticated,
	},
	// Conduit sessions (WebSocket), behind hub.conduit. Agent principals
	// authenticate with an agent token carrying agent:port:forward (the
	// handler reads the agent row); runtime broker principals authenticate
	// with broker HMAC through the shared /runtime-brokers/connect verifier,
	// and their sessions carry the hub's transient broker RPCs.
	// The two desktop guest routes authenticate their own credential (a
	// one-use bootstrap, or a workload token) against the live launch
	// binding in the handler; UnifiedAuthMiddleware passes only requests
	// carrying that credential kind (isDesktopGuestRequest). 404 unless
	// hub.conduit and hub.desktops are both on.
	"/api/v1/desktop-guest/redeem": {
		Pattern: "/api/v1/desktop-guest/redeem", RouteID: "desktop_guest.redeem",
		Classification: RoutePublic,
	},
	"/api/v1/desktop-guest/refresh": {
		Pattern: "/api/v1/desktop-guest/refresh", RouteID: "desktop_guest.refresh",
		Classification: RoutePublic,
	},
	"/api/v1/conduit": {
		Pattern: "/api/v1/conduit", RouteID: "conduit.session",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingHandler,
		AgentStandingReason: "handler checks scope and agent row before calling agentStandingForbidden in decideConduitAgent, and re-checks standing on in-band AuthRefresh",
	},

	// -------------------------------------------------------------------------
	// Policy: Artifacts (pkg/artifacts).
	// The service performs the fine-grained checks through artifacts.Host;
	// the share-link route authenticates by link token only.
	// -------------------------------------------------------------------------
	"/api/v1/artifacts": {
		Pattern: "/api/v1/artifacts", RouteID: "artifacts.list",
		Classification: RoutePolicy,
		Permission:     "artifact.read", Resource: "artifact", Action: "read",
	},
	"/api/v1/artifacts/": {
		Pattern: "/api/v1/artifacts/", RouteID: "artifacts.byId",
		Classification: RoutePolicy,
		Permission:     "artifact.read", Resource: "artifact", Action: "read",
	},
	"/api/v1/artifacts/shared/": {
		Pattern: "/api/v1/artifacts/shared/", RouteID: "artifacts.shared",
		Classification: RoutePublic,
	},
	// The view route serves one version's files to a sandboxed frame and
	// authenticates by the view capability in its path only (the service
	// verifies it on every request).
	"/api/v1/artifacts/view/": {
		Pattern: "/api/v1/artifacts/view/", RouteID: "artifacts.view",
		Classification: RoutePublic,
	},

	// -------------------------------------------------------------------------
	// Port page view (behind the hub.port_view experiment). The route serves
	// an agent's exposed port on the page link in its path only (the handler
	// checks it, and the user's port access, on every request).
	// -------------------------------------------------------------------------
	"/api/v1/portview/": {
		Pattern: "/api/v1/portview/", RouteID: "ports.view",
		Classification: RoutePublic,
	},

	// -------------------------------------------------------------------------
	// Policy: Skills
	// -------------------------------------------------------------------------
	"/api/v1/skills": {
		Pattern: "/api/v1/skills", RouteID: "skills.list",
		Classification: RoutePolicy,
		Permission:     "skill.read", Resource: "skill", Action: "read",
	},
	"/api/v1/skills/": {
		Pattern: "/api/v1/skills/", RouteID: "skills.byId",
		Classification: RoutePolicy,
		Permission:     "skill.read", Resource: "skill", Action: "read",
	},
	"/api/v1/skills/discover-directory": {
		Pattern: "/api/v1/skills/discover-directory", RouteID: "skills.discoverDirectory",
		Classification: RoutePolicy,
		Permission:     "skill.read", Resource: "skill", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Hub admin: Skill registries (admin-only management)
	// -------------------------------------------------------------------------
	"/api/v1/skill-registries": {
		Pattern: "/api/v1/skill-registries", RouteID: "skillRegistries.list",
		Classification: RouteHubAdmin,
		Permission:     "skill.register", Resource: "skill", Action: "register",
		BearerTarget: "hub_instance",
	},
	"/api/v1/skill-registries/": {
		Pattern: "/api/v1/skill-registries/", RouteID: "skillRegistries.byId",
		Classification: RouteHubAdmin,
		Permission:     "skill.register", Resource: "skill", Action: "register",
		BearerTarget: "hub_instance",
	},

	// -------------------------------------------------------------------------
	// Policy: Harness configs
	// -------------------------------------------------------------------------
	"/api/v1/harness-configs": {
		Pattern: "/api/v1/harness-configs", RouteID: "harnessConfigs.list",
		Classification: RoutePolicy,
		Permission:     "harness_config.read", Resource: "harness_config", Action: "read",
	},
	"/api/v1/harness-configs/": {
		Pattern: "/api/v1/harness-configs/", RouteID: "harnessConfigs.byId",
		Classification: RoutePolicy,
		Permission:     "harness_config.read", Resource: "harness_config", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Authenticated: Pre-start hooks (hub-scoped)
	// GET is open to any authenticated user (non-admins see redacted scripts);
	// POST/PUT/DELETE require admin — enforced by the handler.
	// -------------------------------------------------------------------------
	"/api/v1/pre-start-hooks": {
		Pattern: "/api/v1/pre-start-hooks", RouteID: "preStartHooks.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/pre-start-hooks/": {
		Pattern: "/api/v1/pre-start-hooks/", RouteID: "preStartHooks.byId",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Policy: Users
	// -------------------------------------------------------------------------
	"/api/v1/users": {
		Pattern: "/api/v1/users", RouteID: "users.list",
		Classification: RoutePolicy,
		Permission:     "user.read", Resource: "user", Action: "read",
	},
	"/api/v1/users/": {
		Pattern: "/api/v1/users/", RouteID: "users.byId",
		Classification: RoutePolicy,
		Permission:     "user.read", Resource: "user", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Policy: Environment variables and secrets
	// -------------------------------------------------------------------------
	"/api/v1/env": {
		Pattern: "/api/v1/env", RouteID: "env.list",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/env/": {
		Pattern: "/api/v1/env/", RouteID: "env.byKey",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/secrets": {
		Pattern: "/api/v1/secrets", RouteID: "secrets.list",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/secrets/": {
		Pattern: "/api/v1/secrets/", RouteID: "secrets.byKey",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Policy: Groups
	// -------------------------------------------------------------------------
	"/api/v1/groups": {
		Pattern: "/api/v1/groups", RouteID: "groups.list",
		Classification: RoutePolicy,
		Permission:     "group.read", Resource: "group", Action: "read",
	},
	"/api/v1/groups/": {
		Pattern: "/api/v1/groups/", RouteID: "groups.byId",
		Classification: RoutePolicy,
		Permission:     "group.read", Resource: "group", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Policy: Chat
	// -------------------------------------------------------------------------
	"/api/v1/chat/prefs": {
		Pattern: "/api/v1/chat/prefs", RouteID: "chat.prefs",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/chat/spaces": {
		Pattern: "/api/v1/chat/spaces", RouteID: "chat.spaces.list",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/chat/spaces/": {
		Pattern: "/api/v1/chat/spaces/", RouteID: "chat.spaces.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/chat/conversations/": {
		Pattern: "/api/v1/chat/conversations/", RouteID: "chat.conversations.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
		// A visitor may only read its own DM with an agent: GET
		// {dmKey}/messages, GET and POST {dmKey}/read
		// (visitorAdmittedSubRoutes).
		VisitorMethods: []string{http.MethodGet, http.MethodPost},
	},
	"/api/v1/chat/topics/": {
		Pattern: "/api/v1/chat/topics/", RouteID: "chat.topics.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/chat/dms": {
		Pattern: "/api/v1/chat/dms", RouteID: "chat.dms",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/chat/unread-count": {
		Pattern: "/api/v1/chat/unread-count", RouteID: "chat.unreadCount",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	// decisions.byId reads and answers a decision prompt decision; the
	// handler authorizes per conversation (read or send rights on the
	// prompt's thread or DM). 404 while web.decisions is off.
	"/api/v1/decisions/": {
		Pattern: "/api/v1/decisions/", RouteID: "decisions.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/decision-prompts/": {
		Pattern: "/api/v1/decision-prompts/", RouteID: "decisionprompts.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/desktops/": {
		Pattern: "/api/v1/desktops/", RouteID: "desktops.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/secret-requests/": {
		Pattern: "/api/v1/secret-requests/", RouteID: "secretrequests.byMessageId",
		Classification: RoutePolicy,
		Permission:     "agent.read", Resource: "agent", Action: "read",
	},
	"/api/v1/command-requests/": {
		Pattern: "/api/v1/command-requests/", RouteID: "commandrequests.byId",
		Classification: RoutePolicy,
		Permission:     "agent.read", Resource: "agent", Action: "read",
	},
	"/api/v1/chat/search": {
		Pattern: "/api/v1/chat/search", RouteID: "chat.search",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	// chat.stars and chat.stars.byId serve the caller's own starred
	// messages; every read and add also needs read access to the message's
	// thread (project.read), checked per conversation by the handler.
	"/api/v1/chat/stars": {
		Pattern: "/api/v1/chat/stars", RouteID: "chat.stars",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/chat/stars/": {
		Pattern: "/api/v1/chat/stars/", RouteID: "chat.stars.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	// chat.starredConversations is the Starred rail: the caller's own
	// conversations with stars, each kept only while the caller can read
	// it (project.read for a thread), checked per conversation by the
	// handler.
	"/api/v1/chat/starred-conversations": {
		Pattern: "/api/v1/chat/starred-conversations", RouteID: "chat.starredConversations",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	// chat.attachments.list and chat.attachments.byId are wrapped by
	// chatAttachmentRoute: an agent credential is admitted on the collection
	// only, for POST (upload) and GET (the capability probe), and must pass
	// agentMaySend there; the by-id route stays session and token only
	// (ptone/scion#4596). Neither route is on the delegated-agent admission
	// list.
	"/api/v1/chat/attachments": {
		Pattern: "/api/v1/chat/attachments", RouteID: "chat.attachments.list",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},
	"/api/v1/chat/attachments/": {
		Pattern: "/api/v1/chat/attachments/", RouteID: "chat.attachments.byId",
		Classification: RoutePolicy,
		Permission:     "project.read", Resource: "project", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Policy: Resource import/discover
	// -------------------------------------------------------------------------
	"/api/v1/resources/import": {
		Pattern: "/api/v1/resources/import", RouteID: "resources.import",
		Classification: RoutePolicy,
		Permission:     "template.create", Resource: "template", Action: "create",
	},
	"/api/v1/resources/discover": {
		Pattern: "/api/v1/resources/discover", RouteID: "resources.discover",
		Classification: RoutePolicy,
		Permission:     "template.read", Resource: "template", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Policies: CO1 cutover — all handlers return 410 Gone. Route guard
	// relaxed from RouteHubAdmin to RouteAuthenticated so the 410 reaches
	// the caller. OBS-5 removed policy.read/policy.list from all roles.
	// -------------------------------------------------------------------------
	"/api/v1/policies": {
		Pattern: "/api/v1/policies", RouteID: "policies.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/policies/": {
		Pattern: "/api/v1/policies/", RouteID: "policies.byId",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Authenticated: Authorization explain endpoint
	// -------------------------------------------------------------------------
	"/api/v1/authz/explain": {
		Pattern: "/api/v1/authz/explain", RouteID: "authz.explain",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Authenticated: Hub injected skills
	// GET is open to any authenticated user; PUT requires admin — enforced by handler.
	// -------------------------------------------------------------------------
	"/api/v1/hub/settings/injected-skills": {
		Pattern: "/api/v1/hub/settings/injected-skills", RouteID: "hub.settings.injectedSkills",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Hub admin: System administration
	// -------------------------------------------------------------------------
	"/api/v1/admin/maintenance": {
		Pattern: "/api/v1/admin/maintenance", RouteID: "admin.maintenance",
		Classification: RouteHubAdmin,
		Permission:     "hub.admin_mode.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/maintenance/operations": {
		Pattern: "/api/v1/admin/maintenance/operations", RouteID: "admin.maintenance.operations",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/operations/": {
		Pattern: "/api/v1/admin/maintenance/operations/", RouteID: "admin.maintenance.operations.byId",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/migrations/": {
		Pattern: "/api/v1/admin/maintenance/migrations/", RouteID: "admin.maintenance.migrations.byId",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/attachments/backfill": {
		Pattern: "/api/v1/admin/attachments/backfill", RouteID: "admin.attachments.backfill",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/check-updates": {
		Pattern: "/api/v1/admin/maintenance/check-updates", RouteID: "admin.maintenance.checkUpdates",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/update-available": {
		Pattern: "/api/v1/admin/maintenance/update-available", RouteID: "admin.maintenance.updateAvailable",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/restart": {
		Pattern: "/api/v1/admin/maintenance/restart", RouteID: "admin.maintenance.restart",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/update-status": {
		Pattern: "/api/v1/admin/maintenance/update-status", RouteID: "admin.maintenance.updateStatus",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/auto-update": {
		Pattern: "/api/v1/admin/maintenance/auto-update", RouteID: "admin.maintenance.autoUpdate",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/maintenance/releases": {
		Pattern: "/api/v1/admin/maintenance/releases", RouteID: "admin.maintenance.releases",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
	},
	// Hub-hosted CLI releases (gated by hub.cli_releases; ptone/scion#12743).
	"GET /api/v1/cli-releases/manifest": {
		Pattern: "GET /api/v1/cli-releases/manifest", RouteID: "cliReleases.manifest",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/cli-releases/{tag}/SHA256SUMS": {
		Pattern: "GET /api/v1/cli-releases/{tag}/SHA256SUMS", RouteID: "cliReleases.checksums",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}": {
		Pattern: "GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}", RouteID: "cliReleases.assetDownload",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/admin/maintenance/cli-releases": {
		Pattern: "GET /api/v1/admin/maintenance/cli-releases", RouteID: "admin.maintenance.cliReleases.get",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"PUT /api/v1/admin/maintenance/cli-releases/config": {
		Pattern: "PUT /api/v1/admin/maintenance/cli-releases/config", RouteID: "admin.maintenance.cliReleases.config",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"POST /api/v1/admin/maintenance/cli-releases/mirror": {
		Pattern: "POST /api/v1/admin/maintenance/cli-releases/mirror", RouteID: "admin.maintenance.cliReleases.mirror",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}": {
		Pattern: "POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}", RouteID: "admin.maintenance.cliReleases.uploadAsset",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"DELETE /api/v1/admin/maintenance/cli-releases/{tag}": {
		Pattern: "DELETE /api/v1/admin/maintenance/cli-releases/{tag}", RouteID: "admin.maintenance.cliReleases.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.maintenance.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"/api/v1/admin/scheduler": {
		Pattern: "/api/v1/admin/scheduler", RouteID: "admin.scheduler",
		Classification: RouteHubAdmin,
		Permission:     "hub.scheduler.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/allow-list": {
		Pattern: "/api/v1/admin/allow-list", RouteID: "admin.allowList",
		Classification: RouteHubAdmin,
		Permission:     "hub.allow_list.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/allow-list/": {
		Pattern: "/api/v1/admin/allow-list/", RouteID: "admin.allowList.byEmail",
		Classification: RouteHubAdmin,
		Permission:     "hub.allow_list.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/federated-workloads": {
		Pattern: "/api/v1/admin/federated-workloads", RouteID: "admin.federatedWorkloads",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/federated-workloads/": {
		Pattern: "/api/v1/admin/federated-workloads/", RouteID: "admin.federatedWorkloads.byId",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/users/invite/bulk": {
		Pattern: "/api/v1/admin/users/invite/bulk", RouteID: "admin.users.invite.bulk",
		Classification: RouteHubAdmin,
		Permission:     "user.invite", Resource: "user", Action: "invite",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/users/invite": {
		Pattern: "/api/v1/admin/users/invite", RouteID: "admin.users.invite",
		Classification: RouteHubAdmin,
		Permission:     "user.invite", Resource: "user", Action: "invite",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/users/{userId}/identities": {
		Pattern: "/api/v1/admin/users/{userId}/identities", RouteID: "admin.users.identities.list",
		Classification: RouteHubAdmin,
		Permission:     "user.update", Resource: "user", Action: "update",
	},
	"/api/v1/admin/users/{userId}/identities/{id}": {
		Pattern: "/api/v1/admin/users/{userId}/identities/{id}", RouteID: "admin.users.identities.unlink",
		Classification: RouteHubAdmin,
		Permission:     "user.update", Resource: "user", Action: "update",
	},
	"/api/v1/admin/users/merge/preview": {
		Pattern: "/api/v1/admin/users/merge/preview", RouteID: "admin.users.merge.preview",
		Classification: RouteHubAdmin,
		Permission:     "user.merge", Resource: "user", Action: "merge",
	},
	"/api/v1/admin/users/merge/commit": {
		Pattern: "/api/v1/admin/users/merge/commit", RouteID: "admin.users.merge.commit",
		Classification: RouteHubAdmin,
		Permission:     "user.merge", Resource: "user", Action: "merge",
	},
	"/api/v1/admin/users/merges": {
		Pattern: "/api/v1/admin/users/merges", RouteID: "admin.users.merges.list",
		Classification: RouteHubAdmin,
		Permission:     "user.update", Resource: "user", Action: "update",
	},
	"/api/v1/admin/invites": {
		Pattern: "/api/v1/admin/invites", RouteID: "admin.invites",
		Classification: RouteHubAdmin,
		Permission:     "user.invite", Resource: "user", Action: "invite",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/invites/": {
		Pattern: "/api/v1/admin/invites/", RouteID: "admin.invites.byId",
		Classification: RouteHubAdmin,
		Permission:     "user.invite", Resource: "user", Action: "invite",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/server-config/schema": {
		Pattern: "/api/v1/admin/server-config/schema", RouteID: "admin.serverConfig.schema",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/server-config/sections/": {
		Pattern: "/api/v1/admin/server-config/sections/", RouteID: "admin.serverConfig.sections.byId",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"/api/v1/admin/server-config": {
		Pattern: "/api/v1/admin/server-config", RouteID: "admin.serverConfig",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/project-defaults": {
		Pattern: "/api/v1/admin/project-defaults", RouteID: "admin.projectDefaults",
		Classification: RouteHubAdmin,
		Permission:     "hub.project_defaults.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/messaging": {
		Pattern: "/api/v1/admin/messaging", RouteID: "admin.messaging",
		Classification: RouteHubAdmin,
		Permission:     "hub.messaging.update", Resource: "hub", Action: "update",
	},
	"/api/v1/admin/experiments": {
		Pattern: "/api/v1/admin/experiments", RouteID: "admin.experiments",
		Classification: RouteHubAdmin,
		Permission:     "hub.experiments.update", Resource: "hub", Action: "update",
	},
	// Profiling switches (DB-only "profiling" section). Session only: no
	// token reads or writes them.
	"/api/v1/admin/profiling": {
		Pattern: "/api/v1/admin/profiling", RouteID: "admin.profiling",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"/api/v1/admin/branding/normalize-asset": {
		Pattern: "/api/v1/admin/branding/normalize-asset", RouteID: "admin.branding.normalizeAsset",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"GET /api/v1/admin/branding/harness-icons": {
		Pattern: "GET /api/v1/admin/branding/harness-icons", RouteID: "admin.branding.harnessIcons.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"GET /api/v1/admin/branding/harness-icons/{key}": {
		Pattern: "GET /api/v1/admin/branding/harness-icons/{key}", RouteID: "admin.branding.harnessIcons.get",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"PUT /api/v1/admin/branding/harness-icons/{key}": {
		Pattern: "PUT /api/v1/admin/branding/harness-icons/{key}", RouteID: "admin.branding.harnessIcons.put",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonHostOperations,
	},
	"DELETE /api/v1/admin/branding/harness-icons/{key}": {
		Pattern: "DELETE /api/v1/admin/branding/harness-icons/{key}", RouteID: "admin.branding.harnessIcons.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonHostOperations,
	},
	// Chat message retention settings (DB-only "chat_retention" section,
	// behind hub.chat_retention). Session only: the window decides what is
	// deleted, irreversibly, across every user's history.
	"/api/v1/admin/chat-retention": {
		Pattern: "/api/v1/admin/chat-retention", RouteID: "admin.chatRetention",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonIrreversibleCascade,
	},
	// Settled-decision retention settings (DB-only "decision_retention" section,
	// behind hub.decision_retention). Session only: the window decides what is
	// deleted, irreversibly, across every project's settled decision log.
	"/api/v1/admin/decision-retention": {
		Pattern: "/api/v1/admin/decision-retention", RouteID: "admin.decisionRetention",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonIrreversibleCascade,
	},
	// Hub Voice Mode provider settings (DB-only "voice" section).
	// Writes require an interactive Hub-admin session (session only).
	"GET /api/v1/admin/voice": {
		Pattern: "GET /api/v1/admin/voice", RouteID: "admin.voice.read",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"PUT /api/v1/admin/voice": {
		Pattern: "PUT /api/v1/admin/voice", RouteID: "admin.voice.update",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"DELETE /api/v1/admin/voice": {
		Pattern: "DELETE /api/v1/admin/voice", RouteID: "admin.voice.reset",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"GET /api/v1/admin/voice/voices": {
		Pattern: "GET /api/v1/admin/voice/voices", RouteID: "admin.voice.voices.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"POST /api/v1/admin/voice/voices/refresh": {
		Pattern: "POST /api/v1/admin/voice/voices/refresh", RouteID: "admin.voice.voices.refresh",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	// Conduit grant key rotation, behind hub.conduit. Returns kids and
	// timestamps only.
	"/api/v1/admin/conduit/grant-keys/rotate": {
		Pattern: "/api/v1/admin/conduit/grant-keys/rotate", RouteID: "admin.conduit.grantKeys.rotate",
		Classification: RouteHubAdmin,
		Permission:     "hub.conduit_grant_keys.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	// Conduit grant key revocation, behind hub.conduit. Removes a key at
	// once; returns the kid only.
	"/api/v1/admin/conduit/grant-keys/revoke": {
		Pattern: "/api/v1/admin/conduit/grant-keys/revoke", RouteID: "admin.conduit.grantKeys.revoke",
		Classification: RouteHubAdmin,
		Permission:     "hub.conduit_grant_keys.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	// Server key status, behind
	// server.secret_rotation. Deliberately no registered permission: the
	// guard falls back to requireAdmin, so only an unscoped platform admin
	// on a session or dev credential reads it, and it cannot be delegated.
	"/api/v1/admin/keys/status": {
		Pattern: "/api/v1/admin/keys/status", RouteID: "admin.keys.status",
		Classification: RouteHubAdmin,
	},
	// Bulk agent auth reset. Session only: a session-recovery route, like
	// revoke-sessions.
	"/api/v1/admin/agents/reset-auth-all": {
		Pattern: "/api/v1/admin/agents/reset-auth-all", RouteID: "admin.agents.resetAuthAll",
		Classification: RouteHubAdmin,
		Permission:     "hub.auth_reset.execute", Resource: "hub", Action: "execute",
		SessionOnly: authzop.ReasonSessionRecovery,
	},
	// Delegation-provenance adoption recovery: hub system admin on a session
	// or local development credential only (checked again in the handler).
	// Deliberately no registered permission, so it cannot be delegated.
	"/api/v1/admin/delegation-adoption": {
		Pattern: "/api/v1/admin/delegation-adoption", RouteID: "admin.delegationAdoption",
		Classification: RouteHubAdmin,
	},
	"/api/v1/admin/delegation-adoption/previews": {
		Pattern: "/api/v1/admin/delegation-adoption/previews", RouteID: "admin.delegationAdoption.previews",
		Classification: RouteHubAdmin,
	},
	"/api/v1/admin/delegation-adoption/commits": {
		Pattern: "/api/v1/admin/delegation-adoption/commits", RouteID: "admin.delegationAdoption.commits",
		Classification: RouteHubAdmin,
	},
	"/api/v1/admin/gcp-quota": {
		Pattern: "/api/v1/admin/gcp-quota", RouteID: "admin.gcpQuota",
		Classification: RouteHubAdmin,
		Permission:     "hub.health.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/lifecycle-hooks": {
		Pattern: "/api/v1/admin/lifecycle-hooks", RouteID: "admin.lifecycleHooks",
		Classification: RouteHubAdmin,
		Permission:     "hub.lifecycle_hooks.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/lifecycle-hooks/": {
		Pattern: "/api/v1/admin/lifecycle-hooks/", RouteID: "admin.lifecycleHooks.byId",
		Classification: RouteHubAdmin,
		Permission:     "hub.lifecycle_hooks.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/validate-resources": {
		Pattern: "/api/v1/admin/validate-resources", RouteID: "admin.validateResources",
		Classification: RouteHubAdmin,
		Permission:     "hub.validate.execute", Resource: "hub", Action: "execute",
	},
	"/api/v1/admin/integrations": {
		Pattern: "/api/v1/admin/integrations", RouteID: "admin.integrations",
		Classification: RouteHubAdmin,
		Permission:     "hub.integrations.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/integrations/teams/manifest": {
		Pattern: "/api/v1/admin/integrations/teams/manifest", RouteID: "admin.integrations.teamsManifest",
		Classification: RouteHubAdmin,
		Permission:     "hub.teams_manifest.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/integrations/": {
		Pattern: "/api/v1/admin/integrations/", RouteID: "admin.integrations.byName",
		Classification: RouteHubAdmin,
		Permission:     "hub.integrations.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/diagnostics/logs/stream": {
		Pattern: "/api/v1/admin/diagnostics/logs/stream", RouteID: "admin.diagnostics.logsStream",
		Classification: RouteHubAdmin,
		Permission:     "hub.diagnostics.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/diagnostics/logs": {
		Pattern: "/api/v1/admin/diagnostics/logs", RouteID: "admin.diagnostics.logs",
		Classification: RouteHubAdmin,
		Permission:     "hub.diagnostics.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/health/summary": {
		Pattern: "/api/v1/admin/health/summary", RouteID: "admin.health.summary",
		Classification: RouteHubAdmin,
		Permission:     "hub.health.read", Resource: "hub", Action: "read",
	},
	// Orphaned and revoked agents, an operator diagnostic under the
	// permission of the health summary. Session only (GOV_PENDING): its
	// token admission waits for its governance batch.
	"/api/v1/admin/orphaned-agents": {
		Pattern: "/api/v1/admin/orphaned-agents", RouteID: "admin.orphanedAgents",
		Classification: RouteHubAdmin,
		Permission:     "hub.health.read", Resource: "hub", Action: "read",
		SessionOnly: authzop.ReasonGovernancePending,
	},
	// Runtime objects no hub agent owns (ptone/scion#7930), an operator
	// diagnostic under the permission of the health summary. Session only
	// (GOV_PENDING).
	"/api/v1/admin/runtime-orphans": {
		Pattern: "/api/v1/admin/runtime-orphans", RouteID: "admin.runtimeOrphans",
		Classification: RouteHubAdmin,
		Permission:     "hub.health.read", Resource: "hub", Action: "read",
		SessionOnly: authzop.ReasonGovernancePending,
	},
	// System One provider instances (ptone/scion#8044; 404 while hub.system_one
	// is off). Session only (CREDENTIAL_MANAGEMENT): instances store and
	// exercise hub-scoped internal API keys.
	"/api/v1/admin/system-one/adapters": {
		Pattern: "/api/v1/admin/system-one/adapters", RouteID: "admin.systemOne.adapters",
		Classification: RouteHubAdmin,
		Permission:     "system_one_instance.read", Resource: "system_one_instance", Action: "read",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"/api/v1/admin/system-one/instances": {
		Pattern: "/api/v1/admin/system-one/instances", RouteID: "admin.systemOne.instances",
		Classification: RouteHubAdmin,
		Permission:     "system_one_instance.read", Resource: "system_one_instance", Action: "read",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"/api/v1/admin/system-one/instances/": {
		Pattern: "/api/v1/admin/system-one/instances/", RouteID: "admin.systemOne.instances.byName",
		Classification: RouteHubAdmin,
		Permission:     "system_one_instance.read", Resource: "system_one_instance", Action: "read",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"/api/v1/admin/messaging/divergence": {
		Pattern: "/api/v1/admin/messaging/divergence", RouteID: "admin.messaging.divergence",
		Classification: RouteHubAdmin,
		Permission:     "hub.diagnostics.read", Resource: "hub", Action: "read",
	},
	"/api/v1/metrics/": {
		Pattern: "/api/v1/metrics/", RouteID: "admin.metricsDashboard",
		Classification: RouteHubAdmin,
		Permission:     "hub.metrics.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/metrics-dashboard": {
		Pattern: "/api/v1/admin/metrics-dashboard", RouteID: "admin.metricsDashboard.legacy",
		Classification: RouteHubAdmin,
		Permission:     "hub.metrics.read", Resource: "hub", Action: "read",
	},
	"/api/v1/usage": {
		Pattern: "/api/v1/usage", RouteID: "hub.usage.read",
		Classification: RouteHubAdmin,
		Permission:     "hub.metrics.read", Resource: "hub", Action: "read",
	},

	// -------------------------------------------------------------------------
	// Hub admin: Quota management (PR-B3)
	// -------------------------------------------------------------------------
	"/api/v1/admin/limits": {
		Pattern: "/api/v1/admin/limits", RouteID: "admin.limits",
		Classification: RouteHubAdmin,
		Permission:     "quota.read", Resource: "quota", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/limits/": {
		Pattern: "/api/v1/admin/limits/", RouteID: "admin.limits.byId",
		Classification: RouteHubAdmin,
		Permission:     "quota.read", Resource: "quota", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/entitlements/": {
		Pattern: "/api/v1/admin/entitlements/", RouteID: "admin.entitlements.byId",
		Classification: RouteHubAdmin,
		Permission:     "quota.read", Resource: "quota", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/quota-weights": {
		Pattern: "/api/v1/admin/quota-weights", RouteID: "admin.quotaWeights",
		Classification: RouteHubAdmin,
		Permission:     "quota.read", Resource: "quota", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/usage": {
		Pattern: "/api/v1/admin/usage", RouteID: "admin.usage",
		Classification: RouteHubAdmin,
		Permission:     "quota.read", Resource: "quota", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/usage/": {
		Pattern: "/api/v1/admin/usage/", RouteID: "admin.usage.byLimit",
		Classification: RouteHubAdmin,
		Permission:     "quota.read", Resource: "quota", Action: "read",
		BearerTarget: "hub_instance",
	},

	// -------------------------------------------------------------------------
	// Hub admin: Pricing configuration (behind tokenomics.pricing, ptone/scion#9266)
	// -------------------------------------------------------------------------
	"/api/v1/admin/pricing/overrides": {
		Pattern: "/api/v1/admin/pricing/overrides", RouteID: "admin.pricing.overrides",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/pricing/overrides/": {
		Pattern: "/api/v1/admin/pricing/overrides/", RouteID: "admin.pricing.overrides.byId",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/pricing/aliases": {
		Pattern: "/api/v1/admin/pricing/aliases", RouteID: "admin.pricing.aliases",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/pricing/aliases/": {
		Pattern: "/api/v1/admin/pricing/aliases/", RouteID: "admin.pricing.aliases.byId",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/pricing/catalog": {
		Pattern: "/api/v1/admin/pricing/catalog", RouteID: "admin.pricing.catalog",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/pricing/quote": {
		Pattern: "/api/v1/admin/pricing/quote", RouteID: "admin.pricing.quote",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/pricing/export": {
		Pattern: "/api/v1/admin/pricing/export", RouteID: "admin.pricing.export",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/pricing/import": {
		Pattern: "/api/v1/admin/pricing/import", RouteID: "admin.pricing.import",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},

	// -------------------------------------------------------------------------
	// Portable avatar packs (catalog read/export and Hub admin stage/install/delete)
	// -------------------------------------------------------------------------
	"GET /api/v1/avatars/catalog": {
		Pattern: "GET /api/v1/avatars/catalog", RouteID: "avatars.catalog",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/avatars/packs/{id}/export": {
		Pattern: "GET /api/v1/avatars/packs/{id}/export", RouteID: "avatars.packs.export",
		Classification: RouteAuthenticated,
	},
	"GET /api/v1/admin/avatar-packs": {
		Pattern: "GET /api/v1/admin/avatar-packs", RouteID: "admin.avatarPacks.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
	},
	"POST /api/v1/admin/avatar-packs/stage": {
		Pattern: "POST /api/v1/admin/avatar-packs/stage", RouteID: "admin.avatarPacks.stage",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"POST /api/v1/admin/avatar-packs/install": {
		Pattern: "POST /api/v1/admin/avatar-packs/install", RouteID: "admin.avatarPacks.install",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"DELETE /api/v1/admin/avatar-packs/{id}": {
		Pattern: "DELETE /api/v1/admin/avatar-packs/{id}", RouteID: "admin.avatarPacks.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"GET /api/v1/admin/artifact-build-packs": {
		Pattern: "GET /api/v1/admin/artifact-build-packs", RouteID: "admin.artifactBuildPacks.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
		SessionOnly: authzop.ReasonCatalogAdministration,
	},
	"POST /api/v1/admin/artifact-build-packs/validate": {
		Pattern: "POST /api/v1/admin/artifact-build-packs/validate", RouteID: "admin.artifactBuildPacks.validate",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCatalogAdministration,
	},
	"POST /api/v1/admin/artifact-build-packs/install": {
		Pattern: "POST /api/v1/admin/artifact-build-packs/install", RouteID: "admin.artifactBuildPacks.install",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCatalogAdministration,
	},
	"POST /api/v1/admin/artifact-build-packs/{id}/{version}/retire": {
		Pattern: "POST /api/v1/admin/artifact-build-packs/{id}/{version}/retire", RouteID: "admin.artifactBuildPacks.retire",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCatalogAdministration,
	},
	"GET /api/v1/admin/artifact-build-packs/{id}/{version}/export": {
		Pattern: "GET /api/v1/admin/artifact-build-packs/{id}/{version}/export", RouteID: "admin.artifactBuildPacks.export",
		Classification: RouteHubAdmin,
		Permission:     "hub.config.read", Resource: "hub", Action: "read",
		SessionOnly: authzop.ReasonCatalogAdministration,
	},

	// -------------------------------------------------------------------------
	// Hub admin: Role management (PR-C1). The route guard checks role.read
	// on the hub-level role records for every method, so a hub-boundary
	// token needs role:read; every write method is checked again inline with
	// its own permission (role:create, role:update or role:delete on the
	// same records) and the delegation check on the role's permissions.
	// -------------------------------------------------------------------------
	"/api/v1/admin/roles": {
		Pattern: "/api/v1/admin/roles", RouteID: "admin.roles",
		Classification: RouteHubAdmin,
		Permission:     "role.read", Resource: "role", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/roles/export": {
		Pattern: "/api/v1/admin/roles/export", RouteID: "admin.roles.export",
		Classification: RouteHubAdmin,
		Permission:     "role.read", Resource: "role", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/roles/import": {
		Pattern: "/api/v1/admin/roles/import", RouteID: "admin.roles.import",
		Classification: RouteHubAdmin,
		Permission:     "role.read", Resource: "role", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/roles/": {
		Pattern: "/api/v1/admin/roles/", RouteID: "admin.roles.byId",
		Classification: RouteHubAdmin,
		Permission:     "role.read", Resource: "role", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/role-bindings": {
		Pattern: "/api/v1/admin/role-bindings", RouteID: "admin.roleBindings",
		// RouteAuthenticated: authorization is scope-aware and handled
		// inline. GET checks role_binding.read at hub scope. POST defers
		// to the membership service for project-scoped requests (project
		// owners need only project.manage, not hub-level role_binding.create)
		// for built-in project roles, and checks role_binding.create on the
		// hub-level binding records for custom project roles and
		// system-scoped requests.
		Classification: RouteAuthenticated,
	},
	"/api/v1/admin/role-bindings/replace": {
		Pattern: "/api/v1/admin/role-bindings/replace", RouteID: "admin.roleBindings.replace",
		// RouteAuthenticated: authorization is scope-aware and handled
		// inline. Built-in project -> built-in project replacements check
		// project.manage on the binding's project first (or hub-level
		// role_binding.delete + role_binding.create) and delegate to
		// ProjectMembershipService.UpdateMemberRole. System-scoped and
		// custom project-scoped replacements require hub-level
		// role_binding.delete + role_binding.create plus CanDelegate on the
		// new role (and session-only super-admin guards when replacing a
		// super-admin binding).
		Classification: RouteAuthenticated,
	},
	"/api/v1/admin/role-bindings/": {
		Pattern: "/api/v1/admin/role-bindings/", RouteID: "admin.roleBindings.byId",
		// RouteAuthenticated: authorization is method-aware and handled
		// inline, matching the collection endpoint's pattern.
		// GET /user/{userID} checks role_binding.read inline.
		// DELETE /{id} of a project-scoped binding checks project.manage on
		// the binding's project first and defers to the membership
		// service; otherwise it checks role_binding.delete at hub scope
		// (authorizeRoleBindingDelete).
		Classification: RouteAuthenticated,
	},
	"/api/v1/admin/permissions": {
		Pattern: "/api/v1/admin/permissions", RouteID: "admin.permissions",
		Classification: RouteHubAdmin,
		Permission:     "role.read", Resource: "role", Action: "read",
		BearerTarget: "hub_instance",
	},

	// -------------------------------------------------------------------------
	// Hub admin: Access Constraints (AC1). The route guard checks
	// access_constraint.read on the hub-level constraint records for every
	// method, so a hub-boundary token needs access_constraint:read; every
	// write method is checked again inline with access_constraint.admin on
	// the same records (access_constraint:admin). The preview routes check
	// access_constraint.admin in the guard.
	// -------------------------------------------------------------------------
	"/api/v1/admin/access-constraints": {
		Pattern: "/api/v1/admin/access-constraints", RouteID: "admin.accessConstraints",
		Classification: RouteHubAdmin,
		Permission:     "access_constraint.read", Resource: "access_constraint", Action: "read",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/access-constraints/": {
		Pattern: "/api/v1/admin/access-constraints/", RouteID: "admin.accessConstraints.byId",
		Classification: RouteHubAdmin,
		Permission:     "access_constraint.read", Resource: "access_constraint", Action: "read",
		BearerTarget: "hub_instance",
	},
	"GET /api/v1/admin/access-constraints/{id}/audit": {
		Pattern: "GET /api/v1/admin/access-constraints/{id}/audit", RouteID: "admin.accessConstraints.audit",
		Classification: RoutePolicy,
		Permission:     "hub.audit.read", Resource: "access_constraint", Action: "read",
	},
	"/api/v1/admin/access-constraint-previews": {
		Pattern: "/api/v1/admin/access-constraint-previews", RouteID: "admin.accessConstraintPreviews",
		Classification: RouteHubAdmin,
		Permission:     "access_constraint.admin", Resource: "access_constraint", Action: "preview",
		BearerTarget: "hub_instance",
	},
	"/api/v1/admin/access-constraint-previews/": {
		Pattern: "/api/v1/admin/access-constraint-previews/", RouteID: "admin.accessConstraintPreviews.byId",
		Classification: RouteHubAdmin,
		Permission:     "access_constraint.admin", Resource: "access_constraint", Action: "preview",
		BearerTarget: "hub_instance",
	},

	"/api/v1/admin/effective-access": {
		Pattern: "/api/v1/admin/effective-access", RouteID: "admin.effectiveAccess",
		Classification: RouteHubAdmin,
		Permission:     "hub.audit.read", Resource: "hub", Action: "read",
	},
	"/api/v1/admin/effective-permissions": {
		Pattern: "/api/v1/admin/effective-permissions", RouteID: "admin.effectivePermissions",
		Classification: RouteHubAdmin,
		Permission:     "role_binding.read", Resource: "role_binding", Action: "read",
		BearerTarget: "hub_instance",
	},

	// -------------------------------------------------------------------------
	// Authenticated: the caller's own pending secrets
	// -------------------------------------------------------------------------
	"/api/v1/pending-secrets": {
		Pattern: "/api/v1/pending-secrets", RouteID: "pendingSecrets.list",
		Classification: RouteAuthenticated,
	},
	"/api/v1/pending-secrets/": {
		Pattern: "/api/v1/pending-secrets/", RouteID: "pendingSecrets.decide",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Authenticated: Usage self-service
	// -------------------------------------------------------------------------
	"/api/v1/usage/me": {
		Pattern: "/api/v1/usage/me", RouteID: "usage.me",
		Classification: RouteAuthenticated,
	},
	"/api/v1/me/usage": {
		Pattern: "/api/v1/me/usage", RouteID: "me.usage",
		Classification: RouteAuthenticated,
	},
	"/api/v1/me/usage/budgets": {
		Pattern: "/api/v1/me/usage/budgets", RouteID: "me.usage.budgets",
		Classification: RouteAuthenticated,
	},

	// -------------------------------------------------------------------------
	// Hub admin: GitHub App (method-aware permission enforcement)
	// -------------------------------------------------------------------------
	"GET /api/v1/github-app": {
		Pattern: "GET /api/v1/github-app", RouteID: "githubApp.config.read",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.read", Resource: "hub", Action: "read",
	},
	"PUT /api/v1/github-app": {
		Pattern: "PUT /api/v1/github-app", RouteID: "githubApp.config.update",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"GET /api/v1/github-app/installations": {
		Pattern: "GET /api/v1/github-app/installations", RouteID: "githubApp.installations.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.read", Resource: "hub", Action: "read",
	},
	"POST /api/v1/github-app/installations": {
		Pattern: "POST /api/v1/github-app/installations", RouteID: "githubApp.installations.create",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
	},
	"GET /api/v1/github-app/installations/": {
		Pattern: "GET /api/v1/github-app/installations/", RouteID: "githubApp.installations.read",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.read", Resource: "hub", Action: "read",
	},
	"PUT /api/v1/github-app/installations/": {
		Pattern: "PUT /api/v1/github-app/installations/", RouteID: "githubApp.installations.update",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
	},
	"DELETE /api/v1/github-app/installations/": {
		Pattern: "DELETE /api/v1/github-app/installations/", RouteID: "githubApp.installations.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
	},
	"POST /api/v1/github-app/installations/discover": {
		Pattern: "POST /api/v1/github-app/installations/discover", RouteID: "githubApp.installations.discover",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
	},
	"POST /api/v1/github-app/sync-permissions": {
		Pattern: "POST /api/v1/github-app/sync-permissions", RouteID: "githubApp.syncPermissions",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
	},
	"GET /api/v1/github-app/repo-routing": {
		Pattern: "GET /api/v1/github-app/repo-routing", RouteID: "githubApp.repoRouting.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.read", Resource: "hub", Action: "read",
	},
	"PUT /api/v1/github-app/repo-routing/{owner}/{repo}": {
		Pattern: "PUT /api/v1/github-app/repo-routing/{owner}/{repo}", RouteID: "githubApp.repoRouting.set",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
	},
	"DELETE /api/v1/github-app/repo-routing/{owner}/{repo}": {
		Pattern: "DELETE /api/v1/github-app/repo-routing/{owner}/{repo}", RouteID: "githubApp.repoRouting.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.github_app.update", Resource: "hub", Action: "update",
	},

	// -------------------------------------------------------------------------
	// Hub admin: Jira Cloud integration (ptone/scion#10054, Phases A1-A2)
	// -------------------------------------------------------------------------
	"GET /api/v1/jira": {
		Pattern: "GET /api/v1/jira", RouteID: "jira.config.read",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.read", Resource: "hub", Action: "read",
	},
	"PUT /api/v1/jira": {
		Pattern: "PUT /api/v1/jira", RouteID: "jira.config.update",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"DELETE /api/v1/jira": {
		Pattern: "DELETE /api/v1/jira", RouteID: "jira.config.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"POST /api/v1/jira/webhook-secret/rotate": {
		Pattern: "POST /api/v1/jira/webhook-secret/rotate", RouteID: "jira.webhookSecret.rotate",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"GET /api/v1/jira/links": {
		Pattern: "GET /api/v1/jira/links", RouteID: "jira.links.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.read", Resource: "hub", Action: "read",
	},
	"GET /api/v1/jira/service-accounts": {
		Pattern: "GET /api/v1/jira/service-accounts", RouteID: "jira.serviceAccounts.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.read", Resource: "hub", Action: "read",
	},
	"POST /api/v1/jira/service-accounts": {
		Pattern: "POST /api/v1/jira/service-accounts", RouteID: "jira.serviceAccounts.create",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"PUT /api/v1/jira/service-accounts/{id}": {
		Pattern: "PUT /api/v1/jira/service-accounts/{id}", RouteID: "jira.serviceAccounts.update",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"DELETE /api/v1/jira/service-accounts/{id}": {
		Pattern: "DELETE /api/v1/jira/service-accounts/{id}", RouteID: "jira.serviceAccounts.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"POST /api/v1/jira/service-accounts/{id}/verify": {
		Pattern: "POST /api/v1/jira/service-accounts/{id}/verify", RouteID: "jira.serviceAccounts.verify",
		Classification: RouteHubAdmin,
		Permission:     "hub.jira.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},

	// -------------------------------------------------------------------------
	// Hub admin: SCIM 2.0 provisioning control plane (GoogleCloudPlatform/scion#6159)
	// Super-admin only (hub.scim.read / hub.scim.update).
	// -------------------------------------------------------------------------
	"GET /api/v1/admin/scim/config": {
		Pattern: "GET /api/v1/admin/scim/config", RouteID: "admin.scim.config.read",
		Classification: RouteHubAdmin,
		Permission:     "hub.scim.read", Resource: "hub", Action: "read",
	},
	"PUT /api/v1/admin/scim/config": {
		Pattern: "PUT /api/v1/admin/scim/config", RouteID: "admin.scim.config.update",
		Classification: RouteHubAdmin,
		Permission:     "hub.scim.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"GET /api/v1/admin/scim/tokens": {
		Pattern: "GET /api/v1/admin/scim/tokens", RouteID: "admin.scim.tokens.list",
		Classification: RouteHubAdmin,
		Permission:     "hub.scim.read", Resource: "hub", Action: "read",
	},
	"POST /api/v1/admin/scim/tokens": {
		Pattern: "POST /api/v1/admin/scim/tokens", RouteID: "admin.scim.tokens.create",
		Classification: RouteHubAdmin,
		Permission:     "hub.scim.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"POST /api/v1/admin/scim/tokens/{id}/revoke": {
		Pattern: "POST /api/v1/admin/scim/tokens/{id}/revoke", RouteID: "admin.scim.tokens.revoke",
		Classification: RouteHubAdmin,
		Permission:     "hub.scim.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"DELETE /api/v1/admin/scim/tokens/{id}": {
		Pattern: "DELETE /api/v1/admin/scim/tokens/{id}", RouteID: "admin.scim.tokens.delete",
		Classification: RouteHubAdmin,
		Permission:     "hub.scim.update", Resource: "hub", Action: "update",
		SessionOnly: authzop.ReasonCredentialManagement,
	},

	// -------------------------------------------------------------------------
	// SCIM 2.0 provisioning protocol surface (/scim/v2/*; GoogleCloudPlatform/scion#6159)
	// Authenticated exclusively by UnifiedAuthMiddleware Step 0 (scion_scim_*).
	// -------------------------------------------------------------------------
	"GET /scim/v2/ServiceProviderConfig": {
		Pattern: "GET /scim/v2/ServiceProviderConfig", RouteID: "scim.serviceProviderConfig.read",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/ResourceTypes": {
		Pattern: "GET /scim/v2/ResourceTypes", RouteID: "scim.resourceTypes.list",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/ResourceTypes/{id}": {
		Pattern: "GET /scim/v2/ResourceTypes/{id}", RouteID: "scim.resourceTypes.read",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/Schemas": {
		Pattern: "GET /scim/v2/Schemas", RouteID: "scim.schemas.list",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/Schemas/{id}": {
		Pattern: "GET /scim/v2/Schemas/{id}", RouteID: "scim.schemas.read",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/Users": {
		Pattern: "GET /scim/v2/Users", RouteID: "scim.users.list",
		Classification: RouteSCIM,
	},
	"POST /scim/v2/Users": {
		Pattern: "POST /scim/v2/Users", RouteID: "scim.users.create",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/Users/{id}": {
		Pattern: "GET /scim/v2/Users/{id}", RouteID: "scim.users.read",
		Classification: RouteSCIM,
	},
	"PUT /scim/v2/Users/{id}": {
		Pattern: "PUT /scim/v2/Users/{id}", RouteID: "scim.users.replace",
		Classification: RouteSCIM,
	},
	"PATCH /scim/v2/Users/{id}": {
		Pattern: "PATCH /scim/v2/Users/{id}", RouteID: "scim.users.patch",
		Classification: RouteSCIM,
	},
	"DELETE /scim/v2/Users/{id}": {
		Pattern: "DELETE /scim/v2/Users/{id}", RouteID: "scim.users.delete",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/Groups": {
		Pattern: "GET /scim/v2/Groups", RouteID: "scim.groups.list",
		Classification: RouteSCIM,
	},
	"POST /scim/v2/Groups": {
		Pattern: "POST /scim/v2/Groups", RouteID: "scim.groups.create",
		Classification: RouteSCIM,
	},
	"GET /scim/v2/Groups/{id}": {
		Pattern: "GET /scim/v2/Groups/{id}", RouteID: "scim.groups.read",
		Classification: RouteSCIM,
	},
	"PUT /scim/v2/Groups/{id}": {
		Pattern: "PUT /scim/v2/Groups/{id}", RouteID: "scim.groups.replace",
		Classification: RouteSCIM,
	},
	"PATCH /scim/v2/Groups/{id}": {
		Pattern: "PATCH /scim/v2/Groups/{id}", RouteID: "scim.groups.patch",
		Classification: RouteSCIM,
	},
	"DELETE /scim/v2/Groups/{id}": {
		Pattern: "DELETE /scim/v2/Groups/{id}", RouteID: "scim.groups.delete",
		Classification: RouteSCIM,
	},

	// -------------------------------------------------------------------------
	// Hub test identities (ptone/scion#4240): test_identity.issue at hub
	// scope, admitting a hub-boundary token carrying test_identity:issue.
	// The handlers return 404 unless the hub runs with
	// --test-mode=member or above.
	// -------------------------------------------------------------------------
	"POST /api/v1/test-identities": {
		Pattern: "POST /api/v1/test-identities", RouteID: "testIdentities.create",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		BearerTarget: "hub_collection",
	},
	"GET /api/v1/test-identities": {
		Pattern: "GET /api/v1/test-identities", RouteID: "testIdentities.list",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		BearerTarget: "hub_collection",
	},
	// The handler requires test_identity.issue for a member-tier identity.
	// The admin kinds' capabilities are admitted as well, so an admin-scope
	// workload delegation (phase X4b) reaches the handler, which re-issues
	// only for an admin-kind identity of the delegation's kind that the
	// same delegation issued, with that kind's issuer checks
	// (handleIssueTestAdminTokenThroughDelegation); any other caller gets
	// no admin-kind token (409).
	"POST /api/v1/test-identities/{id}/token": {
		Pattern: "POST /api/v1/test-identities/{id}/token", RouteID: "testIdentities.token",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		BearerTarget: "hub_collection",
		AlsoPermits:  []string{"test_identity.issue_admin", "test_identity.issue_super_admin"},
	},
	// The handler further limits the code to the identity's issuer, a
	// workload delegation for the member-tier identities it issued, or an
	// unscoped platform admin session (canManageTestIdentity,
	// workloadWebCodeAdmitted) and to hubs where test identity web sessions
	// are available. The admin kinds' capabilities are admitted as well, so
	// an issuer token scoped to exactly one of them reaches the handler; it
	// requires test_identity.issue for a member-tier identity and, for an
	// admin-kind identity (WS4), that kind's capability and issuer checks
	// (testAdminCredentialIssuer). An admin-scope workload delegation
	// reaches the code only for an admin-kind identity of its scope's kind
	// that it issued itself (phase X4b).
	"POST /api/v1/test-identities/{id}/web-login-code": {
		Pattern: "POST /api/v1/test-identities/{id}/web-login-code", RouteID: "testIdentities.webLoginCode",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		BearerTarget: "hub_collection",
		AlsoPermits:  []string{"test_identity.issue_admin", "test_identity.issue_super_admin"},
	},
	// The handler further limits a delete to the identity's issuer, an
	// unscoped platform admin session, or a holder of test_identity.issue
	// and user.delete (canDeleteTestIdentity).
	"DELETE /api/v1/test-identities/{id}": {
		Pattern: "DELETE /api/v1/test-identities/{id}", RouteID: "testIdentities.delete",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		BearerTarget: "hub_collection",
	},
	// Issuer-scoped orphan cleanup (Phase 3c). The handler selects the
	// targets from the provenance stamps of expired or deleted test
	// identities of the caller's issuer scope (its own identities, its own
	// workload delegation's, or every issuer's for an unscoped platform
	// admin session); the request names none.
	"POST /api/v1/test-identities/cleanup": {
		Pattern: "POST /api/v1/test-identities/cleanup", RouteID: "testIdentities.cleanup",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		BearerTarget: "hub_collection",
	},
	// Provenance explain (Phase 3c): proven or unproven for one resource;
	// no owner or creator data for an unproven one.
	"GET /api/v1/test-identities/provenance": {
		Pattern: "GET /api/v1/test-identities/provenance", RouteID: "testIdentities.provenance",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		BearerTarget: "hub_collection",
	},
	// Admin-kind test identities (admin tier A1, A2): test_identity.issue_admin
	// (or, for issuance, test_identity.issue_super_admin) at hub scope, held
	// only by super-admin. The handlers return 404 unless the hub started
	// with --test-mode=admin or above, and re-check the issuer (human, live
	// super-admin, the requested kind's capability, exact-scope hub token at
	// most 8 h old). A workload issuer delegation of the kind's scope (X4)
	// reaches issuance too, as its grantor within that one scope.
	"POST /api/v1/test-identities/admin": {
		Pattern: "POST /api/v1/test-identities/admin", RouteID: "testIdentities.admin.create",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue_admin", Resource: "test_identity", Action: "issue_admin",
		BearerTarget: "hub_collection",
		AlsoPermits:  []string{"test_identity.issue_super_admin"},
	},
	// Revoke-all is session only, for a human super-admin (checked again in
	// the handler).
	"POST /api/v1/test-identities/admin/revoke-all": {
		Pattern: "POST /api/v1/test-identities/admin/revoke-all", RouteID: "testIdentities.admin.revokeAll",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue_admin", Resource: "test_identity", Action: "issue_admin",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	// The residue report of an admin-kind identity (A3) is session only,
	// for a human super-admin (checked again in the handler).
	"GET /api/v1/test-identities/admin/{id}/residue": {
		Pattern: "GET /api/v1/test-identities/admin/{id}/residue", RouteID: "testIdentities.admin.residue",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue_admin", Resource: "test_identity", Action: "issue_admin",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	// Workload-bound issuer delegations (phases X2, X4): test_identity.issue
	// at hub scope from an interactive session only (no PAT, agent or
	// workload credential). The handlers further require a live human
	// user row, for an admin scope also the scope's capability and a live
	// super-admin grantor, and limit list and revoke to the grantor or an
	// unscoped platform admin session.
	"POST /api/v1/test-identity-delegations": {
		Pattern: "POST /api/v1/test-identity-delegations", RouteID: "testIdentityDelegations.create",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"GET /api/v1/test-identity-delegations": {
		Pattern: "GET /api/v1/test-identity-delegations", RouteID: "testIdentityDelegations.list",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		SessionOnly: authzop.ReasonCredentialManagement,
	},
	"DELETE /api/v1/test-identity-delegations/{id}": {
		Pattern: "DELETE /api/v1/test-identity-delegations/{id}", RouteID: "testIdentityDelegations.revoke",
		Classification: RouteHubAdmin,
		Permission:     "test_identity.issue", Resource: "test_identity", Action: "issue",
		SessionOnly: authzop.ReasonCredentialManagement,
	},

	// -------------------------------------------------------------------------
	// Broker HMAC: Registration and lifecycle
	//
	// These routes are RouteBrokerHMAC (route-guard pass-through) because
	// several of them (join, inbound, callback) are broker-credentialed or
	// unauthenticated by design, not because none of them need a permission
	// check. POST /api/v1/brokers is user-credentialed and enforces
	// broker.create itself, in-handler, via authorizeBrokerCreate
	// (handlers_brokers.go) — see createBrokerRegistration and its
	// ptone/scion#2138 gate. UATs are admitted through
	// authorizeBrokerCreate's bearer gate; broker on-behalf-of requests are
	// not admitted. It is not RoutePolicy because the same path also
	// carries the additional target owner/super-admin re-registration
	// check, which a declarative Permission entry cannot express.
	// -------------------------------------------------------------------------
	"/api/v1/brokers": {
		Pattern: "/api/v1/brokers", RouteID: "brokers.create",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/brokers/join": {
		Pattern: "/api/v1/brokers/join", RouteID: "brokers.join",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/brokers/": {
		Pattern: "/api/v1/brokers/", RouteID: "brokers.byId",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/broker/inbound": {
		Pattern: "/api/v1/broker/inbound", RouteID: "broker.inbound",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/broker/inbound/routed": {
		Pattern: "/api/v1/broker/inbound/routed", RouteID: "broker.inbound.routed",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/broker/inbound/attachments": {
		Pattern: "/api/v1/broker/inbound/attachments", RouteID: "broker.inbound.attachments",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/broker/inbound/attachments/check": {
		Pattern: "/api/v1/broker/inbound/attachments/check", RouteID: "broker.inbound.attachments.check",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/broker/callback": {
		Pattern: "/api/v1/broker/callback", RouteID: "broker.callback",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/broker/projects": {
		Pattern: "/api/v1/broker/projects", RouteID: "broker.projects",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/runtime-brokers/connect": {
		Pattern: "/api/v1/runtime-brokers/connect", RouteID: "runtimeBrokers.connect",
		Classification: RouteBrokerHMAC,
	},
	// Attachment delivery capability redemption (ptone/scion#4596): the
	// handler requires the broker credential whose broker id the capability
	// names, and answers every refusal with one 404.
	"/api/v1/attachment-deliveries/": {
		Pattern: "/api/v1/attachment-deliveries/", RouteID: "attachmentDeliveries.redeem",
		Classification: RouteBrokerHMAC,
	},
	"/api/v1/apps/snapshots/": {
		Pattern: "/api/v1/apps/snapshots/", RouteID: "appSnapshots.manifest",
		Classification: RouteBrokerHMAC,
	},

	// -------------------------------------------------------------------------
	// Agent token: GCP identity and OIDC
	// -------------------------------------------------------------------------
	"/api/v1/agent/gcp-token": {
		Pattern: "/api/v1/agent/gcp-token", RouteID: "agent.gcpToken",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingHandler,
		AgentStandingReason: "handler checks rate limit and maps GetAgent lookup faults to 403 before calling agentStandingForbidden",
	},
	"/api/v1/agent/gcp-identity-token": {
		Pattern: "/api/v1/agent/gcp-identity-token", RouteID: "agent.gcpIdentityToken",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingHandler,
		AgentStandingReason: "handler checks rate limit and maps GetAgent lookup faults to 403 before calling agentStandingForbidden",
	},
	"POST /api/v1/agent/identity-token": {
		Pattern: "POST /api/v1/agent/identity-token", RouteID: "agent.identityToken",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingHandler,
		AgentStandingReason: "handler checks rate limit and maps missing agent to 404 before calling AgentStandingForbidden",
	},
	"POST /api/v1/agent/secrets": {
		Pattern: "POST /api/v1/agent/secrets", RouteID: "agent.secretFetch",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingHandler,
		AgentStandingReason: "handler enforces agentStandingFor(secret.use) in materialRuntimePrecheck with per-item chain delegation checks",
	},
	"GET /api/v1/agent/hub": {
		Pattern: "GET /api/v1/agent/hub", RouteID: "agent.hubInfo",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingExempt,
		AgentStandingReason: "returns only the hub's non-secret hub_id identifier; issues no credentials, tokens, or secrets",
	},
	"/api/v1/agent/decisions": {
		Pattern: "/api/v1/agent/decisions", RouteID: "agent.decisions",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingExempt,
		AgentStandingReason: "reads and records agent decisions; issues no credentials, tokens, or secrets",
	},
	"/api/v1/agent/decisions/": {
		Pattern: "/api/v1/agent/decisions/", RouteID: "agent.decisionsByKey",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingExempt,
		AgentStandingReason: "reads and records agent decisions; issues no credentials, tokens, or secrets",
	},
	"/api/v1/agent/secret-requests": {
		Pattern: "/api/v1/agent/secret-requests", RouteID: "agent.secretRequests",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingExempt,
		AgentStandingReason: "lists and withdraws the calling agent's secret request metadata; never reads, writes, or returns secret values",
	},
	"/api/v1/agent/secret-requests/": {
		Pattern: "/api/v1/agent/secret-requests/", RouteID: "agent.secretRequestsAction",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingExempt,
		AgentStandingReason: "lists and withdraws the calling agent's secret request metadata; never reads, writes, or returns secret values",
	},
	"/api/v1/agent/command-requests": {
		Pattern: "/api/v1/agent/command-requests", RouteID: "agent.commandRequests",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingExempt,
		AgentStandingReason: "lists and withdraws the calling agent's own command request metadata and run status; never executes commands or issues credentials",
	},
	"/api/v1/agent/command-requests/": {
		Pattern: "/api/v1/agent/command-requests/", RouteID: "agent.commandRequestsAction",
		Classification:      RouteAgentToken,
		AgentStanding:       AgentStandingExempt,
		AgentStandingReason: "lists and withdraws the calling agent's own command request metadata and run status; never executes commands or issues credentials",
	},

	// -------------------------------------------------------------------------
	// Workstation: System endpoints
	// -------------------------------------------------------------------------
	"/api/v1/system/identity": {
		Pattern: "/api/v1/system/identity", RouteID: "system.identity",
		Classification: RouteWorkstation,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"/api/v1/system/status": {
		Pattern: "/api/v1/system/status", RouteID: "system.status",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/check": {
		Pattern: "/api/v1/system/check", RouteID: "system.check",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/runtime": {
		Pattern: "/api/v1/system/runtime", RouteID: "system.runtime",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/init": {
		Pattern: "/api/v1/system/init", RouteID: "system.init",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/images/pull": {
		Pattern: "/api/v1/system/images/pull", RouteID: "system.images.pull",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/images/build": {
		Pattern: "/api/v1/system/images/build", RouteID: "system.images.build",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/apple-dns": {
		Pattern: "/api/v1/system/apple-dns", RouteID: "system.appleDns",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/registry": {
		Pattern: "/api/v1/system/registry", RouteID: "system.registry",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/workstation-settings": {
		Pattern: "/api/v1/system/workstation-settings", RouteID: "system.workstationSettings",
		Classification: RouteWorkstation,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"/api/v1/system/welcome/preview": {
		Pattern: "/api/v1/system/welcome/preview", RouteID: "system.welcome.preview",
		Classification: RouteWorkstation,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"/api/v1/system/welcome/install": {
		Pattern: "/api/v1/system/welcome/install", RouteID: "system.welcome.install",
		Classification: RouteWorkstation,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"/api/v1/system/welcome/skip": {
		Pattern: "/api/v1/system/welcome/skip", RouteID: "system.welcome.skip",
		Classification: RouteWorkstation,
		Permission:     "hub.config.update", Resource: "hub", Action: "update",
	},
	"/api/v1/system/fs/list": {
		Pattern: "/api/v1/system/fs/list", RouteID: "system.fs.list",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/fs/mkdir": {
		Pattern: "/api/v1/system/fs/mkdir", RouteID: "system.fs.mkdir",
		Classification: RouteWorkstation,
	},
	"/api/v1/system/fs/validate-path": {
		Pattern: "/api/v1/system/fs/validate-path", RouteID: "system.fs.validatePath",
		Classification: RouteWorkstation,
	},

	// -------------------------------------------------------------------------
	// Webhook: GitHub webhook & generic trigger webhook ingress
	// -------------------------------------------------------------------------
	"/api/v1/webhooks/github": {
		Pattern: "/api/v1/webhooks/github", RouteID: "webhooks.github",
		Classification: RouteWebhook,
	},
	"/api/v1/webhooks/jira": {
		Pattern: "/api/v1/webhooks/jira", RouteID: "webhooks.jira",
		Classification: RouteWebhook,
	},
	"/api/v1/hooks/{id}": {
		Pattern: "/api/v1/hooks/{id}", RouteID: "hooks.receive",
		Classification: RouteWebhook,
	},
}

// routePermissionOutcome is the result of routePermissionDecision.
type routePermissionOutcome int

const (
	routePermissionForbidden routePermissionOutcome = iota
	routePermissionAllowed
	routePermissionMisconfigured
	routePermissionUnauthenticated
	routePermissionSessionOnly
)

// routePermissionDecisionResult carries what the route guard needs to
// answer a refused request.
type routePermissionDecisionResult struct {
	outcome  routePermissionOutcome
	message  string   // for routePermissionMisconfigured
	identity Identity // for the denial log
	target   Resource // for the denial log; unset when nonUser
	reason   string   // for the denial log
	// nonUser is set when the caller is not a user identity, so no target
	// was resolved.
	nonUser bool
}

// routePermissionDecision makes the permission decision for a
// RouteHubAdmin route that declares a Permission: the route guard uses it,
// and so does any handler that needs to know whether the caller would be
// allowed on another route (for example the health summary, for the
// Integrations admin route). It has no side effects other than the
// decision audit Decide records. Anything but routePermissionAllowed is a
// refusal; the zero outcome is forbidden.
func (s *Server) routePermissionDecision(r *http.Request, meta RouteMetadata) routePermissionDecisionResult {
	// A route that declares a Permission is only ever evaluated through
	// the authorization service; without one it is refused rather than
	// served via requireAdmin.
	if s.authzService == nil {
		return routePermissionDecisionResult{outcome: routePermissionMisconfigured, message: "authorization unavailable"}
	}
	// Validate route metadata completeness
	if meta.Permission == "" || meta.Resource == "" || meta.Action == "" {
		return routePermissionDecisionResult{outcome: routePermissionMisconfigured,
			message: "route misconfigured: Resource and Action must be set when Permission is set"}
	}
	// D4 conversion: permission-based check via Decide. Routes that
	// declare a Permission in their metadata are evaluated through the
	// authorization pipeline, which preserves super-admin access and
	// enables scoped admin access through role bindings.
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		return routePermissionDecisionResult{outcome: routePermissionUnauthenticated}
	}
	user, ok := identity.(UserIdentity)
	if !ok {
		return routePermissionDecisionResult{outcome: routePermissionForbidden, identity: identity,
			nonUser: true, reason: "non-user identity"}
	}
	target, evidence, targetOK := routeGuardTarget(meta)
	if !targetOK {
		return routePermissionDecisionResult{outcome: routePermissionMisconfigured, message: "route misconfigured: unknown bearer target"}
	}
	// Session-only: a route-level refusal of every non-session credential,
	// before the permission decision. Decide still runs for a session.
	if meta.SessionOnly != "" && !sessionCredentialAllowed(r.Context()) {
		return routePermissionDecisionResult{outcome: routePermissionSessionOnly, identity: identity,
			target: target, reason: "session-only operation"}
	}
	decision := s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:      principalContextForIdentity(user),
		Credential:     credentialContextForIdentity(user),
		Resource:       target,
		Action:         Action(meta.Action),
		Permission:     meta.Permission,
		TargetEvidence: evidence,
	})
	for _, alt := range meta.AlsoPermits {
		if decision.Allowed {
			break
		}
		altTarget, altEvidence, ok := routeGuardTarget(RouteMetadata{Resource: meta.Resource, Permission: alt, BearerTarget: meta.BearerTarget})
		if !ok {
			break
		}
		if d := s.authzService.Decide(r.Context(), AuthzRequest{
			Principal:      principalContextForIdentity(user),
			Credential:     credentialContextForIdentity(user),
			Resource:       altTarget,
			Action:         Action(permissionAction(alt)),
			Permission:     alt,
			TargetEvidence: altEvidence,
		}); d.Allowed {
			decision = d
		}
	}
	if !decision.Allowed {
		return routePermissionDecisionResult{outcome: routePermissionForbidden, identity: identity,
			target: target, reason: decision.Reason}
	}
	return routePermissionDecisionResult{outcome: routePermissionAllowed, identity: identity, target: target}
}

// enforceRoutePermission reports whether the request may proceed, writing the
// refusal when it may not.
func (s *Server) enforceRoutePermission(w http.ResponseWriter, r *http.Request, meta RouteMetadata) bool {
	d := s.routePermissionDecision(r, meta)
	switch d.outcome {
	case routePermissionAllowed:
		return true
	case routePermissionMisconfigured:
		writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, d.message, nil)
	case routePermissionUnauthenticated:
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
	case routePermissionSessionOnly:
		logAuthzDenial(r, d.identity, d.target, Action(meta.Action), d.reason)
		writeSessionOnlyDenial(w, ErrCodeForbidden, "Insufficient permissions", meta.SessionOnly)
	default:
		if d.nonUser {
			// No target was resolved; label the log with the route's
			// resource type only.
			logAuthzDenial(r, d.identity, Resource{Type: meta.Resource}, Action(meta.Action), d.reason)
		} else {
			logAuthzDenial(r, d.identity, d.target, Action(meta.Action), d.reason)
		}
		writeForbiddenStructured(w, "", meta.Resource, Action(meta.Action))
	}
	return false
}

// guarded looks up the route metadata for a pattern and wraps the handler with
// the declarative route guard. If the pattern has no entry in routeMetadataTable,
// it returns a handler that fails closed with 500.
func (s *Server) guarded(pattern string, handler http.HandlerFunc) http.HandlerFunc {
	meta, ok := routeMetadataTable[pattern]
	if !ok {
		return func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, "route not in metadata table: "+pattern, nil)
		}
	}
	return s.routeGuard(meta, handler)
}

// routeGuard wraps a handler with declarative authorization derived from route metadata.
// It runs BEFORE the handler. The handler's own authorization checks remain as defense-in-depth.
func (s *Server) routeGuard(meta RouteMetadata, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Every guarded route's decision audit carries its RouteID.
		if meta.RouteID != "" {
			r = r.WithContext(ContextWithRoute(r.Context(), meta.RouteID))
		}
		// A visitor (a federated account, VisitorIdentity) is admitted
		// only on the methods a route lists in VisitorMethods, whatever
		// the route's classification; any other request is refused here.
		if refuseVisitorRequest(w, r, meta) {
			return
		}
		// On a subtree route a visitor is admitted only on the sub-paths
		// listed in visitorAdmittedSubRoutes, for an agent it may message
		// now; every other visitor request gets the same refusal.
		if !s.admitVisitorSubRoute(w, r, meta) {
			return
		}
		// An agent delegated credential is admitted only on the routes in
		// agentDelegationAdmittedRoutes, whatever the route's
		// classification (.design/agent-delegation.md §11.1).
		if isDelegatedAgentIdentity(GetIdentityFromContext(r.Context())) {
			admitted, ok := s.admitDelegatedRequest(w, r, meta)
			if !ok {
				return
			}
			r = admitted
			// A list route's item filter writes one aggregated record
			// when the request ends, including on a panic or a
			// cancelled request (.design/agent-delegation.md §14.2).
			if c := listFilterCollectorFromContext(r.Context()); c != nil {
				defer s.flushListFilter(r.Context(), c)
			}
		}
		switch meta.Classification {
		case RoutePublic:
			// No guard — pass through
			next(w, r)
		case RouteAuthenticated:
			identity := GetIdentityFromContext(r.Context())
			if identity == nil {
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
				return
			}
			next(w, r)
		case RoutePolicy:
			// Policy routes support multiple auth models (user, agent, broker) and
			// some support anonymous access for public resources (e.g. skills).
			// The handler performs per-resource authorization with full context.
			// The declarative guard classifies the route; enforcement stays in
			// the handler where resource IDs, ownership, and visibility are known.
			if agentSubRouteGuardedRoutes[meta.RouteID] {
				// Agent sub-routes resolve once here, for every caller
				// kind; handlers dispatch on the stored value.
				resolved, ok := resolveAgentSubRouteForRequest(w, r)
				if !ok {
					return
				}
				r = resolved
			}
			next(w, r)
		case RouteHubAdmin:
			if meta.Permission != "" {
				if !s.enforceRoutePermission(w, r, meta) {
					return
				}
				next(w, r)
			} else {
				// Fallback: a route without a declared Permission still
				// uses requireAdmin. This makes incremental D4 conversion
				// safe — such routes behave exactly as before.
				if _, ok := s.requireAdmin(w, r); !ok {
					return
				}
				next(w, r)
			}
		case RouteWorkstation:
			if !s.workstation {
				http.NotFound(w, r)
				return
			}
			if meta.Permission != "" {
				if !s.enforceRoutePermission(w, r, meta) {
					return
				}
			}
			next(w, r)
		case RouteBrokerHMAC:
			// Broker routes are already wrapped with broker auth middleware — pass through
			next(w, r)
		case RouteAgentToken:
			// Agent token routes verify identity in middleware — just ensure identity present
			identity := GetIdentityFromContext(r.Context())
			if identity == nil {
				// A desktop guest workload token is no identity; the
				// handler admits it only against the live launch binding.
				if isDesktopGuestRequest(r) {
					next(w, r)
					return
				}
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
				return
			}
			// Enforce delegation standing structurally unless the route
			// explicitly declares handler-level standing enforcement or an
			// exemption (ptone/scion#8104). Fail closed when unset.
			if meta.AgentStanding != AgentStandingHandler && meta.AgentStanding != AgentStandingExempt {
				if agentIdent, ok := identity.(AgentIdentity); ok {
					if s.agentStandingForbidden(r.Context(), w, agentIdent.ID()) {
						return
					}
				}
			}
			next(w, r)
		case RouteWebhook:
			// Webhook routes verify signatures in the handler — pass through
			next(w, r)
		case RouteSCIM:
			// SCIM 2.0 routes are authenticated exclusively by UnifiedAuthMiddleware
			// Step 0 with a verified scion_scim_* bearer token. Fail closed with
			// RFC 7644 401 if a request ever reaches routeGuard without it.
			if _, ok := authctx.SCIMToken(r.Context()); !ok || GetCredentialContextFromContext(r.Context()).Kind != CredentialKindSCIM {
				w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
				scim.WriteError(w, &scim.ProtocolError{
					Status: http.StatusUnauthorized,
					Detail: "SCIM bearer token authentication required",
				})
				return
			}
			next(w, r)
		default:
			// Fail closed for unknown classification
			writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, "route misconfigured", nil)
		}
	}
}
