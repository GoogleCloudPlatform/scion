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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/multiidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMultiIdentityP3_ExperimentOff_Returns404(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, false)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin-p3@corp.example",
		DisplayName: "Admin P3",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	ensureSuperAdminRoleBinding(ctx, st, admin.ID)
	tok, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:      admin.ID,
		Email:       admin.Email,
		DisplayName: admin.DisplayName,
		Role:        admin.Role,
		ClientType:  ClientTypeWeb,
		AuthTime:    time.Now().UTC().Unix(),
	})
	require.NoError(t, err)

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/users/me/merge/start"},
		{http.MethodPost, "/api/v1/users/me/merge/preview"},
		{http.MethodPost, "/api/v1/users/me/merge/commit"},
		{http.MethodPost, "/api/v1/admin/users/merge/preview"},
		{http.MethodPost, "/api/v1/admin/users/merge/commit"},
		{http.MethodGet, "/api/v1/admin/users/merges"},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(rt.method, rt.path, bytes.NewBufferString(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s must 404 when experiment is off", rt.method, rt.path)
	}
}

func TestMultiIdentityP3_AdminMergeEndToEnd_AndLiveAllowSelfServiceMerge(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, true)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "super-admin@corp.example",
		DisplayName: "Super Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	src := &store.User{
		ID:          uuid.NewString(),
		Email:       "dup-src@gmail.com",
		DisplayName: "Dup Src",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	tgt := &store.User{
		ID:          uuid.NewString(),
		Email:       "dup-tgt@gmail.com",
		DisplayName: "Dup Tgt",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	require.NoError(t, st.CreateUser(ctx, src))
	require.NoError(t, st.CreateUser(ctx, tgt))
	ensureSuperAdminRoleBinding(ctx, st, admin.ID)

	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		Provider: "google", Issuer: "https://accounts.google.com", Subject: "sub-src-p3",
		UserID: src.ID, Email: src.Email, EmailVerified: true, IsPrimary: true,
	}))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		Provider: "google", Issuer: "https://accounts.google.com", Subject: "sub-tgt-p3",
		UserID: tgt.ID, Email: tgt.Email, EmailVerified: true, IsPrimary: true,
	}))

	adminTok, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:      admin.ID,
		Email:       admin.Email,
		DisplayName: admin.DisplayName,
		Role:        admin.Role,
		ClientType:  ClientTypeWeb,
		AuthTime:    time.Now().UTC().Unix(),
	})
	require.NoError(t, err)

	// 1. Live DB allow_self_service_merge check (PR3-V2-SEC-3): write false directly to hub_settings["access"].
	tgtTok, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:      tgt.ID,
		Email:       tgt.Email,
		DisplayName: tgt.DisplayName,
		Role:        tgt.Role,
		ClientType:  ClientTypeWeb,
		AuthTime:    time.Now().UTC().Unix(),
	})
	require.NoError(t, err)

	_, err = st.UpsertHubSetting(ctx, "access", []byte(`{"allow_self_service_merge":false}`), admin.ID, -1, "managed")
	require.NoError(t, err)

	recDisabled := httptest.NewRecorder()
	reqDisabled := httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/start", bytes.NewBufferString(`{}`))
	reqDisabled.Header.Set("Authorization", "Bearer "+tgtTok)
	srv.Handler().ServeHTTP(recDisabled, reqDisabled)
	assert.Equal(t, http.StatusForbidden, recDisabled.Code)
	assert.Contains(t, recDisabled.Body.String(), multiidentity.ErrCodeSelfServiceMergeDisabled)

	// 2. Subscribe to membership-changed events for src before admin merge commits (PR3-SEC-1).
	ep := NewChannelEventPublisher()
	defer ep.Close()
	srv.SetEventPublisher(ep)
	membershipCh, unsub := subscribeMembershipChanged(ep, src.ID)
	defer unsub()

	// 3. Admin preview -> commit -> list merges.
	prevBody, _ := json.Marshal(multiidentity.AdminMergePreviewRequest{SourceUserID: src.ID, TargetUserID: tgt.ID})
	prevRec := httptest.NewRecorder()
	prevReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/merge/preview", bytes.NewReader(prevBody))
	prevReq.Header.Set("Authorization", "Bearer "+adminTok)
	srv.Handler().ServeHTTP(prevRec, prevReq)
	require.Equal(t, http.StatusOK, prevRec.Code)
	var preview multiidentity.MergePreviewResponse
	require.NoError(t, json.Unmarshal(prevRec.Body.Bytes(), &preview))
	require.NotEmpty(t, preview.PreviewHash)

	commitBody, _ := json.Marshal(multiidentity.AdminMergeCommitRequest{
		SourceUserID: src.ID, TargetUserID: tgt.ID, PreviewHash: preview.PreviewHash,
	})
	commitRec := httptest.NewRecorder()
	commitReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/merge/commit", bytes.NewReader(commitBody))
	commitReq.Header.Set("Authorization", "Bearer "+adminTok)
	srv.Handler().ServeHTTP(commitRec, commitReq)
	require.Equal(t, http.StatusOK, commitRec.Code)

	// Verify PR3-SEC-1 membershipChangedReasonUserMerged event fired for src.ID.
	select {
	case evt := <-membershipCh:
		assert.Equal(t, membershipChangedReasonUserMerged, membershipChangedReason(evt))
	case <-time.After(2 * time.Second):
		t.Fatal("expected membershipChangedReasonUserMerged SSE close event after merge commit")
	}

	// Verify PR3-SEC-2 guards on merged tombstone: checkUserDeleteBlockersModeTx and lockUserPrincipalTx refuse ErrUserMerged.
	err = st.WithTx(ctx, func(tx store.Store) error {
		return checkUserDeleteBlockersModeTx(ctx, tx, src.ID, false)
	})
	assert.ErrorIs(t, err, store.ErrUserMerged)

	err = st.WithTx(ctx, func(tx store.Store) error {
		_, lErr := lockUserPrincipalTx(ctx, tx, src.ID)
		return lErr
	})
	assert.ErrorIs(t, err, store.ErrUserMerged)

	// List merges returns the committed record.
	listRec := httptest.NewRecorder()
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/users/merges", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminTok)
	srv.Handler().ServeHTTP(listRec, listReq)
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp multiidentity.ListUserMergesResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Merges, 1)
	assert.Equal(t, src.ID, listResp.Merges[0].SourceUserID)
}
