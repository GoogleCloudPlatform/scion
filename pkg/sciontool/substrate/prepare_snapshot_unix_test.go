//go:build unix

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

package substrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPrepareSnapshot_CancelsAndDrainsInFlightExec(t *testing.T) {
	t.Run("cancels_and_waits_for_in_flight_exec_before_scrub", func(t *testing.T) {
		if testing.Short() {
			t.Skip("spawns a real subprocess")
		}
		homeDir, _, _, _ := setupPrepareSnapshotDirs(t)
		withExecUserAsCurrent(t)
		shPath, err := exec.LookPath("sh")
		if err != nil {
			t.Skipf("sh not found: %v", err)
		}
		origResolve := execResolve
		execResolve = func(string) (string, error) { return shPath, nil }
		t.Cleanup(func() { execResolve = origResolve })

		var quiesceCalls atomic.Int32
		srv := NewServer(
			WithNonceVerifier(FirstBootstrapWinsVerifier{}),
			WithChownOwner(-1, -1),
			WithPrepareSnapshotTimeout(5*time.Second),
			WithQuiesceFunc(func(ctx context.Context) error {
				quiesceCalls.Add(1)
				return nil
			}),
		)
		h := srv.Handler()

		if rec := doBootstrap(t, h, BootstrapRequest{ControlToken: "tok-exec-drain"}); rec.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d, body = %s", rec.Code, rec.Body.String())
		}

		// Launch a long-running /exec that creates a marker file once running,
		// then sleeps until prepare-snapshot cancels execCtx.
		startedMarker := filepath.Join(homeDir, "exec-started")
		execDone := make(chan int, 1)
		go func() {
			body, _ := json.Marshal(ExecRequest{
				Argv:     []string{"sh", "-c", "touch " + startedMarker + " && sleep 30"},
				TimeoutS: 30,
			})
			req := httptest.NewRequest(http.MethodPost, "/scion/v1/exec", strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer tok-exec-drain")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			execDone <- rec.Code
		}()

		deadline := time.Now().Add(3 * time.Second)
		for {
			if _, err := os.Stat(startedMarker); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for in-flight /exec to start")
			}
			time.Sleep(10 * time.Millisecond)
		}

		start := time.Now()
		prepRec := doPrepareSnapshot(h, "tok-exec-drain")
		elapsed := time.Since(start)
		if prepRec.Code != http.StatusOK {
			t.Fatalf("prepare-snapshot status = %d, body = %s", prepRec.Code, prepRec.Body.String())
		}
		if elapsed > 5*time.Second {
			t.Fatalf("prepare-snapshot took %s; expected prompt cancellation of sleep 30", elapsed)
		}
		// Post-drain quiesce must have run (pre-wait + post-drain = 2).
		if got := quiesceCalls.Load(); got != 2 {
			t.Fatalf("quiesce calls = %d, want 2", got)
		}
		select {
		case code := <-execDone:
			if code != http.StatusOK {
				t.Fatalf("in-flight exec HTTP status = %d, want 200", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight /exec did not return after prepare-snapshot completed")
		}
		if st := getHealthzState(t, h); st != StateAwaitingBootstrap {
			t.Fatalf("healthz = %q, want %q", st, StateAwaitingBootstrap)
		}
	})

	t.Run("fails_closed_if_in_flight_exec_does_not_drain", func(t *testing.T) {
		setupPrepareSnapshotDirs(t)
		srv := NewServer(
			WithNonceVerifier(FirstBootstrapWinsVerifier{}),
			WithChownOwner(-1, -1),
			WithPrepareSnapshotTimeout(50*time.Millisecond),
		)
		h := srv.Handler()
		if rec := doBootstrap(t, h, BootstrapRequest{ControlToken: "tok-stuck-exec"}); rec.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d", rec.Code)
		}

		// Simulate an in-flight /exec that fails to exit within prepareSnapshotTimeout.
		srv.mu.Lock()
		srv.activeExecs = 1
		srv.mu.Unlock()
		t.Cleanup(func() {
			srv.mu.Lock()
			srv.activeExecs = 0
			if srv.execDrained != nil {
				close(srv.execDrained)
				srv.execDrained = nil
			}
			srv.mu.Unlock()
		})

		prepRec := doPrepareSnapshot(h, "tok-stuck-exec")
		if prepRec.Code != http.StatusGatewayTimeout {
			t.Fatalf("prepare-snapshot status = %d, want 504; body=%s", prepRec.Code, prepRec.Body.String())
		}
		if st := getHealthzState(t, h); st != StateInitFailed {
			t.Fatalf("healthz = %q, want %q", st, StateInitFailed)
		}
	})
}
