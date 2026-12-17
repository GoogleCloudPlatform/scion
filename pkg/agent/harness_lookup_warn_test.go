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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

type harnessWarnSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *harnessWarnSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *harnessWarnSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureSlogWarnings(t *testing.T) *harnessWarnSyncBuffer {
	t.Helper()
	var buf harnessWarnSyncBuffer
	origLogger := slog.Default()
	origWriter := log.Writer()
	origFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})
	return &buf
}

func TestHarnessAfterResolveError_UnknownHarnessWarns(t *testing.T) {
	t.Run("unknown harness logs warning and falls back to generic", func(t *testing.T) {
		buf := captureSlogWarnings(t)
		h, err := harnessAfterResolveError(context.Background(), t.TempDir(), "my-custom-hc", "my-custom-hc", errors.New("resolve failed"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if h == nil || h.Name() != "generic" {
			t.Fatalf("got harness %v, want generic", h)
		}
		if !strings.Contains(buf.String(), "unknown harness type during resolve fallback") {
			t.Errorf("expected warning log for unknown harness, got %q", buf.String())
		}
	})

	for _, name := range []string{"", "generic", "claude", "gemini"} {
		t.Run("known or empty "+name+" does not warn", func(t *testing.T) {
			buf := captureSlogWarnings(t)
			h, err := harnessAfterResolveError(context.Background(), t.TempDir(), "hc", name, errors.New("resolve failed"))
			if err != nil || h == nil {
				t.Fatalf("unexpected result: h=%v err=%v", h, err)
			}
			if strings.Contains(buf.String(), "unknown harness") {
				t.Errorf("expected no unknown-harness warning for %q, got %q", name, buf.String())
			}
		})
	}
}

func TestDeliverImmediate_UnknownHarnessWarns(t *testing.T) {
	setupAgentProject := func(t *testing.T, agentName, harnessField string) (string, *AgentManager) {
		t.Helper()
		projectDir := filepath.Join(t.TempDir(), ".scion")
		agentDir := filepath.Join(projectDir, "agents", agentName)
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgBytes, err := json.Marshal(api.ScionConfig{Harness: harnessField})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), cfgBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		mockRT := &runtime.MockRuntime{
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					Name:            agentName,
					ContainerID:     "cid-" + agentName,
					ContainerStatus: "Up",
					ProjectPath:     projectDir,
				}}, nil
			},
			ExecFunc: func(ctx context.Context, id string, cmd []string) (string, error) {
				return "", nil
			},
		}
		mgr := NewManager(mockRT).(*AgentManager)
		mgr.newHarness = nil
		return projectDir, mgr
	}

	t.Run("unknown harness logs warning and still delivers via generic", func(t *testing.T) {
		buf := captureSlogWarnings(t)
		_, mgr := setupAgentProject(t, "warn-agent", "custom-unknown-config")
		if err := mgr.deliverImmediate(context.Background(), "warn-agent", "", "hello", false); err != nil {
			t.Fatalf("deliverImmediate failed: %v", err)
		}
		if !strings.Contains(buf.String(), "unknown harness type during message delivery") {
			t.Errorf("expected warning log for unknown harness, got %q", buf.String())
		}
	})

	for _, name := range []string{"", "generic", "claude", "gemini"} {
		t.Run("known or empty "+name+" does not warn", func(t *testing.T) {
			buf := captureSlogWarnings(t)
			_, mgr := setupAgentProject(t, "ok-agent", name)
			if err := mgr.deliverImmediate(context.Background(), "ok-agent", "", "hello", false); err != nil {
				t.Fatalf("deliverImmediate failed: %v", err)
			}
			if strings.Contains(buf.String(), "unknown harness") {
				t.Errorf("expected no unknown-harness warning for %q, got %q", name, buf.String())
			}
		})
	}

	t.Run("unrelated background slog.Warn does not cause false failure", func(t *testing.T) {
		buf := captureSlogWarnings(t)
		_, mgr := setupAgentProject(t, "bg-agent", "generic")
		done := make(chan struct{})
		go func() {
			defer close(done)
			slog.Warn("unrelated background warning", "source", "test")
		}()
		if err := mgr.deliverImmediate(context.Background(), "bg-agent", "", "hello", false); err != nil {
			t.Fatalf("deliverImmediate failed: %v", err)
		}
		<-done
		if strings.Contains(buf.String(), "unknown harness") {
			t.Errorf("unexpected unknown-harness warning: %q", buf.String())
		}
	})
}

func TestStart_NoHarnessConfig_EmptyHarnessDoesNotWarn(t *testing.T) {
	project := effectiveConfigFixture(t)
	if first, _, _ := startEffective(t, api.StartOptions{Name: "eff-empty", Template: "alpha", ProjectPath: project}); first.Harness != "generic" {
		t.Fatalf("fixture: first start Harness %q", first.Harness)
	}
	home := os.Getenv("HOME")
	if err := os.WriteFile(filepath.Join(home, ".scion", "templates", "alpha", "scion-agent.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".scion", "settings.yaml"),
		[]byte("schema_version: \"1\"\ndefault_harness_config: \"\"\nactive_profile: local\nprofiles:\n  local:\n    runtime: docker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stored := filepath.Join(project, "agents", "eff-empty", "scion-agent.json")
	data, err := os.ReadFile(stored)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "harness")
	delete(raw, "harness_config")
	delete(raw, "default_harness_config")
	out, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, out, 0o644); err != nil {
		t.Fatal(err)
	}

	buf := captureSlogWarnings(t)
	info, _, _ := startEffective(t, api.StartOptions{Name: "eff-empty", ProjectPath: project, Image: "test:latest"})
	if info.Harness != "generic" {
		t.Errorf("info.Harness = %q, want generic", info.Harness)
	}
	if strings.Contains(buf.String(), "unknown harness") {
		t.Errorf("unexpected unknown harness slog warning for empty legacy harness: %q", buf.String())
	}
	for _, w := range info.Warnings {
		if strings.Contains(w, "unknown harness") {
			t.Errorf("unexpected unknown harness warning in info.Warnings: %v", info.Warnings)
		}
	}
}
