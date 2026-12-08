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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const doctorTestSettingsYAML = `schema_version: "1"
active_profile: docker-local
runtimes:
  docker:
    type: docker
  apple:
    type: container
  kubernetes:
    type: kubernetes
profiles:
  docker-local:
    runtime: docker
  apple-local:
    runtime: apple
  k8s:
    runtime: kubernetes
`

func writeDoctorProjectSettings(t *testing.T, projectDir, activeProfile string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	content := doctorTestSettingsYAML
	if activeProfile != "" {
		content = "schema_version: \"1\"\nactive_profile: " + activeProfile + "\nruntimes:\n  docker:\n    type: docker\n  apple:\n    type: container\n  kubernetes:\n    type: kubernetes\nprofiles:\n  docker-local:\n    runtime: docker\n  apple-local:\n    runtime: apple\n  k8s:\n    runtime: kubernetes\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(content), 0o644))
}

func writeDoctorImageProvenance(t *testing.T, agentDir, profileName string) {
	t.Helper()
	writeJSONFile(t, filepath.Join(agentDir, config.ImageProvenanceFileName), map[string]any{
		"version": 1,
		"profile": profileName,
	})
}

// initDoctorGitRepo initializes a minimal git repo with one commit in dir.
func initDoctorGitRepo(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	require.NoError(t, os.MkdirAll(dir, 0o755))
	run("init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644))
	run("add", "README.md")
	run("commit", "-q", "-m", "init")
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	_, err = f.WriteString(content)
	require.NoError(t, err)
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func TestCheckDoctorAgentGitConfigPreflight_RefusedAgentMatchesAgentStart(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initDoctorGitRepo(t, repo)

	projectDir := filepath.Join(repo, ".scion")
	writeDoctorProjectSettings(t, projectDir, "docker-local")
	agentDir := filepath.Join(projectDir, "agents", "bad-agent")
	ws := filepath.Join(agentDir, "workspace")
	require.NoError(t, os.MkdirAll(agentDir, 0o755))

	// Create a linked worktree for bad-agent.
	cmd := exec.Command("git", "worktree", "add", "-q", "-b", "bad-agent", ws)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git worktree add: %s", string(out))

	adminName, ok := util.TrustedWorktreeAdminName(filepath.Join(repo, ".git"), ws)
	require.True(t, ok)

	const secretMain = "super-secret-value-main-111"
	const secretWT = "super-secret-value-wt-222"

	appendFile(t, filepath.Join(repo, ".git", "config"), "\n[mytool]\n\tsetting = "+secretMain+"\n")
	appendFile(t, filepath.Join(repo, ".git", "worktrees", adminName, "config.worktree"), "[core]\n\teditor = "+secretWT+"\n")

	res := checkDoctorAgentGitConfigPreflight(context.Background(), []string{projectDir}, "docker")
	assert.Equal(t, agentGitConfigPreflightName, res.Name)
	assert.Equal(t, "warn", res.Status)

	// Names agent, both config layers, both refused keys, and exact per-layer remedies.
	assert.Contains(t, res.Message, "bad-agent:")
	assert.Contains(t, res.Message, ".git/config")
	assert.Contains(t, res.Message, "mytool.setting")
	assert.Contains(t, res.Message, "remove it from the repository's .git/config")
	assert.Contains(t, res.Message, "the worktree's config.worktree")
	assert.Contains(t, res.Message, "core.editor")
	assert.Contains(t, res.Message, "remove it from the git config file that sets it")

	// Never leaks config values.
	assert.NotContains(t, res.Message, secretMain)
	assert.NotContains(t, res.Message, secretWT)
	assert.NotContains(t, res.Remediation, secretMain)
	assert.NotContains(t, res.Remediation, secretWT)

	// Agent start refuses the exact same agent with the exact same keys and reasons.
	startErr := util.CheckAgentStartGitConfig(context.Background(), repo, ws, true)
	require.Error(t, startErr)
	layers, _, descOK := util.DescribeSeedRefusal(startErr)
	require.True(t, descOK)
	for _, l := range layers {
		assert.Contains(t, res.Message, l.Layer)
		assert.Contains(t, res.Message, l.Remedy)
		for _, k := range l.Keys {
			assert.Contains(t, res.Message, k.Key)
			assert.Contains(t, res.Message, k.Reason)
		}
	}
}

func TestCheckDoctorAgentGitConfigPreflight_CarriedAndIgnoredAgentsNotListed(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "proj", ".scion")
	writeDoctorProjectSettings(t, projectDir, "docker-local")

	// Agent 1: clone-per-agent with valid carried keys + ignored/left-out keys -> NOT listed.
	okWS := filepath.Join(projectDir, "agents", "carried-ok", "workspace")
	initDoctorGitRepo(t, okWS)
	appendFile(t, filepath.Join(okWS, ".git", "config"), `
[grep]
	threads = 4
[branch "main"]
	vscode-merge-base = origin/main
[remote "origin"]
	url = https://github.com/example/repo.git
	promisor = true
	partialCloneFilter = blob:none
[credential]
	helper = store
[core]
	editor = vim-ignored-secret
	hooksPath = /tmp/hooks-ignored-secret
`)

	// Agent 2: clone-per-agent with invalid carried key -> IS listed, value not leaked.
	badWS := filepath.Join(projectDir, "agents", "carried-bad", "workspace")
	initDoctorGitRepo(t, badWS)
	const badSecret = "invalid-threads-secret-999"
	appendFile(t, filepath.Join(badWS, ".git", "config"), "\n[grep]\n\tthreads = "+badSecret+"\n")

	res := checkDoctorAgentGitConfigPreflight(context.Background(), []string{projectDir}, "docker")
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "1 of 2 scanned agent checkout(s)")
	assert.NotContains(t, res.Message, "carried-ok")
	assert.Contains(t, res.Message, "carried-bad:")
	assert.Contains(t, res.Message, "grep.threads")
	assert.Contains(t, res.Message, ".git/config")
	assert.Contains(t, res.Message, "remove it from the repository's .git/config")
	assert.NotContains(t, res.Message, badSecret)
	assert.NotContains(t, res.Message, "vim-ignored-secret")
	assert.NotContains(t, res.Message, "hooks-ignored-secret")
}

func TestCheckDoctorAgentGitConfigPreflight_CleanNonGitAndKubernetesSkipped(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "proj", ".scion")
	writeDoctorProjectSettings(t, projectDir, "docker-local")

	// Clean git checkout -> scanned, passes.
	cleanWS := filepath.Join(projectDir, "agents", "clean-git", "workspace")
	initDoctorGitRepo(t, cleanWS)

	// Non-git checkout -> skipped.
	nonGitWS := filepath.Join(projectDir, "agents", "non-git", "workspace")
	require.NoError(t, os.MkdirAll(nonGitWS, 0o755))

	// Kubernetes agent (broker-side image provenance) with a refused key -> skipped.
	k8sDir := filepath.Join(projectDir, "agents", "k8s-agent")
	k8sWS := filepath.Join(k8sDir, "workspace")
	initDoctorGitRepo(t, k8sWS)
	appendFile(t, filepath.Join(k8sWS, ".git", "config"), "\n[mytool]\n\tsetting = k8s-val\n")
	writeDoctorImageProvenance(t, k8sDir, "k8s")

	// Explicit-workspace agent with a refused key -> skipped (explicit workspaces are plain-mounted).
	expDir := filepath.Join(projectDir, "agents", "explicit-ws")
	expWS := filepath.Join(expDir, "workspace")
	initDoctorGitRepo(t, expWS)
	appendFile(t, filepath.Join(expWS, ".git", "config"), "\n[mytool]\n\tsetting = exp-val\n")
	writeJSONFile(t, filepath.Join(expDir, "scion-agent.json"), api.ScionConfig{ExplicitWorkspace: true})

	res := checkDoctorAgentGitConfigPreflight(context.Background(), []string{projectDir}, "docker")
	assert.Equal(t, "pass", res.Status)
	assert.Contains(t, res.Message, "All 1 scanned agent checkout(s) pass")
	assert.NotContains(t, res.Message, "clean-git")
	assert.NotContains(t, res.Message, "non-git")
	assert.NotContains(t, res.Message, "k8s-agent")
	assert.NotContains(t, res.Message, "explicit-ws")
}

func TestCheckDoctorAgentGitConfigPreflight_AppleRuntimeRefusesNeverCarry(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "proj", ".scion")
	writeDoctorProjectSettings(t, projectDir, "docker-local")

	// Broker-side image provenance records Apple profile; even a
	// tampered home/agent-info.json claiming kubernetes must not override it.
	appleProvDir := filepath.Join(projectDir, "agents", "apple-prov")
	appleProvWS := filepath.Join(appleProvDir, "workspace")
	initDoctorGitRepo(t, appleProvWS)
	const secretEditorProv = "apple-editor-secret-777"
	appendFile(t, filepath.Join(appleProvWS, ".git", "config"), "\n[core]\n\teditor = "+secretEditorProv+"\n")
	writeDoctorImageProvenance(t, appleProvDir, "apple-local")
	writeJSONFile(t, filepath.Join(config.GetAgentHomePath(projectDir, "apple-prov"), "agent-info.json"), api.AgentInfo{Name: "apple-prov", Runtime: "kubernetes"})

	res := checkDoctorAgentGitConfigPreflight(context.Background(), []string{projectDir}, "docker")
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "1 of 1 scanned agent checkout(s)")
	assert.Contains(t, res.Message, "apple-prov:")
	assert.Contains(t, res.Message, "core.editor")
	assert.Contains(t, res.Message, "remove it from the repository's .git/config")
	assert.NotContains(t, res.Message, secretEditorProv)
}

func TestCheckDoctorAgentGitConfigPreflight_PerProjectDefaultRuntime(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))

	// Project A defaults to docker -> core.editor is stripped/ignored, not listed.
	dockerProj := filepath.Join(base, "docker-proj", ".scion")
	require.NoError(t, os.MkdirAll(dockerProj, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dockerProj, "settings.yaml"), []byte(doctorTestSettingsYAML), 0o644))
	dockerWS := filepath.Join(dockerProj, "agents", "docker-agent", "workspace")
	initDoctorGitRepo(t, dockerWS)
	appendFile(t, filepath.Join(dockerWS, ".git", "config"), "\n[core]\n\teditor = vim\n")

	// Project B defaults to apple (container) -> core.editor is refused, IS listed.
	appleProj := filepath.Join(base, "apple-proj", ".scion")
	require.NoError(t, os.MkdirAll(appleProj, 0o755))
	appleSettings := "schema_version: \"1\"\nactive_profile: apple-local\nruntimes:\n  docker:\n    type: docker\n  apple:\n    type: container\nprofiles:\n  docker-local:\n    runtime: docker\n  apple-local:\n    runtime: apple\n"
	require.NoError(t, os.WriteFile(filepath.Join(appleProj, "settings.yaml"), []byte(appleSettings), 0o644))
	appleWS := filepath.Join(appleProj, "agents", "apple-default-agent", "workspace")
	initDoctorGitRepo(t, appleWS)
	appendFile(t, filepath.Join(appleWS, ".git", "config"), "\n[core]\n\teditor = vim\n")

	res := checkDoctorAgentGitConfigPreflight(context.Background(), []string{dockerProj, appleProj}, "docker")
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "1 of 2 scanned agent checkout(s)")
	assert.Contains(t, res.Message, "apple-default-agent:")
	assert.Contains(t, res.Message, "core.editor")
	assert.NotContains(t, res.Message, "docker-agent")
}

func TestCheckDoctorAgentGitConfigPreflight_JSONOutputRedactsValues(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "proj", ".scion")
	writeDoctorProjectSettings(t, projectDir, "docker-local")
	ws := filepath.Join(projectDir, "agents", "json-agent", "workspace")
	initDoctorGitRepo(t, ws)

	const secretVal = "json-secret-value-4242"
	const secretUserPass = "s3cr3t-url-pass"
	appendFile(t, filepath.Join(ws, ".git", "config"),
		"\n[http \"https://alice:"+secretUserPass+"@example.com\"]\n\tproxy = "+secretVal+"\n")

	res := checkDoctorAgentGitConfigPreflight(context.Background(), []string{projectDir}, "docker")

	var buf bytes.Buffer
	r := &doctorReport{
		stdout: &buf,
		json:   true,
		now:    func() time.Time { return time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC) },
	}
	r.platformHealthNotSelected()
	r.add(&r.HubChecks, res)
	require.NoError(t, r.finish())

	out := buf.String()
	assert.NotContains(t, out, secretVal)
	assert.NotContains(t, out, secretUserPass)
	assert.Contains(t, out, agentGitConfigPreflightName)
	assert.Contains(t, out, "json-agent:")

	var doc doctorJSON
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	assert.Equal(t, "warn", doc.Status)
	require.Len(t, doc.HubHealth.Checks, 1)
	assert.Equal(t, agentGitConfigPreflightName, doc.HubHealth.Checks[0].Name)
	assert.Equal(t, "warn", doc.HubHealth.Checks[0].Status)
}

// A docker-sandbox agent is checked as a docker one is: the runtime binds the private .git/config copy, so a
// never-carry key is left out of the copy (not listed) and a refused key is listed.
func TestCheckDoctorAgentGitConfigPreflight_DockerSandboxCheckedLikeDocker(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	proj := filepath.Join(base, "sbx-proj", ".scion")
	require.NoError(t, os.MkdirAll(proj, 0o755))
	settings := "schema_version: \"1\"\nactive_profile: sandboxed\nruntimes:\n  sandbox:\n    type: docker-sandbox\nprofiles:\n  sandboxed:\n    runtime: sandbox\n"
	require.NoError(t, os.WriteFile(filepath.Join(proj, "settings.yaml"), []byte(settings), 0o644))

	editorWS := filepath.Join(proj, "agents", "editor-agent", "workspace")
	initDoctorGitRepo(t, editorWS)
	appendFile(t, filepath.Join(editorWS, ".git", "config"), "\n[core]\n\teditor = vim\n")
	refusedWS := filepath.Join(proj, "agents", "refused-agent", "workspace")
	initDoctorGitRepo(t, refusedWS)
	appendFile(t, filepath.Join(refusedWS, ".git", "config"), "\n[mytool]\n\tsetting = sbx-val\n")

	res := checkDoctorAgentGitConfigPreflight(context.Background(), []string{proj}, "docker")
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "1 of 2 scanned agent checkout(s)")
	assert.Contains(t, res.Message, "refused-agent:")
	assert.Contains(t, res.Message, "mytool.setting")
	assert.NotContains(t, res.Message, "editor-agent")
	assert.NotContains(t, res.Message, "sbx-val")
}
