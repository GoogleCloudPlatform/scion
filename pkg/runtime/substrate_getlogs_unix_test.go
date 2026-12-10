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

package runtime

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	scionlog "github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	sciontoolsubstrate "github.com/GoogleCloudPlatform/scion/pkg/sciontool/substrate"
)

// TestSubstrateGetLogs_EndToEndRealControlServer exercises the full broker ->
// RouterClient -> sciontoolsubstrate.Server -> agent.log pipeline using the
// real control server handler.
func TestSubstrateGetLogs_EndToEndRealControlServer(t *testing.T) {
	tmpDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	// Isolate sciontool's package-global logger so the real control server
	// neither leaves slog.Default() nor stdlib log.Default() redirected for
	// subsequent pkg/runtime tests that capture via stdlib log.SetOutput.
	// Note that slog.SetDefault(nonDefault) also replaces stdlib log's output
	// writer and flags, so both must be restored; the log file path itself is
	// sandboxed for the entire test binary in main_test.go.
	origLogger := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	scionlog.SetQuiet(true)
	scionlog.Init()
	slog.SetDefault(origLogger)
	log.SetOutput(origLogWriter)
	log.SetFlags(origLogFlags)
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
		scionlog.SetQuiet(false)
		scionlog.SetDebug(false)
	})

	restoreTmpDir := sciontoolsubstrate.SetPrivateRootTmpDirForTest(filepath.Join(tmpDir, "private-tmp"))
	t.Cleanup(restoreTmpDir)
	logPath := filepath.Join(tmpDir, "agent.log")
	logContent := "2026-12-10T00:00:01Z [sciontool] [INFO] init starting\n" +
		"2026-12-10T00:00:02Z [sciontool] [INFO] cloning repo\n" +
		"2026-12-10T00:00:03Z [sciontool] [INFO] harness running\n"
	if err := os.WriteFile(logPath, []byte(logContent), 0o644); err != nil {
		t.Fatal(err)
	}

	initDone := make(chan struct{})
	ctrlSrv := sciontoolsubstrate.NewServer(
		sciontoolsubstrate.WithNonceVerifier(sciontoolsubstrate.FirstBootstrapWinsVerifier{}),
		sciontoolsubstrate.WithChownOwner(-1, -1),
		sciontoolsubstrate.WithInitRunner(func([]string, bool) int {
			defer close(initDone)
			return 0
		}),
		sciontoolsubstrate.WithLogPath(logPath),
	)
	ts := httptest.NewServer(ctrlSrv.Handler())
	defer ts.Close()

	// Bootstrap directly so the real server mints/accepts controlToken.
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	k8sClient := k8sfake.NewClientset()
	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sClient, config.V1SubstrateConfig{
		BootstrapAuth: config.SubstrateBootstrapAuthFirstWins,
	})

	id := "scion-e2e-proj/e2e-agent"
	const controlToken = "real-e2e-control-token"
	if err := postBootstrap(context.Background(), rt.router, "scion-e2e-proj", "e2e-agent", "boot-nonce", bootstrapRequest{
		StartCmd:     "true",
		ControlToken: controlToken,
	}, nil); err != nil {
		t.Fatalf("postBootstrap() error = %v", err)
	}
	select {
	case <-initDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bootstrap init goroutine")
	}

	substrateAgentStateMu.Lock()
	substrateControlTokens[id] = controlToken
	substrateAgentStateMu.Unlock()
	t.Cleanup(func() {
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		substrateAgentStateMu.Unlock()
	})

	all, err := rt.GetLogs(context.Background(), id)
	if err != nil {
		t.Fatalf("GetLogs() error = %v", err)
	}
	if all != logContent {
		t.Errorf("GetLogs() = %q, want %q", all, logContent)
	}

	tailed, err := rt.GetLogsTail(context.Background(), id, 2)
	if err != nil {
		t.Fatalf("GetLogsTail(2) error = %v", err)
	}
	wantTail := "2026-12-10T00:00:02Z [sciontool] [INFO] cloning repo\n" +
		"2026-12-10T00:00:03Z [sciontool] [INFO] harness running\n"
	if tailed != wantTail {
		t.Errorf("GetLogsTail(2) = %q, want %q", tailed, wantTail)
	}

	// Replace agent.log with a symlink and verify GetLogs fails closed.
	outside := filepath.Join(tmpDir, "outside.txt")
	if err := os.WriteFile(outside, []byte("DO_NOT_LEAK"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, logPath); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.GetLogs(context.Background(), id); err == nil {
		t.Fatal("GetLogs() succeeded on symlinked agent.log, want error")
	}

	if actions := k8sClient.Actions(); len(actions) != 0 {
		t.Errorf("expected zero k8s actions, got %v", actions)
	}
	// Verify wrong method through real server still returns 405.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/scion/v1/logs", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /scion/v1/logs: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /scion/v1/logs status = %d, want 405", resp.StatusCode)
	}
}
