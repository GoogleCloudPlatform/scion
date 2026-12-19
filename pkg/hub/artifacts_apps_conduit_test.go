//go:build !no_sqlite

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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestHybridBrokerClient_DispatchArtifactAppReference_RoutesAndYieldsForwardOnly(t *testing.T) {
	ctx := context.Background()
	ref := artifactapps.AppReferenceDelivery{
		V:          artifactapps.AppReferenceDeliveryVersion,
		ProjectID:  "proj-1",
		AgentID:    "agent-1",
		RunID:      "run-1",
		ArtifactID: "11111111-1111-4111-8111-111111111111",
		RequestID:  "22222222-2222-4222-8222-222222222222",
		DeliveryID: "del-1",
		LeaseID:    "lease-1",
		ExpiresAt:  time.Now().UTC().Add(time.Minute),
	}

	// 1. Authenticated HTTP route (routeHTTP).
	var httpHits atomic.Int32
	brokerHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/agents/owner-slug/app-reference", r.URL.Path)
		assert.Equal(t, "proj-1", r.URL.Query().Get("projectId"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"outcome":"accepted"}`))
	}))
	defer brokerHTTP.Close()

	mgr := NewControlChannelManager(DefaultControlChannelConfig(), slog.Default())
	httpClient := NewHTTPRuntimeBrokerClient(false)
	hybrid := NewHybridBrokerClient(mgr, httpClient, nil, false)

	outcome, err := hybrid.DispatchArtifactAppReference(ctx, "broker-http", brokerHTTP.URL, "owner-slug", ref)
	require.NoError(t, err)
	assert.Equal(t, artifactapps.DeliveryAccepted, outcome.Kind)
	assert.Equal(t, int32(1), httpHits.Load())

	// 2. Forward-only replica (routeForward) yields claim (DeliveryDeferred) with zero HTTP calls.
	hybrid.SetAffinityLookup(func(context.Context, string) (string, bool) {
		return "other-hub-replica", true
	})
	outcomeFwd, err := hybrid.DispatchArtifactAppReference(ctx, "broker-remote", brokerHTTP.URL, "owner-slug", ref)
	require.NoError(t, err)
	assert.Equal(t, artifactapps.DeliveryDeferred, outcomeFwd.Kind)
	assert.Equal(t, int32(1), httpHits.Load(), "forward-only replica must not hit HTTP endpoint")

	// 3. Undeliverable replica (no control channel, no endpoint) yields claim (DeliveryDeferred).
	hybrid.SetAffinityLookup(nil)
	outcomeNone, err := hybrid.DispatchArtifactAppReference(ctx, "broker-offline", "", "owner-slug", ref)
	require.NoError(t, err)
	assert.Equal(t, artifactapps.DeliveryDeferred, outcomeNone.Kind)

	// 4. Control-channel route (routeLocal) tunnels POST /api/v1/agents/{slug}/app-reference.
	tunnel := &mockControlChannelTunnel{
		connected: true,
		status:    http.StatusOK,
		body:      []byte(`{"outcome":"accepted"}`),
	}
	ccHybrid := &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: tunnel},
		httpClient:     httpClient,
	}

	outcomeCC, err := ccHybrid.DispatchArtifactAppReference(ctx, "broker-cc", "", "owner-slug", ref)
	require.NoError(t, err)
	assert.Equal(t, artifactapps.DeliveryAccepted, outcomeCC.Kind)
	assert.Equal(t, 1, tunnel.calls)
	require.NotNil(t, tunnel.lastRequest)
	assert.Equal(t, http.MethodPost, tunnel.lastRequest.Method)
	assert.Equal(t, "/api/v1/agents/owner-slug/app-reference", tunnel.lastRequest.Path)
}

func TestArtifactApp_TransportWiringAndChatDeliverUnchanged(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	projID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{ID: projID, Name: "P", Slug: "p-" + projID[:8]}))
	brokerID := uuid.NewString()
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{ID: brokerID, Name: "B", Slug: "b-" + brokerID[:8]}))
	agentID := uuid.NewString()
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID: agentID, Slug: "owner", Name: "Owner", ProjectID: projID, RuntimeBrokerID: brokerID, Phase: "running",
	}))

	// Ordinary chat /deliver schema still rejects missing MessageIDs.
	text := "hello"
	badChat, _ := json.Marshal(agentcontrol.DeliverRequest{
		V: agentcontrol.DeliverVersion, DeliveryID: "del-chat-1", MessageIDs: nil,
		Op: agentcontrol.OpPaste, Text: &text, DeadlineMS: 5000, SubmitKeys: []string{"Enter"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/agents/"+agentID+"/deliver", bytes.NewReader(badChat))
	w := httptest.NewRecorder()
	srv.handleBrokerAgentDeliver(w, req, brokerID, agentID)
	assert.Equal(t, http.StatusNotFound, w.Code)

	// Broker without ArtifactAppReferenceV1 reports Compatible=false before admission.
	require.NotNil(t, srv.ArtifactAppDispatcher())
	placement, err := srv.ArtifactAppDispatcher().ResolveTarget(ctx, projID, agentID)
	require.NoError(t, err)
	assert.False(t, placement.Compatible, "broker without ArtifactAppReferenceV1 must report Compatible=false")

	// Callback route returns 404 when hub.artifacts_apps / Conduit are disabled.
	cbReq := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/agents/"+agentID+"/deliver-app-reference", bytes.NewReader([]byte(`{}`)))
	cbW := httptest.NewRecorder()
	handleBrokerAgentDeliverAppReference(srv, cbW, cbReq, brokerID, agentID)
	assert.Equal(t, http.StatusNotFound, cbW.Code)
}
