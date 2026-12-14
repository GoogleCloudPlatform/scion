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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestWebhookEndpointTestSend_AuthzMatrix(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// Create three endpoints:
	// 1) owner-created unbound endpoint (allowProjectAgents=false)
	// 2) owner-created endpoint bound to agentA
	// 3) owner-created endpoint with allowProjectAgents=true
	// 4) agentA-owned endpoint (--to-self)
	createEp := func(auth Identity, req CreateWebhookEndpointRequest) WebhookEndpointCreatedResponse {
		rec := f.doWebhookEndpoint(t, auth, "", http.MethodPost, req)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		return created
	}

	epUnbound := createEp(f.ownerAuth, CreateWebhookEndpointRequest{Name: "ts-unbound"})
	epBoundA := createEp(f.ownerAuth, CreateWebhookEndpointRequest{
		Name:          "ts-bound-a",
		BoundAgentID:  f.agentA.ID,
		BoundLifetime: store.WebhookBoundLifetimePersistent,
	})
	epAllowProj := createEp(f.ownerAuth, CreateWebhookEndpointRequest{
		Name:               "ts-allow-proj",
		AllowProjectAgents: true,
	})
	epOwnedByA := createEp(f.agentAAuth, CreateWebhookEndpointRequest{Name: "ts-owned-a"})

	confirmBody := triggerhandlers.TestSendWebhookEndpointRequest{Confirm: true}

	// Users: owner, admin, member -> 202; viewer -> 403.
	for _, tc := range []struct {
		name string
		auth Identity
		want int
	}{
		{"owner", f.ownerAuth, http.StatusAccepted},
		{"admin", f.adminAuth, http.StatusAccepted},
		{"member", f.memberAuth, http.StatusAccepted},
		{"viewer", f.viewerAuth, http.StatusForbidden},
	} {
		t.Run("user_"+tc.name, func(t *testing.T) {
			rec := f.doWebhookEndpoint(t, tc.auth, epUnbound.ID+"/test-send", http.MethodPost, confirmBody)
			assert.Equal(t, tc.want, rec.Code, rec.Body.String())
		})
	}

	// Cross-project endpoint lookup -> 404.
	t.Run("cross_project_404", func(t *testing.T) {
		req := authoredRequest(t, f.ownerAuth, http.MethodPost,
			"/api/v1/projects/"+f.otherProjID+"/webhook-endpoints/"+epUnbound.ID+"/test-send", confirmBody)
		rec := httptest.NewRecorder()
		f.srv.handleWebhookEndpoints(rec, req, f.otherProjID, epUnbound.ID+"/test-send")
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	// UAT scope matrix: webhook_endpoint:send required + matching project boundary.
	t.Run("uat_scope_and_boundary", func(t *testing.T) {
		uatNoSend := mintTestUserUAT(t, f.srv, f.store, f.member, f.projectID, []string{"webhook_endpoint:read"})
		rec := doRequestWithToken(t, f.srv, uatNoSend, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/webhook-endpoints/"+epUnbound.ID+"/test-send", confirmBody)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		uatWrongProj := mintTestUserUAT(t, f.srv, f.store, f.owner, f.otherProjID, []string{"webhook_endpoint:send"})
		rec = doRequestWithToken(t, f.srv, uatWrongProj, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/webhook-endpoints/"+epUnbound.ID+"/test-send", confirmBody)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		uatSend := mintTestUserUAT(t, f.srv, f.store, f.member, f.projectID, []string{"webhook_endpoint:send"})
		rec = doRequestWithToken(t, f.srv, uatSend, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/webhook-endpoints/"+epUnbound.ID+"/test-send", confirmBody)
		assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	})

	// Agent matrix (R3: unauthorized same-project agent -> 403 ActionSend parity).
	t.Run("agent_matrix", func(t *testing.T) {
		// Owner agent -> 202.
		rec := f.doWebhookEndpoint(t, f.agentAAuth, epOwnedByA.ID+"/test-send", http.MethodPost, confirmBody)
		assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		// Bound agent -> 202.
		rec = f.doWebhookEndpoint(t, f.agentAAuth, epBoundA.ID+"/test-send", http.MethodPost, confirmBody)
		assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		// Same-project agent when allowProjectAgents=true -> 202.
		rec = f.doWebhookEndpoint(t, f.agentBAuth, epAllowProj.ID+"/test-send", http.MethodPost, confirmBody)
		assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		// Unauthorized same-project agent -> 403 (R3 ActionSend parity).
		rec = f.doWebhookEndpoint(t, f.agentBAuth, epUnbound.ID+"/test-send", http.MethodPost, confirmBody)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		rec = f.doWebhookEndpoint(t, f.agentBAuth, epBoundA.ID+"/test-send", http.MethodPost, confirmBody)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Agent without ScopeAgentNotify (readonly) -> 403.
		roAuth := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: f.agentA.ID},
			ProjectID: f.projectID,
			Scopes:    []AgentTokenScope{ScopeProjectRead},
		}}
		rec = f.doWebhookEndpoint(t, roAuth, epOwnedByA.ID+"/test-send", http.MethodPost, confirmBody)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Cross-project agent -> 403.
		otherAgent := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "other-proj-agent",
			Name:      "other-proj-agent",
			ProjectID: f.otherProjID,
			Phase:     "running",
		}
		require.NoError(t, f.store.CreateAgent(ctx, otherAgent))
		otherAuth := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: otherAgent.ID},
			ProjectID: f.otherProjID,
			Scopes:    []AgentTokenScope{ScopeProjectRead, ScopeAgentNotify},
		}}
		rec = f.doWebhookEndpoint(t, otherAuth, epAllowProj.ID+"/test-send", http.MethodPost, confirmBody)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
}

func TestWebhookEndpointTestSend_EndToEnd_AllModes(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// Create endpoints for all four modes.
	createEp := func(req CreateWebhookEndpointRequest) WebhookEndpointCreatedResponse {
		rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, req)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		return created
	}

	epScion := createEp(CreateWebhookEndpointRequest{Name: "e2e-scion", SignatureMode: store.WebhookSignatureModeScionV1})
	epGitHub := createEp(CreateWebhookEndpointRequest{Name: "e2e-github", SignatureMode: store.WebhookSignatureModeGitHubV1})
	epStripe := createEp(CreateWebhookEndpointRequest{Name: "e2e-stripe", SignatureMode: store.WebhookSignatureModeStripeV1})
	epHubTok := createEp(CreateWebhookEndpointRequest{Name: "e2e-hubtok", AuthMode: store.WebhookAuthModeHubToken})
	epTight := createEp(CreateWebhookEndpointRequest{
		Name:          "e2e-tight",
		SignatureMode: store.WebhookSignatureModeScionV1,
		RateLimit:     &WebhookEndpointRateLimitSpec{PerSecond: 1, Burst: 1},
	})

	// Missing confirm:true -> 400 confirmation_required.
	t.Run("confirm_required", func(t *testing.T) {
		rec := f.doWebhookEndpoint(t, f.ownerAuth, epScion.ID+"/test-send", http.MethodPost,
			triggerhandlers.TestSendWebhookEndpointRequest{Confirm: false})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "confirmation_required")
	})

	// Disabled endpoint -> 409 endpoint_disabled.
	t.Run("disabled_endpoint_409", func(t *testing.T) {
		epDis := createEp(CreateWebhookEndpointRequest{Name: "e2e-disabled"})
		disabled := store.WebhookEndpointStatusDisabled
		patchRec := f.doWebhookEndpoint(t, f.ownerAuth, epDis.ID, http.MethodPatch, UpdateWebhookEndpointRequest{Status: &disabled})
		require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

		rec := f.doWebhookEndpoint(t, f.ownerAuth, epDis.ID+"/test-send", http.MethodPost,
			triggerhandlers.TestSendWebhookEndpointRequest{Confirm: true})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "endpoint_disabled")
	})

	// Create a real message trigger on epScion so we verify a real fire row
	// is created and surfaces test:true in GET /trigger-fires & /triggers/{id}/history.
	trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "e2e-test-send-rule",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epScion.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: f.targetAgent.ID,
			Message: "test send received",
		},
	})
	require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
	var trResp TriggerResponse
	require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &trResp))

	// Test all four modes through the HTTP endpoint.
	for _, tc := range []struct {
		name   string
		ep     WebhookEndpointCreatedResponse
		secret string
	}{
		{"scion_v1", epScion, epScion.Secret},
		{"github_v1", epGitHub, epGitHub.Secret},
		{"stripe_v1", epStripe, epStripe.Secret},
		{"hub_token", epHubTok, ""},
	} {
		t.Run("mode_"+tc.name, func(t *testing.T) {
			rec := f.doWebhookEndpoint(t, f.ownerAuth, tc.ep.ID+"/test-send", http.MethodPost,
				triggerhandlers.TestSendWebhookEndpointRequest{Confirm: true})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

			if tc.secret != "" {
				assert.NotContains(t, rec.Body.String(), tc.secret, "signing secret must never appear in response")
			}

			var accepted trigger.IngressAcceptedResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &accepted))
			assert.Equal(t, trigger.IngressStatusQueued, accepted.Status)
			require.NotEmpty(t, accepted.EventID)

			// GET /trigger-events/{id} shows attributes.test="true", test_by, remote_ip="internal".
			evRec := f.doTriggerEvents(t, f.ownerAuth, accepted.EventID, http.MethodGet, nil)
			require.Equal(t, http.StatusOK, evRec.Code, evRec.Body.String())
			if tc.secret != "" {
				assert.NotContains(t, evRec.Body.String(), tc.secret, "signing secret must never appear in stored event")
			}
			var detail TriggerEventDetailResponse
			require.NoError(t, json.Unmarshal(evRec.Body.Bytes(), &detail))
			assert.Equal(t, "true", detail.Attributes[trigger.WebhookAttrTest])
			assert.Equal(t, "user:"+f.owner.ID, detail.Attributes[trigger.WebhookAttrTestBy])
			assert.Equal(t, "internal", detail.Attributes[trigger.WebhookAttrRemoteIP])
			assert.True(t, strings.HasPrefix(detail.Attributes[trigger.WebhookAttrDelivery], "test-"))
		})
	}

	// Verify real fire execution and test:true hydration on both
	// GET /trigger-fires and GET /triggers/{id}/history (R8).
	t.Run("real_fire_and_test_badge_hydration", func(t *testing.T) {
		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Store:   f.store,
			Core:    serverTriggerCore{srv: f.srv},
			Rules:   f.srv.TriggerRules(),
			Metrics: serverTriggerMetrics{srv: f.srv},
		})
		require.NoError(t, err)
		dqStore := f.store.(store.DurableQueueStore)
		now := time.Now().UTC()
		rows, err := dqStore.ClaimDurableItems(ctx, trigger.EventQueueKind, "test-send-owner", now, now.Add(time.Minute), 20, 0)
		require.NoError(t, err)
		require.NotEmpty(t, rows, "expected queued trigger event(s) from test-send")
		for _, r := range rows {
			res := disp.HandleItem(ctx, durablequeue.Item{
				Seq:       r.Seq,
				Kind:      r.Kind,
				DedupKey:  r.DedupKey,
				ProjectID: r.ProjectID,
				Payload:   []byte(r.Payload),
				Attempts:  r.Attempts,
			}, nil)
			require.True(t, res.Done, "dispatcher HandleItem err=%v", res.Err)
			ok, cErr := dqStore.CompleteDurableItem(ctx, r.Seq, "test-send-owner")
			require.NoError(t, cErr)
			require.True(t, ok)
		}

		firesRec := f.doTriggerFires(t, f.ownerAuth, "?triggerId="+trResp.ID, http.MethodGet, nil)
		require.Equal(t, http.StatusOK, firesRec.Code, firesRec.Body.String())
		var firesResp ListTriggerFiresResponse
		require.NoError(t, json.Unmarshal(firesRec.Body.Bytes(), &firesResp))
		require.NotEmpty(t, firesResp.Fires, "expected real fire row from test-send event")
		assert.True(t, firesResp.Fires[0].Test, "fire response must carry test=true for a test-send event")

		histRec := f.doTrigger(t, f.ownerAuth, trResp.ID+"/history", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
		var histResp ListTriggerFiresResponse
		require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &histResp))
		require.NotEmpty(t, histResp.Fires)
		assert.True(t, histResp.Fires[0].Test, "trigger history must carry test=true for a test-send event")
	})

	// Per-endpoint rate limit is charged (burst=1 -> 1st 202, 2nd 429).
	t.Run("per_endpoint_rate_limit", func(t *testing.T) {
		rec1 := f.doWebhookEndpoint(t, f.ownerAuth, epTight.ID+"/test-send", http.MethodPost,
			triggerhandlers.TestSendWebhookEndpointRequest{Confirm: true})
		assert.Equal(t, http.StatusAccepted, rec1.Code, rec1.Body.String())

		rec2 := f.doWebhookEndpoint(t, f.ownerAuth, epTight.ID+"/test-send", http.MethodPost,
			triggerhandlers.TestSendWebhookEndpointRequest{Confirm: true})
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	})
	_ = ctx
}

func TestWebhookEndpointTestSend_ExperimentDisabled404(t *testing.T) {
	f := setupTriggersTestFixture(t)
	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "exp-off-hook"})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	enableTriggersExperimentForTest(t, f.srv, false)
	rec := f.doWebhookEndpoint(t, f.ownerAuth, ep.ID+"/test-send", http.MethodPost,
		triggerhandlers.TestSendWebhookEndpointRequest{Confirm: true})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}
