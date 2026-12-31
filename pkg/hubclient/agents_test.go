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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentService_List_QueryParameters(t *testing.T) {
	projectID := "project-123"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("projectId") != projectID {
			t.Errorf("expected projectId %q, got %q", projectID, query.Get("projectId"))
		}
		if query.Get("groveId") != "" {
			t.Errorf("expected no groveId query param, got %q", query.Get("groveId"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents": []}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	_, err = client.Agents().List(context.Background(), &ListAgentsOptions{
		ProjectID: projectID,
	})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
}

func TestListAgentsPageLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := r.URL.Query().Get("limit")
		if limit != "25" {
			t.Errorf("expected limit=25 in query, got limit=%q", limit)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents": [], "totalCount": 0}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	opts := &ListAgentsOptions{}
	opts.Page.Limit = 25
	_, err = client.Agents().List(context.Background(), opts)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
}

func TestListAgentsPageLimitZeroOmitted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := r.URL.Query().Get("limit")
		if limit != "" {
			t.Errorf("expected no limit param when Limit=0, got limit=%q", limit)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents": [], "totalCount": 0}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	_, err = client.Agents().List(context.Background(), &ListAgentsOptions{})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
}

// TestAgentService_List_NewFilterQueryEncoding verifies the ownerId,
// ancestorId, harnessConfig, and id[] query params introduced for
// ptone/scion#2146 are encoded on the wire exactly as the Hub's listAgents
// handler expects (pkg/hub/handlers_agents_core.go's
// applyAgentAttributeAndRelationshipFilters).
func TestAgentService_List_NewFilterQueryEncoding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		assert.Equal(t, "owner-1", query.Get("ownerId"))
		assert.Equal(t, "ancestor-1", query.Get("ancestorId"))
		assert.Equal(t, "claude", query.Get("harnessConfig"))
		assert.ElementsMatch(t, []string{"id-1", "id-2"}, query["id"])
		assert.Equal(t, "root-1", query.Get("lineageRootId"))

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents": []}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	_, err = client.Agents().List(context.Background(), &ListAgentsOptions{
		OwnerID:       "owner-1",
		AncestorID:    "ancestor-1",
		HarnessConfig: "claude",
		IDs:           []string{"id-1", "id-2"},
		LineageRootID: "root-1",
	})
	require.NoError(t, err)
}

// TestAgentService_List_NewFiltersOmittedWhenUnset verifies the new query
// params are absent from the request entirely when unset, matching every
// other optional filter's omitempty-style behavior. This matters because an
// empty (but present) "id" param set is meaningfully different server-side
// from an absent one (store.AgentFilter.IDs: nil vs. empty-non-nil).
func TestAgentService_List_NewFiltersOmittedWhenUnset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		assert.Empty(t, query.Get("ownerId"))
		assert.Empty(t, query.Get("ancestorId"))
		assert.Empty(t, query.Get("harnessConfig"))
		assert.Empty(t, query.Get("lineageRootId"))
		_, hasID := query["id"]
		assert.False(t, hasID, "id param must be entirely absent, not present-but-empty")

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents": []}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	_, err = client.Agents().List(context.Background(), &ListAgentsOptions{})
	require.NoError(t, err)
}

// TestProjectAgentService_List_NewFilterQueryEncoding is the project-scoped
// counterpart: cmd/list.go's default (non-`--all`) path calls
// ProjectAgents(projectID), so its query encoding must not drift from the
// global Agents() path above.
func TestProjectAgentService_List_NewFilterQueryEncoding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		assert.Equal(t, "owner-1", query.Get("ownerId"))
		assert.Equal(t, "ancestor-1", query.Get("ancestorId"))
		assert.Equal(t, "claude", query.Get("harnessConfig"))
		assert.ElementsMatch(t, []string{"id-1", "id-2"}, query["id"])
		assert.Equal(t, "root-1", query.Get("lineageRootId"))

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents": []}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	_, err = client.ProjectAgents("project-123").List(context.Background(), &ListAgentsOptions{
		OwnerID:       "owner-1",
		AncestorID:    "ancestor-1",
		HarnessConfig: "claude",
		IDs:           []string{"id-1", "id-2"},
		LineageRootID: "root-1",
	})
	require.NoError(t, err)
}

func TestSubscriptionService_List_QueryParameters(t *testing.T) {
	projectID := "project-123"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("projectId") != projectID {
			t.Errorf("expected projectId %q, got %q", projectID, query.Get("projectId"))
		}
		if query.Get("groveId") != "" {
			t.Errorf("expected no groveId query param, got %q", query.Get("groveId"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	_, err = client.Subscriptions().List(context.Background(), &ListSubscriptionsOptions{
		ProjectID: projectID,
	})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
}

func TestSubscriptionTemplateService_List_QueryParameters(t *testing.T) {
	projectID := "project-123"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("projectId") != projectID {
			t.Errorf("expected projectId %q, got %q", projectID, query.Get("projectId"))
		}
		if query.Get("groveId") != "" {
			t.Errorf("expected no groveId query param, got %q", query.Get("groveId"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	_, err = client.SubscriptionTemplates().List(context.Background(), projectID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
}

func TestRuntimeBrokerService_List_QueryParameters(t *testing.T) {
	projectID := "project-123"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("projectId") != projectID {
			t.Errorf("expected projectId %q, got %q", projectID, query.Get("projectId"))
		}
		if query.Get("groveId") != "" {
			t.Errorf("expected no groveId query param, got %q", query.Get("groveId"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"brokers": []}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	_, err = client.RuntimeBrokers().List(context.Background(), &ListBrokersOptions{
		ProjectID: projectID,
	})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// OutboundMessageRequest serialization
// ---------------------------------------------------------------------------

func TestOutboundMessageRequest_JSONRoundTrip(t *testing.T) {
	req := OutboundMessageRequest{
		Recipient:       "user:alice",
		RecipientID:     "uid-1",
		Msg:             "hello",
		Type:            "instruction",
		Urgent:          true,
		Attachments:     []string{"/tmp/a.txt"},
		Metadata:        map[string]string{"k": "v"},
		ConversationID:  "conv-1",
		ConversationRef: "",
		Wake:            true,
	}
	data, err := json.Marshal(req)
	require.NoError(t, err)

	// Verify key wire names match what the hub expects.
	assert.Contains(t, string(data), `"recipient":"user:alice"`)
	assert.Contains(t, string(data), `"recipient_id":"uid-1"`)
	assert.Contains(t, string(data), `"msg":"hello"`)
	assert.Contains(t, string(data), `"type":"instruction"`)
	assert.Contains(t, string(data), `"urgent":true`)
	assert.Contains(t, string(data), `"wake":true`)
	assert.Contains(t, string(data), `"conversation_id":"conv-1"`)

	// Round-trip.
	var decoded OutboundMessageRequest
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, req, decoded)
}

func TestOutboundMessageRequest_OmitEmpty(t *testing.T) {
	// A minimal request should only carry the required msg field and omit
	// all zero-valued optional fields.
	req := OutboundMessageRequest{Msg: "hi"}
	data, err := json.Marshal(req)
	require.NoError(t, err)

	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &m))

	// Required.
	assert.Equal(t, "hi", m["msg"])

	// Optional fields must be absent (omitempty).
	for _, key := range []string{
		"recipient", "recipient_id", "type", "urgent",
		"attachments", "channel", "thread_id", "metadata",
		"conversation_id", "conversation_ref", "wake",
	} {
		_, present := m[key]
		assert.False(t, present, "expected %q to be omitted from JSON", key)
	}
}

// ---------------------------------------------------------------------------
// OutboundMessageResult serialization
// ---------------------------------------------------------------------------

func TestOutboundMessageResult_JSONRoundTrip(t *testing.T) {
	result := OutboundMessageResult{
		MessageID:   "msg-uuid-1",
		Status:      "sent",
		Recipient:   "agent:builder",
		RecipientID: "aid-42",
	}
	data, err := json.Marshal(result)
	require.NoError(t, err)

	assert.Contains(t, string(data), `"message_id":"msg-uuid-1"`)
	assert.Contains(t, string(data), `"status":"sent"`)
	assert.Contains(t, string(data), `"recipient":"agent:builder"`)
	assert.Contains(t, string(data), `"recipient_id":"aid-42"`)

	var decoded OutboundMessageResult
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, result, decoded)
}

// ---------------------------------------------------------------------------
// SendOutboundMessage HTTP tests
// ---------------------------------------------------------------------------

func TestSendOutboundMessage_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request method and path.
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/agents/agent-1/outbound-message", r.URL.Path)

		// Verify request body includes all fields.
		var req OutboundMessageRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "hello world", req.Msg)
		assert.Equal(t, "instruction", req.Type)
		assert.True(t, req.Urgent)
		assert.True(t, req.Wake)
		assert.Equal(t, "conv:abc", req.ConversationRef)
		assert.Equal(t, []string{"/tmp/file.txt"}, req.Attachments)

		// Write success response matching hub's wire format.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"message_id":   "msg-uuid-123",
			"status":       "sent",
			"recipient":    "user:alice",
			"recipient_id": "uid-alice",
			// ptone/scion#2026: the hub reports the resolved conversation.
			"conversation_id": "conv-uuid-9",
		})
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	result, err := client.Agents().SendOutboundMessage(context.Background(), "agent-1", &OutboundMessageRequest{
		Msg:             "hello world",
		Type:            "instruction",
		Urgent:          true,
		Wake:            true,
		ConversationRef: "conv:abc",
		Attachments:     []string{"/tmp/file.txt"},
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "msg-uuid-123", result.MessageID)
	assert.Equal(t, "sent", result.Status)
	assert.Equal(t, "user:alice", result.Recipient)
	assert.Equal(t, "uid-alice", result.RecipientID)
	assert.Equal(t, "conv-uuid-9", result.ConversationID)
}

func TestSendOutboundMessage_ProjectScoped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify the project-scoped path.
		assert.Equal(t, "/api/v1/projects/proj-42/agents/agent-1/outbound-message", r.URL.Path)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"message_id":   "msg-uuid-456",
			"status":       "sent",
			"recipient":    "agent:target",
			"recipient_id": "aid-target",
		})
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	result, err := client.ProjectAgents("proj-42").SendOutboundMessage(
		context.Background(), "agent-1", &OutboundMessageRequest{Msg: "ping"})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "msg-uuid-456", result.MessageID)
}

func TestSendOutboundMessage_NonOKError(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantCode   string
		wantMsg    string
	}{
		{
			name:       "rate limited",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"code":"rate_limited","message":"send rate limit exceeded (30 messages per minute); retry in 12s"}}`,
			wantCode:   "rate_limited",
			wantMsg:    "send rate limit exceeded",
		},
		{
			name:       "forbidden",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":"message_denied","message":"Message delivery denied","details":{"reason":"mode_denied"}}}`,
			wantCode:   "message_denied",
			wantMsg:    "Message delivery denied",
		},
		{
			name:       "unprocessable entity",
			statusCode: http.StatusUnprocessableEntity,
			body:       `{"error":{"code":"validation_error","message":"message exceeds 100000 character limit"}}`,
			wantCode:   "validation_error",
			wantMsg:    "message exceeds 100000 character limit",
		},
		{
			name:       "internal server error",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":{"code":"internal_error","message":"Failed to persist message"}}`,
			wantCode:   "internal_error",
			wantMsg:    "Failed to persist message",
		},
		{
			name:       "bad request plain text body",
			statusCode: http.StatusBadRequest,
			body:       `not json at all`,
			wantCode:   "invalid_request",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			client, err := New(server.URL)
			require.NoError(t, err)

			result, err := client.Agents().SendOutboundMessage(
				context.Background(), "agent-1", &OutboundMessageRequest{Msg: "test"})
			assert.Nil(t, result)
			require.Error(t, err)

			// The error should be an *apiclient.APIError with the expected code.
			var apiErr *apiError
			if assert.ErrorAs(t, err, &apiErr) {
				assert.Equal(t, tt.statusCode, apiErr.StatusCode)
				assert.Equal(t, tt.wantCode, apiErr.Code)
				if tt.wantMsg != "" {
					assert.Contains(t, apiErr.Message, tt.wantMsg)
				}
			}
		})
	}
}

// TestAgentService_GetLogs_RuntimeLogsUnsupported verifies that the hub's
// 501/runtime_logs_unsupported response (pkg/hub/handlers_logs.go, the
// passthrough for a runtime returning pkg/runtime.ErrLogsNotSupported)
// reaches the CLI's error value intact: same status, same code, same fixed
// message, no re-wrapping. This is what cmd/logs.go's getHubLogs returns
// verbatim to the caller in hub mode, so this is also what "scion logs"
// prints.
func TestAgentService_GetLogs_RuntimeLogsUnsupported(t *testing.T) {
	const fixedMessage = "agent logs are not available on this runtime"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"error":{"code":"runtime_logs_unsupported","message":"` + fixedMessage + `"}}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	logs, err := client.Agents().GetLogs(context.Background(), "agent-1", nil)
	assert.Empty(t, logs)
	require.Error(t, err)

	var apiErr *apiError
	if assert.ErrorAs(t, err, &apiErr) {
		assert.Equal(t, http.StatusNotImplemented, apiErr.StatusCode)
		assert.Equal(t, "runtime_logs_unsupported", apiErr.Code)
		assert.Equal(t, fixedMessage, apiErr.Message)
		// No runtime-specific scope or workload identifiers leak through
		// the passthrough.
		assert.NotContains(t, apiErr.Error(), "namespace")
		assert.NotContains(t, apiErr.Error(), "pod")
	}
}

// apiError is a local type alias so the test can assert on apiclient.APIError
// fields without importing apiclient (which would create a test-only import
// from within the hubclient package).
type apiError = apiclient.APIError

func TestCreateAgentRequest_UnmarshalJSON(t *testing.T) {
	t.Run("unmarshal legacy groveId field is not honored", func(t *testing.T) {
		data := `{"name":"agent1","groveId":"g1"}`
		var req CreateAgentRequest
		if err := json.Unmarshal([]byte(data), &req); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if req.ProjectID != "" {
			t.Errorf("ProjectID = %q, want empty (legacy groveId must not be honored)", req.ProjectID)
		}
	})
}

func TestCreateAgentRequest_GCPIdentity_JSONRoundTrip(t *testing.T) {
	req := CreateAgentRequest{
		GCPIdentity: &GCPIdentityConfig{
			MetadataMode:     "assign",
			ServiceAccountID: "sa-123",
		},
	}
	data, err := json.Marshal(req)
	require.NoError(t, err)
	// Verify the JSON keys match what the hub expects.
	assert.Contains(t, string(data), `"metadata_mode":"assign"`)
	assert.Contains(t, string(data), `"service_account_id":"sa-123"`)
	// Round-trip.
	var decoded CreateAgentRequest
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, "assign", decoded.GCPIdentity.MetadataMode)
	assert.Equal(t, "sa-123", decoded.GCPIdentity.ServiceAccountID)
}

// ReissueScopes posts the re-issue body to the agent's reset-auth route and
// decodes the result.
func TestProjectAgentService_ReissueScopes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/projects/project-123/agents/agent-1/reset-auth", r.URL.Path)
		var body map[string]bool
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]bool{"reissue_scopes": true, "dry_run": true}, body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"op_id":"op-1","dry_run":true,"added":["project:artifact:read"],"removed":[],"role_before":"full","role_after":"full"}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)
	reissuer, ok := client.ProjectAgents("project-123").(ScopeReissuer)
	require.True(t, ok)
	res, err := reissuer.ReissueScopes(context.Background(), "agent-1", true)
	require.NoError(t, err)
	assert.True(t, res.DryRun)
	assert.Equal(t, []string{"project:artifact:read"}, res.Added)
	assert.Equal(t, "op-1", res.OpID)
}

// ReissueScopesAll posts to the admin reset-auth-all route, dry run unless
// apply is set.
func TestAgentService_ReissueScopesAll(t *testing.T) {
	for _, apply := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/admin/agents/reset-auth-all", r.URL.Path)
			var body map[string]bool
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]bool{"reissue_scopes": true, "dry_run": !apply}, body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"batch_op_id":"b-1","dry_run":true,"total":2,"agents":[{"id":"a1","outcome":"changed"}]}`))
		}))
		client, err := New(server.URL)
		require.NoError(t, err)
		reissuer, ok := client.Agents().(BulkScopeReissuer)
		require.True(t, ok)
		res, err := reissuer.ReissueScopesAll(context.Background(), apply)
		require.NoError(t, err)
		assert.Equal(t, 2, res.Total)
		assert.Equal(t, "changed", res.Agents[0].Outcome)
		server.Close()
	}
}

func TestAgentService_Get_DecodesHarnessCapabilities(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/agents/agent-1", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id": "agent-1",
			"slug": "agent-1",
			"name": "Agent 1",
			"phase": "running",
			"resolvedHarness": "generic",
			"harnessCapabilities": {
				"harness": "generic",
				"resume": {
					"support": "no",
					"reason": "Generic harness does not support session resume"
				}
			}
		}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)
	got, err := client.Agents().Get(context.Background(), "agent-1")
	require.NoError(t, err)
	assert.Equal(t, "generic", got.ResolvedHarness)
	require.NotNil(t, got.HarnessCapabilities)
	assert.Equal(t, "generic", got.HarnessCapabilities.Harness)
	assert.Equal(t, "no", string(got.HarnessCapabilities.Resume.Support))
	assert.Equal(t, "Generic harness does not support session resume", got.HarnessCapabilities.Resume.Reason)
}

func TestAgentService_List_IncludeCapabilitiesComposesWithAuthority(t *testing.T) {
	var gotInclude []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotInclude = append(gotInclude, r.URL.Query().Get("include"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents":[{"id":"a1","slug":"a1","resolvedHarness":"claude","harnessCapabilities":{"harness":"claude","resume":{"support":"yes"}}}]}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	for _, svc := range []AgentService{client.Agents(), client.ProjectAgents("project-1")} {
		gotInclude = nil
		resp, err := svc.List(context.Background(), &ListAgentsOptions{IncludeCapabilities: true})
		require.NoError(t, err)
		assert.Equal(t, []string{"capabilities"}, gotInclude)
		require.Len(t, resp.Agents, 1)
		assert.Equal(t, "claude", resp.Agents[0].ResolvedHarness)
		require.NotNil(t, resp.Agents[0].HarnessCapabilities)
		assert.Equal(t, "yes", string(resp.Agents[0].HarnessCapabilities.Resume.Support))

		gotInclude = nil
		_, err = svc.List(context.Background(), &ListAgentsOptions{IncludeAuthority: true, IncludeCapabilities: true})
		require.NoError(t, err)
		assert.Equal(t, []string{"authority,capabilities"}, gotInclude)

		gotInclude = nil
		_, err = svc.List(context.Background(), &ListAgentsOptions{})
		require.NoError(t, err)
		assert.Equal(t, []string{""}, gotInclude)
	}
}

func TestAgentService_List_IncludeDecisions(t *testing.T) {
	var gotInclude []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotInclude = append(gotInclude, r.URL.Query().Get("include"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents":[{"id":"a1","slug":"a1","decisions":{"state":"open","openCount":2,"answeredCount":1}},{"id":"a2","slug":"a2","decisions":{"state":"answered","openCount":0,"answeredCount":1}},{"id":"a3","slug":"a3"}]}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	for _, svc := range []AgentService{client.Agents(), client.ProjectAgents("project-1")} {
		gotInclude = nil
		resp, err := svc.List(context.Background(), &ListAgentsOptions{IncludeDecisions: true})
		require.NoError(t, err)
		assert.Equal(t, []string{"decisions"}, gotInclude)
		require.Len(t, resp.Agents, 3)
		assert.Equal(t, &api.AgentDecisionSummary{State: api.AgentDecisionStateOpen, OpenCount: 2, AnsweredCount: 1}, resp.Agents[0].Decisions)
		assert.Equal(t, &api.AgentDecisionSummary{State: api.AgentDecisionStateAnswered, OpenCount: 0, AnsweredCount: 1}, resp.Agents[1].Decisions)
		assert.Nil(t, resp.Agents[2].Decisions)

		gotInclude = nil
		_, err = svc.List(context.Background(), &ListAgentsOptions{
			IncludeAuthority:    true,
			IncludeCapabilities: true,
			IncludeDecisions:    true,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"authority,capabilities,decisions"}, gotInclude)
	}
}

func TestSendStructuredMessageWithOptions_ThreadRefSerialization(t *testing.T) {
	var captured []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		captured = append(captured, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message_id":"m-1","status":"sent"}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	msg := messages.NewInstruction("user:alice@example.com", "agent:bot", "hello from gchat")

	// With ThreadRef set: serialized as top-level "thread_ref", no legacy channel/thread_id.
	_, err = client.ProjectAgents("proj-1").SendStructuredMessageWithOptions(
		context.Background(), "bot", msg, SendMessageOptions{ThreadRef: "spaces/AAA/threads/t1"},
	)
	require.NoError(t, err)

	// With ThreadRef empty: "thread_ref" is omitted.
	_, err = client.ProjectAgents("proj-1").SendStructuredMessageWithOptions(
		context.Background(), "bot", msg, SendMessageOptions{},
	)
	require.NoError(t, err)

	require.Len(t, captured, 2)

	assert.Equal(t, "spaces/AAA/threads/t1", captured[0]["thread_ref"])
	assert.NotContains(t, captured[0], "channel")
	assert.NotContains(t, captured[0], "thread_id")
	sm0, ok := captured[0]["structured_message"].(map[string]any)
	require.True(t, ok, "structured_message must be an object")
	assert.NotContains(t, sm0, "channel")
	assert.NotContains(t, sm0, "thread_id")

	assert.NotContains(t, captured[1], "thread_ref")
}

func TestSendStructuredMessageWithOptions_ReplyToSerialization(t *testing.T) {
	var captured []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		captured = append(captured, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message_id":"m-1","status":"sent"}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	msg := messages.NewInstruction("agent:builder", "agent:reviewer", "answering your question")
	parentID := "11111111-1111-4111-8111-111111111111"

	_, err = client.ProjectAgents("proj-1").SendStructuredMessageWithOptions(
		context.Background(), "reviewer", msg, SendMessageOptions{ReplyToMessageID: parentID},
	)
	require.NoError(t, err)

	_, err = client.ProjectAgents("proj-1").SendStructuredMessageWithOptions(
		context.Background(), "reviewer", msg, SendMessageOptions{},
	)
	require.NoError(t, err)

	require.Len(t, captured, 2)
	assert.Equal(t, parentID, captured[0]["reply_to_message_id"])
	assert.NotContains(t, captured[1], "reply_to_message_id")
}

func TestCreateAgentResponse_ProvisionedAndProjectSlug(t *testing.T) {
	tests := []struct {
		name            string
		body            string
		wantProvisioned *bool
		wantProjectSlug string
	}{
		{
			name:            "provisioned true with projectSlug",
			body:            `{"agent":{"id":"a1","slug":"a1","name":"a1","projectSlug":"my-proj"},"provisioned":true}`,
			wantProvisioned: ptrBool(true),
			wantProjectSlug: "my-proj",
		},
		{
			name:            "provisioned false with warnings",
			body:            `{"agent":{"id":"a2","slug":"a2","name":"a2","projectSlug":"my-proj"},"provisioned":false,"warnings":["Failed to provision on runtime broker: dial error"]}`,
			wantProvisioned: ptrBool(false),
			wantProjectSlug: "my-proj",
		},
		{
			name:            "older hub omits provisioned and projectSlug",
			body:            `{"agent":{"id":"a3","slug":"a3","name":"a3"}}`,
			wantProvisioned: nil,
			wantProjectSlug: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client, err := New(server.URL)
			require.NoError(t, err)

			resp, err := client.Agents().Create(context.Background(), &CreateAgentRequest{
				Name:          "a1",
				ProjectID:     "proj-1",
				ProvisionOnly: true,
			})
			require.NoError(t, err)
			require.NotNil(t, resp.Agent)
			assert.Equal(t, tc.wantProjectSlug, resp.Agent.ProjectSlug)
			if tc.wantProvisioned == nil {
				assert.Nil(t, resp.Provisioned)
			} else {
				require.NotNil(t, resp.Provisioned)
				assert.Equal(t, *tc.wantProvisioned, *resp.Provisioned)
			}
		})
	}
}

func ptrBool(v bool) *bool { return &v }

func TestCreateAgentResponse_BrokerSelectionTier(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantTier string
	}{
		{
			name:     "explicit",
			body:     `{"agent":{"id":"a1","slug":"a1","name":"a1"},"brokerSelectionTier":"explicit"}`,
			wantTier: api.BrokerSelectionTierExplicit,
		},
		{
			name:     "project_default",
			body:     `{"agent":{"id":"a2","slug":"a2","name":"a2"},"brokerSelectionTier":"project_default"}`,
			wantTier: api.BrokerSelectionTierProjectDefault,
		},
		{
			name:     "hub_default",
			body:     `{"agent":{"id":"a3","slug":"a3","name":"a3"},"brokerSelectionTier":"hub_default"}`,
			wantTier: api.BrokerSelectionTierHubDefault,
		},
		{
			name:     "auto",
			body:     `{"agent":{"id":"a4","slug":"a4","name":"a4"},"brokerSelectionTier":"auto"}`,
			wantTier: api.BrokerSelectionTierAuto,
		},
		{
			name:     "omitted for managed or older hub",
			body:     `{"agent":{"id":"a5","slug":"a5","name":"a5"}}`,
			wantTier: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client, err := New(server.URL)
			require.NoError(t, err)

			resp, err := client.Agents().Create(context.Background(), &CreateAgentRequest{
				Name:      "a1",
				ProjectID: "proj-1",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantTier, resp.BrokerSelectionTier)
		})
	}
}
