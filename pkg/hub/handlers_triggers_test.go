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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggersExperimentOff_AllRoutesReturn404(t *testing.T) {
	f := setupTriggersTestFixture(t)
	enableTriggersExperimentForTest(t, f.srv, false)

	for _, tc := range []struct {
		name string
		run  func() *httptest.ResponseRecorder
	}{
		{"GET /webhook-endpoints", func() *httptest.ResponseRecorder { return f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodGet, nil) }},
		{"POST /webhook-endpoints", func() *httptest.ResponseRecorder {
			return f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "off-ep"})
		}},
		{"GET /webhook-endpoints/{id}", func() *httptest.ResponseRecorder {
			return f.doWebhookEndpoint(t, f.ownerAuth, "some-id", http.MethodGet, nil)
		}},
		{"DELETE /webhook-endpoints/{id}", func() *httptest.ResponseRecorder {
			return f.doWebhookEndpoint(t, f.ownerAuth, "some-id", http.MethodDelete, nil)
		}},
		{"GET /triggers", func() *httptest.ResponseRecorder { return f.doTrigger(t, f.ownerAuth, "", http.MethodGet, nil) }},
		{"POST /triggers", func() *httptest.ResponseRecorder {
			return f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{Name: "off-tr"})
		}},
		{"GET /triggers/{id}", func() *httptest.ResponseRecorder { return f.doTrigger(t, f.ownerAuth, "some-id", http.MethodGet, nil) }},
		{"PATCH /triggers/{id}", func() *httptest.ResponseRecorder {
			return f.doTrigger(t, f.ownerAuth, "some-id", http.MethodPatch, UpdateTriggerRequest{})
		}},
		{"DELETE /triggers/{id}", func() *httptest.ResponseRecorder {
			return f.doTrigger(t, f.ownerAuth, "some-id", http.MethodDelete, nil)
		}},
		{"POST /triggers/{id}/pause", func() *httptest.ResponseRecorder {
			return f.doTrigger(t, f.ownerAuth, "some-id/pause", http.MethodPost, nil)
		}},
		{"POST /triggers/{id}/resume", func() *httptest.ResponseRecorder {
			return f.doTrigger(t, f.ownerAuth, "some-id/resume", http.MethodPost, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tc.run()
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		})
	}
}

func TestWebhookEndpointCRUD_SecretLifecycleAndCascadePause(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// 1. Create endpoint -> 201 with HubEndpointForWebhooks URL and one-time 32-byte base64url secret.
	rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:        "github-deploys",
		Description: "GitHub deployment webhook",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.Equal(t, "github-deploys", created.Name)
	assert.Equal(t, "https://hub-public.example.com/api/v1/hooks/"+created.ID, created.URL)
	assert.Equal(t, store.WebhookSignatureModeScionV1, created.SignatureMode)
	assert.Equal(t, 1, created.SecretVersion)
	rawSecretBytes, err := base64.RawURLEncoding.DecodeString(created.Secret)
	require.NoError(t, err)
	assert.Len(t, rawSecretBytes, webhookEndpointSecretBytes)

	// 2. Duplicate name in same project -> 409 conflict.
	dupRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "github-deploys"})
	assert.Equal(t, http.StatusConflict, dupRec.Code, dupRec.Body.String())

	// 3. Stored secret row is hub-scoped SecretTypeInternal and unseals to created.Secret.
	secretKey := store.WebhookEndpointSecretKey(f.projectID, created.ID, 1)
	secretMeta, err := f.store.GetSecret(ctx, secretKey, store.ScopeHub, f.srv.hubID)
	require.NoError(t, err)
	assert.Equal(t, store.SecretTypeInternal, secretMeta.SecretType)
	encryptedVal, err := f.store.GetSecretValue(ctx, secretKey, store.ScopeHub, f.srv.hubID)
	require.NoError(t, err)
	unsealed, err := f.srv.unsealWebhookEndpointSecret(encryptedVal)
	require.NoError(t, err)
	assert.Equal(t, created.Secret, unsealed)

	// 4. Generic /api/v1/secrets refuses PUT/DELETE with 409 internal_secret and hides from GET/LIST.
	devAdmin := NewAuthenticatedUser(DevUserID, "dev@localhost", "Dev", store.UserRoleAdmin, "dev")
	for _, m := range []struct {
		method string
		body   any
		want   int
	}{
		{http.MethodGet, nil, http.StatusNotFound},
		{http.MethodPut, SetSecretRequest{Value: base64.StdEncoding.EncodeToString([]byte("overwrite")), Scope: store.ScopeHub}, http.StatusConflict},
		{http.MethodPatch, map[string]any{"scope": store.ScopeHub, "description": "updated"}, http.StatusConflict},
		{http.MethodDelete, nil, http.StatusConflict},
	} {
		sReq := authoredRequest(t, devAdmin, m.method, "/api/v1/secrets/"+secretKey+"?scope=hub", m.body)
		sRec := httptest.NewRecorder()
		f.srv.handleSecretByKey(sRec, sReq)
		assert.Equal(t, m.want, sRec.Code, "%s /api/v1/secrets/%s: %s", m.method, secretKey, sRec.Body.String())
		if m.want == http.StatusConflict {
			assert.Equal(t, ErrCodeInternalSecret, decodeErrorCode(t, sRec.Body.Bytes()))
		}
	}
	listReq := authoredRequest(t, devAdmin, http.MethodGet, "/api/v1/secrets?scope=hub", nil)
	listRec := httptest.NewRecorder()
	f.srv.handleSecrets(listRec, listReq)
	require.Equal(t, http.StatusOK, listRec.Code)
	assert.NotContains(t, listRec.Body.String(), secretKey)

	// 5. Create active trigger referencing endpoint by name, then DELETE endpoint -> pauses trigger (source_deleted) & deletes secret row.
	trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "on-deploy",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: "github-deploys"},
		Action: TriggerActionSpec{Type: "message", AgentName: f.targetAgent.Slug, Message: "deployed"},
	})
	require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &tr))
	assert.Equal(t, created.ID, tr.Source.ID, "name reference must resolve to authoritative endpoint UUID")

	delRec := f.doWebhookEndpoint(t, f.ownerAuth, created.ID, http.MethodDelete, nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	_, err = f.store.GetSecret(ctx, secretKey, store.ScopeHub, f.srv.hubID)
	assert.ErrorIs(t, err, store.ErrNotFound, "DELETE /webhook-endpoints/{id} must remove internal secret row")

	pausedTr, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, pausedTr.Status)
	assert.Equal(t, store.TriggerStatusReasonSourceDeleted, pausedTr.StatusReason)

	// Resuming a trigger whose source endpoint was deleted fails with 404 webhook endpoint not found.
	resRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/resume", http.MethodPost, nil)
	assert.Equal(t, http.StatusNotFound, resRec.Code, resRec.Body.String())
	assert.Contains(t, resRec.Body.String(), webhookEndpointNotFoundMessage)

	// 6. Project deletion cascades triggers, endpoints, and hub-scoped webhook endpoint internal secrets.
	ep2Rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "cascade-ep"})
	require.Equal(t, http.StatusCreated, ep2Rec.Code, ep2Rec.Body.String())
	var ep2 WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(ep2Rec.Body.Bytes(), &ep2))
	ep2SecretKey := store.WebhookEndpointSecretKey(f.projectID, ep2.ID, 1)

	ownerSession := NewAuthenticatedUser(f.owner.ID, f.owner.Email, f.owner.DisplayName, f.owner.Role, "web")
	delSvc := NewProjectDeletionService(f.store, f.srv.authzService, slog.Default())
	delRes, delDecision := delSvc.Delete(contextWithIdentity(ctx, ownerSession), ProjectDeleteRequest{
		ProjectID: f.projectID,
		Actor:     ownerSession,
		Force:     true,
	})
	require.Nil(t, delDecision, "expected project delete to succeed: %+v", delDecision)
	require.NotNil(t, delRes)
	assert.Equal(t, 1, delRes.CascadeSummary.Triggers, "CascadeSummary.Triggers must count cascaded trigger rows")
	_, err = f.store.GetWebhookEndpoint(ctx, ep2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "project delete must cascade webhook endpoints")
	_, err = f.store.GetSecret(ctx, ep2SecretKey, store.ScopeHub, f.srv.hubID)
	assert.ErrorIs(t, err, store.ErrNotFound, "project delete must cascade hub-scoped webhook endpoint secret rows")
}

func TestTriggersAndWebhookEndpoints_CapsReturn409LimitExceeded(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// 1. 20 webhook endpoints succeed; 21st returns 409 limit_exceeded.
	var epIDs []string
	for i := 0; i < store.MaxWebhookEndpointsPerProject; i++ {
		rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: fmt.Sprintf("cap-ep-%02d", i),
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var ep WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ep))
		epIDs = append(epIDs, ep.ID)
	}
	overEp := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "cap-ep-overflow"})
	require.Equal(t, http.StatusConflict, overEp.Code, overEp.Body.String())
	assert.Equal(t, ErrCodeLimitExceeded, decodeErrorCode(t, overEp.Body.Bytes()))

	// 2. 50 active triggers on epIDs[0] succeed; 51st active returns 409 limit_exceeded on create AND on resume.
	var firstTrID string
	for i := 0; i < store.MaxActiveTriggersPerSource; i++ {
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   fmt.Sprintf("src-cap-%03d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[0]},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		if i == 0 {
			var tr TriggerResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
			firstTrID = tr.ID
		}
	}
	overSrcCreate := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "src-cap-overflow",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[0]},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
	})
	require.Equal(t, http.StatusConflict, overSrcCreate.Code, overSrcCreate.Body.String())
	assert.Equal(t, ErrCodeLimitExceeded, decodeErrorCode(t, overSrcCreate.Body.Bytes()))

	// Pause firstTrID -> create 50th active -> resume firstTrID must ALSO return 409 limit_exceeded!
	pauseRec := f.doTrigger(t, f.ownerAuth, firstTrID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code)
	replacementRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "src-cap-replacement",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[0]},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
	})
	require.Equal(t, http.StatusCreated, replacementRec.Code)

	overSrcResume := f.doTrigger(t, f.ownerAuth, firstTrID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusConflict, overSrcResume.Code, overSrcResume.Body.String())
	assert.Equal(t, ErrCodeLimitExceeded, decodeErrorCode(t, overSrcResume.Body.Bytes()))

	// 3. Seed remaining triggers up to MaxTriggersPerProject (200); 201st returns 409 limit_exceeded.
	curCount, err := f.store.CountTriggers(ctx, store.TriggerFilter{ProjectID: f.projectID})
	require.NoError(t, err)
	now := time.Now().UTC()
	for i := curCount; i < store.MaxTriggersPerProject; i++ {
		require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           fmt.Sprintf("proj-cap-seed-%03d", i),
			Status:         store.TriggerStatusPaused,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epIDs[1],
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   "cel",
			ActionType:     "message",
			ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","message":"hi"}`,
			SubjectDialect: "cel",
			SubjectMode:    store.TriggerSubjectModeNew,
			CreatedBy:      f.owner.ID,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  "user",
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			CreatedAt: now,
			UpdatedAt: now,
		}))
	}
	overProjCreate := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "proj-cap-overflow",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[1]},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
	})
	require.Equal(t, http.StatusConflict, overProjCreate.Code, overProjCreate.Body.String())
	assert.Equal(t, ErrCodeLimitExceeded, decodeErrorCode(t, overProjCreate.Body.Bytes()))
}

func TestTriggersAuthoring_Stage1b1ValidationRefusals(t *testing.T) {
	f := setupTriggersTestFixture(t)

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "val-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code)
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	validBase := func(name string) CreateTriggerRequest {
		return CreateTriggerRequest{
			Name:   name,
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hello"},
		}
	}

	refusalCases := []struct {
		name    string
		mutate  func(*CreateTriggerRequest)
		wantMsg string
	}{
		{
			name:    "non-empty match.dialect with empty expr refused",
			mutate:  func(r *CreateTriggerRequest) { r.Match = &TriggerMatchSpec{Dialect: "cel"} },
			wantMsg: "match.dialect requires a non-empty match.expr",
		},
		{
			name:    "non-empty subject.dialect with empty expr refused",
			mutate:  func(r *CreateTriggerRequest) { r.Subject = &TriggerSubjectSpec{Dialect: "cel"} },
			wantMsg: "subject.dialect requires a non-empty subject.expr",
		},
		{
			name:    "non-cel match.dialect refused",
			mutate:  func(r *CreateTriggerRequest) { r.Match = &TriggerMatchSpec{Dialect: "rego"} },
			wantMsg: "unsupported match dialect",
		},
		{
			name:    "invalid match.types pattern refused",
			mutate:  func(r *CreateTriggerRequest) { r.Match = &TriggerMatchSpec{Types: []string{"UPPERCASE"}} },
			wantMsg: "match_types",
		},
		{
			name:    "unsupported subject.mode refused",
			mutate:  func(r *CreateTriggerRequest) { r.Subject = &TriggerSubjectSpec{Mode: "bogus"} },
			wantMsg: "unsupported subject mode",
		},
		{
			name:    "non-cel subject.dialect refused",
			mutate:  func(r *CreateTriggerRequest) { r.Subject = &TriggerSubjectSpec{Dialect: "rego"} },
			wantMsg: "unsupported subject dialect",
		},
		{
			name:    "unsupported action.type refused",
			mutate:  func(r *CreateTriggerRequest) { r.Action.Type = "unknown_action" },
			wantMsg: "unsupported action type",
		},
		{
			name: "exec action refused when exec experiments disabled",
			mutate: func(r *CreateTriggerRequest) {
				setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, false)
				r.Action.Type = "exec"
			},
			wantMsg: "exec triggers require hub.exec_schedules and hub.conduit",
		},
	}

	for i, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			req := validBase(fmt.Sprintf("bad-%d", i))
			tc.mutate(&req)
			rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var errEnv struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errEnv))
			assert.Contains(t, errEnv.Error.Message, tc.wantMsg)
		})
	}

	// Default match.types = ["webhook.received"] and subject.mode = "new" when omitted.
	okRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, validBase("defaults-ok"))
	require.Equal(t, http.StatusCreated, okRec.Code, okRec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(okRec.Body.Bytes(), &tr))
	assert.Equal(t, []string{"webhook.received"}, tr.Match.Types)
	assert.NotNil(t, tr.Match.Rules)
	assert.Empty(t, tr.Match.Rules)
	assert.Empty(t, tr.Match.Dialect)
	assert.Empty(t, tr.Match.Expr)
	assert.Equal(t, store.TriggerSubjectModeNew, tr.Subject.Mode)
}

func TestTriggersLifecycle_UpdateCASPauseResumeAndRevision(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "cas-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code)
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "cas-trigger",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "v1"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	assert.Equal(t, `"1"`, createRec.Header().Get("ETag"))
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &tr))
	assert.Equal(t, 1, tr.AuthorizationRevision)

	// Stale If-Match -> 409 revision_conflict.
	desc := "stale"
	staleRec := f.doTriggerWithHeaders(t, f.adminAuth, tr.ID, http.MethodPatch,
		UpdateTriggerRequest{Description: &desc}, map[string]string{"If-Match": `"99"`})
	require.Equal(t, http.StatusConflict, staleRec.Code, staleRec.Body.String())
	assert.Equal(t, ErrCodeRevisionConflict, decodeErrorCode(t, staleRec.Body.Bytes()))

	// Metadata-only PATCH by admin bumps revision=2 while preserving authorizationRevision=1 and original owner attribution.
	newDesc := "metadata-only"
	metaRec := f.doTriggerWithHeaders(t, f.adminAuth, tr.ID, http.MethodPatch,
		UpdateTriggerRequest{Description: &newDesc}, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusOK, metaRec.Code, metaRec.Body.String())
	assert.Equal(t, `"2"`, metaRec.Header().Get("ETag"))
	storedAfterMeta, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), storedAfterMeta.Revision)
	assert.Equal(t, 1, storedAfterMeta.AuthorizationRevision)
	assert.Equal(t, f.owner.ID, storedAfterMeta.InitiatorPrincipalID, "metadata-only PATCH must preserve initiator attribution")

	// Dispatch-affecting PATCH by admin bumps revision=3, authorizationRevision=2, and re-attributes to admin.
	patchedTypes := []string{"webhook.deploy.*"}
	dispatchRec := f.doTriggerWithHeaders(t, f.adminAuth, tr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Types: &patchedTypes},
	}, map[string]string{"If-Match": `"2"`})
	require.Equal(t, http.StatusOK, dispatchRec.Code, dispatchRec.Body.String())
	assert.Equal(t, `"3"`, dispatchRec.Header().Get("ETag"))
	storedAfterDispatch, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), storedAfterDispatch.Revision)
	assert.Equal(t, 2, storedAfterDispatch.AuthorizationRevision)
	assert.Equal(t, f.admin.ID, storedAfterDispatch.InitiatorPrincipalID, "dispatch-affecting PATCH must re-attribute to editor")

	// Pause bumps revision=4; Resume by owner bumps revision=5, authorizationRevision=3, and re-attributes back to owner.
	pauseRec := f.doTrigger(t, f.adminAuth, tr.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
	assert.Equal(t, `"4"`, pauseRec.Header().Get("ETag"))
	resumeRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	assert.Equal(t, `"5"`, resumeRec.Header().Get("ETag"))
	storedAfterResume, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(5), storedAfterResume.Revision)
	assert.Equal(t, 3, storedAfterResume.AuthorizationRevision)
	assert.Equal(t, f.owner.ID, storedAfterResume.InitiatorPrincipalID)
	assert.Equal(t, store.TriggerStatusActive, storedAfterResume.Status)

	// Test-fixture provenance stamp recorded when created by a test-fixture user.
	ti := tiStoreFixture(t, f.store, f.owner.ID, time.Now().Add(time.Hour))
	rdOwner, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rdOwner.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      ti.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projectID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        time.Now(),
	})
	require.NoError(t, err)
	tiAuth := NewAuthenticatedUser(ti.ID, ti.Email, ti.DisplayName, store.UserRoleMember, "api")
	tiRec := f.doTrigger(t, tiAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "fixture-stamped",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, tiRec.Code, tiRec.Body.String())
	var tiTr TriggerResponse
	require.NoError(t, json.Unmarshal(tiRec.Body.Bytes(), &tiTr))
	storedTI, err := f.store.GetTrigger(ctx, tiTr.ID)
	require.NoError(t, err)
	assert.Equal(t, ti.ID, storedTI.Fixture.RootID)
	assert.Equal(t, f.owner.ID, storedTI.Fixture.IssuerID)
}

func TestTriggersAuthzMatrix(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// Seed one user-owned endpoint and trigger via owner.
	ownerEpRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "owner-secret-hook"})
	require.Equal(t, http.StatusCreated, ownerEpRec.Code, ownerEpRec.Body.String())
	var ownerEp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(ownerEpRec.Body.Bytes(), &ownerEp))

	ownerTrRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "owner-trigger",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ownerEp.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "owner-msg"},
	})
	require.Equal(t, http.StatusCreated, ownerTrRec.Code, ownerTrRec.Body.String())
	var ownerTr TriggerResponse
	require.NoError(t, json.Unmarshal(ownerTrRec.Body.Bytes(), &ownerTr))

	t.Run("project roles: admin, member, viewer", func(t *testing.T) {
		// Admin: can create/list/read/update/pause/resume, CANNOT delete endpoint or trigger.
		adminEpRec := f.doWebhookEndpoint(t, f.adminAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "admin-ep"})
		require.Equal(t, http.StatusCreated, adminEpRec.Code, adminEpRec.Body.String())
		var adminEp WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(adminEpRec.Body.Bytes(), &adminEp))
		assert.Equal(t, http.StatusForbidden, f.doWebhookEndpoint(t, f.adminAuth, adminEp.ID, http.MethodDelete, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.adminAuth, ownerTr.ID, http.MethodDelete, nil).Code)

		// Member: can create/list/read endpoint & own-agent/messageable trigger; CANNOT update/pause/resume/delete.
		memEpRec := f.doWebhookEndpoint(t, f.memberAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "member-ep"})
		require.Equal(t, http.StatusCreated, memEpRec.Code, memEpRec.Body.String())
		assert.Equal(t, http.StatusOK, f.doWebhookEndpoint(t, f.memberAuth, "", http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusOK, f.doWebhookEndpoint(t, f.memberAuth, ownerEp.ID, http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusOK, f.doTrigger(t, f.memberAuth, "", http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusOK, f.doTrigger(t, f.memberAuth, ownerTr.ID, http.MethodGet, nil).Code)
		desc := "nope"
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.memberAuth, ownerTr.ID, http.MethodPatch, UpdateTriggerRequest{Description: &desc}).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.memberAuth, ownerTr.ID+"/pause", http.MethodPost, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.memberAuth, ownerTr.ID+"/resume", http.MethodPost, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.memberAuth, ownerTr.ID, http.MethodDelete, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doWebhookEndpoint(t, f.memberAuth, ownerEp.ID, http.MethodDelete, nil).Code)

		// Viewer: 403 on all 9 operations.
		assert.Equal(t, http.StatusForbidden, f.doWebhookEndpoint(t, f.viewerAuth, "", http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doWebhookEndpoint(t, f.viewerAuth, ownerEp.ID, http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doWebhookEndpoint(t, f.viewerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "v-ep"}).Code)
		assert.Equal(t, http.StatusForbidden, f.doWebhookEndpoint(t, f.viewerAuth, ownerEp.ID, http.MethodDelete, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.viewerAuth, "", http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.viewerAuth, ownerTr.ID, http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.viewerAuth, "", http.MethodPost, CreateTriggerRequest{Name: "v-tr"}).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.viewerAuth, ownerTr.ID, http.MethodPatch, UpdateTriggerRequest{Description: &desc}).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.viewerAuth, ownerTr.ID, http.MethodDelete, nil).Code)
	})

	t.Run("UAT scopes and project boundary", func(t *testing.T) {
		projBoundary := TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID}
		wrongProjBoundary := TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.otherProjID}

		noTriggerScope := scheduleTestUAT(t, f.ownerAuth, projBoundary, "project:read")
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, noTriggerScope, "", http.MethodGet, nil).Code)

		// Missing webhook_endpoint:read -> source resolution fails closed as 404.
		missingEpRead := scheduleTestUAT(t, f.ownerAuth, projBoundary, "trigger:create", "agent:message")
		recMissingEp := f.doTrigger(t, missingEpRead, "", http.MethodPost, CreateTriggerRequest{
			Name:   "uat-no-ep-read",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ownerEp.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		assert.Equal(t, http.StatusNotFound, recMissingEp.Code, recMissingEp.Body.String())

		// Wrong project boundary -> 403.
		wrongBoundaryUAT := scheduleTestUAT(t, f.ownerAuth, wrongProjBoundary, "trigger:create", "webhook_endpoint:read", "agent:message")
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, wrongBoundaryUAT, "", http.MethodPost, CreateTriggerRequest{
			Name:   "uat-wrong-proj",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ownerEp.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		}).Code)

		// Full scopes on matching project boundary -> 201 and records bounded ceiling.
		fullUAT := scheduleTestUAT(t, f.ownerAuth, projBoundary, "trigger:create", "webhook_endpoint:read", "agent:message")
		okUAT := f.doTrigger(t, fullUAT, "", http.MethodPost, CreateTriggerRequest{
			Name:   "uat-ok",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ownerEp.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusCreated, okUAT.Code, okUAT.Body.String())
		var uatTr TriggerResponse
		require.NoError(t, json.Unmarshal(okUAT.Body.Bytes(), &uatTr))
		storedUAT, err := f.store.GetTrigger(ctx, uatTr.ID)
		require.NoError(t, err)
		assert.Equal(t, store.EffectCeilingBounded, storedUAT.AuthorityCeiling.Kind)
		assert.Equal(t, store.InitiatorCredentialKindUAT, storedUAT.InitiatorCredentialKind)
	})

	t.Run("agent isolation, PATCH refusal, and cross-endpoint 404 parity", func(t *testing.T) {
		// Role none (no ScopeProjectRead) -> 403.
		assert.Equal(t, http.StatusForbidden, f.doWebhookEndpoint(t, f.agentNoneJWT, "", http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.agentNoneJWT, "", http.MethodGet, nil).Code)

		// Agent A creates its own webhook endpoint; Agent B creates its own.
		epARec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "agent-a-hook"})
		require.Equal(t, http.StatusCreated, epARec.Code, epARec.Body.String())
		var epA WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(epARec.Body.Bytes(), &epA))

		epBRec := f.doWebhookEndpoint(t, f.agentBAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "agent-b-hook"})
		require.Equal(t, http.StatusCreated, epBRec.Code, epBRec.Body.String())
		var epB WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(epBRec.Body.Bytes(), &epB))

		// Agent A list returns scope="caller" and ONLY epA (hides ownerEp and epB).
		listARec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, listARec.Code, listARec.Body.String())
		var listA ListWebhookEndpointsResponse
		require.NoError(t, json.Unmarshal(listARec.Body.Bytes(), &listA))
		assert.Equal(t, "caller", listA.Scope)
		require.Len(t, listA.Endpoints, 1)
		assert.Equal(t, epA.ID, listA.Endpoints[0].ID)

		// F1 / AC 7: Agent A GET and DELETE on user-owned or Agent-B-owned endpoint return 404 IDENTICAL to missing UUID!
		missingGet := f.doWebhookEndpoint(t, f.agentAAuth, api.NewUUID(), http.MethodGet, nil)
		require.Equal(t, http.StatusNotFound, missingGet.Code)
		ownerEpGet := f.doWebhookEndpoint(t, f.agentAAuth, ownerEp.ID, http.MethodGet, nil)
		agentBEpGet := f.doWebhookEndpoint(t, f.agentAAuth, epB.ID, http.MethodGet, nil)
		assert.Equal(t, missingGet.Code, ownerEpGet.Code)
		assert.JSONEq(t, missingGet.Body.String(), ownerEpGet.Body.String(), "agent GET on user endpoint must be byte-equivalent JSON to missing")
		assert.JSONEq(t, missingGet.Body.String(), agentBEpGet.Body.String(), "agent GET on other agent endpoint must be byte-equivalent JSON to missing")

		missingDel := f.doWebhookEndpoint(t, f.agentAAuth, api.NewUUID(), http.MethodDelete, nil)
		require.Equal(t, http.StatusNotFound, missingDel.Code)
		ownerEpDel := f.doWebhookEndpoint(t, f.agentAAuth, ownerEp.ID, http.MethodDelete, nil)
		agentBEpDel := f.doWebhookEndpoint(t, f.agentAAuth, epB.ID, http.MethodDelete, nil)
		assert.JSONEq(t, missingDel.Body.String(), ownerEpDel.Body.String(), "agent DELETE on user endpoint must be byte-equivalent JSON to missing")
		assert.JSONEq(t, missingDel.Body.String(), agentBEpDel.Body.String(), "agent DELETE on other agent endpoint must be byte-equivalent JSON to missing")

		// F1 / AC 7: Agent A creating a trigger referencing user's or Agent B's endpoint BY ID OR BY NAME -> 404 identical to missing!
		missingSrcCreate := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "probe-missing",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: "does-not-exist-anywhere"},
			Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "self"},
		})
		require.Equal(t, http.StatusNotFound, missingSrcCreate.Code)
		for _, ref := range []string{ownerEp.ID, "owner-secret-hook", epB.ID, "agent-b-hook"} {
			probeRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
				Name:   "probe-" + ref[:6],
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ref},
				Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "self"},
			})
			assert.Equal(t, http.StatusNotFound, probeRec.Code, "source ref %q must return 404", ref)
			assert.JSONEq(t, missingSrcCreate.Body.String(), probeRec.Body.String(), "source ref %q must not leak existence vs missing", ref)
		}

		// Agent A creates self-targeted trigger on its own endpoint -> 201!
		trARec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "agent-a-self-trigger",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: "agent-a-hook"},
			Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "wake me"},
		})
		require.Equal(t, http.StatusCreated, trARec.Code, trARec.Body.String())
		var trA TriggerResponse
		require.NoError(t, json.Unmarshal(trARec.Body.Bytes(), &trA))

		// Agent A trigger list returns scope="caller" and ONLY trA.
		trListARec := f.doTrigger(t, f.agentAAuth, "", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, trListARec.Code)
		var trListA ListTriggersResponse
		require.NoError(t, json.Unmarshal(trListARec.Body.Bytes(), &trListA))
		assert.Equal(t, "caller", trListA.Scope)
		require.Len(t, trListA.Triggers, 1)
		assert.Equal(t, trA.ID, trListA.Triggers[0].ID)

		// Agent PATCH on its own trigger -> 403!
		desc := "agent-edit"
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.agentAAuth, trA.ID, http.MethodPatch, UpdateTriggerRequest{Description: &desc}).Code)

		// Agent A GET/pause/delete on owner's trigger -> 403!
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.agentAAuth, ownerTr.ID, http.MethodGet, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.agentAAuth, ownerTr.ID+"/pause", http.MethodPost, nil).Code)
		assert.Equal(t, http.StatusForbidden, f.doTrigger(t, f.agentAAuth, ownerTr.ID, http.MethodDelete, nil).Code)

		// Agent A CAN pause, resume, and delete its own trigger, and delete its own endpoint.
		assert.Equal(t, http.StatusOK, f.doTrigger(t, f.agentAAuth, trA.ID+"/pause", http.MethodPost, nil).Code)
		assert.Equal(t, http.StatusOK, f.doTrigger(t, f.agentAAuth, trA.ID+"/resume", http.MethodPost, nil).Code)
		assert.Equal(t, http.StatusNoContent, f.doTrigger(t, f.agentAAuth, trA.ID, http.MethodDelete, nil).Code)
		assert.Equal(t, http.StatusNoContent, f.doWebhookEndpoint(t, f.agentAAuth, epA.ID, http.MethodDelete, nil).Code)
	})

	t.Run("credential-kind allow-list refuses disallowed credentials", func(t *testing.T) {
		bodyBytes, _ := json.Marshal(CreateTriggerRequest{Name: "bad-cred"})
		ctx := contextWithIdentity(context.Background(), f.ownerAuth)
		ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindHubDelivery})

		for _, route := range []struct {
			name string
			call func(*httptest.ResponseRecorder, *http.Request)
		}{
			{
				name: "POST /webhook-endpoints",
				call: func(w *httptest.ResponseRecorder, r *http.Request) {
					f.srv.handleWebhookEndpoints(w, r, f.projectID, "")
				},
			},
			{
				name: "POST /triggers",
				call: func(w *httptest.ResponseRecorder, r *http.Request) {
					f.srv.handleTriggers(w, r, f.projectID, "")
				},
			},
			{
				name: "PATCH /triggers/{id}",
				call: func(w *httptest.ResponseRecorder, r *http.Request) {
					r.Method = http.MethodPatch
					f.srv.handleTriggers(w, r, f.projectID, ownerTr.ID)
				},
			},
			{
				name: "POST /triggers/{id}/resume",
				call: func(w *httptest.ResponseRecorder, r *http.Request) {
					f.srv.handleTriggers(w, r, f.projectID, ownerTr.ID+"/resume")
				},
			},
		} {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers", bytes.NewReader(bodyBytes)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			route.call(rec, req)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", route.name, rec.Body.String())
			assert.Contains(t, rec.Body.String(), triggerAuthoringCredentialRefusedMessage)
		}
	})
}

type triggerQuotaLockOrderSpy struct {
	hs             *hubstorefakes.HookStore
	lockCalls      atomic.Int32
	unlockedCounts atomic.Int32
	lockedCounts   atomic.Int32
	lastLockedProj atomic.Value
}

func (s *triggerQuotaLockOrderSpy) asStore() store.Store { return s.hs }

func newTriggerQuotaLockOrderSpy(inner store.Store, sw *storeFaultSwitch) *triggerQuotaLockOrderSpy {
	spy := &triggerQuotaLockOrderSpy{}
	spy.hs = &hubstorefakes.HookStore{
		Store: inner,
		Fault: sw,
		OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
			return inner.WithTx(ctx, func(tx store.Store) error {
				locked := false
				txHook := &hubstorefakes.HookStore{
					Store: tx,
					OnLockTriggerQuota: func(ctx context.Context, projectID string) error {
						if err := tx.LockTriggerQuota(ctx, projectID); err != nil {
							return err
						}
						locked = true
						spy.lockCalls.Add(1)
						spy.lastLockedProj.Store(projectID)
						return nil
					},
					OnCountWebhookEndpoints: func(ctx context.Context, projectID string) (int, error) {
						if locked {
							spy.lockedCounts.Add(1)
						} else {
							spy.unlockedCounts.Add(1)
						}
						return tx.CountWebhookEndpoints(ctx, projectID)
					},
					OnCountTriggers: func(ctx context.Context, filter store.TriggerFilter) (int, error) {
						if locked {
							spy.lockedCounts.Add(1)
						} else {
							spy.unlockedCounts.Add(1)
						}
						return tx.CountTriggers(ctx, filter)
					},
				}
				return fn(txHook)
			})
		},
	}
	return spy
}

// TestTriggers_QuotaLockBeforeCountInTx verifies in-process (even on SQLite)
// that every cap-enforcing handler path — endpoint creation, trigger creation,
// trigger PATCH re-sourcing, and trigger resume — acquires tx.LockTriggerQuota
// inside WithTx before reading CountWebhookEndpoints or CountTriggers.
func TestTriggers_QuotaLockBeforeCountInTx(t *testing.T) {
	srv, s, spy, fault := testServerWithStoreFault(t, newTriggerQuotaLockOrderSpy)
	f := setupTriggersTestFixtureOnServer(t, srv, s)
	fault.Arm()

	// 1. POST /webhook-endpoints
	ep1Rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "lock-ep-1"})
	require.Equal(t, http.StatusCreated, ep1Rec.Code, ep1Rec.Body.String())
	var ep1 WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(ep1Rec.Body.Bytes(), &ep1))
	assert.Equal(t, int32(1), spy.lockCalls.Load())
	assert.Equal(t, int32(0), spy.unlockedCounts.Load())

	ep2Rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "lock-ep-2"})
	require.Equal(t, http.StatusCreated, ep2Rec.Code, ep2Rec.Body.String())
	var ep2 WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(ep2Rec.Body.Bytes(), &ep2))
	assert.Equal(t, int32(2), spy.lockCalls.Load())
	assert.Equal(t, int32(0), spy.unlockedCounts.Load())

	// 2. POST /triggers (counts both project triggers and active per-source triggers under one lock)
	trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "lock-tr-1",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep1.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &tr))
	assert.Equal(t, int32(3), spy.lockCalls.Load())
	assert.Equal(t, int32(0), spy.unlockedCounts.Load())

	// 3. PATCH /triggers/{id} re-sourcing an active trigger
	patchRec := f.doTrigger(t, f.ownerAuth, tr.ID, http.MethodPatch, UpdateTriggerRequest{
		Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep2.ID},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	assert.Equal(t, int32(4), spy.lockCalls.Load())
	assert.Equal(t, int32(0), spy.unlockedCounts.Load())

	// 4. POST /triggers/{id}/pause followed by POST /triggers/{id}/resume
	pauseRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

	resumeRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	assert.Equal(t, int32(5), spy.lockCalls.Load())
	assert.Equal(t, int32(0), spy.unlockedCounts.Load(), "every quota count inside WithTx must follow LockTriggerQuota")
	assert.GreaterOrEqual(t, spy.lockedCounts.Load(), int32(6))
	assert.Equal(t, f.projectID, spy.lastLockedProj.Load())
}

func runTriggersConcurrentCapsAtLastSlot(t *testing.T, f *triggersTestFixture) {
	t.Helper()
	ctx := context.Background()
	const contenders = 6

	// 1. Concurrent webhook endpoint creation at MaxWebhookEndpointsPerProject - 1 (19 -> 20).
	var epIDs []string
	for i := 0; i < store.MaxWebhookEndpointsPerProject-1; i++ {
		rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: fmt.Sprintf("race-seed-ep-%02d", i),
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var ep WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ep))
		epIDs = append(epIDs, ep.ID)
	}
	{
		start := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, contenders)
		for i := 0; i < contenders; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
					Name: fmt.Sprintf("race-win-ep-%02d", i),
				})
				codes[i] = rec.Code
			}()
		}
		close(start)
		wg.Wait()
		created, conflicts := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				conflicts++
			default:
				t.Fatalf("unexpected endpoint race status %d (codes=%v)", c, codes)
			}
		}
		assert.Equal(t, 1, created, "exactly one concurrent endpoint create at cap-1 may win")
		assert.Equal(t, contenders-1, conflicts)
		cnt, err := f.store.CountWebhookEndpoints(ctx, f.projectID)
		require.NoError(t, err)
		assert.Equal(t, store.MaxWebhookEndpointsPerProject, cnt)
	}

	// 2. Concurrent trigger creation at MaxActiveTriggersPerSource - 1 (49 -> 50) on epIDs[0].
	var firstActiveOnEp0 string
	for i := 0; i < store.MaxActiveTriggersPerSource-1; i++ {
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   fmt.Sprintf("race-src-seed-%03d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[0]},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		if i == 0 {
			var tr TriggerResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
			firstActiveOnEp0 = tr.ID
		}
	}
	{
		start := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, contenders)
		for i := 0; i < contenders; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
					Name:   fmt.Sprintf("race-src-win-%03d", i),
					Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[0]},
					Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
				})
				codes[i] = rec.Code
			}()
		}
		close(start)
		wg.Wait()
		created, conflicts := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				conflicts++
			default:
				t.Fatalf("unexpected active-source create race status %d (codes=%v)", c, codes)
			}
		}
		assert.Equal(t, 1, created, "exactly one concurrent trigger create at source cap-1 may win")
		assert.Equal(t, contenders-1, conflicts)
		srcCnt, err := f.store.CountTriggers(ctx, store.TriggerFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epIDs[0],
			Status:     store.TriggerStatusActive,
		})
		require.NoError(t, err)
		assert.Equal(t, store.MaxActiveTriggersPerSource, srcCnt)
	}

	// 3. Concurrent resume at MaxActiveTriggersPerSource - 1 on epIDs[0]:
	// create contenders paused triggers on epIDs[0] (by temporarily pausing existing ones,
	// creating, and restoring so we have contenders distinct paused triggers and 49 active).
	var pausedIDs []string
	// Pause contenders triggers on epIDs[0] so active drops to 50 - contenders,
	// create contenders new triggers and pause them, then resume contenders - 1 of the
	// originals so active == 49 with contenders paused triggers ready to race!
	listRes, err := f.store.ListTriggers(ctx, store.TriggerFilter{
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epIDs[0],
		Status:     store.TriggerStatusActive,
	}, store.ListOptions{Limit: contenders})
	require.NoError(t, err)
	require.Len(t, listRes.Items, contenders)
	for _, it := range listRes.Items {
		rec := f.doTrigger(t, f.ownerAuth, it.ID+"/pause", http.MethodPost, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		pausedIDs = append(pausedIDs, it.ID)
	}
	// Create contenders-1 fresh active triggers on epIDs[0] to bring active count back to 49,
	// leaving len(pausedIDs) == contenders paused triggers on epIDs[0]!
	for i := 0; i < contenders-1; i++ {
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   fmt.Sprintf("race-resume-fill-%02d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[0]},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	}
	_ = firstActiveOnEp0
	{
		start := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, contenders)
		for i, id := range pausedIDs {
			i, id := i, id
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := f.doTrigger(t, f.ownerAuth, id+"/resume", http.MethodPost, nil)
				codes[i] = rec.Code
			}()
		}
		close(start)
		wg.Wait()
		resumed, conflicts := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusOK:
				resumed++
			case http.StatusConflict:
				conflicts++
			default:
				t.Fatalf("unexpected resume race status %d (codes=%v)", c, codes)
			}
		}
		assert.Equal(t, 1, resumed, "exactly one concurrent resume at source cap-1 may win")
		assert.Equal(t, contenders-1, conflicts)
		srcCnt, err := f.store.CountTriggers(ctx, store.TriggerFilter{
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epIDs[0],
			Status:     store.TriggerStatusActive,
		})
		require.NoError(t, err)
		assert.Equal(t, store.MaxActiveTriggersPerSource, srcCnt)
	}

	// 4. Fill remaining project triggers up to MaxTriggersPerProject - 1 (199 -> 200) across epIDs[1..4],
	// then race contenders concurrent trigger creates on epIDs[5].
	curTotal, err := f.store.CountTriggers(ctx, store.TriggerFilter{ProjectID: f.projectID})
	require.NoError(t, err)
	for i := curTotal; i < store.MaxTriggersPerProject-1; i++ {
		epIdx := 1 + ((i - curTotal) / store.MaxActiveTriggersPerSource)
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   fmt.Sprintf("race-proj-seed-%03d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[epIdx]},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	}
	{
		start := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, contenders)
		for i := 0; i < contenders; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
					Name:   fmt.Sprintf("race-proj-win-%03d", i),
					Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epIDs[6]},
					Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "ping"},
				})
				codes[i] = rec.Code
			}()
		}
		close(start)
		wg.Wait()
		created, conflicts := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				conflicts++
			default:
				t.Fatalf("unexpected project-cap create race status %d (codes=%v)", c, codes)
			}
		}
		assert.Equal(t, 1, created, "exactly one concurrent trigger create at project cap-1 may win")
		assert.Equal(t, contenders-1, conflicts)
		projCnt, err := f.store.CountTriggers(ctx, store.TriggerFilter{ProjectID: f.projectID})
		require.NoError(t, err)
		assert.Equal(t, store.MaxTriggersPerProject, projCnt)
	}
}

// TestTriggers_ConcurrentCaps_LastSlot runs the concurrent cap races on SQLite
// (where single-writer pool serialization applies; see
// TestTriggers_QuotaLockBeforeCountInTx for lock-order verification and
// TestTriggers_ConcurrentCaps_Postgres for multi-connection PostgreSQL READ
// COMMITTED).
func TestTriggers_ConcurrentCaps_LastSlot(t *testing.T) {
	f := setupTriggersTestFixture(t)
	runTriggersConcurrentCapsAtLastSlot(t, f)
}

// TestTriggers_ConcurrentCaps_Postgres runs the same concurrent cap races under
// PostgreSQL READ COMMITTED (wired into HUB_INTEGRATION_POSTGRES_TESTS), where
// pg_advisory_xact_lock(LockTriggerQuota, StableProjectHash(projectID))
// prevents concurrent writers at cap-1 from exceeding the cap (ptone/scion#8028).
func TestTriggers_ConcurrentCaps_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}
	srv, s := testServerWithStore(t, entadapter.NewCompositeStore(enttest.NewClient(t)))
	f := setupTriggersTestFixtureOnServer(t, srv, s)
	runTriggersConcurrentCapsAtLastSlot(t, f)
}

func TestTriggersAndWebhookEndpoints_ListByNameFilter(t *testing.T) {
	f := setupTriggersTestFixture(t)

	epOwnerRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "owner-only-ep"})
	require.Equal(t, http.StatusCreated, epOwnerRec.Code, epOwnerRec.Body.String())
	var epOwner WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epOwnerRec.Body.Bytes(), &epOwner))

	epAgentRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "agent-a-ep"})
	require.Equal(t, http.StatusCreated, epAgentRec.Code, epAgentRec.Body.String())
	var epAgent WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epAgentRec.Body.Bytes(), &epAgent))

	trOwnerRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "owner-only-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epOwner.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, trOwnerRec.Code, trOwnerRec.Body.String())

	trAgentRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "agent-a-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epAgent.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, trAgentRec.Code, trAgentRec.Body.String())

	// Exact ?name= filters endpoints and triggers for human owner.
	listEpRec := f.doWebhookEndpoint(t, f.ownerAuth, "?name=agent-a-ep", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, listEpRec.Code, listEpRec.Body.String())
	var epList ListWebhookEndpointsResponse
	require.NoError(t, json.Unmarshal(listEpRec.Body.Bytes(), &epList))
	require.Len(t, epList.Endpoints, 1)
	assert.Equal(t, "agent-a-ep", epList.Endpoints[0].Name)

	listTrRec := f.doTrigger(t, f.ownerAuth, "?name=agent-a-tr", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, listTrRec.Code, listTrRec.Body.String())
	var trList ListTriggersResponse
	require.NoError(t, json.Unmarshal(listTrRec.Body.Bytes(), &trList))
	require.Len(t, trList.Triggers, 1)
	assert.Equal(t, "agent-a-tr", trList.Triggers[0].Name)

	// Caller-scoped agent filtering still hides another principal's rows even when queried by exact ?name=!
	agentProbeOwnerEp := f.doWebhookEndpoint(t, f.agentAAuth, "?name=owner-only-ep", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, agentProbeOwnerEp.Code)
	require.NoError(t, json.Unmarshal(agentProbeOwnerEp.Body.Bytes(), &epList))
	assert.Empty(t, epList.Endpoints)

	agentProbeOwnerTr := f.doTrigger(t, f.agentAAuth, "?name=owner-only-tr", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, agentProbeOwnerTr.Code)
	require.NoError(t, json.Unmarshal(agentProbeOwnerTr.Body.Bytes(), &trList))
	assert.Empty(t, trList.Triggers)
}

func TestTriggersAndWebhookEndpoints_RejectControlAndFormatCharactersInNames(t *testing.T) {
	badNames := []struct {
		label string
		value string
	}{
		{"ansi_esc", "hook-\x1b[31mred"},
		{"osc_52", "hook-\x1b]52;c;ZHVtYg==\x07"},
		{"nul", "hook\x00name"},
		{"del", "hook\x7fname"},
		{"c1_csi", "hook\u009b2J"},
		{"bidi_rlo_cf", "hook\u202ehidden"},
		{"zwsp_cf", "hook\u200bname"},
		{"bom_cf", "\ufeffhook"},
		{"line_sep_zl", "hook\u2028name"},
		{"para_sep_zp", "hook\u2029name"},
		{"trailing_lf", "hook\n"},
		{"leading_tab", "\thook"},
		{"slash", "team/hook"},
		{"invalid_utf8", "hook\xffname"},
	}

	for _, tc := range badNames {
		t.Run("unit_"+tc.label, func(t *testing.T) {
			_, err := validateWebhookEndpointName(tc.value)
			assert.Error(t, err, "validateWebhookEndpointName(%q)", tc.value)
			_, err = validateTriggerName(tc.value)
			assert.Error(t, err, "validateTriggerName(%q)", tc.value)
		})
	}

	gotEp, err := validateWebhookEndpointName("  clean-endpoint-01  ")
	require.NoError(t, err)
	assert.Equal(t, "clean-endpoint-01", gotEp)
	gotTr, err := validateTriggerName("  clean-trigger-01  ")
	require.NoError(t, err)
	assert.Equal(t, "clean-trigger-01", gotTr)

	f := setupTriggersTestFixture(t)
	validEpRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:        "valid-ep",
		Description: "line 1\nline 2",
	})
	require.Equal(t, http.StatusCreated, validEpRec.Code, validEpRec.Body.String())
	var validEp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(validEpRec.Body.Bytes(), &validEp))

	validTrRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:        "valid-tr",
		Description: "line 1\nline 2",
		Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: validEp.ID},
		Action:      TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, validTrRec.Code, validTrRec.Body.String())
	var validTr TriggerResponse
	require.NoError(t, json.Unmarshal(validTrRec.Body.Bytes(), &validTr))

	for _, bad := range []string{"agent-\x1b[2Jspoof", "agent-\u202espoof"} {
		epRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: bad})
		assert.Equal(t, http.StatusBadRequest, epRec.Code, "endpoint create with %q must fail validation", bad)

		trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   bad,
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: validEp.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		assert.Equal(t, http.StatusBadRequest, trRec.Code, "trigger create with %q must fail validation", bad)

		badCopy := bad
		patchRec := f.doTrigger(t, f.ownerAuth, validTr.ID, http.MethodPatch, UpdateTriggerRequest{Name: &badCopy})
		assert.Equal(t, http.StatusBadRequest, patchRec.Code, "trigger PATCH with %q must fail validation", bad)

		badDescEp := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name:        "desc-check-ep",
			Description: bad,
		})
		assert.Equal(t, http.StatusBadRequest, badDescEp.Code, "endpoint description with %q must fail validation", bad)

		badDescPatch := f.doTrigger(t, f.ownerAuth, validTr.ID, http.MethodPatch, UpdateTriggerRequest{Description: &badCopy})
		assert.Equal(t, http.StatusBadRequest, badDescPatch.Code, "trigger description PATCH with %q must fail validation", bad)
	}
}

type triggerTxOrderRecorder struct {
	hs       *hubstorefakes.HookStore
	mu       sync.Mutex
	beforeTx func()
	ops      [][]string
}

func (r *triggerTxOrderRecorder) asStore() store.Store { return r.hs }

func newTriggerTxOrderRecorder(inner store.Store, f *storeFaultSwitch) *triggerTxOrderRecorder {
	r := &triggerTxOrderRecorder{}
	r.hs = &hubstorefakes.HookStore{
		Store: inner,
		Fault: f,
		OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
			r.mu.Lock()
			hook := r.beforeTx
			r.beforeTx = nil
			r.mu.Unlock()
			if hook != nil {
				hook()
			}

			var txOps []string
			err := inner.WithTx(ctx, func(tx store.Store) error {
				txHook := &hubstorefakes.HookStore{
					Store: tx,
					OnLockTriggerQuota: func(ctx context.Context, projectID string) error {
						txOps = append(txOps, "LockTriggerQuota")
						return tx.LockTriggerQuota(ctx, projectID)
					},
					OnGetWebhookEndpoint: func(ctx context.Context, id string) (*store.WebhookEndpoint, error) {
						txOps = append(txOps, "GetWebhookEndpoint")
						return tx.GetWebhookEndpoint(ctx, id)
					},
					OnDeleteWebhookEndpoint: func(ctx context.Context, projectID, id string) ([]string, []string, error) {
						txOps = append(txOps, "DeleteWebhookEndpoint")
						return tx.DeleteWebhookEndpoint(ctx, projectID, id)
					},
					OnCreateTrigger: func(ctx context.Context, trigger *store.Trigger) error {
						txOps = append(txOps, "CreateTrigger")
						return tx.CreateTrigger(ctx, trigger)
					},
					OnUpdateTrigger: func(ctx context.Context, trigger *store.Trigger, fields store.TriggerFieldMask, expectedRevision int64, newAttribution *store.InitiatorAttribution) error {
						txOps = append(txOps, "UpdateTrigger")
						return tx.UpdateTrigger(ctx, trigger, fields, expectedRevision, newAttribution)
					},
				}
				return fn(txHook)
			})
			r.mu.Lock()
			r.ops = append(r.ops, txOps)
			r.mu.Unlock()
			return err
		},
	}
	return r
}

func (r *triggerTxOrderRecorder) reset(beforeTx func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.beforeTx = beforeTx
	r.ops = nil
}

func (r *triggerTxOrderRecorder) recordedOps() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.ops))
	for i, s := range r.ops {
		cp := make([]string, len(s))
		copy(cp, s)
		out[i] = cp
	}
	return out
}

func assertOpOrder(t *testing.T, txOps []string, first, second string) {
	t.Helper()
	firstIdx, secondIdx := -1, -1
	for i, op := range txOps {
		if op == first && firstIdx == -1 {
			firstIdx = i
		}
		if op == second && secondIdx == -1 {
			secondIdx = i
		}
	}
	require.NotEqual(t, -1, firstIdx, "expected %s in tx ops %v", first, txOps)
	require.NotEqual(t, -1, secondIdx, "expected %s in tx ops %v", second, txOps)
	assert.Less(t, firstIdx, secondIdx, "expected %s before %s in tx ops %v", first, second, txOps)
}

func TestTriggers_EndpointDeleteRaceOrdering(t *testing.T) {
	srv, baseStore, recStore, fault := testServerWithStoreFault(t, newTriggerTxOrderRecorder)
	f := setupTriggersTestFixtureOnServer(t, srv, recStore.asStore())
	fault.Arm()
	ctx := context.Background()

	// Capture reference 404 JSON from an unknown endpoint ID.
	refNotFoundRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ref-missing-ep",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: api.NewUUID()},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusNotFound, refNotFoundRec.Code)
	refNotFoundBody := refNotFoundRec.Body.String()

	createEndpoint := func(t *testing.T, name string) WebhookEndpointCreatedResponse {
		t.Helper()
		rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: name})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var ep WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ep))
		return ep
	}

	t.Run("delete_endpoint_locks_quota_first", func(t *testing.T) {
		ep := createEndpoint(t, "race-del-order-ep")
		recStore.reset(nil)
		delRec := f.doWebhookEndpoint(t, f.ownerAuth, ep.ID, http.MethodDelete, nil)
		require.Equal(t, http.StatusNoContent, delRec.Code)
		ops := recStore.recordedOps()
		require.Len(t, ops, 1)
		assertOpOrder(t, ops[0], "LockTriggerQuota", "DeleteWebhookEndpoint")
	})

	t.Run("create_trigger_locks_before_reread_and_refuses_when_delete_commits_first", func(t *testing.T) {
		ep := createEndpoint(t, "race-create-del-ep")
		recStore.reset(func() {
			// Concurrent DELETE commits after pre-tx resolveTriggerWebhookSource succeeded.
			delRec := f.doWebhookEndpoint(t, f.ownerAuth, ep.ID, http.MethodDelete, nil)
			require.Equal(t, http.StatusNoContent, delRec.Code)
		})

		createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "race-create-tr",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusNotFound, createRec.Code, createRec.Body.String())
		assert.JSONEq(t, refNotFoundBody, createRec.Body.String())

		ops := recStore.recordedOps()
		require.Len(t, ops, 2, "expected inner delete tx then outer create tx: %v", ops)
		assertOpOrder(t, ops[0], "LockTriggerQuota", "DeleteWebhookEndpoint")
		assertOpOrder(t, ops[1], "LockTriggerQuota", "GetWebhookEndpoint")

		activeCount, err := baseStore.CountTriggers(ctx, store.TriggerFilter{
			ProjectID: f.projectID,
			SourceID:  ep.ID,
			Status:    store.TriggerStatusActive,
		})
		require.NoError(t, err)
		assert.Zero(t, activeCount, "delete committed first must leave zero active triggers")
	})

	t.Run("create_trigger_refuses_when_endpoint_disabled_before_tx", func(t *testing.T) {
		ep := createEndpoint(t, "race-create-disabled-ep")
		recStore.reset(func() {
			_, uErr := baseStore.(*entadapter.CompositeStore).DB().ExecContext(ctx,
				"UPDATE webhook_endpoints SET status = ? WHERE id = ?",
				store.WebhookEndpointStatusDisabled, ep.ID)
			require.NoError(t, uErr)
		})

		createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "race-disabled-tr",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusNotFound, createRec.Code, createRec.Body.String())
		assert.JSONEq(t, refNotFoundBody, createRec.Body.String())

		ops := recStore.recordedOps()
		require.Len(t, ops, 1)
		assertOpOrder(t, ops[0], "LockTriggerQuota", "GetWebhookEndpoint")

		activeCount, err := baseStore.CountTriggers(ctx, store.TriggerFilter{
			ProjectID: f.projectID,
			SourceID:  ep.ID,
			Status:    store.TriggerStatusActive,
		})
		require.NoError(t, err)
		assert.Zero(t, activeCount)
	})

	t.Run("resume_trigger_locks_before_reread_and_refuses_when_delete_commits_first", func(t *testing.T) {
		ep := createEndpoint(t, "race-resume-del-ep")
		trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "race-resume-tr",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &tr))

		pauseRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/pause", http.MethodPost, nil)
		require.Equal(t, http.StatusOK, pauseRec.Code)

		recStore.reset(func() {
			delRec := f.doWebhookEndpoint(t, f.ownerAuth, ep.ID, http.MethodDelete, nil)
			require.Equal(t, http.StatusNoContent, delRec.Code)
		})

		resumeRec := f.doTrigger(t, f.ownerAuth, tr.ID+"/resume", http.MethodPost, nil)
		require.Equal(t, http.StatusNotFound, resumeRec.Code, resumeRec.Body.String())
		assert.JSONEq(t, refNotFoundBody, resumeRec.Body.String())

		ops := recStore.recordedOps()
		require.Len(t, ops, 2)
		assertOpOrder(t, ops[0], "LockTriggerQuota", "DeleteWebhookEndpoint")
		assertOpOrder(t, ops[1], "LockTriggerQuota", "GetWebhookEndpoint")

		stored, err := baseStore.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, stored.Status)
		assert.Equal(t, store.TriggerStatusReasonSourceDeleted, stored.StatusReason)
	})

	t.Run("source_patch_locks_before_reread_and_refuses_when_delete_commits_first", func(t *testing.T) {
		ep1 := createEndpoint(t, "race-patch-ep1")
		ep2 := createEndpoint(t, "race-patch-ep2")
		trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "race-patch-tr",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep1.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &tr))

		recStore.reset(func() {
			delRec := f.doWebhookEndpoint(t, f.ownerAuth, ep2.ID, http.MethodDelete, nil)
			require.Equal(t, http.StatusNoContent, delRec.Code)
		})

		patchRec := f.doTrigger(t, f.ownerAuth, tr.ID, http.MethodPatch, UpdateTriggerRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep2.ID},
		})
		require.Equal(t, http.StatusNotFound, patchRec.Code, patchRec.Body.String())
		assert.JSONEq(t, refNotFoundBody, patchRec.Body.String())

		ops := recStore.recordedOps()
		require.Len(t, ops, 2)
		assertOpOrder(t, ops[0], "LockTriggerQuota", "DeleteWebhookEndpoint")
		assertOpOrder(t, ops[1], "LockTriggerQuota", "GetWebhookEndpoint")

		activeOnDeleted, err := baseStore.CountTriggers(ctx, store.TriggerFilter{
			ProjectID: f.projectID,
			SourceID:  ep2.ID,
			Status:    store.TriggerStatusActive,
		})
		require.NoError(t, err)
		assert.Zero(t, activeOnDeleted, "delete committed first must leave zero active triggers on deleted target endpoint")

		stored, err := baseStore.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, ep1.ID, stored.SourceID)
	})
}

func TestTriggersAndWebhookEndpoints_OversizeRequestBodyReturns413(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	sendRaw := func(method, path string, raw []byte, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		reqCtx := contextWithIdentity(req.Context(), f.ownerAuth)
		reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(f.ownerAuth))
		rec := httptest.NewRecorder()
		handler(rec, req.WithContext(reqCtx))
		return rec
	}

	assert413 := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, "payload_too_large", eb.Code)
	}

	// 1. POST /webhook-endpoints: exact 64 KiB body succeeds (201), 64 KiB + 1 byte returns 413.
	epPath := "/api/v1/projects/" + f.projectID + "/webhook-endpoints"
	epPrefix := `{"name":"cap-ep","description":"ok"}`
	epExact := []byte(epPrefix + strings.Repeat(" ", maxTriggerRequestBodyBytes-len(epPrefix)))
	require.Len(t, epExact, maxTriggerRequestBodyBytes)

	epOKRec := sendRaw(http.MethodPost, epPath, epExact, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleWebhookEndpoints(w, r, f.projectID, "")
	})
	require.Equal(t, http.StatusCreated, epOKRec.Code, epOKRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epOKRec.Body.Bytes(), &ep))

	epOverJSON := []byte(`{"name":"over-ep","description":"` + strings.Repeat("a", maxTriggerRequestBodyBytes) + `"}`)
	assert413(t, sendRaw(http.MethodPost, epPath, epOverJSON, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleWebhookEndpoints(w, r, f.projectID, "")
	}))
	assert413(t, sendRaw(http.MethodPost, epPath, append(append([]byte{}, epExact...), ' '), func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleWebhookEndpoints(w, r, f.projectID, "")
	}))

	// 2. POST /triggers: exact 64 KiB body succeeds (201), 64 KiB + 1 byte and oversize JSON object return 413.
	trPath := "/api/v1/projects/" + f.projectID + "/triggers"
	trBase, err := json.Marshal(CreateTriggerRequest{
		Name:   "cap-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hello"},
	})
	require.NoError(t, err)
	trExact := append(append([]byte{}, trBase...), bytes.Repeat([]byte(" "), maxTriggerRequestBodyBytes-len(trBase))...)
	require.Len(t, trExact, maxTriggerRequestBodyBytes)

	trOKRec := sendRaw(http.MethodPost, trPath, trExact, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleTriggers(w, r, f.projectID, "")
	})
	require.Equal(t, http.StatusCreated, trOKRec.Code, trOKRec.Body.String())
	var createdTr TriggerResponse
	require.NoError(t, json.Unmarshal(trOKRec.Body.Bytes(), &createdTr))

	trOverJSON := []byte(`{"name":"over-tr","source":{"kind":"webhook","id":"` + ep.ID + `"},"action":{"type":"message","agentId":"` + f.targetAgent.ID + `","message":"` + strings.Repeat("m", maxTriggerRequestBodyBytes) + `"}}`)
	assert413(t, sendRaw(http.MethodPost, trPath, trOverJSON, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleTriggers(w, r, f.projectID, "")
	}))
	assert413(t, sendRaw(http.MethodPost, trPath, append(append([]byte{}, trExact...), ' '), func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleTriggers(w, r, f.projectID, "")
	}))

	// 3. PATCH /triggers/{id}: exact 64 KiB body succeeds (200), > 64 KiB returns 413 and leaves trigger unchanged.
	patchPath := trPath + "/" + createdTr.ID
	patchPrefix := `{"description":"patched-at-cap"}`
	patchExact := []byte(patchPrefix + strings.Repeat(" ", maxTriggerRequestBodyBytes-len(patchPrefix)))
	require.Len(t, patchExact, maxTriggerRequestBodyBytes)

	patchOKRec := sendRaw(http.MethodPatch, patchPath, patchExact, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleTriggers(w, r, f.projectID, createdTr.ID)
	})
	require.Equal(t, http.StatusOK, patchOKRec.Code, patchOKRec.Body.String())

	patchOverJSON := []byte(`{"description":"` + strings.Repeat("d", maxTriggerRequestBodyBytes) + `"}`)
	assert413(t, sendRaw(http.MethodPatch, patchPath, patchOverJSON, func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleTriggers(w, r, f.projectID, createdTr.ID)
	}))
	assert413(t, sendRaw(http.MethodPatch, patchPath, append(append([]byte{}, patchExact...), ' '), func(w http.ResponseWriter, r *http.Request) {
		f.srv.handleTriggers(w, r, f.projectID, createdTr.ID)
	}))

	stored, err := f.store.GetTrigger(ctx, createdTr.ID)
	require.NoError(t, err)
	assert.Equal(t, "patched-at-cap", stored.Description)
}

func TestTriggersAuthoring_ScalarMatchColumnsNeverWrittenNonEmptyGuard(t *testing.T) {
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs; ensures store.Trigger.MatchDialect and MatchRule are never written non-empty.
	goFiles, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	require.NotEmpty(t, goFiles)

	isEmptyStringLit := func(expr ast.Expr) bool {
		lit, ok := expr.(*ast.BasicLit)
		return ok && lit.Kind == token.STRING && lit.Value == `""`
	}
	isFieldMaskTrue := func(recv, rhs ast.Expr) bool {
		recvIdent, ok := recv.(*ast.Ident)
		if !ok || recvIdent.Name != "fields" {
			return false
		}
		rhsIdent, ok := rhs.(*ast.Ident)
		return ok && rhsIdent.Name == "true"
	}

	fset := token.NewFileSet()
	inspectedFiles := 0
	for _, file := range goFiles {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		inspectedFiles++
		parsed, pErr := parser.ParseFile(fset, file, nil, 0)
		require.NoError(t, pErr, "parse %s", file)
		ast.Inspect(parsed, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CompositeLit:
				isMaskLit := false
				if sel, ok := node.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "TriggerFieldMask" {
					isMaskLit = true
				}
				for _, elt := range node.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					ident, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					if ident.Name != "MatchDialect" && ident.Name != "MatchRule" {
						continue
					}
					if isMaskLit {
						continue
					}
					if !isEmptyStringLit(kv.Value) {
						pos := fset.Position(kv.Pos())
						t.Errorf("%s:%d writes non-empty %s in composite literal", pos.Filename, pos.Line, ident.Name)
					}
				}
			case *ast.AssignStmt:
				for idx, lhs := range node.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok {
						continue
					}
					if sel.Sel.Name != "MatchDialect" && sel.Sel.Name != "MatchRule" {
						continue
					}
					if idx >= len(node.Rhs) || (!isEmptyStringLit(node.Rhs[idx]) && !isFieldMaskTrue(sel.X, node.Rhs[idx])) {
						pos := fset.Position(sel.Pos())
						t.Errorf("%s:%d assigns non-empty value to %s", pos.Filename, pos.Line, sel.Sel.Name)
					}
				}
			}
			return true
		})
	}
	require.Greater(t, inspectedFiles, 0)

	// Part B: Runtime HTTP + database row verification across create, PATCH, pause, and resume.
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "scalar-guard-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code)
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	assertEmptyScalars := func(id string, wantRules []store.TriggerMatchRule) {
		t.Helper()
		stored, gErr := f.store.GetTrigger(ctx, id)
		require.NoError(t, gErr)
		assert.Empty(t, stored.MatchDialect, "triggers.match_dialect must never be written non-empty")
		assert.Empty(t, stored.MatchRule, "triggers.match_rule must never be written non-empty")
		assert.Equal(t, wantRules, stored.MatchRules)
	}

	// 1. Types-only create.
	typesRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "guard-types-only",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, typesRec.Code)
	var typesTr TriggerResponse
	require.NoError(t, json.Unmarshal(typesRec.Body.Bytes(), &typesTr))
	assertEmptyScalars(typesTr.ID, nil)

	// 2. Scalar sugar create.
	sugarRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "guard-scalar-sugar",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Dialect: "cel", Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, sugarRec.Code)
	var sugarTr TriggerResponse
	require.NoError(t, json.Unmarshal(sugarRec.Body.Bytes(), &sugarTr))
	assertEmptyScalars(sugarTr.ID, []store.TriggerMatchRule{{Dialect: "cel", Expr: "true"}})

	// 3. PATCH scalar -> multi-element -> scalar -> pause -> resume -> clear to empty.
	twoRules := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		{Dialect: "cel", Expr: `has(event.payload.ok)`},
	}
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, sugarTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &twoRules},
	}).Code)
	assertEmptyScalars(sugarTr.ID, []store.TriggerMatchRule{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		{Dialect: "cel", Expr: `has(event.payload.ok)`},
	})

	scalarPatchExpr := `event.subject != ""`
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, sugarTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Expr: &scalarPatchExpr},
	}).Code)
	assertEmptyScalars(sugarTr.ID, []store.TriggerMatchRule{{Dialect: "cel", Expr: scalarPatchExpr}})

	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, sugarTr.ID+"/pause", http.MethodPost, nil).Code)
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, sugarTr.ID+"/resume", http.MethodPost, nil).Code)
	assertEmptyScalars(sugarTr.ID, []store.TriggerMatchRule{{Dialect: "cel", Expr: scalarPatchExpr}})

	emptyRules := []TriggerMatchRuleSpec{}
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, sugarTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &emptyRules},
	}).Code)
	assertEmptyScalars(sugarTr.ID, nil)
}

func newFailCreateTriggerTxHookStore(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		Store: inner,
		Fault: sw,
		OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
			return inner.WithTx(ctx, func(tx store.Store) error {
				return fn(&hubstorefakes.HookStore{
					Store: tx,
					Fault: sw,
					OnCreateTrigger: func(context.Context, *store.Trigger) error {
						return errors.New("injected CreateTrigger database error")
					},
				})
			})
		},
	}
}

func TestWebhookEndpointCreate_DefaultTrigger(t *testing.T) {
	t.Run("one-call create returns both IDs, matches defaults, records audit, and fires end-to-end", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		ctx := context.Background()

		rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name:        "one-call-deploys",
			Description: "One-call endpoint and default trigger",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentName: f.targetAgent.Slug,
				Message:   "Handle incoming webhook event",
				Interrupt: true,
				Wake:      true,
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var created WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		require.NotEmpty(t, created.ID)
		require.NotEmpty(t, created.Secret)
		require.NotEmpty(t, created.TriggerID)
		require.NotNil(t, created.Trigger)
		assert.Equal(t, created.TriggerID, created.Trigger.ID)
		assert.Equal(t, "one-call-deploys", created.Trigger.Name)
		assert.Equal(t, TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: created.ID}, created.Trigger.Source)
		assert.Equal(t, []string{"webhook.received"}, created.Trigger.Match.Types)
		assert.Empty(t, created.Trigger.Match.Rules)
		assert.Empty(t, created.Trigger.Match.Dialect)
		assert.Empty(t, created.Trigger.Match.Expr)
		assert.Equal(t, store.TriggerSubjectModeNew, created.Trigger.Subject.Mode)
		assert.Empty(t, created.Trigger.Subject.Expr)
		assert.Equal(t, store.TriggerActionMessage, created.Trigger.Action.Type)
		assert.Equal(t, f.targetAgent.ID, created.Trigger.Action.AgentID)
		assert.Equal(t, f.targetAgent.Slug, created.Trigger.Action.AgentName)
		assert.Equal(t, "Handle incoming webhook event", created.Trigger.Action.Message)
		assert.True(t, created.Trigger.Action.Interrupt)
		assert.True(t, created.Trigger.Action.Wake)

		// Stored row uses 3b-1 ordered contract (empty scalar match columns) and owner attribution.
		storedTr, err := f.store.GetTrigger(ctx, created.TriggerID)
		require.NoError(t, err)
		assert.Empty(t, storedTr.MatchDialect)
		assert.Empty(t, storedTr.MatchRule)
		assert.Empty(t, storedTr.MatchRules)
		assert.Equal(t, store.DelegationPrincipalUser, storedTr.InitiatorPrincipalKind)
		assert.Equal(t, f.owner.ID, storedTr.InitiatorPrincipalID)
		assert.Equal(t, 1, storedTr.AuthorizationRevision)

		// Audit record for webhook_endpoint_create includes both endpoint_id and trigger_id, never the secret.
		audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeWebhookEndpointCreate,
			TargetID:     created.ID,
			Limit:        10,
		})
		require.NoError(t, err)
		require.Len(t, audits, 1)
		assert.NotContains(t, audits[0].AfterSummary, created.Secret)
		var afterSummary map[string]any
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &afterSummary))
		assert.Equal(t, created.ID, afterSummary["endpoint_id"])
		assert.Equal(t, created.TriggerID, afterSummary["trigger_id"])

		// End-to-end: signed POST to the one-call endpoint fires its default trigger.
		disp := &recordingDispatcher{}
		f.srv.SetDispatcher(disp)
		require.NotNil(t, f.srv.startTriggerDrainer(ctx))
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			f.srv.stopTriggerDrainer(stopCtx)
		})
		time.Sleep(30 * time.Millisecond)

		payload := []byte(`{"deploy":"v1.2.3"}`)
		ts := time.Now().Unix()
		sig := trigger.SignScionV1(created.Secret, ts, "deliv-one-call-1", "", "", payload)
		hookReq := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/"+created.ID, bytes.NewReader(payload))
		hookReq.RemoteAddr = "198.51.100.10:12345"
		hookReq.Header.Set("Content-Type", "application/json")
		hookReq.Header.Set(trigger.HeaderDelivery, "deliv-one-call-1")
		hookReq.Header.Set(trigger.HeaderSignature, sig)
		hookRec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(hookRec, hookReq)
		require.Equal(t, http.StatusAccepted, hookRec.Code, hookRec.Body.String())

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) == 1
		}, 1500*time.Millisecond, 15*time.Millisecond)
		assert.Contains(t, disp.getCalls()[0].Message, "Handle incoming webhook event")

		histRec := f.doTrigger(t, f.ownerAuth, created.TriggerID+"/history", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
		var hist ListTriggerFiresResponse
		require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &hist))
		require.Len(t, hist.Fires, 1)
		assert.Equal(t, store.TriggerFireStatusFired, hist.Fires[0].Status)
	})

	t.Run("toSelf resolves strictly from Hub AgentIdentity and rejects spoofing or human callers", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		ctx := context.Background()

		// 1. Human caller with toSelf: true -> 400 validation_error, nothing persisted.
		humanSelfRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "human-self-invalid",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				ToSelf:  true,
				Message: "should fail",
			},
		})
		assert.Equal(t, http.StatusBadRequest, humanSelfRec.Code, humanSelfRec.Body.String())
		_, err := f.store.GetWebhookEndpointByName(ctx, f.projectID, "human-self-invalid")
		assert.ErrorIs(t, err, store.ErrNotFound)

		// 2. Agent caller combining toSelf with agentId or agentName -> 400 validation_error, nothing persisted.
		conflictSelfRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "agent-self-conflict",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				ToSelf:  true,
				AgentID: f.agentB.ID,
				Message: "should fail",
			},
		})
		assert.Equal(t, http.StatusBadRequest, conflictSelfRec.Code, conflictSelfRec.Body.String())
		_, err = f.store.GetWebhookEndpointByName(ctx, f.projectID, "agent-self-conflict")
		assert.ErrorIs(t, err, store.ErrNotFound)

		// 3. Agent A calling with toSelf: true -> 201 targeting Agent A from its Hub identity.
		agentSelfRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "agent-a-self-ep",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				ToSelf:  true,
				Message: "Deliver to self",
				Wake:    true,
			},
		})
		require.Equal(t, http.StatusCreated, agentSelfRec.Code, agentSelfRec.Body.String())
		var selfCreated WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(agentSelfRec.Body.Bytes(), &selfCreated))
		require.NotNil(t, selfCreated.Trigger)
		assert.Equal(t, f.agentA.ID, selfCreated.Trigger.Action.AgentID)
		assert.Equal(t, f.agentA.Slug, selfCreated.Trigger.Action.AgentName)

		storedEp, err := f.store.GetWebhookEndpoint(ctx, selfCreated.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DelegationPrincipalAgent, storedEp.OwnerPrincipalKind)
		assert.Equal(t, f.agentA.ID, storedEp.OwnerPrincipalID)

		storedTr, err := f.store.GetTrigger(ctx, selfCreated.TriggerID)
		require.NoError(t, err)
		assert.Equal(t, store.DelegationPrincipalAgent, storedTr.InitiatorPrincipalKind)
		assert.Equal(t, f.agentA.ID, storedTr.InitiatorPrincipalID)
	})

	t.Run("authority parity: UAT scopes and target message authorization match two-call path without partial writes", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		ctx := context.Background()
		projBoundary := TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID}

		// 1. UAT with webhook_endpoint:create ONLY (no trigger:create) succeeds without defaultTrigger, fails 403 with defaultTrigger.
		epOnlyUAT := scheduleTestUAT(t, f.ownerAuth, projBoundary, "webhook_endpoint:create")
		bareOK := f.doWebhookEndpoint(t, epOnlyUAT, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "uat-bare-ep"})
		require.Equal(t, http.StatusCreated, bareOK.Code, bareOK.Body.String())

		deniedNoTrCreate := f.doWebhookEndpoint(t, epOnlyUAT, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "uat-denied-no-tr-create",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentID: f.targetAgent.ID,
				Message: "hi",
			},
		})
		assert.Equal(t, http.StatusForbidden, deniedNoTrCreate.Code, deniedNoTrCreate.Body.String())
		_, err := f.store.GetWebhookEndpointByName(ctx, f.projectID, "uat-denied-no-tr-create")
		assert.ErrorIs(t, err, store.ErrNotFound)

		// 2. UAT missing webhook_endpoint:read fails 403 when defaultTrigger is requested, leaving no endpoint behind.
		noEpReadUAT := scheduleTestUAT(t, f.ownerAuth, projBoundary, "webhook_endpoint:create", "trigger:create", "agent:message")
		deniedNoEpRead := f.doWebhookEndpoint(t, noEpReadUAT, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "uat-denied-no-ep-read",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentID: f.targetAgent.ID,
				Message: "hi",
			},
		})
		assert.Equal(t, http.StatusForbidden, deniedNoEpRead.Code, deniedNoEpRead.Body.String())
		_, err = f.store.GetWebhookEndpointByName(ctx, f.projectID, "uat-denied-no-ep-read")
		assert.ErrorIs(t, err, store.ErrNotFound)

		// 3. UAT missing agent:message fails target authorization without creating the endpoint.
		noAgentMsgUAT := scheduleTestUAT(t, f.ownerAuth, projBoundary, "webhook_endpoint:create", "webhook_endpoint:read", "trigger:create")
		deniedNoMsg := f.doWebhookEndpoint(t, noAgentMsgUAT, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "uat-denied-no-msg",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentID: f.targetAgent.ID,
				Message: "hi",
			},
		})
		assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, deniedNoMsg.Code, deniedNoMsg.Body.String())
		_, err = f.store.GetWebhookEndpointByName(ctx, f.projectID, "uat-denied-no-msg")
		assert.ErrorIs(t, err, store.ErrNotFound)

		// 4. Full UAT scopes succeed and record bounded ceiling on the default trigger.
		fullUAT := scheduleTestUAT(t, f.ownerAuth, projBoundary, "webhook_endpoint:create", "webhook_endpoint:read", "trigger:create", "agent:message")
		fullOK := f.doWebhookEndpoint(t, fullUAT, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "uat-one-call-ok",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentID: f.targetAgent.ID,
				Message: "hi",
			},
		})
		require.Equal(t, http.StatusCreated, fullOK.Code, fullOK.Body.String())
		var uatCreated WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(fullOK.Body.Bytes(), &uatCreated))
		storedUATTr, err := f.store.GetTrigger(ctx, uatCreated.TriggerID)
		require.NoError(t, err)
		assert.Equal(t, store.EffectCeilingBounded, storedUATTr.AuthorityCeiling.Kind)
		assert.Equal(t, store.InitiatorCredentialKindUAT, storedUATTr.InitiatorCredentialKind)

		// 5. Missing target agent -> 404, no endpoint or secret created.
		missingTarget := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "missing-target-ep",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentName: "nonexistent-agent",
				Message:   "hi",
			},
		})
		assert.Equal(t, http.StatusNotFound, missingTarget.Code, missingTarget.Body.String())
		_, err = f.store.GetWebhookEndpointByName(ctx, f.projectID, "missing-target-ep")
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("atomic single-transaction rollback on trigger name collision and store fault", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, newFailCreateTriggerTxHookStore)
		f := setupTriggersTestFixtureOnServer(t, srv, s)
		ctx := context.Background()

		// Create an existing endpoint "other-ep" and a trigger named "taken-trigger-name" attached to it.
		otherEpRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "other-ep"})
		require.Equal(t, http.StatusCreated, otherEpRec.Code, otherEpRec.Body.String())
		var otherEp WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(otherEpRec.Body.Bytes(), &otherEp))

		existingTrRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "taken-trigger-name",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: otherEp.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "existing"},
		})
		require.Equal(t, http.StatusCreated, existingTrRec.Code, existingTrRec.Body.String())

		secretsBefore, err := f.store.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub, ScopeID: f.srv.hubID})
		require.NoError(t, err)

		// 1. Name collision on trigger -> 409 conflict naming trigger, and endpoint + secret roll back completely.
		collisionRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "taken-trigger-name",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentID: f.targetAgent.ID,
				Message: "new",
			},
		})
		require.Equal(t, http.StatusConflict, collisionRec.Code, collisionRec.Body.String())
		assert.Contains(t, collisionRec.Body.String(), "a trigger with this name already exists in this project")
		_, err = f.store.GetWebhookEndpointByName(ctx, f.projectID, "taken-trigger-name")
		assert.ErrorIs(t, err, store.ErrNotFound, "endpoint insert must roll back when default trigger creation fails")
		secretsAfterCollision, err := f.store.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub, ScopeID: f.srv.hubID})
		require.NoError(t, err)
		assert.Len(t, secretsAfterCollision, len(secretsBefore), "internal secret insert must roll back when default trigger creation fails")

		// 2. Store fault on CreateTrigger inside WithTx -> 500, and endpoint + secret + audit roll back completely.
		fault.Arm()
		faultRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "faulted-one-call",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentID: f.targetAgent.ID,
				Message: "new",
			},
		})
		assert.Equal(t, http.StatusInternalServerError, faultRec.Code, faultRec.Body.String())
		_, err = s.GetWebhookEndpointByName(ctx, f.projectID, "faulted-one-call")
		assert.ErrorIs(t, err, store.ErrNotFound, "endpoint insert must roll back on CreateTrigger store fault")
		secretsAfterFault, err := s.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub, ScopeID: f.srv.hubID})
		require.NoError(t, err)
		assert.Len(t, secretsAfterFault, len(secretsBefore), "internal secret insert must roll back on CreateTrigger store fault")
	})

	t.Run("stamps default trigger with the same fixture provenance as its endpoint", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		ctx := context.Background()

		ti := tiStoreFixture(t, f.store, f.owner.ID, time.Now().Add(time.Hour))
		rdOwner, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rdOwner.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      ti.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedBy:        f.owner.ID,
			CreatedAt:        time.Now(),
		})
		require.NoError(t, err)
		tiAuth := NewAuthenticatedUser(ti.ID, ti.Email, ti.DisplayName, store.UserRoleMember, "api")

		rec := f.doWebhookEndpoint(t, tiAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "fixture-one-call-hook",
			DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
				AgentID: f.targetAgent.ID,
				Message: "fixture provenance check",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var created WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		require.NotEmpty(t, created.ID)
		require.NotEmpty(t, created.TriggerID)

		storedEp, err := f.store.GetWebhookEndpoint(ctx, created.ID)
		require.NoError(t, err)
		storedTr, err := f.store.GetTrigger(ctx, created.TriggerID)
		require.NoError(t, err)

		assert.Equal(t, ti.ID, storedEp.Fixture.RootID)
		assert.Equal(t, f.owner.ID, storedEp.Fixture.IssuerID)
		assert.Equal(t, storedEp.Fixture, storedTr.Fixture, "default trigger must carry the same fixture provenance stamp as its endpoint")
	})

	t.Run("rejects empty, whitespace, targetless, and oversized defaultTrigger payloads without creating endpoint or secret", func(t *testing.T) {
		f := setupTriggersTestFixture(t)
		ctx := context.Background()

		secretsBefore, err := f.store.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub, ScopeID: f.srv.hubID})
		require.NoError(t, err)

		cases := []struct {
			name    string
			req     CreateWebhookEndpointRequest
			wantMsg string
		}{
			{
				name: "empty message",
				req: CreateWebhookEndpointRequest{
					Name: "bad-empty-msg",
					DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
						AgentID: f.targetAgent.ID,
						Message: "",
					},
				},
				wantMsg: "action.message is required for message actions",
			},
			{
				name: "whitespace-only message",
				req: CreateWebhookEndpointRequest{
					Name: "bad-ws-msg",
					DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
						AgentID: f.targetAgent.ID,
						Message: "   \t\n  ",
					},
				},
				wantMsg: "action.message is required for message actions",
			},
			{
				name: "missing target",
				req: CreateWebhookEndpointRequest{
					Name: "bad-no-target",
					DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
						Message: "hello",
					},
				},
				wantMsg: "action.agentId or action.agentName is required for message actions",
			},
			{
				name: "oversized message (>16 KiB)",
				req: CreateWebhookEndpointRequest{
					Name: "bad-big-msg",
					DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
						AgentID: f.targetAgent.ID,
						Message: strings.Repeat("m", maxTriggerActionMessageBytes+1),
					},
				},
				wantMsg: "action.message exceeds maximum length of 16384 bytes",
			},
		}

		for _, tc := range cases {
			rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, tc.req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", tc.name, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tc.wantMsg, tc.name)
			_, err := f.store.GetWebhookEndpointByName(ctx, f.projectID, tc.req.Name)
			assert.ErrorIs(t, err, store.ErrNotFound, "%s must not create an endpoint", tc.name)
		}

		// Oversized request body (>64 KiB) returns 413 Payload Too Large.
		overBody := []byte(`{"name":"bad-big-body","defaultTrigger":{"agentId":"` + f.targetAgent.ID + `","message":"` + strings.Repeat("b", maxTriggerRequestBodyBytes) + `"}}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/webhook-endpoints", bytes.NewReader(overBody))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(), f.ownerAuth))
		overRec := httptest.NewRecorder()
		f.srv.handleWebhookEndpoints(overRec, req, f.projectID, "")
		assert.Equal(t, http.StatusRequestEntityTooLarge, overRec.Code, overRec.Body.String())

		secretsAfter, err := f.store.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub, ScopeID: f.srv.hubID})
		require.NoError(t, err)
		assert.Len(t, secretsAfter, len(secretsBefore), "rejected defaultTrigger requests must not persist webhook secrets")
	})
}

func TestListTriggers_ScopeCapabilities(t *testing.T) {
	f := setupTriggersTestFixture(t)

	// Project member holds trigger.list and trigger.create.
	recMember := f.doTrigger(t, f.memberAuth, "", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recMember.Code, recMember.Body.String())
	var memberResp ListTriggersResponse
	require.NoError(t, json.Unmarshal(recMember.Body.Bytes(), &memberResp))
	require.NotNil(t, memberResp.Capabilities)
	assert.Contains(t, memberResp.Capabilities.Actions, "list")
	assert.Contains(t, memberResp.Capabilities.Actions, "create")

	// Scoped UAT with trigger:list only (no trigger:create) omits "create".
	projBoundary := TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID}
	listOnlyUAT := scheduleTestUAT(t, f.ownerAuth, projBoundary, "trigger:list")
	recListOnly := f.doTrigger(t, listOnlyUAT, "", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recListOnly.Code, recListOnly.Body.String())
	var listOnlyResp ListTriggersResponse
	require.NoError(t, json.Unmarshal(recListOnly.Body.Bytes(), &listOnlyResp))
	require.NotNil(t, listOnlyResp.Capabilities)
	assert.Contains(t, listOnlyResp.Capabilities.Actions, "list")
	assert.NotContains(t, listOnlyResp.Capabilities.Actions, "create")

	// Project viewer lacks trigger.list -> 403.
	recViewer := f.doTrigger(t, f.viewerAuth, "", http.MethodGet, nil)
	assert.Equal(t, http.StatusForbidden, recViewer.Code)
}

func TestTriggersAuthoring_UnsupportedDialectReturns400Never500(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setExperimentDefaultForTest(t, f.srv, experiments.SystemOne, false)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "dialect-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code)
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// Create with unknown ("rego") and experiment-off ("system_one") dialects on match and subject,
	// with both empty and non-empty expr -> always 400 ErrCodeInvalidRule, never 500.
	for i, tc := range []struct {
		slot       string
		dialect    string
		expr       string
		wantReason string
	}{
		{"match", "rego", "", ruleengine.ReasonDialectNotAllowed},
		{"match", "rego", "true", ruleengine.ReasonDialectNotAllowed},
		{"match", "system_one", "check deploy", ruleengine.ReasonUnknownDialect},
		{"subject", "rego", "", ruleengine.ReasonDialectNotAllowed},
		{"subject", "system_one", "derive subject", ruleengine.ReasonUnknownDialect},
	} {
		req := CreateTriggerRequest{
			Name:   fmt.Sprintf("bad-dialect-%d", i),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		}
		if tc.slot == "match" {
			req.Match = &TriggerMatchSpec{Dialect: tc.dialect, Expr: tc.expr}
		} else {
			req.Subject = &TriggerSubjectSpec{Dialect: tc.dialect, Expr: tc.expr}
		}
		rec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "case %d (%+v): %s", i, tc, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, ErrCodeInvalidRule, eb.Code)
		assert.Equal(t, tc.slot, eb.Details["field"])
		assert.Equal(t, tc.dialect, eb.Details["dialect"])
		assert.Equal(t, "trigger", eb.Details["consumer"])
		assert.Equal(t, tc.wantReason, eb.Details["reason"])
		assert.Contains(t, eb.Message, tc.wantReason)
	}

	// PATCH into unsupported dialect -> 400 ErrCodeInvalidRule with ReasonDialectNotAllowed.
	okRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "dialect-patch-base",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, okRec.Code)
	var okTr TriggerResponse
	require.NoError(t, json.Unmarshal(okRec.Body.Bytes(), &okTr))

	regoDialect := "rego"
	patchRec := f.doTrigger(t, f.ownerAuth, okTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Dialect: &regoDialect},
	})
	require.Equal(t, http.StatusBadRequest, patchRec.Code, patchRec.Body.String())
	patchErr := decodeTriggerRuleError(t, patchRec)
	assert.Equal(t, ErrCodeInvalidRule, patchErr.Code)
	assert.Equal(t, ruleengine.ReasonDialectNotAllowed, patchErr.Details["reason"])

	// Resume on a stored paused trigger with a disallowed/disabled dialect or broken rule -> 400 (never 500), stays paused.
	now := time.Now().UTC()
	pausedBadDialectID := api.NewUUID()
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:             pausedBadDialectID,
		ProjectID:      f.projectID,
		Name:           "stored-bad-dialect",
		Status:         store.TriggerStatusPaused,
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       ep.ID,
		MatchTypes:     []string{"webhook.received"},
		MatchDialect:   "system_one",
		MatchRule:      "admit event",
		ActionType:     "message",
		ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","message":"hi"}`,
		SubjectDialect: "cel",
		SubjectMode:    store.TriggerSubjectModeNew,
		CreatedBy:      f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}))
	resumeBadDialect := f.doTrigger(t, f.ownerAuth, pausedBadDialectID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusBadRequest, resumeBadDialect.Code, resumeBadDialect.Body.String())
	resumeErr := decodeTriggerRuleError(t, resumeBadDialect)
	assert.Equal(t, ErrCodeInvalidRule, resumeErr.Code)
	assert.Equal(t, "system_one", resumeErr.Details["dialect"])
	assert.Equal(t, ruleengine.ReasonUnknownDialect, resumeErr.Details["reason"])

	stillPaused, err := f.store.GetTrigger(ctx, pausedBadDialectID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, stillPaused.Status)

	// Ungranted consumer on a bare rule engine -> 400 ErrCodeInvalidRule with ReasonConsumerNotRegistered (never 500).
	bareEng, _, err := newRuleEngine()
	require.NoError(t, err)
	origRules, origTriggerRules := f.srv.rules, f.srv.triggerRules
	f.srv.rules = bareEng
	f.srv.triggerRules = nil
	t.Cleanup(func() {
		f.srv.rules = origRules
		f.srv.triggerRules = origTriggerRules
	})
	ungrantedRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "ungranted-consumer",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Expr: "true"},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, ungrantedRec.Code, ungrantedRec.Body.String())
	ungrantedErr := decodeTriggerRuleError(t, ungrantedRec)
	assert.Equal(t, ErrCodeInvalidRule, ungrantedErr.Code)
	assert.Equal(t, ruleengine.ReasonConsumerNotRegistered, ungrantedErr.Details["reason"])
	assert.Contains(t, ungrantedErr.Message, ruleengine.ReasonConsumerNotRegistered)
	f.srv.rules = origRules
	f.srv.triggerRules = origTriggerRules
}

func TestTriggersAuthoring_MatchRulesCompileAllFailingElementsAndCaps(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "compile-all-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code)
	setExperimentDefaultForTest(t, f.srv, experiments.SystemOne, false)
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	mixedBadRules := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},                             // element 1: valid
		{Dialect: "cel", Expr: "true &&\nstring(event.subject)"},                               // element 2: non-bool type error on multiline expr
		{Dialect: "system_one", Expr: "Does this PR touch authentication?"},                    // element 3: ungranted dialect -> dialect_not_allowed
		{Dialect: "cel", Expr: "event.type == \"a\u202eb\""},                                   // element 4: bidi format character
		{Dialect: "Bad-Dialect", Expr: "true"},                                                 // element 5: invalid dialect identifier
		{Dialect: "cel", Expr: `"` + strings.Repeat("x", triggerrule.MaxMatchRuleBytes) + `"`}, // element 6: > 4096 bytes
	}

	assertAllElementsReported := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		eb := decodeTriggerRuleError(t, rec)
		assert.Equal(t, ErrCodeInvalidRule, eb.Code)
		assert.Equal(t, "match", eb.Details["field"])
		assert.Contains(t, eb.Message, "[element 2]")
		assert.Contains(t, eb.Message, "[element 3]")
		assert.NotContains(t, eb.Message, "[element 0]")

		rawElems, ok := eb.Details["elements"].([]any)
		require.True(t, ok, "details.elements must be a JSON array: %v", eb.Details)
		require.Len(t, rawElems, 5, "all 5 failing elements (1-based indices 2..6) must be reported together")

		e1 := rawElems[0].(map[string]any)
		assert.Equal(t, float64(2), e1["element"])
		assert.Equal(t, "type", e1["category"])
		assert.NotEmpty(t, e1["message"])
		assert.GreaterOrEqual(t, e1["line"].(float64), float64(1))
		assert.GreaterOrEqual(t, e1["column"].(float64), float64(1))

		e2 := rawElems[1].(map[string]any)
		assert.Equal(t, float64(3), e2["element"])
		assert.Equal(t, "system_one", e2["dialect"])
		assert.Equal(t, ruleengine.ReasonUnknownDialect, e2["reason"])

		e3 := rawElems[2].(map[string]any)
		assert.Equal(t, float64(4), e3["element"])
		assert.Equal(t, "control_characters", e3["category"])
		assert.Contains(t, e3["message"], "control or format characters")

		e4 := rawElems[3].(map[string]any)
		assert.Equal(t, float64(5), e4["element"])
		assert.Equal(t, "dialect", e4["category"])

		e5 := rawElems[4].(map[string]any)
		assert.Equal(t, float64(6), e5["element"])
		assert.Equal(t, "size", e5["category"])
	}

	// 1. Create reports ALL failing elements in one 400 invalid_rule response.
	badCreateRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "all-bad-create",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: mixedBadRules},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	assertAllElementsReported(t, badCreateRec)

	// 2. PATCH reports ALL failing elements and leaves stored trigger untouched.
	eightValid := make([]TriggerMatchRuleSpec, triggerrule.MaxMatchRules)
	for i := range eightValid {
		eightValid[i] = TriggerMatchRuleSpec{
			Dialect: "cel",
			Expr:    fmt.Sprintf(`event.attributes["k%d"] != "drop"`, i),
		}
	}
	okEightRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "eight-rules-ok",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: eightValid},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, okEightRec.Code, okEightRec.Body.String())
	var okEightTr TriggerResponse
	require.NoError(t, json.Unmarshal(okEightRec.Body.Bytes(), &okEightTr))
	assert.Len(t, okEightTr.Match.Rules, triggerrule.MaxMatchRules)

	badPatchRec := f.doTrigger(t, f.ownerAuth, okEightTr.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &mixedBadRules},
	})
	assertAllElementsReported(t, badPatchRec)

	// 3. Resume on a paused trigger with multiple failing stored elements reports ALL failing elements.
	pausedBadID := api.NewUUID()
	now := time.Now().UTC()
	storedBadRules := make([]store.TriggerMatchRule, len(mixedBadRules))
	for i, r := range mixedBadRules {
		storedBadRules[i] = store.TriggerMatchRule{Dialect: r.Dialect, Expr: r.Expr}
	}
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:            pausedBadID,
		ProjectID:     f.projectID,
		Name:          "paused-multi-bad",
		Status:        store.TriggerStatusPaused,
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      ep.ID,
		MatchTypes:    []string{"webhook.received"},
		MatchRules:    storedBadRules,
		ActionType:    "message",
		ActionPayload: `{"agentId":"` + f.targetAgent.ID + `","message":"hi"}`,
		SubjectMode:   store.TriggerSubjectModeNew,
		CreatedBy:     f.owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    f.owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}))
	assertAllElementsReported(t, f.doTrigger(t, f.ownerAuth, pausedBadID+"/resume", http.MethodPost, nil))

	// 4. Nine elements -> 400 invalid_rule with category == "size".
	nineRules := make([]TriggerMatchRuleSpec, triggerrule.MaxMatchRules+1)
	for i := range nineRules {
		nineRules[i] = TriggerMatchRuleSpec{Dialect: "cel", Expr: "true"}
	}
	nineRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "nine-rules-bad",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: nineRules},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, nineRec.Code, nineRec.Body.String())
	nineErr := decodeTriggerRuleError(t, nineRec)
	assert.Equal(t, ErrCodeInvalidRule, nineErr.Code)
	assert.Equal(t, "size", nineErr.Details["category"])
	assert.Equal(t, float64(triggerrule.MaxMatchRules+1), nineErr.Details["count"])

	// 5. Encoded JSON list > 16 KiB across <= 8 valid <= 4096-byte elements -> 400 invalid_rule {category: "size"}.
	bigValidExpr := fmt.Sprintf(`event.subject != "%s"`, strings.Repeat("z", 3600))
	require.LessOrEqual(t, len(bigValidExpr), triggerrule.MaxMatchRuleBytes)
	fiveBigRules := make([]TriggerMatchRuleSpec, 5)
	for i := range fiveBigRules {
		fiveBigRules[i] = TriggerMatchRuleSpec{Dialect: "cel", Expr: bigValidExpr}
	}
	over16KiBRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "over-16kib-rules",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Rules: fiveBigRules},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, over16KiBRec.Code, over16KiBRec.Body.String())
	over16Err := decodeTriggerRuleError(t, over16KiBRec)
	assert.Equal(t, ErrCodeInvalidRule, over16Err.Code)
	assert.Equal(t, "size", over16Err.Details["category"])
}

func TestTriggerDialects_ReasonsAndClosedShape(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// 1. Default hub configuration: cel is granted/admitted; system_one is granted
	//    to consumer "trigger" (T2) with hub.system_one ON by default and empty
	//    project allowlist -> no_usable_instance.
	rec := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	caps := assertClosedTriggerDialectShape(t, rec.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNoUsableInstance},
	}, caps)

	// 1b. Ungranted dialect on consumer "trigger" -> not_granted.
	origRules := f.srv.rules
	ungrantedEng, _, engErr := newRuleEngine()
	require.NoError(t, engErr)
	require.NoError(t, ungrantedEng.Register(systemone.NewDialect(systemone.DialectConfig{})))
	require.NoError(t, ungrantedEng.AllowConsumerDialects(triggerrule.ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))
	f.srv.rules = ungrantedEng
	recNotGranted := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	f.srv.rules = origRules
	require.Equal(t, http.StatusOK, recNotGranted.Code, recNotGranted.Body.String())
	capsNotGranted := assertClosedTriggerDialectShape(t, recNotGranted.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNotGranted},
	}, capsNotGranted)

	// Seed an enabled and a disabled System One instance in the store.
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       uuid.NewString(),
		Name:     "s1-enabled",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "systemone.instance.enabled"},
		Enabled:  true,
	}))
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       uuid.NewString(),
		Name:     "s1-disabled",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "systemone.instance.disabled"},
		Enabled:  false,
	}))

	// Grant system_one (with IO) to consumer "trigger" and allowlist the enabled instance.
	require.NoError(t, f.srv.rules.AllowConsumerDialects(
		triggerrule.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	))
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-enabled"})
	require.NoError(t, err)

	// 2. Granted + usable instance present, but hub.system_one experiment OFF -> experiment_off.
	setExperimentDefaultForTest(t, f.srv, experiments.SystemOne, false)
	recExpOff := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recExpOff.Code, recExpOff.Body.String())
	capsExpOff := assertClosedTriggerDialectShape(t, recExpOff.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonExperimentOff},
	}, capsExpOff)

	// 3. Granted + hub.system_one ON + empty project allowlist -> no_usable_instance.
	setExperimentDefaultForTest(t, f.srv, experiments.SystemOne, true)
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{})
	require.NoError(t, err)
	recNoInst := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recNoInst.Code, recNoInst.Body.String())
	capsNoInst := assertClosedTriggerDialectShape(t, recNoInst.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNoUsableInstance},
	}, capsNoInst)

	// 4. Granted + hub.system_one ON + only disabled instance allowlisted -> no_usable_instance.
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-disabled"})
	require.NoError(t, err)
	recDisabledInst := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recDisabledInst.Code, recDisabledInst.Body.String())
	capsDisabledInst := assertClosedTriggerDialectShape(t, recDisabledInst.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNoUsableInstance},
	}, capsDisabledInst)

	// 5. Granted + hub.system_one ON + enabled instance allowlisted -> admitted: true (no reason).
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-disabled", "s1-enabled"})
	require.NoError(t, err)
	recAdmitted := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recAdmitted.Code, recAdmitted.Body.String())
	capsAdmitted := assertClosedTriggerDialectShape(t, recAdmitted.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: true},
	}, capsAdmitted)
}

type fakeUnpublishedTriggerDialect struct {
	name string
}

func (d fakeUnpublishedTriggerDialect) Name() string { return d.name }

func (d fakeUnpublishedTriggerDialect) Compile(_ context.Context, rule string, kind ruleengine.Kind, env ruleengine.EnvironmentRef) (ruleengine.Compiled, error) {
	return ruleengine.NewCompiled(env.Name, d.name, kind, rule), nil
}

func (d fakeUnpublishedTriggerDialect) Evaluate(_ context.Context, _ ruleengine.Compiled, _ ruleengine.Input, _ ruleengine.Budget) (ruleengine.Decision, error) {
	return ruleengine.Decision{Kind: ruleengine.KindFilter, Bool: true}, nil
}

func (d fakeUnpublishedTriggerDialect) Declares() ruleengine.Capabilities {
	return ruleengine.Capabilities{MaxEvalTime: time.Second}
}

func TestTriggerDialects_OmitsUnpublishedRegisteredDialects(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	const (
		syntheticDialect   = "system_one_synthetic"
		unpublishedDialect = "test_unpublished_dialect"
	)
	require.NoError(t, f.srv.rules.Register(fakeUnpublishedTriggerDialect{name: unpublishedDialect}))
	require.NoError(t, f.srv.rules.AllowConsumerDialects(
		"test_unpublished_consumer",
		ruleengine.Grant(unpublishedDialect),
	))
	require.Contains(t, f.srv.rules.Dialects(), syntheticDialect)
	require.Contains(t, f.srv.rules.Dialects(), unpublishedDialect)

	// Default hub state: both unpublished dialects are omitted; published set reports cel admitted, system_one no_usable_instance (T2, hub.system_one ON by default with empty allowlist).
	rec := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), syntheticDialect)
	assert.NotContains(t, rec.Body.String(), unpublishedDialect)
	caps := assertClosedTriggerDialectShape(t, rec.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: false, Reason: TriggerDialectReasonNoUsableInstance},
	}, caps)

	// Admitted system_one state: both unpublished dialects remain omitted; cel and system_one are both admitted.
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       uuid.NewString(),
		Name:     "s1-enabled",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "systemone.instance.enabled"},
		Enabled:  true,
	}))
	require.NoError(t, f.srv.rules.AllowConsumerDialects(
		triggerrule.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	))
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"s1-enabled"})
	require.NoError(t, err)
	setExperimentDefaultForTest(t, f.srv, experiments.SystemOne, true)

	recAdmitted := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, recAdmitted.Code, recAdmitted.Body.String())
	assert.NotContains(t, recAdmitted.Body.String(), syntheticDialect)
	assert.NotContains(t, recAdmitted.Body.String(), unpublishedDialect)
	capsAdmitted := assertClosedTriggerDialectShape(t, recAdmitted.Body.Bytes())
	assert.Equal(t, []TriggerDialectCapability{
		{Dialect: ruleengine.DialectCEL, Admitted: true},
		{Dialect: systemone.DialectName, Admitted: true},
	}, capsAdmitted)
}
