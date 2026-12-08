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
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentRefresh_RequiresRecordedCredentialAndJTI(t *testing.T) {
	t.Run("unrecorded token rejected 401 with refresh_unrecorded cause", func(t *testing.T) {
		srv, s, _, project := setupCredentialTestServer(t)
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		agentID := tid("agent-refresh-unrec")
		createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

		claims := newUnrecordedAgentToken(t, srv, agentID, project.ID)
		req := buildAgentRefreshRequest(agentID, claims, "")
		rec := httptest.NewRecorder()
		srv.handleAgentTokenRefresh(rec, req, agentID)

		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Equal(t, agentTokenRefusedBody, rec.Body.String())
		recs := logs.records(agentTokenRefusedLogMessage)
		require.Len(t, recs, 1)
		assert.Equal(t, agentTokenCauseRefreshUnrecorded, recs[0].attrs["cause"])
	})

	t.Run("empty jti rejected 401 with refresh_missing_jti cause", func(t *testing.T) {
		srv, s, _, project := setupCredentialTestServer(t)
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		agentID := tid("agent-refresh-empty-jti")
		createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

		now := time.Now().UTC()
		claims := &AgentTokenClaims{
			Claims: jwt.Claims{
				Issuer:    AgentTokenIssuer,
				Subject:   agentID,
				Audience:  jwt.Audience{AgentTokenAudience},
				IssuedAt:  jwt.NewNumericDate(now),
				NotBefore: jwt.NewNumericDate(now),
				Expiry:    jwt.NewNumericDate(now.Add(time.Hour)),
				ID:        "",
			},
			ProjectID:   project.ID,
			Scopes:      ScopesForRole(AgentRoleFull),
			ScopeSchema: CurrentAgentScopeSchema,
		}
		req := buildAgentRefreshRequest(agentID, claims, "")
		rec := httptest.NewRecorder()
		srv.handleAgentTokenRefresh(rec, req, agentID)

		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Equal(t, agentTokenRefusedBody, rec.Body.String())
		recs := logs.records(agentTokenRefusedLogMessage)
		require.Len(t, recs, 1)
		assert.Equal(t, agentTokenCauseRefreshMissingJTI, recs[0].attrs["cause"])
	})

	t.Run("ErrNotFound on re-check with credential marker present returns 401 not 503", func(t *testing.T) {
		srv, s, _, project, credFault := setupCredentialTestServerWithCredFault(t, store.ErrNotFound)
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		agentID := tid("agent-refresh-notfound-recheck")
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

		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Equal(t, agentTokenRefusedBody, rec.Body.String())
		recs := logs.records(agentTokenRefusedLogMessage)
		require.Len(t, recs, 1)
		assert.Equal(t, agentTokenCauseRefreshUnrecorded, recs[0].attrs["cause"])
	})

	t.Run("mismatched credential agent ID rejected 401 with refresh_subject_mismatch and other credential not revoked", func(t *testing.T) {
		srv, s, _, project := setupCredentialTestServer(t)
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		agentA := tid("agent-refresh-subj-a")
		agentB := tid("agent-refresh-subj-b")
		createCredTestAgent(t, s, agentA, project.ID, tid("user-cred-test"))
		createCredTestAgent(t, s, agentB, project.ID, tid("user-cred-test"))

		tok, cred, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
			AgentID:   agentA,
			ProjectID: project.ID,
			Scopes:    ScopesForRole(AgentRoleFull),
		}, "")
		require.NoError(t, err)
		// Record the JTI under agentB rather than agentA.
		cred.AgentID = agentB
		require.NoError(t, s.CreateAgentCredential(context.Background(), cred))

		claims, err := srv.agentTokenService.ValidateAgentToken(tok)
		require.NoError(t, err)

		req := buildAgentRefreshRequest(agentA, claims, "")
		rec := httptest.NewRecorder()
		srv.handleAgentTokenRefresh(rec, req, agentA)

		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Equal(t, agentTokenRefusedBody, rec.Body.String())
		recs := logs.records(agentTokenRefusedLogMessage)
		require.Len(t, recs, 1)
		assert.Equal(t, agentTokenCauseRefreshSubjectMismatch, recs[0].attrs["cause"])

		// Verify agentB's credential was not revoked.
		stored, err := s.GetAgentCredentialByJTIHash(context.Background(), cred.TokenJTIHash)
		require.NoError(t, err)
		assert.Nil(t, stored.RevokedAt, "mismatched refresh must not revoke the other agent's credential")
	})

	t.Run("matching credential agent ID refreshes cleanly", func(t *testing.T) {
		srv, s, _, project := setupCredentialTestServer(t)

		agentID := tid("agent-refresh-subj-match")
		createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

		tok, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)
		claims, err := srv.agentTokenService.ValidateAgentToken(tok)
		require.NoError(t, err)
		cred, err := s.GetAgentCredentialByJTIHash(context.Background(), hashJTI(claims.ID))
		require.NoError(t, err)
		require.Equal(t, agentID, cred.AgentID)

		req := buildAgentRefreshRequest(agentID, claims, cred.ID)
		rec := httptest.NewRecorder()
		srv.handleAgentTokenRefresh(rec, req, agentID)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestAgentCredentialSubjectBinding_PreservesResetAuthAndReincarnation(t *testing.T) {
	ctx := context.Background()

	t.Run("reset-auth reissued token passes verify and refresh", func(t *testing.T) {
		srv, s, _, project := setupCredentialTestServer(t)
		agentID := tid("agent-reset-auth-bind")
		createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

		agent, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)

		// Mint and record a fresh token via the same path DispatchAgentResetAuth uses.
		grant, err := authorizeAgentTokenAt(ctx, srv, s, agent, mintSiteResetAuth)
		require.NoError(t, err)
		reissuedTok, err := signAndRecordAgentToken(ctx, srv, s, *grant, agent.RunID)
		require.NoError(t, err)

		// Verify via UnifiedAuthMiddleware.
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agentID, nil)
		req.Header.Set("X-Scion-Agent-Token", reissuedTok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Refresh via handleAgentTokenRefresh.
		claims, err := srv.agentTokenService.ValidateAgentToken(reissuedTok)
		require.NoError(t, err)
		cred, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(claims.ID))
		require.NoError(t, err)
		refreshReq := buildAgentRefreshRequest(agentID, claims, cred.ID)
		refreshRec := httptest.NewRecorder()
		srv.handleAgentTokenRefresh(refreshRec, refreshReq, agentID)
		require.Equal(t, http.StatusOK, refreshRec.Code, refreshRec.Body.String())
	})

	t.Run("reincarnated run token for same agent passes verify and refresh", func(t *testing.T) {
		srv, s, _, project := setupCredentialTestServer(t)
		agentID := tid("agent-reincarnate-bind")
		createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

		agent, err := s.GetAgent(ctx, agentID)
		require.NoError(t, err)

		// First run token (revoked on reincarnation).
		grant1, err := authorizeAgentTokenAt(ctx, srv, s, agent, mintSiteStart)
		require.NoError(t, err)
		tok1, cred1, err := srv.SignAgentToken(*grant1, "run-1")
		require.NoError(t, err)
		_, err = s.SetAgentRunID(ctx, agentID, "run-1", cred1)
		require.NoError(t, err)
		_, err = s.RevokeAgentCredentialsByAgent(ctx, agentID, "test", "reincarnated")
		require.NoError(t, err)

		// Second run token issued for the same agent ID on reincarnation.
		grant2, err := authorizeAgentTokenAt(ctx, srv, s, agent, mintSiteStart)
		require.NoError(t, err)
		tok2, cred2, err := srv.SignAgentToken(*grant2, "run-2")
		require.NoError(t, err)
		_, err = s.SetAgentRunID(ctx, agentID, "run-2", cred2)
		require.NoError(t, err)

		// Old token is refused as revoked.
		req1 := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agentID, nil)
		req1.Header.Set("X-Scion-Agent-Token", tok1)
		rec1 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec1, req1)
		require.Equal(t, http.StatusUnauthorized, rec1.Code, rec1.Body.String())

		// New run token passes verify and refresh.
		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agentID, nil)
		req2.Header.Set("X-Scion-Agent-Token", tok2)
		rec2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec2, req2)
		require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())

		claims2, err := srv.agentTokenService.ValidateAgentToken(tok2)
		require.NoError(t, err)
		stored2, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(claims2.ID))
		require.NoError(t, err)
		refreshReq := buildAgentRefreshRequest(agentID, claims2, stored2.ID)
		refreshRec := httptest.NewRecorder()
		srv.handleAgentTokenRefresh(refreshRec, refreshReq, agentID)
		require.Equal(t, http.StatusOK, refreshRec.Code, refreshRec.Body.String())
	})
}

func TestConduitRecheckRelayAdmission_AgentCredentialEnforcement(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)
	ctx := context.Background()

	agentID := tid("agent-conduit-recheck")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	recordedTok, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	recordedClaims, err := srv.agentTokenService.ValidateAgentToken(recordedTok)
	require.NoError(t, err)

	baseClaims := conduitAdmissionClaims{
		Kind:      registry.PrincipalAgent,
		ID:        agentID,
		ProjectID: project.ID,
	}

	t.Run("empty CredentialID denied", func(t *testing.T) {
		c := baseClaims
		c.CredentialID = ""
		v := srv.recheckRelayAdmission(ctx, c)
		assert.Equal(t, conduitAuthzDenied, v.verdict)
		assert.Equal(t, uint32(conduit.CloseUnauthenticated), v.closeCode)
	})

	t.Run("unrecorded CredentialID denied", func(t *testing.T) {
		c := baseClaims
		c.CredentialID = "unrecorded-jti-value"
		v := srv.recheckRelayAdmission(ctx, c)
		assert.Equal(t, conduitAuthzDenied, v.verdict)
		assert.Equal(t, uint32(conduit.CloseUnauthenticated), v.closeCode)
	})

	t.Run("recorded active CredentialID allowed", func(t *testing.T) {
		c := baseClaims
		c.CredentialID = recordedClaims.ID
		v := srv.recheckRelayAdmission(ctx, c)
		assert.Equal(t, conduitAuthzAllowed, v.verdict)
	})

	t.Run("CredentialID belonging to another agent denied", func(t *testing.T) {
		otherAgentID := tid("agent-conduit-other")
		createCredTestAgent(t, s, otherAgentID, project.ID, tid("user-cred-test"))
		otherTok, err := srv.GenerateAgentToken(otherAgentID, project.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)
		otherClaims, err := srv.agentTokenService.ValidateAgentToken(otherTok)
		require.NoError(t, err)

		c := baseClaims
		c.CredentialID = otherClaims.ID
		v := srv.recheckRelayAdmission(ctx, c)
		assert.Equal(t, conduitAuthzDenied, v.verdict)
		assert.Equal(t, uint32(conduit.CloseUnauthenticated), v.closeCode)
	})

	t.Run("store error returns unavailable", func(t *testing.T) {
		orig := srv.authConfig.CredentialStore
		t.Cleanup(func() { srv.authConfig.CredentialStore = orig })
		srv.authConfig.CredentialStore = &fixedErrAgentCredentialStore{err: errors.New("db unavailable")}

		c := baseClaims
		c.CredentialID = recordedClaims.ID
		v := srv.recheckRelayAdmission(ctx, c)
		assert.Equal(t, conduitAuthzUnavailable, v.verdict)
	})

	t.Run("nil CredentialStore returns unavailable", func(t *testing.T) {
		orig := srv.authConfig.CredentialStore
		t.Cleanup(func() { srv.authConfig.CredentialStore = orig })
		srv.authConfig.CredentialStore = nil

		c := baseClaims
		c.CredentialID = recordedClaims.ID
		v := srv.recheckRelayAdmission(ctx, c)
		assert.Equal(t, conduitAuthzUnavailable, v.verdict)
	})
}

func TestConduitAgentRefreshCheck_RejectsUnrecordedAndEmptyJTI(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)
	ctx := context.Background()

	agentID := tid("agent-conduit-inband")
	createCredTestAgent(t, s, agentID, project.ID, tid("user-cred-test"))

	p := relay.Principal{
		Kind:      registry.PrincipalAgent,
		ID:        agentID,
		ProjectID: project.ID,
	}
	sess := relay.RefreshSession{SessionID: "sess-1"}

	t.Run("unrecorded token refused", func(t *testing.T) {
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		unrecordedTok, _, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
			AgentID:   agentID,
			ProjectID: project.ID,
			Scopes:    ScopesForRole(AgentRoleFull),
		}, "")
		require.NoError(t, err)

		outcome, exp := srv.conduitAgentRefreshCheck(ctx, p, sess, &conduitv1.AuthRefresh{
			Credential: []byte(unrecordedTok),
		})
		assert.Equal(t, conduitRefreshRefused, outcome)
		assert.True(t, exp.IsZero())
		recs := logs.records("Conduit agent credential refresh refused")
		require.Len(t, recs, 1)
		assert.Equal(t, "credential_unrecorded", recs[0].attrs["reason"])

		var ce *conduit.CloseError
		err = srv.conduitAgentRefresh(ctx, p, sess, &conduitv1.AuthRefresh{
			Credential: []byte(unrecordedTok),
		})
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, uint32(conduit.CloseUnauthenticated), ce.Code)
		assert.Equal(t, relay.ReasonUnauthenticated, ce.Reason)
	})

	t.Run("revoked token refused with distinct reason", func(t *testing.T) {
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		revokedTok, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)
		claims, err := srv.agentTokenService.ValidateAgentToken(revokedTok)
		require.NoError(t, err)
		cred, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(claims.ID))
		require.NoError(t, err)
		require.NoError(t, s.RevokeAgentCredential(ctx, cred.ID, "test", "explicit"))

		outcome, exp := srv.conduitAgentRefreshCheck(ctx, p, sess, &conduitv1.AuthRefresh{
			Credential: []byte(revokedTok),
		})
		assert.Equal(t, conduitRefreshRefused, outcome)
		assert.True(t, exp.IsZero())
		recs := logs.records("Conduit agent credential refresh refused")
		require.Len(t, recs, 1)
		assert.Equal(t, "credential_revoked", recs[0].attrs["reason"])

		var ce *conduit.CloseError
		err = srv.conduitAgentRefresh(ctx, p, sess, &conduitv1.AuthRefresh{
			Credential: []byte(revokedTok),
		})
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, uint32(conduit.CloseUnauthenticated), ce.Code)
		assert.Equal(t, relay.ReasonUnauthenticated, ce.Reason)
	})

	t.Run("empty jti token refused", func(t *testing.T) {
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		emptyJTITok := signAgentTokenWithoutJTI(t, srv.agentTokenService, agentID, project.ID)
		outcome, exp := srv.conduitAgentRefreshCheck(ctx, p, sess, &conduitv1.AuthRefresh{
			Credential: []byte(emptyJTITok),
		})
		assert.Equal(t, conduitRefreshRefused, outcome)
		assert.True(t, exp.IsZero())
		recs := logs.records("Conduit agent credential refresh refused")
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_token", recs[0].attrs["reason"])
	})

	t.Run("mismatched credential agent ID refused with distinct reason", func(t *testing.T) {
		logs := &captureHandler{}
		srv.authConfig.Logger = slog.New(logs)

		otherAgentID := tid("agent-conduit-inband-other")
		createCredTestAgent(t, s, otherAgentID, project.ID, tid("user-cred-test"))

		tok, cred, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
			AgentID:   agentID,
			ProjectID: project.ID,
			Scopes:    ScopesForRole(AgentRoleFull),
		}, "")
		require.NoError(t, err)
		cred.AgentID = otherAgentID
		require.NoError(t, s.CreateAgentCredential(ctx, cred))

		outcome, exp := srv.conduitAgentRefreshCheck(ctx, p, sess, &conduitv1.AuthRefresh{
			Credential: []byte(tok),
		})
		assert.Equal(t, conduitRefreshRefused, outcome)
		assert.True(t, exp.IsZero())
		recs := logs.records("Conduit agent credential refresh refused")
		require.Len(t, recs, 1)
		assert.Equal(t, "credential_subject_mismatch", recs[0].attrs["reason"])
	})
}
