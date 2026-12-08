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

// Package hub — tests for the agent self-service secret fetch endpoint:
//
//	POST /api/v1/agent/secrets

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// setupAgentSecretFetchTest creates a test server with a project, an active
// member root user, and an agent descending from that root, for the POST
// /api/v1/agent/secrets endpoint. The agent's token carries
// ScopeProjectSecretRead and an ancestry rooted at the member user, so it
// passes the runtime material precheck (material_runtime.go): the delegation
// edge backfill marker is absent in test servers (testServer, handlers_test.go),
// so the pre-backfill ceiling exception admits a hub-attested agent with no
// recorded edge.
func setupAgentSecretFetchTest(t *testing.T) (*Server, store.Store, string, string, string) {
	t.Helper()
	srv, s := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
	ctx := context.Background()

	projectID := tid("project-agent-fetch-secret")
	project := &store.Project{
		ID: projectID, Name: "Agent Fetch Secret Project", Slug: "agent-fetch-secret-project",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	userID := tid("user-agent-fetch-secret-root")
	createDCUser(t, s, userID, "root-agent-fetch-secret@test.com", projectID, store.ProjectRoleOwner)

	agentID := tid("agent-fetch-secret-1")
	agent := &store.Agent{
		ID: agentID, Slug: "fetch-secret-agent", Name: "Fetch Secret Agent",
		ProjectID: projectID, Phase: string(state.PhaseRunning), StateVersion: 1,
		Ancestry: []string{userID},
		Created:  time.Now(), Updated: time.Now(),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	agentToken := srv.generateRecordedAgentToken(t, agentID, projectID, []AgentTokenScope{ScopeProjectSecretRead}, []string{userID})

	return srv, s, agentID, projectID, agentToken
}

func TestAgentSecretFetch_Success(t *testing.T) {
	srv, _, _, projectID, agentToken := setupAgentSecretFetchTest(t)

	// Seed secrets.
	seedSecret(t, srv.secretBackend, "SECRET_A", "value-a", "", "", projectID)
	seedSecret(t, srv.secretBackend, "SECRET_B", "value-b", "", "", projectID)

	body := secretFetchRequest{
		Keys: []string{"SECRET_A", "SECRET_B"},
	}

	rec := doRequestWithAgentToken(t, srv, http.MethodPost,
		"/api/v1/agent/secrets", body, agentToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp secretFetchResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if len(resp.Secrets) != 2 {
		t.Fatalf("expected 2 secrets, got %d", len(resp.Secrets))
	}

	resultMap := make(map[string]secretFetchResult)
	for _, r := range resp.Secrets {
		resultMap[r.Key] = r
	}

	a := resultMap["SECRET_A"]
	if a.Status != "ok" {
		t.Errorf("expected SECRET_A status ok, got %q", a.Status)
	}
	if a.Value != "value-a" {
		t.Errorf("expected SECRET_A value %q, got %q", "value-a", a.Value)
	}

	b := resultMap["SECRET_B"]
	if b.Status != "ok" {
		t.Errorf("expected SECRET_B status ok, got %q", b.Status)
	}
	if b.Value != "value-b" {
		t.Errorf("expected SECRET_B value %q, got %q", "value-b", b.Value)
	}
}

func TestAgentSecretFetch_NotFound(t *testing.T) {
	srv, _, _, projectID, agentToken := setupAgentSecretFetchTest(t)

	// Seed one secret, request two (one that doesn't exist).
	seedSecret(t, srv.secretBackend, "EXISTS_KEY", "value", "", "", projectID)

	body := secretFetchRequest{
		Keys: []string{"EXISTS_KEY", "MISSING_KEY"},
	}

	rec := doRequestWithAgentToken(t, srv, http.MethodPost,
		"/api/v1/agent/secrets", body, agentToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp secretFetchResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if len(resp.Secrets) != 2 {
		t.Fatalf("expected 2 results, got %d", len(resp.Secrets))
	}

	resultMap := make(map[string]secretFetchResult)
	for _, r := range resp.Secrets {
		resultMap[r.Key] = r
	}

	exists := resultMap["EXISTS_KEY"]
	if exists.Status != "ok" {
		t.Errorf("expected EXISTS_KEY status ok, got %q", exists.Status)
	}

	missing := resultMap["MISSING_KEY"]
	if missing.Status != "not_found" {
		t.Errorf("expected MISSING_KEY status not_found, got %q", missing.Status)
	}
	if missing.Error != "secret not found" {
		t.Errorf("expected error message %q, got %q", "secret not found", missing.Error)
	}
	if missing.Value != "" {
		t.Errorf("expected no value for not_found key, got %q", missing.Value)
	}
}

func TestAgentSecretFetch_NoAuth(t *testing.T) {
	srv, _ := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(srv.store, "test-hub-id", "test-secret"))

	body := secretFetchRequest{Keys: []string{"MY_KEY"}}

	rec := doRequestNoAuth(t, srv, http.MethodPost,
		"/api/v1/agent/secrets", body)
	// The route guard rejects unauthenticated requests before the handler runs.
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAgentSecretFetch_EmptyKeys(t *testing.T) {
	srv, _, _, _, agentToken := setupAgentSecretFetchTest(t)

	body := secretFetchRequest{Keys: []string{}}

	rec := doRequestWithAgentToken(t, srv, http.MethodPost,
		"/api/v1/agent/secrets", body, agentToken)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty keys, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAgentSecretFetch_MethodNotAllowed(t *testing.T) {
	srv, _, _, _, agentToken := setupAgentSecretFetchTest(t)

	rec := doRequestWithAgentToken(t, srv, http.MethodGet,
		"/api/v1/agent/secrets", nil, agentToken)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAgentSecretFetch_CrossProjectIsolation(t *testing.T) {
	srv, s, _, _, agentToken := setupAgentSecretFetchTest(t)
	ctx := context.Background()

	// Create a different project with a secret.
	otherProjectID := tid("project-other-fetch")
	otherProject := &store.Project{
		ID: otherProjectID, Name: "Other Fetch Project", Slug: "other-fetch-project",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, otherProject); err != nil {
		t.Fatalf("failed to create other project: %v", err)
	}

	// Seed a secret in the OTHER project.
	seedSecret(t, srv.secretBackend, "OTHER_SECRET", "other-value", "", "", otherProjectID)

	// The agent (whose token is for the original project) should NOT see the
	// other project's secret.
	body := secretFetchRequest{Keys: []string{"OTHER_SECRET"}}
	rec := doRequestWithAgentToken(t, srv, http.MethodPost,
		"/api/v1/agent/secrets", body, agentToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp secretFetchResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if len(resp.Secrets) != 1 {
		t.Fatalf("expected 1 result, got %d", len(resp.Secrets))
	}
	if resp.Secrets[0].Status != "not_found" {
		t.Errorf("expected not_found for cross-project secret, got %q", resp.Secrets[0].Status)
	}
}

func TestAgentSecretFetch_NoSecretBackend(t *testing.T) {
	srv, s := testServer(t)
	// Deliberately do NOT set a secret backend.
	ctx := context.Background()

	projectID := tid("project-no-backend-fetch")
	project := &store.Project{
		ID: projectID, Name: "No Backend Fetch Project", Slug: "no-backend-fetch-project",
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agentID := tid("agent-no-backend-fetch")
	agent := &store.Agent{
		ID: agentID, Slug: "no-backend-fetch-agent", Name: "No Backend Fetch Agent",
		ProjectID: projectID, Phase: string(state.PhaseRunning), StateVersion: 1,
		Created: time.Now(), Updated: time.Now(),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	agentToken := srv.generateRecordedAgentToken(t, agentID, projectID, nil, nil)

	body := secretFetchRequest{Keys: []string{"MY_KEY"}}
	rec := doRequestWithAgentToken(t, srv, http.MethodPost,
		"/api/v1/agent/secrets", body, agentToken)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when secret backend is nil, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAgentSecretFetchContract_MatchesClientFixture is the hub-side half of the
// POST /api/v1/agent/secrets wire contract pinned by
// pkg/sciontool/hub/testdata/agent_secret_fetch_response.json (the client-side
// unmarshal half lives in pkg/sciontool/hub/secret_fetch_test.go).
//
// It constructs a secretFetchResponse covering all four per-key statuses,
// marshals it to JSON, and asserts that the emitted field names, status
// strings, and wire format match the shared fixture.
func TestAgentSecretFetchContract_MatchesClientFixture(t *testing.T) {
	fixturePath := filepath.Join("..", "sciontool", "hub", "testdata", "agent_secret_fetch_response.json")
	fixtureBytes, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("failed to read contract fixture %s: %v", fixturePath, err)
	}

	var fixtureRaw map[string]any
	if err := json.Unmarshal(fixtureBytes, &fixtureRaw); err != nil {
		t.Fatalf("failed to unmarshal fixture raw JSON: %v", err)
	}
	for k := range fixtureRaw {
		if k != "secrets" && k != "_comment" {
			t.Errorf("fixture has unexpected top-level key %q", k)
		}
	}
	fixtureSecrets, ok := fixtureRaw["secrets"].([]any)
	if !ok {
		t.Fatalf("fixture missing top-level \"secrets\" array")
	}
	if len(fixtureSecrets) != 4 {
		t.Fatalf("expected 4 entries in fixture \"secrets\", got %d", len(fixtureSecrets))
	}

	var fixtureResp secretFetchResponse
	if err := json.Unmarshal(fixtureBytes, &fixtureResp); err != nil {
		t.Fatalf("failed to unmarshal fixture into secretFetchResponse: %v", err)
	}
	if len(fixtureResp.Secrets) != 4 {
		t.Fatalf("expected 4 decoded secrets from fixture, got %d", len(fixtureResp.Secrets))
	}

	hubResp := secretFetchResponse{
		Secrets: []secretFetchResult{
			{
				Key:    "ROW1_VALUE_RETURNED",
				Value:  "FAKE-KEY-SENTINEL-not-a-real-credential",
				Status: "ok",
			},
			{
				Key:    "ROW2_ENTITLED_BUT_UNAVAILABLE",
				Status: "entitled_but_unavailable",
				Error:  "secret is entitled but its value could not be read; this may be a transient decryption or backend error",
			},
			{
				Key:    "ROW3_ACCESS_WITHDRAWN",
				Status: "access_withdrawn",
				Error:  "access to this secret has been withdrawn since this token was issued; refresh the token to update entitlement",
			},
			{
				Key:    "ROW4_NOT_IN_STORED_LIST",
				Status: "not_found",
				Error:  "secret not found",
			},
		},
	}

	marshaled, err := json.Marshal(hubResp)
	if err != nil {
		t.Fatalf("failed to marshal secretFetchResponse: %v", err)
	}

	var gotRaw map[string]any
	if err := json.Unmarshal(marshaled, &gotRaw); err != nil {
		t.Fatalf("failed to unmarshal marshaled secretFetchResponse: %v", err)
	}
	if len(gotRaw) != 1 {
		t.Fatalf("expected exactly 1 top-level key (\"secrets\"), got %d: %v", len(gotRaw), gotRaw)
	}
	gotSecrets, ok := gotRaw["secrets"].([]any)
	if !ok {
		t.Fatalf("marshaled JSON missing top-level \"secrets\" array: %s", string(marshaled))
	}
	if len(gotSecrets) != len(fixtureSecrets) {
		t.Fatalf("expected %d marshaled entries, got %d", len(fixtureSecrets), len(gotSecrets))
	}

	wantStatuses := []string{
		"ok",
		"entitled_but_unavailable",
		"access_withdrawn",
		"not_found",
	}

	for i := range fixtureSecrets {
		wantRow, ok := fixtureSecrets[i].(map[string]any)
		if !ok {
			t.Fatalf("fixture secrets[%d] is not a JSON object", i)
		}
		gotRow, ok := gotSecrets[i].(map[string]any)
		if !ok {
			t.Fatalf("marshaled secrets[%d] is not a JSON object", i)
		}

		if gotRow["status"] != wantStatuses[i] {
			t.Errorf("secrets[%d]: expected status %q, got %v", i, wantStatuses[i], gotRow["status"])
		}

		// Every field emitted by hub marshaling must exist in the fixture with
		// the exact same name and value.
		for k, gotVal := range gotRow {
			wantVal, exists := wantRow[k]
			if !exists {
				t.Errorf("secrets[%d]: hub marshaled unexpected field %q (value %v) not present in fixture", i, k, gotVal)
				continue
			}
			if !reflect.DeepEqual(gotVal, wantVal) {
				t.Errorf("secrets[%d].%s: got %#v, want %#v", i, k, gotVal, wantVal)
			}
		}

		// Every field in the fixture must either match the marshaled field or
		// be an empty omitempty field ("value" / "error") omitted on the wire.
		for k, wantVal := range wantRow {
			gotVal, exists := gotRow[k]
			if !exists {
				if (k == "value" || k == "error") && wantVal == "" {
					continue
				}
				t.Errorf("secrets[%d]: fixture field %q (value %#v) missing from hub marshaled output", i, k, wantVal)
				continue
			}
			if !reflect.DeepEqual(gotVal, wantVal) {
				t.Errorf("secrets[%d].%s: got %#v, want %#v", i, k, gotVal, wantVal)
			}
		}
	}

	var roundTripped secretFetchResponse
	if err := json.Unmarshal(marshaled, &roundTripped); err != nil {
		t.Fatalf("failed to round-trip unmarshal marshaled JSON: %v", err)
	}
	if !reflect.DeepEqual(roundTripped, fixtureResp) {
		t.Errorf("round-tripped hub response does not match decoded fixture:\ngot:  %+v\nwant: %+v", roundTripped, fixtureResp)
	}
}
