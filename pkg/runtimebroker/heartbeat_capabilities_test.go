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

package runtimebroker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"
)

// TestHeartbeatCapabilities_StaticSetPlusTemplateTiers: a heartbeat reports
// exactly the static capability set plus TemplateTiers, while the static set
// itself (also written at in-process registration) and the registration
// capability names carry no TemplateTiers and are unchanged.
func TestHeartbeatCapabilities_StaticSetPlusTemplateTiers(t *testing.T) {
	t.Setenv("SCION_IMAGE_REGISTRY", "") // the static set below carries no node registry
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}
	calls := client.getHeartbeatCalls()
	if len(calls) != 1 || calls[0].Heartbeat.Capabilities == nil {
		t.Fatalf("expected 1 heartbeat with capabilities, got %d calls", len(calls))
	}
	want := StaticCapabilities(nil, "")
	want.TemplateTiers = true
	if got := calls[0].Heartbeat.Capabilities; !reflect.DeepEqual(got, want) {
		t.Errorf("heartbeat capabilities = %+v, want the static set plus TemplateTiers %+v", got, want)
	}

	if StaticCapabilities(nil, "").TemplateTiers {
		t.Error("the static set (sent at registration) must not carry TemplateTiers")
	}
	wantNames := []string{"sync", "attach", "reprovision", "asyncLaunch", "asyncStart", "emptyPerAgentWorkspace", "agentMove", "agentMoveRecreate", "reprovisionEmptyPerAgent", "reprovisionResetHome:docker", "reprovisionResetHome:podman", "reprovisionResetHome:container", "reprovisionResetHome:cloudrun", "reprovisionResetHome:cloudrun-instances", "reprovisionResetHome:kubernetes", "restartingRuntime:cloudrun", "restartingRuntime:cloudrun-instances", "changedFields", "clearedFields", "unlimitedCountLimits", "limitCeilings", "resourceCeiling", "clearedResourceSubfields", "attachmentDelivery", "homeFiles", "githubTokenInstallationOnly", "hubGhCredentialRef", "artifact_app_reference_v1", "gitSshKey", "scmSkillProvider:gitlab", "scmSkillProvider:azuredevops", "scmSkillProvider:bitbucket", "captureHold", "startEnvGather", "workloads_declared", "supported_workload:agents", "enabled_workload:agents"}
	if got := StaticCapabilityNames(nil); !reflect.DeepEqual(got, wantNames) {
		t.Errorf("registration capability names = %v, want %v", got, wantNames)
	}
}

// TestHeartbeatCapabilities_NodeImageRegistry: every heartbeat reports the
// broker's SCION_IMAGE_REGISTRY, read when the service is constructed, and
// reports none when it is unset, so the hub drops a cleared override
// (ptone/scion#3916).
func TestHeartbeatCapabilities_NodeImageRegistry(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"node.example/scion", "node.example/scion"},
		{"", ""},
	} {
		t.Setenv("SCION_IMAGE_REGISTRY", tc.env)
		client := &mockRuntimeBrokerService{}
		svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())
		t.Setenv("SCION_IMAGE_REGISTRY", "changed-after-start")
		if err := svc.ForceHeartbeat(context.Background()); err != nil {
			t.Fatalf("ForceHeartbeat failed: %v", err)
		}
		calls := client.getHeartbeatCalls()
		if len(calls) != 1 || calls[0].Heartbeat.Capabilities == nil {
			t.Fatalf("expected 1 heartbeat with capabilities, got %d calls", len(calls))
		}
		if got := calls[0].Heartbeat.Capabilities.NodeImageRegistry; got != tc.want {
			t.Errorf("env %q: NodeImageRegistry = %q, want %q (read once at start)", tc.env, got, tc.want)
		}
	}
	if got := StaticCapabilities(nil, "r.example").NodeImageRegistry; got != "r.example" {
		t.Errorf("StaticCapabilities NodeImageRegistry = %q", got)
	}
}

// TestBrokerCapabilities_AdvertiseCaptureHold verifies that this broker
// advertises the captureHold capability across StaticCapabilities,
// StaticCapabilityNames, heartbeats, and GET /api/v1/info (ptone/scion#10610).
func TestBrokerCapabilities_AdvertiseCaptureHold(t *testing.T) {
	if !StaticCapabilities(nil, "").CaptureHold {
		t.Error("StaticCapabilities must advertise CaptureHold")
	}
	if !slices.Contains(StaticCapabilityNames(nil), "captureHold") {
		t.Error("StaticCapabilityNames must include captureHold")
	}
	if !heartbeatCapabilities(nil, "").CaptureHold {
		t.Error("heartbeatCapabilities must advertise CaptureHold")
	}

	srv := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/info", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/info status = %d, want 200", rec.Code)
	}
	var info BrokerInfoResponse
	if err := json.NewDecoder(rec.Body).Decode(&info); err != nil {
		t.Fatalf("decode /api/v1/info: %v", err)
	}
	if info.Capabilities == nil || !info.Capabilities.CaptureHold {
		t.Errorf("/api/v1/info capabilities.captureHold = false, want true")
	}
}
