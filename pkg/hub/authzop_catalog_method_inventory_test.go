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

//go:build !no_sqlite

package hub

import (
	"context"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
)

// positiveCheckExclusions lists HTTP catalog entry points for which
// TestCatalogHTTPEntryPoints_LiveMethodCheck does not require "declared
// method + a real target must not 404/405". Each reason must be true and
// specific. This check is skipped only when dispatching the declared method
// for real would itself be the problem — a real external or host-level side
// effect — never merely because a fixture would be inconvenient. Because the
// side effect risk applies to any real dispatch of the declared method, not
// just the un-suffixed one, the suffix check is also skipped for every key
// here (logged with this same reason): both checks that send the declared
// method are skipped, and only the control check (which never sends it)
// still runs.
// TestLiveInventoryExclusionsNotStale asserts every key here still names a
// real, currently-declared catalog HTTP entry point.
var positiveCheckExclusions = map[liveInventoryKey]string{
	{OperationID: "broker.attachment.redeem", Method: "GET", Pattern: "/api/v1/attachment-deliveries/{token}"}:                                                 "handleAttachmentDelivery answers one uniform 404 to every refusal by design; a 200 needs a broker HMAC request and a capability the hub signed for that broker, which no fixture here has. TestDeliveryRedemption_UniformRefusal and the TestDeliveryRedemption_* tests redeem real capabilities through the route",
	{OperationID: "testidentity.admin.residue", Method: "GET", Pattern: "/api/v1/test-identities/admin/{id}/residue"}:                                          "handleTestAdminResidue answers 404 unless the test admin tier is on (testAdminGate404) and, past it, for an ID that is not an admin-kind test identity, current or past; no fixture here is one (the dev token cannot issue them). TestTestAdminA3_ResidueRoute and TestTestAdminA3_PurgeRemovesStampedOnly drive the route with a real identity",
	{OperationID: "artifact.grant.delete", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/grants/{grantId}"}:                                               "handleDeleteGrant (pkg/artifacts/grants.go) answers 404 for a grant id that is not a canonical id before it looks at the artifact, and the fixture artifact has no grant to remove; TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded removes a real grant through the route",
	{OperationID: "artifact.link.revoke", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/links/{linkId}"}:                                                  "handleRevokeLink (pkg/artifacts/links.go) answers 404 for a link id that is not a canonical id before it looks at the artifact, and the fixture artifact has no link to revoke; TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded revokes a real link through the route",
	{OperationID: "artifact.link.reveal", Method: "POST", Pattern: "/api/v1/artifacts/{id}/links/{linkId}/reveal"}:                                             "handleRevealLink (pkg/artifacts/links.go) answers 404 for a link id that is not a canonical id before it looks at the artifact, and the fixture artifact has no link to reveal; TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded reveals a real link through the route",
	{OperationID: "artifact.link.extend", Method: "POST", Pattern: "/api/v1/artifacts/{id}/links/{linkId}/extend"}:                                             "handleExtendLink (pkg/artifacts/links.go) answers 404 for a link id that is not a canonical id before it looks at the artifact, and the fixture artifact has no link to extend; TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded extends a real link through the route",
	{OperationID: "artifact.delete", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}"}:                                                                      "handleDeleteArtifact (pkg/artifacts/retire.go) deletes the fixture artifact for the dev token, its owner, and later entries read that artifact; TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded and TestArtifactDeleteOfOrphanOnRoutes delete real artifacts through the route",
	{OperationID: "artifact.review.request.dismiss", Method: "POST", Pattern: "/api/v1/artifacts/{id}/review-request/dismiss"}:                                 "handleDismissReviewRequest (pkg/artifacts/review_requests.go) answers 404 when the caller has no open review request on the artifact (the dev caller owns the fixture artifact and has no open request; unsupported methods still get 405, so the control check runs); TestArtifactsReviewRequestsOnRoutes drives the route with a real open request",
	{OperationID: "artifact.review.request.withdraw", Method: "POST", Pattern: "/api/v1/artifacts/{id}/review-requests/{rid}/withdraw"}:                        "handleWithdrawReviewRequest (pkg/artifacts/review_requests.go) answers 404 when the request id does not exist on the fixture artifact (unsupported methods still get 405, so the control check runs); TestArtifactsReviewRequestsOnRoutes drives the route with a real open request",
	{OperationID: "inbox.conversation.participant.add", Method: "POST", Pattern: "/api/v1/conversations/{id}/participants"}:                                    "handleAddParticipant answers a caller who is not a participant exactly as an unknown conversation (404); this test calls with the dev token, whose principal kind is \"dev\", and conversation participants are users or agents only, so no fixture can make the caller a participant; TestConversationAddParticipant_RequiresProjectReadAndMemberPrincipals and the TestConversationAddParticipant_* tests drive the route with real participants",
	{OperationID: "inbox.conversation.participant.remove", Method: "DELETE", Pattern: "/api/v1/conversations/{id}/participants/{principalKind}/{principalId}"}: "handleRemoveParticipant requires a human user who is an active participant (non-participants get 404 Conversation); this test calls with the dev token, whose principal kind is \"dev\" and cannot be a conversation participant; TestConversationRemoveParticipant_AuthzMatrix drives the route with real participants",
	{OperationID: "hub.maintenance.execute", Method: "POST", Pattern: "/api/v1/admin/maintenance/restart"}:                                                     "handleAdminRestart (admin_maintenance.go) restarts the hub: through the update installer (a SIGTERM to this process on the symlink layout), or, with no supported installer as in this test server, a real `sudo systemctl restart` subprocess; nothing before it short-circuits for a fake or real target, so there is no safe way to dispatch the declared method. TestHandleAdminRestart_Installer drives it with a fake installer",
	{OperationID: "hub.maintenance.execute", Method: "POST", Pattern: "/api/v1/admin/maintenance/check-updates"}:                                               "handleCheckForUpdates (admin_maintenance.go:662-690) calls the GitHub release channel when MaintenanceConfig.DeploymentTier == \"binary\"; excluded so this test cannot depend on, or accidentally call out based on, server config",
	{OperationID: "project.membership.leave", Method: "POST", Pattern: "/api/v1/projects/{id}/leave"}:                                                          "handleProjectLeave (handlers_project_leave.go) removes the caller's own direct project bindings: a live POST by a member mutates state, and the dev token's caller holds no direct binding in the fixture project, so the route answers it with the same 404 as a missing project by design (no existence oracle); unsupported methods still get 405, so the control check runs. TestProjectLeave_MemberLeaves and the TestProjectLeave_* tests drive it with real members",
	{OperationID: "agent.hold.lift", Method: "POST", Pattern: "/api/v1/agents/{id}/hold/lift"}:                                                                 "handleAgentHoldLift (agent_hold_lift.go) clears an agent's holds and writes an audit record: a live POST mutates state, so it is not dispatched against a real target here; TestAgentHoldLift drives it against a real held agent",
	{OperationID: "agent.mounts.acknowledge", Method: "POST", Pattern: "/api/v1/agents/{id}/acknowledge-mounts"}:                                               "handleAgentAcknowledgeMounts (agent_acknowledge_mounts.go) dispatches a live bind-mount check and acknowledgement to the Runtime Broker and writes an audit record: a live POST mutates state, so it is not dispatched against a real target here; TestAgentAcknowledgeMounts drives it against a real agent",
	{OperationID: "chat.attachment.download.project", Method: "GET", Pattern: "/api/v1/chat/attachments/{id}"}:                                                 "handleAttachmentDownload answers every id it cannot serve exactly like an unknown id (ptone/scion#4595): with the artifact service configured and no attachment storage backend in testServer, the placeholder id gets that 404 before any lookup; TestAttachmentArtifacts_NoLegacyStoreAnswersNotFound pins that answer, and the attachment tests read real attachments through the route",
	{OperationID: "project.conversation.gcsobject.read", Method: "GET", Pattern: "/api/v1/gcs/object"}:                                                         "HandleGCSObject (pkg/hub/gcp/gcs_link.go) answers the same 404 to every caller while no token generator is configured, which is the case in this test server; TestGCSObjectToken_ProjectGroupNeedsProjectRead and the TestGCSLink_* tests wire a token generator and drive the route",
	{OperationID: "chat.decision.read", Method: "GET", Pattern: "/api/v1/decisions/{rowId}"}:                                                                   "handleDecisionRoutes (decisions_answer.go) answers 404 while the web.decisions experiment is off, which is the case in this test server; TestDecisionGet_ReadAccess drives GET with it on",
	{OperationID: "chat.decisionprompt.answer", Method: "POST", Pattern: "/api/v1/decision-prompts/{messageId}/answers"}:                                       "handleDecisionPromptRoutes (decisions_batch.go) answers 404 while the web.decisions experiment is off, which is the case in this test server; TestDecisionSetAnswer_RecordsAndDeliversOneResponse drives POST with it on",
	{OperationID: "chat.decision.answer", Method: "POST", Pattern: "/api/v1/decisions/{rowId}/answer"}:                                                         "handleDecisionRoutes (decisions_answer.go) answers 404 while the web.decisions experiment is off, which is the case in this test server; TestDecisionAnswer_Authorization drives POST with it on",
	{OperationID: "chat.projectdecisions.list", Method: "GET", Pattern: "/api/v1/projects/{id}/decisions"}:                                                     "handleProjectDecisions (decisions_project.go) answers 404 while the web.decisions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestProjectDecisions_TokenAndCallerAuthz enables it and drives GET",
	{OperationID: "chat.projectdecisions.suggestions", Method: "GET", Pattern: "/api/v1/projects/{id}/decisions/suggestions"}:                                  "handleProjectDecisionSuggestions (decisions_suggestions.go) answers 404 while web.decisions is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestProjectDecisionSuggestions_AuthzScopeAndExperiments enables web.decisions and drives GET",
	{OperationID: "chat.userdecisions.list", Method: "GET", Pattern: "/api/v1/users/me/decisions"}:                                                             "handleUserMeDecisions (decisions_profile.go) answers 404 while the web.decisions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestUserMeDecisions_TokenAndCallerAuthz enables it and drives GET",
	{OperationID: "chat.userdecisions.suggestions", Method: "GET", Pattern: "/api/v1/users/me/decisions/suggestions"}:                                          "handleUserMeDecisionSuggestions (decisions_suggestions.go) answers 404 while web.decisions is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestUserMeDecisionSuggestions_AuthzScopeAndValidation enables web.decisions and drives GET",
	{OperationID: "chat.usercommandrequests.list", Method: "GET", Pattern: "/api/v1/users/me/command-requests"}:                                                "handleUserMeActionInbox (action_inbox.go) answers 404 while the hub.command_requests experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestUserMeCommandRequests_AuthorizationAndScope enables it and drives GET",
	{OperationID: "chat.conversation.decisions.topic", Method: "GET", Pattern: "/api/v1/chat/conversations/{id}/decisions"}:                                    "handleConversationDecisions (decisions_conversation.go) answers 404 while the web.decisions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestConversationDecisions_Authz enables it and drives GET",
	{OperationID: "chat.conversation.decisions.dm", Method: "GET", Pattern: "/api/v1/chat/conversations/{id}/decisions"}:                                       "handleConversationDecisions (decisions_conversation.go) answers 404 while the web.decisions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestConversationDecisions_Authz enables it and drives GET",
	{OperationID: "inbox.summary.read", Method: "GET", Pattern: "/api/v1/users/me/inbox/summary"}:                                                              "handleUserMeInboxSummary (inbox_summary.go) answers 404 while the web.inbox_dashboard experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestUserMeInboxSummary_AuthAndValidation enables it and drives GET",
	{OperationID: "user.execcontainer", Method: "GET", Pattern: "/api/v1/users/me/exec-container"}:                                                             "handleUserMeExecContainer (handlers_user_exec_container.go) answers 404 to GET while hub.exec_containers is off, which is the case in this test server (DELETE stays ungated and unsupported methods still get 405, so the control check runs); TestExecContainer_AC3_ExperimentFlagOff and TestExecContainer_AC5_StateResolution enable it and drive GET",
	{OperationID: "user.execcontainer", Method: "PUT", Pattern: "/api/v1/users/me/exec-container"}:                                                             "handleUserMeExecContainer (handlers_user_exec_container.go) answers 404 to PUT while hub.exec_containers is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestExecContainer_AC4_Uniform422AndAttachEligibility enables it and drives PUT",
	{OperationID: "broker.agent.deliver", Method: "POST", Pattern: "/api/v1/runtime-brokers/{id}/agents/{agentId}/deliver"}:                                    "handleBrokerAgentDeliver (conduit_deliver.go) answers 404 while conduitRoutable() is false (no conduit router is wired in this test server; unsupported methods still get 405, so the control check runs); TestBrokerAgentDeliver_Authorization wires a relay and drives the route",
	{OperationID: "broker.agent.deliverappreference", Method: "POST", Pattern: "/api/v1/runtime-brokers/{id}/agents/{agentId}/deliver-app-reference"}:          "handleBrokerAgentDeliverAppReference (deps_artifactapps.go) answers 404 while hub.artifacts_apps or conduitRoutable() is false (unsupported methods still get 405, so the control check runs)",
	{OperationID: "inbox.conversation.delete", Method: "DELETE", Pattern: "/api/v1/conversations/{id}"}:                                                        "handleDeleteConversation (conversation_lifecycle.go) answers 404 while the hub.conversation_lifecycle experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestConversationLifecycle_DeleteDM_AuthzMatrix enables it and drives DELETE",
	{OperationID: "inbox.conversation.archive", Method: "POST", Pattern: "/api/v1/conversations/{id}/archive"}:                                                 "handleArchiveConversation (conversation_lifecycle.go) answers 404 while the hub.conversation_lifecycle experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestConversationLifecycle_ArchiveUnarchive_AuthzMatrix enables it and drives POST",
	{OperationID: "inbox.conversation.archive", Method: "POST", Pattern: "/api/v1/conversations/{id}/unarchive"}:                                               "handleUnarchiveConversation (conversation_lifecycle.go) answers 404 while the hub.conversation_lifecycle experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestConversationLifecycle_ArchiveUnarchive_AuthzMatrix enables it and drives POST",
	{OperationID: "inbox.conversation.bulk", Method: "POST", Pattern: "/api/v1/conversations/bulk"}:                                                            "handleConversationBulk (conversation_lifecycle_bulk.go) answers 404 while the hub.conversation_lifecycle experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestConversationLifecycle_Bulk_AuthzMatrix enables it and drives POST",
	{OperationID: "env.user.write", Method: "DELETE", Pattern: "/api/v1/env/{key}"}:                                                                            "the user- and hub-scope variants share /api/v1/env/{key} with env.read; this probe sends no scope (queries are keyed by pattern), and an earlier env.user.write suffix DELETE, truncated to the bare key by extractID, removes the seeded variable, so this probe answers 404 by state, not routing; the route itself is proven by the env.read and env.user.read positives",
	{OperationID: "env.hub.read", Method: "GET", Pattern: "/api/v1/env/{key}"}:                                                                                 "the user- and hub-scope variants share /api/v1/env/{key} with env.read; this probe sends no scope (queries are keyed by pattern), and an earlier env.user.write suffix DELETE, truncated to the bare key by extractID, removes the seeded variable, so this probe answers 404 by state, not routing; the route itself is proven by the env.read and env.user.read positives",
	{OperationID: "env.hub.write", Method: "DELETE", Pattern: "/api/v1/env/{key}"}:                                                                             "the user- and hub-scope variants share /api/v1/env/{key} with env.read; this probe sends no scope (queries are keyed by pattern), and an earlier env.user.write suffix DELETE, truncated to the bare key by extractID, removes the seeded variable, so this probe answers 404 by state, not routing; the route itself is proven by the env.read and env.user.read positives",
	{OperationID: "systemone.instance.read", Method: "GET", Pattern: "/api/v1/admin/system-one/instances/{name}"}:                                              "handleAdminSystemOneInstanceByName answers 404 when no System One instance exists for the placeholder name (unsupported methods still get 405, so the control check runs); TestSystemOneInstances_CRUDAndProbe drives GET with a seeded instance",
	{OperationID: "systemone.instance.read", Method: "GET", Pattern: "/api/v1/admin/system-one/instances/{name}/projects"}:                                     "handleAdminSystemOneInstanceByName answers 404 when no System One instance exists for the placeholder name (unsupported methods still get 405, so the control check runs); TestSystemOneInstanceProjects_AuthzAndList drives GET with a seeded instance",
	{OperationID: "systemone.instance.update", Method: "PATCH", Pattern: "/api/v1/admin/system-one/instances/{name}"}:                                          "handleAdminSystemOneInstanceByName answers 404 when no System One instance exists for the placeholder name (unsupported methods still get 405, so the control check runs); TestSystemOneInstances_Update drives PATCH with a seeded instance",
	{OperationID: "systemone.instance.delete", Method: "DELETE", Pattern: "/api/v1/admin/system-one/instances/{name}"}:                                         "handleAdminSystemOneInstanceByName answers 404 when no System One instance exists for the placeholder name (unsupported methods still get 405, so the control check runs); TestSystemOneInstances_CredentialSeparationAndSecretIsolation drives DELETE with a seeded instance",
	{OperationID: "systemone.instance.execute", Method: "POST", Pattern: "/api/v1/admin/system-one/instances/{name}/probe"}:                                    "handleAdminSystemOneInstanceByName answers 404 when no System One instance exists for the placeholder name (unsupported methods still get 405, so the control check runs); TestSystemOneInstances_CRUDAndProbe drives POST with a seeded instance",
	{OperationID: "hub.githubapp.read", Method: "GET", Pattern: "/api/v1/github-app/repo-routing"}:                                                             "requireGitHubTriggers (github_app_identity.go) answers 404 while the hub.github_triggers experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestGitHubAppRepoRouting enables it and drives GET",
	{OperationID: "hub.githubapp.update", Method: "PUT", Pattern: "/api/v1/github-app/repo-routing/{owner}/{repo}"}:                                            "requireGitHubTriggers (github_app_identity.go) answers 404 while the hub.github_triggers experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestGitHubAppRepoRouting enables it and drives PUT",
	{OperationID: "hub.githubapp.update", Method: "DELETE", Pattern: "/api/v1/github-app/repo-routing/{owner}/{repo}"}:                                         "requireGitHubTriggers (github_app_identity.go) answers 404 while the hub.github_triggers experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestGitHubAppRepoRouting enables it and drives DELETE",
	{OperationID: "project.triggersources.github.read", Method: "GET", Pattern: "/api/v1/projects/{id}/trigger-sources/github"}:                                "requireGitHubTriggers (pkg/hub/triggerhandlers/handlers_github_trigger_settings.go) answers 404 while the hub.github_triggers experiment is off, which is the case in this test server; TestProjectGitHubTriggerSettings_GatingAndAuthz enables it and drives GET",
	{OperationID: "project.triggersources.jira.read", Method: "GET", Pattern: "/api/v1/projects/{id}/trigger-sources/jira"}:                                    "handleProjectTriggerSourcesRoutes (trigger_source_registry.go) answers 404 while hub.jira_triggers is off, which is the case in this test server; TestProjectJiraTriggerSettings_ScopedTokensAndRBAC enables it and drives GET",
	{OperationID: "trigger.github.options.read", Method: "GET", Pattern: "/api/v1/projects/{id}/github/options"}:                                               "requireGitHubTriggers (handlers_project_github_options.go) answers 404 while the hub.github_triggers experiment is off, which is the case in this test server; TestProjectGitHubOptions_AuthzGatingAndKinds enables it and drives GET",
	{OperationID: "project.github.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/github-extra-repos"}:                                                  "experimentEnabled(experiments.GitHubExtraRepos) answers 404 while the hub.github_extra_repos experiment is off, which is the case in this test server; TestGitHubExtraRepos_AuthzMatrixAndExperimentGate enables it and drives PUT",
	{OperationID: "project.github.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/github-extra-repos"}:                                               "experimentEnabled(experiments.GitHubExtraRepos) answers 404 while the hub.github_extra_repos experiment is off, which is the case in this test server; TestGitHubExtraRepos_ReadModelStatusesWebhookHookAuditAndAdminReport enables it and drives DELETE",
	{OperationID: "project.github.read", Method: "GET", Pattern: "/api/v1/projects/{id}/git/ssh-key"}:                                                          "experimentEnabled(experiments.ProjectSSHKey) answers 404 while the git.project_ssh_key experiment is off, which is the case in this test server; TestProjectGitSSHKey_GenerateUploadGetDelete enables it and drives GET",
	{OperationID: "project.github.read", Method: "GET", Pattern: "/api/v1/projects/{id}/git/ssh-known-hosts"}:                                                  "experimentEnabled(experiments.ProjectSSHKey) answers 404 while the git.project_ssh_key experiment is off, which is the case in this test server; TestProjectGitSSHKnownHosts_PinAndScan enables it and drives GET",
	{OperationID: "project.github.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/git/ssh-key"}:                                                         "experimentEnabled(experiments.ProjectSSHKey) answers 404 while the git.project_ssh_key experiment is off, which is the case in this test server; TestProjectGitSSHKey_GenerateUploadGetDelete enables it and drives PUT",
	{OperationID: "project.github.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/git/ssh-key"}:                                                      "experimentEnabled(experiments.ProjectSSHKey) answers 404 while the git.project_ssh_key experiment is off, which is the case in this test server; TestProjectGitSSHKey_GenerateUploadGetDelete enables it and drives DELETE",
	{OperationID: "project.github.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/git/ssh-known-hosts"}:                                                 "experimentEnabled(experiments.ProjectSSHKey) answers 404 while the git.project_ssh_key experiment is off, which is the case in this test server; TestProjectGitSSHKnownHosts_PinAndScan enables it and drives PUT",
	{OperationID: "project.github.write", Method: "POST", Pattern: "/api/v1/projects/{id}/git/ssh-known-hosts/scan"}:                                           "experimentEnabled(experiments.ProjectSSHKey) answers 404 while the git.project_ssh_key experiment is off, which is the case in this test server; TestProjectGitSSHKnownHosts_PinAndScan enables it and drives POST",
	{OperationID: "project.workspacemigrate", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace-migrations"}:                                           "requireExperiment(experiments.WorkspaceMigration) answers 404 while the hub.workspace_migration experiment is off, which is the case in this test server; TestProjectWorkspaceMigration_FullFlowAndGuards enables it and drives POST",
	{OperationID: "project.workspacemigrate", Method: "GET", Pattern: "/api/v1/projects/{id}/workspace-migrations/latest"}:                                     "requireExperiment(experiments.WorkspaceMigration) answers 404 while the hub.workspace_migration experiment is off, which is the case in this test server; TestProjectWorkspaceMigration_FullFlowAndGuards enables it and drives GET",
	{OperationID: "hub.workspacemigrate.resolve", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace-migrations/{mid}/resolve"}:                         "requireExperiment(experiments.WorkspaceMigration) answers 404 while the hub.workspace_migration experiment is off, which is the case in this test server; TestProjectWorkspaceMigration_ResolveAndReconciler enables it and drives POST",
	{OperationID: "project.workspacemigrate", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate"}:                         "requireExperiment(experiments.WorkspaceMigration) answers 404 while the hub.workspace_migration experiment is off, which is the case in this test server; TestProjectWorkspaceMigration_BatchReincarnate enables it and drives POST",
	{OperationID: "agent.mcpauth.read", Method: "GET", Pattern: "/api/v1/agents/{id}/mcp-auth/servers"}:                                                        "experimentEnabled(experiments.MCPClientAuth) answers 404 while the hub.mcp_client_auth experiment is off, which is the case in this test server; TestMCPAuth_ListServers_DiscoveryAndAuthz enables it and drives GET",
	{OperationID: "agent.mcpauth.create", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts"}:                                                    "experimentEnabled(experiments.MCPClientAuth) answers 404 while the hub.mcp_client_auth experiment is off, which is the case in this test server; TestMCPAuth_EndToEndAndAuthz enables it and drives POST",
	{OperationID: "agent.mcpauth.read", Method: "GET", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts"}:                                                       "experimentEnabled(experiments.MCPClientAuth) answers 404 while the hub.mcp_client_auth experiment is off, which is the case in this test server; TestMCPAuth_ListAttemptsReloadRecoveryAndIsolation enables it and drives GET",
	{OperationID: "agent.mcpauth.read", Method: "GET", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}"}:                                           "experimentEnabled(experiments.MCPClientAuth) answers 404 while the hub.mcp_client_auth experiment is off, which is the case in this test server; TestMCPAuth_EndToEndAndAuthz enables it and drives GET",
	{OperationID: "agent.mcpauth.authorizationlink", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/authorization-link"}:          "experimentEnabled(experiments.MCPClientAuth) answers 404 while the hub.mcp_client_auth experiment is off, which is the case in this test server; TestMCPAuth_EndToEndAndAuthz enables it and drives POST",
	{OperationID: "agent.mcpauth.check", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/check"}:                                   "experimentEnabled(experiments.MCPClientAuth) answers 404 while the hub.mcp_client_auth experiment is off, which is the case in this test server; TestMCPAuth_EndToEndAndAuthz enables it and drives POST",
	{OperationID: "agent.mcpauth.cancel", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/cancel"}:                                 "experimentEnabled(experiments.MCPClientAuth) answers 404 while the hub.mcp_client_auth experiment is off, which is the case in this test server; TestMCPAuth_EndToEndAndAuthz enables it and drives POST",
	{OperationID: "project.triggersources.github.update", Method: "PUT", Pattern: "/api/v1/projects/{id}/trigger-sources/github"}:                              "requireGitHubTriggers (pkg/hub/triggerhandlers/handlers_github_trigger_settings.go) answers 404 while the hub.github_triggers experiment is off, which is the case in this test server; TestProjectGitHubTriggerSettings_GatingAndAuthz enables it and drives PUT",
	{OperationID: "project.triggersources.jira.update", Method: "PUT", Pattern: "/api/v1/projects/{id}/trigger-sources/jira"}:                                  "handleProjectTriggerSourcesRoutes (trigger_source_registry.go) answers 404 while hub.jira_triggers is off, which is the case in this test server; TestProjectJiraTriggerSettings_ScopedTokensAndRBAC enables it and drives PUT",
	{OperationID: "hub.triggerpresets.read", Method: "GET", Pattern: "/api/v1/trigger-presets"}:                                                                "requireAnyTriggerPresets (trigger_source_registry.go) answers 404 while no registered preset source kind is enabled, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestTriggerPresets_Routes enables it and drives GET",
	{OperationID: "hub.scmproviders.read", Method: "GET", Pattern: "/api/v1/scm/providers"}:                                                                    "requireExperiment(experiments.SCMMultiProvider) answers 404 while the scm.multi_provider experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestSCMProviders_Routes enables it and drives GET",
	{OperationID: "hub.clireleases.read", Method: "GET", Pattern: "/api/v1/cli-releases/manifest"}:                                                             "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives GET",
	{OperationID: "hub.clireleases.read", Method: "GET", Pattern: "/api/v1/cli-releases/{tag}/SHA256SUMS"}:                                                     "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives GET",
	{OperationID: "hub.clireleases.read", Method: "GET", Pattern: "/api/v1/cli-releases/{tag}/assets/{os}/{arch}"}:                                             "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives GET",
	{OperationID: "hub.clireleases.manage", Method: "GET", Pattern: "/api/v1/admin/maintenance/cli-releases"}:                                                  "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives GET",
	{OperationID: "hub.clireleases.manage", Method: "PUT", Pattern: "/api/v1/admin/maintenance/cli-releases/config"}:                                           "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives PUT",
	{OperationID: "hub.clireleases.manage", Method: "POST", Pattern: "/api/v1/admin/maintenance/cli-releases/mirror"}:                                          "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives POST",
	{OperationID: "hub.clireleases.manage", Method: "POST", Pattern: "/api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}"}:                        "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives POST",
	{OperationID: "hub.clireleases.manage", Method: "DELETE", Pattern: "/api/v1/admin/maintenance/cli-releases/{tag}"}:                                         "requireExperiment(experiments.HubCLIReleases) answers 404 while the hub.cli_releases experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestCLIReleases_AuthzMatrix enables it and drives DELETE",
	{OperationID: "hub.triggerpresets.compile", Method: "POST", Pattern: "/api/v1/trigger-presets/compile"}:                                                    "requireAnyTriggerPresets (trigger_source_registry.go) answers 404 while no registered preset source kind is enabled, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestTriggerPresets_Routes enables it and drives POST",
	{OperationID: "project.messagepolicy.read", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies"}:                                              "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_CRUDCoverageAndCacheInvalidation enables it and drives GET",
	{OperationID: "project.messagepolicy.read", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}"}:                                   "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_CRUDCoverageAndCacheInvalidation enables it and drives GET",
	{OperationID: "project.messagepolicy.create", Method: "POST", Pattern: "/api/v1/projects/{id}/message-policies"}:                                           "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_CRUDCoverageAndCacheInvalidation enables it and drives POST",
	{OperationID: "project.messagepolicy.update", Method: "PATCH", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}"}:                               "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_CRUDCoverageAndCacheInvalidation enables it and drives PATCH",
	{OperationID: "project.messagepolicy.delete", Method: "DELETE", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}"}:                              "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_CRUDCoverageAndCacheInvalidation enables it and drives DELETE",
	{OperationID: "project.messagepolicy.test", Method: "POST", Pattern: "/api/v1/projects/{id}/message-policies/test"}:                                        "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_TestEndpoint_16KiBAndContentFree enables it and drives POST",
	{OperationID: "project.messagepolicy.test", Method: "POST", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}/test"}:                             "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_TestEndpoint_16KiBAndContentFree enables it and drives POST",
	{OperationID: "project.messagepolicy.decisions", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies/decisions"}:                               "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_DecisionsContentFreeAndFiltered enables it and drives GET",
	{OperationID: "project.messagepolicy.decisions", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}/decisions"}:                    "experimentEnabled(experiments.MessagePolicies) answers 404 while the hub.message_policies experiment is off, which is the case in this test server; TestMessagePolicyHandlers_DecisionsContentFreeAndFiltered enables it and drives GET",
	{OperationID: "trigger.proposals.read", Method: "GET", Pattern: "/api/v1/projects/{projectId}/rule-proposals"}:                                             "requireExperiment(experiments.RuleProposals) answers 404 while hub.rule_proposals is off, which is the case in this test server; TestRuleProposals_ReadAndLifecycle enables it and drives GET",
	{OperationID: "trigger.proposals.read", Method: "GET", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}"}:                                        "requireExperiment(experiments.RuleProposals) answers 404 while hub.rule_proposals is off, which is the case in this test server; TestRuleProposals_ReadAndLifecycle enables it and drives GET",
	{OperationID: "trigger.proposals.approve", Method: "POST", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}/approve"}:                            "requireExperiment(experiments.RuleProposals) answers 404 while hub.rule_proposals is off, which is the case in this test server; TestRuleProposals_ReadAndLifecycle enables it and drives POST",
	{OperationID: "trigger.proposals.reject", Method: "POST", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}/reject"}:                              "requireExperiment(experiments.RuleProposals) answers 404 while hub.rule_proposals is off, which is the case in this test server; TestRuleProposals_ReadAndLifecycle enables it and drives POST",
	{OperationID: "trigger.proposals.withdraw", Method: "POST", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}/withdraw"}:                          "requireExperiment(experiments.RuleProposals) answers 404 while hub.rule_proposals is off, which is the case in this test server; TestRuleProposals_ReadAndLifecycle enables it and drives POST",
	{OperationID: "inbox.message.delivery.read", Method: "GET", Pattern: "/api/v1/messages/{id}/delivery"}:                                                     "requireExperiment(experiments.MessageDeliveryStatus) answers 404 while the hub.message_delivery_status experiment is off, which is the case in this test server; TestMessageDeliveryStatus_AuthzAndExperiment enables it and drives GET",
	{OperationID: "project.systemoneinstances.available", Method: "GET", Pattern: "/api/v1/projects/{id}/system-one/available-instances"}:                      "experimentEnabled(experiments.SystemOne) && experimentEnabled(experiments.MessagePolicies) answers 404 while either experiment is off, which is the case in this test server; TestProjectSystemOneAvailableInstances_AuthzAndNoSecretLeakage enables both and drives GET",
	{OperationID: "project.systemone.evaluate", Method: "POST", Pattern: "/api/v1/projects/{id}/system-one/evaluations"}:                                       "experimentEnabled(experiments.SystemOne) && experimentEnabled(experiments.SystemOneEvaluate) answers 404 while either experiment is off, which is the case in this test server; TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate enables both and drives POST",
	{OperationID: "project.systemone.evaluationinstances.list", Method: "GET", Pattern: "/api/v1/projects/{id}/system-one/evaluation-instances"}:               "experimentEnabled(experiments.SystemOne) && experimentEnabled(experiments.SystemOneEvaluate) answers 404 while either experiment is off, which is the case in this test server; TestProjectSystemOneEvaluationInstances_RefusalMatrixZeroIO enables both and drives GET",
	{OperationID: "chat.decisionprompt.dismiss", Method: "POST", Pattern: "/api/v1/decision-prompts/{messageId}/dismiss"}:                                      "handleDecisionPromptRoutes (decisions_batch.go) answers 404 while the web.decisions experiment is off, which is the case in this test server; TestDecisionPromptDismiss_MinimumAgeAndDelivery drives POST with it on",
	{OperationID: "chat.secretrequest.read", Method: "GET", Pattern: "/api/v1/secret-requests/{messageId}"}:                                                    "handleSecretRequestRoutes (secret_requests_handlers.go) answers 404 when no secret request exists for the placeholder messageId (unsupported methods still get 405, so the control check runs); TestSecretRequests_EndToEnd drives GET with a seeded request",
	{OperationID: "chat.secretrequest.fulfill", Method: "POST", Pattern: "/api/v1/secret-requests/{messageId}/fulfill"}:                                        "handleSecretRequestRoutes (secret_requests_handlers.go) answers 404 when no secret request exists for the placeholder messageId (unsupported methods still get 405, so the control check runs); TestSecretRequests_EndToEnd drives POST with a seeded request",
	{OperationID: "chat.secretrequest.dismiss", Method: "POST", Pattern: "/api/v1/secret-requests/{messageId}/dismiss"}:                                        "handleSecretRequestRoutes (secret_requests_handlers.go) answers 404 when no secret request exists for the placeholder messageId (unsupported methods still get 405, so the control check runs); TestSecretRequests_EndToEnd drives POST with a seeded request",
	{OperationID: "chat.commandrequest.read", Method: "GET", Pattern: "/api/v1/command-requests/{id}"}:                                                         "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 while the hub.command_requests experiment is off, which is the case in this test server; TestCommandRequests_EndToEnd drives GET with it on",
	{OperationID: "chat.commandrequest.approve", Method: "POST", Pattern: "/api/v1/command-requests/{id}/approve"}:                                             "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 while the hub.command_requests experiment is off, which is the case in this test server; TestCommandRequests_EndToEnd drives POST with it on",
	{OperationID: "chat.commandrequest.output", Method: "GET", Pattern: "/api/v1/command-requests/{id}/output"}:                                                "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 while the hub.command_requests experiment is off, which is the case in this test server; TestCommandRequestOutput_AuthzAndSharing drives GET with it on",
	{OperationID: "chat.commandrequest.frommessage", Method: "POST", Pattern: "/api/v1/command-requests/from-message"}:                                         "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 while the hub.command_requests experiment is off, which is the case in this test server; TestCommandRequests_FromMessage_EndToEnd drives POST with it on",
	{OperationID: "chat.commandrequest.dismiss", Method: "POST", Pattern: "/api/v1/command-requests/{id}/dismiss"}:                                             "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 while the hub.command_requests experiment is off, which is the case in this test server; TestCommandRequests_DismissAndWithdraw drives POST with it on",
	{OperationID: "role.binding.effectivepermissions", Method: "GET", Pattern: "/api/v1/admin/effective-permissions"}:                                          "requireExperiment(experiments.EffectivePermissions) answers 404 while the hub.effective_permissions experiment is off, which is the case in this test server; TestAdminEffectivePermissions_CallerGates enables it and drives GET",
	{OperationID: "role.binding.effectivepermissions", Method: "HEAD", Pattern: "/api/v1/admin/effective-permissions"}:                                         "requireExperiment(experiments.EffectivePermissions) answers 404 while the hub.effective_permissions experiment is off, which is the case in this test server; TestAdminEffectivePermissions_CallerGates enables it and drives HEAD",
	{OperationID: "artifact.app.load", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/load"}:                                                             "handleApp (pkg/artifacts/apps.go) answers 404 experiment_disabled while hub.artifacts_apps is off, which is the case in this test server; TestAppHTTP_DisabledAndUnauthenticated and TestAppStore_LifecycleQuotasClaimsAndPurge exercise app routes",
	{OperationID: "artifact.app.invoke", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/requests"}:                                                       "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.modify", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/modify"}:                                                         "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/requests"}:                                                          "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/requests/{requestId}"}:                                              "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/requests/{requestId}/wait"}:                                         "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.respond", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/requests/{requestId}/response"}:                                 "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/app/handlers"}:                                                      "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/handlers"}:                                                      "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/app/handlers/{action}"}:                                          "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/handlers/test"}:                                                "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.state.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/state"}:                                                       "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.app.state.write", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/app/state"}:                                                      "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled while hub.artifacts_apps is off",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion"}:                                            "handleHTMLDiscussion (pkg/artifacts/html_discussion.go) answers 404 experiment_disabled while hub.artifacts_html_reviews is off, which is the case in this test server; TestHTMLDiscussionFourFlagCombinations and TestHTMLDiscussionPhase1GuardsAndAuth enable it and drive GET",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/threads/{threadId}"}:                         "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/comments"}:                                   "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/presence"}:                                   "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.presence", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/html-discussion/presence/{tabId}"}:                       "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.presence", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/html-discussion/presence/{tabId}"}:                    "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending"}:                                   "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "POST", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending"}:                                  "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending/{itemId}"}:                          "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending/{itemId}"}:                       "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "POST", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending/discard"}:                          "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "POST", Pattern: "/api/v1/artifacts/{id}/html-discussion/submit"}:                                   "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/html-discussion/threads/{threadId}/tag"}:                    "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "PATCH", Pattern: "/api/v1/artifacts/{id}/html-discussion/threads/{threadId}"}:                      "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled while hub.artifacts_html_reviews is off",
	{OperationID: "agent.screen.read", Method: "GET", Pattern: "/api/v1/agents/{id}/screen"}:                                                                   "handleAgentScreen (suspend_screen.go) answers 404 while the hub.suspend_screen experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestSuspendScreen_ManualSuspendAndRBACAndLook enables it and drives GET",
	{OperationID: "delegate.get", Method: "GET", Pattern: "/api/v1/delegate"}:                                                                                  "handleDelegateGet (pkg/hub/delegate) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestDelegate_EndToEndAndSecurityInvariants enables it and drives GET",
	{OperationID: "presence.update", Method: "POST", Pattern: "/api/v1/presence"}:                                                                              "handlePresenceUpsert is wrapped in requireExperiment(hub.user_presence), answering 404 experiment_disabled while off in this test server; TestUserPresence_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "presence.offline", Method: "POST", Pattern: "/api/v1/presence/offline"}:                                                                     "handlePresenceOffline is wrapped in requireExperiment(hub.user_presence), answering 404 experiment_disabled while off in this test server; TestUserPresence_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "project.presence.read", Method: "GET", Pattern: "/api/v1/projects/{id}/presence"}:                                                           "HandleProjectPresence (pkg/hub/presence) answers 404 experiment_disabled while hub.user_presence is off (unsupported methods still get 405, so the control check runs); TestUserPresence_EndToEndAndSecurityInvariants enables it and drives GET",
	{OperationID: "delegate.message.send", Method: "POST", Pattern: "/api/v1/delegate/messages"}:                                                               "handleDelegateMessages (pkg/hub/delegate) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestDelegate_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "delegate.replies.list", Method: "GET", Pattern: "/api/v1/delegate/replies"}:                                                                 "handleDelegateReplies (pkg/hub/delegate) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestDelegate_EndToEndAndSecurityInvariants enables it and drives GET",
	{OperationID: "delegate.replies.bulkdismiss", Method: "POST", Pattern: "/api/v1/delegate/replies/bulk-dismiss"}:                                            "HandleBulkDismissReplies (pkg/hub/delegate) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestDelegate_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "delegate.interactions.list", Method: "GET", Pattern: "/api/v1/delegate/interactions"}:                                                       "handleDelegateInteractions (pkg/hub/delegate) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestDelegate_EndToEndAndSecurityInvariants enables it and drives GET",
	{OperationID: "delegate.interactions.clearplayed", Method: "POST", Pattern: "/api/v1/delegate/interactions/clear-played"}:                                  "HandleClearPlayedReplies (pkg/hub/delegate) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestDelegate_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "delegate.sources.get", Method: "GET", Pattern: "/api/v1/delegate/sources/{message_id}"}:                                                     "handleDelegateSource (pkg/hub/delegate) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestDelegateSource_AuthzAndNonEnumeration enables it and drives GET",
	{OperationID: "voice.catalog.read", Method: "GET", Pattern: "/api/v1/voice/voices"}:                                                                        "handleUserVoiceCatalog (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestUserVoiceCatalog_AuthorizationAndSanitization enables it and drives GET",
	{OperationID: "voice.proactive.read", Method: "GET", Pattern: "/api/v1/voice/proactive/preferences"}:                                                       "handleVoiceProactivePreferences (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceProactive_FirstProofAndHTTPContract enables it and drives GET",
	{OperationID: "voice.proactive.write", Method: "PUT", Pattern: "/api/v1/voice/proactive/preferences"}:                                                      "handleVoiceProactivePreferences (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceProactive_FirstProofAndHTTPContract enables it and drives PUT",
	{OperationID: "voice.proactive.read", Method: "GET", Pattern: "/api/v1/voice/proactive/devices/{installationId}"}:                                          "handleVoiceProactiveDevice (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceProactive_FirstProofAndHTTPContract enables it and drives GET",
	{OperationID: "voice.proactive.write", Method: "PUT", Pattern: "/api/v1/voice/proactive/devices/{installationId}"}:                                         "handleVoiceProactiveDevice (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceProactive_FirstProofAndHTTPContract enables it and drives PUT",
	{OperationID: "voice.proactive.read", Method: "GET", Pattern: "/api/v1/voice/updates"}:                                                                     "handleVoiceUpdatesList (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceProactive_FirstProofAndHTTPContract enables it and drives GET",
	{OperationID: "voice.proactive.write", Method: "POST", Pattern: "/api/v1/voice/updates/{id}/action"}:                                                       "handleVoiceUpdateAction (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceProactive_FirstProofAndHTTPContract enables it and drives POST",
	{OperationID: "agent.proactive.eligibility", Method: "POST", Pattern: "/api/v1/agents/{id}/proactive-eligibility"}:                                         "handleAgentProactiveEligibility (pkg/hub/deps_voice.go) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceProactive_FirstProofAndHTTPContract enables it and drives POST",
	{OperationID: "voice.memory.list", Method: "GET", Pattern: "/api/v1/voice/memory"}:                                                                         "MemoryHandler.HandleList (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceMemory_EndToEndAndSecurityInvariants enables it and drives GET",
	{OperationID: "voice.memory.create", Method: "POST", Pattern: "/api/v1/voice/memory"}:                                                                      "MemoryHandler.HandleCreate (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceMemory_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "voice.memory.update", Method: "PATCH", Pattern: "/api/v1/voice/memory/{id}"}:                                                                "MemoryHandler.HandleUpdate (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceMemory_EndToEndAndSecurityInvariants enables it and drives PATCH",
	{OperationID: "voice.memory.delete", Method: "DELETE", Pattern: "/api/v1/voice/memory/{id}"}:                                                               "MemoryHandler.HandleDelete (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceMemory_EndToEndAndSecurityInvariants enables it and drives DELETE",
	{OperationID: "voice.memory.clear", Method: "POST", Pattern: "/api/v1/voice/memory/clear"}:                                                                 "MemoryHandler.HandleClear (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceMemory_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "voice.memory.pause", Method: "PUT", Pattern: "/api/v1/voice/memory/pause"}:                                                                  "MemoryHandler.HandlePause (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceMemory_EndToEndAndSecurityInvariants enables it and drives PUT",
	{OperationID: "voice.continuity.read", Method: "GET", Pattern: "/api/v1/voice/continuity"}:                                                                 "handleVoiceContinuity (pkg/hub/voice) answers 404 experiment_disabled while hub.voice_mode is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestVoiceContinuityHTTP_AuthorizationAndIsolation enables it and drives GET",
	{OperationID: "agent.screen.read", Method: "GET", Pattern: "/api/v1/projects/{projectId}/agents/{id}/screen"}:                                              "handleProjectAgentScreen (suspend_screen.go) answers 404 while the hub.suspend_screen experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestSuspendScreen_ManualSuspendAndRBACAndLook enables it and drives GET",
	{OperationID: "agent.lifecycle.control", Method: "POST", Pattern: "/api/v1/agents/{id}/snapshot-tag"}:                                                      "handleAgentSnapshotTag (pkg/hub/substratesnapshots) answers 404 experiment_disabled while the hub.substrate_snapshots experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestSubstrateSnapshots_AuthzAndExperimentGate enables it and drives POST",
	{OperationID: "agent.lifecycle.control", Method: "POST", Pattern: "/api/v1/agents/{id}/revert"}:                                                            "handleAgentRevert (pkg/hub/substratesnapshots) answers 404 experiment_disabled while the hub.substrate_snapshots experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestSubstrateSnapshots_AuthzAndExperimentGate enables it and drives POST",
	{OperationID: "agent.lifecycle.control", Method: "POST", Pattern: "/api/v1/projects/{projectId}/agents/{id}/snapshot-tag"}:                                 "handleAgentSnapshotTag (pkg/hub/substratesnapshots) answers 404 experiment_disabled while the hub.substrate_snapshots experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestSubstrateSnapshots_AuthzAndExperimentGate enables it and drives POST",
	{OperationID: "agent.lifecycle.control", Method: "POST", Pattern: "/api/v1/projects/{projectId}/agents/{id}/revert"}:                                       "handleAgentRevert (pkg/hub/substratesnapshots) answers 404 experiment_disabled while the hub.substrate_snapshots experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestSubstrateSnapshots_AuthzAndExperimentGate enables it and drives POST",
	{OperationID: "schedule.event.read", Method: "GET", Pattern: "/api/v1/projects/{projectId}/scheduled-events/{id}/output"}:                                  "GetScheduledEventOutput (pkg/hub/scheduler/handlers_scheduled_exec_output.go) answers 404 when the event is not an exec event with a capture run, which is the case for the default message f.scheduledEvent in this fixture (unsupported methods still get 405, so the control check runs); TestScheduledExecCapture_OneShotJSONIntegration drives 200",
	{OperationID: "project.workspace.read", Method: "GET", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}"}:                                           "handleProjectWorkspaceUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestWorkspaceUploads_HappyPathSHA256AndPartialHidden enables it and drives GET",
	{OperationID: "project.workspace.write", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace/uploads"}:                                               "handleProjectWorkspaceUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestWorkspaceUploads_HappyPathSHA256AndPartialHidden enables it and drives POST",
	{OperationID: "project.workspace.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}"}:                                          "handleProjectWorkspaceUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestWorkspaceUploads_HappyPathSHA256AndPartialHidden enables it and drives PUT",
	{OperationID: "project.workspace.write", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}/complete"}:                                "handleProjectWorkspaceUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestWorkspaceUploads_HappyPathSHA256AndPartialHidden enables it and drives POST complete",
	{OperationID: "project.workspace.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}"}:                                       "handleProjectWorkspaceUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestWorkspaceUploads_HappyPathSHA256AndPartialHidden enables it and drives DELETE",
	{OperationID: "project.shareddir.read", Method: "GET", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}"}:                                  "handleProjectSharedDirUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestSharedDirUploads_HappyPathSHA256AndPartialHidden enables it and drives GET",
	{OperationID: "project.shareddir.write", Method: "POST", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads"}:                                      "handleProjectSharedDirUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestSharedDirUploads_HappyPathSHA256AndPartialHidden enables it and drives POST",
	{OperationID: "project.shareddir.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}"}:                                 "handleProjectSharedDirUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestSharedDirUploads_HappyPathSHA256AndPartialHidden enables it and drives PUT",
	{OperationID: "project.shareddir.write", Method: "POST", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}/complete"}:                       "handleProjectSharedDirUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestSharedDirUploads_HappyPathSHA256AndPartialHidden enables it and drives POST complete",
	{OperationID: "project.shareddir.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}"}:                              "handleProjectSharedDirUploads (uploads_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestSharedDirUploads_HappyPathSHA256AndPartialHidden enables it and drives DELETE",
	{OperationID: "chat.attachment.upload.project", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads"}:                                               "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives POST",
	{OperationID: "chat.attachment.upload.project", Method: "PUT", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                          "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives PUT",
	{OperationID: "chat.attachment.upload.project", Method: "GET", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                          "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives GET",
	{OperationID: "chat.attachment.upload.project", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads/{sid}/complete"}:                                "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives POST complete",
	{OperationID: "chat.attachment.upload.project", Method: "DELETE", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                       "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_WritersAbortOffsetMismatchAndSweeper enables it and drives DELETE",
	{OperationID: "chat.attachment.upload.noproject", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads"}:                                             "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives POST",
	{OperationID: "chat.attachment.upload.noproject", Method: "PUT", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                        "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives PUT",
	{OperationID: "chat.attachment.upload.noproject", Method: "GET", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                        "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives GET",
	{OperationID: "chat.attachment.upload.noproject", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads/{sid}/complete"}:                              "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_HappyPathSHA256AndPreAllocatedID enables it and drives POST complete",
	{OperationID: "chat.attachment.upload.noproject", Method: "DELETE", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                     "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 while the hub.large_uploads experiment is off, which is the case in this test server; TestChatUploads_WritersAbortOffsetMismatchAndSweeper enables it and drives DELETE",
	{OperationID: "chat.reaction.add", Method: "PUT", Pattern: "/api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}"}:                            "handleConversationMessageReaction (handlers_reactions.go) answers 404 experiment_disabled while the web.chat_reactions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestChatReactions_AddRemoveIdempotentAndEnrichment enables it and drives PUT",
	{OperationID: "chat.reaction.remove", Method: "DELETE", Pattern: "/api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}"}:                      "handleConversationMessageReaction (handlers_reactions.go) answers 404 experiment_disabled while the web.chat_reactions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestChatReactions_AddRemoveIdempotentAndEnrichment enables it and drives DELETE",
	{OperationID: "chat.reaction.list.group", Method: "GET", Pattern: "/api/v1/conversations/{id}/messages/{messageId}/reactions"}:                             "handleGetConversationMessageReactions (handlers_reactions.go) answers 404 experiment_disabled while the web.chat_reactions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestChatReactions_GetDetailRoute enables it and drives GET",
	{OperationID: "chat.reaction.list.direct", Method: "GET", Pattern: "/api/v1/conversations/{id}/messages/{messageId}/reactions"}:                            "handleGetConversationMessageReactions (handlers_reactions.go) answers 404 experiment_disabled while the web.chat_reactions experiment is off, which is the case in this test server (unsupported methods still get 405, so the control check runs); TestChatReactions_GetDetailRoute enables it and drives GET",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/ServiceProviderConfig"}:                                                         "serveSCIMAuth (scim_auth.go) runs in UnifiedAuthMiddleware Step 0 and answers 404 while hub.scim_provisioning or opsettings.SCIMConfig.Enabled is off (the case in this test server), and requires a scion_scim_* bearer token; TestSCIMEndpoints_DiscoveryAndAuth enables SCIM and drives GET and 405 checks",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/ResourceTypes"}:                                                                 "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives GET and 405 checks",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/ResourceTypes/{id}"}:                                                            "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives GET and 405 checks",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/Schemas"}:                                                                       "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives GET and 405 checks",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/Schemas/{id}"}:                                                                  "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives GET and 405 checks",
	{OperationID: "hub.scim.users.read", Method: "GET", Pattern: "/scim/v2/Users"}:                                                                             "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_UsersLifecycleAndOffboarding drives GET",
	{OperationID: "hub.scim.users.read", Method: "GET", Pattern: "/scim/v2/Users/{id}"}:                                                                        "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_UsersLifecycleAndOffboarding drives GET",
	{OperationID: "hub.scim.users.create", Method: "POST", Pattern: "/scim/v2/Users"}:                                                                          "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_UsersLifecycleAndOffboarding drives POST",
	{OperationID: "hub.scim.users.update", Method: "PUT", Pattern: "/scim/v2/Users/{id}"}:                                                                      "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_UsersLifecycleAndOffboarding drives PUT",
	{OperationID: "hub.scim.users.update", Method: "PATCH", Pattern: "/scim/v2/Users/{id}"}:                                                                    "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_UsersLifecycleAndOffboarding drives PATCH",
	{OperationID: "hub.scim.users.delete", Method: "DELETE", Pattern: "/scim/v2/Users/{id}"}:                                                                   "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_UsersLifecycleAndOffboarding drives DELETE",
	{OperationID: "hub.scim.groups.read", Method: "GET", Pattern: "/scim/v2/Groups"}:                                                                           "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_GroupsGovernanceAndSync drives GET",
	{OperationID: "hub.scim.groups.read", Method: "GET", Pattern: "/scim/v2/Groups/{id}"}:                                                                      "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_GroupsGovernanceAndSync drives GET",
	{OperationID: "hub.scim.groups.create", Method: "POST", Pattern: "/scim/v2/Groups"}:                                                                        "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_GroupsGovernanceAndSync drives POST",
	{OperationID: "hub.scim.groups.update", Method: "PUT", Pattern: "/scim/v2/Groups/{id}"}:                                                                    "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_GroupsGovernanceAndSync drives PUT",
	{OperationID: "hub.scim.groups.update", Method: "PATCH", Pattern: "/scim/v2/Groups/{id}"}:                                                                  "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_GroupsGovernanceAndSync drives PATCH",
	{OperationID: "hub.scim.groups.delete", Method: "DELETE", Pattern: "/scim/v2/Groups/{id}"}:                                                                 "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 while SCIM is off; TestSCIMEndpoints_GroupsGovernanceAndSync drives DELETE",
}

// controlCheckExclusions lists HTTP catalog entry points for which
// TestCatalogHTTPEntryPoints_LiveMethodCheck does not require "an
// unsupported method must return 405". Each reason names the specific
// dispatch shape that makes a 405 control meaningless for that entry — not
// merely that the control happens to fail today.
var controlCheckExclusions = map[liveInventoryKey]string{
	{OperationID: "chat.decision.read", Method: "GET", Pattern: "/api/v1/decisions/{rowId}"}:                                                          "handleDecisionRoutes (decisions_answer.go) answers 404 to every method while the web.decisions experiment is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestDecisionGet_ReadAccess drives the route with it on",
	{OperationID: "chat.decisionprompt.answer", Method: "POST", Pattern: "/api/v1/decision-prompts/{messageId}/answers"}:                              "handleDecisionPromptRoutes (decisions_batch.go) answers 404 to every method while web.decisions is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestDecisionSetAnswer_RecordsAndDeliversOneResponse drives the route with it on",
	{OperationID: "chat.decision.answer", Method: "POST", Pattern: "/api/v1/decisions/{rowId}/answer"}:                                                "same as the GET /api/v1/decisions/{rowId} entry above: 404 to every method while web.decisions is off; TestDecisionAnswer_Authorization drives the route with it on",
	{OperationID: "project.triggersources.github.read", Method: "GET", Pattern: "/api/v1/projects/{id}/trigger-sources/github"}:                       "requireGitHubTriggers (pkg/hub/triggerhandlers/handlers_github_trigger_settings.go) answers 404 to every method while hub.github_triggers is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestProjectGitHubTriggerSettings_GatingAndAuthz drives 405 checks with it on",
	{OperationID: "trigger.github.options.read", Method: "GET", Pattern: "/api/v1/projects/{id}/github/options"}:                                      "requireGitHubTriggers (handlers_project_github_options.go) answers 404 to every method while hub.github_triggers is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestProjectGitHubOptions_AuthzGatingAndKinds drives 405 checks with it on",
	{OperationID: "project.triggersources.github.update", Method: "PUT", Pattern: "/api/v1/projects/{id}/trigger-sources/github"}:                     "same as the GET /api/v1/projects/{id}/trigger-sources/github entry above: requireGitHubTriggers answers 404 to every method while hub.github_triggers is off; TestProjectGitHubTriggerSettings_GatingAndAuthz drives 405 checks with it on",
	{OperationID: "project.triggersources.jira.read", Method: "GET", Pattern: "/api/v1/projects/{id}/trigger-sources/jira"}:                           "handleProjectTriggerSourcesRoutes (trigger_source_registry.go) answers 404 to every method while hub.jira_triggers is off, which is the case in this test server; TestProjectJiraTriggerSettings_ScopedTokensAndRBAC drives 405 checks with the experiment on",
	{OperationID: "project.triggersources.jira.update", Method: "PUT", Pattern: "/api/v1/projects/{id}/trigger-sources/jira"}:                         "same as the GET /api/v1/projects/{id}/trigger-sources/jira entry above: handleProjectTriggerSourcesRoutes answers 404 to every method while hub.jira_triggers is off; TestProjectJiraTriggerSettings_ScopedTokensAndRBAC drives 405 checks with it on",
	{OperationID: "project.github.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/github-extra-repos"}:                                         "experimentEnabled(experiments.GitHubExtraRepos) answers 404 to every method while hub.github_extra_repos is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestGitHubExtraRepos_AuthzMatrixAndExperimentGate enables it",
	{OperationID: "project.github.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/github-extra-repos"}:                                      "same as the PUT /api/v1/projects/{id}/github-extra-repos entry above: experimentEnabled(experiments.GitHubExtraRepos) answers 404 to every method while hub.github_extra_repos is off",
	{OperationID: "project.github.read", Method: "GET", Pattern: "/api/v1/projects/{id}/git/ssh-key"}:                                                 "experimentEnabled(experiments.ProjectSSHKey) answers 404 to every method while git.project_ssh_key is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestProjectGitSSHKey_GenerateUploadGetDelete enables it",
	{OperationID: "project.github.read", Method: "GET", Pattern: "/api/v1/projects/{id}/git/ssh-known-hosts"}:                                         "same as GET /api/v1/projects/{id}/git/ssh-key: experimentEnabled(experiments.ProjectSSHKey) answers 404 to every method while git.project_ssh_key is off",
	{OperationID: "project.github.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/git/ssh-key"}:                                                "same as GET /api/v1/projects/{id}/git/ssh-key: experimentEnabled(experiments.ProjectSSHKey) answers 404 to every method while git.project_ssh_key is off",
	{OperationID: "project.github.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/git/ssh-key"}:                                             "same as GET /api/v1/projects/{id}/git/ssh-key: experimentEnabled(experiments.ProjectSSHKey) answers 404 to every method while git.project_ssh_key is off",
	{OperationID: "project.github.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/git/ssh-known-hosts"}:                                        "same as GET /api/v1/projects/{id}/git/ssh-key: experimentEnabled(experiments.ProjectSSHKey) answers 404 to every method while git.project_ssh_key is off",
	{OperationID: "project.github.write", Method: "POST", Pattern: "/api/v1/projects/{id}/git/ssh-known-hosts/scan"}:                                  "same as GET /api/v1/projects/{id}/git/ssh-key: experimentEnabled(experiments.ProjectSSHKey) answers 404 to every method while git.project_ssh_key is off",
	{OperationID: "project.workspacemigrate", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace-migrations"}:                                  "requireExperiment(experiments.WorkspaceMigration) answers 404 to every method while hub.workspace_migration is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestProjectWorkspaceMigration_FullFlowAndGuards enables it",
	{OperationID: "project.workspacemigrate", Method: "GET", Pattern: "/api/v1/projects/{id}/workspace-migrations/latest"}:                            "same as POST /api/v1/projects/{id}/workspace-migrations: requireExperiment(experiments.WorkspaceMigration) answers 404 to every method while hub.workspace_migration is off",
	{OperationID: "hub.workspacemigrate.resolve", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace-migrations/{mid}/resolve"}:                "same as POST /api/v1/projects/{id}/workspace-migrations: requireExperiment(experiments.WorkspaceMigration) answers 404 to every method while hub.workspace_migration is off; TestProjectWorkspaceMigration_ResolveAndReconciler enables it",
	{OperationID: "project.workspacemigrate", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate"}:                "same as POST /api/v1/projects/{id}/workspace-migrations: requireExperiment(experiments.WorkspaceMigration) answers 404 to every method while hub.workspace_migration is off",
	{OperationID: "agent.mcpauth.read", Method: "GET", Pattern: "/api/v1/agents/{id}/mcp-auth/servers"}:                                               "same as POST /api/v1/agents/{id}/mcp-auth/attempts: experimentEnabled(experiments.MCPClientAuth) answers 404 to every method while hub.mcp_client_auth is off",
	{OperationID: "agent.mcpauth.create", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts"}:                                           "experimentEnabled(experiments.MCPClientAuth) answers 404 to every method while hub.mcp_client_auth is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestMCPAuth_EndToEndAndAuthz enables it",
	{OperationID: "agent.mcpauth.read", Method: "GET", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts"}:                                              "same as POST /api/v1/agents/{id}/mcp-auth/attempts: experimentEnabled(experiments.MCPClientAuth) answers 404 to every method while hub.mcp_client_auth is off",
	{OperationID: "agent.mcpauth.read", Method: "GET", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}"}:                                  "same as POST /api/v1/agents/{id}/mcp-auth/attempts: experimentEnabled(experiments.MCPClientAuth) answers 404 to every method while hub.mcp_client_auth is off",
	{OperationID: "agent.mcpauth.authorizationlink", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/authorization-link"}: "same as POST /api/v1/agents/{id}/mcp-auth/attempts: experimentEnabled(experiments.MCPClientAuth) answers 404 to every method while hub.mcp_client_auth is off",
	{OperationID: "agent.mcpauth.check", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/check"}:                          "same as POST /api/v1/agents/{id}/mcp-auth/attempts: experimentEnabled(experiments.MCPClientAuth) answers 404 to every method while hub.mcp_client_auth is off",
	{OperationID: "agent.mcpauth.cancel", Method: "POST", Pattern: "/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/cancel"}:                        "same as POST /api/v1/agents/{id}/mcp-auth/attempts: experimentEnabled(experiments.MCPClientAuth) answers 404 to every method while hub.mcp_client_auth is off",
	{OperationID: "project.messagepolicy.read", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies"}:                                     "experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.read", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}"}:                          "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.create", Method: "POST", Pattern: "/api/v1/projects/{id}/message-policies"}:                                  "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.update", Method: "PATCH", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}"}:                      "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.delete", Method: "DELETE", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}"}:                     "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.test", Method: "POST", Pattern: "/api/v1/projects/{id}/message-policies/test"}:                               "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.test", Method: "POST", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}/test"}:                    "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.decisions", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies/decisions"}:                      "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "project.messagepolicy.decisions", Method: "GET", Pattern: "/api/v1/projects/{id}/message-policies/{policyId}/decisions"}:           "same as the GET /api/v1/projects/{id}/message-policies entry above: experimentEnabled(experiments.MessagePolicies) answers 404 to every method while hub.message_policies is off; TestMessagePolicyAuthz_Target7_CredentialMatrix drives 405 checks with it on",
	{OperationID: "trigger.proposals.read", Method: "GET", Pattern: "/api/v1/projects/{projectId}/rule-proposals"}:                                    "requireExperiment(experiments.RuleProposals) answers 404 to every method while hub.rule_proposals is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestRuleProposals_ApproveRejectRefusalMatrix drives 405 checks with it on",
	{OperationID: "trigger.proposals.read", Method: "GET", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}"}:                               "same as the GET /api/v1/projects/{projectId}/rule-proposals entry above: requireExperiment(experiments.RuleProposals) answers 404 to every method while hub.rule_proposals is off; TestRuleProposals_ApproveRejectRefusalMatrix drives 405 checks with it on",
	{OperationID: "trigger.proposals.approve", Method: "POST", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}/approve"}:                   "same as the GET /api/v1/projects/{projectId}/rule-proposals entry above: requireExperiment(experiments.RuleProposals) answers 404 to every method while hub.rule_proposals is off; TestRuleProposals_ApproveRejectRefusalMatrix drives 405 checks with it on",
	{OperationID: "trigger.proposals.reject", Method: "POST", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}/reject"}:                     "same as the GET /api/v1/projects/{projectId}/rule-proposals entry above: requireExperiment(experiments.RuleProposals) answers 404 to every method while hub.rule_proposals is off; TestRuleProposals_ApproveRejectRefusalMatrix drives 405 checks with it on",
	{OperationID: "trigger.proposals.withdraw", Method: "POST", Pattern: "/api/v1/projects/{projectId}/rule-proposals/{id}/withdraw"}:                 "same as the GET /api/v1/projects/{projectId}/rule-proposals entry above: requireExperiment(experiments.RuleProposals) answers 404 to every method while hub.rule_proposals is off; TestRuleProposals_ApproveRejectRefusalMatrix drives 405 checks with it on",
	{OperationID: "inbox.message.delivery.read", Method: "GET", Pattern: "/api/v1/messages/{id}/delivery"}:                                            "requireExperiment(experiments.MessageDeliveryStatus) answers 404 to every method while hub.message_delivery_status is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestMessageDeliveryStatus_AuthzAndExperiment drives GET with it on",
	{OperationID: "project.systemoneinstances.available", Method: "GET", Pattern: "/api/v1/projects/{id}/system-one/available-instances"}:             "experimentEnabled(experiments.SystemOne) && experimentEnabled(experiments.MessagePolicies) answers 404 to every method while either experiment is off; TestProjectSystemOneAvailableInstances_AuthzAndNoSecretLeakage drives 405 checks with both on",
	{OperationID: "project.systemone.evaluate", Method: "POST", Pattern: "/api/v1/projects/{id}/system-one/evaluations"}:                              "experimentEnabled(experiments.SystemOne) && experimentEnabled(experiments.SystemOneEvaluate) answers 404 to every method while either experiment is off; TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate drives 405 checks with both on",
	{OperationID: "project.systemone.evaluationinstances.list", Method: "GET", Pattern: "/api/v1/projects/{id}/system-one/evaluation-instances"}:      "experimentEnabled(experiments.SystemOne) && experimentEnabled(experiments.SystemOneEvaluate) answers 404 to every method while either experiment is off; TestProjectSystemOneEvaluationInstances_RefusalMatrixZeroIO drives 405 checks with both on",
	{OperationID: "role.binding.effectivepermissions", Method: "GET", Pattern: "/api/v1/admin/effective-permissions"}:                                 "requireExperiment(experiments.EffectivePermissions) answers 404 to every method while hub.effective_permissions is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestAdminEffectivePermissions_CallerGates drives 405 checks with it on",
	{OperationID: "role.binding.effectivepermissions", Method: "HEAD", Pattern: "/api/v1/admin/effective-permissions"}:                                "same as the GET /api/v1/admin/effective-permissions entry above: requireExperiment(experiments.EffectivePermissions) answers 404 to every method while hub.effective_permissions is off; TestAdminEffectivePermissions_CallerGates drives 405 checks with it on",
	{OperationID: "artifact.app.load", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/load"}:                                                    "handleApp (pkg/artifacts/apps.go) answers 404 experiment_disabled to every method while hub.artifacts_apps is off, so the undeclared method gets 404, not 405",
	{OperationID: "artifact.app.invoke", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/requests"}:                                              "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.modify", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/modify"}:                                                "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/requests"}:                                                 "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/requests/{requestId}"}:                                     "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/requests/{requestId}/wait"}:                                "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.respond", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/requests/{requestId}/response"}:                        "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/app/handlers"}:                                             "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/handlers"}:                                             "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/app/handlers/{action}"}:                                 "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.handlers", Method: "POST", Pattern: "/api/v1/artifacts/{id}/app/handlers/test"}:                                       "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.state.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/app/state"}:                                              "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.app.state.write", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/app/state"}:                                             "same as POST /api/v1/artifacts/{id}/app/load: handleApp answers 404 experiment_disabled to every method while hub.artifacts_apps is off",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion"}:                                   "handleHTMLDiscussion (pkg/artifacts/html_discussion.go) answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off, so the undeclared method gets 404, not 405",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/threads/{threadId}"}:                "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/comments"}:                          "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.read", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/presence"}:                          "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.presence", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/html-discussion/presence/{tabId}"}:              "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.presence", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/html-discussion/presence/{tabId}"}:           "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "GET", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending"}:                          "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "POST", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending"}:                         "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending/{itemId}"}:                 "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "DELETE", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending/{itemId}"}:              "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "POST", Pattern: "/api/v1/artifacts/{id}/html-discussion/pending/discard"}:                 "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "POST", Pattern: "/api/v1/artifacts/{id}/html-discussion/submit"}:                          "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/html-discussion/threads/{threadId}/tag"}:           "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "artifact.htmldiscussion.write", Method: "PATCH", Pattern: "/api/v1/artifacts/{id}/html-discussion/threads/{threadId}"}:             "same as GET /api/v1/artifacts/{id}/html-discussion: handleHTMLDiscussion answers 404 experiment_disabled to every method while hub.artifacts_html_reviews is off",
	{OperationID: "agent.portaccess", Method: "GET", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                                               "proxyAgentPort forwards every HTTP method to the tunnel (see the entry's own comment in catalog.go); the only method-based step is that GET and HEAD of the bare .../proxy URL get a 308 to .../proxy/ (ptone/scion#5566), so there is still no unsupported method to control against",
	{OperationID: "agent.portaccess", Method: "POST", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                                              "same as the GET .../proxy entry above: proxyAgentPort accepts every method by design",
	{OperationID: "agent.portaccess", Method: "PUT", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                                               "same as the GET .../proxy entry above: proxyAgentPort accepts every method by design",
	{OperationID: "agent.portaccess", Method: "DELETE", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                                            "same as the GET .../proxy entry above: proxyAgentPort accepts every method by design",
	{OperationID: "agent.portaccess", Method: "GET", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy/{subpath}"}:                                     "same as the GET .../proxy entry above: proxyAgentPort accepts every method by design",
	{OperationID: "agent.secrets.access", Method: "GET", Pattern: "/api/v1/agents/{id}/secrets"}:                                                      "handleAgentSecrets (handlers_env_secrets.go) answers 501 when no secrets backend is configured, before it looks at the method or the key; testServer configures no secrets backend, so every method gets the same 501",
	{OperationID: "agent.secrets.access", Method: "GET", Pattern: "/api/v1/agents/{id}/secrets/{key}"}:                                                "same as the GET .../secrets control entry above",
	{OperationID: "agent.secrets.access", Method: "PUT", Pattern: "/api/v1/agents/{id}/secrets/{key}"}:                                                "same as the GET .../secrets control entry above",
	{OperationID: "agent.secrets.access", Method: "DELETE", Pattern: "/api/v1/agents/{id}/secrets/{key}"}:                                             "same as the GET .../secrets control entry above",
	{OperationID: "hub.policies.removed", Method: "GET", Pattern: "/api/v1/policies"}:                                                                 "handlePolicies (handlers_policies.go) answers 410 Gone for every method by design; there is no unsupported method to control against",
	{OperationID: "hub.policies.removed", Method: "GET", Pattern: "/api/v1/policies/{id}"}:                                                            "handlePolicyRoutes (handlers_policies.go) answers 410 Gone for every method by design, the same as the GET /api/v1/policies entry above",
	{OperationID: "user.session.logout", Method: "POST", Pattern: "/api/v1/auth/logout"}:                                                              "handleAuthLogout accepts every method idempotently, so there is no unsupported method to control against",
	{OperationID: "broker.messagefailures.report", Method: "POST", Pattern: "/api/v1/runtime-brokers/{id}/message-failures"}:                          "handleRuntimeBrokerByIDInternal (handlers_runtime_brokers.go) matches subPath==\"message-failures\" && method==POST as a single condition; any other method falls through to the \"RuntimeBroker resource\" 404, never a 405",
	{OperationID: "broker.heartbeat", Method: "POST", Pattern: "/api/v1/runtime-brokers/{id}/heartbeat"}:                                              "handleRuntimeBrokerByIDInternal (handlers_runtime_brokers.go) matches subPath==\"heartbeat\" && method==POST as a single condition; any other method falls through to the \"RuntimeBroker resource\" 404, never a 405",
	{OperationID: "broker.read", Method: "GET", Pattern: "/api/v1/runtime-brokers/{id}/projects"}:                                                     "handleRuntimeBrokerByIDInternal (handlers_runtime_brokers.go) matches subPath==\"projects\" && method==GET as a single condition; any other method falls through to the \"RuntimeBroker resource\" 404, never a 405",
	{OperationID: "gcp.identity.verify", Method: "POST", Pattern: "/api/v1/gcp-service-accounts/{id}/verify"}:                                         "HandleGCPServiceAccountByID (pkg/hub/gcp/handlers_gcp_identity_scoped.go) matches on action==\"verify\" && method==POST as a single condition; any other method on the same action falls through to the generic \"action not found\" 404, never a 405",
	{OperationID: "gcp.identity.read", Method: "GET", Pattern: "/api/v1/projects/{id}/gcp-service-accounts/{saId}/status"}:                            "HandleProjectGCPServiceAccountByID (pkg/hub/gcp/handlers_gcp_identity.go) matches on action==\"status\" && method==GET as a single condition; any other method on the same action falls through to the generic \"GCP Service Account action\" 404, never a 405",
	{OperationID: "chat.decisionprompt.dismiss", Method: "POST", Pattern: "/api/v1/decision-prompts/{messageId}/dismiss"}:                             "handleDecisionPromptRoutes (decisions_batch.go) answers 404 to every method while web.decisions is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestDecisionPromptDismiss_Authorization drives the route with it on",
	{OperationID: "chat.commandrequest.read", Method: "GET", Pattern: "/api/v1/command-requests/{id}"}:                                                "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 to every method while hub.command_requests is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestCommandRequests_EndToEnd drives the route with it on",
	{OperationID: "chat.commandrequest.approve", Method: "POST", Pattern: "/api/v1/command-requests/{id}/approve"}:                                    "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 to every method while hub.command_requests is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestCommandRequests_EndToEnd drives the route with it on",
	{OperationID: "chat.commandrequest.output", Method: "GET", Pattern: "/api/v1/command-requests/{id}/output"}:                                       "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 to every method while hub.command_requests is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestCommandRequestOutput_AuthzAndSharing drives the route with it on",
	{OperationID: "chat.commandrequest.frommessage", Method: "POST", Pattern: "/api/v1/command-requests/from-message"}:                                "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 to every method while hub.command_requests is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestCommandRequests_FromMessage_EndToEnd drives the route with it on",
	{OperationID: "chat.commandrequest.dismiss", Method: "POST", Pattern: "/api/v1/command-requests/{id}/dismiss"}:                                    "handleCommandRequestRoutes (command_requests_handlers.go) answers 404 to every method while hub.command_requests is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestCommandRequests_DismissAndWithdraw drives the route with it on",
	{OperationID: "project.workspace.read", Method: "GET", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}"}:                                  "handleProjectWorkspaceUploads (uploads_handlers.go) answers 404 to every method while hub.large_uploads is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestWorkspaceUploads_HappyPathSHA256AndPartialHidden drives the route with it on",
	{OperationID: "project.workspace.write", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace/uploads"}:                                      "same as the GET workspace/uploads/{sid} entry above: handleProjectWorkspaceUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "project.workspace.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}"}:                                 "same as the GET workspace/uploads/{sid} entry above: handleProjectWorkspaceUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "project.workspace.write", Method: "POST", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}/complete"}:                       "same as the GET workspace/uploads/{sid} entry above: handleProjectWorkspaceUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "project.workspace.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/workspace/uploads/{sid}"}:                              "same as the GET workspace/uploads/{sid} entry above: handleProjectWorkspaceUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "project.shareddir.read", Method: "GET", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}"}:                         "handleProjectSharedDirUploads (uploads_handlers.go) answers 404 to every method while hub.large_uploads is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestSharedDirUploads_HappyPathSHA256AndPartialHidden drives the route with it on",
	{OperationID: "project.shareddir.write", Method: "POST", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads"}:                             "same as the GET shared-dirs/{name}/uploads/{sid} entry above: handleProjectSharedDirUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "project.shareddir.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}"}:                        "same as the GET shared-dirs/{name}/uploads/{sid} entry above: handleProjectSharedDirUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "project.shareddir.write", Method: "POST", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}/complete"}:              "same as the GET shared-dirs/{name}/uploads/{sid} entry above: handleProjectSharedDirUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "project.shareddir.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}"}:                     "same as the GET shared-dirs/{name}/uploads/{sid} entry above: handleProjectSharedDirUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.project", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads"}:                                      "handleChatAttachmentUploads (uploads_chat_handlers.go) answers 404 to every method while hub.large_uploads is off, which is the case in this test server, so the undeclared method gets 404, not 405; TestChatUploads_HappyPathSHA256AndPreAllocatedID drives the route with it on",
	{OperationID: "chat.attachment.upload.project", Method: "PUT", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                 "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.project", Method: "GET", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                                 "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.project", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads/{sid}/complete"}:                       "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.project", Method: "DELETE", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                              "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.noproject", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads"}:                                    "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.noproject", Method: "PUT", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                               "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.noproject", Method: "GET", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                               "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.noproject", Method: "POST", Pattern: "/api/v1/chat/attachments/uploads/{sid}/complete"}:                     "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "chat.attachment.upload.noproject", Method: "DELETE", Pattern: "/api/v1/chat/attachments/uploads/{sid}"}:                            "same as the POST chat/attachments/uploads entry above: handleChatAttachmentUploads answers 404 to every method while hub.large_uploads is off",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/ServiceProviderConfig"}:                                                "serveSCIMAuth (scim_auth.go) runs in UnifiedAuthMiddleware Step 0 and answers 404 to every method while hub.scim_provisioning or opsettings.SCIMConfig.Enabled is off (the case in this test server), so the undeclared method gets 404 before mux dispatch; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with SCIM enabled and a scion_scim_* token",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/ResourceTypes"}:                                                        "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/ResourceTypes/{id}"}:                                                   "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/Schemas"}:                                                              "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.discovery.read", Method: "GET", Pattern: "/scim/v2/Schemas/{id}"}:                                                         "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.users.read", Method: "GET", Pattern: "/scim/v2/Users"}:                                                                    "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.users.read", Method: "GET", Pattern: "/scim/v2/Users/{id}"}:                                                               "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.users.create", Method: "POST", Pattern: "/scim/v2/Users"}:                                                                 "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.users.update", Method: "PUT", Pattern: "/scim/v2/Users/{id}"}:                                                             "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.users.update", Method: "PATCH", Pattern: "/scim/v2/Users/{id}"}:                                                           "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.users.delete", Method: "DELETE", Pattern: "/scim/v2/Users/{id}"}:                                                          "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.groups.read", Method: "GET", Pattern: "/scim/v2/Groups"}:                                                                  "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.groups.read", Method: "GET", Pattern: "/scim/v2/Groups/{id}"}:                                                             "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.groups.create", Method: "POST", Pattern: "/scim/v2/Groups"}:                                                               "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.groups.update", Method: "PUT", Pattern: "/scim/v2/Groups/{id}"}:                                                           "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.groups.update", Method: "PATCH", Pattern: "/scim/v2/Groups/{id}"}:                                                         "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "hub.scim.groups.delete", Method: "DELETE", Pattern: "/scim/v2/Groups/{id}"}:                                                        "same as GET /scim/v2/ServiceProviderConfig above: serveSCIMAuth answers 404 to every method while SCIM is off; TestSCIMEndpoints_DiscoveryAndAuth drives 405 checks with it on",
	{OperationID: "presence.update", Method: "POST", Pattern: "/api/v1/presence"}:                                                                     "requireExperiment(hub.user_presence) answers 404 to every method before method dispatch while off in this test server; TestUserPresence_EndToEndAndSecurityInvariants enables it and drives POST",
	{OperationID: "presence.offline", Method: "POST", Pattern: "/api/v1/presence/offline"}:                                                            "requireExperiment(hub.user_presence) answers 404 to every method before method dispatch while off in this test server; TestUserPresence_EndToEndAndSecurityInvariants enables it and drives POST",
}

// suffixCheckExclusions lists HTTP catalog entry points for which
// TestCatalogHTTPEntryPoints_LiveMethodCheck does not require "the declared
// method at pattern + '/<bogus-segment>' returns 404 or 405" (the third,
// path-suffix check — see the doc comment on the test). Each entry names the
// live handler branch that accepts, or ignores, a trailing path segment the
// catalog pattern does not declare, discovered by actually probing it, not
// by assumption. This check is intentionally narrower than "no route should
// ever accept an undeclared suffix" — see the test's doc comment for what it
// does and does not prove.
var suffixCheckExclusions = map[liveInventoryKey]string{
	{OperationID: "hub.branding.harnessicons.read", Method: "GET", Pattern: "/api/v1/admin/branding/harness-icons"}:              "appending a single segment routes to sibling GET /api/v1/admin/branding/harness-icons/{key}, which accepts any valid harness key and returns 200 with effectiveSource:\"none\" when unconfigured",
	{OperationID: "artifact.version.upload", Method: "PUT", Pattern: "/api/v1/artifacts/{id}/versions/{seq}/files/{path}"}:       "the file path is every segment after files/, so the bogus suffix becomes part of the file path, and the fixture's version 1 is ready, so handlePutFile (pkg/artifacts/versions.go) answers 409 conflict (not pending) before it looks the file up",
	{OperationID: "secret.read", Method: "GET", Pattern: "/api/v1/secrets/{key}"}:                                                "handleSecretByKey (handlers_env_secrets.go) extracts the key with extractID, which truncates at the first '/' after the prefix and discards the suffix, so the request proceeds on the bare key; with no secret backend configured in testServer, getSecret then panics on a nil backend, recovered as a 500 — not a 404/405, but unrelated to the suffix, which the truncation already removed",
	{OperationID: "secret.write", Method: "PUT", Pattern: "/api/v1/secrets/{key}"}:                                               "extractID truncates the suffix the same way as secret.read above, but setSecret checks the request body's value field before ever touching the secret backend; this test's generic empty PUT body always fails that check with 400 \"value is required\", the same 400 the bare path gets",
	{OperationID: "secret.write", Method: "DELETE", Pattern: "/api/v1/secrets/{key}"}:                                            "extractID truncates the suffix the same way as secret.read above; deleteSecret then panics on a nil secret backend the same way getSecret does, recovered as a 500",
	{OperationID: "hub.githubapp.update", Method: "PUT", Pattern: "/api/v1/github-app/installations/{id}"}:                       "parseInstallationIDFromPath (handlers_github_app.go) runs strconv.ParseInt on the entire remainder of the path, not just a leading segment, so a suffix makes parsing fail; the handler answers 400 \"invalid installation ID\", rejecting the suffix rather than ignoring it",
	{OperationID: "hub.githubapp.update", Method: "DELETE", Pattern: "/api/v1/github-app/installations/{id}"}:                    "same as the PUT installations/{id} entry above",
	{OperationID: "hub.githubapp.read", Method: "GET", Pattern: "/api/v1/github-app/installations/{id}"}:                         "same as the PUT installations/{id} entry above",
	{OperationID: "quota.read", Method: "GET", Pattern: "/api/v1/admin/entitlements/{id}"}:                                       "handleAdminEntitlementByID (handlers_quota.go) extracts the ID with extractID, which truncates at the first '/' after the prefix and discards the suffix, so the request proceeds on the real, un-suffixed ID and returns the entitlement (200) exactly as if the suffix were absent",
	{OperationID: "quota.update", Method: "PUT", Pattern: "/api/v1/admin/entitlements/{id}"}:                                     "same truncation as the GET entitlements/{id} entry above; this test's generic empty PUT body then fails updateEntitlement's validation with 400 before the (correctly extracted) ID is used for anything — the same 400 the bare path gets",
	{OperationID: "quota.delete", Method: "DELETE", Pattern: "/api/v1/admin/entitlements/{id}"}:                                  "same truncation as the GET entitlements/{id} entry above; deleteEntitlement then deletes the real, un-suffixed entitlement (204) exactly as if the suffix were absent",
	{OperationID: "quota.read", Method: "GET", Pattern: "/api/v1/admin/limits/{id}"}:                                             "handleAdminLimitByID (handlers_quota.go) splits on the first '/' and only special-cases a second segment of exactly \"entitlements\"; any other suffix is silently discarded, and the request proceeds on the real, un-suffixed ID",
	{OperationID: "quota.update", Method: "PUT", Pattern: "/api/v1/admin/limits/{id}"}:                                           "handleAdminLimitByID discards the suffix the same way as quota.read above; with a valid update body (see bodyOverrides) updateLimitDefinition succeeds on the real, un-suffixed ID and returns 200 exactly as if the suffix were absent",
	{OperationID: "quota.delete", Method: "DELETE", Pattern: "/api/v1/admin/limits/{id}"}:                                        "handleAdminLimitByID discards the suffix the same way as quota.read above; deleteLimitDefinition then fails deleting a limit this test's fixture entitlement still references, mapped to 400 — the same 400 happens on the bare path, independent of the suffix",
	{OperationID: "secret.read", Method: "GET", Pattern: "/api/v1/secrets"}:                                                      "the by-key route \"/api/v1/secrets/\" registers as a prefix, so a suffix on this bare collection route falls through to handleSecretByKey with the suffix as the key; getSecret then panics on a nil secret backend, recovered as a 500",
	{OperationID: "hub.lifecyclehooks.read", Method: "GET", Pattern: "/api/v1/admin/lifecycle-hooks"}:                            "the by-ID route \"/api/v1/admin/lifecycle-hooks/\" registers as a prefix, so a suffix on this bare collection route falls through to handleAdminLifecycleHookByID with the suffix as the ID; getLifecycleHook then 400s failing to parse it as a UUID",
	{OperationID: "hub.githubapp.read", Method: "GET", Pattern: "/api/v1/github-app/installations"}:                              "the by-ID route \"/api/v1/github-app/installations/\" registers as a prefix, so a suffix on this bare collection route falls through to handleGitHubAppInstallationByIDRead with the suffix as the ID; parseInstallationIDFromPath then 400s \"invalid installation ID\" failing to parse it as an integer",
	{OperationID: "chat.star.list", Method: "GET", Pattern: "/api/v1/chat/stars"}:                                                "the by-ID route \"/api/v1/chat/stars/\" registers as a prefix, so a suffix on this bare collection route falls through to handleChatStarRoutes with the suffix as the message ID; parseStarMessageID then 400s (the design's answer for a malformed message ID)",
	{OperationID: "agent.stopall", Method: "POST", Pattern: "/api/v1/agents/stop-all"}:                                           "handleAgentByID checks id == \"stop-all\" before it looks at anything after that segment, so a suffix is silently ignored and stop-all runs exactly as it would on the bare path",
	{OperationID: "quota.read", Method: "GET", Pattern: "/api/v1/admin/usage/{limit}"}:                                           "handleAdminUsageByLimit (handlers_quota.go) extracts limitID with extractID, which truncates at the first '/' and discards everything after it, so the suffix never reaches the lookup",
	{OperationID: "quota.read", Method: "GET", Pattern: "/api/v1/admin/limits/{id}/entitlements"}:                                "handleAdminLimitByID (handlers_quota.go) dispatches to the entitlement list only when the second segment is exactly \"entitlements\"; with a further suffix the remainder is not \"entitlements\", so the request falls through to the limit definition GET on the real ID (200)",
	{OperationID: "role.binding.read", Method: "GET", Pattern: "/api/v1/admin/role-bindings/user/{userId}"}:                      "handleAdminRoleBindingByID's \"user/\" branch (handlers_roles.go) takes the entire remaining path as the user ID with no further splitting; a nonexistent literal ID, suffixed or not, just returns an empty binding list (200), never a 404",
	{OperationID: "env.read", Method: "GET", Pattern: "/api/v1/env/{key}"}:                                                       "handleEnvVarByKey (handlers_env_secrets.go) extracts the key with extractID, which truncates at the first '/' and discards everything after it, so the suffix never reaches the lookup",
	{OperationID: "agent.metrics.read", Method: "GET", Pattern: "/api/v1/metrics/session/{id}"}:                                  "handleSessionMetrics (handlers_session_metrics.go) extracts the ID with extractID, which truncates at the first '/' and discards everything after it, so the suffix never reaches the lookup",
	{OperationID: "env.user.read", Method: "GET", Pattern: "/api/v1/env/{key}"}:                                                  "handleEnvVarByKey extracts the key with extractID, which truncates at the first '/' and discards the suffix, as for env.read; the request proceeds on the bare key (the same answer the bare path gets)",
	{OperationID: "env.user.write", Method: "PUT", Pattern: "/api/v1/env/{key}"}:                                                 "extractID truncates the suffix and setEnvVar answers the generic empty body with 400 \"value is required\", the same 400 the bare path gets",
	{OperationID: "env.user.write", Method: "DELETE", Pattern: "/api/v1/env/{key}"}:                                              "handleEnvVarByKey extracts the key with extractID, which truncates at the first '/' and discards the suffix, as for env.read; the request proceeds on the bare key (the same answer the bare path gets)",
	{OperationID: "secret.user.read", Method: "GET", Pattern: "/api/v1/secrets"}:                                                 "as for secret.read on /api/v1/secrets: the by-key prefix route takes the suffix as a key, and the nil secret backend panics, recovered as a 500",
	{OperationID: "secret.user.read", Method: "GET", Pattern: "/api/v1/secrets/{key}"}:                                           "as for secret.read: extractID truncates the suffix and, with no secret backend in testServer, the handler panics on the nil backend, recovered as a 500, unrelated to the suffix",
	{OperationID: "secret.user.write", Method: "PUT", Pattern: "/api/v1/secrets/{key}"}:                                          "as for secret.write PUT: extractID truncates the suffix and setSecret answers the generic empty body with 400 \"value is required\", the same 400 the bare path gets",
	{OperationID: "secret.user.write", Method: "PATCH", Pattern: "/api/v1/secrets/{key}"}:                                        "as for secret.write DELETE: extractID truncates the suffix and the handler panics on the nil secret backend, recovered as a 500",
	{OperationID: "secret.user.write", Method: "DELETE", Pattern: "/api/v1/secrets/{key}"}:                                       "as for secret.write DELETE: extractID truncates the suffix and the handler panics on the nil secret backend, recovered as a 500",
	{OperationID: "env.hub.read", Method: "GET", Pattern: "/api/v1/env/{key}"}:                                                   "handleEnvVarByKey extracts the key with extractID, which truncates at the first '/' and discards the suffix, as for env.read; the request proceeds on the bare key (the same answer the bare path gets)",
	{OperationID: "env.hub.write", Method: "PUT", Pattern: "/api/v1/env/{key}"}:                                                  "extractID truncates the suffix and setEnvVar answers the generic empty body with 400 \"value is required\", the same 400 the bare path gets",
	{OperationID: "env.hub.write", Method: "DELETE", Pattern: "/api/v1/env/{key}"}:                                               "handleEnvVarByKey extracts the key with extractID, which truncates at the first '/' and discards the suffix, as for env.read; the request proceeds on the bare key (the same answer the bare path gets)",
	{OperationID: "secret.hub.read", Method: "GET", Pattern: "/api/v1/secrets"}:                                                  "as for secret.read on /api/v1/secrets: the by-key prefix route takes the suffix as a key, and the nil secret backend panics, recovered as a 500",
	{OperationID: "secret.user.pending.read", Method: "GET", Pattern: "/api/v1/secrets"}:                                         "as for secret.read on /api/v1/secrets: the by-key prefix route takes the suffix as a key, and the nil secret backend panics, recovered as a 500",
	{OperationID: "secret.hub.read", Method: "GET", Pattern: "/api/v1/secrets/{key}"}:                                            "as for secret.read: extractID truncates the suffix and, with no secret backend in testServer, the handler panics on the nil backend, recovered as a 500, unrelated to the suffix",
	{OperationID: "secret.hub.write", Method: "PUT", Pattern: "/api/v1/secrets/{key}"}:                                           "as for secret.write PUT: extractID truncates the suffix and setSecret answers the generic empty body with 400 \"value is required\", the same 400 the bare path gets",
	{OperationID: "secret.hub.write", Method: "PATCH", Pattern: "/api/v1/secrets/{key}"}:                                         "as for secret.write DELETE: extractID truncates the suffix and the handler panics on the nil secret backend, recovered as a 500",
	{OperationID: "secret.hub.write", Method: "DELETE", Pattern: "/api/v1/secrets/{key}"}:                                        "as for secret.write DELETE: extractID truncates the suffix and the handler panics on the nil secret backend, recovered as a 500",
	{OperationID: "agent.secret.read", Method: "GET", Pattern: "/api/v1/secrets"}:                                                "as for secret.read on /api/v1/secrets: the by-key prefix route takes the suffix as a key, and the nil secret backend panics, recovered as a 500",
	{OperationID: "agent.secret.read", Method: "GET", Pattern: "/api/v1/secrets/{key}"}:                                          "as for secret.read: extractID truncates the suffix and, with no secret backend in testServer, the handler panics on the nil backend, recovered as a 500, unrelated to the suffix",
	{OperationID: "agent.secret.write", Method: "PUT", Pattern: "/api/v1/secrets/{key}"}:                                         "as for secret.write PUT: extractID truncates the suffix and setSecret answers the generic empty body with 400 \"value is required\", the same 400 the bare path gets",
	{OperationID: "agent.secret.write", Method: "PATCH", Pattern: "/api/v1/secrets/{key}"}:                                       "as for secret.write DELETE: extractID truncates the suffix and the handler panics on the nil secret backend, recovered as a 500",
	{OperationID: "agent.secret.write", Method: "DELETE", Pattern: "/api/v1/secrets/{key}"}:                                      "as for secret.write DELETE: extractID truncates the suffix and the handler panics on the nil secret backend, recovered as a 500",
	{OperationID: "hub.lifecyclehooks.read", Method: "GET", Pattern: "/api/v1/admin/lifecycle-hooks/{id}"}:                       "handleAdminLifecycleHookByID (handlers_lifecycle_hooks.go) extracts the ID with extractID, which truncates at the first '/' and discards everything after it, so the suffix never reaches getLifecycleHook's lookup",
	{OperationID: "hub.lifecyclehooks.update", Method: "PUT", Pattern: "/api/v1/admin/lifecycle-hooks/{id}"}:                     "handleAdminLifecycleHookByID truncates the suffix with extractID the same way as the GET entry above, so the update runs on the real ID; its result (409 for the empty body's version check) is the same as on the bare path",
	{OperationID: "hub.lifecyclehooks.update", Method: "DELETE", Pattern: "/api/v1/admin/lifecycle-hooks/{id}"}:                  "handleAdminLifecycleHookByID truncates the suffix with extractID the same way as the GET entry above, so a suffixed DELETE would delete the real hook (204) exactly as the bare path does, and leave the positive check nothing to delete",
	{OperationID: "group.member.remove", Method: "DELETE", Pattern: "/api/v1/groups/{id}/members/{memberType}/{memberId}"}:       "handleGroupMemberByID (handlers_groups.go) splits memberPath into at most two parts, so a trailing suffix is appended onto memberID as one string rather than forming a separate segment; the resulting lookup fails with 400, not a routing 404",
	{OperationID: "hub.config.update", Method: "DELETE", Pattern: "/api/v1/admin/server-config/sections/{id}"}:                   "handleAdminServerConfigSectionReset (admin_settings.go) requires OperationalSettings and 400s \"Section reset requires DB-backed operational settings\" before it ever parses the section name from the path; testServer wires no OperationalSettings, so the same 400 happens on the bare path, independent of the suffix",
	{OperationID: "hub.maintenance.execute", Method: "POST", Pattern: "/api/v1/admin/maintenance/operations/{id}/run"}:           "handleAdminMaintenanceOps (admin_maintenance.go) splits the sub-path into at most three parts, so a fourth segment is absorbed into the \"run\" branch's own remainder rather than changing dispatch; combined with this entry's deliberate cross-category key (see patternOverrides), the resulting 400 is the same category-mismatch rejection as the bare path",
	{OperationID: "hub.metrics.read", Method: "GET", Pattern: "/api/v1/metrics/{name}"}:                                          "the metrics dashboard is not configured in testServer (no telemetry project ID); the resulting pre-dispatch 503 fires before path structure is examined, the same limitation the positive check documents in the test's doc comment",
	{OperationID: "chat.attachment.download.project", Method: "GET", Pattern: "/api/v1/chat/attachments/{id}"}:                   "handleAttachmentDownload needs an attachment storage backend testServer does not configure; it answers before it looks at the id (404, the answer for an unknown id, when the artifact service is configured; 503 otherwise), regardless of the suffix",
	{OperationID: "agent.portaccess", Method: "GET", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                          "proxyAgentPort forwards the entire remaining path as part of the proxied request; the only path-based step is the 308 from the bare .../proxy URL to .../proxy/ (ptone/scion#5566), so a suffix is always proxied, never routed — the same design already excluded from the control check above",
	{OperationID: "agent.portaccess", Method: "POST", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                         "same as the GET .../proxy suffix entry above",
	{OperationID: "agent.portaccess", Method: "PUT", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                          "same as the GET .../proxy suffix entry above",
	{OperationID: "agent.portaccess", Method: "DELETE", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy"}:                       "same as the GET .../proxy suffix entry above",
	{OperationID: "agent.portaccess", Method: "GET", Pattern: "/api/v1/agents/{id}/ports/{port}/proxy/{subpath}"}:                "same as the GET .../proxy suffix entry above",
	{OperationID: "agent.secrets.access", Method: "GET", Pattern: "/api/v1/agents/{id}/secrets"}:                                 "handleAgentSecrets (handlers_env_secrets.go) answers 501 when no secrets backend is configured, before it looks at the key; testServer configures no secrets backend, so a suffixed path gets the same 501 as the bare one",
	{OperationID: "agent.secrets.access", Method: "GET", Pattern: "/api/v1/agents/{id}/secrets/{key}"}:                           "same as the GET .../secrets suffix entry above",
	{OperationID: "agent.secrets.access", Method: "PUT", Pattern: "/api/v1/agents/{id}/secrets/{key}"}:                           "same as the GET .../secrets suffix entry above",
	{OperationID: "agent.secrets.access", Method: "DELETE", Pattern: "/api/v1/agents/{id}/secrets/{key}"}:                        "same as the GET .../secrets suffix entry above",
	{OperationID: "hub.policies.removed", Method: "GET", Pattern: "/api/v1/policies"}:                                            "the by-ID route \"/api/v1/policies/\" registers as a prefix, so a suffix on this bare collection route reaches handlePolicyRoutes, which answers 410 Gone for every sub-path by design",
	{OperationID: "hub.policies.removed", Method: "GET", Pattern: "/api/v1/policies/{id}"}:                                       "handlePolicyRoutes (handlers_policies.go) answers 410 Gone for every sub-path by design, so a suffixed path gets the same 410 as the bare one",
	{OperationID: "user.admin.invite", Method: "GET", Pattern: "/api/v1/admin/invites/{id}"}:                                     "handleAdminInviteByID (admin_invites.go:65-96) special-cases only a second segment of \"revoke\"; any other suffix, including this check's bogus one, falls through to the same GET handling as the bare ID",
	{OperationID: "inbox.conversation.create", Method: "POST", Pattern: "/api/v1/conversations/"}:                                "the pattern ends in a slash, so the suffixed path has an empty segment (\"//\"), which the server mux answers with a 307 redirect to the cleaned path before any handler runs",
	{OperationID: "inbox.conversation.direct.read", Method: "GET", Pattern: "/api/v1/conversations/{id}/messages"}:               "a suffix on the messages collection is the messages/{messageId} route; handleGetConversationMessage checks the direct conversation's key before it looks the message up, and the dev caller is not named in the key, so it answers 403 on any message ID",
	{OperationID: "user.admin.invite", Method: "DELETE", Pattern: "/api/v1/admin/invites/{id}"}:                                  "same as the GET invites/{id} suffix entry above — and because the suffix is silently ignored, a DELETE with a bogus suffix would delete the real fixture, so this exclusion also protects the positive check that runs after it",
	{OperationID: "user.admin.invite", Method: "GET", Pattern: "/api/v1/admin/invites/stats"}:                                    "handleAdminInviteByID (admin_invites.go) answers the stats read for any path whose first segment is \"stats\" on a GET, so a trailing segment reaches the same stats handler as the bare path",
	{OperationID: "project.workspace.read", Method: "GET", Pattern: "/api/v1/projects/{id}/workspace/files/{path}"}:              "handleProjectWorkspace takes the whole remaining path as the file path; a trailing segment below the seeded regular file is a path through a non-directory, answered 400",
	{OperationID: "project.shareddir.read", Method: "GET", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/files/{path}"}:     "handleSharedDirFiles takes the whole remaining path as the file path; a trailing segment below the seeded regular file is a path through a non-directory, answered 400",
	{OperationID: "project.workspace.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/workspace/files/{path}"}:             "handleProjectWorkspace takes the whole remaining path as the file path, so a trailing segment names a deeper file (written, 200) rather than an undeclared route",
	{OperationID: "project.workspace.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/workspace/files/{path}"}:          "same as the workspace files PUT entry above; the suffixed DELETE removes the deeper file the suffixed PUT wrote",
	{OperationID: "project.shareddir.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/files/{path}"}:    "handleSharedDirFiles takes the whole remaining path as the file path, so a trailing segment names a deeper file (written, 200) rather than an undeclared route",
	{OperationID: "project.shareddir.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/shared-dirs/{name}/files/{path}"}: "same as the shared-dir files PUT entry above; the suffixed DELETE removes the deeper file the suffixed PUT wrote",
	{OperationID: "project.env.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/env/{key}"}:                                "handleProjectEnvVarByKey takes the whole remaining path as the key, and the key validation rejects the '/' with 400 before any lookup",
	{OperationID: "project.secret.read", Method: "GET", Pattern: "/api/v1/projects/{id}/secrets"}:                                "the by-key branch takes a suffix on the collection route as a key; with no secret backend configured in testServer the read panics on the nil backend, recovered as a 500",
	{OperationID: "project.secret.read", Method: "GET", Pattern: "/api/v1/projects/{id}/secrets/{key}"}:                          "handleProjectSecretByKey takes the whole remaining path as the key; with no secret backend configured in testServer the read panics on the nil backend, recovered as a 500",
	{OperationID: "project.secret.write", Method: "PUT", Pattern: "/api/v1/projects/{id}/secrets/{key}"}:                         "handleProjectSecretByKey takes the whole remaining path as the key, and this test's empty PUT body fails the value check with 400, the same 400 the bare path gets",
	{OperationID: "project.secret.write", Method: "PATCH", Pattern: "/api/v1/projects/{id}/secrets/{key}"}:                       "same as the secrets GET by-key suffix entry above: the nil secret backend panics, recovered as a 500",
	{OperationID: "project.secret.write", Method: "DELETE", Pattern: "/api/v1/projects/{id}/secrets/{key}"}:                      "same as the secrets GET by-key suffix entry above: the nil secret backend panics, recovered as a 500",
	{OperationID: "broker.material.write", Method: "PUT", Pattern: "/api/v1/runtime-brokers/{id}/env/{key}"}:                     "handleBrokerEnvVarByKey takes the whole remaining path as the key, and this test's empty PUT body fails the value check with 400, the same 400 the bare path gets",
	{OperationID: "broker.material.read", Method: "GET", Pattern: "/api/v1/runtime-brokers/{id}/secrets"}:                        "the by-key branch takes a suffix on the collection route as a key; with no secret backend configured in testServer the read panics on the nil backend, recovered as a 500",
	{OperationID: "broker.material.read", Method: "GET", Pattern: "/api/v1/runtime-brokers/{id}/secrets/{key}"}:                  "handleBrokerSecretByKey takes the whole remaining path as the key; with no secret backend configured in testServer the read panics on the nil backend, recovered as a 500",
	{OperationID: "broker.material.write", Method: "PUT", Pattern: "/api/v1/runtime-brokers/{id}/secrets/{key}"}:                 "handleBrokerSecretByKey takes the whole remaining path as the key, and this test's empty PUT body fails the value check with 400, the same 400 the bare path gets",
	{OperationID: "broker.material.write", Method: "PATCH", Pattern: "/api/v1/runtime-brokers/{id}/secrets/{key}"}:               "same as the broker secrets GET by-key suffix entry above: the nil secret backend panics, recovered as a 500",
	{OperationID: "broker.material.write", Method: "DELETE", Pattern: "/api/v1/runtime-brokers/{id}/secrets/{key}"}:              "same as the broker secrets GET by-key suffix entry above: the nil secret backend panics, recovered as a 500",
	{OperationID: "project.metrics.read", Method: "GET", Pattern: "/api/v1/projects/{id}/metrics/summary"}:                       "a suffix on metrics/summary falls through to the metrics dashboard branch, which accepts any metrics/... path and answers 503 because testServer configures no telemetry project",
	{OperationID: "project.metrics.read", Method: "GET", Pattern: "/api/v1/projects/{id}/metrics"}:                               "handleProjectMetricsDashboard accepts any metrics/... path and answers 503 because testServer configures no telemetry project, before path structure is examined",
	{OperationID: "hub.integrations.read", Method: "GET", Pattern: "/api/v1/admin/integrations/{name}/health"}:                   "handleAdminIntegrationByName (handlers_integrations.go) splits the sub-path into at most three parts and the health branch ignores the third, so a suffix reaches the same health check as the bare path",
	{OperationID: "hub.integrations.read", Method: "GET", Pattern: "/api/v1/admin/integrations/{name}/update/{id}"}:              "handleAdminIntegrationByName splits the sub-path into at most three parts, so the suffix joins the update ID as one string and the status lookup answers for that ID instead of a routing 404",
	{OperationID: "hub.integrations.update", Method: "PUT", Pattern: "/api/v1/admin/integrations/{name}/config"}:                 "handleAdminIntegrationByName splits the sub-path into at most three parts and the config branch ignores the third, so a suffix reaches the same config update as the bare path",
	{OperationID: "hub.integrations.update", Method: "POST", Pattern: "/api/v1/admin/integrations/{name}/restart"}:               "handleAdminIntegrationByName splits the sub-path into at most three parts and the restart branch ignores the third, so a suffix restarts the integration as the bare path does",
	{OperationID: "hub.integrations.install", Method: "POST", Pattern: "/api/v1/admin/integrations/{name}/install"}:              "handleAdminIntegrationByName splits the sub-path into at most three parts and the install branch ignores the third, so a suffix reaches the same install handling as the bare path",
	// handleSkillByID (skill_handlers.go) splits the path into at most
	// three segments, so the action handlers below receive any trailing
	// segment as part of the third one and ignore it, or treat it as a
	// nested file path.
	{OperationID: "skill.read", Method: "GET", Pattern: "/api/v1/skills/{id}/download"}:              "handleSkillByID passes the download action with a trailing segment to handleSkillDownload, which ignores it and answers as for the bare path",
	{OperationID: "skill.read", Method: "GET", Pattern: "/api/v1/skills/{id}/resolve"}:               "handleSkillByID passes the resolve action with a trailing segment to handleSkillResolveSingle, which ignores it and answers as for the bare path",
	{OperationID: "skill.update", Method: "POST", Pattern: "/api/v1/skills/{id}/upload"}:             "handleSkillByID passes the upload action with a trailing segment to handleSkillUpload, which ignores it and answers as for the bare path",
	{OperationID: "skill.update", Method: "POST", Pattern: "/api/v1/skills/{id}/finalize"}:           "handleSkillByID passes the finalize action with a trailing segment to handleSkillFinalize, which ignores it and answers as for the bare path",
	{OperationID: "skill.update", Method: "PUT", Pattern: "/api/v1/skills/{id}/files/{path}"}:        "the file path may be nested, so the trailing segment names a file below {path}; the write is checked like the bare path and answers 409 for the published version",
	{OperationID: "skill.global.update", Method: "POST", Pattern: "/api/v1/skills/{id}/upload"}:      "same as skill.update above on a global-scope skill",
	{OperationID: "skill.global.update", Method: "POST", Pattern: "/api/v1/skills/{id}/finalize"}:    "same as skill.update above on a global-scope skill",
	{OperationID: "skill.global.update", Method: "PUT", Pattern: "/api/v1/skills/{id}/files/{path}"}: "same as skill.update above on a global-scope skill",
	// The batch resolve is reached through the skill ID segment "resolve",
	// so a trailing segment is ignored the same way.
	{OperationID: "skill.resolve.local", Method: "POST", Pattern: "/api/v1/skills/resolve"}:          "handleSkillByID sends any path whose first segment is \"resolve\" to handleSkillsResolve, which ignores the rest",
	{OperationID: "skill.resolve.github.project", Method: "POST", Pattern: "/api/v1/skills/resolve"}: "same as skill.resolve.local above",
	{OperationID: "skill.resolve.github.public", Method: "POST", Pattern: "/api/v1/skills/resolve"}:  "same as skill.resolve.local above",
	// A template or harness config file path may be nested, so a trailing
	// segment on a file write names a new file below {path}.
	{OperationID: "template.update", Method: "PUT", Pattern: "/api/v1/templates/{id}/files/{path}"}:            "handleTemplateFiles takes everything after files/ as the file path, so the write creates the nested file",
	{OperationID: "template.global.update", Method: "PUT", Pattern: "/api/v1/templates/{id}/files/{path}"}:     "same as template.update above on a global-scope template",
	{OperationID: "harnessconfig.update", Method: "PUT", Pattern: "/api/v1/harness-configs/{id}/files/{path}"}: "handleHarnessConfigFiles takes everything after files/ as the file path, so the write creates the nested file",
	// handleAdminAccessConstraintPreviews (handlers_access_constraints.go)
	// splits the path after the prefix into at most two parts and reads the
	// job for any second part other than "result".
	{OperationID: "access.constraint.preview", Method: "GET", Pattern: "/api/v1/admin/access-constraint-previews/{jobId}"}:        "a trailing segment on the job path is a second part other than \"result\", so the request answers the job read",
	{OperationID: "project.systemoneinstances.manage", Method: "PUT", Pattern: "/api/v1/projects/{id}/system-one/instances"}:      "a trailing segment on the project system-one instances collection routes to the declared sibling PUT /api/v1/projects/{id}/system-one/instances/{name}, which answers 422 unknown_instance",
	{OperationID: "access.constraint.preview", Method: "GET", Pattern: "/api/v1/admin/access-constraint-previews/{jobId}/result"}: "a trailing segment joins \"result\" into one second part that is not \"result\", so the request answers the job read",
}

// catalogHTTPEntryPoints returns every (operationID, EntryPoint) pair in
// authzop.Catalog whose Kind is EntryPointHTTPRoute, in catalog declaration
// order. Non-HTTP kinds (WebSocket, SSE, BrokerCall, SchedulerJob,
// CLICommand, BackgroundJob, InternalDispatch) are out of scope for a live
// HTTP method/path check by construction — they either have no HTTP surface
// at all, or (SSE/WebSocket) are already pinned by dedicated tests in
// authzop/drift_test.go.
func catalogHTTPEntryPoints() []struct {
	OperationID string
	EntryPoint  authzop.EntryPoint
} {
	var out []struct {
		OperationID string
		EntryPoint  authzop.EntryPoint
	}
	for _, spec := range authzop.Catalog {
		for _, ep := range spec.EntryPoints {
			if ep.Kind != authzop.EntryPointHTTPRoute {
				continue
			}
			out = append(out, struct {
				OperationID string
				EntryPoint  authzop.EntryPoint
			}{OperationID: string(spec.ID), EntryPoint: ep})
		}
	}
	return out
}

// bogusMethod is an HTTP method no route in this codebase declares or
// accepts, used as the control check (check 2 below): if a route dispatches
// on method the way its handler is supposed to, this method must be
// rejected with 405.
const bogusMethod = "PROPFIND"

// bogusSegment is a path segment no catalog pattern declares, appended
// after the substituted path for the suffix check: a handler that rejects
// undeclared structure should 404 or 405 it, not silently accept it as part
// of an ID or fall through to the same handling as the bare path.
const bogusSegment = "live-inventory-bogus-suffix"

// TestCatalogHTTPEntryPoints_LiveMethodCheck probes the real server mux for
// every declared HTTP entry point in authzop.Catalog (skipping the reviewed
// exclusion maps above) and makes three assertions per entry:
//
//  1. Positive check: sending the catalog's declared method at a path built
//     from the declared pattern, with real fixture IDs substituted wherever
//     the live handler needs one to exist, must not return 404 or 405.
//  2. Control check (runs first — see the ordering note below): sending an
//     unsupported method (bogusMethod) at the same path must return 405.
//     This proves the positive check actually reached the handler's method
//     dispatch — without it, a handler that 404s or errors before ever
//     looking at r.Method would make the positive check pass vacuously
//     regardless of what method the catalog declares.
//  3. Suffix check: sending the declared method at path + "/" + bogusSegment
//     must return 404 or 405. This catches a pattern that is missing a
//     trailing segment a live route actually requires (declared too short),
//     as opposed to declaring the wrong segment (caught by check 1, since a
//     substituted-but-wrong segment reaches a different, real 404). It runs
//     for every entry, parameterised or not: a static collection route can
//     share a mux prefix with a by-ID route, so a missing segment is just as
//     meaningful a question for it.
//
// What these three checks together prove: for an entry not excluded from
// any of them, the catalog's declared method is the one the live route
// accepts, and the declared pattern (with its parameters substituted) is
// long enough to reach that route's own dispatch rather than a shorter
// prefix's. That is #2227's AC2 for the shape of drift the original catalog
// actually had — a wrong method, or a wrong/incomplete path segment.
//
// What these checks do NOT prove, even for an included entry:
//   - That the pattern is not too LONG. A handler that ignores or discards
//     an extra trailing segment returns the same result as it does for the
//     bare path, so the positive check cannot tell a too-long pattern from
//     a correct one. Such a handler also FAILS the suffix check (it
//     answers something other than 404/405), which is why it is listed in
//     suffixCheckExclusions with the specific reason: e.g.
//     extractID-based handlers truncate at the first '/' and discard the
//     rest rather than folding it into the ID. This is a real, named
//     limitation, not an oversight.
//   - Full path correctness when the positive check's non-404/405 status
//     comes from a pre-dispatch condition unrelated to routing — most
//     commonly a 5xx or 503 for a backend this test server does not
//     configure (the secret backend, the metrics/telemetry project,
//     attachment storage), or a body-validation 400 before the path ID is
//     used. For those entries the positive check confirms only that the
//     route and method exist. The control and suffix checks still run
//     unless the entry is excluded from them — several of these are
//     excluded from the suffix check, and gcp.identity.verify from the
//     control check (see the maps above).
func TestCatalogHTTPEntryPoints_LiveMethodCheck(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	f := seedLiveInventoryFixtures(t, ctx, srv, s)
	opOverrides := opPatternOverrides(f)
	patternFallback := patternOverrides(f)
	queryFor := queryOverrides(f)
	bodyFor := bodyOverrides(f)

	tested, controlChecked, suffixChecked, suffixSkipped := 0, 0, 0, 0
	for _, entry := range catalogHTTPEntryPoints() {
		ep := entry.EntryPoint
		key := liveInventoryKey{OperationID: entry.OperationID, Method: ep.Method, Pattern: ep.Pattern}

		params := opOverrides[overrideKey{entry.OperationID, ep.Pattern}]
		if params == nil {
			params = patternFallback[ep.Pattern]
		}

		path := substituteLiveInventoryParams(ep.Pattern, params)
		if q, ok := queryFor[ep.Pattern]; ok {
			path += "?" + q
		}

		var body interface{}
		switch ep.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			if override, ok := bodyFor[overrideKey{entry.OperationID, ep.Pattern}]; ok {
				body = override
			} else {
				body = map[string]interface{}{}
			}
		}

		// Control check runs before the positive check: for a single-use
		// destructive entry (a DELETE that only has one real fixture
		// instance), running the positive check first would consume the
		// fixture and make the control check's follow-up request 404
		// regardless of method, defeating the control. Order doesn't matter
		// for non-destructive entries, so running control first uniformly
		// is safe.
		if reason, excluded := controlCheckExclusions[key]; excluded {
			t.Logf("control check skipped for %s %s (operation %s): %s", ep.Method, path, entry.OperationID, reason)
		} else {
			controlRec := doRequest(t, srv, bogusMethod, path, nil)
			controlChecked++
			if controlRec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s (operation %s): sending %s got %d, want 405 — the probe for this entry never reaches method dispatch, so its declared-method result proves nothing",
					ep.Method, path, entry.OperationID, bogusMethod, controlRec.Code)
			}
		}

		// Suffix check also runs before the positive check, for the same
		// destructive-entry reason as the control check above. It applies
		// to every entry, parameterised or not: a static collection route
		// can sit under the same mux prefix as a by-ID route (e.g.
		// "/api/v1/secrets" and "/api/v1/secrets/{key}" both register under
		// "/api/v1/secrets/"), so an undeclared suffix on the static route
		// can fall through to that other handler exactly the way a missing
		// segment on a parameterised route would.
		if reason, excluded := positiveCheckExclusions[key]; excluded {
			// A key excluded from the positive check is excluded here too:
			// the side effect risk that rules out sending the declared
			// method to the bare target applies just as much to sending it
			// to the same target plus a bogus suffix.
			t.Logf("suffix check skipped for %s %s (operation %s): %s", ep.Method, path, entry.OperationID, reason)
			suffixSkipped++
		} else if reason, excluded := suffixCheckExclusions[key]; excluded {
			t.Logf("suffix check skipped for %s %s (operation %s): %s", ep.Method, path, entry.OperationID, reason)
			suffixSkipped++
		} else {
			suffixPath := path
			if q, ok := queryFor[ep.Pattern]; ok {
				suffixPath = strings.TrimSuffix(path, "?"+q) + "/" + bogusSegment + "?" + q
			} else {
				suffixPath += "/" + bogusSegment
			}
			suffixRec := doRequest(t, srv, ep.Method, suffixPath, body)
			suffixChecked++
			if suffixRec.Code != http.StatusNotFound && suffixRec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s (operation %s): got %d for an undeclared trailing segment, want 404 or 405 — the catalog pattern may be missing a segment the live route requires",
					ep.Method, suffixPath, entry.OperationID, suffixRec.Code)
			}
		}

		if reason, excluded := positiveCheckExclusions[key]; excluded {
			t.Logf("positive check skipped for %s %s (operation %s): %s", ep.Method, path, entry.OperationID, reason)
			continue
		}
		rec := doRequest(t, srv, ep.Method, path, body)
		tested++
		switch rec.Code {
		case http.StatusMethodNotAllowed:
			t.Errorf("%s %s (operation %s): got 405 Method Not Allowed — the catalog declares a method the live route does not accept",
				ep.Method, path, entry.OperationID)
		case http.StatusNotFound:
			t.Errorf("%s %s (operation %s): got 404 Not Found — the catalog's declared path does not reach a live route for this operation",
				ep.Method, path, entry.OperationID)
		}
	}

	if tested == 0 {
		t.Fatal("no HTTP catalog entry points were exercised by the positive check — this test is broken")
	}
	if controlChecked == 0 {
		t.Fatal("no HTTP catalog entry points were exercised by the control check — this test is broken")
	}
	if suffixChecked == 0 {
		t.Fatal("no HTTP catalog entry points were exercised by the suffix check — this test is broken")
	}
	t.Logf("live method/path check: %d positive checks (%d excluded), %d control checks (%d excluded), %d suffix checks (%d excluded)",
		tested, len(positiveCheckExclusions), controlChecked, len(controlCheckExclusions), suffixChecked, suffixSkipped)
}

// TestLiveInventoryExclusionsNotStale asserts every entry in
// positiveCheckExclusions, controlCheckExclusions and suffixCheckExclusions
// still names a real, currently declared catalog HTTP entry point. A stale
// exclusion — left behind after a catalog correction changes or removes the
// entry point it names — would silently stop meaning anything and hide the
// entry from live-inventory coverage for no reason.
func TestLiveInventoryExclusionsNotStale(t *testing.T) {
	live := make(map[liveInventoryKey]bool)
	for _, entry := range catalogHTTPEntryPoints() {
		live[liveInventoryKey{OperationID: entry.OperationID, Method: entry.EntryPoint.Method, Pattern: entry.EntryPoint.Pattern}] = true
	}
	for key := range positiveCheckExclusions {
		if !live[key] {
			t.Errorf("stale positive-check exclusion: operation %q method %q pattern %q does not match any current catalog HTTP entry point",
				key.OperationID, key.Method, key.Pattern)
		}
	}
	for key := range controlCheckExclusions {
		if !live[key] {
			t.Errorf("stale control-check exclusion: operation %q method %q pattern %q does not match any current catalog HTTP entry point",
				key.OperationID, key.Method, key.Pattern)
		}
	}
	for key := range suffixCheckExclusions {
		if !live[key] {
			t.Errorf("stale suffix-check exclusion: operation %q method %q pattern %q does not match any current catalog HTTP entry point",
				key.OperationID, key.Method, key.Pattern)
		}
	}
}

// TestLiveInventoryExclusionsNoRepeatedKeys parses this file,
// authzop_catalog_method_inventory_test.go, and fails if a key appears more
// than once in the composite literal of positiveCheckExclusions,
// controlCheckExclusions or suffixCheckExclusions, or if one of those
// variables is not found. Go accepts a repeated struct key in a map
// literal (the later entry wins), so the maps themselves cannot report
// one.
func TestLiveInventoryExclusionsNoRepeatedKeys(t *testing.T) {
	const file = "authzop_catalog_method_inventory_test.go"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	names := []string{"positiveCheckExclusions", "controlCheckExclusions", "suffixCheckExclusions"}
	literals := make(map[string]*ast.CompositeLit)
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
				continue
			}
			if lit, ok := vs.Values[0].(*ast.CompositeLit); ok {
				literals[vs.Names[0].Name] = lit
			}
		}
	}
	for _, name := range names {
		lit, ok := literals[name]
		if !ok {
			t.Errorf("%s: no composite-literal declaration of %s found", file, name)
			continue
		}
		seen := make(map[string]token.Position)
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				t.Errorf("%s: %s: element at %s is not a key-value pair", file, name, fset.Position(elt.Pos()))
				continue
			}
			var b strings.Builder
			if err := printer.Fprint(&b, fset, kv.Key); err != nil {
				t.Fatalf("%s: %s: print key at %s: %v", file, name, fset.Position(kv.Key.Pos()), err)
			}
			key := b.String()
			pos := fset.Position(kv.Key.Pos())
			if first, dup := seen[key]; dup {
				t.Errorf("%s: %s: key %s at line %d repeats the key at line %d", file, name, key, pos.Line, first.Line)
				continue
			}
			seen[key] = pos
		}
	}
}

type undeclaredMethodKey struct {
	Method  string
	Pattern string
}

// prefixUndeclaredMethodExclusions lists (method, pattern) pairs on
// prefixSubRouteTable rows where sending an undeclared standard HTTP method
// returns a status other than 404/405 for a documented pre-dispatch reason
// (for example, an unconfigured backend returning 501/503 before method
// dispatch, or a handler that runs a pre-method auth/validation check).
var prefixUndeclaredMethodExclusions = map[undeclaredMethodKey]string{
	{Method: http.MethodDelete, Pattern: "/api/v1/admin/invites/stats"}: "handleAdminInviteByID (admin_invites.go) matches id == \"stats\" only on GET; DELETE falls through to the declared sibling route DELETE /api/v1/admin/invites/{id} with id=\"stats\"",
}

// TestPrefixSubRoutes_LiveUndeclaredMethodCheck probes every row in
// prefixSubRouteTable with every standard HTTP method (GET, POST, PUT, PATCH,
// DELETE) NOT declared in row.methods and requires the live server mux to
// reject it with 404 or 405 (unless explicitly excluded in
// prefixUndeclaredMethodExclusions with a specific reason).
//
// This closes the method-completeness gap of the static AST guard: adding a
// new HTTP method (e.g. PUT) to an existing prefix dispatcher without adding
// it to prefixSubRouteTable (and the authz catalog) fails this test.
//
// Boundary: for experiment-gated routes whose experiment is off in testServer,
// the handler returns 404 to every method, so this probe cannot distinguish
// undeclared methods until the experiment is enabled.
func TestPrefixSubRoutes_LiveUndeclaredMethodCheck(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	f := seedLiveInventoryFixtures(t, ctx, srv, s)
	patternFallback := patternOverrides(f)
	opFallback := make(map[string]map[string]string)
	for k, v := range opPatternOverrides(f) {
		if _, exists := opFallback[k.Pattern]; !exists {
			opFallback[k.Pattern] = v
		}
	}
	queryFor := queryOverrides(f)

	standardMethods := []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
	}

	// Track valid (undeclared) keys for staleness checking of
	// prefixUndeclaredMethodExclusions.
	validUndeclared := make(map[undeclaredMethodKey]bool)

	checked, excluded := 0, 0
	for _, row := range prefixSubRouteTable {
		declared := make(map[string]bool, len(row.methods))
		for _, m := range row.methods {
			declared[m] = true
		}

		params := patternFallback[row.pattern]
		if params == nil {
			params = opFallback[row.pattern]
		}
		path := substituteLiveInventoryParams(row.pattern, params)
		if q, ok := queryFor[row.pattern]; ok {
			path += "?" + q
		}

		for _, method := range standardMethods {
			if declared[method] {
				continue
			}
			key := undeclaredMethodKey{Method: method, Pattern: row.pattern}
			validUndeclared[key] = true

			if reason, skip := prefixUndeclaredMethodExclusions[key]; skip {
				t.Logf("undeclared-method check skipped for %s %s: %s", method, path, reason)
				excluded++
				continue
			}

			var body interface{}
			switch method {
			case http.MethodPost, http.MethodPut, http.MethodPatch:
				body = map[string]interface{}{}
			}

			rec := doRequest(t, srv, method, path, body)
			checked++
			if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s (prefix %s, pattern %s): undeclared method returned %d, want 404 or 405 — either add %s to prefixSubRouteTable and the authz catalog, or document a pre-dispatch reason in prefixUndeclaredMethodExclusions",
					method, path, row.prefix, row.pattern, rec.Code, method)
			}
		}
	}

	for key := range prefixUndeclaredMethodExclusions {
		if !validUndeclared[key] {
			t.Errorf("stale prefixUndeclaredMethodExclusions entry: %s %s is either not in prefixSubRouteTable or is already declared",
				key.Method, key.Pattern)
		}
	}

	if checked == 0 {
		t.Fatal("no undeclared methods were probed on prefixSubRouteTable — this test is broken")
	}
	t.Logf("prefix sub-route undeclared-method check: %d probes passed (%d excluded)", checked, excluded)
}
