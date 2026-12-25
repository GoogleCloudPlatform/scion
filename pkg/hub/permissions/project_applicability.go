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

// ProjectTargetApplicability is a hand-reviewed disposition per canonical
// permission ID: can exercising this permission ever apply to an EXISTING
// project target (as opposed to a hub-level collection action, or a
// global/hub-catalog action that happens to share a resource type with
// project-scoped resources — project.create and skill.create_global are
// both reviewed false here despite Resource == "project"/"skill")?
//
// A true entry means "can apply," not "every use of this ID has a project
// target" — the actual target/action check for one specific request remains
// Decide's job, unchanged by this table.
//
// This is a SEPARATE, independently hand-reviewed table from
// PermissionAllowedBoundaries (below) and is not derived from
// Permission.Resource/Action or from any heuristic classification of
// resource types: two permissions on the same resource type can have
// different dispositions (project.create vs project.read), so no
// resource-type-level shortcut is safe. Every permissions.Registry entry
// must have an explicit entry here — an unreviewed ID is a bug, not a
// default answer either way (see AppliesToExistingProjectTarget).
var ProjectTargetApplicability = map[string]bool{
	// agent.* — every action targets an agent inside an existing project.
	"agent.create": true, "agent.read": true, "agent.list": true, "agent.update": true,
	"agent.delete": true, "agent.attach": true, "agent.lifecycle": true,
	"agent.port_access": true, "agent.stop_all": true, "agent.message": true,
	"agent.set_message_mode": true, "agent.grant_hub_mode": true,
	"agent.status_update": true, "agent.log_append": true, "agent.notify": true,
	"agent.token_refresh": true, "agent.port_forward": true, "agent.identity_token": true,
	// agent.delegation.* — issuance and exchange target an existing agent
	// in its project (.design/agent-delegation.md §18.5).
	"agent.delegation.create": true, "agent.delegation.exchange": true,
	// Grant management is held on a project for grants bounded to it.
	"agent.delegation.revoke": true, "agent.delegation.credential.revoke": true,
	"agent.delegation.list": true, "agent.delegation.read": true,
	"agent.delegation.revoke_all": true,

	// project.* — read/update/delete/manage/set_messaging_policy target an
	// existing project; create/register/clone/list are hub-level collection
	// actions (create: no project exists yet). register and clone are false:
	// their creation half is project.create on hub collection evidence, and
	// a clone's source half is project.read on the source project. list is
	// a collection list.
	"project.create": false, "project.read": true, "project.update": true,
	"project.delete": true, "project.manage": true, "project.register": false,
	"project.set_messaging_policy": true, "project.clone": false, "project.export": false, "project.import": false, "project.list": false,
	"project.manage_message_policies": true, "project.read_message_policies": true, "project.test_message_policies": true,
	"project.manage_system_one_instances": true,
	"system_one.evaluate":                 true,
	"project.manage_visitors":             true, "project.manage_pre_start_hooks": true,
	// project.chat_post targets an existing project's chat threads.
	"project.chat_post": true,
	// project.trajectory.read targets an existing project's raw trajectory segments.
	"project.trajectory.read": true,
	// project.trajectory.force_delete overrides custody hold on an existing project's agent delete.
	"project.trajectory.force_delete": true,

	// skill.* — create/read/update/delete/list can target a project-scoped
	// skill; *_global and register are explicitly hub-catalog actions.
	"skill.create": true, "skill.create_global": false, "skill.read": true,
	"skill.update": true, "skill.update_global": false,
	"skill.delete": true, "skill.delete_global": false,
	"skill.list": true, "skill.register": false,

	// template.* — create/read/update/delete/list can target a project-scoped
	// template; *_global are explicitly hub-catalog actions.
	// harness_config.* — no *_global counterpart registered today;
	// project/user-scoped, reviewed true (ScopeKind still governs
	// ResolveTargetScope's actual per-instance classification).
	"template.create": true, "template.create_global": false, "template.read": true,
	"template.update": true, "template.update_global": false,
	"template.delete": true, "template.delete_global": false,
	"template.list":         true,
	"harness_config.create": true, "harness_config.read": true, "harness_config.update": true,
	"harness_config.delete": true, "harness_config.list": true,

	// group.* — create/list always authorize against a parentless collection
	// Resource (createGroup uses Resource{Type:"group"} with no ParentID;
	// project_agents groups are auto-created internally with no Decide call
	// at all) and are reviewed false. read/update/delete/addMember/
	// removeMember are reviewed true: groupResource (authz_capabilities.go) sets
	// ParentType="project" for project_agents groups, and BOTH real
	// enforcement (updateGroup/deleteGroup/addGroupMember/removeGroupMember
	// each call s.authorize against that exact resource) AND capability
	// computation (getGroup/listGroups call ComputeCapabilities[Batch]
	// against it, which evaluates every ResourceActions["group"] entry —
	// read/update/delete/addMember/removeMember) run Decide against that
	// project-parented target today; this table records that existing Decide
	// behavior as admission metadata rather than granting anything new.
	"group.create": false, "group.read": true, "group.update": true, "group.delete": true,
	"group.list": false, "group.addMember": true, "group.removeMember": true,

	// user.* — hub-wide.
	"user.read": false, "user.update": false, "user.invite": false, "user.suspend": false,
	"user.promote": false, "user.merge": false, "user.delete": false, "user.list": false,

	// policy.* — hub-wide.
	"policy.create": false, "policy.read": false, "policy.update": false,
	"policy.delete": false, "policy.list": false,

	// broker.* — user-owned hub resource, not project-contained.
	"broker.create": false, "broker.read": false, "broker.update": false,
	"broker.delete": false, "broker.list": false, "broker.dispatch": false,
	"broker.auto_provide": false, "broker.manage": false,

	// gcp_service_account.* — create/list/mint are CapabilityScope: create
	// has no existing SA yet, list is the hub collection view, and mint (a
	// CapabilityScope action) is never evaluated per-instance — all three
	// stay reviewed false. read/delete/verify/assign are CapabilityResource:
	// each authorizes against the EXISTING service account
	// (gcpServiceAccountResource, authz_capabilities.go), whose own
	// ParentType/ParentID is a project scope whenever sa.Scope ==
	// store.ScopeProject. ComputeCapabilities/ComputeCapabilitiesBatch
	// (authz_capabilities.go) evaluate every ResourceActions["gcp_service_account"]
	// entry — read, delete, verify, assign — against that exact
	// project-parented resource today (getGCPServiceAccount,
	// listGCPServiceAccounts, handlers_gcp_identity_scoped.go), so all four
	// are reviewed true — this table records that existing Decide behavior
	// as admission metadata rather than granting anything new. Note that
	// the actual MUTATING enforcement gate for project-scoped SAs
	// (gcpServiceAccountVerdict, handlers_gcp_identity.go) authorizes
	// project-scope management through project.manage instead of these
	// permission IDs directly — the true-here classification reflects the
	// capability-computation Decide call, a real and separate code path,
	// not a claim about which permission the mutating handler itself checks.
	"gcp_service_account.create": false, "gcp_service_account.read": true,
	"gcp_service_account.delete": true, "gcp_service_account.list": false,
	"gcp_service_account.verify": true, "gcp_service_account.mint": false,
	"gcp_service_account.assign": true,

	// hub.* — hub-wide by definition, every entry false.
	"hub.settings.read": false, "hub.settings.update": false, "hub.config.read": false,
	"hub.config.update": false, "hub.maintenance.execute": false, "hub.diagnostics.read": false,
	"hub.health.read": false, "hub.admin_mode.read": false, "hub.admin_mode.update": false,
	"hub.integrations.read": false, "hub.integrations.update": false,
	"hub.lifecycle_hooks.read": false, "hub.lifecycle_hooks.update": false,
	"hub.allow_list.read": false, "hub.allow_list.update": false,
	"hub.project_defaults.read": false, "hub.project_defaults.update": false,
	"hub.messaging.update": false, "hub.experiments.update": false, "hub.auth_reset.execute": false,

	"hub.conduit_grant_keys.execute": false,

	"hub.scheduler.read": false, "hub.scheduler.update": false,
	"hub.federation.read": false, "hub.federation.update": false,
	"hub.teams_manifest.read": false, "hub.teams_manifest.update": false,
	"hub.validate.execute": false, "hub.github_app.read": false, "hub.github_app.update": false,
	"hub.jira.read": false, "hub.jira.update": false,
	"hub.scim.read": false, "hub.scim.update": false,
	"hub.metrics.read": false, "hub.audit.read": false,
	"hub.env_vars.read": false,

	// test_identity.issue — the hub-level test identity collection.
	"test_identity.issue":       false,
	"test_identity.issue_admin": false, "test_identity.issue_super_admin": false,

	// system_one_instance.* — hub-scoped System One provider instances
	// (ptone/scion#8044); never project-scoped.
	"system_one_instance.read":    false,
	"system_one_instance.create":  false,
	"system_one_instance.update":  false,
	"system_one_instance.delete":  false,
	"system_one_instance.execute": false,

	// quota.* — every live check (the quota route guard, handlers_quota.go
	// and broker_settings_handlers.go) authorizes against the hub-scoped
	// quota target hubScopedResource("quota", "hub"), matching this family's
	// own CollectionTargetClasses (HubResource for all four). False: no
	// project target exists for these permissions.
	"quota.read": false, "quota.create": false, "quota.update": false, "quota.delete": false,

	// role.* — role DEFINITIONS are hub-wide, never project-scoped.
	"role.read": false, "role.create": false, "role.update": false, "role.delete": false,
	// role_binding.* — a binding's SCOPE can be a project; reviewed true
	// (do not blanket this resource type as hub-only merely because some
	// bindings are system-scoped).
	"role_binding.read": true, "role_binding.create": true, "role_binding.delete": true,

	// access_constraint.* — a constraint's scope can be a project; reviewed
	// true for the same reason as role_binding.
	"access_constraint.admin": true, "access_constraint.read": true,

	// artifact.* — every artifact is homed in a project, and the hub's
	// artifacts.Host checks each permission against that project
	// (Resource{Type: artifact, ParentType: project}).
	"artifact.read": true, "artifact.create": true, "artifact.update": true,
	"artifact.delete": true, "artifact.manage": true, "artifact.steward": true,
	"artifact.request_review": true,
	"artifact.app.publish":    true, "artifact.app.invoke": true, "artifact.app.respond": true,

	// scheduled_event.* — always scoped to a project.
	"scheduled_event.read": true, "scheduled_event.list": true, "scheduled_event.create": true,
	"scheduled_event.delete": true, "scheduled_event.update": true,

	// github_trigger.* — always scoped to an existing project.
	"github_trigger.comment": true, "github_trigger.configure": true,
	"trigger.react_as_agent": true,
	"trigger.chat_manage":    true,

	// trigger.* and webhook_endpoint.* — always scoped to a project.
	"trigger.read": true, "trigger.list": true, "trigger.create": true,
	"trigger.delete": true, "trigger.update": true,
	"webhook_endpoint.read": true, "webhook_endpoint.list": true,
	"webhook_endpoint.create": true, "webhook_endpoint.update": true,
	"webhook_endpoint.send": true, "webhook_endpoint.delete": true,

	// rule.author_direct — project-scoped direct rule authoring for agents (ptone/scion#10464).
	"rule.author_direct": true,

	"project.secret_read": true,

	// Material delivery and runtime-use permissions (ptone/scion#2129): every
	// one of them can apply to an existing project target (a project-scope
	// secret/env var/skill, or a project-parented GCP service account).
	"secret.deliver": true, "env_var.deliver": true, "skill_injection.deliver": true,
	"secret.use": true, "gcp_service_account.use": true,

	// Self-scoped permissions (TargetClassKindSelf) target the holder's own
	// records, never an existing project, so no project role binding or
	// system authority proof admits them.
	"inbox.read": false, "inbox.write": false, "user_skill_injection.update": false,
	"federation_token.mint": false,
}

// AppliesToExistingProjectTarget reports the reviewed disposition for
// permissionID. reviewed is false when permissionID has no entry — callers
// (e.g. hub.SystemAuthorityProof, hub.hasAnyProjectBinding) must treat that
// as "not established," never "true because unreviewed."
func AppliesToExistingProjectTarget(permissionID string) (applies bool, reviewed bool) {
	v, ok := ProjectTargetApplicability[permissionID]
	return v, ok
}

// PermissionAllowedBoundaries is a SEPARATE hand-reviewed table: which
// boundary kinds may select this permission's UAT scope at MINT time.
// Covers every permission with a non-empty Permission.UATScope today (that
// is the current universe of selectors) — a drift test requires an entry
// for every such Registry row — plus a small, explicit allowlist of
// permissions pre-reviewed ahead of their UATScope landing (see
// permissionAllowedBoundariesPreReviewedWithoutUATScope in registry_test.go,
// e.g. broker.create); a stale-key test rejects any other key.
//
// "Hub-only" families (group/user/policy/broker/gcp_service_account except
// assign) get []BoundaryKind{BoundaryKindHub}; everything else reviewed
// gets both Project and Hub, since hub scope is a strict superset of
// project use ("hub scope includes cross-project use") and restricting an
// ordinary project-contained permission to Hub-only would be a new,
// unrequested UX restriction that A.1 is not authorized to introduce.
var PermissionAllowedBoundaries = map[string][]BoundaryKind{
	"agent.create": {BoundaryKindProject, BoundaryKindHub}, "agent.read": {BoundaryKindProject, BoundaryKindHub},
	"agent.list": {BoundaryKindProject, BoundaryKindHub}, "agent.delete": {BoundaryKindProject, BoundaryKindHub},
	"agent.attach": {BoundaryKindProject, BoundaryKindHub}, "agent.lifecycle": {BoundaryKindProject, BoundaryKindHub},
	"agent.port_access": {BoundaryKindProject, BoundaryKindHub}, "agent.message": {BoundaryKindProject, BoundaryKindHub},
	"agent.update": {BoundaryKindProject, BoundaryKindHub}, "agent.stop_all": {BoundaryKindProject, BoundaryKindHub}, "agent.set_message_mode": {BoundaryKindProject, BoundaryKindHub},
	"project.read": {BoundaryKindProject, BoundaryKindHub}, "project.update": {BoundaryKindProject, BoundaryKindHub},
	"project.manage": {BoundaryKindProject, BoundaryKindHub}, "project.clone": {BoundaryKindProject, BoundaryKindHub}, "project.export": {BoundaryKindProject, BoundaryKindHub}, "project.import": {BoundaryKindHub}, "project.set_messaging_policy": {BoundaryKindProject, BoundaryKindHub},
	"project.manage_message_policies": {BoundaryKindProject, BoundaryKindHub}, "project.read_message_policies": {BoundaryKindProject, BoundaryKindHub}, "project.test_message_policies": {BoundaryKindProject, BoundaryKindHub},
	"project.manage_system_one_instances": {BoundaryKindProject, BoundaryKindHub},
	"system_one.evaluate":                 {BoundaryKindProject, BoundaryKindHub},
	// project.chat_post's selector targets an existing project, like
	// project.set_messaging_policy.
	"project.chat_post": {BoundaryKindProject, BoundaryKindHub},
	// project.trajectory.read targets an existing project's trajectories.
	"project.trajectory.read": {BoundaryKindProject, BoundaryKindHub},
	// project.list's selector lists projects on either boundary; a project
	// token lists only its boundary project.
	"project.list": {BoundaryKindProject, BoundaryKindHub},
	// project.create provisions a project at the hub; a project boundary
	// never covers a project that does not exist yet.
	"project.create": {BoundaryKindHub},
	// project.secret_read is deliberately project-only (departing from the
	// usual {Project, Hub}): hub-boundary mint eligibility passes on
	// HasAnyProjectBinding, so a hub token carrying project:secret_read would
	// delegate secret-read authority into every project where the issuer is
	// owner/admin. Keeping it project-only limits the blast radius to one
	// project per token; widening to {Project, Hub} later is additive,
	// whereas narrowing later would strand existing hub tokens.
	"project.secret_read": {BoundaryKindProject},

	"skill.create": {BoundaryKindProject, BoundaryKindHub}, "skill.read": {BoundaryKindProject, BoundaryKindHub},
	"skill.update": {BoundaryKindProject, BoundaryKindHub}, "skill.delete": {BoundaryKindProject, BoundaryKindHub},
	"skill.list": {BoundaryKindProject, BoundaryKindHub}, "skill.register": {BoundaryKindHub},
	"skill.create_global": {BoundaryKindHub}, "skill.update_global": {BoundaryKindHub}, "skill.delete_global": {BoundaryKindHub},
	"artifact.read": {BoundaryKindProject, BoundaryKindHub}, "artifact.create": {BoundaryKindProject, BoundaryKindHub},
	"artifact.update": {BoundaryKindProject, BoundaryKindHub}, "artifact.delete": {BoundaryKindProject, BoundaryKindHub},
	"artifact.manage": {BoundaryKindProject, BoundaryKindHub}, "artifact.steward": {BoundaryKindProject, BoundaryKindHub},
	"artifact.request_review": {BoundaryKindProject, BoundaryKindHub},
	"artifact.app.publish":    {BoundaryKindProject, BoundaryKindHub},
	"artifact.app.invoke":     {BoundaryKindProject, BoundaryKindHub},
	"artifact.app.respond":    {BoundaryKindProject, BoundaryKindHub},
	"template.create":         {BoundaryKindProject, BoundaryKindHub}, "template.read": {BoundaryKindProject, BoundaryKindHub},
	"template.update": {BoundaryKindProject, BoundaryKindHub}, "template.delete": {BoundaryKindProject, BoundaryKindHub},
	"template.list":          {BoundaryKindProject, BoundaryKindHub},
	"template.create_global": {BoundaryKindHub}, "template.update_global": {BoundaryKindHub}, "template.delete_global": {BoundaryKindHub},
	"harness_config.create": {BoundaryKindProject, BoundaryKindHub}, "harness_config.read": {BoundaryKindProject, BoundaryKindHub},
	"harness_config.update": {BoundaryKindProject, BoundaryKindHub}, "harness_config.delete": {BoundaryKindProject, BoundaryKindHub},
	"harness_config.list": {BoundaryKindProject, BoundaryKindHub},
	"group.create":        {BoundaryKindHub}, "group.read": {BoundaryKindHub}, "group.update": {BoundaryKindHub},
	"group.delete": {BoundaryKindHub}, "group.list": {BoundaryKindHub}, "group.addMember": {BoundaryKindHub},
	"group.removeMember": {BoundaryKindHub},
	"user.read":          {BoundaryKindHub}, "user.invite": {BoundaryKindHub}, "user.list": {BoundaryKindHub},
	"user.update": {BoundaryKindHub}, "user.suspend": {BoundaryKindHub},
	"user.promote": {BoundaryKindHub}, "user.delete": {BoundaryKindHub},
	"broker.read": {BoundaryKindHub}, "broker.list": {BoundaryKindHub},
	"gcp_service_account.read": {BoundaryKindHub}, "gcp_service_account.list": {BoundaryKindHub},
	"gcp_service_account.verify": {BoundaryKindHub}, "gcp_service_account.assign": {BoundaryKindProject, BoundaryKindHub},

	// broker.create's selector "broker:create" is hub-only: a broker is a
	// hub-level resource.
	"broker.create": {BoundaryKindHub},

	// Role definition, role binding and access constraint reads are
	// hub-only: a token reads them through the hub-level admin routes,
	// which list every scope's records.
	"role.read": {BoundaryKindHub}, "role_binding.read": {BoundaryKindHub},
	"access_constraint.read": {BoundaryKindHub},
	// Role definition, role binding and access constraint administration
	// is hub-only: the definitions, bindings and constraints are written
	// through the hub-level admin routes.
	"role.create": {BoundaryKindHub}, "role.update": {BoundaryKindHub}, "role.delete": {BoundaryKindHub},
	"role_binding.create": {BoundaryKindHub}, "role_binding.delete": {BoundaryKindHub},
	"access_constraint.admin": {BoundaryKindHub},

	// Self-scoped permissions. inbox.* may be selected on either boundary;
	// a project token sees only its boundary project's records.
	// user_skill_injection.update is hub-only, because a user's injected
	// skills reach agents in every project.
	"inbox.read": {BoundaryKindProject, BoundaryKindHub}, "inbox.write": {BoundaryKindProject, BoundaryKindHub},
	"user_skill_injection.update": {BoundaryKindHub},
	// federation_token.mint is hub-only: the credential it yields names the
	// holder, not a project.
	"federation_token.mint": {BoundaryKindHub},

	// hub.* configuration permissions act on the hub itself, so their
	// selectors are hub-only.
	"hub.config.read": {BoundaryKindHub}, "hub.config.update": {BoundaryKindHub},
	"hub.project_defaults.read": {BoundaryKindHub}, "hub.project_defaults.update": {BoundaryKindHub},
	"hub.messaging.update": {BoundaryKindHub}, "hub.experiments.update": {BoundaryKindHub},
	"hub.lifecycle_hooks.read": {BoundaryKindHub}, "hub.lifecycle_hooks.update": {BoundaryKindHub},
	"hub.settings.update": {BoundaryKindHub},
	// The allow list (invited users) is a hub-wide record, so its
	// selectors are hub-only.
	"hub.allow_list.read": {BoundaryKindHub}, "hub.allow_list.update": {BoundaryKindHub},

	// scheduled_event.* act on one project's schedules: reads, cancellation,
	// authoring, update, pause and resume.
	"scheduled_event.read": {BoundaryKindProject, BoundaryKindHub}, "scheduled_event.list": {BoundaryKindProject, BoundaryKindHub},
	"scheduled_event.update": {BoundaryKindProject, BoundaryKindHub}, "scheduled_event.delete": {BoundaryKindProject, BoundaryKindHub},
	"scheduled_event.create": {BoundaryKindProject, BoundaryKindHub},

	// github_trigger.* act on one project's GitHub App trigger actions and
	// source settings.
	"github_trigger.comment": {BoundaryKindProject, BoundaryKindHub}, "github_trigger.configure": {BoundaryKindProject, BoundaryKindHub},
	"trigger.react_as_agent": {BoundaryKindProject, BoundaryKindHub},
	"trigger.chat_manage":    {BoundaryKindProject, BoundaryKindHub},

	// trigger.* and webhook_endpoint.* act on one project's triggers and
	// webhook endpoints.
	"trigger.read": {BoundaryKindProject, BoundaryKindHub}, "trigger.list": {BoundaryKindProject, BoundaryKindHub},
	"trigger.update": {BoundaryKindProject, BoundaryKindHub}, "trigger.delete": {BoundaryKindProject, BoundaryKindHub},
	"trigger.create":        {BoundaryKindProject, BoundaryKindHub},
	"webhook_endpoint.read": {BoundaryKindProject, BoundaryKindHub}, "webhook_endpoint.list": {BoundaryKindProject, BoundaryKindHub},
	"webhook_endpoint.create": {BoundaryKindProject, BoundaryKindHub}, "webhook_endpoint.update": {BoundaryKindProject, BoundaryKindHub},
	"webhook_endpoint.send": {BoundaryKindProject, BoundaryKindHub}, "webhook_endpoint.delete": {BoundaryKindProject, BoundaryKindHub},

	// hub.* integration and observability permissions act on the hub
	// itself, so their selectors are hub-only.
	"hub.scheduler.read": {BoundaryKindHub}, "hub.health.read": {BoundaryKindHub},
	"hub.validate.execute": {BoundaryKindHub}, "hub.metrics.read": {BoundaryKindHub},
	"test_identity.issue":       {BoundaryKindHub},
	"test_identity.issue_admin": {BoundaryKindHub}, "test_identity.issue_super_admin": {BoundaryKindHub},
	"hub.integrations.read": {BoundaryKindHub}, "hub.integrations.update": {BoundaryKindHub},
	"hub.teams_manifest.read": {BoundaryKindHub}, "hub.diagnostics.read": {BoundaryKindHub},
	"hub.github_app.read": {BoundaryKindHub}, "hub.github_app.update": {BoundaryKindHub},
	"hub.jira.read":  {BoundaryKindHub},
	"hub.scim.read":  {BoundaryKindHub},
	"hub.audit.read": {BoundaryKindHub},

	// quota.* administer hub-wide limits, entitlements and usage, so their
	// selectors are hub-only.
	"quota.read": {BoundaryKindHub}, "quota.create": {BoundaryKindHub},
	"quota.update": {BoundaryKindHub}, "quota.delete": {BoundaryKindHub},
}

// SelectorAllowedBoundaries returns the reviewed boundary kinds for a single
// permission ID's own selector. Unreviewed (not present) returns
// reviewed=false; callers must fail closed (the selector cannot be
// resolved), never assume a default.
func SelectorAllowedBoundaries(permissionID string) (kinds []BoundaryKind, reviewed bool) {
	k, ok := PermissionAllowedBoundaries[permissionID]
	return k, ok
}

// ValidBoundary is the single shared rule for whether a (kind, projectID)
// combination is a well-formed token boundary: a project boundary requires
// a non-empty project ID, a hub boundary requires an empty one, and any
// other kind is invalid. It lives here (not in pkg/hub) so pkg/store's
// boundary-column validation can call the exact same rule pkg/hub's
// TokenBoundary.Valid() calls — pkg/store cannot import pkg/hub, but both
// layers must agree, pinned by a shared table test.
func ValidBoundary(kind BoundaryKind, projectID string) bool {
	switch kind {
	case BoundaryKindProject:
		return projectID != ""
	case BoundaryKindHub:
		return projectID == ""
	default:
		return false
	}
}

// TargetClassKind classifies a permission's target for hub-boundary
// MINT-TIME contemplation only (no real target exists yet at mint time).
type TargetClassKind string

const (
	// TargetClassKindProjectScoped represents an ordinary project-contained
	// instance of the permission's resource type (skill/template/
	// harness_config's own project scope-kind, or any other project-
	// applicable resource type with no scope-kind split at all — agent,
	// gcp_service_account.assign's existing-SA project scope).
	TargetClassKindProjectScoped TargetClassKind = "project_scoped"
	// TargetClassKindGlobalCatalog represents the hub-wide (global)
	// catalog instance space, for the resource types that have one
	// (skill/template/harness_config read/list).
	TargetClassKindGlobalCatalog TargetClassKind = "global_catalog"
	// TargetClassKindHubResource represents an ordinary hub-scoped resource
	// with no project-scoped variant at all and no curated hub-wide-catalog
	// carve-out to apply (group, user, broker, gcp_service_account other
	// than assign, and any hub-only collection action such as
	// project.clone/register). applyHubWideScopeFilters passes these
	// resource types through unchanged regardless of class value; this
	// class exists so MintTimeSystemGrant has an explicit, reviewed entry
	// to iterate for these permissions instead of silently having none.
	TargetClassKindHubResource TargetClassKind = "hub_resource"
	// TargetClassKindSelf represents the holder's own records (inbox items,
	// direct messages, user-scope skill injections). They have no project
	// or hub target that a role binding could authorize: a self permission
	// is checked by Server.authorizeSelfScoped against the record's
	// project, and minting its selector requires only an active issuer.
	TargetClassKindSelf TargetClassKind = "self"
)

// SupportedTargetClasses is an explicit, reviewed, per-permission-ID list of
// target classes a permission can legitimately apply to, covering EVERY
// permission with a non-empty Permission.UATScope (the current universe of
// mintable selectors) — including hub-only permissions such as user.invite.
// Used ONLY for hub-boundary mint-time contemplation
// (hub.MintTimeSystemGrant) — NEVER inferred from ProjectTargetApplicability
// or PermissionAllowedBoundaries: a permission can legitimately support
// BOTH a global-catalog and a project-scoped class (skill/template/
// harness_config read/list), and a
// hub-only permission with no entry here must deny rather than silently
// inherit a guessed class — an unreviewed or absent permission ID returns
// nil from SupportedTargetClassesFor, which MintTimeSystemGrant treats as
// "no eligible class, deny." A drift test requires an entry for every
// Registry row with a non-empty UATScope.
var SupportedTargetClasses = map[string][]TargetClassKind{
	// agent.* — no scope-kind split.
	"agent.create": {TargetClassKindProjectScoped}, "agent.read": {TargetClassKindProjectScoped},
	"agent.list": {TargetClassKindProjectScoped}, "agent.delete": {TargetClassKindProjectScoped},
	"agent.attach": {TargetClassKindProjectScoped}, "agent.lifecycle": {TargetClassKindProjectScoped},
	"agent.port_access": {TargetClassKindProjectScoped}, "agent.message": {TargetClassKindProjectScoped},
	"agent.update": {TargetClassKindProjectScoped}, "agent.set_message_mode": {TargetClassKindProjectScoped},
	// agent.stop_all targets a project's agents (project form) or every
	// agent on the hub (hub form, hubScopedResource("agent", "hub")).
	"agent.stop_all": {TargetClassKindProjectScoped, TargetClassKindHubResource},

	// project.* — read/update/manage/set_messaging_policy target an existing
	// project; clone is a hub-level collection action (false in
	// ProjectTargetApplicability) even though it is mintable.
	"project.read": {TargetClassKindProjectScoped}, "project.update": {TargetClassKindProjectScoped},
	"project.manage": {TargetClassKindProjectScoped}, "project.clone": {TargetClassKindHubResource}, "project.export": {TargetClassKindHubResource}, "project.import": {TargetClassKindHubResource}, "project.set_messaging_policy": {TargetClassKindProjectScoped},
	"project.manage_message_policies": {TargetClassKindProjectScoped}, "project.read_message_policies": {TargetClassKindProjectScoped}, "project.test_message_policies": {TargetClassKindProjectScoped},
	"project.manage_system_one_instances": {TargetClassKindProjectScoped},
	"system_one.evaluate":                 {TargetClassKindProjectScoped},
	// project.chat_post targets an existing project's chat threads.
	"project.chat_post": {TargetClassKindProjectScoped},
	// project.trajectory.read targets an existing project's trajectories.
	"project.trajectory.read": {TargetClassKindProjectScoped},
	// project.list is a hub-level collection action (false in
	// ProjectTargetApplicability), so hub-boundary mint needs a system grant.
	"project.list": {TargetClassKindHubResource},
	// project.create is a hub-level collection action: no project exists
	// yet, so hub-boundary mint needs a system grant.
	"project.create": {TargetClassKindHubResource},
	// project.secret_read targets an existing project's secrets.
	"project.secret_read": {TargetClassKindProjectScoped},

	// artifact.* — project-homed, no scope-kind split and no global catalog.
	"artifact.read": {TargetClassKindProjectScoped}, "artifact.create": {TargetClassKindProjectScoped},
	"artifact.update": {TargetClassKindProjectScoped}, "artifact.delete": {TargetClassKindProjectScoped},
	"artifact.manage": {TargetClassKindProjectScoped}, "artifact.steward": {TargetClassKindProjectScoped},
	"artifact.request_review": {TargetClassKindProjectScoped},
	"artifact.app.publish":    {TargetClassKindProjectScoped},
	"artifact.app.invoke":     {TargetClassKindProjectScoped},
	"artifact.app.respond":    {TargetClassKindProjectScoped},

	// skill.* — read/list support both project and global catalog classes;
	// create/update/delete are project-scoped only; register is a hub-level
	// registry action and *_global are hub-level catalog actions.
	"skill.create": {TargetClassKindProjectScoped},
	"skill.read":   {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},
	"skill.update": {TargetClassKindProjectScoped}, "skill.delete": {TargetClassKindProjectScoped},
	"skill.list":          {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},
	"skill.register":      {TargetClassKindHubResource},
	"skill.create_global": {TargetClassKindHubResource},
	"skill.update_global": {TargetClassKindGlobalCatalog},
	"skill.delete_global": {TargetClassKindGlobalCatalog},

	// template.* — read/list support both project and global catalog classes;
	// update/delete are project-scoped only; *_global are hub-level catalog
	// actions. template.create keeps GlobalCatalog alongside ProjectScoped
	// because templateUserScopeResource maps user-scope create to
	// hasGlobalScope, whereas global-scope create uses template.create_global.
	// harness_config.* still uses harness_config.create across every scope.
	"template.create": {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},
	"template.read":   {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},
	"template.update": {TargetClassKindProjectScoped}, "template.delete": {TargetClassKindProjectScoped},
	"template.list":          {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},
	"template.create_global": {TargetClassKindHubResource},
	"template.update_global": {TargetClassKindGlobalCatalog},
	"template.delete_global": {TargetClassKindGlobalCatalog},

	"harness_config.create": {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},
	"harness_config.read":   {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},
	"harness_config.update": {TargetClassKindProjectScoped}, "harness_config.delete": {TargetClassKindProjectScoped},
	"harness_config.list": {TargetClassKindProjectScoped, TargetClassKindGlobalCatalog},

	// group.* — create/list are the hub collection actions (no project-scoped
	// variant reaches Decide, see ProjectTargetApplicability). read/update/
	// delete/addMember/removeMember support BOTH classes: PermissionAllowedBoundaries
	// keeps these Hub-only at MINT time (unchanged, pending a separate mint
	// review per the ruling), but a hub-boundary token's mint-time
	// contemplation must still list ProjectScoped here because
	// SystemAuthorityProof now admits a real project-parented target for
	// these IDs (see ProjectTargetApplicability) — mint and use must read the
	// same per-permission facts.
	"group.create": {TargetClassKindHubResource}, "group.read": {TargetClassKindHubResource, TargetClassKindProjectScoped},
	"group.update": {TargetClassKindHubResource, TargetClassKindProjectScoped}, "group.delete": {TargetClassKindHubResource, TargetClassKindProjectScoped},
	"group.list": {TargetClassKindHubResource}, "group.addMember": {TargetClassKindHubResource, TargetClassKindProjectScoped},
	"group.removeMember": {TargetClassKindHubResource, TargetClassKindProjectScoped},

	// user.* — hub-wide. user.invite is the reviewed super-admin hub-only
	// mint case this table must cover explicitly, not by omission.
	"user.read": {TargetClassKindHubResource}, "user.invite": {TargetClassKindHubResource},
	"user.list": {TargetClassKindHubResource},
	// user.update and user.suspend target the hub-level user record.
	"user.update": {TargetClassKindHubResource}, "user.suspend": {TargetClassKindHubResource},
	// user.promote and user.delete target the hub-level user record.
	"user.promote": {TargetClassKindHubResource}, "user.merge": {TargetClassKindHubResource}, "user.delete": {TargetClassKindHubResource},

	// broker.* — user-owned hub resource.
	"broker.read": {TargetClassKindHubResource}, "broker.list": {TargetClassKindHubResource},

	// gcp_service_account.* — read/verify/assign are all mixed-class: each
	// authorizes against the existing SA (gcpServiceAccountResource), which
	// carries a project scope whenever sa.Scope == store.ScopeProject (see
	// ProjectTargetApplicability). list has no per-instance variant (hub
	// collection view only). gcp_service_account.delete has no UATScope, so
	// it is not a selector and has no entry in this UATScope-only table,
	// even though ProjectTargetApplicability[gcp_service_account.delete] is
	// also true.
	"gcp_service_account.read":   {TargetClassKindHubResource, TargetClassKindProjectScoped},
	"gcp_service_account.list":   {TargetClassKindHubResource},
	"gcp_service_account.verify": {TargetClassKindHubResource, TargetClassKindProjectScoped},
	"gcp_service_account.assign": {TargetClassKindProjectScoped},

	// broker.create targets the hub-level broker collection only.
	"broker.create": {TargetClassKindHubResource},

	// Role definition, role binding and access constraint reads target
	// the hub-level records.
	"role.read": {TargetClassKindHubResource}, "role_binding.read": {TargetClassKindHubResource},
	"access_constraint.read": {TargetClassKindHubResource},
	// Their administration targets the same hub-level records.
	"role.create": {TargetClassKindHubResource}, "role.update": {TargetClassKindHubResource},
	"role.delete":         {TargetClassKindHubResource},
	"role_binding.create": {TargetClassKindHubResource}, "role_binding.delete": {TargetClassKindHubResource},
	"access_constraint.admin": {TargetClassKindHubResource},

	// Self-scoped permissions.
	"inbox.read": {TargetClassKindSelf}, "inbox.write": {TargetClassKindSelf},
	"user_skill_injection.update": {TargetClassKindSelf},
	"federation_token.mint":       {TargetClassKindSelf},

	// hub.* configuration permissions target the hub instance.
	"hub.config.read": {TargetClassKindHubResource}, "hub.config.update": {TargetClassKindHubResource},
	"hub.project_defaults.read": {TargetClassKindHubResource}, "hub.project_defaults.update": {TargetClassKindHubResource},
	"hub.messaging.update": {TargetClassKindHubResource}, "hub.experiments.update": {TargetClassKindHubResource},
	"hub.lifecycle_hooks.read": {TargetClassKindHubResource}, "hub.lifecycle_hooks.update": {TargetClassKindHubResource},
	"hub.settings.update": {TargetClassKindHubResource},
	"hub.allow_list.read": {TargetClassKindHubResource}, "hub.allow_list.update": {TargetClassKindHubResource},

	// scheduled_event.* target a project's schedules.
	"scheduled_event.read": {TargetClassKindProjectScoped}, "scheduled_event.list": {TargetClassKindProjectScoped},
	"scheduled_event.update": {TargetClassKindProjectScoped}, "scheduled_event.delete": {TargetClassKindProjectScoped},
	"scheduled_event.create": {TargetClassKindProjectScoped},

	// github_trigger.* target a project's GitHub trigger actions and source settings.
	"github_trigger.comment": {TargetClassKindProjectScoped}, "github_trigger.configure": {TargetClassKindProjectScoped},
	"trigger.react_as_agent": {TargetClassKindProjectScoped},
	"trigger.chat_manage":    {TargetClassKindProjectScoped},

	// trigger.* and webhook_endpoint.* target a project's triggers and
	// webhook endpoints.
	"trigger.read": {TargetClassKindProjectScoped}, "trigger.list": {TargetClassKindProjectScoped},
	"trigger.update": {TargetClassKindProjectScoped}, "trigger.delete": {TargetClassKindProjectScoped},
	"trigger.create":        {TargetClassKindProjectScoped},
	"webhook_endpoint.read": {TargetClassKindProjectScoped}, "webhook_endpoint.list": {TargetClassKindProjectScoped},
	"webhook_endpoint.create": {TargetClassKindProjectScoped}, "webhook_endpoint.update": {TargetClassKindProjectScoped},
	"webhook_endpoint.send": {TargetClassKindProjectScoped}, "webhook_endpoint.delete": {TargetClassKindProjectScoped},

	// hub.* integration and observability permissions target the hub
	// instance.
	"hub.scheduler.read": {TargetClassKindHubResource}, "hub.health.read": {TargetClassKindHubResource},
	"hub.validate.execute": {TargetClassKindHubResource}, "hub.metrics.read": {TargetClassKindHubResource},
	"test_identity.issue":       {TargetClassKindHubResource},
	"test_identity.issue_admin": {TargetClassKindHubResource}, "test_identity.issue_super_admin": {TargetClassKindHubResource},
	"hub.integrations.read": {TargetClassKindHubResource}, "hub.integrations.update": {TargetClassKindHubResource},
	"hub.teams_manifest.read": {TargetClassKindHubResource}, "hub.diagnostics.read": {TargetClassKindHubResource},
	"hub.github_app.read": {TargetClassKindHubResource}, "hub.github_app.update": {TargetClassKindHubResource},
	"hub.jira.read":  {TargetClassKindHubResource},
	"hub.scim.read":  {TargetClassKindHubResource},
	"hub.audit.read": {TargetClassKindHubResource},

	// quota.* target the hub-wide quota records.
	"quota.read": {TargetClassKindHubResource}, "quota.create": {TargetClassKindHubResource},
	"quota.update": {TargetClassKindHubResource}, "quota.delete": {TargetClassKindHubResource},
}

// SupportedTargetClassesFor returns the reviewed classes for permissionID.
// An unreviewed or absent permission ID returns nil — MintTimeSystemGrant
// treats that as "no eligible class for hub-boundary mint-time
// contemplation," never a guessed default from ProjectTargetApplicability
// or PermissionAllowedBoundaries.
func SupportedTargetClassesFor(permissionID string) []TargetClassKind {
	return SupportedTargetClasses[permissionID]
}

// IsSelfPermission reports whether permissionID's only supported target class
// is TargetClassKindSelf: the permission acts on the holder's own records.
// A permission with no entry is not a self permission.
func IsSelfPermission(permissionID string) bool {
	classes := SupportedTargetClasses[permissionID]
	return len(classes) == 1 && classes[0] == TargetClassKindSelf
}
