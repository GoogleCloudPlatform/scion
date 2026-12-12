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
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

const (
	defaultPrepareSnapshotInitWaitTimeout = 30 * time.Second
	defaultQuiesceTimeout                 = 10 * time.Second
	envGitHubTokenPath                    = "SCION_GITHUB_TOKEN_PATH"
)

// System runtime state paths populated by RunInit / sciontool hooks that must
// be scrubbed before taking a reusable memory snapshot tag. Overridable in
// tests so unit tests never touch host /run or /tmp directories.
var (
	isolatedAuthDir     = "/run/sciontool/auth"
	credentialStatePath = "/run/sciontool/credential-state.json"
	runtimeMemDir       = "/run/scion/mem"
	runtimeGitSSHDir    = "/run/scion/git-ssh"
	runtimeTmpDir       = "/tmp"
)

// runtimeTmpStateRelPaths lists per-actor credential caches and runtime marker
// files created under runtimeTmpDir (/tmp) by sciontool init, hooks, and CLI
// wrappers (Jira token cache, GitHub App token + expiry, fallback agent.log,
// readiness/exit/limits/turn state files) that must be scrubbed before taking a
// reusable memory snapshot tag.
var runtimeTmpStateRelPaths = []string{
	".scion-jira-token",
	".github-token",
	".github-token.expiry",
	"agent.log",
	".scion-exec-motd-shown",
	"scion-init-run",
	"scion-harness-exit-code",
	"scion-harness-tail",
	"scion-harness-ready",
	"scion-prompt-events",
	"scion-deliver.lock",
	"scion-ready-timedout",
	"scion-limits-exceeded",
	"scion-turn-events",
	"scion-last-harness-error.json",
}

// runtimeActorStateRelPaths lists per-actor runtime state and credential files
// relative to agentHomeDir that must be scrubbed before taking a reusable
// memory snapshot tag. Workspace files (/workspace) and dependency caches in
// agentHomeDir (~/.cache, ~/go/pkg/mod, ~/.npm, etc.) are intentionally
// preserved.
var runtimeActorStateRelPaths = []string{
	"agent-info.json",
	"agent-info.json.lock",
	"agent-limits.json",
	"agent-limits.json.lock",
	"agent.log",
	".gitconfig",
	"prompt.md",
	filepath.Join(".scion", "scion-token"),
	filepath.Join(".scion", "scion-token.tmp"),
	filepath.Join(".scion", "transport-token"),
	filepath.Join(".scion", "transport-token.tmp"),
	filepath.Join(".scion", "transport-token.status"),
	filepath.Join(".scion", "telemetry-gcp-credentials.json"),
	filepath.Join(".scion", "scion-env"),
	filepath.Join(".scion", "scion-agent.json"),
	filepath.Join(".scion", "agent-info.json"),
	filepath.Join(".scion", "context.yaml"),
	filepath.Join(".scion", "session-metrics.json"),
	filepath.Join(".scion", "session-metrics.json.lock"),
	filepath.Join(".scion", "agy-sqlite-state.json"),
	filepath.Join(".scion", "agy-sqlite-wake.sock"),
	filepath.Join(".scion", "trajectory-shipper-wake.sock"),
	filepath.Join(".scion", "muse-turn-usage.json"),
	filepath.Join(".scion", "delegation.sock"),
	filepath.Join(".scion", "init-run.json"),
	filepath.Join(".scion", "harness-exit-code"),
	filepath.Join(".scion", "harness-tail"),
	filepath.Join(".scion", "status"),
	filepath.Join(".scion", "ready"),
	filepath.Join(".scion", "github-token"),
	filepath.Join(".scion", "github-token.expiry"),
	filepath.Join(".scion", "scion-services.yaml"),
	filepath.Join(".scion", "prompt.md"),
	// Runtime-written per-harness credential and MCP configuration files
	// produced by harnesses/*/provision.py or interactive CLI logins (absent
	// from BootstrapRequest.Files).
	".claude.json",
	filepath.Join(".claude", ".credentials.json"),
	filepath.Join(".claude", "settings.json"),
	filepath.Join(".codex", "auth.json"),
	filepath.Join(".codex", "config.toml"),
	filepath.Join(".copilot", "config.json"),
	filepath.Join(".copilot", "mcp-config.json"),
	filepath.Join(".gemini", "oauth_creds.json"),
	filepath.Join(".gemini", "settings.json"),
	filepath.Join(".gemini", "config", "mcp_config.json"),
	filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token"),
	filepath.Join(".grok", "auth.json"),
	filepath.Join(".grok", "config.toml"),
	filepath.Join(".hermes", ".env"),
	filepath.Join(".hermes", "mcp.json"),
	filepath.Join(".pi", "agent", "auth.json"),
	filepath.Join(".pi", "agent", "mcp.json"),
	filepath.Join(".local", "share", "opencode", "auth.json"),
	filepath.Join(".local", "share", "opencode", "opencode.db"),
	filepath.Join(".local", "share", "opencode", "opencode.db-wal"),
	filepath.Join(".local", "share", "opencode", "opencode.db-shm"),
	filepath.Join(".config", "opencode", "opencode.json"),
	filepath.Join(".config", "muse", "settings.json"),
	filepath.Join(".config", "gh", "hosts.yml"),
}

// runtimeActorStateRelDirs lists per-actor harness output/secret bundles,
// workload-writable hooks, keyring/CLI credential stores, telemetry/outbox,
// trajectory shipper, and sidecar service log directories relative to
// agentHomeDir that must be removed before taking a reusable memory snapshot
// tag so Actor A's credentials, hooks, buffered events, staged exports, or
// service logs never leak into Actor B.
var runtimeActorStateRelDirs = []string{
	filepath.Join(".scion", "harness"),
	filepath.Join(".scion", "hooks"),
	filepath.Join(".scion", "analytics-outbox"),
	filepath.Join(".scion", "analytics-outbox-hub"),
	filepath.Join(".scion", "trajectory-shipper"),
	filepath.Join(".scion", "services"),
	filepath.Join(".local", "share", "keyrings"),
	filepath.Join(".config", "gcloud"),
}

func (s *Server) handlePrepareSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token, ok := bearerToken(r)
	s.mu.Lock()
	expected := s.controlToken
	bootstrapped := s.bootstrapped
	if !bootstrapped || expected == "" || !ok ||
		subtle.ConstantTimeCompare([]byte(token), []byte(expected)) != 1 {
		s.mu.Unlock()
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.preparing {
		s.mu.Unlock()
		http.Error(w, "snapshot preparation already in progress", http.StatusConflict)
		return
	}
	s.preparing = true
	initCancel := s.initCancel
	initDone := s.initDone
	execCancel := s.execCancel
	var execDrained chan struct{}
	if s.activeExecs > 0 {
		if s.execDrained == nil {
			s.execDrained = make(chan struct{})
		}
		execDrained = s.execDrained
	}
	preBootstrapEnv := s.preBootstrapEnv
	bootstrappedFiles := append([]string(nil), s.bootstrappedFiles...)
	waitTimeout := s.prepareSnapshotTimeout
	quiesce := s.quiesceFunc
	preScrubReset := s.preScrubReset
	s.mu.Unlock()

	if waitTimeout <= 0 {
		waitTimeout = defaultPrepareSnapshotInitWaitTimeout
	}

	// Once destructive teardown begins (initCancel / execCancel / quiesce /
	// scrub), any error must mark initFailed so /healthz never continues
	// reporting "running" for an actor whose harness or auth files were torn
	// down.
	abortDestructive := func(status int, msg string, dropToken bool) {
		s.mu.Lock()
		s.preparing = false
		s.initFailed = true
		if dropToken {
			s.controlToken = ""
		}
		s.mu.Unlock()
		http.Error(w, msg, status)
	}

	if initCancel != nil {
		initCancel()
	}
	if execCancel != nil {
		execCancel()
	}

	if quiesce != nil {
		if err := quiesce(r.Context()); err != nil {
			log.Error("prepare-snapshot: workload quiesce failed: %v", redactErr(err))
			abortDestructive(http.StatusInternalServerError, "failed to quiesce workload", false)
			return
		}
	}

	if initDone != nil || execDrained != nil {
		waitCtx, waitCancel := context.WithTimeout(r.Context(), waitTimeout)
		if initDone != nil {
			select {
			case <-initDone:
			case <-waitCtx.Done():
				waitCancel()
				log.Error("prepare-snapshot: timed out waiting for init to stop: %v", waitCtx.Err())
				abortDestructive(http.StatusGatewayTimeout, "timed out waiting for init to stop", false)
				return
			}
		}
		if execDrained != nil {
			select {
			case <-execDrained:
			case <-waitCtx.Done():
				waitCancel()
				log.Error("prepare-snapshot: timed out waiting for in-flight exec to stop: %v", waitCtx.Err())
				abortDestructive(http.StatusGatewayTimeout, "timed out waiting for in-flight exec to stop", false)
				return
			}
		}
		waitCancel()

		// Run a second quiesce after RunInit and all in-flight /exec calls exit
		// so any workload process spawned in the window between the first
		// quiesce and context cancellation is also terminated and reaped before
		// scrubbing.
		if quiesce != nil {
			if err := quiesce(r.Context()); err != nil {
				log.Error("prepare-snapshot: post-init workload quiesce failed: %v", redactErr(err))
				abortDestructive(http.StatusInternalServerError, "failed to quiesce workload", false)
				return
			}
		}
	}

	// Reset PID 1's in-memory Hub token store (clearing memory tokens and
	// restoring default TokenStoreHome mode) and release any cached open fd to
	// Actor A's agent.log before scrubbing on-disk state.
	if preScrubReset != nil {
		preScrubReset()
	}
	log.Close()

	if err := scrubPerActorState(bootstrappedFiles); err != nil {
		var pathErr *bootstrapPathError
		if errors.As(err, &pathErr) {
			log.Error("prepare-snapshot: rejected unsafe path during scrub: %v", redactErr(err))
			abortDestructive(http.StatusUnprocessableEntity, pathErr.Error(), true)
			return
		}
		log.Error("prepare-snapshot: scrub failed: %v", redactErr(err))
		abortDestructive(http.StatusInternalServerError, "failed to scrub per-actor state", true)
		return
	}

	restoreProcessEnv(preBootstrapEnv)
	log.Reset()

	s.mu.Lock()
	s.bootstrapped = false
	s.initFailed = false
	s.preparing = false
	s.controlToken = ""
	s.preBootstrapEnv = nil
	s.bootstrappedFiles = nil
	s.initCancel = nil
	s.initDone = nil
	s.execCtx = nil
	s.execCancel = nil
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, PrepareSnapshotResponse{State: StateAwaitingBootstrap})
}

func scrubPerActorState(bootstrappedFiles []string) error {
	for _, dir := range []struct {
		label string
		path  string
	}{
		{"enforced hooks dir", enforcedHooksDir},
		{"private tmp dir", privateRootTmpDir},
		{"isolated auth dir", isolatedAuthDir},
		{"runtime mem dir", runtimeMemDir},
		{"runtime git-ssh dir", runtimeGitSSHDir},
	} {
		if err := clearDirNoFollow(dir.path); err != nil {
			return fmt.Errorf("clear %s: %w", dir.label, err)
		}
	}
	if err := removeFileAtPathNoFollow(credentialStatePath); err != nil {
		return fmt.Errorf("remove credential state: %w", err)
	}

	seen := make(map[string]struct{}, len(bootstrappedFiles)+len(runtimeActorStateRelPaths)+len(runtimeTmpStateRelPaths))
	for _, p := range bootstrappedFiles {
		clean := filepath.Clean(p)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		if err := removeFileUnderRootNoFollow(agentHomeDir, clean); err != nil {
			return err
		}
	}

	for _, rel := range runtimeActorStateRelPaths {
		target := filepath.Clean(filepath.Join(agentHomeDir, rel))
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		if err := removeFileUnderRootNoFollow(agentHomeDir, target); err != nil {
			return err
		}
	}

	for _, rel := range runtimeTmpStateRelPaths {
		target := filepath.Clean(filepath.Join(runtimeTmpDir, rel))
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		if err := removeFileUnderRootNoFollow(runtimeTmpDir, target); err != nil {
			return err
		}
	}

	// Also scrub custom env-configured credential/log paths (such as a custom
	// SCION_GITHUB_TOKEN_PATH + .expiry, SCION_LOG_PATH, GROK_HOME,
	// GOOGLE_APPLICATION_CREDENTIALS, or GH_CONFIG_DIR/XDG_CONFIG_HOME) when
	// they resolve inside agentHomeDir or runtimeTmpDir.
	var dynamicPaths []string
	if ghTok := strings.TrimSpace(os.Getenv(envGitHubTokenPath)); ghTok != "" {
		dynamicPaths = append(dynamicPaths, ghTok, ghTok+".expiry")
	}
	if logEnv := strings.TrimSpace(os.Getenv(log.EnvLogPath)); logEnv != "" {
		dynamicPaths = append(dynamicPaths, logEnv)
	}
	if grokHome := strings.TrimSpace(os.Getenv("GROK_HOME")); grokHome != "" {
		dynamicPaths = append(dynamicPaths, filepath.Join(grokHome, "auth.json"), filepath.Join(grokHome, "config.toml"))
	}
	if gac := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); gac != "" {
		dynamicPaths = append(dynamicPaths, gac)
	}
	if ghCfg := strings.TrimSpace(os.Getenv("GH_CONFIG_DIR")); ghCfg != "" {
		dynamicPaths = append(dynamicPaths, filepath.Join(ghCfg, "hosts.yml"))
	}
	if xdgCfg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdgCfg != "" {
		dynamicPaths = append(dynamicPaths, filepath.Join(xdgCfg, "gh", "hosts.yml"))
	}
	for _, p := range dynamicPaths {
		clean := filepath.Clean(p)
		if !filepath.IsAbs(clean) {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		switch {
		case isWithinDir(agentHomeDir, clean):
			if err := removeFileUnderRootNoFollow(agentHomeDir, clean); err != nil {
				return err
			}
		case isWithinDir(runtimeTmpDir, clean):
			if err := removeFileUnderRootNoFollow(runtimeTmpDir, clean); err != nil {
				return err
			}
		}
	}

	for _, relDir := range runtimeActorStateRelDirs {
		if err := removeDirUnderRootNoFollow(agentHomeDir, relDir); err != nil {
			return err
		}
	}

	// Also scrub env-overridden harness output/secret, keyring, and gcloud
	// config directories when they resolve strictly inside agentHomeDir or
	// runtimeTmpDir.
	var dynamicDirs []string
	for _, envKey := range []string{"SCION_HARNESS_OUTPUTS_DIR", "SCION_HARNESS_SECRETS_DIR", "CLOUDSDK_CONFIG"} {
		if dir := strings.TrimSpace(os.Getenv(envKey)); dir != "" {
			dynamicDirs = append(dynamicDirs, dir)
		}
	}
	if xdgData := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdgData != "" {
		dynamicDirs = append(dynamicDirs, filepath.Join(xdgData, "keyrings"))
	}
	for _, dir := range dynamicDirs {
		if err := scrubDynamicRuntimeDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func scrubDynamicRuntimeDir(dir string) error {
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) {
		return nil
	}
	for _, root := range []string{agentHomeDir, runtimeTmpDir} {
		cleanRoot := filepath.Clean(root)
		if clean == cleanRoot || !isWithinDir(cleanRoot, clean) {
			continue
		}
		rel, err := filepath.Rel(cleanRoot, clean)
		if err != nil || rel == "." {
			continue
		}
		return removeDirUnderRootNoFollow(cleanRoot, rel)
	}
	return nil
}

// snapshotProcessEnv captures a full copy of PID 1's environment before
// BootstrapRequest.Env is applied so prepare-snapshot can restore it verbatim,
// clearing any env vars added dynamically during RunInit (such as refreshed
// GITHUB_TOKEN values or staged-token markers) as well as BootstrapRequest.Env.
func snapshotProcessEnv() map[string]string {
	environ := os.Environ()
	snap := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			snap[k] = v
		}
	}
	return snap
}

func restoreProcessEnv(preBootstrapEnv map[string]string) {
	if preBootstrapEnv == nil {
		return
	}
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, existed := preBootstrapEnv[k]; !existed {
			_ = os.Unsetenv(k)
		}
	}
	for k, v := range preBootstrapEnv {
		if cur, ok := os.LookupEnv(k); !ok || cur != v {
			_ = os.Setenv(k, v)
		}
	}
}

// SetSnapshotScrubDirsForTest redirects the root/home/tmp directories scrubbed
// by POST /scion/v1/prepare-snapshot under base for tests in other packages
// (e.g. cmd/sciontool/commands wiring tests) so they never touch real host
// paths. Returns a cleanup function restoring the previous values.
func SetSnapshotScrubDirsForTest(base string) func() {
	origHome := agentHomeDir
	origHooksHome := enforcedHooksHomePrefix
	origHooksDir := enforcedHooksDir
	origTmpDir := privateRootTmpDir
	origAuthDir := isolatedAuthDir
	origCredState := credentialStatePath
	origMemDir := runtimeMemDir
	origGitSSHDir := runtimeGitSSHDir
	origSysTmpDir := runtimeTmpDir

	agentHomeDir = filepath.Join(base, "home", "scion")
	enforcedHooksHomePrefix = filepath.Join(agentHomeDir, ".scion", "hooks")
	enforcedHooksDir = filepath.Join(base, "run", "hooks")
	privateRootTmpDir = filepath.Join(base, "run", "tmp")
	isolatedAuthDir = filepath.Join(base, "run", "auth")
	credentialStatePath = filepath.Join(base, "run", "sciontool", "credential-state.json")
	runtimeMemDir = filepath.Join(base, "run", "mem")
	runtimeGitSSHDir = filepath.Join(base, "run", "git-ssh")
	runtimeTmpDir = filepath.Join(base, "tmp")

	return func() {
		agentHomeDir = origHome
		enforcedHooksHomePrefix = origHooksHome
		enforcedHooksDir = origHooksDir
		privateRootTmpDir = origTmpDir
		isolatedAuthDir = origAuthDir
		credentialStatePath = origCredState
		runtimeMemDir = origMemDir
		runtimeGitSSHDir = origGitSSHDir
		runtimeTmpDir = origSysTmpDir
	}
}
