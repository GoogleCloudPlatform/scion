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

import (
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// filterHubWideHarnessConfigGrants removes every system-scoped candidate
// binding outside catalogCrossScopeRoles (built-in hub-admin and super-admin)
// unless the target harness config is itself hub-scoped (scope "global").
//
// ptone/scion#1916 / ptone/scion#10374: a non-admin system-scope role
// (built-in hub-member/hub-viewer or any custom system-scope role) must not be
// able to read another user's user-scoped harness config, or another project's
// project-scoped harness config, merely because the role carries
// harness_config.read/harness_config.list at system scope. That grant is meant
// to cover the hub-wide catalog only — mirrors FilterHubWideSkillGrants
// (ptone/scion#1901), which established the same rule for skills.
//
// Left untouched, by construction:
//   - Project-scoped bindings (project-member/owner/admin): already
//     correctly contained by the kernel's scope containment check
//     (scopeApplies), which only applies a project-scoped grant when its
//     ScopeID matches the resource's project.
//   - Elevated built-in system-scoped roles (catalogCrossScopeRoles: hub-admin,
//     super-admin): retained for cross-scope visibility.
//   - The resource-owner relationship grant (EvaluateRelationshipCandidates),
//     evaluated separately after the kernel: an owner keeps access to their
//     own user-scoped harness config even once system-scoped catalog grants no
//     longer apply to it here.
//
// harnessConfigScope is the harness config's own Scope value
// (store.HarnessConfigScope*), taken from Resource.ScopeKind. This fails
// closed, mirroring FilterHubWideSkillGrants: only "global" is exempt.
// Project, user, an empty string, and any future or unrecognized value are
// all filtered like project/user. Every ad hoc "harness_config" Resource
// must be built through HarnessConfigResource or harnessConfigScopeResource
// (never a bare literal) so ScopeKind is always set correctly — see
// TestHarnessConfigResourceLiterals_AllUseCanonicalConstructor.
func filterHubWideHarnessConfigGrants(candidates []authzkernel.CandidateBinding, roleDefs map[string]*authzkernel.RolePermissions, harnessConfigScope string) []authzkernel.CandidateBinding {
	return filterHubWideCatalogGrants(candidates, roleDefs, harnessConfigScope, store.HarnessConfigScopeGlobal)
}
