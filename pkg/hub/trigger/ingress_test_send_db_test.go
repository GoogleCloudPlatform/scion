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

package trigger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestIngress_Deliver_RealDeliveryStoredEventParity pins the stored TriggerEvent
// fields (attributes, headers, dedup key, type, subject, payload), receipt audit
// record, and HTTP response body/headers for real external scion_v1 and
// hub_token deliveries through ServeHTTP -> Deliver (R4a).
func TestIngress_Deliver_RealDeliveryStoredEventParity(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	baseQ := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(func() time.Time { return now }))
	q := &wakeRecordingQueue{Queue: baseQ}
	audit := &memAuditSink{}

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "parity-proj",
		Slug: "parity-" + projID[:8],
	}))

	scionEp := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "scion-parity",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    uuid.NewString(),
		OwnerCredentialKind: "session",
		AuthMode:            store.WebhookAuthModeHMAC,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		SecretVersion:       1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           "user-1",
	}
	hubTokEp := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "hubtok-parity",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    uuid.NewString(),
		OwnerCredentialKind: "session",
		AuthMode:            store.WebhookAuthModeHubToken,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		SecretVersion:       0,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           "user-1",
	}
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, scionEp))
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, hubTokEp))

	const secret = "parity-secret-value-123"
	fixedScionEvID := "11111111-1111-4111-8111-111111111111"
	fixedHubTokEvID := "22222222-2222-4222-8222-222222222222"
	nextIDs := []string{fixedScionEvID, fixedHubTokEvID}
	idIdx := 0

	ing := trigger.NewIngress(trigger.IngressConfig{
		Store:      cs,
		QueueStore: cs,
		Queue:      q,
		LoadSecret: func(_ context.Context, _, _ string, _ int) (string, error) {
			return secret, nil
		},
		AuthorizeHubToken: func(_ *http.Request, _ *store.WebhookEndpoint) trigger.HubTokenAuthResult {
			return trigger.HubTokenAuthResult{
				Authenticated: true,
				Allowed:       true,
				Sender:        "user:alice",
			}
		},
		ClientIP:   func(_ *http.Request) string { return "203.0.113.10" },
		Audit:      audit,
		Now:        func() time.Time { return now },
		NewEventID: func() string { id := nextIDs[idIdx]; idIdx++; return id },
	})

	t.Run("real_scion_v1_delivery", func(t *testing.T) {
		body := []byte(`{"deploy":"v1.2.3"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/"+scionEp.ID, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("User-Agent", "deploy-bot/1.0")
		req.Header.Set(trigger.HeaderDelivery, "deliv-real-1")
		req.Header.Set(trigger.HeaderEvent, "deploy.done")
		req.Header.Set(trigger.HeaderSubject, "prod/api")
		req.Header.Set(trigger.HeaderSignature, trigger.SignScionV1(secret, now.Unix(), "deliv-real-1", "deploy.done", "prod/api", body))

		rec := httptest.NewRecorder()
		ing.ServeHTTP(rec, req)

		require.Equal(t, http.StatusAccepted, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.JSONEq(t, `{"eventId":"11111111-1111-4111-8111-111111111111","status":"queued"}`, rec.Body.String())

		ev, err := cs.GetTriggerEvent(ctx, fixedScionEvID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerSourceKindWebhook, ev.SourceKind)
		assert.Equal(t, scionEp.ID, ev.SourceID)
		assert.Equal(t, "webhook.deploy.done", ev.Type)
		assert.Equal(t, "webhook:"+scionEp.ID+"/prod/api", ev.Subject)
		assert.Equal(t, "deliv-real-1", ev.DedupKey)
		assert.Equal(t, string(body), ev.Payload)
		assert.Equal(t, map[string]string{
			"endpoint_name":  "scion-parity",
			"event":          "deploy.done",
			"delivery":       "deliv-real-1",
			"subject":        "prod/api",
			"signature_mode": "scion_v1",
			"content_type":   "application/json; charset=utf-8",
			"payload_bytes":  "19",
			"remote_ip":      "203.0.113.10",
		}, ev.Attributes)
		assert.Equal(t, map[string]string{
			"Content-Type":     "application/json; charset=utf-8",
			"User-Agent":       "deploy-bot/1.0",
			"X-Scion-Event":    "deploy.done",
			"X-Scion-Delivery": "deliv-real-1",
			"X-Scion-Subject":  "prod/api",
		}, ev.Headers)

		require.Len(t, audit.receipts, 1)
		assert.Equal(t, trigger.ReceiptAuditRecord{
			ProjectID:    projID,
			EndpointID:   scionEp.ID,
			EventID:      fixedScionEvID,
			WebhookEvent: "deploy.done",
			PayloadBytes: len(body),
			Result:       trigger.IngressStatusQueued,
			RemoteIP:     "203.0.113.10",
			Test:         false,
			TestBy:       "",
		}, audit.receipts[0])
	})

	t.Run("real_hub_token_delivery", func(t *testing.T) {
		body := []byte(`{"ping":true}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/"+hubTokEp.ID, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(trigger.HeaderDelivery, "deliv-ht-1")
		req.Header.Set(trigger.HeaderEvent, "ping")
		req.Header.Set(trigger.HeaderSubject, "svc/a")

		rec := httptest.NewRecorder()
		ing.ServeHTTP(rec, req)

		require.Equal(t, http.StatusAccepted, rec.Code)
		assert.JSONEq(t, `{"eventId":"22222222-2222-4222-8222-222222222222","status":"queued"}`, rec.Body.String())

		ev, err := cs.GetTriggerEvent(ctx, fixedHubTokEvID)
		require.NoError(t, err)
		assert.Equal(t, "webhook.ping", ev.Type)
		assert.Equal(t, "webhook:"+hubTokEp.ID+"/svc/a", ev.Subject)
		assert.Equal(t, "user:alice\x1fdeliv-ht-1", ev.DedupKey)
		assert.Equal(t, map[string]string{
			"endpoint_name":  "hubtok-parity",
			"event":          "ping",
			"delivery":       "deliv-ht-1",
			"subject":        "svc/a",
			"signature_mode": "hub_token",
			"content_type":   "application/json",
			"payload_bytes":  "13",
			"remote_ip":      "203.0.113.10",
			"sender":         "user:alice",
		}, ev.Attributes)

		require.Len(t, audit.receipts, 2)
		assert.Equal(t, trigger.ReceiptAuditRecord{
			ProjectID:    projID,
			EndpointID:   hubTokEp.ID,
			EventID:      fixedHubTokEvID,
			WebhookEvent: "ping",
			PayloadBytes: len(body),
			Result:       trigger.IngressStatusQueued,
			RemoteIP:     "203.0.113.10",
			Test:         false,
			TestBy:       "",
		}, audit.receipts[1])
	})
}

// TestIngress_SendTest_AllModes_MarkingDedupRateLimitAuditAndSecretCanary
// verifies live in-process SendTest across scion_v1, github_v1, stripe_v1, and
// hub_token: real verifier round-trip, test/test_by/remote_ip attributes,
// test-<uuid> delivery ID (and sender-scoped dedup for hub_token), Stripe real
// delivery dedup unchanged when Test == nil (R6), per-endpoint rate limit
// charged while per-IP bucket is skipped, audit test=true, disabled endpoint
// 409, and secret canary absence across response, stored event, audit, and slog (R5).
func TestIngress_SendTest_AllModes_MarkingDedupRateLimitAuditAndSecretCanary(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	now := time.Date(2026, 12, 14, 16, 30, 0, 0, time.UTC)

	baseQ := durablequeue.NewQueue(cs, durablequeue.WithQueueClock(func() time.Time { return now }))
	q := &wakeRecordingQueue{Queue: baseQ}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slogAudit := trigger.NewSlogAuditSink(trigger.SlogAuditConfig{Logger: logger})

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "sendtest-proj",
		Slug: "sendtest-" + projID[:8],
	}))

	const secretCanary = "CANARY_WEBHOOK_SECRET_DO_NOT_LEAK_9790"

	mkEp := func(name, authMode, sigMode, status string, rate, burst int) *store.WebhookEndpoint {
		ep := &store.WebhookEndpoint{
			ID:                  uuid.NewString(),
			ProjectID:           projID,
			Name:                name,
			OwnerPrincipalKind:  store.DelegationPrincipalUser,
			OwnerPrincipalID:    uuid.NewString(),
			OwnerCredentialKind: "session",
			AuthMode:            authMode,
			SignatureMode:       sigMode,
			SecretVersion:       1,
			Status:              status,
			RatePerSecond:       rate,
			RateBurst:           burst,
			CreatedBy:           "user-1",
		}
		require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep))
		return ep
	}

	epScion := mkEp("ep-scion", store.WebhookAuthModeHMAC, store.WebhookSignatureModeScionV1, store.WebhookEndpointStatusActive, 0, 0)
	epGitHub := mkEp("ep-github", store.WebhookAuthModeHMAC, store.WebhookSignatureModeGitHubV1, store.WebhookEndpointStatusActive, 0, 0)
	epStripe := mkEp("ep-stripe", store.WebhookAuthModeHMAC, store.WebhookSignatureModeStripeV1, store.WebhookEndpointStatusActive, 0, 0)
	epHubTok := mkEp("ep-hubtok", store.WebhookAuthModeHubToken, store.WebhookSignatureModeScionV1, store.WebhookEndpointStatusActive, 0, 0)
	epDisabled := mkEp("ep-disabled", store.WebhookAuthModeHMAC, store.WebhookSignatureModeScionV1, store.WebhookEndpointStatusDisabled, 0, 0)
	epTight := mkEp("ep-tight", store.WebhookAuthModeHMAC, store.WebhookSignatureModeScionV1, store.WebhookEndpointStatusActive, 1, 1)

	ing := trigger.NewIngress(trigger.IngressConfig{
		Store:      cs,
		QueueStore: cs,
		Queue:      q,
		LoadSecret: func(_ context.Context, _, _ string, _ int) (string, error) {
			return secretCanary, nil
		},
		Audit:  slogAudit,
		Logger: logger,
		Now:    func() time.Time { return now },
	})

	cases := []struct {
		name           string
		ep             *store.WebhookEndpoint
		body           []byte
		eventHdr       string
		subjectHdr     string
		wantType       string
		wantDedupPref  string
		wantSigMode    string
	}{
		{
			name:          "scion_v1",
			ep:            epScion,
			body:          []byte(`{"status":"ok"}`),
			eventHdr:      "deploy",
			subjectHdr:    "svc/web",
			wantType:      "webhook.deploy",
			wantDedupPref: "test-",
			wantSigMode:   store.WebhookSignatureModeScionV1,
		},
		{
			name:          "github_v1",
			ep:            epGitHub,
			body:          []byte(`{"action":"opened","repository":{"full_name":"org/repo"}}`),
			eventHdr:      "issues",
			wantType:      "webhook.issues",
			wantDedupPref: "test-",
			wantSigMode:   store.WebhookSignatureModeGitHubV1,
		},
		{
			name:          "stripe_v1",
			ep:            epStripe,
			body:          []byte(`{"id":"evt_123","type":"invoice.payment_succeeded","data":{"object":{"id":"in_456"}}}`),
			wantType:      "webhook.invoice.payment_succeeded",
			wantDedupPref: "test-",
			wantSigMode:   store.WebhookSignatureModeStripeV1,
		},
		{
			name:          "hub_token",
			ep:            epHubTok,
			body:          []byte(`{"hello":"world"}`),
			eventHdr:      "ping",
			subjectHdr:    "room/1",
			wantType:      "webhook.ping",
			wantDedupPref: "user:tester-1\x1ftest-",
			wantSigMode:   store.WebhookAuthModeHubToken,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, dErr := ing.SendTest(ctx, trigger.TestSendRequest{
				Endpoint:      tc.ep,
				Body:          tc.body,
				EventHeader:   tc.eventHdr,
				SubjectHeader: tc.subjectHdr,
				TestBy:        "user:tester-1",
			})
			require.Nil(t, dErr)
			assert.Equal(t, trigger.IngressStatusQueued, res.Status)
			require.NotEmpty(t, res.EventID)

			ev, err := cs.GetTriggerEvent(ctx, res.EventID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantType, ev.Type)
			assert.Equal(t, "true", ev.Attributes[trigger.WebhookAttrTest])
			assert.Equal(t, "user:tester-1", ev.Attributes[trigger.WebhookAttrTestBy])
			assert.Equal(t, "internal", ev.Attributes[trigger.WebhookAttrRemoteIP])
			assert.Equal(t, tc.wantSigMode, ev.Attributes[trigger.WebhookAttrSignatureMode])
			assert.True(t, strings.HasPrefix(ev.Attributes[trigger.WebhookAttrDelivery], "test-"),
				"delivery attr=%q", ev.Attributes[trigger.WebhookAttrDelivery])
			assert.True(t, strings.HasPrefix(ev.DedupKey, tc.wantDedupPref),
				"dedup_key=%q want prefix=%q", ev.DedupKey, tc.wantDedupPref)

			// Secret canary must never appear in stored event or headers.
			evJSON, _ := json.Marshal(ev)
			assert.NotContains(t, string(evJSON), secretCanary)
		})
	}

	// Stripe second test send with same sample body {"id":"evt_123"} must NOT
	// collide because each test send gets a fresh test-<uuid> delivery ID.
	res2, dErr2 := ing.SendTest(ctx, trigger.TestSendRequest{
		Endpoint: epStripe,
		Body:     []byte(`{"id":"evt_123","type":"invoice.payment_succeeded","data":{"object":{"id":"in_456"}}}`),
		TestBy:   "user:tester-1",
	})
	require.Nil(t, dErr2)
	assert.Equal(t, trigger.IngressStatusQueued, res2.Status)

	// R6: real Stripe delivery (Test == nil) still uses body /id ("evt_123") for dedup.
	stripeBody := []byte(`{"id":"evt_real_999","type":"invoice.payment_succeeded","data":{"object":{"id":"in_456"}}}`)
	realReq := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/"+epStripe.ID, bytes.NewReader(stripeBody))
	realReq.Header.Set("Content-Type", "application/json")
	realReq.Header.Set(trigger.HeaderStripeSignature, trigger.SignStripeV1(secretCanary, now.Unix(), stripeBody))
	realRec := httptest.NewRecorder()
	ing.ServeHTTP(realRec, realReq)
	require.Equal(t, http.StatusAccepted, realRec.Code)
	var realResp trigger.IngressAcceptedResponse
	require.NoError(t, json.Unmarshal(realRec.Body.Bytes(), &realResp))
	realEv, err := cs.GetTriggerEvent(ctx, realResp.EventID)
	require.NoError(t, err)
	assert.Equal(t, "evt_real_999", realEv.DedupKey)
	assert.Empty(t, realEv.Attributes[trigger.WebhookAttrTest])

	// Disabled endpoint returns 409.
	_, disabledErr := ing.SendTest(ctx, trigger.TestSendRequest{
		Endpoint: epDisabled,
		Body:     []byte(`{"ok":true}`),
		TestBy:   "user:tester-1",
	})
	require.NotNil(t, disabledErr)
	assert.Equal(t, http.StatusConflict, disabledErr.Status)

	// Per-endpoint rate limit is charged (burst=1 -> 1st succeeds, 2nd returns 429).
	_, firstErr := ing.SendTest(ctx, trigger.TestSendRequest{
		Endpoint: epTight,
		Body:     []byte(`{"n":1}`),
		TestBy:   "user:tester-1",
	})
	require.Nil(t, firstErr)
	_, secondErr := ing.SendTest(ctx, trigger.TestSendRequest{
		Endpoint: epTight,
		Body:     []byte(`{"n":2}`),
		TestBy:   "user:tester-1",
	})
	require.NotNil(t, secondErr)
	assert.Equal(t, http.StatusTooManyRequests, secondErr.Status)

	// Audit + slog assertions: test=true present and secret canary absent.
	logs := logBuf.String()
	assert.Contains(t, logs, `"test":true`)
	assert.Contains(t, logs, `"test_by":"user:tester-1"`)
	assert.NotContains(t, logs, secretCanary)
}
