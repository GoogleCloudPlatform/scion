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

package commands

import (
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
)

func TestReconcileCloneCredentialHelper_VersionSkewCases(t *testing.T) {
	const existingUnscoped = "!existing-working-helper"
	const staleScopedHost = "https://stale.example"
	const targetScope = "https://github.com"

	seedGitconfig := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), ".gitconfig")
		writeGitconfig(t, p, [][2]string{
			{"credential.helper", existingUnscoped},
			{"credential." + staleScopedHost + ".helper", provision.GitTokenCredentialHelper},
			{"credential." + staleScopedHost + ".useHttpPath", "true"},
			{"credential.https://own.example.helper", "!agent-own-helper"},
		})
		return p
	}

	t.Run("case1_valid_scoped_remote_modern_broker", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote+","+api.BrokerImageCapNetnsSetup)
		t.Setenv(api.EnvGitTokenRemote, "github.com/org/repo")
		t.Setenv("SCION_GITHUB_APP_ENABLED", "")

		p := seedGitconfig(t)
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, true); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+targetScope+".helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("scoped helper = %q, want %q", got, provision.GitTokenCredentialHelper)
		}
		if got := gitConfigGet(t, p, "credential."+targetScope+".useHttpPath"); got != "true" {
			t.Errorf("useHttpPath = %q, want true", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); len(warns) != 0 {
			t.Errorf("unexpected startup warnings: %v", warns)
		}
	})

	t.Run("case2_capable_broker_no_token_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote)
		t.Setenv(api.EnvGitTokenRemote, "")

		p := seedGitconfig(t)
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, false); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived fail-closed strip: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived fail-closed strip: %q", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case2_intermediate_broker_mismatched_remote_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "github.com/org/repo")

		p := seedGitconfig(t)
		// offerToken == false means clone URL didn't match the remote that WAS provided.
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, false); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived mismatch strip: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived mismatch strip: %q", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case3_older_broker_missing_both_preserves_existing_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "")

		p := seedGitconfig(t)
		if err := reconcileCloneCredentialHelper(p, func(*exec.Cmd) {}, false); err != nil {
			t.Fatalf("reconcileCloneCredentialHelper: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != existingUnscoped {
			t.Errorf("unscoped helper = %q, want preserved %q", got, existingUnscoped)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("existing scoped helper = %q, want preserved %q", got, provision.GitTokenCredentialHelper)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredPreserved) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredPreserved)
		}
	})
}

func TestConfigureSharedWorkspaceGit_VersionSkewCases(t *testing.T) {
	const existingUnscoped = "!existing-shared-helper"
	const staleScopedHost = "https://stale.example"

	seedHome := func(t *testing.T) (string, string) {
		t.Helper()
		home := t.TempDir()
		p := filepath.Join(home, ".gitconfig")
		writeGitconfig(t, p, [][2]string{
			{"credential.helper", existingUnscoped},
			{"credential." + staleScopedHost + ".helper", provision.GitTokenCredentialHelper},
			{"credential." + staleScopedHost + ".useHttpPath", "true"},
			{"credential.https://own.example.helper", "!agent-own-helper"},
		})
		return home, p
	}

	t.Run("case1_valid_scoped_remote", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote)
		t.Setenv(api.EnvGitTokenRemote, "github.com/org/shared")
		t.Setenv("SCION_GITHUB_APP_ENABLED", "")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential.https://github.com.helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("scoped helper = %q, want %q", got, provision.GitTokenCredentialHelper)
		}
		if got := gitConfigGet(t, p, "credential.https://github.com.useHttpPath"); got != "true" {
			t.Errorf("useHttpPath = %q, want true", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); len(warns) != 0 {
			t.Errorf("unexpected startup warnings: %v", warns)
		}
	})

	t.Run("case2_capable_broker_empty_remote_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, api.BrokerImageCapGitTokenRemote)
		t.Setenv(api.EnvGitTokenRemote, "")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential.https://own.example.helper"); got != "!agent-own-helper" {
			t.Errorf("agent own helper = %q, want preserved", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case2_intermediate_broker_invalid_remote_fails_closed_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "github.com")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != "" {
			t.Errorf("unscoped helper survived: %q", got)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != "" {
			t.Errorf("stale scion helper survived: %q", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredCleared) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredCleared)
		}
	})

	t.Run("case3_older_broker_missing_both_preserves_existing_and_warns", func(t *testing.T) {
		resetInitStartupWarnings()
		t.Setenv(api.EnvBrokerCapabilities, "")
		t.Setenv(api.EnvGitTokenRemote, "")
		t.Setenv("SCION_AGENT_NAME", "skew-agent")

		home, p := seedHome(t)
		if err := configureSharedWorkspaceGit(home, 0, 0, false); err != nil {
			t.Fatalf("configureSharedWorkspaceGit: %v", err)
		}
		if got := gitConfigGet(t, p, "credential.helper"); got != existingUnscoped {
			t.Errorf("unscoped helper = %q, want preserved %q", got, existingUnscoped)
		}
		if got := gitConfigGet(t, p, "credential."+staleScopedHost+".helper"); got != provision.GitTokenCredentialHelper {
			t.Errorf("existing scoped helper = %q, want preserved %q", got, provision.GitTokenCredentialHelper)
		}
		if got := gitConfigGet(t, p, "user.name"); got != "Scion Agent (skew-agent)" {
			t.Errorf("user.name = %q, want git identity still configured", got)
		}
		if warns := getInitStartupWarnings(); !slices.Contains(warns, startupWarnGitCredPreserved) {
			t.Errorf("startup warnings = %v, want %q", warns, startupWarnGitCredPreserved)
		}
	})
}
