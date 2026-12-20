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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScopesForRole_None(t *testing.T) {
	scopes := ScopesForRole(AgentRoleNone)
	assert.Nil(t, scopes)
}

func TestScopesForRole_ReadOnly(t *testing.T) {
	scopes := ScopesForRole(AgentRoleReadOnly)
	require.Len(t, scopes, 3)
	assert.Equal(t, ScopeProjectRead, scopes[0])
	// Self-only: updateAgentStatus admits only the bearer's own ID.
	assert.Equal(t, ScopeAgentStatusUpdate, scopes[1])
	// Ceiling-optional: see ceilingOptionalRoleScopes.
	assert.Equal(t, ScopeProjectArtifactRead, scopes[2])
}

func TestScopesForRole_Baseline(t *testing.T) {
	scopes := ScopesForRole(AgentRoleBaseline)
	require.Len(t, scopes, 11)

	// Must include these scopes
	assert.Contains(t, scopes, ScopeProjectRead)
	assert.Contains(t, scopes, ScopeAgentStatusUpdate)
	assert.Contains(t, scopes, ScopeAgentTokenRefresh)
	assert.Contains(t, scopes, ScopeAgentNotify)
	assert.Contains(t, scopes, ScopeAgentPortForward)
	assert.Contains(t, scopes, ScopeProjectArtifactRead)
	assert.Contains(t, scopes, ScopeProjectArtifactWrite)
	assert.Contains(t, scopes, ScopeProjectArtifactRequestReview)
	assert.Contains(t, scopes, ScopeProjectArtifactAppPublish)
	assert.Contains(t, scopes, ScopeProjectArtifactAppRespond)
	assert.Contains(t, scopes, ScopeSystemOneEvaluate)

	// Must NOT include elevated scopes
	assert.NotContains(t, scopes, ScopeAgentCreate)
	assert.NotContains(t, scopes, ScopeAgentLifecycle)
	assert.NotContains(t, scopes, ScopeProjectSecretRead)
	assert.NotContains(t, scopes, ScopeProjectTemplateWrite)
	assert.NotContains(t, scopes, ScopeProjectSkillWrite)
}

func TestScopesForRole_Full(t *testing.T) {
	scopes := ScopesForRole(AgentRoleFull)
	require.Len(t, scopes, 18)
	assert.Contains(t, scopes, ScopeProjectArtifactWrite)
	assert.Contains(t, scopes, ScopeProjectArtifactRequestReview)
	assert.Contains(t, scopes, ScopeProjectArtifactAppPublish)
	assert.Contains(t, scopes, ScopeProjectArtifactAppRespond)
	assert.Contains(t, scopes, ScopeSystemOneEvaluate)

	// Must include everything in baseline
	assert.Contains(t, scopes, ScopeProjectRead)
	assert.Contains(t, scopes, ScopeAgentStatusUpdate)
	assert.Contains(t, scopes, ScopeAgentTokenRefresh)
	assert.Contains(t, scopes, ScopeAgentNotify)
	assert.Contains(t, scopes, ScopeAgentPortForward)

	// Plus elevated scopes
	assert.Contains(t, scopes, ScopeAgentCreate)
	// ptone/scion#2339: gcp_service_account.assign has its own agent scope,
	// distinct from ScopeAgentCreate. AgentRoleFull carries both, so role=full
	// keeps authorizing both agent creation and service-account assignment.
	assert.Contains(t, scopes, ScopeAgentSAAssign)
	assert.Contains(t, scopes, ScopeAgentLifecycle)
	assert.Contains(t, scopes, ScopeProjectSecretRead)
	assert.Contains(t, scopes, ScopeProjectTemplateWrite)
	assert.Contains(t, scopes, ScopeProjectSkillWrite)
	assert.Contains(t, scopes, ScopeAgentSetMessageMode)
	assert.Contains(t, scopes, ScopeProjectArtifactRead)
}

func TestScopesForRole_InvalidDefault(t *testing.T) {
	// Unknown role strings should fail closed to none scopes
	scopes := ScopesForRole(AgentRole("unknown-role"))
	assert.Nil(t, scopes)
}

func TestScopesForRole_EmptyStringDefaultsToNone(t *testing.T) {
	// Empty string (missing stored role) fails closed to no scopes.
	scopes := ScopesForRole(AgentRole(""))
	assert.Nil(t, scopes)
}

// TestAgentAuthoringFloorScope_MatchesBaselineFloor pins the coupling between
// agentAuthoringFloorScope and the stock agent roles (Stage 2 §4.3,
// ptone/scion#8065): readonly and none MUST NOT hold it, baseline and full
// MUST hold it, and it MUST NOT be ceiling-optional (so every minted
// baseline/full token carries it).
func TestAgentAuthoringFloorScope_MatchesBaselineFloor(t *testing.T) {
	assert.NotContains(t, ScopesForRole(AgentRoleNone), agentAuthoringFloorScope)
	assert.NotContains(t, ScopesForRole(AgentRoleReadOnly), agentAuthoringFloorScope)
	assert.Contains(t, ScopesForRole(AgentRoleBaseline), agentAuthoringFloorScope)
	assert.Contains(t, ScopesForRole(AgentRoleFull), agentAuthoringFloorScope)
	assert.False(t, authz.CeilingOptionalRoleScopes[agentAuthoringFloorScope],
		"agentAuthoringFloorScope must remain a non-optional baseline scope")
}

func TestValidAgentRole(t *testing.T) {
	// All four stock roles are valid
	assert.True(t, ValidAgentRole(AgentRoleNone))
	assert.True(t, ValidAgentRole(AgentRoleReadOnly))
	assert.True(t, ValidAgentRole(AgentRoleBaseline))
	assert.True(t, ValidAgentRole(AgentRoleFull))

	// Random strings are invalid
	assert.False(t, ValidAgentRole(AgentRole("")))
	assert.False(t, ValidAgentRole(AgentRole("admin")))
	assert.False(t, ValidAgentRole(AgentRole("superuser")))
	assert.False(t, ValidAgentRole(AgentRole("unknown")))
}

func TestCompareRoles(t *testing.T) {
	// none < readonly < baseline < full
	assert.Less(t, CompareRoles(AgentRoleNone, AgentRoleReadOnly), 0)
	assert.Less(t, CompareRoles(AgentRoleReadOnly, AgentRoleBaseline), 0)
	assert.Less(t, CompareRoles(AgentRoleBaseline, AgentRoleFull), 0)
	assert.Less(t, CompareRoles(AgentRoleNone, AgentRoleFull), 0)

	// Equal returns 0
	assert.Equal(t, 0, CompareRoles(AgentRoleNone, AgentRoleNone))
	assert.Equal(t, 0, CompareRoles(AgentRoleBaseline, AgentRoleBaseline))
	assert.Equal(t, 0, CompareRoles(AgentRoleFull, AgentRoleFull))

	// Reverse comparisons are positive
	assert.Greater(t, CompareRoles(AgentRoleFull, AgentRoleNone), 0)
	assert.Greater(t, CompareRoles(AgentRoleBaseline, AgentRoleReadOnly), 0)

	// Missing role data is least-privileged.
	assert.Equal(t, 0, CompareRoles(AgentRole(""), AgentRoleNone))
	assert.Less(t, CompareRoles(AgentRole(""), AgentRoleReadOnly), 0)
}

func TestMinRole(t *testing.T) {
	// Empty returns full (the default role)
	assert.Equal(t, AgentRoleFull, minRole())

	// Single role returns itself
	assert.Equal(t, AgentRoleNone, minRole(AgentRoleNone))
	assert.Equal(t, AgentRoleFull, minRole(AgentRoleFull))

	// Two roles
	assert.Equal(t, AgentRoleReadOnly, minRole(AgentRoleFull, AgentRoleReadOnly))
	assert.Equal(t, AgentRoleNone, minRole(AgentRoleBaseline, AgentRoleNone))

	// Three roles
	assert.Equal(t, AgentRoleNone, minRole(AgentRoleFull, AgentRoleBaseline, AgentRoleNone))
	assert.Equal(t, AgentRoleReadOnly, minRole(AgentRoleFull, AgentRoleReadOnly, AgentRoleBaseline))
}

func TestScopesForRole_RoleReadOnlyHasOnlyReadAndSelfStatus(t *testing.T) {
	scopes := ScopesForRole(AgentRoleReadOnly)
	assert.ElementsMatch(t, []AgentTokenScope{ScopeProjectRead, ScopeAgentStatusUpdate, ScopeProjectArtifactRead}, scopes)
	// Must NOT have elevated scopes
	for _, s := range []AgentTokenScope{
		ScopeAgentCreate, ScopeAgentLifecycle, ScopeAgentNotify, ScopeAgentPortForward,
		ScopeAgentTokenRefresh, ScopeAgentSAAssign, ScopeProjectSecretRead,
		ScopeProjectTemplateWrite, ScopeProjectSkillWrite, ScopeAgentSetMessageMode, ScopeProjectArtifactWrite,
		ScopeProjectArtifactRequestReview,
		ScopeProjectArtifactAppPublish,
		ScopeProjectArtifactAppRespond,
	} {
		assert.NotContains(t, scopes, s)
	}
}

// The status scope covers only self operations, so adding it to readonly
// does not change which bounded ceilings readonly fits: a ceiling holding
// just what project:read covers still fits it (ptone/scion#7926).
func TestReadonlyRole_StatusScopeIsSelfOperationOnly(t *testing.T) {
	for _, perm := range agentScopeCoverage([]AgentTokenScope{ScopeAgentStatusUpdate}) {
		assert.True(t, authz.SelfOperationSet[perm], "%s must be a self operation", perm)
	}
	c := store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersionV1, PermissionIDs: agentScopeCoverage([]AgentTokenScope{ScopeProjectRead})}
	assert.True(t, roleFitsCeiling(c, AgentRoleReadOnly))
}

// goldenRoleNonOptionalScopes pins the exact non-optional scopes for each
// stock agent role (ptone/scion#8324). Do NOT add a new scope here to expand
// an existing role bundle: every additive scope on an existing role MUST be
// listed in ceilingOptionalRoleScopes instead.
var goldenRoleNonOptionalScopes = map[AgentRole][]AgentTokenScope{
	AgentRoleNone: nil,
	AgentRoleReadOnly: {
		ScopeProjectRead,
		ScopeAgentStatusUpdate,
	},
	AgentRoleBaseline: {
		ScopeProjectRead,
		ScopeAgentStatusUpdate,
		ScopeAgentTokenRefresh,
		ScopeAgentNotify,
		ScopeAgentPortForward,
	},
	AgentRoleFull: {
		ScopeProjectRead,
		ScopeAgentStatusUpdate,
		ScopeAgentTokenRefresh,
		ScopeAgentNotify,
		ScopeAgentPortForward,
		ScopeAgentCreate,
		ScopeAgentSAAssign,
		ScopeAgentLifecycle,
		ScopeProjectSecretRead,
		ScopeProjectTemplateWrite,
		ScopeAgentSetMessageMode,
	},
}

func checkRoleNonOptionalScopes(bundles func(AgentRole) []AgentTokenScope, optional map[AgentTokenScope]bool) error {
	roles := []AgentRole{AgentRoleNone, AgentRoleReadOnly, AgentRoleBaseline, AgentRoleFull}
	for _, role := range roles {
		var got []AgentTokenScope
		for _, s := range bundles(role) {
			if !optional[s] {
				got = append(got, s)
			}
		}
		want := goldenRoleNonOptionalScopes[role]
		if !slices.Equal(got, want) {
			return fmt.Errorf(
				"role %q non-optional scopes changed (got %v, want %v): "+
					"every scope added to an existing role bundle MUST be listed in ceilingOptionalRoleScopes "+
					"(pkg/hub/authz_effect_ceiling.go) so pre-deploy agent JWTs and frozen bounded delegation ceilings "+
					"do not fail delegation with 403; see ScopesForRole in pkg/hub/internal/agentrole/agentrole.go and "+
					"docs-site/src/content/docs/reference/permissions-policy.md",
				role, got, want,
			)
		}
	}
	return nil
}

// TestScopesForRole_NonOptionalScopesAreFrozen enforces that adding a scope to
// an existing role bundle without listing it in ceilingOptionalRoleScopes
// fails immediately with a pointer to the additive-scope rule
// (ptone/scion#8324).
func TestScopesForRole_NonOptionalScopesAreFrozen(t *testing.T) {
	require.NoError(t, checkRoleNonOptionalScopes(agentrole.ScopesForRole, authz.CeilingOptionalRoleScopes))

	const syntheticScope AgentTokenScope = "project:test:new_capability"
	withAdded := func(role AgentRole) []AgentTokenScope {
		base := ScopesForRole(role)
		if role == AgentRoleFull {
			return append(slices.Clone(base), syntheticScope)
		}
		return base
	}

	t.Run("non-optional addition fails with pointer to rule", func(t *testing.T) {
		err := checkRoleNonOptionalScopes(withAdded, authz.CeilingOptionalRoleScopes)
		require.Error(t, err)
		assert.Contains(t, err.Error(), string(syntheticScope))
		assert.Contains(t, err.Error(), "ceilingOptionalRoleScopes")
		assert.Contains(t, err.Error(), "permissions-policy.md")
	})

	t.Run("ceiling-optional addition passes non-optional freeze", func(t *testing.T) {
		opt := map[AgentTokenScope]bool{syntheticScope: true}
		for k, v := range authz.CeilingOptionalRoleScopes {
			opt[k] = v
		}
		require.NoError(t, checkRoleNonOptionalScopes(withAdded, opt))
	})
}

func isTestingTestingExpr(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Testing" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "testing"
}

// scanWithheldRoleScopeHook recursively scans all non-test Go files under root
// for references to RoleScopesWithheldForTest and
// FilterWithheldRoleScopesForTest (both call sites and bare/aliased
// references). Because both symbols are exported from internal/agentrole, any
// package under pkg/hub/... can import them, so the scan walks the entire
// pkg/hub subtree rather than only guardScanSubdirs.
func scanWithheldRoleScopeHook(root string) (varUses map[string]int, filterUses map[string]int, badFilterCalls []string, callSites int, err error) {
	varUses = map[string]int{}
	filterUses = map[string]int{}
	fset := token.NewFileSet()
	// pkgmove:scan-covers pkg/hub/...
	// recursive walk of pkg/hub (non-test files, no SkipDir): covers every package that can import internal/agentrole.
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		f, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", rel, parseErr)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				switch n.Name {
				case "RoleScopesWithheldForTest":
					varUses[rel]++
				case "FilterWithheldRoleScopesForTest":
					filterUses[rel]++
				}
			case *ast.CallExpr:
				var fnName string
				switch fn := n.Fun.(type) {
				case *ast.Ident:
					fnName = fn.Name
				case *ast.SelectorExpr:
					fnName = fn.Sel.Name
				}
				if fnName == "FilterWithheldRoleScopesForTest" {
					if rel != "internal/agentrole/agentrole.go" || len(n.Args) != 2 || !isTestingTestingExpr(n.Args[0]) {
						badFilterCalls = append(badFilterCalls, fmt.Sprintf("%s (%s): must only be called from internal/agentrole/agentrole.go with testing.Testing() as first arg", rel, fset.Position(n.Pos())))
					}
					callSites++
				}
			}
			return true
		})
		return nil
	})
	return varUses, filterUses, badFilterCalls, callSites, err
}

// TestRoleScopeWithheldForTest_UnreachableFromProductionCode proves that the
// pre-deploy simulation hook in internal/agentrole/agentrole.go is test-only:
// outside a test binary FilterWithheldRoleScopesForTest is a no-op, and no
// non-test file anywhere under pkg/hub/... outside
// internal/agentrole/agentrole.go touches RoleScopesWithheldForTest or
// references/calls FilterWithheldRoleScopesForTest.
func TestRoleScopeWithheldForTest_UnreachableFromProductionCode(t *testing.T) {
	prev := agentrole.RoleScopesWithheldForTest
	t.Cleanup(func() { agentrole.RoleScopesWithheldForTest = prev })

	agentrole.RoleScopesWithheldForTest = nil
	full := ScopesForRole(AgentRoleFull)
	require.Contains(t, full, ScopeProjectTemplateWrite)

	agentrole.RoleScopesWithheldForTest = map[AgentTokenScope]bool{ScopeProjectTemplateWrite: true}
	assert.Equal(t, full, filterWithheldRoleScopesForTest(false, full),
		"outside a test binary (inTestBinary=false), withheld scopes must never be filtered")
	assert.NotContains(t, filterWithheldRoleScopesForTest(true, full), ScopeProjectTemplateWrite,
		"inside a test binary (inTestBinary=true), withheld scopes are filtered for pre-deploy simulation")
	agentrole.RoleScopesWithheldForTest = prev

	varUses, filterUses, badFilterCalls, callSites, err := scanWithheldRoleScopeHook(".")
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"internal/agentrole/agentrole.go": 3}, varUses)
	assert.Equal(t, map[string]int{"internal/agentrole/agentrole.go": 2}, filterUses)
	assert.Empty(t, badFilterCalls)
	assert.Equal(t, 1, callSites)

	t.Run("catches production write in nested subpackage outside guardScanSubdirs", func(t *testing.T) {
		tmp := t.TempDir()
		mutPath := filepath.Join(tmp, "hubfire", "zz_mut.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(mutPath), 0o755))
		require.NoError(t, os.WriteFile(mutPath, []byte(`package hubfire

import "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"

func mutate() { agentrole.RoleScopesWithheldForTest = nil }
`), 0o644))

		gotVar, _, _, _, scanErr := scanWithheldRoleScopeHook(tmp)
		require.NoError(t, scanErr)
		assert.Equal(t, map[string]int{"hubfire/zz_mut.go": 1}, gotVar)
	})

	t.Run("catches bare non-call reference to FilterWithheldRoleScopesForTest", func(t *testing.T) {
		tmp := t.TempDir()
		mutPath := filepath.Join(tmp, "hubfire", "zz_alias.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(mutPath), 0o755))
		require.NoError(t, os.WriteFile(mutPath, []byte(`package hubfire

import "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"

var aliasFilter = agentrole.FilterWithheldRoleScopesForTest
`), 0o644))

		_, gotFilter, _, _, scanErr := scanWithheldRoleScopeHook(tmp)
		require.NoError(t, scanErr)
		assert.Equal(t, map[string]int{"hubfire/zz_alias.go": 1}, gotFilter)
	})

	t.Run("ignores test files in nested subpackages", func(t *testing.T) {
		tmp := t.TempDir()
		testPath := filepath.Join(tmp, "hubfire", "zz_ok_test.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(testPath), 0o755))
		require.NoError(t, os.WriteFile(testPath, []byte(`package hubfire

import "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"

func helper() { agentrole.RoleScopesWithheldForTest = nil }
`), 0o644))

		gotVar, gotFilter, badCalls, gotCalls, scanErr := scanWithheldRoleScopeHook(tmp)
		require.NoError(t, scanErr)
		assert.Empty(t, gotVar)
		assert.Empty(t, gotFilter)
		assert.Empty(t, badCalls)
		assert.Zero(t, gotCalls)
	})
}
