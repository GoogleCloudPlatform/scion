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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// GlobalCatalogScopeKind returns the hub-wide ("global") scope value for
// catalog resource types (skill, template, harness_config), and "" for all
// other resource types. Shared by routeGuardTarget and MintTimeSystemGrant so
// hub-level catalog operations (such as skill.register and *_create_global)
// pass the same global ScopeKind into ApplyHubWideScopeFilters on both decide
// and mint-time paths.
func GlobalCatalogScopeKind(resourceType string) string {
	switch resourceType {
	case permissions.ResourceSkill:
		return store.SkillScopeGlobal
	case permissions.ResourceTemplate:
		return store.TemplateScopeGlobal
	case permissions.ResourceHarnessConfig:
		return store.HarnessConfigScopeGlobal
	default:
		return ""
	}
}

// Hub-level target adapters.
//
// A hub-level target resolves to the hub scope only through the adapters in
// this file, chosen by trusted server code for each operation. A request
// without this evidence resolves to an unknown target scope, and the bearer
// gate denies it. No call site falls back to treating a parentless resource
// as hub-level.

// HubScopedResource returns the canonical target for an instance-level hub
// resource: role definitions, role bindings, access constraints, quota and
// entitlement records, user records, groups without a project parent,
// hub-scoped GCP service accounts, skill registries, the hub-wide agent
// stop-all target and hub-scoped secrets. ResolveTargetScope classifies it
// as the hub scope through its explicit system parent.
//
// The authorization kernel treats a system parent the same as no parent
// (ProjectIDForResource and ResourceProjectScope return no project for
// either), and IsHubScopedResource accepts both shapes, so session
// decisions do not depend on which shape a caller builds.
func HubScopedResource(resourceType, id string) authzkernel.Resource {
	return authzkernel.Resource{Type: resourceType, ID: id, ParentType: "system"}
}

// IsHubScopedResource reports whether a resource is hub-scoped by its own
// record: it has no project parent, either because it carries no parent or
// because it carries an explicit system parent with no parent ID. It is the
// one predicate for this shape; relationship rules that apply only to
// hub-scoped records use it so both shapes give the same decision.
func IsHubScopedResource(r authzkernel.Resource) bool {
	if r.ParentID != "" {
		return false
	}
	return r.ParentType == "" || r.ParentType == "system"
}

// HubCollectionEvidence declares a collection-level request at the hub
// scope for permissionID, such as a hub-wide list or a hub-level create.
// It must be built by server code that knows which operation it runs,
// never from a request field. ResolveTargetScope accepts it only when the
// target names no instance and permissionID's collection classes
// (permissions.CollectionTargetClasses) include a hub-reachable class, and
// the bearer gate accepts it only for the exact permission evaluated.
func HubCollectionEvidence(permissionID string) TargetScopeEvidence {
	return TargetScopeEvidence{IsCollectionLevel: true, CollectionScope: TargetScopeHub, PermissionID: permissionID}
}

// ProjectCollectionEvidence declares a collection-level request inside an
// existing project for permissionID, such as creating or listing resources
// in that project. The same rules as HubCollectionEvidence apply, with the
// project-scoped class required instead.
func ProjectCollectionEvidence(permissionID, projectID string) TargetScopeEvidence {
	return TargetScopeEvidence{IsCollectionLevel: true, CollectionScope: TargetScopeProject, CollectionProjectID: projectID, PermissionID: permissionID}
}
