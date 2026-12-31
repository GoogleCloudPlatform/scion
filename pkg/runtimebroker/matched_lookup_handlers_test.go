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
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

type matchedLookupMockManager struct {
	*mockManager
	listCalls atomic.Int32
	msgCalls  atomic.Int32
	lastMsg   string
}

func (m *matchedLookupMockManager) List(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
	m.listCalls.Add(1)
	return m.mockManager.List(ctx, filter)
}

func (m *matchedLookupMockManager) Message(ctx context.Context, agentID, projectID, message string, interrupt bool) error {
	m.msgCalls.Add(1)
	m.mu.Lock()
	m.lastMsg = message
	m.mu.Unlock()
	return nil
}

func newMultiRuntimeSameNameFixture(t *testing.T) (
	srv *Server,
	defMgr, auxAMgr, auxBMgr *matchedLookupMockManager,
	defRT, auxART, auxBRT *runtime.MockRuntime,
	projADir, projBDir, projCDir string,
) {
	t.Helper()

	base := t.TempDir()
	projADir = filepath.Join(base, "proj-a", ".scion")
	projBDir = filepath.Join(base, "proj-b", ".scion")
	projCDir = filepath.Join(base, "proj-c", ".scion")
	for _, dir := range []string{projADir, projBDir, projCDir} {
		home := config.GetAgentHomePath(dir, "dev")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", home, err)
		}
	}

	defMgr = &matchedLookupMockManager{
		mockManager: &mockManager{
			agents: []api.AgentInfo{
				{
					ID:          "cid-def-a",
					ContainerID: "cid-def-a",
					Name:        "dev",
					Slug:        "dev",
					ProjectID:   "proj-a",
					ProjectPath: projADir,
					Labels: map[string]string{
						"scion.name":       "dev",
						"scion.project_id": "proj-a",
					},
				},
			},
		},
	}
	auxAMgr = &matchedLookupMockManager{
		mockManager: &mockManager{
			agents: []api.AgentInfo{
				{
					ID:          "cid-aux-b",
					ContainerID: "cid-aux-b",
					Name:        "dev",
					Slug:        "dev",
					ProjectID:   "proj-b",
					ProjectPath: projBDir,
					Labels: map[string]string{
						"scion.name":       "dev",
						"scion.project_id": "proj-b",
					},
				},
			},
		},
	}
	auxBMgr = &matchedLookupMockManager{
		mockManager: &mockManager{
			agents: []api.AgentInfo{
				{
					ID:          "cid-aux-c",
					ContainerID: "cid-aux-c",
					Name:        "dev",
					Slug:        "dev",
					ProjectID:   "proj-c",
					ProjectPath: projCDir,
					Labels: map[string]string{
						"scion.name":       "dev",
						"scion.project_id": "proj-c",
					},
				},
			},
		},
	}

	defRT = &runtime.MockRuntime{
		NameFunc:    func() string { return "docker" },
		GetLogsFunc: func(ctx context.Context, id string) (string, error) { return "stdout-default:" + id, nil },
	}
	auxART = &runtime.MockRuntime{
		NameFunc:    func() string { return "kubernetes" },
		GetLogsFunc: func(ctx context.Context, id string) (string, error) { return "stdout-aux-a:" + id, nil },
	}
	auxBRT = &runtime.MockRuntime{
		NameFunc:    func() string { return "kubernetes" },
		GetLogsFunc: func(ctx context.Context, id string) (string, error) { return "stdout-aux-b:" + id, nil },
	}

	srv = New(testServerConfig(), defMgr, defRT, config.RuntimeBuildRecord{})
	srv.auxiliaryRuntimesMu.Lock()
	srv.auxiliaryRuntimes["kubernetes:ctx-a:ns-a"] = auxiliaryRuntime{Runtime: auxART, Manager: auxAMgr}
	srv.auxiliaryRuntimes["kubernetes:ctx-b:ns-b"] = auxiliaryRuntime{Runtime: auxBRT, Manager: auxBMgr}
	srv.auxiliaryRuntimesMu.Unlock()

	return srv, defMgr, auxAMgr, auxBMgr, defRT, auxART, auxBRT, projADir, projBDir, projCDir
}

func TestGetAgent_MultiRuntimeSameName_UsesMatchedLookup(t *testing.T) {
	srv, defMgr, auxAMgr, auxBMgr, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)

	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/dev?projectId=proj-c", nil)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("iter %d: status = %d, want 200; body=%s", i, w.Code, w.Body.String())
		}
		var resp AgentResponse
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("iter %d: decode: %v", i, err)
		}
		if resp.ContainerID != "cid-aux-c" {
			t.Fatalf("iter %d: containerID = %q, want %q", i, resp.ContainerID, "cid-aux-c")
		}
	}

	// Single lookup per request: auxBMgr is listed once per request (20), not twice (40).
	if got := auxBMgr.listCalls.Load(); got != 20 {
		t.Fatalf("auxBMgr.List calls = %d, want 20 (single matched lookup without second List)", got)
	}
	if got := defMgr.listCalls.Load(); got != 20 {
		t.Fatalf("defMgr.List calls = %d, want 20", got)
	}
	if got := auxAMgr.listCalls.Load(); got != 20 {
		t.Fatalf("auxAMgr.List calls = %d, want 20", got)
	}
}

func TestGetAgent_ListUnavailableReturns503(t *testing.T) {
	srv, defMgr, _, _, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)
	defMgr.listErr = errors.New("daemon unreachable")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/dev?projectId=proj-c", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), ErrCodeRuntimeUnavailable) {
		t.Fatalf("status = %d, want 503 %s; body=%s", w.Code, ErrCodeRuntimeUnavailable, w.Body.String())
	}
}

func TestGetLogs_MultiRuntimeSameName_AgentLogAndContainerFallback(t *testing.T) {
	srv, _, _, auxBMgr, _, _, auxBRT, projADir, projBDir, projCDir := newMultiRuntimeSameNameFixture(t)
	// Use a local-disk runtime name on auxBRT so broker-local agent.log is
	// readable (Kubernetes never reads the broker-local launch copy).
	auxBRT.NameFunc = func() string { return "docker" }

	// Write distinct agent.log files for each project.
	if err := os.WriteFile(filepath.Join(config.GetAgentHomePath(projADir, "dev"), "agent.log"), []byte("log-from-proj-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.GetAgentHomePath(projBDir, "dev"), "agent.log"), []byte("log-from-proj-b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.GetAgentHomePath(projCDir, "dev"), "agent.log"), []byte("log-from-proj-c"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Reads agent.log from the matched entry's ProjectPath/Slug in a single lookup.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/dev/logs?projectId=proj-c", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Body.String() != "log-from-proj-c" {
		t.Fatalf("agent.log: status=%d body=%q, want 200 %q", w.Code, w.Body.String(), "log-from-proj-c")
	}
	if got := auxBMgr.listCalls.Load(); got != 1 {
		t.Fatalf("auxBMgr.List calls = %d, want 1", got)
	}

	// 2. Remove proj-c's agent.log so getLogs falls back to container logs on auxBRT.
	if err := os.Remove(filepath.Join(config.GetAgentHomePath(projCDir, "dev"), "agent.log")); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/agents/dev/logs?projectId=proj-c", nil)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Body.String() != "stdout-aux-b:cid-aux-c" {
		t.Fatalf("container fallback: status=%d body=%q, want 200 %q", w.Code, w.Body.String(), "stdout-aux-b:cid-aux-c")
	}
	// Still only 1 additional List call (no second resolveRuntimeForAgent scan).
	if got := auxBMgr.listCalls.Load(); got != 2 {
		t.Fatalf("auxBMgr.List calls after fallback = %d, want 2", got)
	}
}

func TestGetLogs_ListUnavailableReturns503(t *testing.T) {
	srv, defMgr, _, _, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)
	defMgr.listErr = errors.New("daemon unreachable")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/dev/logs?projectId=proj-c", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), ErrCodeRuntimeUnavailable) {
		t.Fatalf("status = %d, want 503 %s; body=%s", w.Code, ErrCodeRuntimeUnavailable, w.Body.String())
	}
}

func TestSendMessage_MultiRuntimeSameName_UsesMatchedManager(t *testing.T) {
	srv, defMgr, auxAMgr, auxBMgr, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)

	for i := 0; i < 20; i++ {
		body := bytes.NewBufferString(`{"message":"hello-c"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/message?projectId=proj-c", body)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("iter %d: status = %d, want 200; body=%s", i, w.Code, w.Body.String())
		}
	}

	if got := auxBMgr.msgCalls.Load(); got != 20 {
		t.Fatalf("auxBMgr.Message calls = %d, want 20", got)
	}
	if got := defMgr.msgCalls.Load(); got != 0 {
		t.Fatalf("defMgr.Message calls = %d, want 0", got)
	}
	if got := auxAMgr.msgCalls.Load(); got != 0 {
		t.Fatalf("auxAMgr.Message calls = %d, want 0", got)
	}
}

func TestSendMessage_BodyProjectID_UsesMatchedManagerAndUnverifiedMountCheck(t *testing.T) {
	srv, defMgr, auxAMgr, auxBMgr, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)

	// 1. Body-only projectId (no ?projectId= query param) resolves proj-c on auxBMgr
	// rather than matching proj-a on defMgr.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/message", bytes.NewBufferString(`{"message":"hello-c","projectId":"proj-c"}`))
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("body projectId: status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := auxBMgr.msgCalls.Load(); got != 1 {
		t.Fatalf("auxBMgr.Message calls = %d, want 1", got)
	}
	if got := defMgr.msgCalls.Load(); got != 0 {
		t.Fatalf("defMgr.Message calls = %d, want 0", got)
	}
	if got := auxAMgr.msgCalls.Load(); got != 0 {
		t.Fatalf("auxAMgr.Message calls = %d, want 0", got)
	}

	// 2. When proj-c's container is held unverified by container ID, a body-only
	// projectId request refuses delivery rather than checking proj-a's healthy container.
	srv.unverifiedMountTracker().Hold("kubernetes", api.AgentInfo{ContainerID: "cid-aux-c"}, "digest-c", []int{0})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/message", bytes.NewBufferString(`{"message":"blocked","projectId":"proj-c"}`))
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), ErrCodeAgentMountsUnverified) {
		t.Fatalf("held container with body projectId: status = %d, want 409 %s; body=%s", w.Code, ErrCodeAgentMountsUnverified, w.Body.String())
	}
	if got := auxBMgr.msgCalls.Load(); got != 1 {
		t.Fatalf("auxBMgr.Message calls after hold = %d, want 1", got)
	}
}

func TestSendMessage_ListUnavailableReturns503(t *testing.T) {
	srv, defMgr, _, _, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)
	defMgr.listErr = errors.New("daemon unreachable")

	body := bytes.NewBufferString(`{"message":"hello-c"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/message?projectId=proj-c", body)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), ErrCodeRuntimeUnavailable) {
		t.Fatalf("status = %d, want 503 %s; body=%s", w.Code, ErrCodeRuntimeUnavailable, w.Body.String())
	}
}

func TestProjectScopedTargetFrom_NoRedundantResolveManagerForAgent(t *testing.T) {
	srv, defMgr, auxAMgr, auxBMgr, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)

	// Case 1: matched entry with empty containerID and empty projectID (non-flat)
	// returns the matched manager directly without re-listing any runtime.
	m := agentMatch{
		manager: auxBMgr,
		matched: true,
	}
	target, mgr, err := srv.projectScopedTargetFrom(context.Background(), "dev", "", m, ErrAgentNotFound)
	if err != nil || target != "dev" || mgr != auxBMgr {
		t.Fatalf("matched empty-container: got (%q, %v, %v), want (\"dev\", auxBMgr, nil)", target, mgr, err)
	}
	if defMgr.listCalls.Load() != 0 || auxAMgr.listCalls.Load() != 0 || auxBMgr.listCalls.Load() != 0 {
		t.Fatalf("unexpected List calls on matched empty-container: def=%d auxA=%d auxB=%d",
			defMgr.listCalls.Load(), auxAMgr.listCalls.Load(), auxBMgr.listCalls.Load())
	}

	// Case 2: unmatched ErrAgentNotFound with empty projectID (non-flat)
	// degrades to the fallback manager without re-listing any runtime.
	target, mgr, err = srv.projectScopedTargetFrom(context.Background(), "ghost", "", agentMatch{}, ErrAgentNotFound)
	if err != nil || target != "ghost" || mgr != defMgr {
		t.Fatalf("unmatched: got (%q, %v, %v), want (\"ghost\", defMgr, nil)", target, mgr, err)
	}
	if defMgr.listCalls.Load() != 0 || auxAMgr.listCalls.Load() != 0 || auxBMgr.listCalls.Load() != 0 {
		t.Fatalf("unexpected List calls on unmatched fallback: def=%d auxA=%d auxB=%d",
			defMgr.listCalls.Load(), auxAMgr.listCalls.Load(), auxBMgr.listCalls.Load())
	}
}

func TestCheckAgentPrompt_MultiRuntimeSameName_UsesMatchedLookup(t *testing.T) {
	srv, _, _, auxBMgr, _, _, _, _, _, projCDir := newMultiRuntimeSameNameFixture(t)

	agentDir := config.ResolveAgentDir(projCDir, "dev")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte("do the thing"), 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/dev/has-prompt?projectId=proj-c", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"hasPrompt":true`) {
		t.Fatalf("status=%d body=%s, want 200 with hasPrompt:true", w.Code, w.Body.String())
	}
	if got := auxBMgr.listCalls.Load(); got != 1 {
		t.Fatalf("auxBMgr.List calls = %d, want 1", got)
	}
}
