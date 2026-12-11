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

package substrate

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	scionhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

func setupPrepareSnapshotDirs(t *testing.T) (homeDir, hooksDir, tmpDir, authDir string) {
	t.Helper()
	base := t.TempDir()
	homeDir = filepath.Join(base, "home", "scion")
	hooksDir = filepath.Join(base, "run", "hooks")
	tmpDir = filepath.Join(base, "run", "tmp")
	authDir = filepath.Join(base, "run", "auth")
	memDir := filepath.Join(base, "run", "mem")
	gitSSHDir := filepath.Join(base, "run", "git-ssh")
	sysTmpDir := filepath.Join(base, "tmp")
	credState := filepath.Join(base, "run", "sciontool", "credential-state.json")
	for _, d := range []string{homeDir, hooksDir, tmpDir, authDir, memDir, gitSSHDir, sysTmpDir, filepath.Dir(credState)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	origHome := agentHomeDir
	origHooksHome := enforcedHooksHomePrefix
	origHooksDir := enforcedHooksDir
	origTmpDir := privateRootTmpDir
	origAuthDir := isolatedAuthDir
	origCredState := credentialStatePath
	origMemDir := runtimeMemDir
	origGitSSHDir := runtimeGitSSHDir
	origSysTmpDir := runtimeTmpDir

	agentHomeDir = homeDir
	enforcedHooksHomePrefix = filepath.Join(homeDir, ".scion", "hooks")
	enforcedHooksDir = hooksDir
	privateRootTmpDir = tmpDir
	isolatedAuthDir = authDir
	credentialStatePath = credState
	runtimeMemDir = memDir
	runtimeGitSSHDir = gitSSHDir
	runtimeTmpDir = sysTmpDir

	t.Cleanup(func() {
		agentHomeDir = origHome
		enforcedHooksHomePrefix = origHooksHome
		enforcedHooksDir = origHooksDir
		privateRootTmpDir = origTmpDir
		isolatedAuthDir = origAuthDir
		credentialStatePath = origCredState
		runtimeMemDir = origMemDir
		runtimeGitSSHDir = origGitSSHDir
		runtimeTmpDir = origSysTmpDir
		if sandboxHomeDir != "" {
			log.SetLogPath(filepath.Join(sandboxHomeDir, "agent.log"))
		}
	})
	return homeDir, hooksDir, tmpDir, authDir
}

func doBootstrap(t *testing.T, handler http.Handler, req BootstrapRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	httpReq := httptest.NewRequest(http.MethodPost, "/scion/v1/bootstrap", bytes.NewReader(body))
	httpReq.Header.Set("Authorization", "Bearer bootstrap-nonce")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpReq)
	return rec
}

func doPrepareSnapshot(handler http.Handler, token string) *httptest.ResponseRecorder {
	httpReq := httptest.NewRequest(http.MethodPost, "/scion/v1/prepare-snapshot", nil)
	if token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpReq)
	return rec
}

func getHealthzState(t *testing.T, handler http.Handler) State {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/scion/v1/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", rec.Code)
	}
	var resp HealthzResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	return resp.State
}

func TestPrepareSnapshot_MethodAndAuthGuards(t *testing.T) {
	setupPrepareSnapshotDirs(t)
	srv := NewServer(WithChownOwner(-1, -1))
	h := srv.Handler()

	// Method guard.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/scion/v1/prepare-snapshot", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET prepare-snapshot status = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != http.MethodPost {
		t.Fatalf("Allow header = %q, want POST", got)
	}

	// Before bootstrap: always 401.
	if rec := doPrepareSnapshot(h, "anything"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-bootstrap prepare-snapshot status = %d, want 401", rec.Code)
	}

	// Bootstrap once.
	if rec := doBootstrap(t, h, BootstrapRequest{ControlToken: "tok-1"}); rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Missing / wrong token -> 401.
	if rec := doPrepareSnapshot(h, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want 401", rec.Code)
	}
	if rec := doPrepareSnapshot(h, "wrong-tok"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status = %d, want 401", rec.Code)
	}
}

func TestPrepareSnapshot_QuiescesScrubsRestoresEnvAndAllowsRebootstrap(t *testing.T) {
	homeDir, hooksDir, tmpDir, authDir := setupPrepareSnapshotDirs(t)

	// Pre-existing env var that bootstrap will overwrite and prepare-snapshot
	// must restore to its original value.
	t.Setenv("SCION_PREP_RESTORE_EXISTING", "orig-value")
	// Ensure dynamically set PID-1 env vars (e.g. refreshed GITHUB_TOKEN) start
	// unset before bootstrap, while restoring any host value after the test.
	t.Setenv("GITHUB_TOKEN", "")
	_ = os.Unsetenv("GITHUB_TOKEN")
	t.Setenv("SCION_USAGE_HUB_INGEST", "")
	_ = os.Unsetenv("SCION_USAGE_HUB_INGEST")
	_ = os.Unsetenv("SCION_PREP_ACTOR_A_ONLY")
	t.Cleanup(func() {
		_ = os.Unsetenv("SCION_PREP_ACTOR_A_ONLY")
		_ = os.Unsetenv("SCION_PREP_ACTOR_B_ONLY")
		_ = os.Unsetenv("SCION_TRANSPORT_TOKEN_FILE")
	})

	var initStarts atomic.Int32
	var initCancelled atomic.Bool
	var quiesceCalls atomic.Int32
	initStartedCh := make(chan struct{}, 2)

	srv := NewServer(
		WithChownOwner(-1, -1),
		WithPrepareSnapshotTimeout(5*time.Second),
		WithQuiesceFunc(func(ctx context.Context) error {
			quiesceCalls.Add(1)
			return nil
		}),
		WithContextInitRunner(func(ctx context.Context, argv []string, forwardTermSignal bool) int {
			n := initStarts.Add(1)
			initStartedCh <- struct{}{}
			if n == 1 {
				// Simulate RunInit deriving runtime env vars (including a
				// refreshed GitHub App token and usage-ingest flag absent from
				// BootstrapRequest.Env) during execution.
				_ = os.Setenv("SCION_TRANSPORT_TOKEN_FILE", filepath.Join(homeDir, ".scion", "transport-token"))
				_ = os.Setenv("GITHUB_TOKEN", "ghs_actor_a_refreshed_secret")
				_ = os.Setenv("SCION_USAGE_HUB_INGEST", "1")
				<-ctx.Done()
				initCancelled.Store(true)
				// Return non-zero to prove cancelled gen-1 exit does not poison initFailed.
				return 143
			}
			<-ctx.Done()
			return 0
		}),
	)
	h := srv.Handler()

	// Seed a warm cache file in home that MUST survive prepare-snapshot.
	warmCacheFile := filepath.Join(homeDir, ".cache", "deps.bin")
	if err := os.MkdirAll(filepath.Dir(warmCacheFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(warmCacheFile, []byte("warm-cache"), 0o644); err != nil {
		t.Fatal(err)
	}

	secretPath := filepath.Join(homeDir, ".config", "actor-a-secret.json")
	hookPath := filepath.Join(homeDir, ".scion", "hooks", "pre-start.sh")
	customGHTokenPath := filepath.Join(runtimeTmpDir, "custom-gh-token")
	customGHTokenExpiry := scionhub.GitHubTokenExpiryPath(customGHTokenPath)

	rec := doBootstrap(t, h, BootstrapRequest{
		ControlToken: "tok-actor-a",
		Env: map[string]string{
			"SCION_PREP_RESTORE_EXISTING": "actor-a-override",
			"SCION_PREP_ACTOR_A_ONLY":     "secret-a",
			scionhub.EnvGitHubTokenPath:   customGHTokenPath,
		},
		Files: []BootstrapFile{
			{
				Path:       secretPath,
				Mode:       0o600,
				ContentB64: base64.StdEncoding.EncodeToString([]byte("actor-a-secret")),
			},
			{
				Path:       hookPath,
				Mode:       0o755,
				ContentB64: base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\necho hi\n")),
			},
		},
		StartCmd: "echo actor-a",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap A status = %d, body = %s", rec.Code, rec.Body.String())
	}
	<-initStartedCh

	// Simulate PID 1 holding an isolated in-memory token store for Actor A.
	restoreTokenStore := scionhub.SetRuntimeTokenStoreForTest()
	defer restoreTokenStore()
	if err := scionhub.ConfigureIsolatedTokenStore(scionhub.TokenStoreMemory, ""); err != nil {
		t.Fatalf("ConfigureIsolatedTokenStore: %v", err)
	}
	if err := scionhub.WriteTokenFile("actor-a-mem-token", -1, -1); err != nil {
		t.Fatalf("WriteTokenFile: %v", err)
	}

	// Simulate per-actor runtime artifacts created while Actor A ran, including
	// agent.log, .gitconfig, context.yaml, session-metrics, analytics outbox,
	// telemetry GCP credentials, credential-state.json, /run/scion/mem,
	// /run/scion/git-ssh, and /tmp credential caches & runtime marker files.
	runtimeFiles := []string{
		filepath.Join(homeDir, "agent-info.json"),
		filepath.Join(homeDir, "agent.log"),
		filepath.Join(homeDir, ".gitconfig"),
		filepath.Join(homeDir, "prompt.md"),
		filepath.Join(homeDir, ".scion", "scion-token"),
		filepath.Join(homeDir, ".scion", "transport-token"),
		filepath.Join(homeDir, ".scion", "transport-token.status"),
		filepath.Join(homeDir, ".scion", "telemetry-gcp-credentials.json"),
		filepath.Join(homeDir, ".scion", "context.yaml"),
		filepath.Join(homeDir, ".scion", "session-metrics.json"),
		filepath.Join(homeDir, ".scion", "session-metrics.json.lock"),
		filepath.Join(homeDir, ".scion", "agy-sqlite-state.json"),
		filepath.Join(homeDir, ".scion", "agy-sqlite-wake.sock"),
		filepath.Join(homeDir, ".scion", "trajectory-shipper-wake.sock"),
		filepath.Join(homeDir, ".scion", "muse-turn-usage.json"),
		filepath.Join(homeDir, ".scion", "delegation.sock"),
		filepath.Join(homeDir, ".scion", "init-run.json"),
		filepath.Join(homeDir, ".scion", "analytics-outbox", "event-1.json"),
		filepath.Join(homeDir, ".scion", "analytics-outbox-hub", "event-2.json"),
		filepath.Join(homeDir, ".scion", "trajectory-shipper", "state.json"),
		filepath.Join(homeDir, ".scion", "trajectory-shipper", "tmp", "export-1.jsonl"),
		filepath.Join(homeDir, ".scion", "services", "logs", "sidecar.log"),
		filepath.Join(homeDir, ".scion", "harness", "outputs", "env.json"),
		filepath.Join(homeDir, ".scion", "harness", "outputs", "resolved-auth.json"),
		filepath.Join(homeDir, ".scion", "hooks", "post-start.d", "planted.sh"),
		filepath.Join(homeDir, ".claude.json"),
		filepath.Join(homeDir, ".claude", ".credentials.json"),
		filepath.Join(homeDir, ".claude", "settings.json"),
		filepath.Join(homeDir, ".codex", "auth.json"),
		filepath.Join(homeDir, ".codex", "config.toml"),
		filepath.Join(homeDir, ".copilot", "config.json"),
		filepath.Join(homeDir, ".copilot", "mcp-config.json"),
		filepath.Join(homeDir, ".gemini", "oauth_creds.json"),
		filepath.Join(homeDir, ".gemini", "settings.json"),
		filepath.Join(homeDir, ".gemini", "config", "mcp_config.json"),
		filepath.Join(homeDir, ".gemini", "antigravity-cli", "antigravity-oauth-token"),
		filepath.Join(homeDir, ".grok", "auth.json"),
		filepath.Join(homeDir, ".grok", "config.toml"),
		filepath.Join(homeDir, ".hermes", ".env"),
		filepath.Join(homeDir, ".hermes", "mcp.json"),
		filepath.Join(homeDir, ".pi", "agent", "auth.json"),
		filepath.Join(homeDir, ".pi", "agent", "mcp.json"),
		filepath.Join(homeDir, ".local", "share", "opencode", "auth.json"),
		filepath.Join(homeDir, ".local", "share", "opencode", "opencode.db"),
		filepath.Join(homeDir, ".local", "share", "keyrings", "login.keyring"),
		filepath.Join(homeDir, ".config", "opencode", "opencode.json"),
		filepath.Join(homeDir, ".config", "muse", "settings.json"),
		filepath.Join(homeDir, ".config", "gh", "hosts.yml"),
		filepath.Join(homeDir, ".config", "gcloud", "application_default_credentials.json"),
		filepath.Join(homeDir, ".config", "gcloud", "credentials.db"),
		filepath.Join(homeDir, ".config", "gcloud", "credentials.db-wal"),
		filepath.Join(homeDir, ".config", "gcloud", "access_tokens.db"),
		filepath.Join(homeDir, ".config", "gcloud", "legacy_credentials", "acct@example.com", "singlestore_refresh_token"),
		filepath.Join(tmpDir, "staged-secret"),
		filepath.Join(authDir, "scion-token"),
		filepath.Join(runtimeMemDir, "secret-env"),
		filepath.Join(runtimeGitSSHDir, "id_ed25519"),
		credentialStatePath,
		filepath.Join(runtimeTmpDir, ".scion-jira-token"),
		filepath.Join(runtimeTmpDir, ".github-token"),
		filepath.Join(runtimeTmpDir, ".github-token.expiry"),
		filepath.Join(runtimeTmpDir, "agent.log"),
		filepath.Join(runtimeTmpDir, ".scion-exec-motd-shown"),
		filepath.Join(runtimeTmpDir, "scion-init-run"),
		filepath.Join(runtimeTmpDir, "scion-harness-exit-code"),
		filepath.Join(runtimeTmpDir, "scion-harness-tail"),
		filepath.Join(runtimeTmpDir, "scion-harness-ready"),
		filepath.Join(runtimeTmpDir, "scion-prompt-events"),
		filepath.Join(runtimeTmpDir, "scion-deliver.lock"),
		filepath.Join(runtimeTmpDir, "scion-ready-timedout"),
		filepath.Join(runtimeTmpDir, "scion-limits-exceeded"),
		filepath.Join(runtimeTmpDir, "scion-turn-events"),
		filepath.Join(runtimeTmpDir, "scion-last-harness-error.json"),
		customGHTokenPath,
		customGHTokenExpiry,
	}
	for _, p := range runtimeFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("actor-a-runtime"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Prepare snapshot with Actor A's control token.
	prepRec := doPrepareSnapshot(h, "tok-actor-a")
	if prepRec.Code != http.StatusOK {
		t.Fatalf("prepare-snapshot status = %d, body = %s", prepRec.Code, prepRec.Body.String())
	}
	var prepResp PrepareSnapshotResponse
	if err := json.NewDecoder(prepRec.Body).Decode(&prepResp); err != nil {
		t.Fatalf("decode prepare-snapshot response: %v", err)
	}
	if prepResp.State != StateAwaitingBootstrap {
		t.Fatalf("prepare-snapshot state = %q, want %q", prepResp.State, StateAwaitingBootstrap)
	}
	if !initCancelled.Load() {
		t.Fatal("expected init context to be cancelled")
	}
	if quiesceCalls.Load() != 2 {
		t.Fatalf("quiesce calls = %d, want 2 (pre-wait and post-init)", quiesceCalls.Load())
	}
	if st := getHealthzState(t, h); st != StateAwaitingBootstrap {
		t.Fatalf("healthz after prepare-snapshot = %q, want %q", st, StateAwaitingBootstrap)
	}

	// Verify all per-actor files, outbox/shipper/services dirs & hooks were scrubbed.
	for _, p := range append([]string{
		secretPath,
		filepath.Join(hooksDir, "pre-start.sh"),
		filepath.Join(homeDir, ".scion", "analytics-outbox"),
		filepath.Join(homeDir, ".scion", "analytics-outbox-hub"),
		filepath.Join(homeDir, ".scion", "trajectory-shipper"),
		filepath.Join(homeDir, ".scion", "services"),
		filepath.Join(homeDir, ".scion", "harness"),
		filepath.Join(homeDir, ".scion", "hooks"),
		filepath.Join(homeDir, ".local", "share", "keyrings"),
		filepath.Join(homeDir, ".config", "gcloud"),
	}, runtimeFiles...) {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("expected %s to be scrubbed, lstat err = %v", p, err)
		}
	}
	// Verify PID 1 in-memory token store was reset to TokenStoreHome.
	if got := scionhub.CurrentTokenStoreMode(); got != scionhub.TokenStoreHome {
		t.Errorf("CurrentTokenStoreMode after prepare-snapshot = %v, want TokenStoreHome", got)
	}
	// Warm dependency cache MUST remain intact.
	if raw, err := os.ReadFile(warmCacheFile); err != nil || string(raw) != "warm-cache" {
		t.Errorf("warm cache file damaged: raw=%q err=%v", string(raw), err)
	}

	// Verify environment restoration.
	if got := os.Getenv("SCION_PREP_RESTORE_EXISTING"); got != "orig-value" {
		t.Errorf("SCION_PREP_RESTORE_EXISTING = %q, want orig-value", got)
	}
	if _, ok := os.LookupEnv("SCION_PREP_ACTOR_A_ONLY"); ok {
		t.Error("SCION_PREP_ACTOR_A_ONLY should be unset after prepare-snapshot")
	}
	if _, ok := os.LookupEnv("SCION_TRANSPORT_TOKEN_FILE"); ok {
		t.Error("SCION_TRANSPORT_TOKEN_FILE should be unset after prepare-snapshot")
	}
	if _, ok := os.LookupEnv("GITHUB_TOKEN"); ok {
		t.Error("GITHUB_TOKEN should be unset after prepare-snapshot")
	}
	if _, ok := os.LookupEnv("SCION_USAGE_HUB_INGEST"); ok {
		t.Error("SCION_USAGE_HUB_INGEST should be unset after prepare-snapshot")
	}

	// Old control token must no longer authenticate /exec or /prepare-snapshot.
	execReq := httptest.NewRequest(http.MethodPost, "/scion/v1/exec", strings.NewReader(`{"argv":["true"]}`))
	execReq.Header.Set("Authorization", "Bearer tok-actor-a")
	execRec := httptest.NewRecorder()
	h.ServeHTTP(execRec, execReq)
	if execRec.Code != http.StatusUnauthorized {
		t.Fatalf("exec with old token after prepare-snapshot = %d, want 401", execRec.Code)
	}

	// Fresh bootstrap for forked Actor B succeeds cleanly.
	recB := doBootstrap(t, h, BootstrapRequest{
		ControlToken: "tok-actor-b",
		Env: map[string]string{
			"SCION_PREP_ACTOR_B_ONLY": "value-b",
		},
		StartCmd: "echo actor-b",
	})
	if recB.Code != http.StatusOK {
		t.Fatalf("bootstrap B status = %d, body = %s", recB.Code, recB.Body.String())
	}
	<-initStartedCh
	if st := getHealthzState(t, h); st != StateRunning {
		t.Fatalf("healthz after bootstrap B = %q, want %q", st, StateRunning)
	}

	// Clean up goroutine 2 before test ends.
	if rec := doPrepareSnapshot(h, "tok-actor-b"); rec.Code != http.StatusOK {
		t.Fatalf("cleanup prepare-snapshot B status = %d", rec.Code)
	}
}

func TestPrepareSnapshot_FailsClosedOnQuiesceErrorTimeoutAndSymlink(t *testing.T) {
	t.Run("quiesce_error", func(t *testing.T) {
		setupPrepareSnapshotDirs(t)
		srv := NewServer(
			WithChownOwner(-1, -1),
			WithQuiesceFunc(func(ctx context.Context) error {
				return errors.New("tmux exploded")
			}),
		)
		h := srv.Handler()
		if rec := doBootstrap(t, h, BootstrapRequest{ControlToken: "tok-q"}); rec.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d", rec.Code)
		}
		rec := doPrepareSnapshot(h, "tok-q")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if st := getHealthzState(t, h); st != StateInitFailed {
			t.Fatalf("healthz = %q, want %q on failed prepare-snapshot", st, StateInitFailed)
		}
	})

	t.Run("init_wait_timeout", func(t *testing.T) {
		setupPrepareSnapshotDirs(t)
		unblock := make(chan struct{})
		defer close(unblock)

		srv := NewServer(
			WithChownOwner(-1, -1),
			WithPrepareSnapshotTimeout(50*time.Millisecond),
			WithContextInitRunner(func(ctx context.Context, argv []string, forwardTermSignal bool) int {
				<-unblock
				return 0
			}),
		)
		h := srv.Handler()
		if rec := doBootstrap(t, h, BootstrapRequest{ControlToken: "tok-t"}); rec.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d", rec.Code)
		}
		rec := doPrepareSnapshot(h, "tok-t")
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504", rec.Code)
		}
		if st := getHealthzState(t, h); st != StateInitFailed {
			t.Fatalf("healthz = %q, want %q after timeout", st, StateInitFailed)
		}
	})

	t.Run("symlink_ancestor_rejected_without_unlinking_target", func(t *testing.T) {
		homeDir, _, _, _ := setupPrepareSnapshotDirs(t)
		outside := t.TempDir()
		outsideToken := filepath.Join(outside, "scion-token")
		if err := os.WriteFile(outsideToken, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}

		srv := NewServer(WithChownOwner(-1, -1))
		h := srv.Handler()
		if rec := doBootstrap(t, h, BootstrapRequest{ControlToken: "tok-s"}); rec.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d", rec.Code)
		}
		// Simulate a malicious workload replacing ~/.scion with a symlink outside home.
		if err := os.Symlink(outside, filepath.Join(homeDir, ".scion")); err != nil {
			t.Fatal(err)
		}

		rec := doPrepareSnapshot(h, "tok-s")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), codeBootstrapPathSymlink) {
			t.Fatalf("body = %q, want code %q", rec.Body.String(), codeBootstrapPathSymlink)
		}
		// Target outside home MUST NOT have been unlinked.
		if _, err := os.Stat(outsideToken); err != nil {
			t.Fatalf("outside target was damaged: %v", err)
		}
		if st := getHealthzState(t, h); st != StateInitFailed {
			t.Fatalf("healthz = %q, want %q after symlink rejection", st, StateInitFailed)
		}
	})
}

func TestPrepareSnapshot_ConcurrentRequestsRejectedWithConflict(t *testing.T) {
	setupPrepareSnapshotDirs(t)
	inQuiesce := make(chan struct{})
	releaseQuiesce := make(chan struct{})

	srv := NewServer(
		WithChownOwner(-1, -1),
		WithQuiesceFunc(func(ctx context.Context) error {
			close(inQuiesce)
			<-releaseQuiesce
			return nil
		}),
	)
	h := srv.Handler()
	if rec := doBootstrap(t, h, BootstrapRequest{ControlToken: "tok-c"}); rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d", rec.Code)
	}

	firstDone := make(chan int, 1)
	go func() {
		firstDone <- doPrepareSnapshot(h, "tok-c").Code
	}()

	<-inQuiesce

	// Second prepare-snapshot while first is in flight -> 409.
	if rec := doPrepareSnapshot(h, "tok-c"); rec.Code != http.StatusConflict {
		t.Fatalf("concurrent prepare-snapshot status = %d, want 409", rec.Code)
	}
	// /exec while preparing -> 409.
	execReq := httptest.NewRequest(http.MethodPost, "/scion/v1/exec", strings.NewReader(`{"argv":["true"]}`))
	execReq.Header.Set("Authorization", "Bearer tok-c")
	execRec := httptest.NewRecorder()
	h.ServeHTTP(execRec, execReq)
	if execRec.Code != http.StatusConflict {
		t.Fatalf("exec during prepare-snapshot status = %d, want 409", execRec.Code)
	}

	close(releaseQuiesce)
	if code := <-firstDone; code != http.StatusOK {
		t.Fatalf("first prepare-snapshot status = %d, want 200", code)
	}
}

func TestPrepareSnapshot_DynamicDirsAndFilesScrubbedSafely(t *testing.T) {
	t.Run("scrubs_env_overridden_dirs_and_files_while_preserving_root_guard", func(t *testing.T) {
		homeDir, _, _, _ := setupPrepareSnapshotDirs(t)

		warmCache := filepath.Join(homeDir, ".cache", "keep.bin")
		if err := os.MkdirAll(filepath.Dir(warmCache), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(warmCache, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		dynOutputsDir := filepath.Join(runtimeTmpDir, "custom-harness-outputs")
		dynSecretsDir := filepath.Join(homeDir, ".custom-harness-secrets")
		dynXDGData := filepath.Join(homeDir, ".custom-xdg-data")
		dynGrokHome := filepath.Join(homeDir, ".custom-grok")
		dynGAC := filepath.Join(runtimeTmpDir, "adc.json")

		seedFiles := []string{
			filepath.Join(dynOutputsDir, "env.json"),
			filepath.Join(dynSecretsDir, "api-key"),
			filepath.Join(dynXDGData, "keyrings", "login.keyring"),
			filepath.Join(dynGrokHome, "auth.json"),
			filepath.Join(dynGrokHome, "config.toml"),
			dynGAC,
		}
		for _, p := range seedFiles {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		srv := NewServer(WithChownOwner(-1, -1))
		h := srv.Handler()
		// Point CLOUDSDK_CONFIG at homeDir itself to verify clean == cleanRoot
		// never wipes agentHomeDir (warmCache must survive).
		if rec := doBootstrap(t, h, BootstrapRequest{
			ControlToken: "tok-dyn",
			Env: map[string]string{
				"SCION_HARNESS_OUTPUTS_DIR":      dynOutputsDir,
				"SCION_HARNESS_SECRETS_DIR":      dynSecretsDir,
				"XDG_DATA_HOME":                  dynXDGData,
				"GROK_HOME":                      dynGrokHome,
				"GOOGLE_APPLICATION_CREDENTIALS": dynGAC,
				"CLOUDSDK_CONFIG":                homeDir,
			},
		}); rec.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d, body = %s", rec.Code, rec.Body.String())
		}

		prepRec := doPrepareSnapshot(h, "tok-dyn")
		if prepRec.Code != http.StatusOK {
			t.Fatalf("prepare-snapshot status = %d, body = %s", prepRec.Code, prepRec.Body.String())
		}

		for _, p := range append(seedFiles, dynOutputsDir, dynSecretsDir, filepath.Join(dynXDGData, "keyrings")) {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("expected dynamic target %s to be scrubbed, lstat err = %v", p, err)
			}
		}
		if raw, err := os.ReadFile(warmCache); err != nil || string(raw) != "keep" {
			t.Fatalf("warmCache damaged despite clean==cleanRoot guard: raw=%q err=%v", raw, err)
		}
	})

	t.Run("rejects_symlinked_dynamic_dir_with_422", func(t *testing.T) {
		homeDir, _, _, _ := setupPrepareSnapshotDirs(t)
		outside := t.TempDir()
		precious := filepath.Join(outside, "precious.txt")
		if err := os.WriteFile(precious, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(homeDir, "sym-outputs")
		if err := os.Symlink(outside, symDir); err != nil {
			t.Fatal(err)
		}

		srv := NewServer(WithChownOwner(-1, -1))
		h := srv.Handler()
		if rec := doBootstrap(t, h, BootstrapRequest{
			ControlToken: "tok-dyn-sym",
			Env: map[string]string{
				"SCION_HARNESS_OUTPUTS_DIR": symDir,
			},
		}); rec.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d", rec.Code)
		}

		prepRec := doPrepareSnapshot(h, "tok-dyn-sym")
		if prepRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body=%s", prepRec.Code, prepRec.Body.String())
		}
		if _, err := os.Stat(precious); err != nil {
			t.Fatalf("outside target damaged through symlinked dynamic dir: %v", err)
		}
	})
}
