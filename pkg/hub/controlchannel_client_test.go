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
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestControlChannelBrokerClient_DeleteAgentSignsTunneledRequest(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_DeleteAgentSignsTunneledRequest)
}

func testControlChannelBrokerClient_DeleteAgentSignsTunneledRequest(t *testing.T, tr hubTunnelTransport) {
	tunnel := &mockControlChannelTunnel{connected: true}
	signer := &mockBrokerSigner{}
	client := &ControlChannelBrokerClient{
		manager: tr.wrap(t, tunnel),
		signer:  signer,
	}

	err := client.DeleteAgent(context.Background(), "broker-1", "unused", "agent-1", "", DeleteAgentOptions{DeleteFiles: true})
	if err != nil {
		t.Fatalf("DeleteAgent returned error: %v", err)
	}

	if !signer.called {
		t.Fatal("expected signer to be called")
	}
	if tunnel.lastRequest == nil {
		t.Fatal("expected tunneled request to be captured")
	}
	if got := headerValue(tunnel.lastRequest.Headers, apiclient.HeaderBrokerID); got != "broker-1" {
		t.Fatalf("expected %s header to be set, got %q", apiclient.HeaderBrokerID, got)
	}
	if got := headerValue(tunnel.lastRequest.Headers, apiclient.HeaderTimestamp); got == "" {
		t.Fatalf("expected %s header to be set", apiclient.HeaderTimestamp)
	}
	if got := headerValue(tunnel.lastRequest.Headers, apiclient.HeaderSignature); got == "" {
		t.Fatalf("expected %s header to be set", apiclient.HeaderSignature)
	}
	if got := tunnel.lastRequest.Method; got != http.MethodDelete {
		t.Fatalf("expected DELETE method, got %s", got)
	}
	if got := tunnel.lastRequest.Path; got != "/api/v1/agents/agent-1" {
		t.Fatalf("unexpected path: %s", got)
	}
	if got := tunnel.lastRequest.Query; got != "deleteFiles=true&removeBranch=false" {
		t.Fatalf("unexpected query: %s", got)
	}
}

func TestControlChannelBrokerClient_StartAgentSignsTunneledRequest(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_StartAgentSignsTunneledRequest)
}

func testControlChannelBrokerClient_StartAgentSignsTunneledRequest(t *testing.T, tr hubTunnelTransport) {
	tunnel := &mockControlChannelTunnel{connected: true}
	signer := &mockBrokerSigner{}
	client := &ControlChannelBrokerClient{
		manager: tr.wrap(t, tunnel),
		signer:  signer,
	}

	_, err := client.StartAgent(
		context.Background(),
		"broker-1",
		"unused",
		"agent-1",
		"project-id-1",
		"run task",
		"/tmp/project",
		"project-slug",
		"",
		"",
		"",
		nil,
		nil,
		nil,
		nil,
		false,
		false,
		StartExtras{},
	)
	if err != nil {
		t.Fatalf("StartAgent returned error: %v", err)
	}

	if !signer.called {
		t.Fatal("expected signer to be called")
	}
	if tunnel.lastRequest == nil {
		t.Fatal("expected tunneled request to be captured")
	}
	if got := headerValue(tunnel.lastRequest.Headers, apiclient.HeaderBrokerID); got != "broker-1" {
		t.Fatalf("expected %s header to be set, got %q", apiclient.HeaderBrokerID, got)
	}
	if got := tunnel.lastRequest.Method; got != http.MethodPost {
		t.Fatalf("expected POST method, got %s", got)
	}
	expectedPath := "/api/v1/agents/agent-1/start?projectId=project-id-1"
	if got := tunnel.lastRequest.Path; got != expectedPath {
		t.Fatalf("unexpected path: %s (expected %s)", got, expectedPath)
	}
}

// TestControlChannelBrokerClient_StartAgentSendsWorkspaceDispatchFields proves
// the control-channel transport writes StartExtras.Workspace's fields onto
// the wire the same way the HTTP transport does (GoogleCloudPlatform/scion#1931):
// gitClone (including its nested depth), branch, and workspaceMode, all via
// the shared applyStartExtras builder.
func TestControlChannelBrokerClient_StartAgentSendsWorkspaceDispatchFields(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_StartAgentSendsWorkspaceDispatchFields)
}

func testControlChannelBrokerClient_StartAgentSendsWorkspaceDispatchFields(t *testing.T, tr hubTunnelTransport) {
	tunnel := &mockControlChannelTunnel{connected: true}
	signer := &mockBrokerSigner{}
	client := &ControlChannelBrokerClient{
		manager: tr.wrap(t, tunnel),
		signer:  signer,
	}

	depth := 1
	extras := StartExtras{
		HubEndpoint: "https://hub.example.com",
		Workspace: WorkspaceDispatchSpec{
			GitClone:      &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main", Depth: &depth},
			Branch:        "feature-branch",
			WorkspaceMode: store.WorkspaceModeWorktreePerAgent,
		},
	}

	_, err := client.StartAgent(
		context.Background(), "broker-1", "unused", "agent-1", "project-id-1",
		"", "", "", "", "", "", nil, nil, nil, nil, false, false, extras,
	)
	if err != nil {
		t.Fatalf("StartAgent returned error: %v", err)
	}

	if tunnel.lastRequest == nil {
		t.Fatal("expected tunneled request to be captured")
	}
	var wire struct {
		HubEndpoint string `json:"hubEndpoint"`
		GitClone    struct {
			URL    string `json:"url"`
			Branch string `json:"branch"`
			Depth  int    `json:"depth"`
		} `json:"gitClone"`
		Branch        string `json:"branch"`
		WorkspaceMode string `json:"workspaceMode"`
	}
	if err := json.Unmarshal(tunnel.lastRequest.Body, &wire); err != nil {
		t.Fatalf("failed to unmarshal tunneled body: %v", err)
	}
	if wire.HubEndpoint != extras.HubEndpoint {
		t.Errorf("hubEndpoint = %q, want %q", wire.HubEndpoint, extras.HubEndpoint)
	}
	if wire.GitClone.URL != extras.Workspace.GitClone.URL {
		t.Errorf("gitClone.url = %q, want %q", wire.GitClone.URL, extras.Workspace.GitClone.URL)
	}
	if wire.GitClone.Branch != extras.Workspace.GitClone.Branch {
		t.Errorf("gitClone.branch = %q, want %q", wire.GitClone.Branch, extras.Workspace.GitClone.Branch)
	}
	if wire.GitClone.Depth != depth {
		t.Errorf("gitClone.depth = %d, want %d", wire.GitClone.Depth, depth)
	}
	if wire.Branch != extras.Workspace.Branch {
		t.Errorf("branch = %q, want %q", wire.Branch, extras.Workspace.Branch)
	}
	if wire.WorkspaceMode != extras.Workspace.WorkspaceMode {
		t.Errorf("workspaceMode = %q, want %q", wire.WorkspaceMode, extras.Workspace.WorkspaceMode)
	}
}

// TestControlChannelBrokerClient_RestartAgentOmitsWorkspaceFieldsWhenZero
// pins that a zero-value StartExtras.Workspace (restart does not populate it)
// sends no gitClone/branch/workspaceMode keys at all, rather than empty ones.
func TestControlChannelBrokerClient_RestartAgentOmitsWorkspaceFieldsWhenZero(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_RestartAgentOmitsWorkspaceFieldsWhenZero)
}

func testControlChannelBrokerClient_RestartAgentOmitsWorkspaceFieldsWhenZero(t *testing.T, tr hubTunnelTransport) {
	tunnel := &mockControlChannelTunnel{connected: true}
	signer := &mockBrokerSigner{}
	client := &ControlChannelBrokerClient{
		manager: tr.wrap(t, tunnel),
		signer:  signer,
	}

	_, err := client.RestartAgent(context.Background(), "broker-1", "unused", "agent-1", "project-id-1", nil, StartExtras{HubEndpoint: "https://hub.example.com"})
	if err != nil {
		t.Fatalf("RestartAgent returned error: %v", err)
	}
	if tunnel.lastRequest == nil {
		t.Fatal("expected tunneled request to be captured")
	}
	var wire map[string]interface{}
	if err := json.Unmarshal(tunnel.lastRequest.Body, &wire); err != nil {
		t.Fatalf("failed to unmarshal tunneled body: %v", err)
	}
	for _, key := range []string{"gitClone", "branch", "workspaceMode", "inlineConfig"} {
		if _, ok := wire[key]; ok {
			t.Errorf("wire payload should not contain %q when zero, got %v", key, wire[key])
		}
	}
}

// TestControlChannelBrokerClient_RestartAgentCarriesInlineConfig proves that
// StartExtras.InlineConfig (including cleared_fields and changed_fields) is
// serialized onto the tunneled /restart payload (ptone/scion#6780).
func TestControlChannelBrokerClient_RestartAgentCarriesInlineConfig(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_RestartAgentCarriesInlineConfig)
}

func testControlChannelBrokerClient_RestartAgentCarriesInlineConfig(t *testing.T, tr hubTunnelTransport) {
	tunnel := &mockControlChannelTunnel{connected: true}
	signer := &mockBrokerSigner{}
	client := &ControlChannelBrokerClient{
		manager: tr.wrap(t, tunnel),
		signer:  signer,
	}

	inline := &api.ScionConfig{
		Model:         "updated-model",
		MaxTurns:      api.IntPtr(15),
		ClearedFields: []string{"env.OLD", "resources.limits.memory"},
		ChangedFields: []string{"skills"},
	}
	_, err := client.RestartAgent(context.Background(), "broker-1", "unused", "agent-1", "project-id-1", nil, StartExtras{
		HubEndpoint:  "https://hub.example.com",
		InlineConfig: inline,
	})
	if err != nil {
		t.Fatalf("RestartAgent returned error: %v", err)
	}
	if tunnel.lastRequest == nil {
		t.Fatal("expected tunneled request to be captured")
	}
	var wire struct {
		InlineConfig *api.ScionConfig `json:"inlineConfig"`
	}
	if err := json.Unmarshal(tunnel.lastRequest.Body, &wire); err != nil {
		t.Fatalf("failed to unmarshal tunneled body: %v", err)
	}
	if wire.InlineConfig == nil {
		t.Fatal("expected inlineConfig on tunneled restart payload")
	}
	if wire.InlineConfig.Model != "updated-model" {
		t.Errorf("inlineConfig.Model = %q, want updated-model", wire.InlineConfig.Model)
	}
	if !api.IntPtrEqual(wire.InlineConfig.MaxTurns, api.IntPtr(15)) {
		t.Errorf("inlineConfig.MaxTurns = %s, want 15", api.FormatCountLimit(wire.InlineConfig.MaxTurns))
	}
	if len(wire.InlineConfig.ClearedFields) != 2 || wire.InlineConfig.ClearedFields[0] != "env.OLD" || wire.InlineConfig.ClearedFields[1] != "resources.limits.memory" {
		t.Errorf("inlineConfig.ClearedFields = %v, want [env.OLD resources.limits.memory]", wire.InlineConfig.ClearedFields)
	}
	if len(wire.InlineConfig.ChangedFields) != 1 || wire.InlineConfig.ChangedFields[0] != "skills" {
		t.Errorf("inlineConfig.ChangedFields = %v, want [skills]", wire.InlineConfig.ChangedFields)
	}
}

func headerValue(headers map[string]string, name string) string {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

// A broker 404 on delete means "no such agent in this project" and must be an
// idempotent success, matching brokerHTTPTransport.DeleteAgent. Previously
// doRequest turned every >=400 status into an error, so the 404 allowance in
// DeleteAgent was dead code (ptone/scion#1819 UAT).
func TestControlChannelBrokerClient_DeleteAgent404IsIdempotentSuccess(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_DeleteAgent404IsIdempotentSuccess)
}

func testControlChannelBrokerClient_DeleteAgent404IsIdempotentSuccess(t *testing.T, tr hubTunnelTransport) {
	tunnel := &mockControlChannelTunnel{connected: true, status: http.StatusNotFound}
	client := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}

	if err := client.DeleteAgent(context.Background(), "broker-1", "unused", "agent-1", "proj-1", DeleteAgentOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("expected nil error for broker 404 on delete, got %v", err)
	}
}

// The StatusServiceUnavailable case is a regression test for
// ptone/scion#2165: a 503 (the broker's container runtime transiently
// unavailable) means "unknown, retry" — not "no such agent" — and must
// propagate as an error rather than be folded into the 404
// idempotent-success carve-out above.
func TestControlChannelBrokerClient_DeleteAgentOtherErrorsPropagate(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_DeleteAgentOtherErrorsPropagate)
}

func testControlChannelBrokerClient_DeleteAgentOtherErrorsPropagate(t *testing.T, tr hubTunnelTransport) {
	for _, status := range []int{http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		tunnel := &mockControlChannelTunnel{connected: true, status: status}
		client := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}

		err := client.DeleteAgent(context.Background(), "broker-1", "unused", "agent-1", "proj-1", DeleteAgentOptions{DeleteFiles: true})
		if err == nil {
			t.Fatalf("status %d: expected error, got nil", status)
		}
		if !isBrokerStatus(err, status) {
			t.Errorf("status %d: expected brokerStatusError carrying the status, got %v", status, err)
		}
	}
}

// CleanupProject over the control channel keeps the broker's error status,
// as over HTTP (a 409 is a kept project directory), and a 404 is success.
func TestControlChannelBrokerClient_CleanupProjectStatus(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_CleanupProjectStatus)
}

func testControlChannelBrokerClient_CleanupProjectStatus(t *testing.T, tr hubTunnelTransport) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotFound} {
		tunnel := &mockControlChannelTunnel{connected: true, status: status}
		client := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}
		if err := client.CleanupProject(context.Background(), "broker-1", "unused", "proj-a", "p1"); err != nil {
			t.Errorf("status %d: expected success, got %v", status, err)
		}
	}
	for _, status := range []int{http.StatusConflict, http.StatusInternalServerError} {
		tunnel := &mockControlChannelTunnel{connected: true, status: status}
		client := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}
		err := client.CleanupProject(context.Background(), "broker-1", "unused", "proj-a", "p1")
		if !isBrokerStatus(err, status) {
			t.Errorf("status %d: expected brokerStatusError carrying the status, got %v", status, err)
		}
	}
}

// A linked project's broker-local path is forwarded so the broker can find a
// file-only agent there.
func TestControlChannelBrokerClient_DeleteAgentForwardsProjectPath(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_DeleteAgentForwardsProjectPath)
}

func testControlChannelBrokerClient_DeleteAgentForwardsProjectPath(t *testing.T, tr hubTunnelTransport) {
	tunnel := &mockControlChannelTunnel{connected: true}
	client := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}

	ctx := withDeleteProjectPath(context.Background(), "/home/u/my repo")
	if err := client.DeleteAgent(ctx, "broker-1", "unused", "agent-1", "proj-1", DeleteAgentOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(tunnel.lastRequest.Query)
	if err != nil {
		t.Fatal(err)
	}
	if got := q.Get("projectPath"); got != "/home/u/my repo" {
		t.Errorf("projectPath = %q, want %q (query %q)", got, "/home/u/my repo", tunnel.lastRequest.Query)
	}

	if err := client.DeleteAgent(context.Background(), "broker-1", "unused", "agent-1", "proj-1", DeleteAgentOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	if q, _ := url.ParseQuery(tunnel.lastRequest.Query); q.Has("projectPath") {
		t.Errorf("projectPath sent without a hint: %q", tunnel.lastRequest.Query)
	}
}

// TestControlChannelBrokerClient_CreateAgentWithGather_ErrorCarriesStatus
// proves the control-channel counterpart of brokerHTTPTransport's
// CreateAgentWithGather: a broker error status must survive as a
// *brokerStatusError, including its Retry-After header, so
// dispatchCreateErrorResponse can relay a skill-resolution 429/404/504/502
// instead of every control-channel create failure losing its status to a
// bare fmt.Errorf (#2546 R2).
func TestControlChannelBrokerClient_CreateAgentWithGather_ErrorCarriesStatus(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_CreateAgentWithGather_ErrorCarriesStatus)
}

func testControlChannelBrokerClient_CreateAgentWithGather_ErrorCarriesStatus(t *testing.T, tr hubTunnelTransport) {
	body := []byte(`{"error":{"code":"skill_resolution_failed","message":"required skill \"gh://owner/repo/my-skill@main\" could not be resolved: rate limited","details":{"skill":"gh://owner/repo/my-skill@main","cause":"rate_limited"}}}`)
	tunnel := &mockControlChannelTunnel{
		connected: true,
		status:    http.StatusTooManyRequests,
		body:      body,
		headers:   map[string]string{"Retry-After": "120"},
	}
	client := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}

	_, _, err := client.CreateAgentWithGather(context.Background(), "broker-1", "unused", &RemoteCreateAgentRequest{Name: "new-agent"})
	if err == nil {
		t.Fatal("expected an error for the broker's 429 response")
	}

	var se *brokerStatusError
	if !errors.As(err, &se) {
		t.Fatalf("expected a *brokerStatusError, got %T: %v", err, err)
	}
	if se.StatusCode != http.StatusTooManyRequests {
		t.Errorf("expected status %d, got %d", http.StatusTooManyRequests, se.StatusCode)
	}
	if se.RetryAfter != "120" {
		t.Errorf("expected RetryAfter %q, got %q", "120", se.RetryAfter)
	}
	if se.brokerErrorCode() != skillResolutionErrorCode {
		t.Errorf("expected broker error code %q, got %q", skillResolutionErrorCode, se.brokerErrorCode())
	}
	if !strings.Contains(se.brokerErrorMessage(), "gh://owner/repo/my-skill@main") {
		t.Errorf("expected broker error message to name the ref, got: %s", se.brokerErrorMessage())
	}
}

// TestControlChannelBrokerClient_StartAgent_ErrorCarriesRetryAfter checks
// that a broker error on start keeps its status and Retry-After header, so
// the hub can relay a rate-limited skill resolution failure unchanged.
func TestControlChannelBrokerClient_StartAgent_ErrorCarriesRetryAfter(t *testing.T) {
	runOverHubTunnels(t, testControlChannelBrokerClient_StartAgent_ErrorCarriesRetryAfter)
}

func testControlChannelBrokerClient_StartAgent_ErrorCarriesRetryAfter(t *testing.T, tr hubTunnelTransport) {
	body := []byte(`{"error":{"code":"skill_resolution_failed","message":"required skill \"gh://owner/repo/my-skill@main\" could not be resolved: rate limited","details":{"skill":"gh://owner/repo/my-skill@main","cause":"rate_limited"}}}`)
	tunnel := &mockControlChannelTunnel{
		connected: true,
		status:    http.StatusTooManyRequests,
		body:      body,
		headers:   map[string]string{"Retry-After": "90"},
	}
	client := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}

	_, err := client.StartAgent(context.Background(), "broker-1", "unused", "agent-1", "proj-1", "", "", "", "", "", "", nil, nil, nil, nil, false, false, StartExtras{})
	if err == nil {
		t.Fatal("expected an error for the broker's 429 response")
	}
	var se *brokerStatusError
	if !errors.As(err, &se) {
		t.Fatalf("expected a *brokerStatusError, got %T: %v", err, err)
	}
	if se.StatusCode != http.StatusTooManyRequests {
		t.Errorf("expected status %d, got %d", http.StatusTooManyRequests, se.StatusCode)
	}
	if se.RetryAfter != "90" {
		t.Errorf("expected RetryAfter %q, got %q", "90", se.RetryAfter)
	}
	if se.brokerErrorCode() != skillResolutionErrorCode {
		t.Errorf("expected broker error code %q, got %q", skillResolutionErrorCode, se.brokerErrorCode())
	}
}
