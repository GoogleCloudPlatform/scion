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

package authzop

// EntryPointExemption documents a route or entry point that does not map to an
// authorization operation. Each exemption is typed, scoped, owned, and
// rationalized. Invalid or stale exemptions fail CI.
type EntryPointExemption struct {
	// Pattern is the route pattern or entry point identifier (matches
	// routeMetadataTable keys or non-HTTP entry point names).
	Pattern string

	// Kind classifies the exemption.
	Kind ExemptionKind

	// Reason explains why this entry point is exempt from operation mapping.
	Reason string

	// Owner identifies the reviewer or team responsible for this exemption.
	Owner string

	// Response classifies what the route's response body can carry, for
	// every method on Pattern (see ResponseSensitivity).
	Response ResponseSensitivity
}

// MutationClassification maps a discovered security-relevant mutation call
// site to its cataloged operation or reviewed exemption.
type MutationClassification struct {
	// File is the source file path relative to the project root.
	File string

	// Function is the enclosing function name.
	Function string

	// Symbol is the mutation method/function name.
	Symbol string

	// OperationID maps to a Catalog operation (empty if Exemption is set).
	OperationID OperationID

	// Exemption documents why this site is exempt from operation mapping.
	// Exactly one of OperationID or Exemption must be set.
	Exemption *MutationExemption
}

// MutationExemption documents why a specific mutation call site is exempt.
type MutationExemption struct {
	Kind   ExemptionKind
	Reason string
	Scope  string
}

// SecurityMutationSymbols is the closed set of method/function names that
// represent security-relevant mutations and external effects. The
// authorization audit scanner discovers call sites matching these symbols
// and requires each to be classified.
//
// Scanner boundary: the scanner walks all .go files (excluding _test.go)
// under pkg/hub/, pkg/store/, and pkg/secret/ recursively. Methods in
// extras/, pkg/ent/, and pkg/k8s/ are outside the trust boundary.
var SecurityMutationSymbols = map[string]string{
	// Authority mutations — role bindings
	"CreateRoleBinding":              "grant-authority",
	"DeleteRoleBinding":              "revoke-authority",
	"DeleteRoleBindingsForPrincipal": "revoke-authority",
	"DeleteRoleBindingsForScope":     "revoke-authority",
	// CreateVisitorRoleBinding is the only path that binds the
	// project-visitor role, to a federated account (ptone/scion#4603).
	"CreateVisitorRoleBinding": "grant-authority",
	// UpdateVisitorRoleBindingWindow changes a visitor grant's window,
	// which can extend it (ptone/scion#4603).
	"UpdateVisitorRoleBindingWindow": "change-authority",
	// LinkPendingFederatedUser links an issuer subject to a pending
	// federated account and activates it: first contact (ptone/scion#4603).
	"LinkPendingFederatedUser": "change-principal-status",
	// CreateFederatedUser creates a local federated account (person visitor or
	// registered workload, ptone/scion#10377).
	"CreateFederatedUser": "create-resource",
	// LinkFederatedIdentity links an issuer subject to a federated account;
	// called only by admin workload registration (ptone/scion#10377).
	"LinkFederatedIdentity": "change-principal-status",
	// Project visitor rules (ptone/scion#4603): a rule gives visitor
	// access by email domain through the bindings it creates; changing its
	// window changes theirs, removing it deletes them, and an exclusion
	// stops it binding one visitor again.
	"CreateProjectVisitorRule":       "grant-authority",
	"UpdateProjectVisitorRuleWindow": "change-authority",
	"DeleteProjectVisitorRule":       "revoke-authority",
	"CreateProjectVisitorExclusion":  "revoke-authority",
	// Project deletion removes the project's visitor rules with their
	// bindings and exclusions; a rule binding replaces a visitor grant by
	// email that is no longer active.
	"DeleteProjectVisitorRulesByProject": "revoke-authority",
	"DeleteInactiveVisitorGrant":         "revoke-authority",

	// Role definition mutations
	"CreateRoleDefinition":                  "create-resource",
	"UpdateRoleDefinition":                  "update-resource",
	"DeleteRoleDefinition":                  "delete-resource",
	"UpdateSystemRoleDefinitionPermissions": "change-authority",

	// Group mutations
	"CreateGroup":           "create-resource",
	"UpdateGroup":           "update-resource",
	"DeleteGroup":           "delete-resource",
	"AddGroupMember":        "grant-authority",
	"RemoveGroupMember":     "revoke-authority",
	"RemoveChildGroupEdge":  "revoke-authority",
	"UpdateGroupMemberRole": "change-authority",
	// Group-membership cleanup on principal delete and at startup
	// (ptone/scion#2769): rows of deleted users and agents.
	"DeleteGroupMembershipsForUser":   "revoke-authority",
	"DeleteGroupMembershipsForAgents": "revoke-authority",
	"DeleteOrphanedGroupMemberships":  "revoke-authority",

	// Access constraint mutations
	"CreateAccessConstraint": "tighten-boundary",
	"UpdateAccessConstraint": "change-authority",
	"DeleteAccessConstraint": "relax-boundary",

	// User lifecycle mutations
	"CreateUser": "create-resource",
	// CreateTestFixtureUser is the only path that writes a test-fixture
	// user (ptone/scion#4240).
	"CreateTestFixtureUser": "create-resource",
	// CreateTestAdminUser is the only path that writes an admin-kind test
	// identity and its expiring system binding (ptone/scion#4240).
	"CreateTestAdminUser": "grant-authority",
	"UpdateUser":          "change-principal-status",
	"DeleteUser":          "delete-resource",
	// MarkUserDeleting is the only write of the deleting status, by a
	// forced user delete (ptone/scion#2143).
	"MarkUserDeleting": "change-principal-status",

	// Credential/token mutations — user access tokens
	"CreateUserAccessToken": "mint-credential",
	"RevokeUserAccessToken": "revoke-authority",
	"DeleteUserAccessToken": "revoke-authority",
	// Every token of a user, revoked by a forced user delete
	// (ptone/scion#2143).
	"RevokeUserAccessTokensForUser": "revoke-authority",
	// A user's project-boundary tokens for one project, revoked by a
	// project leave (ptone/scion#7494).
	"RevokeUserAccessTokensForUserProject": "revoke-authority",

	// Credential/token mutations — SCIM 2.0 bearer tokens (#6159)
	"CreateSCIMToken": "mint-credential",
	"RevokeSCIMToken": "revoke-authority",
	"DeleteSCIMToken": "revoke-authority",

	// Credential mutations — agent credentials
	"CreateAgentCredential":         "mint-credential",
	"RevokeAgentCredential":         "revoke-authority",
	"RevokeAgentCredentialsByAgent": "revoke-authority",
	"PurgeExpiredAgentCredentials":  "delete-resource",

	// Agent delegation (.design/agent-delegation.md §18.2): grant issuance,
	// delegated credential exchange, grant and credential revocation, and
	// the purge of expired credential rows.
	"CreateAgentDelegationGrant":     "issue-credential",
	"CreateAgentDelegatedCredential": "mint-credential",
	"RevokeAgentDelegationGrant":     "revoke-authority",
	"RevokeAgentDelegatedCredential": "revoke-authority",
	"PurgeAgentDelegatedCredentials": "delete-resource",

	// Table retention sweeps (ptone/scion#12276): bounded deletion of expired
	// inactive SA assignment and terminal leaf delegation edge rows.
	"PurgeInactiveAgentServiceAccountAssignments": "delete-resource",
	"PurgeInactiveDelegationEdges":                "delete-resource",

	// Secret operations
	"CreateSecret":                          "create-resource",
	"UpdateSecret":                          "update-resource",
	"UpdateSecretValueIfVersion":            "update-resource",
	"UpdateSecretRefIfMatches":              "update-resource",
	"UpdateSecretRefAndClearValueIfMatches": "update-resource",
	"UpsertSecret":                          "create-resource",
	"DeleteSecret":                          "delete-resource",
	"DeleteSecretsByScope":                  "delete-resource",
	"GetSecretValue":                        "read-secret",
	// DecodeStoredValue decodes an at-rest secret payload read from the Hub
	// database (used by LocalBackend and secret-backend migration,
	// ptone/scion#7693).
	"DecodeStoredValue": "read-secret",
	// Low-level cipher decrypt and GCP Secret Manager version operations
	// (ptone/scion#11382).
	"Decrypt":              "read-secret",
	"DecryptAuthenticated": "read-secret",
	"DecryptValue":         "read-secret",
	"DecryptForMigration":  "read-secret",
	"DecryptWriter":        "read-secret",
	"AccessSecretVersion":  "read-secret",
	"AddSecretVersion":     "update-resource",
	"DisableSecretVersion": "update-resource",
	// Secret encryption (ptone/scion#1530 §6): the privileged payload
	// scan, ciphertext-only replacement, policy transitions and
	// migration records.
	"ScanSecretPayloads":        "read-secret",
	"ReplaceSecretCiphertext":   "update-resource",
	"UpdateEncryptionPolicy":    "update-resource",
	"CreateEncryptionMigration": "create-resource",
	"UpdateEncryptionMigration": "update-resource",
	// Pending secrets: user-scope secrets written by an agent that wait
	// for the owner's approval, and their held values.
	"CreateOrReplacePendingSecret":  "create-resource",
	"ClaimPendingSecret":            "delete-resource",
	"ClaimPendingSecretForApproval": "delete-resource",
	"RestorePendingSecret":          "create-resource",
	"DeletePendingSecretsByScope":   "delete-resource",
	"DeletePendingSecretsByProject": "delete-resource",
	"ScanPendingSecretPayloads":     "read-secret",
	"RecordPendingSecretHeldRef":    "create-resource",
	"DeletePendingSecretHeldRefs":   "delete-resource",

	// Broker secret operations
	"CreateBrokerSecret":            "create-resource",
	"UpdateBrokerSecret":            "update-resource",
	"DeleteBrokerSecret":            "delete-resource",
	"CreateJoinToken":               "mint-credential",
	"UpsertJoinToken":               "mint-credential",
	"DeleteJoinToken":               "delete-resource",
	"ConsumeJoinToken":              "delete-resource",
	"DeleteExpiredJoinToken":        "delete-resource",
	"CleanExpiredJoinTokens":        "delete-resource",
	"DeleteOrphanBrokerCredentials": "delete-resource",

	// Invite code operations
	"CreateInviteCode": "mint-credential",
	"RevokeInviteCode": "revoke-authority",
	"DeleteInviteCode": "delete-resource",

	// GCP service account mutations (store-level)
	"CreateGCPServiceAccount": "assign-credential",
	"DeleteGCPServiceAccount": "delete-resource",
	"UpdateGCPServiceAccount": "update-resource",

	// GCP IAM external effects
	"GenerateAccessToken":  "mint-credential",
	"CreateServiceAccount": "emit-external",
	"DeleteServiceAccount": "emit-external",
	"SetIAMPolicy":         "emit-external",

	// Project lifecycle
	"DeleteProject": "delete-resource",

	// Agent lifecycle
	"DeleteAgent": "delete-resource",
	// FinalizeAgentDeletion is the delete engine's one-transaction soft or
	// hard delete (with cascade). It replaced the handler's DeleteAgent call.
	"FinalizeAgentDeletion": "delete-resource",
}

// Catalog is the authoritative operation catalog. Every externally reachable
// high-risk entry point maps to exactly one OperationSpec here or to an
// EntryPointExemption. The catalog is validated by TestCatalogValidation.
//
// Operations are organized by domain. Each spec uses the frozen
// OperationSpec vocabulary from CT1.
var Catalog = concatOperations(
	agentOperations,
	projectOperations,
	messagingOperations,
	chatOperations,
	identityOperations,
	hubOperations,
	catalogResourceOperations,
	brokerOperations,
	materialOperations,
	testIdentityOperations,
	agentDelegationOperations,
	agentDelegationManagementOperations,
	voiceOperations,
	desktopOperations,
)

// EntryPointExemptions documents routes and entry points that do not map to
// authorization operations. Each exemption is typed, scoped, owned, and
// rationalized. The CI gate validates that every exemption references a real
// route and that no route is both cataloged and exempted.
var EntryPointExemptions = []EntryPointExemption{
	// Public endpoints — no authorization required
	{Pattern: "/healthz", Kind: ExemptionPublicEndpoint, Reason: "Liveness probe, no authorization", Owner: "route_metadata.go"},
	{Pattern: "/readyz", Kind: ExemptionPublicEndpoint, Reason: "Readiness probe, no authorization", Owner: "route_metadata.go"},
	{Pattern: "/metrics", Kind: ExemptionPublicEndpoint, Reason: "Prometheus metrics, no authorization", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/auth/login", Kind: ExemptionPublicEndpoint, Reason: "Auth login flow, pre-authentication", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/auth/token", Kind: ExemptionPublicEndpoint, Reason: "Auth token exchange, pre-authentication", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/auth/refresh", Kind: ExemptionPublicEndpoint, Reason: "Auth token refresh, pre-authentication", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/auth/validate", Kind: ExemptionPublicEndpoint, Reason: "Token validation, pre-authentication", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/auth/providers", Kind: ExemptionPublicEndpoint, Reason: "Auth provider list, public configuration", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/auth/cli/authorize", Kind: ExemptionPublicEndpoint, Reason: "CLI auth flow, pre-authentication", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/auth/cli/token", Kind: ExemptionPublicEndpoint, Reason: "CLI token exchange, pre-authentication", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/auth/cli/device", Kind: ExemptionPublicEndpoint, Reason: "CLI device auth flow, pre-authentication", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/auth/cli/device/token", Kind: ExemptionPublicEndpoint, Reason: "CLI device token exchange, pre-authentication", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/auth/integrations/google/exchange", Kind: ExemptionPublicEndpoint, Reason: "GE Google credential exchange, pre-authentication", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/settings/public", Kind: ExemptionPublicEndpoint, Reason: "Public settings, no secrets", Owner: "route_metadata.go"},
	{Pattern: "GET /api/v1/test-infra/status", Kind: ExemptionPublicEndpoint, Reason: "Test-identity gate status for the web banner, four bools and the issuer audience, no other data", Owner: "route_metadata.go"},
	{Pattern: "POST /api/v1/csp-reports", Kind: ExemptionPublicEndpoint, Reason: "Browser policy reports for the web pages, rate limited, logged and never stored, returns no data", Owner: "route_metadata.go"},
	{Pattern: "/github-app/setup", Kind: ExemptionPublicEndpoint, Reason: "GitHub App setup callback, pre-authentication", Owner: "route_metadata.go"},
	{Pattern: "/oauth/authorize", Kind: ExemptionPublicEndpoint, Reason: "MCP OAuth 2.1 authorization entry point, pre-authentication (redirects unauthenticated users to /auth/login), experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/mcp-oauth/protected-resource-metadata", Kind: ExemptionPublicEndpoint, Reason: "MCP OAuth 2.1 RFC 9728 Protected Resource Metadata, public standard, experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/mcp-oauth/authorization-server-metadata", Kind: ExemptionPublicEndpoint, Reason: "MCP OAuth 2.1 RFC 8414 Authorization Server Metadata, public standard, experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/mcp-oauth/token", Kind: ExemptionPublicEndpoint, Reason: "MCP OAuth 2.1 token exchange, pre-authentication (PKCE S256 + single-use code), experiment-gated", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/mcp-oauth/register", Kind: ExemptionPublicEndpoint, Reason: "MCP OAuth 2.1 RFC 7591 dynamic client registration, public clients only, rate-limited, experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/mcp-oauth/revoke", Kind: ExemptionPublicEndpoint, Reason: "MCP OAuth 2.1 RFC 7009 token revocation, pre-authentication (client_id + token ownership check, 200 OK no-oracle), experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/oauth/consent/{id}", Kind: ExemptionAuthenticationOnly, Reason: "MCP OAuth 2.1 interactive human web-session consent view and approval, inline session and project-membership checks in handler, experiment-gated", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/users/me/oauth-grants", Kind: ExemptionAuthenticationOnly, Reason: "List caller's own MCP OAuth 2.1 connected-app grants, interactive human session-only, experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/oauth-grants/{id}", Kind: ExemptionAuthenticationOnly, Reason: "Revoke caller's own MCP OAuth 2.1 connected-app grant and tokens atomically, interactive human session-only with CSRF guard, experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/mcp/connection-info", Kind: ExemptionAuthenticationOnly, Reason: "Read sanitized non-secret MCP server endpoint and auth availability, interactive human session-only", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/identities", Kind: ExemptionAuthenticationOnly, Reason: "List caller's own linked Google identities, self-service, experiment-gated (hub.multi_identity)", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/identities/link/start", Kind: ExemptionAuthenticationOnly, Reason: "Start caller's own Google OIDC PKCE link flow, interactive human session-only with step-up and CSRF guard, experiment-gated (hub.multi_identity)", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/identities/{id}/primary", Kind: ExemptionAuthenticationOnly, Reason: "Promote one of caller's own verified Google identities to primary, interactive human session-only with CSRF guard, experiment-gated (hub.multi_identity)", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/identities/{id}", Kind: ExemptionAuthenticationOnly, Reason: "Unlink one of caller's own non-last identities, interactive human session-only with step-up and CSRF guard, experiment-gated (hub.multi_identity)", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/users/{userId}/identities", Kind: ExemptionAuthenticationOnly, Reason: "Admin read of a user's linked external identities, gated by user.update and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/users/{userId}/identities/{id}", Kind: ExemptionAuthenticationOnly, Reason: "Admin unlink of a user's external identity, gated by user.update, session-only, testAdminPolicyDeny, and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/merge/start", Kind: ExemptionAuthenticationOnly, Reason: "Start self-service duplicate-user merge OIDC verification, interactive human session-only with step-up, CSRF guard, live allow_self_service_merge, and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/merge/preview", Kind: ExemptionAuthenticationOnly, Reason: "Preview self-service duplicate-user merge via POST JSON ticketId, interactive human session-only, live allow_self_service_merge, and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/merge/commit", Kind: ExemptionAuthenticationOnly, Reason: "Commit self-service duplicate-user merge, interactive human session-only with step-up, live allow_self_service_merge, anti-escalation guard, and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/users/merge/preview", Kind: ExemptionAuthenticationOnly, Reason: "Admin dry-run preview of duplicate-user merge, gated by user.merge, session-only, testAdminPolicyDeny, and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/users/merge/commit", Kind: ExemptionAuthenticationOnly, Reason: "Admin commit of duplicate-user merge, gated by user.merge, session-only, testAdminPolicyDeny, and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/users/merges", Kind: ExemptionAuthenticationOnly, Reason: "Admin list of completed duplicate-user merge audit records, gated by user.update and hub.multi_identity", Owner: "route_metadata.go"},
	{Pattern: "GET /.well-known/openid-configuration", Kind: ExemptionPublicEndpoint, Reason: "OIDC discovery, public standard", Owner: "route_metadata.go"},
	{Pattern: "GET /.well-known/jwks.json", Kind: ExemptionPublicEndpoint, Reason: "OIDC JWKS, public standard", Owner: "route_metadata.go"},

	// Authentication-only endpoints — identity required but no resource-level authorization
	// /api/v1/auth/tokens: GET is self-service (exempted); POST is cataloged as credential.token.create.
	// /api/v1/auth/tokens/: GET is self-service (exempted); POST {id}/revoke and DELETE {id} are both
	// cataloged as credential.token.revoke (RS4/A5: one operation, two entry points).
	// The catalog uses method-specific entry points; the route metadata uses the base pattern for both.
	// Conversation management API — inline authorization via participant checks.
	{Pattern: "/api/v1/gcp-service-accounts/mint", Kind: ExemptionAuthenticationOnly, Reason: "Hub-scope GCP SA minting, inline policy check in handler", Owner: "route_metadata.go"},
	// Cross-project messaging — inline authorization.
	{Pattern: "/api/v1/users/me/visitor-grants", Kind: ExemptionAuthenticationOnly, Reason: "List a project visitor's own visitor grants, self-service; any other caller gets 404", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/users/me/visitor-dms", Kind: ExemptionAuthenticationOnly, Reason: "List a project visitor's own DMs with agents it may message, self-service; any other caller gets 404", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/principals/", Kind: ExemptionAuthenticationOnly, Reason: "Resolve principal display name, self-service", Owner: "route_metadata.go"},
	// Artifact share links: reads authenticated
	// by a link token in the path only, like the view route below; the
	// artifact service resolves the token on every request and never uses
	// a session here.
	{Pattern: "/api/v1/artifacts/shared/", Kind: ExemptionPublicEndpoint, Reason: "Artifact share link (token-only by design: the link token in the path is hashed and resolved by the artifact service on every GET/HEAD; a live link answers 303 to the view route under a view capability bound to the link, every refusal is the same 404; rate limited per client), experiment-gated", Owner: "route_metadata.go"},
	// Artifact views: reads of one version's
	// files under a short-lived view capability minted after the caller's
	// read access was checked; the artifact service verifies the
	// capability on every request and never uses a session here.
	{Pattern: "/api/v1/artifacts/view/", Kind: ExemptionPublicEndpoint, Reason: "Artifact view capability (minted on POST /api/v1/artifacts/{id}/versions/{seq}/view after artifact.read; HMAC over artifact, version and expiry, verified by the artifact service on every GET/HEAD), experiment-gated", Owner: "route_metadata.go"},
	// Port page view (hub.port_view experiment): an agent's exposed port
	// served on the short-lived page link in the path; the handler checks
	// the link and the bound user's port access on every request and never
	// authorizes by a session here.
	{Pattern: "/api/v1/portview/", Kind: ExemptionPublicEndpoint, Reason: "Port page view link (created by the port link for a signed-in user after agent.port_access; checked on every request together with that user's current agent.port_access on the agent), experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/telegram/link", Kind: ExemptionInternalOnly, Reason: "Chat account link registration, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/telegram/link/status", Kind: ExemptionInternalOnly, Reason: "Chat account link status, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/discord/link", Kind: ExemptionInternalOnly, Reason: "Chat account link registration, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/discord/link/status", Kind: ExemptionInternalOnly, Reason: "Chat account link status, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/teams/link", Kind: ExemptionInternalOnly, Reason: "Chat account link registration, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/teams/link/status", Kind: ExemptionInternalOnly, Reason: "Chat account link status, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/slack/link", Kind: ExemptionInternalOnly, Reason: "Chat account link registration, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/slack/link/status", Kind: ExemptionInternalOnly, Reason: "Chat account link status, broker-authenticated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/pre-start-hooks/", Kind: ExemptionHubAdmin, Reason: "Hub pre-start hooks by ID; GET is open to any user with scripts redacted for non-admins and every token; PUT, DELETE and activate are the hub.lifecyclehooks.update operation (requireHubAdmin).", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/delegation-adoption", Kind: ExemptionHubAdmin, Reason: "Delegation-provenance adoption status; hub system admin on a session or local development credential only (route guard plus handler check). No registered permission, so it cannot be delegated.", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/delegation-adoption/previews", Kind: ExemptionHubAdmin, Reason: "Delegation-provenance adoption preview; read-only planning, hub system admin on a session or local development credential only.", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/delegation-adoption/commits", Kind: ExemptionHubAdmin, Reason: "Delegation-provenance adoption commit (adopt or revert); hub system admin on a session or local development credential only, rechecked in the commit transaction; per-hop mutation audit. Operation contract deferred, as for the other hub-admin exemptions.", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/admin/keys/status", Kind: ExemptionHubAdmin, Reason: "Server key status report (IDs, deadlines, policy state, aggregate counts; never key material or record identifiers), behind server.secret_rotation; unscoped platform admin on a session or local development credential only (route guard falls back to requireAdmin). No registered permission, so it cannot be delegated.", Owner: "route_metadata.go"},

	// Workstation endpoints — workstation token authentication
	{Pattern: "/api/v1/system/identity", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/status", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/check", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/runtime", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/init", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/images/pull", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/images/build", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/apple-dns", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/registry", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/workstation-settings", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/welcome/preview", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/welcome/install", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/welcome/skip", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/fs/list", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/fs/mkdir", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/system/fs/validate-path", Kind: ExemptionInternalOnly, Reason: "Workstation system endpoint, workstation-token auth", Owner: "route_metadata.go"},

	// Broker HMAC endpoints — broker authentication
	{Pattern: "/api/v1/brokers", Kind: ExemptionInternalOnly, Reason: "Broker registration, broker-HMAC auth", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/brokers/join", Kind: ExemptionInternalOnly, Reason: "Broker join, broker-HMAC auth", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/brokers/", Kind: ExemptionInternalOnly, Reason: "Broker by ID, broker-HMAC auth", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "/api/v1/broker/callback", Kind: ExemptionInternalOnly, Reason: "Broker callback, broker-HMAC auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/broker/inbound", Kind: ExemptionInternalOnly, Reason: "Broker message inbound, broker-HMAC auth; per-message authz via authorizeAgentMessage", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/broker/inbound/routed", Kind: ExemptionInternalOnly, Reason: "Broker routed message inbound, broker-HMAC auth; per-agent authorization via routing resolution", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/broker/inbound/attachments", Kind: ExemptionInternalOnly, Reason: "Broker attachment upload, broker-HMAC auth; sender and target authorization via authorizeBrokerAttachmentSender before any file is stored", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/broker/inbound/attachments/check", Kind: ExemptionInternalOnly, Reason: "Broker attachment check, broker-HMAC auth; writes nothing; sender authorization via authorizeBrokerAttachmentSender", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/broker/projects", Kind: ExemptionInternalOnly, Reason: "Broker project list, broker-HMAC auth", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/runtime-brokers/connect", Kind: ExemptionInternalOnly, Reason: "Runtime broker WebSocket connect, broker-HMAC auth", Owner: "route_metadata.go"},

	// Agent token endpoints — agent JWT authentication
	// /api/v1/agent/gcp-token and /api/v1/agent/gcp-identity-token: cataloged
	// as gcp.identity.mint (agent-JWT entry points).
	{Pattern: "POST /api/v1/agent/identity-token", Kind: ExemptionInternalOnly, Reason: "Agent OIDC identity token, agent-JWT auth", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "POST /api/v1/agent/secrets", Kind: ExemptionInternalOnly, Reason: "Agent secret fetch, agent-JWT auth", Owner: "route_metadata.go", Response: ResponseCredential},
	{Pattern: "GET /api/v1/agent/hub", Kind: ExemptionInternalOnly, Reason: "Agent self-scoped hub metadata (hub_id), agent-JWT auth; refuses non-agent callers with 403 agents_only", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/agent/decisions", Kind: ExemptionInternalOnly, Reason: "Agent self-scoped decision list (asker_agent_id = caller), agent-JWT auth; refuses non-agent callers with 403 agents_only; experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/agent/decisions/", Kind: ExemptionInternalOnly, Reason: "Agent self-scoped decision show, interpreted-answer recording, and withdrawal (asker_agent_id = caller; source author permission verified via authorizeChatSend for interpreted answers), agent-JWT auth; refuses non-agent callers with 403 agents_only; experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/agent/secret-requests", Kind: ExemptionInternalOnly, Reason: "Agent self-scoped secret-request list (agent_id = caller), agent-JWT auth; refuses non-agent callers with 403 agents_only; experiment-gated behind hub.agent_secrets", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/agent/secret-requests/", Kind: ExemptionInternalOnly, Reason: "Agent self-scoped secret-request withdrawal (agent_id = caller), agent-JWT auth; refuses non-agent callers with 403 agents_only; experiment-gated behind hub.agent_secrets", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/agent/command-requests", Kind: ExemptionInternalOnly, Reason: "Agent self-scoped command-request list (agent_id = caller), agent-JWT auth; refuses non-agent callers with 403 agents_only; experiment-gated behind hub.command_requests", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/agent/command-requests/", Kind: ExemptionInternalOnly, Reason: "Agent self-scoped command-request withdrawal (agent_id = caller), agent-JWT auth; refuses non-agent callers with 403 agents_only; experiment-gated behind hub.command_requests", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/conduit", Kind: ExemptionInternalOnly, Reason: "Conduit session, agent-JWT auth (own agent row only) or runtime broker HMAC auth (shared connect verifier; carries broker RPCs), experiment-gated", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/desktop-guest/redeem", Kind: ExemptionInternalOnly, Reason: "Desktop guest one-use bootstrap redemption: the credential is no identity and is verified against the live launch binding (project, desktop, allocation, incarnation, operation, broker, scope) in the handler; confers no stream, shell or transport right; 404 unless hub.conduit and hub.desktops are on", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/desktop-guest/refresh", Kind: ExemptionInternalOnly, Reason: "Desktop guest workload token rotation: verified against the live launch binding in the handler on every call; confers no stream, shell or transport right; 404 unless hub.conduit and hub.desktops are on", Owner: "route_metadata.go"},

	// Webhook endpoints — signature verification
	{Pattern: "/api/v1/webhooks/github", Kind: ExemptionInternalOnly, Reason: "GitHub webhook, signature-verified", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/webhooks/jira", Kind: ExemptionInternalOnly, Reason: "Jira Cloud webhook, signature-verified, experiment-gated behind hub.jira_integration", Owner: "route_metadata.go"},
	{Pattern: "/api/v1/hooks/{id}", Kind: ExemptionInternalOnly, Reason: "dual-posture generic webhook ingress (anonymous HMAC or hub_token authenticated via webhook_endpoint.send)", Owner: "route_metadata.go"},

	// GitHub App admin endpoints — fully converted to catalog operations
	// (hub.githubapp.read, hub.githubapp.update) with method-aware route guard
	// enforcement. Exemptions removed; see Catalog OperationSpec entries.

}

// MutationClassifications maps every discovered security-relevant mutation
// call site to either a catalog operation or a reviewed exemption. This table
// is the R3 exit-gate artifact: every scanner-discovered site must appear
// here, and every entry here must still be discoverable by the scanner.
//
// Organized by source file for reviewability.
var MutationClassifications = []MutationClassification{
	// -----------------------------------------------------------------------
	// Agent delegation (.design/agent-delegation.md): issuance, exchange
	// (with the supersede of credentials past the per-grant cap), grant and
	// credential revocation, the hub's own revocation of a grant whose
	// issuer is a reserved platform identity, and the credential purge job.
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_agent_delegation.go", Function: "writeAgentDelegationGrantTx", Symbol: "CreateAgentDelegationGrant", OperationID: "agent.delegation.create"},
	{File: "pkg/hub/handlers_agent_delegation.go", Function: "handleExchangeAgentDelegation", Symbol: "CreateAgentDelegatedCredential", OperationID: "agent.delegation.exchange"},
	{File: "pkg/hub/agent_delegation.go", Function: "revokeAgentDelegationGrantBySystem", Symbol: "RevokeAgentDelegationGrant", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-initiated revocation of a grant whose issuer is a reserved platform identity, with its mutation audit in the same transaction; it only narrows access", Scope: "pkg/hub/agent_delegation.go"}},
	{File: "pkg/hub/agent_delegation_lifecycle.go", Function: "revokeAgentDelegationGrantTx", Symbol: "RevokeAgentDelegationGrant", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Shared grant revocation core, with its mutation audit in the caller's transaction: called by handleRevokeAgentDelegation (agent.delegation.revoke, after its per-grant control authority check), by revokeAllAgentDelegations (agent.delegation.revokeall, for each grant that passes the same per-grant control authority check) and by revokeAgentDelegationGrantsTx, the hub-initiated revocation of an agent's or an issuer's grants that a lifecycle change calls for (the agent soft-delete, hard-delete, restore and reincarnation-claim hooks, the project delete cascade, and best effort after an agent suspend or an issuer suspend or delete); it only narrows access", Scope: "pkg/hub/agent_delegation_lifecycle.go"}},
	{File: "pkg/hub/handlers_agent_delegation.go", Function: "handleExchangeAgentDelegation", Symbol: "RevokeAgentDelegatedCredential", OperationID: "agent.delegation.exchange"},
	{File: "pkg/hub/handlers_agent_delegation_manage.go", Function: "handleRevokeAgentDelegatedCredential", Symbol: "RevokeAgentDelegatedCredential", OperationID: "agent.delegation.credential.revoke"},
	{File: "pkg/hub/handlers_agent_delegation_manage.go", Function: "agentDelegatedCredentialPurgeHandler", Symbol: "PurgeAgentDelegatedCredentials", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Scheduled deletion of delegated credential rows whose expiry is more than the retention period in the past; such a credential is already refused at use, so the deletion changes no authorization outcome", Scope: "pkg/hub/handlers_agent_delegation_manage.go"}},
	// -----------------------------------------------------------------------
	// Table retention sweeps (ptone/scion#12276): bounded hourly purge of
	// expired inactive SA assignments and terminal leaf delegation edges.
	// -----------------------------------------------------------------------
	{File: "pkg/hub/tablesweep/sweeper.go", Function: "RunTick", Symbol: "PurgeInactiveAgentServiceAccountAssignments", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Scheduled retention sweep deleting inactive agent service account assignment rows past the retention cutoff, excluding rows needed for live soft-deleted agent restore or in-flight reincarnation rollback; active rows are never deleted", Scope: "pkg/hub/tablesweep/sweeper.go"}},
	{File: "pkg/hub/tablesweep/sweeper.go", Function: "RunTick", Symbol: "PurgeInactiveDelegationEdges", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Scheduled retention sweep deleting inactive terminal leaf agent delegation edges past the retention cutoff whose delegate no longer exists, has no outgoing delegation edges, and is not referenced by delegation_adoptions; preserves live authority chains and ListDelegationDescendants bridges", Scope: "pkg/hub/tablesweep/sweeper.go"}},
	// -----------------------------------------------------------------------
	// Project visitor grants (ptone/scion#4603): the grant routes, and first
	// contact in the auth middleware's visitor lookup. The revoke route's
	// delete, and its exclusion of a visitor from the rule that bound them,
	// are in the membership service (RemoveVisitor), below.
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_project_visitors.go", Function: "grantProjectVisitor", Symbol: "CreateFederatedUser", OperationID: "project.visitors.add"},
	{File: "pkg/hub/handlers_project_visitors.go", Function: "grantProjectVisitor", Symbol: "CreateVisitorRoleBinding", OperationID: "project.visitors.add"},
	{File: "pkg/hub/handlers_project_visitors.go", Function: "grantProjectWorkloadVisitor", Symbol: "CreateVisitorRoleBinding", OperationID: "project.visitors.add"},
	{File: "pkg/hub/handlers_project_visitors.go", Function: "handleUpdateProjectVisitor", Symbol: "UpdateVisitorRoleBindingWindow", OperationID: "project.visitors.update"},
	{File: "pkg/hub/handlers_federated_workloads.go", Function: "registerFederatedWorkload", Symbol: "CreateFederatedUser", OperationID: "hub.federatedworkloads.register"},
	{File: "pkg/hub/handlers_federated_workloads.go", Function: "registerFederatedWorkload", Symbol: "LinkFederatedIdentity", OperationID: "hub.federatedworkloads.register"},
	{File: "pkg/hub/federation_visitor.go", Function: "linkPendingVisitor", Symbol: "CreateFederatedUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "First contact during federated authentication for a person visitor matching an active visitor rule: creates a pending person federated account (never a workload marker) and immediately links and activates it in the same transaction; rolls back if no rule binds it", Scope: "pkg/hub/federation_visitor.go"}},
	{File: "pkg/hub/federation_visitor.go", Function: "linkPendingVisitor", Symbol: "LinkPendingFederatedUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "First contact during federated authentication: a verified issuer token for a user of an issuer that allows visitor grants, with a present and (where the issuer sends it) verified email, links its subject to the pending federated account a project owner granted that email, or to a new account when a project owner's visitor rule matches the email's domain, and activates it; the visitor_linked audit record is written in the same transaction. The link itself adds no grant", Scope: "pkg/hub/federation_visitor.go"}},
	{File: "pkg/hub/federation_visitor.go", Function: "bindVisitorRules", Symbol: "CreateVisitorRoleBinding", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Visitor rule binding during federated authentication: for a verified issuer token for a user of an issuer that allows visitor grants, with a present and (where the issuer sends it) verified email that passes the issuer's allowed_emails and allowed_domains, it binds the linked federated account to the project-visitor role on each project whose active visitor rule (added by a holder of project.manage_visitors under project.visitors.rules.add) names that issuer and exactly the email's domain, unless the account has an exclusion from the rule or already has a visitor binding there other than an inactive visitor grant by email. The store refuses a rule that is missing or not active when the binding is written, and gives the binding the rule's ID and its window as read in the same transaction; a visitor_linked audit record naming the rule is written in the same transaction. It grants nothing the rule did not", Scope: "pkg/hub/federation_visitor.go"}},
	{File: "pkg/hub/federation_visitor.go", Function: "bindVisitorRules", Symbol: "DeleteInactiveVisitorGrant", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Visitor rule binding during federated authentication: when the linked federated account's only visitor binding on the rule's project is a visitor grant by email whose window does not contain the current time (expired or not started), that grant is deleted, after the store re-reads and re-checks it in the same transaction, and replaced by the rule's binding; the visitor_linked audit record names the replaced binding. An active grant by email is never deleted, and the transaction rolls back if the rule binding is then refused, so no access is lost", Scope: "pkg/hub/federation_visitor.go"}},
	{File: "pkg/hub/handlers_project_visitor_rules.go", Function: "handleAddProjectVisitorRule", Symbol: "CreateProjectVisitorRule", OperationID: "project.visitors.rules.add"},
	{File: "pkg/hub/handlers_project_visitor_rules.go", Function: "handleUpdateProjectVisitorRule", Symbol: "UpdateProjectVisitorRuleWindow", OperationID: "project.visitors.rules.update"},
	{File: "pkg/hub/handlers_project_visitor_rules.go", Function: "handleRemoveProjectVisitorRule", Symbol: "DeleteProjectVisitorRule", OperationID: "project.visitors.rules.remove"},
	// -----------------------------------------------------------------------
	// pkg/hub/project_membership_service.go — RS1 bounded domain service
	// Mutations moved from handlers to the service in RS1. Handlers now
	// delegate to the service and never directly mutate RoleBindings.
	// -----------------------------------------------------------------------
	{File: "pkg/hub/project_membership_service.go", Function: "AddMember", Symbol: "CreateRoleBinding", OperationID: "project.membership.add"},
	{File: "pkg/hub/project_membership_service.go", Function: "UpdateMemberRole", Symbol: "CreateRoleBinding", OperationID: "project.membership.update"},
	{File: "pkg/hub/project_membership_service.go", Function: "UpdateMemberRole", Symbol: "DeleteRoleBinding", OperationID: "project.membership.update"},
	{File: "pkg/hub/project_leave.go", Function: "removeProjectBindingsTx", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "governed remove step shared by RemoveMember (project.membership.remove) and LeaveProject (project.membership.leave, ptone/scion#7494): both callers run the credential gate and their governance (the matrix for remove, self-only direct user bindings classified by leaveBindingClass for leave), take the admin-guard and project membership locks and re-read the bindings under them before this call; the step reads the usable-owner pre-state, runs the constraint-admin lockout guard, deletes, and enforces the last-owner rule on the post-state in the same transaction", Scope: "pkg/hub/project_leave.go"}},
	{File: "pkg/hub/project_membership_service.go", Function: "RemoveVisitor", Symbol: "DeleteRoleBinding", OperationID: "project.visitors.remove"},
	{File: "pkg/hub/project_membership_service.go", Function: "RemoveVisitor", Symbol: "CreateProjectVisitorExclusion", OperationID: "project.visitors.remove"},
	{File: "pkg/hub/project_membership_service.go", Function: "TransferOwnership", Symbol: "CreateRoleBinding", OperationID: "project.membership.transfer"},
	{File: "pkg/hub/project_membership_service.go", Function: "replaceBindingTx", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "RS1 one-binding invariant: atomic binding replacement used by AddMember/UpdateMemberRole/TransferOwnership; always called from a governed service method", Scope: "pkg/hub/project_membership_service.go"}},
	{File: "pkg/hub/project_membership_service.go", Function: "replaceBindingTx", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "RS1 one-binding invariant: atomic binding replacement cleanup; always called from a governed service method", Scope: "pkg/hub/project_membership_service.go"}},
	{File: "pkg/hub/project_membership_service.go", Function: "MigrateMultiRoleBindings", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "RS1 R-3 pre-constraint migration: removes duplicate bindings keeping highest authority; idempotent, admin-only, runs within transaction", Scope: "pkg/hub/project_membership_service.go"}},
	// ptone/scion#2529 P1: applyRolePlanTx is the purpose-named delete-then-
	// create step for project_membership_set.go's SetMemberRoles (the atomic
	// "set roles for principal" engine backing PUT/DELETE
	// .../members/principals/{type}/{id}) — the only place that engine calls
	// tx.CreateRoleBinding/tx.DeleteRoleBinding, keeping every direct
	// role-binding mutation call enumerable in this one file per RS1 O-3
	// (rs1_extended_test.go TestRS1_AST_BypassPathsDocumented). SetMemberRoles
	// runs the credential gate and CanDelegate pre-transaction, and
	// re-evaluates governance / custom-role authority (including the F1
	// role_binding.* structural guard) and the actor-authority-change check
	// under the project lock before calling applyRolePlanTx; the last-owner
	// guard runs on the post-state afterwards in the same transaction — the
	// same way AddMember/UpdateMemberRole/TransferOwnership govern
	// replaceBindingTx above. Review r1 F3: this replaces the earlier
	// generic txCreateRoleBinding/txDeleteRoleBinding forwarders, which were
	// reusable primitives that left the governed call site invisible to this
	// catalog; applyRolePlanTx is a single-purpose step, so this entry
	// covers exactly what it does. A dedicated OperationID (e.g.
	// project.membership.set) is deferred: wiring one requires a
	// route_metadata.go entry, which is out of scope for P1.
	{File: "pkg/hub/project_membership_service.go", Function: "applyRolePlanTx", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "governed delete-then-create step for SetMemberRoles (project_membership_set.go): credential gate and CanDelegate run pre-transaction; governance/custom-role authority, the role_binding.* guard and an actor-authority-change check are re-evaluated under the project lock inside WithTx before this call; the last-owner guard is enforced on the post-state in the same transaction and a violation rolls back every mutation", Scope: "pkg/hub/project_membership_service.go"}},
	{File: "pkg/hub/project_membership_service.go", Function: "applyRolePlanTx", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "governed delete-then-create step for SetMemberRoles (project_membership_set.go): credential gate and CanDelegate run pre-transaction; governance/custom-role authority, the role_binding.* guard and an actor-authority-change check are re-evaluated under the project lock inside WithTx before this call; the last-owner guard is enforced on the post-state in the same transaction and a violation rolls back every mutation", Scope: "pkg/hub/project_membership_service.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_roles.go — role/binding CRUD
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_roles.go", Function: "createRoleBinding", Symbol: "CreateRoleBinding", OperationID: "role.binding.create"},
	{File: "pkg/hub/handlers_roles.go", Function: "deleteRoleBinding", Symbol: "DeleteRoleBinding", OperationID: "role.binding.delete"},
	{File: "pkg/hub/handlers_roles.go", Function: "createRoleDefinition", Symbol: "CreateRoleDefinition", OperationID: "role.definition.create"},
	{File: "pkg/hub/handlers_roles.go", Function: "importRoleDefinitions", Symbol: "CreateRoleDefinition", OperationID: "role.definition.create"},
	{File: "pkg/hub/handlers_roles.go", Function: "duplicateRoleDefinition", Symbol: "CreateRoleDefinition", OperationID: "role.definition.create"},
	{File: "pkg/hub/handlers_roles.go", Function: "updateRoleDefinition", Symbol: "UpdateRoleDefinition", OperationID: "role.definition.update"},
	{File: "pkg/hub/handlers_roles.go", Function: "deleteRoleDefinition", Symbol: "DeleteRoleDefinition", OperationID: "role.definition.delete"},

	// -----------------------------------------------------------------------
	// pkg/hub/authz/accessconstraint/access_constraint_governance*.go — transactional governance
	// PR #1445 moved store mutations from handlers to the governance layer.
	// Audited creates and updates run in the dedicated transactional helpers
	// with their history row; deletes and role-binding changes remain in the
	// core file.
	// -----------------------------------------------------------------------
	{File: "pkg/hub/authz/accessconstraint/access_constraint_governance_auditevent.go", Function: "CreateAccessConstraintWithAudit", Symbol: "CreateAccessConstraint", OperationID: "access.constraint.create"},
	{File: "pkg/hub/authz/accessconstraint/access_constraint_governance_auditevent.go", Function: "updateAccessConstraintWithAudit", Symbol: "UpdateAccessConstraint", OperationID: "access.constraint.update"},
	{File: "pkg/hub/authz/accessconstraint/access_constraint_governance.go", Function: "CommitBoundaryChange", Symbol: "DeleteAccessConstraint", OperationID: "access.constraint.delete"},
	{File: "pkg/hub/authz/accessconstraint/access_constraint_governance.go", Function: "ReplaceRoleBindingTx", Symbol: "CreateRoleBinding", OperationID: "role.binding.replace"},
	{File: "pkg/hub/authz/accessconstraint/access_constraint_governance.go", Function: "ReplaceRoleBindingTx", Symbol: "DeleteRoleBinding", OperationID: "role.binding.replace"},

	// -----------------------------------------------------------------------
	// pkg/hub/authz/accessconstraint/access_constraint_recovery.go — constraint recovery operations
	// -----------------------------------------------------------------------
	{File: "pkg/hub/authz/accessconstraint/access_constraint_recovery.go", Function: "RecoverAll", Symbol: "UpdateAccessConstraint", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "Constraint recovery: re-enables constraints disabled by audit failure", Scope: "pkg/hub/authz/accessconstraint/access_constraint_recovery.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_groups.go — group CRUD and membership
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_groups.go", Function: "createGroup", Symbol: "CreateGroup", OperationID: "group.create"},
	{File: "pkg/hub/handlers_groups.go", Function: "createGroup", Symbol: "AddGroupMember", OperationID: "group.create"},
	{File: "pkg/hub/handlers_groups.go", Function: "updateGroup", Symbol: "UpdateGroup", OperationID: "group.update"},
	{File: "pkg/hub/handlers_groups.go", Function: "updateGroup", Symbol: "UpdateGroup", OperationID: "group.update"},
	{File: "pkg/hub/handlers_groups.go", Function: "deleteGroup", Symbol: "DeleteGroup", OperationID: "group.delete"},
	{File: "pkg/hub/handlers_groups.go", Function: "addGroupMember", Symbol: "AddGroupMember", OperationID: "group.member.add"},
	{File: "pkg/hub/handlers_groups.go", Function: "removeGroupMember", Symbol: "RemoveGroupMember", OperationID: "group.member.remove"},

	// -----------------------------------------------------------------------
	// pkg/hub/gcp/handlers_gcp_identity.go — GCP service account operations
	// -----------------------------------------------------------------------
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "createGCPServiceAccount", Symbol: "CreateGCPServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "HandleAgentGCPToken", Symbol: "GenerateAccessToken", OperationID: "gcp.identity.mint"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "CreateGCPServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "CreateServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "DeleteServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "DeleteServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "DeleteServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "DeleteServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "SetIAMPolicy", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "mintGCPServiceAccount", Symbol: "SetIAMPolicy", OperationID: "gcp.identity.create"},
	// applyGCPVerificationResult persists every verification outcome: the verify
	// routes (gcp.identity.verify) and the auto-verify step of both create
	// handlers (gcp.identity.create) reach it after their own authorization.
	{File: "pkg/hub/gcp/handlers_gcp_identity.go", Function: "applyGCPVerificationResult", Symbol: "UpdateGCPServiceAccount", OperationID: "gcp.identity.verify"},

	// -----------------------------------------------------------------------
	// pkg/hub/gcp/gcp_sa_reserved.go — startup scan for reserved GCP SA identities
	// -----------------------------------------------------------------------
	{File: "pkg/hub/gcp/gcp_sa_reserved.go", Function: "ScanReservedGCPServiceAccounts", Symbol: "UpdateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Startup scan flags existing GCP service account rows matching Hub's own identity", Scope: "pkg/hub/gcp/gcp_sa_reserved.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/gcp/gcp_sa_remove.go — shared delete body (ptone/scion#4022)
	// -----------------------------------------------------------------------
	// Both DELETE routes (nested deleteGCPServiceAccount and flat
	// deleteGCPServiceAccountByID) authorize ActionDelete on the account and
	// then call RemoveGCPServiceAccount, which performs the delete.
	{File: "pkg/hub/gcp/gcp_sa_remove.go", Function: "RemoveGCPServiceAccount", Symbol: "DeleteGCPServiceAccount", OperationID: "gcp.identity.delete"},

	// -----------------------------------------------------------------------
	// pkg/hub/gcp/handlers_gcp_identity_scoped.go — hub-scoped GCP identity
	// -----------------------------------------------------------------------
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "createHubScopedGCPServiceAccount", Symbol: "CreateGCPServiceAccount", OperationID: "gcp.identity.create"},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "SetIAMPolicy", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: sets IAM policy on new service account", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "SetIAMPolicy", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: sets IAM policy on new service account", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: creates GCP service account record", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "CreateServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: creates IAM service account via GCP API", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "DeleteServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: rollback cleanup on failure", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "DeleteServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: rollback cleanup on failure", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "DeleteServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: rollback cleanup on failure", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},
	{File: "pkg/hub/gcp/handlers_gcp_identity_scoped.go", Function: "mintHubScopedGCPServiceAccount", Symbol: "DeleteServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Hub-scope GCP SA mint: rollback cleanup on failure", Scope: "pkg/hub/gcp/handlers_gcp_identity_scoped.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/useraccesstoken.go — user access token CRUD
	// -----------------------------------------------------------------------
	{File: "pkg/hub/useraccesstoken.go", Function: "CreateTokenWithParams", Symbol: "CreateUserAccessToken", OperationID: "credential.token.create"},
	{File: "pkg/hub/useraccesstoken.go", Function: "RevokeToken", Symbol: "RevokeUserAccessToken", OperationID: "credential.token.revoke"},
	{File: "pkg/hub/useraccesstoken.go", Function: "DeleteToken", Symbol: "DeleteUserAccessToken", OperationID: "credential.token.revoke"},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_users_core.go — user management
	// -----------------------------------------------------------------------
	// deleteUserRowCascadeModeTx (through deleteUserRowCascadeTx, with the
	// binding cascade it calls) is shared by user.admin.delete and
	// testidentity.delete (handleDeleteTestIdentity), which reaches it only
	// for a kind=test_fixture row. The completion of a forced user delete
	// (completeUserDeletion, user.admin.delete) reaches it too.
	{File: "pkg/hub/handlers_users_core.go", Function: "deleteUserRowCascadeModeTx", Symbol: "DeleteUser", OperationID: "user.admin.delete"},
	{File: "pkg/hub/user_delete_force.go", Function: "forceDeleteUserTx", Symbol: "MarkUserDeleting", OperationID: "user.admin.delete"},
	{File: "pkg/hub/useraccesstoken.go", Function: "revokeUserAccessTokensForUserTx", Symbol: "RevokeUserAccessTokensForUser", OperationID: "user.admin.delete"},
	{File: "pkg/hub/useraccesstoken.go", Function: "revokeUserAccessTokensForUserProjectTx", Symbol: "RevokeUserAccessTokensForUserProject", OperationID: "project.membership.leave"},
	{File: "pkg/hub/handlers_users_core.go", Function: "deleteUserRowCascadeModeTx", Symbol: "DeleteGroupMembershipsForUser", OperationID: "user.admin.delete"},
	{File: "pkg/hub/handlers_users_core.go", Function: "guardAndCascadeUserRoleBindingsCheckTx", Symbol: "DeleteRoleBindingsForPrincipal", OperationID: "user.admin.delete"},
	{File: "pkg/hub/handlers_users_core.go", Function: "guardAndCascadeUserRoleBindingsCheckTx", Symbol: "DeleteRoleBinding", OperationID: "user.admin.delete"},
	{File: "pkg/hub/handlers_users_core.go", Function: "updateUser", Symbol: "UpdateUser", OperationID: "user.update"},
	{File: "pkg/hub/handlers_test_identities.go", Function: "handleCreateTestIdentity", Symbol: "CreateTestFixtureUser", OperationID: "testidentity.create"},
	{File: "pkg/hub/handlers_test_admin_identities.go", Function: "handleIssueTestAdminIdentity", Symbol: "CreateTestAdminUser", OperationID: "testidentity.admin.create"},
	{File: "pkg/hub/handlers_test_admin_identities.go", Function: "revokeTestAdminIdentityWith", Symbol: "DeleteRoleBindingsForPrincipal", OperationID: "testidentity.admin.revokeall"},
	{File: "pkg/hub/handlers_test_admin_identities.go", Function: "revokeTestAdminIdentityWith", Symbol: "UpdateUser", OperationID: "testidentity.admin.revokeall"},
	// Test identity purge (ptone/scion#4240, Phase 3b): resources selected
	// by their fixture_root_id stamp, removed under testidentity.delete.
	{File: "pkg/hub/fixture_purge.go", Function: "purgeFixtureGroup", Symbol: "DeleteGroup", OperationID: "testidentity.delete"},
	{File: "pkg/hub/project_fixture_purge.go", Function: "purgeFixtureProject", Symbol: "DeleteRoleBinding", OperationID: "testidentity.delete"},
	{File: "pkg/hub/project_fixture_purge.go", Function: "purgeFixtureProject", Symbol: "DeleteProject", OperationID: "testidentity.delete"},
	{File: "pkg/hub/test_admin_purge.go", Function: "detachTestAdminGroups", Symbol: "RemoveChildGroupEdge", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Expiry reaper (system actor): remove the child-group edges of groups an expired admin-kind test identity created, before the purge; only ever removes, never grants; audited per edge", Scope: "pkg/hub/test_admin_purge.go"}},
	// pkg/hub/user_delete_data.go — deleted user's user-scope secrets when no secret backend is configured (ptone/scion#2769)
	{File: "pkg/hub/user_delete_data.go", Function: "removeUserScopedSecretRowsWithoutBackend", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Reads a deleted user's user-scope secret row only to tell a value stored in the hub database from an external reference; never returned; runs after user.admin.delete or the allow-list delete commits, or from the startup sweep for users that no longer exist", Scope: "pkg/hub/user_delete_data.go"}},
	{File: "pkg/hub/user_delete_data.go", Function: "removeUserScopedSecretRowsWithoutBackend", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Deletes a deleted user's user-scope secret rows whose value is stored in the hub database when no secret backend is configured; runs after user.admin.delete or the allow-list delete commits, or from the startup sweep for users that no longer exist", Scope: "pkg/hub/user_delete_data.go"}},
	{File: "pkg/hub/user_delete_data.go", Function: "removeUserPendingSecrets", Symbol: "DeletePendingSecretsByScope", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Deletes the pending secrets awaiting a deleted user's decision and releases their held values; runs after user.admin.delete or the allow-list delete commits, or from the startup sweep for users that no longer exist", Scope: "pkg/hub/user_delete_data.go"}},
	// pkg/hub/handlers_pending_secrets.go — pending secrets (agent write, owner decision)
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "agentWritePendingUserSecret", Symbol: "CreateOrReplacePendingSecret", OperationID: "agent.secrets.access"},
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "agentWritePendingUserSecret", Symbol: "RecordPendingSecretHeldRef", OperationID: "agent.secrets.access"},
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "agentWritePendingUserSecret", Symbol: "RecordPendingSecretHeldRef", OperationID: "agent.secrets.access"},
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "dropPendingValuesWithBackend", Symbol: "RecordPendingSecretHeldRef", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Records an externally held pending value ref for hourly sweep retry after a transient post-commit DropPending failure; internal cleanup only", Scope: "pkg/hub/handlers_pending_secrets.go"}},
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "dropPendingValuesWithBackend", Symbol: "DeletePendingSecretHeldRefs", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Removes held-ref tracking rows after DropPending succeeds; internal cleanup only", Scope: "pkg/hub/handlers_pending_secrets.go"}},
	{File: "pkg/hub/pending_secret_expiry.go", Function: "releaseDBTrackedPendingValues", Symbol: "DeletePendingSecretHeldRefs", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Removes held-ref tracking rows after the hourly orphan sweep drops unreferenced externally held values; system-only background sweep", Scope: "pkg/hub/pending_secret_expiry.go"}},
	{File: "pkg/hub/pending_secret_expiry.go", Function: "releaseListedPendingValues", Symbol: "DeletePendingSecretHeldRefs", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Removes held-ref tracking rows after the optional ListHeldPending fallback drops unreferenced externally held values; system-only background sweep", Scope: "pkg/hub/pending_secret_expiry.go"}},
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "approvePendingSecret", Symbol: "ClaimPendingSecretForApproval", OperationID: "secret.user.pending.decide"},
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "restoreClaimedPendingSecret", Symbol: "RestorePendingSecret", OperationID: "secret.user.pending.decide"},
	{File: "pkg/hub/handlers_pending_secrets.go", Function: "rejectPendingSecret", Symbol: "ClaimPendingSecret", OperationID: "secret.user.pending.decide"},
	{File: "pkg/hub/handlers_users_core.go", Function: "createSuperAdminBindingTx", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Super-admin binding creation inside single atomic WithTx in updateUser; caller checks user.promote + CanDelegate; uses SystemReconcileCreatedBy sentinel", Scope: "pkg/hub/handlers_users_core.go"}},
	{File: "pkg/hub/handlers_users_core.go", Function: "deleteSuperAdminBindingTx", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Super-admin binding deletion inside single atomic WithTx in updateUser; caller checks user.promote + CanDelegate from canonical binding state; guarded by checkLastSuperAdminTx with serialization lock, self-lockout re-check, and full error propagation (R4-fix)", Scope: "pkg/hub/handlers_users_core.go"}},
	{File: "pkg/hub/multiidentity/service.go", Function: "HandleSetPrimary", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Syncs users.email to the caller's own newly promoted verified primary Google identity inside LockUserRow transaction; interactive session-only with CSRF guard, gated by hub.multi_identity", Scope: "pkg/hub/multiidentity/service.go"}},
	{File: "pkg/hub/multiidentity/service.go", Function: "handleUnlink", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Syncs users.email when atomically promoting newPrimaryIdentityId during primary identity unlink inside LockUserRow transaction; caller checked session-only + step-up (self) or user.update + session-only + testAdminPolicyDeny (admin), gated by hub.multi_identity", Scope: "pkg/hub/multiidentity/service.go"}},
	{File: "pkg/hub/deps_multiidentity.go", Function: "SyncUserAdminRoleTx", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Re-evaluates D1 admin_emails across remaining verified linked Google identities inside LockUserRow transaction during link or unlink; preserves UI-promoted super-admin bindings and demotionSafe", Scope: "pkg/hub/deps_multiidentity.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_roles.go — generic role-binding delete with super-admin guard (R6)
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_roles.go", Function: "deleteSystemSuperAdminBinding", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Super-admin binding deletion via generic DELETE endpoint inside atomic WithTx; guarded by CanDelegate, self-lockout, checkLastSuperAdminTx with serialization lock, and transactional audit (R6)", Scope: "pkg/hub/handlers_roles.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_agents_core.go — agent lifecycle
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_agents_core.go", Function: "deleteFailedCreateRow", Symbol: "FinalizeAgentDeletion", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Agent create rollback fallback: deletes the failed create's row, in one transaction with the deactivation of its delegation edges and service-account assignments, when compensateAgentCreate fails with an error other than errCreateRowDeleteHeld. Reached only via cleanupFailedCreate, and acts only on the create's own newly committed row, by its new ID (api.NewUUID), which the same create committed moments earlier (commitAgentCreate); no caller passes another agent's row. Entry points: (1) the HTTP create, every post-commit failure path of createAgentInProject (storage, upload_url, workspace_storage, workspace_upload, workspace_record (ptone/scion#3730), managed, managed_record, run_intent, dispatch_env_gather, dispatch, missing_env and provision stages); createAgentInProject runs from createAgent (POST /api/v1/agents) and createProjectAgent (POST /api/v1/projects/:id/agents), both of which first pass authorizeAgentCreate (agent.create on the target project); (2) the scheduler's dispatch_agent fire (dispatchAgentEventHandler), whose rollback runs when the run-intent write (createStageRunIntent) or the dispatch (createStageDispatch) fails; the fire first passes authorizeScheduledAgentCreate, re-checked at fire time under the event's authorization revision (agent.create on the event's project via agentCreateDecision, CanDelegate for the delegated role, and ScopeAgentCreate for an agent principal), and fireStanding (good standing of each authoring agent, by revision principal and CreatedBy), both before the commit. The hard delete is always conditional (ptone/scion#3557, ptone/scion#3958): predicate DeletedAtNull, and the in-transaction held check (createRowHeldCheck) refuses and rolls back when a delete holds the row (a live deleting claim or finalizing, per deletedOrDeleteHeld) or it is soft-deleted, leaving it to the delete engine; a failed delete or a lapsed claim does not block the rollback", Scope: "pkg/hub/handlers_agents_core.go"}},
	{File: "pkg/hub/handlers_agents_core.go", Function: "ensureHostSARecord", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Host SA record creation during agent assignment, broker-HMAC authenticated", Scope: "pkg/hub/handlers_agents_core.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/agent_create_tx.go — agent create rollback
	// -----------------------------------------------------------------------
	{File: "pkg/hub/agent_create_tx.go", Function: "compensateAgentCreate", Symbol: "FinalizeAgentDeletion", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Agent create rollback transaction: deletes the failed create's row, deactivates its edge and writes the agent_create_dispatch_failed audit in one transaction. Reached only via cleanupFailedCreate, and acts only on the create's own newly committed row, by its new ID (api.NewUUID), which the same create committed moments earlier (commitAgentCreate); no caller passes another agent's row. Entry points: (1) the HTTP create, every post-commit failure path of createAgentInProject (storage, upload_url, workspace_storage, workspace_upload, workspace_record (ptone/scion#3730), managed, managed_record, run_intent, dispatch_env_gather, dispatch, missing_env and provision stages); createAgentInProject runs from createAgent (POST /api/v1/agents) and createProjectAgent (POST /api/v1/projects/:id/agents), both of which first pass authorizeAgentCreate (agent.create on the target project); (2) the scheduler's dispatch_agent fire (dispatchAgentEventHandler), whose rollback runs when the run-intent write (createStageRunIntent) or the dispatch (createStageDispatch) fails; the fire first passes authorizeScheduledAgentCreate, re-checked at fire time under the event's authorization revision (agent.create on the event's project via agentCreateDecision, CanDelegate for the delegated role, and ScopeAgentCreate for an agent principal), and fireStanding (good standing of each authoring agent, by revision principal and CreatedBy), both before the commit. The hard delete is always conditional (ptone/scion#3557, ptone/scion#3958): predicate DeletedAtNull, and the in-transaction held check (createRowHeldCheck) refuses and rolls back when a delete holds the row (a live deleting claim or finalizing, per deletedOrDeleteHeld) or it is soft-deleted, leaving it to the delete engine; a failed delete or a lapsed claim does not block the rollback", Scope: "pkg/hub/agent_create_tx.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/agent_delete_engine.go — agent delete engine (ptone/scion#2483)
	// -----------------------------------------------------------------------
	{File: "pkg/hub/agent_delete_engine.go", Function: "finalizeAgentDeletion", Symbol: "FinalizeAgentDeletion", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Delete engine's terminal soft or hard delete. The engine only runs under a claim taken by performAgentDelete, which authorizes agent.delete on the target agent (authorizeAgentTargetAction) for both the agent and the project-scoped DELETE routes; the write is CAS-guarded by that claim. The reconcile drain and the engine's in_doubt recheck may re-claim a failed in_doubt delete (reclaimInDoubtDeletion, ptone/scion#2882), pinned by CAS to the claim the authorized DELETE took and keeping its stored request, so the finalize still acts only on a delete performAgentDelete authorized", Scope: "pkg/hub/agent_delete_engine.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_agent_create_helpers.go
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_agent_create_helpers.go", Function: "handleExistingAgent", Symbol: "FinalizeAgentDeletion", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Env-gather recreate: conditionally hard-deletes the existing provisioning agent row in one transaction (predicate DeletedAtNull and the in-transaction held check createRowHeldCheck, ptone/scion#4075), deactivating its edges and writing the agent_hard_delete audit (hardDeleteAgentTx); when a delete holds the row (a live deleting claim or finalizing, per deletedOrDeleteHeld) or it is gone or soft-deleted, the transaction rolls back and the row and its quotas are left to that delete. Route-guarded by the agent.create path: reached only from createAgentInProject via handleExistingAgent, after authorizeAgentCreate and the existing-agent lifecycle authorization", Scope: "pkg/hub/handlers_agent_create_helpers.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_agent_lifecycle.go
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_agent_lifecycle.go", Function: "revokeSuspendedCredentials", Symbol: "RevokeAgentCredentialsByAgent", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Agent suspend revokes every credential of the agent. Reached from suspendAgent, route-guarded by agent.update permission, and from the scheduler's autoSuspendAgent, which is hub-internal (no request; the route guard covers only the suspendAgent entry); it only narrows access", Scope: "pkg/hub/handlers_agent_lifecycle.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/agent_credential_revoke.go — shared best-effort revoke helper
	// -----------------------------------------------------------------------
	{File: "pkg/hub/membership_loss.go", Function: "holdAgentsTx", Symbol: "RevokeAgentCredentialsByAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-internal membership loss processor: revokes the credentials of agents it holds after their root user's project access ended, in the same transaction as the hold; reached only from the outbox processor and reconciler, never from a request handler", Scope: "pkg/hub/membership_loss.go"}},
	{File: "pkg/hub/membership_loss.go", Function: "membershipRestoreHook", Symbol: "RevokeAgentCredentialsByAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Restore transaction hook: revokes the credentials of a restored agent it holds because its root user is not admitted to the project; runs inside the already route-guarded restore transaction", Scope: "pkg/hub/membership_loss.go"}},
	{File: "pkg/hub/agent_scope_reissue.go", Function: "commitScopeReissue", Symbol: "RevokeAgentCredentialsByAgent", OperationID: "hub.authreset.reissue"},
	{File: "pkg/hub/agent_credential_revoke.go", Function: "revokeAgentCredentials", Symbol: "RevokeAgentCredentialsByAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Shared revoke helper (reached via revokeAgentCredentialsBestEffort) called from create/launch dispatch and handler cleanup paths that are themselves already route-guarded, and from the broker-HMAC-authenticated launch report endpoint; mirrors the existing delete and suspend revoke exemptions", Scope: "pkg/hub/agent_credential_revoke.go"}},
	{File: "pkg/hub/agent_credential_revoke.go", Function: "revokeAgentCredentialBestEffort", Symbol: "RevokeAgentCredential", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Agent token refresh, agent-JWT auth; old credential revoked on refresh", Scope: "pkg/hub/agent_credential_revoke.go"}},
	{File: "pkg/hub/agent_credential_revoke.go", Function: "newAgentCredentialPurgeHandlerWithLimits", Symbol: "PurgeExpiredAgentCredentials", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Scheduled deletion of expired agent credential rows whose expires_at is past the post-expiry retention grace window; expired credentials are already refused at verification, so the deletion changes no authorization outcome", Scope: "pkg/hub/agent_credential_revoke.go"}},
	{File: "pkg/hub/agent_lifecycle_tx.go", Function: "agentHardDeleteWork", Symbol: "RevokeAgentCredentialsByAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hard-delete transaction helper: revokes every active credential of the agent in the same FinalizeAgentDeletion transaction that removes its row; reached only from hardDeleteAgentTx (delete engine finalize and env-gather recreate), compensateAgentCreate and deleteFailedCreateRow, each of which is already route-guarded; only narrows access", Scope: "pkg/hub/agent_lifecycle_tx.go"}},
	{File: "pkg/hub/agent_lifecycle_tx.go", Function: "agentHardDeleteWork", Symbol: "DeleteSecretsByScope", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hard-delete transaction helper: deletes agent-scoped secret rows in the same FinalizeAgentDeletion transaction that removes the agent row (ptone/scion#8743)", Scope: "pkg/hub/agent_lifecycle_tx.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_projects_core.go — project lifecycle
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_projects_core.go", Function: "createProject", Symbol: "DeleteProject", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project create rollback, deletes on creation failure", Scope: "pkg/hub/handlers_projects_core.go"}},
	{File: "pkg/hub/handlers_projects_core.go", Function: "createProject", Symbol: "DeleteProject", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project create rollback, deletes on creation failure", Scope: "pkg/hub/handlers_projects_core.go"}},
	{File: "pkg/hub/handlers_projects_core.go", Function: "createProject", Symbol: "DeleteRoleBindingsForScope", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project create rollback, cleans up bindings on failure", Scope: "pkg/hub/handlers_projects_core.go"}},
	{File: "pkg/hub/handlers_projects_core.go", Function: "createProject", Symbol: "DeleteRoleBindingsForScope", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project create rollback, cleans up bindings on failure", Scope: "pkg/hub/handlers_projects_core.go"}},
	{File: "pkg/hub/handlers_projects_core.go", Function: "createProjectGroup", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project create sub-step: creates project groups", Scope: "pkg/hub/handlers_projects_core.go"}},
	{File: "pkg/hub/handlers_projects_core.go", Function: "createProjectMembersGroup", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project create sub-step: creates members group", Scope: "pkg/hub/handlers_projects_core.go"}},
	{File: "pkg/hub/project_members_group_sync.go", Function: "syncProjectMembersGroupPrincipalTx", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Project members group sync (ptone/scion#2723): mirrors active membership-conferring project role bindings into collaboration group with role=member inside governed ProjectMembershipService transactions; carries no authorization meaning", Scope: "pkg/hub/project_members_group_sync.go"}},
	{File: "pkg/hub/project_members_group_sync.go", Function: "syncProjectMembersGroupPrincipalTx", Symbol: "UpdateGroupMemberRole", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Project members group sync (ptone/scion#2723): normalizes legacy non-member roles (e.g. role=owner) down to role=member inside governed ProjectMembershipService transactions; carries no authorization meaning", Scope: "pkg/hub/project_members_group_sync.go"}},
	{File: "pkg/hub/project_members_group_sync.go", Function: "syncProjectMembersGroupPrincipalTx", Symbol: "RemoveGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Project members group sync (ptone/scion#2723): removes principals without active membership-conferring project role bindings from collaboration group inside governed ProjectMembershipService transactions", Scope: "pkg/hub/project_members_group_sync.go"}},
	{File: "pkg/hub/project_members_group_sync.go", Function: "reconcileProjectMembersGroup", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Project members group reconciliation (ptone/scion#2723): populates collaboration group with role=member from active membership-conferring project role bindings on group creation and startup; carries no authorization meaning", Scope: "pkg/hub/project_members_group_sync.go"}},
	{File: "pkg/hub/project_members_group_sync.go", Function: "reconcileProjectMembersGroup", Symbol: "UpdateGroupMemberRole", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Project members group reconciliation (ptone/scion#2723): normalizes legacy non-member roles (e.g. role=owner) down to role=member on startup; carries no authorization meaning", Scope: "pkg/hub/project_members_group_sync.go"}},
	{File: "pkg/hub/project_members_group_sync.go", Function: "reconcileProjectMembersGroup", Symbol: "RemoveGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Project members group reconciliation (ptone/scion#2723): removes stale members without active membership-conferring project role bindings on startup", Scope: "pkg/hub/project_members_group_sync.go"}},
	{File: "pkg/hub/handlers_projects_core.go", Function: "createProjectOwnerRoleBindingTx", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project create sub-step: creates owner role binding", Scope: "pkg/hub/handlers_projects_core.go"}},
	// RS3: deleteProject handler now delegates to ProjectDeletionService.
	// Cascade mutations are in the service's cascadeSecurityState method.
	{File: "pkg/hub/project_deletion_service.go", Function: "cascadeSecurityState", Symbol: "DeleteRoleBindingsForScope", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/project_deletion_service.go", Function: "cascadeSecurityState", Symbol: "DeleteGroup", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/project_deletion_service.go", Function: "cascadeSecurityState", Symbol: "DeleteSecretsByScope", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/project_deletion_service.go", Function: "deleteProjectAgentSecretsTx", Symbol: "DeleteSecretsByScope", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/project_deletion_service.go", Function: "cascadeSecurityState", Symbol: "DeletePendingSecretsByProject", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/project_deletion_service.go", Function: "cascadeSecurityState", Symbol: "DeleteGCPServiceAccount", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/project_deletion_service.go", Function: "cascadeSecurityState", Symbol: "DeleteProjectVisitorRulesByProject", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/project_deletion_service.go", Function: "Delete", Symbol: "DeleteProject", OperationID: "project.lifecycle.delete"},
	{File: "pkg/hub/handlers_webhook_endpoints.go", Function: "createWebhookEndpoint", Symbol: "CreateSecret", OperationID: "webhookendpoint.create"},
	{File: "pkg/hub/handlers_webhook_endpoints.go", Function: "rotateWebhookEndpointSecret", Symbol: "CreateSecret", OperationID: "webhookendpoint.rotatesecret"},
	{File: "pkg/hub/handlers_projects_core.go", Function: "migrateProjectSlug", Symbol: "UpdateGroup", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project slug migration, updates group names", Scope: "pkg/hub/handlers_projects_core.go"}},
	{File: "pkg/hub/handlers_projects_core.go", Function: "migrateProjectSlug", Symbol: "UpdateGroup", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project slug migration, updates group names", Scope: "pkg/hub/handlers_projects_core.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/project_clone.go
	// -----------------------------------------------------------------------
	{File: "pkg/hub/project_clone.go", Function: "handleProjectClone", Symbol: "DeleteProject", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project clone rollback, deletes on failure", Scope: "pkg/hub/project_clone.go"}},
	{File: "pkg/hub/project_clone.go", Function: "handleProjectClone", Symbol: "DeleteRoleBindingsForScope", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project clone rollback, cleans up bindings on failure", Scope: "pkg/hub/project_clone.go"}},
	{File: "pkg/hub/project_clone.go", Function: "cloneProjectGCPServiceAccounts", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project clone sub-step: clones GCP service account associations to target project", Scope: "pkg/hub/project_clone.go"}},
	{File: "pkg/hub/project_clone.go", Function: "cloneProjectGCPServiceAccounts", Symbol: "DeleteGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project clone rollback, deletes cloned GCP service accounts on failure", Scope: "pkg/hub/project_clone.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/project_import_executor.go
	// -----------------------------------------------------------------------
	{File: "pkg/hub/project_import_executor.go", Function: "executeProjectImport", Symbol: "DeleteGroup", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project import rollback, cleans up project groups on failure", Scope: "pkg/hub/project_import_executor.go"}},
	{File: "pkg/hub/project_import_executor.go", Function: "executeProjectImport", Symbol: "DeleteProject", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project import rollback, deletes on failure", Scope: "pkg/hub/project_import_executor.go"}},
	{File: "pkg/hub/project_import_executor.go", Function: "executeProjectImport", Symbol: "DeleteRoleBindingsForScope", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Project import rollback, cleans up bindings on failure", Scope: "pkg/hub/project_import_executor.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_auth.go — auth flow user provisioning
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_auth.go", Function: "provisionUser", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "User provisioning during auth login flow, pre-authorization", Scope: "pkg/hub/handlers_auth.go"}},
	{File: "pkg/hub/sign_in_policy.go", Function: "applyLiveSignInPolicy", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "User record update during sign-in (transactional re-read under LockUserRow); shared by every sign-in path (web login, GE exchange, external bearer) via provisionUser and the Google identity resolver", Scope: "pkg/hub/sign_in_policy.go"}},
	{File: "pkg/hub/sign_in_policy.go", Function: "applyLiveSignInPolicy", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "User record update during sign-in (non-tx fallback when caller has no WithTx); shared by every sign-in path via applyLiveSignInPolicy", Scope: "pkg/hub/sign_in_policy.go"}},
	{File: "pkg/hub/handlers_auth.go", Function: "ensureSuperAdminRoleBinding", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Idempotent super-admin binding during authorized user provisioning", Scope: "pkg/hub/handlers_auth.go"}},
	{File: "pkg/hub/handlers_auth.go", Function: "handleAuthRefresh", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "User last-login update during token refresh", Scope: "pkg/hub/handlers_auth.go"}},
	{File: "pkg/hub/handlers_auth.go", Function: "signInPolicyDeps", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Method value wiring s.store.UpdateUser into signInPolicyDeps for applyLiveSignInPolicy during sign-in", Scope: "pkg/hub/handlers_auth.go"}},
	{File: "pkg/hub/handlers_auth.go", Function: "deleteSuperAdminRoleBinding", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "Super-admin self-demotion, hub-admin operation", Scope: "pkg/hub/handlers_auth.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/google_identity_resolver.go — shared Google identity resolution,
	// used by both the GE credential exchange (ge_exchange.go) and the
	// external-bearer auth path (auth_external_bearer.go). Extracted from
	// ge_exchange.go's former resolveLocalUser/provisionNewUser.
	// -----------------------------------------------------------------------
	{File: "pkg/hub/google_identity_resolver.go", Function: "cleanupProvisionedUser", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Google identity resolution: orphan user cleanup after concurrent binding race, for a resolver without the guarded cleanup; kept when the row gained an external identity binding", Scope: "pkg/hub/google_identity_resolver.go"}},
	{File: "pkg/hub/google_identity_resolver.go", Function: "liveSignInPolicyDeps", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Method value wiring r.users.UpdateUser into signInPolicyDeps for applyLiveSignInPolicy during sign-in", Scope: "pkg/hub/google_identity_resolver.go"}},
	{File: "pkg/hub/user_delete_data.go", Function: "cleanupOrphanedProvisionedUser", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Google identity resolution: guarded orphan user cleanup after concurrent binding race; in one transaction under the user row lock, deletes only a row with no external identity binding, role binding, agent or delegation, after the delegator-edge sweep", Scope: "pkg/hub/user_delete_data.go"}},
	{File: "pkg/hub/google_identity_resolver.go", Function: "provisionNewUser", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Google identity resolution: new user provisioning (GE exchange and external-bearer)", Scope: "pkg/hub/google_identity_resolver.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/web.go — OAuth/session middleware
	// -----------------------------------------------------------------------
	{File: "pkg/hub/web.go", Function: "handleOAuthCallback", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "OAuth callback user provisioning", Scope: "pkg/hub/web.go"}},
	{File: "pkg/hub/web.go", Function: "handleOAuthCallback", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "OAuth callback user record update", Scope: "pkg/hub/web.go"}},
	{File: "pkg/hub/web.go", Function: "proxyAuthMiddleware", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Proxy auth user provisioning", Scope: "pkg/hub/web.go"}},
	{File: "pkg/hub/web.go", Function: "proxyAuthMiddleware", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionAuthenticationOnly, Reason: "Proxy auth user record update", Scope: "pkg/hub/web.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_test_login.go — dev/test login
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_test_login.go", Function: "handleTestLogin", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Development-only test login endpoint", Scope: "pkg/hub/handlers_test_login.go"}},
	{File: "pkg/hub/handlers_test_login.go", Function: "handleTestLogin", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Development-only test login endpoint", Scope: "pkg/hub/handlers_test_login.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/admin_allow_list.go — hub admin: allow-list management
	// -----------------------------------------------------------------------
	{File: "pkg/hub/admin_allow_list.go", Function: "handleAdminAllowListAdd", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "Admin allow-list add, hub-admin operation", Scope: "pkg/hub/admin_allow_list.go"}},
	{File: "pkg/hub/admin_allow_list.go", Function: "handleAdminAllowListByEmail", Symbol: "DeleteGroupMembershipsForUser", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "Admin allow-list remove, hub-admin operation; removes the invited user's group memberships in the same WithTx, before DeleteUser (ON DELETE SET NULL would otherwise orphan them; ptone/scion#2769)", Scope: "pkg/hub/admin_allow_list.go"}},
	{File: "pkg/hub/admin_allow_list.go", Function: "handleAdminAllowListByEmail", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "Admin allow-list remove, hub-admin operation; runs inside WithTx with the same last-project-owner guard and role-binding cascade as user.admin.delete (guardAndCascadeUserRoleBindingsTx), blocker check (checkUserDeleteBlockersTx) and delegator-edge sweep (deactivateUserDelegatorEdgesTx)", Scope: "pkg/hub/admin_allow_list.go"}},
	{File: "pkg/hub/admin_allow_list.go", Function: "handleAdminAllowListImport", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "Admin allow-list import, hub-admin operation", Scope: "pkg/hub/admin_allow_list.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/admin_invites.go — hub admin: invite management
	// -----------------------------------------------------------------------
	{File: "pkg/hub/admin_invites.go", Function: "handleAdminInviteDelete", Symbol: "DeleteInviteCode", OperationID: "user.admin.invite"},
	{File: "pkg/hub/admin_invites.go", Function: "handleAdminInviteRevoke", Symbol: "RevokeInviteCode", OperationID: "user.admin.invite"},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_scim_admin.go — super-admin SCIM 2.0 bearer tokens
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_scim_admin.go", Function: "handleCreateSCIMToken", Symbol: "CreateSCIMToken", OperationID: "hub.scim.tokens.create"},
	{File: "pkg/hub/handlers_scim_admin.go", Function: "handleRevokeSCIMToken", Symbol: "RevokeSCIMToken", OperationID: "hub.scim.tokens.revoke"},
	{File: "pkg/hub/handlers_scim_admin.go", Function: "handleDeleteSCIMToken", Symbol: "DeleteSCIMToken", OperationID: "hub.scim.tokens.delete"},

	// -----------------------------------------------------------------------
	// pkg/hub/scimserver — SCIM 2.0 provisioning endpoints (/scim/v2/*)
	// -----------------------------------------------------------------------
	{File: "pkg/hub/scimserver/users.go", Function: "HandleCreateUser", Symbol: "CreateUser", OperationID: "hub.scim.users.create"},
	{File: "pkg/hub/scimserver/users.go", Function: "applyUserUpdate", Symbol: "UpdateUser", OperationID: "hub.scim.users.update"},
	{File: "pkg/hub/scimserver/users.go", Function: "suspendAndRevokeNonPrivilegedUser", Symbol: "UpdateUser", OperationID: "hub.scim.users.delete"},
	{File: "pkg/hub/scimserver/groups.go", Function: "HandleCreateGroup", Symbol: "CreateGroup", OperationID: "hub.scim.groups.create"},
	{File: "pkg/hub/scimserver/groups.go", Function: "HandleCreateGroup", Symbol: "AddGroupMember", OperationID: "hub.scim.groups.create"},
	{File: "pkg/hub/scimserver/groups.go", Function: "applyGroupUpdate", Symbol: "UpdateGroup", OperationID: "hub.scim.groups.update"},
	{File: "pkg/hub/scimserver/groups.go", Function: "applyGroupUpdate", Symbol: "AddGroupMember", OperationID: "hub.scim.groups.update"},
	{File: "pkg/hub/scimserver/groups.go", Function: "applyGroupUpdate", Symbol: "RemoveGroupMember", OperationID: "hub.scim.groups.update"},
	{File: "pkg/hub/scimserver/groups.go", Function: "HandleDeleteGroup", Symbol: "DeleteGroup", OperationID: "hub.scim.groups.delete"},

	// -----------------------------------------------------------------------
	// pkg/hub/admin_user_invite.go — hub admin: user invite
	// -----------------------------------------------------------------------
	{File: "pkg/hub/admin_user_invite.go", Function: "createPendingUserTx", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Shared pending-user creation core: called by handleAdminUserInvite (user.admin.invite, route guard user.invite, inside WithTx with the user_invite mutation audit), handleProvisionUser (user.admin.provision, a session or a user access token with user:invite on the hub boundary, plus live user.invite on the hub user collection, inside WithTx with the user_provision mutation audit) and, through inviteBatchUserStep, handleAdminUserInviteBulk (user.admin.invite, route guard user.invite, one WithTx per address with the user_invite mutation audit); creates only status=invited records and never modifies an existing record", Scope: "pkg/hub/admin_user_invite.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_chat_secrets.go — chat integration secrets
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_chat_secrets.go", Function: "HasChatIntegrationSecret", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Chat integration secret check, route-guarded by hub admin", Scope: "pkg/hub/handlers_chat_secrets.go"}},
	{File: "pkg/hub/handlers_chat_secrets.go", Function: "LoadChatIntegrationSecret", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionRouteGuarded, Reason: "Chat integration secret load, route-guarded by hub admin", Scope: "pkg/hub/handlers_chat_secrets.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_github_app.go — GitHub App admin
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_github_app.go", Function: "loadGitHubAppSecret", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "GitHub App secret read, hub-admin operation", Scope: "pkg/hub/handlers_github_app.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/handlers_jira.go — Jira Cloud admin
	// -----------------------------------------------------------------------
	{File: "pkg/hub/handlers_jira.go", Function: "loadJiraHubSecret", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionHubAdmin, Reason: "Jira webhook secret read during hub-admin secret rotation", Scope: "pkg/hub/handlers_jira.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/hub_secrets.go — shared Hub-scoped secret persistence
	// -----------------------------------------------------------------------
	{File: "pkg/hub/hub_secrets.go", Function: "setHubSecret", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Shared Hub-scoped secret persistence, called only from route-guarded chat integration and GitHub App admin paths", Scope: "pkg/hub/hub_secrets.go"}},
	{File: "pkg/hub/handlers_chat_secrets.go", Function: "deleteChatIntegrationSecrets", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-scoped chat integration secret cleanup (fallback when no secretBackend is wired), called only from session-guarded hub.integrations.delete admin path", Scope: "pkg/hub/handlers_chat_secrets.go"}},
	{File: "pkg/hub/jira_secrets.go", Function: "deleteJiraHubSecret", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-scoped Jira ASA internal secret cleanup (fallback when no secretBackend is wired), called only from route-guarded hub.jira.update admin paths", Scope: "pkg/hub/jira_secrets.go"}},
	{File: "pkg/hub/deps_voice.go", Function: "deleteHubVoiceInternalSecret", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-scoped Voice Mode provider internal secret revocation (fallback when no secretBackend is wired), called only from route-guarded hub.config.update admin paths", Scope: "pkg/hub/deps_voice.go"}},
	{File: "pkg/hub/deps_multiidentity.go", Function: "CleanupMergedSourcePostCommit", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Post-commit cleanup of dropped keep_target source user secrets after duplicate-user merge commits (fallback when no secretBackend is wired), called only from session-guarded user merge commit paths", Scope: "pkg/hub/deps_multiidentity.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/internal/notifsecrets/store.go — Hub-scoped notification channel secrets
	// -----------------------------------------------------------------------
	{File: "pkg/hub/internal/notifsecrets/store.go", Function: "SetParam", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-scoped internal notification channel secret persistence (fallback when no secretBackend is wired), called only from route-guarded admin server-config PUT paths", Scope: "pkg/hub/internal/notifsecrets/store.go"}},
	{File: "pkg/hub/internal/notifsecrets/store.go", Function: "LoadParam", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-scoped internal notification channel secret read (fallback when no secretBackend is wired) for ChannelRegistry resolution; never returned to users or agents", Scope: "pkg/hub/internal/notifsecrets/store.go"}},
	{File: "pkg/hub/internal/notifsecrets/store.go", Function: "DeleteParam", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-scoped internal notification channel secret orphan/rollback cleanup (fallback when no secretBackend is wired), called only from route-guarded admin server-config PUT paths", Scope: "pkg/hub/internal/notifsecrets/store.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/invite_service.go — invite code creation
	// -----------------------------------------------------------------------
	{File: "pkg/hub/invite_service.go", Function: "CreateInvite", Symbol: "CreateInviteCode", OperationID: "user.admin.invite"},

	// -----------------------------------------------------------------------
	// pkg/hub/seed.go — server startup seed/reconciliation
	// -----------------------------------------------------------------------
	{File: "pkg/hub/seed.go", Function: "reconcileSuperAdminBindings", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: reconcile super-admin role bindings", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "reconcileSuperAdminBindings", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: reconcile super-admin role bindings", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "reconcileSuperAdminBindings", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: promote/demote super-admin users", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "reconcileSuperAdminBindings", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: promote/demote super-admin users", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "migrateSystemDefaultRoleBindings", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup migration (ptone/scion#10376): remove legacy per-user SystemDefaultRoleCreatedBy bindings after re-adding member users to hub-members", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/default_user_role.go", Function: "reconcileHubMembersGroupBindingTx", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-members group binding reconciliation (startup seeding and PUT /admin/server-config default_user_role update); caller authorizes (server startup or admin settings PUT with eligibility + CanDelegate)", Scope: "pkg/hub/default_user_role.go"}},
	{File: "pkg/hub/default_user_role.go", Function: "reconcileHubMembersGroupBindingTx", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub-members group binding reconciliation (startup seeding and PUT /admin/server-config default_user_role update): remove divergent or extra system-scope bindings so exactly one binding remains; caller authorizes", Scope: "pkg/hub/default_user_role.go"}},
	{File: "pkg/hub/seed.go", Function: "clearProjectMembersGroupOwners", Symbol: "UpdateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: clear legacy Group.OwnerID on project members groups (ptone/scion#2599); only ever removes an owner, never grants", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "backfillProjectOwnerRoleBindings", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: backfill project owner role bindings", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "backfillSuperAdminBinding", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: backfill super-admin role binding for admin users (hub-members/hub-viewer grants go through syncHubRoleGrants)", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "CleanupRedundantHubMemberBindings", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: transactional removal of redundant unconditional system-created direct hub-member bindings; verified active canonical group binding before any delete; fail-closed on missing group binding or delete error", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "ensureDevUserRoleBinding", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: ensure dev user role binding", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "deleteHubViewerBindingsTx", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub role grant reconciliation (syncHubRoleGrants): hub-viewer binding removal for non-viewer roles; caller authorizes (user.promote on PATCH inside single atomic WithTx, authentication on login, server startup on backfill)", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "ensureHubMembershipTx", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Canonical hub-members group membership grant (single implementation); used by syncHubRoleGrants (PATCH role inside WithTx, login paths, startup backfill); caller authorizes", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "ensureHubViewerBindingTx", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub role grant reconciliation (syncHubRoleGrants): hub-viewer binding creation for viewers; caller authorizes (user.promote on PATCH inside single atomic WithTx, authentication on login, server startup on backfill)", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "ensureHubViewerBindingTx", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub role grant reconciliation (syncHubRoleGrants): replacement of time-limited (expired, scheduled or expiring) hub-viewer binding with an unconditional one for viewers; caller authorizes (user.promote on PATCH inside single atomic WithTx, authentication on login, server startup on backfill)", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "removeHubMembershipTx", Symbol: "RemoveGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Canonical hub-members group removal when a user's role is viewer; used by syncHubRoleGrants (PATCH role inside WithTx, login paths, startup backfill); counterpart to ensureHubMembershipTx; caller authorizes", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "reconcileBuiltInRole", Symbol: "CreateRoleDefinition", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: create built-in role definition", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "reconcileBuiltInRole", Symbol: "UpdateSystemRoleDefinitionPermissions", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: reconcile built-in role permissions", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "renameCustomRolesHoldingBuiltInNames", Symbol: "UpdateRoleDefinition", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: rename a custom role that holds a newer built-in role's name (SystemRowOnly, ptone/scion#5519); only the name changes, never its permissions or bindings; audited in the same transaction; a failure fails the start", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "removeProjectMembersGroupParentEdges", Symbol: "RemoveChildGroupEdge", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: remove child-group edges that name a system-managed project members group (not a valid child group); only ever removes, never grants; audited", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "removeProjectMembersGroupRoleBindings", Symbol: "DeleteRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: remove role bindings whose principal is a system-managed project members group (not a valid role-binding principal); only ever removes, never grants; audited", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "seedDefaultGroupsAndBindingsWithDefaultRole", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: seed default groups", Scope: "pkg/hub/seed.go"}},
	{File: "pkg/hub/seed.go", Function: "seedDevUser", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: seed dev user", Scope: "pkg/hub/seed.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/server.go — server infrastructure
	// -----------------------------------------------------------------------
	{File: "pkg/hub/server.go", Function: "sweepOrphanedGroupMemberships", Symbol: "DeleteOrphanedGroupMemberships", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Server startup: delete group memberships whose user and agent are both NULL (principal deleted, ON DELETE SET NULL); such rows are always orphans and carry no principal; idempotent, every startup (ptone/scion#2769)", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/agent_token_mint.go", Function: "recordAgentCredential", Symbol: "CreateAgentCredential", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Agent credential record at agent token issue, server infrastructure", Scope: "pkg/hub/agent_token_mint.go"}},
	{File: "pkg/hub/encryption_scan.go", Function: "classifyPayload", Symbol: "DecryptAuthenticated", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Authenticating payload scan (ptone/scion#1530 §5, §6): decrypts and authenticates a stored payload in process memory to classify its format and KID; reports identities and counts only", Scope: "pkg/hub/encryption_scan.go"}},
	{File: "pkg/hub/encryption_scan.go", Function: "scanPayloadPages", Symbol: "ScanSecretPayloads", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Authenticating payload scan (ptone/scion#1530 §5, §6) shared by the startup encryption audit, key status and the read-only keys verify command: authenticates every stored payload in process memory; reports identities and counts only", Scope: "pkg/hub/encryption_scan.go"}},
	{File: "pkg/hub/encryption_scan.go", Function: "scanPayloadPages", Symbol: "ScanPendingSecretPayloads", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Authenticating payload scan (ptone/scion#1530 §5, §6) over the held values of pending secrets, part of the same scan as the stored payloads: authenticates every held local value in process memory; reports identities and counts only", Scope: "pkg/hub/encryption_scan.go"}},
	{File: "pkg/hub/conduit_grants.go", Function: "Load", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Conduit grant signing key ring load from hub secret store, server infrastructure", Scope: "pkg/hub/conduit_grants.go"}},
	{File: "pkg/hub/hub_secrets.go", Function: "openHubSecret", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hub internal secret decryption helper with encryption-policy admission check; callers authorize", Scope: "pkg/hub/hub_secrets.go"}},
	{File: "pkg/hub/internal/keymaterial/keymaterial.go", Function: "GuardOverwrite", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Key-material overwrite guard verifying an existing encrypted record is readable before sync/startup overwrite; never returns plaintext", Scope: "pkg/hub/internal/keymaterial/keymaterial.go"}},
	{File: "pkg/hub/internal/keymaterial/keymaterial.go", Function: "BackupIsCurrent", Symbol: "DecryptWriter", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Key-material backup freshness check verifying an existing backup record is sealed by the active writer key and matches the current key; never returns plaintext", Scope: "pkg/hub/internal/keymaterial/keymaterial.go"}},
	{File: "pkg/hub/webhook_endpoint_secrets.go", Function: "unsealWebhookEndpointSecret", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Webhook endpoint signing secret decryption for HMAC verification, server infrastructure", Scope: "pkg/hub/webhook_endpoint_secrets.go"}},
	{File: "pkg/hub/server.go", Function: "backupSigningKeyToStore", Symbol: "UpdateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC signing key backup, server infrastructure", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/server.go", Function: "backupSigningKeyToStore", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC signing key backup, server infrastructure", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/server.go", Function: "ensureSigningKeyWithSource", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC signing key rotation, server infrastructure", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/server.go", Function: "ensureSigningKeyWithSource", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC signing key load, server infrastructure", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/server.go", Function: "ensureSigningKeyWithSource", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC signing key load, server infrastructure", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/server.go", Function: "ensureSigningKeyWithSource", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC signing key decryption on store load, server infrastructure", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/server.go", Function: "ensureSigningKeyWithSource", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC signing key decryption on legacy-scope migration load, server infrastructure", Scope: "pkg/hub/server.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/oidckeys/oidckeys.go — OIDC key infrastructure
	// -----------------------------------------------------------------------
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "backupKeyToStore", Symbol: "UpdateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset backup, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "backupKeyToStore", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset backup, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "casCreateKeyInStore", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset CAS create, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "casCreateKeyInStore", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset CAS read, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "casCreateKeyInStore", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset CAS read decryption, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "loadKeysetFromDB", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset load, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "loadKeysetFromDB", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset load decryption, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "loadKeysetFromDB", Symbol: "DecryptWriter", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset load check verifying whether stored keyset is sealed by the active writer key, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "loadOrCreateKey", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset load-or-create, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "loadOrCreateKey", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset load-or-create decryption, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},
	{File: "pkg/hub/oidckeys/oidckeys.go", Function: "saveKeysetToDB", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "OIDC keyset save, cryptographic infrastructure", Scope: "pkg/hub/oidckeys/oidckeys.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/conduit_grants.go — Conduit grant signing key ring
	// -----------------------------------------------------------------------
	{File: "pkg/hub/conduit_grants.go", Function: "Create", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Conduit grant key ring bootstrap, cryptographic infrastructure", Scope: "pkg/hub/conduit_grants.go"}},
	{File: "pkg/hub/conduit_grants.go", Function: "CompareAndSwap", Symbol: "UpdateSecretValueIfVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Conduit grant key ring rotation (compare-and-swap), cryptographic infrastructure", Scope: "pkg/hub/conduit_grants.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/lifecycle_hook_executor.go — lifecycle hook execution
	// -----------------------------------------------------------------------
	{File: "pkg/hub/lifecycle_hook_executor.go", Function: "resolveIdentityAndToken", Symbol: "GenerateAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Lifecycle hook: generates GCP token for hook execution after the fire-time writer authority check (Server.AuthorizeHookFire)", Scope: "pkg/hub/lifecycle_hook_executor.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/system_identity.go
	// -----------------------------------------------------------------------
	{File: "pkg/hub/system_identity.go", Function: "updateDevUserRecord", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Dev mode user record update, system identity management", Scope: "pkg/hub/system_identity.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/internal/gcpclient/gcp_token_cache.go / gcp_token_iam.go — GCP token infrastructure
	// -----------------------------------------------------------------------
	{File: "pkg/hub/internal/gcpclient/gcp_token_cache.go", Function: "GenerateAccessToken", Symbol: "GenerateAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "GCP token cache, delegates to IAM GenerateAccessToken", Scope: "pkg/hub/internal/gcpclient/gcp_token_cache.go"}},
	{File: "pkg/hub/internal/gcpclient/gcp_token_iam.go", Function: "GenerateAccessToken", Symbol: "GenerateAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "GCP IAM token generation, infrastructure implementation", Scope: "pkg/hub/internal/gcpclient/gcp_token_iam.go"}},
	{File: "pkg/hub/internal/gcpclient/gcp_token_iam.go", Function: "VerifyImpersonation", Symbol: "GenerateAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "GCP impersonation verification, infrastructure implementation", Scope: "pkg/hub/internal/gcpclient/gcp_token_iam.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/gcp/gcs_link_source.go — gs:// link per-request storage client
	// -----------------------------------------------------------------------
	{File: "pkg/hub/gcp/gcs_link_source.go", Function: "GcsObjectSourceFor", Symbol: "GenerateAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "gs:// link per-request token mint, reached only after the gcs endpoint's own authorization steps have passed", Scope: "pkg/hub/gcp/gcs_link_source.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/brokerauth.go — broker authentication infrastructure
	// -----------------------------------------------------------------------
	{File: "pkg/hub/brokerauth.go", Function: "CompleteBrokerJoin", Symbol: "CreateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker join completion, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "CompleteBrokerJoin", Symbol: "DeleteBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker join completion, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "CompleteBrokerJoin", Symbol: "ConsumeJoinToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker join completion: single-use join token consumed in the join transaction, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "RevokeExposedJoinToken", Symbol: "ConsumeJoinToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Plaintext join refusal: consumes the presented join token only when it is the broker's pending token (same hash, broker, unexpired), broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/broker_orphan_credentials.go", Function: "sweepOrphanBrokerCredentials", Symbol: "DeleteOrphanBrokerCredentials", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Startup removal of broker secrets and join tokens that have no broker row, no caller", Scope: "pkg/hub/broker_orphan_credentials.go"}},
	{File: "pkg/hub/server.go", Function: "brokerJoinTokenCleanupHandler", Symbol: "CleanExpiredJoinTokens", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Scheduled removal of expired broker join tokens, no caller", Scope: "pkg/hub/server.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "classifyUnconsumedJoinToken", Symbol: "DeleteExpiredJoinToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker join completion, expired join token cleanup, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "issueJoinToken", Symbol: "UpsertJoinToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker registration, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "GenerateAndStoreSecret", Symbol: "CreateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker secret generation, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "MintSecretIfAbsent", Symbol: "CreateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "First broker secret on the deprecated embedded registration path, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "RotateBrokerSecret", Symbol: "UpdateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker secret rotation, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "ReplaceBrokerSecret", Symbol: "DeleteBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Co-located flat activation secret replacement, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "ReplaceBrokerSecret", Symbol: "CreateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Co-located flat activation secret replacement, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},
	{File: "pkg/hub/brokerauth.go", Function: "EnsureEmbeddedBrokerSecret", Symbol: "CreateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Hosted co-located embedded flat broker secret initialization/reuse across HA replicas, broker-HMAC auth infrastructure", Scope: "pkg/hub/brokerauth.go"}},

	// -----------------------------------------------------------------------
	// pkg/hub/brokerclient.go / controlchannel_client.go / httpdispatcher.go
	// — agent delete dispatch infrastructure
	// -----------------------------------------------------------------------
	{File: "pkg/hub/brokerclient.go", Function: "DeleteAgent", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Broker client agent delete dispatch, infrastructure adapter", Scope: "pkg/hub/brokerclient.go"}},
	{File: "pkg/hub/controlchannel_client.go", Function: "DeleteAgent", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Control channel agent delete dispatch, infrastructure adapter", Scope: "pkg/hub/controlchannel_client.go"}},
	{File: "pkg/hub/controlchannel_client.go", Function: "DeleteAgent", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Control channel agent delete dispatch, infrastructure adapter", Scope: "pkg/hub/controlchannel_client.go"}},
	{File: "pkg/hub/httpdispatcher.go", Function: "DeleteAgent", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "HTTP dispatcher agent delete, infrastructure adapter", Scope: "pkg/hub/httpdispatcher.go"}},
	{File: "pkg/hub/httpdispatcher.go", Function: "DispatchAgentDelete", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "HTTP dispatcher agent delete dispatch, infrastructure adapter", Scope: "pkg/hub/httpdispatcher.go"}},
	{File: "pkg/hub/httpdispatcher.go", Function: "deletePreviousRuns", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "HTTP dispatcher run-scoped delete of an agent's previous runs, part of DispatchAgentDelete, infrastructure adapter", Scope: "pkg/hub/httpdispatcher.go"}},
	{File: "pkg/hub/move_dispatch.go", Function: "DispatchAgentDeleteLocalOnly", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "move dispatcher source-broker local-only agent delete during reincarnate --broker, infrastructure adapter", Scope: "pkg/hub/move_dispatch.go"}},
	{File: "pkg/hub/move_dispatch.go", Function: "DispatchAgentDeleteRecreated", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "move dispatcher target-broker rollback delete of a failed forced move during reincarnate --broker, infrastructure adapter", Scope: "pkg/hub/move_dispatch.go"}},

	// -----------------------------------------------------------------------
	// pkg/store/entadapter/ — store layer implementation
	// -----------------------------------------------------------------------
	{File: "pkg/store/entadapter/composite_testadmin.go", Function: "CreateTestAdminUser", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: CreateTestAdminUser writes the admin-kind test identity's one system binding (expiring with the identity, CreatedBy test-identity-issuance) in the same transaction as the user row; reached only from testidentity.admin.create (ptone/scion#4240)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteAgent", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: composite DeleteAgent implementation", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteAgent", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: composite DeleteAgent re-enters itself on the transactional store so the cascade and the row delete commit together (ptone/scion#2769)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteAgent", Symbol: "DeleteGroupMembershipsForAgents", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: DeleteAgent removes the agent's group memberships before the agent row (ON DELETE SET NULL would orphan them; ptone/scion#2769)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteProject", Symbol: "DeleteGroupMembershipsForAgents", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: DeleteProject removes its agents' group memberships before the bulk agent delete (ptone/scion#2769)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "purgeDeletedAgents", Symbol: "DeleteGroupMembershipsForAgents", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: purgeDeletedAgents (behind PurgeDeletedAgents and PurgeDeletedAgentsByID) removes each batch's still-eligible agents' group memberships before the delete, in the purge transaction (ptone/scion#2769)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "purgeDeletedAgents", Symbol: "DeleteSecretsByScope", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: purgeDeletedAgents removes agent-scoped secret rows for each purged agent in the purge transaction (ptone/scion#8743)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/agent_deletion_finalize.go", Function: "finalizeAgentDeletionOnce", Symbol: "DeleteGroupMembershipsForAgents", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: finalize-hard removes the agent's group memberships before tx.Agent.Delete(), in the same transaction; the caller (FinalizeAgentDeletion via the delete engine) authorizes (ptone/scion#2769)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteProject", Symbol: "DeleteProject", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: composite DeleteProject implementation", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteProject", Symbol: "DeleteProject", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: composite DeleteProject re-enters itself on the transactional store so the cascade and the row deletes commit together (ptone/scion#2769)", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteUser", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: composite DeleteUser implementation; inside the transaction it delegates to UserStore.DeleteUser, which clears the user id on the user's decision answers and deletes the row", Scope: "pkg/store/entadapter"}},
	{File: "pkg/store/entadapter/composite.go", Function: "DeleteUser", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store adapter: composite DeleteUser re-enters itself on the transactional store so the answer-user clear and the user delete commit together", Scope: "pkg/store/entadapter"}},

	// -----------------------------------------------------------------------
	// pkg/store/storetest/ — store interface conformance test fixtures
	// -----------------------------------------------------------------------
	{File: "pkg/store/storetest/domains.go", Function: "AgentDomain", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: agent domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GCPServiceAccountDomain", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP SA domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GCPServiceAccountDomain", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP SA domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GCPServiceAccountDomain", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP SA domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GCPServiceAccountDomain", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP SA domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GCPServiceAccountDomain", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP SA domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GCPServiceAccountDomain", Symbol: "DeleteGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP SA domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GCPServiceAccountDomain", Symbol: "UpdateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP SA domain update", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GroupDomain", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GroupDomain", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GroupDomain", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GroupDomain", Symbol: "DeleteGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "GroupDomain", Symbol: "UpdateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group domain update", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains.go", Function: "seedGCPScopeMix", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: GCP scope seeding", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_agent_hold.go", Function: "AgentHoldConformance", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: hard delete of an agent in a conformance case", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_delegation_descendants.go", Function: "DelegationDescendantsConformance", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: hard delete of an agent in a conformance case", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_delegation_descendants.go", Function: "DelegationDescendantsConformance", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: hard delete of an agent in a conformance case", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group.go", Function: "GroupChildEdgeRemovalConformance", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: child-group edge removal conformance edge setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group.go", Function: "GroupChildEdgeRemovalConformance", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: child-group edge removal conformance group setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group.go", Function: "GroupChildEdgeRemovalConformance", Symbol: "RemoveChildGroupEdge", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: child-group edge removal conformance under test", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group.go", Function: "GroupDirectParentsConformance", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: direct-parent group conformance edge setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group.go", Function: "GroupDirectParentsConformance", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: direct-parent group conformance group setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_project_broker.go", Function: "BrokerJoinTokenDomain", Symbol: "CreateJoinToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: broker join token domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_project_broker.go", Function: "BrokerJoinTokenDomain", Symbol: "DeleteJoinToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: broker join token domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_project_broker.go", Function: "BrokerSecretDomain", Symbol: "CreateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: broker secret domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_project_broker.go", Function: "BrokerSecretDomain", Symbol: "DeleteBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: broker secret domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_project_broker.go", Function: "BrokerSecretDomain", Symbol: "UpdateBrokerSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: broker secret domain update", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_project_broker.go", Function: "ProjectDomain", Symbol: "DeleteProject", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: project domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encCreate", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encUpdate", Symbol: "UpdateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encUpsert", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encValueIfVersion", Symbol: "UpdateSecretValueIfVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encDelete", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encScan", Symbol: "ScanSecretPayloads", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encReplace", Symbol: "ReplaceSecretCiphertext", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encSetPolicy", Symbol: "UpdateEncryptionPolicy", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encCreateMigration", Symbol: "CreateEncryptionMigration", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "encUpdateMigration", Symbol: "UpdateEncryptionMigration", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption conformance wrapper (one call site per symbol)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "fenceConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret encryption fence conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefAndClearValueIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS and clear value conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "refOnlyConformance", Symbol: "UpdateSecretRefAndClearValueIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret ref CAS and clear value conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "transitionInTxConformance", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: transactional secret ref CAS conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_encryption.go", Function: "transitionInTxConformance", Symbol: "UpdateSecretRefAndClearValueIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: transactional secret ref CAS and clear value conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_template.go", Function: "SecretDomain", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_template.go", Function: "SecretDomain", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_template.go", Function: "SecretDomain", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_template.go", Function: "SecretDomain", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_secret_template.go", Function: "SecretDomain", Symbol: "UpdateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: secret domain update", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance user setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "CreateGroup", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance group setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance membership setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteGroupMembershipsForUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance user cleanup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteGroupMembershipsForUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance user cleanup (idempotent re-run)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteGroupMembershipsForAgents", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance agent cleanup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteGroupMembershipsForAgents", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance agent cleanup (empty ids)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance orphan creation", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance orphan creation", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteOrphanedGroupMemberships", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance sweep", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_group_membership.go", Function: "GroupMembershipCleanupConformance", Symbol: "DeleteOrphanedGroupMemberships", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: group-membership cleanup conformance sweep (idempotent re-run)", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "InviteCodeDomain", Symbol: "CreateInviteCode", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: invite code domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "InviteCodeDomain", Symbol: "DeleteInviteCode", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: invite code domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserDomain", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserDomain", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserDomain", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserDomain", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserDomain", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user domain setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserDomain", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user domain teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserDomain", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user domain update", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserTerminalWorkspaceConformance", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: terminal-workspace conformance user setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserTerminalWorkspaceConformance", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: terminal-workspace conformance cascade-delete teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserExecContainerConformance", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: exec-container conformance user setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user.go", Function: "UserExecContainerConformance", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: exec-container conformance cascade-delete teardown", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance user setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance user setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance user setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance, the tombstone outlives the user row", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance, UpdateUser refusals for the deleting status", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance, UpdateUser refusals for the deleting status", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance, UpdateUser refusals for the deleting status", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "CreateUserAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance token setup", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "CreateUserAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance token setup for the rollback case", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "MarkUserDeleting", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance deleting status", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "MarkUserDeleting", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance deleting status", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "MarkUserDeleting", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance, a force request's writes roll back together", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "RevokeUserAccessTokensForUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance token revocation", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "RevokeUserAccessTokensForUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance token revocation", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "RevokeUserAccessTokensForUser", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: user deletion conformance, a force request's writes roll back together", Scope: "pkg/store/storetest"}},
	// -----------------------------------------------------------------------
	// Test helpers in pkg/hub/internal/hubtestutil that seed users, role
	// definitions, role bindings and group members for tests. Only test code
	// imports the package.
	// -----------------------------------------------------------------------
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "SystemRoleUserWithPermissions", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "SystemRoleUserWithPermissions", Symbol: "CreateRoleDefinition", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "SystemRoleUserWithPermissions", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "CreateTestUserWithRole", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "CreateTestUserWithRole", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "CreateTestUserWithProjectRole", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "CreateTestUserWithProjectRole", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "AddProjectMemberWithRole", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "AddProjectMemberWithRole", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "GrantProjectAccessOnly", Symbol: "CreateRoleDefinition", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "GrantProjectAccessOnly", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "SetUserStatus", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/authz_sqlite.go", Function: "CreateTestRoleDefinition", Symbol: "CreateRoleDefinition", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/access_sqlite.go", Function: "PvSeedGroupMember", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubtestutil/access_sqlite.go", Function: "PvSeedRoleBinding", Symbol: "CreateRoleBinding", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only helper package: no production code may import pkg/hub/internal/hubtestutil, enforced by TestOnlyTestCodeImportsHubtestutil (no_hub_import_test.go) and by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubtestutil"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "AddGroupMember", Symbol: "AddGroupMember", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "CreateAgentDelegatedCredential", Symbol: "CreateAgentDelegatedCredential", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "CreateAgentDelegationGrant", Symbol: "CreateAgentDelegationGrant", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "CreateFederatedUser", Symbol: "CreateFederatedUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "CreateGCPServiceAccount", Symbol: "CreateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "CreateUser", Symbol: "CreateUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "CreateUserAccessToken", Symbol: "CreateUserAccessToken", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "CreateVisitorRoleBinding", Symbol: "CreateVisitorRoleBinding", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "DeleteAgent", Symbol: "DeleteAgent", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "DeleteGCPServiceAccount", Symbol: "DeleteGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "DeleteSecret", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "DeleteSecretsByScope", Symbol: "DeleteSecretsByScope", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "GetSecretValue", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "UpsertSecret", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "DeleteGroup", Symbol: "DeleteGroup", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "DeleteUser", Symbol: "DeleteUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "FinalizeAgentDeletion", Symbol: "FinalizeAgentDeletion", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "LinkFederatedIdentity", Symbol: "LinkFederatedIdentity", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "LinkPendingFederatedUser", Symbol: "LinkPendingFederatedUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "RevokeAgentCredentialsByAgent", Symbol: "RevokeAgentCredentialsByAgent", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "RevokeAgentDelegationGrant", Symbol: "RevokeAgentDelegationGrant", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "UpdateGCPServiceAccount", Symbol: "UpdateGCPServiceAccount", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "UpdateGroup", Symbol: "UpdateGroup", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/hub/internal/hubstorefakes/hook_store.go", Function: "UpdateUser", Symbol: "UpdateUser", Exemption: &MutationExemption{Kind: ExemptionTestFixture, Reason: "Test-only store wrapper package: no production code may import pkg/hub/internal/hubstorefakes, enforced by the hack/areadag testsupport rule.", Scope: "pkg/hub/internal/hubstorefakes"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "CreateUserAccessToken", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: project-boundary token setup for the project leave revocation conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "RevokeUserAccessTokensForUserProject", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: project leave token revocation conformance", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "RevokeUserAccessTokensForUserProject", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: project leave token revocation conformance, a second call revokes nothing", Scope: "pkg/store/storetest"}},
	{File: "pkg/store/storetest/domains_user_deletion.go", Function: "UserDeletionConformance", Symbol: "RevokeUserAccessTokensForUserProject", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Store test fixture: project leave token revocation conformance, a revocation rolls back with its transaction", Scope: "pkg/store/storetest"}},

	// -----------------------------------------------------------------------
	// pkg/secret/ — secret backend implementations and migration (ptone/scion#7693, ptone/scion#11382)
	// -----------------------------------------------------------------------
	{File: "pkg/secret/gcpbackend.go", Function: "accessLatestVersionByPath", Symbol: "AccessSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend reads the latest secret version from GCP Secret Manager; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "storeRefMetadata", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend stores secret metadata and Secret Manager reference after writing the value; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "setVerifiedIfMatchesLocked", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend conditionally updates secret_ref for internal secrets after verified SM write; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "setVerifiedIfMatchesLocked", Symbol: "UpdateSecretRefAndClearValueIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend conditionally updates secret_ref and clears local value after verified SM write; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "ensureSecretAndAddVersion", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend creates the GCP Secret Manager secret container before adding a version; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "ensureSecretAndAddVersion", Symbol: "AddSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend adds a new secret version in GCP Secret Manager; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "SetIfNotExists", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.SetIfNotExists creates the GCP Secret Manager secret container when absent; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "SetIfNotExists", Symbol: "AddSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.SetIfNotExists writes the initial secret version in GCP Secret Manager; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "SetIfNotExists", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.SetIfNotExists inserts the Hub secret metadata row; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "SetIfVersion", Symbol: "AddSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.SetIfVersion writes a candidate secret version in GCP Secret Manager before the DB CAS check; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "SetIfVersion", Symbol: "DisableSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.SetIfVersion disables an orphaned GCP Secret Manager version on DB CAS conflict; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "SetIfVersion", Symbol: "UpdateSecretRefIfMatches", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.SetIfVersion performs the conditional version CAS update on the Hub secret row; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "DisablePriorVersions", Symbol: "DisableSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.DisablePriorVersions disables superseded GCP Secret Manager versions after a verified write; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "Delete", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.Delete removes the hub-prefixed GCP Secret Manager secret; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "Delete", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.Delete removes the stored SecretRef GCP Secret Manager path when differing from computed name (e.g. post-merge re-parented secret); callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/gcpbackend.go", Function: "Delete", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.Delete removes the Hub database secret metadata row; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "Set", Symbol: "UpsertSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.Set persists the encrypted secret row; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "SetIfNotExists", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.SetIfNotExists inserts a new encrypted secret row when absent; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "SetIfVersion", Symbol: "UpdateSecretValueIfVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.SetIfVersion conditionally updates the encrypted secret value on matching Version; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "Delete", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.Delete removes the secret row; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "Resolve", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.Resolve reads owner-scope stored secret values after caller UserScopeCheck and scope-shadowing checks", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "Resolve", Symbol: "GetSecretValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.Resolve reads progeny-scope stored secret values after caller AuthzCheck and scope-shadowing checks", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "decryptPayload", Symbol: "DecodeStoredValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.decryptPayload decodes a stored secret payload with reference-only handling; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "decryptRawValue", Symbol: "DecodeStoredValue", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.decryptRawValue decodes a raw stored secret payload; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/localbackend.go", Function: "DecodeStoredValue", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: DecodeStoredValue decrypts a stored secret payload via ValueCipher; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/migrate.go", Function: "migrateRowLocked", Symbol: "DecodeStoredValue", OperationID: "hub.maintenance.execute"},
	{File: "pkg/secret/migrate.go", Function: "checkRefRowLocked", Symbol: "DecryptAuthenticated", OperationID: "hub.maintenance.execute"},
	{File: "pkg/secret/pending.go", Function: "ReadPending", Symbol: "Decrypt", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: LocalBackend.ReadPending decrypts a locally held pending secret value; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/pending.go", Function: "HoldPending", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.HoldPending creates a pending secret container in GCP Secret Manager; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/pending.go", Function: "HoldPending", Symbol: "AddSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.HoldPending writes the held pending secret value to GCP Secret Manager; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/pending.go", Function: "HoldPending", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.HoldPending deletes the empty GCP Secret Manager container on version-write rollback", Scope: "pkg/secret"}},
	{File: "pkg/secret/pending.go", Function: "ReadPending", Symbol: "AccessSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.ReadPending reads a held pending secret value from GCP Secret Manager; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/pending.go", Function: "DropPending", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: GCPBackend.DropPending deletes a pending secret container from GCP Secret Manager; callers authorize", Scope: "pkg/secret"}},
	{File: "pkg/secret/smclient.go", Function: "CreateSecret", Symbol: "CreateSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: gcpSMClient.CreateSecret thin SDK adapter forwarding to GCP Secret Manager client", Scope: "pkg/secret"}},
	{File: "pkg/secret/smclient.go", Function: "AddSecretVersion", Symbol: "AddSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: gcpSMClient.AddSecretVersion thin SDK adapter forwarding to GCP Secret Manager client", Scope: "pkg/secret"}},
	{File: "pkg/secret/smclient.go", Function: "AccessSecretVersion", Symbol: "AccessSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: gcpSMClient.AccessSecretVersion thin SDK adapter forwarding to GCP Secret Manager client", Scope: "pkg/secret"}},
	{File: "pkg/secret/smclient.go", Function: "DisableSecretVersion", Symbol: "DisableSecretVersion", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: gcpSMClient.DisableSecretVersion thin SDK adapter forwarding to GCP Secret Manager client", Scope: "pkg/secret"}},
	{File: "pkg/secret/smclient.go", Function: "DeleteSecret", Symbol: "DeleteSecret", Exemption: &MutationExemption{Kind: ExemptionInternalOnly, Reason: "Secret backend: gcpSMClient.DeleteSecret thin SDK adapter forwarding to GCP Secret Manager client", Scope: "pkg/secret"}},
}

// concatOperations joins the per-area operation lists into one catalog.
func concatOperations(areas ...[]OperationSpec) []OperationSpec {
	var n int
	for _, a := range areas {
		n += len(a)
	}
	out := make([]OperationSpec, 0, n)
	for _, a := range areas {
		out = append(out, a...)
	}
	return out
}

// CatalogOperationIDs returns the set of all operation IDs in the catalog.
func CatalogOperationIDs() map[OperationID]bool {
	ids := make(map[OperationID]bool, len(Catalog))
	for _, spec := range Catalog {
		ids[spec.ID] = true
	}
	return ids
}

// CatalogBasePermissions returns the set of all base permissions referenced
// by catalog operations.
func CatalogBasePermissions() map[string][]OperationID {
	perms := make(map[string][]OperationID)
	for _, spec := range Catalog {
		if spec.BasePermission != "" {
			perms[spec.BasePermission] = append(perms[spec.BasePermission], spec.ID)
		}
	}
	return perms
}
