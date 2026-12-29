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

package logging

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/hack/areadirs"
)

// Request path uses in the hub, the artifact service and this package are
// classified from the syntax tree. Every read of a request URL's path
// (X.URL.Path, X.URL.RawPath, X.URL.EscapedPath(), X.URL.String(),
// X.URL.RequestURI(), X.RequestURI) and every use of X.URL as a whole value
// must be listed in requestPathSites, per file and function with its exact
// count and a reason, so a path copied anywhere is a classified use: a new
// copy fails as unclassified or over the count. Logging a request path goes
// through RequestPath(r), which reads r itself and so is not such a use.
// Independently of the list, no log call may receive a path read, a local
// variable that holds one (through assignments, indexing, conversions and
// calls, except the id extractors in idExtractors), a struct field listed in
// requestPathFields, or a whole *http.Request.
//
// The scan is syntactic and intraprocedural. It does not follow a path
// passed into a helper's parameters and logged there, into a variable
// named err or ok (taken to be a call's error or flag result), values stored in a
// context or a map (index assignment), span attributes, or fmt.Fprint* to
// writers that are not log calls; it resolves the types of locals only from
// parameters, receivers, composite literals and var declarations. Code
// review covers those.

// requestPathSite is one allowed (file, function, kind) with its count.
type requestPathSite struct {
	file, fn, kind string
	n              int
	reason         string
}

var requestPathSites = []requestPathSite{
	{"service.go", "Service.ServeHTTP", "URL.EscapedPath", 1, "routing: the artifact service splits the escaped path into route segments"},
	{"auditlog.go", "routeTemplate", "URL.EscapedPath", 1, "classification only: maps the path to a constant route template for the artifact decision log; no path segment is logged"},
	{"read.go", "serveFileTTL", "URL(bare)", 1, "not a request URL: the signed object-store URL a file read redirects to"},
	{"handlers_workspace_download.go", "Server.handleWorkspaceDownload", "URL(bare)", 1, "SENSITIVE, not a request URL: the signed object-store GET URL (a bearer capability) each workspace download page returns to the broker; it must never be logged, and the no-log-call rule above still applies to it"},
	{"handlers_move_bundle.go", "Server.handleMoveBundleUploadURL", "URL(bare)", 2, "SENSITIVE, not a request URL: the signed object-store PUT URL (a bearer capability) returned only to the authorized source broker; checked for non-emptiness and written to the JSON response, never logged, and the no-log-call rule above still applies to it"},
	{"handlers_move_bundle.go", "Server.handleMoveBundleDownloadURLs", "URL(bare)", 2, "SENSITIVE, not a request URL: the signed object-store GET URL (a bearer capability) returned only to the authorized target broker; checked for non-emptiness and written to the JSON response, never logged, and the no-log-call rule above still applies to it"},
	{"handlers_trajectory_segments.go", "Server.buildTrajectoryUploadInstruction", "URL(bare)", 2, "SENSITIVE, not a request URL: the signed object-store PUT URL (a bearer capability) returned only to the authorized agent; checked for non-emptiness and written to the JSON response, never logged"},
	{"handlers_trajectory_read.go", "Server.buildTrajectoryDownloadLink", "URL(bare)", 2, "SENSITIVE, not a request URL: the signed object-store GET URL (a bearer capability) returned only to an authorized user after mandatory read-audit; checked for non-emptiness and written to the JSON response, never logged"},
	{"handlers_trajectory_atif.go", "Server.buildTrajectoryATIFDownloadURL", "URL(bare)", 2, "SENSITIVE, not a request URL: the signed object-store GET URL (a bearer capability) for a converted ATIF object, returned only to an authorized user after mandatory read-audit; checked for non-emptiness and returned to the caller for the JSON response, never logged"},
	{"handlers_trajectory_read.go", "Server.handleAgentTrajectorySegmentDownload", "URL(bare)", 1, "SENSITIVE, not a request URL: copies the signed download URL from buildTrajectoryDownloadLink into the JSON response; never logged"},
	{"handlers_trajectory_read.go", "isSignedTrajectoryContentRequest", "URL.Path", 3, "comparison: shape check of a signed trajectory segment content read"},
	{"user_activity.go", "userActivityMiddleware", "URL.Path", 3, "routing: exempts presence lease endpoints from refreshing users.last_seen; never logged"},
	{"handlers_projects_core.go", "Server.provisionSharedWorkspace", "URL(bare)", 3, "not a request URL: the project's git clone URL, checked before the clone on the hub host (the clone-URL check, the ssh-without-project-secret check, and sharedWorkspaceCloneError host extraction; none echo the full URL)"},
	{"content_host.go", "Server.contentURLChecked", "URL(bare)", 1, "not a request URL: the server.hub.content_url setting value; compared, validated or used as a dedup key; never logged"},
	{"content_host.go", "Server.contentURLView", "URL(bare)", 2, "not a request URL: server.hub.content_url and server.hub.public_ingress.url setting values; compared or validated; never logged"},
	{"content_host.go", "Server.hostRoleTableFor", "URL(bare)", 1, "not a request URL: server.hub.public_ingress.url cache key for cachedHostRoleTable; never logged"},
	{"content_host.go", "classifyContentURL", "URL(bare)", 2, "not a request URL: the server.hub.content_url setting value; compared, validated or used as a dedup key; never logged"},
	{"operational_settings.go", "ApplySnapshot", "URL(bare)", 3, "not a request URL: server.hub.content_url and server.hub.public_ingress.url setting values; compared or validated; never logged"},
	{"admin_settings.go", "Server.handlePutServerConfig", "URL(bare)", 1, "not a request URL: server.hub.public_ingress.url passed to validateContentURLRequest for host-conflict validation; never logged"},
	{"admin_settings_db.go", "Server.handlePutServerConfigDB", "URL(bare)", 1, "not a request URL: server.hub.public_ingress.url passed to validateContentURLRequest for host-conflict validation; never logged"},
	{"public_ingress.go", "Server.WarnPublicIngressNotInEffect", "URL(bare)", 1, "not a request URL: server.hub.public_ingress.url checked for non-emptiness; never logged"},
	{"public_ingress.go", "publicIngressURLInEffect", "URL(bare)", 1, "not a request URL: server.hub.public_ingress.url validated, conflict-checked, and parsed as a hostguard origin; never logged"},
	{"public_ingress.go", "Server.writePublicIngressDenied", "URL.Path", 1, "sanitized and rendered into Option 4D click-through link (query dropped, fixed origin, html/template escaped); denied path logged via logging.RequestPath"},
	{"public_ingress.go", "buildPublicIngressClickThroughLink", "URL(bare)", 1, "not a request URL: constructs fixed-origin url.URL for Option 4D click-through link; never logged"},
	{"public_ingress.go", "parseValidPublicHubOrigin", "URL(bare)", 2, "not a request URL: parses server.hub.public_url origin for Option 4D click-through link; never logged"},
	{"public_ingress_routes.go", "exactCanonicalPath", "URL.EscapedPath", 1, "comparison: exact canonical path matching for publicIngressRoutes (not logged)"},
	{"public_ingress_routes.go", "exactCanonicalPath", "URL.Path", 1, "comparison: exact canonical path matching for publicIngressRoutes (not logged)"},
	{"admin_allow_list.go", "Server.handleAdminAllowListByEmail", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"admin_invites.go", "Server.handleAdminInviteByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_federated_workloads.go", "Server.handleAdminFederatedWorkloadByID", "URL.Path", 1, "routing: extracts workload id"},
	{"admin_maintenance.go", "Server.handleAdminMaintenanceMigrations", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"admin_maintenance.go", "Server.handleAdminMaintenanceOps", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"admin_mode.go", "adminModeMiddleware", "URL.Path", 2, "comparison: matches admin-mode exempt paths and SCIM /scim/v2/* paths for RFC 7644 503 formatting"},
	{"admin_mode.go", "isMaintenanceBypassRequest", "URL(bare)", 1, "nil guard before calling r.URL.EscapedPath() (not logged)"},
	{"admin_mode.go", "isMaintenanceBypassRequest", "URL.EscapedPath", 1, "comparison: matches maintenance-mode exempt paths on the escaped path http.ServeMux routes on (not logged)"},
	{"admin_settings.go", "Server.handleAdminServerConfigSectionReset", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"agent_routes.go", "resolveAgentSubRouteForRequest", "URL.EscapedPath", 1, "routing: resolves the agent sub-route from the escaped path"},
	{"agent_delegation_routes.go", "Server.admitDelegatedRequest", "URL.EscapedPath", 1, "routing: resolves the agent sub-route or the project resource route for the delegated-credential admission table"},
	{"agent_run_scope.go", "runScopeRequestFrom", "URL.Path", 1, "classification only: classPath picks the run-scope route class and is never logged (the logged path is logging.RequestPath)"},
	{"app_handlers.go", "Server.handleAppSnapshots", "URL.Path", 1, "routing: extracts the snapshot digest (a content hash) from the path; it is never logged"},
	{"app_handlers.go", "Server.handleAppSnapshots", "URL(bare)", 3, "not a request URL: rewrites local-storage file:// blob download URLs to Hub HTTP proxy URLs"},
	{"project_import_handlers.go", "Server.handleProjectImport", "URL(bare)", 1, "not a request URL: referenced application.source.url from a reference-exported bundle manifest; validated and fetched through the import source guard, never logged"},
	{"attachment_delivery.go", "Server.handleAttachmentDelivery", "URL.Path", 1, "routing: extracts the delivery capability token from the path; a refusal never logs it"},
	{"attachment_delivery.go", "attachmentDelivery.Issue", "URL(bare)", 1, "not a request URL: the capability path a wire attachment carries to the broker"},
	{"attachments_agent_upload.go", "Server.chatAttachmentRoute", "URL.Path", 1, "comparison: admits agents only on the upload collection path"},
	{"artifacts_host.go", "isArtifactCapabilityRequest", "URL.EscapedPath", 1, "comparison: checks the shape of a credential-less artifact read on both path forms"},
	{"artifacts_host.go", "isArtifactCapabilityRequest", "URL.Path", 4, "comparison: checks the shape of a credential-less artifact read on both path forms"},
	{"audit.go", "AuditableBrokerAuthMiddleware", "URL.Path", 1, "comparison: skips broker HMAC auth for /scim/v2/* routes so SCIM bearer auth handles them (not logged)"},
	{"auth.go", "UnifiedAuthMiddleware", "URL.Path", 3, "comparison: SCIM /scim/v2/* isolation check, health and unauthenticated endpoint checks, and the port proxy route check for the no-credentials answer"},
	{"auth.go", "isConstraintAuditAuthFailureRoute", "URL.EscapedPath", 1, "comparison: matches the constraint-audit routes on both path forms"},
	{"auth.go", "isConstraintAuditAuthFailureRoute", "URL.Path", 4, "comparison: matches the constraint-audit routes on both path forms"},
	{"auth.go", "isConstraintAuditAuthFailureRoute", "URL.RawPath", 1, "comparison: matches the constraint-audit routes on both path forms"},
	{"auth.go", "isDesktopGuestRequest", "URL.Path", 1, "comparison: switch matches the conduit and desktop guest redeem and refresh routes; the path is never logged"},
	{"auth.go", "isWebhookIngressRequest", "URL.EscapedPath", 1, "comparison: matches the webhook ingress route on both path forms; no path segment is logged"},
	{"auth.go", "isWebhookIngressRequest", "URL.Path", 1, "comparison: matches the webhook ingress route on both path forms; no path segment is logged"},
	{"brokerauth.go", "BrokerAuthMiddleware", "URL.Path", 1, "comparison: skips broker HMAC auth for /scim/v2/* routes so SCIM bearer auth handles them (not logged)"},
	{"cloud_handler.go", "mapToCloudHTTPRequest", "URL(bare)", 1, "not the served request: rebuilds a request from an already redacted log URL"},
	{"decisions_agent.go", "Server.handleAgentDecisionRoutes", "URL.Path", 1, "routing: extracts the decision key or interpreted sub-route"},
	{"decisions_batch.go", "Server.handleDecisionPromptRoutes", "URL.Path", 1, "routing: extracts the prompt message id and sub-route"},
	{"decisions_answer.go", "Server.handleDecisionRoutes", "URL.Path", 1, "routing: extracts the decision row id and sub-route"},
	{"secret_requests_handlers.go", "Server.handleSecretRequestRoutes", "URL.Path", 1, "routing: extracts the secret request card message id and sub-route; not logged"},
	{"secret_requests_handlers.go", "Server.handleAgentSecretRequestRoutes", "URL.Path", 1, "routing: dispatches agent secret-request list and withdraw sub-routes; not logged"},
	{"command_requests_handlers.go", "Server.handleCommandRequestRoutes", "URL.Path", 1, "routing: extracts the command request id and sub-route; not logged"},
	{"command_requests_handlers.go", "Server.handleAgentCommandRequestRoutes", "URL.Path", 1, "routing: dispatches agent command-request list and withdraw sub-routes; not logged"},
	{"conduit_hub_internal.go", "Server.serveHubInternal", "URL.Path", 1, "routing: picks the hub internal API operation from the path; not logged"},
	{"conduit_ingress.go", "Server.proxyConduitDial", "URL.Path", 1, "not the served request: sets the fixed path /api/v1/conduit on the outgoing ingress leg to a relay; not logged"},
	{"conduit_ingress.go", "Server.proxyConduitDial", "URL.RawPath", 1, "not the served request: clears the escaped path of the outgoing ingress leg to a relay; not logged"},
	{"conduit_proxy.go", "Server.serveConduitProxy", "URL.Path", 1, "routing: forwards the path to the proxied conduit target"},
	{"conduit_proxy.go", "Server.serveConduitProxy", "URL.RawPath", 1, "routing: forwards the path to the proxied conduit target"},
	{"conduit_ingress_broker_nonce.go", "Server.conduitIngressDefersBrokerNonce", "URL.Path", 1, "comparison: whether a broker request is the conduit dial whose nonce Admit records (path exactly /api/v1/conduit); not logged"},
	{"conduit_relay_admit.go", "Server.hubAdmit", "URL(bare)", 1, "not the served request: the forwarded handshake request (fixed path /api/v1/conduit) a relay admission runs through the middleware chain"},
	{"conduit_relay_admit.go", "relayServesHost", "URL(bare)", 1, "comparison: a URL built from the dialer's Host for hostname and port matching; not logged"},
	{"devauth.go", "DevAuthMiddlewareWithDebug", "URL.Path", 2, "comparison: health endpoint checks"},
	{"dispatch_git_ssh.go", "activeSSHCloneURL", "URL(bare)", 6, "not a request URL: GitCloneConfig.URL git repository remote; never logged"},
	{"httpdispatcher.go", "HTTPAgentDispatcher.buildCreateRequestFor", "URL(bare)", 2, "not a request URL: GitCloneConfig.URL git repository remote; never logged"},
	{"httpdispatcher.go", "HTTPAgentDispatcher.buildStartEnv", "URL(bare)", 2, "not a request URL: GitCloneConfig.URL git repository remote; never logged"},
	{"dispatch_workspace.go", "checkDispatchCloneURLs", "URL(bare)", 4, "clone URL read only for the host-side clone-URL refusal check (CheckHostCloneURL), which returns a URL-free sentinel; never logged, never embedded in a returned error, never delivered."},
	{"download_signing.go", "Server.signSkillFileDownloadURLs", "URL(bare)", 3, "not a request URL: a signed storage URL field"},
	{"download_signing.go", "isSignedSkillFileRequest", "URL.Path", 3, "comparison: shape check of a signed skill file read"},
	{"federation_visitor_messaging.go", "matchVisitorAgentSubRoute", "URL.EscapedPath", 1, "routing: resolves the agent sub-route a visitor may use from the percent-encoded path; compared only, never logged"},
	{"federation_visitor_messaging.go", "matchVisitorConversationSubRoute", "URL.Path", 1, "routing: checks the /api/v1/conversations/ prefix before extracting the conversation id and action; compared only, never logged"},
	{"federation_visitor_messaging.go", "matchVisitorDMSubRoute", "URL.Path", 1, "routing: matches the visitor DM sub-route and cuts its conversation key; compared only, never logged"},
	{"federation_visitor_messaging.go", "matchVisitorProjectAgentsSubRoute", "URL.EscapedPath", 1, "routing: resolves the project agent list or agent read sub-route a visitor may use from the percent-encoded path; compared only, never logged"},
	// pkgmove:ref-ok requestPathSites keys on filepath.Base; requestPathScanDirs explicitly scans pkg/hub/internal/googleid.
	{"google_credential_validator.go", "NewGoogleCredentialValidator", "URL(bare)", 1, "not the served request: an outbound redirect to a pinned Google endpoint"},
	{"handlers_access_constraints.go", "Server.handleAdminAccessConstraintByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_access_constraints.go", "Server.handleAdminAccessConstraintPreviews", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_auth.go", "Server.handleTokenByID", "URL.Path", 1, "routing: extracts the token id"},
	{"handlers_brokers.go", "Server.handleBrokerByIDRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_chat_send.go", "Server.authorizeChatConversation", "URL(bare)", 2, "not the served request: a synthetic request carrying a chat-send label path"},
	{"handlers_chat_stars.go", "Server.handleChatStarRoutes", "URL.Path", 1, "routing: extracts the message id and the state sub-route"},
	{"handlers_chat_v2.go", "Server.handleChatAttachmentByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_chat_v2.go", "Server.handleChatConversationRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_chat_v2.go", "Server.handleChatSpaceRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	// pkgmove:ref-ok requestPathSites keys on filepath.Base; requestPathScanDirs scans pkg/hub/mcpclientauth via hack/area-dirs.txt.
	{"attempts.go", "evaluateServerEligibility", "URL(bare)", 1, "not a request URL: MCPServerConfig.URL field (validated/hashed, never logged)"},
	{"handlers.go", "Service.handleListServers", "URL(bare)", 2, "not a request URL: MCPServerConfig.URL and SanitizedServer.URL fields (returned in JSON response, never logged)"},
	{"handlers_chat_v2.go", "Server.handleChatTopicRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	// pkgmove:ref-ok requestPathSites keys on filepath.Base; requestPathScanDirs scans pkg/hub/gcp via hack/area-dirs.txt.
	{"handlers_gcp_identity_scoped.go", "Service.HandleGCPServiceAccountByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_github_app.go", "parseInstallationIDFromPath", "URL.Path", 1, "routing: extracts the installation id"},
	{"handlers_github_app.go", "Server.handleGitHubAppInstallationByIDRead", "URL.Path", 1, "routing: selects the association-report sub-route (compared with a constant; not logged or returned)"},
	{"handlers_groups.go", "Server.handleGroupRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_integrations.go", "Server.handleAdminIntegrationByName", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_pending_secrets.go", "Server.handlePendingSecrets", "URL.Path", 1, "routing: extracts the pending secret id and the approve, reject or reveal sub-route"},
	{"handlers_principals.go", "Server.handlePrincipalRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_projects_core.go", "Server.handleProjectRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_quota.go", "Server.handleAdminLimitByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_roles.go", "Server.handleAdminRoleBindingByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_runtime_brokers.go", "Server.handleRuntimeBrokerRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"handlers_thread_groups.go", "Server.handleThreadGroupRoutes", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"harness_config_handlers.go", "Server.handleHarnessConfigByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"hub_pre_start_hook_handlers.go", "Server.handleHubPreStartHookByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"lifecycle_hook_executor.go", "HTTPExecutor.doHTTPRequest", "URL(bare)", 1, "not a request URL: a lifecycle hook action's configured URL"},
	{"lifecycle_hook_executor.go", "HTTPExecutor.recordAudit", "URL(bare)", 2, "not a request URL: a lifecycle hook action's configured URL (only its host is recorded)"},
	{"binary_update.go", "BinaryUpdateExecutor.RunWithBeforeRestart", "URL(bare)", 1, "not a request URL: outbound GitHub release asset download URLs (ReleaseAsset.URL), pinned by CheckAssetURL to the configured repo and tag before they are fetched or logged"},
	{"binary_update.go", "BinaryUpdateExecutor.downloadAndVerify", "URL(bare)", 3, "not a request URL: outbound GitHub release asset download URLs (ReleaseAsset.URL), pinned by CheckAssetURL to the configured repo and tag before they are fetched or logged"},
	{"db_snapshot.go", "snapshotSourceDSN", "URL(bare)", 1, "not a request URL: the hub database file path encoded into a SQLite file URI for the snapshot's own read-only connection; never logged"},
	{"plugin_lockstep.go", "BinaryUpdateExecutor.preparePlugins", "URL(bare)", 3, "not a request URL: outbound GitHub release asset download URLs of broker plugin assets (ReleaseAsset.URL), public GitHub release-asset URLs checked by CheckAssetURL against the configured repo and tag before they are fetched; they appear in the update run log and may appear in a returned pin-check or download error, but they are never a hub request path"},
	{"plugin_lockstep.go", "BinaryUpdateExecutor.fetchReleaseSums", "URL(bare)", 2, "not a request URL: the outbound SHA256SUMS asset download URL (ReleaseAsset.URL) fetched for the downgrade risk list, a public GitHub release-asset URL checked by CheckAssetURL against the configured repo and tag before it is fetched; pin-check and fetch errors are discarded (the risk list then omits the per-line risks), so it is never logged and never a hub request path"},
	{"releases.go", "GitHubReleases.FetchChecksums", "URL(bare)", 2, "not a request URL: the outbound SHA256SUMS asset download URL (ReleaseAsset.URL) of the release catalog, a public GitHub release-asset URL checked by CheckAssetURL against the configured repo and tag before it is fetched; it may appear in a logged fetch or pin-check error, but it is never a hub request path"},
	{"perftrace_middleware.go", "perfHeadersAllowed", "URL.Path", 1, "comparison: decides whether timing headers may be added"},
	{"port_forward_handlers.go", "agentPortPolicyMiddleware", "URL.Path", 1, "comparison: matches agent-port proxy routes to apply the sandbox page policy; never logged"},
	{"port_view.go", "Server.handlePortView", "URL.EscapedPath", 1, "routing: cuts the escaped sub-path for the redirect to the port link; never logged"},
	{"port_view.go", "Server.handlePortView", "URL.Path", 1, "routing: cuts the page link and the sub-path forwarded to the agent port; never logged"},
	{"port_view.go", "Server.portViewRedirect", "URL.EscapedPath", 2, "routing: builds the relative Location of the page link from the port link's escaped path; never logged"},
	{"port_view.go", "isPortViewRequest", "URL.EscapedPath", 1, "comparison: checks the shape of a credential-less page view request on both path forms"},
	{"port_view.go", "isPortViewRequest", "URL.Path", 1, "comparison: checks the shape of a credential-less page view request on both path forms"},
	{"port_view.go", "redirectToPortLink", "URL.EscapedPath", 1, "routing: builds the relative Location of the port link; never logged"},
	{"proxy_write_guard.go", "acceptableWriteBody", "URL.Path", 3, "comparison: matches the multipart upload, chunked upload, and policy report routes for the accepted body types; never logged"},
	{"proxy_write_guard.go", "isStateChangingAPIRequest", "URL.Path", 1, "comparison: limits the proxy-mode request checks to /api/v1 routes; never logged"},
	{"proxy_write_guard.go", "isStateChangingWebAuthRequest", "URL.Path", 1, "comparison: limits the web proxy-mode request checks to /auth/* (excluding /auth/test-identity/redeem) and /api/v1/auth/test-login; never logged"},
	{"pty_handlers.go", "Server.handleAgentPTY", "URL.Path", 1, "routing: extracts the agent id"},
	{"redact.go", "IsCredentialURL", "URL(bare)", 1, "the redaction predicate"},
	{"redact.go", "RedactURL", "URL(bare)", 1, "the redaction helper"},
	{"redact.go", "RequestPath", "URL(bare)", 2, "the redaction helper"},
	{"redact.go", "RequestPath", "URL.Path", 1, "the redaction helper itself"},
	{"redact.go", "isArtifactURL", "URL(bare)", 1, "the redaction predicate"},
	{"redact.go", "redactedPath", "URL(bare)", 1, "the redaction predicate"},
	{"redact.go", "isDeliveryURL", "URL(bare)", 1, "the redaction predicate"},
	{"request_log.go", "RequestLogMiddleware", "URL(bare)", 1, "redaction: passes r.URL to RedactURL"},
	{"request_log.go", "RequestLogMiddleware", "URL.Path", 1, "classification only: extracts project/agent ids for log fields (ids, not the path)"},
	{"server.go", "Server.registerRoutes", "URL.Path", 2, "routing: dispatch inside registered handlers"},
	{"server.go", "Server.corsMiddleware", "URL.Path", 1, "comparison: leaves the page view route's CORS to its handler"},
	{"server.go", "extractAction", "URL.Path", 1, "routing: extracts id and action"},
	{"server.go", "extractID", "URL.Path", 1, "routing: extracts an id"},
	{"server.go", "traceableRequest", "URL(bare)", 1, "redaction: passes r.URL to IsCredentialURL"},
	{"shutdown_state.go", "shutdownState.refuseDuringShutdown", "URL.Path", 2, "comparison: lets the health endpoints through during shutdown and formats RFC 7644 503 on /scim/v2/* paths"},
	{"skill_dispatch_resolve.go", "rewriteLocalDownloadURLsRelative", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"skill_file_handlers.go", "withSkillVersionDownloadQuery", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"skill_file_handlers.go", "withSkillVersionUploadQuery", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"skill_handlers.go", "Server.handleSkillByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"skill_handlers.go", "buildResolvedSkillResponse", "URL(bare)", 1, "not a request URL: a signed storage URL field"},
	{"skill_registry_handlers.go", "Server.handleSkillRegistryByID", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"storage_helpers.go", "generateDownloadURLs", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"storage_helpers.go", "generateUploadURLs", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"storage_helpers.go", "rewriteLocalDownloadURLs", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"storage_helpers.go", "rewriteLocalUploadURLs", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"template_blobs.go", "Server.generateBlobRowDownloadURLs", "URL(bare)", 1, "not a request URL: a signed storage URL field"},
	{"template_blobs.go", "appendAgentIDToDownloadURLs", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"template_blobs.go", "generateStagingUploadURLs", "URL(bare)", 3, "not a request URL: a signed storage URL field"},
	{"template_blobs.go", "rewriteLocalBlobDownloadURLs", "URL(bare)", 2, "not a request URL: a signed storage URL field"},
	{"template_handlers.go", "Server.handleTemplateByIDV2", "URL.Path", 1, "routing: extracts ids and sub-routes"},
	{"test_identity_workload_issuer.go", "isTestIdentityIssuanceRoute", "URL.Path", 1, "comparison: confines a workload delegation token to the test identity issuance routes (not logged)"},
	{"test_identity_workload_issuer.go", "isTestIdentityIssuanceRoute", "URL.RawPath", 1, "comparison: refuses an escaped path for the workload delegation route check (not logged)"},
	{"web.go", "isPublicRequest", "URL(bare)", 1, "nil guard before calling r.URL.EscapedPath() (not logged)"},
	{"web.go", "isPublicRequest", "URL.EscapedPath", 1, "comparison: public-route check on the escaped path http.ServeMux routes on (not logged)"},
	{"web.go", "WebServer.devAuthMiddleware", "URL.Path", 1, "comparison: skips dev-auth injection on /scim/v2/* routes so SCIM bearer auth runs cleanly (not logged)"},
	{"web.go", "WebServer.handleOAuthCallback", "URL.Path", 1, "routing: extracts the OAuth provider"},
	{"web.go", "WebServer.handleOAuthLogin", "URL.Path", 1, "routing: extracts the OAuth provider"},
	{"web.go", "WebServer.MountHubAPI", "URL.Path", 1, "comparison: keeps non-GET create-collection requests out of the compression wrapper (not logged)"},
	{"web.go", "WebServer.prefetchPageData", "URL.Path", 2, "routing: maps an SPA page path to its API prefetch"},
	{"web.go", "WebServer.serveStaticAsset", "URL.Path", 4, "routing: serves the static asset at the path, picks its Content-Type and Cache-Control from it, and compares it with its clean form (not logged)"},
	{"web.go", "WebServer.sessionAuthMiddleware", "URL.RequestURI", 2, "the post-login redirect target stored in the session cookie, and the sign-in page returnTo on a dev sign-in server (not logged)"},
	{"web.go", "WebServer.sessionToBearerMiddleware", "URL.Path", 1, "comparison, and the post-login redirect target stored in the session cookie (not logged)"},
	{"web.go", "WebServer.sessionToBearerMiddleware", "URL.RequestURI", 2, "the post-login redirect target stored in the session cookie, and the sign-in page returnTo on a dev sign-in server (not logged)"},
	{"web.go", "WebServer.spaHandler", "URL.Path", 6, "routing: SPA page, standalone-page (login, invite, onboarding), voice Permissions-Policy pre-auth check, and first-segment dot checks (not logged)"},
	{"web.go", "WebServer.tryServeStaticFile", "URL.Path", 3, "routing: serves the static file at the path, after comparing it with its clean form (not logged)"},
	{"web_branding.go", "WebServer.handleBrandAsset", "URL.Path", 1, "routing: extracts the /brand/{slot} or /brand/harness/{name} asset key, checked against config.IsValidBrandSlot or config.IsValidBrandHarnessKey (not logged)"},
	{"web_branding.go", "WebServer.handleBrandAsset", "URL.RawPath", 1, "comparison: refuses percent-encoded paths under /brand/ (not logged)"},
	{"workspace_handlers.go", "Server.handleWorkspaceSyncFrom", "URL(bare)", 1, "not a request URL: a signed storage URL field"},
	{"workspace_handlers.go", "Server.handleWorkspaceSyncTo", "URL(bare)", 1, "not a request URL: a signed storage URL field"},
	{"workspace_handlers.go", "generateWorkspaceUploadURLs", "URL(bare)", 1, "not a request URL: a signed storage URL field"},
}

// requestPathSinks are log calls that receive a value derived from a
// request path and are allowed, per file and function with their count and
// a reason. Each logs one route segment cut from a fixed route prefix that
// no artifact route shares.
var requestPathSinks = []requestPathSite{
	{"admin_settings.go", "Server.handleAdminServerConfigSectionReset", "sink", 2,
		"logs the segment after the fixed prefix /api/v1/admin/server-config/sections/ (the settings section name); the handler is mounted only on that admin prefix, so artifact share-link and view URLs, the only paths that carry a token or capability, never reach it"},
	{"web.go", "WebServer.handleOAuthLogin", "sink", 2,
		"logs the segment after the fixed prefix /auth/login/ (the OAuth provider name, checked against the configured providers) and values derived from it; the handler is mounted only on that web prefix, so artifact share-link and view URLs never reach it"},
	{"web.go", "WebServer.handleOAuthCallback", "sink", 10,
		"logs the segment after the fixed prefix /auth/callback/ (the OAuth provider name, checked by IsKnownOAuthProvider first) and the user info the provider returns for it; the handler is mounted only on that web prefix, so artifact share-link and view URLs never reach it"},
}

// requestPathFields are the struct fields ("Type.field") that are given a
// request path somewhere, each with a reason. A struct literal or field
// assignment that stores a path in a field not listed here fails, and no
// log call may receive a listed field, so a path cannot reach a log
// through a struct either.
var requestPathFields = map[string]string{
	"runScopeRequest.classPath": "picks the run-scope route class; the logged path is the separate path field (logging.RequestPath)",
	"pageDataEnvelope.Path":     "the SPA page path rendered into the page's own prefetch JSON, not logged",
}

// pathSource reports whether e reads a request path or the request URL as a
// whole, and which kind. parent is e's parent node.
func pathSource(e ast.Node, parent ast.Node) (string, bool) {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	inner, innerOK := sel.X.(*ast.SelectorExpr)
	switch sel.Sel.Name {
	case "Path", "RawPath", "EscapedPath", "String", "RequestURI":
		if innerOK && inner.Sel.Name == "URL" {
			return "URL." + sel.Sel.Name, true
		}
		if sel.Sel.Name == "RequestURI" {
			return "RequestURI", true
		}
	case "URL":
		if _, isSel := parent.(*ast.SelectorExpr); !isSel {
			return "URL(bare)", true
		}
	}
	return "", false
}

// logMethods are method names that log; logAttrFuncs are slog attribute
// constructors.
var (
	logMethods = map[string]bool{
		"Debug": true, "Info": true, "Warn": true, "Error": true,
		"DebugContext": true, "InfoContext": true, "WarnContext": true, "ErrorContext": true,
		"Log": true, "LogAttrs": true, "With": true, "Printf": true, "Println": true, "Print": true,
	}
	logAttrFuncs = map[string]bool{"String": true, "Any": true, "Group": true, "Attr": true}
	// idExtractors return one route segment (an id) of the path they are
	// given; their result is not the path.
	idExtractors = map[string]bool{
		"extractID": true, "extractAction": true, "extractIDsFromPath": true, "parseInstallationIDFromPath": true,
		"extractAgentIDFromPTYPath": true, "runScopeRouteClass": true,
		"HasPrefix": true, "HasSuffix": true, "Contains": true, "EqualFold": true, "Count": true, "Index": true, "len": true,
	}
)

// calleeName is the name a call's function is spelled with.
func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.IndexExpr:
		return calleeName(f.X)
	}
	return ""
}

// isLogCall reports whether c is a logging call.
func isLogCall(c *ast.CallExpr) bool {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if logMethods[sel.Sel.Name] {
		return true
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "slog" && logAttrFuncs[sel.Sel.Name]
}

// siteScan is the scan of a set of files.
type siteScan struct {
	uses  map[string]int // "file\tfn\tkind" -> count
	sinks []string       // log calls that receive a path
	// sinkCount counts those log calls per "file\tfn".
	sinkCount map[string]int
	// fields are the "Type.field" names given a request path, with where.
	fields map[string][]string
}

// typeName returns the named type of a type expression (T, *T, pkg.T).
func typeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return typeName(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.UnaryExpr:
		return typeName(x.X)
	case *ast.CompositeLit:
		if x.Type != nil {
			return typeName(x.Type)
		}
	}
	return ""
}

// localTypes maps the parameters, receiver and composite-literal or var
// declared locals of fd to their named types.
func localTypes(fd *ast.FuncDecl) map[string]string {
	types := map[string]string{}
	add := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			if tn := typeName(f.Type); tn != "" {
				for _, n := range f.Names {
					types[n.Name] = tn
				}
			}
		}
	}
	add(fd.Recv)
	add(fd.Type.Params)
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && i < len(x.Rhs) {
					if tn := typeName(x.Rhs[i]); tn != "" {
						types[id.Name] = tn
					}
				}
			}
		case *ast.ValueSpec:
			tn := ""
			if x.Type != nil {
				tn = typeName(x.Type)
			}
			for i, id := range x.Names {
				if tn != "" {
					types[id.Name] = tn
				} else if i < len(x.Values) {
					if t := typeName(x.Values[i]); t != "" {
						types[id.Name] = t
					}
				}
			}
		}
		return true
	})
	return types
}

func funcName(fd *ast.FuncDecl) string {
	if fd.Recv != nil && len(fd.Recv.List) > 0 {
		t := fd.Recv.List[0].Type
		if s, ok := t.(*ast.StarExpr); ok {
			t = s.X
		}
		if ix, ok := t.(*ast.IndexExpr); ok {
			t = ix.X
		}
		if id, ok := t.(*ast.Ident); ok {
			return id.Name + "." + fd.Name.Name
		}
	}
	return fd.Name.Name
}

// scanSources parses every non-test Go file of dirs (or the given files).
func scanSources(t *testing.T, files []string) siteScan {
	t.Helper()
	fset := token.NewFileSet()
	type parsed struct {
		name string
		f    *ast.File
	}
	var all []parsed
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		all = append(all, parsed{filepath.Base(name), f})
	}
	scan := siteScan{uses: map[string]int{}, sinkCount: map[string]int{}, fields: map[string][]string{}}
	var curTypes map[string]string
	containsPath := func(e ast.Node, tainted map[string]bool) bool {
		found := false
		var stack []ast.Node
		ast.Inspect(e, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			var parent ast.Node
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			stack = append(stack, n)
			if found {
				return false
			}
			if k, ok := pathSource(n, parent); ok && k != "URL(bare)" {
				found = true
				return false
			}
			switch x := n.(type) {
			case *ast.FuncLit:
				// A function value is not a path; its body is scanned as
				// part of the enclosing function.
				return false
			case *ast.BinaryExpr:
				// A comparison yields a bool, not the path.
				switch x.Op {
				case token.EQL, token.NEQ, token.LSS, token.GTR, token.LEQ, token.GEQ, token.LAND, token.LOR:
					return false
				}
			case *ast.Ident:
				if tainted[x.Name] {
					found = true
				}
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && curTypes != nil {
					if _, listed := requestPathFields[curTypes[id.Name]+"."+x.Sel.Name]; listed {
						found = true
					}
				}
			case *ast.CallExpr:
				// A call carries the path in its arguments into its result
				// (conversions, strings.Split(...)[i], fmt.Sprintf,
				// fmt.Errorf, ...), except the id extractors, whose result
				// is one route segment.
				if idExtractors[calleeName(x.Fun)] {
					return false
				}
			}
			return true
		})
		return found
	}
	for _, p := range all {
		for _, d := range p.f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := funcName(fd)
			curTypes = localTypes(fd)
			// Struct fields given a path here.
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CompositeLit:
					tn := typeName(x)
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if key, ok := kv.Key.(*ast.Ident); ok && tn != "" && containsPath(kv.Value, nil) {
								scan.fields[tn+"."+key.Name] = append(scan.fields[tn+"."+key.Name], fmt.Sprintf("%s:%d", p.name, fset.Position(kv.Pos()).Line))
							}
						}
					}
				case *ast.AssignStmt:
					for i, lhs := range x.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || i >= len(x.Rhs) || !containsPath(x.Rhs[i], nil) {
							continue
						}
						if id, ok := sel.X.(*ast.Ident); ok && curTypes[id.Name] != "" {
							k := curTypes[id.Name] + "." + sel.Sel.Name
							scan.fields[k] = append(scan.fields[k], fmt.Sprintf("%s:%d", p.name, fset.Position(x.Pos()).Line))
						}
					}
				}
				return true
			})
			var stack []ast.Node
			ast.Inspect(fd, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				var parent ast.Node
				if len(stack) > 0 {
					parent = stack[len(stack)-1]
				}
				stack = append(stack, n)
				if k, ok := pathSource(n, parent); ok {
					scan.uses[p.name+"\t"+fn+"\t"+k]++
				}
				return true
			})
			// Local variables that hold a path, to a fixed point.
			tainted := map[string]bool{}
			for range 3 {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.AssignStmt:
						for i, lhs := range x.Lhs {
							id, ok := lhs.(*ast.Ident)
							// An error or ok result of a call is not the path
							// its arguments carried.
							if !ok || id.Name == "err" || id.Name == "ok" || id.Name == "_" {
								continue
							}
							rhs := x.Rhs[min(i, len(x.Rhs)-1)]
							if containsPath(rhs, tainted) {
								tainted[id.Name] = true
							}
						}
					case *ast.ValueSpec:
						for i, id := range x.Names {
							if i < len(x.Values) && containsPath(x.Values[i], tainted) {
								tainted[id.Name] = true
							}
						}
					}
					return true
				})
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok || !isLogCall(c) {
					return true
				}
				for _, a := range c.Args {
					// A whole request passed to a log call prints its URL.
					if id, ok := a.(*ast.Ident); ok && curTypes[id.Name] == "Request" {
						scan.sinks = append(scan.sinks, fmt.Sprintf("%s:%d (%s)", p.name, fset.Position(c.Pos()).Line, fn))
						scan.sinkCount[p.name+"\t"+fn]++
						break
					}
					if containsPath(a, tainted) {
						scan.sinks = append(scan.sinks, fmt.Sprintf("%s:%d (%s)", p.name, fset.Position(c.Pos()).Line, fn))
						scan.sinkCount[p.name+"\t"+fn]++
						break
					}
				}
				return true
			})
		}
	}
	return scan
}

func goFiles(t *testing.T, dirs ...string) []string {
	t.Helper()
	var out []string
	for _, dir := range dirs {
		names, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			if !strings.HasSuffix(n, "_test.go") {
				out = append(out, n)
			}
		}
	}
	return out
}

// requestPathScanDirs returns the directories TestRequestPathSites scans
// under pkgDir (the module's pkg directory): pkg/hub, each pkg/hub area
// directory listed in hack/area-dirs.txt (entries), pkg/hub/internal/googleid
// (which holds moved HTTP client redirect checks), and pkg/artifacts. A
// move that lists its directory in area-dirs.txt is scanned here without a
// change to this file (ptone/scion#4275).
func requestPathScanDirs(pkgDir string, entries []areadirs.Entry) []string {
	dirs := []string{
		filepath.Join(pkgDir, "hub"),
		filepath.Join(pkgDir, "hub", "internal", "googleid"),
	}
	for _, e := range entries {
		dirs = append(dirs, filepath.Join(pkgDir, "hub", filepath.FromSlash(e.Dir)))
	}
	return append(dirs, filepath.Join(pkgDir, "artifacts"))
}

// loadAreaDirs reads hack/area-dirs.txt from the module root, three levels
// above this package.
func loadAreaDirs(t *testing.T) []areadirs.Entry {
	t.Helper()
	entries, err := areadirs.Load(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// requestPathSitesDirs returns every directory TestRequestPathSites scans:
// this package, then requestPathScanDirs over the module's pkg directory and
// the hack/area-dirs.txt entries. TestRequestPathSites scans exactly this
// list, and TestRequestPathSitesCoversAreaDirs checks it.
func requestPathSitesDirs(t *testing.T) []string {
	t.Helper()
	return append([]string{"."}, requestPathScanDirs(filepath.Join("..", ".."), loadAreaDirs(t))...)
}

// TestRequestPathSites: every request path use in the hub and this package
// is classified, and no log call receives a request path except through
// RequestPath.
func TestRequestPathSites(t *testing.T) {
	files := goFiles(t, requestPathSitesDirs(t)...)
	if len(files) < 50 {
		t.Fatalf("scanned only %d files; is the hub package where this test expects it?", len(files))
	}
	scan := scanSources(t, files)
	for f, where := range scan.fields {
		if _, ok := requestPathFields[f]; !ok {
			t.Errorf("struct field %s is given a request path (%v): log paths with logging.RequestPath, or list the field in requestPathFields with a reason", f, where)
		}
	}
	for f := range requestPathFields {
		if len(scan.fields[f]) == 0 {
			t.Errorf("stale requestPathFields entry %s", f)
		}
	}
	sinkOK := map[string]requestPathSite{}
	for _, s := range requestPathSinks {
		sinkOK[s.file+"\t"+s.fn] = s
	}
	for k, n := range scan.sinkCount {
		if s, ok := sinkOK[k]; !ok || s.n != n {
			t.Errorf("%d log calls in %s receive a request path not via logging.RequestPath (allowed: %d); sinks: %v",
				n, strings.ReplaceAll(k, "\t", " "), s.n, scan.sinks)
		}
	}
	for k, s := range sinkOK {
		if scan.sinkCount[k] == 0 {
			t.Errorf("stale requestPathSinks entry %s %s", s.file, s.fn)
		}
	}

	allowed := map[string]requestPathSite{}
	for _, s := range requestPathSites {
		if s.reason == "" {
			t.Errorf("site %s %s %s has no reason", s.file, s.fn, s.kind)
		}
		allowed[s.file+"\t"+s.fn+"\t"+s.kind] = s
	}
	var keys []string
	for k := range scan.uses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s, ok := allowed[k]
		switch {
		case !ok:
			t.Errorf("unclassified request path use %q (x%d): log it with logging.RequestPath, or add it to requestPathSites with a reason", strings.ReplaceAll(k, "\t", " "), scan.uses[k])
		case s.n != scan.uses[k]:
			t.Errorf("request path use %q: %d uses, %d classified (%s)", strings.ReplaceAll(k, "\t", " "), scan.uses[k], s.n, s.reason)
		}
	}
	for k, s := range allowed {
		if scan.uses[k] == 0 {
			t.Errorf("stale requestPathSites entry %s %s %s", s.file, s.fn, s.kind)
		}
	}
}

// TestRequestPathSitesCoversAreaDirs: the directories TestRequestPathSites
// scans (requestPathSitesDirs) include this package, pkg/hub, pkg/artifacts
// and every hack/area-dirs.txt directory, and a raw request path use planted
// in each area directory of a temporary tree is reported.
func TestRequestPathSitesCoversAreaDirs(t *testing.T) {
	entries := loadAreaDirs(t)
	dirs := requestPathSitesDirs(t)
	if !slices.Contains(dirs, ".") {
		t.Errorf("scanned directories %v do not include this package", dirs)
	}
	for _, want := range []string{"hub", "hub/internal/googleid", "artifacts"} {
		if !slices.Contains(dirs, filepath.Join("..", "..", filepath.FromSlash(want))) {
			t.Errorf("scanned directories %v do not include pkg/%s", dirs, want)
		}
	}
	for _, e := range entries {
		if want := filepath.Join("..", "..", "hub", filepath.FromSlash(e.Dir)); !slices.Contains(dirs, want) {
			t.Errorf("scanned directories %v do not include %s area %s", dirs, e.Kind, e.Dir)
		}
	}

	pkgDir := filepath.Join(t.TempDir(), "pkg")
	for i, e := range entries {
		dir := filepath.Join(pkgDir, "hub", filepath.FromSlash(e.Dir))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := fmt.Sprintf("package planted\n\nimport \"net/http\"\n\nfunc zzPlanted%d(r *http.Request) string { return r.URL.Path }\n", i)
		if err := os.WriteFile(filepath.Join(dir, "zz_planted.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scan := scanSources(t, goFiles(t, requestPathScanDirs(pkgDir, entries)...))
	for i, e := range entries {
		if k := fmt.Sprintf("zz_planted.go\tzzPlanted%d\tURL.Path", i); scan.uses[k] != 1 {
			t.Errorf("%s %s: planted raw r.URL.Path use not reported (uses %v)", e.Kind, e.Dir, scan.uses)
		}
	}
}

// TestRequestPathSitesCatchIndirection: the scan catches a path logged
// through a local variable, a struct field, a call split over lines, and
// an unclassified read.
func TestRequestPathSitesCatchIndirection(t *testing.T) {
	dir := t.TempDir()
	src := `package x

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

type req struct{ path string }

func viaVar(r *http.Request) {
	p := r.URL.Path
	slog.Info("x", "path", p)
}

func viaTransform(r *http.Request) {
	p := strings.TrimPrefix(r.URL.EscapedPath(), "/api")
	slog.Warn("x", "path", p)
}

func build(r *http.Request) req { return req{path: r.URL.Path} }

func viaField(q req) {
	slog.Info("x", "path", q.path)
}

func split(r *http.Request) {
	slog.Info("x",
		"path",
		r.URL.Path)
}

func viaAttr(r *http.Request) {
	slog.Info("x", slog.String("path", r.RequestURI))
}

func clean(r *http.Request) {
	id := extractID(r.URL.Path)
	slog.Info("x", "id", id)
}

func extractID(string) string { return "" }

func viaErrorf(r *http.Request) {
	err := fmt.Errorf("bad %s", r.URL.Path)
	slog.Info("x", "detail", err.Error())
	e2 := fmt.Errorf("bad %s", r.URL.Path)
	slog.Info("x", "detail", e2)
}

func viaSplit(r *http.Request) {
	seg := strings.Split(r.URL.EscapedPath(), "/")[3]
	slog.Info("x", "seg", seg)
}

func viaConversion(r *http.Request) {
	b := []byte(r.URL.Path)
	slog.Info("x", "path", string(b))
}

func viaRequest(r *http.Request) {
	slog.Info("x", "req", r)
}
`
	name := filepath.Join(dir, "x.go")
	if err := os.WriteFile(name, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	scan := scanSources(t, []string{name})
	got := map[string]bool{}
	for _, s := range scan.sinks {
		got[s[strings.Index(s, "(")+1:len(s)-1]] = true
	}
	for _, fn := range []string{"viaVar", "viaTransform", "split", "viaAttr", "viaErrorf", "viaSplit", "viaConversion", "viaRequest"} {
		if !got[fn] {
			t.Errorf("sink in %s not caught (sinks %v)", fn, scan.sinks)
		}
	}
	if got["clean"] {
		t.Errorf("an id extracted from the path was taken for the path")
	}
	// The struct-field copy is a use in build and a field given a path,
	// both of which TestRequestPathSites fails on unless listed.
	if len(scan.fields["req.path"]) != 1 {
		t.Errorf("struct field given a path not found: %v", scan.fields)
	}
	if scan.uses["x.go\tbuild\tURL.Path"] != 1 || scan.uses["x.go\tclean\tURL.Path"] != 1 {
		t.Errorf("uses = %v", scan.uses)
	}
}
