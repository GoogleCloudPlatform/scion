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

	t.Run("production dispatch gate checks resume, experiment, and shell exclusion", func(t *testing.T) {
		normalAgent := &store.Agent{
			ID:            "a-codex",
			AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "codex"},
		}
		shellAgent := &store.Agent{
			ID:            "a-shell",
			AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "shell"},
		}

		cases := []struct {
			name         string
			provider     func() bool
			agent        *store.Agent
			resume       bool
			wantPreserve bool
		}{
			{
				name:         "nil provider fails closed",
				provider:     nil,
				agent:        normalAgent,
				resume:       true,
				wantPreserve: false,
			},
			{
				name:         "experiment disabled fails closed",
				provider:     func() bool { return false },
				agent:        normalAgent,
				resume:       true,
				wantPreserve: false,
			},
			{
				name:         "fresh start (resume=false) disables preserve",
				provider:     func() bool { return true },
				agent:        normalAgent,
				resume:       false,
				wantPreserve: false,
			},
			{
				name:         "shell harness excluded even on resume with experiment on",
				provider:     func() bool { return true },
				agent:        shellAgent,
				resume:       true,
				wantPreserve: false,
			},
			{
				name:         "resume + experiment on + non-shell enables preserve",
				provider:     func() bool { return true },
				agent:        normalAgent,
				resume:       true,
				wantPreserve: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d := &HTTPAgentDispatcher{}
				if tc.provider != nil {
					d.SetPreserveRefreshedAuthOnResumeEnabledProvider(tc.provider)
				}
				gotGate := d.shouldPreserveRefreshedAuthOnResume(tc.agent, tc.resume)
				if gotGate != tc.wantPreserve {
					t.Fatalf("shouldPreserveRefreshedAuthOnResume() = %v, want %v", gotGate, tc.wantPreserve)
				}
				gotSecrets := applyPreserveIfNewerForResume(base, gotGate)
				if gotSecrets[0].PreserveIfNewer != tc.wantPreserve {
					t.Errorf("file secret PreserveIfNewer = %v, want %v", gotSecrets[0].PreserveIfNewer, tc.wantPreserve)
				}
				if gotSecrets[1].PreserveIfNewer {
					t.Error("env secret must never have PreserveIfNewer=true")
				}
			})
		}
	})
}

func TestApplyAuthRefreshWriteback(t *testing.T) {
	base := []ResolvedSecret{
		{Name: "CODEX_AUTH", Type: store.SecretTypeFile, Source: store.ScopeProject, Version: 5, RefreshWriteback: true},
		{Name: "USER_AUTH", Type: store.SecretTypeFile, Source: store.ScopeUser, Version: 2, RefreshWriteback: true},
		{Name: "STATIC_FILE", Type: store.SecretTypeFile, Source: store.ScopeProject, Version: 1, RefreshWriteback: false},
		{Name: "API_KEY", Type: store.SecretTypeEnvironment, Source: store.ScopeProject, RefreshWriteback: true},
		{Name: "HUB_FILE", Type: store.SecretTypeFile, Source: store.ScopeHub, Version: 1, RefreshWriteback: true},
	}

	normalAgent := &store.Agent{ID: "a1", AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "codex"}}
	shellAgent := &store.Agent{ID: "a2", AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "shell"}}

	t.Run("experiment off clears RefreshWriteback", func(t *testing.T) {
		d := &HTTPAgentDispatcher{}
		d.SetAuthSecretRefreshWritebackEnabledProvider(func() bool { return false })
		got := applyAuthRefreshWriteback(base, d.shouldEnableAuthRefreshWriteback(normalAgent))
		for i, s := range got {
			if s.RefreshWriteback {
				t.Errorf("secret[%d] (%s) RefreshWriteback = true, want false", i, s.Name)
			}
		}
	})

	t.Run("shell agent clears RefreshWriteback even when experiment on", func(t *testing.T) {
		d := &HTTPAgentDispatcher{}
		d.SetAuthSecretRefreshWritebackEnabledProvider(func() bool { return true })
		got := applyAuthRefreshWriteback(base, d.shouldEnableAuthRefreshWriteback(shellAgent))
		for i, s := range got {
			if s.RefreshWriteback {
				t.Errorf("secret[%d] (%s) RefreshWriteback = true for shell agent, want false", i, s.Name)
			}
		}
	})

	t.Run("experiment on keeps RefreshWriteback only on opted-in project/user file secrets", func(t *testing.T) {
		d := &HTTPAgentDispatcher{}
		d.SetAuthSecretRefreshWritebackEnabledProvider(func() bool { return true })
		got := applyAuthRefreshWriteback(base, d.shouldEnableAuthRefreshWriteback(normalAgent))
		want := []bool{true, true, false, false, false}
		for i, w := range want {
			if got[i].RefreshWriteback != w {
				t.Errorf("secret[%d] (%s) RefreshWriteback = %v, want %v", i, got[i].Name, got[i].RefreshWriteback, w)
			}
		}
	})
}
