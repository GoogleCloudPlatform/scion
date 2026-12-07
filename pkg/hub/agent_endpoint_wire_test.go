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
	"strings"
	"testing"
)

// TestCreateAuthenticatedDispatcher_AgentEndpoint pins the production wiring
// in CreateAuthenticatedDispatcher that installs the agent-endpoint override
// on the dispatcher it builds.
//
// WHY THIS EXISTS: every dispatcher test elsewhere in this package builds its
// own HTTPAgentDispatcher and calls SetAgentEndpoint directly, so deleting
// the wiring in CreateAuthenticatedDispatcher (or the field copy in
// cmd/server_foreground.go's buildHubServerConfig) would leave the whole
// suite green while a running Hub silently ignored the setting. This test
// goes through CreateAuthenticatedDispatcher, the same factory the running
// Hub uses, and checks the value actually reaches a built request — the same
// pattern used by TestDispatch_HubAgentDefaults_ProviderInstalledByServer for
// the hub agent_defaults wiring.
func TestCreateAuthenticatedDispatcher_AgentEndpoint(t *testing.T) {
	t.Run("override set", func(t *testing.T) {
		buf := captureSlogDefault(t)
		srv := &Server{
			store:       createTestStore(t),
			maintenance: NewMaintenanceState(false, ""),
			config: ServerConfig{
				HubEndpoint:   "https://hub.example.com",
				AgentEndpoint: "http://192.0.2.10:8080",
			},
		}
		d := srv.CreateAuthenticatedDispatcher()

		req, err := d.buildCreateRequest(context.Background(), hubDefaultsDispatchAgent(), "test")
		if err != nil {
			t.Fatalf("buildCreateRequest: %v", err)
		}
		if req.HubEndpoint != "http://192.0.2.10:8080" {
			t.Errorf("a dispatch from the production dispatcher carried HubEndpoint %q, want the agent-endpoint override %q",
				req.HubEndpoint, "http://192.0.2.10:8080")
		}

		logged := buf.String()
		if !strings.Contains(logged, "level=INFO") || !strings.Contains(logged, "agent_endpoint=http://192.0.2.10:8080") {
			t.Errorf("expected an Info line naming agent_endpoint when the override is configured, got log output: %s", logged)
		}
		if !strings.Contains(logged, "hub_endpoint=https://hub.example.com") {
			t.Errorf("expected the Info line to also name hub_endpoint (the value actually used), got log output: %s", logged)
		}
	})

	t.Run("override unset", func(t *testing.T) {
		buf := captureSlogDefault(t)
		srv := &Server{
			store:       createTestStore(t),
			maintenance: NewMaintenanceState(false, ""),
			config: ServerConfig{
				HubEndpoint: "https://hub.example.com",
			},
		}
		d := srv.CreateAuthenticatedDispatcher()

		req, err := d.buildCreateRequest(context.Background(), hubDefaultsDispatchAgent(), "test")
		if err != nil {
			t.Fatalf("buildCreateRequest: %v", err)
		}
		if req.HubEndpoint != "https://hub.example.com" {
			t.Errorf("a dispatch from the production dispatcher carried HubEndpoint %q, want the regular hub endpoint %q",
				req.HubEndpoint, "https://hub.example.com")
		}

		if logged := buf.String(); strings.Contains(logged, "agent_endpoint=") {
			t.Errorf("expected no agent_endpoint log line when the override is unset, got log output: %s", logged)
		}
	})
}

// TestCreateAuthenticatedDispatcher_LogsSummarizeEndpoints checks that startup
// dispatcher logs summarize hub_endpoint and agent_endpoint (keeping
// scheme://host[:port] visible while omitting userinfo, path, and query).
func TestCreateAuthenticatedDispatcher_LogsSummarizeEndpoints(t *testing.T) {
	const (
		hubPass   = "fake-hub-pass"
		hubTok    = "fake-hub-tok"
		agentPass = "fake-agent-pass"
		agentTok  = "fake-agent-tok"
		rawHub    = "https://ops:" + hubPass + "@hub.example.com:8443/hubpath?token=" + hubTok
		rawAgent  = "http://agt:" + agentPass + "@192.0.2.10:8080/agtpath?key=" + agentTok
		wantHub   = "https://hub.example.com:8443"
		wantAgent = "http://192.0.2.10:8080"
	)

	buf := captureSlog(t)
	srv := &Server{
		store:       createTestStore(t),
		maintenance: NewMaintenanceState(false, ""),
		config: ServerConfig{
			Debug:         true,
			HubEndpoint:   rawHub,
			AgentEndpoint: rawAgent,
		},
	}
	d := srv.CreateAuthenticatedDispatcher()
	logged := buf.String()

	req, err := d.buildCreateRequest(context.Background(), hubDefaultsDispatchAgent(), "test")
	if err != nil {
		t.Fatalf("buildCreateRequest: %v", err)
	}
	if req.HubEndpoint != rawAgent {
		t.Errorf("dispatched HubEndpoint = %q, want configured value %q", req.HubEndpoint, rawAgent)
	}

	for _, want := range []string{
		`msg="Dispatcher hub endpoint configured" endpoint=` + wantHub,
		"agent_endpoint=" + wantAgent,
		"hub_endpoint=" + wantHub,
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("expected log to contain %q, got:\n%s", want, logged)
		}
	}
	for _, forbidden := range []string{hubPass, hubTok, agentPass, agentTok, "ops:", "agt:", "/hubpath", "/agtpath", rawHub, rawAgent} {
		if strings.Contains(logged, forbidden) {
			t.Errorf("log must not contain %q, got:\n%s", forbidden, logged)
		}
	}
}
