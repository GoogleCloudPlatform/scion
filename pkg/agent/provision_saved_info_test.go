// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestSavedAgentInfoGetters(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), config.DotScion)
	agentName := "saved-agent"
	agentHome := config.GetAgentHomePath(projectDir, agentName)
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	data, err := json.Marshal(api.AgentInfo{
		Profile:       "balanced",
		Runtime:       "docker",
		HarnessConfig: "claude",
		Phase:         "stopped",
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentHome, "agent-info.json"), data, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	tests := []struct {
		name string
		get  func(string, string) string
		want string
	}{
		{name: "profile", get: savedInfoProfile, want: "balanced"},
		{name: "phase", get: GetSavedPhase, want: "stopped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.get(agentName, projectDir); got != tt.want {
				t.Fatalf("getter() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSavedAgentInfoGettersReturnEmptyForUnreadableMetadata(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), config.DotScion)
	agentName := "saved-agent"

	getters := []func(string, string) string{
		savedInfoProfile,
		GetSavedPhase,
	}
	for _, get := range getters {
		if got := get(agentName, projectDir); got != "" {
			t.Fatalf("getter() with missing metadata = %q, want empty", got)
		}
	}

	agentHome := config.GetAgentHomePath(projectDir, agentName)
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentHome, "agent-info.json"), []byte("{"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	for _, get := range getters {
		if got := get(agentName, projectDir); got != "" {
			t.Fatalf("getter() with malformed metadata = %q, want empty", got)
		}
	}
}

func TestUpdateSavedAgentInfo(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), config.DotScion)
	agentName := "saved-agent"
	agentHome := config.GetAgentHomePath(projectDir, agentName)
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	agentInfoPath := filepath.Join(agentHome, "agent-info.json")
	data, err := json.Marshal(api.AgentInfo{
		Name:          "Saved Agent",
		Profile:       "fast",
		Runtime:       "docker",
		HarnessConfig: "claude",
		Phase:         "running",
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(agentInfoPath, data, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if err := UpdateAgentConfig(agentName, projectDir, "stopped", "podman", "balanced"); err != nil {
		t.Fatalf("UpdateAgentConfig() error = %v", err)
	}
	if err := UpdateAgentConfig(agentName, projectDir, "", "", ""); err != nil {
		t.Fatalf("UpdateAgentConfig() with empty fields error = %v", err)
	}
	deletedAt := time.Date(2026, time.September, 15, 12, 0, 0, 0, time.UTC)
	if err := UpdateAgentDeletedAt(agentName, projectDir, deletedAt); err != nil {
		t.Fatalf("UpdateAgentDeletedAt() error = %v", err)
	}

	updatedData, err := os.ReadFile(agentInfoPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var got api.AgentInfo
	if err := json.Unmarshal(updatedData, &got); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if got.Name != "Saved Agent" || got.HarnessConfig != "claude" {
		t.Fatalf("unrelated fields changed: %+v", got)
	}
	if got.Phase != "stopped" || got.Runtime != "podman" || got.Profile != "balanced" {
		t.Fatalf("config fields not updated: %+v", got)
	}
	if !got.DeletedAt.Equal(deletedAt) {
		t.Fatalf("DeletedAt = %v, want %v", got.DeletedAt, deletedAt)
	}
	fi, err := os.Stat(agentInfoPath)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", fi.Mode().Perm())
	}
	tempFiles, err := filepath.Glob(filepath.Join(agentHome, ".agent-info.json.tmp-*"))
	if err != nil {
		t.Fatalf("Glob() error = %v", err)
	}
	if len(tempFiles) != 0 {
		t.Fatalf("temp files should not remain: %v", tempFiles)
	}
}

func TestUpdateSavedAgentInfoMissingAndMalformed(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), config.DotScion)
	agentName := "saved-agent"

	if err := UpdateAgentConfig(agentName, projectDir, "stopped", "", ""); err != nil {
		t.Fatalf("UpdateAgentConfig() missing file error = %v", err)
	}
	if err := UpdateAgentDeletedAt(agentName, projectDir, time.Now()); err != nil {
		t.Fatalf("UpdateAgentDeletedAt() missing file error = %v", err)
	}

	agentHome := config.GetAgentHomePath(projectDir, agentName)
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentHome, "agent-info.json"), []byte("{"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := UpdateAgentConfig(agentName, projectDir, "stopped", "", ""); err == nil {
		t.Fatal("UpdateAgentConfig() malformed file error = nil, want error")
	}
	if err := UpdateAgentDeletedAt(agentName, projectDir, time.Now()); err == nil {
		t.Fatal("UpdateAgentDeletedAt() malformed file error = nil, want error")
	}
}

// TestRepro9749_StaleActivityClearedOnStartAndAdvance verifies that
// pre-suspend Activity and InitRunID in agent-info.json are cleared when
// UpdateAgentConfig transitions to starting/running and when advanceAgentPhase
// advances starting -> running (ptone/scion#10319, repro 1).
func TestRepro9749_StaleActivityClearedOnStartAndAdvance(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), config.DotScion)
	agentName := "repro-9749-agent"
	agentHome := config.GetAgentHomePath(projectDir, agentName)
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	agentInfoPath := filepath.Join(agentHome, "agent-info.json")
	seed, err := json.Marshal(api.AgentInfo{
		Name:      agentName,
		Phase:     "suspended",
		Activity:  "idle",
		InitRunID: "old-nonce-1",
		Runtime:   "kubernetes",
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(agentInfoPath, seed, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if err := UpdateAgentConfig(agentName, projectDir, "starting", "kubernetes", "default"); err != nil {
		t.Fatalf("UpdateAgentConfig(starting) error = %v", err)
	}
	var afterStart api.AgentInfo
	raw, err := os.ReadFile(agentInfoPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if err := json.Unmarshal(raw, &afterStart); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if afterStart.Phase != "starting" || afterStart.Activity != "" || afterStart.InitRunID != "" {
		t.Fatalf("after UpdateAgentConfig(starting): phase=%q activity=%q initRunId=%q, want starting/\"\"/\"\"",
			afterStart.Phase, afterStart.Activity, afterStart.InitRunID)
	}

	// Re-seed a stale activity + initRunId in phase=starting to exercise advanceAgentPhase independently.
	seed2, _ := json.Marshal(api.AgentInfo{
		Name:      agentName,
		Phase:     "starting",
		Activity:  "idle",
		InitRunID: "old-nonce-2",
		Runtime:   "kubernetes",
	})
	if err := os.WriteFile(agentInfoPath, seed2, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	advanceAgentPhase(agentName, projectDir, "starting", "running")
	raw, err = os.ReadFile(agentInfoPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var afterAdvance api.AgentInfo
	if err := json.Unmarshal(raw, &afterAdvance); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if afterAdvance.Phase != "running" || afterAdvance.Activity != "" || afterAdvance.InitRunID != "" {
		t.Fatalf("after advanceAgentPhase(starting->running): phase=%q activity=%q initRunId=%q, want running/\"\"/\"\"",
			afterAdvance.Phase, afterAdvance.Activity, afterAdvance.InitRunID)
	}
}
