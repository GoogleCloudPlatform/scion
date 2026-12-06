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

package agent

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestStart_AppSnapshotReachesRunConfig drives Manager.Start with a bound
// application snapshot and asserts the runtime receives the read-only mount
// and the SCION_APP_* / SCION_APPEND_PATH environment, and that without a
// snapshot neither is present.
func TestStart_AppSnapshotReachesRunConfig(t *testing.T) {
	appSnap := &api.AppSnapshotMount{
		Name:       "hello-app",
		Version:    "1.0.0",
		Commit:     "deadbeef",
		MountName:  "hello-app",
		Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PathOnPATH: true,
	}
	hostDir := t.TempDir()

	start := func(t *testing.T, withApp bool) runtime.RunConfig {
		t.Helper()
		projectScionDir, _ := startTZFixture(t, "UTC", `"UTC"`)
		var got runtime.RunConfig
		rt := &runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{}, nil
			},
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				got = cfg
				return "mock-id", nil
			},
		}
		opts := api.StartOptions{
			Name:        "tz-agent",
			ProjectPath: projectScionDir,
			BrokerMode:  true,
			NoAuth:      true,
			HarnessAuth: "api-key",
			Env:         map[string]string{"SCION_AGENT_ID": "agent-uuid-app"},
		}
		if withApp {
			opts.AppSnapshot = appSnap
			opts.AppSnapshotHostDir = hostDir
		}
		if _, err := NewManager(rt).Start(context.Background(), opts); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return got
	}

	t.Run("bound", func(t *testing.T) {
		cfg := start(t, true)
		var found bool
		for _, v := range cfg.Volumes {
			if v.Target == "/scion-volumes/hello-app" {
				found = true
				if !v.ReadOnly || v.Source != hostDir {
					t.Fatalf("app volume = %+v, want read-only from %s", v, hostDir)
				}
			}
		}
		if !found {
			t.Fatalf("no /scion-volumes/hello-app volume in %+v", cfg.Volumes)
		}
		env := envListToMap(cfg.Env)
		if env["SCION_APP_DIR"] != "/scion-volumes/hello-app" {
			t.Fatalf("SCION_APP_DIR = %q", env["SCION_APP_DIR"])
		}
		if env["SCION_APPEND_PATH"] != "/scion-volumes/hello-app/bin" {
			t.Fatalf("SCION_APPEND_PATH = %q", env["SCION_APPEND_PATH"])
		}
	})

	t.Run("unbound", func(t *testing.T) {
		cfg := start(t, false)
		for _, v := range cfg.Volumes {
			if v.Target == "/scion-volumes/hello-app" {
				t.Fatalf("unexpected app volume %+v", v)
			}
		}
		env := envListToMap(cfg.Env)
		for k := range env {
			if k == "SCION_APP_DIR" || k == "SCION_APPEND_PATH" {
				t.Fatalf("unexpected %s in env", k)
			}
		}
	})
}
