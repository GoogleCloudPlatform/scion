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

package authz

import "github.com/GoogleCloudPlatform/scion/pkg/store"

// TestAdminPolicy is the classification of one power for the admin test
// identity kinds.
type TestAdminPolicy string

const (
	TestAdminPolicyAllow TestAdminPolicy = "allow"
	TestAdminPolicyDeny  TestAdminPolicy = "deny"
)

// TestAdminPermissionPolicy classifies every permission registry row.
// Deny covers the initial deny set of the admin tier design (§3.6.1):
// server configuration read and write, federation, the GitHub app, hub
// environment variables and secret values, maintenance, auth reset,
// experiments, test identity issuance, access constraint administration,
// user promotion, and every other runtime-writable configuration or key
// surface. Everything else the roles hold is allow.
var TestAdminPermissionPolicy = map[string]TestAdminPolicy{
	// Agents.
	"agent.create":              TestAdminPolicyAllow,
	"agent.read":                TestAdminPolicyAllow,
	"agent.list":                TestAdminPolicyAllow,
	"agent.update":              TestAdminPolicyAllow,
	"agent.delete":              TestAdminPolicyAllow,
	"agent.attach":              TestAdminPolicyAllow,
	"agent.lifecycle":           TestAdminPolicyAllow,
	"agent.port_access":         TestAdminPolicyAllow,
	"agent.stop_all":            TestAdminPolicyAllow,
	"agent.message":             TestAdminPolicyAllow,
	"agent.set_message_mode":    TestAdminPolicyAllow,
	"agent.grant_hub_mode":      TestAdminPolicyAllow,
	"agent.delegation.create":   TestAdminPolicyAllow,
	"agent.delegation.exchange": TestAdminPolicyAllow,
	// Delegation-grant management (ptone/scion#2131) is deny, like
	// delegation adoption: on the hub these read and revoke any user's
	// grants. A test admin still reads and revokes the grants it issued
	// and those on agents it owns: agentDelegationControlAllowed admits
	// the issuer and the owner from the stored rows before it asks
	// Decide. It may still grant them at project scope
	// (TestAdminGrantableAtProjectScope).
	"agent.delegation.revoke":            TestAdminPolicyDeny,
	"agent.delegation.credential.revoke": TestAdminPolicyDeny,
	"agent.delegation.list":              TestAdminPolicyDeny,
	"agent.delegation.read":              TestAdminPolicyDeny,
	"agent.delegation.revoke_all":        TestAdminPolicyDeny,
	// Agent-principal permissions: only agent credentials use them.
	"agent.status_update":  TestAdminPolicyAllow,
	"agent.log_append":     TestAdminPolicyAllow,
	"agent.notify":         TestAdminPolicyAllow,
	"agent.token_refresh":  TestAdminPolicyAllow,
	"agent.port_forward":   TestAdminPolicyAllow,
	"agent.identity_token": TestAdminPolicyAllow,

	// Projects.
	"project.create":                  TestAdminPolicyAllow,
	"project.read":                    TestAdminPolicyAllow,
	"project.update":                  TestAdminPolicyAllow,
	"project.delete":                  TestAdminPolicyAllow,
	"project.manage":                  TestAdminPolicyAllow,
	"project.register":                TestAdminPolicyAllow,
	"project.set_messaging_policy":    TestAdminPolicyAllow,
	"project.manage_message_policies": TestAdminPolicyAllow,
	"project.read_message_policies":   TestAdminPolicyAllow,
	"project.test_message_policies":   TestAdminPolicyAllow,
	// System One allowlist mutation controls external model egress consent
	// (ptone/scion#8045 D1): deny, consistent with system_one_instance.* and
	// the hub.system_one experiment. Still grantable at project scope
	// (TestAdminGrantableAtProjectScope) so built-in project-owner and
	// project-admin bindings remain assignable by test admins.
	"project.manage_system_one_instances": TestAdminPolicyDeny,
	// system_one.evaluate is a usage permission, not an administrative
	// authority grant (ptone/scion#10138, arch-policy-chain 11ca3baf), held
	// inside built-in project roles (including project-member) and mapped to
	// the agent JWT scope ScopeSystemOneEvaluate. Allow, on four grounds:
	// (1) usage, not authority — holding system_one.evaluate alone cannot
	// enable evaluation or authorise egress; (2) egress also requires both
	// hub-checked experiments (hub.system_one and hub.system_one_evaluate,
	// both deny-classified for test admins) plus the human-only project
	// opt-in (projectSettingSystemOneEvaluation) and instance subset
	// (projectSettingSystemOneEvaluationInstances), whose writes refuse
	// test-admin kinds via projectSystemOneOwnerOrAdminRule; (3) hub-scoped
	// credentials only (D3: project-scoped secrets are never read or spent);
	// (4) hub-class containment — the test admin tier runs only on
	// test-class hubs. Allow also keeps built-in project roles and
	// agent-scope invariants intact without exempting a deny permission on
	// group-member grants.
	// Re-review if: the project opt-in or evaluation instance subset becomes
	// writable by agents or test admins; non-hub-scoped credentials are
	// allowed for standalone evaluation; or standalone evaluation gains a
	// route that skips the project opt-in check.
	"system_one.evaluate": TestAdminPolicyAllow,
	// Pre-start hook writes, held by hub admins only: deny, matching
	// hub.lifecycle_hooks.update. Admin-kind test identities can hold web
	// sessions and must not be able to plant hooks that execute in every
	// agent of a project (and override the hub hook).
	"project.manage_pre_start_hooks": TestAdminPolicyDeny,
	"project.clone":                  TestAdminPolicyAllow,
	"project.export":                 TestAdminPolicyAllow,
	"project.import":                 TestAdminPolicyAllow,
	"project.list":                   TestAdminPolicyAllow,
	// Posting into a project's chat threads, held by the built-in
	// project roles.
	"project.chat_post": TestAdminPolicyAllow,
	// Reading unredacted Track 2 raw trajectory segments (ptone/scion#9250):
	// deny, consistent with tokenomics.trajectory_capture. Still grantable at
	// project scope (TestAdminGrantableAtProjectScope) so built-in
	// project-owner and project-admin roles remain assignable by test admins.
	"project.trajectory.read": TestAdminPolicyDeny,
	// Overriding trajectory capture custody hold via DELETE ?force=true
	// (Tokenomics P6.2, ptone/scion#9254): deny, consistent with
	// project.trajectory.read. Still grantable at project scope
	// (TestAdminGrantableAtProjectScope) so built-in project-owner and
	// project-admin roles remain assignable by test admins.
	"project.trajectory.force_delete": TestAdminPolicyDeny,
	// Visitor access for federated accounts (ptone/scion#4603): deny. A
	// test hub is not federated (A0 gate), like federation.project_visitors.
	// Still grantable at project scope (TestAdminGrantableAtProjectScope):
	// the built-in project-owner and project-admin roles hold it.
	"project.manage_visitors": TestAdminPolicyDeny,
	// project.secret_read is the project secret read gate of the agent
	// material path (material_runtime.go), held inside the built-in
	// project-owner and project-admin roles, and is also exercised by two
	// System One user routes when resolving project-scoped named secret refs
	// (POST /api/v1/admin/system-one/instances/{id}/probe?project= and
	// POST /api/v1/projects/{id}/message-policies[/{policyId}]/test) and
	// exposed via the opt-in project-bounded UAT selector project:secret_read
	// (gated by hub.uat_secret_read_selector). Neither route returns raw
	// secret values. Allow, on three grounds: (1) hub-class containment: the
	// test admin tier runs only on test-class hubs, so the blast radius is
	// that test hub's project secrets; (2) test identities cannot mint UATs
	// (ErrUATTestIdentityDenied); (3) both System One routes already require
	// an active project-owner/project-admin or hub-admin/system-one-execute
	// role. Accepted path: a test admin grants (or holds) project owner/admin,
	// and an agent rooted in that project reads the project's secret values
	// (normal owner semantics). Allow also keeps project roles grantable
	// (CanDelegate refuses a role holding any deny permission). The hub env
	// surface stays deny (hub.env_vars.read, the hub-scope env/secret role
	// gate; TestTestAdminPolicy_SecretValueReadsDenied).
	// Re-review if test-class hub containment is relaxed, if test identities
	// gain UAT minting, or if a user route returning raw project secret values
	// is added.
	"project.secret_read": TestAdminPolicyAllow,

	// Artifacts, skills, templates, harness configs.
	"artifact.read":           TestAdminPolicyAllow,
	"artifact.create":         TestAdminPolicyAllow,
	"artifact.update":         TestAdminPolicyAllow,
	"artifact.delete":         TestAdminPolicyAllow,
	"artifact.manage":         TestAdminPolicyAllow,
	"artifact.steward":        TestAdminPolicyAllow,
	"artifact.request_review": TestAdminPolicyAllow,
	"artifact.app.publish":    TestAdminPolicyAllow,
	"artifact.app.invoke":     TestAdminPolicyAllow,
	"artifact.app.respond":    TestAdminPolicyAllow,
	"skill.create":            TestAdminPolicyAllow,
	"skill.create_global":     TestAdminPolicyAllow,
	"skill.read":              TestAdminPolicyAllow,
	"skill.update":            TestAdminPolicyAllow,
	"skill.update_global":     TestAdminPolicyAllow,
	"skill.delete":            TestAdminPolicyAllow,
	"skill.delete_global":     TestAdminPolicyAllow,
	"skill.list":              TestAdminPolicyAllow,
	"skill.register":          TestAdminPolicyAllow,
	"template.create":         TestAdminPolicyAllow,
	"template.create_global":  TestAdminPolicyAllow,
	"template.read":           TestAdminPolicyAllow,
	"template.update":         TestAdminPolicyAllow,
	"template.update_global":  TestAdminPolicyAllow,
	"template.delete":         TestAdminPolicyAllow,
	"template.delete_global":  TestAdminPolicyAllow,
	"template.list":           TestAdminPolicyAllow,
	"harness_config.create":   TestAdminPolicyAllow,
	"harness_config.read":     TestAdminPolicyAllow,
	"harness_config.update":   TestAdminPolicyAllow,
	"harness_config.delete":   TestAdminPolicyAllow,
	"harness_config.list":     TestAdminPolicyAllow,

	// Groups, users, policies.
	"group.create":       TestAdminPolicyAllow,
	"group.read":         TestAdminPolicyAllow,
	"group.update":       TestAdminPolicyAllow,
	"group.delete":       TestAdminPolicyAllow,
	"group.list":         TestAdminPolicyAllow,
	"group.addMember":    TestAdminPolicyAllow,
	"group.removeMember": TestAdminPolicyAllow,
	"user.read":          TestAdminPolicyAllow,
	"user.update":        TestAdminPolicyAllow,
	"user.list":          TestAdminPolicyAllow,
	"user.invite":        TestAdminPolicyAllow,
	"user.suspend":       TestAdminPolicyAllow,
	"user.delete":        TestAdminPolicyAllow,
	// User role change and promotion.
	"user.promote":  TestAdminPolicyDeny,
	"user.merge":    TestAdminPolicyDeny,
	"policy.create": TestAdminPolicyAllow,
	"policy.read":   TestAdminPolicyAllow,
	"policy.update": TestAdminPolicyAllow,
	"policy.delete": TestAdminPolicyAllow,
	"policy.list":   TestAdminPolicyAllow,

	// Brokers (the test admin tier admits only the co-located broker).
	"broker.create":       TestAdminPolicyAllow,
	"broker.read":         TestAdminPolicyAllow,
	"broker.update":       TestAdminPolicyAllow,
	"broker.delete":       TestAdminPolicyAllow,
	"broker.list":         TestAdminPolicyAllow,
	"broker.auto_provide": TestAdminPolicyAllow,
	"broker.manage":       TestAdminPolicyDeny,
	"broker.dispatch":     TestAdminPolicyAllow,

	// GCP service accounts registered on this hub.
	"gcp_service_account.create": TestAdminPolicyAllow,
	"gcp_service_account.read":   TestAdminPolicyAllow,
	"gcp_service_account.delete": TestAdminPolicyAllow,
	"gcp_service_account.list":   TestAdminPolicyAllow,
	"gcp_service_account.verify": TestAdminPolicyAllow,
	"gcp_service_account.mint":   TestAdminPolicyAllow,
	"gcp_service_account.assign": TestAdminPolicyAllow,
	"gcp_service_account.use":    TestAdminPolicyAllow,

	// Hub configuration and operations.
	"hub.settings.read":   TestAdminPolicyAllow,
	"hub.settings.update": TestAdminPolicyDeny, // hub-wide injected skills
	"hub.config.read":     TestAdminPolicyDeny,
	"hub.config.update":   TestAdminPolicyDeny,
	// Maintenance operations (migrations, restart, update checks).
	"hub.maintenance.execute": TestAdminPolicyDeny,
	"hub.diagnostics.read":    TestAdminPolicyAllow,
	"hub.health.read":         TestAdminPolicyAllow,
	"hub.admin_mode.read":     TestAdminPolicyAllow,
	"hub.admin_mode.update":   TestAdminPolicyDeny,
	// Integration settings carry credentials.
	"hub.integrations.read":       TestAdminPolicyDeny,
	"hub.integrations.update":     TestAdminPolicyDeny,
	"hub.lifecycle_hooks.read":    TestAdminPolicyAllow,
	"hub.lifecycle_hooks.update":  TestAdminPolicyDeny,
	"hub.allow_list.read":         TestAdminPolicyAllow,
	"hub.allow_list.update":       TestAdminPolicyDeny,
	"hub.project_defaults.read":   TestAdminPolicyAllow,
	"hub.project_defaults.update": TestAdminPolicyDeny,
	"hub.messaging.update":        TestAdminPolicyDeny,
	"hub.experiments.update":      TestAdminPolicyDeny,
	// Signing key rotation.
	"hub.conduit_grant_keys.execute": TestAdminPolicyDeny,
	"hub.auth_reset.execute":         TestAdminPolicyDeny,
	"hub.scheduler.read":             TestAdminPolicyAllow,
	"hub.scheduler.update":           TestAdminPolicyDeny,
	"hub.federation.read":            TestAdminPolicyDeny,
	"hub.federation.update":          TestAdminPolicyDeny,
	"federation_token.mint":          TestAdminPolicyDeny, // a test hub is not federated (A0 gate); the handler also refuses non-human kinds
	"hub.teams_manifest.read":        TestAdminPolicyAllow,
	"hub.teams_manifest.update":      TestAdminPolicyDeny,
	"hub.validate.execute":           TestAdminPolicyAllow,
	"hub.github_app.read":            TestAdminPolicyDeny,
	"hub.github_app.update":          TestAdminPolicyDeny,
	"hub.jira.read":                  TestAdminPolicyDeny,
	"hub.jira.update":                TestAdminPolicyDeny,
	"hub.scim.read":                  TestAdminPolicyDeny,
	"hub.scim.update":                TestAdminPolicyDeny,
	"hub.metrics.read":               TestAdminPolicyAllow,
	"hub.env_vars.read":              TestAdminPolicyDeny,
	// Explaining other principals' decisions is a read.
	"hub.audit.read": TestAdminPolicyAllow,

	// Test identity issuance: test identities never issue.
	"test_identity.issue":             TestAdminPolicyDeny,
	"test_identity.issue_admin":       TestAdminPolicyDeny,
	"test_identity.issue_super_admin": TestAdminPolicyDeny,

	// System One provider instances (ptone/scion#8044): runtime-writable
	// credential and outbound provider configuration surface — deny for
	// admin test identities.
	"system_one_instance.read":    TestAdminPolicyDeny,
	"system_one_instance.create":  TestAdminPolicyDeny,
	"system_one_instance.update":  TestAdminPolicyDeny,
	"system_one_instance.delete":  TestAdminPolicyDeny,
	"system_one_instance.execute": TestAdminPolicyDeny,

	// Quotas, roles, bindings, access constraints, schedules.
	"quota.read":              TestAdminPolicyAllow,
	"quota.create":            TestAdminPolicyAllow,
	"quota.update":            TestAdminPolicyAllow,
	"quota.delete":            TestAdminPolicyAllow,
	"role.read":               TestAdminPolicyAllow,
	"role.create":             TestAdminPolicyAllow,
	"role.update":             TestAdminPolicyAllow,
	"role.delete":             TestAdminPolicyAllow,
	"role_binding.read":       TestAdminPolicyAllow,
	"role_binding.create":     TestAdminPolicyAllow,
	"role_binding.delete":     TestAdminPolicyAllow,
	"access_constraint.admin": TestAdminPolicyDeny,
	"access_constraint.read":  TestAdminPolicyAllow,
	"scheduled_event.read":    TestAdminPolicyAllow,
	"scheduled_event.list":    TestAdminPolicyAllow,
	"scheduled_event.create":  TestAdminPolicyAllow,
	"scheduled_event.delete":  TestAdminPolicyAllow,
	"scheduled_event.update":  TestAdminPolicyAllow,
	"trigger.read":            TestAdminPolicyAllow,
	"trigger.list":            TestAdminPolicyAllow,
	"trigger.create":          TestAdminPolicyAllow,
	"trigger.delete":          TestAdminPolicyAllow,
	"trigger.update":          TestAdminPolicyAllow,
	"webhook_endpoint.read":   TestAdminPolicyAllow,
	"webhook_endpoint.list":   TestAdminPolicyAllow,
	"webhook_endpoint.create": TestAdminPolicyAllow,
	"webhook_endpoint.update": TestAdminPolicyAllow,
	"webhook_endpoint.send":   TestAdminPolicyAllow,
	"webhook_endpoint.delete": TestAdminPolicyAllow,

	// GitHub App triggers (ptone/scion#8090, ptone/scion#10041): both
	// github_trigger.comment and github_trigger.configure are deny for direct
	// exercise by test admins. Both remain grantable at project scope
	// (TestAdminGrantableAtProjectScope) so built-in project roles stay
	// assignable by test admins; github_trigger.comment is also scope-aware
	// grantable through project-scoped group bindings
	// (TestAdminGroupGrantableAtProjectScope) so test-admin group delegation
	// of project-member stays working.
	"github_trigger.comment":   TestAdminPolicyDeny,
	"github_trigger.configure": TestAdminPolicyDeny,
	"trigger.react_as_agent":   TestAdminPolicyDeny,
	"trigger.chat_manage":      TestAdminPolicyDeny,

	// Cross-consumer direct rule authoring for agents (ptone/scion#10464):
	// custom roles only; test admins neither exercise nor delegate it.
	"rule.author_direct": TestAdminPolicyDeny,

	// Material delivery and runtime retrieval of secret values.
	"secret.deliver":          TestAdminPolicyDeny,
	"env_var.deliver":         TestAdminPolicyDeny,
	"skill_injection.deliver": TestAdminPolicyDeny,
	"secret.use":              TestAdminPolicyDeny,

	// Self-scoped records.
	"inbox.read":                  TestAdminPolicyAllow,
	"inbox.write":                 TestAdminPolicyAllow,
	"user_skill_injection.update": TestAdminPolicyAllow,
}

// TestAdminGrantableAtProjectScope names the deny-classified permissions
// an admin-kind test identity may still grant through a project-scope
// grant (a project role binding, project membership or a project-scope
// custom role), while it can never exercise them itself (decide step 0c
// stays deny). They are the permissions the built-in project-owner and
// project-admin roles hold that are deny for a test admin: the agent
// delegation grant management permissions and project.manage_visitors.
// Granted on a project they reach only that project (grants bounded to
// it; its visitor grants), which every project owner already manages, so
// a test admin keeps appointing project owners and admins. At hub scope
// they stay refused. No other deny entry is exempt: every other
// deny-classified permission (for example secret.use) is refused at every
// scope. The census pins every member as deny-classified and held by a
// built-in project role.
var TestAdminGrantableAtProjectScope = map[string]bool{
	"agent.delegation.revoke":             true,
	"agent.delegation.credential.revoke":  true,
	"agent.delegation.list":               true,
	"agent.delegation.read":               true,
	"project.manage_visitors":             true,
	"project.manage_system_one_instances": true,
	"project.trajectory.read":             true,
	"project.trajectory.force_delete":     true,
	"github_trigger.comment":              true,
	"github_trigger.configure":            true,
	"trigger.react_as_agent":              true,
	"trigger.chat_manage":                 true,
}

// TestAdminGrantRefuses reports whether an admin-kind test identity is
// refused a grant conferring permissionID at scopeType: every
// deny-classified permission, except a TestAdminGrantableAtProjectScope
// member granted at project scope.
func TestAdminGrantRefuses(permissionID, scopeType string) bool {
	if !TestAdminPermissionDenied(permissionID) {
		return false
	}
	return scopeType != store.RoleScopeProject || !TestAdminGrantableAtProjectScope[permissionID]
}

// TestAdminGroupGrantableAtProjectScope names the subset of
// TestAdminGrantableAtProjectScope permissions that an admin-kind test
// identity may also confer through a group-membership grant when the
// group closure's role binding is validly project-scoped (ptone/scion#10041).
//
// Only permissions held by built-in project-member belong here so that
// test-admin group delegation of project-member keeps working while
// project-admin / project-owner group delegation stays refused (Review N5,
// TestTestAdminPolicy_GroupWithProjectRoleRefused). The census pins every
// member as deny-classified, in TestAdminGrantableAtProjectScope, and held
// by project-member.
var TestAdminGroupGrantableAtProjectScope = map[string]bool{
	"github_trigger.comment": true,
}

// TestAdminGroupGrantRefuses reports whether an admin-kind test identity is
// refused a group-membership grant whose closure binding confers permissionID
// at bindingScopeType: every deny-classified permission is refused unless it
// is in TestAdminGroupGrantableAtProjectScope and bindingScopeType is
// store.RoleScopeProject.
func TestAdminGroupGrantRefuses(permissionID, bindingScopeType string) bool {
	if !TestAdminPermissionDenied(permissionID) {
		return false
	}
	return bindingScopeType != store.RoleScopeProject || !TestAdminGroupGrantableAtProjectScope[permissionID]
}

// TestAdminPermissionDenied reports whether the test-admin policy denies
// permissionID to the admin test identity kinds. An unclassified
// permission is denied.
func TestAdminPermissionDenied(permissionID string) bool {
	return TestAdminPermissionPolicy[permissionID] != TestAdminPolicyAllow
}
