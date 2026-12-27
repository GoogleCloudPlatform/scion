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

// The intrinsic set of token-recorded hops (uatIntrinsicPermissionIDs,
// uatHopEffectCeiling): an agent whose delegation edge was recorded from a
// user access token gets secret.deliver, env_var.deliver,
// skill_injection.deliver and secret.use on that hop, as a session-created
// agent does; the token's list still narrows every other permission.
//
// Ported from miller79/scion#199 (its test matrix, without the compiled
// cutoff): TestUATIntrinsic_DeliversOwnerSharedSecrets,
// TestUATIntrinsic_NoCutoff and TestUATIntrinsic_OtherClausesStillApply.
// The start-time user-secret ceiling composition cases are in
// start_delivery_user_secret_ceiling_test.go.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// uiTokenList is a token's frozen list as an agent edge records it: API
// actions only, none of the intrinsic permissions.
var uiTokenList = []string{"agent.create", "agent.read", "project.read"}

// uiProv is the provenance of an edge recorded from user userID's access
// token.
func uiProv(userID string) store.AuthorityProvenance {
	return store.AuthorityProvenance{
		ProvenanceVersion: store.ProvenanceVersionV1, SourcePrincipalKind: store.DelegationPrincipalUser,
		SourcePrincipalID: userID, SourceCredentialKind: store.SourceCredentialUAT, SourceCredentialID: "uat-" + userID,
	}
}

// uiUATEdge makes a recorded edge the one a create from the delegator's
// access token writes: bounded, the token's list, source uat. The ceiling
// version is kept, so a test can pass a legacy (Unspecified) list.
func uiUATEdge(ids ...string) func(e *store.DelegationEdge) {
	return func(e *store.DelegationEdge) {
		e.EffectCeiling = boundedCeiling(ids...)
		e.SourceCredentialKind = store.SourceCredentialUAT
		e.SourceCredentialID = "uat-" + e.DelegatorID
	}
}

// ---- the helper itself ---------------------------------------------------------

// TestUATIntrinsic_HopCeiling pins uatRecordedHop and uatHopEffectCeiling:
// the set is added for a token-recorded hop, for both stored ceiling
// versions, the stored ceiling is never changed, and a ceiling version
// Allows does not interpret still denies everything.
func TestUATIntrinsic_HopCeiling(t *testing.T) {
	owner := uuid.NewString()
	prov := uiProv(owner)

	for _, v := range []permissions.CeilingVersion{permissions.CeilingVersionUnspecified, permissions.CeilingVersionV1} {
		stored := store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: v, PermissionIDs: []string{"project.read", "agent.create"}}
		require.True(t, uatRecordedHop(store.DelegationPrincipalUser, owner, prov, stored))
		hop := uatHopEffectCeiling(store.DelegationPrincipalUser, owner, prov, stored)
		for _, p := range authz.UatIntrinsicPermissionIDs {
			assert.False(t, EffectCeilingAllows(stored, p, false), "version %d: the stored list lacks %s", v, p)
			assert.True(t, EffectCeilingAllows(hop, p, false), "version %d: %s is intrinsic", v, p)
			assert.True(t, uatIntrinsicDecides(store.DelegationPrincipalUser, owner, prov, stored, p), "version %d: %s", v, p)
		}
		for _, p := range []string{"project.read", "agent.create"} {
			assert.True(t, EffectCeilingAllows(hop, p, false), "the token's own list still applies")
			assert.False(t, uatIntrinsicDecides(store.DelegationPrincipalUser, owner, prov, stored, p), "%s is the token's, not the rule's", p)
		}
		assert.Equal(t, v, hop.Version, "the stored version is kept")
		assert.Equal(t, []string{"project.read", "agent.create"}, stored.PermissionIDs, "the stored ceiling is never changed")
	}

	unknown := store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersion(99), PermissionIDs: []string{"project.read"}}
	for _, p := range append([]string{"project.read"}, authz.UatIntrinsicPermissionIDs...) {
		assert.False(t, EffectCeilingAllows(uatHopEffectCeiling(store.DelegationPrincipalUser, owner, prov, unknown), p, false), "an uninterpreted version still denies %s", p)
	}

	// An inconsistent edge: the delegator is not the token's user (another
	// user, or an agent). Writers never record it; it gets no intrinsic
	// permission, so it is refused as on main.
	consistent := store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersionV1, PermissionIDs: []string{"project.read"}}
	for name, d := range map[string][2]string{
		"another user": {store.DelegationPrincipalUser, uuid.NewString()},
		"an agent":     {store.DelegationPrincipalAgent, owner},
	} {
		assert.False(t, uatRecordedHop(d[0], d[1], prov, consistent), name)
		assert.Equal(t, consistent, uatHopEffectCeiling(d[0], d[1], prov, consistent), name)
	}

	assert.ElementsMatch(t, []string{"secret.deliver", "env_var.deliver", "skill_injection.deliver", "secret.use"}, authz.UatIntrinsicPermissionIDs)
	for _, p := range []string{"project.secret_read", "agent.identity_token", "gcp_service_account.use", "gcp_service_account.assign"} {
		assert.False(t, authz.UatIntrinsicPermissionSet[p], "%s is not intrinsic", p)
	}
	for _, p := range authz.UatIntrinsicPermissionIDs {
		assert.False(t, authz.SelfOperationSet[p], "%s stays out of the self-operation set", p)
		_, ok := registryPermission(p)
		assert.True(t, ok, "%s is a registry permission", p)
	}
}

// TestUATIntrinsic_NotOtherHops: a consistent UAT-initiated scheduler hop is
// recognized alongside a direct UAT hop (headless-identity-note.md §2.2),
// while no intrinsic permission reaches any hop where uatRecordedHop is false:
// session, agent, non-UAT scheduler, inconsistent UAT-initiated scheduler
// (principal mismatch, delegator mismatch, missing revision reference),
// non-scheduler source carrying initiator=uat, system_migration, dev_local,
// unrecorded provenance, a principal ceiling, or a uat source missing its user
// principal.
func TestUATIntrinsic_NotOtherHops(t *testing.T) {
	user := uuid.NewString()
	otherUser := uuid.NewString()
	bounded := boundedCeiling(uiTokenList...)

	t.Run("scheduler of uat (consistent)", func(t *testing.T) {
		prov := schedulerProv(store.DelegationPrincipalUser, user, store.InitiatorCredentialKindUAT)
		require.True(t, uatRecordedHop(store.DelegationPrincipalUser, user, prov, bounded))
		hop := uatHopEffectCeiling(store.DelegationPrincipalUser, user, prov, bounded)
		for _, p := range authz.UatIntrinsicPermissionIDs {
			assert.True(t, EffectCeilingAllows(hop, p, false), p)
			assert.True(t, uatIntrinsicDecides(store.DelegationPrincipalUser, user, prov, bounded, p), p)
			edge := &store.DelegationEdge{
				DelegatorType:       store.DelegationPrincipalUser,
				DelegatorID:         user,
				AuthorityProvenance: prov,
				EffectCeiling:       bounded,
			}
			cause, _ := hopEffectCeilingDeny(edge, p, Resource{Type: "secret"}, "", true)
			assert.Empty(t, cause, "%s: consistent UAT-initiated scheduler hop is admitted", p)
		}
		assert.False(t, EffectCeilingAllows(hop, "project.secret_read", false), "non-intrinsic permissions remain bounded by frozen UAT ceiling")
	})

	t.Run("scheduler of uat, delegator mismatch", func(t *testing.T) {
		prov := schedulerProv(store.DelegationPrincipalUser, user, store.InitiatorCredentialKindUAT)
		assert.False(t, uatRecordedHop(store.DelegationPrincipalUser, otherUser, prov, bounded))
		assert.Equal(t, bounded, uatHopEffectCeiling(store.DelegationPrincipalUser, otherUser, prov, bounded))
	})

	cases := map[string]struct {
		prov store.AuthorityProvenance
		c    store.EffectCeiling
	}{
		"session":   {recordedProv(store.DelegationPrincipalUser, user, store.SourceCredentialSession), bounded},
		"agent":     {recordedProv(store.DelegationPrincipalAgent, uuid.NewString(), store.SourceCredentialAgent), bounded},
		"scheduler": {schedulerProv(store.DelegationPrincipalUser, user, store.InitiatorCredentialKindSession), bounded},
		"scheduler, agent initiator": {
			schedulerProv(store.DelegationPrincipalAgent, uuid.NewString(), store.InitiatorCredentialKindAgent),
			bounded,
		},
		"scheduler of uat, initiator principal mismatch": {func() store.AuthorityProvenance {
			p := schedulerProv(store.DelegationPrincipalUser, user, store.InitiatorCredentialKindUAT)
			p.InitiatorPrincipalID = otherUser
			return p
		}(), bounded},
		"scheduler of uat, initiator principal kind mismatch": {func() store.AuthorityProvenance {
			p := schedulerProv(store.DelegationPrincipalUser, user, store.InitiatorCredentialKindUAT)
			p.InitiatorPrincipalKind = store.DelegationPrincipalAgent
			return p
		}(), bounded},
		"scheduler of uat, missing revision reference": {func() store.AuthorityProvenance {
			p := schedulerProv(store.DelegationPrincipalUser, user, store.InitiatorCredentialKindUAT)
			p.SourceAuthorizationRevision = 0
			return p
		}(), bounded},
		"scheduler of uat, missing source event id": {func() store.AuthorityProvenance {
			p := schedulerProv(store.DelegationPrincipalUser, user, store.InitiatorCredentialKindUAT)
			p.SourceEventID = ""
			return p
		}(), bounded},
		"source not scheduler (session with uat initiator)": {func() store.AuthorityProvenance {
			p := recordedProv(store.DelegationPrincipalUser, user, store.SourceCredentialSession)
			p.InitiatorPrincipalKind = store.DelegationPrincipalUser
			p.InitiatorPrincipalID = user
			p.InitiatorCredentialKind = store.InitiatorCredentialKindUAT
			return p
		}(), bounded},
		"system_migration": {recordedProv(store.DelegationPrincipalUser, user, store.SourceCredentialSystemMigration), bounded},
		"dev_local":        {recordedProv(store.DelegationPrincipalUser, DevUserID, store.SourceCredentialDevLocal), bounded},
		"unrecorded provenance": {func() store.AuthorityProvenance {
			p := uiProv(user)
			p.ProvenanceVersion = 0
			return p
		}(), bounded},
		"principal ceiling":  {uiProv(user), store.EffectCeiling{Kind: store.EffectCeilingPrincipal}},
		"unrecorded ceiling": {uiProv(user), store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}},
		"uat source, agent principal": {func() store.AuthorityProvenance {
			p := uiProv(user)
			p.SourcePrincipalKind = store.DelegationPrincipalAgent
			return p
		}(), bounded},
		"uat source, no principal": {func() store.AuthorityProvenance {
			p := uiProv(user)
			p.SourcePrincipalID = ""
			return p
		}(), bounded},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.False(t, uatRecordedHop(tc.prov.SourcePrincipalKind, tc.prov.SourcePrincipalID, tc.prov, tc.c))
			assert.Equal(t, tc.c, uatHopEffectCeiling(tc.prov.SourcePrincipalKind, tc.prov.SourcePrincipalID, tc.prov, tc.c), "the ceiling is returned unchanged")
			if tc.c.Kind == store.EffectCeilingBounded {
				for _, p := range authz.UatIntrinsicPermissionIDs {
					assert.False(t, EffectCeilingAllows(uatHopEffectCeiling(tc.prov.SourcePrincipalKind, tc.prov.SourcePrincipalID, tc.prov, tc.c), p, false), p)
					edge := &store.DelegationEdge{DelegatorType: store.DelegationPrincipalUser, DelegatorID: tc.prov.SourcePrincipalID,
						AuthorityProvenance: tc.prov, EffectCeiling: tc.c}
					cause, _ := hopEffectCeilingDeny(edge, p, Resource{Type: "secret"}, "", true)
					assert.NotEmpty(t, cause, "%s: the generic walk still denies", p)
				}
			}
		})
	}
}

// TestUATIntrinsic_RegistryTableNotWidened: for every registry permission
// outside the set and outside the token's list, a token-recorded hop still
// denies, in the predicate, the generic walk's hop check and the chain fold;
// every permission in the set is allowed on it.
func TestUATIntrinsic_RegistryTableNotWidened(t *testing.T) {
	user := uuid.NewString()
	prov := uiProv(user)
	stored := boundedCeiling(uiTokenList...)
	edge := &store.DelegationEdge{DelegatorType: store.DelegationPrincipalUser, DelegatorID: user,
		AuthorityProvenance: prov, EffectCeiling: stored}
	fold := foldCeilings([]permissions.FrozenPermissionCeiling{func() permissions.FrozenPermissionCeiling {
		f, _ := uatHopEffectCeiling(store.DelegationPrincipalUser, user, prov, stored).Frozen()
		return f
	}()}, 0)
	checked := 0
	for _, perm := range permissions.Registry {
		inSet := authz.UatIntrinsicPermissionSet[perm.ID]
		inList := slices.Contains(uiTokenList, perm.ID)
		hop := uatHopEffectCeiling(store.DelegationPrincipalUser, user, prov, stored)
		cause, _ := hopEffectCeilingDeny(edge, perm.ID, Resource{Type: "project"}, "", true)
		if inSet || inList {
			assert.True(t, EffectCeilingAllows(hop, perm.ID, false), perm.ID)
			assert.Empty(t, cause, perm.ID)
			assert.Contains(t, fold.PermissionIDs, perm.ID)
			continue
		}
		checked++
		assert.False(t, EffectCeilingAllows(hop, perm.ID, false), "%s is not widened", perm.ID)
		assert.Equal(t, DenyCauseCeilingEffectExceeded, cause, "%s is not widened in the generic walk", perm.ID)
		assert.NotContains(t, fold.PermissionIDs, perm.ID, "%s is not widened in the fold", perm.ID)
	}
	require.Greater(t, checked, 20, "the table covers the registry")
}

// TestUATIntrinsic_CeilingReadersUseHopCeiling pins the reader sites: in
// the package sources, EffectCeilingAllows and childRoleWithinCeiling are
// called on an edge, hop, assignment or source ceiling only through
// uatHopEffectCeiling, and so is every .Frozen() fold of a ceiling. The
// listed exceptions read a fold (already built from hop ceilings), a
// scheduler ceiling (scheduler-recorded hops are not token hops), an
// agent-parent ceiling, or are the helpers themselves.
func TestUATIntrinsic_CeilingReadersUseHopCeiling(t *testing.T) {
	allowed := map[string]map[string]bool{
		"EffectCeilingAllows": {
			"UatIntrinsicDecides":                          true, // compares the stored and the hop ceiling
			"DeliverIDsAllowedByChain":                     true, // a chain fold
			"FilterScopes":                                 true, // a chain fold (sc.Chain.Ceiling, its projection, or foldWithChain), as in ceilingAllowsScope
			"authorizeMessageFire":                         true, // scheduler/deferred ceiling: not a token hop
			"authorizeScheduledWake":                       true, // scheduler ceiling: not a token hop
			"authorizeExecFire":                            true, // scheduler/deferred ceiling: not a token hop
			"authorizeProviderFire":                        true, // deferred trigger ceiling: not a token hop
			"checkRecordedTriggerCreateAuthorityWithStore": true, // deferred trigger ceiling: not a token hop (M1 pre-egress)
			"checkRecordedTriggerProjectReadAuthority":     true, // deferred trigger ceiling: not a token hop
		},
		"childRoleWithinCeiling": {
			"planAgentDelegatorReissue":             true, // an agent parent's ceiling (agentRowEffectCeiling)
			"BackfillInstallationTriggerAgentRoles": true, // deferred trigger ceiling (tr.AuthorityCeiling): not a token hop; only lowers: min(stored/requested, recorded ceiling, live caps), never raises (proved by the §4.2/O2 cap tests)
			"effectiveDispatchAgentRole":            true, // deferred trigger ceiling (tr.AuthorityCeiling): not a token hop; only lowers: min(stored/requested, recorded ceiling, live caps), never raises (proved by the §4.2/O2 cap tests)
		},
		"ChildRoleWithinCeiling": {
			"planAgentDelegatorReissue":             true,
			"BackfillInstallationTriggerAgentRoles": true,
			"effectiveDispatchAgentRole":            true,
		},
		// No exceptions: every caller passes uatHopEffectCeiling inline, so
		// missingRoleSelectors (below) always reads a hop ceiling.
		"noUsableRoleMessage":      {},
		"NoUsableRoleMessage":      {"noUsableRoleMessage": true},
		"roleCeilingDenialMessage": {},
		"RoleCeilingDenialMessage": {"roleCeilingDenialMessage": true},
		"roleCapWarning":           {},
		"RoleCapWarning":           {"roleCapWarning": true},
	}
	// Functions whose .Frozen() receiver is a parameter (its callers pass a
	// hop ceiling or a fold), a fold, or a scheduler or agent-row ceiling.
	frozenAllowed := map[string]bool{
		"EffectCeilingAllows":     true, // c: the callers pass UatHopEffectCeiling or a fold
		"CeilingAllowsScope":      true, // c: a chain fold
		"ChildEffectCeiling":      true, // source: AgentRowEffectCeiling passes UatHopEffectCeiling
		"FoldWithChain":           true, // chain.Ceiling is a fold; the edge is wrapped
		"intersectEffectCeilings": true, // scheduler revision and agent-row ceilings: not token hops
		"MissingRoleSelectors":    true, // c: NoUsableRoleMessage, RoleCeilingDenialMessage, and RoleCapWarning pass it through; their callers pass UatHopEffectCeiling inline (checked above)
	}
	callName := func(fun ast.Expr) string {
		switch f := fun.(type) {
		case *ast.Ident:
			return f.Name
		case *ast.SelectorExpr:
			return f.Sel.Name
		}
		return ""
	}
	isHopWrapper := func(e ast.Expr) bool {
		inner, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		name := callName(inner.Fun)
		return name == "uatHopEffectCeiling" || name == "UatHopEffectCeiling"
	}
	scan := func(fs []*ast.File) ([]string, map[string]int) {
		seen := map[string]int{}
		var bad []string
		for _, file := range fs {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				ast.Inspect(fn, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Frozen" && len(call.Args) == 0 {
						seen["Frozen"]++
						if isHopWrapper(sel.X) {
							return true
						}
						if !frozenAllowed[fn.Name.Name] {
							bad = append(bad, "Frozen in "+fn.Name.Name)
						}
						return true
					}
					if len(call.Args) == 0 {
						return true
					}
					name := callName(call.Fun)
					if name == "" || allowed[name] == nil {
						return true
					}
					seen[name]++
					if isHopWrapper(call.Args[0]) {
						return true
					}
					if !allowed[name][fn.Name.Name] {
						bad = append(bad, name+" in "+fn.Name.Name)
					}
					return true
				})
			}
		}
		sort.Strings(bad)
		return bad, seen
	}
	_, files := parseHubProduction(t)
	bad, seen := scan(files)
	assert.Empty(t, bad, "these calls read a hop ceiling without uatHopEffectCeiling; wrap them or list the exception with its reason")
	assert.GreaterOrEqual(t, seen["EffectCeilingAllows"], 8, "control: the scan finds the call sites")
	assert.GreaterOrEqual(t, seen["childRoleWithinCeiling"]+seen["ChildRoleWithinCeiling"], 5, "control: the scan finds the call sites")
	assert.GreaterOrEqual(t, seen["noUsableRoleMessage"], 1, "control: the scan finds hub noUsableRoleMessage call sites")
	assert.GreaterOrEqual(t, seen["roleCeilingDenialMessage"], 2, "control: the scan finds hub roleCeilingDenialMessage call sites")
	assert.GreaterOrEqual(t, seen["roleCapWarning"], 1, "control: the scan finds hub roleCapWarning call sites")
	assert.GreaterOrEqual(t, seen["Frozen"], 8, "control: the scan finds the .Frozen() folds")

	// Planted self-test: hub alias and authz.* selector calls without UatHopEffectCeiling are caught.
	planted, err := parser.ParseFile(token.NewFileSet(), "zz_planted.go",
		`package hub
`+
			`func rogueAlias(c store.EffectCeiling) { _ = noUsableRoleMessage(c) }
`+
			`func rogueSelMsg(c store.EffectCeiling) { _ = authz.NoUsableRoleMessage(c) }
`+
			`func rogueDenialAlias(c store.EffectCeiling) { _, _ = roleCeilingDenialMessage(c, AgentRoleFull, "agent role") }
`+
			`func rogueDenialSel(c store.EffectCeiling) { _, _ = authz.RoleCeilingDenialMessage(c, AgentRoleFull, "agent role") }
`+
			`func rogueCapAlias(c store.EffectCeiling) { _, _ = roleCapWarning(c, AgentRoleFull, AgentRoleBaseline) }
`+
			`func rogueCapSel(c store.EffectCeiling) { _, _ = authz.RoleCapWarning(c, AgentRoleFull, AgentRoleBaseline) }
`+
			`func rogueSelAllow(c store.EffectCeiling) { _ = authz.EffectCeilingAllows(c, "agent:read", false) }
`+
			`func rogueSelRole(c store.EffectCeiling) { _, _, _ = authz.ChildRoleWithinCeiling(c, AgentRoleReadOnly, false) }
`+
			`func okWrapped(c store.EffectCeiling) { _ = authz.EffectCeilingAllows(authz.UatHopEffectCeiling("", "", store.AuthorityProvenance{}, c), "agent:read", false) }
`, 0)
	require.NoError(t, err)
	plantedBad, _ := scan([]*ast.File{planted})
	assert.ElementsMatch(t, []string{
		"noUsableRoleMessage in rogueAlias",
		"NoUsableRoleMessage in rogueSelMsg",
		"roleCeilingDenialMessage in rogueDenialAlias",
		"RoleCeilingDenialMessage in rogueDenialSel",
		"roleCapWarning in rogueCapAlias",
		"RoleCapWarning in rogueCapSel",
		"EffectCeilingAllows in rogueSelAllow",
		"ChildRoleWithinCeiling in rogueSelRole",
	}, plantedBad)
}

// identRefsIn returns, per enclosing function (receiver-qualified, as
// callsIn names it) or "<package scope>", how many times the identifier
// name is referenced in files: calls and any other use, such as passing it
// as a value. The declaration's own name is not counted.
func identRefsIn(files []*ast.File, name string) map[string]int {
	out := map[string]int{}
	for _, f := range files {
		for _, d := range f.Decls {
			key := "<package scope>"
			var node ast.Node = d
			if fn, ok := d.(*ast.FuncDecl); ok {
				if fn.Body == nil {
					continue
				}
				key = declReceiverName(fn)
				node = fn.Body
			}
			ast.Inspect(node, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == name {
					out[key]++
				}
				return true
			})
		}
	}
	return out
}

// TestMissingRoleSelectorsSingleCaller pins the condition behind the
// frozenAllowed exception for missingRoleSelectors in
// TestUATIntrinsic_CeilingReadersUseHopCeiling: its ceiling parameter is
// a hop ceiling only because NoUsableRoleMessage, RoleCeilingDenialMessage,
// and RoleCapWarning — whose callers that test pins to an inline
// uatHopEffectCeiling — are its only references in the package sources.
// A planted extra caller must be caught.
func TestMissingRoleSelectorsSingleCaller(t *testing.T) {
	_, files := parseHubProduction(t)
	want := map[string]int{
		"NoUsableRoleMessage":      1,
		"RoleCeilingDenialMessage": 1,
		"RoleCapWarning":           1,
	}
	assert.Equal(t, want, identRefsIn(files, "MissingRoleSelectors"),
		"MissingRoleSelectors must be referenced only by NoUsableRoleMessage, RoleCeilingDenialMessage, and RoleCapWarning")

	// Control: a planted caller and a planted function-value use are found.
	planted, err := parser.ParseFile(token.NewFileSet(), "zz_planted.go",
		"package hub\nfunc plantedCaller() { _ = MissingRoleSelectors(store.EffectCeiling{}, AgentRoleReadOnly) }\nvar plantedValue = MissingRoleSelectors\n", 0)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{
		"NoUsableRoleMessage":      1,
		"RoleCeilingDenialMessage": 1,
		"RoleCapWarning":           1,
		"plantedCaller":            1,
		"<package scope>":          1,
	}, identRefsIn(append(append([]*ast.File{}, files...), planted), "MissingRoleSelectors"))
}

// ---- owner shared secrets (ported from miller79/scion#199) --------------------

// uiDirect is the owner's direct agent with the edge a create from the
// owner's access token records.
func (f *sdFixture) uiDirect(t *testing.T, name string, mutate func(*store.DelegationEdge)) (string, string) {
	t.Helper()
	id, token := f.direct(t, name, false)
	f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, boundedCeiling(uiTokenList...), func(e *store.DelegationEdge) {
		uiUATEdge(uiTokenList...)(e)
		if mutate != nil {
			mutate(e)
		}
	})
	edges := activeEdgesFor(t, f.Store, id)
	require.Len(t, edges, 1)
	require.False(t, EffectCeilingAllows(edges[0].EffectCeiling, secretUsePermission, false), "the stored token list lacks secret.use")
	return id, token
}

// TestUATIntrinsic_DeliversOwnerSharedSecrets (was
// TestUATLegacyFallback_PreCutoffDeliversOwnerSecrets): an agent created
// from the owner's access token receives the owner's shared secrets at
// create, as_needed, start and restart. The decision names the intrinsic
// rule, every use is counted, nothing is logged at Warn for it, and no value
// appears in any log line.
func TestUATIntrinsic_DeliversOwnerSharedSecrets(t *testing.T) {
	f := newSDFixture(t, "ui-owner")
	id, _ := f.uiDirect(t, "owner", nil)
	log := usaCaptureDefaultLog(t)
	before := f.Server.authzService.UATIntrinsicUses()

	d := f.ceiling(t, id, sdAlwaysKey)
	require.True(t, d.Allowed, "S3c passes at the token hop; reason %q", d.Reason)
	assert.True(t, d.UATIntrinsic())
	assert.Nil(t, d.LegacyFallback(), "no fallback cohort: the rule is not an exception")

	ctx := context.Background()
	agent, err := f.Store.GetAgent(ctx, id)
	require.NoError(t, err)
	meta, err := f.Server.secretBackend.GetMeta(ctx, sdAlwaysKey, store.ScopeUser, f.UserID)
	require.NoError(t, err)
	var steps []DecisionStep
	ed, _ := f.Server.authzService.EvaluateUserSecretParentCeilingDetail(ctx,
		newFullAgentIdentity(id, f.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead}),
		userSecretResource(meta.ID, meta.ScopeID), &steps)
	require.True(t, ed.Allowed)
	assert.True(t, slices.ContainsFunc(steps, func(s DecisionStep) bool { return s.Step == "secret_parent_ceiling_uat_intrinsic" }),
		"the explain output names the intrinsic rule: %+v", steps)

	assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: true}, sdStartDelivery(t, f.disp, f.Store, id))
	got := usaDispatch(t, f, id)
	assert.True(t, got.start, "start delivers the owner's shared secret")
	assert.True(t, got.restart, "restart delivers the owner's shared secret")
	assert.Greater(t, f.Server.authzService.UATIntrinsicUses(), before, "every use is counted")

	for _, out := range []string{log.String(), got.logs} {
		assert.NotContains(t, out, sdAlwaysValue, "no value in any log line")
		assert.NotContains(t, out, sdAsNeededValue, "no value in any log line")
		assert.NotContains(t, out, "withheld", "nothing is withheld")
		assert.NotContains(t, out, "legacy", "no fallback is logged for intrinsic delivery")
	}
}

// TestUATIntrinsic_NoCutoff (was TestUATLegacyFallback_PostCutoffStillRefused,
// inverted): the rule has no date. An edge recorded today, long ago, or with
// no recorded time delivers alike.
func TestUATIntrinsic_NoCutoff(t *testing.T) {
	for name, at := range map[string]time.Time{
		"today":       time.Now(),
		"before 4234": time.Date(2026, time.October, 15, 0, 0, 0, 0, time.UTC),
		"next year":   time.Now().AddDate(1, 0, 0),
	} {
		t.Run(name, func(t *testing.T) {
			f := newSDFixture(t, "ui-cutoff-"+strings.ReplaceAll(name, " ", "-"))
			id, _ := f.uiDirect(t, "cutoff", func(e *store.DelegationEdge) { e.CreatedAt = at })
			d := f.ceiling(t, id, sdAlwaysKey)
			require.True(t, d.Allowed, "reason %q", d.Reason)
			assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: true}, sdStartDelivery(t, f.disp, f.Store, id))
		})
	}
}

// TestUATIntrinsic_OtherClausesStillApply ports the negative cases of
// miller79/scion#199's predicate: each is refused, or unaffected, through S3c's
// other hops and clauses or the uatRecordedHop conditions.
func TestUATIntrinsic_OtherClausesStillApply(t *testing.T) {
	type out struct {
		allowed bool
		cause   DenyCause
	}
	cases := []struct {
		name  string
		build func(t *testing.T, f *sdFixture) string
		want  out
	}{
		{"depth 1: the token agent's child, its own agent edge lacking secret.use", func(t *testing.T, f *sdFixture) string {
			p, _ := f.uiDirect(t, "d1-parent", nil)
			c, _ := f.agent(t, "d1-child", []string{f.UserID, p})
			f.recordEdge(t, store.DelegationPrincipalAgent, p, c, boundedCeiling(uiTokenList...), nil)
			return c
		}, out{false, DenyCauseCeilingEffectExceeded}},
		{"agent delegator recorded with a uat source", func(t *testing.T, f *sdFixture) string {
			p, _ := f.uiDirect(t, "ad-parent", nil)
			c, _ := f.agent(t, "ad-child", []string{f.UserID, p})
			f.recordEdge(t, store.DelegationPrincipalAgent, p, c, boundedCeiling(uiTokenList...), func(e *store.DelegationEdge) {
				e.SourceCredentialKind = store.SourceCredentialUAT
			})
			return c
		}, out{allowed: false}},
		{"delegator is not the owner", func(t *testing.T, f *sdFixture) string {
			other := tid("ui-other-delegator")
			createDCUser(t, f.Store, other, "ui-other-delegator@test.com", f.ProjectID, store.ProjectRoleOwner)
			id, _ := f.direct(t, "not-owner", false)
			f.recordEdge(t, store.DelegationPrincipalUser, other, id, boundedCeiling(), uiUATEdge(uiTokenList...))
			return id
		}, out{false, DenyCauseCeilingSourceNotAllowed}},
		{"source principal is another user", func(t *testing.T, f *sdFixture) string {
			other := tid("ui-other-source")
			createDCUser(t, f.Store, other, "ui-other-source@test.com", f.ProjectID, store.ProjectRoleOwner)
			id, _ := f.uiDirect(t, "other-source", func(e *store.DelegationEdge) { e.SourcePrincipalID = other })
			return id
		}, out{allowed: false}},
		{"session source, bounded", func(t *testing.T, f *sdFixture) string {
			id, _ := f.direct(t, "session", false)
			f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, boundedCeiling(uiTokenList...), nil)
			return id
		}, out{false, DenyCauseCeilingEffectExceeded}},
		{"adoption source (its own cohort decides)", func(t *testing.T, f *sdFixture) string {
			id, _ := f.direct(t, "adopted", false)
			f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, boundedCeiling(uiTokenList...), func(e *store.DelegationEdge) {
				e.SourceCredentialKind = store.SourceCredentialSystemMigration
			})
			return id
		}, out{allowed: false}},
		{"principal ceiling (unaffected)", func(t *testing.T, f *sdFixture) string {
			id, _ := f.direct(t, "principal", true)
			return id
		}, out{allowed: true}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSDFixture(t, "ui-neg-"+string(rune('a'+i)))
			id := tc.build(t, f)
			d := f.ceiling(t, id, sdAlwaysKey)
			assert.Equal(t, tc.want.allowed, d.Allowed, "reason %q", d.Reason)
			if tc.want.cause != "" {
				assert.Equal(t, tc.want.cause, d.DenyCause, "reason %q", d.Reason)
			}
			assert.False(t, d.UATIntrinsic(), "the intrinsic rule decided nothing here")
			got := sdStartDelivery(t, f.disp, f.Store, id)
			assert.Equal(t, tc.want.allowed, got.always, "start agrees with the ceiling")
		})
	}
}

// ---- per site, classifications ----------------------------------------------------------

// TestUATIntrinsic_PerSiteDispatch: the restored owner secret is delivered
// on start, resume and restart and is classified SecretFetchable in
// extras.EnvClassifications on each (GoogleCloudPlatform/scion#4338); create (resolveSecrets) and
// as_needed are covered by sdStartDelivery.
func TestUATIntrinsic_PerSiteDispatch(t *testing.T) {
	f := newSDFixture(t, "ui-sites")
	id, _ := f.uiDirect(t, "sites", nil)
	assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: true}, sdStartDelivery(t, f.disp, f.Store, id), "create and as_needed")

	ctx := context.Background()
	brokerID := tid("ui-sites-broker")
	require.NoError(t, f.Store.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "ui-sites-broker", Slug: "ui-sites-broker", Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, f.Store.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.ProjectID, BrokerID: brokerID, BrokerName: "ui-sites-broker",
		LocalPath: "/home/user/projects/ui/.scion", Status: store.BrokerStatusOnline,
	}))
	agent, err := f.Store.GetAgent(ctx, id)
	require.NoError(t, err)
	agent.RuntimeBrokerID = brokerID
	agent.AppliedConfig.HarnessConfig = "claude"
	svc, err := NewAgentTokenService(AgentTokenConfig{})
	require.NoError(t, err)
	client := &mockRuntimeBrokerClient{}
	d := NewHTTPAgentDispatcherWithClient(f.Store, client, false, f.disp.log)
	d.SetTokenGenerator(runTokenGenerator{svc: svc})
	d.SetSecretBackend(f.Server.secretBackend)
	d.SetAuthzService(f.Server.authzService)

	has := func(rs []ResolvedSecret) bool {
		return slices.ContainsFunc(rs, func(r ResolvedSecret) bool {
			return r.Source == store.ScopeUser && r.Name == sdAlwaysKey && r.Value == sdAlwaysValue
		})
	}
	classified := func(cls map[string]api.EnvKind) bool {
		kind, ok := api.ClassifyEnvKey(cls, sdAlwaysKey)
		return ok && kind == api.EnvKindSecretFetchable
	}
	for _, resume := range []bool{false, true} {
		require.NoError(t, d.DispatchAgentStart(ctx, agent, "", resume))
		assert.True(t, has(client.lastStartResolvedSecrets), "resume=%t delivers the owner's shared secret", resume)
		assert.True(t, classified(client.lastStartExtras.EnvClassifications), "resume=%t classifies it SecretFetchable: %v", resume, client.lastStartExtras.EnvClassifications)
	}
	require.NoError(t, d.DispatchAgentRestart(ctx, agent))
	assert.True(t, has(client.lastRestartExtras.ResolvedSecrets), "restart delivers the owner's shared secret")
	assert.True(t, classified(client.lastRestartExtras.EnvClassifications), "restart classifies it SecretFetchable: %v", client.lastRestartExtras.EnvClassifications)
}

// ---- launch material -----------------------------------------------------------

// TestUATIntrinsic_LaunchMaterialStrictWalk: project, hub and broker
// material for an agent created from a token passes the STRICT walk for
// every deliver permission and every launch purpose (dispatch, restart,
// provision credential, availability probe), with no fallback cohort, no
// Warn, and the explain step naming the intrinsic rule.
func TestUATIntrinsic_LaunchMaterialStrictWalk(t *testing.T) {
	m := newLDFixture(t, "ui-launch", ldOptions{edge: uiUATEdge(uiTokenList...)})
	keys := lgItems(t, m)
	buf := lgLogger(m)
	ctx := context.Background()

	h := hdIdentity(t, m.authz, m.agent.ID)
	for _, p := range LaunchDeliveryCensusPermissionIDs() {
		o := m.authz.HubDeliveryChainAdmission(ctx, h, p, m.agent.ID, nil)
		assert.True(t, o.OK(), "%s passes the strict admission: %s", p, o.Reason())
		assert.True(t, o.UATIntrinsic(), p)
		assert.Empty(t, o.LegacyCohort(), p)
		var steps []DecisionStep
		m.authz.HubDeliveryChainAdmission(ctx, h, p, m.agent.ID, &steps)
		assert.True(t, slices.ContainsFunc(steps, func(s DecisionStep) bool { return s.Step == "delegation_ceiling_delivery_uat_intrinsic" }),
			"%s: the explain output names the intrinsic rule: %+v", p, steps)
	}

	for _, purpose := range []MaterialPurpose{PurposeDispatch, PurposeRestart, PurposeProvisionCredential, PurposeAvailabilityProbe} {
		env, _, err := m.d.selectDeliveryEnv(ctx, newDeliverySelector(m.authz, m.agent, purpose), m.agent, nil)
		require.NoError(t, err)
		for _, scope := range []string{store.ScopeProject, store.ScopeHub, store.ScopeRuntimeBroker} {
			k := "LG_ENV_" + strings.ToUpper(scope)
			assert.NotEmpty(t, env[k], "%s: %s delivered", purpose, k)
		}
		selected, _, err := m.d.selectDeliverySecrets(ctx, newDeliverySelector(m.authz, m.agent, purpose), m.agent)
		require.NoError(t, err)
		for _, scope := range []string{store.ScopeProject, store.ScopeHub, store.ScopeRuntimeBroker} {
			k := "LG_SECRET_" + strings.ToUpper(scope)
			assert.True(t, slices.ContainsFunc(selected, func(r ResolvedSecret) bool { return r.Name == k }), "%s: %s delivered", purpose, k)
		}
	}

	require.NoError(t, m.d.DispatchAgentRestart(ctx, m.agent))
	for _, k := range keys {
		assert.NotEmpty(t, m.client.lastRestartResolvedEnv[k], "%s delivered at restart", k)
	}
	assert.Empty(t, warnRecords(t, buf.Bytes(), lgFallbackMsg), "no fallback Warn: the strict walk delivers")
	assert.NotContains(t, buf.String(), "product_gap")
}

// TestUATIntrinsic_RootNotAdmittedWithheld: the
// strict walk applies the provenance root admission, as for a
// session-created agent, so an agent created from a token by a user who is
// no longer admitted to the project is withheld its launch material. The
// withheld Warn names the cause, and no fallback serves it.
func TestUATIntrinsic_RootNotAdmittedWithheld(t *testing.T) {
	cases := []struct {
		name string
		opts ldOptions
	}{
		{name: "token", opts: ldOptions{rootMemberNone: true, edge: uiUATEdge(uiTokenList...)}},
		// The comparator: a session-created agent in the same state.
		{name: "session", opts: ldOptions{rootMemberNone: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newLDFixture(t, "ui-root-"+strings.ReplaceAll(tc.name, " ", "-"), tc.opts)
			m.env(t, "UI_ROOT_ENV", "ui-root-value", store.ScopeProject, m.agent.ProjectID, false)
			buf := lgLogger(m)
			ctx := context.Background()

			h := hdIdentity(t, m.authz, m.agent.ID)
			o := m.authz.HubDeliveryChainAdmission(ctx, h, "env_var.deliver", m.agent.ID, nil)
			require.False(t, o.OK())
			assert.Equal(t, DenyCauseCeilingDelegatorLacksPermission, o.Cause())
			assert.True(t, strings.HasPrefix(o.Reason(), deliveryRootNotAdmittedReason), "reason %q", o.Reason())

			require.NoError(t, m.d.DispatchAgentRestart(ctx, m.agent))
			assert.Empty(t, m.client.lastRestartResolvedEnv["UI_ROOT_ENV"], "withheld")
			assert.Empty(t, warnRecords(t, buf.Bytes(), lgFallbackMsg), "no fallback serves it")
			recs := warnRecords(t, buf.Bytes(), "launch material withheld: not authorized for delivery")
			require.NotEmpty(t, recs, "log: %s", buf.String())
			var named bool
			for _, rec := range recs {
				if rec["key"] == "UI_ROOT_ENV" {
					reason, _ := rec["reason"].(string)
					named = strings.Contains(reason, "root user not admitted to the project")
				}
			}
			assert.True(t, named, "the withheld Warn names the cause; log: %s", buf.String())
		})
	}
}

// TestUATIntrinsic_PreExistingDescendantWithheld (LEGACY DATA): a sub-agent
// of a token-created agent whose agent edge was recorded before the deliver
// permissions were intrinsic to the token hop lacks them, so every launch
// purpose withholds its launch material, with its creating user active and
// admitted. No fallback cohort serves it. The remedy is a reincarnation or
// re-create, which records an edge through parentDeliverEligibility.
func TestUATIntrinsic_PreExistingDescendantWithheld(t *testing.T) {
	const parentName = "ui-pre-token-parent"
	m := newLDFixture(t, "ui-pre-child", ldOptions{noEdge: true, ancestry: func(f *goldenFixture) []string {
		return []string{f.projectOwnerID, tid(parentName)}
	}})
	p := tid(parentName)
	hdAgent(t, m.store, p, m.agent.ProjectID, []string{m.projectOwnerID})
	hdEdge(t, m.store, store.DelegationPrincipalUser, m.projectOwnerID, p, m.agent.ProjectID, uiUATEdge(uiTokenList...))
	hdEdge(t, m.store, store.DelegationPrincipalAgent, p, m.agent.ID, m.agent.ProjectID, withBoundedCeiling("agent.read"))
	m.env(t, "UI_PRE_ENV", "ui-pre-value", store.ScopeProject, m.agent.ProjectID, false)
	ctx := context.Background()

	parent := m.authz.HubDeliveryChainAdmission(ctx, hdIdentity(t, m.authz, p), "env_var.deliver", p, nil)
	require.True(t, parent.OK(), "control: the token-created parent is delivered; reason %q", parent.Reason())

	for _, perm := range LaunchDeliveryCensusPermissionIDs() {
		strict := m.authz.HubDeliveryChainAdmission(ctx, hdIdentity(t, m.authz, m.agent.ID), perm, m.agent.ID, nil)
		require.False(t, strict.OK(), "%s", perm)
		assert.Equal(t, DenyCauseCeilingEffectExceeded, strict.Cause(), "%s: reason %q", perm, strict.Reason())
		lh, err := m.authz.NewLaunchDeliveryIdentity(ctx, m.agent.ID, true)
		require.NoError(t, err)
		o := m.authz.HubDeliveryAdmissionOutcomeFor(ctx, lh, perm, m.agent.ID, nil)
		assert.False(t, o.OK(), "%s: the fallback does not serve it; reason %q", perm, o.Reason())
		assert.Empty(t, o.LegacyCohort(), perm)
		assert.Equal(t, strict.Cause(), o.Cause(), "%s: the fallback returns the strict deny", perm)
	}

	buf := lgLogger(m)
	for _, purpose := range []MaterialPurpose{PurposeDispatch, PurposeRestart, PurposeProvisionCredential, PurposeAvailabilityProbe} {
		env, _, err := m.d.selectDeliveryEnv(ctx, newDeliverySelector(m.authz, m.agent, purpose), m.agent, nil)
		require.NoError(t, err, purpose)
		assert.Empty(t, env["UI_PRE_ENV"], "%s withholds the launch item", purpose)
	}
	assert.Empty(t, warnRecords(t, buf.Bytes(), lgFallbackMsg), "no fallback serves it")

	// The same shape recorded since: a sibling whose child edge carries
	// deliver is delivered by the strict walk.
	fresh := tid("ui-pre-fresh-child")
	hdAgent(t, m.store, fresh, m.agent.ProjectID, []string{m.projectOwnerID, p})
	hdEdge(t, m.store, store.DelegationPrincipalAgent, p, fresh, m.agent.ProjectID,
		withBoundedCeiling("agent.read", "secret.deliver", "env_var.deliver", "skill_injection.deliver"))
	for _, perm := range LaunchDeliveryCensusPermissionIDs() {
		o := m.authz.HubDeliveryChainAdmission(ctx, hdIdentity(t, m.authz, fresh), perm, fresh, nil)
		assert.True(t, o.OK(), "%s: an edge that carries deliver is delivered; reason %q", perm, o.Reason())
	}
}

// TestUATIntrinsic_InconsistentEdgeGetsNoIntrinsic: a token-sourced edge
// whose delegator is not the token's user (delegator U, source principal X)
// is inconsistent data no writer records. It gets no intrinsic permission at
// S3c (withheld, as on main), in the chain fold, in the hub delivery walk
// and in the role cap.
func TestUATIntrinsic_InconsistentEdgeGetsNoIntrinsic(t *testing.T) {
	f := newSDFixture(t, "ui-inconsistent")
	other := tid("ui-inconsistent-source")
	createDCUser(t, f.Store, other, "ui-inconsistent-source@test.com", f.ProjectID, store.ProjectRoleOwner)
	id, _ := f.uiDirect(t, "inconsistent", func(e *store.DelegationEdge) { e.SourcePrincipalID = other })
	edge := activeEdgesFor(t, f.Store, id)[0]
	require.False(t, uatRecordedHop(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling))
	ctx := context.Background()

	// S3c: withheld.
	d := f.ceiling(t, id, sdAlwaysKey)
	require.False(t, d.Allowed)
	assert.Equal(t, DenyCauseCeilingEffectExceeded, d.DenyCause, "reason %q", d.Reason)
	assert.False(t, sdStartDelivery(t, f.disp, f.Store, id).always)

	// The fold: no deliver permission, so a child's edge carries none.
	agent, err := f.Store.GetAgent(ctx, id)
	require.NoError(t, err)
	deliver, err := f.Server.authzService.ParentDeliverEligibility(ctx, agent)
	require.NoError(t, err)
	assert.Empty(t, deliver)

	// The hub delivery walk: the strict walk refuses, and no fallback cohort
	// serves it.
	h, err := f.Server.authzService.NewLaunchDeliveryIdentity(ctx, id, true)
	require.NoError(t, err)
	o := f.Server.authzService.HubDeliveryAdmissionOutcomeFor(ctx, h, "env_var.deliver", id, nil)
	assert.False(t, o.OK(), "reason %q", o.Reason())
	assert.Equal(t, DenyCauseCeilingEffectExceeded, o.Cause())
	assert.Empty(t, o.LegacyCohort())

	// The role cap: the ceiling it reads is the stored one.
	assert.Equal(t, edge.EffectCeiling, uatHopEffectCeiling(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling))
	assert.Equal(t, edge.EffectCeiling, uatHopEffectCeiling(store.DelegationPrincipalUser, f.UserID, uiProv(other), edge.EffectCeiling),
		"a requester other than the token's user gets the stored ceiling")
}

// ---- not unlocked / experiment-gated project:secret_read ------------------------

// setUATSecretReadExperiment toggles hub.uat_secret_read_selector on srv by
// replacing its experiment registry while preserving other experiment defaults.
func setUATSecretReadExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	cur := srv.experimentRegistry()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.UATSecretReadSelector {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)
	srv.setExperimentRegistry(reg)
	require.Equal(t, on, srv.experimentEnabled(experiments.UATSecretReadSelector))
}

func mintUATSessionCtx(user *store.User) context.Context {
	ctx := contextWithIdentity(context.Background(), authUser(user))
	return contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive})
}

// TestUATSecretReadSelector_ProductionServerWiring verifies that Server
// construction wires permissionGateOff onto UserAccessTokenService so E1 and
// E3 enforce hub.uat_secret_read_selector in production.
func TestUATSecretReadSelector_ProductionServerWiring(t *testing.T) {
	f := newUATCreateFixture(t, "ui-wiring")
	require.NotNil(t, f.srv.uatService)
	require.NotNil(t, f.srv.uatService.permissionGateOff, "Server must wire permissionGateOff on UserAccessTokenService")

	// Default off: project.secret_read is gated off; ungated permissions are not.
	assert.True(t, f.srv.uatService.permissionGateOff("project.secret_read"))
	assert.False(t, f.srv.uatService.permissionGateOff("project.read"))

	// Toggled on: project.secret_read is no longer gated off.
	setUATSecretReadExperiment(t, f.srv, true)
	assert.False(t, f.srv.uatService.permissionGateOff("project.secret_read"))
	assert.False(t, f.srv.uatService.permissionGateOff("project.read"))
}

// TestUATIntrinsic_NotUnlocked covers both states of hub.uat_secret_read_selector:
//   - Flag off (default, AC1): minting project:secret_read fails with 400
//     invalid scope; explicit full create and reincarnate still return 403
//     delegation_ceiling; defaulted role is capped to baseline; minted scopes
//     never carry project:secret:read.
//   - Flag on (AC2–AC6): owner/admin can mint on a project boundary; member
//     and hub boundary are refused; a UAT carrying the derived full selector
//     set creates (explicit and defaulted) and reincarnates full agents with
//     project.secret_read on the edge and project:secret:read in the JWT;
//     runtime project-secret read and list succeed until issuer demotion; and
//     flipping the kill switch off blocks new full creates while preserving
//     already-created agents.
func TestUATIntrinsic_NotUnlocked(t *testing.T) {
	t.Run("flag off (default)", func(t *testing.T) {
		f := newUATCreateFixture(t, "ui-locked")
		f.setProjectAnnotation(t, projectSettingDefaultAgentRole, string(AgentRoleFull))

		// Grant creator owner role so mint refusal proves E1 gate, not lack of role.
		owner := hubMemberUser(t, f.store, "ui-locked-owner")
		grantFixtureRole(t, f.bypassAgentsFixture, owner.ID, store.ProjectRoleOwner)

		// E1 (service): minting project:secret_read returns ErrInvalidUATScope.
		_, _, err := f.srv.uatService.CreateTokenWithParams(mintUATSessionCtx(owner), CreateTokenParams{
			UserID:   owner.ID,
			Name:     "off-mint",
			Boundary: TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.proj.ID},
			Scopes:   []string{permissions.UATScopeProjectSecretRead},
		})
		require.ErrorIs(t, err, ErrInvalidUATScope, "flag off: minting project:secret_read must return ErrInvalidUATScope")

		// E1 (HTTP): POST /api/v1/auth/tokens returns 400 invalid scope.
		mintBody, err := json.Marshal(map[string]any{
			"name":      "off-mint-http",
			"projectId": f.proj.ID,
			"scopes":    []string{permissions.UATScopeProjectSecretRead},
		})
		require.NoError(t, err)
		mintReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/tokens", bytes.NewReader(mintBody))
		mintReq.Header.Set("Content-Type", "application/json")
		mintReq = mintReq.WithContext(mintUATSessionCtx(owner))
		mintRec := httptest.NewRecorder()
		f.srv.mux.ServeHTTP(mintRec, mintReq)
		require.Equal(t, http.StatusBadRequest, mintRec.Code, mintRec.Body.String())
		assert.Contains(t, strings.ToLower(mintRec.Body.String()), "invalid")

		// Every non-gated per-permission selector (aliases expand to these).
		var allNonGated []string
		for _, p := range permissions.Registry {
			if p.UATScope != "" && p.UATScope != permissions.UATScopeProjectSecretRead {
				allNonGated = append(allNonGated, p.UATScope)
			}
		}
		allNonGated = sortedUniqueIDs(allNonGated)
		tokenCeiling := uatCeilingFromSelectors(t, allNonGated...)
		require.NotContains(t, tokenCeiling.PermissionIDs, "project.secret_read")

		// Explicit full: refused at the delegation ceiling.
		rec := f.create(t, f.uat(t, allNonGated...), CreateAgentRequest{Name: "ui-locked-full", AgentRole: string(AgentRoleFull)})
		assert.Contains(t, assertCeilingDenial(t, rec), `agent role "full"`)
		assertCreateWroteNothing(t, f.store, f.proj.ID, "ui-locked-full", f.creator.ID)

		// Defaulted full: capped below full.
		rec = f.create(t, f.uat(t, allNonGated...), CreateAgentRequest{Name: "ui-locked-default"})
		agent, edge := f.createdAgent(t, rec, "ui-locked-default")
		assert.Equal(t, string(AgentRoleBaseline), agent.AppliedConfig.AgentRole, "a defaulted role is still capped")
		require.True(t, uatRecordedHop(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling))
		assert.Equal(t, tokenCeiling.PermissionIDs, edge.PermissionIDs, "the stored edge is the token's list verbatim")

		// A stored role raised to full still mints without project:secret:read.
		ctx := context.Background()
		agent.AppliedConfig.AgentRole = string(AgentRoleFull)
		require.NoError(t, f.store.UpdateAgent(ctx, agent))
		f.srv.setTestMintDevAuthOverride(false)
		scopes, err := f.srv.authzService.CeilingFilteredAgentScopes(ctx, agent, f.srv.authzService.MintCandidateScopes(agent))
		require.NoError(t, err)
		assert.NotContains(t, scopes, ScopeProjectSecretRead, "check 4 still refuses the runtime read and list")
		assert.Contains(t, scopes, ScopeProjectRead, "control: the filter issues the token's scopes")

		// Reincarnating a full agent with a UAT while flag is off returns 403 delegation_ceiling.
		rSrv, rStore, rProj, rAgent := reincarnateAuthzFixture(t)
		seedAgentEdge(t, rStore, rAgent.OwnerID, rAgent)
		rUser := newReincarnateAuthzUser(t, rStore, "ui-locked-reinc-user")
		grantProjectRole(t, rStore, rUser.ID, rProj.ID, store.ProjectRoleOwner)
		grantAgentLifecycleAtProject(t, rStore, rUser.ID, rProj.ID)
		grantAgentDelegationAtProject(t, rStore, rUser.ID, rProj.ID)
		grantPermissionViaRoleBinding(t, rStore, rUser.ID, "agent.update", store.RoleScopeProject, rProj.ID)
		rIdent := scopedIdentityFor(rUser, rProj.ID, allNonGated)
		rRec := httptest.NewRecorder()
		rSrv.handleReincarnateAgent(rRec, reincarnateRequest(t, rAgent.ID, rIdent,
			ReincarnateAgentRequest{Handoff: "h", Role: string(AgentRoleFull)}), rAgent.ID)
		require.Equal(t, http.StatusForbidden, rRec.Code, rRec.Body.String())
		assert.Contains(t, rRec.Body.String(), "delegation_ceiling")
	})

	t.Run("flag on", func(t *testing.T) {
		f := newUATCreateFixture(t, "ui-unlocked")
		f.setProjectAnnotation(t, projectSettingDefaultAgentRole, string(AgentRoleFull))
		setUATSecretReadExperiment(t, f.srv, true)
		ctx := context.Background()

		owner := hubMemberUser(t, f.store, "ui-unlocked-owner")
		grantFixtureRole(t, f.bypassAgentsFixture, owner.ID, store.ProjectRoleOwner)

		admin := hubMemberUser(t, f.store, "ui-unlocked-admin")
		grantFixtureRole(t, f.bypassAgentsFixture, admin.ID, store.ProjectRoleAdmin)

		member := hubMemberUser(t, f.store, "ui-unlocked-member")
		grantFixtureRole(t, f.bypassAgentsFixture, member.ID, store.ProjectRoleMember)

		projBoundary := TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.proj.ID}
		hubBoundary := TokenBoundary{Kind: BoundaryKindHub}

		// AC2: owner and admin can mint project:secret_read on a project boundary.
		_, _, err := f.srv.uatService.CreateTokenWithParams(mintUATSessionCtx(owner), CreateTokenParams{
			UserID:   owner.ID,
			Name:     "owner-secret-read",
			Boundary: projBoundary,
			Scopes:   []string{permissions.UATScopeProjectSecretRead},
		})
		require.NoError(t, err, "project-owner should mint project:secret_read on project boundary")

		_, _, err = f.srv.uatService.CreateTokenWithParams(mintUATSessionCtx(admin), CreateTokenParams{
			UserID:   admin.ID,
			Name:     "admin-secret-read",
			Boundary: projBoundary,
			Scopes:   []string{permissions.UATScopeProjectSecretRead},
		})
		require.NoError(t, err, "project-admin should mint project:secret_read on project boundary")

		// AC2: project-member is refused with UATScopeViolationError.
		_, _, err = f.srv.uatService.CreateTokenWithParams(mintUATSessionCtx(member), CreateTokenParams{
			UserID:   member.ID,
			Name:     "member-secret-read",
			Boundary: projBoundary,
			Scopes:   []string{permissions.UATScopeProjectSecretRead},
		})
		var scopeErr *UATScopeViolationError
		require.ErrorAs(t, err, &scopeErr, "project-member must be refused project:secret_read")
		assert.Equal(t, permissions.UATScopeProjectSecretRead, scopeErr.Selector)

		// AC2: hub boundary gets boundary_not_allowed.
		_, _, err = f.srv.uatService.CreateTokenWithParams(mintUATSessionCtx(owner), CreateTokenParams{
			UserID:   owner.ID,
			Name:     "hub-secret-read",
			Boundary: hubBoundary,
			Scopes:   []string{permissions.UATScopeProjectSecretRead},
		})
		var hubErr *UATScopeViolationError
		require.ErrorAs(t, err, &hubErr, "hub boundary must be refused project:secret_read")
		assert.Equal(t, permissions.UATScopeProjectSecretRead, hubErr.Selector)
		assert.Equal(t, MintDenialBoundaryNotAllowed, hubErr.Reason)

		// AC3: Derive the complete full selector set from MissingRoleSelectors (not hand-copied).
		emptyHop := uatHopEffectCeiling(store.DelegationPrincipalUser, owner.ID, uiProv(owner.ID), boundedCeiling())
		fullSelectors := missingRoleSelectors(emptyHop, AgentRoleFull)
		require.NotEmpty(t, fullSelectors, "MissingRoleSelectors(emptyHop, full) must return the full selector set")
		require.Contains(t, fullSelectors, permissions.UATScopeProjectSecretRead)
		t.Logf("MissingRoleSelectors(emptyHop, full) = %q", fullSelectors)

		// Mint a real UAT for owner with the derived full selector set and validate it.
		rawFullToken, _, err := f.srv.uatService.CreateTokenWithParams(mintUATSessionCtx(owner), CreateTokenParams{
			UserID:   owner.ID,
			Name:     "owner-full-role",
			Boundary: projBoundary,
			Scopes:   fullSelectors,
		})
		require.NoError(t, err)

		fullIdent, err := f.srv.uatService.ValidateToken(ctx, rawFullToken)
		require.NoError(t, err)

		// AC3: Explicit agentRole: full create returns 201 with appliedConfig.agentRole == full.
		rec := f.create(t, fullIdent, CreateAgentRequest{Name: "ui-full-explicit", AgentRole: string(AgentRoleFull)})
		explicitAgent, explicitEdge := f.createdAgent(t, rec, "ui-full-explicit")
		assert.Equal(t, string(AgentRoleFull), explicitAgent.AppliedConfig.AgentRole)
		assert.Contains(t, explicitEdge.PermissionIDs, "project.secret_read")

		// AC3: Omitted role returns full (when project default is full).
		rec = f.create(t, fullIdent, CreateAgentRequest{Name: "ui-full-default"})
		defaultAgent, defaultEdge := f.createdAgent(t, rec, "ui-full-default")
		assert.Equal(t, string(AgentRoleFull), defaultAgent.AppliedConfig.AgentRole)
		assert.Contains(t, defaultEdge.PermissionIDs, "project.secret_read")

		// AC3: Minted agent JWT contains project:secret:read.
		f.srv.setTestMintDevAuthOverride(false)
		mintedScopes, err := f.srv.authzService.CeilingFilteredAgentScopes(ctx, explicitAgent, f.srv.authzService.MintCandidateScopes(explicitAgent))
		require.NoError(t, err)
		require.Contains(t, mintedScopes, ScopeProjectSecretRead)
		agentJWT := mintRecordedMaterialToken(t, f.srv, f.store, explicitAgent.ID, f.proj.ID, mintedScopes, explicitAgent.Ancestry)
		parsedAgentIdent, err := f.srv.agentTokenService.ValidateAgentToken(agentJWT)
		require.NoError(t, err)
		assert.True(t, parsedAgentIdent.HasScope(ScopeProjectSecretRead), "minted agent JWT must contain project:secret:read")

		// AC4: Reincarnating a full agent with the UAT returns 202.
		rSrv, rStore, rProj, rAgent := reincarnateAuthzFixture(t)
		setUATSecretReadExperiment(t, rSrv, true)
		seedAgentEdge(t, rStore, rAgent.OwnerID, rAgent)
		rUser := newReincarnateAuthzUser(t, rStore, "ui-unlocked-reinc-user")
		grantProjectRole(t, rStore, rUser.ID, rProj.ID, store.ProjectRoleOwner)
		grantAgentLifecycleAtProject(t, rStore, rUser.ID, rProj.ID)
		grantAgentDelegationAtProject(t, rStore, rUser.ID, rProj.ID)
		grantPermissionViaRoleBinding(t, rStore, rUser.ID, "agent.update", store.RoleScopeProject, rProj.ID)
		reincSelectors := append(append([]string{}, fullSelectors...), "agent:update")
		rawReincToken, _, err := rSrv.uatService.CreateTokenWithParams(mintUATSessionCtx(rUser), CreateTokenParams{
			UserID:   rUser.ID,
			Name:     "owner-reinc-full",
			Boundary: TokenBoundary{Kind: BoundaryKindProject, ProjectID: rProj.ID},
			Scopes:   reincSelectors,
		})
		require.NoError(t, err)
		reincIdent, err := rSrv.uatService.ValidateToken(ctx, rawReincToken)
		require.NoError(t, err)
		rRec := httptest.NewRecorder()
		rSrv.handleReincarnateAgent(rRec, reincarnateRequest(t, rAgent.ID, reincIdent,
			ReincarnateAgentRequest{Handoff: "h", Role: string(AgentRoleFull)}), rAgent.ID)
		require.Equal(t, http.StatusAccepted, rRec.Code, rRec.Body.String())
		waitForReincarnationSettled(t, rStore, rAgent.ID)

		// AC5: Runtime project-secret read and list succeed for the UAT-created full agent.
		backend := secret.NewLocalBackend(f.store, "test-hub-id", "test-secret")
		f.srv.SetSecretBackend(backend)
		_, _, err = backend.Set(ctx, &secret.SetSecretInput{
			Name:       "PROJ_API_KEY",
			Value:      "s3cr3t-val",
			Scope:      secret.ScopeProject,
			ScopeID:    f.proj.ID,
			SecretType: secret.TypeEnvironment,
		})
		require.NoError(t, err)

		readRec := doRequestWithAgentToken(t, f.srv, http.MethodGet,
			"/api/v1/agents/"+explicitAgent.ID+"/secrets/PROJ_API_KEY?scope=project", nil, agentJWT)
		require.Equal(t, http.StatusOK, readRec.Code, "runtime project-secret read must succeed: %s", readRec.Body.String())
		var readResp struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		require.NoError(t, json.Unmarshal(readRec.Body.Bytes(), &readResp))
		decodedVal, err := base64.StdEncoding.DecodeString(readResp.Value)
		require.NoError(t, err)
		assert.Equal(t, "s3cr3t-val", string(decodedVal))

		listRec := doRequestWithAgentToken(t, f.srv, http.MethodGet,
			"/api/v1/agents/"+explicitAgent.ID+"/secrets?scope=project", nil, agentJWT)
		require.Equal(t, http.StatusOK, listRec.Code, "runtime project-secret list must succeed: %s", listRec.Body.String())
		var listResp AgentListSecretsResponse
		require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
		var listKeys []string
		for _, item := range listResp.Secrets {
			listKeys = append(listKeys, item.Key)
		}
		assert.Contains(t, listKeys, "PROJ_API_KEY")

		// AC5: After demoting the issuer to project-member, runtime project-secret read is refused
		// (oracle-resistant 404 not_found with no secret value returned; check 7 denies on project.secret_read).
		_, err = f.store.DeleteRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, owner.ID)
		require.NoError(t, err)
		grantFixtureRole(t, f.bypassAgentsFixture, owner.ID, store.ProjectRoleMember)
		demotedReadRec := doRequestWithAgentToken(t, f.srv, http.MethodGet,
			"/api/v1/agents/"+explicitAgent.ID+"/secrets/PROJ_API_KEY?scope=project", nil, agentJWT)
		assert.Equal(t, http.StatusNotFound, demotedReadRec.Code,
			"demoting issuer to project-member must refuse runtime project-secret read: %s", demotedReadRec.Body.String())
		assert.NotContains(t, demotedReadRec.Body.String(), base64.StdEncoding.EncodeToString([]byte("s3cr3t-val")))

		// Restore owner role before AC6 kill-switch check so 403 proves E3, not role demotion.
		_, err = f.store.DeleteRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, owner.ID)
		require.NoError(t, err)
		grantFixtureRole(t, f.bypassAgentsFixture, owner.ID, store.ProjectRoleOwner)

		// AC6 (kill switch): with the token minted while flag was on, turning the flag off
		// makes ValidateToken strip project.secret_read so explicit full create returns 403,
		// while an already-created agent keeps its edge and scopes.
		setUATSecretReadExperiment(t, f.srv, false)
		strippedIdent, err := f.srv.uatService.ValidateToken(ctx, rawFullToken)
		require.NoError(t, err)
		assert.NotContains(t, strippedIdent.Ceiling().PermissionIDs, "project.secret_read",
			"E3 must strip project.secret_read from the validated identity ceiling when flag is off")
		assert.Contains(t, strippedIdent.ScopedScopes(), permissions.UATScopeProjectSecretRead,
			"E3 leaves descriptive token.Scopes untouched")

		killRec := f.create(t, strippedIdent, CreateAgentRequest{Name: "ui-full-after-kill", AgentRole: string(AgentRoleFull)})
		assert.Contains(t, assertCeilingDenial(t, killRec), `agent role "full"`)
		_, err = f.store.GetAgentBySlug(ctx, f.proj.ID, "ui-full-after-kill")
		assert.ErrorIs(t, err, store.ErrNotFound, "denied create after kill switch must not write an agent row")

		// Already-created agent keeps project.secret_read on its edge and project:secret:read in its scopes.
		keptEdges := activeEdgesFor(t, f.store, explicitAgent.ID)
		require.Len(t, keptEdges, 1)
		assert.Contains(t, keptEdges[0].PermissionIDs, "project.secret_read")
		keptScopes, err := f.srv.authzService.CeilingFilteredAgentScopes(ctx, explicitAgent, f.srv.authzService.MintCandidateScopes(explicitAgent))
		require.NoError(t, err)
		assert.Contains(t, keptScopes, ScopeProjectSecretRead, "already-created agent keeps its scopes after kill switch flips off")

		// Verify error helper isn't unused (sentinel check).
		assert.True(t, errors.Is(scopeErr, ErrUATScopeViolation))
	})
}

// TestUATReincarnateDiagnostics_MissingSelectors verifies AC7 for reincarnate:
// explicit-role 403s name the missing selectors in the message and in
// details.missingSelectors, include the gate-off hint when
// hub.uat_secret_read_selector is off, and omit the hint when it is on.
func TestUATReincarnateDiagnostics_MissingSelectors(t *testing.T) {
	rSrv, rStore, rProj, rAgent := reincarnateAuthzFixture(t)
	seedAgentEdge(t, rStore, rAgent.OwnerID, rAgent)
	rUser := newReincarnateAuthzUser(t, rStore, "ui-reinc-diag-user")
	grantProjectRole(t, rStore, rUser.ID, rProj.ID, store.ProjectRoleOwner)
	grantAgentLifecycleAtProject(t, rStore, rUser.ID, rProj.ID)
	grantAgentDelegationAtProject(t, rStore, rUser.ID, rProj.ID)
	grantPermissionViaRoleBinding(t, rStore, rUser.ID, "agent.update", store.RoleScopeProject, rProj.ID)

	emptyHop := uatHopEffectCeiling(store.DelegationPrincipalUser, rUser.ID, uiProv(rUser.ID), boundedCeiling())
	allButSecretRead := []string{"agent:update"}
	for _, sel := range missingRoleSelectors(emptyHop, AgentRoleFull) {
		if sel != permissions.UATScopeProjectSecretRead {
			allButSecretRead = append(allButSecretRead, sel)
		}
	}
	rIdent := scopedIdentityFor(rUser, rProj.ID, allButSecretRead)

	// Flag off: includes missing selector, details.missingSelectors, and gate-off hint.
	recOff := httptest.NewRecorder()
	rSrv.handleReincarnateAgent(recOff, reincarnateRequest(t, rAgent.ID, rIdent,
		ReincarnateAgentRequest{Handoff: "h", Role: string(AgentRoleFull)}), rAgent.ID)
	msgOff := assertCeilingDenial(t, recOff)
	assert.Equal(t,
		`the credential's scopes do not cover the agent's role "full"; it also needs the selectors project:secret_read; add them, request a role the token covers, request role=none explicitly, or create from a session; project:secret_read is not enabled on this hub (experiment hub.uat_secret_read_selector)`,
		msgOff)
	errOff := decodeTargetAPIError(t, recOff)
	assert.Equal(t, []interface{}{permissions.UATScopeProjectSecretRead}, errOff.Details["missingSelectors"])

	// Flag on: includes missing selector and details.missingSelectors, omits gate-off hint.
	setUATSecretReadExperiment(t, rSrv, true)
	recOn := httptest.NewRecorder()
	rSrv.handleReincarnateAgent(recOn, reincarnateRequest(t, rAgent.ID, rIdent,
		ReincarnateAgentRequest{Handoff: "h", Role: string(AgentRoleFull)}), rAgent.ID)
	msgOn := assertCeilingDenial(t, recOn)
	assert.Equal(t,
		`the credential's scopes do not cover the agent's role "full"; it also needs the selectors project:secret_read; add them, request a role the token covers, request role=none explicitly, or create from a session`,
		msgOn)
	assert.NotContains(t, msgOn, "is not enabled on this hub")
	errOn := decodeTargetAPIError(t, recOn)
	assert.Equal(t, []interface{}{permissions.UATScopeProjectSecretRead}, errOn.Details["missingSelectors"])
}

// TestUATIntrinsic_RuntimeReadRefused: with the token the hub actually
// mints (filtered), the runtime read and the list of the owner's shared
// secrets are refused at check 4, while start delivers.
func TestUATIntrinsic_RuntimeReadRefused(t *testing.T) {
	f := newSDFixture(t, "ui-read")
	id, _ := f.uiDirect(t, "read", nil)
	ctx := context.Background()
	agent, err := f.Store.GetAgent(ctx, id)
	require.NoError(t, err)
	scopes, err := f.Server.authzService.CeilingFilteredAgentScopes(ctx, agent, f.Server.authzService.MintCandidateScopes(agent))
	require.NoError(t, err)
	require.NotContains(t, scopes, ScopeProjectSecretRead)
	token := mintRecordedMaterialToken(t, f.Server, f.Store, id, f.ProjectID, scopes, agent.Ancestry)

	code, _ := f.readAs(t, id, token, sdAlwaysKey)
	assert.Equal(t, http.StatusForbidden, code, "the runtime read is refused")
	listCode, _ := f.listKeys(t, id, token, "user")
	assert.Equal(t, http.StatusForbidden, listCode, "the list is refused")
	assert.True(t, sdStartDelivery(t, f.disp, f.Store, id).always, "control: start delivers")
}

// TestUATIntrinsic_ProgenyPathStillRefused: a descendant of a token-created
// agent at baseline does not reach its root's shared secrets through the
// progeny path, whose first decision is project.secret_read.
func TestUATIntrinsic_ProgenyPathStillRefused(t *testing.T) {
	f := newSDFixture(t, "ui-progeny")
	p, _ := f.uiDirect(t, "progeny-parent", nil)
	c, _ := f.agent(t, "progeny-child", []string{f.UserID, p})
	setAgentRole(t, f.Store, c, AgentRoleBaseline)
	ctx := context.Background()
	parent, err := f.Store.GetAgent(ctx, p)
	require.NoError(t, err)
	ceiling, err := f.Server.authzService.AgentRowEffectCeiling(ctx, parent)
	require.NoError(t, err)
	f.recordEdge(t, store.DelegationPrincipalAgent, p, c, ceiling, func(e *store.DelegationEdge) { e.Role = string(AgentRoleBaseline) })
	assert.Equal(t, sdDelivery{}, sdStartDelivery(t, f.disp, f.Store, c), "the progeny path stays refused")
}

// ---- legacy data ----------------------------------------------------------------

// TestUATIntrinsic_LegacyData covers the stored shapes the rule meets:
// token edges of both stored ceiling versions, a scope re-issued edge, a
// --role reincarnate from a token, and agents created by a token before
// GoogleCloudPlatform/scion#2355 (adopted edges, not uat).
func TestUATIntrinsic_LegacyData(t *testing.T) {
	t.Run("pre-ceiling token (Unspecified, normalized legacy list)", func(t *testing.T) {
		f := newSDFixture(t, "ui-legacy-unspec")
		legacy := permissions.NormalizeLegacyUATScopes([]string{"project:read", "agent:create"})
		id, _ := f.uiDirect(t, "unspec", func(e *store.DelegationEdge) {
			e.EffectCeiling = store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersionUnspecified, PermissionIDs: legacy}
		})
		require.True(t, f.ceiling(t, id, sdAlwaysKey).Allowed)
		assert.True(t, sdStartDelivery(t, f.disp, f.Store, id).always)
	})
	t.Run("V1 token", func(t *testing.T) {
		f := newSDFixture(t, "ui-legacy-v1")
		id, _ := f.uiDirect(t, "v1", nil)
		assert.True(t, sdStartDelivery(t, f.disp, f.Store, id).always)
	})
	t.Run("scope re-issued edge (new CreatedAt, same token)", func(t *testing.T) {
		f := newSDFixture(t, "ui-legacy-reissue")
		id, _ := f.uiDirect(t, "reissue", nil)
		edges := activeEdgesFor(t, f.Store, id)
		require.Len(t, edges, 1)
		now := time.Now()
		ok, err := f.Store.DeactivateDelegationEdgeGuarded(context.Background(), edges[0].ID, store.DelegationEdgeDeactivateGuard{},
			store.EdgeDeactivationScopeReissueReplaced, "ui-reissue")
		require.NoError(t, err)
		require.True(t, ok)
		f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, edges[0].EffectCeiling, func(e *store.DelegationEdge) {
			e.AuthorityProvenance = edges[0].AuthorityProvenance
			e.CreatedAt = now.Add(time.Minute)
		})
		assert.True(t, sdStartDelivery(t, f.disp, f.Store, id).always)
	})
	t.Run("role reincarnate from a token: the role cap reads the hop ceiling", func(t *testing.T) {
		prov := uiProv(uuid.NewString())
		stored := boundedCeiling(uatCeilingFromSelectors(t, minimalSelectors(t)...).PermissionIDs...)
		hop := uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, stored)
		for _, role := range []AgentRole{AgentRoleFull, AgentRoleBaseline, AgentRoleReadOnly} {
			_, _, storedFits := childRoleWithinCeiling(stored, role, true)
			_, _, hopFits := childRoleWithinCeiling(hop, role, true)
			assert.Equal(t, storedFits, hopFits, "%s: the intrinsic set does not change which role fits", role)
		}
	})
	t.Run("role reincarnate from a token through the handler", func(t *testing.T) {
		srv, s, project, agent := reincarnateAuthzFixture(t)
		seedAgentEdge(t, s, agent.OwnerID, agent)
		user := newReincarnateAuthzUser(t, s, "ui-role-pat")
		grantProjectRole(t, s, user.ID, project.ID, store.ProjectRoleOwner)
		grantAgentLifecycleAtProject(t, s, user.ID, project.ID)
		grantAgentDelegationAtProject(t, s, user.ID, project.ID)
		grantPermissionViaRoleBinding(t, s, user.ID, "agent.update", store.RoleScopeProject, project.ID)
		// --role is a patch flag: it needs agent.update and the agent:update scope.
		identity := scopedIdentityFor(user, project.ID, append(minimalSelectors(t), "agent:lifecycle", "agent:update"))

		// An explicit full role still does not fit the token's hop ceiling.
		rec := httptest.NewRecorder()
		srv.handleReincarnateAgent(rec, reincarnateRequest(t, agent.ID, identity,
			ReincarnateAgentRequest{Handoff: "h", Role: string(AgentRoleFull)}), agent.ID)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "delegation_ceiling")

		// A role change the token covers re-records the edge from the token.
		rec = httptest.NewRecorder()
		srv.handleReincarnateAgent(rec, reincarnateRequest(t, agent.ID, identity,
			ReincarnateAgentRequest{Handoff: "h", Role: string(AgentRoleReadOnly)}), agent.ID)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		waitForReincarnationSettled(t, s, agent.ID)
		edges := activeEdgesFor(t, s, agent.ID)
		require.Len(t, edges, 1)
		require.Equal(t, user.ID, edges[0].DelegatorID)
		require.True(t, uatRecordedHop(edges[0].DelegatorType, edges[0].DelegatorID, edges[0].AuthorityProvenance, edges[0].EffectCeiling), "the re-recorded edge is a token hop")
		for _, p := range authz.UatIntrinsicPermissionIDs {
			assert.False(t, EffectCeilingAllows(edges[0].EffectCeiling, p, false), "the stored edge stays the token's list (%s)", p)
		}
		reincarnated, err := s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		deliver, err := srv.authzService.ParentDeliverEligibility(context.Background(), reincarnated)
		require.NoError(t, err)
		assert.ElementsMatch(t, authz.HubDeliveryPermissionList, deliver, "the set applies to the re-recorded hop")
	})
	t.Run("agent created by a token before 2355: adopted edge, not uat", func(t *testing.T) {
		f := newSDFixture(t, "ui-legacy-adopted")
		id, _ := f.direct(t, "adopted", false)
		f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, boundedCeiling(uiTokenList...), func(e *store.DelegationEdge) {
			e.SourceCredentialKind = store.SourceCredentialSystemMigration
		})
		edge := activeEdgesFor(t, f.Store, id)[0]
		assert.False(t, uatRecordedHop(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling))
		d := f.ceiling(t, id, sdAlwaysKey)
		assert.False(t, d.UATIntrinsic(), "its own cohort decides; reason %q", d.Reason)
	})
}

// TestUATIntrinsic_NewChildEdgesCarryDeliver: the fold allows the deliver
// permissions at a token hop, so a new child edge records them
// (parentDeliverEligibility), and needs no exception.
func TestUATIntrinsic_NewChildEdgesCarryDeliver(t *testing.T) {
	f := newSDFixture(t, "ui-newchild")
	p, _ := f.uiDirect(t, "newchild", nil)
	ctx := context.Background()
	parent, err := f.Store.GetAgent(ctx, p)
	require.NoError(t, err)
	deliver, err := f.Server.authzService.ParentDeliverEligibility(ctx, parent)
	require.NoError(t, err)
	assert.ElementsMatch(t, authz.HubDeliveryPermissionList, deliver)
	ceiling, err := f.Server.authzService.AgentRowEffectCeiling(ctx, parent)
	require.NoError(t, err)
	for _, d := range authz.HubDeliveryPermissionList {
		assert.Contains(t, ceiling.PermissionIDs, d)
	}
	assert.NotContains(t, ceiling.PermissionIDs, "secret.use", "secret.use reaches a child only through the parent's coverage")
}

// TestUATIntrinsic_SchedulerUATAuthoredFireAndLiveness covers
// headless-identity-note.md §2.2:
//   - a live UAT-authored dispatch_agent fire creates an agent whose scheduler
//     edge is recognized by uatRecordedHop, delivering owner + shared progeny
//     user secrets and project launch material across create, start/restart,
//     and secret.use while keeping the UAT's frozen EffectCeiling intact
//     (ScopeProjectSecretRead withheld);
//   - revoking or expiring the UAT after authoring refuses the fire
//     (FireStatusRefused) before any agent is created, so nothing is delivered
//     or used.
func TestUATIntrinsic_SchedulerUATAuthoredFireAndLiveness(t *testing.T) {
	ctx := context.Background()

	t.Run("live_uat_fire_delivers_at_create_and_start_within_frozen_ceiling", func(t *testing.T) {
		f := newSchedFire(t, "ui-sched-live")
		client := f.withDispatcher(t)
		disp := f.srv.GetDispatcher().(*HTTPAgentDispatcher)
		disp.SetSecretBackend(secret.NewLocalBackend(f.store, "test-hub-id", "test-secret"))
		disp.SetHubID("test-hub-id")
		disp.SetAuthzService(f.srv.authzService)
		f.srv.registerFireActions()

		privateSecretID := api.NewUUID()
		sharedSecretID := api.NewUUID()
		projSecretID := api.NewUUID()
		for _, sc := range []*store.Secret{
			{
				ID:             privateSecretID,
				Key:            "UAT_SCHED_PRIVATE",
				EncryptedValue: "uat-private-val",
				SecretType:     store.SecretTypeEnvironment,
				Target:         "UAT_SCHED_PRIVATE",
				Scope:          store.ScopeUser,
				ScopeID:        f.creator.ID,
				InjectionMode:  store.InjectionModeAlways,
				AllowProgeny:   false,
				CreatedBy:      f.creator.ID,
			},
			{
				ID:             sharedSecretID,
				Key:            "UAT_SCHED_SHARED",
				EncryptedValue: "uat-shared-val",
				SecretType:     store.SecretTypeEnvironment,
				Target:         "UAT_SCHED_SHARED",
				Scope:          store.ScopeUser,
				ScopeID:        f.creator.ID,
				InjectionMode:  store.InjectionModeAlways,
				AllowProgeny:   true,
				CreatedBy:      f.creator.ID,
			},
			{
				ID:             projSecretID,
				Key:            "UAT_SCHED_PROJECT",
				EncryptedValue: "uat-project-val",
				SecretType:     store.SecretTypeEnvironment,
				Target:         "UAT_SCHED_PROJECT",
				Scope:          store.ScopeProject,
				ScopeID:        f.proj.ID,
				InjectionMode:  store.InjectionModeAlways,
			},
		} {
			require.NoError(t, f.store.CreateSecret(ctx, sc))
		}

		// Mint UAT with minimalSelectors (readonly + agent:create; NO project:secret:read).
		tok := f.storedUAT(t, minimalSelectors(t)...)
		evt := withUATRevision(f.event("uat-sched-child"), tok)
		require.NoError(t, f.fire(t, evt))

		child, edge := f.child(t, "uat-sched-child")
		require.True(t, uatRecordedHop(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling))
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole, "frozen UAT ceiling caps full down to baseline because project.secret_read is not intrinsic")

		// Minted agent token must NOT gain ScopeProjectSecretRead.
		require.NotNil(t, client.lastCreateReq)
		claims, err := f.srv.GetAgentTokenService().ValidateAgentToken(client.lastCreateReq.AgentToken)
		require.NoError(t, err)
		assert.NotContains(t, claims.Scopes, ScopeProjectSecretRead)

		// Create-time delivery includes owner private, owner shared, and project launch secrets.
		byName := make(map[string]string, len(client.lastCreateReq.ResolvedSecrets))
		for _, rs := range client.lastCreateReq.ResolvedSecrets {
			byName[rs.Name] = rs.Value
		}
		assert.Equal(t, "uat-private-val", byName["UAT_SCHED_PRIVATE"])
		assert.Equal(t, "uat-shared-val", byName["UAT_SCHED_SHARED"])
		assert.Equal(t, "uat-project-val", byName["UAT_SCHED_PROJECT"])

		// Start-time delivery (selectDeliverySecrets) and runtime secret.use parent ceiling
		// also succeed on the UAT-initiated scheduler hop (matching interactive UAT create).
		startSecrets, _, err := disp.selectDeliverySecrets(ctx, newDeliverySelector(f.srv.authzService, child, PurposeRestart), child)
		require.NoError(t, err)
		startMap := make(map[string]string, len(startSecrets))
		for _, rs := range startSecrets {
			startMap[rs.Name] = rs.Value
		}
		assert.Equal(t, "uat-private-val", startMap["UAT_SCHED_PRIVATE"])
		assert.Equal(t, "uat-shared-val", startMap["UAT_SCHED_SHARED"])
		assert.Equal(t, "uat-project-val", startMap["UAT_SCHED_PROJECT"])

		agentIdent := &agentIdentityWrapper{claims}
		useDecision := f.srv.authzService.EvaluateUserSecretParentCeiling(
			ctx, agentIdent, userSecretResource(sharedSecretID, f.creator.ID))
		assert.True(t, useDecision.Allowed, "unexpected deny: %s (%s)", useDecision.Reason, useDecision.DenyCause)
	})

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *schedFire) *store.UserAccessToken
	}{
		{
			name: "revoked_uat_after_authoring_delivers_and_uses_nothing",
			mutate: func(t *testing.T, f *schedFire) *store.UserAccessToken {
				tok := f.storedUAT(t, minimalSelectors(t)...)
				require.NoError(t, f.store.RevokeUserAccessToken(ctx, tok.ID))
				return tok
			},
		},
		{
			name: "expired_uat_after_authoring_delivers_and_uses_nothing",
			mutate: func(t *testing.T, f *schedFire) *store.UserAccessToken {
				return f.storedUATExpiring(t, time.Now().Add(-time.Minute), minimalSelectors(t)...)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSchedFire(t, "ui-sched-"+strings.Split(tc.name, "_")[0])
			client := f.withDispatcher(t)
			disp := f.srv.GetDispatcher().(*HTTPAgentDispatcher)
			disp.SetSecretBackend(secret.NewLocalBackend(f.store, "test-hub-id", "test-secret"))
			disp.SetHubID("test-hub-id")
			disp.SetAuthzService(f.srv.authzService)
			f.srv.registerFireActions()

			require.NoError(t, f.store.CreateSecret(ctx, &store.Secret{
				ID:             api.NewUUID(),
				Key:            "UAT_NEVER_DELIVERED",
				EncryptedValue: "must-never-leave-hub",
				SecretType:     store.SecretTypeEnvironment,
				Target:         "UAT_NEVER_DELIVERED",
				Scope:          store.ScopeUser,
				ScopeID:        f.creator.ID,
				InjectionMode:  store.InjectionModeAlways,
				AllowProgeny:   true,
				CreatedBy:      f.creator.ID,
			}))

			tok := tc.mutate(t, f)
			evt := withUATRevision(f.event("uat-dead-child"), tok)
			out := f.srv.fireAction(ctx, hubfire.FireRequest{
				ProjectID:  f.proj.ID,
				Authority:  scheduledRecordedAuthority(evt),
				ActionType: "dispatch_agent",
				Payload:    evt.Payload,
				FireAt:     evt.FireAt,
			})
			assert.Equal(t, hubfire.FireStatusRefused, out.Status)
			f.assertNoChild(t, "uat-dead-child")
			assert.False(t, client.createCalled, "broker must not be called when UAT is revoked or expired")
			assert.Nil(t, client.lastCreateReq, "no create request or secret material may be built")
		})
	}
}
