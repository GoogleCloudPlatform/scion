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
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
)

func setupCredentialHelperEnv(t *testing.T, hubURL, tokenPath, primaryRemote, primaryToken string) {
	t.Helper()
	t.Setenv("SCION_GITHUB_APP_ENABLED", "true")
	t.Setenv("SCION_GITHUB_TOKEN_PATH", tokenPath)
	t.Setenv(api.EnvGitTokenRemote, primaryRemote)
	t.Setenv("GITHUB_TOKEN", primaryToken)
	t.Setenv("SCION_HUB_URL", hubURL)
	t.Setenv("SCION_HUB_ENDPOINT", hubURL)
	t.Setenv("SCION_AGENT_ID", "agent-123")
	t.Setenv("SCION_AUTH_TOKEN", "agent-jwt-token")
}

func writeValidPrimaryTokenFile(t *testing.T, tokenPath, token string) {
	t.Helper()
	if err := hub.WriteGitHubTokenFile(tokenPath, token, 0, 0); err != nil {
		t.Fatalf("WriteGitHubTokenFile: %v", err)
	}
	if err := hub.WriteGitHubTokenExpiry(tokenPath, time.Now().Add(time.Hour), 0, 0); err != nil {
		t.Fatalf("WriteGitHubTokenExpiry: %v", err)
	}
}

func listDirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestCredentialHelper_PrimaryPathByteIdentical(t *testing.T) {
	var hubHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "github-token")
	writeValidPrimaryTokenFile(t, tokenPath, "ghs_primary_token")
	setupCredentialHelperEnv(t, srv.URL, tokenPath, "https://github.com/acme/app.git", "ghs_env_token")

	cases := []struct {
		name  string
		stdin string
	}{
		{
			name:  "empty stdin",
			stdin: "",
		},
		{
			name:  "no path field",
			stdin: "protocol=https\nhost=github.com\n\n",
		},
		{
			name:  "exact primary repo",
			stdin: "protocol=https\nhost=github.com\npath=acme/app\n\n",
		},
		{
			name:  "primary repo with .git suffix",
			stdin: "protocol=https\nhost=github.com\npath=acme/app.git\n\n",
		},
		{
			name:  "primary repo mixed case and .GIT",
			stdin: "protocol=https\nhost=github.com\npath=Acme/App.GIT\n\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			runCredentialHelperIO(strings.NewReader(tc.stdin), &out)
			want := "username=oauth2\npassword=ghs_primary_token\n"
			if out.String() != want {
				t.Fatalf("stdout = %q, want %q", out.String(), want)
			}
		})
	}
	if got := hubHits.Load(); got != 0 {
		t.Fatalf("expected 0 hub calls on primary path, got %d", got)
	}
}

func TestCredentialHelper_GitHubAppDisabledUsesEnvToken(t *testing.T) {
	t.Setenv("SCION_GITHUB_APP_ENABLED", "false")
	t.Setenv("GITHUB_TOKEN", "ghp_fallback_pat")

	var out bytes.Buffer
	runCredentialHelperIO(strings.NewReader("protocol=https\nhost=github.com\npath=acme/shared-lib.git\n\n"), &out)
	want := "username=oauth2\npassword=ghp_fallback_pat\n"
	if out.String() != want {
		t.Fatalf("stdout = %q, want %q", out.String(), want)
	}
}

func TestCredentialHelper_ExtraRepoGetsExtraToken_NothingWrittenToDiskOrEnv(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/agents/agent-123/refresh-token" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_extra_read_only_token",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"purpose":    "extra_read",
			"repos":      []string{"acme/shared-lib"},
		})
	}))
	defer srv.Close()

	// Point tokenPath inside an empty directory (no primary token file exists)
	// and verify zero files are created anywhere on disk.
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "github-token")
	setupCredentialHelperEnv(t, srv.URL, tokenPath, "https://github.com/acme/app.git", "ghs_env_primary")

	var out bytes.Buffer
	runCredentialHelperIO(strings.NewReader("protocol=https\nhost=github.com\npath=Acme/Shared-Lib.GIT\n\n"), &out)

	want := "username=oauth2\npassword=ghs_extra_read_only_token\n"
	if out.String() != want {
		t.Fatalf("stdout = %q, want %q", out.String(), want)
	}

	// Verify request payload stripped .GIT and sent extra_read scope.
	scope, ok := gotBody["scope"].(map[string]any)
	if !ok {
		t.Fatalf("expected scope object in request body, got %#v", gotBody)
	}
	if scope["purpose"] != "extra_read" {
		t.Fatalf("scope.purpose = %v, want extra_read", scope["purpose"])
	}
	if scope["repo"] != "Acme/Shared-Lib" {
		t.Fatalf("scope.repo = %v, want Acme/Shared-Lib", scope["repo"])
	}

	// Assert nothing was written to disk.
	if entries := listDirEntries(t, dir); len(entries) != 0 {
		t.Fatalf("expected no files written to %s, found %v", dir, entries)
	}
	// Assert GITHUB_TOKEN env var was NOT overwritten with the extra-read token.
	if got := os.Getenv("GITHUB_TOKEN"); got != "ghs_env_primary" {
		t.Fatalf("GITHUB_TOKEN was mutated to %q, want ghs_env_primary", got)
	}
}

func TestCredentialHelper_OldHubNoPurposeFallsBack(t *testing.T) {
	// Compatibility test: old hub ignores the scope request body and returns the
	// primary token without a "purpose" field. The new helper must discard it
	// and fall back to the primary token path.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_old_hub_primary_ignored_body",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "github-token")
	writeValidPrimaryTokenFile(t, tokenPath, "ghs_cached_primary")
	setupCredentialHelperEnv(t, srv.URL, tokenPath, "https://github.com/acme/app.git", "ghs_env_primary")

	var out bytes.Buffer
	runCredentialHelperIO(strings.NewReader("protocol=https\nhost=github.com\npath=acme/shared-lib.git\n\n"), &out)

	want := "username=oauth2\npassword=ghs_cached_primary\n"
	if out.String() != want {
		t.Fatalf("stdout = %q, want %q (must discard old-hub response lacking purpose)", out.String(), want)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 extra-read hub call, got %d", calls.Load())
	}
}

func TestCredentialHelper_404AndUnknownRepoFallBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not_extra_repo"})
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "github-token")
	writeValidPrimaryTokenFile(t, tokenPath, "ghs_cached_primary")
	setupCredentialHelperEnv(t, srv.URL, tokenPath, "https://github.com/acme/app.git", "ghs_env_primary")

	for _, path := range []string{"acme/unknown-repo.git", "otherorg/private-repo"} {
		t.Run(path, func(t *testing.T) {
			var out bytes.Buffer
			runCredentialHelperIO(strings.NewReader("protocol=https\nhost=github.com\npath="+path+"\n\n"), &out)
			want := "username=oauth2\npassword=ghs_cached_primary\n"
			if out.String() != want {
				t.Fatalf("stdout = %q, want %q", out.String(), want)
			}
		})
	}
}

func TestCredentialHelper_MismatchedHostSkipsExtraRead(t *testing.T) {
	var hubHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "github-token")
	writeValidPrimaryTokenFile(t, tokenPath, "ghs_cached_primary")
	setupCredentialHelperEnv(t, srv.URL, tokenPath, "https://github.com/acme/app.git", "ghs_env_primary")

	for _, tc := range []struct {
		name  string
		stdin string
	}{
		{
			name:  "different host",
			stdin: "protocol=https\nhost=evil.example\npath=acme/shared-lib\n\n",
		},
		{
			name:  "empty host",
			stdin: "protocol=https\npath=acme/shared-lib\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			runCredentialHelperIO(strings.NewReader(tc.stdin), &out)
			want := "username=oauth2\npassword=ghs_cached_primary\n"
			if out.String() != want {
				t.Fatalf("stdout = %q, want %q", out.String(), want)
			}
		})
	}
	if got := hubHits.Load(); got != 0 {
		t.Fatalf("expected 0 hub calls for non-primary host, got %d", got)
	}
}

func TestCredentialHelper_StoreAndEraseAreNoOps(t *testing.T) {
	var hubHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "github-token")
	writeValidPrimaryTokenFile(t, tokenPath, "ghs_cached_primary")
	setupCredentialHelperEnv(t, srv.URL, tokenPath, "https://github.com/acme/app.git", "ghs_env_primary")

	for _, action := range []string{"store", "erase"} {
		t.Run(action, func(t *testing.T) {
			var out bytes.Buffer
			credentialHelperCmd.SetIn(strings.NewReader("protocol=https\nhost=github.com\npath=acme/shared-lib.git\n\n"))
			credentialHelperCmd.SetOut(&out)
			t.Cleanup(func() {
				credentialHelperCmd.SetIn(nil)
				credentialHelperCmd.SetOut(nil)
			})
			credentialHelperCmd.Run(credentialHelperCmd, []string{action})
			if out.Len() != 0 {
				t.Fatalf("expected empty stdout for %q, got %q", action, out.String())
			}
		})
	}
	if got := hubHits.Load(); got != 0 {
		t.Fatalf("expected 0 hub calls for store/erase, got %d", got)
	}
}

func TestCredentialHelper_PrimaryRefreshSendsEmptyBody(t *testing.T) {
	// Proves that the unchanged primary RefreshGitHubToken client call sends an
	// empty body (matching an older sciontool talking to a new Hub). The Hub's
	// M3.1 tests cover the server-side guarantee that a bodyless refresh-token
	// request returns the primary token byte-identically.
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_primary_from_new_hub",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	t.Setenv("SCION_HUB_URL", srv.URL)
	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	t.Setenv("SCION_AGENT_ID", "agent-123")
	t.Setenv("SCION_AUTH_TOKEN", "agent-jwt-token")

	client := hub.NewClient()
	tok, _, err := client.RefreshGitHubToken(t.Context())
	if err != nil {
		t.Fatalf("RefreshGitHubToken: %v", err)
	}
	if tok != "ghs_primary_from_new_hub" {
		t.Fatalf("token = %q, want ghs_primary_from_new_hub", tok)
	}
	if len(gotBody) != 0 {
		t.Fatalf("expected empty body for primary RefreshGitHubToken, got %q", string(gotBody))
	}
}

func TestParseCredentialOwnerRepo(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"/", ""},
		{"onlyowner", ""},
		{"acme/shared-lib", "acme/shared-lib"},
		{"acme/shared-lib.git", "acme/shared-lib"},
		{"/acme/shared-lib.git", "acme/shared-lib"},
		{"Acme/Shared-Lib.GIT", "Acme/Shared-Lib"},
		{"acme/shared-lib.git/", "acme/shared-lib"},
		{"acme/a/b", ""},
		{"acme/.git", "acme/.git"},
	}
	for _, tc := range cases {
		if got := parseCredentialOwnerRepo(tc.in); got != tc.want {
			t.Errorf("parseCredentialOwnerRepo(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestInit_UseHttpPathInAgentHomeNotRepoConfig(t *testing.T) {
	t.Setenv(api.EnvGitTokenRemote, "https://github.com/acme/app.git")
	t.Setenv("SCION_GITHUB_APP_ENABLED", "true")

	// 1. Clone-workspace reconcile path writes credential.<scope>.useHttpPath = true
	// into the agent-home .gitconfig.
	cloneHome := t.TempDir()
	cloneGitconfig := filepath.Join(cloneHome, ".gitconfig")
	if err := reconcileCloneCredentialHelper(cloneGitconfig, func(*exec.Cmd) {}, true); err != nil {
		t.Fatalf("reconcileCloneCredentialHelper: %v", err)
	}
	if got := gitConfigGet(t, cloneGitconfig, "credential.https://github.com.helper"); got != "!sciontool credential-helper" {
		t.Fatalf("reconcile helper = %q, want !sciontool credential-helper", got)
	}
	if got := gitConfigGet(t, cloneGitconfig, "credential.https://github.com.useHttpPath"); got != "true" {
		t.Fatalf("reconcile useHttpPath = %q, want true", got)
	}

	// 2. Shared-workspace init path (configureSharedWorkspaceGit) also writes
	// credential.<scope>.useHttpPath = true into the agent-home .gitconfig.
	sharedHome := t.TempDir()
	if err := configureSharedWorkspaceGit(sharedHome, 0, 0, false); err != nil {
		t.Fatalf("configureSharedWorkspaceGit: %v", err)
	}
	sharedGitconfig := filepath.Join(sharedHome, ".gitconfig")
	if got := gitConfigGet(t, sharedGitconfig, "credential.https://github.com.helper"); got != "!sciontool credential-helper" {
		t.Fatalf("shared-workspace helper = %q, want !sciontool credential-helper", got)
	}
	if got := gitConfigGet(t, sharedGitconfig, "credential.https://github.com.useHttpPath"); got != "true" {
		t.Fatalf("shared-workspace useHttpPath = %q, want true", got)
	}

	// 3. Invariant: useHttpPath lives in the agent-home .gitconfig (which is
	// never passed through util.RedactGitConfigSecrets) and NOT in the
	// repository's .git/config (where RedactGitConfigSecrets strips credential.*).
	repoDir := t.TempDir()
	initCmd := exec.Command("git", "init", repoDir)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	repoCfgPath := filepath.Join(repoDir, ".git", "config")
	repoOnlyCmd := exec.Command("git", "config", "--file", repoCfgPath, "--get", "credential.https://github.com.useHttpPath")
	if out, err := repoOnlyCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected repo .git/config to NOT contain credential.https://github.com.useHttpPath, got %q", strings.TrimSpace(string(out)))
	}

	checkCmd := exec.Command("git", "-C", repoDir, "config", "--get", "credential.https://github.com.useHttpPath")
	checkCmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+sharedGitconfig, "GIT_CONFIG_NOSYSTEM=1")
	out, err := checkCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git config --get credential.https://github.com.useHttpPath failed: %v: %s", err, out)
	}
	if strings.TrimSpace(string(out)) != "true" {
		t.Fatalf("effective credential.https://github.com.useHttpPath = %q, want true", strings.TrimSpace(string(out)))
	}
}

func TestInit_ReconcileRemovesStaleUseHttpPath(t *testing.T) {
	t.Setenv(api.EnvGitTokenRemote, "https://github.com/acme/app.git")
	t.Setenv("SCION_GITHUB_APP_ENABLED", "true")

	home := t.TempDir()
	gitconfig := filepath.Join(home, ".gitconfig")
	if err := reconcileCloneCredentialHelper(gitconfig, func(*exec.Cmd) {}, true); err != nil {
		t.Fatalf("reconcileCloneCredentialHelper(offer=true): %v", err)
	}
	if got := gitConfigGet(t, gitconfig, "credential.https://github.com.useHttpPath"); got != "true" {
		t.Fatalf("useHttpPath before removal = %q, want true", got)
	}

	// Reconciling with offerToken=false removes both our helper and its stale useHttpPath.
	if err := reconcileCloneCredentialHelper(gitconfig, func(*exec.Cmd) {}, false); err != nil {
		t.Fatalf("reconcileCloneCredentialHelper(offer=false): %v", err)
	}
	if got := gitConfigGet(t, gitconfig, "credential.https://github.com.helper"); got != "" {
		t.Fatalf("helper after removal = %q, want empty", got)
	}
	if got := gitConfigGet(t, gitconfig, "credential.https://github.com.useHttpPath"); got != "" {
		t.Fatalf("useHttpPath after removal = %q, want empty", got)
	}
}
