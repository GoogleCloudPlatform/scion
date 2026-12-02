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

// TestAdminPolicy (ptone/scion#4240, admin tier phase A2).
//
// Test identities with admin roles hold real hub-admin and super-admin
// bindings. The test-admin policy classifies every power those roles carry
// as allow or deny for the admin test identity kinds (test_hub_admin,
// test_super_admin). A deny entry is refused to those kinds even though the
// role holds it; human callers are never affected. The classification
// covers:
//
//   - every permission in the permission registry (enforced in decide,
//     before any binding is evaluated);
//   - every legacy admin route, that is every requireAdmin /
//     requireAdminFor site (enforced in requireAdminAt);
//   - every role-claim admin gate outside those routes (enforced at the
//     gate through testAdminPolicyRefuses);
//   - every operational settings section and key, every file-live key and
//     every experiment (enforced in the settings and experiment write
//     paths; every write surface is deny by default).
//
// Completeness is a startup property as well as a CI property: the test
// super-admin kind (--test-mode=super-admin) is admitted only by a binary
// whose classification is complete (TestAdminPolicyComplete), and the
// tests in test_admin_policy_test.go fail on any unclassified or stale
// entry.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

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

// testAdminMustDenyPermissions is the initial deny set of the admin tier
// design (§3.6.1), pinned: each must be classified deny. Every
// hub.federation.* and hub.github_app.* permission must be deny as well
// (checked by prefix).
var testAdminMustDenyPermissions = []string{
	"hub.config.update",
	"hub.config.read",
	"hub.env_vars.read",
	"hub.maintenance.execute",
	"hub.auth_reset.execute",
	"hub.experiments.update",
	"test_identity.issue",
	"test_identity.issue_admin",
	"test_identity.issue_super_admin",
	"access_constraint.admin",
	"user.promote",
	"secret.use",
	"project.manage_pre_start_hooks",
}

// testAdminMustDenyPermissionPrefixes are permission families that are
// deny as a whole.
var testAdminMustDenyPermissionPrefixes = []string{"hub.federation.", "hub.github_app.", "hub.jira."}

// testAdminLegacyRoutePolicy classifies every legacy admin route: each
// RouteHubAdmin route without a declared permission (the route guard falls
// back to requireAdmin; keyed by RouteID) and each handler that calls
// requireAdminAt directly (keyed by its site name).
var testAdminLegacyRoutePolicy = map[string]testAdminPolicy{
	// Delegation adoption commits agent authority migrations.
	"admin.delegationAdoption":          testAdminPolicyDeny,
	"admin.delegationAdoption.previews": testAdminPolicyDeny,
	"admin.delegationAdoption.commits":  testAdminPolicyDeny,
	// Server key status: deployment-wide key configuration.
	"admin.keys.status": testAdminPolicyDeny,
	// Lifting a governance hold on one agent.
	"agents.hold.lift": testAdminPolicyAllow,
	// Revoking one user's web sessions.
	"users.sessions.revoke": testAdminPolicyAllow,
}

// viewAsMemberGateKind classifies how an admin gate, DB-row role read, or
// identity-rebuild site behaves when the caller's web session is in
// "View as member" mode (ptone/scion#8648, design §4.2.4).
// The zero value is intentionally invalid so omitting ViewAsMember fails the
// census test. Additional census-only kinds (denied_first, not_a_request_gate)
// and the census validator live in test_admin_policy_census_test.go.
type viewAsMemberGateKind string

const (
	// viewAsMemberEffective means the site honours view-as-member by
	// construction (effective Role(), clamped AuthzService store, or
	// applyViewAsMemberFromContext / viewAsMemberUserFromContext).
	viewAsMemberEffective viewAsMemberGateKind = "effective"
	// viewAsMemberRealByDesign means the site intentionally evaluates real
	// (unclamped) admin status (e.g., maintenance admission per D4,
	// AuthorizeViewAsMemberChange, or non-caller principal checks). Requires
	// Reason.
	viewAsMemberRealByDesign viewAsMemberGateKind = "real_by_design"
)

// viewAsMemberGate records the view-as-member classification of a single site.
type viewAsMemberGate struct {
	Kind   viewAsMemberGateKind
	Reason string
	By     string
}

func vamEffective() viewAsMemberGate {
	return viewAsMemberGate{Kind: viewAsMemberEffective}
}

func vamRealByDesign(reason string) viewAsMemberGate {
	return viewAsMemberGate{Kind: viewAsMemberRealByDesign, Reason: reason}
}

// testAdminRoleGate is the classification of one role-claim admin gate: a
// function that admits an unscoped local platform admin (or a stored or
// claimed admin role) outside the legacy admin routes.
type testAdminRoleGate struct {
	Policy testAdminPolicy
	// EnforcedIn names the function that calls testAdminPolicyRefuses for
	// this gate (deny entries only; empty means the gate's own function).
	EnforcedIn   string
	Reason       string
	ViewAsMember viewAsMemberGate
}

// testAdminRoleGatePolicy classifies every role-claim admin gate, keyed
// "file:function" (the census in test_admin_policy_census_test.go finds
// them: the callers of IsUnscopedLocalPlatformAdmin, IsSystemAdmin and
// IsHubAdmin, and the role gates of testAdminRoleAdminCensus).
var testAdminRoleGatePolicy = map[string]testAdminRoleGate{
	"authorize.go:requireAdminAt":                                               {Policy: testAdminPolicyAllow, Reason: "legacy admin routes: classified per route in testAdminLegacyRoutePolicy and enforced in requireAdminAt", ViewAsMember: vamEffective()},
	"admin_delegation_adoption.go:isDelegationAdoptionAdmin":                    {Policy: testAdminPolicyDeny, Reason: "agent authority migration", ViewAsMember: vamEffective()},
	"admin_delegation_adoption.go:recheckDelegationAdoptionAdmin":               {Policy: testAdminPolicyDeny, Reason: "agent authority migration", ViewAsMember: vamEffective()},
	"admin_mode.go:adminModeMiddleware":                                         {Policy: testAdminPolicyAllow, Reason: "admins pass while admin mode is on (the mode itself is hub.admin_mode.update, deny)", ViewAsMember: vamRealByDesign("maintenance admission uses real stored admin status (D4) so an admin in view-as-member stays admitted and can exit")},
	"admin_mode.go:adminModeWebMiddleware":                                      {Policy: testAdminPolicyAllow, Reason: "admins pass while admin mode is on (web)", ViewAsMember: vamRealByDesign("maintenance admission uses real stored admin status (D4) so an admin in view-as-member stays admitted and can exit")},
	"agent_pending_config_authz.go:deferDuringMaintenance":                      {Policy: testAdminPolicyAllow, Reason: "a held edit's fold mirrors adminModeMiddleware: an admin saver's keys are not deferred while admin mode is on", ViewAsMember: vamRealByDesign("maintenance deferral mirrors adminModeMiddleware using real stored admin status (D4)")},
	"gcp_iam_settings.go:gcpIAMHubAdmin":                                        {Policy: testAdminPolicyDeny, EnforcedIn: "requireGCPIAMHubAdmin", Reason: "GCP permission check settings are runtime configuration", ViewAsMember: vamEffective()},
	"handlers_env_secrets.go:authorizeHubEnvVarList":                            {Policy: testAdminPolicyDeny, Reason: "hub environment variables (hub.env_vars.read)", ViewAsMember: vamEffective()},
	"handlers_env_secrets.go:resolveEnvSecretAccess":                            {Policy: testAdminPolicyDeny, Reason: "hub-scope environment variables and secrets", ViewAsMember: vamEffective()},
	"handlers_env_secrets.go:authorizeBrokerMaterial":                           {Policy: testAdminPolicyDeny, Reason: "runtime broker environment variables and secrets, matching the material root scopes", ViewAsMember: vamEffective()},
	"handlers_runtime_brokers.go:updateRuntimeBroker":                           {Policy: testAdminPolicyDeny, Reason: "runtime broker update, except a broker the test identity registered (the co-located broker)", ViewAsMember: vamEffective()},
	"handlers_runtime_brokers.go:deleteRuntimeBroker":                           {Policy: testAdminPolicyDeny, Reason: "runtime broker deregistration, except a broker the test identity registered (the co-located broker)", ViewAsMember: vamEffective()},
	"web.go:authorizeSSESubjects":                                               {Policy: testAdminPolicyAllow, Reason: "event subscriptions (read)", ViewAsMember: vamEffective()},
	"passthrough_gate.go:evaluatePassthroughIdentity":                           {Policy: testAdminPolicyDeny, Reason: "exposes the co-located broker's host GCP identity to agents", ViewAsMember: vamEffective()},
	"handlers_auth.go:handleAuthAdminStatus":                                    {Policy: testAdminPolicyAllow, Reason: "display of the caller's own admin status", ViewAsMember: vamEffective()},
	"perftrace_middleware.go:perfHeadersAllowed":                                {Policy: testAdminPolicyAllow, Reason: "request timing headers", ViewAsMember: vamEffective()},
	"project_messaging_policy.go:messagingPolicyOwnerRule":                      {Policy: testAdminPolicyAllow, Reason: "project messaging policy (project.set_messaging_policy is allow)", ViewAsMember: vamEffective()},
	"handlers_message_policies.go:messagePolicyOwnerOrAdminRule":                {Policy: testAdminPolicyAllow, Reason: "project message policies (project.manage_message_policies is allow)", ViewAsMember: vamEffective()},
	"handlers_project_system_one_instances.go:projectSystemOneOwnerOrAdminRule": {Policy: testAdminPolicyDeny, Reason: "project System One instance allowlist (project.manage_system_one_instances is deny, matching system_one_instance.* and hub.system_one)", ViewAsMember: vamEffective()},
	"authorize_message.go:authorizeAgentMessage":                                {Policy: testAdminPolicyAllow, Reason: "messaging agents", ViewAsMember: vamEffective()},
	"handlers_agent_message_mode.go:handleSetMessageMode":                       {Policy: testAdminPolicyAllow, Reason: "agent message mode", ViewAsMember: vamEffective()},
	"deletion_redact.go:callerSeesDeletionDetail":                               {Policy: testAdminPolicyAllow, Reason: "deletion detail display", ViewAsMember: vamEffective()},
	"authz_candelegate.go:CanDelegate":                                          {Policy: testAdminPolicyAllow, Reason: "the role-claim shortcut runs after refuseTestAdminDeniedGrant, which refuses any grant by an admin kind holding a deny-classified permission (census-pinned), and refuseTestAdminUnshapedGrant; what remains is forced to expire with the identity by the store's grant shaping (A3)", ViewAsMember: vamEffective()},
	// System-admin binding checks outside decide (IsSystemAdmin, IsHubAdmin).
	"handlers_agent_create_helpers.go:brokerProviderHasOwnerConsent": {Policy: testAdminPolicyAllow, Reason: "reads whether the broker provider's linker (not the caller) is a system admin", ViewAsMember: vamRealByDesign("checks the broker provider linker's admin status, not the caller's; clamp is keyed on caller user ID")},
	"handlers_brokers.go:brokerRemintTargetAuthorized":               {Policy: testAdminPolicyDeny, Reason: "runtime broker credential remint (key material)", ViewAsMember: vamEffective()},
	"handlers_brokers.go:authorizedForBrokerRotate":                  {Policy: testAdminPolicyDeny, Reason: "runtime broker secret rotation (key material)", ViewAsMember: vamEffective()},
	"broker_policy.go:authorizeBrokerManage":                         {Policy: testAdminPolicyDeny, Reason: "approving or revoking admin-managed runtime broker status (ptone/scion#7829)", ViewAsMember: vamEffective()},
	"authz_delegation_ceiling.go:evaluateUserDelegatorAuthority":     {Policy: testAdminPolicyAllow, Reason: "delegation ceiling of a system-admin delegator; an agent rooted at a test admin is issued no scope covering a deny-classified permission (clampTestAdminRootedScopes, A3)", ViewAsMember: vamEffective()},
	"project_deletion_service.go:Delete":                             {Policy: testAdminPolicyAllow, Reason: "super-admin project deletion governance", ViewAsMember: vamEffective()},
	"project_deletion_service.go:checkDeletionGovernance":            {Policy: testAdminPolicyAllow, Reason: "super-admin project deletion governance", ViewAsMember: vamEffective()},
	// Test identity issuance and management: deny states the intent; each
	// also refuses every test identity kind by kind or by the route
	// permission.
	"handlers_test_admin_identities.go:canIssueTestAdmin":                  {Policy: testAdminPolicyDeny, Reason: "test identities never issue (design 3.6.1: test_identity.issue* are deny); also refused by kind in testAdminIssuer", ViewAsMember: vamEffective()},
	"handlers_test_admin_identities.go:handleRevokeAllTestAdminIdentities": {Policy: testAdminPolicyDeny, Reason: "revoke-all is for human super-admins only (design 3.3); also refused by kind first", ViewAsMember: vamEffective()},
	"handlers_test_identities.go:testIdentityCallerSeesAll":                {Policy: testAdminPolicyDeny, Reason: "issuance and list visibility of every test identity (test_identity.issue routes are deny)", ViewAsMember: vamEffective()},
	"handlers_test_admin_identities.go:recheckTestAdminDelegationGrantor":  {Policy: testAdminPolicyAllow, Reason: "reads the super-admin binding of a workload delegation's grantor (not of the caller, a workload) inside the issuance transaction, after requiring the grantor's stored kind to be human; test kinds never hold a delegation (delegation create refuses them)", ViewAsMember: vamRealByDesign("checks a workload delegation grantor's super-admin binding, not a web session caller")},
	"test_admin_purge.go:canPurgeTestAdminIdentity":                        {Policy: testAdminPolicyDeny, Reason: "purging an admin-kind identity is for its issuer or a human super-admin (A3); test identities are also refused as purge callers by testIdentityCaller", ViewAsMember: vamEffective()},
	"test_admin_residue.go:handleTestAdminResidue":                         {Policy: testAdminPolicyDeny, Reason: "the residue report is for human super-admins only (A3); also refused by kind first", ViewAsMember: vamEffective()},
	"view_as_member.go:AuthorizeViewAsMemberChange":                        {Policy: testAdminPolicyDeny, Reason: "view-as-member toggle is for human hub admins only; test identities are refused by kind first", ViewAsMember: vamRealByDesign("evaluates real (unclamped) admin eligibility to enter view-as-member")},
	// The role-claim fast path itself, moved to pkg/hub/internal/principal
	// (GoogleCloudPlatform/scion#3316) and scanned there since
	// GoogleCloudPlatform/scion#3472. testAdminRoleAdminCensus labels it a
	// role gate, so the census requires an entry here. It is not a gate of
	// its own: every caller above is classified separately.
	"internal/principal/identity.go:IsUnscopedLocalPlatformAdmin": {Policy: testAdminPolicyAllow, Reason: "definition of the role-claim admin fast path, not a gate; a test_super_admin does pass it, so each caller is its own classified gate in this table (an unclassified caller fails the census)", ViewAsMember: vamEffective()},
}

// testAdminSettingsSectionPolicy classifies every operational settings
// section. All are deny: test identities get no settings writes.
var testAdminSettingsSectionPolicy = map[string]testAdminPolicy{
	"access":            testAdminPolicyDeny,
	"lifecycle":         testAdminPolicyDeny,
	"maintenance":       testAdminPolicyDeny,
	"messaging":         testAdminPolicyDeny,
	"telemetry":         testAdminPolicyDeny,
	"auto_expose_ports": testAdminPolicyDeny,
	"hub_observability": testAdminPolicyDeny,
	"branding":          testAdminPolicyDeny,
	"uploads":           testAdminPolicyDeny,
	"quotas":            testAdminPolicyDeny,
	"gcp_iam":           testAdminPolicyDeny,
	"agent_secrets":     testAdminPolicyDeny,
	"broker_policy":     testAdminPolicyDeny,
	"agent_defaults":    testAdminPolicyDeny,
	"endpoints":         testAdminPolicyDeny,
	"github_app":        testAdminPolicyDeny,
	"jira":              testAdminPolicyDeny,
	"notifications":     testAdminPolicyDeny,
	"project_defaults":  testAdminPolicyDeny,
	"federation":        testAdminPolicyDeny,
	"runtimes":          testAdminPolicyDeny,
	"profiles":          testAdminPolicyDeny,
	"harness_configs":   testAdminPolicyDeny,
	"experiments":       testAdminPolicyDeny,
	"artifacts":         testAdminPolicyDeny,
	"profiling":         testAdminPolicyDeny,

	"agent_delegation_policy":         testAdminPolicyDeny,
	"chat_retention":                  testAdminPolicyDeny,
	"decision_retention":              testAdminPolicyDeny,
	opsettings.AgentLimitsSectionName: testAdminPolicyDeny,
}

// testAdminSettingsKeyPolicy classifies every operational settings key
// (each section's KoanfPaths). All are deny.
var testAdminSettingsKeyPolicy = map[string]testAdminPolicy{
	"server.hub.admin_emails":                          testAdminPolicyDeny,
	"server.auth.user_access_mode":                     testAdminPolicyDeny,
	"server.auth.default_user_role":                    testAdminPolicyDeny,
	"server.auth.authorized_domains":                   testAdminPolicyDeny,
	"server.hub.auto_suspend_stalled":                  testAdminPolicyDeny,
	"server.hub.stalled_threshold":                     testAdminPolicyDeny,
	"server.hub.auto_suspend_idle":                     testAdminPolicyDeny,
	"server.hub.idle_suspend_after":                    testAdminPolicyDeny,
	"server.hub.background_liveness_cap_local":         testAdminPolicyDeny,
	"server.hub.background_liveness_cap_reserved":      testAdminPolicyDeny,
	"server.hub.soft_delete_retention":                 testAdminPolicyDeny,
	"server.hub.soft_delete_retain_files":              testAdminPolicyDeny,
	"server.hub.start_claim_lease_ttl":                 testAdminPolicyDeny,
	"server.hub.start_max_duration":                    testAdminPolicyDeny,
	"server.hub.start_unconfirmed_hold":                testAdminPolicyDeny,
	"server.hub.start_create_unconfirmed_hold":         testAdminPolicyDeny,
	"telemetry.enabled":                                testAdminPolicyDeny,
	"telemetry.cloud":                                  testAdminPolicyDeny,
	"telemetry.cloud.enabled":                          testAdminPolicyDeny,
	"telemetry.cloud.endpoint":                         testAdminPolicyDeny,
	"telemetry.cloud.protocol":                         testAdminPolicyDeny,
	"telemetry.cloud.headers":                          testAdminPolicyDeny,
	"telemetry.cloud.provider":                         testAdminPolicyDeny,
	"telemetry.cloud.gcp_project_id":                   testAdminPolicyDeny,
	"telemetry.cloud.tls":                              testAdminPolicyDeny,
	"telemetry.cloud.tls.enabled":                      testAdminPolicyDeny,
	"telemetry.cloud.tls.insecure_skip_verify":         testAdminPolicyDeny,
	"telemetry.cloud.tls.ca_file":                      testAdminPolicyDeny,
	"telemetry.cloud.tls.cert_file":                    testAdminPolicyDeny,
	"telemetry.cloud.tls.key_file":                     testAdminPolicyDeny,
	"server.hub.observability.metrics_enabled":         testAdminPolicyDeny,
	"server.hub.observability.tracing_enabled":         testAdminPolicyDeny,
	"server.hub.uploads.max_attachment_size":           testAdminPolicyDeny,
	"server.hub.uploads.max_workspace_file_size":       testAdminPolicyDeny,
	"server.hub.uploads.chunk_bytes":                   testAdminPolicyDeny,
	"server.hub.uploads.session_idle_ttl":              testAdminPolicyDeny,
	"server.hub.uploads.session_max_lifetime":          testAdminPolicyDeny,
	"server.hub.uploads.max_sessions_per_user":         testAdminPolicyDeny,
	"server.hub.uploads.max_pending_bytes_per_user":    testAdminPolicyDeny,
	"server.hub.uploads.max_pending_bytes_hub":         testAdminPolicyDeny,
	"server.hub.branding":                              testAdminPolicyDeny,
	"server.hub.branding.name":                         testAdminPolicyDeny,
	"server.hub.branding.short_name":                   testAdminPolicyDeny,
	"server.hub.branding.subtitle":                     testAdminPolicyDeny,
	"server.hub.branding.attribution":                  testAdminPolicyDeny,
	"server.hub.branding.corners":                      testAdminPolicyDeny,
	"server.hub.branding.font_sans":                    testAdminPolicyDeny,
	"server.hub.branding.logo":                         testAdminPolicyDeny,
	"server.hub.branding.logo.light":                   testAdminPolicyDeny,
	"server.hub.branding.logo.dark":                    testAdminPolicyDeny,
	"server.hub.branding.icons":                        testAdminPolicyDeny,
	"server.hub.branding.icons.favicon":                testAdminPolicyDeny,
	"server.hub.branding.icons.apple_touch_icon":       testAdminPolicyDeny,
	"server.hub.branding.icons.icon_192":               testAdminPolicyDeny,
	"server.hub.branding.icons.icon_512":               testAdminPolicyDeny,
	"server.hub.branding.icons.icon_maskable_512":      testAdminPolicyDeny,
	"server.hub.branding.accent_color":                 testAdminPolicyDeny,
	"server.hub.branding.palette":                      testAdminPolicyDeny,
	"server.hub.branding.palette.primary":              testAdminPolicyDeny,
	"server.hub.branding.palette.neutral":              testAdminPolicyDeny,
	"server.hub.branding.palette.success":              testAdminPolicyDeny,
	"server.hub.branding.palette.warning":              testAdminPolicyDeny,
	"server.hub.branding.palette.danger":               testAdminPolicyDeny,
	"server.hub.branding.palette.light":                testAdminPolicyDeny,
	"server.hub.branding.palette.light.bg":             testAdminPolicyDeny,
	"server.hub.branding.palette.light.bg_subtle":      testAdminPolicyDeny,
	"server.hub.branding.palette.light.surface":        testAdminPolicyDeny,
	"server.hub.branding.palette.light.surface_raised": testAdminPolicyDeny,
	"server.hub.branding.palette.light.text":           testAdminPolicyDeny,
	"server.hub.branding.palette.light.text_secondary": testAdminPolicyDeny,
	"server.hub.branding.palette.light.text_muted":     testAdminPolicyDeny,
	"server.hub.branding.palette.light.border":         testAdminPolicyDeny,
	"server.hub.branding.palette.light.primary":        testAdminPolicyDeny,
	"server.hub.branding.palette.light.primary_hover":  testAdminPolicyDeny,
	"server.hub.branding.palette.light.primary_active": testAdminPolicyDeny,
	"server.hub.branding.palette.light.primary_text":   testAdminPolicyDeny,
	"server.hub.branding.palette.dark":                 testAdminPolicyDeny,
	"server.hub.branding.palette.dark.bg":              testAdminPolicyDeny,
	"server.hub.branding.palette.dark.bg_subtle":       testAdminPolicyDeny,
	"server.hub.branding.palette.dark.surface":         testAdminPolicyDeny,
	"server.hub.branding.palette.dark.surface_raised":  testAdminPolicyDeny,
	"server.hub.branding.palette.dark.text":            testAdminPolicyDeny,
	"server.hub.branding.palette.dark.text_secondary":  testAdminPolicyDeny,
	"server.hub.branding.palette.dark.text_muted":      testAdminPolicyDeny,
	"server.hub.branding.palette.dark.border":          testAdminPolicyDeny,
	"server.hub.branding.palette.dark.primary":         testAdminPolicyDeny,
	"server.hub.branding.palette.dark.primary_hover":   testAdminPolicyDeny,
	"server.hub.branding.palette.dark.primary_active":  testAdminPolicyDeny,
	"server.hub.branding.palette.dark.primary_text":    testAdminPolicyDeny,
	"telemetry.cloud.batch":                            testAdminPolicyDeny,
	"telemetry.cloud.batch.max_size":                   testAdminPolicyDeny,
	"telemetry.cloud.batch.timeout":                    testAdminPolicyDeny,
	"telemetry.hub":                                    testAdminPolicyDeny,
	"telemetry.hub.enabled":                            testAdminPolicyDeny,
	"telemetry.hub.report_interval":                    testAdminPolicyDeny,
	"telemetry.local":                                  testAdminPolicyDeny,
	"telemetry.local.enabled":                          testAdminPolicyDeny,
	"telemetry.local.file":                             testAdminPolicyDeny,
	"telemetry.local.console":                          testAdminPolicyDeny,
	"telemetry.filter":                                 testAdminPolicyDeny,
	"telemetry.filter.enabled":                         testAdminPolicyDeny,
	"telemetry.filter.respect_debug_mode":              testAdminPolicyDeny,
	"telemetry.filter.events":                          testAdminPolicyDeny,
	"telemetry.filter.events.include":                  testAdminPolicyDeny,
	"telemetry.filter.events.exclude":                  testAdminPolicyDeny,
	"telemetry.filter.attributes":                      testAdminPolicyDeny,
	"telemetry.filter.attributes.redact":               testAdminPolicyDeny,
	"telemetry.filter.attributes.hash":                 testAdminPolicyDeny,
	"telemetry.filter.sampling":                        testAdminPolicyDeny,
	"telemetry.filter.sampling.default":                testAdminPolicyDeny,
	"telemetry.filter.sampling.rates":                  testAdminPolicyDeny,
	"telemetry.retention":                              testAdminPolicyDeny,
	"telemetry.retention.usage_events_days":            testAdminPolicyDeny,
	"telemetry.retention.hourly_rollups_days":          testAdminPolicyDeny,
	"telemetry.retention.daily_rollups_days":           testAdminPolicyDeny,
	"telemetry.retention.scope_counters_days":          testAdminPolicyDeny,
	"telemetry.retention.group_rollups_days":           testAdminPolicyDeny,
	"telemetry.retention.budget_state_days":            testAdminPolicyDeny,
	"telemetry.retention.meter_health_days":            testAdminPolicyDeny,
	"telemetry.retention.sweep_interval":               testAdminPolicyDeny,
	"telemetry.retention.batch_size":                   testAdminPolicyDeny,
	"telemetry.resource":                               testAdminPolicyDeny,
	"auto_expose_ports.enabled":                        testAdminPolicyDeny,
	"quotas.enforce_broker_quotas":                     testAdminPolicyDeny,
	"server.hub.gcp_iam_check_mode":                    testAdminPolicyDeny,
	"server.hub.gcp_iam_deny_unknown_policy":           testAdminPolicyDeny,
	"agent_secrets.user_scope_only":                    testAdminPolicyDeny,
	"broker_policy.admin_managed_only":                 testAdminPolicyDeny,
	"default_template":                                 testAdminPolicyDeny,
	"default_harness_config":                           testAdminPolicyDeny,
	"default_max_turns":                                testAdminPolicyDeny,
	"default_max_model_calls":                          testAdminPolicyDeny,
	"default_max_duration":                             testAdminPolicyDeny,
	"default_resources":                                testAdminPolicyDeny,
	"default_model":                                    testAdminPolicyDeny,
	"default_thinking_level":                           testAdminPolicyDeny,
	"default_max_agent_role":                           testAdminPolicyDeny,
	"default_agent_role":                               testAdminPolicyDeny,
	"default_installation_agent_role":                  testAdminPolicyDeny,
	"default_runtime_broker":                           testAdminPolicyDeny,
	"default_timezone":                                 testAdminPolicyDeny,
	"default_gcp_identity_mode":                        testAdminPolicyDeny,
	"default_gcp_identity_service_account_id":          testAdminPolicyDeny,
	"server.hub.public_url":                            testAdminPolicyDeny,
	"server.hub.hub_name":                              testAdminPolicyDeny,
	"server.hub.content_url":                           testAdminPolicyDeny,
	"server.hub.content_url_allow_same_site":           testAdminPolicyDeny,
	"image_registry":                                   testAdminPolicyDeny,
	"server.hub.monitoring_dashboard_url":              testAdminPolicyDeny,
	"server.github_app":                                testAdminPolicyDeny,
	"server.github_app.app_id":                         testAdminPolicyDeny,
	"server.github_app.api_base_url":                   testAdminPolicyDeny,
	"server.github_app.webhooks_enabled":               testAdminPolicyDeny,
	"server.github_app.installation_url":               testAdminPolicyDeny,
	"server.github_app.private_key_path":               testAdminPolicyDeny,
	"server.github_app.app_slug":                       testAdminPolicyDeny,
	"server.github_app.command_mention_aliases":        testAdminPolicyDeny,
	"server.github_app.extra_repos_policy":             testAdminPolicyDeny,
	"server.jira":                                      testAdminPolicyDeny,
	"server.jira.site_url":                             testAdminPolicyDeny,
	"server.jira.cloud_id":                             testAdminPolicyDeny,
	"server.jira.webhooks_enabled":                     testAdminPolicyDeny,
	"server.jira.mcp_enabled":                          testAdminPolicyDeny,
	"server.jira.mcp_url":                              testAdminPolicyDeny,
	"server.jira.api_base_url":                         testAdminPolicyDeny,
	"server.jira.auth_url":                             testAdminPolicyDeny,
	"server.notification_channels":                     testAdminPolicyDeny,
	"project_defaults.default_scratchpad":              testAdminPolicyDeny,
	"server.federation.enabled":                        testAdminPolicyDeny,
	"server.federation.trusted_issuers":                testAdminPolicyDeny,
	"server.federation.algorithms":                     testAdminPolicyDeny,
	"server.federation.refresh_interval":               testAdminPolicyDeny,
	"server.federation.debounce_interval":              testAdminPolicyDeny,
	"runtimes":                                         testAdminPolicyDeny,
	"profiles":                                         testAdminPolicyDeny,
	"harness_configs":                                  testAdminPolicyDeny,
}

// testAdminFileLiveKeyPolicy classifies every file-live key (fileLiveKeys:
// file-routed keys applied without a restart). All are deny; they are
// writable only on workstation hubs, which the test admin tier excludes.
var testAdminFileLiveKeyPolicy = map[string]testAdminPolicy{
	"server.log_level":       testAdminPolicyDeny,
	"auto_inject_gcloud_adc": testAdminPolicyDeny,
	"schema_version":         testAdminPolicyDeny,
}

// testAdminExperimentPolicy classifies every registered experiment. All
// are deny: test identities never change an experiment.
var testAdminExperimentPolicy = map[string]testAdminPolicy{
	experiments.FederationProjectVisitors:       testAdminPolicyDeny,
	experiments.AsyncAgentLaunch:                testAdminPolicyDeny,
	experiments.AsyncAgentStart:                 testAdminPolicyDeny,
	experiments.MessageDeliveryStatus:           testAdminPolicyDeny,
	experiments.AgentDelegation:                 testAdminPolicyDeny,
	experiments.K8sNFSHome:                      testAdminPolicyDeny,
	experiments.CloudRunNativeIdentity:          testAdminPolicyDeny,
	experiments.CloudRunEphemeralAgents:         testAdminPolicyDeny,
	experiments.K8sWorkloadIdentitySetup:        testAdminPolicyDeny,
	experiments.FlatRuntimeBrokers:              testAdminPolicyDeny,
	experiments.FlatCloudRunTarget:              testAdminPolicyDeny,
	experiments.Artifacts:                       testAdminPolicyDeny,
	"hub.conduit":                               testAdminPolicyDeny,
	experiments.ConduitDeliver:                  testAdminPolicyDeny,
	experiments.ExecSchedules:                   testAdminPolicyDeny,
	experiments.Decisions:                       testAdminPolicyDeny,
	experiments.InboxDashboard:                  testAdminPolicyDeny,
	experiments.ChatRetention:                   testAdminPolicyDeny,
	experiments.DecisionRetention:               testAdminPolicyDeny,
	experiments.ConversationWatch:               testAdminPolicyDeny,
	experiments.AgentEdit:                       testAdminPolicyDeny,
	experiments.AgentEditHeld:                   testAdminPolicyDeny,
	experiments.AttachmentArtifacts:             testAdminPolicyDeny,
	experiments.AgentPlugins:                    testAdminPolicyDeny,
	experiments.PortView:                        testAdminPolicyDeny,
	experiments.AgentBadges:                     testAdminPolicyDeny,
	experiments.SSEHiddenTabClose:               testAdminPolicyDeny,
	experiments.TerminalKeyBar:                  testAdminPolicyDeny,
	experiments.AgentsColumnPicker:              testAdminPolicyDeny,
	experiments.SecretRotation:                  testAdminPolicyDeny,
	experiments.ContentHashV2:                   testAdminPolicyDeny,
	experiments.LifecycleEvents:                 testAdminPolicyDeny,
	experiments.ArtifactReviewEditor:            testAdminPolicyDeny,
	experiments.ArtifactManageAccess:            testAdminPolicyDeny,
	experiments.ArtifactSponsorReviewGrant:      testAdminPolicyDeny,
	experiments.SkillContentHashV2:              testAdminPolicyDeny,
	experiments.UserDeleteForceCascade:          testAdminPolicyDeny,
	experiments.ArtifactArchive:                 testAdminPolicyDeny,
	experiments.ImageTagSetting:                 testAdminPolicyDeny,
	experiments.ImageTagVersionDefault:          testAdminPolicyDeny,
	experiments.IdleSuspend:                     testAdminPolicyDeny,
	experiments.NativeSuspend:                   testAdminPolicyDeny,
	experiments.ReincarnateHarnessSwitch:        testAdminPolicyDeny,
	experiments.RuntimeOrphanReconcile:          testAdminPolicyDeny,
	experiments.ArtifactsOpenReviewCheck:        testAdminPolicyDeny,
	experiments.ArtifactsReviewDrafts:           testAdminPolicyDeny,
	experiments.ArtifactsTransfer:               testAdminPolicyDeny,
	experiments.ArtifactsReviewRequests:         testAdminPolicyDeny,
	experiments.ProjectSelfLeave:                testAdminPolicyDeny,
	experiments.WelcomeProject:                  testAdminPolicyDeny,
	experiments.SystemOne:                       testAdminPolicyDeny,
	experiments.SystemOneEvaluate:               testAdminPolicyDeny,
	experiments.GitHubTriggers:                  testAdminPolicyDeny,
	experiments.JiraIntegration:                 testAdminPolicyDeny,
	experiments.Triggers:                        testAdminPolicyDeny,
	experiments.MessagePolicies:                 testAdminPolicyDeny,
	experiments.EffectivePermissions:            testAdminPolicyDeny,
	experiments.AdminManagedBrokers:             testAdminPolicyDeny,
	experiments.CustomDefaultUserRole:           testAdminPolicyDeny,
	experiments.TemplateConfigValidation:        testAdminPolicyDeny,
	experiments.TemplateDriftWarning:            testAdminPolicyDeny,
	experiments.AgentSecrets:                    testAdminPolicyDeny,
	experiments.CodeSpanMentions:                testAdminPolicyDeny,
	experiments.ViewAsMember:                    testAdminPolicyDeny,
	experiments.ExecContainers:                  testAdminPolicyDeny,
	experiments.CommandRequests:                 testAdminPolicyDeny,
	experiments.SuspendScreen:                   testAdminPolicyDeny,
	experiments.AgentMoveBundle:                 testAdminPolicyDeny,
	experiments.AccessConstraints:               testAdminPolicyDeny,
	experiments.NeverSuspend:                    testAdminPolicyDeny,
	experiments.TokenomicsUsageLedger:           testAdminPolicyDeny,
	experiments.TokenomicsTokenBudgets:          testAdminPolicyDeny,
	experiments.TokenomicsTrajectoryCapture:     testAdminPolicyDeny,
	experiments.AgentPolicyLimitCeilings:        testAdminPolicyDeny,
	experiments.AgentPolicyTelemetryEnforcement: testAdminPolicyDeny,
	experiments.AgentPolicyDurationBackstop:     testAdminPolicyDeny,
	experiments.LargeUploads:                    testAdminPolicyDeny,
	// All experiments are deny for test identities (admin tier design §3.6.1);
	// a human admin enables hub.mcp_server for live E2E.
	experiments.MCPServer:              testAdminPolicyDeny,
	experiments.ConversationLifecycle:  testAdminPolicyDeny,
	experiments.GitHubExtraRepos:       testAdminPolicyDeny,
	experiments.SCMMultiProvider:       testAdminPolicyDeny,
	experiments.ProjectSSHKey:          testAdminPolicyDeny,
	experiments.ProjectTemplateBundles: testAdminPolicyDeny,
}

// testAdminPolicyInputs are the vocabularies the classification must cover.
// testAdminPolicyProblems checks a set of inputs, so a test can add an
// unclassified entry and see it reported.
type testAdminPolicyInputs struct {
	Permissions      []string
	LegacyRoutes     []string
	SettingsSections []string
	SettingsKeys     []string
	FileLiveKeys     []string
	Experiments      []string
}

// currentTestAdminPolicyInputs reads the vocabularies of this binary: the
// permission registry, the legacy admin routes of the route table (plus
// the requireAdminAt sites), the operational settings registry, the
// file-live keys and the experiment registry.
func currentTestAdminPolicyInputs() testAdminPolicyInputs {
	var in testAdminPolicyInputs
	for _, p := range permissions.Registry {
		in.Permissions = append(in.Permissions, p.ID)
	}
	in.LegacyRoutes = append(in.LegacyRoutes, legacyAdminRouteIDs()...)
	in.LegacyRoutes = append(in.LegacyRoutes, testAdminRequireAdminAtSites...)
	for _, sec := range opsettings.Registry {
		in.SettingsSections = append(in.SettingsSections, sec.Name)
		in.SettingsKeys = append(in.SettingsKeys, sec.KoanfPaths...)
	}
	for k := range fileLiveKeys {
		in.FileLiveKeys = append(in.FileLiveKeys, k)
	}
	for _, e := range experiments.Default().All() {
		in.Experiments = append(in.Experiments, e.Name)
	}
	return in
}

// testAdminRequireAdminAtSites are the site names handlers pass to
// requireAdminAt (the census pins this list against the code).
var testAdminRequireAdminAtSites = []string{"agents.hold.lift", "users.sessions.revoke"}

// legacyAdminRouteIDs returns the RouteID of every RouteHubAdmin route
// without a declared permission: the routes whose guard falls back to
// requireAdmin.
func legacyAdminRouteIDs() []string {
	var out []string
	for _, meta := range routeMetadataTable {
		if meta.Classification == RouteHubAdmin && meta.Permission == "" {
			out = append(out, meta.RouteID)
		}
	}
	sort.Strings(out)
	return out
}

// testAdminPolicyProblems returns one line per unclassified entry, per
// entry with a value other than allow or deny, and per stale entry (a
// classification for something that no longer exists). An empty result
// means the classification is complete.
func testAdminPolicyProblems(in testAdminPolicyInputs) []string {
	var problems []string
	check := func(kind string, names []string, table map[string]testAdminPolicy) {
		seen := map[string]bool{}
		for _, n := range names {
			seen[n] = true
			p, ok := table[n]
			switch {
			case !ok:
				problems = append(problems, fmt.Sprintf("%s %q has no TestAdminPolicy classification", kind, n))
			case p != testAdminPolicyAllow && p != testAdminPolicyDeny:
				problems = append(problems, fmt.Sprintf("%s %q has an invalid TestAdminPolicy %q", kind, n, p))
			}
		}
		for n := range table {
			if !seen[n] {
				problems = append(problems, fmt.Sprintf("%s %q is classified but does not exist (stale TestAdminPolicy entry)", kind, n))
			}
		}
	}
	check("permission", in.Permissions, testAdminPermissionPolicy)
	check("legacy admin route", in.LegacyRoutes, testAdminLegacyRoutePolicy)
	check("settings section", in.SettingsSections, testAdminSettingsSectionPolicy)
	check("settings key", in.SettingsKeys, testAdminSettingsKeyPolicy)
	check("file-live key", in.FileLiveKeys, testAdminFileLiveKeyPolicy)
	check("experiment", in.Experiments, testAdminExperimentPolicy)
	for _, id := range testAdminMustDenyPermissions {
		if testAdminPermissionPolicy[id] != testAdminPolicyDeny {
			problems = append(problems, fmt.Sprintf("permission %q is in the initial deny set but is not classified deny", id))
		}
	}
	for id, p := range testAdminPermissionPolicy {
		for _, prefix := range testAdminMustDenyPermissionPrefixes {
			if strings.HasPrefix(id, prefix) && p != testAdminPolicyDeny {
				problems = append(problems, fmt.Sprintf("permission %q (%s*) must be classified deny", id, prefix))
			}
		}
	}
	for key, g := range testAdminRoleGatePolicy {
		if g.Policy != testAdminPolicyAllow && g.Policy != testAdminPolicyDeny {
			problems = append(problems, fmt.Sprintf("role gate %q has an invalid TestAdminPolicy %q", key, g.Policy))
		}
	}
	sort.Strings(problems)
	return problems
}

// ErrTestAdminPolicyIncomplete reports an incomplete test-admin policy
// classification.
var ErrTestAdminPolicyIncomplete = errors.New("the test-admin policy classification is incomplete")

// TestAdminPolicyComplete returns nil when every permission, legacy admin
// route, settings section and key, file-live key and experiment of this
// binary carries a TestAdminPolicy classification, and an error naming
// the gaps otherwise. The test super-admin kind (--test-mode=super-admin)
// is admitted only while it returns nil.
func TestAdminPolicyComplete() error {
	if problems := testAdminPolicyProblems(currentTestAdminPolicyInputs()); len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrTestAdminPolicyIncomplete, strings.Join(problems, "; "))
	}
	return nil
}

// testAdminPermissionDenied reports whether the test-admin policy denies
// permissionID to the admin test identity kinds. An unclassified
// permission is denied.
func testAdminPermissionDenied(permissionID string) bool {
	return testAdminPermissionPolicy[permissionID] != testAdminPolicyAllow
}

// testAdminCallerIsAdminKind reports whether the caller identified in ctx
// is an admin-kind test identity, through kindForPrincipal. It is false
// while the test admin tier is off (no admin-kind identity authenticates
// then) and for every non-user caller. A kind read error reports true, so
// callers deny (fail closed).
func (s *Server) testAdminCallerIsAdminKind(ctx context.Context) (string, bool) {
	if !s.testAdminTierOn() {
		return "", false
	}
	user := GetUserIdentityFromContext(ctx)
	if isNilIdentity(user) {
		return "", false
	}
	k, err := s.kindForPrincipal(ctx, user.ID())
	if err != nil {
		return user.ID(), true
	}
	return user.ID(), k.isTestAdmin()
}

// testAdminPolicyRefuses reports whether the role-claim admin gate key
// refuses the caller in ctx: the caller is an admin-kind test identity and
// the gate is not classified allow in testAdminRoleGatePolicy. A refusal
// writes a test_admin_policy_denial line to the test admin audit sink.
func (s *Server) testAdminPolicyRefuses(ctx context.Context, key string) bool {
	uid, adminKind := s.testAdminCallerIsAdminKind(ctx)
	if !adminKind {
		return false
	}
	return s.testAdminRoleGateRefused(ctx, uid, key)
}

// testAdminPolicyRefusesUser is testAdminPolicyRefuses for an explicit user
// ID (a gate that re-reads its actor, for example inside a transaction).
func (s *Server) testAdminPolicyRefusesUser(ctx context.Context, userID, key string) bool {
	if !s.testAdminTierOn() || userID == "" {
		return false
	}
	k, err := s.kindForPrincipal(ctx, userID)
	if err == nil && !k.isTestAdmin() {
		return false
	}
	return s.testAdminRoleGateRefused(ctx, userID, key)
}

func (s *Server) testAdminRoleGateRefused(ctx context.Context, userID, key string) bool {
	if g, ok := testAdminRoleGatePolicy[key]; ok && g.Policy == testAdminPolicyAllow {
		return false
	}
	s.recordTestAdminPolicyDenial(ctx, userID, "role_gate", key)
	return true
}

// testAdminRouteRefused reports whether the legacy admin route site
// refuses the caller in ctx (an admin-kind test identity, and the site not
// classified allow). A refusal writes a sink line.
func (s *Server) testAdminRouteRefused(ctx context.Context, site string) bool {
	uid, adminKind := s.testAdminCallerIsAdminKind(ctx)
	if !adminKind {
		return false
	}
	if testAdminLegacyRoutePolicy[site] == testAdminPolicyAllow {
		return false
	}
	if site == "" {
		site = "(unclassified)"
	}
	s.recordTestAdminPolicyDenial(ctx, uid, "legacy_route", site)
	return true
}

// testAdminSettingsKeyAllowed reports whether a settings write that
// touches key may proceed for an admin-kind test identity. key is a body
// path in the settings layout; it is matched against the classified
// settings keys, the file-live keys and the section names (a key matches
// a classified key it equals or nests under). Unmatched keys are denied.
func testAdminSettingsKeyAllowed(key string) bool {
	best, bestPolicy := "", testAdminPolicyDeny
	consider := func(table map[string]testAdminPolicy) {
		for k, p := range table {
			if (key == k || strings.HasPrefix(key, k+".")) && len(k) > len(best) {
				best, bestPolicy = k, p
			}
		}
	}
	consider(testAdminSettingsKeyPolicy)
	consider(testAdminFileLiveKeyPolicy)
	consider(testAdminSettingsSectionPolicy)
	return best != "" && bestPolicy == testAdminPolicyAllow
}

// testAdminExperimentAllowed reports whether an admin-kind test identity
// may change the named experiment. Unclassified names are denied.
func testAdminExperimentAllowed(name string) bool {
	return testAdminExperimentPolicy[name] == testAdminPolicyAllow
}

// rejectTestAdminSettingsWrite answers 403 and returns true when the
// caller is an admin-kind test identity and the write touches any settings
// key, section or experiment the test-admin policy does not allow. keys
// are settings keys or section names; names are experiment names. An
// empty write by such a caller is refused as well (nothing is classified
// allow for an unnamed key). Every settings and experiment write path
// calls it before anything is applied.
func (s *Server) rejectTestAdminSettingsWrite(w http.ResponseWriter, r *http.Request, keys, names []string) bool {
	uid, adminKind := s.testAdminCallerIsAdminKind(r.Context())
	if !adminKind {
		return false
	}
	var refused []string
	for _, k := range keys {
		if !testAdminSettingsKeyAllowed(k) {
			refused = append(refused, k)
		}
	}
	for _, n := range names {
		if !testAdminExperimentAllowed(n) {
			refused = append(refused, "experiment:"+n)
		}
	}
	if len(keys) == 0 && len(names) == 0 {
		refused = append(refused, "(empty)")
	}
	if len(refused) == 0 {
		return false
	}
	sort.Strings(refused)
	s.recordTestAdminPolicyDenial(r.Context(), uid, "settings", strings.Join(refused, ","))
	writeError(w, http.StatusForbidden, ErrCodeForbidden,
		"test identities with admin roles cannot change hub settings or experiments",
		map[string]interface{}{"reason": testAdminReasonPolicyDenied})
	return true
}

// testAdminReasonPolicyDenied is the details.reason of a test-admin policy
// refusal written by a handler.
const testAdminReasonPolicyDenied = "test_admin_policy"

// settingsBodyKeys returns the dotted path of every object member a JSON
// settings write body carries. A path that matches no classified key is
// denied by testAdminSettingsKeyAllowed, so the request layout need not
// equal the settings layout for the refusal to hold.
func settingsBodyKeys(rawBody []byte) []string {
	var out []string
	for _, p := range settingsBodyKeyPaths(rawBody) {
		out = append(out, strings.Join(p, "."))
	}
	sort.Strings(out)
	return out
}

// errTestAdminSettingsRefused is returned by testAdminSettingsWriteGuard.
var errTestAdminSettingsRefused = errors.New("test identities with admin roles cannot change hub settings")

// testAdminSettingsWriteGuard is the operational settings write guard: an
// admin-kind test identity may write a section only when the section is
// classified allow. Writes made without an admin-kind caller in ctx (human
// requests, startup and background reconciliation) pass.
func (s *Server) testAdminSettingsWriteGuard(ctx context.Context, section string) error {
	uid, adminKind := s.testAdminCallerIsAdminKind(ctx)
	if !adminKind {
		return nil
	}
	if testAdminSettingsSectionPolicy[section] == testAdminPolicyAllow {
		return nil
	}
	s.recordTestAdminPolicyDenial(ctx, uid, "settings", "section:"+section)
	return fmt.Errorf("%w: section %s", errTestAdminSettingsRefused, section)
}

// testAdminRootScopes is the dispatch-time material clamp for an agent
// rooted at an admin-kind test identity. The provenance root is
// Ancestry[0] (set by the hub), or the owner when the agent has no
// ancestry, read through kindForPrincipal. It reports whether the agent is
// restricted and, if so, which material scopes it may receive:
//   - hub and runtime_broker scope: never (the test-admin policy denies hub
//     secret and environment reads, so injecting them into a test admin's
//     agents would reopen that);
//   - project scope: only where the root is a member of the agent's
//     project, by the same rule as the runtime material precheck
//     (checkEffectiveMembership, material_runtime.go check 5, where system
//     authority does not admit an admin-kind root);
//   - user scope: only when the agent's owner is the root (material keyed
//     on the owner is the root's own).
//
// A kind or membership read error allows no scope (fail closed). Agents
// with a human root are not restricted. Blast radius of that fail-closed
// choice: a transient kind-read fault withholds the material of a
// human-rooted agent too, for that one dispatch (the kind is unknown, so
// the root is not treated as human); the next dispatch reads the kind
// again.
func (d *HTTPAgentDispatcher) testAdminRootScopes(ctx context.Context, agent *store.Agent) (restricted bool, allowed map[string]bool, root string) {
	if d.authzService == nil || agent == nil {
		return false, nil, ""
	}
	root = agent.OwnerID
	if len(agent.Ancestry) > 0 {
		root = agent.Ancestry[0]
	}
	if root == "" {
		return false, nil, ""
	}
	caged, err := d.authzService.principalIsCagedTestAdmin(ctx, root)
	if err == nil && !caged {
		return false, nil, root
	}
	allowed = map[string]bool{}
	if err != nil {
		return true, allowed, root
	}
	if agent.OwnerID == root {
		allowed[store.ScopeUser] = true
		allowed[store.ScopeAgent] = true
	}
	// Project-scope secrets are material: the project-viewer role
	// alone does not admit them (ptone/scion#5519, AdmitsBeyondViewer).
	if m := checkEffectiveMembership(ctx, d.store, d.authzService, root, agent.ProjectID); m.Err == nil && m.AdmitsBeyondViewer() {
		allowed[store.ScopeProject] = true
		allowed[store.ScopeAgent] = true
	}
	return true, allowed, root
}

// applyTestAdminSecretScopes applies a testAdminRootScopes result, supplied
// by the caller, to the secrets secretBackend.Resolve returned. Every
// start-time site evaluates testAdminRootScopes once (testAdminScopesFor)
// and passes the same result here and to the owner material chain rule's
// keep decision (resolveSecrets for the first pass, resolveAsNeededForKeys
// for the as_needed pass; the launch selection applies it before it
// fetches any value): when restricted, it keeps
// only secrets of an allowed scope and reports the withheld scopes.
func (d *HTTPAgentDispatcher) applyTestAdminSecretScopes(ctx context.Context, agent *store.Agent, resolved []secret.SecretWithValue, restricted bool, allowed map[string]bool, root string) []secret.SecretWithValue {
	if !restricted || len(resolved) == 0 {
		return resolved
	}
	out := resolved[:0:0]
	var withheld []string
	seen := map[string]bool{}
	for _, sv := range resolved {
		if allowed[sv.Scope] {
			out = append(out, sv)
			continue
		}
		if !seen[sv.Scope] {
			seen[sv.Scope] = true
			withheld = append(withheld, sv.Scope)
		}
	}
	if len(withheld) > 0 {
		d.authzService.reportTestAdminPolicyDenial(ctx, root, "secrets", "agent:"+agent.ID+" project:"+agent.ProjectID+" withheld scopes:"+strings.Join(withheld, ","))
	}
	return out
}

// envScopesForDispatch is envScopesInPrecedenceOrder with testAdminRootScopes
// applied: the env var scopes an agent rooted at an admin-kind test
// identity may receive. Every dispatch env read uses it (first pass,
// as_needed pass); the TZ chain (resolveStorageTZ)
// reads only TZ and keeps every scope.
func (d *HTTPAgentDispatcher) envScopesForDispatch(ctx context.Context, agent *store.Agent) []store.EnvVarFilter {
	var filters []store.EnvVarFilter
	if isShellAgent(agent) {
		// Shell execution containers receive only the owning user's user-scope
		// env vars (plus reserved SCION_* control variables), never project,
		// broker, hub, or progeny env (ptone/scion#8817 H2).
		if agent.OwnerID != "" {
			filters = []store.EnvVarFilter{{Scope: store.ScopeUser, ScopeID: agent.OwnerID}}
		}
	} else {
		filters = d.envScopesInPrecedenceOrder(agent)
	}
	restricted, allowed, root := d.testAdminRootScopes(ctx, agent)
	if !restricted {
		return filters
	}
	out := filters[:0:0]
	var withheld []string
	for _, f := range filters {
		if allowed[f.Scope] {
			out = append(out, f)
			continue
		}
		withheld = append(withheld, f.Scope)
	}
	if len(withheld) > 0 {
		d.authzService.reportTestAdminPolicyDenial(ctx, root, "env", "agent:"+agent.ID+" project:"+agent.ProjectID+" withheld scopes:"+strings.Join(withheld, ","))
	}
	return out
}
