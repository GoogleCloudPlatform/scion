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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadBoundedCreateAgentRequest_UnknownTopLevelFields(t *testing.T) {
	noopProjectID := func(string) error { return nil }

	t.Run("rejects unknown top-level fields and names the offending field", func(t *testing.T) {
		cases := []struct {
			name        string
			body        string
			onProjectID func(string) error
			wantField   string
		}{
			{
				name:        "top-level env on /api/v1/agents",
				body:        `{"name":"a1","projectId":"proj-1","env":{"FOO":"bar"}}`,
				onProjectID: noopProjectID,
				wantField:   "env",
			},
			{
				name:        "top-level env on project-scoped route",
				body:        `{"name":"a1","env":{"FOO":"bar"}}`,
				onProjectID: nil,
				wantField:   "env",
			},
			{
				name:        "removed annotations field",
				body:        `{"name":"a1","projectId":"proj-1","annotations":{"k":"v"}}`,
				onProjectID: noopProjectID,
				wantField:   "annotations",
			},
			{
				name:        "empty-string top-level key",
				body:        `{"":1,"name":"a1","projectId":"proj-1"}`,
				onProjectID: noopProjectID,
				wantField:   "",
			},
			{
				name:        "arbitrary unknown field before projectId",
				body:        `{"unexpectedField":true,"name":"a1","projectId":"proj-1"}`,
				onProjectID: noopProjectID,
				wantField:   "unexpectedField",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(tc.body))
				rec := httptest.NewRecorder()
				var dst CreateAgentRequest

				ok := readBoundedCreateAgentRequest(rec, req, &dst, tc.onProjectID)
				assert.False(t, ok)
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				var errResp ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, ErrCodeInvalidRequest, errResp.Error.Code)
				assert.Contains(t, errResp.Error.Message, `unknown field "`+tc.wantField+`"`)
			})
		}
	})

	t.Run("requires projectId before reporting unknown fields when onProjectID is set", func(t *testing.T) {
		body := `{"name":"a1","unknownProjectKey":"proj-1"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest

		ok := readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID)
		assert.False(t, ok)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
		assert.Contains(t, errResp.Error.Message, "projectId is required")
	})

	t.Run("bounds reported unknown field name length on rune boundary", func(t *testing.T) {
		cases := []struct {
			name string
			key  string
		}{
			{
				name: "long ASCII key",
				key:  strings.Repeat("x", 10_000),
			},
			{
				name: "long multi-byte UTF-8 key",
				key:  strings.Repeat("é", 100),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := `{"` + tc.key + `":1,"name":"a1","projectId":"proj-1"}`
				req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
				rec := httptest.NewRecorder()
				var dst CreateAgentRequest

				ok := readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID)
				assert.False(t, ok)
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Less(t, rec.Body.Len(), 512, "error response must remain bounded")
				var errResp ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, ErrCodeInvalidRequest, errResp.Error.Code)
				assert.Contains(t, errResp.Error.Message, "unknown field ")
				assert.Contains(t, errResp.Error.Message, "...")
			})
		}
	})

	t.Run("rejects trailing data after top-level JSON object", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{
				name: "second JSON object",
				body: `{"name":"a1","projectId":"proj-1"}{"env":{"FOO":"bar"}}`,
			},
			{
				name: "trailing garbage",
				body: `{"name":"a1","projectId":"proj-1"} trailing`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(tc.body))
				rec := httptest.NewRecorder()
				var dst CreateAgentRequest

				ok := readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID)
				assert.False(t, ok)
				assert.Equal(t, http.StatusBadRequest, rec.Code)
			})
		}

		// Trailing whitespace after a valid JSON object remains accepted.
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader("{\"name\":\"a1\",\"projectId\":\"proj-1\"} \n\t "))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest
		assert.True(t, readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID), rec.Body.String())
	})

	t.Run("accepts request with only known top-level fields", func(t *testing.T) {
		body := `{"name":"a1","projectId":"proj-1","template":"default","config":{"env":{"FOO":"bar"}}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest

		ok := readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID)
		require.True(t, ok, rec.Body.String())
		assert.Equal(t, "a1", dst.Name)
		assert.Equal(t, "proj-1", dst.ProjectID)
		assert.Equal(t, "default", dst.Template)
		require.NotNil(t, dst.Config)
		assert.Equal(t, "bar", dst.Config.Env["FOO"])
	})

	t.Run("allows nested unknown fields inside config", func(t *testing.T) {
		body := `{"name":"a1","projectId":"proj-1","config":{"env":{"FOO":"bar"},"nestedUnknownField":123}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest

		ok := readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID)
		require.True(t, ok, rec.Body.String())
		assert.Equal(t, "a1", dst.Name)
		require.NotNil(t, dst.Config)
		assert.Equal(t, "bar", dst.Config.Env["FOO"])
	})

	t.Run("matches known top-level fields case-insensitively like encoding/json", func(t *testing.T) {
		body := `{"NAME":"a1","ProjectID":"proj-1"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest

		ok := readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID)
		require.True(t, ok, rec.Body.String())
		assert.Equal(t, "a1", dst.Name)
		assert.Equal(t, "proj-1", dst.ProjectID)
	})
}

func TestCreateAgent_FirstPartyClientPayloadsPass(t *testing.T) {
	noopProjectID := func(string) error { return nil }

	t.Run("every exported JSON field on hubclient.CreateAgentRequest is accepted", func(t *testing.T) {
		rt := reflect.TypeOf(hubclient.CreateAgentRequest{})
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if name == "" {
				name = f.Name
			}
			assert.True(t, isKnownCreateAgentField(name), "hubclient.CreateAgentRequest field %s (json %q) is not accepted by hub.CreateAgentRequest", f.Name, name)
		}
	})

	t.Run("fully populated hubclient.CreateAgentRequest (CLI / a2a-bridge / chat-app)", func(t *testing.T) {
		clientReq := hubclient.CreateAgentRequest{
			Name:                    "cli-agent",
			ProjectID:               "proj-1",
			Template:                "default",
			HarnessConfig:           "claude",
			HarnessAuth:             "api-key",
			RuntimeBrokerID:         "broker-1",
			ManagedAgent:            false,
			Task:                    "do work",
			Branch:                  "feat/test",
			Workspace:               "/tmp/ws",
			Labels:                  map[string]string{"env": "test"},
			Config:                  &api.ScionConfig{Env: map[string]string{"FOO": "bar"}},
			Resume:                  true,
			ForceResume:             false,
			Attach:                  true,
			ProvisionOnly:           true,
			WorkspaceFiles:          []transfer.FileInfo{{Path: "README.md", Size: 10, Hash: "sha256:abc"}},
			GatherEnv:               true,
			Notify:                  true,
			AgentRole:               "baseline",
			NoAuth:                  true,
			MessageMode:             "project",
			SuspendPolicy:           "auto",
			GCPIdentity:             &hubclient.GCPIdentityConfig{MetadataMode: "block"},
			AcceptAsyncLaunch:       true,
			ExpectedRuntimeTargetID: "target-1",
			Secrets:                 []hubclient.AgentSecretInput{{Key: "API_KEY", Value: "val"}},
		}
		raw, err := json.Marshal(clientReq)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest
		assert.True(t, readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID), rec.Body.String())
	})

	t.Run("web client agent-create.ts full payload", func(t *testing.T) {
		webPayload := map[string]any{
			"name":              "web-agent",
			"projectId":         "proj-1",
			"notify":            true,
			"acceptAsyncLaunch": true,
			"template":          "default",
			"harnessConfig":     "claude",
			"runtimeBrokerId":   "broker-1",
			"task":              "implement feature",
			"suspendPolicy":     "never",
			"branch":            "feat/web",
			"agentRole":         "baseline",
			"messageMode":       "project",
			"labels":            map[string]string{"team": "eng"},
			"gcp_identity":      map[string]any{"metadata_mode": "block"},
			"config":            map[string]any{"env": map[string]string{"FOO": "bar"}},
			"secrets":           []map[string]any{{"key": "SECRET_1", "value": "abc"}},
		}
		raw, err := json.Marshal(webPayload)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest
		assert.True(t, readBoundedCreateAgentRequest(rec, req, &dst, noopProjectID), rec.Body.String())
	})

	t.Run("discord client payload", func(t *testing.T) {
		raw := []byte(`{"name":"discord-agent","template":"default","acceptAsyncLaunch":true}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/agents", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		var dst CreateAgentRequest
		assert.True(t, readBoundedCreateAgentRequest(rec, req, &dst, nil), rec.Body.String())
	})

	t.Run("web e2e harness and test-scripts payloads", func(t *testing.T) {
		payloads := []struct {
			name        string
			raw         string
			onProjectID func(string) error
		}{
			{
				name:        "e2e harness createTestAgent",
				raw:         `{"name":"e2e-agent-1","provisionOnly":true,"agentRole":"baseline","messageMode":"project"}`,
				onProjectID: nil,
			},
			{
				name:        "realtime-lifecycle-test and sse-curl-test",
				raw:         `{"name":"rt-agent-1","projectId":"proj-1","provisionOnly":true}`,
				onProjectID: noopProjectID,
			},
		}
		for _, tc := range payloads {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(tc.raw))
				rec := httptest.NewRecorder()
				var dst CreateAgentRequest
				assert.True(t, readBoundedCreateAgentRequest(rec, req, &dst, tc.onProjectID), rec.Body.String())
			})
		}
	})
}
