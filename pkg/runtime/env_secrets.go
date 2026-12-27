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

package runtime

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	// labelEnvSecretsStagingDir is the broker-owned container label recording
	// the host staging directory path for environment-type secrets (used for
	// Apple Container post-restart cleanup; Docker and Podman inspect the
	// daemon-enforced .Mounts bind source instead so an untrusted OCI image
	// LABEL cannot spoof cleanup).
	labelEnvSecretsStagingDir = "scion.env_secrets_staging_dir"

	// containerEnvSecretsDir is the read-write bind-mount path inside
	// Docker/Podman/Apple containers backed by the broker's host staging
	// directory. sciontool init reads env-secrets.json from here, immediately
	// unlinks it, and injects the entries only into the harness process
	// environment so values never appear in argv or docker inspect Config.Env.
	containerEnvSecretsDir = k8sFileStagingRoot + "/staged-env"

	// envSecretsMountInspectTemplate extracts the daemon-enforced host bind
	// source for containerEnvSecretsDir from `docker inspect` / `podman inspect`.
	// Unlike .Config.Labels, .Mounts cannot be spoofed by an untrusted OCI image
	// LABEL when the broker did not mount containerEnvSecretsDir.
	envSecretsMountInspectTemplate = `{{range .Mounts}}{{if and (eq .Type "bind") (eq .Destination "` + containerEnvSecretsDir + `")}}{{.Source}}{{end}}{{end}}`

	// envSecretsCleanupTimeout bounds post-restart inspect/list cleanup so a
	// cancelled or timed-out Stop/Delete still removes the host staging dir.
	envSecretsCleanupTimeout = 10 * time.Second
)

// collectStagedEnvSecrets extracts the winning environment-type (or empty-type)
// resolved secrets for local container runtimes (Docker, Podman, Apple
// Container), preserving every collision and reserved-name guard:
//   - Runtime-owned and init-reserved names (SupplementalGIDsEnvVar,
//     MetadataInterceptionEnvVar, MetadataInterceptionSourceEnvVar,
//     reservedAgentEnvName, stagedsecrets.ReservedResolvedAuthEnvName) are
//     always skipped.
//   - Duplicate targets follow last-wins semantics, matching container CLI
//     `-e` flag ordering.
//   - Collision with config.Env:
//     1) When config.Env sets a DIFFERENT value for s.Target, passes a bare
//     host-passthrough name (not refused by util.IsAgentRefusedHostEnvName),
//     or marks s.Target in config.HookWithheldEnv, config.Env authoritatively
//     wins and the secret is skipped.
//     2) When config.Env carries the EXACT SAME explicit `KEY=VALUE` as the
//     winning environment-type ResolvedSecret (and is not in
//     config.HookWithheldEnv) — which happens on Hub-dispatched starts
//     because httpdispatcher pre-merges environment-type ResolvedSecrets
//     into ResolvedEnv -> RunConfig.Env — the secret IS staged here and
//     buildCommonRunArgs omits the duplicate `-e` from config.Env so secret
//     values never enter argv or docker/podman inspect Config.Env (#4773).
//
// Any matching key copied into ResolvedAuth.EnvVars (e.g. ANTHROPIC_API_KEY
// selected by h.ResolveAuth) is also omitted from `-e` via
// applyResolvedAuthWithTaken so the secret is delivered solely via
// env-secrets.json, while non-secret ResolvedAuth.EnvVars (such as
// SCION_HARNESS_SELECTED_AUTH or local-mode host auth without ResolvedSecrets)
// continue to be emitted as before.
//
// Returns nil when there are no eligible environment-type secrets.
func collectStagedEnvSecrets(config RunConfig) map[string]string {
	if len(config.ResolvedSecrets) == 0 {
		return nil
	}

	type envEntry struct {
		value string
		hasEq bool
	}
	effectiveEnv := make(map[string]envEntry, len(config.Env))
	for _, e := range config.Env {
		key, val, hasEq := strings.Cut(e, "=")
		if key == "" ||
			key == SupplementalGIDsEnvVar ||
			key == MetadataInterceptionEnvVar ||
			key == MetadataInterceptionSourceEnvVar ||
			reservedAgentEnvName(key) {
			continue
		}
		if !hasEq && util.IsAgentRefusedHostEnvName(e) {
			continue
		}
		effectiveEnv[key] = envEntry{value: val, hasEq: hasEq}
	}

	withheldKeys := make(map[string]bool, len(config.HookWithheldEnv))
	for _, k := range config.HookWithheldEnv {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			withheldKeys[trimmed] = true
		}
	}

	// Collect winning environment-type secrets (last wins for duplicate targets).
	candidates := make(map[string]string)
	for _, s := range config.ResolvedSecrets {
		if s.Type != "environment" && s.Type != "" {
			continue
		}
		if s.Target == "" {
			continue
		}
		if s.Target == SupplementalGIDsEnvVar ||
			s.Target == MetadataInterceptionEnvVar ||
			s.Target == MetadataInterceptionSourceEnvVar ||
			reservedAgentEnvName(s.Target) ||
			stagedsecrets.ReservedResolvedAuthEnvName(s.Target) {
			continue
		}
		candidates[s.Target] = s.Value
	}

	var out map[string]string
	for target, secVal := range candidates {
		if existing, collides := effectiveEnv[target]; collides {
			// Only stage a key that also appears in config.Env when config.Env
			// holds the Hub-premerged copy of the exact same secret value (and
			// is not a harness-config-withheld entry). Any differing value or
			// bare host passthrough means config.Env authoritatively won.
			if !existing.hasEq || existing.value != secVal || withheldKeys[target] {
				continue
			}
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[target] = secVal
	}
	return out
}

// stageHostEnvSecretsDir writes envSecrets into a fresh 0700 host staging
// directory (preferring host tmpfs, falling back to os.TempDir() on hosts
// without tmpfs). Returns "", nil when envSecrets is empty.
func stageHostEnvSecretsDir(runtimeName string, envSecrets map[string]string) (string, error) {
	if len(envSecrets) == 0 {
		return "", nil
	}
	dir, err := stagedsecrets.StageHostEnvSecretsDir(envSecrets)
	if err != nil {
		return "", fmt.Errorf("%s: stage environment secrets: %w", runtimeName, err)
	}
	return dir, nil
}

// hostEnvSecretsTracker remembers host staging directories keyed by container
// ID and name so Stop and Delete remove them promptly. Across a broker restart
// (when the in-memory map is empty), CleanupOrInspect falls back to reading
// the daemon-enforced .Mounts bind source for containerEnvSecretsDir via
// `<cmd> inspect` and validates the path via
// stagedsecrets.RemoveHostEnvSecretsDir before removing it.
type hostEnvSecretsTracker struct {
	mu   sync.Mutex
	dirs map[string]string
}

func (t *hostEnvSecretsTracker) Track(id, name, dir string) {
	if dir == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dirs == nil {
		t.dirs = make(map[string]string)
	}
	if id != "" {
		t.dirs[id] = dir
	}
	if name != "" {
		t.dirs[name] = dir
	}
}

func (t *hostEnvSecretsTracker) take(idOrName string) (string, bool) {
	if idOrName == "" {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	dir, ok := t.dirs[idOrName]
	if ok {
		for k, v := range t.dirs {
			if v == dir {
				delete(t.dirs, k)
			}
		}
	}
	return dir, ok
}

// CleanupOrInspect removes the host staging directory for idOrName on Docker
// and Podman. It uses the in-memory tracker when available; otherwise (e.g.
// after a broker restart) it inspects the daemon-enforced bind mount for
// containerEnvSecretsDir under a detached timeout context and removes the
// directory only after stagedsecrets.RemoveHostEnvSecretsDir verifies its
// root confinement, prefix, mode, ownership, and absence of symlinks.
func (t *hostEnvSecretsTracker) CleanupOrInspect(ctx context.Context, command, idOrName string) {
	if dir, ok := t.take(idOrName); ok && dir != "" {
		_ = os.RemoveAll(dir)
		return
	}
	if command == "" || idOrName == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), envSecretsCleanupTimeout)
	defer cancel()
	out, err := runSimpleCommand(cleanupCtx, command, "inspect", "--format", envSecretsMountInspectTemplate, idOrName)
	if err != nil {
		return
	}
	dir := strings.TrimSpace(out)
	if dir == "" || dir == "<no value>" {
		return
	}
	stagedsecrets.RemoveHostEnvSecretsDir(dir)
}

// CleanupAppleOrList removes the host staging directory for idOrName on Apple
// Container. It uses the in-memory tracker first; if absent (e.g. after a
// broker restart), it falls back to `container list -a --format json` under a
// detached timeout context and validates any labelEnvSecretsStagingDir value
// through stagedsecrets.RemoveHostEnvSecretsDir.
func (t *hostEnvSecretsTracker) CleanupAppleOrList(ctx context.Context, command, idOrName string) {
	if dir, ok := t.take(idOrName); ok && dir != "" {
		_ = os.RemoveAll(dir)
		return
	}
	if command == "" || idOrName == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), envSecretsCleanupTimeout)
	defer cancel()
	raw, err := appleListContainers(cleanupCtx, command)
	if err != nil {
		return
	}
	for _, c := range raw {
		if c.Configuration.ID != idOrName {
			continue
		}
		if dir := strings.TrimSpace(c.Configuration.Labels[labelEnvSecretsStagingDir]); dir != "" {
			stagedsecrets.RemoveHostEnvSecretsDir(dir)
		}
		return
	}
}
