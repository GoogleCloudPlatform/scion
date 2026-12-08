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

package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/initenv"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// makeFakeFetchFailGit creates a git wrapper script that delegates init,
// remote, config, and status to the real git binary, but fails fetch and
// ls-remote with the given stderr message and exit code 128.
func makeFakeFetchFailGit(t *testing.T, dir, realGit, stderrMsg string) string {
	t.Helper()
	binDir := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	errFile := filepath.Join(dir, "fetch-stderr.txt")
	require.NoError(t, os.WriteFile(errFile, []byte(stderrMsg), 0o644))

	script := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    fetch|ls-remote)
      cat '` + errFile + `' >&2
      exit 128
      ;;
  esac
done
exec '` + realGit + `' "$@"
`
	fakeGit := filepath.Join(binDir, "git")
	require.NoError(t, os.WriteFile(fakeGit, []byte(script), 0o755))
	return fakeGit
}

func TestGitCloneWorkspace_ShellHarness_AuthFailureDegradesGracefully(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("runs as root; privilege-drop path differs")
	}

	const cloneURL = "https://github.com/org/private-repo.git"

	cases := []struct {
		name         string
		stderr       string
		agentBranch  string
		harnessEnv   map[string]string
		wantContains string
	}{
		{
			name:   "unauthenticated_github_prompt_disabled",
			stderr: "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n",
			harnessEnv: map[string]string{
				"SCION_HARNESS":       state.ShellHarnessName,
				state.HarnessReadyEnv: "",
			},
			wantContains: "gh auth login",
		},
		{
			name:   "auth_failed_with_ready_spec_idle",
			stderr: "fatal: Authentication failed for 'https://github.com/org/private-repo.git/'\n",
			harnessEnv: map[string]string{
				"SCION_HARNESS":       state.ShellHarnessName,
				state.HarnessReadyEnv: `{"strategy":"idle"}`,
			},
			wantContains: "gh auth login",
		},
		{
			name:        "private_repo_404_with_no_credentials_and_agent_branch",
			stderr:      "remote: Repository not found.\nfatal: repository 'https://github.com/org/private-repo.git/' not found\n",
			agentBranch: "scion/exec-box",
			harnessEnv: map[string]string{
				"SCION_HARNESS":       state.ShellHarnessName,
				state.HarnessReadyEnv: `{"strategy":"idle"}`,
			},
			wantContains: "gh auth login",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "workspace")
			agentHome := filepath.Join(root, "home")
			require.NoError(t, os.MkdirAll(workspace, 0o755))
			require.NoError(t, os.MkdirAll(agentHome, 0o755))

			fakeGit := makeFakeFetchFailGit(t, root, realGit, tc.stderr)
			origResolve := resolveGitForInit
			resolveGitForInit = func(string) (string, error) { return fakeGit, nil }
			t.Cleanup(func() { resolveGitForInit = origResolve })

			logPath := filepath.Join(root, "init.log")
			log.SetLogPath(logPath)
			t.Cleanup(func() { log.SetLogPath(filepath.Join(sandboxHomeDir, "agent.log")) })

			motdPath := filepath.Join(root, "etc", "motd")
			profileDir := filepath.Join(root, "etc", "profile.d")
			require.NoError(t, os.MkdirAll(profileDir, 0o755))
			profilePath := filepath.Join(profileDir, "scion-exec-container.sh")
			origMOTD, origProfile := execContainerMOTDPath, execContainerProfileScriptPath
			execContainerMOTDPath = motdPath
			execContainerProfileScriptPath = profilePath
			t.Cleanup(func() {
				execContainerMOTDPath = origMOTD
				execContainerProfileScriptPath = origProfile
				setGitCloneDegradedNote("")
			})

			t.Setenv("SCION_GIT_CLONE_URL", cloneURL)
			t.Setenv("SCION_WORKSPACE_PATH", workspace)
			t.Setenv("SCION_GIT_BRANCH", "main")
			t.Setenv("SCION_GIT_DEPTH", "1")
			t.Setenv("SCION_AGENT_BRANCH", tc.agentBranch)
			t.Setenv("SCION_AGENT_NAME", "exec-box")
			t.Setenv("GITHUB_TOKEN", "")
			for k, v := range tc.harnessEnv {
				t.Setenv(k, v)
			}

			err := gitCloneWorkspaceWithPolicy(os.Getuid(), os.Getgid(), agentHome, false, initenv.Policy{})
			require.NoError(t, err, "shell harness must degrade gracefully on auth failure")

			// Workspace must be an initialized git repo with origin set to the project remote.
			_, statErr := os.Stat(filepath.Join(workspace, ".git"))
			require.NoError(t, statErr, ".git directory must remain in workspace")

			out, err := exec.Command(realGit, "-C", workspace, "remote", "get-url", "origin").CombinedOutput()
			require.NoError(t, err, "git remote get-url origin failed: %s", string(out))
			assert.Equal(t, cloneURL, strings.TrimSpace(string(out)))

			// Init log must record the warning and instructions.
			logBytes, err := os.ReadFile(logPath)
			require.NoError(t, err)
			logText := string(logBytes)
			assert.Contains(t, logText, tc.wantContains)
			assert.Contains(t, logText, "git fetch")
			assert.Contains(t, logText, "git pull")

			// MOTD written after clone must display the user note.
			assert.NotEmpty(t, getGitCloneDegradedNote())
			writeExecContainerMOTD()
			motdBytes, err := os.ReadFile(motdPath)
			require.NoError(t, err)
			motd := string(motdBytes)
			assert.Contains(t, motd, "Repo clone skipped")
			assert.Contains(t, motd, "gh auth login")
			assert.Contains(t, motd, "git fetch")
			assert.Contains(t, motd, "git pull")
			for _, line := range strings.Split(motd, "\n") {
				assert.LessOrEqual(t, utf8.RuneCountInString(line), 70, "MOTD line exceeds 70 runes: %q", line)
			}
		})
	}
}

func TestGitCloneWorkspace_ShellHarness_PublicRepoClonesNormally(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("runs as root; privilege-drop path differs")
	}

	root := t.TempDir()
	gcPath := filepath.Join(root, "gc")
	require.NoError(t, os.WriteFile(gcPath, []byte("[user]\n\temail=a@b.c\n\tname=A\n[init]\n\tdefaultBranch=main\n"), 0o600))

	runGit := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command(realGit, args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+gcPath, "GIT_CONFIG_SYSTEM="+os.DevNull)
		out, e := c.CombinedOutput()
		require.NoError(t, e, "git %v failed: %s", args, string(out))
	}

	bare := filepath.Join(root, "public.git")
	runGit(root, "init", "-q", "--bare", bare)
	seed := filepath.Join(root, "seed")
	runGit(root, "init", "-q", "-b", "main", seed)
	require.NoError(t, os.WriteFile(filepath.Join(seed, "README.md"), []byte("public repo\n"), 0o644))
	runGit(seed, "add", ".")
	runGit(seed, "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "-m", "initial")
	runGit(seed, "push", "-q", bare, "main")

	workspace := filepath.Join(root, "workspace")
	agentHome := filepath.Join(root, "home")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(agentHome, 0o755))

	motdPath := filepath.Join(root, "etc", "motd")
	profileDir := filepath.Join(root, "etc", "profile.d")
	require.NoError(t, os.MkdirAll(profileDir, 0o755))
	origMOTD, origProfile := execContainerMOTDPath, execContainerProfileScriptPath
	execContainerMOTDPath = motdPath
	execContainerProfileScriptPath = filepath.Join(profileDir, "scion-exec-container.sh")
	t.Cleanup(func() {
		execContainerMOTDPath = origMOTD
		execContainerProfileScriptPath = origProfile
		setGitCloneDegradedNote("")
	})

	t.Setenv("SCION_HARNESS", state.ShellHarnessName)
	t.Setenv(state.HarnessReadyEnv, `{"strategy":"idle"}`)
	t.Setenv("SCION_GIT_CLONE_URL", "file://"+bare)
	t.Setenv("SCION_WORKSPACE_PATH", workspace)
	t.Setenv("SCION_GIT_BRANCH", "main")
	t.Setenv("SCION_GIT_DEPTH", "1")
	t.Setenv("SCION_AGENT_BRANCH", "")
	t.Setenv("SCION_AGENT_NAME", "exec-box")
	t.Setenv("GITHUB_TOKEN", "")

	err = gitCloneWorkspaceWithPolicy(os.Getuid(), os.Getgid(), agentHome, false, initenv.Policy{})
	require.NoError(t, err)

	// Repo content must be cloned as today.
	readme, err := os.ReadFile(filepath.Join(workspace, "README.md"))
	require.NoError(t, err)
	assert.Equal(t, "public repo\n", string(readme))

	// No degraded note should be set or written to MOTD.
	assert.Empty(t, getGitCloneDegradedNote())
	writeExecContainerMOTD()
	motdBytes, err := os.ReadFile(motdPath)
	require.NoError(t, err)
	assert.NotContains(t, string(motdBytes), "Repo clone skipped")
}

func TestGitCloneWorkspace_NonShellAgent_StillFailsOnAuthError(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("runs as root; privilege-drop path differs")
	}

	const cloneURL = "https://github.com/org/private-repo.git"

	cases := []struct {
		name       string
		stderr     string
		harnessEnv map[string]string
	}{
		{
			name:   "claude_auth_error",
			stderr: "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n",
			harnessEnv: map[string]string{
				"SCION_HARNESS":       "claude",
				state.HarnessReadyEnv: "",
			},
		},
		{
			name:   "gemini_not_found_no_token",
			stderr: "remote: Repository not found.\nfatal: repository 'https://github.com/org/private-repo.git/' not found\n",
			harnessEnv: map[string]string{
				"SCION_HARNESS":       "gemini",
				state.HarnessReadyEnv: "",
			},
		},
		{
			name:   "spoofed_shell_harness_with_non_idle_ready_spec",
			stderr: "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n",
			harnessEnv: map[string]string{
				"SCION_HARNESS":       state.ShellHarnessName,
				state.HarnessReadyEnv: `{"strategy":"prompt","pattern":"$"}`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "workspace")
			agentHome := filepath.Join(root, "home")
			require.NoError(t, os.MkdirAll(workspace, 0o755))
			require.NoError(t, os.MkdirAll(agentHome, 0o755))

			fakeGit := makeFakeFetchFailGit(t, root, realGit, tc.stderr)
			origResolve := resolveGitForInit
			resolveGitForInit = func(string) (string, error) { return fakeGit, nil }
			t.Cleanup(func() {
				resolveGitForInit = origResolve
				setGitCloneDegradedNote("")
			})

			t.Setenv("SCION_GIT_CLONE_URL", cloneURL)
			t.Setenv("SCION_WORKSPACE_PATH", workspace)
			t.Setenv("SCION_GIT_BRANCH", "main")
			t.Setenv("SCION_GIT_DEPTH", "1")
			t.Setenv("SCION_AGENT_BRANCH", "")
			t.Setenv("SCION_AGENT_NAME", "dev-agent")
			t.Setenv("GITHUB_TOKEN", "")
			for k, v := range tc.harnessEnv {
				t.Setenv(k, v)
			}

			err := gitCloneWorkspaceWithPolicy(os.Getuid(), os.Getgid(), agentHome, false, initenv.Policy{})
			require.Error(t, err, "non-shell agent must still fail when git clone fails")

			// Failed clone attempt must be cleaned up.
			_, statErr := os.Stat(filepath.Join(workspace, ".git"))
			assert.True(t, os.IsNotExist(statErr), ".git must be cleaned up on non-shell clone failure")
			assert.Empty(t, getGitCloneDegradedNote())
		})
	}
}

func TestGitCloneWorkspace_ShellHarness_NetworkErrorStillFails(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("runs as root; privilege-drop path differs")
	}

	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	agentHome := filepath.Join(root, "home")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(agentHome, 0o755))

	fakeGit := makeFakeFetchFailGit(t, root, realGit, "fatal: unable to access 'https://github.com/org/repo.git/': Could not resolve host: github.com\n")
	origResolve := resolveGitForInit
	resolveGitForInit = func(string) (string, error) { return fakeGit, nil }
	t.Cleanup(func() {
		resolveGitForInit = origResolve
		setGitCloneDegradedNote("")
	})

	t.Setenv("SCION_HARNESS", state.ShellHarnessName)
	t.Setenv(state.HarnessReadyEnv, `{"strategy":"idle"}`)
	t.Setenv("SCION_GIT_CLONE_URL", "https://github.com/org/repo.git")
	t.Setenv("SCION_WORKSPACE_PATH", workspace)
	t.Setenv("SCION_GIT_BRANCH", "main")
	t.Setenv("SCION_GIT_DEPTH", "1")
	t.Setenv("SCION_AGENT_BRANCH", "")
	t.Setenv("SCION_AGENT_NAME", "exec-box")
	t.Setenv("GITHUB_TOKEN", "")

	err = gitCloneWorkspaceWithPolicy(os.Getuid(), os.Getgid(), agentHome, false, initenv.Policy{})
	require.Error(t, err, "network error should not be treated as a credential failure")
	assert.Empty(t, getGitCloneDegradedNote())
}
