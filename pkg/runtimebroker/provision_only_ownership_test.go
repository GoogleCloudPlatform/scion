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
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// Tests for ptone/scion#2632 item 1: ProvisionOnly and Reprovision creates
// register under the agent's name before buildStartContext and take the
// launch marker before provisioning, superseding any earlier in-flight start
// and protecting newly provisioned files from stale start-failure cleanup.

// provisionFuncManager extends startFuncManager with per-call Provision and
// Reprovision hooks so tests can synchronize concurrent creates and inspect
// launch markers and agent files deterministically.
type provisionFuncManager struct {
	*startFuncManager
	provisions   chan func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error)
	reprovisions chan func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error)
}

func (m *provisionFuncManager) Provision(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
	fn := <-m.provisions
	return fn(ctx, opts)
}

func (m *provisionFuncManager) Reprovision(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
	fn := <-m.reprovisions
	return fn(ctx, opts)
}

func newProvisionOwnershipTestServer(t *testing.T) (*Server, *provisionFuncManager, string, string) {
	t.Helper()
	projectPath := filepath.Join(t.TempDir(), ".scion")
	agentDir := filepath.Join(projectPath, "agents", "same-name")
	mgr := &provisionFuncManager{
		startFuncManager: &startFuncManager{
			mockManager: &mockManager{},
			starts:      make(chan func(context.Context, api.StartOptions) (*api.AgentInfo, error), 4),
		},
		provisions:   make(chan func(context.Context, api.StartOptions) (*api.ScionConfig, error), 4),
		reprovisions: make(chan func(context.Context, api.StartOptions) (*api.ScionConfig, error), 4),
	}
	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	return New(cfg, mgr, rt, config.RuntimeBuildRecord{}), mgr, projectPath, agentDir
}

func createProvisionOnly(srv *Server, agentID, projectPath string, reprovision bool) *httptest.ResponseRecorder {
	body := fmt.Sprintf(
		`{"id": %q, "name": "same-name", "projectPath": %q, "provisionOnly": true, "reprovision": %t, "config": {"template": "claude"}}`,
		agentID, projectPath, reprovision,
	)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// A ProvisionOnly create for the same name cancels an earlier in-flight start
// on this broker and waits for its failure cleanup to finish before
// provisioning, takes the launch marker during Provision, and releases both
// the marker and registry record on return. A subsequent full create that
// fails while owning the name still cleans up its own files cleanly.
func TestProvisionOnlyCreate_SupersedesEarlierStartAndLaterFailureCleansUp(t *testing.T) {
	srv, mgr, projectPath, agentDir := newProvisionOwnershipTestServer(t)
	key := launchKey{Slug: "same-name"}

	aStarted := make(chan struct{})
	t.Cleanup(func() { srv.launchRegistry.CancelLocalFor(key, "", "") })
	mgr.starts <- func(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
		writeAgentFiles(t, agentDir, "agent-a")
		close(aStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	aDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { aDone <- createSync(srv, "agent-a-id", projectPath) }()
	waitSignal(t, aStarted, "agent A's start")

	ownerAtBProvision := "unset"
	markerDuringB := ""
	mgr.provisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
		ownerAtBProvision = readAgentOwner(agentDir)
		markerDuringB = readLaunchMarker(projectPath, false, "same-name")
		writeAgentFiles(t, agentDir, "agent-b")
		return &api.ScionConfig{HarnessConfig: "claude"}, nil
	}

	bw := createProvisionOnly(srv, "agent-b-id", projectPath, false)
	if bw.Code != http.StatusCreated {
		t.Fatalf("agent B provisionOnly status = %d, want %d: %s", bw.Code, http.StatusCreated, bw.Body.String())
	}
	if ownerAtBProvision != "" {
		t.Errorf("agent B provisioned before agent A's failure cleanup finished (owner file = %q)", ownerAtBProvision)
	}
	if !strings.HasPrefix(markerDuringB, "sync-") {
		t.Errorf("launch marker during Provision = %q, want agent B's sync-* owner value", markerDuringB)
	}
	select {
	case aw := <-aDone:
		if aw.Code != http.StatusInternalServerError {
			t.Errorf("agent A create status = %d, want %d", aw.Code, http.StatusInternalServerError)
		}
	case <-time.After(syncStartTestTimeout):
		t.Fatal("timed out waiting for agent A's superseded create to return")
	}
	if got := readAgentOwner(agentDir); got != "agent-b" {
		t.Fatalf("agent B's provisioned files did not survive (owner file = %q)", got)
	}
	if got := readLaunchMarker(projectPath, false, "same-name"); got != "" {
		t.Errorf("launch marker = %q after ProvisionOnly finished, want it removed", got)
	}
	if rec := registryRecord(srv, key); rec != nil {
		t.Errorf("registry still holds %+v after ProvisionOnly finished", rec)
	}

	// A later full start of the same name acquires ownership cleanly and, on
	// failure while it still owns the name, cleans up its files and marker.
	mgr.starts <- func(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
		writeAgentFiles(t, agentDir, "agent-c")
		return nil, errors.New("container start failed")
	}
	cw := createSync(srv, "agent-c-id", projectPath)
	if cw.Code != http.StatusInternalServerError {
		t.Fatalf("agent C create status = %d, want %d: %s", cw.Code, http.StatusInternalServerError, cw.Body.String())
	}
	if _, err := os.Stat(agentDir); !os.IsNotExist(err) {
		t.Fatalf("agent directory still exists after later start failure (stat err %v)", err)
	}
	if got := readLaunchMarker(projectPath, false, "same-name"); got != "" {
		t.Errorf("launch marker = %q after later failed start, want it removed", got)
	}
}

// A ProvisionOnly create overwrites an earlier launch marker left by a start
// on another replica sharing storage, so that older start's failure cleanup
// sees ownsName() == false and preserves the newly provisioned files.
func TestProvisionOnlyCreate_OverwritesStaleLaunchMarker(t *testing.T) {
	srv, mgr, projectPath, agentDir := newProvisionOwnershipTestServer(t)

	if err := writeLaunchMarker(projectPath, false, "same-name", "launch-old-replica"); err != nil {
		t.Fatalf("writeLaunchMarker: %v", err)
	}

	var markerDuringProvision string
	mgr.provisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
		markerDuringProvision = readLaunchMarker(projectPath, false, "same-name")
		writeAgentFiles(t, agentDir, "agent-b")
		return &api.ScionConfig{HarnessConfig: "claude"}, nil
	}

	w := createProvisionOnly(srv, "agent-b-id", projectPath, false)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusCreated, w.Body.String())
	}
	if !strings.HasPrefix(markerDuringProvision, "sync-") {
		t.Fatalf("launch marker during Provision = %q, want ProvisionOnly's sync-* owner (superseding launch-old-replica)", markerDuringProvision)
	}
	if launchMarkerMatches(projectPath, false, "same-name", "launch-old-replica") {
		t.Fatal("stale launch-old-replica marker still matches after ProvisionOnly")
	}
	if got := readLaunchMarker(projectPath, false, "same-name"); got != "" {
		t.Errorf("launch marker = %q after ProvisionOnly finished, want it removed", got)
	}
	if got := readAgentOwner(agentDir); got != "agent-b" {
		t.Fatalf("provisioned files missing (owner file = %q)", got)
	}
}

// Reprovision supersedes an earlier in-flight start on this broker and
// overwrites any stale launch marker on shared storage before calling
// Manager.Reprovision.
func TestReprovisionCreate_SupersedesEarlierOwnership(t *testing.T) {
	t.Run("same broker supersedes in-flight start and waits for cleanup", func(t *testing.T) {
		srv, mgr, projectPath, agentDir := newProvisionOwnershipTestServer(t)
		key := launchKey{Slug: "same-name"}

		aStarted := make(chan struct{})
		t.Cleanup(func() { srv.launchRegistry.CancelLocalFor(key, "", "") })
		mgr.starts <- func(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
			writeAgentFiles(t, agentDir, "agent-a")
			close(aStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		aDone := make(chan *httptest.ResponseRecorder, 1)
		go func() { aDone <- createSync(srv, "agent-a-id", projectPath) }()
		waitSignal(t, aStarted, "agent A's start")

		ownerAtReprovision := "unset"
		markerDuringReprovision := ""
		mgr.reprovisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
			ownerAtReprovision = readAgentOwner(agentDir)
			markerDuringReprovision = readLaunchMarker(projectPath, false, "same-name")
			writeAgentFiles(t, agentDir, "agent-reprov")
			return &api.ScionConfig{HarnessConfig: "claude"}, nil
		}

		rw := createProvisionOnly(srv, "agent-reprov-id", projectPath, true)
		if rw.Code != http.StatusCreated {
			t.Fatalf("reprovision status = %d, want %d: %s", rw.Code, http.StatusCreated, rw.Body.String())
		}
		var resp CreateAgentResponse
		if err := json.Unmarshal(rw.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !resp.Reprovisioned {
			t.Errorf("response.Reprovisioned = false, want true")
		}
		if ownerAtReprovision != "" {
			t.Errorf("Reprovision ran before agent A's cleanup finished (owner file = %q)", ownerAtReprovision)
		}
		if !strings.HasPrefix(markerDuringReprovision, "sync-") {
			t.Errorf("launch marker during Reprovision = %q, want sync-* owner value", markerDuringReprovision)
		}
		select {
		case aw := <-aDone:
			if aw.Code != http.StatusInternalServerError {
				t.Errorf("agent A create status = %d, want %d", aw.Code, http.StatusInternalServerError)
			}
		case <-time.After(syncStartTestTimeout):
			t.Fatal("timed out waiting for agent A's superseded create to return")
		}
		if got := readAgentOwner(agentDir); got != "agent-reprov" {
			t.Fatalf("reprovisioned files did not survive (owner file = %q)", got)
		}
		if got := readLaunchMarker(projectPath, false, "same-name"); got != "" {
			t.Errorf("launch marker = %q after Reprovision finished, want it removed", got)
		}
		if rec := registryRecord(srv, key); rec != nil {
			t.Errorf("registry still holds %+v after Reprovision finished", rec)
		}
	})

	t.Run("shared storage marker is overwritten", func(t *testing.T) {
		srv, mgr, projectPath, agentDir := newProvisionOwnershipTestServer(t)

		if err := writeLaunchMarker(projectPath, false, "same-name", "launch-old-reprov"); err != nil {
			t.Fatalf("writeLaunchMarker: %v", err)
		}
		var markerDuringReprovision string
		mgr.reprovisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
			markerDuringReprovision = readLaunchMarker(projectPath, false, "same-name")
			writeAgentFiles(t, agentDir, "agent-reprov")
			return &api.ScionConfig{HarnessConfig: "claude"}, nil
		}

		rw := createProvisionOnly(srv, "agent-reprov-id", projectPath, true)
		if rw.Code != http.StatusCreated {
			t.Fatalf("reprovision status = %d, want %d: %s", rw.Code, http.StatusCreated, rw.Body.String())
		}
		if !strings.HasPrefix(markerDuringReprovision, "sync-") {
			t.Fatalf("launch marker during Reprovision = %q, want sync-* owner", markerDuringReprovision)
		}
		if launchMarkerMatches(projectPath, false, "same-name", "launch-old-reprov") {
			t.Fatal("stale launch-old-reprov marker still matches after Reprovision")
		}
		if got := readAgentOwner(agentDir); got != "agent-reprov" {
			t.Fatalf("reprovisioned files missing (owner file = %q)", got)
		}
	})
}

// When an earlier start of the same name does not finish within the supersede
// wait, ProvisionOnly and Reprovision both refuse with 503
// prior_start_in_progress before buildStartContext or provisioning runs,
// never touching the live run's files.
func TestProvisionOnlyAndReprovision_SupersedeWaitTimeoutRefusesBeforeBuildStartContext(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reprovision bool
	}{
		{"provisionOnly", false},
		{"reprovision", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, mgr, projectPath, agentDir := newProvisionOwnershipTestServer(t)
			srv.createSupersedeWait = 50 * time.Millisecond
			writeAgentFiles(t, agentDir, "live-run")
			calls := buildStartContextProbe(t, "same-name", nil)
			_, cancelled, _ := holdRecord(t, srv, launchKey{Slug: "same-name"}, "agent-old-id")
			mgr.provisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
				t.Error("Provision ran while an earlier start was still in flight")
				return nil, errors.New("unexpected provision")
			}
			mgr.reprovisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
				t.Error("Reprovision ran while an earlier start was still in flight")
				return nil, errors.New("unexpected reprovision")
			}

			w := createProvisionOnly(srv, "agent-new-id", projectPath, tc.reprovision)
			if n := calls.Load(); n != 0 {
				t.Fatalf("buildStartContext ran %d time(s) while an earlier start was still in flight", n)
			}
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusServiceUnavailable, w.Body.String())
			}
			if code := errorCodeOf(t, w); code != api.BrokerErrCodePriorStartInProgress {
				t.Errorf("error code = %q, want %q", code, api.BrokerErrCodePriorStartInProgress)
			}
			if got := w.Header().Get("Retry-After"); got != createSupersedeRetryAfter {
				t.Errorf("Retry-After = %q, want %q", got, createSupersedeRetryAfter)
			}
			if !cancelled.Load() {
				t.Error("the earlier start of the name was not cancelled")
			}
			if got := readAgentOwner(agentDir); got != "live-run" {
				t.Fatalf("live run's files were modified or removed (owner file = %q)", got)
			}
		})
	}
}

// A delete of the agent cancels an in-flight ProvisionOnly create promptly,
// and a failed ProvisionOnly or Reprovision never deletes an existing live
// run's files.
func TestProvisionOnlyCreate_CancelledByDeleteAndFailurePreservesLiveFiles(t *testing.T) {
	t.Run("delete cancels blocked Provision", func(t *testing.T) {
		srv, mgr, projectPath, agentDir := newProvisionOwnershipTestServer(t)
		writeAgentFiles(t, agentDir, "live-run")

		started := make(chan struct{})
		t.Cleanup(func() { srv.launchRegistry.CancelLocalFor(launchKey{Slug: "same-name"}, "", "") })
		var provCtxErr error
		mgr.provisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
			close(started)
			<-ctx.Done()
			provCtxErr = ctx.Err()
			return nil, ctx.Err()
		}

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- createProvisionOnly(srv, "agent-p-id", projectPath, false) }()
		waitSignal(t, started, "Provision to start")

		del := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/same-name?"+api.AgentIDQueryParam+"=agent-p-id", nil)
		srv.Handler().ServeHTTP(httptest.NewRecorder(), del)

		select {
		case w := <-done:
			if w.Code < 400 {
				t.Fatalf("status = %d, want error after cancel", w.Code)
			}
		case <-time.After(syncStartTestTimeout):
			t.Fatal("delete did not cancel blocked ProvisionOnly create")
		}
		if !errors.Is(provCtxErr, context.Canceled) {
			t.Errorf("Provision context error = %v, want context.Canceled", provCtxErr)
		}
		if got := readAgentOwner(agentDir); got != "live-run" {
			t.Fatalf("live run's files were removed on failed ProvisionOnly (owner file = %q)", got)
		}
		if got := readLaunchMarker(projectPath, false, "same-name"); got != "" {
			t.Errorf("launch marker = %q after cancelled ProvisionOnly, want it removed", got)
		}
	})

	t.Run("cancel during buildStartContext returns 409 before Provision", func(t *testing.T) {
		srv, mgr, projectPath, _ := newProvisionOwnershipTestServer(t)
		key := launchKey{Slug: "same-name"}
		buildStartContextProbe(t, "same-name", func() {
			srv.launchRegistry.CancelLocalFor(key, "agent-p-id", "")
		})
		mgr.provisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
			t.Error("Provision ran for a create cancelled during buildStartContext")
			return nil, ctx.Err()
		}

		w := createProvisionOnly(srv, "agent-p-id", projectPath, false)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusConflict, w.Body.String())
		}
		if code := errorCodeOf(t, w); code != api.BrokerErrCodeStartCancelled {
			t.Errorf("error code = %q, want %q", code, api.BrokerErrCodeStartCancelled)
		}
		if rec := registryRecord(srv, key); rec != nil {
			t.Errorf("registry still holds %+v after refused ProvisionOnly", rec)
		}
	})
}

// A takeName failure on ProvisionOnly or Reprovision returns the fixed
// runtimeOpError message with HTTP 500 and ErrCodeRuntimeError, omitting
// broker filesystem paths from the response body while logging the full
// error at WARN level server-side.
func TestProvisionOnlyAndReprovision_TakeNameFailureOmitsBrokerPath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reprovision bool
	}{
		{"provisionOnly", false},
		{"reprovision", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, mgr, projectPath, _ := newProvisionOwnershipTestServer(t)
			var logBuf bytes.Buffer
			srv.agentLifecycleLog = slog.New(slog.NewJSONHandler(&logBuf, nil))

			if err := os.MkdirAll(projectPath, 0755); err != nil {
				t.Fatalf("mkdir projectPath: %v", err)
			}
			if err := os.WriteFile(filepath.Join(projectPath, "launch-markers"), []byte("not a directory"), 0644); err != nil {
				t.Fatalf("block launch-markers path: %v", err)
			}

			mgr.provisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
				t.Error("Provision ran after takeName failure")
				return nil, errors.New("unexpected provision")
			}
			mgr.reprovisions <- func(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
				t.Error("Reprovision ran after takeName failure")
				return nil, errors.New("unexpected reprovision")
			}

			w := createProvisionOnly(srv, "agent-take-fail-id", projectPath, tc.reprovision)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
			}
			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode error response: %v (body=%s)", err, w.Body.String())
			}
			if resp.Error.Code != ErrCodeRuntimeError {
				t.Errorf("error code = %q, want %q", resp.Error.Code, ErrCodeRuntimeError)
			}
			if resp.Error.Message != "Failed to create agent" {
				t.Errorf("error message = %q, want %q", resp.Error.Message, "Failed to create agent")
			}
			body := w.Body.String()
			for _, internal := range []string{projectPath, "launch-markers"} {
				if strings.Contains(body, internal) {
					t.Errorf("response body contains broker internal path %q: %s", internal, body)
				}
			}

			logOut := logBuf.String()
			if !strings.Contains(logOut, `"level":"WARN"`) {
				t.Errorf("log output missing WARN level: %s", logOut)
			}
			if !strings.Contains(logOut, `"msg":"Agent create failed before start"`) {
				t.Errorf("log output missing expected message: %s", logOut)
			}
			if !strings.Contains(logOut, "launch-markers") {
				t.Errorf("log output missing failure detail: %s", logOut)
			}
			if rec := registryRecord(srv, launchKey{Slug: "same-name"}); rec != nil {
				t.Errorf("registry still holds %+v after takeName failure", rec)
			}
		})
	}
}
