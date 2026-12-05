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
	"go/token"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The view-as-member clamp must apply on every path that builds a
// testFixtureGrantClamp outside the service's own store wrap. Round 1 of the
// A3-p1b seam split built two of them (the batch preload and
// clampTestIdentityBindings) without the Callers seam, which silently dropped
// the clamp: an admin in a view-as-member session kept their system-scoped
// authority. This is the behavioural pin: a super-admin-only admin in a
// view-as-member context sees no system binding beyond hub-member/hub-viewer
// on each path, and the control without the marker still holds super-admin
// (so the test cannot pass vacuously).
func TestViewAsMemberClamp_AppliesOnEveryClampPath(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	admin := makeHubRoleUser(t, s, tid("vam-clamp-admin"), "VAM Admin", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	principals := []store.PrincipalRef{{Type: store.RoleBindingPrincipalUser, ID: admin.ID}}
	raw, err := s.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	require.NoError(t, err)

	systemRoleNames := func(t *testing.T, bindings []*store.RoleBinding) []string {
		t.Helper()
		var names []string
		for _, b := range bindings {
			if b == nil || b.ScopeType != store.RoleScopeSystem {
				continue
			}
			rd, err := s.GetRoleDefinition(ctx, b.RoleDefinitionID)
			require.NoError(t, err)
			names = append(names, rd.Name)
		}
		return names
	}
	require.Contains(t, systemRoleNames(t, raw), store.SystemRoleSuperAdmin, "fixture: the admin holds super-admin")

	vam := contextWithViewAsMember(ctx, admin.ID)
	requireMemberView := func(t *testing.T, bindings []*store.RoleBinding) {
		t.Helper()
		names := systemRoleNames(t, bindings)
		require.NotEmpty(t, names, "the member view keeps a hub-member binding")
		for _, n := range names {
			assert.NotEqual(t, store.SystemRoleSuperAdmin, n, "super-admin must be clamped away in a view-as-member session")
			assert.Contains(t, []string{store.SystemRoleHubMember, store.SystemRoleHubViewer}, n)
		}
	}

	preload := func(t *testing.T, c context.Context) []*store.RoleBinding {
		t.Helper()
		out, err := srv.authzService.PreloadUserAuthzInputs(c, map[string]*store.User{admin.ID: admin})
		require.NoError(t, err)
		require.NotNil(t, out[admin.ID])
		require.NoError(t, out[admin.ID].Err())
		return out[admin.ID].Bindings()
	}

	t.Run("preload", func(t *testing.T) {
		assert.Contains(t, systemRoleNames(t, preload(t, ctx)), store.SystemRoleSuperAdmin, "control: no marker, no clamp")
		requireMemberView(t, preload(t, vam))
	})

	t.Run("clampTestIdentityBindings with authz service", func(t *testing.T) {
		ctrl, err := clampTestIdentityBindings(ctx, s, srv.authzService, principals, raw)
		require.NoError(t, err)
		assert.Contains(t, systemRoleNames(t, ctrl), store.SystemRoleSuperAdmin, "control: no marker, no clamp")
		got, err := clampTestIdentityBindings(vam, s, srv.authzService, principals, raw)
		require.NoError(t, err)
		requireMemberView(t, got)
	})

	t.Run("clampTestIdentityBindingsWith without authz service", func(t *testing.T) {
		ctrl, err := clampTestIdentityBindingsWith(ctx, s, baseDeps{}, nil, principals, raw)
		require.NoError(t, err)
		assert.Contains(t, systemRoleNames(t, ctrl), store.SystemRoleSuperAdmin, "control: no marker, no clamp")
		got, err := clampTestIdentityBindingsWith(vam, s, baseDeps{}, nil, principals, raw)
		require.NoError(t, err)
		requireMemberView(t, got)
	})

	t.Run("hubClampBindingsForUser", func(t *testing.T) {
		ctrl, err := hubClampBindingsForUser(ctx, s, nil, admin.ID, raw)
		require.NoError(t, err)
		assert.Contains(t, systemRoleNames(t, ctrl), store.SystemRoleSuperAdmin, "control: no marker, no clamp (nil authz)")
		got, err := hubClampBindingsForUser(vam, s, nil, admin.ID, raw)
		require.NoError(t, err)
		requireMemberView(t, got)

		ctrl, err = hubClampBindingsForUser(ctx, s, srv.authzService, admin.ID, raw)
		require.NoError(t, err)
		assert.Contains(t, systemRoleNames(t, ctrl), store.SystemRoleSuperAdmin, "control: no marker, no clamp (with authz)")
		got, err = hubClampBindingsForUser(vam, s, srv.authzService, admin.ID, raw)
		require.NoError(t, err)
		requireMemberView(t, got)
	})

	t.Run("hubClampTestIdentityBindings", func(t *testing.T) {
		ctrl, err := hubClampTestIdentityBindings(ctx, s, nil, principals, raw)
		require.NoError(t, err)
		assert.Contains(t, systemRoleNames(t, ctrl), store.SystemRoleSuperAdmin, "control: no marker, no clamp (nil authz)")
		got, err := hubClampTestIdentityBindings(vam, s, nil, principals, raw)
		require.NoError(t, err)
		requireMemberView(t, got)

		ctrl, err = hubClampTestIdentityBindings(ctx, s, srv.authzService, principals, raw)
		require.NoError(t, err)
		assert.Contains(t, systemRoleNames(t, ctrl), store.SystemRoleSuperAdmin, "control: no marker, no clamp (with authz)")
		got, err = hubClampTestIdentityBindings(vam, s, srv.authzService, principals, raw)
		require.NoError(t, err)
		requireMemberView(t, got)
	})

	t.Run("nil authz and nil callers grant nothing", func(t *testing.T) {
		got, err := clampTestIdentityBindings(vam, s, nil, principals, raw)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

// Every non-test testFixtureGrantClamp literal must set callers, so a new
// construction site cannot silently build a clamp that cannot read the
// view-as-member marker.
func TestTestFixtureGrantClampLiteralsSetCallers(t *testing.T) {
	sites := 0
	a3HubSources(t, func(rel string, src []byte) {
		bad, n, err := clampLiteralsMissingCallers(rel, src)
		require.NoError(t, err, rel)
		sites += n
		assert.Empty(t, bad, "testFixtureGrantClamp literal without callers in %s", rel)
	})
	assert.GreaterOrEqual(t, sites, 3, "the guard saw the production clamp literals")

	bad, n, _ := clampLiteralsMissingCallers("planted.go", []byte("package x\nfunc f() { _ = &testFixtureGrantClamp{Store: s} }\n"))
	assert.Equal(t, 1, n)
	assert.Len(t, bad, 1, "planted literal without callers is flagged")
	bad, _, _ = clampLiteralsMissingCallers("planted.go", []byte("package x\nfunc f() { _ = &testFixtureGrantClamp{Store: s, callers: c} }\n"))
	assert.Empty(t, bad)
}

// clampLiteralsMissingCallers returns the positions of testFixtureGrantClamp
// composite literals in src that do not set callers, and the literal count.
func clampLiteralsMissingCallers(rel string, src []byte) (missing []string, literals int, err error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, 0, err
	}
	ast.Inspect(f, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		name := a3TypeName(cl.Type)
		if name != "testFixtureGrantClamp" && name != "TestFixtureGrantClamp" {
			return true
		}
		literals++
		set := false
		for _, el := range cl.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "callers" {
					set = true
				}
			}
		}
		if !set {
			missing = append(missing, fset.Position(cl.Pos()).String())
		}
		return true
	})
	return missing, literals, nil
}
