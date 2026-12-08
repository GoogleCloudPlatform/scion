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

// This file tests the rule that agent-token authentication requires a
// successful credential-status evaluation: any credential-store error other
// than "not found" must produce a retryable failure (503), never continued
// authentication. It covers both the UnifiedAuthMiddleware agent-token branch
// (pkg/hub/auth.go) and the agent token refresh handler
// (pkg/hub/handlers_agents_core.go), plus the shared evaluateAgentCredentialStatus
// helper (pkg/hub/agenttoken.go).
package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newErroringCredentialStore wraps a store.Store and makes
// GetAgentCredentialByJTIHash fail with a fixed error while fault is active
// (always, when fault is nil), simulating a credential-store outage. All
// other methods delegate to the embedded store.
func newErroringCredentialStore(inner store.Store, err error, fault *storeFaultSwitch) store.Store {
	return &hubstorefakes.HookStore{
		Store: inner,
		Fault: fault,
		OnGetAgentCredentialByJTIHash: func(_ context.Context, _ string) (*store.AgentCredential, error) {
			return nil, err
		},
	}
}

// setupCredentialTestServerWithCredFault is setupCredentialTestServer with
// the server's store wrapped in newErroringCredentialStore (returning err)
// before setup. The wrapper delegates until the returned switch is
// armed; arm it instead of reassigning srv.store after setup, which races
// the setup's emitMutationAudit goroutines (ptone/scion#2577).
func setupCredentialTestServerWithCredFault(t *testing.T, err error) (*Server, store.Store, *store.User, *store.Project, *storeFaultSwitch) {
	t.Helper()
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, fault *storeFaultSwitch) store.Store {
		return newErroringCredentialStore(inner, err, fault)
	})
	srv, s, user, project := setupCredentialTestServerOn(t, srv, s)
	return srv, s, user, project, fault
}

// --- evaluateAgentCredentialStatus (unit-level) ---------------------------

// fakeAgentCredentialStore is a minimal store.AgentCredentialStore double
// used to unit-test evaluateAgentCredentialStatus without a real backing
// store. Only GetAgentCredentialByJTIHash is exercised.
type fakeAgentCredentialStore struct {
	store.AgentCredentialStore
	cred *store.AgentCredential
	err  error
}

func (f *fakeAgentCredentialStore) GetAgentCredentialByJTIHash(ctx context.Context, jtiHash string) (*store.AgentCredential, error) {
	return f.cred, f.err
}

func TestEvaluateAgentCredentialStatus_Active(t *testing.T) {
	cred := &store.AgentCredential{ID: "cred-1", AgentID: "agent-1"}
	fake := &fakeAgentCredentialStore{cred: cred}

	got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "agent-1")
	require.NoError(t, err)
	assert.Equal(t, cred, got)
}

func TestEvaluateAgentCredentialStatus_Revoked(t *testing.T) {
	revokedAt := time.Now()
	cred := &store.AgentCredential{ID: "cred-1", AgentID: "agent-1", RevokedAt: &revokedAt}
	fake := &fakeAgentCredentialStore{cred: cred}

	got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "agent-1")
	assert.ErrorIs(t, err, errAgentCredentialRevoked)
	assert.Nil(t, got)
}

func TestEvaluateAgentCredentialStatus_SubjectMismatch(t *testing.T) {
	t.Run("different agent ID rejected", func(t *testing.T) {
		cred := &store.AgentCredential{ID: "cred-1", AgentID: "agent-other"}
		fake := &fakeAgentCredentialStore{cred: cred}

		got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "agent-1")
		assert.ErrorIs(t, err, errAgentCredentialSubjectMismatch)
		assert.Nil(t, got)
	})

	t.Run("empty subject rejected", func(t *testing.T) {
		cred := &store.AgentCredential{ID: "cred-1", AgentID: "agent-1"}
		fake := &fakeAgentCredentialStore{cred: cred}

		got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "")
		assert.ErrorIs(t, err, errAgentCredentialSubjectMismatch)
		assert.Nil(t, got)
	})

	t.Run("empty credential agent ID rejected", func(t *testing.T) {
		cred := &store.AgentCredential{ID: "cred-1", AgentID: ""}
		fake := &fakeAgentCredentialStore{cred: cred}

		got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "agent-1")
		assert.ErrorIs(t, err, errAgentCredentialSubjectMismatch)
		assert.Nil(t, got)
	})

	t.Run("both empty rejected", func(t *testing.T) {
		cred := &store.AgentCredential{ID: "cred-1", AgentID: ""}
		fake := &fakeAgentCredentialStore{cred: cred}

		got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "")
		assert.ErrorIs(t, err, errAgentCredentialSubjectMismatch)
		assert.Nil(t, got)
	})
}

func TestEvaluateAgentCredentialStatus_NotFoundRejected(t *testing.T) {
	fake := &fakeAgentCredentialStore{err: store.ErrNotFound}

	got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "agent-1")
	assert.ErrorIs(t, err, errAgentCredentialNotFound)
	assert.Nil(t, got)
}

func TestEvaluateAgentCredentialStatus_EmptyJTIRejected(t *testing.T) {
	fake := &fakeAgentCredentialStore{cred: &store.AgentCredential{ID: "cred-1", AgentID: "agent-1"}}

	got, err := evaluateAgentCredentialStatus(context.Background(), fake, "", "agent-1")
	assert.ErrorIs(t, err, errAgentCredentialEmptyJTI)
	assert.Nil(t, got)
}

func TestEvaluateAgentCredentialStatus_StoreErrorIsRetryable(t *testing.T) {
	storeErr := errors.New("credential status lookup failed")
	fake := &fakeAgentCredentialStore{err: storeErr}

	got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "agent-1")
	assert.ErrorIs(t, err, storeErr)
	assert.False(t, errors.Is(err, errAgentCredentialRevoked))
	assert.False(t, errors.Is(err, errAgentCredentialNotFound))
	assert.Nil(t, got)
}

// --- UnifiedAuthMiddleware agent-token branch (behavior-level) ------------

// TestAgentAuthStoreErrorReturns503 verifies that when the credential store
// returns an error other than "not found", the middleware responds 503 and
// the request never reaches the handler.
func TestAgentAuthStoreErrorReturns503(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-auth-store-err")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	// From this point on, credential-status evaluation cannot succeed or
	// determine "not found" — simulate a credential-store outage.
	srv.authConfig.CredentialStore = newErroringCredentialStore(s, errors.New("credential store unavailable for testing"), nil)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agentID, nil)
	req.Header.Set("X-Scion-Agent-Token", token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())

	resp := decodeAPIError(t, rec.Body.Bytes())
	assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
	// The response must be the generic service-unavailable error produced by
	// the middleware, not agent data from the handler, and must not leak the
	// underlying store error text.
	assert.NotContains(t, rec.Body.String(), "credential store unavailable for testing")
}

// TestAgentAuthActiveCredentialAllowsRequest verifies that a token backed by
// an active (found, not revoked) credential authenticates normally.
func TestAgentAuthActiveCredentialAllowsRequest(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-auth-active-ok")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agentID, nil)
	req.Header.Set("X-Scion-Agent-Token", token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	// Authentication must succeed for an active credential; a subsequent
	// authorization denial (RBAC bindings) is a separate concern from
	// credential-status evaluation and is not what this test checks.
	assert.NotEqual(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
	assert.NotEqual(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
}

// --- Refresh handler: credential-ID marker present ------------------------

func TestAgentRefresh_MarkerPresent_StoreErrorReturns503(t *testing.T) {
	srv, s, _, project, credFault := setupCredentialTestServerWithCredFault(t, errors.New("boom"))

	agentID := tid("agent-refresh-marker-store-err")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)
	cred, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
	require.NoError(t, err)

	// The refresh handler must re-check the credential-ID marker's lookup
	// result itself; a store error there must 503, not proceed.
	credFault.Arm()

	req := buildAgentRefreshRequest(agentID, claims, cred.ID)
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	resp := decodeAPIError(t, rec.Body.Bytes())
	assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
}

func TestAgentRefresh_MarkerPresent_RevokedDenied(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-refresh-marker-revoked")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)
	cred, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
	require.NoError(t, err)
	require.NoError(t, s.RevokeAgentCredential(context.Background(), cred.ID, "test", "explicit"))

	req := buildAgentRefreshRequest(agentID, claims, cred.ID)
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, agentTokenRefusedBody, rec.Body.String())
}

// --- Refresh handler: credential-ID marker absent -------------------------
//
// UnifiedAuthMiddleware sets the credential-ID marker on every agent-token
// request it authenticates; a store error returns 503 before the handler is
// reached. The refresh handler does not rely on that invariant alone: it
// re-derives the JTI from the validated token and evaluates status directly
// whenever the marker is absent, so these tests exercise the handler in
// isolation with no marker set.

func TestAgentRefresh_MarkerAbsent_StoreErrorReturns503(t *testing.T) {
	srv, s, _, project, credFault := setupCredentialTestServerWithCredFault(t, errors.New("boom"))

	agentID := tid("agent-refresh-nomarker-store-err")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)

	credFault.Arm()

	req := buildAgentRefreshRequest(agentID, claims, "")
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	resp := decodeAPIError(t, rec.Body.Bytes())
	assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
}

func TestAgentRefresh_MarkerAbsent_RevokedDenied(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-refresh-nomarker-revoked")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)
	cred, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
	require.NoError(t, err)
	require.NoError(t, s.RevokeAgentCredential(context.Background(), cred.ID, "test", "explicit"))

	// No markers set: the handler must detect the revocation itself.
	req := buildAgentRefreshRequest(agentID, claims, "")
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, agentTokenRefusedBody, rec.Body.String())
}

func TestAgentRefresh_MarkerAbsent_ActiveRefreshesAndRevokesOldCredential(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-refresh-nomarker-active")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)
	cred, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
	require.NoError(t, err)
	require.Nil(t, cred.RevokedAt)

	// No markers set: the handler evaluates the active credential from the
	// token JTI and revokes it once the replacement token is minted.
	req := buildAgentRefreshRequest(agentID, claims, "")
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	got, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
	require.NoError(t, err)
	require.NotNil(t, got.RevokedAt, "old credential must be revoked after a successful refresh")
}

func TestAgentRefresh_MarkerAbsent_UnrecordedRejected(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-refresh-nomarker-unrecorded")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	claims := newUnrecordedAgentToken(t, srv, agentID, project.ID)

	req := buildAgentRefreshRequest(agentID, claims, "")
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, agentTokenRefusedBody, rec.Body.String())
}

// newUnrecordedAgentToken returns validated claims for an agent token signed
// without recording a credential row, so its JTI is absent from the store.
func newUnrecordedAgentToken(t *testing.T, srv *Server, agentID, projectID string) *AgentTokenClaims {
	t.Helper()
	tok, _, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: projectID,
		Scopes:    ScopesForRole(AgentRoleFull),
	}, "")
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(tok)
	require.NoError(t, err)
	return claims
}

// A suspended agent's token with an active credential is not refreshed:
// whether or not the credential marker is set, the refresh answers 403 and
// leaves the presented credential as it was. The control rows run the same
// fixture unsuspended, which refreshes with 200.
func TestAgentRefresh_SuspendedAgentDenied(t *testing.T) {
	for _, tc := range []struct {
		name      string
		marker    bool
		suspended bool
	}{
		{"marker present", true, true},
		{"marker absent", false, true},
		{"control: marker present, not suspended", true, false},
		{"control: marker absent, not suspended", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, _, project := setupCredentialTestServer(t)
			ctx := context.Background()

			agentID := tid("agent-refresh-suspended")
			agent := createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

			token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
			require.NoError(t, err)
			claims, err := srv.agentTokenService.ValidateAgentToken(token)
			require.NoError(t, err)
			cred, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(claims.ID))
			require.NoError(t, err)
			require.Nil(t, cred.RevokedAt)

			if tc.suspended {
				agent.Phase = "suspended"
				require.NoError(t, s.UpdateAgent(ctx, agent))
				require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{Phase: "suspended"}))
			}

			credentialID := ""
			if tc.marker {
				credentialID = cred.ID
			}
			req := buildAgentRefreshRequest(agentID, claims, credentialID)
			rec := httptest.NewRecorder()
			srv.handleAgentTokenRefresh(rec, req, agentID)

			if !tc.suspended {
				require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
				return
			}
			require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "suspended")

			got, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(claims.ID))
			require.NoError(t, err)
			assert.Nil(t, got.RevokedAt, "a refused refresh leaves the presented credential as it was")
		})
	}
}

// refreshNilAgentStore answers GetAgent for one agent with no row and no
// error while its fault switch is armed. No real store does that, but the
// refresh must not rely on it.
type refreshNilAgentStore struct {
	store.Store
	fault *storeFaultSwitch
	id    string
}

func (s *refreshNilAgentStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if s.fault.Active() && id == s.id {
		return nil, nil
	}
	return s.Store.GetAgent(ctx, id)
}

// A refresh whose agent lookup returns no agent and no error is refused,
// not a panic, and leaves the presented credential as it was.
func TestAgentRefresh_NilAgentLookupRefused(t *testing.T) {
	agentID := tid("agent-refresh-nil")
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, fault *storeFaultSwitch) *refreshNilAgentStore {
		return &refreshNilAgentStore{Store: inner, fault: fault, id: agentID}
	})
	srv, s, _, project := setupCredentialTestServerOn(t, srv, s)
	ctx := context.Background()

	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))
	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)
	cred, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(claims.ID))
	require.NoError(t, err)

	fault.Arm()
	req := buildAgentRefreshRequest(agentID, claims, cred.ID)
	rec := httptest.NewRecorder()
	require.NotPanics(t, func() { srv.handleAgentTokenRefresh(rec, req, agentID) })

	assert.NotEqual(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	got, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(claims.ID))
	require.NoError(t, err)
	assert.Nil(t, got.RevokedAt, "a refused refresh leaves the presented credential as it was")
}

func TestAgentRefresh_DeletedAgentDenied(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-refresh-deleted")
	agent := createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)

	markAgentSoftDeletedAt(t, context.Background(), s, agent.ID, time.Now())

	req := buildAgentRefreshRequest(agentID, claims, "")
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "deleted")
}

// --- Store returns a nil credential with a nil error ----------------------
//
// A credential store that reports success without a credential record gives
// no status to evaluate. Each status-lookup site treats that as a store
// failure: it does not authenticate or refresh, and the caller gets the
// retryable 503 path.

func TestEvaluateAgentCredentialStatus_NilCredentialNilErrorIsStoreFailure(t *testing.T) {
	fake := &fakeAgentCredentialStore{}

	got, err := evaluateAgentCredentialStatus(context.Background(), fake, "some-jti", "agent-1")
	require.Error(t, err)
	assert.ErrorIs(t, err, errAgentCredentialMissing)
	assert.False(t, errors.Is(err, errAgentCredentialRevoked))
	assert.False(t, errors.Is(err, errAgentCredentialNotFound))
	assert.Nil(t, got)
}

func TestAgentAuthNilCredentialNilErrorReturns503(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)

	agentID := tid("agent-auth-nil-cred")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	// A nil err makes the wrapper return (nil, nil).
	srv.authConfig.CredentialStore = newErroringCredentialStore(s, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agentID, nil)
	req.Header.Set("X-Scion-Agent-Token", token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	resp := decodeAPIError(t, rec.Body.Bytes())
	assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
}

func TestAgentRefresh_MarkerPresent_NilCredentialNilErrorReturns503(t *testing.T) {
	srv, s, _, project, credFault := setupCredentialTestServerWithCredFault(t, nil)

	agentID := tid("agent-refresh-marker-nil-cred")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)
	cred, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
	require.NoError(t, err)

	credFault.Arm()

	req := buildAgentRefreshRequest(agentID, claims, cred.ID)
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	resp := decodeAPIError(t, rec.Body.Bytes())
	assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
	assert.Equal(t, "unable to verify credential status", resp.Error.Message)

	// Refresh did not proceed: the old credential is still active.
	got, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
	require.NoError(t, err)
	assert.Nil(t, got.RevokedAt)
}

func TestAgentRefresh_MarkerAbsent_NilCredentialNilErrorReturns503(t *testing.T) {
	srv, s, _, project, credFault := setupCredentialTestServerWithCredFault(t, nil)

	agentID := tid("agent-refresh-nomarker-nil-cred")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	token, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(token)
	require.NoError(t, err)

	credFault.Arm()

	req := buildAgentRefreshRequest(agentID, claims, "")
	rec := httptest.NewRecorder()
	srv.handleAgentTokenRefresh(rec, req, agentID)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	resp := decodeAPIError(t, rec.Body.Bytes())
	assert.Equal(t, ErrCodeUnavailable, resp.Error.Code)
	assert.Equal(t, "unable to verify credential status", resp.Error.Message)
}
