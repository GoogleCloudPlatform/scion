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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func clearGitIdentityEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"GIT_AUTHOR_NAME",
		"GIT_AUTHOR_EMAIL",
		"GIT_COMMITTER_NAME",
		"GIT_COMMITTER_EMAIL",
	} {
		t.Setenv(k, "")
	}
}

func TestConfigureGitIdentity_DefaultNeutralNoAgentSlug(t *testing.T) {
	clearGitIdentityEnv(t)
	t.Setenv("SCION_AGENT_NAME", "secret-agent-slug")

	agentHome := t.TempDir()
	if err := configureGitIdentity(agentHome, 0, 0, false); err != nil {
		t.Fatalf("configureGitIdentity: %v", err)
	}

	gitconfigPath := filepath.Join(agentHome, ".gitconfig")
	if got := gitConfigGet(t, gitconfigPath, "user.name"); got != DefaultGitUserName {
		t.Errorf("user.name = %q, want %q", got, DefaultGitUserName)
	}
	if got := gitConfigGet(t, gitconfigPath, "user.email"); got != DefaultGitUserEmail {
		t.Errorf("user.email = %q, want %q", got, DefaultGitUserEmail)
	}
}

func TestConfigureGitIdentity_PreservesExistingGitconfig(t *testing.T) {
	clearGitIdentityEnv(t)

	t.Run("preserves_both_fields", func(t *testing.T) {
		agentHome := t.TempDir()
		gitconfigPath := filepath.Join(agentHome, ".gitconfig")
		content := "[user]\n\tname = Custom Template Name\n\temail = custom@example.com\n"
		if err := os.WriteFile(gitconfigPath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := configureGitIdentity(agentHome, 0, 0, false); err != nil {
			t.Fatalf("configureGitIdentity: %v", err)
		}
		if got := gitConfigGet(t, gitconfigPath, "user.name"); got != "Custom Template Name" {
			t.Errorf("user.name = %q, want %q", got, "Custom Template Name")
		}
		if got := gitConfigGet(t, gitconfigPath, "user.email"); got != "custom@example.com" {
			t.Errorf("user.email = %q, want %q", got, "custom@example.com")
		}
	})

	t.Run("fills_only_missing_field", func(t *testing.T) {
		agentHome := t.TempDir()
		gitconfigPath := filepath.Join(agentHome, ".gitconfig")
		if err := os.WriteFile(gitconfigPath, []byte("[user]\n\tname = Only Name\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := configureGitIdentity(agentHome, 0, 0, false); err != nil {
			t.Fatalf("configureGitIdentity: %v", err)
		}
		if got := gitConfigGet(t, gitconfigPath, "user.name"); got != "Only Name" {
			t.Errorf("user.name = %q, want %q", got, "Only Name")
		}
		if got := gitConfigGet(t, gitconfigPath, "user.email"); got != DefaultGitUserEmail {
			t.Errorf("user.email = %q, want %q", got, DefaultGitUserEmail)
		}
	})
}

func TestConfigureGitIdentity_RespectsEnvOverrides(t *testing.T) {
	t.Run("both_env_set_skips_writing_gitconfig", func(t *testing.T) {
		clearGitIdentityEnv(t)
		t.Setenv("GIT_AUTHOR_NAME", "Alice")
		t.Setenv("GIT_AUTHOR_EMAIL", "alice@example.com")

		agentHome := t.TempDir()
		if err := configureGitIdentity(agentHome, 0, 0, false); err != nil {
			t.Fatalf("configureGitIdentity: %v", err)
		}
		if _, err := os.Stat(filepath.Join(agentHome, ".gitconfig")); !os.IsNotExist(err) {
			t.Errorf("expected .gitconfig not to be created when both name and email env vars are set")
		}
	})

	t.Run("committer_name_env_skips_user_name_only", func(t *testing.T) {
		clearGitIdentityEnv(t)
		t.Setenv("GIT_COMMITTER_NAME", "Committer Bot")

		agentHome := t.TempDir()
		if err := configureGitIdentity(agentHome, 0, 0, false); err != nil {
			t.Fatalf("configureGitIdentity: %v", err)
		}
		gitconfigPath := filepath.Join(agentHome, ".gitconfig")
		if got := gitConfigGet(t, gitconfigPath, "user.name"); got != "" {
			t.Errorf("user.name = %q, want empty (skipped via GIT_COMMITTER_NAME)", got)
		}
		if got := gitConfigGet(t, gitconfigPath, "user.email"); got != DefaultGitUserEmail {
			t.Errorf("user.email = %q, want %q", got, DefaultGitUserEmail)
		}
	})

	t.Run("committer_email_env_skips_user_email_only", func(t *testing.T) {
		clearGitIdentityEnv(t)
		t.Setenv("GIT_COMMITTER_EMAIL", "committer@example.com")

		agentHome := t.TempDir()
		if err := configureGitIdentity(agentHome, 0, 0, false); err != nil {
			t.Fatalf("configureGitIdentity: %v", err)
		}
		gitconfigPath := filepath.Join(agentHome, ".gitconfig")
		if got := gitConfigGet(t, gitconfigPath, "user.name"); got != DefaultGitUserName {
			t.Errorf("user.name = %q, want %q", got, DefaultGitUserName)
		}
		if got := gitConfigGet(t, gitconfigPath, "user.email"); got != "" {
			t.Errorf("user.email = %q, want empty (skipped via GIT_COMMITTER_EMAIL)", got)
		}
	})
}

func TestConfigureGitIdentity_RequirePrivilegeDropRefusesWithoutUIDGID(t *testing.T) {
	clearGitIdentityEnv(t)
	agentHome := t.TempDir()
	err := configureGitIdentity(agentHome, 0, 0, true)
	if !errors.Is(err, errGitIdentityPrivilegeDropRequired) {
		t.Errorf("err = %v, want %v", err, errGitIdentityPrivilegeDropRequired)
	}
}

func TestConfigureGitIdentity_SkipsNonRegularGitconfig(t *testing.T) {
	clearGitIdentityEnv(t)
	agentHome := t.TempDir()
	if err := os.Mkdir(filepath.Join(agentHome, ".gitconfig"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := configureGitIdentity(agentHome, 0, 0, false); err != nil {
		t.Fatalf("configureGitIdentity on directory .gitconfig: %v", err)
	}
}

func TestFormatEnvFileLines_PreservesGitIdentityVars(t *testing.T) {
	environ := []string{
		"SCION_AGENT_NAME=demo",
		"GIT_AUTHOR_NAME=Alice Example",
		"GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=Scion Agent",
		"GIT_COMMITTER_EMAIL=agent@scion.dev",
		"UNRELATED_VAR=ignored",
	}
	lines := formatEnvFileLines(environ)
	want := []string{
		"export GIT_AUTHOR_NAME='Alice Example'",
		"export GIT_AUTHOR_EMAIL='alice@example.com'",
		"export GIT_COMMITTER_NAME='Scion Agent'",
		"export GIT_COMMITTER_EMAIL='agent@scion.dev'",
	}
	for _, w := range want {
		if !slices.Contains(lines, w) {
			t.Errorf("formatEnvFileLines missing %q; got %v", w, lines)
		}
	}
	if slices.Contains(lines, "export UNRELATED_VAR='ignored'") {
		t.Errorf("formatEnvFileLines unexpectedly included UNRELATED_VAR")
	}
}
