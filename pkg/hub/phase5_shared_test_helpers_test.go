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
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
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

func decodeHubError(t *testing.T, rec *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return body.Error.Code, body.Error.Message
}

func postHeartbeat(t *testing.T, srv *Server, brokerID string, hb brokerHeartbeatRequest) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/heartbeat", hb)
	require.Equal(t, http.StatusOK, rec.Code, "heartbeat: %s", rec.Body.String())
}

func assertAssigned(t *testing.T, agent *store.Agent, sa *store.GCPServiceAccount, msg string) {
	t.Helper()
	require.NotNil(t, agent.AppliedConfig)
	require.NotNil(t, agent.AppliedConfig.GCPIdentity, msg)
	assert.Equal(t, store.GCPMetadataModeAssign, agent.AppliedConfig.GCPIdentity.MetadataMode, msg)
	assert.Equal(t, sa.ID, agent.AppliedConfig.GCPIdentity.ServiceAccountID, msg)
	assert.Equal(t, sa.Email, agent.AppliedConfig.GCPIdentity.ServiceAccountEmail, msg)
}

// putWarnings decodes the "warnings" list from a PUT response.
func putWarnings(t *testing.T, rr *httptest.ResponseRecorder) []string {
	t.Helper()
	var resp struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Warnings
}

func getProjectSettings(t *testing.T, srv *Server, projectID string) hubclient.ProjectSettings {
	t.Helper()
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+projectID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	return got
}

func logSource(r slog.Record) string {
	v, _ := recordAttr(r, "source")
	return v.String()
}

func profileUnresolvedBody(profileJSON string) string {
	return `{"error":{"code":"runtime_unavailable","message":"requested runtime profile cannot be resolved: agent \"a\": profile \"gone\" not found in the hub's stored profiles (available profiles: x)","details":{"reason":"profile_unresolved","profile":` + profileJSON + `}}}`
}

// replaceBrokerRuntimeTarget replaces the stored RuntimeTarget on an existing
// broker row in tests. UpdateRuntimeBroker intentionally never writes the
// immutable runtime_target_* columns, so tests that reconfigure a fixture
// broker's target type recreate the row while preserving its provider links
// and default-broker references.
func replaceBrokerRuntimeTarget(t *testing.T, s store.Store, brokerID string, rt *api.RuntimeTargetDescriptor) {
	t.Helper()
	ctx := context.Background()
	b, err := s.GetRuntimeBroker(ctx, brokerID)
	require.NoError(t, err)
	providers, err := s.GetBrokerProjects(ctx, brokerID)
	require.NoError(t, err)
	var defaultProjIDs []string
	for _, p := range providers {
		proj, err := s.GetProject(ctx, p.ProjectID)
		if err == nil && proj != nil && proj.DefaultRuntimeBrokerID == brokerID {
			defaultProjIDs = append(defaultProjIDs, proj.ID)
		}
	}
	require.NoError(t, s.DeleteRuntimeBroker(ctx, brokerID))
	b.RuntimeTarget = rt
	require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	for _, p := range providers {
		pp := p
		require.NoError(t, s.AddProjectProvider(ctx, &pp))
	}
	for _, pid := range defaultProjIDs {
		proj, err := s.GetProject(ctx, pid)
		require.NoError(t, err)
		if proj.DefaultRuntimeBrokerID != brokerID {
			proj.DefaultRuntimeBrokerID = brokerID
			require.NoError(t, s.UpdateProject(ctx, proj))
		}
	}
}
