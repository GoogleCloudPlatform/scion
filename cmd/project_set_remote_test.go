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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSetRemoteProjects struct {
	hubclient.ProjectService
	calls []*hubclient.UpdateProjectGitRemoteRequest
	resp  *hubclient.UpdateProjectGitRemoteResponse
}

func (f *fakeSetRemoteProjects) UpdateGitRemote(_ context.Context, _ string, req *hubclient.UpdateProjectGitRemoteRequest) (*hubclient.UpdateProjectGitRemoteResponse, error) {
	cp := *req
	f.calls = append(f.calls, &cp)
	out := *f.resp
	out.Applied = !req.DryRun
	return &out, nil
}

func sampleSetRemoteResponse() *hubclient.UpdateProjectGitRemoteResponse {
	prevID := int64(77)
	return &hubclient.UpdateProjectGitRemoteResponse{
		ChangeKind: "provider_changed",
		Previous: hubclient.RemoteSnapshot{
			GitRemote:     "github.com/acme/widgets",
			CloneURL:      "https://github.com/acme/widgets.git",
			DefaultBranch: "main",
			Provider:      "github",
			Transport:     "https",
		},
		Next: hubclient.RemoteSnapshot{
			GitRemote:     "gitlab.com/acme/widgets",
			CloneURL:      "https://gitlab.com/acme/widgets.git",
			DefaultBranch: "main",
			Provider:      "gitlab",
			Transport:     "https",
		},
		GitHubApp: hubclient.GitHubAppRemoteImpact{
			PreviouslyAssociated:   true,
			PreviousInstallationID: &prevID,
			WillUnbind:             true,
			ExtraReposCleared:      []string{"acme/shared"},
			ActiveTriggerCount:     2,
		},
		SCM: hubclient.SCMRemoteImpact{
			Provider:           "gitlab",
			Transport:          "https",
			MatchingSecretKeys: []string{},
			ExpectedSecretKeys: []string{"GL_ACME__WIDGETS", "GL_ACME", "GITLAB_TOKEN"},
		},
		Agents: hubclient.AgentRemoteImpact{
			Total:             2,
			Running:           1,
			MatchingOldRemote: 2,
			Reconciled:        2,
		},
		Workspace: hubclient.WorkspaceRemoteImpact{
			SharingMode:       "worktree-per-agent",
			ProjectType:       "linked",
			LocalCheckoutPath: "/home/dev/widgets",
			Warnings:          []string{"Workstation-linked worktree checkout must update its local origin remote"},
		},
	}
}

func TestRunProjectSetRemote_DryRunHumanAndJSON(t *testing.T) {
	t.Run("human dry-run", func(t *testing.T) {
		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote: "https://gitlab.com/acme/widgets.git",
			dryRun:    true,
		}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
		require.NoError(t, err)
		require.Len(t, fake.calls, 1)
		assert.True(t, fake.calls[0].DryRun)
		assert.Contains(t, out.String(), "Dry-run preview (change: provider_changed)")
		assert.Contains(t, out.String(), "unbinding installation #77")
		assert.Contains(t, out.String(), "Extra repos cleared: acme/shared")
	})

	t.Run("json dry-run", func(t *testing.T) {
		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote:  "https://gitlab.com/acme/widgets.git",
			dryRun:     true,
			jsonOutput: true,
		}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
		require.NoError(t, err)
		var decoded hubclient.UpdateProjectGitRemoteResponse
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.False(t, decoded.Applied)
		assert.Equal(t, "provider_changed", decoded.ChangeKind)
	})
}

func TestRunProjectSetRemote_InteractiveConfirmAndAbort(t *testing.T) {
	t.Run("confirmed applies after dry-run preview", func(t *testing.T) {
		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote:   "https://gitlab.com/acme/widgets.git",
			interactive: true,
		}, setRemoteIO{
			in:      strings.NewReader("y\n"),
			out:     &out,
			errOut:  &errOut,
			confirm: func(p string) (bool, error) { return promptSetRemoteConfirm(strings.NewReader("y\n"), &errOut, p) },
		})
		require.NoError(t, err)
		require.Len(t, fake.calls, 2)
		assert.True(t, fake.calls[0].DryRun)
		assert.False(t, fake.calls[1].DryRun)
		assert.Contains(t, out.String(), "Git remote updated")
		assert.Contains(t, out.String(), "Next steps:")
		assert.Contains(t, out.String(), "git remote set-url origin https://gitlab.com/acme/widgets.git")
		assert.Contains(t, out.String(), "scion hub secret set GITLAB_TOKEN")
	})

	t.Run("declined aborts after dry-run", func(t *testing.T) {
		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote:   "https://gitlab.com/acme/widgets.git",
			interactive: true,
		}, setRemoteIO{
			in:      strings.NewReader("n\n"),
			out:     &out,
			errOut:  &errOut,
			confirm: func(p string) (bool, error) { return promptSetRemoteConfirm(strings.NewReader("n\n"), &errOut, p) },
		})
		require.NoError(t, err)
		require.Len(t, fake.calls, 1)
		assert.True(t, fake.calls[0].DryRun)
		assert.Contains(t, out.String(), "Aborted.")
	})
}

func TestRunProjectSetRemote_NonInteractiveRequiresYes(t *testing.T) {
	fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
	var out, errOut bytes.Buffer
	err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
		gitRemote:   "https://gitlab.com/acme/widgets.git",
		interactive: false,
		yes:         false,
	}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--yes")
	assert.Empty(t, fake.calls)
}

func TestRunProjectSetRemote_YesWithFlags(t *testing.T) {
	fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
	var out, errOut bytes.Buffer
	err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
		gitRemote:            "https://gitlab.com/acme/widgets.git",
		defaultBranch:        "develop",
		defaultBranchSet:     true,
		noReconcileAgents:    true,
		githubInstallationID: 123,
		githubInstallSet:     true,
		yes:                  true,
	}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
	require.NoError(t, err)
	require.Len(t, fake.calls, 1)
	req := fake.calls[0]
	assert.False(t, req.DryRun)
	require.NotNil(t, req.DefaultBranch)
	assert.Equal(t, "develop", *req.DefaultBranch)
	require.NotNil(t, req.ReconcileAgents)
	assert.False(t, *req.ReconcileAgents)
	require.NotNil(t, req.GitHubInstallationID)
	assert.Equal(t, int64(123), *req.GitHubInstallationID)
}

func TestProjectSetRemote_ModeAndPlatformGates(t *testing.T) {
	assert.False(t, agentAllowed["project.set-remote"], "project.set-remote must NOT be in agentAllowed")
	assert.True(t, windowsAllowed["project.set-remote"], "project.set-remote must be in windowsAllowed")
}

func initTempGitRepoForSetRemote(t *testing.T, originURL string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}
	runGit("init")
	if originURL != "" {
		runGit("remote", "add", "origin", originURL)
	}
	return dir
}

func getGitOriginURLForSetRemote(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "remote", "get-url", "origin")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git remote get-url origin failed: %s", string(out))
	return strings.TrimSpace(string(out))
}

func TestRunProjectSetRemote_UpdateLocal_HappyPath(t *testing.T) {
	t.Run("matches via .scion/settings.yaml hub.project_id and updates origin", func(t *testing.T) {
		repoDir := initTempGitRepoForSetRemote(t, "https://github.com/acme/widgets.git")
		scionDir := filepath.Join(repoDir, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(scionDir, "settings.yaml"),
			[]byte("schema_version: \"1\"\nhub:\n  project_id: proj-1\n"),
			0o644,
		))

		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote:   "https://gitlab.com/acme/widgets.git",
			updateLocal: true,
			localDir:    repoDir,
			yes:         true,
		}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
		require.NoError(t, err)
		assert.Equal(t, "https://gitlab.com/acme/widgets.git", getGitOriginURLForSetRemote(t, repoDir))
		assert.Contains(t, out.String(), "Local checkout updated:")
		assert.NotContains(t, out.String(), "Update local checkout")
	})

	t.Run("matches via .scion/project-id and keeps json output clean", func(t *testing.T) {
		repoDir := initTempGitRepoForSetRemote(t, "https://github.com/acme/widgets.git")
		scionDir := filepath.Join(repoDir, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte("proj-1\n"), 0o644))

		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote:   "https://gitlab.com/acme/widgets.git",
			updateLocal: true,
			localDir:    repoDir,
			yes:         true,
			jsonOutput:  true,
		}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
		require.NoError(t, err)
		assert.Equal(t, "https://gitlab.com/acme/widgets.git", getGitOriginURLForSetRemote(t, repoDir))

		var decoded hubclient.UpdateProjectGitRemoteResponse
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.True(t, decoded.Applied)
		assert.Equal(t, "https://gitlab.com/acme/widgets.git", decoded.Next.CloneURL)
	})
}

func TestRunProjectSetRemote_UpdateLocal_RefusesMismatchedProject(t *testing.T) {
	t.Run("mismatched hub.project_id leaves origin unchanged", func(t *testing.T) {
		repoDir := initTempGitRepoForSetRemote(t, "https://github.com/acme/widgets.git")
		scionDir := filepath.Join(repoDir, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(scionDir, "settings.yaml"),
			[]byte("schema_version: \"1\"\nhub:\n  project_id: proj-other\n"),
			0o644,
		))

		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote:   "https://gitlab.com/acme/widgets.git",
			updateLocal: true,
			localDir:    repoDir,
			yes:         true,
		}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hub git remote was updated")
		assert.Contains(t, err.Error(), "proj-other")
		assert.Contains(t, err.Error(), "git remote set-url origin https://gitlab.com/acme/widgets.git")
		assert.Equal(t, "https://github.com/acme/widgets.git", getGitOriginURLForSetRemote(t, repoDir))
	})

	t.Run("mismatched remote and no local id leaves origin unchanged", func(t *testing.T) {
		repoDir := initTempGitRepoForSetRemote(t, "https://github.com/other/unrelated.git")
		scionDir := filepath.Join(repoDir, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0o755))

		fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
		var out, errOut bytes.Buffer
		err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
			gitRemote:   "https://gitlab.com/acme/widgets.git",
			updateLocal: true,
			localDir:    repoDir,
			yes:         true,
		}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hub git remote was updated")
		assert.Contains(t, err.Error(), "git remote set-url origin https://gitlab.com/acme/widgets.git")
		assert.Equal(t, "https://github.com/other/unrelated.git", getGitOriginURLForSetRemote(t, repoDir))
	})
}

func TestRunProjectSetRemote_UpdateLocal_RefusesNonGitDir(t *testing.T) {
	nonGitDir := t.TempDir()
	fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
	var out, errOut bytes.Buffer
	err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
		gitRemote:   "https://gitlab.com/acme/widgets.git",
		updateLocal: true,
		localDir:    nonGitDir,
		yes:         true,
	}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not inside a git repository")
	assert.Contains(t, err.Error(), "hub git remote was updated")
	assert.Contains(t, err.Error(), "git remote set-url origin https://gitlab.com/acme/widgets.git")
}

func TestRunProjectSetRemote_DryRunWithUpdateLocal_DoesNotMutate(t *testing.T) {
	repoDir := initTempGitRepoForSetRemote(t, "https://github.com/acme/widgets.git")
	scionDir := filepath.Join(repoDir, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte("proj-1\n"), 0o644))

	fake := &fakeSetRemoteProjects{resp: sampleSetRemoteResponse()}
	var out, errOut bytes.Buffer
	err := runProjectSetRemote(context.Background(), fake, "proj-1", setRemoteOptions{
		gitRemote:   "https://gitlab.com/acme/widgets.git",
		dryRun:      true,
		updateLocal: true,
		localDir:    repoDir,
	}, setRemoteIO{in: strings.NewReader(""), out: &out, errOut: &errOut})
	require.NoError(t, err)
	require.Len(t, fake.calls, 1)
	assert.True(t, fake.calls[0].DryRun)
	assert.Contains(t, out.String(), "Local checkout (--update-local): matched")
	assert.Contains(t, out.String(), "will run 'git remote set-url origin https://gitlab.com/acme/widgets.git' on apply")
	assert.Equal(t, "https://github.com/acme/widgets.git", getGitOriginURLForSetRemote(t, repoDir))
}
