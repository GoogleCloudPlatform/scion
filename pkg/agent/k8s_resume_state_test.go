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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// setupResumeStateFixture creates a project directory with a task_flag harness
// config ("gemini-cli") and optional NFS workspace/home storage in global
// settings. When createAgentDir is true, it creates agents/<name>/scion-agent.json
// and (if createHome is true) agents/<name>/home.
func setupResumeStateFixture(t *testing.T, agentName string, createAgentDir, createHome bool, settingsYAML string) (projectScionDir, hcDir string) {
	t.Helper()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	globalScionDir := filepath.Join(fakeHome, ".scion")
	if err := os.MkdirAll(globalScionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(settingsYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	projectScionDir = filepath.Join(root, ".scion")
	if err := os.MkdirAll(projectScionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectScionDir, "settings.yaml"), []byte("schema_version: \"1\"\nproject_id: proj-test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Minimal container-script harness with task_flag so resume prompts are exercised.
	hcDir = writeTestContainerScriptHarnessConfig(t, "gemini-cli", "--prompt-interactive")
	// Also install into global harness-configs so ProvisionAgent finds it by name.
	globalHCDir := filepath.Join(globalScionDir, "harness-configs", "gemini-cli")
	if err := os.MkdirAll(globalHCDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, fn := range []string{"config.yaml", "provision.py"} {
		data, err := os.ReadFile(filepath.Join(hcDir, fn))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalHCDir, fn), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	templateDir := filepath.Join(projectScionDir, "templates", "dev-tpl")
	if err := os.MkdirAll(templateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(templateDir, "scion-agent.json"), []byte(`{"harness_config":"gemini-cli"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if createAgentDir {
		agentDir := filepath.Join(projectScionDir, "agents", agentName)
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"harness_config":"gemini-cli","image":"scion-test:latest"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if createHome {
			if err := os.MkdirAll(filepath.Join(agentDir, "home"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	return projectScionDir, hcDir
}

func nfsWorkspaceSettingsYAML(t *testing.T, mountRoot string, includeNFSHome bool) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(mountRoot, "share1"), 0o755); err != nil {
		t.Fatal(err)
	}
	y := `schema_version: "1"
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: ` + mountRoot + `
      subpath_root: projects
      shares:
        - id: share1
          server: 10.0.0.1
          export: /export/scion
`
	if includeNFSHome {
		y = `schema_version: "1"
active_profile: gke
runtimes:
  k8s:
    type: kubernetes
profiles:
  gke:
    runtime: k8s
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: ` + mountRoot + `
      subpath_root: projects
      shares:
        - id: share1
          pv_name: pv-1
          server: 10.0.0.1
          export: /export/scion
  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: ` + mountRoot + `
      shares:
        - id: share1
          pv_name: pv-1
          server: 10.0.0.1
          export: /export/scion
  home_storage:
    backend: nfs
    allow_incomplete_phases: true
`
	}
	return y
}

func newNamedMockManager(runtimeName string, captured *runtime.RunConfig) Manager {
	return NewManager(&runtime.MockRuntime{
		NameFunc: func() string { return runtimeName },
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			if captured != nil {
				*captured = cfg
			}
			return "pod-123", nil
		},
	})
}

func TestStart_K8sResume_MissingState_ClonePerAgent_ReprovisionsWithWarning(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-clone", false, false, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	info, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-clone",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_WORKSPACE_MODE": string(store.SharingModeClonePerAgent),
			"SCION_GIT_CLONE_URL":  "https://github.com/example/repo.git",
		},
	})
	if err != nil {
		t.Fatalf("expected K8s clone-per-agent resume without local state to re-provision and succeed, got: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when K8s home did not persist")
	}
	if !strings.Contains(got.Task, "unpushed local work was not preserved") {
		t.Errorf("wake notice missing unpushed-work warning: %q", got.Task)
	}
	if strings.Contains(got.Task, "home, workspace, and mounted volumes are preserved") {
		t.Errorf("wake notice must not falsely claim home/workspace preserved: %q", got.Task)
	}
	if !strings.Contains(info.StartNotice, "fresh git clone") || !strings.Contains(info.StartNotice, "unpushed") {
		t.Errorf("StartNotice = %q, want fresh git clone + unpushed work warning", info.StartNotice)
	}
	foundRelayed := false
	for _, w := range info.RelayedWarnings {
		if strings.Contains(w, "fresh git clone") && strings.Contains(w, "unpushed") {
			foundRelayed = true
		}
	}
	if !foundRelayed {
		t.Errorf("RelayedWarnings = %v, want fresh git clone + unpushed work warning", info.RelayedWarnings)
	}
}

func TestStart_K8sResume_MissingState_EmptyPerAgent_ReprovisionsWithWarning(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-empty", false, false, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	info, err := mgr.Start(context.Background(), api.StartOptions{
		Name:                   "k8s-empty",
		ProjectPath:            projectScionDir,
		Template:               "dev-tpl",
		Image:                  "scion-test:latest",
		HarnessConfig:          "gemini-cli",
		HarnessConfigPath:      hcDir,
		BrokerMode:             true,
		NoAuth:                 true,
		Resume:                 true,
		EmptyPerAgentWorkspace: true,
		Env: map[string]string{
			"SCION_WORKSPACE_MODE": string(store.SharingModeEmptyPerAgent),
		},
	})
	if err != nil {
		t.Fatalf("expected K8s empty-per-agent resume without local state to succeed, got: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when K8s home did not persist")
	}
	if !strings.Contains(got.Task, "unpersisted workspace files were not preserved") {
		t.Errorf("wake notice = %q, want unpersisted workspace files warning", got.Task)
	}
	if info.StartNotice == "" || len(info.RelayedWarnings) == 0 {
		t.Errorf("expected start notice and relayed warning for re-provisioned empty-per-agent, got notice=%q relayed=%v", info.StartNotice, info.RelayedWarnings)
	}
}

func TestStart_K8sResume_MissingState_SharedWithoutNFS_FailsClosed(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-shared-nonfs", false, false, "schema_version: \"1\"\n")
	mgr := newNamedMockManager("kubernetes", nil)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-shared-nonfs",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		SharedWorkspace:   true,
		HubProjectID:      "proj-123",
		NoAuth:            true,
		Resume:            true,
		Env: map[string]string{
			"SCION_PROJECT_ID":     "proj-nfs-shared",
			"SCION_WORKSPACE_MODE": string(store.SharingModeSharedPlain),
		},
	})
	if err == nil {
		t.Fatal("expected K8s shared resume without NFS and without local state to fail closed, got nil")
	}
	if !errors.Is(err, config.ErrAgentStateDirUnavailable) {
		t.Errorf("err = %v, want errors.Is(err, config.ErrAgentStateDirUnavailable)", err)
	}
}

func TestStart_K8sResume_MissingState_WorktreeWithoutNFS_FailsClosed(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-wt-nonfs", false, false, "schema_version: \"1\"\n")
	mgr := newNamedMockManager("kubernetes", nil)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-wt-nonfs",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_PROJECT_ID":     "proj-nfs-wt",
			"SCION_WORKSPACE_MODE": string(store.SharingModeWorktreePerAgent),
		},
	})
	if err == nil {
		t.Fatal("expected K8s worktree-per-agent resume without NFS and without local state to fail closed, got nil")
	}
	if !errors.Is(err, config.ErrAgentStateDirUnavailable) {
		t.Errorf("err = %v, want errors.Is(err, config.ErrAgentStateDirUnavailable)", err)
	}
}

func TestStart_K8sResume_MissingState_WorktreeWithNFS_ReprovisionsAndPreservesWorkspace(t *testing.T) {
	nfsMount := t.TempDir()
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-wt-nfs", false, false, nfsWorkspaceSettingsYAML(t, nfsMount, false))
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	info, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-wt-nfs",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		HubProjectID:      "proj-nfs-wt",
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_PROJECT_ID":     "proj-nfs-wt",
			"SCION_WORKSPACE_MODE": string(store.SharingModeWorktreePerAgent),
		},
	})
	if err != nil {
		t.Fatalf("expected K8s+NFS worktree-per-agent resume without broker state to succeed, got: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when NFS home is not configured")
	}
	if got.NFSWorktreeName != "k8s-wt-nfs" {
		t.Errorf("RunConfig.NFSWorktreeName = %q, want %q", got.NFSWorktreeName, "k8s-wt-nfs")
	}
	if !strings.Contains(got.Task, "/workspace and mounted volumes were preserved") {
		t.Errorf("wake notice = %q, want workspace preserved notice", got.Task)
	}
	if !strings.Contains(got.Task, "$HOME") {
		t.Errorf("wake notice = %q, want mention of $HOME reset", got.Task)
	}
	if strings.Contains(got.Task, "freshly cloned") {
		t.Errorf("wake notice = %q, must not claim freshly cloned when NFS workspace preserved", got.Task)
	}
	if info.StartNotice == "" {
		t.Error("expected non-empty StartNotice when broker state was re-provisioned")
	}
}

func TestStart_K8sResume_MissingState_SharedWithNFS_ReprovisionsAndPreservesWorkspace(t *testing.T) {
	nfsMount := t.TempDir()
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-shared-nfs", false, false, nfsWorkspaceSettingsYAML(t, nfsMount, false))
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-shared-nfs",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		SharedWorkspace:   true,
		HubProjectID:      "proj-nfs-shared",
		NoAuth:            true,
		Resume:            true,
		Env: map[string]string{
			"SCION_PROJECT_ID":     "proj-nfs-shared",
			"SCION_WORKSPACE_MODE": string(store.SharingModeSharedPlain),
		},
	})
	if err != nil {
		t.Fatalf("expected K8s+NFS shared resume without broker state to succeed, got: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when NFS home is not configured")
	}
	if !strings.Contains(got.Task, "/workspace and mounted volumes were preserved") {
		t.Errorf("wake notice = %q, want workspace preserved notice", got.Task)
	}
}

func TestStart_K8sResume_MissingState_WakeForMessage_KeepsDeferredWake(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-wake", false, false, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	var preparedWake, preparedStandalone string
	armed := false
	prior := &api.PriorStatus{Activity: "idle", Summary: "awaiting reply", At: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-wake",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
		WakeForMessage:    true,
		PriorStatus:       prior,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_WORKSPACE_MODE": string(store.SharingModeClonePerAgent),
		},
		OnDeferredResumePrepare: func(wake, standalone string, _ api.ReadySpec) {
			preparedWake = wake
			preparedStandalone = standalone
		},
		OnDeferredResume: func(_, _ string) {
			armed = true
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when K8s home was reset")
	}
	if got.Task != "" {
		t.Errorf("RunConfig.Task = %q, want empty (deferred via WakeForMessage)", got.Task)
	}
	if !armed {
		t.Error("OnDeferredResume was not armed; wake-for-message broke on re-provisioned resume")
	}
	wantPersistence := harness.ResumePersistence{HomePreserved: false, WorkspacePreserved: false, FreshClone: true}
	if want := harness.WakeResumeInstructionFor(prior, wantPersistence); preparedWake != want {
		t.Errorf("preparedWake =\n  %q\nwant:\n  %q", preparedWake, want)
	}
	if want := harness.ResumePromptFor(prior, wantPersistence); preparedStandalone != want {
		t.Errorf("preparedStandalone =\n  %q\nwant:\n  %q", preparedStandalone, want)
	}
}

func TestStart_K8sResume_IntactState_WithoutNFS_StillTruthfulAndNoHarnessResume(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-intact", true, true, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	info, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-intact",
		ProjectPath:       projectScionDir,
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_WORKSPACE_MODE": string(store.SharingModeClonePerAgent),
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false on K8s without NFS home even when broker agentDir exists")
	}
	if !strings.Contains(got.Task, "unpushed local work was not preserved") {
		t.Errorf("wake notice = %q, want unpushed local work warning on K8s without NFS", got.Task)
	}
	if !strings.Contains(info.StartNotice, "fresh git clone") {
		t.Errorf("StartNotice = %q, want fresh git clone warning", info.StartNotice)
	}
}

func TestStart_K8sResume_IntactState_WithNFSHomeAndWorkspace_PreservesBoth(t *testing.T) {
	nfsMount := t.TempDir()
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-nfs-both", true, true, nfsWorkspaceSettingsYAML(t, nfsMount, true))
	agentDir := filepath.Join(projectScionDir, "agents", "k8s-nfs-both")
	if err := writeHomeStorageRecord(agentDir, homeStorageRecord{
		Backend:     config.HomeStorageBackendNFS,
		Leaf:        "pod",
		ShareID:     "share1",
		PVClaimName: "pv-1",
		SubPathRoot: "projects",
	}); err != nil {
		t.Fatal(err)
	}
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	nfsHomeCtx := api.ContextWithHubAgentDefaults(context.Background(), &api.HubAgentDefaults{Experiments: []string{experiments.K8sNFSHome}})
	_, err := mgr.Start(nfsHomeCtx, api.StartOptions{
		Name:              "k8s-nfs-both",
		ProjectPath:       projectScionDir,
		Profile:           "gke",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		HubProjectID:      "00000000-0000-0000-0000-000000000099",
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_AGENT_ID":       "00000000-0000-0000-0000-000000000042",
			"SCION_PROJECT_ID":     "00000000-0000-0000-0000-000000000099",
			"SCION_WORKSPACE_MODE": string(store.SharingModeWorktreePerAgent),
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !got.Resume {
		t.Error("RunConfig.Resume = false, want true when K8s NFS home is configured")
	}
	if got.Task != harness.DefaultResumePrompt {
		t.Errorf("RunConfig.Task = %q, want DefaultResumePrompt (%q) when both NFS home and workspace persist", got.Task, harness.DefaultResumePrompt)
	}
}

func TestStart_DockerResume_MissingState_FailsClosed(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "docker-gone", false, false, "schema_version: \"1\"\n")
	mgr := newNamedMockManager("docker", nil)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "docker-gone",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_WORKSPACE_MODE": string(store.SharingModeClonePerAgent),
		},
	})
	if err == nil {
		t.Fatal("expected Docker broker resume with missing agentDir to fail closed, got nil")
	}
	if !errors.Is(err, config.ErrAgentStateDirUnavailable) {
		t.Errorf("err = %v, want errors.Is(err, config.ErrAgentStateDirUnavailable)", err)
	}
}

func TestStart_DockerResume_IntactState_Unchanged(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "docker-intact", true, true, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("docker", &got)

	info, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "docker-intact",
		ProjectPath:       projectScionDir,
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !got.Resume {
		t.Error("RunConfig.Resume = false, want true on Docker with intact home")
	}
	if got.Task != harness.DefaultResumePrompt {
		t.Errorf("RunConfig.Task = %q, want DefaultResumePrompt", got.Task)
	}
	if info.StartNotice != "" {
		t.Errorf("StartNotice = %q, want empty on normal Docker resume", info.StartNotice)
	}
}

func TestStart_DockerResume_PartialState_MissingHome_DisablesHarnessResume(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "docker-nohome", true, false, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("docker", &got)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "docker-nohome",
		ProjectPath:       projectScionDir,
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when agentDir exists but home/ is missing")
	}
	if !strings.Contains(got.Task, "$HOME") || !strings.Contains(got.Task, "/workspace and mounted volumes were preserved") {
		t.Errorf("RunConfig.Task = %q, want home-reset + workspace-preserved notice", got.Task)
	}
}

func TestStart_K8sResume_EmptyPerAgent_WithNFS_PreservesWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name           string
		createAgentDir bool
	}{
		{name: "missing_state", createAgentDir: false},
		{name: "intact_state", createAgentDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nfsMount := t.TempDir()
			agentName := "k8s-empty-nfs-" + strings.ReplaceAll(tc.name, "_", "-")
			projectScionDir, hcDir := setupResumeStateFixture(t, agentName, tc.createAgentDir, tc.createAgentDir, nfsWorkspaceSettingsYAML(t, nfsMount, false))
			var got runtime.RunConfig
			mgr := newNamedMockManager("kubernetes", &got)

			info, err := mgr.Start(context.Background(), api.StartOptions{
				Name:                   agentName,
				ProjectPath:            projectScionDir,
				Template:               "dev-tpl",
				Image:                  "scion-test:latest",
				HarnessConfig:          "gemini-cli",
				HarnessConfigPath:      hcDir,
				BrokerMode:             true,
				HubProjectID:           "proj-nfs-empty",
				NoAuth:                 true,
				Resume:                 true,
				EmptyPerAgentWorkspace: true,
				Env: map[string]string{
					"SCION_PROJECT_ID":     "proj-nfs-empty",
					"SCION_WORKSPACE_MODE": string(store.SharingModeEmptyPerAgent),
				},
			})
			if err != nil {
				t.Fatalf("expected K8s+NFS empty-per-agent resume to succeed, got: %v", err)
			}
			if got.Resume {
				t.Error("RunConfig.Resume = true, want false when NFS home is not configured")
			}
			if !strings.Contains(got.Task, "/workspace and mounted volumes were preserved") {
				t.Errorf("wake notice = %q, want workspace preserved notice", got.Task)
			}
			if strings.Contains(got.Task, "unpersisted workspace files were not preserved") {
				t.Errorf("wake notice must not falsely claim /workspace was reset on K8s+NFS: %q", got.Task)
			}
			if strings.Contains(info.StartNotice, "fresh empty workspace") {
				t.Errorf("StartNotice must not falsely claim fresh empty workspace on K8s+NFS: %q", info.StartNotice)
			}
			if !tc.createAgentDir && !strings.Contains(info.StartNotice, "workspace on shared storage was preserved") {
				t.Errorf("StartNotice = %q, want mention that workspace on shared storage was preserved", info.StartNotice)
			}
		})
	}
}

func TestStart_K8sResume_MissingState_UnmountableNFSShare_FailsClosed(t *testing.T) {
	unmountableConfigs := []struct {
		name string
		yaml string
	}{
		{
			name: "no_shares",
			yaml: `schema_version: "1"
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/nfs
      subpath_root: projects
      shares: []
`,
		},
		{
			name: "missing_pv_and_server_export",
			yaml: `schema_version: "1"
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/nfs
      subpath_root: projects
      shares:
        - id: share1
`,
		},
		{
			name: "server_without_export",
			yaml: `schema_version: "1"
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/nfs
      subpath_root: projects
      shares:
        - id: share1
          server: 10.0.0.1
`,
		},
	}

	for _, cfg := range unmountableConfigs {
		t.Run("shared/"+cfg.name, func(t *testing.T) {
			projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-shared-unmount", false, false, cfg.yaml)
			mgr := newNamedMockManager("kubernetes", nil)

			_, err := mgr.Start(context.Background(), api.StartOptions{
				Name:              "k8s-shared-unmount",
				ProjectPath:       projectScionDir,
				Template:          "dev-tpl",
				Image:             "scion-test:latest",
				HarnessConfig:     "gemini-cli",
				HarnessConfigPath: hcDir,
				BrokerMode:        true,
				SharedWorkspace:   true,
				HubProjectID:      "proj-nfs-unmount",
				NoAuth:            true,
				Resume:            true,
				Env: map[string]string{
					"SCION_PROJECT_ID":     "proj-nfs-unmount",
					"SCION_WORKSPACE_MODE": string(store.SharingModeSharedPlain),
				},
			})
			if err == nil {
				t.Fatal("expected K8s shared resume with unmountable NFS share to fail closed, got nil")
			}
			if !errors.Is(err, config.ErrAgentStateDirUnavailable) {
				t.Errorf("err = %v, want errors.Is(err, config.ErrAgentStateDirUnavailable)", err)
			}
		})

		t.Run("worktree/"+cfg.name, func(t *testing.T) {
			projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-wt-unmount", false, false, cfg.yaml)
			mgr := newNamedMockManager("kubernetes", nil)

			_, err := mgr.Start(context.Background(), api.StartOptions{
				Name:              "k8s-wt-unmount",
				ProjectPath:       projectScionDir,
				Template:          "dev-tpl",
				Image:             "scion-test:latest",
				HarnessConfig:     "gemini-cli",
				HarnessConfigPath: hcDir,
				BrokerMode:        true,
				HubProjectID:      "proj-nfs-unmount",
				NoAuth:            true,
				Resume:            true,
				GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
				Env: map[string]string{
					"SCION_PROJECT_ID":     "proj-nfs-unmount",
					"SCION_WORKSPACE_MODE": string(store.SharingModeWorktreePerAgent),
				},
			})
			if err == nil {
				t.Fatal("expected K8s worktree-per-agent resume with unmountable NFS share to fail closed, got nil")
			}
			if !errors.Is(err, config.ErrAgentStateDirUnavailable) {
				t.Errorf("err = %v, want errors.Is(err, config.ErrAgentStateDirUnavailable)", err)
			}
		})
	}
}

func TestStart_K8sResume_MissingState_EmptyPerAgent_NilEnv_Reprovisions(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-empty-nilenv", false, false, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	info, err := mgr.Start(context.Background(), api.StartOptions{
		Name:                   "k8s-empty-nilenv",
		ProjectPath:            projectScionDir,
		Template:               "dev-tpl",
		Image:                  "scion-test:latest",
		HarnessConfig:          "gemini-cli",
		HarnessConfigPath:      hcDir,
		BrokerMode:             true,
		NoAuth:                 true,
		Resume:                 true,
		EmptyPerAgentWorkspace: true,
		Env:                    nil,
	})
	if err != nil {
		t.Fatalf("expected K8s empty-per-agent with EmptyPerAgentWorkspace=true and Env=nil to re-provision, got: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when K8s home did not persist")
	}
	if !strings.Contains(got.Task, "unpersisted workspace files were not preserved") {
		t.Errorf("wake notice = %q, want unpersisted workspace files notice", got.Task)
	}
	if info.StartNotice == "" {
		t.Error("expected non-empty StartNotice when re-provisioned")
	}
}

func TestStart_K8sResume_LocalCLI_MissingState_FailsWithCLIError(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-cli-missing", false, false, "schema_version: \"1\"\n")
	mgr := newNamedMockManager("kubernetes", nil)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-cli-missing",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        false,
		NoAuth:            true,
		Resume:            true,
	})
	if err == nil {
		t.Fatal("expected local CLI resume on Kubernetes with missing agentDir to fail, got nil")
	}
	if !strings.Contains(err.Error(), "agent does not exist. Use 'scion start' to create a new agent") {
		t.Errorf("err = %q, want local CLI agent-does-not-exist error", err.Error())
	}
	if errors.Is(err, config.ErrAgentStateDirUnavailable) {
		t.Errorf("err = %v, must not wrap ErrAgentStateDirUnavailable for local CLI refusal", err)
	}
}

func TestStart_K8sResume_IntactState_EmptyPerAgent_WithoutNFS_TruthfulNotice(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-empty-intact", true, true, "schema_version: \"1\"\n")
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:                   "k8s-empty-intact",
		ProjectPath:            projectScionDir,
		Image:                  "scion-test:latest",
		HarnessConfig:          "gemini-cli",
		HarnessConfigPath:      hcDir,
		BrokerMode:             true,
		NoAuth:                 true,
		Resume:                 true,
		EmptyPerAgentWorkspace: true,
		Env: map[string]string{
			"SCION_WORKSPACE_MODE": string(store.SharingModeEmptyPerAgent),
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false on K8s without NFS home")
	}
	if !strings.Contains(got.Task, "unpersisted workspace files were not preserved") {
		t.Errorf("wake notice = %q, want unpersisted workspace files warning", got.Task)
	}
}

func TestStart_K8sResume_MissingState_ClonePerAgent_WithNFS_PreservesWorkspace(t *testing.T) {
	nfsMount := t.TempDir()
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-clone-nfs", false, false, nfsWorkspaceSettingsYAML(t, nfsMount, false))
	var got runtime.RunConfig
	mgr := newNamedMockManager("kubernetes", &got)

	info, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-clone-nfs",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		HubProjectID:      "proj-nfs-clone",
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_PROJECT_ID":     "proj-nfs-clone",
			"SCION_WORKSPACE_MODE": string(store.SharingModeClonePerAgent),
		},
	})
	if err != nil {
		t.Fatalf("expected K8s+NFS clone-per-agent resume to succeed, got: %v", err)
	}
	if got.Resume {
		t.Error("RunConfig.Resume = true, want false when NFS home is not configured")
	}
	if !strings.Contains(got.Task, "/workspace and mounted volumes were preserved") {
		t.Errorf("wake notice = %q, want workspace preserved notice", got.Task)
	}
	if strings.Contains(got.Task, "freshly cloned") {
		t.Errorf("wake notice must not claim freshly cloned when NFS workspace preserved: %q", got.Task)
	}
	if !strings.Contains(info.StartNotice, "workspace on shared storage was preserved") {
		t.Errorf("StartNotice = %q, want workspace on shared storage was preserved", info.StartNotice)
	}
}

func TestStart_PodmanResume_StateMatrix(t *testing.T) {
	t.Run("intact", func(t *testing.T) {
		projectScionDir, hcDir := setupResumeStateFixture(t, "podman-intact", true, true, "schema_version: \"1\"\n")
		var got runtime.RunConfig
		mgr := newNamedMockManager("podman", &got)

		info, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "podman-intact",
			ProjectPath:       projectScionDir,
			Image:             "scion-test:latest",
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !got.Resume {
			t.Error("RunConfig.Resume = false, want true on Podman with intact home")
		}
		if got.Task != harness.DefaultResumePrompt {
			t.Errorf("RunConfig.Task = %q, want DefaultResumePrompt", got.Task)
		}
		if info.StartNotice != "" {
			t.Errorf("StartNotice = %q, want empty", info.StartNotice)
		}
	})

	t.Run("missing_home", func(t *testing.T) {
		projectScionDir, hcDir := setupResumeStateFixture(t, "podman-nohome", true, false, "schema_version: \"1\"\n")
		var got runtime.RunConfig
		mgr := newNamedMockManager("podman", &got)

		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "podman-nohome",
			ProjectPath:       projectScionDir,
			Image:             "scion-test:latest",
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if got.Resume {
			t.Error("RunConfig.Resume = true, want false when Podman home/ is missing")
		}
		if !strings.Contains(got.Task, "$HOME") || !strings.Contains(got.Task, "/workspace and mounted volumes were preserved") {
			t.Errorf("RunConfig.Task = %q, want home-reset + workspace-preserved notice", got.Task)
		}
	})

	t.Run("missing_state", func(t *testing.T) {
		projectScionDir, hcDir := setupResumeStateFixture(t, "podman-gone", false, false, "schema_version: \"1\"\n")
		mgr := newNamedMockManager("podman", nil)

		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "podman-gone",
			ProjectPath:       projectScionDir,
			Template:          "dev-tpl",
			Image:             "scion-test:latest",
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
		})
		if err == nil {
			t.Fatal("expected Podman broker resume with missing agentDir to fail closed, got nil")
		}
		if !errors.Is(err, config.ErrAgentStateDirUnavailable) {
			t.Errorf("err = %v, want errors.Is(err, config.ErrAgentStateDirUnavailable)", err)
		}
	})
}

func TestResumeStateLossWarning_HomePreservedWithoutWorkspace(t *testing.T) {
	cloneWarn := resumeStateLossWarning(true, harness.ResumePersistence{
		HomePreserved:      true,
		WorkspacePreserved: false,
		FreshClone:         true,
	})
	if strings.Contains(cloneWarn, "prior harness session history were not preserved") {
		t.Errorf("clone warning must not claim home/session lost when HomePreserved=true: %q", cloneWarn)
	}
	if !strings.Contains(cloneWarn, "home on shared storage was preserved") || !strings.Contains(cloneWarn, "fresh git clone") {
		t.Errorf("clone warning = %q, want home preserved + fresh git clone", cloneWarn)
	}

	emptyWarn := resumeStateLossWarning(true, harness.ResumePersistence{
		HomePreserved:      true,
		WorkspacePreserved: false,
		FreshClone:         false,
	})
	if strings.Contains(emptyWarn, "prior harness session history were not preserved") {
		t.Errorf("empty warning must not claim home/session lost when HomePreserved=true: %q", emptyWarn)
	}
	if !strings.Contains(emptyWarn, "home on shared storage was preserved") || !strings.Contains(emptyWarn, "fresh empty workspace") {
		t.Errorf("empty warning = %q, want home preserved + fresh empty workspace", emptyWarn)
	}
}

func TestStart_K8sResume_SymlinkAgentDir_FailsClosed(t *testing.T) {
	projectScionDir, hcDir := setupResumeStateFixture(t, "k8s-symlink", false, false, "schema_version: \"1\"\n")
	target := t.TempDir()
	agentsDir := filepath.Join(projectScionDir, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(agentsDir, "k8s-symlink")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	mgr := newNamedMockManager("kubernetes", nil)

	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:              "k8s-symlink",
		ProjectPath:       projectScionDir,
		Template:          "dev-tpl",
		Image:             "scion-test:latest",
		HarnessConfig:     "gemini-cli",
		HarnessConfigPath: hcDir,
		BrokerMode:        true,
		NoAuth:            true,
		Resume:            true,
		GitClone:          &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		Env: map[string]string{
			"SCION_WORKSPACE_MODE": string(store.SharingModeClonePerAgent),
		},
	})
	if err == nil {
		t.Fatal("expected symlinked agentDir on resume to fail closed via scionfs, got nil")
	}
	if !strings.Contains(err.Error(), "cannot resume agent 'k8s-symlink'") {
		t.Errorf("err = %q, want scionfs refusal wrapped with cannot resume agent", err.Error())
	}
}
