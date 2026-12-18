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

package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func newTestContainerScriptHarness(t *testing.T) (*ContainerScriptHarness, string) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: testharness\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	entry := config.HarnessConfigEntry{
		Harness:          "testharness",
		Image:            "scion-test:latest",
		ConfigDir:        ".test",
		SkillsDir:        ".test/skills",
		InterruptKey:     "Escape",
		InstructionsFile: ".test/INSTRUCTIONS.md",
		SystemPromptFile: ".test/system.md",
		SystemPromptMode: "native",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
			Timeout:          "10s",
			LifecycleEvents:  []string{"pre-start"},
		},
		Command: &config.HarnessCommandConfig{
			Base:         []string{"testcli"},
			ResumeFlag:   "--resume",
			TaskFlag:     "--prompt",
			TaskPosition: "after_base_args",
		},
		EnvTemplate: map[string]string{
			"TEST_AGENT": "{{ .AgentName }}",
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}
	return h, dir
}

func TestContainerScriptHarness_BasicGetters(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	if h.Name() != "testharness" {
		t.Errorf("Name=%q", h.Name())
	}
	if h.DefaultConfigDir() != ".test" {
		t.Errorf("DefaultConfigDir=%q", h.DefaultConfigDir())
	}
	if h.SkillsDir() != ".test/skills" {
		t.Errorf("SkillsDir=%q", h.SkillsDir())
	}
	if h.GetInterruptKey() != "Escape" {
		t.Errorf("GetInterruptKey=%q", h.GetInterruptKey())
	}
	cmd := h.GetCommand("hello", false, []string{"--debug"})
	want := []string{"testcli", "--debug", "--prompt", "hello"}
	if strings.Join(cmd, " ") != strings.Join(want, " ") {
		t.Errorf("GetCommand=%v want %v", cmd, want)
	}
	cmd2 := h.GetCommand("", true, nil)
	want2 := []string{"testcli", "--resume"}
	if strings.Join(cmd2, " ") != strings.Join(want2, " ") {
		t.Errorf("GetCommand resume=%v want %v", cmd2, want2)
	}
}

func TestContainerScriptHarness_GetCommand_ResumeDoesNotInjectSyntheticPrompt(t *testing.T) {
	// AgentManager.Start owns resume-prompt selection so message-triggered wakes
	// can launch promptless. GetCommand must not inject DefaultResumePrompt on its own.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: resumetest\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	withTaskFlag := config.HarnessConfigEntry{
		Harness: "resumetest",
		Image:   "scion-test:latest",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
			Timeout:          "10s",
			LifecycleEvents:  []string{"pre-start"},
		},
		Command: &config.HarnessCommandConfig{
			Base:         []string{"opencode-launch"},
			ResumeFlag:   "--continue",
			TaskFlag:     "--prompt",
			TaskPosition: "before_base_args",
		},
	}
	h, err := NewContainerScriptHarness(dir, withTaskFlag)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	// Initial start: task is passed through normally.
	cmd := h.GetCommand("do something", false, nil)
	want := []string{"opencode-launch", "--prompt", "do something"}
	if strings.Join(cmd, " ") != strings.Join(want, " ") {
		t.Errorf("initial start: GetCommand=%v want %v", cmd, want)
	}

	// Resume without task: promptless (no task_flag injected by GetCommand).
	cmd = h.GetCommand("", true, nil)
	want = []string{"opencode-launch", "--continue"}
	if strings.Join(cmd, " ") != strings.Join(want, " ") {
		t.Errorf("resume without task: GetCommand=%v want %v", cmd, want)
	}

	// Resume with explicit task: explicit task is passed via task_flag.
	cmd = h.GetCommand("new work", true, nil)
	want = []string{"opencode-launch", "--continue", "--prompt", "new work"}
	if strings.Join(cmd, " ") != strings.Join(want, " ") {
		t.Errorf("resume with task: GetCommand=%v want %v", cmd, want)
	}

	if !h.HasTaskFlag() {
		t.Error("HasTaskFlag() = false, want true")
	}
}

func TestWakeResumeInstruction(t *testing.T) {
	ts := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	const reset = "The container root filesystem and /tmp were reset (home, workspace, and mounted volumes are preserved)."
	tests := []struct {
		name  string
		prior *api.PriorStatus
		want  string
	}{
		{
			name:  "nil prior status",
			prior: nil,
			want:  "Resumed session after suspension to handle the message above. " + reset + " Respond to the message first, then check for other pending work.",
		},
		{
			name:  "empty activity",
			prior: &api.PriorStatus{Summary: "ignored"},
			want:  "Resumed session after suspension to handle the message above. " + reset + " Respond to the message first, then check for other pending work.",
		},
		{
			name:  "completed with timestamp and summary",
			prior: &api.PriorStatus{Activity: "completed", Summary: "PR #123 opened", At: ts},
			want:  "Resumed session after suspension to handle the message above. " + reset + " Last reported status: task_completed at 2026-11-23T12:00:00Z (PR #123 opened). Respond to the message first; do not repeat completed work.",
		},
		{
			name:  "idle with timestamp and summary",
			prior: &api.PriorStatus{Activity: "idle", Summary: "waiting for review", At: ts},
			want:  "Resumed session after suspension to handle the message above. " + reset + " Last reported status: idle at 2026-11-23T12:00:00Z (waiting for review). Respond to the message first, then check for other pending work.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := WakeResumeInstruction(tc.prior); got != tc.want {
				t.Errorf("WakeResumeInstruction() =\n  %q\nwant:\n  %q", got, tc.want)
			}
		})
	}
}

func TestResumePromptForPriorStatus(t *testing.T) {
	ts := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	const reset = "The container root filesystem and /tmp were reset (home, workspace, and mounted volumes are preserved)."
	tests := []struct {
		name  string
		prior *api.PriorStatus
		want  string
	}{
		{
			name:  "nil falls back to default",
			prior: nil,
			want:  DefaultResumePrompt,
		},
		{
			name:  "empty activity falls back to default",
			prior: &api.PriorStatus{Summary: "ignored"},
			want:  DefaultResumePrompt,
		},
		{
			name:  "completed with timestamp and summary",
			prior: &api.PriorStatus{Activity: "completed", Summary: "PR #123 opened", At: ts},
			want:  "Resumed session from suspension. " + reset + " Last reported status: task_completed at 2026-11-23T12:00:00Z (PR #123 opened). Check for new messages; do not repeat completed work.",
		},
		{
			name:  "completed with timestamp only",
			prior: &api.PriorStatus{Activity: "completed", At: ts},
			want:  "Resumed session from suspension. " + reset + " Last reported status: task_completed at 2026-11-23T12:00:00Z. Check for new messages; do not repeat completed work.",
		},
		{
			name:  "completed with summary only",
			prior: &api.PriorStatus{Activity: "COMPLETED", Summary: "done"},
			want:  "Resumed session from suspension. " + reset + " Last reported status: task_completed (done). Check for new messages; do not repeat completed work.",
		},
		{
			name:  "completed with neither timestamp nor summary",
			prior: &api.PriorStatus{Activity: "completed"},
			want:  "Resumed session from suspension. " + reset + " Last reported status: task_completed. Check for new messages; do not repeat completed work.",
		},
		{
			name:  "idle with timestamp and summary",
			prior: &api.PriorStatus{Activity: "idle", Summary: "waiting for review", At: ts},
			want:  "Resumed session from suspension. " + reset + " Last reported status: idle at 2026-11-23T12:00:00Z (waiting for review). Check for pending work or new messages.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResumePromptForPriorStatus(tc.prior); got != tc.want {
				t.Errorf("ResumePromptForPriorStatus() =\n  %q\nwant:\n  %q", got, tc.want)
			}
		})
	}
}

func TestDefaultResumePrompt_MentionsSuspensionAndTmpReset(t *testing.T) {
	for _, sub := range []string{"suspension", "/tmp", "root filesystem", "home, workspace, and mounted volumes"} {
		if !strings.Contains(DefaultResumePrompt, sub) {
			t.Errorf("DefaultResumePrompt = %q, want substring %q", DefaultResumePrompt, sub)
		}
	}
}

func TestSuspendResetNotice(t *testing.T) {
	tests := []struct {
		name        string
		persistence ResumePersistence
		wantSub     []string
		forbidSub   []string
	}{
		{
			name:        "both home and workspace preserved",
			persistence: ResumePersistence{HomePreserved: true, WorkspacePreserved: true},
			wantSub:     []string{"root filesystem", "/tmp", "home, workspace, and mounted volumes are preserved"},
			forbidSub:   []string{"freshly cloned", "unpushed", "session history"},
		},
		{
			name:        "home reset workspace preserved",
			persistence: ResumePersistence{HomePreserved: false, WorkspacePreserved: true},
			wantSub:     []string{"root filesystem", "/tmp", "$HOME", "session history", "/workspace and mounted volumes were preserved"},
			forbidSub:   []string{"home, workspace, and mounted volumes are preserved", "freshly cloned", "unpushed"},
		},
		{
			name:        "home preserved workspace reset fresh clone",
			persistence: ResumePersistence{HomePreserved: true, WorkspacePreserved: false, FreshClone: true},
			wantSub:     []string{"root filesystem", "/tmp", "/workspace", "freshly cloned", "unpushed local work was not preserved", "$HOME and mounted volumes were preserved"},
			forbidSub:   []string{"home, workspace, and mounted volumes are preserved", "session history"},
		},
		{
			name:        "home preserved workspace reset empty",
			persistence: ResumePersistence{HomePreserved: true, WorkspacePreserved: false, FreshClone: false},
			wantSub:     []string{"root filesystem", "/tmp", "/workspace", "unpersisted workspace files were not preserved", "$HOME and mounted volumes were preserved"},
			forbidSub:   []string{"home, workspace, and mounted volumes are preserved", "freshly cloned"},
		},
		{
			name:        "both reset fresh clone",
			persistence: ResumePersistence{HomePreserved: false, WorkspacePreserved: false, FreshClone: true},
			wantSub:     []string{"root filesystem", "/tmp", "$HOME", "session history", "/workspace", "freshly cloned", "unpushed local work was not preserved", "mounted shared volumes were preserved"},
			forbidSub:   []string{"home, workspace, and mounted volumes are preserved"},
		},
		{
			name:        "both reset empty",
			persistence: ResumePersistence{HomePreserved: false, WorkspacePreserved: false, FreshClone: false},
			wantSub:     []string{"root filesystem", "/tmp", "$HOME", "session history", "/workspace", "unpersisted workspace files were not preserved", "mounted shared volumes were preserved"},
			forbidSub:   []string{"home, workspace, and mounted volumes are preserved", "freshly cloned"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SuspendResetNotice(tc.persistence)
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("SuspendResetNotice(%+v) = %q, want substring %q", tc.persistence, got, sub)
				}
			}
			for _, sub := range tc.forbidSub {
				if strings.Contains(got, sub) {
					t.Errorf("SuspendResetNotice(%+v) = %q, must not contain %q", tc.persistence, got, sub)
				}
			}
		})
	}
}

func TestResumeAndWakePromptFor_Persistence(t *testing.T) {
	ts := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	completed := &api.PriorStatus{Activity: "completed", Summary: "PR #123 opened", At: ts}
	idle := &api.PriorStatus{Activity: "idle", Summary: "waiting", At: ts}
	ephemeralClone := ResumePersistence{HomePreserved: false, WorkspacePreserved: false, FreshClone: true}
	nfsWorkspaceOnly := ResumePersistence{HomePreserved: false, WorkspacePreserved: true}

	t.Run("standalone nil prior fresh clone", func(t *testing.T) {
		got := ResumePromptFor(nil, ephemeralClone)
		if !strings.Contains(got, "fresh harness session") {
			t.Errorf("got %q, want mention of fresh harness session", got)
		}
		if !strings.Contains(got, "unpushed local work was not preserved") {
			t.Errorf("got %q, want unpushed work warning", got)
		}
		if strings.Contains(got, "home, workspace, and mounted volumes are preserved") {
			t.Errorf("got %q, must not falsely claim home/workspace preserved", got)
		}
	})

	t.Run("standalone completed prior nfs workspace", func(t *testing.T) {
		got := ResumePromptFor(completed, nfsWorkspaceOnly)
		if !strings.Contains(got, "Last reported status: task_completed") {
			t.Errorf("got %q, want prior status clause", got)
		}
		if !strings.Contains(got, "/workspace and mounted volumes were preserved") {
			t.Errorf("got %q, want workspace preserved notice", got)
		}
		if !strings.Contains(got, "do not repeat completed work") {
			t.Errorf("got %q, want completed work guard", got)
		}
	})

	t.Run("wake idle prior fresh clone", func(t *testing.T) {
		got := WakeResumeInstructionFor(idle, ephemeralClone)
		if !strings.Contains(got, "handle the message above") {
			t.Errorf("got %q, want wake prefix", got)
		}
		if !strings.Contains(got, "unpushed local work was not preserved") {
			t.Errorf("got %q, want unpushed work warning", got)
		}
		if !strings.Contains(got, "Last reported status: idle") {
			t.Errorf("got %q, want prior status clause", got)
		}
	})

	t.Run("both preserved matches legacy helpers", func(t *testing.T) {
		both := ResumePersistence{HomePreserved: true, WorkspacePreserved: true}
		if got, want := ResumePromptFor(completed, both), ResumePromptForPriorStatus(completed); got != want {
			t.Errorf("ResumePromptFor(both) = %q, want %q", got, want)
		}
		if got, want := WakeResumeInstructionFor(idle, both), WakeResumeInstruction(idle); got != want {
			t.Errorf("WakeResumeInstructionFor(both) = %q, want %q", got, want)
		}
	})
}

func TestContainerScriptHarness_GetCommand_ResumeNoTaskFlag(t *testing.T) {
	// Harness WITHOUT task_flag: resume without task does NOT inject synthetic prompt.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: noflagtest\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	noTaskFlag := config.HarnessConfigEntry{
		Harness: "noflagtest",
		Image:   "scion-test:latest",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
			Timeout:          "10s",
			LifecycleEvents:  []string{"pre-start"},
		},
		Command: &config.HarnessCommandConfig{
			Base:         []string{"grok", "--yolo"},
			ResumeFlag:   "-c",
			TaskPosition: "after_base_args",
		},
	}
	h, err := NewContainerScriptHarness(dir, noTaskFlag)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	// Resume without task: no synthetic prompt (no task_flag configured).
	cmd := h.GetCommand("", true, nil)
	want := []string{"grok", "--yolo", "-c"}
	if strings.Join(cmd, " ") != strings.Join(want, " ") {
		t.Errorf("resume no task_flag: GetCommand=%v want %v", cmd, want)
	}
}

func TestContainerScriptHarness_ValidateCommand_Hermes(t *testing.T) {
	dir := t.TempDir()
	if err := config.SeedHarnessConfigFromDir(dir, harnesses.FS, "hermes", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir(hermes): %v", err)
	}
	hcDir, err := config.LoadHarnessConfigDir(dir)
	if err != nil {
		t.Fatalf("LoadHarnessConfigDir(hermes): %v", err)
	}
	h, err := NewContainerScriptHarness(dir, hcDir.Config)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness(hermes): %v", err)
	}

	// Bundled hermes config allows taskless fresh start and taskless resume.
	if err := ValidateCommand(h, "", false, nil); err != nil {
		t.Errorf("ValidateCommand(hermes, taskless fresh) = %v, want nil", err)
	}
	if err := ValidateCommand(h, "", true, nil); err != nil {
		t.Errorf("ValidateCommand(hermes, taskless resume) = %v, want nil", err)
	}
	if err := ValidateEntryCommand(config.HarnessConfigSourceBrokerLocal, hcDir.Config, "", false, nil); err != nil {
		t.Errorf("ValidateEntryCommand(hermes, taskless fresh) = %v, want nil", err)
	}
	if err := ValidateEntryCommand(config.HarnessConfigSourceBrokerLocal, hcDir.Config, "", true, nil); err != nil {
		t.Errorf("ValidateEntryCommand(hermes, taskless resume) = %v, want nil", err)
	}

	// Bundled hermes config refuses tasked fresh start and resume-with-prompt.
	if err := ValidateCommand(h, "fix the bug", false, nil); !errors.Is(err, ErrHermesTaskStartUnsupported) {
		t.Errorf("ValidateCommand(hermes, tasked fresh) = %v, want ErrHermesTaskStartUnsupported", err)
	}
	if err := ValidateCommand(h, "continue fixing", true, nil); !errors.Is(err, ErrHermesResumeWithTaskUnsupported) {
		t.Errorf("ValidateCommand(hermes, tasked resume) = %v, want ErrHermesResumeWithTaskUnsupported", err)
	}
	if err := ValidateEntryCommand(config.HarnessConfigSourceBrokerLocal, hcDir.Config, "fix the bug", false, nil); !errors.Is(err, ErrHermesTaskStartUnsupported) {
		t.Errorf("ValidateEntryCommand(hermes, tasked fresh) = %v, want ErrHermesTaskStartUnsupported", err)
	}
	if err := ValidateEntryCommand(config.HarnessConfigSourceBrokerLocal, hcDir.Config, "continue fixing", true, nil); !errors.Is(err, ErrHermesResumeWithTaskUnsupported) {
		t.Errorf("ValidateEntryCommand(hermes, tasked resume) = %v, want ErrHermesResumeWithTaskUnsupported", err)
	}

	// Custom hermes config that declares task_flag permits tasked starts/resumes.
	customEntry := hcDir.Config
	customCmd := *hcDir.Config.Command
	customCmd.TaskFlag = "--prompt"
	customEntry.Command = &customCmd
	hCustom, err := NewContainerScriptHarness(dir, customEntry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness(hermes custom): %v", err)
	}
	if err := ValidateCommand(hCustom, "fix the bug", false, nil); err != nil {
		t.Errorf("ValidateCommand(hermes with task_flag, fresh) = %v, want nil", err)
	}
	if err := ValidateCommand(hCustom, "continue fixing", true, nil); err != nil {
		t.Errorf("ValidateCommand(hermes with task_flag, resume) = %v, want nil", err)
	}
	if err := ValidateEntryCommand(config.HarnessConfigSourceBrokerLocal, customEntry, "fix the bug", false, nil); err != nil {
		t.Errorf("ValidateEntryCommand(hermes with task_flag, fresh) = %v, want nil", err)
	}

	// Other container-script harnesses without task_flag (e.g. claude) are unaffected.
	claudeEntry := hcDir.Config
	claudeEntry.Harness = "claude"
	hClaude, err := NewContainerScriptHarness(dir, claudeEntry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness(claude): %v", err)
	}
	if err := ValidateCommand(hClaude, "fix the bug", false, nil); err != nil {
		t.Errorf("ValidateCommand(claude, tasked fresh) = %v, want nil", err)
	}
	if err := ValidateEntryCommand(config.HarnessConfigSourceBrokerLocal, claudeEntry, "fix the bug", true, nil); err != nil {
		t.Errorf("ValidateEntryCommand(claude, tasked resume) = %v, want nil", err)
	}
}

func TestContainerScriptHarness_GetInterruptSequence(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: seqtest\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")

	// No sequence configured — should return nil.
	entry := config.HarnessConfigEntry{
		Harness:      "seqtest",
		Image:        "scion-test:latest",
		InterruptKey: "C-c",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatal(err)
	}
	if seq := h.GetInterruptSequence(); seq != nil {
		t.Errorf("expected nil sequence, got %v", seq)
	}

	// With interrupt_sequence and interrupt_signal=sequence.
	entry.InterruptSequence = []string{"Escape", "Escape", "Escape"}
	entry.InterruptSignal = "sequence"
	h2, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatal(err)
	}
	seq := h2.GetInterruptSequence()
	if len(seq) != 3 {
		t.Fatalf("expected 3-key sequence, got %v", seq)
	}
	for i, want := range []string{"Escape", "Escape", "Escape"} {
		if seq[i] != want {
			t.Errorf("seq[%d]=%q, want %q", i, seq[i], want)
		}
	}

	// With interrupt_sequence populated but no explicit interrupt_signal — still returns sequence.
	entry.InterruptSignal = ""
	h3, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatal(err)
	}
	if seq := h3.GetInterruptSequence(); len(seq) != 3 {
		t.Errorf("expected sequence even without signal field, got %v", seq)
	}
}

func TestContainerScriptHarness_GetEnvTemplating(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	env := h.GetEnv("agent42", "/home/scion", "scion")
	if env["SCION_AGENT_NAME"] != "agent42" {
		t.Errorf("SCION_AGENT_NAME=%q", env["SCION_AGENT_NAME"])
	}
	if env["TEST_AGENT"] != "agent42" {
		t.Errorf("TEST_AGENT=%q want agent42", env["TEST_AGENT"])
	}
}

func TestContainerScriptHarness_StagesBundle(t *testing.T) {
	h, configDir := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()

	// Stage some inputs first to verify the manifest references them.
	if err := h.InjectAgentInstructions(agentHome, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := h.InjectSystemPrompt(agentHome, []byte("system")); err != nil {
		t.Fatal(err)
	}

	if err := h.Provision(context.Background(), "agent1", agentHome, agentHome, "/workspace"); err != nil {
		t.Fatalf("Provision: %v", err)
	}

	bundle := filepath.Join(agentHome, ".scion", "harness")
	for _, want := range []string{
		"config.yaml",
		"provision.py",
		"manifest.json",
		"inputs/instructions.md",
		"inputs/system-prompt.md",
		"outputs",
		"secrets",
	} {
		full := filepath.Join(bundle, want)
		if _, err := os.Stat(full); err != nil {
			t.Errorf("missing staged file %s: %v", want, err)
		}
	}

	// Manifest should be valid JSON and reference container-side paths.
	manifestData, err := os.ReadFile(filepath.Join(bundle, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest ProvisionManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		t.Fatalf("manifest JSON: %v", err)
	}
	if manifest.SchemaVersion != 1 {
		t.Errorf("schema_version=%d", manifest.SchemaVersion)
	}
	if manifest.HarnessConfig.Provisioner == nil || manifest.HarnessConfig.Provisioner.Type != "container-script" {
		t.Errorf("manifest.HarnessConfig.Provisioner unset or wrong type")
	}
	if !strings.HasPrefix(manifest.HarnessBundleDir, "$HOME/.scion/harness") {
		t.Errorf("HarnessBundleDir=%q does not target $HOME", manifest.HarnessBundleDir)
	}
	if !strings.HasSuffix(manifest.Inputs.Instructions, "instructions.md") {
		t.Errorf("manifest.Inputs.Instructions=%q", manifest.Inputs.Instructions)
	}
	if !strings.HasSuffix(manifest.Outputs.Env, "env.json") {
		t.Errorf("manifest.Outputs.Env=%q", manifest.Outputs.Env)
	}

	// Hook wrapper should be staged and executable.
	wrapper := filepath.Join(agentHome, ".scion", "hooks", "pre-start.d", "20-harness-provision")
	info, err := os.Stat(wrapper)
	if err != nil {
		t.Fatalf("missing hook wrapper: %v", err)
	}
	if info.Mode().Perm()&0111 == 0 {
		t.Errorf("hook wrapper not executable: mode=%v", info.Mode())
	}
	wrapperData, _ := os.ReadFile(wrapper)
	if !strings.Contains(string(wrapperData), "sciontool harness provision --manifest") {
		t.Errorf("hook wrapper missing sciontool invocation: %s", wrapperData)
	}

	// Verify provision.py was copied (executable).
	if _, err := os.Stat(filepath.Join(bundle, "provision.py")); err != nil {
		t.Fatalf("provision.py not staged: %v", err)
	}

	// Cleanup hint — silence unused variable.
	_ = configDir
}

func TestContainerScriptHarness_ResolveAuth_StagesCandidateEnv(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	resolved, err := h.ResolveAuth(api.AuthConfig{
		EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-xxx"},
	})
	if err != nil {
		t.Fatalf("ResolveAuth: %v", err)
	}
	if resolved.Method != "container-script" {
		t.Errorf("Method=%q", resolved.Method)
	}
	if resolved.EnvVars["ANTHROPIC_API_KEY"] != "sk-ant-xxx" {
		t.Errorf("missing ANTHROPIC_API_KEY in env")
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_WritesCandidates(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()
	resolved := &api.ResolvedAuth{
		Method:  "container-script",
		EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-x"},
	}
	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if payload["resolved_method"] != "container-script" {
		t.Errorf("resolved_method=%v", payload["resolved_method"])
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_ExplicitTypeFromResolvedAuth(t *testing.T) {
	// Regression test: when SCION_HARNESS_SELECTED_AUTH is present in the
	// resolved auth's env vars, explicit_type in auth-candidates.json must
	// come from it — not from c.entry.AuthSelectedType (which may be empty).
	// This ensures the container-side provisioner uses the Go side's resolved
	// auth method instead of falling back to auto-detection, which can pick a
	// wrong higher-priority method (e.g., api-key over vertex-ai).
	// entry.AuthSelectedType is intentionally empty here (zero value from
	// newTestContainerScriptHarness) to isolate the resolved-auth signal.
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()

	// Simulate the scenario: resolved auth knows it's vertex-ai
	// (SCION_HARNESS_SELECTED_AUTH), but c.entry.AuthSelectedType is empty
	// (harness config metadata doesn't have it). Both ANTHROPIC_API_KEY and
	// GOOGLE_CLOUD_PROJECT are present as candidates.
	resolved := &api.ResolvedAuth{
		Method: "container-script",
		EnvVars: map[string]string{
			"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
			"ANTHROPIC_API_KEY":           "sk-test",
			"GOOGLE_CLOUD_PROJECT":        "my-project",
			"GOOGLE_CLOUD_REGION":         "us-central1",
		},
	}
	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if payload["explicit_type"] != "vertex-ai" {
		t.Errorf("explicit_type=%v, want vertex-ai", payload["explicit_type"])
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_ExplicitTypeFallsBackToEntry(t *testing.T) {
	// When SCION_HARNESS_SELECTED_AUTH is absent from resolved env vars,
	// explicit_type should fall back to c.entry.AuthSelectedType.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: testharness\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	entry := config.HarnessConfigEntry{
		Harness:          "testharness",
		Image:            "scion-test:latest",
		AuthSelectedType: "api-key",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	agentHome := t.TempDir()
	resolved := &api.ResolvedAuth{
		Method:  "container-script",
		EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-test"},
	}
	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if payload["explicit_type"] != "api-key" {
		t.Errorf("explicit_type=%v, want api-key", payload["explicit_type"])
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_RejectsHarnessImplementationName(t *testing.T) {
	// Regression test for data-corruption bug: if a prior backfill incorrectly
	// wrote the harness implementation name ("container-script") into
	// SCION_HARNESS_SELECTED_AUTH, ApplyAuthSettings must discard it and fall
	// back to c.entry.AuthSelectedType rather than propagating it as
	// explicit_type — which would crash the container-side provisioner with
	// "unknown auth type 'container-script'".
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: testharness\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	entry := config.HarnessConfigEntry{
		Harness:          "testharness",
		Image:            "scion-test:latest",
		AuthSelectedType: "vertex-ai",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	agentHome := t.TempDir()
	// Simulate corrupted state: SCION_HARNESS_SELECTED_AUTH contains the
	// harness implementation name instead of a valid auth type.
	resolved := &api.ResolvedAuth{
		Method: "container-script",
		EnvVars: map[string]string{
			"SCION_HARNESS_SELECTED_AUTH": "container-script",
			"ANTHROPIC_API_KEY":           "sk-test",
		},
	}
	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	// Must fall back to c.entry.AuthSelectedType, NOT use "container-script".
	if payload["explicit_type"] != "vertex-ai" {
		t.Errorf("explicit_type=%v, want vertex-ai (should reject container-script)", payload["explicit_type"])
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_RejectsAllImplementationNames(t *testing.T) {
	// Verify that all known harness implementation names are rejected.
	for _, implName := range []string{"container-script", "generic", "builtin", "passthrough"} {
		t.Run(implName, func(t *testing.T) {
			h, _ := newTestContainerScriptHarness(t)
			agentHome := t.TempDir()
			resolved := &api.ResolvedAuth{
				Method: "container-script",
				EnvVars: map[string]string{
					"SCION_HARNESS_SELECTED_AUTH": implName,
				},
			}
			if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]interface{}
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("invalid JSON: %v", err)
			}
			// explicit_type must NOT be the implementation name.
			if payload["explicit_type"] == implName {
				t.Errorf("explicit_type=%v — should have been rejected", implName)
			}
		})
	}
}

func TestIsHarnessImplementationName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"container-script", true},
		{"generic", true},
		{"builtin", true},
		{"passthrough", true},
		{"vertex-ai", false},
		{"api-key", false},
		{"oauth-token", false},
		{"auth-file", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsHarnessImplementationName(tt.name); got != tt.want {
				t.Errorf("IsHarnessImplementationName(%q)=%v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func newClaudeHarness(t *testing.T) *ContainerScriptHarness {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: claude\nimage: scion-claude:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	entry := config.HarnessConfigEntry{
		Harness: "claude",
		Image:   "scion-claude:latest",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "builtin",
			InterfaceVersion: 1,
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}
	return h
}

func TestContainerScriptHarness_ResolveAuth_SetsGoogleCloudLocation(t *testing.T) {
	// ResolveAuth must set GOOGLE_CLOUD_LOCATION alongside GOOGLE_CLOUD_REGION
	// so that GOOGLE_CLOUD_LOCATION survives the auth env filtering in run.go
	// (which deletes auth keys not in resolved.EnvVars). Without this, Gemini
	// CLI's vertex-ai validation fails because it requires GOOGLE_CLOUD_LOCATION.
	h, _ := newTestContainerScriptHarness(t)

	resolved, err := h.ResolveAuth(api.AuthConfig{
		GoogleCloudProject: "my-project",
		GoogleCloudRegion:  "us-central1",
	})
	if err != nil {
		t.Fatalf("ResolveAuth: %v", err)
	}

	if got := resolved.EnvVars["GOOGLE_CLOUD_REGION"]; got != "us-central1" {
		t.Errorf("GOOGLE_CLOUD_REGION=%q, want %q", got, "us-central1")
	}
	if got := resolved.EnvVars["GOOGLE_CLOUD_LOCATION"]; got != "us-central1" {
		t.Errorf("GOOGLE_CLOUD_LOCATION=%q, want %q — must be set alongside GOOGLE_CLOUD_REGION", got, "us-central1")
	}
	if got := resolved.EnvVars["GOOGLE_CLOUD_PROJECT"]; got != "my-project" {
		t.Errorf("GOOGLE_CLOUD_PROJECT=%q, want %q", got, "my-project")
	}
}

func TestContainerScriptHarness_ResolveAuth_NoLocationWhenRegionEmpty(t *testing.T) {
	// When GoogleCloudRegion is empty, neither GOOGLE_CLOUD_REGION nor
	// GOOGLE_CLOUD_LOCATION should be set.
	h, _ := newTestContainerScriptHarness(t)

	resolved, err := h.ResolveAuth(api.AuthConfig{
		GoogleCloudProject: "my-project",
		GoogleCloudRegion:  "",
	})
	if err != nil {
		t.Fatalf("ResolveAuth: %v", err)
	}

	if _, ok := resolved.EnvVars["GOOGLE_CLOUD_REGION"]; ok {
		t.Error("GOOGLE_CLOUD_REGION should not be set when GoogleCloudRegion is empty")
	}
	if _, ok := resolved.EnvVars["GOOGLE_CLOUD_LOCATION"]; ok {
		t.Error("GOOGLE_CLOUD_LOCATION should not be set when GoogleCloudRegion is empty")
	}
}

func TestContainerScriptHarness_ResolveAuth_NoBuiltinClaudeVertexTranslation(t *testing.T) {
	// Container-side provisioning (harnesses/claude/provision.py) owns
	// translating GOOGLE_CLOUD_PROJECT and the Vertex location into
	// ANTHROPIC_VERTEX_PROJECT_ID / CLOUD_ML_REGION / CLAUDE_CODE_USE_VERTEX
	// (ptone/scion#4154, ptone/scion#3133). ResolveAuth must forward the
	// untranslated GCP discovery vars and SCION_HARNESS_SELECTED_AUTH without
	// synthesising the Anthropic-specific Vertex env vars on the host side.
	cases := []struct {
		name string
		cfg  api.AuthConfig
		want map[string]string
	}{
		{
			name: "explicit vertex-ai with project and region",
			cfg: api.AuthConfig{
				SelectedType:       "vertex-ai",
				GoogleCloudProject: "my-project",
				GoogleCloudRegion:  "us-central1",
			},
			want: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        "my-project",
				"GOOGLE_CLOUD_REGION":         "us-central1",
				"GOOGLE_CLOUD_LOCATION":       "us-central1",
			},
		},
		{
			name: "unselected with project and region",
			cfg: api.AuthConfig{
				GoogleCloudProject: "inferred-project",
				GoogleCloudRegion:  "europe-west1",
			},
			want: map[string]string{
				"GOOGLE_CLOUD_PROJECT":  "inferred-project",
				"GOOGLE_CLOUD_REGION":   "europe-west1",
				"GOOGLE_CLOUD_LOCATION": "europe-west1",
			},
		},
		{
			name: "explicit vertex-ai without region",
			cfg: api.AuthConfig{
				SelectedType:       "vertex-ai",
				GoogleCloudProject: "some-project",
			},
			want: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        "some-project",
			},
		},
		{
			name: "explicit vertex-ai with api-key also present",
			cfg: api.AuthConfig{
				SelectedType:       "vertex-ai",
				GoogleCloudProject: "some-project",
				GoogleCloudRegion:  "us-central1",
				EnvVars:            map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test"},
			},
			want: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        "some-project",
				"GOOGLE_CLOUD_REGION":         "us-central1",
				"GOOGLE_CLOUD_LOCATION":       "us-central1",
				"ANTHROPIC_API_KEY":           "sk-ant-test",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newClaudeHarness(t)
			resolved, err := h.ResolveAuth(tc.cfg)
			if err != nil {
				t.Fatalf("ResolveAuth: %v", err)
			}
			for _, forbidden := range []string{"CLAUDE_CODE_USE_VERTEX", "ANTHROPIC_VERTEX_PROJECT_ID", "CLOUD_ML_REGION"} {
				if v, ok := resolved.EnvVars[forbidden]; ok {
					t.Errorf("%s=%q should not be synthesised by ResolveAuth", forbidden, v)
				}
			}
			for k, wantVal := range tc.want {
				if got := resolved.EnvVars[k]; got != wantVal {
					t.Errorf("%s=%q, want %q", k, got, wantVal)
				}
			}
		})
	}
}

func TestContainerScriptHarness_ResolveAuth_PreservesExplicitCloudMLRegionEnv(t *testing.T) {
	// If the caller explicitly provided CLOUD_ML_REGION in auth.EnvVars,
	// ResolveAuth still forwards it unchanged alongside the GCP discovery vars.
	h := newClaudeHarness(t)

	resolved, err := h.ResolveAuth(api.AuthConfig{
		SelectedType:       "vertex-ai",
		GoogleCloudProject: "my-project",
		GoogleCloudRegion:  "us-central1",
		EnvVars:            map[string]string{"CLOUD_ML_REGION": "europe-west4"},
	})
	if err != nil {
		t.Fatalf("ResolveAuth: %v", err)
	}
	if got := resolved.EnvVars["CLOUD_ML_REGION"]; got != "europe-west4" {
		t.Errorf("CLOUD_ML_REGION=%q, want %q", got, "europe-west4")
	}
	if _, ok := resolved.EnvVars["CLAUDE_CODE_USE_VERTEX"]; ok {
		t.Error("CLAUDE_CODE_USE_VERTEX should not be synthesised by ResolveAuth")
	}
	if _, ok := resolved.EnvVars["ANTHROPIC_VERTEX_PROJECT_ID"]; ok {
		t.Error("ANTHROPIC_VERTEX_PROJECT_ID should not be synthesised by ResolveAuth")
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_StagesFileSecrets(t *testing.T) {
	// Harness entry with a required_files declaration matching Codex auth-file.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: codex\nimage: scion-codex:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")

	entry := config.HarnessConfigEntry{
		Harness: "codex",
		Image:   "scion-codex:latest",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
		},
		Auth: &config.HarnessAuthMetadata{
			Types: map[string]config.HarnessAuthTypeMetadata{
				"auth-file": {
					RequiredFiles: []config.HarnessAuthFileRequirement{
						{
							Name:         "CODEX_AUTH",
							Type:         "file",
							TargetSuffix: "/.codex/auth.json",
							Field:        "CodexAuthFile",
						},
					},
				},
			},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	agentHome := t.TempDir()

	// Write a fake auth.json on the host.
	hostAuthFile := filepath.Join(t.TempDir(), "auth.json")
	writeFile(t, hostAuthFile, `{"auth_mode":"oauth","token":"tok-xxx"}`)

	resolved := &api.ResolvedAuth{
		Method:  "container-script",
		EnvVars: map[string]string{},
		Files: []api.FileMapping{
			{SourcePath: hostAuthFile, ContainerPath: "~/.codex/auth.json"},
		},
	}

	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatalf("ApplyAuthSettings: %v", err)
	}

	// The FileMapping should have been removed from resolved.Files.
	if len(resolved.Files) != 0 {
		t.Errorf("expected resolved.Files to be empty after staging; got %+v", resolved.Files)
	}

	// The secret file should be written at secrets/CODEX_AUTH with mode 0600.
	secretPath := filepath.Join(agentHome, ".scion", "harness", "secrets", "CODEX_AUTH")
	info, err := os.Stat(secretPath)
	if err != nil {
		t.Fatalf("staged secret not found at %s: %v", secretPath, err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("secret mode=%o, want 0600", info.Mode().Perm())
	}
	content, _ := os.ReadFile(secretPath)
	if string(content) != `{"auth_mode":"oauth","token":"tok-xxx"}` {
		t.Errorf("secret content=%q", content)
	}

	// auth-candidates.json should have file_secret_files.CODEX_AUTH set.
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	fsf, ok := payload["file_secret_files"].(map[string]interface{})
	if !ok {
		t.Fatalf("file_secret_files missing or wrong type: %T", payload["file_secret_files"])
	}
	codexAuthPath, ok := fsf["CODEX_AUTH"].(string)
	if !ok || codexAuthPath == "" {
		t.Errorf("file_secret_files.CODEX_AUTH missing or empty: %v", fsf)
	}
	if !strings.HasPrefix(codexAuthPath, "$HOME/.scion/harness/secrets/") {
		t.Errorf("file_secret_files.CODEX_AUTH=%q does not have expected prefix", codexAuthPath)
	}

	// The files array should be empty (bind-mount removed).
	filesRaw, _ := payload["files"].([]interface{})
	if len(filesRaw) != 0 {
		t.Errorf("files array should be empty; got %v", filesRaw)
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_StagesFileSecrets_AbsolutePath(t *testing.T) {
	// Identical harness setup to StagesFileSecrets, but the FileMapping uses an
	// absolute container path (/home/scion/.codex/auth.json) instead of the
	// tilde form (~/.codex/auth.json). HasSuffix matching must handle both.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: codex\nimage: scion-codex:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")

	entry := config.HarnessConfigEntry{
		Harness: "codex",
		Image:   "scion-codex:latest",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
		},
		Auth: &config.HarnessAuthMetadata{
			Types: map[string]config.HarnessAuthTypeMetadata{
				"auth-file": {
					RequiredFiles: []config.HarnessAuthFileRequirement{
						{
							Name:         "CODEX_AUTH",
							Type:         "file",
							TargetSuffix: "/.codex/auth.json",
							Field:        "CodexAuthFile",
						},
					},
				},
			},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	agentHome := t.TempDir()
	hostAuthFile := filepath.Join(t.TempDir(), "auth.json")
	writeFile(t, hostAuthFile, `{"auth_mode":"oauth","token":"tok-abs"}`)

	// Provide an absolute container path — the suffix matcher must still match.
	resolved := &api.ResolvedAuth{
		Method:  "container-script",
		EnvVars: map[string]string{},
		Files: []api.FileMapping{
			{SourcePath: hostAuthFile, ContainerPath: "/home/scion/.codex/auth.json"},
		},
	}

	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatalf("ApplyAuthSettings (absolute path): %v", err)
	}

	// The FileMapping must have been consumed (not left as a bind-mount).
	if len(resolved.Files) != 0 {
		t.Errorf("expected resolved.Files to be empty after staging; got %+v", resolved.Files)
	}

	// Secret file should be written.
	secretPath := filepath.Join(agentHome, ".scion", "harness", "secrets", "CODEX_AUTH")
	content, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatalf("staged secret not found at %s: %v", secretPath, err)
	}
	if string(content) != `{"auth_mode":"oauth","token":"tok-abs"}` {
		t.Errorf("secret content=%q", content)
	}

	// auth-candidates.json must carry file_secret_files.CODEX_AUTH.
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	fsf, ok := payload["file_secret_files"].(map[string]interface{})
	if !ok {
		t.Fatalf("file_secret_files missing or wrong type: %T", payload["file_secret_files"])
	}
	if _, ok := fsf["CODEX_AUTH"]; !ok {
		t.Errorf("file_secret_files.CODEX_AUTH missing; got %v", fsf)
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_BrokerModePopulatesFileSecretFiles(t *testing.T) {
	// In broker mode, file content is staged via SCION_STAGED_SECRETS by
	// stagedsecrets.Write(), so FileMappings arrive with SourcePath=""
	// (cleared by run.go). stageFileSecretFiles must still populate the
	// file_secret_files map entry pointing to the ContainerPath so the
	// container-side provisioner can find the file. No secret file should
	// be written to the secrets dir (the broker already handled that).
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: codex\nimage: scion-codex:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")

	entry := config.HarnessConfigEntry{
		Harness: "codex",
		Image:   "scion-codex:latest",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
		},
		Auth: &config.HarnessAuthMetadata{
			Types: map[string]config.HarnessAuthTypeMetadata{
				"auth-file": {
					RequiredFiles: []config.HarnessAuthFileRequirement{
						{
							Name:         "CODEX_AUTH",
							Type:         "file",
							TargetSuffix: "/.codex/auth.json",
							Field:        "CodexAuthFile",
						},
					},
				},
			},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	agentHome := t.TempDir()

	// Broker mode: SourcePath is empty (cleared by run.go), ContainerPath
	// is preserved so the map entry can be populated.
	resolved := &api.ResolvedAuth{
		Method:  "container-script",
		EnvVars: map[string]string{},
		Files: []api.FileMapping{
			{SourcePath: "", ContainerPath: "~/.codex/auth.json"},
		},
	}

	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatalf("ApplyAuthSettings: %v", err)
	}

	// The FileMapping should have been consumed — NOT kept as a bind-mount.
	if len(resolved.Files) != 0 {
		t.Errorf("expected resolved.Files to be empty after staging; got %+v", resolved.Files)
	}

	// No secret file should be staged (broker handles content staging).
	secretPath := filepath.Join(agentHome, ".scion", "harness", "secrets", "CODEX_AUTH")
	if _, err := os.Stat(secretPath); err == nil {
		t.Errorf("secret file should NOT be staged in broker mode; found at %s", secretPath)
	}

	// auth-candidates.json must have file_secret_files.CODEX_AUTH pointing
	// to the container path where the broker stages the file.
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	fsf, ok := payload["file_secret_files"].(map[string]interface{})
	if !ok {
		t.Fatalf("file_secret_files missing or wrong type: %T", payload["file_secret_files"])
	}
	codexAuthPath, ok := fsf["CODEX_AUTH"].(string)
	if !ok || codexAuthPath == "" {
		t.Errorf("file_secret_files.CODEX_AUTH missing or empty: %v", fsf)
	}
	// The path should be the normalized ContainerPath ($HOME/... form).
	if codexAuthPath != "$HOME/.codex/auth.json" {
		t.Errorf("file_secret_files.CODEX_AUTH=%q, want $HOME/.codex/auth.json", codexAuthPath)
	}

	// The files array should be empty (no bind-mounts).
	filesRaw, _ := payload["files"].([]interface{})
	if len(filesRaw) != 0 {
		t.Errorf("files array should be empty; got %v", filesRaw)
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_NonFileCredentialKeptAsBindMount(t *testing.T) {
	// FileMappings for credentials without a required_files declaration should
	// remain as bind-mounts (not staged as secrets).
	h, _ := newTestContainerScriptHarness(t) // no Auth metadata
	agentHome := t.TempDir()

	hostFile := filepath.Join(t.TempDir(), "gcloud.json")
	writeFile(t, hostFile, `{"type":"service_account"}`)

	resolved := &api.ResolvedAuth{
		Method:  "container-script",
		EnvVars: map[string]string{},
		Files: []api.FileMapping{
			{SourcePath: hostFile, ContainerPath: "~/.config/gcloud/application_default_credentials.json"},
		},
	}

	if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
		t.Fatalf("ApplyAuthSettings: %v", err)
	}

	// No Auth metadata → no required_files → file should remain in resolved.Files.
	if len(resolved.Files) != 1 {
		t.Errorf("expected 1 file to remain as bind-mount; got %+v", resolved.Files)
	}

	// No secret should be staged.
	secretDir := filepath.Join(agentHome, ".scion", "harness", "secrets")
	entries, _ := os.ReadDir(secretDir)
	for _, e := range entries {
		t.Errorf("unexpected secret staged: %s", e.Name())
	}
}

func TestContainerScriptHarness_ApplyMCPSettings_WritesInput(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()

	servers := map[string]api.MCPServerConfig{
		"chrome-devtools": {
			Transport: api.MCPTransportStdio,
			Command:   "chrome-devtools-mcp",
			Args:      []string{"--headless"},
		},
		"remote_api": {
			Transport: api.MCPTransportSSE,
			URL:       "http://localhost:8080/mcp/sse",
		},
	}
	if err := h.ApplyMCPSettings(agentHome, servers); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "mcp-servers.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if payload["schema_version"] != float64(1) {
		t.Errorf("schema_version=%v", payload["schema_version"])
	}
	got, ok := payload["mcp_servers"].(map[string]interface{})
	if !ok {
		t.Fatalf("mcp_servers is not an object: %T", payload["mcp_servers"])
	}
	if len(got) != 2 {
		t.Errorf("expected 2 servers, got %d", len(got))
	}
}

func TestContainerScriptHarness_ApplyMCPSettings_NoOpEmpty(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()
	if err := h.ApplyMCPSettings(agentHome, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(agentHome, ".scion", "harness", "inputs", "mcp-servers.json")); !os.IsNotExist(err) {
		t.Errorf("empty mcp servers should not write file; stat err=%v", err)
	}
}

func TestContainerScriptHarness_ApplyMCPSettings_FiltersDisabled(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()

	servers := map[string]api.MCPServerConfig{
		"active": {
			Transport: api.MCPTransportStdio,
			Command:   "mcp-active",
		},
		"paused": {
			Transport: api.MCPTransportSSE,
			URL:       "https://paused.example.com/mcp",
			Disabled:  true,
		},
	}
	if err := h.ApplyMCPSettings(agentHome, servers); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "mcp-servers.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		MCPServers map[string]api.MCPServerConfig `json:"mcp_servers"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(payload.MCPServers) != 1 {
		t.Fatalf("expected 1 active server, got %d (%v)", len(payload.MCPServers), payload.MCPServers)
	}
	if _, ok := payload.MCPServers["active"]; !ok {
		t.Errorf("expected active server to be staged")
	}
	if _, ok := payload.MCPServers["paused"]; ok {
		t.Errorf("disabled server must not be staged")
	}
}

func TestContainerScriptHarness_ApplyMCPSettings_NoOpAllDisabled(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()

	servers := map[string]api.MCPServerConfig{
		"paused": {
			Transport: api.MCPTransportStdio,
			Command:   "mcp-paused",
			Disabled:  true,
		},
	}
	if err := h.ApplyMCPSettings(agentHome, servers); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(agentHome, ".scion", "harness", "inputs", "mcp-servers.json")); !os.IsNotExist(err) {
		t.Errorf("all-disabled mcp servers should not write file; stat err=%v", err)
	}
}

func TestContainerScriptHarness_ApplyMCPSettings_RemovesStaleInputWhenAllDisabledOrEmpty(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()
	stagedPath := filepath.Join(agentHome, ".scion", "harness", "inputs", "mcp-servers.json")

	// Initial start stages an enabled server.
	if err := h.ApplyMCPSettings(agentHome, map[string]api.MCPServerConfig{
		"docs": {Transport: api.MCPTransportStdio, Command: "mcp-docs"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stagedPath); err != nil {
		t.Fatalf("expected staged mcp-servers.json: %v", err)
	}

	// Disabling all servers removes the stale staged file.
	if err := h.ApplyMCPSettings(agentHome, map[string]api.MCPServerConfig{
		"docs": {Transport: api.MCPTransportStdio, Command: "mcp-docs", Disabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale mcp-servers.json to be removed when all servers disabled; stat err=%v", err)
	}

	// Re-stage, then verify empty/nil map also removes stale file.
	if err := h.ApplyMCPSettings(agentHome, map[string]api.MCPServerConfig{
		"docs": {Transport: api.MCPTransportStdio, Command: "mcp-docs"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.ApplyMCPSettings(agentHome, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale mcp-servers.json to be removed on empty map; stat err=%v", err)
	}
}

func TestContainerScriptHarness_StagesScionHarnessHelper(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()
	if err := h.Provision(context.Background(), "agent1", agentHome, agentHome, "/workspace"); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(agentHome, ".scion", "harness", "scion_harness.py")
	staged, err := os.ReadFile(helper)
	if err != nil {
		t.Fatalf("scion_harness.py not staged: %v", err)
	}
	if string(staged) != string(SharedHarnessHelperSource()) {
		t.Errorf("staged scion_harness.py does not match embedded source")
	}
}

func TestContainerScriptHarness_VendoredLibStagesFromConfigDir(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: testharness\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	libContent := "# vendored lib\nLIB_VERSION = \"2026-07-05\"\n"
	writeFile(t, filepath.Join(dir, "scion_harness.py"), libContent)
	entry := config.HarnessConfigEntry{
		Harness:   "testharness",
		Image:     "scion-test:latest",
		ConfigDir: ".test",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Lib:              "vendored",
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
			Timeout:          "10s",
			LifecycleEvents:  []string{"pre-start"},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}
	agentHome := t.TempDir()
	if err := h.Provision(context.Background(), "agent1", agentHome, agentHome, "/workspace"); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(agentHome, ".scion", "harness", "scion_harness.py")
	staged, err := os.ReadFile(helper)
	if err != nil {
		t.Fatalf("scion_harness.py not staged: %v", err)
	}
	if string(staged) != libContent {
		t.Errorf("vendored lib: got %q, want %q", string(staged), libContent)
	}
}

func TestContainerScriptHarness_VendoredLibMissingIsHardError(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: testharness\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")
	// No scion_harness.py in the config dir.
	entry := config.HarnessConfigEntry{
		Harness:   "testharness",
		Image:     "scion-test:latest",
		ConfigDir: ".test",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Lib:              "vendored",
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
			Timeout:          "10s",
			LifecycleEvents:  []string{"pre-start"},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}
	agentHome := t.TempDir()
	err = h.Provision(context.Background(), "agent1", agentHome, agentHome, "/workspace")
	if err == nil {
		t.Fatal("expected error when vendored lib is missing, got nil")
	}
	if !strings.Contains(err.Error(), "provisioner.lib") {
		t.Errorf("error should mention provisioner.lib, got: %v", err)
	}
}

func TestContainerScriptHarness_ProvisionReferencesMCPInputInManifest(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()
	servers := map[string]api.MCPServerConfig{
		"x": {Transport: api.MCPTransportStdio, Command: "y"},
	}
	if err := h.ApplyMCPSettings(agentHome, servers); err != nil {
		t.Fatal(err)
	}
	if err := h.Provision(context.Background(), "a", agentHome, agentHome, "/workspace"); err != nil {
		t.Fatal(err)
	}
	manifestData, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest ProvisionManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(manifest.Inputs.MCPServers, "mcp-servers.json") {
		t.Errorf("manifest.Inputs.MCPServers=%q", manifest.Inputs.MCPServers)
	}
}

// The manifest names inputs.agent_plugins only when the control plane
// staged inputs/plugins.json.
func TestContainerScriptHarness_ManifestAgentPluginsInput(t *testing.T) {
	read := func(t *testing.T, agentHome string) ProvisionManifest {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m ProvisionManifest
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for _, staged := range []bool{false, true} {
		h, _ := newTestContainerScriptHarness(t)
		agentHome := t.TempDir()
		if staged {
			inputs := filepath.Join(agentHome, ".scion", "harness", "inputs")
			if err := os.MkdirAll(inputs, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(inputs, "plugins.json"), []byte(`{"schema_version":1,"plugins":[]}`), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.Provision(context.Background(), "a", agentHome, agentHome, "/workspace"); err != nil {
			t.Fatal(err)
		}
		got := read(t, agentHome).Inputs.AgentPlugins
		if staged && !strings.HasSuffix(got, "/inputs/plugins.json") {
			t.Errorf("staged: manifest.Inputs.AgentPlugins=%q", got)
		}
		if !staged && got != "" {
			t.Errorf("not staged: manifest.Inputs.AgentPlugins=%q, want empty", got)
		}
	}
}

func TestSetManifestAgentWorkspace(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()
	hostWorkspace := "/home/user/project/.scion/agents/a/workspace"
	if err := h.Provision(context.Background(), "a", agentHome, agentHome, hostWorkspace); err != nil {
		t.Fatal(err)
	}
	if err := SetManifestAgentWorkspace(agentHome, "/repo-root/.scion/agents/a/workspace"); err != nil {
		t.Fatal(err)
	}
	manifestData, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest ProvisionManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.AgentWorkspace != "/repo-root/.scion/agents/a/workspace" {
		t.Errorf("manifest.AgentWorkspace = %q, want the container workspace", manifest.AgentWorkspace)
	}
	if manifest.AgentName != "a" || manifest.HarnessBundleDir != "$HOME/.scion/harness" || manifest.SchemaVersion != 1 {
		t.Errorf("other manifest fields not preserved: %+v", manifest)
	}
}

func TestSetManifestAgentWorkspace_NoManifest(t *testing.T) {
	agentHome := t.TempDir()
	if err := SetManifestAgentWorkspace(agentHome, "/workspace"); err != nil {
		t.Fatalf("SetManifestAgentWorkspace without a staged manifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agentHome, ".scion", "harness", "manifest.json")); !os.IsNotExist(err) {
		t.Errorf("expected no manifest to be created, stat err = %v", err)
	}
}

func TestResolve_ContainerScriptDispatch(t *testing.T) {
	home := t.TempDir()
	configsDir := filepath.Join(home, ".scion", "harness-configs")
	hcDir := filepath.Join(configsDir, "scripted")
	writeFile(t, filepath.Join(hcDir, "config.yaml"), `harness: scripted
image: scion-test:latest
provisioner:
  type: container-script
  interface_version: 1
  command: ["python3", "/home/scion/.scion/harness/provision.py"]
`)
	writeFile(t, filepath.Join(hcDir, "provision.py"), "#!/usr/bin/env python3\n")

	t.Setenv("HOME", home)

	resolved, err := Resolve(context.Background(), ResolveOptions{Name: "scripted"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.Implementation != "container-script" {
		t.Errorf("Implementation=%q want container-script", resolved.Implementation)
	}
	if _, ok := resolved.Harness.(*ContainerScriptHarness); !ok {
		t.Errorf("expected *ContainerScriptHarness, got %T", resolved.Harness)
	}
}

func TestResolve_UnknownHarnessFallsToGeneric(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	resolved, err := Resolve(context.Background(), ResolveOptions{Name: "nonexistent"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.Implementation != "generic" {
		t.Errorf("Implementation=%q want generic", resolved.Implementation)
	}
	if _, ok := resolved.Harness.(*Generic); !ok {
		t.Errorf("expected *Generic, got %T", resolved.Harness)
	}
}

func TestResolve_DeclarativeGenericFromConfig(t *testing.T) {
	home := t.TempDir()
	configsDir := filepath.Join(home, ".scion", "harness-configs")
	hcDir := filepath.Join(configsDir, "custom-cli")
	writeFile(t, filepath.Join(hcDir, "config.yaml"), `harness: custom-cli
image: scion-base:latest
config_dir: .custom
command:
  base: ["customcli", "run"]
  task_position: after_base_args
`)
	t.Setenv("HOME", home)

	resolved, err := Resolve(context.Background(), ResolveOptions{Name: "custom-cli"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.Implementation != "generic" {
		t.Errorf("Implementation=%q", resolved.Implementation)
	}
	if _, ok := resolved.Harness.(*DeclarativeGenericHarness); !ok {
		t.Errorf("expected DeclarativeGenericHarness, got %T", resolved.Harness)
	}
	cmd := resolved.Harness.GetCommand("hello", false, nil)
	if strings.Join(cmd, " ") != "customcli run hello" {
		t.Errorf("GetCommand=%v", cmd)
	}
}

func TestResolve_LegacyBuiltinOpencode(t *testing.T) {
	home := t.TempDir()
	configsDir := filepath.Join(home, ".scion", "harness-configs")
	hcDir := filepath.Join(configsDir, "opencode")

	// Legacy opencode config with provisioner.type: builtin. The built-in
	// provisioner was removed, so Resolve fails with an actionable error
	// rather than producing an agent without provisioning (ptone/scion#611).
	writeFile(t, filepath.Join(hcDir, "config.yaml"), `harness: opencode
image: scion-opencode:latest
user: scion
provisioner:
  type: builtin
  interface_version: 1
command:
  base: ["opencode"]
`)
	writeFile(t, filepath.Join(hcDir, "provision.py"), "#!/usr/bin/env python3\n")

	t.Setenv("HOME", home)

	_, err := Resolve(context.Background(), ResolveOptions{Name: "opencode"})
	var ue *UnusableProvisionerError
	if !errors.As(err, &ue) || !errors.Is(err, ErrUnusableProvisioner) {
		t.Fatalf("expected UnusableProvisionerError for legacy-builtin config, got %v", err)
	}
	if ue.Type != "builtin" || ue.Path != hcDir {
		t.Errorf("error = %+v, want type builtin at %s", ue, hcDir)
	}
}

func TestResolve_LegacyBuiltinCodexNoDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	// No on-disk directory at all — should fall to Generic without error.
	resolved, err := Resolve(context.Background(), ResolveOptions{Name: "codex"})
	if err != nil {
		t.Fatalf("Resolve should not error for missing codex: %v", err)
	}
	if resolved.Implementation != "generic" {
		t.Errorf("Implementation=%q want generic", resolved.Implementation)
	}
}

// TestRecordedSecretFiles verifies that only the secret files the control
// plane restored (SetRecordedSecrets) are returned, as non-empty regular
// files, split into env-type and file-type via the harness auth config's
// required_files declarations. Unrecorded files are never returned.
func TestRecordedSecretFiles(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	agentHome := t.TempDir()
	h.entry.Auth = &config.HarnessAuthMetadata{
		Types: map[string]config.HarnessAuthTypeMetadata{
			"claude": {RequiredFiles: []config.HarnessAuthFileRequirement{{Name: "CLAUDE_AUTH"}}},
		},
	}
	secretDir := filepath.Join(agentHome, ".scion", "harness", "secrets")
	if err := os.MkdirAll(secretDir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"GOOGLE_CLOUD_PROJECT": "my-project",
		"CLAUDE_AUTH":          "auth-token",
		"EMPTY_SECRET":         "",
		"UNRECORDED_TOKEN":     "workload",
	} {
		if err := os.WriteFile(filepath.Join(secretDir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(secretDir, "GOOGLE_CLOUD_PROJECT"), filepath.Join(secretDir, "LINKED_SECRET")); err != nil {
		t.Fatal(err)
	}

	envSecrets, fileSecrets := h.recordedSecretFiles(agentHome)
	if len(envSecrets) != 0 || len(fileSecrets) != 0 {
		t.Fatalf("nothing recorded: expected no secrets, got env=%v file=%v", envSecrets, fileSecrets)
	}

	h.SetRecordedSecrets([]string{"GOOGLE_CLOUD_PROJECT", "CLAUDE_AUTH", "EMPTY_SECRET", "LINKED_SECRET", "MISSING_SECRET"})
	envSecrets, fileSecrets = h.recordedSecretFiles(agentHome)
	if len(envSecrets) != 1 || envSecrets["GOOGLE_CLOUD_PROJECT"] != "$HOME/.scion/harness/secrets/GOOGLE_CLOUD_PROJECT" {
		t.Errorf("env secrets = %v, want only GOOGLE_CLOUD_PROJECT", envSecrets)
	}
	if len(fileSecrets) != 1 || fileSecrets["CLAUDE_AUTH"] != "$HOME/.scion/harness/secrets/CLAUDE_AUTH" {
		t.Errorf("file secrets = %v, want only CLAUDE_AUTH", fileSecrets)
	}
}

func TestContainerScriptHarness_ResolveAuth_SelectedTypeFiltersFiles(t *testing.T) {
	// When a specific auth type is selected, ResolveAuth must only include
	// file mappings from that auth type — not from all types. This prevents
	// ValidateAuth from failing with "credential file does not exist" for
	// files belonging to unselected auth types (issue #1241).
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.yaml"), "harness: testharness\nimage: scion-test:latest\n")
	writeFile(t, filepath.Join(dir, "provision.py"), "#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n")

	entry := config.HarnessConfigEntry{
		Harness: "testharness",
		Image:   "scion-test:latest",
		Provisioner: &config.HarnessProvisionerConfig{
			Type:             "container-script",
			InterfaceVersion: 1,
			Command:          []string{"python3", "$HOME/.scion/harness/provision.py"},
			Timeout:          "10s",
		},
		Auth: &config.HarnessAuthMetadata{
			Types: map[string]config.HarnessAuthTypeMetadata{
				"vertex-ai": {
					// vertex-ai has no required_files
				},
				"auth-file": {
					RequiredFiles: []config.HarnessAuthFileRequirement{
						{
							Name:         "GROK_AUTH",
							Type:         "file",
							TargetSuffix: "/.grok/auth.json",
							Field:        "GrokAuthFile",
						},
					},
				},
			},
		},
	}
	h, err := NewContainerScriptHarness(dir, entry)
	if err != nil {
		t.Fatalf("NewContainerScriptHarness: %v", err)
	}

	t.Run("selected_type_excludes_other_files", func(t *testing.T) {
		resolved, err := h.ResolveAuth(api.AuthConfig{
			SelectedType: "vertex-ai",
			Files:        map[string]string{"GrokAuthFile": "/tmp/fake-auth.json"},
		})
		if err != nil {
			t.Fatalf("ResolveAuth: %v", err)
		}
		// With vertex-ai selected, the auth-file's GrokAuthFile mapping
		// must NOT appear in resolved.Files.
		for _, fm := range resolved.Files {
			if fm.ContainerPath == "~/.grok/auth.json" {
				t.Errorf("resolved.Files contains auth-file mapping %v, but vertex-ai was selected", fm)
			}
		}
	})

	t.Run("auto_detect_includes_all_files", func(t *testing.T) {
		resolved, err := h.ResolveAuth(api.AuthConfig{
			SelectedType: "", // auto-detect
			Files:        map[string]string{"GrokAuthFile": "/tmp/fake-auth.json"},
		})
		if err != nil {
			t.Fatalf("ResolveAuth: %v", err)
		}
		// With no selected type, all auth types' file mappings should be
		// included — the provisioner will decide which to use.
		found := false
		for _, fm := range resolved.Files {
			if fm.ContainerPath == "~/.grok/auth.json" {
				found = true
				break
			}
		}
		if !found {
			t.Error("resolved.Files should contain auth-file mapping in auto-detect mode")
		}
	})

	t.Run("unrecognized_selected_type_falls_back_to_all", func(t *testing.T) {
		resolved, err := h.ResolveAuth(api.AuthConfig{
			SelectedType: "unknown-type",
			Files:        map[string]string{"GrokAuthFile": "/tmp/fake-auth.json"},
		})
		if err != nil {
			t.Fatalf("ResolveAuth: %v", err)
		}
		// Unrecognized type should gracefully fall back to all types.
		found := false
		for _, fm := range resolved.Files {
			if fm.ContainerPath == "~/.grok/auth.json" {
				found = true
				break
			}
		}
		if !found {
			t.Error("resolved.Files should contain auth-file mapping for unrecognized selected type (graceful fallback)")
		}
	})
}

// TestContainerScriptHarness_NoAuthSentinelNeverForwarded: the no-auth
// sentinel "none" must never reach the provisioner as
// SCION_HARNESS_SELECTED_AUTH or explicit_type (ptone/scion#2561).
func TestContainerScriptHarness_NoAuthSentinelNeverForwarded(t *testing.T) {
	readExplicitType := func(t *testing.T, agentHome string) interface{} {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "inputs", "auth-candidates.json"))
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]interface{}
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		return payload["explicit_type"]
	}

	t.Run("ResolveAuth", func(t *testing.T) {
		h, _ := newTestContainerScriptHarness(t)
		resolved, err := h.ResolveAuth(api.AuthConfig{SelectedType: "none"})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := resolved.EnvVars["SCION_HARNESS_SELECTED_AUTH"]; ok {
			t.Errorf("SCION_HARNESS_SELECTED_AUTH = %q, want unset", got)
		}
	})

	t.Run("ApplyAuthSettingsResolvedNoneFallsBackToEntry", func(t *testing.T) {
		h, _ := newTestContainerScriptHarness(t)
		h.entry.AuthSelectedType = "vertex-ai"
		agentHome := t.TempDir()
		resolved := &api.ResolvedAuth{
			Method:  "container-script",
			EnvVars: map[string]string{"SCION_HARNESS_SELECTED_AUTH": "none"},
		}
		if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
			t.Fatal(err)
		}
		if got := readExplicitType(t, agentHome); got != "vertex-ai" {
			t.Errorf("explicit_type = %v, want vertex-ai", got)
		}
	})

	t.Run("ApplyAuthSettingsEntryNone", func(t *testing.T) {
		h, _ := newTestContainerScriptHarness(t)
		h.entry.AuthSelectedType = "none"
		agentHome := t.TempDir()
		resolved := &api.ResolvedAuth{Method: "container-script", EnvVars: map[string]string{}}
		if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
			t.Fatal(err)
		}
		if got := readExplicitType(t, agentHome); got != "" {
			t.Errorf("explicit_type = %v, want empty", got)
		}
	})
}

// The config.yaml thinking block must reach the provision manifest under
// harness_config.thinking with the exact JSON keys scion_harness.resolve_thinking
// reads (levels[*].max/value, default). A max of 0 must survive serialization.
func TestContainerScriptHarness_ManifestCarriesThinkingBlock(t *testing.T) {
	h, _ := newTestContainerScriptHarness(t)
	h.entry.Thinking = &config.HarnessThinkingConfig{
		Levels: []config.HarnessThinkingLevel{
			{Max: 0, Value: "none"},
			{Max: 50, Value: "medium"},
			{Max: 100, Value: "high"},
		},
		Default: "medium",
	}
	agentHome := t.TempDir()
	if err := h.Provision(context.Background(), "a", agentHome, agentHome, "/workspace"); err != nil {
		t.Fatal(err)
	}
	manifestData, err := os.ReadFile(filepath.Join(agentHome, ".scion", "harness", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		HarnessConfig struct {
			Thinking *struct {
				Levels  []map[string]any `json:"levels"`
				Default string           `json:"default"`
			} `json:"thinking"`
		} `json:"harness_config"`
	}
	if err := json.Unmarshal(manifestData, &raw); err != nil {
		t.Fatal(err)
	}
	thinking := raw.HarnessConfig.Thinking
	if thinking == nil {
		t.Fatalf("manifest harness_config has no thinking block: %s", manifestData)
	}
	if thinking.Default != "medium" {
		t.Errorf("thinking.default = %q, want medium", thinking.Default)
	}
	want := []struct {
		max   float64
		value string
	}{{0, "none"}, {50, "medium"}, {100, "high"}}
	if len(thinking.Levels) != len(want) {
		t.Fatalf("thinking.levels = %v, want %d entries", thinking.Levels, len(want))
	}
	for i, w := range want {
		gotMax, ok := thinking.Levels[i]["max"].(float64)
		if !ok || gotMax != w.max {
			t.Errorf("levels[%d].max = %v (present=%v), want %v", i, thinking.Levels[i]["max"], ok, w.max)
		}
		if got := thinking.Levels[i]["value"]; got != w.value {
			t.Errorf("levels[%d].value = %v, want %q", i, got, w.value)
		}
	}
}

func TestContainerScriptHarness_ApplyAuthSettings_AWSRegionNotStagedForNonBedrock(t *testing.T) {
	t.Run("non-bedrock api-key does not stage AWS_REGION or AWS_DEFAULT_REGION", func(t *testing.T) {
		h := newClaudeHarness(t)
		agentHome := t.TempDir()
		resolved, err := h.ResolveAuth(api.AuthConfig{
			SelectedType: "api-key",
			EnvVars: map[string]string{
				"ANTHROPIC_API_KEY":  "sk-ant-test",
				"AWS_REGION":         "us-west-2",
				"AWS_DEFAULT_REGION": "eu-west-1",
			},
		})
		if err != nil {
			t.Fatalf("ResolveAuth: %v", err)
		}
		if _, exists := resolved.EnvVars["CLAUDE_CODE_USE_BEDROCK"]; exists {
			t.Error("ResolveAuth must not synthesise CLAUDE_CODE_USE_BEDROCK")
		}
		if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
			t.Fatalf("ApplyAuthSettings: %v", err)
		}
		for _, k := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
			if _, err := os.Stat(filepath.Join(agentHome, ".scion", "harness", "secrets", k)); !os.IsNotExist(err) {
				t.Errorf("secret file %s should not exist for non-bedrock auth (stat err=%v)", k, err)
			}
		}
		for _, name := range h.StagedSecretNames() {
			if name == "AWS_REGION" || name == "AWS_DEFAULT_REGION" {
				t.Errorf("StagedSecretNames() unexpectedly contains %s: %v", name, h.StagedSecretNames())
			}
		}
	})

	t.Run("bedrock stages AWS_REGION alongside AWS_BEARER_TOKEN_BEDROCK", func(t *testing.T) {
		h := newClaudeHarness(t)
		agentHome := t.TempDir()
		resolved, err := h.ResolveAuth(api.AuthConfig{
			SelectedType: "bedrock",
			EnvVars: map[string]string{
				"AWS_BEARER_TOKEN_BEDROCK": "bedrock-token",
				"AWS_REGION":               "us-east-1",
			},
		})
		if err != nil {
			t.Fatalf("ResolveAuth: %v", err)
		}
		if _, exists := resolved.EnvVars["CLAUDE_CODE_USE_BEDROCK"]; exists {
			t.Error("ResolveAuth must not synthesise CLAUDE_CODE_USE_BEDROCK")
		}
		if err := h.ApplyAuthSettings(agentHome, resolved); err != nil {
			t.Fatalf("ApplyAuthSettings: %v", err)
		}
		for _, k := range []string{"AWS_BEARER_TOKEN_BEDROCK", "AWS_REGION"} {
			if _, err := os.Stat(filepath.Join(agentHome, ".scion", "harness", "secrets", k)); err != nil {
				t.Errorf("expected staged secret file %s for bedrock auth: %v", k, err)
			}
		}
	})
}
