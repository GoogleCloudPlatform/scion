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

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebhookEndpointResponses_NoSecretAfterCreate(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// Create endpoint as owner -> secret returned ONCE.
	createRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:        "guard-hook",
		Description: "guard test",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	require.NotEmpty(t, created.Secret, "POST /webhook-endpoints must return secret once")
	sentinel := created.Secret

	// Create active + paused triggers referencing the endpoint.
	trCreateRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "guard-trigger",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: created.ID},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hello"},
	})
	require.Equal(t, http.StatusCreated, trCreateRec.Code, trCreateRec.Body.String())
	assert.NotContains(t, trCreateRec.Body.String(), sentinel)
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(trCreateRec.Body.Bytes(), &tr))

	now := time.Now().UTC()
	evt := &store.TriggerEvent{
		ID:           api.NewUUID(),
		ProjectID:    f.projectID,
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     created.ID,
		Type:         "webhook.received",
		Subject:      "webhook:" + created.ID,
		DedupKey:     "guard-deliv",
		OccurredAt:   now,
		ReceivedAt:   now,
		Attributes:   map[string]string{"endpoint_name": created.Name},
		Headers:      map[string]string{"Content-Type": "application/json"},
		Payload:      `{"ok":true}`,
		PayloadBytes: 11,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    now,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, evt))
	claimed, _, err := f.store.ClaimTriggerFire(ctx, &store.TriggerFire{
		ID:           api.NewUUID(),
		ProjectID:    f.projectID,
		TriggerID:    tr.ID,
		EventID:      evt.ID,
		Subject:      evt.Subject,
		ActionType:   store.TriggerActionMessage,
		Status:       store.TriggerFireStatusFiring,
		ExecutorKind: "trigger_drainer",
		ExecutorID:   "trigger_event:" + evt.ID,
		LeaseUntil:   now.Add(10 * time.Minute),
		StartedAt:    now,
		CreatedAt:    now,
	})
	require.NoError(t, err)
	require.True(t, claimed)

	// Exercise every 1b-1 and 1b-3 route and verify sentinel never appears.
	checks := []struct {
		name string
		call func() string
	}{
		{
			name: "GET /webhook-endpoints (owner)",
			call: func() string {
				rec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "GET /webhook-endpoints (member)",
			call: func() string {
				rec := f.doWebhookEndpoint(t, f.memberAuth, "", http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "GET /webhook-endpoints/{id} (owner)",
			call: func() string {
				rec := f.doWebhookEndpoint(t, f.ownerAuth, created.ID, http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "GET /triggers",
			call: func() string {
				rec := f.doTrigger(t, f.ownerAuth, "", http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "GET /triggers/{id}",
			call: func() string {
				rec := f.doTrigger(t, f.ownerAuth, tr.ID, http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "PATCH /triggers/{id}",
			call: func() string {
				desc := "updated"
				rec := f.doTrigger(t, f.ownerAuth, tr.ID, http.MethodPatch, UpdateTriggerRequest{Description: &desc})
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "POST /triggers/{id}/pause",
			call: func() string {
				rec := f.doTrigger(t, f.ownerAuth, tr.ID+"/pause", http.MethodPost, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "POST /triggers/{id}/resume",
			call: func() string {
				rec := f.doTrigger(t, f.ownerAuth, tr.ID+"/resume", http.MethodPost, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "GET /triggers/{id}/history",
			call: func() string {
				rec := f.doTrigger(t, f.ownerAuth, tr.ID+"/history", http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "GET /trigger-events",
			call: func() string {
				rec := f.doTriggerEvents(t, f.ownerAuth, "", http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "GET /trigger-events/{id}",
			call: func() string {
				rec := f.doTriggerEvents(t, f.ownerAuth, evt.ID, http.MethodGet, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "DELETE /triggers/{id}",
			call: func() string {
				rec := f.doTrigger(t, f.ownerAuth, tr.ID, http.MethodDelete, nil)
				require.Equal(t, http.StatusNoContent, rec.Code)
				return rec.Body.String()
			},
		},
		{
			name: "DELETE /webhook-endpoints/{id}",
			call: func() string {
				rec := f.doWebhookEndpoint(t, f.ownerAuth, created.ID, http.MethodDelete, nil)
				require.Equal(t, http.StatusNoContent, rec.Code)
				return rec.Body.String()
			},
		},
	}

	for _, tc := range checks {
		body := tc.call()
		assert.NotContains(t, body, sentinel, "%s response must never contain endpoint secret", tc.name)
	}

	// Verify mutation audit records never carry the secret value.
	audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{})
	require.NoError(t, err)
	require.NotEmpty(t, audits)
	for _, rec := range audits {
		assert.NotContains(t, rec.BeforeSummary, sentinel, "audit before_summary must not contain endpoint secret")
		assert.NotContains(t, rec.AfterSummary, sentinel, "audit after_summary must not contain endpoint secret")
	}
}
