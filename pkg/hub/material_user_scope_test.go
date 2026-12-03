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

// Package hub — tests for the user-scope per-item check (check 8): progeny
// sharing, lineage containment, and source liveness.
package hub

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAgentGetSecret_OtherUserScopeNotReachable covers a user-scope key that
// exists only in a different user's scope: not_found, never a value.
func TestAgentGetSecret_OtherUserScopeNotReachable(t *testing.T) {
	f := newMaterialFixture(t, "other-user-scope")
	ctx := context.Background()

	otherUserID := tid("other-user-scope-owner")
	require.NoError(t, f.Store.CreateUser(ctx, &store.User{
		ID: otherUserID, Email: "other-user-scope-owner@test.com", DisplayName: "other", Role: "member", Status: store.UserStatusActive,
	}))
	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "OTHER_USER_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "OTHER_USER_KEY",
		Scope: store.ScopeUser, ScopeID: otherUserID, AllowProgeny: true, CreatedBy: otherUserID, UpdatedBy: otherUserID,
	})
	require.NoError(t, err)

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+f.AgentID+"/secrets/OTHER_USER_KEY?scope=user", nil, f.Token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAgentSecretRead_UserSecretRequiresSharingEnabled pins that an unset
// AllowProgeny resolves to false (opt-in): a user's own secret is not
// readable by their agent without explicit sharing.
func TestAgentSecretRead_UserSecretRequiresSharingEnabled(t *testing.T) {
	f := newMaterialFixture(t, "sharing-required")
	ctx := context.Background()

	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "NOSHARE_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "NOSHARE_KEY",
		Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: false, CreatedBy: f.UserID, UpdatedBy: f.UserID,
	})
	require.NoError(t, err)

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+f.AgentID+"/secrets/NOSHARE_KEY?scope=user", nil, f.Token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (sharing disabled), got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAgentSecretRead_DirectChildRequiresSharingEnabled pins that direct
// children are included in the AllowProgeny requirement — there is no
// automatic owner shortcut for the immediate agent. Once sharing is
// enabled, the same direct child is allowed.
func TestAgentSecretRead_DirectChildRequiresSharingEnabled(t *testing.T) {
	f := newMaterialFixture(t, "direct-child-sharing")
	ctx := context.Background()
	// A recorded chain: a chain without recorded provenance reads no
	// user-scope secret at all (TestAgentSecretRead_UnrecordedChainRefused).
	(&userScopeCeilingFixture{materialFixture: f}).recordEdge(t, store.DelegationPrincipalUser, f.UserID, f.AgentID,
		store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)

	// f.AgentID is a direct child of f.UserID (Ancestry = [f.UserID]).
	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "DIRECT_CHILD_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "DIRECT_CHILD_KEY",
		Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: false, CreatedBy: f.UserID, UpdatedBy: f.UserID,
	})
	require.NoError(t, err)

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+f.AgentID+"/secrets/DIRECT_CHILD_KEY?scope=user", nil, f.Token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (direct children still require AllowProgeny), got %d: %s", rec.Code, rec.Body.String())
	}

	_, err = f.Server.secretBackend.UpdateMeta(ctx, &secret.UpdateMetaInput{
		Name: "DIRECT_CHILD_KEY", Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: boolPtr(true), UpdatedBy: f.UserID,
	})
	require.NoError(t, err)

	rec2 := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+f.AgentID+"/secrets/DIRECT_CHILD_KEY?scope=user", nil, f.Token)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 once AllowProgeny is enabled, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

// TestAgentSecretRead_UserScopeRowAuthoredOutsideLineageDenied pins that a
// row in the root's scope written by an agent outside the
// requesting agent's ancestry is denied, even with AllowProgeny set.
func TestAgentSecretRead_UserScopeRowAuthoredOutsideLineageDenied(t *testing.T) {
	f := newMaterialFixture(t, "outside-lineage")
	ctx := context.Background()
	// A recorded chain, so the refusal is the lineage check, not the
	// unrecorded-chain refusal.
	f.recordAgentEdge(t)

	outsiderAgentID := tid("outsider-agent")
	require.NoError(t, f.Store.CreateAgent(ctx, &store.Agent{
		ID: outsiderAgentID, Slug: "outsider", Name: "outsider", ProjectID: f.ProjectID,
		Phase: string(state.PhaseRunning), StateVersion: 1, Ancestry: []string{f.UserID},
		Created: time.Now(), Updated: time.Now(),
	}))

	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "OUTSIDE_LINEAGE_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "OUTSIDE_LINEAGE_KEY",
		Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: true, CreatedBy: outsiderAgentID, UpdatedBy: outsiderAgentID,
	})
	require.NoError(t, err)

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+f.AgentID+"/secrets/OUTSIDE_LINEAGE_KEY?scope=user", nil, f.Token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (creator outside ancestry denies), got %d: %s", rec.Code, rec.Body.String())
	}
	uf := &userScopeCeilingFixture{materialFixture: f}
	item := uf.userItem(t, f.AgentID, "OUTSIDE_LINEAGE_KEY")
	require.Equal(t, ReasonDeniedByPolicy, item.Reason, "the lineage check denies, not chain_unrecorded")
	d := uf.ceilingFor(t, f.AgentID, "OUTSIDE_LINEAGE_KEY")
	require.False(t, d.Allowed)
	require.Equal(t, DenyCauseCeilingResourceMissing, d.DenyCause, "the row is not a progeny secret of the lineage; reason %q", d.Reason)
}

// TestAgentSecretRead_SharingSourceMustBeActive unit-tests progenySourceLive
// directly: a suspended user source is inactive. (A
// suspended CreatedBy that is also the requesting agent's own root would be
// caught earlier by check 5 — TestAgentSecretRead_SuspendedRootUserDenied —
// so the source-liveness sub-check is exercised in isolation here.)
func TestAgentSecretRead_SharingSourceMustBeActive(t *testing.T) {
	f := newMaterialFixture(t, "source-must-be-active")
	ctx := context.Background()

	suspendedUserID := tid("suspended-source-user")
	require.NoError(t, f.Store.CreateUser(ctx, &store.User{
		ID: suspendedUserID, Email: "suspended-source@test.com", DisplayName: "s", Role: "member", Status: store.UserStatusSuspended,
	}))

	live, kind, reason, err := f.Server.progenySourceLive(ctx, secret.SecretMeta{CreatedBy: suspendedUserID})
	require.NoError(t, err)
	if live || kind != "user" || reason != ReasonSourceInactive {
		t.Fatalf("expected an inactive user source, got live=%v kind=%s reason=%s", live, kind, reason)
	}

	// Control: an active user source is live.
	live, kind, reason, err = f.Server.progenySourceLive(ctx, secret.SecretMeta{CreatedBy: f.UserID})
	require.NoError(t, err)
	if !live || kind != "user" || reason != ReasonAllowed {
		t.Fatalf("expected an active user source, got live=%v kind=%s reason=%s", live, kind, reason)
	}

	// Control: a live agent whose root user is active is live.
	live, kind, reason, err = f.Server.progenySourceLive(ctx, secret.SecretMeta{CreatedBy: f.AgentID})
	require.NoError(t, err)
	if !live || kind != "agent" || reason != ReasonAllowed {
		t.Fatalf("expected a live agent source with active root, got live=%v kind=%s reason=%s", live, kind, reason)
	}
}

// TestAgentSecretRead_SharingSourceEmptyCreatedByDenies pins that an empty
// meta.CreatedBy denies with source_inactive, no kind and no error. The
// early return in progenySourceLive keeps the outcome the user and agent
// lookups already reached (entadapter's parseGetID resolves an empty ID to
// store.ErrNotFound), so this test pins the outcome, not the skipped
// lookups.
func TestAgentSecretRead_SharingSourceEmptyCreatedByDenies(t *testing.T) {
	f := newMaterialFixture(t, "source-empty-created-by")

	live, kind, reason, err := f.Server.progenySourceLive(context.Background(), secret.SecretMeta{CreatedBy: ""})
	require.NoError(t, err)
	if live || kind != "" || reason != ReasonSourceInactive {
		t.Fatalf("expected an inactive source with no kind, got live=%v kind=%s reason=%s", live, kind, reason)
	}
}

// TestAgentSecretRead_AgentAuthoredRowRefusedByChain_DeletedSource pins
// that a shared row authored by a soft-deleted lineage agent is refused on a
// recorded chain by the delegation checks (check 8's Decide), and that the
// source itself is not live (GetAgent returns soft-deleted rows; the
// liveness check rejects them). On a recorded chain an agent-authored row
// never reaches check 8's liveness step, which is defence in depth there.
func TestAgentSecretRead_AgentAuthoredRowRefusedByChain_DeletedSource(t *testing.T) {
	f := newMaterialFixture(t, "source-agent-deleted")
	ctx := context.Background()

	creatorAgentID := tid("source-agent-to-delete")
	require.NoError(t, f.Store.CreateAgent(ctx, &store.Agent{
		ID: creatorAgentID, Slug: "source-agent", Name: "source", ProjectID: f.ProjectID,
		Phase: string(state.PhaseRunning), StateVersion: 1, Ancestry: []string{f.UserID},
		Created: time.Now(), Updated: time.Now(),
	}))
	grandchildID := tid("grandchild-of-source-agent")
	require.NoError(t, f.Store.CreateAgent(ctx, &store.Agent{
		ID: grandchildID, Slug: "grandchild", Name: "grandchild", ProjectID: f.ProjectID,
		Phase: string(state.PhaseRunning), StateVersion: 1, Ancestry: []string{f.UserID, creatorAgentID},
		Created: time.Now(), Updated: time.Now(),
	}))
	grandchildToken := f.Server.generateRecordedAgentToken(t, grandchildID, f.ProjectID, []AgentTokenScope{ScopeProjectSecretRead}, []string{f.UserID, creatorAgentID})
	// A recorded chain U -> source agent -> grandchild, so the refusal is
	// the source's, not the unrecorded-chain refusal.
	uf := &userScopeCeilingFixture{materialFixture: f}
	uf.recordEdge(t, store.DelegationPrincipalUser, f.UserID, creatorAgentID, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
	uf.recordEdge(t, store.DelegationPrincipalAgent, creatorAgentID, grandchildID, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)

	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "SOURCE_DELETED_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "SOURCE_DELETED_KEY",
		Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: true, CreatedBy: creatorAgentID, UpdatedBy: creatorAgentID,
	})
	require.NoError(t, err)

	creator, err := f.Store.GetAgent(ctx, creatorAgentID)
	require.NoError(t, err)
	markAgentSoftDeletedAt(t, ctx, f.Store, creator.ID, time.Now())

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+grandchildID+"/secrets/SOURCE_DELETED_KEY?scope=user", nil, grandchildToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (soft-deleted source agent denies), got %d: %s", rec.Code, rec.Body.String())
	}
	assertSourceAgentRefusal(t, uf, grandchildID, "SOURCE_DELETED_KEY")
}

// TestAgentSecretRead_AgentAuthoredRowRefusedByChain_SuspendedSourceRoot
// pins that a shared row authored by a lineage agent whose own root is
// suspended is refused on a recorded chain by the delegation checks, and
// that the source itself is not live (its root is suspended).
func TestAgentSecretRead_AgentAuthoredRowRefusedByChain_SuspendedSourceRoot(t *testing.T) {
	f := newMaterialFixture(t, "source-agent-root-suspended")
	ctx := context.Background()

	otherRootID := tid("other-root-for-source-agent")
	require.NoError(t, f.Store.CreateUser(ctx, &store.User{
		ID: otherRootID, Email: "other-root-source@test.com", DisplayName: "o", Role: "member", Status: store.UserStatusSuspended,
	}))
	creatorAgentID := tid("source-agent-other-root")
	require.NoError(t, f.Store.CreateAgent(ctx, &store.Agent{
		ID: creatorAgentID, Slug: "source-agent-other-root", Name: "source", ProjectID: f.ProjectID,
		Phase: string(state.PhaseRunning), StateVersion: 1, Ancestry: []string{otherRootID},
		Created: time.Now(), Updated: time.Now(),
	}))
	grandchildID := tid("grandchild-of-other-root-source")
	require.NoError(t, f.Store.CreateAgent(ctx, &store.Agent{
		ID: grandchildID, Slug: "grandchild-other-root", Name: "grandchild", ProjectID: f.ProjectID,
		Phase: string(state.PhaseRunning), StateVersion: 1, Ancestry: []string{f.UserID, creatorAgentID},
		Created: time.Now(), Updated: time.Now(),
	}))
	grandchildToken := f.Server.generateRecordedAgentToken(t, grandchildID, f.ProjectID, []AgentTokenScope{ScopeProjectSecretRead}, []string{f.UserID, creatorAgentID})
	// A recorded chain U -> source agent -> grandchild, so the refusal is
	// the source's, not the unrecorded-chain refusal.
	uf := &userScopeCeilingFixture{materialFixture: f}
	uf.recordEdge(t, store.DelegationPrincipalUser, f.UserID, creatorAgentID, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)
	uf.recordEdge(t, store.DelegationPrincipalAgent, creatorAgentID, grandchildID, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, nil)

	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "SOURCE_ROOT_SUSPENDED_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "SOURCE_ROOT_SUSPENDED_KEY",
		Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: true, CreatedBy: creatorAgentID, UpdatedBy: creatorAgentID,
	})
	require.NoError(t, err)

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+grandchildID+"/secrets/SOURCE_ROOT_SUSPENDED_KEY?scope=user", nil, grandchildToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (source agent's own root suspended denies), got %d: %s", rec.Code, rec.Body.String())
	}
	assertSourceAgentRefusal(t, uf, grandchildID, "SOURCE_ROOT_SUSPENDED_KEY")
}

// assertSourceAgentRefusal pins that a row authored by a source agent is
// refused on a recorded chain by the delegation checks (check 8's Decide),
// never by the unrecorded-chain refusal, and that the source-liveness check
// itself still refuses the source. On a recorded chain an agent-authored
// row cannot reach the liveness step: the parent ceiling admits only rows
// whose recorded author is their owner (the root user), so the liveness of
// an agent source is pinned at progenySourceLive directly.
func assertSourceAgentRefusal(t *testing.T, uf *userScopeCeilingFixture, agentID, key string) {
	t.Helper()
	item := uf.userItem(t, agentID, key)
	require.Equal(t, ReasonDeniedByPolicy, item.Reason, "refused by the delegation checks, not chain_unrecorded")
	live, kind, reason, err := uf.Server.progenySourceLive(context.Background(), item.Meta)
	require.NoError(t, err)
	assert.False(t, live, "the source agent is not live")
	assert.Equal(t, "agent", kind)
	assert.Equal(t, ReasonSourceInactive, reason)
}

// TestAgentSecretRead_SharingSourceLookupErrorDenies unit-tests that a
// genuine store fault while resolving the sharing source denies with
// backend_error, distinct from a definite not-found.
func TestAgentSecretRead_SharingSourceLookupErrorDenies(t *testing.T) {
	f := newMaterialFixture(t, "source-lookup-error")
	f.Server.store = (&materialFailingStore{
		Store:      f.Store,
		getUserErr: errors.New("injected source lookup failure"),
	}).asStore()

	live, _, reason, err := f.Server.progenySourceLive(context.Background(), secret.SecretMeta{CreatedBy: tid("whoever")})
	if live || err == nil || reason != ReasonBackendError {
		t.Fatalf("expected backend_error with a non-nil error, got live=%v reason=%s err=%v", live, reason, err)
	}
}

// TestAgentSecretRead_UserScopeMakesNoProjectSecretDecision pins that a
// user-scope read never calls Decide(project.secret_read): on a recorded
// chain the read is allowed through a secret.use decision, and the decision
// audit holds no project.secret_read decision. The control, a project-scope
// read on the same fixture, does record one, so the negative check can fire.
// The audit record carries the action in Permission and the permission ID
// in PermissionID.
func TestAgentSecretRead_UserScopeMakesNoProjectSecretDecision(t *testing.T) {
	f := newMaterialFixture(t, "user-scope-no-project-decision")
	ctx := context.Background()
	f.recordAgentEdge(t)

	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "USER_ONLY_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "USER_ONLY_KEY",
		Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: true, CreatedBy: f.UserID, UpdatedBy: f.UserID,
	})
	require.NoError(t, err)

	emitter := &recordingDecisionAuditEmitter{}
	f.Server.authzService.SetDecisionAuditEmitter(emitter)
	f.Server.authzService.DecisionAuditSampleRate = 1.0

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+f.AgentID+"/secrets/USER_ONLY_KEY?scope=user", nil, f.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	secretUse := 0
	for _, r := range emitter.records {
		if r.PermissionID == permissionProjectSecretRead {
			t.Fatalf("a user-scope read made a project.secret_read decision: %+v", r)
		}
		if r.PermissionID == secretUsePermission {
			secretUse++
		}
	}
	if secretUse == 0 {
		t.Fatalf("expected the read's secret.use decision in the audit, got %d records", len(emitter.records))
	}

	// Control: a project-scope read records a project.secret_read decision.
	seedSecret(t, f.Server.secretBackend, "PROJECT_CONTROL_KEY", "v", "", "", f.ProjectID)
	emitter.records = nil
	_ = doRequestWithAgentToken(t, f.Server, http.MethodGet, "/api/v1/agents/"+f.AgentID+"/secrets/PROJECT_CONTROL_KEY", nil, f.Token)
	projectRead := 0
	for _, r := range emitter.records {
		if r.PermissionID == permissionProjectSecretRead {
			projectRead++
		}
	}
	if projectRead == 0 {
		t.Fatalf("control: a project-scope read records a project.secret_read decision, got %d records", len(emitter.records))
	}
}

// TestAgentGetSecret_UserMetaErrorIsUnavailable pins that a user-scope
// GetMeta backend error on the by-key get endpoint answers unavailable, not
// not found, with no backend error text in the response, and is audited as
// backend_error. This is the user-scope counterpart of
// TestAgentGetSecret_ProjectMetaErrorIsUnavailable; only
// progenySourceLive's own errors (later in check 8) were previously covered
// on this scope.
func TestAgentGetSecret_UserMetaErrorIsUnavailable(t *testing.T) {
	f := newMaterialFixture(t, "get-user-meta-error")
	ctx := context.Background()

	_, _, err := f.Server.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "GET_USER_META_ERROR_KEY", Value: "v", SecretType: store.SecretTypeEnvironment, Target: "GET_USER_META_ERROR_KEY",
		Scope: store.ScopeUser, ScopeID: f.UserID, AllowProgeny: true, CreatedBy: f.UserID, UpdatedBy: f.UserID,
	})
	require.NoError(t, err)

	wrapped := &erroringMetaBackend{
		SecretBackend: f.Server.secretBackend,
		err:           errors.New("backend detail: disk quota exceeded on volume XYZ123"),
	}
	f.Server.SetSecretBackend(wrapped)

	auditor := newRecordingMaterialAuditor()
	f.Server.SetAuditLogger(auditor)

	rec := doRequestWithAgentToken(t, f.Server, http.MethodGet,
		"/api/v1/agents/"+f.AgentID+"/secrets/GET_USER_META_ERROR_KEY?scope=user", nil, f.Token)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "secret unavailable") {
		t.Fatalf("expected the fixed error message, got: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "XYZ123") {
		t.Fatalf("backend error text leaked into response: %s", rec.Body.String())
	}
	assertBackendErrorAudited(t, auditor)
}
