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

package hub

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type hubSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *hubSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *hubSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureHubSlogWarnings(t *testing.T) *hubSyncBuffer {
	t.Helper()
	var buf hubSyncBuffer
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

func TestAgentHarnessCapabilities_UnknownHarnessWarns(t *testing.T) {
	t.Run("unknown harness logs warning and returns generic capabilities", func(t *testing.T) {
		buf := captureHubSlogWarnings(t)
		agent := &store.Agent{
			ID: "agent-unknown",
			AppliedConfig: &store.AgentAppliedConfig{
				Harness: "my-custom-config",
			},
		}
		caps := agentHarnessCapabilities(agent, "my-custom-config")
		assert.Equal(t, "generic", caps.Harness)
		assert.Equal(t, api.SupportNo, caps.Resume.Support)
		assert.Contains(t, buf.String(), "unknown harness type when resolving capabilities")
	})

	for _, name := range []string{"", "generic", "claude", "gemini"} {
		t.Run("known or empty "+name+" does not warn", func(t *testing.T) {
			buf := captureHubSlogWarnings(t)
			agent := &store.Agent{
				ID: "agent-known",
				AppliedConfig: &store.AgentAppliedConfig{
					Harness: name,
				},
			}
			_ = agentHarnessCapabilities(agent, name)
			assert.NotContains(t, buf.String(), "unknown harness")
		})
	}
}

func TestTemplateForeignHarnessDirWarning_UnknownHarnessWarns(t *testing.T) {
	srv := &Server{}
	tmpl := &store.Template{
		Slug:  "tpl-claude",
		Files: []store.TemplateFile{{Path: "home/.claude/settings.json"}},
	}

	t.Run("unknown old harness logs warning", func(t *testing.T) {
		buf := captureHubSlogWarnings(t)
		agent := &store.Agent{
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig: &api.ScionConfig{Harness: "custom-old-config"},
			},
		}
		w := srv.templateForeignHarnessDirWarning(context.Background(), agent, tmpl, "claude")
		assert.Empty(t, w)
		assert.Contains(t, buf.String(), "unknown harness type when checking template config dir")
	})

	t.Run("unknown target harness logs warning", func(t *testing.T) {
		buf := captureHubSlogWarnings(t)
		agent := &store.Agent{
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig: &api.ScionConfig{Harness: "claude"},
			},
		}
		w := srv.templateForeignHarnessDirWarning(context.Background(), agent, tmpl, "custom-target-config")
		assert.NotEmpty(t, w)
		assert.Contains(t, buf.String(), "unknown harness type when checking template config dir")
	})

	t.Run("known harnesses do not warn", func(t *testing.T) {
		buf := captureHubSlogWarnings(t)
		agent := &store.Agent{
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig: &api.ScionConfig{Harness: "claude"},
			},
		}
		w := srv.templateForeignHarnessDirWarning(context.Background(), agent, tmpl, "gemini-cli")
		assert.NotEmpty(t, w)
		assert.NotContains(t, buf.String(), "unknown harness")
	})
}

func TestResolveReincarnatePatch_TargetHarnessAliasAndUnknown(t *testing.T) {
	srv := &Server{}
	agent := &store.Agent{ID: "agent-1"}
	project := &store.Project{ID: "proj-1"}

	t.Run("legacy alias gemini resolves without warning", func(t *testing.T) {
		buf := captureHubSlogWarnings(t)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/reincarnate", nil)
		targetHC := &store.HarnessConfig{Slug: "my-gemini", Harness: "gemini"}
		p, ok := srv.resolveReincarnatePatch(rec, req, agent, project, ReincarnateAgentRequest{
			HarnessConfig: "my-gemini",
			HarnessAuth:   "api-key",
		}, targetHC)
		require.True(t, ok)
		require.NotNil(t, p)
		assert.NotContains(t, buf.String(), "unknown target harness")
	})

	t.Run("unknown target harness logs warning and validates against generic", func(t *testing.T) {
		buf := captureHubSlogWarnings(t)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/reincarnate", nil)
		targetHC := &store.HarnessConfig{Slug: "my-custom", Harness: "totally-unknown-harness"}
		p, ok := srv.resolveReincarnatePatch(rec, req, agent, project, ReincarnateAgentRequest{
			HarnessConfig: "my-custom",
			HarnessAuth:   "api-key",
		}, targetHC)
		require.True(t, ok)
		require.NotNil(t, p)
		assert.Contains(t, buf.String(), "unknown target harness type when validating reincarnate harnessAuth")
	})

	t.Run("generic target harness does not warn", func(t *testing.T) {
		buf := captureHubSlogWarnings(t)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/reincarnate", nil)
		targetHC := &store.HarnessConfig{Slug: "generic", Harness: "generic"}
		p, ok := srv.resolveReincarnatePatch(rec, req, agent, project, ReincarnateAgentRequest{
			HarnessConfig: "generic",
			HarnessAuth:   "api-key",
		}, targetHC)
		require.True(t, ok)
		require.NotNil(t, p)
		assert.NotContains(t, buf.String(), "unknown target harness")
	})
}
