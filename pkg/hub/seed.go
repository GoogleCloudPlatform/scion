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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// =============================================================================
// Built-in Role Definitions — Curated, Versioned Permission Lists (PG1)
// =============================================================================
//
// Each built-in role declares an explicit set of canonical permission IDs and a
// code-declared revision number. A new registry permission does NOT
// automatically enter any built-in role — the permission must be added to the
// list here and the revision bumped.
//
// Reconciliation at startup compares the code revision with the last-applied
// revision stored as a hub setting. If the code revision is higher, the role
// definition's permissions are updated to match the code-declared set.

// BuiltInRole declares the code-authoritative definition of a system role.
type BuiltInRole struct {
	Name        string
	Description string
	ScopeType   string
	Revision    int
	Permissions []string
	// NoMembership marks a role whose bindings do not make the principal
	// a project member (RoleDefinition.ConfersMembership false). It is
	// set only on project-visitor.
	NoMembership bool
	// SystemRowOnly marks a built-in role added after operators could
	// create custom roles: an existing row of its name that is not a
	// system role is a custom role an operator created first. At startup
	// renameCustomRolesHoldingBuiltInNames renames that row
	// (customRoleRenameFor), with an audit record, before the built-in role
	// is seeded; it keeps its permissions and bindings and stays a custom
	// role. It is set on project-viewer (ptone/scion#5519).
	SystemRowOnly bool
}

// builtInRoleRevisionKey returns the hub-setting key used to track the last
// reconciled revision for a built-in role.
func builtInRoleRevisionKey(roleName string) string {
	return "builtin_role.revision." + roleName
}

// builtInRoleMarker stores both the code-declared revision and a hash of
// the resolved permission list. This ensures reconciliation fires when
// either the revision is bumped OR the dynamic permission list changes
// (e.g., a new permission is added to the registry, expanding the
// super-admin set).
type builtInRoleMarker struct {
	Revision int    `json:"revision"`
	PermHash string `json:"permHash"`
}

// permListHash returns a truncated SHA-256 hex digest of the sorted
// permission list. The sort ensures determinism regardless of input order.
func permListHash(perms []string) string {
	sorted := make([]string, len(perms))
	copy(sorted, perms)
	sort.Strings(sorted)
	h := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(h[:8]) // 16 hex chars — enough for change detection
}

// BuiltInRoles returns the authoritative list of built-in role definitions.
// Every permission ID must exist in the canonical permissions registry.
//
// Ordering: permissions are listed alphabetically within each role for
// readability and deterministic comparison.
func BuiltInRoles() []BuiltInRole {
	return []BuiltInRole{
		// ── System-scoped roles ──────────────────────────────────────────

		{
			Name:        store.SystemRoleSuperAdmin,
			Description: "Full platform administrator with all permissions",
			ScopeType:   store.RoleScopeSystem,
			Revision:    31, // R31: project.test_message_policies (ptone/scion#12076); R30: trigger.chat_manage (ptone/scion#12066 Rev 4); R29: trigger.react_as_agent (ptone/scion#12066); R28: system_one_instance.update (ptone/scion#12048); R27: hub.scim.read, hub.scim.update (GoogleCloudPlatform/scion#6159); R26: project.trajectory.force_delete (ptone/scion#9254); R25: rule.author_direct (ptone/scion#10464); R24: project.export, project.import (ptone/scion#10269); R23: system_one.evaluate (ptone/scion#10138); R22: project.trajectory.read (ptone/scion#9250); R21: project.manage_pre_start_hooks (ptone/scion#9355); R20: project.manage_system_one_instances (ptone/scion#8045); R19: webhook_endpoint.send (ptone/scion#8061); R18: webhook_endpoint.update (ptone/scion#8060); R17: broker.manage (ptone/scion#7829); R16: project.manage_message_policies, project.read_message_policies (ptone/scion#8047); R15: trigger.*, webhook_endpoint.* (ptone/scion#8028); R14: github_trigger.{comment,configure} (ptone/scion#8090); R13: system_one_instance.{read,create,delete,execute} (ptone/scion#8044); R12: template.create_global, template.update_global, template.delete_global (ptone/scion#1713); R11: skill.update_global, skill.delete_global (ptone/scion#1713); R10: agent.delegation.revoke_all (ptone/scion#2132); R9: project.chat_post (ptone/scion#5518); R8: drop Reserved project.register (ptone/scion#2124); R7: add user.list, which the user list checks (ptone/scion#2124); R6: artifact.steward (ptone/scion#5144); R5: drop Reserved agent.log_append (ptone/scion#4230); R4: drop Reserved hub.federation.read, hub.federation.update, hub.teams_manifest.update, user.list (ptone/scion#4229); R3: drop Reserved permissions (ptone/scion#3652); R2: add broker.auto_provide (ptone/scion#2104)
			Permissions: allPermissionIDs(),
		},
		{
			Name:        store.SystemRoleHubAdmin,
			Description: "Hub administrator with scopeable admin permissions",
			ScopeType:   store.RoleScopeSystem,
			Revision:    27, // R27: project.test_message_policies (ptone/scion#12076); R26: trigger.chat_manage (ptone/scion#12066 Rev 4); R25: trigger.react_as_agent (ptone/scion#12066); R24: system_one_instance.update (ptone/scion#12048); R23: project.trajectory.force_delete (ptone/scion#9254); R22: system_one.evaluate (ptone/scion#10138); R21: project.trajectory.read (ptone/scion#9250); R20: project.manage_pre_start_hooks (ptone/scion#9355); R19: project.manage_system_one_instances (ptone/scion#8045); R18: webhook_endpoint.send (ptone/scion#8061); R17: webhook_endpoint.update (ptone/scion#8060); R16: broker.manage (ptone/scion#7829); R15: project.manage_message_policies, project.read_message_policies (ptone/scion#8047); R14: trigger.*, webhook_endpoint.* (ptone/scion#8028); R13: system_one_instance.{read,create,delete,execute} (ptone/scion#8044); R12: template.create_global, template.update_global, template.delete_global (ptone/scion#1713); R11: skill.update_global, skill.delete_global (ptone/scion#1713); R10: agent.delegation.revoke_all (ptone/scion#2132); R9: project.chat_post (ptone/scion#5518); R8: project.manage_visitors (ptone/scion#4603); R7: agent delegation grant management (agent.delegation.revoke, .credential.revoke, .list, .read); R6: drop Reserved hub.federation.read, hub.federation.update, hub.teams_manifest.update, user.list (ptone/scion#4229); R5: hub.env_vars.read
			Permissions: hubAdminPermissionIDs(),
		},
		{
			// global-catalog-author: grants global-catalog skill and template CRUD
			// twins (skill.create_global, skill.update_global, skill.delete_global,
			// template.create_global, template.update_global, template.delete_global;
			// ptone/scion#1713). Seeded as a role *definition only* — no binding is
			// created. An operator grants it deliberately.
			Name:        store.SystemRoleGlobalCatalogAuthor,
			Description: "Creates and maintains global catalog skills and templates",
			ScopeType:   store.RoleScopeSystem,
			Revision:    3, // R3: template.create_global, template.update_global, template.delete_global (ptone/scion#1713); R2: skill.update_global, skill.delete_global (ptone/scion#1713); R1: skill.create_global
			Permissions: globalCatalogAuthorPermissionIDs(),
		},
		{
			// hub-member: curated read permissions for directory/catalog resources.
			// CRITICAL: Does NOT include project.list, project.read, agent.list,
			// agent.read at system scope. Those are handled by project-scoped
			// role bindings to prevent cross-project visibility.
			// See: TestGolden_CrossProjectVisibilityRegression
			Name:        store.SystemRoleHubMember,
			Description: "Hub member with read access to directory resources and project creation",
			ScopeType:   store.RoleScopeSystem,
			Revision:    5, // R5: drop Reserved user.list (ptone/scion#4229); R4: self-scoped inbox.read, inbox.write, user_skill_injection.update; R3: add broker.create (ptone/scion#2138)
			Permissions: hubMemberPermissionIDs(),
		},
		{
			// hub-viewer: read-only permissions at system scope, carefully curated.
			// Same exclusions as hub-member (no cross-project visibility).
			Name:        store.SystemRoleHubViewer,
			Description: "Hub viewer with read-only access to directory resources",
			ScopeType:   store.RoleScopeSystem,
			Revision:    3, // R3: drop Reserved user.list (ptone/scion#4229)
			Permissions: hubViewerPermissionIDs(),
		},

		// ── Project-scoped roles ─────────────────────────────────────────

		{
			Name:        store.ProjectRoleOwner,
			Description: "Project owner with full project permissions",
			ScopeType:   store.RoleScopeProject,
			Revision:    24, // R24: project.test_message_policies (ptone/scion#12076); R23: trigger.chat_manage (ptone/scion#12066 Rev 4); R22: trigger.react_as_agent (ptone/scion#12066); R21: project.trajectory.force_delete (ptone/scion#9254); R20: system_one.evaluate (ptone/scion#10138); R19: project.trajectory.read (ptone/scion#9250); R18: artifact.request_review (ptone/scion#9296); R17: project.manage_system_one_instances (ptone/scion#8045); R16: webhook_endpoint.send (ptone/scion#8061); R15: webhook_endpoint.update (ptone/scion#8060); R14: project.manage_message_policies, project.read_message_policies (ptone/scion#8047); R13: trigger.*, webhook_endpoint.* (ptone/scion#8028); R12: github_trigger.{comment,configure} (ptone/scion#8090); R11: project.chat_post (ptone/scion#5518); R10: artifact.steward (ptone/scion#5144); R9: project.manage_visitors; R8: agent delegation grant management for project-bounded grants; R7: project.set_messaging_policy; R6: artifact.read, artifact.create; R5: agent.port_access for owners and admins; R4: add gcp_service_account.assign (ptone/scion#2147)
			Permissions: projectOwnerPermissionIDs(),
		},
		{
			Name:        store.ProjectRoleAdmin,
			Description: "Project admin with most project permissions (no delete, no set_message_mode)",
			ScopeType:   store.RoleScopeProject,
			Revision:    22, // R22: project.test_message_policies (ptone/scion#12076); R21: trigger.chat_manage (ptone/scion#12066 Rev 4); R20: trigger.react_as_agent (ptone/scion#12066); R19: project.trajectory.force_delete (ptone/scion#9254); R18: system_one.evaluate (ptone/scion#10138); R17: project.trajectory.read (ptone/scion#9250); R16: artifact.request_review (ptone/scion#9296); R15: project.manage_system_one_instances (ptone/scion#8045); R14: webhook_endpoint.send (ptone/scion#8061); R13: webhook_endpoint.update (ptone/scion#8060); R12: project.manage_message_policies, project.read_message_policies (ptone/scion#8047); R11: trigger.{create,list,read,update}, webhook_endpoint.{create,list,read} (ptone/scion#8028); R10: github_trigger.{comment,configure} (ptone/scion#8090); R9: project.chat_post (ptone/scion#5518); R8: project.manage_visitors; R7: agent delegation grant management for project-bounded grants; R6: artifact.read, artifact.create; R5: agent.port_access for owners and admins; R4: add gcp_service_account.assign (ptone/scion#2147)
			Permissions: projectAdminPermissionIDs(),
		},
		{
			Name:        store.ProjectRoleMember,
			Description: "Project member with basic project permissions",
			ScopeType:   store.RoleScopeProject,
			Revision:    13, // R13: project.test_message_policies (ptone/scion#12076); R12: system_one.evaluate (ptone/scion#10138); R11: artifact.request_review (ptone/scion#9296); R10: webhook_endpoint.send (ptone/scion#8061); R9: project.read_message_policies (ptone/scion#8047); R8: trigger.{create,list,read}, webhook_endpoint.{create,list,read} (ptone/scion#8028); R7: github_trigger.comment (ptone/scion#8090); R6: project.chat_post (ptone/scion#5518); R5: artifact.read, artifact.create; R4: add gcp_service_account.assign (ptone/scion#2147)
			Permissions: projectMemberCuratedPermissionIDs(),
		},
		{
			// project-viewer: a membership role that reads the project and its
			// chat and cannot post messages
			// (ptone/scion#5519). It confers membership, so the
			// one-membership-role-per-principal rule applies, and it is
			// assignable wherever project-member is. Nobody is moved into
			// it automatically.
			Name:          store.ProjectRoleViewer,
			Description:   "Can read the project and its chat; cannot post messages or create agents",
			ScopeType:     store.RoleScopeProject,
			Revision:      2, // R2: project.read_message_policies (ptone/scion#8047)
			Permissions:   projectViewerPermissionIDs(),
			SystemRowOnly: true,
		},
		{
			// project-visitor: the grant given to a federated account
			// (ptone/scion#4603). It is not membership (NoMembership), it
			// is bound only by the store's CreateVisitorRoleBinding, and
			// it carries no project.read.
			Name:         store.ProjectRoleVisitor,
			Description:  "Federated visitor who may message and list the project's agents; not a project member",
			ScopeType:    store.RoleScopeProject,
			Revision:     1,
			Permissions:  projectVisitorPermissionIDs(),
			NoMembership: true,
		},

		// ── Agent roles (system-scoped, used for agent JWT scope mapping) ─

		{
			Name:        store.AgentRoleDefNone,
			Description: "No agent permissions",
			ScopeType:   store.RoleScopeSystem,
			Revision:    1,
			Permissions: nil,
		},
		{
			Name:        store.AgentRoleDefReadonly,
			Description: "Read-only agent permissions",
			ScopeType:   store.RoleScopeSystem,
			Revision:    2, // R2: agent.status_update, self-only (ptone/scion#7926)
			Permissions: agentRolePermissionIDs(AgentRoleReadOnly),
		},
		{
			Name:        store.AgentRoleDefBaseline,
			Description: "Baseline agent permissions",
			ScopeType:   store.RoleScopeSystem,
			Revision:    3, // R3: drop artifact.update (Reserved, ptone/scion#3652); R2: artifact.create, artifact.update via project:artifact:write
			Permissions: agentRolePermissionIDs(AgentRoleBaseline),
		},
		{
			Name:        store.AgentRoleDefFull,
			Description: "Full agent permissions",
			ScopeType:   store.RoleScopeSystem,
			Revision:    4, // R4: skill.create, skill.update via project:skill:write (ptone/scion#8734); R3: drop artifact.update (Reserved, ptone/scion#3652); R2: artifact.create, artifact.update via project:artifact:write
			Permissions: agentRolePermissionIDs(AgentRoleFull),
		},
	}
}

// hubMemberPermissionIDs returns the curated permission set for the hub-member
// role. This is an explicit list — NOT derived from registry action classes.
//
// SECURITY: project.list, project.read, agent.list, agent.read are intentionally
// EXCLUDED. Including them would grant cross-project admin-view visibility to
// every hub member via the hasAdminView handler pattern.
func hubMemberPermissionIDs() []string {
	return []string{
		// User directory (read-only). user.list is not granted: a token
		// lists users only with user:list, which only super-admin holds.
		"user.read",
		// Group directory (read-only)
		"group.read",
		"group.list",
		// Template catalog (read-only)
		"template.read",
		"template.list",
		// Harness config catalog (read-only)
		"harness_config.read",
		"harness_config.list",
		// Broker catalog (read-only), plus registration (ptone/scion#2138):
		// merely being an authenticated user is not enough to register a
		// broker — it requires this explicit hub-member grant.
		"broker.read",
		"broker.list",
		"broker.create",
		// GCP service account catalog (read-only)
		"gcp_service_account.read",
		"gcp_service_account.list",
		// OBS-5: policy.read and policy.list removed — Policy API returns 410 Gone.
		// Skill catalog (read-only)
		"skill.read",
		"skill.list",
		// Quota definitions (read-only)
		"quota.read",
		// Role definitions (read-only)
		"role.read",
		// S1 fix: role_binding.read REMOVED. Hub members no longer need
		// system-scoped role_binding.read because the project members UI
		// uses the project-scoped /api/v1/projects/{id}/members endpoint,
		// which authorizes via project.read instead. Leaving role_binding.read
		// here let any hub member enumerate all role bindings hub-wide.
		// Hub metadata (read-only)
		"hub.settings.read",
		// Project creation — hub members may create projects
		"project.create",
		// Self-scoped permissions: each acts only on the holder's own
		// records (permissions.IsSelfPermission), so a system-scope grant
		// reaches no other user's or project's records.
		"inbox.read",
		"inbox.write",
		"user_skill_injection.update",
	}
}

// hubViewerPermissionIDs returns the curated permission set for the hub-viewer
// role. Read-only access to directory/catalog resources at system scope.
//
// Same cross-project exclusions as hub-member: no project.read/list or
// agent.read/list at system scope.
func hubViewerPermissionIDs() []string {
	return []string{
		"user.read",
		"group.read",
		"group.list",
		"template.read",
		"template.list",
		"harness_config.read",
		"harness_config.list",
		"broker.read",
		"broker.list",
		"gcp_service_account.read",
		"gcp_service_account.list",
		// OBS-5: policy.read and policy.list removed — Policy API returns 410 Gone.
		"skill.read",
		"skill.list",
		"quota.read",
		"role.read",
		// S1 fix: role_binding.read REMOVED — same rationale as hub-member.
		"hub.settings.read",
	}
}

// projectOwnerPermissionIDs returns the curated permission set for the
// project-owner role: all project-scoped permissions. This is an explicit list
// — NOT derived from registry iteration. A new registry permission does NOT
// automatically enter this role; it must be added here and the role revision
// bumped.
func projectOwnerPermissionIDs() []string {
	return []string{
		// Artifacts (pkg/artifacts): read the project's artifacts and
		// publish new ones homed in the project. Writing to, deleting or
		// managing grants on an existing artifact belongs to its owner or
		// an explicit grant, not to project roles (design D7), with one
		// bounded exception for owners only (R10, design D25):
		// artifact.steward makes them stewards of the artifacts agents own
		// in the project (share up to edit, links, expiry, delete; never an
		// admin grant or a move, and never a user-owned artifact).
		"artifact.create",
		"artifact.read",
		"artifact.request_review",
		"artifact.steward",
		// Agent lifecycle and operations — human control-plane permissions.
		// Agent-self credential permissions (status_update, log_append,
		// token_refresh, identity_token, port_forward, notify) are excluded:
		// those are intended for agent identities, not human project admins.
		//
		// agent.attach is excluded (R3): agents run with
		// their creator's user-scoped secrets, so a terminal on another
		// member's agent would expose that member's credentials. Owners reach
		// their own agents and progeny via the resource-owner and ancestor
		// relationship grants. agent.lifecycle (start/stop/suspend/restart/
		// restore) is retained so owners keep management oversight of
		// members' agents.
		//
		// agent.port_access is included (R5) so owners and admins can open
		// members' already-exposed ports for oversight. It does not grant
		// terminal, exec or env access (agent.attach), or port registration
		// (hub-level). project-member still does not carry it; grant it to
		// members through a custom role.
		"agent.create",
		"agent.delete",
		"agent.lifecycle",
		"agent.list",
		"agent.message",
		"agent.port_access",
		"agent.read",
		"agent.set_message_mode",
		"agent.stop_all",
		"agent.update",
		// Agent delegation grant management (.design/agent-delegation.md
		// §7, §18.5). Held on the project, it covers only grants bounded to
		// this project; a hub-bounded grant on an agent in the project is
		// out of reach.
		"agent.delegation.credential.revoke",
		"agent.delegation.list",
		"agent.delegation.read",
		"agent.delegation.revoke",
		// GCP service account management (project-scoped). Lets a project
		// owner assign project-scoped service accounts in the project
		// (ptone/scion#2147). When gcpIamCheckMode is enforce, the immediate
		// creator's IAM actAs grant (iam.serviceAccounts.actAs) is also
		// checked; in the default off mode this permission alone authorizes
		// assignment of project-scoped service accounts.
		"gcp_service_account.assign",
		// GitHub App triggers (comment action and project source settings; ptone/scion#8090)
		"github_trigger.comment",
		"github_trigger.configure",
		// Chat trigger react-as-agent action & project chat source management (ptone/scion#12066)
		"trigger.react_as_agent",
		"trigger.chat_manage",
		// Harness config management
		"harness_config.create",
		"harness_config.delete",
		"harness_config.list",
		"harness_config.read",
		"harness_config.update",
		// Project management — project.create, project.clone, and
		// project.register are hub-level operations (enforced against hub
		// scope, not the bound project) and are excluded from project-scoped
		// roles.
		// project.chat_post: post into the project's chat threads.
		"project.chat_post",
		"project.delete",
		"project.list",
		"project.manage",
		"project.manage_message_policies",
		"project.manage_system_one_instances",
		"system_one.evaluate",
		// project.manage_visitors: grant and revoke visitor access for
		// federated accounts (owners and admins, not members).
		"project.manage_visitors",
		"project.read",
		"project.read_message_policies",
		"project.secret_read",
		// Project owners hold project.set_messaging_policy; the messaging
		// policy handler also applies the direct-owner rule.
		"project.set_messaging_policy",
		"project.test_message_policies",
		"project.trajectory.force_delete",
		"project.trajectory.read",
		"project.update",
		// Scheduled event management
		"scheduled_event.create",
		"scheduled_event.delete",
		"scheduled_event.list",
		"scheduled_event.read",
		"scheduled_event.update",
		// Skill management
		"skill.create",
		"skill.delete",
		"skill.list",
		"skill.read",
		"skill.register",
		"skill.update",
		// Template management
		"template.create",
		"template.delete",
		"template.list",
		"template.read",
		"template.update",
		// Trigger and webhook endpoint management
		"trigger.create",
		"trigger.delete",
		"trigger.list",
		"trigger.read",
		"trigger.update",
		"webhook_endpoint.create",
		"webhook_endpoint.delete",
		"webhook_endpoint.list",
		"webhook_endpoint.read",
		"webhook_endpoint.send",
		"webhook_endpoint.update",
	}
}

// projectAdminPermissionIDs returns the curated permission set for the
// project-admin role. This is an explicit list — NOT derived from registry
// iteration. Compared to project-owner, this excludes:
//   - All *.delete permissions (admins cannot delete resources)
//   - agent.set_message_mode (D7: only project owners may unseal none-mode agents)
//   - artifact.steward (design D25: only owners steward agents' artifacts;
//     admins keep custodian delete)
//
// Agent-self credential permissions (status_update, log_append, token_refresh,
// identity_token, port_forward, notify) and hub-level operations (project.create,
// project.clone, project.register) are also excluded — see projectOwnerPermissionIDs
// comments for rationale.
//
// A new registry permission does NOT automatically enter this role; it must be
// added here and the role revision bumped.
func projectAdminPermissionIDs() []string {
	return []string{
		// Artifacts (pkg/artifacts): read the project's artifacts and
		// publish new ones homed in the project. Writing to, deleting or
		// managing grants on an existing artifact belongs to its owner or
		// an explicit grant, not to project roles (design D7).
		"artifact.create",
		"artifact.read",
		"artifact.request_review",
		// Agent lifecycle and operations (no delete, no set_message_mode,
		// no agent-self credential permissions, no attach — see
		// projectOwnerPermissionIDs for the rationale)
		"agent.create",
		"agent.lifecycle",
		"agent.list",
		"agent.message",
		"agent.port_access",
		"agent.read",
		"agent.stop_all",
		"agent.update",
		// Agent delegation grant management (.design/agent-delegation.md
		// §7, §18.5). Held on the project, it covers only grants bounded to
		// this project; a hub-bounded grant on an agent in the project is
		// out of reach.
		"agent.delegation.credential.revoke",
		"agent.delegation.list",
		"agent.delegation.read",
		"agent.delegation.revoke",
		// GCP service account management (project-scoped). Lets a project
		// admin assign project-scoped service accounts in the project
		// (ptone/scion#2147). When gcpIamCheckMode is enforce, the immediate
		// creator's IAM actAs grant (iam.serviceAccounts.actAs) is also
		// checked; in the default off mode this permission alone authorizes
		// assignment of project-scoped service accounts.
		"gcp_service_account.assign",
		// GitHub App triggers (comment action and project source settings; ptone/scion#8090)
		"github_trigger.comment",
		"github_trigger.configure",
		// Chat trigger react-as-agent action & project chat source management (ptone/scion#12066)
		"trigger.react_as_agent",
		"trigger.chat_manage",
		// Harness config management (no delete)
		"harness_config.create",
		"harness_config.list",
		"harness_config.read",
		"harness_config.update",
		// Project management (no delete, no hub-level create/clone/register)
		"project.chat_post",
		"project.list",
		"project.manage",
		"project.manage_message_policies",
		"project.manage_system_one_instances",
		"system_one.evaluate",
		"project.manage_visitors",
		"project.read",
		"project.read_message_policies",
		"project.secret_read",
		"project.test_message_policies",
		"project.trajectory.force_delete",
		"project.trajectory.read",
		"project.update",
		// Scheduled event management (no delete)
		"scheduled_event.create",
		"scheduled_event.list",
		"scheduled_event.read",
		"scheduled_event.update",
		// Skill management (no delete)
		"skill.create",
		"skill.list",
		"skill.read",
		"skill.register",
		"skill.update",
		// Template management (no delete)
		"template.create",
		"template.list",
		"template.read",
		"template.update",
		// Trigger and webhook endpoint management (no delete)
		"trigger.create",
		"trigger.list",
		"trigger.read",
		"trigger.update",
		"webhook_endpoint.create",
		"webhook_endpoint.list",
		"webhook_endpoint.read",
		"webhook_endpoint.send",
		"webhook_endpoint.update",
	}
}

// projectMemberCuratedPermissionIDs returns the curated permission set for the
// project-member role. This is an explicit list — NOT derived from registry
// iteration. Members get create, read, and list actions on project-
// scoped resources.
//
// Excluded from this role:
//   - agent.message: messaging requires owner/admin role or ancestry
//   - agent.stop_all: bulk stop is an administrative action, not basic membership
//   - skill.create: skill creation is an admin/owner action
//   - project.create: hub-level operation, meaningless in a project-scoped role
//
// A new registry permission does NOT automatically enter this role; it must be
// added here and the role revision bumped.
func projectMemberCuratedPermissionIDs() []string {
	return []string{
		// Artifacts (pkg/artifacts): read the project's artifacts and
		// publish new ones homed in the project. Writing to, deleting or
		// managing grants on an existing artifact belongs to its owner or
		// an explicit grant, not to project roles (design D7).
		"artifact.create",
		"artifact.read",
		"artifact.request_review",
		// Agent operations (create, read, list)
		"agent.create",
		"agent.list",
		"agent.read",
		// GCP service account management (project-scoped). Lets a project
		// member assign project-scoped service accounts in the project
		// (ptone/scion#2147). When gcpIamCheckMode is enforce, the immediate
		// creator's IAM actAs grant (iam.serviceAccounts.actAs) is also
		// checked; in the default off mode this permission alone authorizes
		// assignment of project-scoped service accounts.
		"gcp_service_account.assign",
		// GitHub App triggers (comment action only; configure is owner/admin; ptone/scion#8090)
		"github_trigger.comment",
		// Harness config (create, read, list)
		"harness_config.create",
		"harness_config.list",
		"harness_config.read",
		// Project (read, list and chat posting — no project.create, which
		// is hub-level). project.chat_post lets a member post into the
		// project's chat threads; a role with project.read alone reads them.
		"project.chat_post",
		"project.list",
		"project.read",
		"project.read_message_policies",
		"project.test_message_policies",
		// Scheduled events (create, read, list)
		"scheduled_event.create",
		"scheduled_event.list",
		"scheduled_event.read",
		// Skills (read, list — no skill.create)
		"skill.list",
		"skill.read",
		// Standalone System One evaluation (requires project opt-in)
		"system_one.evaluate",
		// Templates (create, read, list)
		"template.create",
		"template.list",
		"template.read",
		// Triggers and webhook endpoints (create, read, list, send; update is owner/admin only)
		"trigger.create",
		"trigger.list",
		"trigger.read",
		"webhook_endpoint.create",
		"webhook_endpoint.list",
		"webhook_endpoint.read",
		"webhook_endpoint.send",
	}
}

// projectViewerPermissionIDs returns the curated permission set for the
// project-viewer role: read the project (and so its chat) and its agents.
// It holds no project.chat_post, agent.create or agent.message.
func projectViewerPermissionIDs() []string {
	return []string{
		"agent.list",
		"agent.read",
		"project.list",
		"project.read",
		"project.read_message_policies",
	}
}

// projectVisitorPermissionIDs returns the permission set for the
// project-visitor role: message the project's agents, and list and read
// them. It holds no project.read and nothing that creates or changes a
// resource. Agent list and read responses for a visitor are to be limited
// to name, slug and status by a later change (ptone/scion#4603).
func projectVisitorPermissionIDs() []string {
	return []string{
		"agent.list",
		"agent.message",
		"agent.read",
	}
}

// seedDefaultGroupsAndBindings creates the default hub-members group and
// associated role binding. This is called once during Hub initialization
// and is idempotent.
//
// The hub-members group gets a single system-scoped RoleBinding of the
// hub-member role, which contains a curated permission set. All
// authorization decisions route through the AK1 kernel using role
// bindings — no legacy policy seeding is needed.
func seedDefaultGroupsAndBindings(ctx context.Context, s store.Store) {
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, s, "", false, false)
}

// seedDefaultGroupsAndBindingsWithDefaultRole creates the canonical hub-members
// group if missing, migrates any legacy per-user SystemDefaultRoleCreatedBy
// bindings back to hub-members membership, and (unless deferRoleBinding is
// true) reconciles the hub-members group's system-scope role binding to match
// defaultRole (falling back to hub-member with a warning when custom default
// role resolution fails).
func seedDefaultGroupsAndBindingsWithDefaultRole(ctx context.Context, s store.Store, defaultRole string, customEnabled, deferRoleBinding bool) {
	// 1. Create hub-members group (skip if already exists)
	group, err := s.GetGroupBySlug(ctx, "hub-members")
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("failed to check for hub-members group", "error", err)
			return
		}
		group = &store.Group{
			ID:        api.NewUUID(),
			Name:      "Hub Members",
			Slug:      "hub-members",
			GroupType: store.GroupTypeExplicit,
		}
		if err := s.CreateGroup(ctx, group); err != nil {
			slog.Warn("failed to create hub-members group", "error", err)
			return
		}
		slog.Info("seeded hub-members group", "id", group.ID)
	}

	// 2. Migrate any legacy per-user SystemDefaultRoleCreatedBy sentinel bindings
	// into hub-members group membership (idempotent).
	if err := migrateSystemDefaultRoleBindings(ctx, s); err != nil {
		slog.Warn("failed to migrate legacy system-default-role bindings", "error", err)
	}

	// 3. Ensure the hub-members group holds exactly one system-scope RoleBinding
	// matching the effective default_user_role (custom role when enabled and
	// eligible, otherwise built-in hub-member). Skipped when deferRoleBinding is
	// true so ReconcileStartupAdminBindings after ApplySnapshot is the single
	// startup writer on DB tier.
	if !deferRoleBinding {
		seedHubMemberRoleBinding(ctx, s, group.ID, defaultRole, customEnabled)
	}
}

// seedHubMemberRoleBinding reconciles the hub-members group's system-scoped
// RoleBinding to the single role resolved from defaultRole (falling back to
// hub-member with the standard fallback warning). Idempotent — never creates
// a second system binding on hub-members.
func seedHubMemberRoleBinding(ctx context.Context, s store.Store, hubMembersGroupID, defaultRole string, customEnabled bool) {
	targetRD, err := resolveHubMembersTargetRole(ctx, s, defaultRole, customEnabled, true)
	if err != nil {
		slog.Warn("failed to resolve hub-members target role; cannot reconcile binding", "error", err)
		return
	}

	var changed bool
	err = s.WithTx(ctx, func(tx store.Store) error {
		var txErr error
		changed, txErr = reconcileHubMembersGroupBindingTx(ctx, tx, nil, hubMembersGroupID, targetRD, store.SystemReconcileCreatedBy, nil)
		return txErr
	})
	if err != nil {
		slog.Warn("failed to reconcile hub-members role binding",
			"group_id", hubMembersGroupID, "role", targetRD.Name, "error", err)
		return
	}
	if changed {
		slog.Info("reconciled hub-members role binding",
			"group_id", hubMembersGroupID, "role", targetRD.Name, "role_definition_id", targetRD.ID)
	}
}

// migrateSystemDefaultRoleBindings is an idempotent startup migration for
// upgrades from the pre-U1 per-user SystemDefaultRoleCreatedBy mechanism. For
// each user holding a direct system-scope RoleBinding with
// CreatedBy == store.SystemDefaultRoleCreatedBy, it re-adds active member users
// to the canonical hub-members group and deletes the sentinel binding(s).
func migrateSystemDefaultRoleBindings(ctx context.Context, st store.Store) error {
	bindings, err := st.ListRoleBindingsForScope(ctx, store.RoleScopeSystem, "")
	if err != nil {
		return fmt.Errorf("list system role bindings: %w", err)
	}

	byUser := make(map[string][]string)
	for _, b := range bindings {
		if b == nil || b.PrincipalType != store.RoleBindingPrincipalUser || b.CreatedBy != store.SystemDefaultRoleCreatedBy {
			continue
		}
		byUser[b.PrincipalID] = append(byUser[b.PrincipalID], b.ID)
	}
	if len(byUser) == 0 {
		return nil
	}

	migratedUsers := 0
	deletedBindings := 0
	for userID, bindingIDs := range byUser {
		err := st.WithTx(ctx, func(tx store.Store) error {
			u, err := tx.GetUser(ctx, userID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("get user %s: %w", userID, err)
			}
			if err == nil && u != nil {
				if err := tx.LockUserRow(ctx, userID, true); err != nil {
					return err
				}
				if u.Role == store.UserRoleMember && u.Status != store.UserStatusInvited {
					if err := ensureHubMembershipTx(ctx, tx, userID); err != nil {
						return err
					}
				}
			}
			for _, bid := range bindingIDs {
				if err := tx.DeleteRoleBinding(ctx, bid); err != nil && !errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("delete sentinel binding %s: %w", bid, err)
				}
			}
			return nil
		})
		if err != nil {
			slog.Warn("failed to migrate legacy system-default-role bindings for user",
				"user_id", userID, "error", err)
			continue
		}
		migratedUsers++
		deletedBindings += len(bindingIDs)
	}
	if deletedBindings > 0 {
		slog.Info("migrated legacy system-default-role bindings to hub-members group",
			"users", migratedUsers, "deleted_bindings", deletedBindings)
	}
	return nil
}

// seedDevUser ensures the development pseudo-user exists in the store.
// This is needed because Ent enforces foreign key constraints on owner_id,
// and the dev user must exist as a User record for project group creation to
// succeed in workstation/dev-auth mode.
func seedDevUser(ctx context.Context, s store.Store, cfg DevUserConfig) {
	u := NewDevUser(cfg)
	_, err := s.GetUser(ctx, DevUserID)
	if err == nil {
		// User exists — ensure super-admin role binding (CO1: AK1 kernel requires
		// role bindings, not just the User.Role field).
		ensureDevUserRoleBinding(ctx, s)
		return
	}
	if !errors.Is(err, store.ErrNotFound) {
		slog.Warn("failed to check for dev user", "error", err)
		return
	}
	if err := s.CreateUser(ctx, &store.User{
		ID:          DevUserID,
		Email:       u.Email(),
		DisplayName: u.DisplayName(),
		Role:        "admin",
		Status:      "active",
	}); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		slog.Warn("failed to seed dev user", "error", err)
		return
	}
	ensureDevUserRoleBinding(ctx, s)
}

// ensureDevUserRoleBinding creates a super-admin role binding for the dev user
// if one does not already exist. CO1: The AK1 kernel requires role bindings
// for authorization — the User.Role field alone is not sufficient.
func ensureDevUserRoleBinding(ctx context.Context, s store.Store) {
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		slog.Warn("failed to find super-admin role definition for dev user", "error", err)
		return
	}
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      DevUserID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		slog.Warn("failed to create super-admin role binding for dev user", "error", err)
	}
}

// reconcileBuiltInRoles performs deterministic reconciliation of built-in role
// definitions. For each code-declared built-in role:
//
//  1. If the role does not exist in the store, create it.
//  2. If it exists and the code revision is higher than the last-applied
//     revision (tracked via hub settings), update the permissions to match
//     the code-declared set exactly.
//  3. If the code revision equals the stored revision, no update is needed.
//
// This replaces the old create-if-missing role seeding behavior.
// A new registry permission does NOT automatically enter a built-in role —
// it must be explicitly added to the role's permission list and the revision
// bumped.
//
// Reconciliation is idempotent: running twice with the same code produces the
// same result.
//
// A role whose stored revision is higher than this build's is left alone. That
// happens when a newer build has already started on this database; one
// warning names every such role (ptone/scion#4233).
func reconcileBuiltInRoles(ctx context.Context, s store.Store) {
	var newer []storedNewerRole
	for _, role := range BuiltInRoles() {
		if stored, isNewer := reconcileBuiltInRole(ctx, s, role); isNewer {
			newer = append(newer, storedNewerRole{Name: role.Name, StoredRevision: stored, BuildRevision: role.Revision})
		}
	}
	warnStoredRoleRevisionsNewer(newer)
}

// storedNewerRole is a built-in role whose stored revision is higher than
// the running build's.
type storedNewerRole struct {
	Name           string
	StoredRevision int
	BuildRevision  int
}

// storedRoleRevisionsNewerMessage is the startup warning logged when stored
// built-in role revisions are newer than the running build's.
const storedRoleRevisionsNewerMessage = "Stored built-in role revisions are newer than this Hub build's. " +
	"A newer Hub build has started on this database; this build does not lower the roles, so it runs with the newer build's permission lists. " +
	"Running an older Hub binary after a newer build has started (a binary rollback) is unsupported."

// warnStoredRoleRevisionsNewer logs one warning naming each role, its stored
// revision and this build's revision. It logs nothing for an empty list.
func warnStoredRoleRevisionsNewer(roles []storedNewerRole) {
	if len(roles) == 0 {
		return
	}
	names := make([]string, 0, len(roles))
	for _, r := range roles {
		names = append(names, fmt.Sprintf("%s (stored revision %d, this build's revision %d)", r.Name, r.StoredRevision, r.BuildRevision))
	}
	slog.Warn(storedRoleRevisionsNewerMessage, "roles", strings.Join(names, "; "), "count", len(roles))
}

// reconcileBuiltInRole creates or updates a single built-in role definition.
// R-6: The applied-revision marker now includes a hash of the resolved
// permission list. This ensures reconciliation fires when the dynamic
// permission list changes (e.g., a new permission added to the registry
// expands the super-admin set), even if the code revision is unchanged.
//
// It returns the stored revision and true when the stored revision is higher
// than role.Revision (the role is then left unchanged); otherwise 0 and false.
func reconcileBuiltInRole(ctx context.Context, s store.Store, role BuiltInRole) (storedRevision int, storedNewer bool) {
	codeMarker := builtInRoleMarker{
		Revision: role.Revision,
		PermHash: permListHash(role.Permissions),
	}

	existing, err := s.GetRoleDefinitionByName(ctx, role.Name, role.ScopeType)
	if err == nil && role.SystemRowOnly && !existing.System {
		// renameCustomRolesHoldingBuiltInNames runs first at startup and
		// fails the start if it cannot rename such a row, so this is not
		// reached there. A custom row is never taken over.
		slog.Warn("a custom role holds a built-in role's name; the built-in role is not seeded",
			"name", role.Name, "role_id", existing.ID)
		return 0, false
	}
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("failed to check for existing role definition",
				"name", role.Name, "error", err)
			return 0, false
		}
		// Role does not exist — create it.
		confers := !role.NoMembership
		rd := &store.RoleDefinition{
			Name:              role.Name,
			Description:       role.Description,
			ScopeType:         role.ScopeType,
			Permissions:       role.Permissions,
			System:            true,
			ConfersMembership: &confers,
		}
		if _, err := s.CreateRoleDefinition(ctx, rd); err != nil {
			slog.Warn("failed to seed role definition",
				"name", role.Name, "error", err)
			return 0, false
		}
		// Record the applied revision marker.
		recordBuiltInRoleMarker(ctx, s, role.Name, codeMarker)
		slog.Info("seeded role definition",
			"name", role.Name, "scope_type", role.ScopeType,
			"revision", role.Revision, "perm_hash", codeMarker.PermHash)
		return 0, false
	}

	// Role exists. A role that must not confer membership is only ever
	// created by this seed, so an existing row of that name that is not a
	// system role, or that confers membership, is a custom role an
	// operator created first: leave it alone (its bindings stay
	// membership), and the store refuses visitor grants of it.
	if role.NoMembership && (!existing.System || existing.ConfersProjectMembership()) {
		slog.Warn("a role definition with a built-in role's name exists and is not the built-in role; leaving it unchanged",
			"name", role.Name, "system", existing.System)
		return 0, false
	}

	// Check if reconciliation is needed.
	applied := getAppliedBuiltInRoleMarker(ctx, s, role.Name)
	if applied.Revision > role.Revision {
		// Stored revision is higher (a newer build re-revisioned the role):
		// do not downgrade. reconcileBuiltInRoles warns.
		return applied.Revision, true
	}
	if applied.Revision == role.Revision && applied.PermHash == codeMarker.PermHash {
		return 0, false // same revision with matching permission hash — no changes needed
	}
	// Reconcile: either the code revision is higher, or the permission list
	// changed at the same revision (R-6: dynamic lists like allPermissionIDs).

	// Code revision is higher OR permission list changed — update permissions.
	if err := s.UpdateSystemRoleDefinitionPermissions(ctx, existing.ID, role.Permissions); err != nil {
		slog.Warn("failed to reconcile role definition permissions",
			"name", role.Name, "from_revision", applied.Revision,
			"to_revision", role.Revision, "error", err)
		return 0, false
	}
	recordBuiltInRoleMarker(ctx, s, role.Name, codeMarker)
	slog.Info("reconciled role definition permissions",
		"name", role.Name, "from_revision", applied.Revision,
		"to_revision", role.Revision,
		"perm_hash", codeMarker.PermHash,
		"permissions_count", len(role.Permissions))
	return 0, false
}

// customRoleRenamedOp is the mutation type of the audit record written when
// a custom role that holds a SystemRowOnly built-in role's name is renamed.
const customRoleRenamedOp = "builtin_role_name_custom_role_renamed"

// renameCustomRolesHoldingBuiltInNames renames, before the built-in roles are
// reconciled, every custom (non-system) role definition that holds the name
// of a SystemRowOnly built-in role in its scope (customRoleRenameFor). Each
// rename and its mutation audit record (before: the name; after: the new
// name and the role ID) are written in one transaction. The role keeps its
// permissions, and its bindings keep naming it by ID, so it stays a custom
// role and nothing it grants changes. Any failure is returned: the caller
// fails the start rather than seeding a built-in role beside a custom row
// of the same name. Running it again renames nothing.
func renameCustomRolesHoldingBuiltInNames(ctx context.Context, s store.Store) error {
	for _, role := range BuiltInRoles() {
		if !role.SystemRowOnly {
			continue
		}
		existing, err := s.GetRoleDefinitionByName(ctx, role.Name, role.ScopeType)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("look up role %q: %w", role.Name, err)
		}
		if existing.System {
			continue
		}
		renamed := *existing
		renamed.Name = customRoleRenameFor(existing)
		after, _ := json.Marshal(map[string]string{"name": renamed.Name, "roleId": existing.ID})
		before, _ := json.Marshal(map[string]string{"name": existing.Name})
		err = s.WithTx(ctx, func(tx store.Store) error {
			if _, err := tx.UpdateRoleDefinition(ctx, &renamed); err != nil {
				return err
			}
			return tx.CreateMutationAudit(ctx, &store.MutationAuditRecord{
				Timestamp:          time.Now().UTC(),
				MutationType:       customRoleRenamedOp,
				ActorPrincipalKind: "system",
				ActorPrincipalID:   store.SystemReconcileCreatedBy,
				TargetType:         "role_definition",
				TargetID:           existing.ID,
				BeforeSummary:      string(before),
				AfterSummary:       string(after),
			})
		})
		if err != nil {
			return fmt.Errorf("rename custom role %q (%s) that holds a built-in role's name: %w", existing.Name, existing.ID, err)
		}
		slog.Warn("renamed a custom role that held a built-in role's name",
			"name", role.Name, "role_id", existing.ID, "new_name", renamed.Name)
	}
	return nil
}

// builtInMembershipRoleRowsNotSystem returns the built-in project membership
// role names (store.BuiltInProjectMembershipRoles) whose stored row is not a
// system row, and logs an error naming each one. Every check recognises a
// built-in membership role only as a system row, so such a row is treated
// as a custom role: its bindings stop conferring the built-in tier. The seed
// has always created these rows as system rows (role_definitions has had the
// column since the table was introduced, and nothing else writes it), so
// this is expected to find nothing; it reports and never changes the rows.
func builtInMembershipRoleRowsNotSystem(ctx context.Context, s store.Store) []string {
	names := make([]string, 0, len(store.BuiltInProjectMembershipRoles))
	for name := range store.BuiltInProjectMembershipRoles {
		names = append(names, name)
	}
	sort.Strings(names)
	var bad []string
	for _, name := range names {
		rd, err := s.GetRoleDefinitionByName(ctx, name, store.RoleScopeProject)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				slog.Warn("could not check a built-in role row", "name", name, "error", err)
			}
			continue
		}
		if !rd.System {
			bad = append(bad, name)
			slog.Error("a built-in project membership role row is not a system row; it is treated as a custom role and its bindings do not confer the built-in tier",
				"name", name, "role_id", rd.ID)
		}
	}
	return bad
}

// customRoleRenameFor is the new name of a custom role that held a
// SystemRowOnly built-in role's name: the name, "-custom-" and the first
// eight characters of its ID, so the rename is stable and unique.
func customRoleRenameFor(rd *store.RoleDefinition) string {
	id := rd.ID
	if len(id) > 8 {
		id = id[:8]
	}
	return rd.Name + "-custom-" + id
}

// getAppliedBuiltInRoleMarker reads the last-applied revision marker for a
// built-in role from hub settings. Returns a zero marker if no revision has
// been recorded. Backward-compatible: legacy integer-only markers are parsed
// as revision-only (empty PermHash), which always triggers reconciliation
// on the first startup after the R-6 fix.
func getAppliedBuiltInRoleMarker(ctx context.Context, s store.Store, roleName string) builtInRoleMarker {
	setting, err := s.GetHubSetting(ctx, builtInRoleRevisionKey(roleName))
	if err != nil {
		return builtInRoleMarker{} // not yet recorded
	}

	// Try new marker format first.
	var marker builtInRoleMarker
	if err := json.Unmarshal(setting.Value, &marker); err == nil && marker.PermHash != "" {
		return marker
	}

	// Backward compat: parse legacy integer revision.
	var rev int
	if err := json.Unmarshal(setting.Value, &rev); err == nil {
		return builtInRoleMarker{Revision: rev}
	}
	// Try string-encoded integer (legacy quoted format).
	var revStr string
	if err := json.Unmarshal(setting.Value, &revStr); err == nil {
		if parsed, err2 := strconv.Atoi(revStr); err2 == nil {
			return builtInRoleMarker{Revision: parsed}
		}
	}
	return builtInRoleMarker{}
}

// recordBuiltInRoleMarker writes the applied revision marker for a built-in
// role to hub settings. Best-effort; failures are logged.
func recordBuiltInRoleMarker(ctx context.Context, s store.Store, roleName string, marker builtInRoleMarker) {
	markerJSON, _ := json.Marshal(marker)
	if _, err := s.UpsertHubSetting(ctx, builtInRoleRevisionKey(roleName),
		markerJSON, "system", -1, "seeded"); err != nil {
		slog.Warn("failed to record built-in role revision marker",
			"role", roleName, "revision", marker.Revision,
			"perm_hash", marker.PermHash, "error", err)
	}
}

// allPermissionIDs returns IDs for all permissions in the registry except
// the Reserved rows, which no role may hold (see Permission.Reserved).
func allPermissionIDs() []string {
	ids := make([]string, 0, len(permissions.Registry))
	for _, p := range permissions.Registry {
		if p.IsReserved() {
			continue
		}
		ids = append(ids, p.ID)
	}
	return ids
}

// hubAdminPermissionIDs returns the curated permission set for the hub-admin
// role. This is a subset of all permissions — it excludes super-admin-only
// operations (maintenance, auth reset, diagnostics, admin mode, policies,
// user suspend/promote) and non-route internal permissions.
func hubAdminPermissionIDs() []string {
	// Explicit set of permission IDs included in the hub-admin role.
	// This set is a product decision; changes require architect or sponsor review.
	included := map[string]bool{
		// User management (not suspend/promote — those remain super-admin-only).
		// user.list is not granted: a token lists users only with user:list,
		// which only super-admin holds.
		"user.read":   true,
		"user.update": true,
		"user.invite": true,
		// Group management
		"group.read":         true,
		"group.list":         true,
		"group.create":       true,
		"group.update":       true,
		"group.delete":       true,
		"group.addMember":    true,
		"group.removeMember": true,
		// Hub settings (read + update, but not maintenance/reset)
		"hub.settings.read":           true,
		"hub.settings.update":         true,
		"hub.config.read":             true,
		"hub.config.update":           true,
		"hub.health.read":             true,
		"hub.integrations.read":       true,
		"hub.integrations.update":     true,
		"hub.lifecycle_hooks.read":    true,
		"hub.lifecycle_hooks.update":  true,
		"hub.allow_list.read":         true,
		"hub.allow_list.update":       true,
		"hub.project_defaults.read":   true,
		"hub.project_defaults.update": true,
		"hub.scheduler.read":          true,
		"hub.scheduler.update":        true,
		// Scheduled event management (hub-wide visibility and control)
		"scheduled_event.read":   true,
		"scheduled_event.list":   true,
		"scheduled_event.create": true,
		"scheduled_event.delete": true,
		"scheduled_event.update": true,
		// Trigger and webhook endpoint management (hub-wide visibility and control)
		"trigger.read":            true,
		"trigger.list":            true,
		"trigger.create":          true,
		"trigger.delete":          true,
		"trigger.update":          true,
		"trigger.react_as_agent":  true,
		"trigger.chat_manage":     true,
		"webhook_endpoint.read":   true,
		"webhook_endpoint.list":   true,
		"webhook_endpoint.create": true,
		"webhook_endpoint.update": true,
		"webhook_endpoint.send":   true,
		"webhook_endpoint.delete": true,
		// hub.federation.read, hub.federation.update and
		// hub.teams_manifest.update are Reserved: no route checks them
		// (ptone/scion#4229).
		"hub.teams_manifest.read": true,
		"hub.github_app.read":     true,
		"hub.github_app.update":   true,
		"hub.jira.read":           true,
		"hub.jira.update":         true,
		"hub.metrics.read":        true,
		"hub.validate.execute":    true,
		// Hub-level environment variables: list only. Writes and every
		// secret surface stay with the legacy admin check.
		"hub.env_vars.read": true,
		// Quota management
		"quota.read":   true,
		"quota.create": true,
		"quota.update": true,
		"quota.delete": true,
		// Role and binding management (PR-C1)
		"role.read":           true,
		"role.create":         true,
		"role.update":         true,
		"role.delete":         true,
		"role_binding.read":   true,
		"role_binding.create": true,
		"role_binding.delete": true,
		// Project oversight
		"project.read":                        true,
		"project.list":                        true,
		"project.update":                      true,
		"project.chat_post":                   true,
		"project.manage_message_policies":     true,
		"project.manage_system_one_instances": true,
		"system_one.evaluate":                 true,
		"project.read_message_policies":       true,
		"project.test_message_policies":       true,
		"project.trajectory.force_delete":     true,
		"project.trajectory.read":             true,
		// Project visitor grants (ptone/scion#4603). Granting and changing
		// a grant's window also need every permission of the
		// project-visitor role on the project (non-amplification).
		"project.manage_visitors": true,
		// Pre-start hooks run inside every agent of a project, so writing
		// them is held here and by no built-in project role.
		"project.manage_pre_start_hooks": true,
		// Skill registries
		"skill.read":          true,
		"skill.list":          true,
		"skill.create":        true,
		"skill.update":        true,
		"skill.delete":        true,
		"skill.register":      true,
		"skill.create_global": true,
		"skill.update_global": true,
		"skill.delete_global": true,
		// Global template catalog (global twins only — plain template.* stay
		// out of hub-admin so it does not gain non-member project template
		// write authority; ptone/scion#1713)
		"template.create_global": true,
		"template.update_global": true,
		"template.delete_global": true,
		// Access constraints — full operator control.
		// hub-admin can read and administer access constraints so that
		// operators who are not super-admins can manage them via the web UI.
		"access_constraint.read":  true,
		"access_constraint.admin": true,
		// Agent delegation grant management, for any grant
		// (.design/agent-delegation.md §7, §18.5), including revoke-all.
		// Not issuance, not exchange.
		"agent.delegation.revoke":            true,
		"agent.delegation.credential.revoke": true,
		"agent.delegation.list":              true,
		"agent.delegation.read":              true,
		"agent.delegation.revoke_all":        true,
		// System One provider instance administration (ptone/scion#8044, ptone/scion#12048).
		"system_one_instance.read":    true,
		"system_one_instance.create":  true,
		"system_one_instance.update":  true,
		"system_one_instance.delete":  true,
		"system_one_instance.execute": true,
		// Admin-managed Runtime Broker registration and approval (ptone/scion#7829).
		"broker.manage": true,
	}

	var ids []string
	for _, p := range permissions.Registry {
		if included[p.ID] {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// globalCatalogAuthorPermissionIDs returns the exact permission set for the
// global-catalog-author role. This role is system-scoped, so its safety relies
// on the permission set containing ONLY global-catalog IDs — a careless
// addition would silently grant hub-wide authority. Pin with a test.
func globalCatalogAuthorPermissionIDs() []string {
	return []string{
		"skill.create_global",
		"skill.delete_global",
		"skill.update_global",
		"template.create_global",
		"template.delete_global",
		"template.update_global",
	}
}

// agentRolePermissionIDs maps an AgentRole to permission IDs by examining
// what scopes that role grants.
func agentRolePermissionIDs(role AgentRole) []string {
	scopes := ScopesForRole(role)
	if scopes == nil {
		return nil
	}
	// Build a set of scope strings
	scopeSet := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		scopeSet[string(s)] = true
	}
	// Map scopes back to permission IDs
	var ids []string
	for _, p := range permissions.Registry {
		for _, s := range p.AgentScopes {
			if scopeSet[s] {
				ids = append(ids, p.ID)
				break
			}
		}
	}
	return ids
}

// BackfillRoleBindings runs the startup role-binding backfills:
//   - system role bindings from User.Role;
//   - project-owner role bindings from Project.CreatedBy (only when the
//     User.Role step succeeded, preserving the original ordering);
//   - clearing the legacy Group.OwnerID on project members groups
//     (ptone/scion#2599), which always runs regardless of earlier failures;
//   - removing role bindings and child-group edges that name a project
//     members group, which also always runs.
//
// Every step is idempotent. Steps do not stop at the first failure: their
// errors are combined with errors.Join and returned together, and the
// startup caller logs them as a warning.
func BackfillRoleBindings(ctx context.Context, s store.Store) error {
	var errs []error

	// Backfill system role bindings from User.Role
	if err := backfillUserRoleBindings(ctx, s); err != nil {
		errs = append(errs, fmt.Errorf("backfill user role bindings: %w", err))
	} else if err := backfillProjectOwnerRoleBindings(ctx, s); err != nil {
		// Backfill project-owner role bindings from Project.CreatedBy.
		// Pre-existing projects (created before project-scoped RoleBindings were
		// introduced) have a legacy CreatedBy/OwnerID but no project-owner
		// RoleBinding. This causes the project members view to show "no members"
		// and the "my projects" filter to miss RoleBinding-based membership.
		errs = append(errs, fmt.Errorf("backfill project owner role bindings: %w", err))
	}

	// The two project members group steps below share one listing of the
	// members groups. They are independent of the steps above, so they run
	// even when those fail, and a listing error is joined with theirs
	// rather than hiding them. If the listing fails part way through, the
	// groups already listed are still processed and the listing error is
	// returned afterwards.
	membersGroups, listErr := listProjectMembersGroups(ctx, s)

	// Clear the legacy Group.OwnerID copied from Project.OwnerID onto
	// project members groups (ptone/scion#2599); it removes a stale group.*
	// grant.
	clearProjectMembersGroupOwners(ctx, s, membersGroups)

	// Remove role bindings and child-group edges that name a project members
	// group. Each removal is handled independently of the owner clear above.
	removeProjectMembersGroupReferences(ctx, s, membersGroups)

	// Reconcile project members group rows against active project-scoped role
	// bindings (ptone/scion#2723): removes stale members (including removed
	// creators), adds missing members, and normalizes legacy role=owner rows
	// to role=member.
	reconcileProjectMembersGroups(ctx, s, membersGroups)

	if listErr != nil {
		errs = append(errs, fmt.Errorf("list project members groups: %w", listErr))
	}

	return errors.Join(errs...)
}

// projectMembersGroupOwnerBackfillPageSize is the page size used by the
// project members group startup steps (ListGroups in
// listProjectMembersGroups and the access constraint scan). It is a package
// variable, not a const, so tests can shrink it to exercise the pagination
// loops.
var projectMembersGroupOwnerBackfillPageSize = 200

// listProjectMembersGroups pages through all groups and returns the project
// members groups. Groups are identified by the project-members-group marker
// annotation (either key, see store.IsProjectMembersGroup), never by slug,
// so a user-created group with a look-alike slug is never returned.
//
// All groups are scanned rather than filtering by GroupType: the scan is
// paginated and cheap, and a type filter could miss legacy group shapes.
//
// On a listing error it returns the members groups found on the pages
// already read together with the error, so callers can still process them.
func listProjectMembersGroups(ctx context.Context, s store.Store) ([]store.Group, error) {
	var groups []store.Group
	var cursor string
	for {
		page, err := s.ListGroups(ctx, store.GroupFilter{}, store.ListOptions{
			Limit:          projectMembersGroupOwnerBackfillPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return groups, fmt.Errorf("list groups: %w", err)
		}
		for i := range page.Items {
			if hasProjectMembersGroupMarker(&page.Items[i]) {
				groups = append(groups, page.Items[i])
			}
		}
		if page.NextCursor == "" {
			return groups, nil
		}
		cursor = page.NextCursor
	}
}

// clearProjectMembersGroupOwners clears Group.OwnerID on every given project
// members group (ptone/scion#2599). createProjectMembersGroup used to copy
// Project.OwnerID into Group.OwnerID, and the owner/user/group relationship
// row grants group.* to Group.OwnerID, so a creator removed from the project
// without an ownership transfer kept managing the members group.
// Project.OwnerID confers no authority (ptone/scion#2586), and the members
// group is now created without an owner.
//
// The pass runs on every startup and is idempotent: a group whose OwnerID is
// already empty is skipped, so a second run changes nothing. Each group with
// an owner in the listing is read again with GetGroup just before the update,
// so the update writes back current values for the other fields rather than
// the listing snapshot. Per-group read and update errors are logged and
// skipped.
func clearProjectMembersGroupOwners(ctx context.Context, s store.Store, groups []store.Group) {
	var cleared int
	for i := range groups {
		if groups[i].OwnerID == "" {
			continue
		}
		g, err := s.GetGroup(ctx, groups[i].ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			slog.Warn("failed to read project members group during owner backfill",
				"group_id", groups[i].ID, "project_id", groups[i].ProjectID, "error", err)
			continue
		}
		if g.OwnerID == "" || !hasProjectMembersGroupMarker(g) {
			continue
		}
		prevOwner := g.OwnerID
		g.OwnerID = ""
		if err := s.UpdateGroup(ctx, g); err != nil {
			slog.Warn("failed to clear project members group owner during backfill",
				"group_id", g.ID, "project_id", g.ProjectID, "error", err)
			continue
		}
		slog.Info("cleared project members group owner",
			"group_id", g.ID, "project_id", g.ProjectID, "previous_owner_id", prevOwner)
		cleared++
	}

	if cleared > 0 {
		slog.Info("cleared project members group owners", "cleared", cleared)
	}
}

// membersGroupReferenceRemovedOp is the mutation audit MutationType written by
// removeProjectMembersGroupReferences for each removed role binding or
// child-group edge.
const membersGroupReferenceRemovedOp = "members_group_principal_removed"

// removeProjectMembersGroupReferences removes existing role bindings and
// child-group edges that name one of the given project members groups.
//
// Project members groups are system-managed: they are not valid role-binding
// principals or child groups, and the store already refuses new writes of
// either kind (store.ErrProjectMembersGroupPrincipal). Rows written before
// that rule, or by an older replica during a rolling upgrade, are removed
// here. For each project members group:
//   - every role binding with that group as principal, at any scope, is
//     deleted;
//   - every edge that makes it a direct child of a group (including itself)
//     is removed;
//   - access constraints (group_closure subject, or the legacy principal
//     subject of type group) and entitlement bindings (group subject) that
//     name it are counted and logged only; they are left in place.
//
// Each removal writes a mutation audit record (actor
// store.SystemReconcileCreatedBy, op membersGroupReferenceRemovedOp) in the
// same transaction and is logged at WARN. A row that is already gone when its
// transaction runs (removed concurrently by another replica) is skipped
// without an audit record. Other per-item errors are logged and skipped. The
// pass runs on every startup (no one-shot marker) and is idempotent: a
// second run finds nothing to remove.
func removeProjectMembersGroupReferences(ctx context.Context, s store.Store, groups []store.Group) {
	if len(groups) == 0 {
		return
	}
	constraintCounts := countAccessConstraintsByGroup(ctx, s)

	var removedBindings, removedEdges int
	for i := range groups {
		groupID := groups[i].ID
		removedBindings += removeProjectMembersGroupRoleBindings(ctx, s, groupID)
		removedEdges += removeProjectMembersGroupParentEdges(ctx, s, groupID)
		warnProjectMembersGroupConstraintReferences(ctx, s, groupID, constraintCounts)
	}

	if removedBindings > 0 || removedEdges > 0 {
		slog.Warn("removed project members group references",
			"role_bindings_removed", removedBindings, "child_group_edges_removed", removedEdges)
	}
}

// membersGroupReferenceAudit builds the mutation audit record for a removed
// members group reference.
func membersGroupReferenceAudit(targetType, targetID string, before map[string]string) *store.MutationAuditRecord {
	summary, _ := json.Marshal(before)
	return &store.MutationAuditRecord{
		Timestamp:          time.Now().UTC(),
		MutationType:       membersGroupReferenceRemovedOp,
		ActorPrincipalKind: "system",
		ActorPrincipalID:   store.SystemReconcileCreatedBy,
		TargetType:         targetType,
		TargetID:           targetID,
		BeforeSummary:      string(summary),
		AfterSummary:       "removed",
	}
}

// removeProjectMembersGroupRoleBindings deletes every role binding whose
// principal is the given members group, at any scope, and returns how many
// were removed.
func removeProjectMembersGroupRoleBindings(ctx context.Context, s store.Store, groupID string) int {
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, groupID)
	if err != nil {
		slog.Warn("failed to list role bindings for project members group",
			"group_id", groupID, "error", err)
		return 0
	}

	removed := 0
	for _, rb := range bindings {
		if rb == nil {
			continue
		}
		role := rb.RoleDefinitionID
		if rd, err := s.GetRoleDefinition(ctx, rb.RoleDefinitionID); err == nil {
			role = rd.Name
		}
		fields := map[string]string{
			"group_id":           groupID,
			"binding_id":         rb.ID,
			"role":               role,
			"role_definition_id": rb.RoleDefinitionID,
			"scope_type":         rb.ScopeType,
			"scope_id":           rb.ScopeID,
			"created_by":         rb.CreatedBy,
		}
		err := s.WithTx(ctx, func(tx store.Store) error {
			if err := tx.DeleteRoleBinding(ctx, rb.ID); err != nil {
				return err
			}
			return tx.CreateMutationAudit(ctx, membersGroupReferenceAudit("role_binding", rb.ID, fields))
		})
		if errors.Is(err, store.ErrNotFound) {
			slog.Debug("role binding that names a project members group was already removed",
				"group_id", groupID, "binding_id", rb.ID)
			continue
		}
		if err != nil {
			slog.Warn("failed to remove role binding that names a project members group",
				"group_id", groupID, "binding_id", rb.ID, "error", err)
			continue
		}
		slog.Warn("removed role binding that names a project members group",
			"group_id", groupID, "binding_id", rb.ID, "role", role,
			"role_definition_id", rb.RoleDefinitionID, "scope_type", rb.ScopeType,
			"scope_id", rb.ScopeID, "created_by", rb.CreatedBy)
		removed++
	}
	return removed
}

// removeProjectMembersGroupParentEdges removes every edge that makes the given
// members group a direct child of a group (a self-edge included) and returns
// how many were removed. The audit record follows the group_member_remove
// convention: target type group_membership, target ID the parent group.
func removeProjectMembersGroupParentEdges(ctx context.Context, s store.Store, groupID string) int {
	parents, err := s.GetDirectParentGroupIDs(ctx, groupID)
	if err != nil {
		slog.Warn("failed to list parent groups for project members group",
			"group_id", groupID, "error", err)
		return 0
	}

	removed := 0
	for _, parentID := range parents {
		fields := map[string]string{
			"groupId":    parentID,
			"memberType": store.GroupMemberTypeGroup,
			"memberId":   groupID,
		}
		err := s.WithTx(ctx, func(tx store.Store) error {
			// RemoveChildGroupEdge returns ErrNotFound when it deletes no
			// row, so an edge removed by another replica after it was
			// listed rolls back with no audit record.
			if err := tx.RemoveChildGroupEdge(ctx, parentID, groupID); err != nil {
				return err
			}
			return tx.CreateMutationAudit(ctx, membersGroupReferenceAudit("group_membership", parentID, fields))
		})
		if errors.Is(err, store.ErrNotFound) {
			slog.Debug("child group edge that names a project members group was already removed",
				"group_id", groupID, "parent_group_id", parentID)
			continue
		}
		if err != nil {
			slog.Warn("failed to remove child group edge that names a project members group",
				"group_id", groupID, "parent_group_id", parentID, "error", err)
			continue
		}
		slog.Warn("removed child group edge that names a project members group",
			"group_id", groupID, "parent_group_id", parentID)
		removed++
	}
	return removed
}

// countAccessConstraintsByGroup pages once through all access constraints and
// returns, per group ID, how many name that group as their subject: either a
// group_closure subject or a legacy principal subject of type group. On a
// listing error it logs and returns the counts gathered so far.
func countAccessConstraintsByGroup(ctx context.Context, s store.Store) map[string]int {
	counts := map[string]int{}
	var token string
	for {
		page, next, _, err := s.ListAccessConstraintsFiltered(ctx, store.AccessConstraintListOptions{
			PageSize:  projectMembersGroupOwnerBackfillPageSize,
			PageToken: token,
		})
		if err != nil {
			slog.Warn("failed to list access constraints for project members groups", "error", err)
			return counts
		}
		for _, c := range page {
			if c == nil {
				continue
			}
			switch c.SubjectKind {
			case store.ConstraintSubjectGroupClosure:
				if c.SubjectGroupID != nil {
					counts[*c.SubjectGroupID]++
				}
			case store.ConstraintSubjectPrincipal:
				//nolint:staticcheck // SA1019: the deprecated constant is kept for reading legacy rows, as here.
				if c.SubjectPrincipalType != nil && *c.SubjectPrincipalType == store.ConstraintPrincipalTypeGroup &&
					c.SubjectPrincipalID != nil {
					counts[*c.SubjectPrincipalID]++
				}
			}
		}
		if next == "" || len(page) == 0 {
			return counts
		}
		token = next
	}
}

// warnProjectMembersGroupConstraintReferences logs, without changing them,
// the access constraints (counted in constraintCounts) and the entitlement
// bindings with a group subject that name the given members group.
func warnProjectMembersGroupConstraintReferences(ctx context.Context, s store.Store, groupID string, constraintCounts map[string]int) {
	constraints := constraintCounts[groupID]

	entitlements, err := s.ListEntitlementBindingsForSubject(ctx, store.EntitlementSubjectGroup, groupID)
	if err != nil {
		slog.Warn("failed to list entitlement bindings for project members group",
			"group_id", groupID, "error", err)
	}

	if constraints > 0 || len(entitlements) > 0 {
		slog.Warn("access constraints or entitlement bindings name a project members group; left unchanged",
			"group_id", groupID, "access_constraints", constraints, "entitlement_bindings", len(entitlements))
	}
}

// backfillUserRoleBindings brings hub-level grants in line with User.Role for
// every non-invited user (active and suspended) at startup:
//   - admin → system-scoped super-admin role binding (created here; the
//     hub role grant helper does not own super-admin).
//   - every role → syncHubRoleGrants, which ensures hub-members membership for
//     members, removes it from viewers and ensures their hub-viewer binding,
//     and removes stale hub-viewer bindings from members and admins.
//
// Invited users are skipped: the role stored on an invited row is a
// placeholder (the real role is assigned at first sign-in), so they get no
// grants until they sign in. The loop is idempotent, logs and continues on
// per-user errors, and paginates through all users to avoid silent
// truncation by store defaults.
func backfillUserRoleBindings(ctx context.Context, s store.Store) error {
	var cursor string
	var createdBindings int
	var synced int
	for {
		users, err := s.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
			Limit:  200,
			Cursor: cursor,
		})
		if err != nil {
			return err
		}

		for i := range users.Items {
			u := &users.Items[i]

			if u.Status == store.UserStatusInvited {
				continue
			}

			if u.Role == store.UserRoleAdmin {
				created, err := backfillSuperAdminBinding(ctx, s, u.ID)
				if err != nil {
					slog.Warn("failed to backfill super-admin role binding",
						"user_id", u.ID, "error", err)
				} else if created {
					createdBindings++
				}
			}

			if err := syncHubRoleGrants(ctx, s, u.ID, u.Role, store.SystemBackfillCreatedBy); err != nil {
				slog.Warn("failed to sync hub role grants during backfill",
					"user_id", u.ID, "role", u.Role, "error", err)
				continue
			}
			synced++
		}

		if users.NextCursor == "" {
			break
		}
		cursor = users.NextCursor
	}

	if createdBindings > 0 {
		slog.Info("backfilled super-admin role bindings", "created", createdBindings)
	}
	if synced > 0 {
		slog.Info("synced hub role grants", "users", synced)
	}
	return nil
}

// backfillSuperAdminBinding creates the system-scoped super-admin binding for
// an admin user if it does not exist. It reports whether a binding was created.
func backfillSuperAdminBinding(ctx context.Context, s store.Store, userID string) (bool, error) {
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		return false, fmt.Errorf("super-admin role definition lookup: %w", err)
	}
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        store.SystemBackfillCreatedBy,
	})
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return false, nil // already backfilled
		}
		return false, err
	}
	return true, nil
}

// reconcileApplyDefaultUserRoleGrants applies the configured default user role
// grants after the startup reconciler demotes an admin. Invited users are
// skipped (placeholder role). Best-effort: errors are logged.
func reconcileApplyDefaultUserRoleGrants(ctx context.Context, s store.Store, u *store.User, defaultRole string, customDefaultRoleEnabled bool) {
	if u.Status == store.UserStatusInvited {
		return
	}
	if err := applyDefaultUserRoleGrants(ctx, s, u.ID, u.Role, defaultRole, customDefaultRoleEnabled); err != nil {
		slog.Warn("failed to apply default user role grants during super-admin reconciliation",
			"user_id", u.ID, "role", u.Role, "default_role", defaultRole, "error", err)
	}
}

// reconcileSyncHubRoleGrants syncs hub role grants after the startup
// reconciler changed a user's role. Invited users are skipped (placeholder
// role). Best-effort: errors are logged.
func reconcileSyncHubRoleGrants(ctx context.Context, s store.Store, u *store.User) {
	if u.Status == store.UserStatusInvited {
		return
	}
	if err := syncHubRoleGrants(ctx, s, u.ID, u.Role, store.SystemReconcileCreatedBy); err != nil {
		slog.Warn("failed to sync hub role grants during super-admin reconciliation",
			"user_id", u.ID, "role", u.Role, "error", err)
	}
}

// backfillProjectOwnerRoleBindings creates project-scoped project-owner role
// bindings from legacy Project.CreatedBy values. Pre-existing projects
// (created before the RoleBinding-based membership model) have a CreatedBy
// user but no corresponding project-owner RoleBinding, which causes the
// project members view to show "no members". This function is idempotent:
// it skips projects that already have the binding.
//
// The backfill only runs for a project that has ZERO project-owner bindings
// (for any principal). It runs on every startup, so without that gate a
// creator who was later removed, or who transferred ownership and was then
// removed, would be re-made owner on each restart (ptone/scion#2554). A
// project that has an owner is never a legacy pre-RoleBinding project, so
// skipping it loses nothing.
func backfillProjectOwnerRoleBindings(ctx context.Context, s store.Store) error {
	ownerRoleDef, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	if err != nil {
		slog.Warn("project-owner role definition not found during backfill; skipping", "error", err)
		return nil // not fatal — role definitions may not be seeded yet
	}

	var cursor string
	var created int
	for {
		projects, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{
			Limit:          200,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return fmt.Errorf("list projects for owner backfill: %w", err)
		}

		for i := range projects.Items {
			p := &projects.Items[i]
			warnOwnerOnlyLegacyProject(ctx, s, p, ownerRoleDef.ID)
			if p.CreatedBy == "" {
				continue
			}

			hasOwner, err := projectHasOwnerBinding(ctx, s, p.ID, ownerRoleDef.ID)
			if err != nil {
				slog.Warn("failed to check project owner bindings during backfill; skipping",
					"project_id", p.ID, "error", err)
				continue
			}
			if hasOwner {
				continue
			}

			_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: ownerRoleDef.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      p.CreatedBy,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          p.ID,
				CreatedBy:        "system-backfill",
			})
			if err != nil {
				if errors.Is(err, store.ErrAlreadyExists) {
					continue // already has binding — idempotent
				}
				slog.Warn("failed to create project-owner role binding during backfill",
					"project_id", p.ID, "user_id", p.CreatedBy, "error", err)
				continue
			}
			created++
		}

		if projects.NextCursor == "" {
			break
		}
		cursor = projects.NextCursor
	}

	if created > 0 {
		slog.Info("backfilled project-owner role bindings", "created", created)
	}
	return nil
}

// projectHasOwnerBinding reports whether any principal holds a project-owner
// role binding on the given project.
func projectHasOwnerBinding(ctx context.Context, s store.Store, projectID, ownerRoleDefID string) (bool, error) {
	bindings, err := s.ListRoleBindingsForScope(ctx, store.RoleScopeProject, projectID)
	if err != nil {
		return false, err
	}
	for _, b := range bindings {
		if b != nil && b.RoleDefinitionID == ownerRoleDefID {
			return true, nil
		}
	}
	return false, nil
}

// warnOwnerOnlyLegacyProject logs, once per project per startup, a project
// whose OwnerID is not backed by a project-owner binding. Project.OwnerID is
// not an authorization source (ptone/scion#2586), so it grants nothing; this
// only logs and never grants. Two shapes warn:
//   - OwnerID set, CreatedBy empty, and no project-owner binding at all: the
//     project has no owner until an admin grants one.
//   - OwnerID set, CreatedBy set but different, and OwnerID itself holds no
//     project-owner binding: the named owner has no access through OwnerID.
//
// A project where OwnerID equals CreatedBy never warns; the backfill grants
// CreatedBy.
func warnOwnerOnlyLegacyProject(ctx context.Context, s store.Store, p *store.Project, ownerRoleDefID string) {
	if p.OwnerID == "" || p.OwnerID == p.CreatedBy {
		return
	}
	if p.CreatedBy == "" {
		hasOwner, err := projectHasOwnerBinding(ctx, s, p.ID, ownerRoleDefID)
		if err != nil {
			slog.Warn("failed to check project owner bindings for owner-only legacy project; skipping",
				"project_id", p.ID, "error", err)
			return
		}
		if hasOwner {
			return // any owner binding: the project has an owner
		}
		slog.Warn("project has OwnerID but no CreatedBy and no project-owner binding; OwnerID grants no access, an admin must add an owner",
			"project_id", p.ID, "owner_id", p.OwnerID)
		return
	}
	// OwnerID differs from a non-empty CreatedBy. projectHasOwnerBinding
	// answers "does anyone own the project", which is not this question:
	// the backfill grants CreatedBy, so check that OwnerID itself holds a
	// project-owner binding.
	bindings, err := s.ListRoleBindingsForScope(ctx, store.RoleScopeProject, p.ID)
	if err != nil {
		slog.Warn("failed to check project owner bindings for owner-only legacy project; skipping",
			"project_id", p.ID, "error", err)
		return
	}
	for _, b := range bindings {
		if b != nil && b.RoleDefinitionID == ownerRoleDefID &&
			b.PrincipalType == store.RoleBindingPrincipalUser && b.PrincipalID == p.OwnerID {
			return
		}
	}
	slog.Warn("project OwnerID differs from CreatedBy and holds no project-owner binding; OwnerID grants no access",
		"project_id", p.ID, "owner_id", p.OwnerID, "created_by", p.CreatedBy)
}

// reconcileSkipsUser reports whether ReconcileSuperAdminBindings must leave
// u out of both passes and the effect-guard count: every row that is not
// positively human, i.e. a hub test identity of any kind (member or admin)
// or an unrecognized kind. It classifies the row already listed
// (classifyUserKind, the classification behind kindForPrincipal), so it
// adds no read and no read-error mode.
func reconcileSkipsUser(u *store.User) bool {
	if u.Status == store.UserStatusMerged {
		return true
	}
	k, err := classifyUserKind(u)
	if err != nil {
		slog.Warn("super-admin reconciliation: unrecognized user kind; leaving the user untouched", "user_id", u.ID, "error", err)
		return true
	}
	return !k.IsHuman()
}

// userMatchesAdminSet reports whether u matches adminSet via either their
// primary users.email or any verified Google external_identities binding
// (D1 = profile-wide-admin). Non-human GCP service accounts (*.gserviceaccount.com)
// are never eligible for admin_emails promotion. Returns a non-nil error if
// external_identities could not be queried so callers can suppress demotion
// instead of treating a transient store error as a non-match.
func userMatchesAdminSet(ctx context.Context, s store.Store, u *store.User, adminSet map[string]bool) (bool, error) {
	if len(adminSet) == 0 || u == nil {
		return false, nil
	}
	if !isServiceAccountDomainEmail(u.Email) && adminSet[strings.ToLower(u.Email)] {
		return true, nil
	}
	if s == nil {
		return false, nil
	}
	bindings, err := s.GetExternalIdentitiesByUserID(ctx, u.ID)
	if err != nil {
		return false, err
	}
	for _, b := range bindings {
		if b.Provider == "google" && b.EmailVerified && b.Email != "" && !isServiceAccountDomainEmail(b.Email) {
			if adminSet[strings.ToLower(b.Email)] {
				return true, nil
			}
		}
	}
	return false, nil
}

// ReconcileSuperAdminBindings ensures bidirectional consistency between
// User.Role == "admin", the AdminEmails config list, and system-scoped
// super-admin role bindings (Phase 1F, D11 revocability fix). On startup:
//
// Single-pass reconciliation (D11-fix2):
//
//	For each user, in one pass:
//	  - If the user is in adminEmails: promote Role to "admin" (if needed) and
//	    ensure a super-admin binding exists.
//	  - If the user is NOT in adminEmails AND adminEmails is non-empty: demote
//	    Role from "admin" to defaultRole (normalized: "viewer" or "member") if
//	    needed and delete any super-admin binding.
//	  - After a successful role change, syncHubRoleGrants brings the
//	    hub-members group and hub-viewer binding in line with the new role
//	    (this runs after BackfillRoleBindings, so grants would otherwise be
//	    stale until the next restart). Invited users are not synced: their
//	    stored role is a placeholder until first sign-in.
//
// Empty-list safety guard:
//   - When adminEmails is nil or empty, no demotions occur and a warning is
//     logged. An empty list is almost always a config load failure, not an
//     instruction to remove every administrator. Both nil and len==0 take the
//     same branch.
//
// Revocation latency: super-admin revocation takes effect on next hub restart.
//
// This is called after BackfillRoleBindings and is idempotent.
func ReconcileSuperAdminBindings(ctx context.Context, s store.Store, adminEmails []string, defaultRole string) (demotionSafe bool, err error) {
	return reconcileSuperAdminBindings(ctx, s, adminEmails, defaultRole, false)
}

func reconcileSuperAdminBindings(ctx context.Context, s store.Store, adminEmails []string, defaultRole string, customDefaultRoleEnabled bool) (demotionSafe bool, err error) {
	// Demotion lands on the configured default role, exactly like login-time
	// demotion in determineUserRole.
	demoteTo := normalizedDefaultRole(defaultRole)

	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			slog.Warn("super-admin role definition not found; skipping reconciliation")
			return false, nil
		}
		return false, fmt.Errorf("lookup super-admin role definition: %w", err)
	}

	// Build a lowercase set of admin emails for O(1) lookup.
	adminSet := make(map[string]bool, len(adminEmails))
	ignoredServiceAccounts := 0
	for _, e := range adminEmails {
		norm := strings.ToLower(strings.TrimSpace(e))
		if norm == "" {
			continue
		}
		if isServiceAccountDomainEmail(norm) {
			ignoredServiceAccounts++
		}
		adminSet[norm] = true
	}
	if ignoredServiceAccounts > 0 {
		slog.Warn("admin_emails contains Google service account entries that are ignored for admin promotion; "+
			"promote automation principals via Admin > Users, PATCH /api/v1/users/{id}, or `scion admin promote` instead",
			"ignored_service_account_count", ignoredServiceAccounts)
	}

	// ---- Effect guard (D11-fix3): two-pass classify-then-apply ----
	//
	// Pass 1: scan ALL existing users to build the intended final admin set
	// (existing users whose normalized email appears in AdminEmails). If the
	// intended admin set is empty, refuse all demotions — regardless of the
	// reason (empty config, whitespace corruption, encoding issues).
	//
	// This MUST be computed before any mutation; evaluating inside the
	// mutation loop would be row-order dependent (same bug class as R1).

	canDemote := len(adminEmails) > 0

	if canDemote {
		// Pre-scan: count existing users who match AdminEmails OR who have
		// UI-promoted (AdminAPICreatedBy) super-admin bindings. Both groups
		// will remain admin after reconciliation, so they form the intended
		// admin set.
		var intendedAdminCount int
		var preCursor string
		for {
			users, err := s.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
				Limit:  200,
				Cursor: preCursor,
			})
			if err != nil {
				return false, err
			}
			for i := range users.Items {
				// A hub test identity of any kind is skipped by pass 2,
				// so it never counts toward the intended admin set. The
				// kind is read through kindForPrincipal; a user whose kind
				// cannot be read is not counted either (an undercount can
				// only refuse demotions, never cause one).
				if reconcileSkipsUser(&users.Items[i]) {
					continue
				}
				matched, matchErr := userMatchesAdminSet(ctx, s, &users.Items[i], adminSet)
				if matchErr != nil {
					slog.Warn("super-admin reconciliation pre-scan: external identity lookup failed; suppressing batch demotions",
						"user_id", users.Items[i].ID, "error", matchErr)
					canDemote = false
					break
				}
				if matched {
					intendedAdminCount++
					continue
				}
				// Also count UI-promoted admins who are not in AdminEmails —
				// they will NOT be demoted, so they count toward intended admins.
				if users.Items[i].Role == "admin" {
					bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, users.Items[i].ID)
					if err != nil {
						continue
					}
					for _, b := range bindings {
						if b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == rd.ID && b.CreatedBy == store.AdminAPICreatedBy {
							intendedAdminCount++
							break
						}
					}
				}
			}
			if !canDemote || users.NextCursor == "" {
				break
			}
			preCursor = users.NextCursor
		}

		if intendedAdminCount == 0 {
			// Every email in AdminEmails belongs to a user who has never
			// logged in, or AdminEmails contains only whitespace/typos that
			// match nobody, and no UI-promoted admins exist. Proceeding would
			// demote every current admin, leaving zero administrators. Refuse.
			slog.Error("effect guard: reconciliation would leave ZERO administrators — "+
				"AdminEmails matches no existing users; refusing all demotions. "+
				"Verify AdminEmails entries match real user emails",
				"admin_emails_count", len(adminEmails))
			canDemote = false
		}
	}

	if !canDemote && len(adminEmails) == 0 {
		// When AdminEmails is empty, BOTH directions are disabled: inAdminList is
		// false for every user (disabling forward promotion/binding creation) and
		// canDemote is false (disabling reverse demotion/binding deletion). This is
		// fail-closed: a config load failure cannot cause new promotions OR
		// demotions. Operators seeing this warning should verify their AdminEmails
		// config is loading correctly — until it is non-empty, reconciliation will
		// not repair any admin state.
		slog.Warn("AdminEmails is nil or empty; all reconciliation disabled to prevent hub-wide lockout — verify config load")
	}

	// ---- Pass 2: apply promotions and (if safe) demotions ----

	var created, demoted, deleted int
	var cursor string
	for {
		users, err := s.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
			Limit:  200,
			Cursor: cursor,
		})
		if err != nil {
			return false, err
		}
		for i := range users.Items {
			u := &users.Items[i]
			inAdminList, matchErr := userMatchesAdminSet(ctx, s, u, adminSet)
			if matchErr != nil {
				slog.Warn("super-admin reconciliation: external identity lookup failed; skipping user to prevent spurious demotion",
					"user_id", u.ID, "error", matchErr)
				continue
			}
			// A hub test identity of any kind is neither promoted (even if
			// an operator lists its address in admin_emails) nor demoted:
			// its role and its expiring bindings are fixed at issuance. A
			// user whose kind cannot be read is left untouched.
			if reconcileSkipsUser(u) {
				if inAdminList {
					slog.Warn("skipping admin promotion of a test identity listed in admin_emails", "user_id", u.ID)
				}
				continue
			}
			// A user being deleted (ptone/scion#2143) has had its role
			// bindings removed and keeps none until the row is gone: it is
			// neither promoted nor demoted.
			if u.Status == store.UserStatusDeleting {
				if inAdminList {
					slog.Warn("skipping admin promotion of a user being deleted listed in admin_emails", "user_id", u.ID)
				}
				continue
			}

			if inAdminList {
				// Forward: ensure admin role and super-admin binding.
				if u.Role != "admin" {
					u.Role = "admin"
					if err := s.UpdateUser(ctx, u); err != nil {
						slog.Warn("failed to promote user during reconciliation",
							"user_id", u.ID, "error", err)
					} else {
						reconcileSyncHubRoleGrants(ctx, s, u)
					}
				}
				_, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
					RoleDefinitionID: rd.ID,
					PrincipalType:    store.RoleBindingPrincipalUser,
					PrincipalID:      u.ID,
					ScopeType:        store.RoleScopeSystem,
					ScopeID:          "",
					CreatedBy:        store.SystemReconcileCreatedBy,
				})
				if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
					slog.Warn("failed to create super-admin binding during reconciliation",
						"user_id", u.ID, "error", err)
				} else if err == nil {
					created++
				}
			} else if canDemote {
				// Check if this admin was promoted via UI/API (protected from demotion).
				bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, u.ID)
				if err != nil {
					continue
				}

				isUIPromoted := false
				for _, b := range bindings {
					if b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == rd.ID && b.CreatedBy == store.AdminAPICreatedBy {
						isUIPromoted = true
						break
					}
				}

				if isUIPromoted {
					slog.Info("skipping demotion for UI-promoted admin",
						"user_id", u.ID)
					continue
				}

				// Reverse: demote role and delete super-admin binding (config-granted only).
				if u.Role == "admin" {
					slog.Warn("demoting user: removed from AdminEmails",
						"user_id", u.ID, "old_role", "admin", "new_role", demoteTo)
					u.Role = demoteTo
					if err := s.UpdateUser(ctx, u); err != nil {
						slog.Warn("failed to demote user during reconciliation",
							"user_id", u.ID, "error", err)
					} else {
						demoted++
						before, _ := json.Marshal(map[string]string{"role": "admin", "email": u.Email})
						after, _ := json.Marshal(map[string]string{"role": demoteTo, "reason": "removed_from_admin_emails"})
						if auditErr := s.CreateMutationAudit(ctx, &store.MutationAuditRecord{
							Timestamp:          time.Now().UTC(),
							MutationType:       "admin_reconcile_demote",
							ActorPrincipalKind: "system",
							ActorPrincipalID:   store.SystemReconcileCreatedBy,
							TargetType:         "user",
							TargetID:           u.ID,
							BeforeSummary:      string(before),
							AfterSummary:       string(after),
						}); auditErr != nil {
							slog.Warn("failed to record admin demotion audit during reconciliation",
								"user_id", u.ID, "error", auditErr)
						}
						reconcileApplyDefaultUserRoleGrants(ctx, s, u, defaultRole, customDefaultRoleEnabled)
					}
				}
				// Delete orphaned super-admin bindings for users NOT in adminEmails.
				for _, b := range bindings {
					if b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == rd.ID {
						slog.Warn("deleting orphaned super-admin binding",
							"user_id", u.ID, "binding_id", b.ID)
						if err := s.DeleteRoleBinding(ctx, b.ID); err != nil {
							slog.Warn("failed to delete orphaned super-admin binding",
								"binding_id", b.ID, "error", err)
						} else {
							deleted++
							before, _ := json.Marshal(map[string]string{
								"binding_id":   b.ID,
								"principal_id": u.ID,
								"email":        u.Email,
								"role":         store.SystemRoleSuperAdmin,
								"scope_type":   b.ScopeType,
							})
							after, _ := json.Marshal(map[string]any{
								"deleted": true,
								"reason":  "orphaned_super_admin_binding",
							})
							if auditErr := s.CreateMutationAudit(ctx, &store.MutationAuditRecord{
								Timestamp:          time.Now().UTC(),
								MutationType:       "admin_reconcile_binding_delete",
								ActorPrincipalKind: "system",
								ActorPrincipalID:   store.SystemReconcileCreatedBy,
								TargetType:         "role_binding",
								TargetID:           b.ID,
								BeforeSummary:      string(before),
								AfterSummary:       string(after),
							}); auditErr != nil {
								slog.Warn("failed to record super-admin binding deletion audit during reconciliation",
									"user_id", u.ID, "binding_id", b.ID, "error", auditErr)
							}
						}
					}
				}
			}
		}
		if users.NextCursor == "" {
			break
		}
		cursor = users.NextCursor
	}

	if created > 0 {
		slog.Info("reconciled super-admin bindings (forward)", "created", created)
	}
	if demoted > 0 || deleted > 0 {
		slog.Info("reconciled super-admin bindings (reverse/D11)",
			"users_demoted", demoted, "bindings_deleted", deleted)
	}

	return canDemote, nil
}

// seedLimitDefinitions creates the system limit definitions if they don't
// already exist. Most are shipped with DefaultValue=0 (unlimited) for
// discoverability per sponsor decision OQ-2 Option B — opt-in fairness
// quotas that do nothing until an operator sets them. It is called once
// during Hub initialization and is idempotent.
//
// max_agents_per_broker is the deliberate exception: it is an infra-scoped
// crash-prevention gate, not a per-user/per-project fairness quota
// (ptone/scion#1303 — exceeding a runtime broker's agent capacity destroys
// the whole Instance it runs on, including the control plane in the
// single-node tier, after already returning HTTP 201). Seeding it at 0 would
// leave every new deployment exposed to that crash until an operator
// discovers and sets the limit, which defeats the fix.
//
// The default below is ptone's ruling (2026-09-29): keep the global default
// at 100 for now, matching what scion-next already runs, rather than the
// old 12. No per-broker tuning until there is a proper UI (ptone/scion#2177,
// folded into ptone/scion#2061 P2); until then this is one global value for
// every broker on the hub.
//
// 100 is above the observed crash point of single-node Cloud Run (~19-20
// idle agents on 4 CPU/8 GiB, ~51 idle on 8 CPU/32 GiB — see
// .design/hosted/cloud-run-single-node.md §9.1), so a fresh single-node
// Cloud Run deployment is effectively unguarded by this default alone; the
// cap still stops an unbounded runaway loop. Operators deploying single-node
// Cloud Run should lower this value right after deploying (about 16 is
// recommended) via Admin → Quotas, or PUT /api/v1/admin/limits/{id} for the
// max_agents_per_broker system limit definition (ptone/scion#2061 P1a,
// ptone/scion#2063). Seeding is insert-only: it never overwrites an existing
// row, so a hub that already has 12, 30, or any other deliberately-set value
// keeps it across upgrades.
func seedLimitDefinitions(ctx context.Context, s store.Store) {
	systemLimits := []struct {
		name         string
		resourceType string
		unit         string
		description  string
		defaultValue int64
	}{
		{store.LimitMaxAgentsPerProject, "agent", "count", "Maximum agents per project", 0},
		{store.LimitMaxNeverSuspendAgentsPerProject, "agent", "count", "Maximum never-suspend agents per project", 0},
		{store.LimitMaxProjectsPerUser, "project", "count", "Maximum projects per user", 0},
		{store.LimitMaxMembersPerGroup, "group", "count", "Maximum members per group", 0},
		{store.LimitMaxAgentsPerBroker, "agent", "count", "Maximum concurrently live agents per runtime broker (crash-prevention ceiling, ptone/scion#1303)", 100},
		// Shared broker budget ledger keys (ptone/scion#12807). Capacity is
		// configured per broker (pkg/desktop/budget.BrokerBudget), so the
		// default value is not consulted; brokerbudget.SeedLimitDefinitions
		// seeds the same rows for a store the hub has not started on.
		{store.LimitBrokerBudgetCPUMillis, store.LimitResourceTypeBrokerBudget, store.LimitUnitCPUMillis, "Shared CPU budget ledger per runtime broker, in millicores (desktops and agents on a mixed broker; capacity is configured per broker, ptone/scion#12807)", 0},
		{store.LimitBrokerBudgetMemoryMiB, store.LimitResourceTypeBrokerBudget, store.LimitUnitMemoryMiB, "Shared memory budget ledger per runtime broker, in MiB (desktops and agents on a mixed broker; capacity is configured per broker, ptone/scion#12807)", 0},
	}

	for _, lim := range systemLimits {
		seedLimitDefinition(ctx, s, lim.name, lim.resourceType, lim.unit, lim.description, lim.defaultValue)
	}
}

// seedTokenBudgetLimitDefinitions idempotently seeds the eight raw-token budget
// limit definitions (six non-group + two pooled user-group limits; Tokenomics
// P3.1/P3.3, §4.4) from the canonical spec table. All default to 0 (unlimited).
// Invoked when tokenomics.token_budgets is enabled (at startup and on live
// OFF->ON toggle via ApplySnapshot) so Hubs with the experiment off see no
// schema/list changes (D5).
func seedTokenBudgetLimitDefinitions(ctx context.Context, s store.Store) {
	for _, spec := range store.UsageBudgetLimitSpecsByResourceType(store.LimitResourceTypeLLMTokens) {
		seedLimitDefinition(ctx, s, spec.Name, spec.ResourceType, spec.Unit, spec.Description, 0)
	}
}

// seedCostBudgetLimitDefinitions idempotently seeds the eight estimated USD
// cost budget limit definitions (Tokenomics P9.2b, contract C4) from the
// canonical spec table. All default to 0 (unlimited). Invoked when both
// tokenomics.token_budgets and tokenomics.pricing are enabled.
func seedCostBudgetLimitDefinitions(ctx context.Context, s store.Store) {
	for _, spec := range store.UsageBudgetLimitSpecsByResourceType(store.LimitResourceTypeLLMCost) {
		seedLimitDefinition(ctx, s, spec.Name, spec.ResourceType, spec.Unit, spec.Description, 0)
	}
}

// seedOperationalQuotaLimitDefinitions idempotently seeds operational weighted
// quota limit definitions and operational-quota-gated weekly raw/USD siblings
// (ptone/scion#13114, #13116) from the canonical spec table. All default to 0
// (unlimited). Invoked when tokenomics.token_budgets and
// tokenomics.operational_quotas are both enabled; pricing-gated weekly USD
// siblings are seeded only when includePricing is true.
func seedOperationalQuotaLimitDefinitions(ctx context.Context, s store.Store, includePricing bool) {
	for _, spec := range store.AllUsageBudgetLimitSpecs() {
		if !spec.RequiresOperationalQuotas {
			continue
		}
		if spec.RequiresPricing && !includePricing {
			continue
		}
		seedLimitDefinition(ctx, s, spec.Name, spec.ResourceType, spec.Unit, spec.Description, 0)
	}
}

// seedLimitDefinition creates a single system limit definition if it doesn't
// already exist.
func seedLimitDefinition(ctx context.Context, s store.Store, name, resourceType, unit, description string, defaultValue int64) {
	_, err := s.GetLimitDefinitionByName(ctx, name)
	if err == nil {
		return // already exists
	}
	if !errors.Is(err, store.ErrNotFound) {
		slog.Warn("failed to check for existing limit definition", "name", name, "error", err)
		return
	}
	ld := &store.LimitDefinition{
		Name:         name,
		ResourceType: resourceType,
		Unit:         unit,
		Description:  description,
		DefaultValue: defaultValue,
		System:       true,
	}
	if _, err := s.CreateLimitDefinition(ctx, ld); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return // Another instance already seeded this — expected in multi-node
		}
		slog.Warn("failed to seed limit definition", "name", name, "error", err)
		return
	}
	slog.Info("seeded limit definition", "name", name, "resource_type", resourceType)
}

// CleanupRedundantHubMemberBindings removes system-created direct user→hub-member
// role bindings that are redundant with the canonical Hub Members group membership.
//
// Safety invariants:
//  1. Before deleting anything, verifies the canonical Hub Members group has at
//     least one currently active group-principal hub-member role binding (exact
//     canonical role definition ID, principalType=group, principalId=group.ID,
//     scopeType=system, scopeId="", NotBefore absent or ≤ now, ExpiresAt absent
//     or > now). If this binding is missing, inactive, or lookup fails, cleanup
//     deletes nothing and returns an error (fail-closed).
//  2. Only deletes direct bindings that match ALL of: hub-member role definition,
//     principalType=user, scopeType=system, scopeID="", CreatedBy is an exact
//     trusted sentinel ("system-backfill" or "system-reconcile"), and both
//     NotBefore and ExpiresAt are absent (unconditional legacy duplicates only).
//     Time-windowed (scheduled or expiring) bindings are semantically distinct
//     and are preserved.
//  3. All validation and deletes execute in a single WithTx transaction. A delete
//     failure rolls back all deletes atomically — no partial cleanup is committed.
//
// This function is idempotent and safe to run on every startup.
func CleanupRedundantHubMemberBindings(ctx context.Context, s store.Store) error {
	group, err := s.GetGroupBySlug(ctx, "hub-members")
	if err != nil {
		// Group doesn't exist yet — nothing to clean up.
		slog.Debug("hub-members group not found, skipping redundant binding cleanup", "error", err)
		return nil
	}

	hubMemberRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	if err != nil {
		slog.Debug("hub-member role definition not found, skipping cleanup", "error", err)
		return nil
	}

	// C1: Verify the canonical group-principal hub-member binding exists and is
	// currently active before deleting any direct bindings. Without this check,
	// cleanup could strip users of their only effective hub-member grant.
	groupBindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, group.ID)
	if err != nil {
		return fmt.Errorf("verify canonical group binding: list group bindings: %w", err)
	}
	now := time.Now()
	var hasActiveCanonicalBinding bool
	for _, gb := range groupBindings {
		if gb.RoleDefinitionID != hubMemberRD.ID {
			continue
		}
		if gb.PrincipalType != store.RoleBindingPrincipalGroup {
			continue
		}
		if gb.PrincipalID != group.ID {
			continue
		}
		if gb.ScopeType != store.RoleScopeSystem {
			continue
		}
		if gb.ScopeID != "" {
			continue
		}
		// Time-window check: binding must be currently active.
		if gb.NotBefore != nil && gb.NotBefore.After(now) {
			continue // scheduled, not yet active
		}
		if gb.ExpiresAt != nil && !gb.ExpiresAt.After(now) {
			continue // expired
		}
		hasActiveCanonicalBinding = true
		break
	}
	if !hasActiveCanonicalBinding {
		slog.Error("hub-members group lacks an active canonical hub-member binding; skipping cleanup to prevent privilege loss",
			"group_id", group.ID, "role_definition_id", hubMemberRD.ID)
		return fmt.Errorf("hub-members group has no active canonical hub-member binding: cleanup aborted to prevent privilege loss")
	}

	members, err := s.GetGroupMembers(ctx, group.ID)
	if err != nil {
		return fmt.Errorf("list hub-members group members: %w", err)
	}

	// Collect all binding IDs to delete, then execute inside a single
	// transaction so that a failure mid-cleanup rolls back all deletes.
	type deleteTarget struct {
		bindingID string
		userID    string
	}
	var targets []deleteTarget

	for _, m := range members {
		if m.MemberType != store.GroupMemberTypeUser {
			continue
		}

		bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, m.MemberID)
		if err != nil {
			return fmt.Errorf("list bindings for user %s during cleanup: %w", m.MemberID, err)
		}

		for _, rb := range bindings {
			// Only delete direct user→hub-member, system-scope bindings
			// that were created by the system (backfill or reconcile sentinels).
			if rb.RoleDefinitionID != hubMemberRD.ID {
				continue
			}
			if rb.ScopeType != store.RoleScopeSystem {
				continue
			}
			// R1: Require empty ScopeID — a corrupt or future binding with
			// a non-empty ScopeID is semantically distinct and must be preserved.
			if rb.ScopeID != "" {
				continue
			}
			if rb.PrincipalType != store.RoleBindingPrincipalUser {
				continue
			}
			if !store.IsSystemCreatedBinding(rb.CreatedBy) {
				continue // preserve admin-created direct bindings
			}
			// Preserve time-windowed direct bindings (scheduled or expiring) —
			// these are semantically distinct from unconditional legacy duplicates.
			if rb.NotBefore != nil || rb.ExpiresAt != nil {
				continue
			}

			targets = append(targets, deleteTarget{bindingID: rb.ID, userID: m.MemberID})
		}
	}

	if len(targets) == 0 {
		return nil
	}

	// Execute all deletes in a single transaction for atomicity.
	err = s.WithTx(ctx, func(tx store.Store) error {
		for _, t := range targets {
			if err := tx.DeleteRoleBinding(ctx, t.bindingID); err != nil {
				return fmt.Errorf("delete redundant hub-member binding %s for user %s: %w",
					t.bindingID, t.userID, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("transactional cleanup of redundant hub-member bindings: %w", err)
	}

	slog.Info("cleaned up redundant direct hub-member bindings", "deleted", len(targets))
	return nil
}

// ensureHubMembershipTx idempotently adds the given user to the canonical
// Hub Members group using the provided store (which may be a transaction).
// This is the single implementation of hub-members membership grants.
// Returns an error if the group cannot be found (fail-closed).
func ensureHubMembershipTx(ctx context.Context, tx store.Store, userID string) error {
	group, err := tx.GetGroupBySlug(ctx, hubMembersSlug)
	if err != nil {
		return fmt.Errorf("hub-members group lookup: %w", err)
	}

	err = tx.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    group.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   userID,
		Role:       store.GroupMemberRoleMember,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return fmt.Errorf("add user to hub-members group: %w", err)
	}
	return nil
}

// removeHubMembershipTx removes the given user from the canonical Hub Members
// group using the provided store (which may be a transaction). This is the
// counterpart to ensureHubMembershipTx, used when a user's role changes to
// viewer so they no longer carry hub-member permissions.
// A missing group or membership is not an error (idempotent).
func removeHubMembershipTx(ctx context.Context, tx store.Store, userID string) error {
	group, err := tx.GetGroupBySlug(ctx, hubMembersSlug)
	if err != nil {
		// Group doesn't exist yet — nothing to remove.
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("hub-members group lookup: %w", err)
	}

	err = tx.RemoveGroupMember(ctx, group.ID, store.GroupMemberTypeUser, userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("remove user from hub-members group: %w", err)
	}
	if err == nil {
		// A hub-scope change: re-evaluate the user's project standing in
		// the caller's transaction (ptone/scion#3433).
		if err := enqueueMembershipLossTx(ctx, tx, userID, "", store.MembershipLossTriggerSystemScopeChange, auditActorFromContext(ctx)); err != nil {
			return err
		}
	}
	return nil
}

// syncHubRoleGrants makes the hub-level grants for a user match their hub
// role (User.Role). It is the single place that reconciles the hub-members
// group membership and the system-scoped hub-viewer role binding with the
// role, and is idempotent. Call it after (or in the same transaction as)
// persisting User.Role. st may be a transaction store.
//
//	member → ensure hub-members membership; delete hub-viewer binding(s).
//	viewer → remove hub-members membership; ensure an unconditional hub-viewer binding.
//	admin  → delete hub-viewer binding(s); hub-members membership is left as-is.
//
// Custom default user roles (server.auth.default_user_role) are bound directly
// to the hub-members group, so member users inherit them via group membership
// without per-user sentinel bindings.
//
// The super-admin binding is NOT handled here; the existing super-admin
// ensure/delete paths own it. createdBy records provenance on a newly created
// hub-viewer binding (store.AdminAPICreatedBy for the admin API,
// store.SystemReconcileCreatedBy for login paths).
//
// Any other role value is an error. Errors are returned to the caller, which
// decides whether to fail closed (transactions) or log and continue (login).
func syncHubRoleGrants(ctx context.Context, st store.Store, userID, role, createdBy string) error {
	switch role {
	case store.UserRoleMember:
		if err := ensureHubMembershipTx(ctx, st, userID); err != nil {
			return err
		}
		return deleteHubViewerBindingsTx(ctx, st, userID)
	case store.UserRoleViewer:
		if err := removeHubMembershipTx(ctx, st, userID); err != nil {
			return err
		}
		return ensureHubViewerBindingTx(ctx, st, userID, createdBy)
	case store.UserRoleAdmin:
		return deleteHubViewerBindingsTx(ctx, st, userID)
	default:
		return fmt.Errorf("sync hub role grants: unsupported role %q", role)
	}
}

// applyDefaultUserRoleGrants applies the hub-level membership/grants on initial
// user creation, invited-user activation, or admin demotion.
//
// Custom default user roles live on the canonical hub-members group binding, so
// this function manages only group membership / built-in viewer bindings:
//   - admin  → syncHubRoleGrants(admin)
//   - viewer → syncHubRoleGrants(viewer) (removed from hub-members; hub-viewer binding)
//   - member → syncHubRoleGrants(member) (added to hub-members; inherits whatever role
//     is bound to hub-members, whether hub-member or a configured custom role)
func applyDefaultUserRoleGrants(ctx context.Context, st store.Store, userID, userRole, defaultRole string, _ bool) error {
	targetRole := userRole
	if targetRole != store.UserRoleAdmin && targetRole != store.UserRoleMember && targetRole != store.UserRoleViewer {
		targetRole = normalizedDefaultRole(defaultRole)
	}
	return syncHubRoleGrants(ctx, st, userID, targetRole, store.SystemReconcileCreatedBy)
}

// hubViewerBindingsForUser returns the user's system-scoped hub-viewer role
// bindings in every lifecycle state, and whether one of them is
// unconditional (no NotBefore and no ExpiresAt).
func hubViewerBindingsForUser(ctx context.Context, st store.Store, userID string) (*store.RoleDefinition, []*store.RoleBinding, bool, error) {
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
	if err != nil {
		return nil, nil, false, fmt.Errorf("hub-viewer role definition lookup: %w", err)
	}
	if rd == nil {
		return nil, nil, false, fmt.Errorf("hub-viewer role definition not found")
	}
	bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return nil, nil, false, fmt.Errorf("list role bindings for user: %w", err)
	}
	var matched []*store.RoleBinding
	unconditional := false
	for _, b := range bindings {
		if b.ScopeType != store.RoleScopeSystem || b.RoleDefinitionID != rd.ID {
			continue
		}
		matched = append(matched, b)
		if b.NotBefore == nil && b.ExpiresAt == nil {
			unconditional = true
		}
	}
	return rd, matched, unconditional, nil
}

// ensureHubViewerBindingTx ensures the user has an unconditional
// system-scoped hub-viewer role binding. The viewer role is permanent, so the
// grant is too: a time-limited binding (expired, scheduled, or active with a
// future ExpiresAt) does not satisfy it and is replaced. The replacement is
// delete-then-create because the (role, principal, scope) tuple is unique
// regardless of lifecycle.
func ensureHubViewerBindingTx(ctx context.Context, st store.Store, userID, createdBy string) error {
	rd, existing, unconditional, err := hubViewerBindingsForUser(ctx, st, userID)
	if err != nil {
		return err
	}
	if unconditional {
		return nil
	}
	for _, b := range existing {
		if err := st.DeleteRoleBinding(ctx, b.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("delete time-limited hub-viewer binding %s: %w", b.ID, err)
		}
	}
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        createdBy,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return fmt.Errorf("create hub-viewer binding: %w", err)
	}
	return nil
}

// deleteHubViewerBindingsTx removes all system-scoped hub-viewer role
// bindings for the user (any lifecycle state). Idempotent.
func deleteHubViewerBindingsTx(ctx context.Context, st store.Store, userID string) error {
	_, existing, _, err := hubViewerBindingsForUser(ctx, st, userID)
	if err != nil {
		return err
	}
	for _, b := range existing {
		if err := st.DeleteRoleBinding(ctx, b.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("delete hub-viewer binding %s: %w", b.ID, err)
		}
	}
	return nil
}
