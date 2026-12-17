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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestWorkstationGcloudADCReady_UnixFileChecks(t *testing.T) {
	setup := func(t *testing.T) (*Server, string, string, string) {
		t.Helper()
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		srv, _, projectDir := newTestServerWithHarnessConfig(t, "claude",
			"harness: claude\nimage: test-image\nuser: scion\nauth_selected_type: vertex-ai\n"+claudeAuthBlock,
			`
schema_version: "1"
harness_configs:
  claude:
    harness: claude
profiles:
  default:
    runtime: mock
`)
		srv.config.WorkstationMode = true
		home := os.Getenv("HOME")
		globalDir := filepath.Join(home, ".scion")
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"),
			[]byte("schema_version: \"1\"\nauto_inject_gcloud_adc: true\nruntimes:\n  mock:\n    type: mock\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		adcDir := filepath.Join(home, ".config", "gcloud")
		if err := os.MkdirAll(adcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		adcPath := filepath.Join(adcDir, "application_default_credentials.json")
		return srv, projectDir, home, adcPath
	}

	assertEnvGatherNeedsADC := func(t *testing.T, srv *Server, projectDir string) {
		t.Helper()
		body := `{
			"name": "test-agent-vertex-unix-adc",
			"id": "agent-uuid-vua",
			"gatherEnv": true,
			"projectPath": "` + projectDir + `",
			"resolvedEnv": {
				"GOOGLE_CLOUD_PROJECT": "my-project",
				"GOOGLE_CLOUD_REGION": "us-central1"
			},
			"config": {"harnessConfig": "claude", "profile": "default"}
		}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("expected 202 requiring gcloud-adc, got %d: %s", w.Code, w.Body.String())
		}
		var envReqs EnvRequirementsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &envReqs); err != nil {
			t.Fatalf("failed to decode 202 response: %v", err)
		}
		for _, k := range envReqs.Needs {
			if k == "gcloud-adc" {
				return
			}
		}
		t.Fatalf("expected gcloud-adc in needs, got needs=%v", envReqs.Needs)
	}

	t.Run("unreadable regular file (0000) is rejected", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores 0000 file permissions")
		}
		srv, projectDir, home, adcPath := setup(t)
		if err := os.WriteFile(adcPath, []byte(`{"type":"authorized_user"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(adcPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(adcPath, 0o600) })

		if workstationGcloudADCReady(filepath.Join(home, ".scion"), home) {
			t.Fatal("expected workstationGcloudADCReady to reject unreadable 0000 file")
		}
		assertEnvGatherNeedsADC(t, srv, projectDir)
	})

	t.Run("FIFO at ADC path is rejected without blocking", func(t *testing.T) {
		srv, projectDir, home, adcPath := setup(t)
		if err := syscall.Mkfifo(adcPath, 0o600); err != nil {
			t.Fatal(err)
		}

		if workstationGcloudADCReady(filepath.Join(home, ".scion"), home) {
			t.Fatal("expected workstationGcloudADCReady to reject FIFO")
		}
		assertEnvGatherNeedsADC(t, srv, projectDir)
	})

	t.Run("symlink to FIFO at ADC path is rejected without blocking", func(t *testing.T) {
		srv, projectDir, home, adcPath := setup(t)
		fifoTarget := filepath.Join(t.TempDir(), "adc.fifo")
		if err := syscall.Mkfifo(fifoTarget, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(fifoTarget, adcPath); err != nil {
			t.Fatal(err)
		}

		if workstationGcloudADCReady(filepath.Join(home, ".scion"), home) {
			t.Fatal("expected workstationGcloudADCReady to reject symlink to FIFO")
		}
		assertEnvGatherNeedsADC(t, srv, projectDir)
	})

	t.Run("oversized regular file is rejected", func(t *testing.T) {
		srv, projectDir, home, adcPath := setup(t)
		oversized := bytes.Repeat([]byte("a"), int(maxWorkstationGcloudADCBytes)+1)
		if err := os.WriteFile(adcPath, oversized, 0o600); err != nil {
			t.Fatal(err)
		}

		if workstationGcloudADCReady(filepath.Join(home, ".scion"), home) {
			t.Fatal("expected workstationGcloudADCReady to reject oversized file")
		}
		assertEnvGatherNeedsADC(t, srv, projectDir)
	})
}

func TestBuildStartContext_WorkstationADC_UnixFileChecks(t *testing.T) {
	setup := func(t *testing.T) (*Server, string) {
		t.Helper()
		clearSCIONEnv(t)
		cfg := DefaultServerConfig()
		cfg.StateDir = t.TempDir()
		cfg.WorkstationMode = true
		srv := newTestServerForStartContext(t, cfg)
		srv.hubMu.Lock()
		srv.hubConnections["hub-1"] = &HubConnection{
			Name:        "hub-1",
			IsColocated: true,
			Hydrator:    newTestHydrator(t),
		}
		srv.hubMu.Unlock()

		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"),
			[]byte("schema_version: \"1\"\nauto_inject_gcloud_adc: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		adcDir := filepath.Join(home, ".config", "gcloud")
		if err := os.MkdirAll(adcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		return srv, filepath.Join(adcDir, "application_default_credentials.json")
	}

	buildWithTimeout := func(t *testing.T, srv *Server, secrets []api.ResolvedSecret) *startContext {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil)
		r.Header.Set("X-Scion-Hub-Connection", "hub-1")
		in := startContextInputs{
			Name:            "agent-adc-check",
			HubEndpoint:     "http://localhost:8080",
			HTTPRequest:     r,
			Operation:       opCreate,
			Config:          &CreateAgentConfig{},
			ResolvedSecrets: secrets,
		}
		type result struct {
			sc  *startContext
			err error
		}
		ch := make(chan result, 1)
		go func() {
			sc, err := srv.buildStartContext(context.Background(), in)
			ch <- result{sc: sc, err: err}
		}()
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("buildStartContext: %v", res.err)
			}
			return res.sc
		case <-time.After(2 * time.Second):
			t.Fatal("buildStartContext blocked while checking/reading ADC path")
			return nil
		}
	}

	findADC := func(sc *startContext) (api.ResolvedSecret, int) {
		var found api.ResolvedSecret
		count := 0
		for _, rs := range sc.Opts.ResolvedSecrets {
			if rs.Name == "gcloud-adc" {
				found = rs
				count++
			}
		}
		return found, count
	}

	t.Run("alreadyHave short-circuits without opening ADC path", func(t *testing.T) {
		srv, adcPath := setup(t)
		if err := syscall.Mkfifo(adcPath, 0o600); err != nil {
			t.Fatal(err)
		}

		// A blocking O_WRONLY opener on a FIFO unblocks as soon as any reader
		// opens the FIFO (including O_RDONLY|O_NONBLOCK). If buildStartContext
		// short-circuits on alreadyHave, this opener remains blocked until
		// t.Cleanup drains it.
		writerOpened := make(chan struct{})
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			f, err := os.OpenFile(adcPath, os.O_WRONLY, 0)
			if err == nil {
				close(writerOpened)
				_ = f.Close()
			}
		}()
		t.Cleanup(func() {
			if r, err := os.OpenFile(adcPath, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = r.Close()
			}
			<-writerDone
		})
		time.Sleep(15 * time.Millisecond)

		callerSecret := api.ResolvedSecret{
			Name:   "gcloud-adc",
			Type:   "file",
			Target: "/home/scion/.config/gcloud/application_default_credentials.json",
			Value:  `{"type":"caller_supplied"}`,
			Source: "user",
		}
		sc := buildWithTimeout(t, srv, []api.ResolvedSecret{callerSecret})

		got, count := findADC(sc)
		if count != 1 || got.Value != callerSecret.Value {
			t.Fatalf("gcloud-adc secrets: count=%d value=%q, want count=1 value=%q", count, got.Value, callerSecret.Value)
		}
		select {
		case <-writerOpened:
			t.Fatal("expected alreadyHave to short-circuit before opening ADC path, but FIFO reader opened it")
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("FIFO at ADC path is rejected without blocking", func(t *testing.T) {
		srv, adcPath := setup(t)
		if err := syscall.Mkfifo(adcPath, 0o600); err != nil {
			t.Fatal(err)
		}

		sc := buildWithTimeout(t, srv, nil)
		if _, count := findADC(sc); count != 0 {
			t.Fatalf("expected FIFO ADC not to be injected, got count=%d", count)
		}
	})

	t.Run("symlink to FIFO at ADC path is rejected without blocking", func(t *testing.T) {
		srv, adcPath := setup(t)
		fifoTarget := filepath.Join(t.TempDir(), "adc.fifo")
		if err := syscall.Mkfifo(fifoTarget, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(fifoTarget, adcPath); err != nil {
			t.Fatal(err)
		}

		sc := buildWithTimeout(t, srv, nil)
		if _, count := findADC(sc); count != 0 {
			t.Fatalf("expected symlink-to-FIFO ADC not to be injected, got count=%d", count)
		}
	})

	t.Run("directory at ADC path is rejected", func(t *testing.T) {
		srv, adcPath := setup(t)
		if err := os.MkdirAll(adcPath, 0o755); err != nil {
			t.Fatal(err)
		}

		sc := buildWithTimeout(t, srv, nil)
		if _, count := findADC(sc); count != 0 {
			t.Fatalf("expected directory ADC not to be injected, got count=%d", count)
		}
	})

	t.Run("oversized regular file is rejected", func(t *testing.T) {
		srv, adcPath := setup(t)
		oversized := bytes.Repeat([]byte("x"), int(maxWorkstationGcloudADCBytes)+1)
		if err := os.WriteFile(adcPath, oversized, 0o600); err != nil {
			t.Fatal(err)
		}

		sc := buildWithTimeout(t, srv, nil)
		if _, count := findADC(sc); count != 0 {
			t.Fatalf("expected oversized ADC file not to be injected, got count=%d", count)
		}
	})

	t.Run("regular file at exact size limit is injected", func(t *testing.T) {
		srv, adcPath := setup(t)
		exact := bytes.Repeat([]byte("x"), int(maxWorkstationGcloudADCBytes))
		if err := os.WriteFile(adcPath, exact, 0o600); err != nil {
			t.Fatal(err)
		}

		sc := buildWithTimeout(t, srv, nil)
		got, count := findADC(sc)
		if count != 1 || int64(len(got.Value)) != maxWorkstationGcloudADCBytes {
			t.Fatalf("expected exact-limit ADC to be injected: count=%d len=%d", count, len(got.Value))
		}
	})

	t.Run("symlink to regular file within size limit is injected", func(t *testing.T) {
		srv, adcPath := setup(t)
		target := filepath.Join(t.TempDir(), "real-adc.json")
		want := `{"type":"authorized_user"}`
		if err := os.WriteFile(target, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, adcPath); err != nil {
			t.Fatal(err)
		}

		sc := buildWithTimeout(t, srv, nil)
		got, count := findADC(sc)
		if count != 1 || got.Value != want {
			t.Fatalf("expected symlink-to-regular ADC to be injected: count=%d value=%q", count, got.Value)
		}
	})
}
