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

//go:build unix

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/wakesock"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

func TestStartTrajectoryRunner_Gating(t *testing.T) {
	home := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	configuredClient := func() *hub.Client {
		return hub.NewClientWithConfig(srv.URL, "tok-1", "agent-1")
	}

	t.Run("unconfigured client returns nil", func(t *testing.T) {
		t.Setenv("SCION_HARNESS", "claude")
		t.Setenv(hub.EnvLaunchID, "run-1")
		if r := startTrajectoryRunner(context.Background(), home, 0, 0, func() *hub.Client { return nil }, nil); r != nil {
			r.PreStop(context.Background())
			t.Fatalf("expected nil runner for nil hub client")
		}
	})

	t.Run("missing SCION_HARNESS returns nil", func(t *testing.T) {
		t.Setenv("SCION_HARNESS", "")
		t.Setenv(hub.EnvLaunchID, "run-1")
		if r := startTrajectoryRunner(context.Background(), home, 0, 0, configuredClient, nil); r != nil {
			r.PreStop(context.Background())
			t.Fatalf("expected nil runner when SCION_HARNESS is unset")
		}
	})

	t.Run("unsupported SCION_HARNESS returns nil", func(t *testing.T) {
		t.Setenv("SCION_HARNESS", "gemini")
		t.Setenv(hub.EnvLaunchID, "run-1")
		if r := startTrajectoryRunner(context.Background(), home, 0, 0, configuredClient, nil); r != nil {
			r.PreStop(context.Background())
			t.Fatalf("expected nil runner for unsupported harness")
		}
	})

	t.Run("missing run ID returns nil", func(t *testing.T) {
		t.Setenv("SCION_HARNESS", "claude")
		t.Setenv(hub.EnvLaunchID, "")
		if r := startTrajectoryRunner(context.Background(), home, 0, 0, configuredClient, nil); r != nil {
			r.PreStop(context.Background())
			t.Fatalf("expected nil runner when no run_id is available")
		}
	})

	t.Run("valid claude config starts runner", func(t *testing.T) {
		t.Setenv("SCION_HARNESS", "claude")
		t.Setenv(hub.EnvLaunchID, "run-1")
		r := startTrajectoryRunner(context.Background(), home, 0, 0, configuredClient, func() string { return "2.1.280" })
		if r == nil {
			t.Fatalf("expected non-nil runner for valid claude config")
		}
		r.PreStop(context.Background())
	})
}

func TestProcessHookData_TrajectoryWakeDispatch(t *testing.T) {
	// Short temp dir so unixgram sun_path stays under 108 bytes.
	home, err := os.MkdirTemp("", "trjw-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("SCION_TELEMETRY_ENABLED", "false")

	origStdout := hookStdout
	var outBuf bytes.Buffer
	hookStdout = &outBuf
	t.Cleanup(func() { hookStdout = origStdout })

	origDialect := hookDialect
	t.Cleanup(func() { hookDialect = origDialect })

	wakes := make(chan byte, 8)
	closer, err := wakesock.Listen(trajectory.WakeSocketPath(home), wakesock.Options{}, func(b byte) {
		wakes <- b
	})
	if err != nil {
		t.Fatalf("wakesock.Listen: %v", err)
	}
	defer func() { _ = closer.Close() }()

	// 1. Claude SessionEnd -> WakeSessionEnd ('s').
	hookDialect = "claude"
	if err := processHookData([]byte(`{"hook_event_name":"SessionEnd","session_id":"s1"}`)); err != nil {
		t.Fatalf("processHookData SessionEnd: %v", err)
	}
	select {
	case got := <-wakes:
		if got != trajectory.WakeSessionEnd {
			t.Fatalf("SessionEnd wake = %q, want %q", got, trajectory.WakeSessionEnd)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Claude SessionEnd wake")
	}

	// 2. Claude Stop -> WakeModelEnd ('m').
	hookDialect = "claude"
	if err := processHookData([]byte(`{"hook_event_name":"Stop","session_id":"s1"}`)); err != nil {
		t.Fatalf("processHookData Stop: %v", err)
	}
	select {
	case got := <-wakes:
		if got != trajectory.WakeModelEnd {
			t.Fatalf("Stop wake = %q, want %q", got, trajectory.WakeModelEnd)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Claude Stop wake")
	}

	// 3. Non-Claude dialect (gemini) -> no wake.
	hookDialect = "gemini"
	if err := processHookData([]byte(`{"hook_event_name":"SessionEnd","session_id":"s2"}`)); err != nil {
		t.Fatalf("processHookData gemini SessionEnd: %v", err)
	}
	select {
	case got := <-wakes:
		t.Fatalf("expected no wake for gemini dialect, got %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestStartTrajectoryRunner_PreservesOriginHubIDAcrossHubMove verifies P6.3a R2
// through the production startTrajectoryRunner wiring: a home whose shipper
// state is created under hub-A, then restarted under hub-B with a new run ID,
// prepares subsequent segments against hub-B with origin_hub_id="hub-A".
func TestStartTrajectoryRunner_PreservesOriginHubIDAcrossHubMove(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "proj-1")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	artPath := filepath.Join(projDir, "sess-1.jsonl")

	newFakeHub := func(hubID string) (*httptest.Server, *[]telemetrycontract.TrajectorySegmentPrepareRequest, *sync.Mutex) {
		var mu sync.Mutex
		var prepares []telemetrycontract.TrajectorySegmentPrepareRequest
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/healthz":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"hub_id": hubID})
			case strings.HasSuffix(r.URL.Path, "/trajectory/segments:prepare"):
				var req telemetrycontract.TrajectorySegmentPrepareRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				prepares = append(prepares, req)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
					SegmentID:  "seg-1",
					State:      telemetrycontract.TrajectorySegmentStateUploadRequired,
					ObjectPath: hubID + "/seg-1.jsonl.gz",
					Upload: &telemetrycontract.TrajectorySegmentUploadInstruction{
						Method: http.MethodPut,
						URL:    srv.URL + "/upload/seg-1",
					},
				})
			case strings.HasPrefix(r.URL.Path, "/upload/"):
				w.WriteHeader(http.StatusOK)
			case strings.HasSuffix(r.URL.Path, "/trajectory/segments:commit"):
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentCommitResponse{
					State:        telemetrycontract.TrajectorySegmentStateCommitted,
					SegmentID:    "seg-1",
					ManifestPath: hubID + "/seg-1.manifest.json",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		return srv, &prepares, &mu
	}

	hubA, prepA, muA := newFakeHub("hub-A")
	defer hubA.Close()
	hubB, prepB, muB := newFakeHub("hub-B")
	defer hubB.Close()

	// 1. Start on Hub A: state.json is created and pinned to origin_hub_id="hub-A".
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv(hub.EnvLaunchID, "run-A")
	rA := startTrajectoryRunner(context.Background(), home, 0, 0, func() *hub.Client {
		return hub.NewClientWithConfig(hubA.URL, "tok-A", "agent-A")
	}, nil)
	if rA == nil {
		t.Fatal("startTrajectoryRunner on hub-A returned nil")
	}
	// Wait for the initial resume_catchup baseline to complete before creating
	// the new session artifact so its bytes start at offset 0.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok, err := shipper.LoadState(home); err == nil && ok && st.Baselined {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Write a line and flush via PreStop so Hub A receives a segment and state.json records hub-A.
	if err := os.WriteFile(artPath, []byte("{\"turn\":1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rA.PreStop(context.Background())

	st, exists, err := shipper.LoadState(home)
	if err != nil || !exists {
		t.Fatalf("LoadState after hub-A: exists=%v err=%v", exists, err)
	}
	if st.OriginHubID != "hub-A" {
		t.Fatalf("state.OriginHubID after hub-A = %q, want hub-A", st.OriginHubID)
	}
	muA.Lock()
	if len(*prepA) == 0 || (*prepA)[0].OriginHubID != "hub-A" {
		muA.Unlock()
		t.Fatalf("hub-A prepares = %+v, want origin_hub_id=hub-A", *prepA)
	}
	muA.Unlock()

	// 2. Append unshipped bytes and restart on Hub B with a new run_id.
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"turn\":2}\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	t.Setenv(hub.EnvLaunchID, "run-B")
	rB := startTrajectoryRunner(context.Background(), home, 0, 0, func() *hub.Client {
		return hub.NewClientWithConfig(hubB.URL, "tok-B", "agent-B")
	}, nil)
	if rB == nil {
		t.Fatal("startTrajectoryRunner on hub-B returned nil")
	}
	rB.PreStop(context.Background())

	muB.Lock()
	defer muB.Unlock()
	if len(*prepB) == 0 {
		t.Fatal("hub-B received 0 prepare requests; unshipped bytes were not shipped")
	}
	if (*prepB)[0].OriginHubID != "hub-A" {
		t.Fatalf("hub-B prepare origin_hub_id = %q, want hub-A", (*prepB)[0].OriginHubID)
	}
}
