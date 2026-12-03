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

import "github.com/GoogleCloudPlatform/scion/pkg/store"

// testAdminPolicy is the classification of one power for the admin test
// identity kinds.
type testAdminPolicy string

const (
	testAdminPolicyAllow testAdminPolicy = "allow"
	testAdminPolicyDeny  testAdminPolicy = "deny"
)

// testAdminPermissionPolicy classifies every permission registry row.
// Deny covers the initial deny set of the admin tier design (§3.6.1):
// server configuration read and write, federation, the GitHub app, hub
// environment variables and secret values, maintenance, auth reset,
// experiments, test identity issuance, access constraint administration,
// user promotion, and every other runtime-writable configuration or key
// surface. Everything else the roles hold is allow.
var testAdminPermissionPolicy = map[string]testAdminPolicy{
	// Agents.
	"agent.create":              testAdminPolicyAllow,
	"agent.read":                testAdminPolicyAllow,
	"agent.list":                testAdminPolicyAllow,
	"agent.update":              testAdminPolicyAllow,
	"agent.delete":              testAdminPolicyAllow,
	"agent.attach":              testAdminPolicyAllow,
	"agent.lifecycle":           testAdminPolicyAllow,
	"agent.port_access":         testAdminPolicyAllow,
	"agent.stop_all":            testAdminPolicyAllow,
	"agent.message":             testAdminPolicyAllow,
	"agent.set_message_mode":    testAdminPolicyAllow,
	"agent.grant_hub_mode":      testAdminPolicyAllow,
	"agent.delegation.create":   testAdminPolicyAllow,
	"agent.delegation.exchange": testAdminPolicyAllow,
	// Delegation-grant management (ptone/scion#2131) is deny, like
	// delegation adoption: on the hub these read and revoke any user's
	// grants. A test admin still reads and revokes the grants it issued
	// and those on agents it owns: agentDelegationControlAllowed admits
	// the issuer and the owner from the stored rows before it asks
	// Decide. It may still grant them at project scope
	// (testAdminGrantableAtProjectScope).
	"agent.delegation.revoke":            testAdminPolicyDeny,
	"agent.delegation.credential.revoke": testAdminPolicyDeny,
	"agent.delegation.list":              testAdminPolicyDeny,
	"agent.delegation.read":              testAdminPolicyDeny,
	"agent.delegation.revoke_all":        testAdminPolicyDeny,
	// Agent-principal permissions: only agent credentials use them.
	"agent.status_update":  testAdminPolicyAllow,
	"agent.log_append":     testAdminPolicyAllow,
	"agent.notify":         testAdminPolicyAllow,
	"agent.token_refresh":  testAdminPolicyAllow,
	"agent.port_forward":   testAdminPolicyAllow,
	"agent.identity_token": testAdminPolicyAllow,

	// Projects.
	"project.create":                  testAdminPolicyAllow,
	"project.read":                    testAdminPolicyAllow,
	"project.update":                  testAdminPolicyAllow,
	"project.delete":                  testAdminPolicyAllow,
	"project.manage":                  testAdminPolicyAllow,
	"project.register":                testAdminPolicyAllow,
	"project.set_messaging_policy":    testAdminPolicyAllow,
	"project.manage_message_policies": testAdminPolicyAllow,
	"project.read_message_policies":   testAdminPolicyAllow,
	// System One allowlist mutation controls external model egress consent
	// (ptone/scion#8045 D1): deny, consistent with system_one_instance.* and
	// the hub.system_one experiment. Still grantable at project scope
	// (testAdminGrantableAtProjectScope) so built-in project-owner and
	// project-admin bindings remain assignable by test admins.
	"project.manage_system_one_instances": testAdminPolicyDeny,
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
	"system_one.evaluate": testAdminPolicyAllow,
	// Pre-start hook writes, held by hub admins only: deny, matching
	// hub.lifecycle_hooks.update. Admin-kind test identities can hold web
	// sessions and must not be able to plant hooks that execute in every
	// agent of a project (and override the hub hook).
	"project.manage_pre_start_hooks": testAdminPolicyDeny,
	"project.clone":                  testAdminPolicyAllow,
	"project.export":                 testAdminPolicyAllow,
	"project.import":                 testAdminPolicyAllow,
	"project.list":                   testAdminPolicyAllow,
	// Posting into a project's chat threads, held by the built-in
	// project roles.
	"project.chat_post": testAdminPolicyAllow,
	// Reading unredacted Track 2 raw trajectory segments (ptone/scion#9250):
	// deny, consistent with tokenomics.trajectory_capture. Still grantable at
	// project scope (testAdminGrantableAtProjectScope) so built-in
	// project-owner and project-admin roles remain assignable by test admins.
	"project.trajectory.read": testAdminPolicyDeny,
	// Overriding trajectory capture custody hold via DELETE ?force=true
	// (Tokenomics P6.2, ptone/scion#9254): deny, consistent with
	// project.trajectory.read. Still grantable at project scope
	// (testAdminGrantableAtProjectScope) so built-in project-owner and
	// project-admin roles remain assignable by test admins.
	"project.trajectory.force_delete": testAdminPolicyDeny,
	// Visitor access for federated accounts (ptone/scion#4603): deny. A
	// test hub is not federated (A0 gate), like federation.project_visitors.
	// Still grantable at project scope (testAdminGrantableAtProjectScope):
	// the built-in project-owner and project-admin roles hold it.
	"project.manage_visitors": testAdminPolicyDeny,
	// project.secret_read is the project secret read gate of the agent
	// material path (material_runtime.go), held inside the built-in
	// project-owner and project-admin roles. Allow, on two grounds: (1) no
	// user route exercises it: its only enforcement sites are in the agent
	// fetch and resolution path, gated by the agent JWT scope
	// ScopeProjectSecretRead; (2) hub-class containment: the test admin
	// tier runs only on test-class hubs, so the blast radius is that test
	// hub's project secrets. Accepted path: a test admin grants (or holds)
	// project owner/admin, and an agent rooted in that project reads the
	// project's secret values (normal owner semantics). Allow also keeps
	// project roles grantable (CanDelegate refuses a role holding any deny
	// permission). The hub env surface stays deny (hub.env_vars.read, the
	// hub-scope env/secret role gate; TestTestAdminPolicy_SecretValueReadsDenied).
	// Re-review if project.secret_read gains a user route, or if the
	// test-class hub containment is relaxed.
	"project.secret_read": testAdminPolicyAllow,

	// Artifacts, skills, templates, harness configs.
	"artifact.read":           testAdminPolicyAllow,
	"artifact.create":         testAdminPolicyAllow,
	"artifact.update":         testAdminPolicyAllow,
	"artifact.delete":         testAdminPolicyAllow,
	"artifact.manage":         testAdminPolicyAllow,
	"artifact.steward":        testAdminPolicyAllow,
	"artifact.request_review": testAdminPolicyAllow,
	"skill.create":            testAdminPolicyAllow,
	"skill.create_global":     testAdminPolicyAllow,
	"skill.read":              testAdminPolicyAllow,
	"skill.update":            testAdminPolicyAllow,
	"skill.update_global":     testAdminPolicyAllow,
	"skill.delete":            testAdminPolicyAllow,
	"skill.delete_global":     testAdminPolicyAllow,
	"skill.list":              testAdminPolicyAllow,
	"skill.register":          testAdminPolicyAllow,
	"template.create":         testAdminPolicyAllow,
	"template.create_global":  testAdminPolicyAllow,
	"template.read":           testAdminPolicyAllow,
	"template.update":         testAdminPolicyAllow,
	"template.update_global":  testAdminPolicyAllow,
	"template.delete":         testAdminPolicyAllow,
	"template.delete_global":  testAdminPolicyAllow,
	"template.list":           testAdminPolicyAllow,
	"harness_config.create":   testAdminPolicyAllow,
	"harness_config.read":     testAdminPolicyAllow,
	"harness_config.update":   testAdminPolicyAllow,
	"harness_config.delete":   testAdminPolicyAllow,
	"harness_config.list":     testAdminPolicyAllow,

	// Groups, users, policies.
	"group.create":       testAdminPolicyAllow,
	"group.read":         testAdminPolicyAllow,
	"group.update":       testAdminPolicyAllow,
	"group.delete":       testAdminPolicyAllow,
	"group.list":         testAdminPolicyAllow,
	"group.addMember":    testAdminPolicyAllow,
	"group.removeMember": testAdminPolicyAllow,
	"user.read":          testAdminPolicyAllow,
	"user.update":        testAdminPolicyAllow,
	"user.list":          testAdminPolicyAllow,
	"user.invite":        testAdminPolicyAllow,
	"user.suspend":       testAdminPolicyAllow,
	"user.delete":        testAdminPolicyAllow,
	// User role change and promotion.
	"user.promote":  testAdminPolicyDeny,
	"policy.create": testAdminPolicyAllow,
	"policy.read":   testAdminPolicyAllow,
	"policy.update": testAdminPolicyAllow,
	"policy.delete": testAdminPolicyAllow,
	"policy.list":   testAdminPolicyAllow,

	// Brokers (the test admin tier admits only the co-located broker).
	"broker.create":       testAdminPolicyAllow,
	"broker.read":         testAdminPolicyAllow,
	"broker.update":       testAdminPolicyAllow,
	"broker.delete":       testAdminPolicyAllow,
	"broker.list":         testAdminPolicyAllow,
	"broker.auto_provide": testAdminPolicyAllow,
	"broker.manage":       testAdminPolicyDeny,
	"broker.dispatch":     testAdminPolicyAllow,

	// GCP service accounts registered on this hub.
	"gcp_service_account.create": testAdminPolicyAllow,
	"gcp_service_account.read":   testAdminPolicyAllow,
	"gcp_service_account.delete": testAdminPolicyAllow,
	"gcp_service_account.list":   testAdminPolicyAllow,
	"gcp_service_account.verify": testAdminPolicyAllow,
	"gcp_service_account.mint":   testAdminPolicyAllow,
	"gcp_service_account.assign": testAdminPolicyAllow,
	"gcp_service_account.use":    testAdminPolicyAllow,

	// Hub configuration and operations.
	"hub.settings.read":   testAdminPolicyAllow,
	"hub.settings.update": testAdminPolicyDeny, // hub-wide injected skills
	"hub.config.read":     testAdminPolicyDeny,
	"hub.config.update":   testAdminPolicyDeny,
	// Maintenance operations (migrations, restart, update checks).
	"hub.maintenance.execute": testAdminPolicyDeny,
	"hub.diagnostics.read":    testAdminPolicyAllow,
	"hub.health.read":         testAdminPolicyAllow,
	"hub.admin_mode.read":     testAdminPolicyAllow,
	"hub.admin_mode.update":   testAdminPolicyDeny,
	// Integration settings carry credentials.
	"hub.integrations.read":       testAdminPolicyDeny,
	"hub.integrations.update":     testAdminPolicyDeny,
	"hub.lifecycle_hooks.read":    testAdminPolicyAllow,
	"hub.lifecycle_hooks.update":  testAdminPolicyDeny,
	"hub.allow_list.read":         testAdminPolicyAllow,
	"hub.allow_list.update":       testAdminPolicyDeny,
	"hub.project_defaults.read":   testAdminPolicyAllow,
	"hub.project_defaults.update": testAdminPolicyDeny,
	"hub.messaging.update":        testAdminPolicyDeny,
	"hub.experiments.update":      testAdminPolicyDeny,
	// Signing key rotation.
	"hub.conduit_grant_keys.execute": testAdminPolicyDeny,
	"hub.auth_reset.execute":         testAdminPolicyDeny,
	"hub.scheduler.read":             testAdminPolicyAllow,
	"hub.scheduler.update":           testAdminPolicyDeny,
	"hub.federation.read":            testAdminPolicyDeny,
	"hub.federation.update":          testAdminPolicyDeny,
	"federation_token.mint":          testAdminPolicyDeny, // a test hub is not federated (A0 gate); the handler also refuses non-human kinds
	"hub.teams_manifest.read":        testAdminPolicyAllow,
	"hub.teams_manifest.update":      testAdminPolicyDeny,
	"hub.validate.execute":           testAdminPolicyAllow,
	"hub.github_app.read":            testAdminPolicyDeny,
	"hub.github_app.update":          testAdminPolicyDeny,
	"hub.jira.read":                  testAdminPolicyDeny,
	"hub.jira.update":                testAdminPolicyDeny,
	"hub.scim.read":                  testAdminPolicyDeny,
	"hub.scim.update":                testAdminPolicyDeny,
	"hub.metrics.read":               testAdminPolicyAllow,
	"hub.env_vars.read":              testAdminPolicyDeny,
	// Explaining other principals' decisions is a read.
	"hub.audit.read": testAdminPolicyAllow,

	// Test identity issuance: test identities never issue.
	"test_identity.issue":             testAdminPolicyDeny,
	"test_identity.issue_admin":       testAdminPolicyDeny,
	"test_identity.issue_super_admin": testAdminPolicyDeny,

	// System One provider instances (ptone/scion#8044): runtime-writable
	// credential and outbound provider configuration surface — deny for
	// admin test identities.
	"system_one_instance.read":    testAdminPolicyDeny,
	"system_one_instance.create":  testAdminPolicyDeny,
	"system_one_instance.delete":  testAdminPolicyDeny,
	"system_one_instance.execute": testAdminPolicyDeny,

	// Quotas, roles, bindings, access constraints, schedules.
	"quota.read":              testAdminPolicyAllow,
	"quota.create":            testAdminPolicyAllow,
	"quota.update":            testAdminPolicyAllow,
	"quota.delete":            testAdminPolicyAllow,
	"role.read":               testAdminPolicyAllow,
	"role.create":             testAdminPolicyAllow,
	"role.update":             testAdminPolicyAllow,
	"role.delete":             testAdminPolicyAllow,
	"role_binding.read":       testAdminPolicyAllow,
	"role_binding.create":     testAdminPolicyAllow,
	"role_binding.delete":     testAdminPolicyAllow,
	"access_constraint.admin": testAdminPolicyDeny,
	"access_constraint.read":  testAdminPolicyAllow,
	"scheduled_event.read":    testAdminPolicyAllow,
	"scheduled_event.list":    testAdminPolicyAllow,
	"scheduled_event.create":  testAdminPolicyAllow,
	"scheduled_event.delete":  testAdminPolicyAllow,
	"scheduled_event.update":  testAdminPolicyAllow,
	"trigger.read":            testAdminPolicyAllow,
	"trigger.list":            testAdminPolicyAllow,
	"trigger.create":          testAdminPolicyAllow,
	"trigger.delete":          testAdminPolicyAllow,
	"trigger.update":          testAdminPolicyAllow,
	"webhook_endpoint.read":   testAdminPolicyAllow,
	"webhook_endpoint.list":   testAdminPolicyAllow,
	"webhook_endpoint.create": testAdminPolicyAllow,
	"webhook_endpoint.update": testAdminPolicyAllow,
	"webhook_endpoint.send":   testAdminPolicyAllow,
	"webhook_endpoint.delete": testAdminPolicyAllow,

	// GitHub App triggers (ptone/scion#8090, ptone/scion#10041): both
	// github_trigger.comment and github_trigger.configure are deny for direct
	// exercise by test admins. Both remain grantable at project scope
	// (testAdminGrantableAtProjectScope) so built-in project roles stay
	// assignable by test admins; github_trigger.comment is also scope-aware
	// grantable through project-scoped group bindings
	// (testAdminGroupGrantableAtProjectScope) so test-admin group delegation
	// of project-member stays working.
	"github_trigger.comment":   testAdminPolicyDeny,
	"github_trigger.configure": testAdminPolicyDeny,

	// Cross-consumer direct rule authoring for agents (ptone/scion#10464):
	// custom roles only; test admins neither exercise nor delegate it.
	"rule.author_direct": testAdminPolicyDeny,

	// Material delivery and runtime retrieval of secret values.
	"secret.deliver":          testAdminPolicyDeny,
	"env_var.deliver":         testAdminPolicyDeny,
	"skill_injection.deliver": testAdminPolicyDeny,
	"secret.use":              testAdminPolicyDeny,

	// Self-scoped records.
	"inbox.read":                  testAdminPolicyAllow,
	"inbox.write":                 testAdminPolicyAllow,
	"user_skill_injection.update": testAdminPolicyAllow,
}

// testAdminGrantableAtProjectScope names the deny-classified permissions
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
var testAdminGrantableAtProjectScope = map[string]bool{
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
}

// testAdminGrantRefuses reports whether an admin-kind test identity is
// refused a grant conferring permissionID at scopeType: every
// deny-classified permission, except a testAdminGrantableAtProjectScope
// member granted at project scope.
func testAdminGrantRefuses(permissionID, scopeType string) bool {
	if !testAdminPermissionDenied(permissionID) {
		return false
	}
	return scopeType != store.RoleScopeProject || !testAdminGrantableAtProjectScope[permissionID]
}

// testAdminGroupGrantableAtProjectScope names the subset of
// testAdminGrantableAtProjectScope permissions that an admin-kind test
// identity may also confer through a group-membership grant when the
// group closure's role binding is validly project-scoped (ptone/scion#10041).
//
// Only permissions held by built-in project-member belong here so that
// test-admin group delegation of project-member keeps working while
// project-admin / project-owner group delegation stays refused (Review N5,
// TestTestAdminPolicy_GroupWithProjectRoleRefused). The census pins every
// member as deny-classified, in testAdminGrantableAtProjectScope, and held
// by project-member.
var testAdminGroupGrantableAtProjectScope = map[string]bool{
	"github_trigger.comment": true,
}

// testAdminGroupGrantRefuses reports whether an admin-kind test identity is
// refused a group-membership grant whose closure binding confers permissionID
// at bindingScopeType: every deny-classified permission is refused unless it
// is in testAdminGroupGrantableAtProjectScope and bindingScopeType is
// store.RoleScopeProject.
func testAdminGroupGrantRefuses(permissionID, bindingScopeType string) bool {
	if !testAdminPermissionDenied(permissionID) {
		return false
	}
	return bindingScopeType != store.RoleScopeProject || !testAdminGroupGrantableAtProjectScope[permissionID]
}

// testAdminPermissionDenied reports whether the test-admin policy denies
// permissionID to the admin test identity kinds. An unclassified
// permission is denied.
func testAdminPermissionDenied(permissionID string) bool {
	return testAdminPermissionPolicy[permissionID] != testAdminPolicyAllow
}
