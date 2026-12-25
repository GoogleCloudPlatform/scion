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

package permissions

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/credentialmeta"
)

const (
	ResourceAgent             = "agent"
	ResourceProject           = "project"
	ResourceSkill             = "skill"
	ResourceTemplate          = "template"
	ResourceHarnessConfig     = "harness_config"
	ResourceGroup             = "group"
	ResourceUser              = "user"
	ResourcePolicy            = "policy"
	ResourceBroker            = "broker"
	ResourceGCPServiceAccount = "gcp_service_account"
	ResourceHub               = "hub"
	ResourceQuota             = "quota"
	ResourceRole              = "role"
	ResourceRoleBinding       = "role_binding"
	ResourceScheduledEvent    = "scheduled_event"
	ResourceTrigger           = "trigger"
	ResourceWebhookEndpoint   = "webhook_endpoint"
	ResourceAccessConstraint  = "access_constraint"
	// ResourceSecret, ResourceEnvVar and ResourceSkillInjection are the
	// material-delivery resource types (ptone/scion#2129): the typed target
	// of an agent secret, stored environment variable or stored skill
	// reference, as distinct from ResourceProject/ResourceSkill.
	ResourceSecret         = "secret"
	ResourceEnvVar         = "env_var"
	ResourceSkillInjection = "skill_injection"
	// ResourceArtifact is the artifact service's resource type
	// (pkg/artifacts). Artifact permissions are checked in the hub's
	// artifacts.Host adapter against the artifact's home project.
	ResourceArtifact = "artifact"
	// ResourceTestIdentity is the hub test identity collection
	// (POST/GET /api/v1/test-identities).
	ResourceTestIdentity = "test_identity"
	// ResourceSystemOneInstance is the hub-scoped System One provider
	// instance registry (/api/v1/admin/system-one/instances).
	ResourceSystemOneInstance = "system_one_instance"
	// ResourceGitHubTrigger covers project-scoped GitHub App trigger
	// actions and source settings (ptone/scion#836, ptone/scion#8090).
	ResourceGitHubTrigger = "github_trigger"
	// ResourceRule covers cross-consumer rule authoring capabilities
	// shared across triggers and message policies (ptone/scion#10464).
	ResourceRule = "rule"

	// ResourceInbox and ResourceUserSkillInjection are self-scoped resource
	// types: their records belong to one user and carry no project or hub
	// target that a role binding could authorize. See TargetClassKindSelf.
	ResourceInbox              = "inbox"
	ResourceUserSkillInjection = "user_skill_injection"
	// ResourceFederationToken is the self-scoped resource of a user access
	// credential for a peer hub that the holder obtains for themselves
	// (POST /api/v1/auth/federation-token).
	ResourceFederationToken = "federation_token"

	ActionCreate                = "create"
	ActionRead                  = "read"
	ActionUpdate                = "update"
	ActionDelete                = "delete"
	ActionList                  = "list"
	ActionManage                = "manage"
	ActionAdmin                 = "admin"          // access_constraint.admin: administer access constraints
	ActionSteward               = "steward"        // artifact.steward: share and retire an agent's artifact within bounds (design D25)
	ActionRequestReview         = "request_review" // artifact.request_review: ask users to review an artifact (ptone/scion#9296)
	ActionAppPublish            = "app_publish"    // artifact.app.publish: opt an HTML artifact version into interactive app mode (ptone/scion#12159)
	ActionAppInvoke             = "app_invoke"     // artifact.app.invoke: load bindings and invoke interactive artifact app actions (ptone/scion#12159)
	ActionAppRespond            = "app_respond"    // artifact.app.respond: fetch and respond to interactive artifact app requests (ptone/scion#12159)
	ActionAttach                = "attach"
	ActionPortAccess            = "port_access"
	ActionRegister              = "register"
	ActionAddMember             = "addMember"
	ActionRemoveMember          = "removeMember"
	ActionDispatch              = "dispatch"
	ActionStopAll               = "stop_all"
	ActionVerify                = "verify"
	ActionMint                  = "mint"
	ActionAssign                = "assign"
	ActionInvite                = "invite"
	ActionSuspend               = "suspend"
	ActionPromote               = "promote"
	ActionClone                 = "clone"
	ActionExport                = "export"
	ActionImport                = "import"
	ActionExecute               = "execute"
	ActionEvaluate              = "evaluate"
	ActionMessage               = "message"
	ActionSend                  = "send"
	ActionSetMessageMode        = "set_message_mode"
	ActionTrajectoryRead        = "trajectory_read"         // project.trajectory.read: list and download Track 2 raw trajectory segments (ptone/scion#9250)
	ActionTrajectoryForceDelete = "trajectory_force_delete" // project.trajectory.force_delete: force-delete an agent under trajectory capture custody hold (ptone/scion#9254)
	ActionLifecycle             = "lifecycle"
	ActionCreateGlobal          = "create_global"
	ActionUpdateGlobal          = "update_global"
	ActionDeleteGlobal          = "delete_global"
	ActionAutoProvide           = "auto_provide"
	// ActionDeliver and ActionUse distinguish launch-time material delivery
	// from an agent's own runtime retrieval or token-mint request over the
	// same or a related resource (ptone/scion#2129). Neither is a read-only
	// action.
	ActionDeliver = "deliver"
	ActionUse     = "use"
	// ActionWrite covers creating, changing and removing the holder's own
	// self-scoped records.
	ActionWrite = "write"
	// ActionIssue covers issuing hub test identities.
	ActionIssue = "issue"
	// ActionIssueAdmin and ActionIssueSuperAdmin cover issuing the admin
	// test identity kinds (test_hub_admin, test_super_admin).
	ActionIssueAdmin      = "issue_admin"
	ActionIssueSuperAdmin = "issue_super_admin"
	// ActionDelegationCreate and ActionDelegationExchange are the agent
	// delegation grant issuance and credential exchange actions
	// (.design/agent-delegation.md §18.5).
	ActionDelegationCreate   = "delegation_create"
	ActionDelegationExchange = "delegation_exchange"
	// ActionDelegationRevoke, ActionDelegationCredentialRevoke,
	// ActionDelegationList and ActionDelegationRead are the agent delegation
	// grant management actions (.design/agent-delegation.md §7, §18.5).
	ActionDelegationRevoke           = "delegation_revoke"
	ActionDelegationCredentialRevoke = "delegation_credential_revoke"
	ActionDelegationList             = "delegation_list"
	ActionDelegationRead             = "delegation_read"
	// ActionDelegationRevokeAll is the bulk agent delegation grant
	// revocation action (.design/agent-delegation.md §7).
	ActionDelegationRevokeAll = "delegation_revoke_all"
	// ActionComment and ActionConfigure are the GitHub trigger action
	// authoring/execution and project source settings actions
	// (ptone/scion#836, ptone/scion#8090).
	ActionComment      = "comment"
	ActionConfigure    = "configure"
	ActionReactAsAgent = "react_as_agent"
	ActionChatManage   = "chat_manage"
	// ActionAuthorDirect permits an agent principal to author rules
	// (triggers and message policies) directly without creating a
	// rule_proposal (ptone/scion#10464). Grantable via custom roles only;
	// never included in any default role ladder.
	ActionAuthorDirect = "author_direct"

	// PermissionGCPServiceAccountUse is the gcp_service_account.use
	// permission ID. Named so pkg/hub/authz.go's agent-scope handling for
	// this one permission keys off a constant rather than a literal string.
	// The Registry row below keeps its ID as the literal string, not this
	// constant: pkg/hub/authzop/catalog_test.go reads registry.go as text
	// and takes the first quoted string on each line starting with "{ID:"
	// as that row's ID, so an identifier there would make it read the
	// row's Description as the ID. TestMaterialPermissions_Registered pins
	// the constant against the row.
	PermissionGCPServiceAccountUse = "gcp_service_account.use"

	UATScopeAgentManage         = "agent:manage"
	UATScopeSkillManage         = "skill:manage"
	UATScopeTemplateManage      = "template:manage"
	UATScopeHarnessConfigManage = "harness_config:manage"
	UATScopeGroupManage         = "group:manage"
	UATScopeProjectSecretRead   = "project:secret_read"
)

// UATManageAliases maps each manage-alias scope to its resource type.
// Only resource types with 5+ UAT scopes get aliases — types with fewer
// scopes (broker, user, gcp_service_account, project) are not worth aliasing.
var UATManageAliases = map[string]string{
	UATScopeAgentManage:         ResourceAgent,
	UATScopeSkillManage:         ResourceSkill,
	UATScopeTemplateManage:      ResourceTemplate,
	UATScopeHarnessConfigManage: ResourceHarnessConfig,
	UATScopeGroupManage:         ResourceGroup,
}

// CapabilityKind says whether a permission applies to an individual resource or
// to a collection/scope. It drives Hub capability projections.
type CapabilityKind string

const (
	CapabilityNone     CapabilityKind = ""
	CapabilityResource CapabilityKind = "resource"
	CapabilityScope    CapabilityKind = "scope"
)

// Permission describes one canonical resource/action pair. Scope strings and
// capability projections are metadata on the permission, not separate lists.
type Permission struct {
	ID             string
	Resource       string
	Action         string
	CapabilityKind CapabilityKind
	UATScope       string
	AgentScopes    []string
	Description    string
	Enforcement    []string
	NonRouteUse    []string
	// Reserved marks a row that is part of the published vocabulary but
	// that no code checks yet. It holds the reason. Every row must either
	// declare a use (Enforcement or NonRouteUse) or be Reserved, never
	// both, and nothing may grant a reserved permission: it carries no
	// AgentScopes, no role holds it (custom role definitions are rejected
	// by pkg/hub validateRolePermissionIDs), and it is left out of manage aliases
	// and the scope options offered to users (UATScopeOptions). Its
	// UATScope stays valid (UATValidScopes) so existing tokens that carry
	// it keep working. TestPermissionRegistryRowsEnforcedOrReserved in
	// pkg/hub enforces all of this. When code starts checking a reserved
	// permission, clear Reserved and record the check in Enforcement. The
	// permission then reaches super-admin automatically (allPermissionIDs
	// takes every non-reserved row); granting it to any other role, agent
	// scope bundle or picker is a separate, deliberate change.
	Reserved string
	// ExcludeFromManageAlias keeps this permission's UAT scope out of the
	// resource's "<resource>:manage" convenience alias. Used for observation
	// permissions (agent.attach, agent.port_access) that some project roles
	// do not hold (owners/admins lack attach; members lack
	// port_access), so that holders of those roles can still mint
	// agent:manage tokens. The scope remains available for explicit selection.
	// agent.update, agent.stop_all and agent.set_message_mode are left out
	// too: some project roles that can mint agent:manage do not hold them.
	ExcludeFromManageAlias bool
}

// Registry is the canonical permission/resource vocabulary for Hub authz.
//
// Phase 1A keeps existing handler-local enforcement; the Enforcement and
// NonRouteUse fields record where each permission is currently consumed so drift
// tests can fail when a public scope has no corresponding use. A row nothing
// consumes yet carries Reserved instead.
var Registry = []Permission{
	{ID: "agent.create", Resource: ResourceAgent, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "agent:create", AgentScopes: []string{"project:agent:create"}, Description: "Create agents", Enforcement: []string{"pkg/hub/internal/authorize/authorize.go:AuthorizeAgentCreate", "pkg/hub/handlers_agents_core.go"}},
	{ID: "agent.read", Resource: ResourceAgent, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "agent:read", Description: "Read agent status and metadata", Enforcement: []string{"pkg/hub/handlers_agents_core.go", "pkg/hub/internal/authz/authz.go"}},
	{ID: "agent.list", Resource: ResourceAgent, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "agent:list", Description: "List agents in the project", Enforcement: []string{"pkg/hub/handlers_agents_core.go", "pkg/hub/internal/authz/authz.go"}},
	{ID: "agent.update", Resource: ResourceAgent, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "agent:update", Description: "Update agents (metadata, configuration, status, workspace sync)", Enforcement: []string{"pkg/hub/handlers_agents_core.go", "pkg/hub/handlers_agent_lifecycle.go:updateAgentStatus", "pkg/hub/workspace_handlers.go"}, ExcludeFromManageAlias: true},
	{ID: "agent.delete", Resource: ResourceAgent, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "agent:delete", AgentScopes: []string{"project:agent:lifecycle"}, Description: "Delete agents", Enforcement: []string{"pkg/hub/handlers_agents_core.go", "pkg/hub/handlers_agent_delete_authz_test.go"}},
	{ID: "agent.attach", Resource: ResourceAgent, Action: ActionAttach, CapabilityKind: CapabilityResource, UATScope: "agent:attach", AgentScopes: []string{"project:agent:lifecycle"}, Description: "Attach to agent sessions (terminal, exec, env, reset-auth)", Enforcement: []string{"pkg/hub/internal/authorize/authorize.go:AuthorizeAgentLifecycle", "pkg/hub/pty_handlers.go", "pkg/hub/internal/authorize/authorize_agentkeys.go:AuthorizeAgentKeys"}, ExcludeFromManageAlias: true},
	{ID: "agent.lifecycle", Resource: ResourceAgent, Action: ActionLifecycle, CapabilityKind: CapabilityResource, UATScope: "agent:lifecycle", AgentScopes: []string{"project:agent:lifecycle"}, Description: "Start, stop, suspend, restart, restore, reincarnate, snapshot-tag, and revert agents", Enforcement: []string{"pkg/hub/internal/authorize/authorize.go:AuthorizeAgentLifecycle", "pkg/hub/handlers_agents_core.go:handleAgentAction", "pkg/hub/handlers_agent_reincarnate.go:authorizeAgentReincarnate"}},
	{ID: "agent.port_access", Resource: ResourceAgent, Action: ActionPortAccess, CapabilityKind: CapabilityResource, UATScope: "agent:port_access", Description: "Access agent forwarded ports", Enforcement: []string{"pkg/hub/port_forward_handlers.go"}, ExcludeFromManageAlias: true},
	{ID: "agent.stop_all", Resource: ResourceAgent, Action: ActionStopAll, CapabilityKind: CapabilityScope, UATScope: "agent:stop_all", Description: "Stop all agents", Enforcement: []string{"pkg/hub/handlers_agent_lifecycle.go:handleStopAllAgents"}, ExcludeFromManageAlias: true},
	{ID: "agent.message", Resource: ResourceAgent, Action: ActionMessage, CapabilityKind: CapabilityScope, UATScope: "agent:message", Description: "Send messages to agents", NonRouteUse: []string{"Phase 2: pkg/hub/internal/authorize/authorize_message.go:AuthorizeAgentMessage"}},
	{ID: "agent.set_message_mode", Resource: ResourceAgent, Action: ActionSetMessageMode, CapabilityKind: CapabilityResource, UATScope: "agent:set_message_mode", AgentScopes: []string{"project:agent:set_message_mode"}, Description: "Change agent message mode", Enforcement: []string{"pkg/hub/handlers_agent_message_mode.go:handleSetMessageMode"}, ExcludeFromManageAlias: true},
	{ID: "agent.grant_hub_mode", Resource: ResourceAgent, Action: "grant_hub_mode", CapabilityKind: CapabilityResource, Description: "Grant hub message mode (requires full role + hub mode for agent callers)", Enforcement: []string{"pkg/hub/internal/authorize/authorize_message_mode_grant.go"}},
	{ID: "agent.delegation.create", Resource: ResourceAgent, Action: ActionDelegationCreate, Description: "Issue an agent delegation grant to an agent the issuer controls", Enforcement: []string{"pkg/hub/handlers_agent_delegation.go:handleCreateAgentDelegation"}},
	{ID: "agent.delegation.exchange", Resource: ResourceAgent, Action: ActionDelegationExchange, Description: "Exchange an agent delegation grant for a delegated credential (the bound agent, with its own agent token; no role binding is consulted)", Enforcement: []string{"pkg/hub/handlers_agent_delegation.go:handleExchangeAgentDelegation"}},
	{ID: "agent.delegation.revoke", Resource: ResourceAgent, Action: ActionDelegationRevoke, Description: "Revoke an agent delegation grant: on the hub for any grant, on a project for grants bounded to that project", Enforcement: []string{"pkg/hub/handlers_agent_delegation_manage.go:agentDelegationControlAllowed"}},
	{ID: "agent.delegation.credential.revoke", Resource: ResourceAgent, Action: ActionDelegationCredentialRevoke, Description: "Revoke one delegated credential of an agent delegation grant: on the hub for any grant, on a project for grants bounded to that project", Enforcement: []string{"pkg/hub/handlers_agent_delegation_manage.go:agentDelegationControlAllowed"}},
	{ID: "agent.delegation.list", Resource: ResourceAgent, Action: ActionDelegationList, Description: "List agent delegation grants: on the hub for any grant, on a project for grants bounded to that project", Enforcement: []string{"pkg/hub/handlers_agent_delegation_manage.go:agentDelegationControlAllowed"}},
	{ID: "agent.delegation.read", Resource: ResourceAgent, Action: ActionDelegationRead, Description: "Read an agent delegation grant: on the hub for any grant, on a project for grants bounded to that project", Enforcement: []string{"pkg/hub/handlers_agent_delegation_manage.go:agentDelegationControlAllowed"}},
	{ID: "agent.delegation.revoke_all", Resource: ResourceAgent, Action: ActionDelegationRevokeAll, Description: "Revoke every agent delegation grant of an agent in one call: on the hub for any grant, on a project for grants bounded to that project. The issuer and the agent's current owner need no permission for their own grants", Enforcement: []string{"pkg/hub/handlers_agent_delegation_manage.go:agentDelegationControlAllowed"}},

	{ID: "project.create", Resource: ResourceProject, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "project:create", Description: "Create projects: project create, project register, and the new project of a clone", Enforcement: []string{"pkg/hub/handlers_projects_core.go:createProject", "pkg/hub/handlers_projects_core.go:handleProjectRegister", "pkg/hub/project_clone.go:authorizeProjectClone"}},
	{ID: "project.read", Resource: ResourceProject, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "project:read", AgentScopes: []string{"project:read"}, Description: "Read project metadata", Enforcement: []string{"pkg/hub/handlers_projects_core.go", "pkg/hub/internal/authz/authz.go", "pkg/hub/handlers_admin_effective_permissions.go"}},
	{ID: "project.update", Resource: ResourceProject, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "project:update", Description: "Update projects", Enforcement: []string{"pkg/hub/handlers_projects_core.go", "pkg/hub/internal/authz/authz.go"}},
	{ID: "project.delete", Resource: ResourceProject, Action: ActionDelete, CapabilityKind: CapabilityResource, Description: "Delete projects", Enforcement: []string{"pkg/hub/handlers_projects_core.go"}},
	{ID: "project.manage", Resource: ResourceProject, Action: ActionManage, CapabilityKind: CapabilityResource, UATScope: "project:manage", Description: "Manage project administration (RS1 membership operations). Not a read/write alias: it does not include project:read or project:list", Enforcement: []string{"pkg/hub/handlers_projects_core.go", "pkg/hub/artifacts_host.go:func (h *artifactHost) AdministersScope"}},
	{ID: "project.register", Resource: ResourceProject, Action: ActionRegister, CapabilityKind: CapabilityResource, Description: "Register projects", Reserved: "no route checks project.register; project register checks project.create"},
	{ID: "project.set_messaging_policy", Resource: ResourceProject, Action: "set_messaging_policy", CapabilityKind: CapabilityResource, UATScope: "project:set_messaging_policy", Description: "Set project cross-project messaging policy (owner/admin only)", Enforcement: []string{"pkg/hub/project_messaging_policy.go"}},
	{ID: "project.manage_message_policies", Resource: ResourceProject, Action: "manage_message_policies", CapabilityKind: CapabilityResource, UATScope: "project:manage_message_policies", Description: "Create, update, delete, test, and inspect decisions for a project's message policies (project owner/admin or hub admin)", Enforcement: []string{"pkg/hub/handlers_message_policies.go"}},
	{ID: "project.read_message_policies", Resource: ResourceProject, Action: "read_message_policies", CapabilityKind: CapabilityResource, UATScope: "project:read_message_policies", Description: "List and read a project's message policies and surface coverage", Enforcement: []string{"pkg/hub/handlers_message_policies.go"}},
	{ID: "project.test_message_policies", Resource: ResourceProject, Action: "test_message_policies", CapabilityKind: CapabilityResource, UATScope: "project:test_message_policies", Description: "Evaluate stored or inline project message policies against synthetic samples without storing results", Enforcement: []string{"pkg/hub/handlers_message_policies.go"}},
	{ID: "project.manage_system_one_instances", Resource: ResourceProject, Action: "manage_system_one_instances", CapabilityKind: CapabilityResource, UATScope: "project:manage_system_one_instances", Description: "Manage a project's System One provider instance allowlist (project owner/admin or hub admin)", Enforcement: []string{"pkg/hub/handlers_project_system_one_instances.go"}},
	{ID: "system_one.evaluate", Resource: ResourceProject, Action: ActionEvaluate, CapabilityKind: CapabilityResource, UATScope: "system_one:evaluate", AgentScopes: []string{"system_one:evaluate"}, Description: "Run standalone System One evaluations against an opted-in project's hub-credentialed instances", Enforcement: []string{"pkg/hub/handlers_system_one_evaluate.go"}},
	{ID: "project.manage_visitors", Resource: ResourceProject, Action: "manage_visitors", CapabilityKind: CapabilityResource, Description: "Grant and revoke project visitor access for federated accounts (project owner/admin, hub admin)", Enforcement: []string{"pkg/hub/handlers_project_visitors.go"}},
	// project.manage_pre_start_hooks gates writing a project's pre-start
	// hooks. A hook runs inside every agent of the project, with each
	// agent's creator's secrets, so no built-in project role holds it: only
	// hub admins (and a custom role a hub admin grants) write hooks.
	{ID: "project.manage_pre_start_hooks", Resource: ResourceProject, Action: "manage_pre_start_hooks", CapabilityKind: CapabilityResource, Description: "Create, update, activate or delete a project's pre-start hooks, which run inside every agent of the project (hub admin; no built-in project role holds it)", Enforcement: []string{"pkg/hub/project_pre_start_hook_handlers.go"}},
	// project.chat_post covers chat thread sends, scheduled sends, DM
	// promotion, project attachment uploads and thread posts a user sends
	// through the agent message endpoint's thread key, all decided by the
	// chat resolvers (pkg/hub/chat_access.go, ptone/scion#5518 and #5519).
	// These chat writes do not check it yet: thread create; thread rename,
	// default-agent change and delete; message edit and delete. They are
	// tracked in ptone/scion#5519.
	// Its UAT selector project:chat_post only keeps the permission in a
	// token's ceiling, so a token can delegate roles that include it (the
	// built-in project-member role). A token never posts through it: a send
	// by token needs inbox:write, and project.chat_post is decided on the
	// token holder's account (chatPostIdentity).
	{ID: "project.chat_post", Resource: ResourceProject, Action: "chat_post", CapabilityKind: CapabilityResource, UATScope: "project:chat_post", Description: "Keep project.chat_post on the token so it can grant roles that include it, such as project-member. It does not post: a token posts in a project's chat threads with inbox:write, and project.chat_post is checked on the account (project owner/admin/member, hub admin)", Enforcement: []string{"pkg/hub/chat_access.go:func (s *Server) chatUserAccess"}},
	// project.trajectory.read governs Track 2 raw trajectory segment and
	// converted ATIF listing and signed downloads (ptone/scion#9250, #9954).
	// Never bundled into agent.read or member/viewer roles; downloads write
	// a mandatory read-audit row.
	{ID: "project.trajectory.read", Resource: ResourceProject, Action: ActionTrajectoryRead, CapabilityKind: CapabilityResource, UATScope: "project_trajectory:read", Description: "List and download unredacted Track 2 agent trajectory segments and converted ATIF sessions for a project (audit-logged; project owner/admin or hub admin)", Enforcement: []string{"pkg/hub/handlers_trajectory_read.go", "pkg/hub/handlers_trajectory_atif.go"}},
	// project.trajectory.force_delete governs overriding a Tokenomics P6.2
	// trajectory capture custody hold via DELETE ?force=true (ptone/scion#9254).
	// Writes a mandatory MutationAudit row and a terminal trajectory_harvests
	// capture_gap row before dispatch.
	{ID: "project.trajectory.force_delete", Resource: ResourceProject, Action: ActionTrajectoryForceDelete, CapabilityKind: CapabilityResource, Description: "Force-delete an agent when trajectory capture custody hold applies, recording audit and capture-gap harvest rows (project owner/admin or hub admin)", Enforcement: []string{"pkg/hub/agent_delete_hold.go"}},

	{ID: "artifact.read", Resource: ResourceArtifact, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "artifact:read", AgentScopes: []string{"project:artifact:read"}, Description: "Read artifacts", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) Authorize", "pkg/artifacts/read.go:PermissionRead"}},
	{ID: "artifact.create", Resource: ResourceArtifact, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "artifact:create", AgentScopes: []string{"project:artifact:write"}, Description: "Publish artifacts", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) Authorize", "pkg/artifacts/publish.go:PermissionCreate", "pkg/artifacts/versions.go:PermissionCreate"}},
	{ID: "artifact.update", Resource: ResourceArtifact, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "artifact:update", Description: "Edit artifact metadata (title, key, expiry)", Reserved: "no artifact route checks artifact.update; PATCH on an artifact is gated by artifact.manage (adminAuthorityWith)"},
	{ID: "artifact.delete", Resource: ResourceArtifact, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "artifact:delete", Description: "Delete artifacts", Reserved: "no artifact route checks artifact.delete; DELETE on an artifact is gated by artifact.manage (ptone/scion#4529)"},
	{ID: "artifact.manage", Resource: ResourceArtifact, Action: ActionManage, CapabilityKind: CapabilityResource, UATScope: "artifact:manage", Description: "Manage artifact grants and share links", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) Authorize", "pkg/artifacts/links.go:func (s *Service) canAdministerWith", "pkg/artifacts/links.go:func (s *Service) stewardAuthority", "pkg/artifacts/retire.go:func (s *Service) retireAuthority"}},
	{ID: "artifact.steward", Resource: ResourceArtifact, Action: ActionSteward, CapabilityKind: CapabilityResource, UATScope: "artifact:steward", Description: "Share and delete artifacts owned by agents in the project (no admin grants, no moves)", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) StewardClause", "pkg/artifacts/links.go:func (s *Service) stewardAuthority"}},
	{ID: "artifact.request_review", Resource: ResourceArtifact, Action: ActionRequestReview, CapabilityKind: CapabilityScope, UATScope: "artifact:request_review", AgentScopes: []string{"project:artifact:request_review"}, Description: "Request reviews on artifacts", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) Permits", "pkg/artifacts/review_requests.go:PermissionRequestReview"}},
	{ID: "artifact.app.publish", Resource: ResourceArtifact, Action: ActionAppPublish, CapabilityKind: CapabilityScope, UATScope: "artifact_app:publish", AgentScopes: []string{"project:artifact:app:publish"}, ExcludeFromManageAlias: true, Description: "Publish interactive app declarations on HTML artifacts", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) Authorize", "pkg/artifacts/versions.go:PermissionAppPublish"}},
	{ID: "artifact.app.invoke", Resource: ResourceArtifact, Action: ActionAppInvoke, CapabilityKind: CapabilityResource, UATScope: "artifact_app:invoke", ExcludeFromManageAlias: true, Description: "Load bindings and invoke interactive artifact app actions", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) Authorize", "pkg/artifacts/apps.go:PermissionAppInvoke"}},
	{ID: "artifact.app.respond", Resource: ResourceArtifact, Action: ActionAppRespond, CapabilityKind: CapabilityResource, UATScope: "artifact_app:respond", AgentScopes: []string{"project:artifact:app:respond"}, ExcludeFromManageAlias: true, Description: "Fetch and respond to interactive artifact app requests", Enforcement: []string{"pkg/hub/artifacts_host.go:func (h *artifactHost) Authorize", "pkg/artifacts/apps.go:PermissionAppRespond"}},

	{ID: "skill.create", Resource: ResourceSkill, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "skill:create", AgentScopes: []string{"project:skill:write"}, Description: "Create skills", Enforcement: []string{"pkg/hub/skill_handlers.go"}},
	{ID: "skill.create_global", Resource: ResourceSkill, Action: ActionCreateGlobal, CapabilityKind: CapabilityScope, UATScope: "skill:create_global", ExcludeFromManageAlias: true, Description: "Create skills in the global (hub) catalog", Enforcement: []string{"pkg/hub/skill_handlers.go"}},
	{ID: "skill.read", Resource: ResourceSkill, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "skill:read", AgentScopes: []string{"project:read"}, Description: "Read skills", Enforcement: []string{"pkg/hub/skill_handlers.go"}},
	{ID: "skill.update", Resource: ResourceSkill, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "skill:update", AgentScopes: []string{"project:skill:write"}, Description: "Update skills", Enforcement: []string{"pkg/hub/skill_handlers.go"}},
	{ID: "skill.update_global", Resource: ResourceSkill, Action: ActionUpdateGlobal, CapabilityKind: CapabilityNone, UATScope: "skill:update_global", ExcludeFromManageAlias: true, Description: "Update skills in the global (hub) catalog", Enforcement: []string{"pkg/hub/skill_handlers.go", "pkg/hub/skill_file_handlers.go"}},
	{ID: "skill.delete", Resource: ResourceSkill, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "skill:delete", Description: "Delete skills", Enforcement: []string{"pkg/hub/skill_handlers.go"}},
	{ID: "skill.delete_global", Resource: ResourceSkill, Action: ActionDeleteGlobal, CapabilityKind: CapabilityNone, UATScope: "skill:delete_global", ExcludeFromManageAlias: true, Description: "Delete skills from the global (hub) catalog", Enforcement: []string{"pkg/hub/skill_handlers.go"}},
	{ID: "skill.list", Resource: ResourceSkill, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "skill:list", AgentScopes: []string{"project:read"}, Description: "List skills", Enforcement: []string{"pkg/hub/skill_handlers.go"}},

	{ID: "template.create", Resource: ResourceTemplate, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "template:create", AgentScopes: []string{"project:template:write"}, Description: "Create templates", Enforcement: []string{"pkg/hub/template_handlers.go", "pkg/hub/handlers_resource_import.go", "pkg/hub/template_reimport.go"}},
	{ID: "template.create_global", Resource: ResourceTemplate, Action: ActionCreateGlobal, CapabilityKind: CapabilityNone, UATScope: "template:create_global", ExcludeFromManageAlias: true, Description: "Create templates in the global (hub) catalog", Enforcement: []string{"pkg/hub/template_handlers.go", "pkg/hub/template_reimport.go", "pkg/hub/handlers_resource_import.go"}},
	{ID: "template.read", Resource: ResourceTemplate, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "template:read", AgentScopes: []string{"project:read"}, Description: "Read templates", Enforcement: []string{"pkg/hub/template_handlers.go"}},
	{ID: "template.update", Resource: ResourceTemplate, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "template:update", AgentScopes: []string{"project:template:write"}, Description: "Update templates", Enforcement: []string{"pkg/hub/template_handlers.go"}},
	{ID: "template.update_global", Resource: ResourceTemplate, Action: ActionUpdateGlobal, CapabilityKind: CapabilityNone, UATScope: "template:update_global", ExcludeFromManageAlias: true, Description: "Update templates in the global (hub) catalog", Enforcement: []string{"pkg/hub/template_handlers.go", "pkg/hub/template_file_handlers.go"}},
	{ID: "template.delete", Resource: ResourceTemplate, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "template:delete", Description: "Delete templates", Enforcement: []string{"pkg/hub/template_handlers.go"}},
	{ID: "template.delete_global", Resource: ResourceTemplate, Action: ActionDeleteGlobal, CapabilityKind: CapabilityNone, UATScope: "template:delete_global", ExcludeFromManageAlias: true, Description: "Delete templates from the global (hub) catalog", Enforcement: []string{"pkg/hub/template_handlers.go"}},
	{ID: "template.list", Resource: ResourceTemplate, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "template:list", AgentScopes: []string{"project:read"}, Description: "List templates", Enforcement: []string{"pkg/hub/template_handlers.go"}},

	{ID: "harness_config.create", Resource: ResourceHarnessConfig, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "harness_config:create", Description: "Create harness configs", Enforcement: []string{"pkg/hub/harness_config_handlers.go"}},
	{ID: "harness_config.read", Resource: ResourceHarnessConfig, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "harness_config:read", AgentScopes: []string{"project:read"}, Description: "Read harness configs", Enforcement: []string{"pkg/hub/harness_config_handlers.go"}},
	{ID: "harness_config.update", Resource: ResourceHarnessConfig, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "harness_config:update", Description: "Update harness configs", Enforcement: []string{"pkg/hub/harness_config_handlers.go"}},
	{ID: "harness_config.delete", Resource: ResourceHarnessConfig, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "harness_config:delete", Description: "Delete harness configs", Enforcement: []string{"pkg/hub/harness_config_handlers.go"}},
	{ID: "harness_config.list", Resource: ResourceHarnessConfig, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "harness_config:list", AgentScopes: []string{"project:read"}, Description: "List harness configs", Enforcement: []string{"pkg/hub/harness_config_handlers.go"}},

	{ID: "group.create", Resource: ResourceGroup, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "group:create", Description: "Create groups", Enforcement: []string{"pkg/hub/handlers_groups.go"}},
	{ID: "group.read", Resource: ResourceGroup, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "group:read", Description: "Read groups", Enforcement: []string{"pkg/hub/handlers_groups.go"}},
	{ID: "group.update", Resource: ResourceGroup, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "group:update", Description: "Update groups", Enforcement: []string{"pkg/hub/handlers_groups.go"}},
	{ID: "group.delete", Resource: ResourceGroup, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "group:delete", Description: "Delete groups", Enforcement: []string{"pkg/hub/handlers_groups.go"}},
	{ID: "group.list", Resource: ResourceGroup, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "group:list", Description: "List groups", Enforcement: []string{"pkg/hub/handlers_groups.go"}},
	{ID: "group.addMember", Resource: ResourceGroup, Action: ActionAddMember, CapabilityKind: CapabilityResource, UATScope: "group:addMember", Description: "Add group members", Enforcement: []string{"pkg/hub/handlers_groups.go"}},
	{ID: "group.removeMember", Resource: ResourceGroup, Action: ActionRemoveMember, CapabilityKind: CapabilityResource, UATScope: "group:removeMember", Description: "Remove group members", Enforcement: []string{"pkg/hub/handlers_groups.go"}},

	{ID: "user.read", Resource: ResourceUser, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "user:read", Description: "Read users", Enforcement: []string{"pkg/hub/handlers_users_core.go", "pkg/hub/handlers_users_provision.go:handleProvisionUser"}},
	{ID: "user.update", Resource: ResourceUser, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "user:update", Description: "Update users", Enforcement: []string{"pkg/hub/handlers_users_core.go"}},

	{ID: "policy.create", Resource: ResourcePolicy, Action: ActionCreate, CapabilityKind: CapabilityScope, Description: "Create policies", Enforcement: []string{"pkg/hub/handlers_policies.go", "pkg/hub/route_metadata.go:requireAdmin"}},
	{ID: "policy.read", Resource: ResourcePolicy, Action: ActionRead, CapabilityKind: CapabilityResource, Description: "Read policies", Enforcement: []string{"pkg/hub/handlers_policies.go", "pkg/hub/route_metadata.go:requireAdmin"}},
	{ID: "policy.update", Resource: ResourcePolicy, Action: ActionUpdate, CapabilityKind: CapabilityResource, Description: "Update policies", Enforcement: []string{"pkg/hub/handlers_policies.go", "pkg/hub/route_metadata.go:requireAdmin"}},
	{ID: "policy.delete", Resource: ResourcePolicy, Action: ActionDelete, CapabilityKind: CapabilityResource, Description: "Delete policies", Enforcement: []string{"pkg/hub/handlers_policies.go", "pkg/hub/route_metadata.go:requireAdmin"}},
	{ID: "policy.list", Resource: ResourcePolicy, Action: ActionList, CapabilityKind: CapabilityScope, Description: "List policies", Enforcement: []string{"pkg/hub/handlers_policies.go", "pkg/hub/route_metadata.go:requireAdmin"}},

	// broker.create is a hub-level permission: registration is gated by an
	// explicit hub-member role grant (seed.go hubMemberPermissionIDs), not by
	// mere authentication. Its UAT selector "broker:create" is mintable only
	// on a hub-boundary token (PermissionAllowedBoundaries). Registration is
	// admitted for interactive sessions, dev credentials and hub-boundary
	// UATs carrying broker:create, through the bearer gate
	// (authorizeBrokerCreate).
	{ID: "broker.create", Resource: ResourceBroker, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "broker:create", Description: "Create brokers", Enforcement: []string{"pkg/hub/handlers_brokers.go:authorizeBrokerCreate", "pkg/hub/handlers_projects_core.go"}},
	{ID: "broker.read", Resource: ResourceBroker, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "broker:read", Description: "Read brokers", Enforcement: []string{"pkg/hub/handlers_brokers.go"}},
	{ID: "broker.update", Resource: ResourceBroker, Action: ActionUpdate, CapabilityKind: CapabilityResource, Description: "Update brokers", Enforcement: []string{"pkg/hub/handlers_brokers.go"}},
	{ID: "broker.delete", Resource: ResourceBroker, Action: ActionDelete, CapabilityKind: CapabilityResource, Description: "Delete brokers", Enforcement: []string{"pkg/hub/handlers_brokers.go"}},
	{ID: "broker.list", Resource: ResourceBroker, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "broker:list", Description: "List brokers", Enforcement: []string{"pkg/hub/handlers_brokers.go"}},
	// broker.auto_provide gates turning on a broker's auto-provide setting,
	// which offers the broker to every project on the hub. It has no UAT
	// selector, so a user access token never carries it.
	{ID: "broker.auto_provide", Resource: ResourceBroker, Action: ActionAutoProvide, CapabilityKind: CapabilityScope, Description: "Offer a broker to every project (auto-provide)", Enforcement: []string{"pkg/hub/handlers_brokers.go:authorizeBrokerAutoProvide"}},
	// broker.manage gates registering a broker as admin-managed and approving
	// or revoking a broker's admin-managed status (ptone/scion#7829). It has
	// no UAT selector, so a user access token never carries it, and it is not
	// granted by the owner relationship policy.
	{ID: "broker.manage", Resource: ResourceBroker, Action: ActionManage, CapabilityKind: CapabilityScope, Description: "Register and approve admin-managed brokers", Enforcement: []string{"pkg/hub/broker_policy.go:authorizeBrokerRegistrationPolicy", "pkg/hub/broker_policy.go:authorizeBrokerManage"}},
	{ID: "broker.dispatch", Resource: ResourceBroker, Action: ActionDispatch, CapabilityKind: CapabilityResource, Description: "Dispatch through brokers", Enforcement: []string{"pkg/hub/handlers_brokers.go"}},

	{ID: "gcp_service_account.create", Resource: ResourceGCPServiceAccount, Action: ActionCreate, CapabilityKind: CapabilityScope, Description: "Create GCP service accounts", Enforcement: []string{"pkg/hub/gcp/handlers_gcp_identity.go"}},
	{ID: "gcp_service_account.read", Resource: ResourceGCPServiceAccount, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "gcp_service_account:read", Description: "Read GCP service accounts", Enforcement: []string{"pkg/hub/gcp/handlers_gcp_identity.go"}},
	{ID: "gcp_service_account.delete", Resource: ResourceGCPServiceAccount, Action: ActionDelete, CapabilityKind: CapabilityResource, Description: "Delete GCP service accounts", Enforcement: []string{"pkg/hub/gcp/handlers_gcp_identity.go"}},
	{ID: "gcp_service_account.list", Resource: ResourceGCPServiceAccount, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "gcp_service_account:list", Description: "List GCP service accounts", Enforcement: []string{"pkg/hub/gcp/handlers_gcp_identity.go"}},
	{ID: "gcp_service_account.verify", Resource: ResourceGCPServiceAccount, Action: ActionVerify, CapabilityKind: CapabilityResource, UATScope: "gcp_service_account:verify", Description: "Verify GCP service accounts", Enforcement: []string{"pkg/hub/gcp/handlers_gcp_identity.go"}},
	{ID: "gcp_service_account.mint", Resource: ResourceGCPServiceAccount, Action: ActionMint, CapabilityKind: CapabilityScope, Description: "Create Hub-minted GCP service accounts", Enforcement: []string{"pkg/hub/gcp/handlers_gcp_identity.go"}},
	// AgentScopes names project:agent:sa_assign only, its own agent scope
	// distinct from project:agent:create (ptone/scion#2339): a ceiling that
	// covers agent.create does not thereby cover this permission, and vice
	// versa. authz.go's effectiveAgentScopes adds project:agent:sa_assign for
	// a verified agent JWT signed before the split that holds
	// project:agent:create, so such a token keeps authorizing this
	// permission.
	{ID: "gcp_service_account.assign", Resource: ResourceGCPServiceAccount, Action: ActionAssign, CapabilityKind: CapabilityResource, UATScope: "gcp_service_account:assign", AgentScopes: []string{"project:agent:sa_assign"}, Description: "Assign GCP service accounts to agents", Enforcement: []string{"pkg/hub/gcp/handlers_gcp_identity.go", "pkg/hub/internal/authz/authz.go"}},

	// Hub resource type — hub-level administrative operations (Phase 2 D4 resolution)
	{ID: "hub.settings.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, Description: "Read hub settings", NonRouteUse: []string{"Phase 2 D4 route guard conversion"}},
	{ID: "hub.settings.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_settings:update", Description: "Update hub settings", Enforcement: []string{"pkg/hub/handlers_skills_injection.go:setHubInjectedSkills"}},
	{ID: "hub.config.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_config:read", Description: "Read server configuration", Enforcement: []string{"pkg/hub/route_metadata.go:admin.serverConfig", "pkg/hub/admin_settings.go:handleAdminServerConfig"}},
	{ID: "hub.config.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_config:update", Description: "Update server configuration", Enforcement: []string{"pkg/hub/admin_settings.go:handleAdminServerConfig", "pkg/hub/admin_settings.go:handleAdminServerConfigSectionReset", "pkg/hub/deps_substratesnapshots.go:AuthorizePublishedSnapshotTag"}},
	{ID: "hub.maintenance.execute", Resource: ResourceHub, Action: ActionExecute, CapabilityKind: CapabilityScope, Description: "Execute maintenance operations", NonRouteUse: []string{"Phase 2 D4 route guard conversion"}},
	{ID: "hub.diagnostics.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_diagnostics:read", Description: "Read diagnostics and logs", Enforcement: []string{"pkg/hub/route_metadata.go:admin.diagnostics.logs", "pkg/hub/route_metadata.go:admin.diagnostics.logsStream", "pkg/hub/route_metadata.go:admin.messaging.divergence", "pkg/hub/handlers_diagnostics.go:handleDiagnosticsLogsStream"}},
	{ID: "hub.health.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_health:read", Description: "Read health summary", Enforcement: []string{"pkg/hub/route_metadata.go:admin.health.summary", "pkg/hub/route_metadata.go:admin.gcpQuota", "pkg/hub/route_metadata.go:admin.orphanedAgents"}},
	{ID: "hub.admin_mode.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, Description: "Read admin mode state", Enforcement: []string{"pkg/hub/route_metadata.go:admin.maintenance"}},
	{ID: "hub.admin_mode.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, Description: "Update admin mode", NonRouteUse: []string{"PUT in pkg/hub/admin_mode.go:handleAdminMaintenance; the route guard checks hub.admin_mode.read"}},
	{ID: "hub.integrations.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_integrations:read", Description: "Read integrations", Enforcement: []string{"pkg/hub/route_metadata.go:admin.integrations", "pkg/hub/route_metadata.go:admin.integrations.byName"}},
	{ID: "hub.integrations.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_integrations:update", Description: "Update integration settings and restart integrations (install, update and credential settings need an interactive session)", Enforcement: []string{"pkg/hub/handlers_integrations.go:handleAdminIntegrationByName"}},
	{ID: "hub.lifecycle_hooks.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_lifecycle_hooks:read", Description: "Read lifecycle hooks", Enforcement: []string{"pkg/hub/route_metadata.go:admin.lifecycleHooks", "pkg/hub/hub_pre_start_hook_handlers.go:isHubAdminIdentity"}},
	{ID: "hub.lifecycle_hooks.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_lifecycle_hooks:update", Description: "Update lifecycle hooks", Enforcement: []string{"pkg/hub/handlers_lifecycle_hooks.go:handleAdminLifecycleHooks", "pkg/hub/hub_pre_start_hook_handlers.go:requireHubAdmin"}},
	{ID: "hub.allow_list.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_allow_list:read", Description: "Read allow list", Enforcement: []string{"pkg/hub/route_metadata.go:admin.allowList", "pkg/hub/route_metadata.go:admin.allowList.byEmail"}},
	{ID: "hub.allow_list.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_allow_list:update", Description: "Update allow list", NonRouteUse: []string{"writes in pkg/hub/admin_allow_list.go; the route guard checks hub.allow_list.read"}},
	{ID: "hub.project_defaults.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_project_defaults:read", Description: "Read project defaults", Enforcement: []string{"pkg/hub/route_metadata.go:admin.projectDefaults"}},
	{ID: "hub.project_defaults.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_project_defaults:update", Description: "Update project defaults", Enforcement: []string{"pkg/hub/admin_project_defaults.go:handleAdminProjectDefaults"}},
	{ID: "hub.messaging.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_messaging:update", Description: "Update messaging switches", Enforcement: []string{"pkg/hub/route_metadata.go:admin.messaging", "pkg/hub/admin_messaging.go:handleAdminMessaging"}},
	{ID: "hub.experiments.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_experiments:update", Description: "Read and update hub-wide experiment overrides", Enforcement: []string{"pkg/hub/route_metadata.go:admin.experiments", "pkg/hub/admin_experiments.go:handleAdminExperiments"}},
	{ID: "hub.conduit_grant_keys.execute", Resource: ResourceHub, Action: ActionExecute, CapabilityKind: CapabilityScope, Description: "Rotate or revoke the conduit grant signing keys", Enforcement: []string{"pkg/hub/route_metadata.go:admin.conduit.grantKeys.rotate", "pkg/hub/conduit_grants.go:handleAdminConduitGrantKeyRotate", "pkg/hub/route_metadata.go:admin.conduit.grantKeys.revoke", "pkg/hub/conduit_grants.go:handleAdminConduitGrantKeyRevoke"}},
	{ID: "hub.auth_reset.execute", Resource: ResourceHub, Action: ActionExecute, CapabilityKind: CapabilityScope, Description: "Reset all auth", NonRouteUse: []string{"Phase 2 D4 route guard conversion"}},
	{ID: "hub.scheduler.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_scheduler:read", Description: "Read scheduler", Enforcement: []string{"pkg/hub/route_metadata.go:admin.scheduler"}},
	{ID: "hub.scheduler.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, Description: "Update scheduler", NonRouteUse: []string{"Phase 2 D4 route guard conversion"}},
	{ID: "hub.federation.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, Description: "Read federation config", Reserved: "no route checks hub.federation.read"},
	{ID: "hub.federation.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, Description: "Update federation config", Reserved: "no route checks hub.federation.update"},
	{ID: "hub.teams_manifest.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_teams_manifest:read", Description: "Read teams manifest", Enforcement: []string{"pkg/hub/route_metadata.go:admin.integrations.teamsManifest"}},
	{ID: "hub.teams_manifest.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, Description: "Update teams manifest", Reserved: "no route checks hub.teams_manifest.update; the teams manifest route checks hub.teams_manifest.read"},
	{ID: "hub.validate.execute", Resource: ResourceHub, Action: ActionExecute, CapabilityKind: CapabilityScope, UATScope: "hub_validate:execute", Description: "Validate resources", Enforcement: []string{"pkg/hub/route_metadata.go:admin.validateResources"}},
	{ID: "hub.github_app.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_github_app:read", Description: "Read GitHub app configuration", Enforcement: []string{"pkg/hub/route_metadata.go:githubApp.config.read", "pkg/hub/route_metadata.go:githubApp.installations.list", "pkg/hub/route_metadata.go:githubApp.installations.read", "pkg/hub/route_metadata.go:githubApp.repoRouting.list"}},
	{ID: "hub.github_app.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "hub_github_app:update", Description: "Manage GitHub App installations, discover, sync permissions and manage trigger repository routing (configuration updates need an interactive session)", Enforcement: []string{"pkg/hub/route_metadata.go:githubApp.installations.create", "pkg/hub/route_metadata.go:githubApp.installations.update", "pkg/hub/route_metadata.go:githubApp.installations.delete", "pkg/hub/route_metadata.go:githubApp.installations.discover", "pkg/hub/route_metadata.go:githubApp.syncPermissions", "pkg/hub/route_metadata.go:githubApp.repoRouting.set", "pkg/hub/route_metadata.go:githubApp.repoRouting.delete"}},
	{ID: "hub.jira.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_jira:read", Description: "Read Jira Cloud site configuration, readiness, and Atlassian service account pool", Enforcement: []string{"pkg/hub/route_metadata.go:jira.config.read", "pkg/hub/route_metadata.go:jira.serviceAccounts.list"}},
	{ID: "hub.jira.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, Description: "Update Jira Cloud site configuration, rotate webhook secret, and manage Atlassian service account pool (interactive session only)", Enforcement: []string{"pkg/hub/route_metadata.go:jira.config.update", "pkg/hub/route_metadata.go:jira.webhookSecret.rotate", "pkg/hub/route_metadata.go:jira.serviceAccounts.create", "pkg/hub/route_metadata.go:jira.serviceAccounts.update", "pkg/hub/route_metadata.go:jira.serviceAccounts.delete", "pkg/hub/route_metadata.go:jira.serviceAccounts.verify"}},
	{ID: "hub.scim.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_scim:read", Description: "Read SCIM 2.0 provisioning configuration and bearer token metadata (super-admin only)", Enforcement: []string{"pkg/hub/route_metadata.go:admin.scim.config.read", "pkg/hub/route_metadata.go:admin.scim.tokens.list"}},
	{ID: "hub.scim.update", Resource: ResourceHub, Action: ActionUpdate, CapabilityKind: CapabilityScope, Description: "Update SCIM 2.0 provisioning configuration and manage bearer tokens (super-admin, interactive session only)", Enforcement: []string{"pkg/hub/route_metadata.go:admin.scim.config.update", "pkg/hub/route_metadata.go:admin.scim.tokens.create", "pkg/hub/route_metadata.go:admin.scim.tokens.revoke", "pkg/hub/route_metadata.go:admin.scim.tokens.delete"}},
	{ID: "hub.metrics.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "hub_metrics:read", Description: "Read metrics dashboard", Enforcement: []string{"pkg/hub/route_metadata.go:admin.metricsDashboard", "pkg/hub/route_metadata.go:admin.metricsDashboard.legacy"}},
	{ID: "hub.env_vars.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityScope, Description: "List hub-level environment variables (read only; excludes secrets)", Enforcement: []string{"pkg/hub/handlers_env_secrets.go:listEnvVars"}},
	{ID: "hub.audit.read", Resource: ResourceHub, Action: ActionRead, CapabilityKind: CapabilityNone, UATScope: "hub_audit:read", Description: "Explain authorization decisions for other principals (super-admin only)", NonRouteUse: []string{"audit_authz.go explain-for-other-principal gate"}},
	{ID: "test_identity.issue", Resource: ResourceTestIdentity, Action: ActionIssue, CapabilityKind: CapabilityScope, UATScope: "test_identity:issue", Description: "Issue short-lived synthetic member or viewer test identities (only when the hub runs with --test-mode=member or above)", Enforcement: []string{"pkg/hub/route_metadata.go:testIdentities.create", "pkg/hub/route_metadata.go:testIdentities.list", "pkg/hub/route_metadata.go:testIdentities.token", "pkg/hub/route_metadata.go:testIdentities.webLoginCode", "pkg/hub/route_metadata.go:testIdentities.delete", "pkg/hub/route_metadata.go:testIdentityDelegations.create", "pkg/hub/route_metadata.go:testIdentityDelegations.list", "pkg/hub/route_metadata.go:testIdentityDelegations.revoke", "pkg/hub/handlers_test_identities.go:testIdentityCaller", "pkg/hub/handlers_test_identity_delegations.go:testIdentityDelegationCaller"}},
	{ID: "test_identity.issue_admin", Resource: ResourceTestIdentity, Action: ActionIssueAdmin, CapabilityKind: CapabilityScope, UATScope: "test_identity:issue_admin", Description: "Issue short-lived test identities holding an expiring hub-admin role (only on hubs started with --test-mode=admin or above); held only by super-admin", Enforcement: []string{"pkg/hub/route_metadata.go:testIdentities.admin.create", "pkg/hub/route_metadata.go:testIdentities.admin.revokeAll", "pkg/hub/handlers_test_admin_identities.go:testAdminIssuer"}},
	{ID: "test_identity.issue_super_admin", Resource: ResourceTestIdentity, Action: ActionIssueSuperAdmin, CapabilityKind: CapabilityScope, UATScope: "test_identity:issue_super_admin", Description: "Issue short-lived test identities holding an expiring super-admin role (only on hubs started with --test-mode=super-admin); held only by super-admin", Enforcement: []string{"pkg/hub/handlers_test_admin_identities.go:testAdminIssuer"}},

	// System One provider instances (ptone/scion#8044). Interactive session
	// only (CREDENTIAL_MANAGEMENT): no UATScope is minted.
	{ID: "system_one_instance.read", Resource: ResourceSystemOneInstance, Action: ActionRead, CapabilityKind: CapabilityScope, Description: "List and read System One provider instances", Enforcement: []string{"pkg/hub/route_metadata.go:admin.systemOne.instances", "pkg/hub/route_metadata.go:admin.systemOne.instances.byName"}},
	{ID: "system_one_instance.create", Resource: ResourceSystemOneInstance, Action: ActionCreate, CapabilityKind: CapabilityScope, Description: "Create System One provider instances and bind hub-scoped internal API keys", Enforcement: []string{"pkg/hub/handlers_system_one_instances.go:handleAdminSystemOneInstances"}},
	{ID: "system_one_instance.update", Resource: ResourceSystemOneInstance, Action: ActionUpdate, CapabilityKind: CapabilityResource, Description: "Update System One provider instances and rotate credentials within the existing auth mode", Enforcement: []string{"pkg/hub/handlers_system_one_instances.go:handleAdminSystemOneInstanceByName"}},
	{ID: "system_one_instance.delete", Resource: ResourceSystemOneInstance, Action: ActionDelete, CapabilityKind: CapabilityResource, Description: "Delete System One provider instances and their stored credentials", Enforcement: []string{"pkg/hub/handlers_system_one_instances.go:handleAdminSystemOneInstanceByName"}},
	{ID: "system_one_instance.execute", Resource: ResourceSystemOneInstance, Action: ActionExecute, CapabilityKind: CapabilityResource, Description: "Probe System One provider instances with inline specs or model queries", Enforcement: []string{"pkg/hub/handlers_system_one_instances.go:handleAdminSystemOneInstanceByName"}},

	// Quota management (Phase 2B — Limits/Quotas)
	{ID: "quota.read", Resource: ResourceQuota, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "quota:read", Description: "Read limit definitions, entitlements, and usage", Enforcement: []string{"pkg/hub/handlers_quota.go", "pkg/hub/route_metadata.go:admin.limits", "pkg/hub/route_metadata.go:admin.limits.byId", "pkg/hub/route_metadata.go:admin.entitlements.byId", "pkg/hub/route_metadata.go:admin.usage", "pkg/hub/route_metadata.go:admin.usage.byLimit"}},
	{ID: "quota.create", Resource: ResourceQuota, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "quota:create", Description: "Create limit definitions and entitlement bindings", Enforcement: []string{"pkg/hub/handlers_quota.go:requireWritePermissionForQuota"}},
	{ID: "quota.update", Resource: ResourceQuota, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "quota:update", Description: "Update limit definitions, entitlement bindings and broker settings", Enforcement: []string{"pkg/hub/handlers_quota.go:requireWritePermissionForQuota", "pkg/hub/broker_settings_handlers.go:authorizeBrokerSettingsWrite"}},
	{ID: "quota.delete", Resource: ResourceQuota, Action: ActionDelete, CapabilityKind: CapabilityScope, UATScope: "quota:delete", Description: "Delete limit definitions and entitlement bindings", Enforcement: []string{"pkg/hub/handlers_quota.go:requireWritePermissionForQuota"}},

	// Role management (Phase 2 PR-C1)
	{ID: "role.read", Resource: ResourceRole, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "role:read", Description: "Read role definitions", Enforcement: []string{"pkg/hub/handlers_roles.go"}},
	{ID: "role.create", Resource: ResourceRole, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "role:create", Description: "Create custom role definitions", Enforcement: []string{"pkg/hub/handlers_roles.go"}},
	{ID: "role.update", Resource: ResourceRole, Action: ActionUpdate, CapabilityKind: CapabilityScope, UATScope: "role:update", Description: "Update custom role definitions", Enforcement: []string{"pkg/hub/handlers_roles.go"}},
	{ID: "role.delete", Resource: ResourceRole, Action: ActionDelete, CapabilityKind: CapabilityScope, UATScope: "role:delete", Description: "Delete custom role definitions", Enforcement: []string{"pkg/hub/handlers_roles.go"}},
	{ID: "role_binding.read", Resource: ResourceRoleBinding, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "role_binding:read", Description: "Read role bindings", Enforcement: []string{"pkg/hub/handlers_roles.go"}},
	{ID: "role_binding.create", Resource: ResourceRoleBinding, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "role_binding:create", Description: "Create role bindings", Enforcement: []string{"pkg/hub/handlers_roles.go"}},
	{ID: "role_binding.delete", Resource: ResourceRoleBinding, Action: ActionDelete, CapabilityKind: CapabilityScope, UATScope: "role_binding:delete", Description: "Delete role bindings", Enforcement: []string{"pkg/hub/handlers_roles.go"}},

	// Access constraint management (AC1 — Operator Access Constraint Backend)
	{ID: "access_constraint.admin", Resource: ResourceAccessConstraint, Action: ActionAdmin, CapabilityKind: CapabilityScope, UATScope: "access_constraint:admin", Description: "Administer access constraints (create, update, delete)", Enforcement: []string{"pkg/hub/handlers_access_constraints.go"}},
	{ID: "access_constraint.read", Resource: ResourceAccessConstraint, Action: ActionRead, CapabilityKind: CapabilityScope, UATScope: "access_constraint:read", Description: "Read access constraints", Enforcement: []string{"pkg/hub/handlers_access_constraints.go", "pkg/hub/handlers_admin_effective_permissions.go"}},

	// Scheduled event / recurring schedule permissions (project-scoped)
	{ID: "scheduled_event.read", Resource: ResourceScheduledEvent, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "scheduled_event:read", Description: "Read a scheduled event", Enforcement: []string{"pkg/hub/scheduler/handlers_scheduled_events.go", "pkg/hub/scheduler/handlers_schedules.go"}},
	{ID: "scheduled_event.list", Resource: ResourceScheduledEvent, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "scheduled_event:list", Description: "List scheduled events", Enforcement: []string{"pkg/hub/scheduler/handlers_scheduled_events.go", "pkg/hub/scheduler/handlers_schedules.go"}},
	{ID: "scheduled_event.create", Resource: ResourceScheduledEvent, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "scheduled_event:create", Description: "Create a scheduled event", Enforcement: []string{"pkg/hub/scheduler/handlers_scheduled_events.go", "pkg/hub/scheduler/handlers_schedules.go"}},
	{ID: "scheduled_event.delete", Resource: ResourceScheduledEvent, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "scheduled_event:delete", Description: "Cancel a scheduled event or delete a schedule", Enforcement: []string{"pkg/hub/scheduler/handlers_scheduled_events.go", "pkg/hub/scheduler/handlers_schedules.go"}},
	{ID: "scheduled_event.update", Resource: ResourceScheduledEvent, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "scheduled_event:update", Description: "Update, pause or resume a recurring schedule", Enforcement: []string{"pkg/hub/scheduler/handlers_schedules.go"}},

	{ID: "github_trigger.comment", Resource: ResourceGitHubTrigger, Action: ActionComment, CapabilityKind: CapabilityScope, UATScope: "github_trigger:comment", Description: "Post comments on GitHub as the GitHub App through project triggers", NonRouteUse: []string{"Stage 3 github.comment trigger action author and execution check (ptone/scion#836)"}},
	{ID: "github_trigger.configure", Resource: ResourceGitHubTrigger, Action: ActionConfigure, CapabilityKind: CapabilityResource, UATScope: "github_trigger:configure", Description: "Configure GitHub trigger source settings for a project", Enforcement: []string{"pkg/hub/triggerhandlers/handlers_github_trigger_settings.go:HandlePutProjectGitHubTriggerSettings"}},

	// Trigger and webhook endpoint permissions (project-scoped, ptone/scion#7961)
	{ID: "trigger.read", Resource: ResourceTrigger, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "trigger:read", Description: "Read a trigger definition, fire history or trigger event", Enforcement: []string{"pkg/hub/triggerhandlers/handlers_triggers.go", "pkg/hub/triggerhandlers/handlers_trigger_events.go"}},
	{ID: "trigger.list", Resource: ResourceTrigger, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "trigger:list", Description: "List trigger definitions or trigger events", Enforcement: []string{"pkg/hub/triggerhandlers/handlers_triggers.go", "pkg/hub/triggerhandlers/handlers_trigger_events.go"}},
	{ID: "trigger.create", Resource: ResourceTrigger, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "trigger:create", Description: "Create a trigger definition", Enforcement: []string{"pkg/hub/triggerhandlers/handlers_triggers.go", "pkg/hub/handlers_webhook_endpoints.go"}},
	{ID: "trigger.delete", Resource: ResourceTrigger, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "trigger:delete", Description: "Delete a trigger definition", Enforcement: []string{"pkg/hub/triggerhandlers/handlers_triggers.go"}},
	{ID: "trigger.update", Resource: ResourceTrigger, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "trigger:update", Description: "Update, pause or resume a trigger definition", Enforcement: []string{"pkg/hub/triggerhandlers/handlers_triggers.go"}},
	{ID: "trigger.react_as_agent", Resource: ResourceTrigger, Action: ActionReactAsAgent, CapabilityKind: CapabilityScope, UATScope: "trigger:react_as_agent", Description: "React to chat messages as the hub-resolved addressee agent through project triggers", NonRouteUse: []string{"Phase 1 react chat trigger action author and execution check (ptone/scion#12066)"}},
	{ID: "trigger.chat_manage", Resource: ResourceTrigger, Action: ActionChatManage, CapabilityKind: CapabilityScope, UATScope: "trigger:chat_manage", Description: "Enable or disable project-level chat trigger sources (group and direct conversations)", Enforcement: []string{"pkg/hub/handlers_chat_trigger_sources.go"}},
	{ID: "webhook_endpoint.read", Resource: ResourceWebhookEndpoint, Action: ActionRead, CapabilityKind: CapabilityResource, UATScope: "webhook_endpoint:read", Description: "Read a webhook endpoint", Enforcement: []string{"pkg/hub/handlers_webhook_endpoints.go"}},
	{ID: "webhook_endpoint.list", Resource: ResourceWebhookEndpoint, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "webhook_endpoint:list", Description: "List webhook endpoints", Enforcement: []string{"pkg/hub/handlers_webhook_endpoints.go"}},
	{ID: "webhook_endpoint.create", Resource: ResourceWebhookEndpoint, Action: ActionCreate, CapabilityKind: CapabilityScope, UATScope: "webhook_endpoint:create", Description: "Create a webhook endpoint", Enforcement: []string{"pkg/hub/handlers_webhook_endpoints.go"}},
	{ID: "webhook_endpoint.update", Resource: ResourceWebhookEndpoint, Action: ActionUpdate, CapabilityKind: CapabilityResource, UATScope: "webhook_endpoint:update", Description: "Update, disable, enable or rotate the secret of a webhook endpoint", Enforcement: []string{"pkg/hub/handlers_webhook_endpoints.go"}},
	{ID: "webhook_endpoint.send", Resource: ResourceWebhookEndpoint, Action: ActionSend, CapabilityKind: CapabilityResource, UATScope: "webhook_endpoint:send", Description: "Send an authenticated webhook event or live test event to a webhook endpoint", Enforcement: []string{"pkg/hub/handlers_hooks_ingress.go", "pkg/hub/trigger_authz.go", "pkg/hub/triggerhandlers/handlers_webhook_test_send.go"}},
	{ID: "webhook_endpoint.delete", Resource: ResourceWebhookEndpoint, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "webhook_endpoint:delete", Description: "Delete a webhook endpoint", Enforcement: []string{"pkg/hub/handlers_webhook_endpoints.go"}},

	// Cross-consumer direct rule authoring permission for agent principals
	// (ptone/scion#10464). Grantable via custom roles only; never in any
	// default built-in project/hub role (other than super-admin's full set)
	// or default agent role ladder. Inert until direct-authoring enforcement
	// lands in follow-up slices.
	{ID: "rule.author_direct", Resource: ResourceRule, Action: ActionAuthorDirect, CapabilityKind: CapabilityScope, Description: "Author triggers and message policies directly as an agent without submitting a rule proposal (custom roles only)", NonRouteUse: []string{"Direct rule authoring permission for agent principals across triggers and message policies (ptone/scion#10464)"}},

	// Extensions to existing resource types (Phase 2 D4 resolution)
	{ID: "user.invite", Resource: ResourceUser, Action: ActionInvite, CapabilityKind: CapabilityScope, UATScope: "user:invite", Description: "Invite users", Enforcement: []string{"pkg/hub/route_metadata.go:admin.users.invite", "pkg/hub/route_metadata.go:admin.users.invite.bulk", "pkg/hub/route_metadata.go:admin.invites", "pkg/hub/route_metadata.go:admin.invites.byId", "pkg/hub/handlers_users_provision.go:handleProvisionUser"}},
	{ID: "user.suspend", Resource: ResourceUser, Action: ActionSuspend, CapabilityKind: CapabilityResource, UATScope: "user:suspend", Description: "Suspend users", Enforcement: []string{"pkg/hub/handlers_users_core.go"}},
	{ID: "user.promote", Resource: ResourceUser, Action: ActionPromote, CapabilityKind: CapabilityResource, UATScope: "user:promote", Description: "Promote or demote users", Enforcement: []string{"pkg/hub/handlers_users_core.go"}},
	{ID: "user.merge", Resource: ResourceUser, Action: "merge", CapabilityKind: CapabilityResource, Description: "Merge duplicate user profiles", Enforcement: []string{"pkg/hub/deps_multiidentity.go:RequireAdminMerge"}},
	{ID: "user.delete", Resource: ResourceUser, Action: ActionDelete, CapabilityKind: CapabilityResource, UATScope: "user:delete", Description: "Delete users", Enforcement: []string{"pkg/hub/handlers_users_core.go"}},
	{ID: "user.list", Resource: ResourceUser, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "user:list", Description: "List users", Enforcement: []string{"pkg/hub/handlers_users_core.go:listUsers"}},
	{ID: "project.clone", Resource: ResourceProject, Action: ActionClone, CapabilityKind: CapabilityResource, UATScope: "project:clone", Description: "Clone projects", NonRouteUse: []string{"Phase 2 D4 route guard conversion"}},
	{ID: "project.export", Resource: ResourceProject, Action: ActionExport, CapabilityKind: CapabilityResource, UATScope: "project:export", Description: "Export projects as portable template bundles", NonRouteUse: []string{"Scoped-token ceiling selector checked in authorizeProjectExport"}},
	{ID: "project.import", Resource: ResourceProject, Action: ActionImport, CapabilityKind: CapabilityResource, UATScope: "project:import", Description: "Import portable project template bundles", NonRouteUse: []string{"Scoped-token ceiling selector checked in authorizeProjectBundleImport"}},
	{ID: "project.list", Resource: ResourceProject, Action: ActionList, CapabilityKind: CapabilityScope, UATScope: "project:list", Description: "List projects", Enforcement: []string{"pkg/hub/handlers_projects_core.go:listProjects", "pkg/hub/skill_handlers.go:listSkills", "pkg/hub/internal/authz/authz_list.go"}},
	{ID: "skill.register", Resource: ResourceSkill, Action: ActionRegister, CapabilityKind: CapabilityScope, UATScope: "skill:register", Description: "Register skills in registries", NonRouteUse: []string{"Phase 2 D4 route guard conversion"}},

	{ID: "agent.status_update", Resource: ResourceAgent, Action: "status_update", AgentScopes: []string{"agent:status:update"}, Description: "Update own agent status", NonRouteUse: []string{"agent token self-status endpoint"}},
	{ID: "agent.log_append", Resource: ResourceAgent, Action: "log_append", Description: "Append own agent logs", Reserved: "no handler checks agent.log_append; the agent:log:append agent scope maps to no permission while it is reserved"},
	{ID: "project.secret_read", Resource: ResourceProject, Action: "secret_read", UATScope: "project:secret_read", AgentScopes: []string{"project:secret:read"}, Description: "Read project secret values through agents at runtime; required for the full agent role", NonRouteUse: []string{"agent secret/env resolution"}},
	{ID: "agent.notify", Resource: ResourceAgent, Action: "notify", AgentScopes: []string{"project:agent:notify"}, Description: "Manage own notification subscriptions", NonRouteUse: []string{"agent notification endpoints"}},
	{ID: "agent.token_refresh", Resource: ResourceAgent, Action: "token_refresh", AgentScopes: []string{"agent:token:refresh"}, Description: "Refresh own agent token", NonRouteUse: []string{"agent token refresh endpoint"}},
	{ID: "agent.port_forward", Resource: ResourceAgent, Action: "port_forward", AgentScopes: []string{"agent:port:forward"}, Description: "Register and hold forwarded ports", NonRouteUse: []string{"agent port tunnel endpoints"}},
	{ID: "agent.identity_token", Resource: ResourceAgent, Action: "identity_token", AgentScopes: []string{"agent:identity:token"}, Description: "Request OIDC identity tokens", NonRouteUse: []string{"agent identity token endpoint"}},

	// Material delivery and runtime-use permissions (ptone/scion#2129).
	// *.deliver governs launch-time delivery of a secret, stored environment
	// variable or stored skill reference to a target agent. It carries no
	// AgentScopes and is intended for the internal hub-delivery credential
	// only (ptone/scion#2228), never an agent JWT. Holding *.deliver through a
	// role never substitutes for the association, progeny or skill-default
	// grant required for the selected item.
	// secret.use governs an agent's own runtime retrieval and is admitted
	// under an agent JWT via the AgentScopes mapping below. gcp_service_account.use
	// keeps AgentScopes nil: the GCP token scope names one service account
	// instance (project:gcp:token:<sa-id>), so its agent-credential admission
	// is decided per resource instead of from this permission's static
	// scope list. See pkg/hub/authz.go's agent-scope restriction and its
	// request-local synthetic grant, both keyed on PermissionGCPServiceAccountUse.
	{ID: "secret.deliver", Resource: ResourceSecret, Action: ActionDeliver, Description: "Deliver a secret to an agent at launch", NonRouteUse: []string{"material delivery grant evaluation"}},
	{ID: "env_var.deliver", Resource: ResourceEnvVar, Action: ActionDeliver, Description: "Deliver a stored environment variable to an agent at launch", NonRouteUse: []string{"material delivery grant evaluation"}},
	{ID: "skill_injection.deliver", Resource: ResourceSkillInjection, Action: ActionDeliver, Description: "Deliver a stored skill reference to an agent at launch", NonRouteUse: []string{"material delivery grant evaluation"}},
	{ID: "secret.use", Resource: ResourceSecret, Action: ActionUse, AgentScopes: []string{"project:secret:read"}, Description: "Retrieve a secret value at runtime by key", Enforcement: []string{"pkg/hub/material_runtime.go"}},
	{ID: "gcp_service_account.use", Resource: ResourceGCPServiceAccount, Action: ActionUse, Description: "Mint a token as an assigned GCP service account", NonRouteUse: []string{"GCP token mint request", "GCS link object fetch"}},

	// Self-scoped permissions act only on the holder's own records. A user
	// access token needs the exact selector, and the target checks in
	// Server.authorizeSelfScoped apply. Mint eligibility is "the issuer is
	// an active user"; see permissions.IsSelfPermission.
	{ID: "inbox.read", Resource: ResourceInbox, Action: ActionRead, UATScope: "inbox:read", Description: "Read your own inbox, notifications and direct messages", Enforcement: []string{"pkg/hub/internal/authorize/authorize.go:AuthorizeSelfScoped", "pkg/hub/handlers_messages.go", "pkg/hub/handlers_conversations.go", "pkg/hub/handlers_conversation_resolve.go", "pkg/hub/handlers_notifications.go"}},
	{ID: "inbox.write", Resource: ResourceInbox, Action: ActionWrite, UATScope: "inbox:write", Description: "Send, change and remove your own inbox items and direct messages", Enforcement: []string{"pkg/hub/internal/authorize/authorize.go:AuthorizeSelfScoped", "pkg/hub/handlers_messages.go", "pkg/hub/handlers_conversations.go", "pkg/hub/handlers_notifications.go"}},
	{ID: "user_skill_injection.update", Resource: ResourceUserSkillInjection, Action: ActionUpdate, UATScope: "user_skill_injection:update", Description: "Change the skills injected into your own agents", Enforcement: []string{"pkg/hub/internal/authorize/authorize.go:AuthorizeSelfScoped", "pkg/hub/handlers_skills_injection.go"}},
	{ID: "federation_token.mint", Resource: ResourceFederationToken, Action: ActionMint, UATScope: "federation_token:mint", Description: "Obtain a short-lived user access credential for yourself to present to a peer hub", Enforcement: []string{"pkg/hub/internal/authorize/authorize.go:SelfScopedDecisionWith", "pkg/hub/handlers_federation_token.go:handleFederationToken"}},
}

// IsReserved reports whether p is a reserved row (see Permission.Reserved).
// A blank or whitespace-only Reserved does not count.
func (p Permission) IsReserved() bool {
	return strings.TrimSpace(p.Reserved) != ""
}

// ReservedIDs returns the IDs of the Reserved registry rows, in registry
// order.
func ReservedIDs() []string {
	var out []string
	for _, p := range Registry {
		if p.IsReserved() {
			out = append(out, p.ID)
		}
	}
	return out
}

// ResourceActions returns item-level capability actions keyed by resource type.
func ResourceActions() map[string][]string {
	return actionsByKind(CapabilityResource)
}

// ScopeActions returns collection/scope-level capability actions keyed by resource type.
func ScopeActions() map[string][]string {
	return actionsByKind(CapabilityScope)
}

func actionsByKind(kind CapabilityKind) map[string][]string {
	out := map[string][]string{}
	for _, permission := range Registry {
		if permission.CapabilityKind != kind {
			continue
		}
		out[permission.Resource] = append(out[permission.Resource], permission.Action)
	}
	return out
}

// UATValidScopes returns the set of scopes valid for newly-created UATs,
// including aliases.
func UATValidScopes() map[string]bool {
	out := make(map[string]bool)
	for alias := range UATManageAliases {
		out[alias] = true
	}
	for _, permission := range Registry {
		if permission.UATScope != "" {
			out[permission.UATScope] = true
		}
	}
	return out
}

// UATManageScopes returns the concrete scopes expanded from agent:manage.
func UATManageScopes() []string {
	return UATManageScopesFor(ResourceAgent)
}

// UATManageScopesFor returns the concrete scopes expanded from a manage alias
// for the given resource type.
func UATManageScopesFor(resource string) []string {
	scopes := uatScopesForResource(resource)
	sort.Strings(scopes)
	return scopes
}

// UATScopeOptions returns UAT scopes with display metadata for CLI/UI surfaces.
// Reserved permissions are left out: their scopes stay valid for existing
// tokens (UATValidScopes) but are not offered.
func UATScopeOptions(includeAliases bool) []Permission {
	var out []Permission
	for _, permission := range Registry {
		if permission.UATScope != "" && !permission.IsReserved() {
			out = append(out, permission)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UATScope < out[j].UATScope
	})
	if includeAliases {
		// Sort alias scopes for stable output order.
		aliases := make([]string, 0, len(UATManageAliases))
		for alias := range UATManageAliases {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			resource := UATManageAliases[alias]
			out = append(out, Permission{
				ID:          resource + ".manage",
				Resource:    resource,
				Action:      "manage",
				UATScope:    alias,
				Description: fmt.Sprintf("All %s scopes (convenience alias)", resource),
				NonRouteUse: []string{"UAT scope expansion alias"},
			})
		}
	}
	return out
}

// UATScopeHelp formats the canonical UAT scope list for command help text.
func UATScopeHelp() string {
	options := UATScopeOptions(true)
	width := 0
	for _, option := range options {
		if len(option.UATScope) > width {
			width = len(option.UATScope)
		}
	}
	lines := make([]string, 0, len(options))
	for _, option := range options {
		lines = append(lines, fmt.Sprintf("  %-*s  %s", width, option.UATScope, option.Description))
	}
	return strings.Join(lines, "\n")
}

func uatScopesForResource(resource string) []string {
	var out []string
	for _, permission := range Registry {
		if permission.Resource == resource && permission.UATScope != "" && !permission.ExcludeFromManageAlias && !permission.IsReserved() {
			out = append(out, permission.UATScope)
		}
	}
	return out
}

// BoundaryKind identifies the credential-side boundary a UAT is issued
// under: confined to one project, or spanning the hub (including
// cross-project use, subject to the holder's live authority on each
// resolved target — see pkg/hub/authz_boundary.go). The dependency-neutral
// credentialmeta package owns the canonical enum so permissions and audit
// metadata cannot drift. pkg/hub aliases this type through permissions.
type BoundaryKind = credentialmeta.BoundaryKind

const (
	BoundaryKindProject = credentialmeta.BoundaryProject
	BoundaryKindHub     = credentialmeta.BoundaryHub
)

// ValidBoundary is defined in project_applicability.go (shared with
// pkg/store, which cannot import pkg/hub).

// SelectorMapping is the resolved, explicit mapping from one published
// token selector (an ordinary UAT scope or a manage alias such as
// "agent:manage") to the canonical permission ID(s) it carries and the
// boundary kinds it may be issued under. PermissionIDs has exactly one
// entry for an ordinary selector and one entry per expanded scope for a
// manage alias. AllowedBoundaries is the intersection of
// SelectorAllowedBoundaries (project_applicability.go) across every ID in
// PermissionIDs — a separate, independently hand-reviewed table, not
// derived from Permission.Resource/Action.
//
// This table is derived from the existing Permission.UATScope field and
// UATManageAliases/UATManageScopesFor, not a second hand-maintained
// selector vocabulary: a resource:action reconstruction would silently
// collapse two permissions sharing a resource/action pair (e.g.
// hub.settings.read and hub.config.read, both {hub, read}) into one
// selector once either becomes UAT-selectable. Mint resolves selectors
// through this table, and runtime authorization and delegation enforce the
// ceiling persisted from that resolution.
type SelectorMapping struct {
	Selector          string
	PermissionIDs     []string
	AllowedBoundaries []BoundaryKind
}

var (
	selectorRegistry     map[string]SelectorMapping
	selectorRegistryOnce sync.Once
)

// buildSelectorRegistry constructs the selector table from Registry and
// UATManageAliases. A selector is only added to the table when every
// expanded permission ID has a reviewed SelectorAllowedBoundaries entry and
// the intersection of those boundary sets is non-empty; a selector missing
// that review, or whose reviewed boundaries never agree, is simply absent
// from the map (ResolveSelector then reports ok=false) rather than silently
// getting an empty or partially-reviewed AllowedBoundaries. It is
// deterministic and side-effect free; callers must not mutate the returned
// map (ResolveSelector caches it).
func buildSelectorRegistry() map[string]SelectorMapping {
	type pending struct {
		selector string
		ids      []string
	}
	var candidates []pending

	for _, p := range Registry {
		if p.UATScope == "" {
			continue
		}
		candidates = append(candidates, pending{selector: p.UATScope, ids: []string{p.ID}})
	}

	// Manage aliases expand to their concrete scopes via the existing
	// UATManageScopesFor, which already excludes ExcludeFromManageAlias
	// scopes (e.g. agent:attach, agent:port_access stay outside
	// agent:manage).
	byScope := make(map[string][]string, len(candidates))
	for _, c := range candidates {
		byScope[c.selector] = c.ids
	}
	aliases := make([]string, 0, len(UATManageAliases))
	for alias := range UATManageAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		resource := UATManageAliases[alias]
		var ids []string
		for _, scope := range UATManageScopesFor(resource) {
			ids = append(ids, byScope[scope]...)
		}
		if len(ids) == 0 {
			continue
		}
		candidates = append(candidates, pending{selector: alias, ids: ids})
	}

	out := make(map[string]SelectorMapping, len(candidates))
	for _, c := range candidates {
		boundaries, ok := intersectAllowedBoundaries(c.ids)
		if !ok || len(boundaries) == 0 {
			// Unreviewed permission ID, or the reviewed boundary sets for
			// this alias's members never agree: fail closed by omitting
			// the selector entirely rather than guessing.
			continue
		}
		out[c.selector] = SelectorMapping{
			Selector:          c.selector,
			PermissionIDs:     c.ids,
			AllowedBoundaries: boundaries,
		}
	}
	return out
}

// intersectAllowedBoundaries returns the intersection of
// SelectorAllowedBoundaries across every ID in ids. ok is false if any ID
// lacks a reviewed entry. An empty ids yields no boundaries and ok=false:
// there is nothing to intersect, so the function has no basis for allowing
// any boundary.
func intersectAllowedBoundaries(ids []string) (boundaries []BoundaryKind, ok bool) {
	if len(ids) == 0 {
		return nil, false
	}
	counts := make(map[BoundaryKind]int)
	for _, id := range ids {
		kinds, reviewed := SelectorAllowedBoundaries(id)
		if !reviewed {
			return nil, false
		}
		for _, k := range kinds {
			counts[k]++
		}
	}
	for _, k := range []BoundaryKind{BoundaryKindProject, BoundaryKindHub} {
		if counts[k] == len(ids) {
			boundaries = append(boundaries, k)
		}
	}
	return boundaries, true
}

// ResolveSelector is the single lookup point from a published token selector
// to its canonical permission ID(s) and allowed boundaries. Unknown,
// unmapped, unreviewed, or (defensively) empty-after-expansion selectors
// return ok=false — callers must fail closed rather than reconstruct a
// selector from resource/action.
//
// ResolveSelector returns a COPY of the derived mapping: PermissionIDs and
// AllowedBoundaries are cloned so a caller mutating the returned slices
// cannot corrupt the process-wide cached selectorRegistry.
func ResolveSelector(selector string) (SelectorMapping, bool) {
	selectorRegistryOnce.Do(func() {
		selectorRegistry = buildSelectorRegistry()
	})
	m, ok := selectorRegistry[selector]
	if !ok || len(m.PermissionIDs) == 0 {
		return SelectorMapping{}, false
	}
	m.PermissionIDs = slices.Clone(m.PermissionIDs)
	m.AllowedBoundaries = slices.Clone(m.AllowedBoundaries)
	return m, true
}

// ValidateSelectorRegistry compares the live, derived selector table against
// a caller-supplied pinned expected snapshot (selector -> sorted permission
// IDs). This is the actual "every selector maps explicitly" enforcement:
// pure derivation from Permission.UATScope is safe only because UATScope
// itself is a hand-authored literal per Registry entry (never derived from
// Resource/Action), and this pin forces a human to update the test's
// expected table — an explicit review act — whenever a Registry change
// adds, removes, or retargets a UATScope or alias member. It also re-checks
// the no-duplicate-UATScope invariant directly against Registry, independent
// of the pinned snapshot.
func ValidateSelectorRegistry(expected map[string][]string) error {
	seenScopes := make(map[string]string) // UATScope -> Permission.ID
	for _, p := range Registry {
		if p.UATScope == "" {
			continue
		}
		if owner, dup := seenScopes[p.UATScope]; dup {
			return fmt.Errorf("duplicate UATScope %q claimed by both %q and %q", p.UATScope, owner, p.ID)
		}
		seenScopes[p.UATScope] = p.ID
	}

	selectorRegistryOnce.Do(func() {
		selectorRegistry = buildSelectorRegistry()
	})

	if len(selectorRegistry) != len(expected) {
		return fmt.Errorf("selector registry has %d entries, expected snapshot has %d", len(selectorRegistry), len(expected))
	}
	for selector, wantIDs := range expected {
		m, ok := selectorRegistry[selector]
		if !ok {
			return fmt.Errorf("expected selector %q not present in derived registry", selector)
		}
		gotIDs := append([]string(nil), m.PermissionIDs...)
		sort.Strings(gotIDs)
		wantSorted := append([]string(nil), wantIDs...)
		sort.Strings(wantSorted)
		if len(gotIDs) != len(wantSorted) {
			return fmt.Errorf("selector %q resolved to %v, want %v", selector, gotIDs, wantSorted)
		}
		for i := range gotIDs {
			if gotIDs[i] != wantSorted[i] {
				return fmt.Errorf("selector %q resolved to %v, want %v", selector, gotIDs, wantSorted)
			}
		}
	}
	for selector := range selectorRegistry {
		if _, ok := expected[selector]; !ok {
			return fmt.Errorf("derived registry has unexpected selector %q not present in pinned snapshot", selector)
		}
	}
	return nil
}

// MintEligibilityKind names one way a permission can become eligible for
// selection when minting a UAT restriction.
type MintEligibilityKind string

const (
	// MintEligibilityFlatRole is the existing rule: the principal's current
	// role grant includes this permission as a flat subset. Unchanged by
	// A.1.
	MintEligibilityFlatRole MintEligibilityKind = "flat_role"
	// MintEligibilityRelationship means a relationship rule of a declared
	// type (see MintEligibilitySource.RelationshipTypes) could justify this
	// permission for this principal kind — not that a specific target
	// already exists or has been checked.
	MintEligibilityRelationship MintEligibilityKind = "relationship"
)

// MintEligibilitySource is one way a selector can become mintable. A
// permission may declare more than one source; Sources are OR'd — any one
// satisfied source makes the selector eligible for selection.
type MintEligibilitySource struct {
	Kind MintEligibilityKind
	// RelationshipTypes names candidate relationship rule types (e.g.
	// "owner", "ancestor"), matching the RelationshipType values B.1's
	// resolver evaluates. Set only when Kind == MintEligibilityRelationship.
	RelationshipTypes []string
}

// MintEligibilityDescriptor is what a UAT mint path and CLI/UI eligibility
// display consume for one permission. It answers "may this authenticated
// user select this restriction for this boundary," never "does a target
// already exist" and never "is this a grant" — every later request against
// a specific target still goes through full request-time authorization.
//
// It does NOT carry its own AllowedBoundaries or ActionAllowlist: those
// would duplicate PermissionAllowedBoundaries/RelationshipPolicy — callers
// derive boundaries via SelectorAllowedBoundaries(PermissionID) and derive
// the action limit for a
// MintEligibilityRelationship source via RelationshipPolicyAllows against
// RelationshipPolicies (relationship_policy.go), the ONE shared authoring
// surface B.1's runtime relationship-grant evaluator also reads — so there
// is never a second, drifting allowlist.
type MintEligibilityDescriptor struct {
	PermissionID string
	Sources      []MintEligibilitySource
	// RequiresExistingTarget is false for resource-relative permissions
	// such as agent.attach/agent.port_access: a member may mint the
	// restriction before creating their first agent. The token gains no
	// grant either way — every later request is independently authorized.
	RequiresExistingTarget bool
}

// MintEligibilityRegistry declares mint eligibility for resource-relative
// permissions reviewed for #2092 (creator/ancestor attach and port access).
// Scope-wide/durable-authority permissions are not listed here; they keep
// the existing flat role-permission-subset mint rule by default (callers
// treat a PermissionID absent from this map as MintEligibilityFlatRole
// only). Every MintEligibilityRelationship source's RelationshipTypes must
// resolve to at least one MintEligible==true RelationshipPolicies row with a
// matching ResourceType/PermissionID (consistency test in
// relationship_policy_test.go).
var MintEligibilityRegistry = map[string]MintEligibilityDescriptor{
	"agent.attach": {
		PermissionID: "agent.attach",
		Sources: []MintEligibilitySource{
			{Kind: MintEligibilityRelationship, RelationshipTypes: []string{"owner", "ancestor"}},
		},
		RequiresExistingTarget: false,
	},
	"agent.port_access": {
		PermissionID: "agent.port_access",
		Sources: []MintEligibilitySource{
			{Kind: MintEligibilityRelationship, RelationshipTypes: []string{"owner", "ancestor"}},
		},
		RequiresExistingTarget: false,
	},
}
