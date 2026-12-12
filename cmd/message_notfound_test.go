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

package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
)

// newAgentNotFoundHub returns a hub whose project-scoped agent message
// endpoint answers 404 agent_not_found, as the real hub does for a deleted or
// reaped agent (pkg/hub/handlers_projects_core.go).
func newAgentNotFoundHub(t *testing.T) *httptest.Server {
	t.Helper()
	return newNotFoundHub(t, `{"error":{"code":"agent_not_found","message":"Agent \"ghost\" not found in project"}}`)
}

// newNotFoundHub returns a hub that answers every request 404 with body.
func newNotFoundHub(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(body))
	}))
}

// assertAgentNotFoundRendering checks the same-project 404 rendering for
// ptone/scion#631: the error names the agent as not found, carries no
// hub-check hint, does not trigger the Usage block, and is returned (so
// Execute exits 1).
func assertAgentNotFoundRendering(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err, "a send to a missing agent must return an error (non-zero exit)")
	msg := err.Error()
	assert.True(t, strings.HasPrefix(msg, "agent 'ghost' not found"), "error should lead with the missing agent: %q", msg)
	assert.Contains(t, msg, `Agent "ghost" not found in project`, "hub message should be kept as the cause")
	assert.NotContains(t, msg, "scion hub status", "a 404 must not get the hub-check hint")
	assert.True(t, apiclient.IsNotFoundError(err), "the APIError should remain reachable via errors.As")
	assert.False(t, showUsageForError(messageCmd, err, true), "a hub 404 must not print the Usage block")
}

func TestSendMessageViaHub_AgentNotFound(t *testing.T) {
	orig := saveMessageTestState()
	defer orig.restore()
	t.Setenv("SCION_AGENT_ID", "")
	t.Setenv("SCION_AGENT_NAME", "")

	server := newAgentNotFoundHub(t)
	defer server.Close()
	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-631"}

	err = sendMessageViaHub(hubCtx, "ghost", "hello", false, false)
	assertAgentNotFoundRendering(t, err)
}

func TestSendMessageViaConversation_AgentNotFound(t *testing.T) {
	ref := &messaging.Reference{Kind: messaging.RefAgent, Value: "ghost", Raw: "@ghost"}

	t.Run("human CLI @agent", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		t.Setenv("SCION_AGENT_ID", "")
		t.Setenv("SCION_AGENT_NAME", "")

		server := newAgentNotFoundHub(t)
		defer server.Close()
		client, err := hubclient.New(server.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-631"}

		err = sendMessageViaConversation(hubCtx, ref, "hello", false, false, nil)
		assertAgentNotFoundRendering(t, err)
	})

	t.Run("agent context @agent", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		t.Setenv("SCION_AGENT_ID", "sender-uuid")
		t.Setenv("SCION_AGENT_NAME", "sender-agent")

		server := newAgentNotFoundHub(t)
		defer server.Close()
		client, err := hubclient.New(server.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-631"}

		err = sendMessageViaConversation(hubCtx, ref, "hello", false, false, nil)
		assertAgentNotFoundRendering(t, err)
	})
}

// TestAgentMessageSend_OtherNotFoundKeepsGenericWording pins that only the
// hub's agent_not_found code is reported as a missing agent. A generic 404
// (stale project ID → "Project not found", or a bare 404 from an older hub or
// a proxy) keeps the generic wording, still without hint or Usage.
func TestAgentMessageSend_OtherNotFoundKeepsGenericWording(t *testing.T) {
	bodies := map[string]string{
		"project not found": `{"error":{"code":"not_found","message":"Project not found"}}`,
		"bare 404":          `not found`,
	}
	ref := &messaging.Reference{Kind: messaging.RefAgent, Value: "ghost", Raw: "@ghost"}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			orig := saveMessageTestState()
			defer orig.restore()
			t.Setenv("SCION_AGENT_ID", "")
			t.Setenv("SCION_AGENT_NAME", "")

			server := newNotFoundHub(t, body)
			defer server.Close()
			client, err := hubclient.New(server.URL)
			require.NoError(t, err)
			hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-631"}

			for _, send := range []func() error{
				func() error { return sendMessageViaHub(hubCtx, "ghost", "hello", false, false) },
				func() error { return sendMessageViaConversation(hubCtx, ref, "hello", false, false, nil) },
			} {
				err := send()
				require.Error(t, err)
				msg := err.Error()
				assert.Contains(t, msg, "failed to send message to agent 'ghost' via Hub")
				assert.NotContains(t, msg, "agent 'ghost' not found")
				assert.NotContains(t, msg, "scion hub status")
				assert.False(t, showUsageForError(messageCmd, err, true))
			}
		})
	}
}

func assertAgentDeletedRendering(t *testing.T, err error, agentName string, deletedAt time.Time) {
	t.Helper()
	require.Error(t, err, "a send to a deleted agent must return an error (non-zero exit)")
	msg := err.Error()
	wantPrefix := "agent '" + agentName + "' was deleted at " + deletedAt.UTC().Format(time.RFC3339) + "; message not sent"
	assert.True(t, strings.HasPrefix(msg, wantPrefix), "error should report deletion and timestamp: got %q, want prefix %q", msg, wantPrefix)
	assert.NotContains(t, msg, "scion hub status", "a 404 must not get the hub-check hint")
	assert.True(t, apiclient.IsNotFoundError(err), "the APIError should remain reachable via errors.As")
	assert.False(t, showUsageForError(messageCmd, err, true), "a hub 404 must not print the Usage block")
}

func TestSendMessage_DeletedAgentReportsDeletedAt(t *testing.T) {
	deletedAt := time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC)

	newDeletedHub := func(t *testing.T) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var listCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-631/agents" {
				listCalls.Add(1)
				assert.Equal(t, "true", r.URL.Query().Get("includeDeleted"))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"agents": []hubclient.Agent{
						{ID: "ag-deleted", Slug: "ghost", Name: "ghost", DeletedAt: deletedAt},
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"agent_not_found","message":"Agent \"ghost\" not found in project"}}`))
		}))
		return srv, &listCalls
	}

	ref := &messaging.Reference{Kind: messaging.RefAgent, Value: "ghost", Raw: "@ghost"}

	t.Run("sendMessageViaHub", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		t.Setenv("SCION_AGENT_ID", "")
		t.Setenv("SCION_AGENT_NAME", "")

		srv, listCalls := newDeletedHub(t)
		defer srv.Close()
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-631"}

		err = sendMessageViaHub(hubCtx, "ghost", "hello", false, false)
		assertAgentDeletedRendering(t, err, "ghost", deletedAt)
		assert.Equal(t, int32(1), listCalls.Load())
	})

	t.Run("sendMessageViaConversation human CLI @agent", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		t.Setenv("SCION_AGENT_ID", "")
		t.Setenv("SCION_AGENT_NAME", "")

		srv, listCalls := newDeletedHub(t)
		defer srv.Close()
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-631"}

		err = sendMessageViaConversation(hubCtx, ref, "hello", false, false, nil)
		assertAgentDeletedRendering(t, err, "ghost", deletedAt)
		assert.Equal(t, int32(1), listCalls.Load())
	})

	t.Run("sendMessageViaConversation agent context @agent", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		t.Setenv("SCION_AGENT_ID", "sender-uuid")
		t.Setenv("SCION_AGENT_NAME", "sender-agent")

		srv, listCalls := newDeletedHub(t)
		defer srv.Close()
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-631"}

		err = sendMessageViaConversation(hubCtx, ref, "hello", false, false, nil)
		assertAgentDeletedRendering(t, err, "ghost", deletedAt)
		assert.Equal(t, int32(1), listCalls.Load())
	})
}

func TestSendMessage_UnknownNameKeepsNotFoundWhenOtherDeletedExist(t *testing.T) {
	orig := saveMessageTestState()
	defer orig.restore()
	t.Setenv("SCION_AGENT_ID", "")
	t.Setenv("SCION_AGENT_NAME", "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-631/agents" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents": []hubclient.Agent{
					{ID: "ag-other", Slug: "other-deleted", Name: "other-deleted", DeletedAt: time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)},
					{ID: "ag-live", Slug: "ghost", Name: "ghost"},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"agent_not_found","message":"Agent \"ghost\" not found in project"}}`))
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-631"}

	err = sendMessageViaHub(hubCtx, "ghost", "hello", false, false)
	assertAgentNotFoundRendering(t, err)
}

func TestSendMessage_DeletedAgentMostRecentAcrossPages(t *testing.T) {
	orig := saveMessageTestState()
	defer orig.restore()
	t.Setenv("SCION_AGENT_ID", "")
	t.Setenv("SCION_AGENT_NAME", "")

	older := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 12, 12, 16, 30, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-631/agents" {
			if r.URL.Query().Get("cursor") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"agents": []hubclient.Agent{
						{ID: "ag-old", Slug: "ghost", Name: "ghost", DeletedAt: older},
					},
					"nextCursor": "page-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents": []hubclient.Agent{
					{ID: "ag-new", Slug: "ghost", Name: "ghost", DeletedAt: newer},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"agent_not_found","message":"Agent \"ghost\" not found in project"}}`))
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-631"}

	err = sendMessageViaHub(hubCtx, "ghost", "hello", false, false)
	assertAgentDeletedRendering(t, err, "ghost", newer)
}

func TestSendMessage_DeletedLookupForbiddenFallsBackToNotFound(t *testing.T) {
	orig := saveMessageTestState()
	defer orig.restore()
	t.Setenv("SCION_AGENT_ID", "")
	t.Setenv("SCION_AGENT_NAME", "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-631/agents" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"forbidden"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"agent_not_found","message":"Agent \"ghost\" not found in project"}}`))
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-631"}

	err = sendMessageViaHub(hubCtx, "ghost", "hello", false, false)
	assertAgentNotFoundRendering(t, err)
}

func TestSendMessage_Other404SkipsDeletedLookup(t *testing.T) {
	orig := saveMessageTestState()
	defer orig.restore()
	t.Setenv("SCION_AGENT_ID", "")
	t.Setenv("SCION_AGENT_NAME", "")

	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-631/agents" {
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []hubclient.Agent{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Project not found"}}`))
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-631"}

	err = sendMessageViaHub(hubCtx, "ghost", "hello", false, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to send message to agent 'ghost' via Hub")
	assert.Equal(t, int32(0), listCalls.Load(), "non-agent_not_found 404 must not issue a deleted-agent lookup")
}
