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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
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
}
