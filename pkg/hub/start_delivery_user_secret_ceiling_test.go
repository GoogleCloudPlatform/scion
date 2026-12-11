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

// Package hub — start-time delivery of user-scope secrets
// (startSecretResolveOpts) against the runtime read (check 8). The start
// sites are driven, resolveSecrets (the create-time dispatch paths),
// resolveAsNeededForKeys and the start and restart launch selection
// (selectDeliverySecrets, which must deliver exactly what resolveSecrets
// does of the owner's user-scope rows), over both user-scope paths:
//   - the progeny path (an agent created by an agent): start delivery
//     equals the runtime read;
//   - the owner path (an agent created by a user, whose OwnerID is that
//     user): for a row shared with progeny, start delivery equals the
//     user-scope secret parent ceiling verdict (the read's step 10); a row
//     not shared with progeny is held to the owner material chain rule
//     (start_owner_material_chain_test.go), so it is withheld only where
//     the agent's chain ends at another user.
//
// The two residual cases are a terminal user whose access constraint allows
// project.secret_read but not secret.use (S4b), and a chain whose terminal
// user is not the secret's owner at the head of the ancestry (S8), reached
// through a cross-user reincarnation.
package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// sdAlwaysKey is shared with progeny and injected at start
	// (resolveSecrets).
	sdAlwaysKey   = "SD_ALWAYS_KEY"
	sdAlwaysValue = "sd-always-user-value"
	// sdAsNeededKey is shared with progeny and as-needed
	// (resolveAsNeededForKeys).
	sdAsNeededKey   = "SD_AS_NEEDED_KEY"
	sdAsNeededValue = "sd-as-needed-user-value"
	// sdPrivateKey is not shared with progeny.
	sdPrivateKey   = "SD_PRIVATE_KEY"
	sdPrivateValue = "sd-private-user-value"
)

// sdShareOwnerSecrets writes the owner's three user-scope secrets, recorded
// as created by the owner (the attribution every writer records).
func sdShareOwnerSecrets(t *testing.T, backend secret.SecretBackend, ownerID string) {
	t.Helper()
	for _, in := range []*secret.SetSecretInput{
		{Name: sdAlwaysKey, Value: sdAlwaysValue, InjectionMode: store.InjectionModeAlways, AllowProgeny: true},
		{Name: sdAsNeededKey, Value: sdAsNeededValue, InjectionMode: store.InjectionModeAsNeeded, AllowProgeny: true},
		{Name: sdPrivateKey, Value: sdPrivateValue, InjectionMode: store.InjectionModeAlways},
	} {
		in.SecretType = store.SecretTypeEnvironment
		in.Target = in.Name
		in.Scope = store.ScopeUser
		in.ScopeID = ownerID
		in.CreatedBy = ownerID
		in.UpdatedBy = ownerID
		_, _, err := backend.Set(context.Background(), in)
		require.NoError(t, err)
	}
}

// sdDispatcher is a production dispatcher over the server's store, secret
// backend and authorization service.
func sdDispatcher(srv *Server, s store.Store) *HTTPAgentDispatcher {
	d := NewHTTPAgentDispatcherWithClient(s, &mockRuntimeBrokerClient{}, false, slog.Default())
	d.SetSecretBackend(srv.secretBackend)
	d.SetAuthzService(srv.authzService)
	return d
}

// sdDelivery is what start time delivers of the owner's user-scope secrets:
// always is sdAlwaysKey from resolveSecrets, asNeeded is sdAsNeededKey from
// resolveAsNeededForKeys, private is sdPrivateKey from resolveSecrets. Each
// counts only the user-scope row's value. sdStartDelivery also checks that
// the start and restart launch selection deliver always and private
// exactly as resolveSecrets does (as-needed rows are never part of it).
type sdDelivery struct {
	always   bool
	asNeeded bool
	private  bool
}

func sdStartDelivery(t *testing.T, d *HTTPAgentDispatcher, s store.Store, agentID string) sdDelivery {
	t.Helper()
	ctx := context.Background()
	agent, err := s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	var out sdDelivery
	resolved, _, err := d.resolveSecrets(ctx, agent)
	require.NoError(t, err)
	for _, r := range resolved {
		if r.Source != store.ScopeUser {
			continue
		}
		switch r.Name {
		case sdAlwaysKey:
			out.always = r.Value == sdAlwaysValue
		case sdPrivateKey:
			out.private = r.Value == sdPrivateValue
		}
	}
	got, err := d.resolveAsNeededForKeys(ctx, agent, []string{sdAsNeededKey}, nil)
	require.NoError(t, err)
	out.asNeeded = got[sdAsNeededKey] == sdAsNeededValue

	for _, purpose := range []MaterialPurpose{PurposeDispatch, PurposeRestart} {
		selected, _, err := d.selectDeliverySecrets(ctx, newDeliverySelector(d.authzService, agent, purpose), agent)
		require.NoError(t, err)
		var always, private bool
		for _, r := range selected {
			if r.Source != store.ScopeUser {
				continue
			}
			switch r.Name {
			case sdAlwaysKey:
				always = r.Value == sdAlwaysValue
			case sdAsNeededKey:
				assert.Fail(t, "an as-needed row is never part of the launch selection", "purpose %s", purpose)
			case sdPrivateKey:
				private = r.Value == sdPrivateValue
			}
		}
		assert.Equal(t, out.always, always, "launch selection (%s) delivers %s as resolveSecrets does", purpose, sdAlwaysKey)
		assert.Equal(t, out.private, private, "launch selection (%s) delivers %s as resolveSecrets does", purpose, sdPrivateKey)
	}
	return out
}

// sdFixture is the material fixture with the backfill complete, the owner's
// secrets written and a production dispatcher.
type sdFixture struct {
	*userScopeCeilingFixture
	disp *HTTPAgentDispatcher
}

func newSDFixture(t *testing.T, name string) *sdFixture {
	t.Helper()
	f := &userScopeCeilingFixture{materialFixture: newMaterialFixture(t, name)}
	setBackfillCompleted(t, f.Store)
	sdShareOwnerSecrets(t, f.Server.secretBackend, f.UserID)
	return &sdFixture{userScopeCeilingFixture: f, disp: sdDispatcher(f.Server, f.Store)}
}

// agent stores a full-role agent with the given ancestry, created and owned
// by the last ancestry entry (as the create path records it), and returns
// its ID and a recorded token for it.
func (f *sdFixture) agent(t *testing.T, name string, ancestry []string) (string, string) {
	t.Helper()
	id := tid("sd-agent-" + name)
	creator := ancestry[len(ancestry)-1]
	require.NoError(t, f.Store.CreateAgent(context.Background(), &store.Agent{
		ID: id, Slug: "sd-" + id[:8], Name: "sd-" + id[:8], ProjectID: f.ProjectID, Phase: "running",
		CreatedBy: creator, OwnerID: creator, StateVersion: 1,
		AppliedConfig: &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)}, Ancestry: ancestry,
	}))
	return id, mintRecordedMaterialToken(t, f.Server, f.Store, id, f.ProjectID, []AgentTokenScope{ScopeProjectSecretRead}, ancestry)
}

// direct is an agent created by the fixture user (owner path), with a
// recorded principal edge from the user unless edge is false.
func (f *sdFixture) direct(t *testing.T, name string, edge bool) (string, string) {
	t.Helper()
	id, token := f.agent(t, name, []string{f.UserID})
	if edge {
		f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
	}
	return id, token
}

// progeny is an agent C created by an agent P created by the fixture user
// (progeny path): U -> P with a recorded principal edge, and P -> C with a
// recorded principal edge unless childEdge is false. It returns C and P.
func (f *sdFixture) progeny(t *testing.T, name string, childEdge bool) (child, token, parent string) {
	t.Helper()
	parent, _ = f.agent(t, name+"-p", []string{f.UserID})
	f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, parent, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
	child, token = f.agent(t, name+"-c", []string{f.UserID, parent})
	if childEdge {
		f.recordEdge(t, store.DelegationPrincipalAgent, parent, child, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
	}
	return child, token, parent
}

// read is the runtime by-key read (check 8) of key for the agent.
func (f *sdFixture) read(t *testing.T, agentID, token, key string) bool {
	t.Helper()
	code, _ := f.readAs(t, agentID, token, key)
	return code == http.StatusOK
}

// ceiling is the user-scope secret parent ceiling verdict for the agent on
// the owner's row of key.
func (f *sdFixture) ceiling(t *testing.T, agentID, key string) ParentCeilingDecision {
	t.Helper()
	ctx := context.Background()
	agent, err := f.Store.GetAgent(ctx, agentID)
	require.NoError(t, err)
	meta, err := f.Server.secretBackend.GetMeta(ctx, key, store.ScopeUser, f.UserID)
	require.NoError(t, err)
	ident := newFullAgentIdentity(agentID, f.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead})
	return f.Server.authzService.EvaluateUserSecretParentCeiling(ctx, ident, userSecretResource(meta.ID, meta.ScopeID))
}

// constrainAllBut adds a system access constraint on the principal that
// allows every registered permission except the excluded one.
func constrainAllBut(t *testing.T, s store.Store, principalType, principalID, excluded string) {
	t.Helper()
	perms := make([]string, 0, len(permissions.Registry))
	for _, p := range permissions.Registry {
		if p.ID != excluded {
			perms = append(perms, p.ID)
		}
	}
	_, err := s.CreateAccessConstraint(context.Background(), &store.AccessConstraint{
		Name:                 "sd-" + principalType + "-" + principalID[:8],
		SubjectKind:          store.ConstraintSubjectPrincipal,
		SubjectPrincipalType: pvStrPtr(principalType),
		SubjectPrincipalID:   pvStrPtr(principalID),
		ScopeType:            store.RoleScopeSystem,
		MaximumPermissions:   perms,
		Purpose:              "sd test constraint",
		CreatedBy:            "sd-test",
	})
	require.NoError(t, err)
}

// TestStartDelivery_CleanChainsDeliver: on a clean recorded chain, start
// delivers the owner's shared secrets at both sites and the runtime read
// returns them, on the owner path (a direct agent, Ancestry [U]: the
// ceiling's progeny set holds the owner's own shared rows, so S5-S8 pass)
// and on the progeny path. The owner's unshared secret is delivered on the
// owner path only.
func TestStartDelivery_CleanChainsDeliver(t *testing.T) {
	f := newSDFixture(t, "sd-clean")

	direct, directToken := f.direct(t, "clean-direct", true)
	d := f.ceiling(t, direct, sdAlwaysKey)
	require.True(t, d.Allowed, "owner path: the ceiling allows the owner's shared row for the owner's direct agent; reason %q", d.Reason)
	assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: true}, sdStartDelivery(t, f.disp, f.Store, direct))
	assert.True(t, f.read(t, direct, directToken, sdAlwaysKey))
	assert.True(t, f.read(t, direct, directToken, sdAsNeededKey))

	child, childToken, _ := f.progeny(t, "clean-progeny", true)
	assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: false}, sdStartDelivery(t, f.disp, f.Store, child))
	assert.True(t, f.read(t, child, childToken, sdAlwaysKey))
	assert.True(t, f.read(t, child, childToken, sdAsNeededKey))
}

// TestStartDelivery_TerminalUserSecretUseConstraint (residual case (a),
// S4b): the terminal user holds an access constraint that allows
// project.secret_read but not secret.use. The runtime read refuses the
// shared secret, and start delivery refuses it too, at both sites, on the
// progeny and the owner path. Before the fix start delivered it (the
// progeny path checked project.secret_read only; the owner path checked
// nothing). The unshared row stays delivered on the owner path.
func TestStartDelivery_TerminalUserSecretUseConstraint(t *testing.T) {
	for _, tc := range []struct {
		name        string
		build       func(t *testing.T, f *sdFixture) (string, string)
		wantPrivate bool
	}{
		{"owner path", func(t *testing.T, f *sdFixture) (string, string) {
			return f.direct(t, "s4b-direct", true)
		}, true},
		{"progeny path", func(t *testing.T, f *sdFixture) (string, string) {
			c, tok, _ := f.progeny(t, "s4b-progeny", true)
			return c, tok
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSDFixture(t, "sd-s4b-"+tc.name[:5])
			agentID, token := tc.build(t, f)
			constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)

			assert.False(t, f.read(t, agentID, token, sdAlwaysKey), "the runtime read refuses under the secret.use constraint")
			assert.False(t, f.read(t, agentID, token, sdAsNeededKey), "the runtime read refuses under the secret.use constraint")
			d := f.ceiling(t, agentID, sdAlwaysKey)
			require.False(t, d.Allowed)
			assert.Equal(t, DenyCauseCeilingDelegatorLacksPermission, d.DenyCause, "S4b denies; reason %q", d.Reason)

			assert.Equal(t, sdDelivery{always: false, asNeeded: false, private: tc.wantPrivate},
				sdStartDelivery(t, f.disp, f.Store, agentID),
				"start delivery must refuse the shared secret at both sites, as the read does")
		})
	}
}

// TestStartDelivery_OwnerRowDeniedFallsBackToLowerScope: a shared owner row
// that the check refuses is skipped inside the resolver, so a project row
// with the same key is delivered instead of nothing.
func TestStartDelivery_OwnerRowDeniedFallsBackToLowerScope(t *testing.T) {
	f := newSDFixture(t, "sd-fallback")
	direct, _ := f.direct(t, "fallback-direct", true)
	_, _, err := f.Server.secretBackend.Set(context.Background(), &secret.SetSecretInput{
		Name: sdAlwaysKey, Value: "sd-project-value", SecretType: store.SecretTypeEnvironment, Target: sdAlwaysKey,
		Scope: store.ScopeProject, ScopeID: f.ProjectID, InjectionMode: store.InjectionModeAlways,
	})
	require.NoError(t, err)
	constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)

	agent, err := f.Store.GetAgent(context.Background(), direct)
	require.NoError(t, err)
	resolved, _, err := f.disp.resolveSecrets(context.Background(), agent)
	require.NoError(t, err)
	var got *ResolvedSecret
	for i := range resolved {
		if resolved[i].Name == sdAlwaysKey {
			got = &resolved[i]
		}
	}
	require.NotNil(t, got, "the project row with the same key is still delivered")
	assert.Equal(t, store.ScopeProject, got.Source)
	assert.Equal(t, "sd-project-value", got.Value)

	// The start and restart launch selection skip the refused owner row the
	// same way, before its value is read. The project row is still subject
	// to its own delivery decision there, so only the owner row's absence
	// and, when the key is delivered, its source are asserted.
	for _, purpose := range []MaterialPurpose{PurposeDispatch, PurposeRestart} {
		selected, _, err := f.disp.selectDeliverySecrets(context.Background(), newDeliverySelector(f.disp.authzService, agent, purpose), agent)
		require.NoError(t, err)
		for _, r := range selected {
			if r.Name == sdAlwaysKey {
				assert.Equal(t, store.ScopeProject, r.Source, "launch selection (%s): the refused owner row is not delivered", purpose)
				assert.Equal(t, "sd-project-value", r.Value)
			}
		}
	}
}

// TestStartDelivery_ParityWithRuntimeRead runs one chain matrix through
// start delivery (both sites) and the runtime read. On the progeny path
// start equals the read. On the owner path start equals the ceiling verdict
// (the read's step 10) for a recorded chain; where the read is narrower
// than the ceiling (the agent's own access constraint, which only Decide
// applies) the case says so. A chain without recorded provenance: progeny
// start refuses it (secret.use requires recorded provenance at S3a), owner
// start withholds the shared row (chain_unrecorded), and the read refuses
// it (chain_unrecorded).
func TestStartDelivery_ParityWithRuntimeRead(t *testing.T) {
	type built struct{ agentID, token string }
	cases := []struct {
		name      string
		owner     bool // owner path (direct agent) rather than progeny path
		build     func(t *testing.T, f *sdFixture) built
		wantStart bool
		wantRead  bool
		// recorded is set for an owner-path case whose chain has recorded
		// provenance: start must equal the ceiling verdict.
		recorded bool
	}{
		// Owner path.
		{"owner/clean", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-clean", true)
			return built{id, tok}
		}, true, true, true},
		{"owner/bounded without secret.use", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-bounded", false)
			f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, boundedCeiling("project.read", "project.secret_read"), nil)
			return built{id, tok}
		}, false, false, true},
		{"owner/bounded with secret.use", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-bounded-use", false)
			f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, boundedCeiling("project.read", "project.secret_read", "secret.use"), nil)
			return built{id, tok}
		}, true, true, true},
		{"owner/terminal user secret.use constraint (S4b)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-s4b", true)
			constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
			return built{id, tok}
		}, false, false, true},
		{"owner/edge from another user (S8)", true, func(t *testing.T, f *sdFixture) built {
			other := tid("pm-o-s8-other")
			createDCUser(t, f.Store, other, "pm-o-s8-other@test.com", f.ProjectID, store.ProjectRoleOwner)
			id, tok := f.direct(t, "pm-o-s8", false)
			f.recordEdge(t, store.DelegationPrincipalUser, other, id, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
			return built{id, tok}
		}, false, false, true},
		{"owner/agent secret.use constraint (read only)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-agentc", true)
			constrainAllBut(t, f.Store, "agent", id, secretUsePermission)
			return built{id, tok}
		}, true, false, true},
		// A hop recorded from the owner's access token: secret.use is
		// intrinsic to it (uatHopEffectCeiling) and every other clause still
		// applies. The read here uses an unfiltered token to show step 10
		// agrees with start; the token the hub mints lacks
		// project:secret:read, so the real read stops at check 4
		// (TestUATIntrinsic_RuntimeReadRefused).
		{"owner/token hop", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.uiDirect(t, "pm-o-uat", nil)
			return built{id, tok}
		}, true, true, true},
		{"owner/token hop, terminal user secret.use constraint (S4b)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.uiDirect(t, "pm-o-uat-s4b", nil)
			constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
			return built{id, tok}
		}, false, false, true},
		{"owner/token hop, agent secret.use constraint (read only)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.uiDirect(t, "pm-o-uat-agentc", nil)
			constrainAllBut(t, f.Store, "agent", id, secretUsePermission)
			return built{id, tok}
		}, true, false, true},
		{"owner/edge without provenance (legacy)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-unrec", false)
			createDCEdge(t, f.Store, store.DelegationPrincipalUser, f.UserID, store.DelegationPrincipalAgent, id,
				store.RoleScopeProject, f.ProjectID, string(AgentRoleFull))
			return built{id, tok}
		}, false, false, false},
		// LEGACY DATA: further owner-path chains without recorded
		// provenance. Start withholds the shared row and the read refuses
		// it, both chain_unrecorded.
		{"owner/no edge (legacy)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-noedge", false)
			return built{id, tok}
		}, false, false, false},
		{"owner/migration sentinel (legacy)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-sentinel", false)
			f.recordEdge(t, store.DelegationPrincipalUser, migrationDelegatorID, id, store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}, func(e *store.DelegationEdge) {
				e.ProvenanceVersion = 0
			})
			return built{id, tok}
		}, false, false, false},
		{"owner/recorded principal does not type-check (legacy)", true, func(t *testing.T, f *sdFixture) built {
			id, tok := f.direct(t, "pm-o-badprincipal", false)
			f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, func(e *store.DelegationEdge) {
				e.SourcePrincipalKind = store.DelegationPrincipalAgent
			})
			return built{id, tok}
		}, false, false, false},
		// Progeny path.
		{"progeny/clean", false, func(t *testing.T, f *sdFixture) built {
			c, tok, _ := f.progeny(t, "pm-p-clean", true)
			return built{c, tok}
		}, true, true, false},
		{"progeny/bounded without secret.use", false, func(t *testing.T, f *sdFixture) built {
			c, tok, p := f.progeny(t, "pm-p-bounded", false)
			f.recordEdge(t, store.DelegationPrincipalAgent, p, c, boundedCeiling("project.read", "project.secret_read"), nil)
			return built{c, tok}
		}, false, false, false},
		{"progeny/intermediate agent held", false, func(t *testing.T, f *sdFixture) built {
			c, tok, p := f.progeny(t, "pm-p-held", true)
			holdAgent(t, f.Store, p, f.ProjectID, f.UserID)
			return built{c, tok}
		}, false, false, false},
		{"progeny/terminal user secret.use constraint (S4b)", false, func(t *testing.T, f *sdFixture) built {
			c, tok, _ := f.progeny(t, "pm-p-s4b", true)
			constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
			return built{c, tok}
		}, false, false, false},
		{"progeny/edge from another user (S8)", false, func(t *testing.T, f *sdFixture) built {
			other := tid("pm-p-s8-other")
			createDCUser(t, f.Store, other, "pm-p-s8-other@test.com", f.ProjectID, store.ProjectRoleOwner)
			c, tok, _ := f.progeny(t, "pm-p-s8", false)
			f.recordEdge(t, store.DelegationPrincipalUser, other, c, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
			return built{c, tok}
		}, false, false, false},
		{"progeny/agent secret.use constraint", false, func(t *testing.T, f *sdFixture) built {
			c, tok, _ := f.progeny(t, "pm-p-agentc", true)
			constrainAllBut(t, f.Store, "agent", c, secretUsePermission)
			return built{c, tok}
		}, false, false, false},
		{"progeny/edge without provenance (legacy)", false, func(t *testing.T, f *sdFixture) built {
			c, tok, p := f.progeny(t, "pm-p-unrec", false)
			createDCEdge(t, f.Store, store.DelegationPrincipalAgent, p, store.DelegationPrincipalAgent, c,
				store.RoleScopeProject, f.ProjectID, string(AgentRoleFull))
			return built{c, tok}
		}, false, false, false},
	}
	// The owner-path cases whose chain is not recorded to the owner (it
	// ends at another user, or its own edge has no recorded provenance):
	// the owner material chain rule withholds the unshared row too.
	privateWithheld := map[string]bool{
		"owner/edge from another user (S8)":                     true,
		"owner/edge without provenance (legacy)":                true,
		"owner/no edge (legacy)":                                true,
		"owner/migration sentinel (legacy)":                     true,
		"owner/recorded principal does not type-check (legacy)": true,
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSDFixture(t, "sd-pm-"+string(rune('a'+i)))
			b := tc.build(t, f)

			got := sdStartDelivery(t, f.disp, f.Store, b.agentID)
			assert.Equal(t, tc.wantStart, got.always, "resolveSecrets")
			assert.Equal(t, tc.wantStart, got.asNeeded, "resolveAsNeededForKeys")
			assert.Equal(t, got.always, got.asNeeded, "the two start sites agree")
			assert.Equal(t, tc.owner && !privateWithheld[tc.name], got.private,
				"the unshared row is delivered on the owner path only, where the chain is recorded to the owner")

			readAlways := f.read(t, b.agentID, b.token, sdAlwaysKey)
			readAsNeeded := f.read(t, b.agentID, b.token, sdAsNeededKey)
			assert.Equal(t, tc.wantRead, readAlways, "runtime read of %s", sdAlwaysKey)
			assert.Equal(t, tc.wantRead, readAsNeeded, "runtime read of %s", sdAsNeededKey)

			if tc.recorded {
				d := f.ceiling(t, b.agentID, sdAlwaysKey)
				assert.Equal(t, d.Allowed, got.always, "owner path: start equals the ceiling verdict (reason %q)", d.Reason)
			}
		})
	}
}

// sdReincarnation is a reincarnate-test server with a real secret backend,
// the creator's shared secrets and a production dispatcher.
type sdReincarnation struct {
	srv     *Server
	s       store.Store
	project *store.Project
	broker  *store.RuntimeBroker
	disp    *HTTPAgentDispatcher
	creator string
}

func newSDReincarnation(t *testing.T) *sdReincarnation {
	t.Helper()
	srv, s, project, broker := setupReincarnateTestServer(t, newReincarnateTestDispatcher())
	setBackfillCompleted(t, s)
	srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
	// newReincarnateTestAgent records this user as the agent's creator. It
	// owns the project (its only built-in membership), so the later standing
	// checks find a project binding and add none.
	creator := tid("user-creator")
	ensureActiveUser(t, s, creator)
	grantProjectRole(t, s, creator, project.ID, store.ProjectRoleOwner)
	sdShareOwnerSecrets(t, srv.secretBackend, creator)
	return &sdReincarnation{srv: srv, s: s, project: project, broker: broker, disp: sdDispatcher(srv, s), creator: creator}
}

// reincarnateByOtherUser has a second user B, who may update and reincarnate
// agents in the project and holds project.secret_read there, reincarnate the
// agent with a role change, and asserts the reincarnation re-recorded the
// agent's edge to B. It returns B.
func (r *sdReincarnation) reincarnateByOtherUser(t *testing.T, agentID string, role AgentRole) *store.User {
	t.Helper()
	b := newReincarnateAuthzUser(t, r.s, tidSlugSafe(t.Name()))
	grantProjectRole(t, r.s, b.ID, r.project.ID, store.ProjectRoleOwner)
	grantAgentLifecycleAtProject(t, r.s, b.ID, r.project.ID)
	grantAgentDelegationAtProject(t, r.s, b.ID, r.project.ID)
	grantPermissionViaRoleBinding(t, r.s, b.ID, "agent.update", store.RoleScopeProject, r.project.ID)
	id := NewAuthenticatedUser(b.ID, b.Email, b.DisplayName, b.Role, "web")

	rec := httptest.NewRecorder()
	r.srv.handleReincarnateAgent(rec, reincarnateRequest(t, agentID, id, ReincarnateAgentRequest{Handoff: "h", Role: string(role)}), agentID)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	waitForReincarnationSettled(t, r.s, agentID)

	edges, err := r.s.GetDelegationEdgesForDelegate(context.Background(), store.DelegationPrincipalAgent, agentID)
	require.NoError(t, err)
	require.Len(t, edges, 1)
	require.Equal(t, store.DelegationPrincipalUser, edges[0].DelegatorType)
	require.Equal(t, b.ID, edges[0].DelegatorID, "the reincarnation re-records the agent's authority to B")
	agent, err := r.s.GetAgent(context.Background(), agentID)
	require.NoError(t, err)
	require.Equal(t, r.creator, agent.Ancestry[0], "the ancestry still starts at the creator")
	return b
}

// readAllows is check 8 for the agent on the creator's row of key, with the
// agent's stored ancestry and the given token scopes.
func (r *sdReincarnation) readAllows(t *testing.T, agentID, key string, scopes []AgentTokenScope) bool {
	t.Helper()
	ctx := context.Background()
	agent, err := r.s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	ident := newFullAgentIdentity(agentID, agent.ProjectID, agent.Ancestry, scopes)
	facts := &TargetFacts{
		Agent: agent, ProjectID: agent.ProjectID, Ancestry: agent.Ancestry,
		Root: ProvenanceRoot{Kind: "user", ID: agent.Ancestry[0]}, Project: r.project,
	}
	return r.srv.authorizeRuntimeUserItem(ctx, ident, facts, key).Allowed
}

// ceiling is the parent ceiling verdict for the agent on the creator's row
// of key.
func (r *sdReincarnation) ceiling(t *testing.T, agentID, key string) ParentCeilingDecision {
	t.Helper()
	ctx := context.Background()
	agent, err := r.s.GetAgent(ctx, agentID)
	require.NoError(t, err)
	meta, err := r.srv.secretBackend.GetMeta(ctx, key, store.ScopeUser, r.creator)
	require.NoError(t, err)
	ident := newFullAgentIdentity(agentID, agent.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead})
	return r.srv.authzService.EvaluateUserSecretParentCeiling(ctx, ident, userSecretResource(meta.ID, meta.ScopeID))
}

// TestStartDelivery_CrossUserReincarnation (residual case (b), S8): another
// user B reincarnates the creator's agent with a role change, which
// re-records the agent's edge to B while its ancestry still starts at the
// creator. The read refuses the creator's shared secret (the terminal user B
// is not its owner at the head of the ancestry), and start delivery refuses
// it too, at both sites. Before the fix start delivered it: on the owner
// path with no check, on the progeny path through B's project.secret_read.
func TestStartDelivery_CrossUserReincarnation(t *testing.T) {
	t.Run("owner path", func(t *testing.T) {
		r := newSDReincarnation(t)
		agent := newReincarnateTestAgent(t, r.s, r.project, r.broker, nil)
		require.Equal(t, r.creator, agent.OwnerID)
		seedAgentEdge(t, r.s, r.creator, agent)

		// Before: the creator's own chain delivers and the ceiling allows.
		require.True(t, r.ceiling(t, agent.ID, sdAlwaysKey).Allowed)
		require.Equal(t, sdDelivery{always: true, asNeeded: true, private: true}, sdStartDelivery(t, r.disp, r.s, agent.ID))

		r.reincarnateByOtherUser(t, agent.ID, AgentRoleReadOnly)

		d := r.ceiling(t, agent.ID, sdAlwaysKey)
		require.False(t, d.Allowed)
		assert.Equal(t, DenyCauseCeilingSourceNotAllowed, d.DenyCause, "S8 denies; reason %q", d.Reason)
		assert.False(t, r.readAllows(t, agent.ID, sdAlwaysKey, []AgentTokenScope{ScopeProjectSecretRead}), "the runtime read refuses")
		assert.Equal(t, sdDelivery{always: false, asNeeded: false, private: false}, sdStartDelivery(t, r.disp, r.s, agent.ID),
			"start refuses the shared secret at both sites, and the owner material chain rule the unshared row")
	})

	t.Run("progeny path", func(t *testing.T) {
		r := newSDReincarnation(t)
		ctx := context.Background()
		parentID := tid("sd-reinc-parent")
		require.NoError(t, r.s.CreateAgent(ctx, &store.Agent{
			ID: parentID, Slug: "sd-reinc-parent", Name: "SD Reinc Parent", ProjectID: r.project.ID,
			RuntimeBrokerID: r.broker.ID, Phase: "running", StateVersion: 1,
			CreatedBy: r.creator, OwnerID: r.creator, Ancestry: []string{r.creator},
			AppliedConfig: &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)},
		}))
		parent, err := r.s.GetAgent(ctx, parentID)
		require.NoError(t, err)
		seedAgentEdge(t, r.s, r.creator, parent)
		child := newReincarnateTestAgent(t, r.s, r.project, r.broker, func(a *store.Agent) {
			a.Ancestry = []string{r.creator, parentID}
			a.OwnerID = parentID
			a.CreatedBy = parentID
		})
		require.NoError(t, r.s.CreateDelegationEdge(ctx, &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalAgent, DelegatorID: parentID,
			DelegateType: store.DelegationPrincipalAgent, DelegateID: child.ID,
			ScopeType: store.RoleScopeProject, ScopeID: r.project.ID, Role: string(AgentRoleBaseline), Active: true,
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalAgent,
				SourcePrincipalID:    parentID,
				SourceCredentialKind: store.SourceCredentialAgent,
			},
			EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}))

		r.reincarnateByOtherUser(t, child.ID, AgentRoleFull)
		reincarnated, err := r.s.GetAgent(ctx, child.ID)
		require.NoError(t, err)
		require.NotNil(t, reincarnated.AppliedConfig)
		require.Equal(t, string(AgentRoleFull), reincarnated.AppliedConfig.AgentRole,
			"the reincarnated agent carries the full role, so project:secret:read is in its scopes")

		assert.False(t, r.readAllows(t, child.ID, sdAlwaysKey, ScopesForRole(AgentRoleFull)), "the runtime read refuses")
		assert.Equal(t, sdDelivery{}, sdStartDelivery(t, r.disp, r.s, child.ID),
			"start refuses the creator's shared secrets at both sites")
	})
}

// TestStartDelivery_WithheldOwnerRowLoggedAtWarn: a shared owner row the
// start-time check refuses (the terminal user's secret.use constraint, S4b) is
// withheld from the launch selection and logged with exactly ONE Warn line, the
// rate-limited withheld record (path owner, its cause), never its value.
func TestStartDelivery_WithheldOwnerRowLoggedAtWarn(t *testing.T) {
	f := newSDFixture(t, "sd-warn")
	direct, _ := f.direct(t, "warn-direct", true)
	constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
	var buf bytes.Buffer
	f.disp.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	agent, err := f.Store.GetAgent(context.Background(), direct)
	require.NoError(t, err)
	selected, _, err := f.disp.selectDeliverySecrets(context.Background(), newDeliverySelector(f.disp.authzService, agent, PurposeRestart), agent)
	require.NoError(t, err)
	for _, r := range selected {
		assert.False(t, r.Name == sdAlwaysKey && r.Source == store.ScopeUser, "the refused owner row was delivered")
	}

	recs := sdWarnRecordsFor(t, buf.String(), sdAlwaysKey)
	require.Len(t, recs, 1, "exactly one Warn record for the withheld owner row; log: %s", buf.String())
	assert.Equal(t, sdWithheldMsg, recs[0]["msg"])
	assert.Equal(t, "owner", recs[0]["path"])
	assert.Equal(t, direct, recs[0]["agent_id"])
	assert.NotEmpty(t, recs[0]["deny_cause"])
	assert.NotContains(t, buf.String(), sdAlwaysValue, "a withheld secret value was logged")
}

// TestStartDelivery_WithheldProgenyRowLoggedOnce: on the progeny path, a
// user row that secret.use refuses is withheld with ONE Warn line, the
// rate-limited withheld record, and not also the deny line.
func TestStartDelivery_WithheldProgenyRowLoggedOnce(t *testing.T) {
	f := newSDFixture(t, "sd-warn-progeny")
	child, _, _ := f.progeny(t, "warn-progeny", true)
	constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
	var buf bytes.Buffer
	f.disp.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	agent, err := f.Store.GetAgent(context.Background(), child)
	require.NoError(t, err)
	selected, _, err := f.disp.selectDeliverySecrets(context.Background(), newDeliverySelector(f.disp.authzService, agent, PurposeRestart), agent)
	require.NoError(t, err)
	for _, r := range selected {
		assert.False(t, r.Name == sdAlwaysKey && r.Source == store.ScopeUser, "the refused progeny row was delivered")
	}

	recs := sdWarnRecordsFor(t, buf.String(), sdAlwaysKey)
	require.Len(t, recs, 1, "exactly one Warn record for the withheld progeny row; log: %s", buf.String())
	assert.Equal(t, sdWithheldMsg, recs[0]["msg"])
	assert.Equal(t, "progeny", recs[0]["path"])
	assert.Equal(t, child, recs[0]["agent_id"])
	assert.NotContains(t, buf.String(), sdAlwaysValue, "a withheld secret value was logged")
}

// sdWithheldMsg is the rate-limited Warn of a user row authorization keeps
// from the agent (startSecretResolveOpts' withheld).
const sdWithheldMsg = "start-time user secret withheld by authorization; the agent starts without it"

// sdWarnRecordsFor returns the WARN records of a JSON log that name secret.
func sdWarnRecordsFor(t *testing.T, raw, secretName string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var rec map[string]any
		if line == "" || json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["level"] == "WARN" && rec["secret"] == secretName {
			out = append(out, rec)
		}
	}
	return out
}

// TestStartDelivery_UATHopBoundedByCeiling: the intrinsic secret.use of a
// hop recorded from a user access token enters the start-time user-secret
// ceiling (EvaluateUserSecretParentCeiling) only at S3c
// of that hop. Every case holds at create (resolveSecrets), as_needed
// (resolveAsNeededForKeys) and the start and restart selection
// (selectDeliverySecrets, inside sdStartDelivery), and agrees with the
// step-10 verdict. The owner's unshared row is unchanged in every case.
func TestStartDelivery_UATHopBoundedByCeiling(t *testing.T) {
	cases := []struct {
		name  string
		build func(t *testing.T, f *sdFixture) string
		want  bool
		cause DenyCause
	}{
		{"owner path, token hop, clean chain", func(t *testing.T, f *sdFixture) string {
			id, _ := f.uiDirect(t, "ub-clean", nil)
			return id
		}, true, ""},
		{"terminal user secret.use constraint (S4b)", func(t *testing.T, f *sdFixture) string {
			id, _ := f.uiDirect(t, "ub-s4b", nil)
			constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
			return id
		}, false, DenyCauseCeilingDelegatorLacksPermission},
		{"source principal is another user", func(t *testing.T, f *sdFixture) string {
			other := tid("ub-src-other")
			createDCUser(t, f.Store, other, "ub-src-other@test.com", f.ProjectID, store.ProjectRoleOwner)
			id, _ := f.uiDirect(t, "ub-src", func(e *store.DelegationEdge) { e.SourcePrincipalID = other })
			return id
		}, false, ""},
		{"delegator is another user (S8)", func(t *testing.T, f *sdFixture) string {
			other := tid("ub-dlg-other")
			createDCUser(t, f.Store, other, "ub-dlg-other@test.com", f.ProjectID, store.ProjectRoleOwner)
			id, _ := f.direct(t, "ub-dlg", false)
			f.recordEdge(t, store.DelegationPrincipalUser, other, id, boundedCeiling(), uiUATEdge(uiTokenList...))
			return id
		}, false, DenyCauseCeilingSourceNotAllowed},
		{"terminal user inactive (S4)", func(t *testing.T, f *sdFixture) string {
			id, _ := f.uiDirect(t, "ub-inactive", nil)
			setUserStatus(t, f.Store, f.UserID, store.UserStatusSuspended)
			return id
		}, false, ""},
		{"terminal user not admitted to the project (S4a)", func(t *testing.T, f *sdFixture) string {
			id, _ := f.uiDirect(t, "ub-admit", nil)
			removeUserProjectBindings(t, f.Store, f.UserID, f.ProjectID)
			return id
		}, false, DenyCauseCeilingDelegatorLacksPermission},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSDFixture(t, "sd-ub-"+string(rune('a'+i)))
			id := tc.build(t, f)
			got := sdStartDelivery(t, f.disp, f.Store, id)
			assert.Equal(t, tc.want, got.always, "create (resolveSecrets) and the launch selection")
			assert.Equal(t, tc.want, got.asNeeded, "as_needed (resolveAsNeededForKeys)")
			d := f.ceiling(t, id, sdAlwaysKey)
			assert.Equal(t, d.Allowed, got.always, "start equals the step-10 verdict (reason %q)", d.Reason)
			if tc.cause != "" {
				assert.Equal(t, tc.cause, d.DenyCause, "reason %q", d.Reason)
			}
			if !tc.want {
				assert.False(t, d.UATIntrinsic())
			}
		})
	}

	// S7: the owner's shared rows are attributed to another author. The
	// author is in the agent's ancestry (as in the secret parent ceiling's
	// T13), so S5 and S6 find the row and S7 is the clause that refuses it;
	// the explain trace shows the token hop passed S3c first. The fixture
	// writes the rows that way from the start (an update keeps the recorded
	// creator).
	t.Run("secret author is not its owner (S7)", func(t *testing.T) {
		base := &userScopeCeilingFixture{materialFixture: newMaterialFixture(t, "sd-ub-s7")}
		setBackfillCompleted(t, base.Store)
		other := tid("ub-s7-author")
		createDCUser(t, base.Store, other, "ub-s7-author@test.com", base.ProjectID, store.ProjectRoleOwner)
		backend := base.Server.secretBackend
		usaSetUserSecret(t, backend, base.UserID, sdAlwaysKey, sdAlwaysValue, other, true, store.InjectionModeAlways)
		usaSetUserSecret(t, backend, base.UserID, sdAsNeededKey, sdAsNeededValue, other, true, store.InjectionModeAsNeeded)
		f := &sdFixture{userScopeCeilingFixture: base, disp: sdDispatcher(base.Server, base.Store)}
		id, _ := f.agent(t, "ub-s7", []string{base.UserID, other})
		f.recordEdge(t, store.DelegationPrincipalUser, base.UserID, id, boundedCeiling(uiTokenList...), uiUATEdge(uiTokenList...))

		ctx := context.Background()
		agent, err := f.Store.GetAgent(ctx, id)
		require.NoError(t, err)
		meta, err := backend.GetMeta(ctx, sdAlwaysKey, store.ScopeUser, base.UserID)
		require.NoError(t, err)
		var steps []DecisionStep
		d, _ := f.Server.authzService.EvaluateUserSecretParentCeilingDetail(ctx,
			newFullAgentIdentity(id, f.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead}),
			userSecretResource(meta.ID, meta.ScopeID), &steps)
		require.False(t, d.Allowed)
		assert.Equal(t, DenyCauseCeilingSourceNotAllowed, d.DenyCause, "S7 refuses; reason %q", d.Reason)
		assert.Equal(t, "secret author is not its owner", d.Reason, "the S7 clause, not S8 (same cause)")
		assert.True(t, slices.ContainsFunc(steps, func(s DecisionStep) bool { return s.Step == "secret_parent_ceiling_uat_intrinsic" }),
			"the token hop passed S3c through the intrinsic rule before S7: %+v", steps)

		got := sdStartDelivery(t, f.disp, f.Store, id)
		assert.False(t, got.always, "withheld at start")
		assert.False(t, got.asNeeded, "withheld at as_needed")
	})

	t.Run("row not shared with progeny: unchanged", func(t *testing.T) {
		f := newSDFixture(t, "sd-ub-private")
		id, _ := f.uiDirect(t, "ub-private", nil)
		assert.True(t, sdStartDelivery(t, f.disp, f.Store, id).private, "the unshared row is delivered as on main")
	})

	// An agent-recorded hop at depth 0 under a token hop: S3c applies to the
	// agent hop with its own stored list, and S3d still checks that the
	// delegator agent holds secret.use.
	t.Run("agent hop under a token hop", func(t *testing.T) {
		f := newSDFixture(t, "sd-ub-agenthop")
		p, _ := f.uiDirect(t, "ub-ah-parent", nil)
		c, _ := f.agent(t, "ub-ah-child", []string{f.UserID, p})
		f.recordEdge(t, store.DelegationPrincipalAgent, p, c, boundedCeiling(uiTokenList...), nil)
		d := f.ceiling(t, c, sdAlwaysKey)
		require.False(t, d.Allowed)
		assert.Equal(t, DenyCauseCeilingEffectExceeded, d.DenyCause, "S3c on the agent hop; reason %q", d.Reason)
		assert.Equal(t, sdDelivery{}, sdStartDelivery(t, f.disp, f.Store, c))

		f2 := newSDFixture(t, "sd-ub-agenthop-s3d")
		p2, _ := f2.uiDirect(t, "ub-s3d-parent", nil)
		setAgentRole(t, f2.Store, p2, AgentRoleReadOnly)
		c2, _ := f2.agent(t, "ub-s3d-child", []string{f2.UserID, p2})
		f2.recordEdge(t, store.DelegationPrincipalAgent, p2, c2, boundedCeiling(append([]string{secretUsePermission}, uiTokenList...)...), nil)
		d2 := f2.ceiling(t, c2, sdAlwaysKey)
		require.False(t, d2.Allowed)
		assert.Equal(t, DenyCauseCeilingDelegatorLacksPermission, d2.DenyCause, "S3d: the delegator agent does not hold secret.use; reason %q", d2.Reason)
	})

	// The fold: an agent hop whose list lacks a deliver permission, under a
	// token hop, keeps the fold without it, so a new child's edge does not
	// carry it.
	t.Run("fold keeps a narrower agent hop", func(t *testing.T) {
		f := newSDFixture(t, "sd-ub-fold")
		p, _ := f.uiDirect(t, "ub-fold-parent", nil)
		c, _ := f.agent(t, "ub-fold-child", []string{f.UserID, p})
		f.recordEdge(t, store.DelegationPrincipalAgent, p, c,
			boundedCeiling(append([]string{"secret.deliver", "skill_injection.deliver"}, uiTokenList...)...), nil)
		ctx := context.Background()
		child, err := f.Store.GetAgent(ctx, c)
		require.NoError(t, err)
		deliver, err := f.Server.authzService.ParentDeliverEligibility(ctx, child)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"secret.deliver", "skill_injection.deliver"}, deliver, "env_var.deliver stays out")
		ceiling, err := f.Server.authzService.AgentRowEffectCeiling(ctx, child)
		require.NoError(t, err)
		assert.NotContains(t, ceiling.PermissionIDs, "env_var.deliver", "a new child's edge does not carry it")
		assert.Contains(t, ceiling.PermissionIDs, "secret.deliver", "control: the hop's own deliver permissions pass")
	})

	// Negative: no intrinsic permission reaches a hop for which
	// uatRecordedHop is false (session, scheduler, adoption, dev_local and
	// unrecorded provenance at S3c; the full table is
	// TestUATIntrinsic_NotOtherHops).
	t.Run("no intrinsic secret.use on other hops", func(t *testing.T) {
		for i, mutate := range []func(*store.DelegationEdge){
			func(e *store.DelegationEdge) { e.SourceCredentialKind = store.SourceCredentialSession },
			func(e *store.DelegationEdge) {
				e.AuthorityProvenance = schedulerProv(store.DelegationPrincipalUser, e.DelegatorID, store.InitiatorCredentialKindSession)
			},
			func(e *store.DelegationEdge) { e.SourceCredentialKind = store.SourceCredentialSystemMigration },
		} {
			f := newSDFixture(t, "sd-ub-neg-"+string(rune('a'+i)))
			id, _ := f.direct(t, "ub-neg", false)
			f.recordEdge(t, store.DelegationPrincipalUser, f.UserID, id, boundedCeiling(uiTokenList...), mutate)
			d := f.ceiling(t, id, sdAlwaysKey)
			assert.False(t, d.UATIntrinsic(), "case %d", i)
			assert.Equal(t, d.Allowed, sdStartDelivery(t, f.disp, f.Store, id).always, "case %d: start equals the verdict", i)
		}
	})
}

// newSDFixtureWithRole builds an sdFixture whose fixture user holds only
// projectRole on the fixture project (instead of the default project-owner).
func newSDFixtureWithRole(t *testing.T, name string, projectRole string) *sdFixture {
	t.Helper()
	f := newSDFixture(t, name)
	removeUserProjectBindings(t, f.Store, f.UserID, f.ProjectID)
	grantProjectRole(t, f.Store, f.UserID, f.ProjectID, projectRole)
	return f
}

// listUserSecretKeys calls GET /api/v1/agents/{agentID}/secrets?scope=user
// with token and returns the listed secret key names (empty when the request
// is denied or lists nothing).
func (f *sdFixture) listUserSecretKeys(t *testing.T, agentID, token string) []string {
	t.Helper()
	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet,
		"/api/v1/agents/"+agentID+"/secrets?scope=user", nil, token)
	if rec.Code != http.StatusOK {
		return nil
	}
	var resp AgentListSecretsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	keys := make([]string, 0, len(resp.Secrets))
	for _, s := range resp.Secrets {
		keys = append(keys, s.Key)
	}
	return keys
}

// TestStartDelivery_MemberProgenyParity verifies start, restart, runtime read
// and agent secret list parity for project-viewer and project-member (neither
// holds project.secret_read) alongside project-owner and project-admin, across
// parent(full) and child(full) agents and negative authorization cases
// (ptone/scion#2536, ptone/scion#8875).
func TestStartDelivery_MemberProgenyParity(t *testing.T) {
	// Positive parity across built-in project roles: viewer, member, admin, owner.
	for _, role := range []string{store.ProjectRoleViewer, store.ProjectRoleMember, store.ProjectRoleAdmin, store.ProjectRoleOwner} {
		t.Run("role="+role, func(t *testing.T) {
			f := newSDFixtureWithRole(t, "sd-mp-"+role, role)

			// Confirm project-viewer and project-member truly lack
			// project.secret_read so the test proves user-scope progeny does
			// not depend on it.
			if role == store.ProjectRoleViewer || role == store.ProjectRoleMember {
				u, err := f.Store.GetUser(context.Background(), f.UserID)
				require.NoError(t, err)
				userIdent := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "web")
				dec := f.Server.authzService.Decide(context.Background(), AuthzRequest{
					Principal:  principalContextForIdentity(userIdent),
					Credential: credentialContextForIdentity(userIdent),
					Resource:   Resource{Type: permissions.ResourceProject, ID: f.ProjectID},
					Action:     ActionRead,
					Permission: permissionProjectSecretRead,
				})
				require.False(t, dec.Allowed, "%s must not hold project.secret_read", role)
			}

			// Direct parent(full) agent (owner path): start, restart, runtime
			// read and list all admit shared secrets; start/restart also
			// deliver the unshared owner secret.
			parent, parentTok := f.direct(t, "mp-parent-"+role, true)
			assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: true},
				sdStartDelivery(t, f.disp, f.Store, parent), "parent(full) start/restart delivery")
			assert.True(t, f.read(t, parent, parentTok, sdAlwaysKey), "parent(full) runtime read always")
			assert.True(t, f.read(t, parent, parentTok, sdAsNeededKey), "parent(full) runtime read as_needed")
			assert.False(t, f.read(t, parent, parentTok, sdPrivateKey), "parent(full) runtime read private")
			assert.ElementsMatch(t, []string{sdAlwaysKey, sdAsNeededKey},
				f.listUserSecretKeys(t, parent, parentTok), "parent(full) agent secret list")

			// Progeny child(full) agent (member/admin/owner -> parent(full) ->
			// child(full)): start, restart, runtime read and list all admit
			// shared user-scope secrets and withhold unshared ones.
			child, childTok, _ := f.progeny(t, "mp-child-"+role, true)
			assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: false},
				sdStartDelivery(t, f.disp, f.Store, child), "child(full) start/restart delivery")
			assert.True(t, f.read(t, child, childTok, sdAlwaysKey), "child(full) runtime read always")
			assert.True(t, f.read(t, child, childTok, sdAsNeededKey), "child(full) runtime read as_needed")
			assert.False(t, f.read(t, child, childTok, sdPrivateKey), "child(full) runtime read private")
			assert.ElementsMatch(t, []string{sdAlwaysKey, sdAsNeededKey},
				f.listUserSecretKeys(t, child, childTok), "child(full) agent secret list")
		})
	}

	// Accepted decision (ptone/scion#2536, ptone/scion#8875): start, restart,
	// runtime read and runtime list all admit viewer-only roots' own
	// allowProgeny user secrets via secret.use, while another user's secrets
	// and non-user scopes stay refused.
	t.Run("role=project-viewer (aligned: start/restart/runtime parity; other users and non-user scopes refused)", func(t *testing.T) {
		f := newSDFixtureWithRole(t, "sd-mp-viewer", store.ProjectRoleViewer)
		ctx := context.Background()

		// Confirm project-viewer lacks project.secret_read.
		u, err := f.Store.GetUser(ctx, f.UserID)
		require.NoError(t, err)
		userIdent := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "web")
		dec := f.Server.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   Resource{Type: permissions.ResourceProject, ID: f.ProjectID},
			Action:     ActionRead,
			Permission: permissionProjectSecretRead,
		})
		require.False(t, dec.Allowed, "project-viewer must not hold project.secret_read")

		// Another user's allowProgeny secret in the same project.
		otherUserID := tid("mp-viewer-other")
		createDCUser(t, f.Store, otherUserID, "mp-viewer-other@test.com", f.ProjectID, store.ProjectRoleOwner)
		const otherKey = "SD_OTHER_USER_SHARED_KEY"
		_, _, err = f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
			Name: otherKey, Value: "other-user-val",
			SecretType: store.SecretTypeEnvironment, Target: otherKey,
			Scope: store.ScopeUser, ScopeID: otherUserID,
			InjectionMode: store.InjectionModeAlways, AllowProgeny: true,
			CreatedBy: otherUserID, UpdatedBy: otherUserID,
		})
		require.NoError(t, err)
		otherMeta, err := f.Server.secretBackend.GetMeta(ctx, otherKey, store.ScopeUser, otherUserID)
		require.NoError(t, err)

		// A project-scope secret for the non-user-scope fail-closed check.
		const projKey = "SD_VIEWER_PROJ_NONUSER_KEY"
		_, _, err = f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
			Name: projKey, Value: "viewer-proj-val",
			SecretType: store.SecretTypeEnvironment, Target: projKey,
			Scope: store.ScopeProject, ScopeID: f.ProjectID,
			InjectionMode: store.InjectionModeAlways,
			CreatedBy:     otherUserID, UpdatedBy: otherUserID,
		})
		require.NoError(t, err)
		projMeta, err := f.Server.secretBackend.GetMeta(ctx, projKey, store.ScopeProject, f.ProjectID)
		require.NoError(t, err)

		child, childTok, _ := f.progeny(t, "mp-child-viewer", true)

		// Start and restart admit the viewer's own allowProgeny user secrets
		// and withhold unshared user secrets.
		assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: false},
			sdStartDelivery(t, f.disp, f.Store, child),
			"viewer-only root child start/restart delivers own allowProgeny user secrets and withholds unshared")

		// Runtime read and agent secret list align with start/restart for the
		// viewer's own allowProgeny user secrets, while withholding unshared
		// and another user's rows (ptone/scion#8875).
		assert.True(t, f.read(t, child, childTok, sdAlwaysKey),
			"viewer-only root child runtime read always must match start")
		assert.True(t, f.read(t, child, childTok, sdAsNeededKey),
			"viewer-only root child runtime read as_needed must match start")
		assert.False(t, f.read(t, child, childTok, sdPrivateKey),
			"viewer-only root child runtime read private is refused")
		assert.False(t, f.read(t, child, childTok, otherKey),
			"viewer-only root child runtime read of another user's secret is refused")
		assert.ElementsMatch(t, []string{sdAlwaysKey, sdAsNeededKey},
			f.listUserSecretKeys(t, child, childTok),
			"viewer-only root child agent secret list must match start")

		// Still NOT another user's secrets at start/restart or directly via AuthzCheck.
		agent, err := f.Store.GetAgent(ctx, child)
		require.NoError(t, err)
		resolved, _, err := f.disp.resolveSecrets(ctx, agent)
		require.NoError(t, err)
		for _, r := range resolved {
			assert.NotEqual(t, otherKey, r.Name, "viewer-only root child must not receive another user's secret at start")
		}
		for _, purpose := range []MaterialPurpose{PurposeDispatch, PurposeRestart} {
			selected, _, err := f.disp.selectDeliverySecrets(ctx, newDeliverySelector(f.disp.authzService, agent, purpose), agent)
			require.NoError(t, err)
			for _, r := range selected {
				assert.NotEqual(t, otherKey, r.Name, "viewer-only root child must not receive another user's secret on %s", purpose)
			}
		}

		opts, _ := f.disp.startSecretResolveOpts(ctx, agent, nil)
		require.NotNil(t, opts)
		require.NotNil(t, opts.AuthzCheck)

		ownMeta, err := f.Server.secretBackend.GetMeta(ctx, sdAlwaysKey, store.ScopeUser, f.UserID)
		require.NoError(t, err)
		assert.True(t, opts.AuthzCheck(*ownMeta), "viewer-only root own allowProgeny user secret should be allowed")
		assert.False(t, opts.AuthzCheck(*otherMeta), "another user's allowProgeny user secret must be denied")

		// Still NOT non-user scopes (project, hub, empty).
		assert.False(t, opts.AuthzCheck(*projMeta), "project-scope secret must fail closed for viewer-only root")
		assert.False(t, opts.AuthzCheck(secret.SecretMeta{
			ID: tid("viewer-hub-secret"), Name: "VIEWER_HUB_KEY", Scope: store.ScopeHub, ScopeID: "hub",
		}), "hub-scope secret must fail closed for viewer-only root")
		assert.False(t, opts.AuthzCheck(secret.SecretMeta{
			ID: ownMeta.ID, Name: ownMeta.Name, Scope: "", ScopeID: f.UserID,
		}), "empty-scope secret must fail closed for viewer-only root")
	})

	// Negative parity cases under project-member (and explicit
	// project.secret_read-without-secret.use controls).
	type negBuilt struct{ agentID, token string }
	negCases := []struct {
		name  string
		role  string
		build func(t *testing.T, f *sdFixture) negBuilt
	}{
		{
			name: "child without secret.use scope (non-full role)",
			role: store.ProjectRoleMember,
			build: func(t *testing.T, f *sdFixture) negBuilt {
				child, _, _ := f.progeny(t, "mp-neg-nofull", true)
				setAgentRole(t, f.Store, child, AgentRoleReadOnly)
				agent, err := f.Store.GetAgent(context.Background(), child)
				require.NoError(t, err)
				tok := mintRecordedMaterialToken(t, f.Server, f.Store, child, f.ProjectID,
					ScopesForRole(AgentRoleReadOnly), agent.Ancestry)
				return negBuilt{child, tok}
			},
		},
		{
			name: "child bounded edge with project.secret_read but without secret.use (member)",
			role: store.ProjectRoleMember,
			build: func(t *testing.T, f *sdFixture) negBuilt {
				child, tok, parent := f.progeny(t, "mp-neg-bounded-mem", false)
				f.recordEdge(t, store.DelegationPrincipalAgent, parent, child,
					boundedCeiling("project.read", permissionProjectSecretRead), nil)
				return negBuilt{child, tok}
			},
		},
		{
			name: "child bounded edge with project.secret_read but without secret.use (owner)",
			role: store.ProjectRoleOwner,
			build: func(t *testing.T, f *sdFixture) negBuilt {
				child, tok, parent := f.progeny(t, "mp-neg-bounded-own", false)
				f.recordEdge(t, store.DelegationPrincipalAgent, parent, child,
					boundedCeiling("project.read", permissionProjectSecretRead), nil)
				return negBuilt{child, tok}
			},
		},
		{
			name: "terminal user with project.secret_read but constrained from secret.use",
			role: store.ProjectRoleOwner,
			build: func(t *testing.T, f *sdFixture) negBuilt {
				child, tok, _ := f.progeny(t, "mp-neg-s4b", true)
				constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
				return negBuilt{child, tok}
			},
		},
		{
			name: "member removed from project (no project admission)",
			role: store.ProjectRoleMember,
			build: func(t *testing.T, f *sdFixture) negBuilt {
				child, tok, _ := f.progeny(t, "mp-neg-removed", true)
				removeUserProjectBindings(t, f.Store, f.UserID, f.ProjectID)
				return negBuilt{child, tok}
			},
		},
		{
			name: "unrecorded provenance hop under member",
			role: store.ProjectRoleMember,
			build: func(t *testing.T, f *sdFixture) negBuilt {
				child, tok, parent := f.progeny(t, "mp-neg-unrec", false)
				createDCEdge(t, f.Store, store.DelegationPrincipalAgent, parent,
					store.DelegationPrincipalAgent, child,
					store.RoleScopeProject, f.ProjectID, string(AgentRoleFull))
				return negBuilt{child, tok}
			},
		},
		{
			name: "intermediate parent without secret.use (read-only role)",
			role: store.ProjectRoleMember,
			build: func(t *testing.T, f *sdFixture) negBuilt {
				child, tok, parent := f.progeny(t, "mp-neg-parent-ro", true)
				setAgentRole(t, f.Store, parent, AgentRoleReadOnly)
				return negBuilt{child, tok}
			},
		},
	}

	for i, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSDFixtureWithRole(t, "sd-mpn-"+string(rune('a'+i)), tc.role)
			b := tc.build(t, f)

			assert.Equal(t, sdDelivery{}, sdStartDelivery(t, f.disp, f.Store, b.agentID),
				"start/restart delivery must refuse")
			assert.False(t, f.read(t, b.agentID, b.token, sdAlwaysKey),
				"runtime read of %s must refuse", sdAlwaysKey)
			assert.False(t, f.read(t, b.agentID, b.token, sdAsNeededKey),
				"runtime read of %s must refuse", sdAsNeededKey)
			assert.Empty(t, f.listUserSecretKeys(t, b.agentID, b.token),
				"agent secret list must be empty")
		})
	}
}

// TestStartDelivery_ProgenyAuthzCheckNonUserScopeFailClosed verifies that
// startSecretResolveOpts' progeny AuthzCheck only routes ScopeUser directly to
// secret.use and remains fail-closed for non-user scopes (project, hub, empty).
func TestStartDelivery_ProgenyAuthzCheckNonUserScopeFailClosed(t *testing.T) {
	for _, role := range []string{store.ProjectRoleMember, store.ProjectRoleOwner} {
		t.Run("role="+role, func(t *testing.T) {
			f := newSDFixtureWithRole(t, "sd-nonuser-"+role, role)
			ctx := context.Background()

			// Create a project-scope secret and a hub-scope secret.
			_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
				Name: "PROJ_NONUSER_KEY", Value: "proj-val",
				SecretType: store.SecretTypeEnvironment, Target: "PROJ_NONUSER_KEY",
				Scope: store.ScopeProject, ScopeID: f.ProjectID,
				InjectionMode: store.InjectionModeAlways,
				CreatedBy:     f.UserID, UpdatedBy: f.UserID,
			})
			require.NoError(t, err)
			projMeta, err := f.Server.secretBackend.GetMeta(ctx, "PROJ_NONUSER_KEY", store.ScopeProject, f.ProjectID)
			require.NoError(t, err)

			child, _, _ := f.progeny(t, "nu-child-"+role, true)
			agent, err := f.Store.GetAgent(ctx, child)
			require.NoError(t, err)
			opts, _ := f.disp.startSecretResolveOpts(ctx, agent, nil)
			require.NotNil(t, opts)
			require.NotNil(t, opts.AuthzCheck)

			// Sanity control: user-scope shared secret is allowed.
			userMeta, err := f.Server.secretBackend.GetMeta(ctx, sdAlwaysKey, store.ScopeUser, f.UserID)
			require.NoError(t, err)
			assert.True(t, opts.AuthzCheck(*userMeta), "user-scope shared secret should be allowed")

			// Non-user scopes must fail closed.
			assert.False(t, opts.AuthzCheck(*projMeta), "project-scope secret must fail closed on progeny AuthzCheck")
			assert.False(t, opts.AuthzCheck(secret.SecretMeta{
				ID: tid("hub-secret"), Name: "HUB_KEY", Scope: store.ScopeHub, ScopeID: "hub",
			}), "hub-scope secret must fail closed on progeny AuthzCheck")
			assert.False(t, opts.AuthzCheck(secret.SecretMeta{
				ID: userMeta.ID, Name: userMeta.Name, Scope: "", ScopeID: f.UserID,
			}), "empty-scope secret must fail closed on progeny AuthzCheck")
		})
	}
}

type sdScopeCountingBackend struct {
	secret.SecretBackend
	listByScope    map[string]int
	getMetaByScope map[string]int
}

func newSDScopeCountingBackend(inner secret.SecretBackend) *sdScopeCountingBackend {
	return &sdScopeCountingBackend{
		SecretBackend:  inner,
		listByScope:    map[string]int{},
		getMetaByScope: map[string]int{},
	}
}

func (b *sdScopeCountingBackend) List(ctx context.Context, filter secret.Filter) ([]secret.SecretMeta, error) {
	b.listByScope[filter.Scope]++
	return b.SecretBackend.List(ctx, filter)
}

func (b *sdScopeCountingBackend) GetMeta(ctx context.Context, name, scope, scopeID string) (*secret.SecretMeta, error) {
	b.getMetaByScope[scope]++
	return b.SecretBackend.GetMeta(ctx, name, scope, scopeID)
}

func enableAgentSecretsForSDTest(t *testing.T, srv *Server, s store.Store) {
	t.Helper()
	ctx := context.Background()
	raw := json.RawMessage(`{"overrides":{"hub.agent_secrets":true}}`)
	_, err := s.UpsertHubSetting(ctx, "experiments", raw, "test", -1, "managed")
	require.NoError(t, err)
	ops := NewOperationalSettings(s, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	require.True(t, srv.experimentEnabled(experiments.AgentSecrets))
}

// TestStartDelivery_ViewerRootRuntimeParityAndNegatives verifies that a
// viewer-only root user's own allowProgeny user-scope secrets are delivered
// and readable consistently across start, restart, runtime get (?scope=user),
// and runtime list (?scope=user, ?scope=all, and default multi-scope), while
// every non-user scope (project and agent), other user's row, unshared/internal
// row, and negative ceiling/principal condition remains refused
// (ptone/scion#8875).
func TestStartDelivery_ViewerRootRuntimeParityAndNegatives(t *testing.T) {
	const (
		projSecretKey  = "VIEWER_PROJ_SECRET"
		agentSecretKey = "VIEWER_AGENT_SECRET"
		internalKey    = "VIEWER_INTERNAL_USER_SECRET"
		otherUserKey   = "VIEWER_OTHER_USER_SECRET"
		projSecretVal  = "proj-secret-val"
		agentSecretVal = "agent-secret-val"
		internalVal    = "internal-secret-val"
		otherUserVal   = "other-user-val"
	)

	seedAgentSecret := func(t *testing.T, f *sdFixture, agentID string) {
		t.Helper()
		_, _, err := f.Server.secretBackend.Set(context.Background(), &secret.SetSecretInput{
			Name: agentSecretKey, Value: agentSecretVal,
			SecretType: store.SecretTypeEnvironment, Target: agentSecretKey,
			Scope: store.ScopeAgent, ScopeID: agentID,
			InjectionMode: store.InjectionModeAlways,
			CreatedBy:     f.UserID, UpdatedBy: f.UserID,
		})
		require.NoError(t, err)
	}

	seedExtraSecrets := func(t *testing.T, f *sdFixture) {
		t.Helper()
		ctx := context.Background()
		_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
			Name: projSecretKey, Value: projSecretVal,
			SecretType: store.SecretTypeEnvironment, Target: projSecretKey,
			Scope: store.ScopeProject, ScopeID: f.ProjectID,
			InjectionMode: store.InjectionModeAlways,
			CreatedBy:     f.UserID, UpdatedBy: f.UserID,
		})
		require.NoError(t, err)
		_, _, err = f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
			Name: internalKey, Value: internalVal,
			SecretType: store.SecretTypeInternal, Target: internalKey,
			Scope: store.ScopeUser, ScopeID: f.UserID,
			InjectionMode: store.InjectionModeAlways, AllowProgeny: true,
			CreatedBy: f.UserID, UpdatedBy: f.UserID,
		})
		require.NoError(t, err)
		otherUser := tid("viewer-other-u")
		createDCUser(t, f.Store, otherUser, otherUser+"@test.com", f.ProjectID, store.ProjectRoleOwner)
		_, _, err = f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
			Name: otherUserKey, Value: otherUserVal,
			SecretType: store.SecretTypeEnvironment, Target: otherUserKey,
			Scope: store.ScopeUser, ScopeID: otherUser,
			InjectionMode: store.InjectionModeAlways, AllowProgeny: true,
			CreatedBy: otherUser, UpdatedBy: otherUser,
		})
		require.NoError(t, err)
	}

	assertDenied403 := func(t *testing.T, rec *httptest.ResponseRecorder, label string) {
		t.Helper()
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s: expected 403, got %d (%s)", label, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), agentSecretAccessDeniedMessage, "%s: expected neutral denied message", label)
	}

	t.Run("positive parity: direct and group-derived project-viewer", func(t *testing.T) {
		for _, mode := range []string{"direct", "group"} {
			t.Run(mode, func(t *testing.T) {
				f := newSDFixture(t, "sd-vr-"+mode)
				ctx := context.Background()
				removeUserProjectBindings(t, f.Store, f.UserID, f.ProjectID)
				if mode == "direct" {
					grantProjectRole(t, f.Store, f.UserID, f.ProjectID, store.ProjectRoleViewer)
				} else {
					g := &store.Group{
						ID: tid("sd-vr-grp"), Name: "viewers-" + mode, Slug: "viewers-" + tid("vg")[:8],
						GroupType: store.GroupTypeExplicit,
					}
					require.NoError(t, f.Store.CreateGroup(ctx, g))
					require.NoError(t, f.Store.AddGroupMember(ctx, &store.GroupMember{
						GroupID: g.ID, MemberType: store.GroupMemberTypeUser, MemberID: f.UserID, Role: store.GroupMemberRoleMember,
					}))
					rd, err := f.Store.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
					require.NoError(t, err)
					_, err = f.Store.CreateRoleBinding(ctx, &store.RoleBinding{
						RoleDefinitionID: rd.ID, PrincipalType: store.RoleBindingPrincipalGroup, PrincipalID: g.ID,
						ScopeType: store.RoleScopeProject, ScopeID: f.ProjectID, CreatedBy: "test",
					})
					require.NoError(t, err)
				}

				m := f.Server.CheckEffectiveMembership(ctx, f.UserID, f.ProjectID)
				require.NoError(t, m.Err)
				require.True(t, m.IsMember && m.ViewerOnly && !m.AdmitsBeyondViewer(), "precondition: viewer-only membership")

				seedExtraSecrets(t, f)

				// Depth-1 direct agent (ancestry [user], owner path): start/restart
				// delivers always, as_needed, and private; runtime read/list admits
				// only the allowProgeny rows and refuses non-user scopes.
				directAgent, directTok := f.direct(t, "vr-direct-"+mode, true)
				seedAgentSecret(t, f, directAgent)
				assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: true},
					sdStartDelivery(t, f.disp, f.Store, directAgent), "depth-1 direct start/restart delivery")
				for key, wantVal := range map[string]string{sdAlwaysKey: sdAlwaysValue, sdAsNeededKey: sdAsNeededValue} {
					rec := doRequestWithAgentToken(t, f.Server, http.MethodGet,
						"/api/v1/agents/"+directAgent+"/secrets/"+key+"?scope=user", nil, directTok)
					require.Equal(t, http.StatusOK, rec.Code, "depth-1 get %s?scope=user: %s", key, rec.Body.String())
					var resp AgentGetSecretResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					decoded, err := base64.StdEncoding.DecodeString(resp.Value)
					require.NoError(t, err)
					assert.Equal(t, wantVal, string(decoded))
				}
				for _, deniedKey := range []string{sdPrivateKey, internalKey, otherUserKey} {
					rec := doRequestWithAgentToken(t, f.Server, http.MethodGet,
						"/api/v1/agents/"+directAgent+"/secrets/"+deniedKey+"?scope=user", nil, directTok)
					assert.Equal(t, http.StatusNotFound, rec.Code, "depth-1 get %s?scope=user must be 404", deniedKey)
				}
				assert.ElementsMatch(t, []string{sdAlwaysKey, sdAsNeededKey},
					f.listUserSecretKeys(t, directAgent, directTok), "depth-1 list ?scope=user")
				assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
					"/api/v1/agents/"+directAgent+"/secrets/"+projSecretKey+"?scope=project", nil, directTok),
					"depth-1 get ?scope=project")
				assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
					"/api/v1/agents/"+directAgent+"/secrets/"+agentSecretKey+"?scope=agent", nil, directTok),
					"depth-1 get ?scope=agent")

				child, childTok, _ := f.progeny(t, "vr-child-"+mode, true)
				seedAgentSecret(t, f, child)
				assert.Equal(t, sdDelivery{always: true, asNeeded: true, private: false},
					sdStartDelivery(t, f.disp, f.Store, child), "start/restart delivery")

				// Runtime get ?scope=user returns viewer root's allowProgeny rows with exact values.
				for key, wantVal := range map[string]string{sdAlwaysKey: sdAlwaysValue, sdAsNeededKey: sdAsNeededValue} {
					rec := doRequestWithAgentToken(t, f.Server, http.MethodGet,
						"/api/v1/agents/"+child+"/secrets/"+key+"?scope=user", nil, childTok)
					require.Equal(t, http.StatusOK, rec.Code, "get %s?scope=user: %s", key, rec.Body.String())
					var resp AgentGetSecretResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					decoded, err := base64.StdEncoding.DecodeString(resp.Value)
					require.NoError(t, err)
					assert.Equal(t, wantVal, string(decoded))
				}

				// Unshared (allowProgeny=false), internal, and other user's rows stay 404.
				for _, deniedKey := range []string{sdPrivateKey, internalKey, otherUserKey} {
					rec := doRequestWithAgentToken(t, f.Server, http.MethodGet,
						"/api/v1/agents/"+child+"/secrets/"+deniedKey+"?scope=user", nil, childTok)
					assert.Equal(t, http.StatusNotFound, rec.Code, "get %s?scope=user must be 404", deniedKey)
				}

				// Runtime list ?scope=user returns only allowProgeny non-internal user rows.
				assert.ElementsMatch(t, []string{sdAlwaysKey, sdAsNeededKey},
					f.listUserSecretKeys(t, child, childTok), "list ?scope=user")

				// Wrap backend and auditor to assert zero backend List calls and
				// membership_required audit items for refused scopes.
				spy := newSDScopeCountingBackend(f.Server.secretBackend)
				f.Server.SetSecretBackend(spy)
				auditor := newRecordingMaterialAuditor()
				f.Server.SetAuditLogger(auditor)

				assertMultiScopeList := func(t *testing.T, urlPath string, expectAgentRefusal bool) {
					t.Helper()
					spy.listByScope = map[string]int{}
					auditor.events = nil
					rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, urlPath, nil, childTok)
					require.Equal(t, http.StatusOK, rec.Code, "list %s: %s", urlPath, rec.Body.String())
					var listResp AgentListSecretsResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
					listKeys := make([]string, 0, len(listResp.Secrets))
					for _, s := range listResp.Secrets {
						listKeys = append(listKeys, s.Key)
					}
					assert.ElementsMatch(t, []string{sdAlwaysKey, sdAsNeededKey}, listKeys,
						"list %s must return only viewer root's allowProgeny user rows", urlPath)
					assert.Equal(t, 0, spy.listByScope[store.ScopeProject],
						"list %s must not call backend List for project scope", urlPath)
					assert.Equal(t, 0, spy.listByScope[store.ScopeAgent],
						"list %s must not call backend List for agent scope", urlPath)
					require.NotEmpty(t, auditor.events, "list %s must emit a MaterialSelectionEvent", urlPath)
					ev := auditor.events[len(auditor.events)-1]
					var sawProjRefusal, sawAgentRefusal bool
					for _, it := range ev.Items {
						if it.Scope == store.ScopeProject && it.Reason == ReasonMembershipRequired {
							sawProjRefusal = true
						}
						if it.Scope == store.ScopeAgent && it.Reason == ReasonMembershipRequired {
							sawAgentRefusal = true
						}
					}
					assert.True(t, sawProjRefusal, "list %s must audit project refusal with membership_required, got %+v", urlPath, ev.Items)
					if expectAgentRefusal {
						assert.True(t, sawAgentRefusal, "list %s must audit agent refusal with membership_required, got %+v", urlPath, ev.Items)
					}
				}

				// With AgentSecrets off: empty-scope list returns only user rows
				// and audits project refusal with membership_required.
				setServerExperimentDefault(t, f.Server, experiments.AgentSecrets, false)
				assertMultiScopeList(t, "/api/v1/agents/"+child+"/secrets", false)

				// With AgentSecrets on: empty-scope and scope=all lists return only
				// user rows, make zero backend List calls for project or agent scope,
				// and audit both refused scopes with membership_required.
				enableAgentSecretsForSDTest(t, f.Server, f.Store)
				assertMultiScopeList(t, "/api/v1/agents/"+child+"/secrets", true)
				assertMultiScopeList(t, "/api/v1/agents/"+child+"/secrets?scope=all", true)
			})
		}
	})

	t.Run("non-user scopes and precheck remain refused for viewer-only root", func(t *testing.T) {
		f := newSDFixtureWithRole(t, "sd-vr-nonuser", store.ProjectRoleViewer)
		seedExtraSecrets(t, f)
		child, childTok, _ := f.progeny(t, "vr-nu-child", true)
		seedAgentSecret(t, f, child)

		// With AgentSecrets disabled:
		setServerExperimentDefault(t, f.Server, experiments.AgentSecrets, false)
		// GET ?scope=project -> 403
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets/"+projSecretKey+"?scope=project", nil, childTok),
			"get ?scope=project")
		// GET with empty scope (defaults to project) -> 403
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets/"+projSecretKey, nil, childTok),
			"get (empty scope)")
		// GET ?scope=agent -> 403
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets/"+agentSecretKey+"?scope=agent", nil, childTok),
			"get ?scope=agent (exp off)")
		// LIST ?scope=project -> 403
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets?scope=project", nil, childTok),
			"list ?scope=project")
		// LIST ?scope=agent -> 403
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets?scope=agent", nil, childTok),
			"list ?scope=agent (exp off)")
		// LIST ?scope=all when AgentSecrets is disabled -> 403 (unknown scope)
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets?scope=all", nil, childTok),
			"list ?scope=all (exp off)")
		// POST /api/v1/agent/secrets (fetch) -> 403
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodPost,
			"/api/v1/agent/secrets", secretFetchRequest{Keys: []string{projSecretKey}}, childTok),
			"POST /api/v1/agent/secrets (exp off)")

		// With AgentSecrets enabled: agent scope, default agent-then-project get,
		// project scope, and POST /api/v1/agent/secrets all stay refused (403).
		enableAgentSecretsForSDTest(t, f.Server, f.Store)
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets/"+agentSecretKey+"?scope=agent", nil, childTok),
			"get ?scope=agent (exp on)")
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets/"+agentSecretKey, nil, childTok),
			"get empty scope agent-then-project (exp on)")
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets/"+projSecretKey+"?scope=project", nil, childTok),
			"get ?scope=project (exp on)")
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets?scope=agent", nil, childTok),
			"list ?scope=agent (exp on)")
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+child+"/secrets?scope=project", nil, childTok),
			"list ?scope=project (exp on)")
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodPost,
			"/api/v1/agent/secrets", secretFetchRequest{Keys: []string{agentSecretKey, projSecretKey}}, childTok),
			"POST /api/v1/agent/secrets (exp on)")

		// Non-full child (no ScopeProjectSecretRead) under viewer-only root with
		// AgentSecrets enabled must still get 403 on multi-scope list (empty and
		// scope=all), not 200 empty.
		roChild, _, _ := f.progeny(t, "vr-nu-ro-child", true)
		setAgentRole(t, f.Store, roChild, AgentRoleReadOnly)
		roRec, err := f.Store.GetAgent(context.Background(), roChild)
		require.NoError(t, err)
		roTok := mintRecordedMaterialToken(t, f.Server, f.Store, roChild, f.ProjectID,
			ScopesForRole(AgentRoleReadOnly), roRec.Ancestry)
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+roChild+"/secrets", nil, roTok),
			"non-full viewer child list (empty scope, exp on)")
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+roChild+"/secrets?scope=all", nil, roTok),
			"non-full viewer child list (?scope=all, exp on)")
		assertDenied403(t, doRequestWithAgentToken(t, f.Server, http.MethodGet,
			"/api/v1/agents/"+roChild+"/secrets?scope=agent", nil, roTok),
			"non-full viewer child list (?scope=agent, exp on)")

		// Direct materialRuntimePrecheck and materialRuntimePrecheckOpts still
		// return 403/membership_required.
		agent, err := f.Store.GetAgent(context.Background(), child)
		require.NoError(t, err)
		ident := newFullAgentIdentity(child, f.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead})
		_, reason, status := f.Server.materialRuntimePrecheck(context.Background(), ident)
		assert.Equal(t, http.StatusForbidden, status)
		assert.Equal(t, ReasonMembershipRequired, reason)
		_, reason, status = f.Server.materialRuntimePrecheckOpts(context.Background(), ident, false)
		assert.Equal(t, http.StatusForbidden, status)
		assert.Equal(t, ReasonMembershipRequired, reason)

		// Precheck with allowViewerRoot=true sets RootViewerOnly=true, and
		// selectRuntimeMaterial refuses both ScopeProject and ScopeAgent as
		// defense in depth without reading backend metadata.
		facts, reason, status := f.Server.materialRuntimePrecheckAllowViewer(context.Background(), ident, true, true)
		require.Equal(t, 0, status, "allowViewerRoot precheck reason=%s", reason)
		require.True(t, facts.RootViewerOnly, "viewer-only admission must set TargetFacts.RootViewerOnly")

		spy := newSDScopeCountingBackend(f.Server.secretBackend)
		f.Server.SetSecretBackend(spy)

		var cache projectDecisionCache
		item, sv, _, _ := f.Server.selectRuntimeMaterial(context.Background(), ident, facts, store.ScopeProject, projSecretKey, &cache)
		assert.False(t, item.Allowed, "selectRuntimeMaterial must refuse ScopeProject when RootViewerOnly is true")
		assert.False(t, item.Selected)
		assert.Nil(t, sv)
		assert.Equal(t, ReasonMembershipRequired, item.Reason)
		assert.Equal(t, 0, spy.getMetaByScope[store.ScopeProject], "selectRuntimeMaterial must not read project metadata when RootViewerOnly")

		agentItem, agentSV, _, _ := f.Server.selectRuntimeMaterial(context.Background(), ident, facts, store.ScopeAgent, agentSecretKey, &cache)
		assert.False(t, agentItem.Allowed, "selectRuntimeMaterial must refuse ScopeAgent when RootViewerOnly is true")
		assert.False(t, agentItem.Selected)
		assert.Nil(t, agentSV)
		assert.Equal(t, ReasonMembershipRequired, agentItem.Reason)
		assert.Equal(t, 0, spy.getMetaByScope[store.ScopeAgent], "selectRuntimeMaterial must not read agent metadata when RootViewerOnly")
	})

	t.Run("negative ceiling and principal states under viewer-only root", func(t *testing.T) {
		type negBuilt struct {
			agentID string
			token   string
			// wantStatus overrides the expected HTTP status on runtime get/list
			// when a request fails before per-item evaluation (403 precheck or
			// 401 token middleware for held agents). 0 means per-item refusal
			// (404 on get, 200 empty on list).
			wantStatus int
		}
		negCases := []struct {
			name  string
			build func(t *testing.T, f *sdFixture) negBuilt
		}{
			{
				name: "suspended viewer root",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, _ := f.progeny(t, "vrn-susp", true)
					setUserStatus(t, f.Store, f.UserID, store.UserStatusSuspended)
					return negBuilt{child, tok, http.StatusForbidden}
				},
			},
			{
				name: "removed viewer root (no project binding)",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, _ := f.progeny(t, "vrn-rem", true)
					removeUserProjectBindings(t, f.Store, f.UserID, f.ProjectID)
					agent, err := f.Store.GetAgent(context.Background(), child)
					require.NoError(t, err)
					ident := newFullAgentIdentity(child, f.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead})
					_, reason, status := f.Server.materialRuntimePrecheckAllowViewer(context.Background(), ident, true, true)
					assert.Equal(t, http.StatusForbidden, status, "removed root must fail at check 5 even with allowViewerRoot")
					assert.Equal(t, ReasonMembershipRequired, reason, "removed root must be refused with membership_required")
					return negBuilt{child, tok, http.StatusForbidden}
				},
			},
			{
				name: "caged test admin with project-viewer",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					ctx := context.Background()
					cagedID := tid("vrn-caged")
					exp := time.Now().Add(time.Hour)
					issuedBy := f.UserID
					issuanceID := tid("vrn-caged-iss")
					hubAdminRD, err := f.Store.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
					require.NoError(t, err)
					_, err = f.Store.CreateTestAdminUser(ctx, &store.User{
						ID: cagedID, Email: cagedID + "@" + store.TestHubAdminEmailDomain, DisplayName: "caged",
						Role: store.TestAdminRole(store.UserKindTestHubAdmin),
						Kind: store.UserKindTestHubAdmin, Status: store.UserStatusActive,
						ExpiresAt: &exp, IssuedBy: &issuedBy, IssuanceID: &issuanceID,
					}, hubAdminRD.ID)
					require.NoError(t, err)
					grantProjectRole(t, f.Store, cagedID, f.ProjectID, store.ProjectRoleViewer)
					sdShareOwnerSecrets(t, f.Server.secretBackend, cagedID)
					f.Server.testIdentities.enabled = true
					f.Server.setTestAdminTier(t, func(string) bool { return true }, time.Now)
					f.disp.SetAuthzService(f.Server.authzService)
					parent, _ := f.agent(t, "vrn-caged-p", []string{cagedID})
					f.recordEdge(t, store.DelegationPrincipalUser, cagedID, parent, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
					child, tok := f.agent(t, "vrn-caged-c", []string{cagedID, parent})
					f.recordEdge(t, store.DelegationPrincipalAgent, parent, child, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
					agent, err := f.Store.GetAgent(ctx, child)
					require.NoError(t, err)
					ident := newFullAgentIdentity(child, f.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead})
					_, reason, status := f.Server.materialRuntimePrecheckAllowViewer(ctx, ident, true, true)
					assert.Equal(t, http.StatusForbidden, status, "caged test admin with project-viewer must stay 403 at precheck")
					assert.Equal(t, ReasonMembershipRequired, reason, "caged test admin refusal reason must stay membership_required")
					return negBuilt{child, tok, http.StatusForbidden}
				},
			},
			{
				name: "non-full child role (no project:secret:read scope)",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, _, _ := f.progeny(t, "vrn-nofull", true)
					setAgentRole(t, f.Store, child, AgentRoleReadOnly)
					agent, err := f.Store.GetAgent(context.Background(), child)
					require.NoError(t, err)
					tok := mintRecordedMaterialToken(t, f.Server, f.Store, child, f.ProjectID,
						ScopesForRole(AgentRoleReadOnly), agent.Ancestry)
					return negBuilt{child, tok, http.StatusForbidden}
				},
			},
			{
				name: "intermediate parent read-only (no secret.use)",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, parent := f.progeny(t, "vrn-parent-ro", true)
					setAgentRole(t, f.Store, parent, AgentRoleReadOnly)
					return negBuilt{child, tok, 0}
				},
			},
			{
				name: "intermediate parent held",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, parent := f.progeny(t, "vrn-parent-held", true)
					holdAgent(t, f.Store, parent, f.ProjectID, f.UserID)
					return negBuilt{child, tok, 0}
				},
			},
			{
				name: "held child agent",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, _ := f.progeny(t, "vrn-child-held", true)
					holdAgent(t, f.Store, child, f.ProjectID, f.UserID)
					agent, err := f.Store.GetAgent(context.Background(), child)
					require.NoError(t, err)
					ident := newFullAgentIdentity(child, f.ProjectID, agent.Ancestry, []AgentTokenScope{ScopeProjectSecretRead})
					_, reason, status := f.Server.materialRuntimePrecheckAllowViewer(context.Background(), ident, true, true)
					assert.Equal(t, http.StatusForbidden, status, "held child must be refused at precheck even with allowViewerRoot")
					assert.Equal(t, ReasonDeniedByPolicy, reason)
					return negBuilt{child, tok, http.StatusUnauthorized}
				},
			},
			{
				name: "viewer root constrained from secret.use (S4b)",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, _ := f.progeny(t, "vrn-s4b", true)
					constrainAllBut(t, f.Store, "user", f.UserID, secretUsePermission)
					return negBuilt{child, tok, 0}
				},
			},
			{
				name: "child agent constrained from secret.use (step 7c)",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, _ := f.progeny(t, "vrn-7c", true)
					constrainAllBut(t, f.Store, "agent", child, secretUsePermission)
					return negBuilt{child, tok, 0}
				},
			},
			{
				name: "unrecorded provenance hop",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, parent := f.progeny(t, "vrn-unrec", false)
					createDCEdge(t, f.Store, store.DelegationPrincipalAgent, parent,
						store.DelegationPrincipalAgent, child,
						store.RoleScopeProject, f.ProjectID, string(AgentRoleFull))
					return negBuilt{child, tok, 0}
				},
			},
			{
				name: "bounded edge without secret.use",
				build: func(t *testing.T, f *sdFixture) negBuilt {
					child, tok, parent := f.progeny(t, "vrn-bounded", false)
					f.recordEdge(t, store.DelegationPrincipalAgent, parent, child,
						boundedCeiling("project.read", permissionProjectSecretRead), nil)
					return negBuilt{child, tok, 0}
				},
			},
		}

		for i, tc := range negCases {
			t.Run(tc.name, func(t *testing.T) {
				f := newSDFixtureWithRole(t, "sd-vrn-"+string(rune('a'+i)), store.ProjectRoleViewer)
				b := tc.build(t, f)

				assert.Equal(t, sdDelivery{}, sdStartDelivery(t, f.disp, f.Store, b.agentID),
					"start/restart delivery must refuse")
				recGet := doRequestWithAgentToken(t, f.Server, http.MethodGet,
					"/api/v1/agents/"+b.agentID+"/secrets/"+sdAlwaysKey+"?scope=user", nil, b.token)
				switch b.wantStatus {
				case http.StatusForbidden:
					assertDenied403(t, recGet, "runtime get ?scope=user")
				case http.StatusUnauthorized:
					assert.Equal(t, http.StatusUnauthorized, recGet.Code, "runtime get ?scope=user must be 401")
				default:
					assert.Equal(t, http.StatusNotFound, recGet.Code, "runtime get ?scope=user must be 404, got %d (%s)", recGet.Code, recGet.Body.String())
				}
				assert.False(t, f.read(t, b.agentID, b.token, sdAsNeededKey),
					"runtime read of %s must refuse", sdAsNeededKey)
				assert.Empty(t, f.listUserSecretKeys(t, b.agentID, b.token),
					"runtime list ?scope=user must be empty")
				// Multi-scope list must also return empty or the expected refusal status.
				recList := doRequestWithAgentToken(t, f.Server, http.MethodGet,
					"/api/v1/agents/"+b.agentID+"/secrets", nil, b.token)
				switch b.wantStatus {
				case http.StatusForbidden:
					assertDenied403(t, recList, "runtime list (no scope)")
				case http.StatusUnauthorized:
					assert.Equal(t, http.StatusUnauthorized, recList.Code, "runtime list (no scope) must be 401")
				default:
					require.Equal(t, http.StatusOK, recList.Code)
					var lr AgentListSecretsResponse
					require.NoError(t, json.Unmarshal(recList.Body.Bytes(), &lr))
					assert.Empty(t, lr.Secrets, "multi-scope list must be empty")
				}
			})
		}
	})
}
