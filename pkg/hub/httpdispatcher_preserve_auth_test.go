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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestApplyPreserveIfNewerForResume(t *testing.T) {
	updatedAt := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	base := []ResolvedSecret{
		{
			Name:      "CODEX_AUTH",
			Type:      store.SecretTypeFile,
			Target:    "~/.codex/auth.json",
			Value:     `{"token":"hub"}`,
			Source:    store.ScopeProject,
			UpdatedAt: updatedAt,
			Version:   4,
		},
		{
			Name:      "OPENAI_API_KEY",
			Type:      store.SecretTypeEnvironment,
			Target:    "OPENAI_API_KEY",
			Value:     "sk-123",
			Source:    store.ScopeProject,
			UpdatedAt: updatedAt,
			Version:   2,
		},
	}

	t.Run("preserve true marks only file secrets without mutating input", func(t *testing.T) {
		got := applyPreserveIfNewerForResume(base, true)
		if base[0].PreserveIfNewer {
			t.Fatal("input slice was mutated")
		}
		if !got[0].PreserveIfNewer {
			t.Error("file secret PreserveIfNewer = false, want true")
		}
		if got[1].PreserveIfNewer {
			t.Error("env secret PreserveIfNewer = true, want false")
		}
		if !got[0].UpdatedAt.Equal(updatedAt) || got[0].Version != 4 {
			t.Errorf("metadata lost: UpdatedAt=%v Version=%d", got[0].UpdatedAt, got[0].Version)
		}
	})

	t.Run("preserve false leaves all secrets untouched", func(t *testing.T) {
		got := applyPreserveIfNewerForResume(base, false)
		for i, s := range got {
			if s.PreserveIfNewer {
				t.Errorf("secret[%d] PreserveIfNewer = true, want false", i)
			}
		}
	})

	t.Run("dispatcher experiment gate and shell exclusion", func(t *testing.T) {
		d := &HTTPAgentDispatcher{}
		if d.preserveRefreshedAuthOnResumeEnabled() {
			t.Fatal("nil provider must default to disabled")
		}
		enabled := false
		d.SetPreserveRefreshedAuthOnResumeEnabledProvider(func() bool { return enabled })
		if d.preserveRefreshedAuthOnResumeEnabled() {
			t.Fatal("disabled provider returned true")
		}
		enabled = true
		if !d.preserveRefreshedAuthOnResumeEnabled() {
			t.Fatal("enabled provider returned false")
		}

		normalAgent := &store.Agent{
			ID:            "a-codex",
			AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "codex"},
		}
		shellAgent := &store.Agent{
			ID:            "a-shell",
			AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "shell"},
		}

		// Resume + experiment on + non-shell -> enabled
		gotNormal := applyPreserveIfNewerForResume(base, true && d.preserveRefreshedAuthOnResumeEnabled() && !isShellAgent(normalAgent))
		if !gotNormal[0].PreserveIfNewer {
			t.Error("normal agent on resume with experiment on should preserve file secret")
		}
		// Fresh start (resume=false) -> disabled
		gotFresh := applyPreserveIfNewerForResume(base, false && d.preserveRefreshedAuthOnResumeEnabled() && !isShellAgent(normalAgent))
		if gotFresh[0].PreserveIfNewer {
			t.Error("fresh start (resume=false) must not preserve file secret")
		}
		// Shell agent on resume -> disabled
		gotShell := applyPreserveIfNewerForResume(base, true && d.preserveRefreshedAuthOnResumeEnabled() && !isShellAgent(shellAgent))
		if gotShell[0].PreserveIfNewer {
			t.Error("shell agent must not preserve file secret")
		}
	})
}
