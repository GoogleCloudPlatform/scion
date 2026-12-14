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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestTriggerNoMatchTrace_WebhookE2E exercises the vertical slice end-to-end
// (ptone/scion#9780 P1): webhook event → Dispatcher.HandleItem → stored
// no_match_summary → GET /api/v1/projects/{id}/trigger-events/{eventId} for
// both user and agent callers, and flag-off suppression.
func TestTriggerNoMatchTrace_WebhookE2E(t *testing.T) {
	ctx := context.Background()
	f := setupTriggersTestFixture(t)

	// Enable hub.trigger_no_match_trace alongside hub.triggers.
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: true,
	})

	// Create a webhook endpoint owned by the calling agent so both owner and agent can read its events.
	epRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "e2e-no-match-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// Trigger 1 (held by agentA): types match, CEL where fails.
	trAgentRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "CANARY_AGENT_TR_NAME",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types:   []string{"webhook.received"},
			Dialect: store.TriggerDialectCEL,
			Expr:    `event.payload.env == "prod"`,
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, trAgentRec.Code, trAgentRec.Body.String())
	var trAgent TriggerResponse
	require.NoError(t, json.Unmarshal(trAgentRec.Body.Bytes(), &trAgent))

	// Trigger 2 (held by owner, targeting agentB): types mismatch.
	trOwnerRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "CANARY_OWNER_TR_NAME",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"deploy.finished"},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentB.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, trOwnerRec.Code, trOwnerRec.Body.String())
	var trOwner TriggerResponse
	require.NoError(t, json.Unmarshal(trOwnerRec.Body.Bytes(), &trOwner))

	disp, err := f.srv.newTriggerDispatcher(nil)
	require.NoError(t, err)

	now := time.Now().UTC()
	evID := api.NewUUID()
	require.NoError(t, f.store.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "webhook.received",
		Subject:    "webhook:" + ep.ID,
		DedupKey:   "e2e-deliv-1",
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"endpoint_name": ep.Name},
		Payload:    `{"env":"CANARY_PAYLOAD_ENV"}`,
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))
	qp, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
	require.NoError(t, err)
	res := disp.HandleItem(ctx, durablequeue.Item{
		Kind:     trigger.EventQueueKind,
		DedupKey: evID,
		Payload:  qp,
	}, nil)
	require.NoError(t, res.Err)
	require.True(t, res.Done)

	// No-match total counter incremented for webhook; sampled remained 0.
	snap := f.srv.TriggerSnapshotMetrics().GetSnapshot()
	assert.Equal(t, int64(1), snap.NoMatchEvents[store.TriggerSourceKindWebhook])
	assert.Equal(t, int64(0), snap.NoMatchSampled[store.TriggerSourceKindWebhook])

	// 1. User sees both candidates, ordered element_false before types, content-free.
	userRec := f.doTriggerEvents(t, f.ownerAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, userRec.Code, userRec.Body.String())
	var userDetail TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(userRec.Body.Bytes(), &userDetail))
	require.NotNil(t, userDetail.NoMatch)
	assert.Equal(t, 2, userDetail.NoMatch.Evaluated)
	assert.Equal(t, 0, userDetail.NoMatch.HiddenCount)
	require.Len(t, userDetail.NoMatch.Candidates, 2)
	assert.Equal(t, trAgent.ID, userDetail.NoMatch.Candidates[0].TriggerID)
	assert.Equal(t, trigger.CandidateReasonElementFalse, userDetail.NoMatch.Candidates[0].Reason)
	require.NotNil(t, userDetail.NoMatch.Candidates[0].RejectedBy)
	assert.Equal(t, 1, userDetail.NoMatch.Candidates[0].RejectedBy.Index)
	assert.Equal(t, trOwner.ID, userDetail.NoMatch.Candidates[1].TriggerID)
	assert.Equal(t, trigger.CandidateReasonTypes, userDetail.NoMatch.Candidates[1].Reason)
	noMatchBytes, err := json.Marshal(userDetail.NoMatch)
	require.NoError(t, err)
	assert.NotContains(t, string(noMatchBytes), "CANARY_AGENT_TR_NAME")
	assert.NotContains(t, string(noMatchBytes), "CANARY_OWNER_TR_NAME")
	assert.NotContains(t, string(noMatchBytes), "CANARY_PAYLOAD_ENV")

	// 2. Agent caller sees only trAgent, with hiddenCount == 1 for trOwner.
	agentRec := f.doTriggerEvents(t, f.agentAAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, agentRec.Code, agentRec.Body.String())
	var agentDetail TriggerEventDetailResponse
	require.NoError(t, json.Unmarshal(agentRec.Body.Bytes(), &agentDetail))
	require.NotNil(t, agentDetail.NoMatch)
	require.Len(t, agentDetail.NoMatch.Candidates, 1)
	assert.Equal(t, trAgent.ID, agentDetail.NoMatch.Candidates[0].TriggerID)
	assert.Equal(t, 1, agentDetail.NoMatch.HiddenCount)

	// 3. Turning hub.trigger_no_match_trace off hides noMatch on GET even though stored.
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: false,
	})
	offRec := f.doTriggerEvents(t, f.ownerAuth, evID, http.MethodGet, nil)
	require.Equal(t, http.StatusOK, offRec.Code, offRec.Body.String())
	assert.NotContains(t, offRec.Body.String(), `"noMatch"`)
}
