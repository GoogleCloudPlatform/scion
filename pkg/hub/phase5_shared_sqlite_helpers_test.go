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
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

const (
	precheckGSA   = "agent@example-project.iam.gserviceaccount.com"
	precheckOther = "other@example-project.iam.gserviceaccount.com"
)

func precheckProfile(now time.Time) store.BrokerProfile {
	at := now.Add(-time.Minute)
	return store.BrokerProfile{
		Name: "gke",
		Type: "kubernetes",
		ServiceAccountMappings: []store.BrokerProfileSAMapping{
			{GSA: precheckOther, KSA: "other-ksa", Namespace: "agents", Source: api.BrokerKSASourceMapped},
		},
		MappingsReported:      true,
		MappingsComplete:      true,
		MappingsHash:          "h1",
		MappingsReportedAt:    &at,
		MappingsReportVersion: api.BrokerSAReportVersion,
	}
}

func precheckAssign(email string) *store.GCPIdentityConfig {
	return &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeAssign, ServiceAccountEmail: email}
}

func precheckDispatcher(t *testing.T, gsa string, persist bool, mutate ...func(a *store.Agent)) (*HTTPAgentDispatcher, *mockRuntimeBrokerClient, *store.Agent, store.Store) {
	t.Helper()
	ctx := context.Background()
	memStore := createTestStore(t)
	broker := &store.RuntimeBroker{
		ID:            tid("host-1"),
		Name:          "broker-a",
		Slug:          "broker-a",
		Endpoint:      "http://localhost:9800",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: tid("rt-host-1"), Type: "kubernetes", DisplayName: "gke"},
	}
	require.NoError(t, memStore.CreateRuntimeBroker(ctx, broker))
	mockClient := &mockRuntimeBrokerClient{}
	dispatcher := NewHTTPAgentDispatcherWithClient(memStore, mockClient, false, slog.Default())
	agent := &store.Agent{
		ID:              tid("agent-1"),
		Name:            "test-agent",
		Slug:            "test-agent",
		ProjectID:       tid("project-1"),
		RuntimeBrokerID: tid("host-1"),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			GCPIdentity:   precheckAssign(gsa),
		},
	}
	for _, m := range mutate {
		m(agent)
	}
	if persist {
		require.NoError(t, memStore.CreateProject(ctx, &store.Project{ID: tid("project-1"), Name: "precheck", Slug: "precheck"}))
		require.NoError(t, memStore.CreateAgent(ctx, agent))
	}
	return dispatcher, mockClient, agent, memStore
}

type precheckTokenCounter struct {
	authorize, sign int
}

func (g *precheckTokenCounter) AuthorizeAgentToken(context.Context, *store.Agent) (AgentTokenGrant, error) {
	g.authorize++
	return AgentTokenGrant{}, fmt.Errorf("unexpected token authorization")
}

func (g *precheckTokenCounter) SignAgentToken(AgentTokenGrant, string) (string, *store.AgentCredential, error) {
	g.sign++
	return "", nil, fmt.Errorf("unexpected token signature")
}

type precheckOp struct {
	name   string
	run    func(d *HTTPAgentDispatcher, a *store.Agent) error
	called func(m *mockRuntimeBrokerClient) bool
}

func precheckOps(ctx context.Context) []precheckOp {
	return []precheckOp{
		{"create", func(d *HTTPAgentDispatcher, a *store.Agent) error {
			_, err := d.DispatchAgentCreate(ctx, a)
			return err
		}, func(m *mockRuntimeBrokerClient) bool { return m.createCalled }},
		{"create with gather", func(d *HTTPAgentDispatcher, a *store.Agent) error {
			_, err := d.DispatchAgentCreateWithGather(ctx, a)
			return err
		}, func(m *mockRuntimeBrokerClient) bool { return m.createCalled }},
		{"finalize env", func(d *HTTPAgentDispatcher, a *store.Agent) error {
			_, err := d.DispatchFinalizeEnv(ctx, a, nil)
			return err
		}, func(m *mockRuntimeBrokerClient) bool { return m.createCalled }},
		{"provision", func(d *HTTPAgentDispatcher, a *store.Agent) error { return d.DispatchAgentProvision(ctx, a) },
			func(m *mockRuntimeBrokerClient) bool { return m.createCalled }},
		{"start", func(d *HTTPAgentDispatcher, a *store.Agent) error { return d.DispatchAgentStart(ctx, a, "task", false) },
			func(m *mockRuntimeBrokerClient) bool { return m.startCalled }},
		{"restart", func(d *HTTPAgentDispatcher, a *store.Agent) error { return d.DispatchAgentRestart(ctx, a) },
			func(m *mockRuntimeBrokerClient) bool { return m.restartCalled }},
	}
}

func postHeartbeat(t *testing.T, srv *Server, brokerID string, hb brokerHeartbeatRequest) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/heartbeat", hb)
	require.Equal(t, http.StatusOK, rec.Code, "heartbeat: %s", rec.Body.String())
}

func getProjectSettings(t *testing.T, srv *Server, projectID string) hubclient.ProjectSettings {
	t.Helper()
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+projectID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	return got
}
