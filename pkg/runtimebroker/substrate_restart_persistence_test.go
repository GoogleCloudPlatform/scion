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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
)

// authEnforcingSubstrateActorServer verifies the Bearer control_token minted at
// /scion/v1/bootstrap on every /scion/v1/exec call, proving that post-restart
// exec really uses the persisted control token.
type authEnforcingSubstrateActorServer struct {
	mu           sync.Mutex
	healthzState string
	controlToken string
	srv          *httptest.Server
}

func newAuthEnforcingSubstrateActorServer(t *testing.T) *authEnforcingSubstrateActorServer {
	t.Helper()
	s := &authEnforcingSubstrateActorServer{healthzState: "awaiting-bootstrap"}
	mux := http.NewServeMux()
	mux.HandleFunc("/scion/v1/healthz", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		st := s.healthzState
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"state": st})
	})
	mux.HandleFunc("/scion/v1/bootstrap", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ControlToken string `json:"control_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		if s.healthzState == "running" {
			s.mu.Unlock()
			http.Error(w, "already bootstrapped", http.StatusConflict)
			return
		}
		s.controlToken = body.ControlToken
		s.healthzState = "running"
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/scion/v1/exec", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Argv []string `json:"argv"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		tok := s.controlToken
		s.mu.Unlock()
		if tok == "" || r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"stdout":          "exec:" + strings.Join(req.Argv, " "),
			"exit_code":       0,
			"stdin_supported": true,
		})
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// TestSubstrateBroker_PersistedStateSurvivesRestart verifies end-to-end through
// the Runtime Broker HTTP handlers that a Substrate actor created before a
// broker restart remains controllable after the process-wide in-memory maps are
// wiped: /exec, /suspend, in-place resume, and /delete all succeed without
// returning 409 agent_identity_unknown.
func TestSubstrateBroker_PersistedStateSurvivesRestart(t *testing.T) {
	t.Cleanup(runtime.WipeSubstrateAgentStateForTest())

	const (
		stateNS = "scion-broker-restart-ns"
		projID  = "cccccccccccc"
		agentID = "33333333-3333-4333-8333-333333333333"
	)
	fc := &suspendingControlClient{fakeSubstrateControlClient: newFakeSubstrateControlClient(&substrateEgressRecorder{})}
	actorServer := newAuthEnforcingSubstrateActorServer(t)
	k8sClient := k8sfake.NewClientset()

	newBroker := func() (*Server, *runtime.SubstrateRuntime) {
		rt := runtime.NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(actorServer.srv.URL), k8sClient, config.V1SubstrateConfig{
			StateNamespace: stateNS,
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		})
		mgr := agent.NewManager(rt)
		t.Cleanup(mgr.Close)
		cfg := testServerConfig()
		cfg.BrokerID = "test-broker-id"
		cfg.BrokerName = "test-host"
		cfg.ForceRuntime = ""
		return New(cfg, mgr, rt, config.RuntimeBuildRecord{}), rt
	}

	// 1. Pre-restart broker creates and bootstraps the actor.
	_, rt1 := newBroker()
	projPath := testProjectScionDir(t, "projc")
	baseCfg := runtime.RunConfig{
		Name:         "projc--dev",
		Project:      "projc",
		ProjectID:    projID,
		Image:        "us-docker.pkg.dev/proj/repo/scion-agent@sha256:" + strings.Repeat("c", 64),
		UnixUsername: "scion",
		NoAuth:       true,
		Annotations:  map[string]string{projectkeys.LabelProjectPath: projPath},
		Labels: map[string]string{
			"scion.name":               "dev",
			"scion.agent":              "true",
			api.LabelAgentID:           agentID,
			api.LabelRunID:             "run-1",
			projectkeys.LabelProject:   "projc",
			projectkeys.LabelProjectID: projID,
		},
	}
	if _, err := rt1.Run(context.Background(), baseCfg); err != nil {
		t.Fatalf("pre-restart Run(): %v", err)
	}

	// 2. Simulate broker pod restart: wipe all process-wide memory and build a
	// fresh Server + SubstrateRuntime sharing only the K8s Secret store.
	runtime.WipeSubstrateAgentStateForTest()
	srv2, rt2 := newBroker()

	// 3. POST /api/v1/agents/dev/exec succeeds with the persisted control token.
	execBody, _ := json.Marshal(ExecRequest{Command: []string{"echo", "post-restart"}})
	wExec := httptest.NewRecorder()
	srv2.handleAgentAction(wExec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/exec?projectId="+projID, bytes.NewReader(execBody)), "dev", projID, api.AgentActionExec)
	if wExec.Code != http.StatusOK {
		t.Fatalf("post-restart /exec: status=%d body=%s, want 200", wExec.Code, wExec.Body.String())
	}
	var execResp ExecResponse
	if err := json.Unmarshal(wExec.Body.Bytes(), &execResp); err != nil {
		t.Fatalf("decode exec response: %v", err)
	}
	if execResp.Output != "exec:echo post-restart" {
		t.Errorf("post-restart /exec output = %q, want %q", execResp.Output, "exec:echo post-restart")
	}

	// 4. POST /api/v1/agents/dev/suspend succeeds natively (no 409 agent_identity_unknown).
	wSus := httptest.NewRecorder()
	srv2.handleAgentAction(wSus, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/suspend?runId=run-1", nil), "dev", projID, api.AgentActionSuspend)
	assertNativeSuspend(t, wSus)

	// 5. In-place resume after restart updates RunID to run-2 and preserves exec control.
	resumeCfg := baseCfg
	resumeCfg.Resume = true
	resumeCfg.Labels = map[string]string{
		"scion.name":               "dev",
		"scion.agent":              "true",
		api.LabelAgentID:           agentID,
		api.LabelRunID:             "run-2",
		projectkeys.LabelProject:   "projc",
		projectkeys.LabelProjectID: projID,
	}
	if _, err := rt2.Run(context.Background(), resumeCfg); err != nil {
		t.Fatalf("post-restart Run(Resume:true): %v", err)
	}

	// 6. DELETE /api/v1/agents/dev deletes both the actor and the persisted Secret
	// without 409 agent_identity_unknown.
	wDel := httptest.NewRecorder()
	srv2.deleteAgent(wDel, httptest.NewRequest(http.MethodDelete, "/api/v1/agents/dev", nil), "dev", projID)
	if wDel.Code != http.StatusOK && wDel.Code != http.StatusNoContent {
		t.Fatalf("post-restart delete: status=%d body=%s, want 200/204", wDel.Code, wDel.Body.String())
	}
	secrets, err := k8sClient.CoreV1().Secrets(stateNS).List(context.Background(), metav1.ListOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		t.Fatalf("list secrets: %v", err)
	}
	if len(secrets.Items) != 0 {
		t.Errorf("persisted Secrets remaining after delete = %d, want 0", len(secrets.Items))
	}
}
