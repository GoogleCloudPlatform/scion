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
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
)

var routePermissionClassifications = map[string]string{
	"/healthz":                                             "public:health",
	"/readyz":                                              "public:health",
	"/metrics":                                             "public:metrics",
	"/api/v1/auth/login":                                   "public:auth",
	"/api/v1/auth/token":                                   "public:auth",
	"/api/v1/auth/refresh":                                 "public:auth",
	"/api/v1/auth/validate":                                "public:auth",
	"/api/v1/experiments":                                  "authenticated:experiments",
	"/api/v1/profiling":                                    "authenticated:profiling",
	"GET /api/v1/scm/providers":                            "authenticated:scm-providers",
	"/api/v1/auth/admin-status":                            "authenticated:user",
	"/api/v1/auth/logout":                                  "public:auth",
	"/api/v1/auth/me":                                      "authenticated:user",
	"/api/v1/auth/tokens":                                  "authenticated:user-token",
	"/api/v1/auth/tokens/":                                 "authenticated:user-token",
	"/api/v1/auth/scopes":                                  "authenticated:user-token",
	"POST /api/v1/auth/federation-token":                   "authenticated:federation-token",
	"/api/v1/auth/providers":                               "public:auth",
	"/api/v1/auth/invite/redeem":                           "public:invite",
	"/api/v1/auth/cli/authorize":                           "public:cli-oauth",
	"/api/v1/auth/cli/token":                               "public:cli-oauth",
	"/api/v1/auth/cli/device":                              "public:cli-oauth",
	"/api/v1/auth/cli/device/token":                        "public:cli-oauth",
	"/api/v1/auth/integrations/google/exchange":            "public:ge-auth",
	"/api/v1/conversations":                                "authenticated:conversation",
	"/api/v1/conversations/":                               "authenticated:conversation",
	"/api/v1/desktops/":                                    "authenticated:desktop-project-access",
	"/api/v1/conversations/resolve":                        "authenticated:conversation",
	"/api/v1/conversations/bulk":                           "authenticated:conversation",
	"/api/v1/thread-groups":                                "authenticated:thread-group",
	"/api/v1/thread-groups/":                               "authenticated:thread-group",
	"/api/v1/agents":                                       "policy:agent",
	"/api/v1/agents/":                                      "policy:agent",
	"/api/v1/projects":                                     "policy:project",
	"/api/v1/projects/register":                            "policy:project-register",
	"/api/v1/projects/import":                              "policy:project-import",
	"/api/v1/projects/":                                    "policy:project-subroute",
	"/api/v1/runtime-brokers":                              "policy:broker",
	"/api/v1/runtime-brokers/":                             "policy:broker",
	"/api/v1/templates":                                    "policy:template",
	"/api/v1/templates/":                                   "policy:template",
	"/api/v1/gcp-service-accounts":                         "policy:gcp-service-account",
	"/api/v1/gcp-service-accounts/":                        "policy:gcp-service-account",
	"/api/v1/gcp-service-accounts/mint":                    "policy:gcp-service-account",
	"/api/v1/gcs/object":                                   "authenticated:gcs",
	"/api/v1/conduit/grant-keys":                           "authenticated:conduit",
	"/api/v1/artifacts":                                    "policy:artifact",
	"/api/v1/artifacts/":                                   "policy:artifact",
	"/api/v1/artifacts/shared/":                            "public:artifact-share-link",
	"/api/v1/artifacts/view/":                              "public:artifact-view-capability",
	"/api/v1/portview/":                                    "public:port-view-capability",
	"/api/v1/messaging/capabilities":                       "authenticated:messaging",
	"/api/v1/messaging/targets/resolve":                    "authenticated:messaging",
	"/api/v1/skills":                                       "policy:skill",
	"/api/v1/skills/":                                      "policy:skill",
	"/api/v1/skill-registries":                             "hub-admin:skill-registry",
	"/api/v1/skill-registries/":                            "hub-admin:skill-registry",
	"/api/v1/harness-configs":                              "policy:harness-config",
	"/api/v1/harness-configs/":                             "policy:harness-config",
	"/api/v1/pre-start-hooks":                              "policy:pre-start-hook",
	"/api/v1/pre-start-hooks/":                             "policy:pre-start-hook",
	"/api/v1/users":                                        "policy:user",
	"/api/v1/users/":                                       "policy:user",
	"/api/v1/env":                                          "policy:env",
	"/api/v1/env/":                                         "policy:env",
	"/api/v1/secrets":                                      "policy:secret",
	"/api/v1/secrets/":                                     "policy:secret",
	"/api/v1/metrics/session/":                             "authenticated:session-metrics",
	"/api/v1/groups":                                       "policy:group",
	"/api/v1/groups/":                                      "policy:group",
	"/api/v1/policies":                                     "authenticated:policy-gone",
	"/api/v1/policies/":                                    "authenticated:policy-gone",
	"/api/v1/users/me/groups":                              "authenticated:principal",
	"/api/v1/users/me/visitor-grants":                      "authenticated:visitor-grants",
	"/api/v1/users/me/visitor-dms":                         "authenticated:visitor-dms",
	"/api/v1/principals/":                                  "authenticated:principal",
	"/api/v1/users/me/injected-skills":                     "authenticated:injected-skills",
	"/api/v1/users/me/injected-skills/":                    "authenticated:injected-skills",
	"/api/v1/users/me/templates":                           "authenticated:user-templates",
	"/api/v1/users/me/templates/":                          "authenticated:user-templates",
	"/api/v1/users/me/terminal-workspace":                  "authenticated:user-terminal-workspace",
	"/api/v1/users/me/exec-container":                      "authenticated:user-exec-container",
	"/api/v1/delegate":                                     "authenticated:personal-delegate",
	"/api/v1/delegate/messages":                            "authenticated:personal-delegate",
	"/api/v1/delegate/replies":                             "authenticated:personal-delegate",
	"/api/v1/delegate/replies/bulk-dismiss":                "authenticated:personal-delegate",
	"/api/v1/delegate/replies/":                            "authenticated:personal-delegate",
	"/api/v1/delegate/interactions":                        "authenticated:personal-delegate",
	"/api/v1/delegate/interactions/clear-played":           "authenticated:personal-delegate",
	"/api/v1/delegate/sources/":                            "authenticated:personal-delegate",
	"/api/v1/users/me/decisions":                           "authenticated:user-decisions",
	"/api/v1/users/me/decisions/suggestions":               "authenticated:user-decisions",
	"/api/v1/users/me/secret-requests":                     "authenticated:user-secret-requests",
	"/api/v1/users/me/command-requests":                    "authenticated:user-command-requests",
	"/api/v1/users/me/inbox/summary":                       "authenticated:user-inbox-summary",
	"/api/v1/users/me/messages/stream":                     "authenticated:user-messages-stream",
	"/api/v1/voice/ws":                                     "authenticated:voice",
	"GET /api/v1/voice/voices":                             "authenticated:voice",
	"GET /api/v1/voice/continuity":                         "authenticated:voice",
	"GET /api/v1/voice/proactive/preferences":              "authenticated:voice",
	"PUT /api/v1/voice/proactive/preferences":              "authenticated:voice",
	"GET /api/v1/voice/proactive/devices/{installationId}": "authenticated:voice",
	"PUT /api/v1/voice/proactive/devices/{installationId}": "authenticated:voice",
	"GET /api/v1/voice/updates":                            "authenticated:voice",
	"POST /api/v1/voice/updates/{id}/action":               "authenticated:voice",
	"GET /api/v1/voice/source-ref/{liveMessageId}":         "authenticated:voice",
	"GET /api/v1/voice/memory":                             "authenticated:voice",
	"POST /api/v1/voice/memory":                            "authenticated:voice",
	"PATCH /api/v1/voice/memory/{id}":                      "authenticated:voice",
	"DELETE /api/v1/voice/memory/{id}":                     "authenticated:voice",
	"POST /api/v1/voice/memory/clear":                      "authenticated:voice",
	"PUT /api/v1/voice/memory/pause":                       "authenticated:voice",
	"GET /api/v1/voice/debug-transcripts/status":           "authenticated:voice",
	"POST /api/v1/voice/debug-transcripts/start":           "authenticated:voice",
	"POST /api/v1/voice/debug-transcripts/stop":            "authenticated:voice",
	"GET /api/v1/voice/debug-transcripts/entries":          "authenticated:voice",
	"POST /api/v1/voice/debug-transcripts/export":          "authenticated:voice",
	"DELETE /api/v1/voice/debug-transcripts/sessions/{id}": "authenticated:voice",
	"DELETE /api/v1/voice/debug-transcripts":               "authenticated:voice",
	"/api/v1/users/me/delegations":                         "authenticated:agent-delegations",
	"/api/v1/users/me/delegations/revoke-all":              "authenticated:agent-delegations",
	"/api/v1/hub/settings/injected-skills":                 "authenticated:injected-skills",
	"/api/v1/brokers":                                      "broker-hmac:registration",
	"/api/v1/brokers/join":                                 "broker-hmac:registration",
	"/api/v1/brokers/":                                     "broker-hmac:broker",
	"/api/v1/broker/callback":                              "broker-hmac:callback",
	"/api/v1/broker/inbound":                               "broker-hmac:inbound",
	"/api/v1/broker/inbound/routed":                        "broker-hmac:inbound-routed",
	"/api/v1/broker/inbound/attachments":                   "broker-hmac:inbound-attachments",
	"/api/v1/broker/inbound/attachments/check":             "broker-hmac:inbound-attachments",
	"/api/v1/broker/projects":                              "broker-hmac:projects",
	"/api/v1/admin/maintenance":                            "hub-admin:maintenance",
	"/api/v1/admin/maintenance/operations":                 "hub-admin:maintenance",
	"/api/v1/admin/maintenance/operations/":                "hub-admin:maintenance",
	"/api/v1/admin/maintenance/migrations/":                "hub-admin:maintenance",
	"/api/v1/admin/attachments/backfill":                   "hub-admin:maintenance",
	"/api/v1/admin/maintenance/check-updates":              "hub-admin:maintenance",
	"/api/v1/admin/maintenance/restart":                    "hub-admin:maintenance",
	"/api/v1/admin/maintenance/update-available":           "hub-admin:maintenance",
	"/api/v1/admin/maintenance/update-status":              "hub-admin:maintenance",
	"/api/v1/admin/maintenance/auto-update":                "hub-admin:maintenance",
	"/api/v1/admin/maintenance/releases":                   "hub-admin:maintenance",
	"GET /api/v1/cli-releases/manifest":                    "authenticated:cli-releases",
	"GET /api/v1/cli-releases/{tag}/SHA256SUMS":            "authenticated:cli-releases",
	"GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}":    "authenticated:cli-releases",
	"GET /api/v1/admin/maintenance/cli-releases":           "hub-admin:maintenance",
	"PUT /api/v1/admin/maintenance/cli-releases/config":    "hub-admin:maintenance",
	"POST /api/v1/admin/maintenance/cli-releases/mirror":   "hub-admin:maintenance",
	"POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}": "hub-admin:maintenance",
	"DELETE /api/v1/admin/maintenance/cli-releases/{tag}":                  "hub-admin:maintenance",
	"/api/v1/admin/scheduler":                                              "hub-admin:scheduler",
	"/api/v1/admin/allow-list":                                             "hub-admin:allow-list",
	"/api/v1/admin/allow-list/":                                            "hub-admin:allow-list",
	"/api/v1/admin/federated-workloads":                                    "hub-admin:server-config",
	"/api/v1/admin/federated-workloads/":                                   "hub-admin:server-config",
	"/api/v1/admin/users/invite/bulk":                                      "hub-admin:invite",
	"/api/v1/admin/users/invite":                                           "hub-admin:invite",
	"/api/v1/admin/users/{userId}/identities":                              "hub-admin:users",
	"/api/v1/admin/users/{userId}/identities/{id}":                         "hub-admin:users",
	"/api/v1/admin/users/merge/preview":                                    "hub-admin:users",
	"/api/v1/admin/users/merge/commit":                                     "hub-admin:users",
	"/api/v1/admin/users/merges":                                           "hub-admin:users",
	"/api/v1/admin/invites":                                                "hub-admin:invite",
	"/api/v1/admin/invites/":                                               "hub-admin:invite",
	"/api/v1/admin/server-config/schema":                                   "hub-admin:server-config",
	"/api/v1/admin/server-config/sections/":                                "hub-admin:server-config",
	"/api/v1/admin/server-config":                                          "hub-admin:server-config",
	"/api/v1/admin/project-defaults":                                       "hub-admin:project-defaults",
	"/api/v1/admin/agents/reset-auth-all":                                  "hub-admin:agent-reset",
	"/api/v1/admin/conduit/grant-keys/rotate":                              "hub-admin:conduit-grant-keys",
	"/api/v1/admin/conduit/grant-keys/revoke":                              "hub-admin:conduit-grant-keys",
	"/api/v1/admin/gcp-quota":                                              "hub-admin:gcp-quota",
	"/api/v1/admin/delegation-adoption":                                    "hub-admin:delegation-adoption",
	"/api/v1/admin/delegation-adoption/previews":                           "hub-admin:delegation-adoption",
	"/api/v1/admin/delegation-adoption/commits":                            "hub-admin:delegation-adoption",
	"/api/v1/admin/keys/status":                                            "hub-admin:key-status",
	"/api/v1/admin/lifecycle-hooks":                                        "hub-admin:lifecycle-hook",
	"/api/v1/admin/lifecycle-hooks/":                                       "hub-admin:lifecycle-hook",
	"/api/v1/admin/validate-resources":                                     "hub-admin:resource-validation",
	"/api/v1/admin/integrations":                                           "hub-admin:integration",
	"/api/v1/admin/integrations/teams/manifest":                            "hub-admin:integration",
	"/api/v1/admin/integrations/":                                          "hub-admin:integration",
	"/api/v1/admin/diagnostics/logs/stream":                                "hub-admin:diagnostics",
	"/api/v1/admin/diagnostics/logs":                                       "hub-admin:diagnostics",
	"/api/v1/admin/health/summary":                                         "hub-admin:health",
	"/api/v1/admin/orphaned-agents":                                        "hub-admin:health",
	"/api/v1/admin/runtime-orphans":                                        "hub-admin:health",
	"/api/v1/admin/messaging":                                              "hub-admin:messaging",
	"/api/v1/admin/experiments":                                            "hub-admin:experiments",
	"/api/v1/admin/profiling":                                              "hub-admin:profiling",
	"/api/v1/admin/branding/normalize-asset":                               "hub-admin:branding-normalize-asset",
	"GET /api/v1/admin/branding/harness-icons":                             "hub-admin:branding-harness-icons",
	"GET /api/v1/admin/branding/harness-icons/{key}":                       "hub-admin:branding-harness-icons",
	"PUT /api/v1/admin/branding/harness-icons/{key}":                       "hub-admin:branding-harness-icons",
	"DELETE /api/v1/admin/branding/harness-icons/{key}":                    "hub-admin:branding-harness-icons",
	"/api/v1/admin/chat-retention":                                         "hub-admin:chat-retention",
	"/api/v1/admin/decision-retention":                                     "hub-admin:decision-retention",
	"/api/v1/admin/system-one/adapters":                                    "hub-admin:system-one",
	"/api/v1/admin/system-one/instances":                                   "hub-admin:system-one",
	"/api/v1/admin/system-one/instances/":                                  "hub-admin:system-one",
	"/api/v1/admin/messaging/divergence":                                   "hub-admin:diagnostics",
	"/api/v1/metrics/":                                                     "hub-admin:metrics-dashboard",
	"/api/v1/admin/metrics-dashboard":                                      "hub-admin:metrics-dashboard",
	"/api/v1/notifications":                                                "authenticated:notifications",
	"/api/v1/notifications/":                                               "authenticated:notifications",
	"/api/v1/messages":                                                     "authenticated:messages",
	"/api/v1/messages/":                                                    "authenticated:messages",
	"/api/v1/message-channels":                                             "authenticated:messages",
	"/api/v1/chat/prefs":                                                   "policy:chat",
	"/api/v1/chat/spaces":                                                  "policy:chat",
	"/api/v1/chat/spaces/":                                                 "policy:chat",
	"/api/v1/chat/conversations/":                                          "policy:chat",
	"/api/v1/chat/topics/":                                                 "policy:chat",
	"/api/v1/chat/dms":                                                     "policy:chat",
	"/api/v1/chat/unread-count":                                            "policy:chat",
	"/api/v1/chat/user-prefs":                                              "authenticated:chat-prefs",
	"/api/v1/chat/presence":                                                "authenticated:chat-presence",
	"/api/v1/chat/search":                                                  "policy:chat",
	"/api/v1/chat/stars":                                                   "policy:chat",
	"/api/v1/chat/stars/":                                                  "policy:chat",
	"/api/v1/chat/starred-conversations":                                   "policy:chat",
	"/api/v1/chat/attachments":                                             "policy:chat-attachment",
	"/api/v1/chat/attachments/":                                            "policy:chat-attachment",
	"/api/v1/decisions/":                                                   "policy:chat",
	"/api/v1/decision-prompts/":                                            "policy:chat",
	"/api/v1/secret-requests/":                                             "policy:agent",
	"/api/v1/command-requests/":                                            "policy:agent",
	"/api/v1/runtime-brokers/connect":                                      "broker-hmac:control-channel",
	"/api/v1/attachment-deliveries/":                                       "broker-hmac:attachment-delivery",
	"/api/v1/apps/snapshots/":                                              "broker-hmac:app-snapshot",
	"/api/v1/agent/gcp-token":                                              "agent-token:gcp-token",
	"/api/v1/agent/gcp-identity-token":                                     "agent-token:gcp-token",
	"/api/v1/settings/public":                                              "public:settings",
	"GET /api/v1/test-infra/status":                                        "public:test-infra",
	"POST /api/v1/csp-reports":                                             "public:csp-reports",
	"GET /api/v1/github-app":                                               "hub-admin:github-app",
	"PUT /api/v1/github-app":                                               "hub-admin:github-app",
	"GET /api/v1/github-app/installations":                                 "hub-admin:github-app",
	"POST /api/v1/github-app/installations":                                "hub-admin:github-app",
	"GET /api/v1/github-app/installations/":                                "hub-admin:github-app",
	"PUT /api/v1/github-app/installations/":                                "hub-admin:github-app",
	"DELETE /api/v1/github-app/installations/":                             "hub-admin:github-app",
	"POST /api/v1/github-app/installations/discover":                       "hub-admin:github-app",
	"POST /api/v1/github-app/sync-permissions":                             "hub-admin:github-app",
	"GET /api/v1/github-app/repo-routing":                                  "hub-admin:github-app",
	"PUT /api/v1/github-app/repo-routing/{owner}/{repo}":                   "hub-admin:github-app",
	"DELETE /api/v1/github-app/repo-routing/{owner}/{repo}":                "hub-admin:github-app",
	"GET /api/v1/jira":                                                     "hub-admin:jira",
	"PUT /api/v1/jira":                                                     "hub-admin:jira",
	"DELETE /api/v1/jira":                                                  "hub-admin:jira",
	"POST /api/v1/jira/webhook-secret/rotate":                              "hub-admin:jira",
	"GET /api/v1/jira/links":                                               "hub-admin:jira",
	"GET /api/v1/jira/service-accounts":                                    "hub-admin:jira",
	"POST /api/v1/jira/service-accounts":                                   "hub-admin:jira",
	"PUT /api/v1/jira/service-accounts/{id}":                               "hub-admin:jira",
	"DELETE /api/v1/jira/service-accounts/{id}":                            "hub-admin:jira",
	"POST /api/v1/jira/service-accounts/{id}/verify":                       "hub-admin:jira",
	"GET /api/v1/admin/scim/config":                                        "hub-admin:scim",
	"PUT /api/v1/admin/scim/config":                                        "hub-admin:scim",
	"GET /api/v1/admin/voice":                                              "hub-admin:config",
	"PUT /api/v1/admin/voice":                                              "hub-admin:config",
	"DELETE /api/v1/admin/voice":                                           "hub-admin:config",
	"GET /api/v1/admin/voice/voices":                                       "hub-admin:config",
	"POST /api/v1/admin/voice/voices/refresh":                              "hub-admin:config",
	"GET /api/v1/admin/scim/tokens":                                        "hub-admin:scim",
	"POST /api/v1/admin/scim/tokens":                                       "hub-admin:scim",
	"POST /api/v1/admin/scim/tokens/{id}/revoke":                           "hub-admin:scim",
	"DELETE /api/v1/admin/scim/tokens/{id}":                                "hub-admin:scim",
	"GET /scim/v2/ServiceProviderConfig":                                   "scim:discovery",
	"GET /scim/v2/ResourceTypes":                                           "scim:discovery",
	"GET /scim/v2/ResourceTypes/{id}":                                      "scim:discovery",
	"GET /scim/v2/Schemas":                                                 "scim:discovery",
	"GET /scim/v2/Schemas/{id}":                                            "scim:discovery",
	"GET /scim/v2/Users":                                                   "scim:users",
	"POST /scim/v2/Users":                                                  "scim:users",
	"GET /scim/v2/Users/{id}":                                              "scim:users",
	"PUT /scim/v2/Users/{id}":                                              "scim:users",
	"PATCH /scim/v2/Users/{id}":                                            "scim:users",
	"DELETE /scim/v2/Users/{id}":                                           "scim:users",
	"GET /scim/v2/Groups":                                                  "scim:groups",
	"POST /scim/v2/Groups":                                                 "scim:groups",
	"GET /scim/v2/Groups/{id}":                                             "scim:groups",
	"PUT /scim/v2/Groups/{id}":                                             "scim:groups",
	"PATCH /scim/v2/Groups/{id}":                                           "scim:groups",
	"DELETE /scim/v2/Groups/{id}":                                          "scim:groups",
	"GET /api/v1/trigger-presets":                                          "authenticated:trigger-presets",
	"POST /api/v1/trigger-presets/compile":                                 "authenticated:trigger-presets",
	"GET /api/v1/message-policy-presets":                                   "authenticated:message-policy-presets",
	"POST /api/v1/test-identities":                                         "hub-admin:test-identity",
	"GET /api/v1/test-identities":                                          "hub-admin:test-identity",
	"POST /api/v1/test-identities/{id}/token":                              "hub-admin:test-identity",
	"DELETE /api/v1/test-identities/{id}":                                  "hub-admin:test-identity",
	"POST /api/v1/test-identities/cleanup":                                 "hub-admin:test-identity",
	"GET /api/v1/test-identities/provenance":                               "hub-admin:test-identity",
	"POST /api/v1/test-identities/admin":                                   "hub-admin:test-identity",
	"POST /api/v1/test-identities/admin/revoke-all":                        "hub-admin:test-identity",
	"GET /api/v1/test-identities/admin/{id}/residue":                       "hub-admin:test-identity",
	"POST /api/v1/test-identity-delegations":                               "hub-admin:test-identity",
	"GET /api/v1/test-identity-delegations":                                "hub-admin:test-identity",
	"DELETE /api/v1/test-identity-delegations/{id}":                        "hub-admin:test-identity",
	"/api/v1/telegram/link":                                                "authenticated:account-link",
	"/api/v1/telegram/link/verify":                                         "authenticated:account-link",
	"/api/v1/telegram/link/status":                                         "authenticated:account-link",
	"/api/v1/discord/link":                                                 "authenticated:account-link",
	"/api/v1/discord/link/verify":                                          "authenticated:account-link",
	"/api/v1/discord/link/status":                                          "authenticated:account-link",
	"/api/v1/teams/link":                                                   "authenticated:account-link",
	"/api/v1/teams/link/verify":                                            "authenticated:account-link",
	"/api/v1/teams/link/status":                                            "authenticated:account-link",
	"/api/v1/slack/link":                                                   "authenticated:account-link",
	"/api/v1/slack/link/verify":                                            "authenticated:account-link",
	"/api/v1/slack/link/status":                                            "authenticated:account-link",
	"/api/v1/resources/import":                                             "policy:resource-import",
	"/api/v1/resources/discover":                                           "policy:resource-import",
	"/api/v1/skills/discover-directory":                                    "policy:skill",
	"/api/v1/webhooks/github":                                              "webhook-signature:github",
	"/api/v1/webhooks/jira":                                                "webhook-signature:jira",
	"/api/v1/hooks/{id}":                                                   "webhook-signature:hooks",
	"/github-app/setup":                                                    "public:github-app",
	"/oauth/authorize":                                                     "public:mcp-oauth",
	"/api/v1/mcp-oauth/protected-resource-metadata":                        "public:mcp-oauth",
	"/api/v1/mcp-oauth/authorization-server-metadata":                      "public:mcp-oauth",
	"/api/v1/mcp-oauth/token":                                              "public:mcp-oauth",
	"/api/v1/mcp-oauth/register":                                           "public:mcp-oauth",
	"/api/v1/mcp-oauth/revoke":                                             "public:mcp-oauth",
	"/api/v1/oauth/consent/{id}":                                           "authenticated:mcp-oauth",
	"/api/v1/users/me/oauth-grants":                                        "authenticated:mcp-oauth",
	"/api/v1/users/me/oauth-grants/{id}":                                   "authenticated:mcp-oauth",
	"/api/v1/mcp/connection-info":                                          "authenticated:mcp-oauth",
	"/api/v1/users/me/identities":                                          "authenticated:self",
	"/api/v1/users/me/identities/link/start":                               "authenticated:self",
	"/api/v1/users/me/identities/{id}/primary":                             "authenticated:self",
	"/api/v1/users/me/identities/{id}":                                     "authenticated:self",
	"/api/v1/users/me/merge/start":                                         "authenticated:self",
	"/api/v1/users/me/merge/preview":                                       "authenticated:self",
	"/api/v1/users/me/merge/commit":                                        "authenticated:self",
	"/api/v1/system/identity":                                              "workstation:system",
	"/api/v1/system/status":                                                "workstation:system",
	"/api/v1/system/check":                                                 "workstation:system",
	"/api/v1/system/runtime":                                               "workstation:system",
	"/api/v1/system/init":                                                  "workstation:system",
	"/api/v1/system/images/pull":                                           "workstation:system",
	"/api/v1/system/images/build":                                          "workstation:system",
	"/api/v1/system/apple-dns":                                             "workstation:system",
	"/api/v1/system/registry":                                              "workstation:system",
	"/api/v1/system/workstation-settings":                                  "workstation:system",
	"/api/v1/system/welcome/preview":                                       "workstation:system",
	"/api/v1/system/welcome/install":                                       "workstation:system",
	"/api/v1/system/welcome/skip":                                          "workstation:system",
	"GET /.well-known/openid-configuration":                                "public:oidc",
	"GET /.well-known/jwks.json":                                           "public:oidc",
	"POST /api/v1/agent/identity-token":                                    "agent-token:identity-token",
	"POST /api/v1/agent/secrets":                                           "agent-token:agent-secrets",
	"GET /api/v1/agent/hub":                                                "agent-token:agent-hub-info",
	"/api/v1/agent/decisions":                                              "agent-token:agent-decisions",
	"/api/v1/agent/decisions/":                                             "agent-token:agent-decisions",
	"/api/v1/agent/secret-requests":                                        "agent-token:agent-secret-requests",
	"/api/v1/agent/secret-requests/":                                       "agent-token:agent-secret-requests",
	"/api/v1/agent/command-requests":                                       "agent-token:agent-command-requests",
	"/api/v1/agent/command-requests/":                                      "agent-token:agent-command-requests",
	"/api/v1/conduit":                                                      "agent-token:conduit",
	"/api/v1/desktop-guest/redeem":                                         "public:desktop-guest",
	"/api/v1/desktop-guest/refresh":                                        "public:desktop-guest",
	"/api/v1/system/fs/list":                                               "workstation:filesystem",
	"/api/v1/system/fs/mkdir":                                              "workstation:filesystem",
	"/api/v1/system/fs/validate-path":                                      "workstation:filesystem",
	"/api/v1/authz/explain":                                                "authenticated:authz-explain",
	"/api/v1/admin/limits":                                                 "hub-admin:quota",
	"/api/v1/admin/limits/":                                                "hub-admin:quota",
	"/api/v1/admin/entitlements/":                                          "hub-admin:quota",
	"/api/v1/admin/quota-weights":                                          "hub-admin:quota",
	"/api/v1/admin/usage":                                                  "hub-admin:quota",
	"/api/v1/admin/usage/":                                                 "hub-admin:quota",
	"/api/v1/admin/pricing/overrides":                                      "hub-admin:pricing",
	"/api/v1/admin/pricing/overrides/":                                     "hub-admin:pricing",
	"/api/v1/admin/pricing/aliases":                                        "hub-admin:pricing",
	"/api/v1/admin/pricing/aliases/":                                       "hub-admin:pricing",
	"/api/v1/admin/pricing/catalog":                                        "hub-admin:pricing",
	"/api/v1/admin/pricing/quote":                                          "hub-admin:pricing",
	"/api/v1/admin/pricing/export":                                         "hub-admin:pricing",
	"/api/v1/admin/pricing/import":                                         "hub-admin:pricing",
	"GET /api/v1/avatars/catalog":                                          "authenticated:avatar-catalog",
	"GET /api/v1/avatars/packs/{id}/export":                                "authenticated:avatar-catalog",
	"GET /api/v1/admin/avatar-packs":                                       "hub-admin:avatar-packs",
	"POST /api/v1/admin/avatar-packs/stage":                                "hub-admin:avatar-packs",
	"POST /api/v1/admin/avatar-packs/install":                              "hub-admin:avatar-packs",
	"DELETE /api/v1/admin/avatar-packs/{id}":                               "hub-admin:avatar-packs",
	"GET /api/v1/admin/artifact-build-packs":                               "hub-admin:artifact-build-packs",
	"POST /api/v1/admin/artifact-build-packs/validate":                     "hub-admin:artifact-build-packs",
	"POST /api/v1/admin/artifact-build-packs/install":                      "hub-admin:artifact-build-packs",
	"POST /api/v1/admin/artifact-build-packs/{id}/{version}/retire":        "hub-admin:artifact-build-packs",
	"GET /api/v1/admin/artifact-build-packs/{id}/{version}/export":         "hub-admin:artifact-build-packs",
	"/api/v1/usage/me":                                                     "authenticated:quota-usage",
	"/api/v1/me/usage":                                                     "authenticated:token-usage",
	"/api/v1/me/usage/budgets":                                             "authenticated:token-budgets",
	"/api/v1/usage":                                                        "hub-admin:token-usage",
	"/api/v1/pending-secrets":                                              "authenticated:user-secret",
	"/api/v1/pending-secrets/":                                             "authenticated:user-secret",
	"/api/v1/presence":                                                     "authenticated:user-presence",
	"/api/v1/presence/offline":                                             "authenticated:user-presence",
	// Role management (PR-C1)
	"/api/v1/admin/roles":                 "hub-admin:role",
	"/api/v1/admin/roles/":                "hub-admin:role",
	"/api/v1/admin/role-bindings":         "hub-admin:role_binding",
	"/api/v1/admin/role-bindings/replace": "authenticated:role_binding",
	"/api/v1/admin/role-bindings/":        "authenticated:role_binding",
	"/api/v1/admin/permissions":           "hub-admin:role",

	// Access Constraints (AC1)
	"/api/v1/admin/access-constraints":                "hub-admin:access_constraint",
	"/api/v1/admin/access-constraints/":               "hub-admin:access_constraint",
	"GET /api/v1/admin/access-constraints/{id}/audit": "policy:audit",

	// Access Constraint Previews (B7)
	"/api/v1/admin/access-constraint-previews":  "hub-admin:access_constraint",
	"/api/v1/admin/access-constraint-previews/": "hub-admin:access_constraint",

	// Effective Access composition (user-admin-role-sync)
	"/api/v1/admin/effective-access":      "hub-admin:audit",
	"/api/v1/admin/effective-permissions": "hub-admin:role_binding",

	// Role import/export
	"/api/v1/admin/roles/export": "hub-admin:role",
	"/api/v1/admin/roles/import": "hub-admin:role",

	// Test identity web-login codes (ptone/scion#4240, WS1)
	"POST /api/v1/test-identities/{id}/web-login-code": "hub-admin:test-identity",
}

func TestConstraintAuditRoutePermissionClassification(t *testing.T) {
	const pattern = "GET /api/v1/admin/access-constraints/{id}/audit"

	if got := routePermissionClassifications[pattern]; got != "policy:audit" {
		t.Fatalf("permission classification for %s = %q, want %q", pattern, got, "policy:audit")
	}

	meta, ok := routeMetadataTable[pattern]
	if !ok {
		t.Fatalf("route metadata missing for %s", pattern)
	}
	if meta.Classification != RoutePolicy || meta.Permission != "hub.audit.read" {
		t.Fatalf("route metadata for %s = classification %q, permission %q; want %q and %q",
			pattern, meta.Classification, meta.Permission, RoutePolicy, "hub.audit.read")
	}
}

// TestRouteMetadataAgreesWithAuthzManifest ensures that:
//  1. No route in routeMetadataTable sets a Permission under a classification
//     that ignores Permission (such as RouteAuthenticated).
//  2. Every route classified as "admin" in routeAuthzManifest is classified as
//     RouteHubAdmin in routeMetadataTable, except for explicitly documented
//     inline-authorization routes.
func TestRouteMetadataAgreesWithAuthzManifest(t *testing.T) {
	// Routes intentionally listed as "admin" in routeAuthzManifest whose
	// routeMetadataTable classification is not RouteHubAdmin because
	// authorization is method-aware or returns a custom status (e.g. 404)
	// in the handler.
	adminManifestExemptions := map[string]RouteClassification{
		"/api/v1/admin/role-bindings":                     RouteAuthenticated,
		"/api/v1/admin/role-bindings/replace":             RouteAuthenticated,
		"/api/v1/admin/role-bindings/":                    RouteAuthenticated,
		"GET /api/v1/admin/access-constraints/{id}/audit": RoutePolicy,
	}

	var deadPerms []string
	for pattern, meta := range routeMetadataTable {
		if meta.Permission == "" {
			continue
		}
		switch meta.Classification {
		case RouteHubAdmin, RoutePolicy, RouteWorkstation:
			// Classification honors Permission.
		default:
			deadPerms = append(deadPerms, pattern+" (classification="+string(meta.Classification)+", permission="+meta.Permission+")")
		}
	}
	sort.Strings(deadPerms)
	if len(deadPerms) > 0 {
		t.Errorf("routes declare Permission under a classification that ignores it:\n%s", strings.Join(deadPerms, "\n"))
	}

	var mismatches []string
	for pattern, posture := range routeAuthzManifest {
		if posture != "admin" {
			continue
		}
		meta, ok := routeMetadataTable[pattern]
		if !ok {
			mismatches = append(mismatches, pattern+" (manifest=admin, missing from routeMetadataTable)")
			continue
		}
		if wantClass, exempt := adminManifestExemptions[pattern]; exempt {
			if meta.Classification != wantClass {
				mismatches = append(mismatches, pattern+" (exempted as "+string(wantClass)+", got "+string(meta.Classification)+")")
			}
			continue
		}
		if meta.Classification != RouteHubAdmin {
			mismatches = append(mismatches, pattern+" (manifest=admin, routeMetadataTable="+string(meta.Classification)+")")
		}
	}
	sort.Strings(mismatches)
	if len(mismatches) > 0 {
		t.Errorf("routeAuthzManifest \"admin\" routes disagree with routeMetadataTable:\n%s", strings.Join(mismatches, "\n"))
	}

	var staleExemptions []string
	for pattern := range adminManifestExemptions {
		if routeAuthzManifest[pattern] != "admin" {
			staleExemptions = append(staleExemptions, pattern+" (manifest="+routeAuthzManifest[pattern]+")")
		}
	}
	sort.Strings(staleExemptions)
	if len(staleExemptions) > 0 {
		t.Errorf("stale adminManifestExemptions entries:\n%s", strings.Join(staleExemptions, "\n"))
	}
}

func TestRegisteredRoutesHavePermissionClassification(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("read server.go: %v", err)
	}

	re := regexp.MustCompile(`s\.mux\.Handle(?:Func)?\("([^"]+)"`)
	matches := re.FindAllStringSubmatch(string(source), -1)
	if len(matches) == 0 {
		t.Fatal("no registered routes found in server.go")
	}

	registered := make(map[string]bool, len(matches))
	for _, match := range matches {
		registered[match[1]] = true
	}

	var missing []string
	for route := range registered {
		if routePermissionClassifications[route] == "" {
			missing = append(missing, route)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("registered routes missing permission classification: %v", missing)
	}

	var stale []string
	for route := range routePermissionClassifications {
		if !registered[route] {
			stale = append(stale, route)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Fatalf("permission classifications for unregistered routes: %v", stale)
	}
}

func TestRegisteredRoutesHaveRouteMetadata(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("read server.go: %v", err)
	}

	re := regexp.MustCompile(`s\.mux\.Handle(?:Func)?\("([^"]+)"`)
	matches := re.FindAllStringSubmatch(string(source), -1)
	if len(matches) == 0 {
		t.Fatal("no registered routes found in server.go")
	}

	registered := make(map[string]bool, len(matches))
	for _, match := range matches {
		registered[match[1]] = true
	}

	var missing []string
	for route := range registered {
		meta, ok := routeMetadataTable[route]
		if !ok {
			missing = append(missing, route)
			continue
		}
		if meta.Classification == "" {
			missing = append(missing, route+" (empty classification)")
		}
		if meta.RouteID == "" {
			missing = append(missing, route+" (empty routeID)")
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("registered routes missing route metadata: %v", missing)
	}

	var stale []string
	for route := range routeMetadataTable {
		if !registered[route] {
			stale = append(stale, route)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Fatalf("route metadata for unregistered routes: %v", stale)
	}
}

// TestUnauthenticatedEndpointsAgreeWithRouteMetadata guards against the
// middleware/route-guard contradiction where isUnauthenticatedEndpoint skips
// UnifiedAuthMiddleware (leaving no identity in context) while routeMetadataTable
// classifies the same route as requiring an identity attached by middleware.
func TestUnauthenticatedEndpointsAgreeWithRouteMetadata(t *testing.T) {
	var conflicts []string
	for pattern, meta := range routeMetadataTable {
		path := pattern
		if _, p, ok := strings.Cut(pattern, " "); ok {
			path = p
		}
		if !isUnauthenticatedEndpoint(path) {
			continue
		}
		switch meta.Classification {
		case RoutePublic, RouteBrokerHMAC, RouteWebhook:
			// Pass-through in routeGuard; handler performs its own auth or none.
		default:
			conflicts = append(conflicts, pattern+" (isUnauthenticatedEndpoint=true, routeMetadataTable="+string(meta.Classification)+")")
		}
	}
	sort.Strings(conflicts)
	if len(conflicts) > 0 {
		t.Fatalf("routes skipped by UnifiedAuthMiddleware disagree with routeMetadataTable:\n%s", strings.Join(conflicts, "\n"))
	}
}

func TestRouteMetadataPermissionsAreValid(t *testing.T) {
	// Build set of valid permission IDs from the registry.
	validPermissions := make(map[string]bool)
	for _, perm := range permissions.Registry {
		validPermissions[perm.ID] = true
	}

	var invalid []string
	for pattern, meta := range routeMetadataTable {
		if meta.Classification != RoutePolicy {
			continue
		}
		if meta.Permission == "" {
			invalid = append(invalid, pattern+": empty permission")
			continue
		}
		if !validPermissions[meta.Permission] {
			invalid = append(invalid, pattern+": unknown permission "+meta.Permission)
		}
		if meta.Resource == "" {
			invalid = append(invalid, pattern+": empty resource")
		}
		if meta.Action == "" {
			invalid = append(invalid, pattern+": empty action")
		}
	}
	sort.Strings(invalid)
	if len(invalid) > 0 {
		t.Fatalf("invalid route metadata permissions:\n%s", strings.Join(invalid, "\n"))
	}
}

func TestRouteGuardsDenyUnauthorized(t *testing.T) {
	srv := &Server{config: DefaultServerConfig(), mux: http.NewServeMux()}
	srv.registerRoutes()

	// Test representative routes from each classification.
	tests := []struct {
		name           string
		route          string
		classification RouteClassification
		identity       Identity
		wantStatus     int
	}{
		// RouteAuthenticated: no identity → 401
		{
			name:           "authenticated route denies unauthenticated",
			route:          "/api/v1/auth/me",
			classification: RouteAuthenticated,
			identity:       nil,
			wantStatus:     http.StatusUnauthorized,
		},
		// RouteHubAdmin: every hub-admin route declares a Permission, and this
		// server has no authorization service, so the guard refuses with 500
		// for every caller. Non-admin (403) and unauthenticated (401) denials
		// through Decide are tested with a full server in
		// TestRouteGuardPermissionBasedPath and TestRouteGuardOpsPermissions.
		{
			name:           "hub-admin route refuses non-admin without authz service",
			route:          "/api/v1/admin/allow-list",
			classification: RouteHubAdmin,
			identity:       NewAuthenticatedUser("user-1", "user@example.com", "User", "member", "api"),
			wantStatus:     http.StatusInternalServerError,
		},
		{
			name:           "hub-admin route refuses admin without authz service",
			route:          "/api/v1/admin/allow-list",
			classification: RouteHubAdmin,
			identity:       NewAuthenticatedUser("admin-1", "admin@example.com", "Admin", "admin", "api"),
			wantStatus:     http.StatusInternalServerError,
		},
		{
			name:           "hub-admin route refuses unauthenticated without authz service",
			route:          "/api/v1/admin/allow-list",
			classification: RouteHubAdmin,
			identity:       nil,
			wantStatus:     http.StatusInternalServerError,
		},
		// RouteAgentToken: no identity → 401
		{
			name:           "agent-token route denies unauthenticated",
			route:          "/api/v1/agent/gcp-token",
			classification: RouteAgentToken,
			identity:       nil,
			wantStatus:     http.StatusUnauthorized,
		},
		// RouteSCIM: no SCIM token in context → 401 (even if a user identity is present)
		{
			name:           "scim route denies unauthenticated",
			route:          "/scim/v2/Users",
			classification: RouteSCIM,
			identity:       nil,
			wantStatus:     http.StatusUnauthorized,
		},
		{
			name:           "scim route denies non-SCIM user identity",
			route:          "/scim/v2/Users",
			classification: RouteSCIM,
			identity:       NewAuthenticatedUser("admin-1", "admin@example.com", "Admin", "admin", "api"),
			wantStatus:     http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.identity != nil {
				ctx = contextWithIdentity(ctx, tt.identity)
			}
			ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()

			req := httptest.NewRequest(http.MethodGet, tt.route, nil)
			req = req.WithContext(ctx)
			rr := httptest.NewRecorder()

			srv.mux.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Fatalf("route %s returned %d, want %d: %s", tt.route, rr.Code, tt.wantStatus, rr.Body.String())
			}
		})
	}
}

// allHubAdminRoutes returns all routes classified as hub-admin, sorted.
func allHubAdminRoutes() []string {
	routes := make([]string, 0)
	for route, classification := range routePermissionClassifications {
		if strings.HasPrefix(classification, "hub-admin:") {
			routes = append(routes, route)
		}
	}
	sort.Strings(routes)
	return routes
}

func TestHubAdminRoutesRejectScopedAdminUAT(t *testing.T) {
	srv := &Server{config: DefaultServerConfig(), mux: http.NewServeMux(), authzService: NewAuthzService(nil, nil)}
	// The test identity routes answer 404 before their guard while the
	// feature is off; turn it on so this checks the guard itself.
	srv.testIdentities.enabled = true
	// Likewise the admin-kind test identity routes and the test admin gate.
	srv.testAdminGate = testAdminGate{hubAdmin: true}
	srv.registerRoutes()

	admin := NewAuthenticatedUser("admin-uat", "admin-uat@example.com", "Admin UAT", "admin", "api")
	scopedAdmin := NewScopedUserIdentity(admin, "project-1", []string{"agent:create", "project:read", "policy:manage"})

	routes := allHubAdminRoutes()

	for _, route := range routes {
		t.Run(route, func(t *testing.T) {
			// A permission route admits a token only through its catalog
			// disposition: an operation on a hub resource route admits the
			// hub boundary only, so this project token is outside it.
			if meta, ok := routeMetadataTable[route]; ok && meta.Permission != "" && meta.Resource == permissions.ResourceHub {
				for _, spec := range hubAdminRouteCatalogOperations(route) {
					if !spec.Bearer.Kind.AdmitsToken() {
						continue
					}
					for _, b := range spec.Bearer.Boundaries {
						if b == authzop.BearerBoundaryProject {
							t.Errorf("%s admits a project token on hub resource route %s", spec.ID, route)
						}
					}
				}
			}

			method, path, body := scopedAdminUATRouteRequest(route)
			ctx, cancel := context.WithTimeout(contextWithIdentity(context.Background(), scopedAdmin), 200*time.Millisecond)
			defer cancel()
			req := httptest.NewRequest(method, path, body)
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(ctx)
			rr := httptest.NewRecorder()

			srv.mux.ServeHTTP(rr, req)

			if rr.Code != http.StatusForbidden {
				t.Fatalf("scoped admin UAT to %s %s returned %d, want 403: %s", method, path, rr.Code, rr.Body.String())
			}
		})
	}
}

// hubAdminRouteCatalogOperations returns the catalog operations with an
// HTTP, SSE or WebSocket entry point on route; a route ending in "/" also
// matches every entry point below it, except entry points dispatched to a more
// specific registered mux route in routePermissionClassifications (for example
// /api/v1/metrics/session/ under /api/v1/metrics/).
func hubAdminRouteCatalogOperations(route string) []authzop.OperationSpec {
	var out []authzop.OperationSpec
	for _, spec := range authzop.Catalog {
		for _, ep := range spec.EntryPoints {
			switch ep.Kind {
			case authzop.EntryPointHTTPRoute, authzop.EntryPointSSE, authzop.EntryPointWebSocket:
			default:
				continue
			}
			if ep.Pattern == route || (strings.HasSuffix(route, "/") && strings.HasPrefix(ep.Pattern, route) && !entryPointClaimedByMoreSpecificRoute(route, ep.Pattern)) {
				out = append(out, spec)
				break
			}
		}
	}
	return out
}

// entryPointClaimedByMoreSpecificRoute reports whether pattern matches a
// longer registered mux route in routePermissionClassifications than route,
// mirroring http.ServeMux longest-prefix dispatch.
func entryPointClaimedByMoreSpecificRoute(route, pattern string) bool {
	for registered := range routePermissionClassifications {
		path := registered
		if i := strings.Index(path, " /"); i >= 0 {
			path = path[i+1:]
		}
		if len(path) <= len(route) {
			continue
		}
		if pattern == path || (strings.HasSuffix(path, "/") && strings.HasPrefix(pattern, path)) {
			return true
		}
	}
	return false
}

func scopedAdminUATRouteRequest(route string) (string, string, *bytes.Reader) {
	method := http.MethodGet
	path := route
	body := ""
	// A key registered with a method prefix ("DELETE /api/v1/...") names
	// its method.
	if i := strings.Index(route, " /"); i >= 0 {
		method, path = route[:i], route[i+1:]
	}

	switch route {
	case "/api/v1/admin/users/invite", "/api/v1/admin/users/invite/bulk",
		"/api/v1/admin/agents/reset-auth-all", "/api/v1/admin/maintenance/check-updates",
		"/api/v1/admin/maintenance/restart", "/api/v1/admin/delegation-adoption/previews",
		"/api/v1/admin/delegation-adoption/commits", "/api/v1/admin/conduit/grant-keys/rotate",
		"/api/v1/admin/conduit/grant-keys/revoke":
		method = http.MethodPost
	case "/api/v1/admin/server-config", "/api/v1/admin/project-defaults",
		"/api/v1/admin/messaging":
		method = http.MethodPut
		body = "{}"
	case "/api/v1/hub/settings/injected-skills":
		method = http.MethodPut
		body = `{"user_defined":[]}`
	case "/api/v1/admin/users/{userId}/identities/{id}":
		method = http.MethodDelete
	case "/api/v1/admin/users/merge/preview", "/api/v1/admin/users/merge/commit":
		method = http.MethodPost
		body = "{}"
	}

	if strings.HasSuffix(path, "/") {
		path += "scoped-admin-uat-test"
	}

	return method, path, bytes.NewReader([]byte(body))
}
