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

package trigger

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestWebhookDedupKey(t *testing.T) {
	epHubToken := &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHubToken}
	epHMAC := &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC}
	epDefault := &store.WebhookEndpoint{}

	authA := HubTokenAuthResult{Authenticated: true, Allowed: true, Sender: "user:alice"}
	authB := HubTokenAuthResult{Authenticated: true, Allowed: true, Sender: "agent:bot-1"}

	t.Run("hub_token scopes by authenticated sender with unit separator", func(t *testing.T) {
		keyA := webhookDedupKey(epHubToken, authA, "deliv-1")
		keyB := webhookDedupKey(epHubToken, authB, "deliv-1")
		assert.Equal(t, "user:alice\x1fdeliv-1", keyA)
		assert.Equal(t, "agent:bot-1\x1fdeliv-1", keyB)
		assert.NotEqual(t, keyA, keyB)
	})

	t.Run("non-hub_token auth modes return delivery byte-identical", func(t *testing.T) {
		assert.Equal(t, "deliv-1", webhookDedupKey(epHMAC, authA, "deliv-1"))
		assert.Equal(t, "deliv-1", webhookDedupKey(epDefault, authA, "deliv-1"))
		assert.Equal(t, "deliv-1", webhookDedupKey(nil, authA, "deliv-1"))
	})

	t.Run("empty delivery returns empty key", func(t *testing.T) {
		assert.Empty(t, webhookDedupKey(epHubToken, authA, ""))
		assert.Empty(t, webhookDedupKey(epHMAC, authA, ""))
	})

	t.Run("control characters in delivery or sender are rejected by helper and header validation", func(t *testing.T) {
		assert.Empty(t, webhookDedupKey(epHubToken, authA, "bad\x1fdeliv"))
		assert.Empty(t, webhookDedupKey(epHubToken, authA, "bad\x00deliv"))
		assert.Empty(t, webhookDedupKey(epHubToken, authA, "bad\ndeliv"))
		assert.Empty(t, webhookDedupKey(epHubToken, HubTokenAuthResult{Sender: "user:a\x1fb"}, "deliv-1"))
		assert.Empty(t, webhookDedupKey(epHubToken, HubTokenAuthResult{Sender: "user:a\x00b"}, "deliv-1"))

		for _, bad := range []string{"bad\x1fdeliv", "bad\x00deliv", "bad\ndeliv"} {
			hdr := http.Header{}
			hdr.Set(HeaderDelivery, bad)
			err := validateSignedRoutingHeaders(hdr, bad, "", "")
			require.Error(t, err, "header validation must reject control character in %q", bad)
		}
	})
}

type stubDeliverStore struct {
	IngressTxStore
	store.DurableQueueStore
}

func (stubDeliverStore) GetWebhookEndpoint(context.Context, string) (*store.WebhookEndpoint, error) {
	return nil, store.ErrNotFound
}

type stubDeliverQueue struct {
	durablequeue.Queue
}

// TestIngress_ServeHTTP_NeverSetsSenderOrTest pins R4b: external HTTP requests
// through ServeHTTP can never populate DeliverRequest.Sender or .Test, even
// when sending forged test/sender headers.
func TestIngress_ServeHTTP_NeverSetsSenderOrTest(t *testing.T) {
	var captured *DeliverRequest
	stub := stubDeliverStore{}
	ing := NewIngress(IngressConfig{
		Store:      stub,
		QueueStore: stub,
		Queue:      stubDeliverQueue{},
		ClientIP: func(_ *http.Request) string {
			return "198.51.100.42"
		},
	})
	ing.onDeliver = func(req DeliverRequest) {
		cp := req
		captured = &cp
	}

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/hooks/00000000-0000-4000-8000-000000000001",
		bytes.NewReader([]byte(`{"test":"true","test_by":"user:forged"}`)),
	)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Test", "true")
	req.Header.Set("X-Scion-Test-By", "user:forged")
	req.Header.Set("X-Scion-Sender", "user:forged")
	req.Header.Set(HeaderDelivery, "test-forged-1234")

	rec := httptest.NewRecorder()
	ing.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NotNil(t, captured, "ServeHTTP must delegate to Deliver")
	assert.Nil(t, captured.Sender, "ServeHTTP must never populate DeliverRequest.Sender")
	assert.Nil(t, captured.Test, "ServeHTTP must never populate DeliverRequest.Test")
	assert.Equal(t, "198.51.100.42", captured.ClientIP)
}

func TestIngress_Deliver_NilReceiver(t *testing.T) {
	var ing *Ingress
	res, dErr := ing.Deliver(context.Background(), DeliverRequest{
		EndpointID: "00000000-0000-4000-8000-000000000001",
	})
	assert.Empty(t, res.EventID)
	require.NotNil(t, dErr)
	assert.Equal(t, http.StatusNotFound, dErr.Status)
	assert.Equal(t, apierr.ErrCodeNotFound, dErr.Code)
}
