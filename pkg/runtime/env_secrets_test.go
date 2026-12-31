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
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
)

func TestDockerPodmanApple_EnvSecretsStagedOutOfArgvAndCleanedUp(t *testing.T) {
	fakeContainerID := strings.Repeat("b", 64)
	canaryKey := "unit-test-env-secret-canary-4773-alpha"
	canaryDB := "unit-test-env-secret-canary-4773-beta"
	canaryKeyB64 := base64.StdEncoding.EncodeToString([]byte(canaryKey))
	canaryDBB64 := base64.StdEncoding.EncodeToString([]byte(canaryDB))

	makeFakeCLI := func(t *testing.T, exitCode int) (cliPath, argvLog, envLog string) {
		t.Helper()
		dir := t.TempDir()
		argvLog = filepath.Join(dir, "argv.txt")
		envLog = filepath.Join(dir, "env.txt")
		cliPath = filepath.Join(dir, "fake-cli")
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "run" ]; then
  printf '%%s\n' "$@" > %q
  env > %q
  if [ %d -ne 0 ]; then
    echo "simulated run failure" >&2
    exit %d
  fi
  echo %q
  exit 0
fi
exit 0
`, argvLog, envLog, exitCode, exitCode, fakeContainerID)
		if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake CLI: %v", err)
		}
		return cliPath, argvLog, envLog
	}

	extractHostStageDir := func(t *testing.T, argvLines []string) string {
		t.Helper()
		suffix := ":" + containerEnvSecretsDir
		for i := 0; i < len(argvLines)-1; i++ {
			if argvLines[i] == "-v" && strings.HasSuffix(argvLines[i+1], suffix) {
				return strings.TrimSuffix(argvLines[i+1], suffix)
			}
		}
		t.Fatalf("missing bind mount for %s in argv: %v", containerEnvSecretsDir, argvLines)
		return ""
	}

	sampleSecrets := []api.ResolvedSecret{
		{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: canaryKey, Source: "user"},
		{Name: "DB_PASS", Type: "", Target: "DATABASE_PASSWORD", Value: canaryDB, Source: "project"},
		{Name: "ON_DEMAND", Type: "on_demand", Target: "ON_DEMAND", Value: "must-not-stage", Source: "project"},
	}

	for _, rtKind := range []string{"docker", "podman", "apple"} {
		t.Run(rtKind+"_success_and_cleanup", func(t *testing.T) {
			for _, cleanupAction := range []string{"stop", "delete"} {
				t.Run(cleanupAction, func(t *testing.T) {
					cliPath, argvLog, envLog := makeFakeCLI(t, 0)
					var rt Runtime
					switch rtKind {
					case "docker":
						rt = &DockerRuntime{Command: cliPath}
					case "podman":
						rt = &PodmanRuntime{Command: cliPath}
					case "apple":
						rt = &AppleContainerRuntime{Command: cliPath}
					}

					cfg := RunConfig{
						Name:            "agent-envsec-" + rtKind + "-" + cleanupAction,
						Image:           "scion:test",
						HomeDir:         t.TempDir(),
						Workspace:       t.TempDir(),
						UnixUsername:    "scion",
						Harness:         &harness.Generic{},
						ResolvedSecrets: sampleSecrets,
					}
					id, err := rt.Run(context.Background(), cfg)
					if err != nil {
						t.Fatalf("%s Run failed: %v", rtKind, err)
					}
					if id != fakeContainerID {
						t.Fatalf("id = %q, want %q", id, fakeContainerID)
					}

					argvBytes, err := os.ReadFile(argvLog)
					if err != nil {
						t.Fatalf("read argv log: %v", err)
					}
					envBytes, err := os.ReadFile(envLog)
					if err != nil {
						t.Fatalf("read env log: %v", err)
					}
					argvStr := string(argvBytes)
					envStr := string(envBytes)

					// Secret values (raw or base64) MUST NOT appear in argv or CLI env.
					for _, needle := range []string{canaryKey, canaryDB, canaryKeyB64, canaryDBB64, "must-not-stage"} {
						if strings.Contains(argvStr, needle) {
							t.Errorf("%s argv leaked secret value %q", rtKind, needle)
						}
						if strings.Contains(envStr, needle) {
							t.Errorf("%s CLI env leaked secret value %q", rtKind, needle)
						}
					}
					for _, forbidden := range []string{"API_KEY=", "DATABASE_PASSWORD=", "ON_DEMAND="} {
						if strings.Contains(argvStr, forbidden) {
							t.Errorf("%s argv emitted env secret flag %q", rtKind, forbidden)
						}
					}

					argvLines := strings.Split(strings.TrimSpace(argvStr), "\n")
					hostDir := extractHostStageDir(t, argvLines)

					// Verify staging directory and file permissions and contents.
					di, err := os.Stat(hostDir)
					if err != nil {
						t.Fatalf("stat host staging dir %s: %v", hostDir, err)
					}
					if got := di.Mode().Perm(); got != 0o700 {
						t.Errorf("host staging dir mode = %04o, want 0700", got)
					}
					fi, err := os.Stat(filepath.Join(hostDir, stagedsecrets.EnvSecretsFile))
					if err != nil {
						t.Fatalf("stat staged file: %v", err)
					}
					if got := fi.Mode().Perm(); got != 0o600 {
						t.Errorf("staged file mode = %04o, want 0600", got)
					}
					if !strings.Contains(argvStr, stagedsecrets.EnvSecretsDirEnv+"="+containerEnvSecretsDir) {
						t.Errorf("%s argv missing %s=%s", rtKind, stagedsecrets.EnvSecretsDirEnv, containerEnvSecretsDir)
					}

					// Simulate sciontool init consuming and immediately unlinking the file.
					gotSecrets, err := stagedsecrets.TakeEnvSecrets(hostDir)
					if err != nil {
						t.Fatalf("TakeEnvSecrets: %v", err)
					}
					wantSecrets := map[string]string{
						"API_KEY":           canaryKey,
						"DATABASE_PASSWORD": canaryDB,
					}
					if !maps.Equal(gotSecrets, wantSecrets) {
						t.Errorf("staged secrets = %v, want %v", gotSecrets, wantSecrets)
					}
					if _, err := os.Lstat(filepath.Join(hostDir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("staged file still exists after TakeEnvSecrets: err=%v", err)
					}

					// Stop/Delete must remove the host staging directory.
					if cleanupAction == "stop" {
						if err := rt.Stop(context.Background(), RunRef{ID: id}); err != nil {
							t.Fatalf("Stop: %v", err)
						}
					} else {
						if err := rt.Delete(context.Background(), RunRef{ID: id}); err != nil {
							t.Fatalf("Delete: %v", err)
						}
					}
					if _, err := os.Stat(hostDir); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("host staging dir %s still exists after %s: err=%v", hostDir, cleanupAction, err)
					}
				})
			}
		})

		t.Run(rtKind+"_failed_launch_removes_host_dir", func(t *testing.T) {
			cliPath, argvLog, _ := makeFakeCLI(t, 1)
			var rt Runtime
			switch rtKind {
			case "docker":
				rt = &DockerRuntime{Command: cliPath}
			case "podman":
				rt = &PodmanRuntime{Command: cliPath}
			case "apple":
				rt = &AppleContainerRuntime{Command: cliPath}
			}
			cfg := RunConfig{
				Name:            "agent-envsec-fail-" + rtKind,
				Image:           "scion:test",
				HomeDir:         t.TempDir(),
				Workspace:       t.TempDir(),
				UnixUsername:    "scion",
				Harness:         &harness.Generic{},
				ResolvedSecrets: sampleSecrets,
			}
			if _, err := rt.Run(context.Background(), cfg); err == nil {
				t.Fatalf("%s Run expected failure, got nil", rtKind)
			}
			argvBytes, err := os.ReadFile(argvLog)
			if err != nil {
				t.Fatalf("read argv log: %v", err)
			}
			argvLines := strings.Split(strings.TrimSpace(string(argvBytes)), "\n")
			hostDir := extractHostStageDir(t, argvLines)
			if _, err := os.Stat(hostDir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("host staging dir %s still exists after failed launch: err=%v", hostDir, err)
			}
		})
	}
}

func TestHostEnvSecretsTracker_PostRestartInspectCleanup(t *testing.T) {
	dir, err := stagedsecrets.StageHostEnvSecretsDir(map[string]string{"API_KEY": "secret"})
	if err != nil {
		t.Fatalf("StageHostEnvSecretsDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	fakeCLI := filepath.Join(t.TempDir(), "fake-docker")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo %q\n  exit 0\nfi\nexit 0\n", dir)
	if err := os.WriteFile(fakeCLI, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Fresh tracker with empty in-memory map simulates broker restart.
	var tracker hostEnvSecretsTracker
	tracker.CleanupOrInspect(context.Background(), fakeCLI, "deadbeef1234")

	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staging dir %s still exists after inspect fallback cleanup: err=%v", dir, err)
	}
}

func TestBuildCommonRunArgs_StripsSpoofedEnvSecretsLabelAndVar(t *testing.T) {
	extractLabels := func(args []string) []string {
		var vals []string
		prefix := labelEnvSecretsStagingDir + "="
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--label" && strings.HasPrefix(args[i+1], prefix) {
				vals = append(vals, strings.TrimPrefix(args[i+1], prefix))
			}
		}
		return vals
	}
	extractEnvDir := func(args []string) []string {
		var vals []string
		prefix := stagedsecrets.EnvSecretsDirEnv + "="
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-e" && strings.HasPrefix(args[i+1], prefix) {
				vals = append(vals, strings.TrimPrefix(args[i+1], prefix))
			}
		}
		return vals
	}

	baseCfg := func(stagedDir string) RunConfig {
		return RunConfig{
			Name:                     "agent-spoof",
			Image:                    "scion:test",
			HomeDir:                  t.TempDir(),
			Workspace:                t.TempDir(),
			Harness:                  &harness.Generic{},
			UnixUsername:             "scion",
			Env:                      []string{stagedsecrets.EnvSecretsDirEnv + "=/evil"},
			Labels:                   map[string]string{labelEnvSecretsStagingDir: "/etc", "scion.caller_label": "ok"},
			Annotations:              map[string]string{labelEnvSecretsStagingDir: "/etc", "scion.caller_ann": "ok"},
			ResolvedSecrets:          []api.ResolvedSecret{{Name: "spoof", Type: "environment", Target: stagedsecrets.EnvSecretsDirEnv, Value: "/evil-secret"}},
			envSecretsHostStagingDir: stagedDir,
		}
	}

	t.Run("nothing_staged", func(t *testing.T) {
		args, err := buildCommonRunArgs(baseCfg(""))
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		if got := extractLabels(args); len(got) != 0 {
			t.Errorf("unexpected %s labels: %v", labelEnvSecretsStagingDir, got)
		}
		if got := extractEnvDir(args); len(got) != 0 {
			t.Errorf("unexpected %s env vars: %v", stagedsecrets.EnvSecretsDirEnv, got)
		}
		if got := collectStagedEnvSecrets(baseCfg("")); len(got) != 0 {
			t.Errorf("reserved %s leaked into collectStagedEnvSecrets: %v", stagedsecrets.EnvSecretsDirEnv, got)
		}
	})

	t.Run("dir_staged_emits_only_runtime_values", func(t *testing.T) {
		tmpDir := t.TempDir()
		resolvedTmpDir, err := filepath.EvalSymlinks(tmpDir)
		if err != nil {
			t.Fatalf("EvalSymlinks(%q): %v", tmpDir, err)
		}
		stagedDir := filepath.Join(tmpDir, stagedsecrets.HostEnvSecretsDirPrefix+"real")
		wantDir := filepath.Join(resolvedTmpDir, stagedsecrets.HostEnvSecretsDirPrefix+"real")
		args, err := buildCommonRunArgs(baseCfg(stagedDir))
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		if got := extractLabels(args); len(got) != 1 || got[0] != wantDir {
			t.Errorf("labels = %v, want [%s]", got, wantDir)
		}
		if got := extractEnvDir(args); len(got) != 1 || got[0] != containerEnvSecretsDir {
			t.Errorf("%s env = %v, want [%s]", stagedsecrets.EnvSecretsDirEnv, got, containerEnvSecretsDir)
		}
	})
}

func TestCollectStagedEnvSecrets_CollisionGuardsAndLastWins(t *testing.T) {
	cfg := RunConfig{
		Env: []string{"EXISTING_KEY=from-env", "BARE_KEY"},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "s1", Type: "environment", Target: "DUP_KEY", Value: "first"},
			{Name: "s2", Type: "", Target: "DUP_KEY", Value: "second"},
			{Name: "s3", Type: "environment", Target: "EXISTING_KEY", Value: "should-skip"},
			{Name: "s4", Type: "environment", Target: "BARE_KEY", Value: "should-skip"},
			{Name: "s5", Type: "environment", Target: SupplementalGIDsEnvVar, Value: "0"},
			{Name: "s6", Type: "environment", Target: MetadataInterceptionEnvVar, Value: "off"},
			{Name: "s7", Type: "environment", Target: MetadataInterceptionSourceEnvVar, Value: "fake"},
			{Name: "s8", Type: "environment", Target: stagedsecrets.EnvVar, Value: "forged-blob"},
			{Name: "s9", Type: "environment", Target: stagedsecrets.EnvSecretsDirEnv, Value: "/evil"},
			{Name: "s10", Type: "environment", Target: "SCION_HOST_UID", Value: "0"},
			{Name: "s11", Type: "file", Target: "/etc/secret", Value: "file-val"},
			{Name: "s12", Type: "on_demand", Target: "OD_KEY", Value: "od-val"},
			{Name: "s13", Type: "environment", Target: "", Value: "empty-target"},
		},
	}

	got := collectStagedEnvSecrets(cfg)
	want := map[string]string{"DUP_KEY": "second"}
	if !maps.Equal(got, want) {
		t.Errorf("collectStagedEnvSecrets = %v, want %v", got, want)
	}
}

// TestHubPremergedEnvSecrets_OmittedFromContainerArgsAndStaged verifies ADV-01:
// when the Hub pre-merges environment-type ResolvedSecrets into ResolvedEnv ->
// RunConfig.Env alongside RunConfig.ResolvedSecrets, the runtime stages those
// secrets into env-secrets.json and omits them from container `-e` args so
// values never appear in argv or `docker inspect Config.Env`. A config.Env
// entry with a different value (authoritative override) still wins and stays
// in `-e`.
func TestHubPremergedEnvSecrets_OmittedFromContainerArgsAndStaged(t *testing.T) {
	fakeContainerID := strings.Repeat("c", 64)
	canary := "hub-premerged-secret-canary-4773"

	makeFakeCLI := func(t *testing.T) (cliPath, argvLog, envLog string) {
		t.Helper()
		dir := t.TempDir()
		argvLog = filepath.Join(dir, "argv.txt")
		envLog = filepath.Join(dir, "env.txt")
		cliPath = filepath.Join(dir, "fake-cli")
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "run" ]; then
  printf '%%s\n' "$@" > %q
  env > %q
  echo %q
  exit 0
fi
exit 0
`, argvLog, envLog, fakeContainerID)
		if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return cliPath, argvLog, envLog
	}

	for _, rtKind := range []string{"docker", "podman", "apple"} {
		t.Run(rtKind, func(t *testing.T) {
			cliPath, argvLog, envLog := makeFakeCLI(t)
			var rt Runtime
			switch rtKind {
			case "docker":
				rt = &DockerRuntime{Command: cliPath}
			case "podman":
				rt = &PodmanRuntime{Command: cliPath}
			case "apple":
				rt = &AppleContainerRuntime{Command: cliPath}
			}

			cfg := RunConfig{
				Name:         "hub-premerged-" + rtKind,
				Image:        "scion:test",
				HomeDir:      t.TempDir(),
				Workspace:    t.TempDir(),
				UnixUsername: "scion",
				Harness:      &harness.Generic{},
				// Simulates httpdispatcher.go pre-merging ResolvedSecrets into
				// ResolvedEnv -> opts.Env -> RunConfig.Env, plus a plain env var
				// and an authoritative override for SCION_METADATA_MODE.
				Env: []string{
					"PLAIN_VAR=visible",
					"API_KEY=" + canary,
					"SCION_METADATA_MODE=block",
				},
				ResolvedSecrets: []api.ResolvedSecret{
					{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: canary, Source: "project"},
					{Name: "SCION_METADATA_MODE", Type: "environment", Target: "SCION_METADATA_MODE", Value: "passthrough", Source: "user"},
				},
			}

			id, err := rt.Run(context.Background(), cfg)
			if err != nil {
				t.Fatalf("%s Run: %v", rtKind, err)
			}
			defer func() { _ = rt.Delete(context.Background(), RunRef{ID: id}) }()

			argvBytes, err := os.ReadFile(argvLog)
			if err != nil {
				t.Fatal(err)
			}
			envBytes, err := os.ReadFile(envLog)
			if err != nil {
				t.Fatal(err)
			}
			argvStr := string(argvBytes)
			envStr := string(envBytes)

			if strings.Contains(argvStr, canary) || strings.Contains(argvStr, "API_KEY=") {
				t.Errorf("%s argv leaked Hub-premerged secret API_KEY:\n%s", rtKind, argvStr)
			}
			if strings.Contains(envStr, canary) {
				t.Errorf("%s CLI env leaked Hub-premerged secret API_KEY", rtKind)
			}
			if !strings.Contains(argvStr, "PLAIN_VAR=visible") {
				t.Errorf("%s argv missing PLAIN_VAR=visible", rtKind)
			}
			if !strings.Contains(argvStr, "SCION_METADATA_MODE=block") {
				t.Errorf("%s argv missing authoritative override SCION_METADATA_MODE=block", rtKind)
			}

			// Extract mount dir and verify API_KEY is staged while SCION_METADATA_MODE is not.
			argvLines := strings.Split(strings.TrimSpace(argvStr), "\n")
			suffix := ":" + containerEnvSecretsDir
			var hostDir string
			for i := 0; i < len(argvLines)-1; i++ {
				if argvLines[i] == "-v" && strings.HasSuffix(argvLines[i+1], suffix) {
					hostDir = strings.TrimSuffix(argvLines[i+1], suffix)
					break
				}
			}
			if hostDir == "" {
				t.Fatalf("%s argv missing bind mount for %s", rtKind, containerEnvSecretsDir)
			}
			got, err := stagedsecrets.TakeEnvSecrets(hostDir)
			if err != nil {
				t.Fatalf("TakeEnvSecrets: %v", err)
			}
			if got["API_KEY"] != canary {
				t.Errorf("staged API_KEY = %q, want %q", got["API_KEY"], canary)
			}
			if _, ok := got["SCION_METADATA_MODE"]; ok {
				t.Errorf("overridden SCION_METADATA_MODE must not be staged")
			}
		})
	}
}

// TestHostEnvSecretsTracker_CancelledCtxAndImageLabelSpoof verifies ADV-03 & ADV-09:
//  1. CleanupOrInspect still removes the staging dir even when caller ctx is cancelled;
//  2. CleanupOrInspect inspects daemon-enforced .Mounts (not .Config.Labels) and
//     RemoveHostEnvSecretsDir confines deletions to allowed staging roots, so a
//     host directory outside allowed roots cannot be deleted.
func TestHostEnvSecretsTracker_CancelledCtxAndImageLabelSpoof(t *testing.T) {
	t.Run("cancelled_ctx_still_cleans_up", func(t *testing.T) {
		dir, err := stagedsecrets.StageHostEnvSecretsDir(map[string]string{"API_KEY": "secret"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })

		fakeCLI := filepath.Join(t.TempDir(), "fake-docker")
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo %q\n  exit 0\nfi\nexit 0\n", dir)
		if err := os.WriteFile(fakeCLI, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var tracker hostEnvSecretsTracker
		tracker.CleanupOrInspect(ctx, fakeCLI, "deadbeef1234")
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("staging dir %s still exists after CleanupOrInspect with cancelled ctx: err=%v", dir, err)
		}
	})

	t.Run("spoofed_outside_dir_refused", func(t *testing.T) {
		outer, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		allowedTmp := filepath.Join(outer, "tmp")
		victimParent := filepath.Join(outer, "home")
		victimDir := filepath.Join(victimParent, stagedsecrets.HostEnvSecretsDirPrefix+"victim")
		for _, d := range []string{allowedTmp, victimParent, victimDir} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("TMPDIR", allowedTmp)

		// Even if an attacker could somehow return an arbitrary host path from
		// inspect/list, RemoveHostEnvSecretsDir refuses any path outside the
		// allowed staging roots.
		fakeCLI := filepath.Join(outer, "fake-docker")
		script := fmt.Sprintf("#!/bin/sh\necho %q\nexit 0\n", victimDir)
		if err := os.WriteFile(fakeCLI, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		var tracker hostEnvSecretsTracker
		tracker.CleanupOrInspect(context.Background(), fakeCLI, "deadbeef1234")
		if _, err := os.Stat(victimDir); err != nil {
			t.Errorf("victim dir outside allowed roots was removed: %v", err)
		}
	})

	t.Run("apple_post_restart_list_cleanup", func(t *testing.T) {
		dir, err := stagedsecrets.StageHostEnvSecretsDir(map[string]string{"API_KEY": "secret"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })

		fakeCLI := filepath.Join(t.TempDir(), "fake-container")
		listJSON := fmt.Sprintf(`[{"status":"running","configuration":{"id":"apple-1","labels":{%q:%q},"image":{"reference":"scion:test"}}}]`,
			labelEnvSecretsStagingDir, dir)
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"list\" ]; then\n  printf '%%s\\n' %q\n  exit 0\nfi\nexit 0\n", listJSON)
		if err := os.WriteFile(fakeCLI, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		// Fresh tracker with empty map simulates broker restart.
		var tracker hostEnvSecretsTracker
		tracker.CleanupAppleOrList(context.Background(), fakeCLI, "apple-1")
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Apple staging dir %s still exists after post-restart list cleanup: err=%v", dir, err)
		}
	})
}

func TestCollectStagedEnvSecrets_RefusedBareEnvDoesNotBlockSecret(t *testing.T) {
	// A bare refused host env var in config.Env (skipped by buildCommonRunArgs
	// via util.IsAgentRefusedHostEnvName) must not prevent an explicit
	// environment-type ResolvedSecret targeting the same name from staging.
	cfg := RunConfig{
		Env: []string{"SCION_AUTH_TOKEN"},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "tok", Type: "environment", Target: "SCION_AUTH_TOKEN", Value: "explicit-secret"},
		},
	}
	got := collectStagedEnvSecrets(cfg)
	if got["SCION_AUTH_TOKEN"] != "explicit-secret" {
		t.Errorf("collectStagedEnvSecrets = %v, want SCION_AUTH_TOKEN=explicit-secret", got)
	}
}

func TestResolvedAuthEnvSecrets_OmittedFromContainerArgsAndStaged(t *testing.T) {
	t.Run("resolved_secret_copied_into_resolved_auth_and_env", func(t *testing.T) {
		canaryAPIKey := "sk-ant-resolved-auth-canary-4773"
		cfg := RunConfig{
			Harness:      harness.New("claude"),
			Name:         "claude-auth-agent",
			UnixUsername: "scion",
			HomeDir:      t.TempDir(),
			Workspace:    t.TempDir(),
			Image:        "scion:test",
			RuntimeName:  "docker",
			// Simulates Hub dispatch + h.ResolveAuth: ANTHROPIC_API_KEY is
			// present in ResolvedSecrets, ResolvedAuth.EnvVars, AND config.Env.
			Env: []string{
				"ANTHROPIC_API_KEY=" + canaryAPIKey,
				"PLAIN_VAR=visible-value",
			},
			ResolvedAuth: &api.ResolvedAuth{
				Method: "anthropic-api-key",
				EnvVars: map[string]string{
					"ANTHROPIC_API_KEY":           canaryAPIKey,
					"SCION_HARNESS_SELECTED_AUTH": "anthropic-api-key",
				},
			},
			ResolvedSecrets: []api.ResolvedSecret{
				{
					Name:   "anthropic-key",
					Type:   "environment",
					Target: "ANTHROPIC_API_KEY",
					Value:  canaryAPIKey,
				},
			},
		}

		staged := collectStagedEnvSecrets(cfg)
		if staged["ANTHROPIC_API_KEY"] != canaryAPIKey {
			t.Fatalf("staged[ANTHROPIC_API_KEY] = %q, want %q", staged["ANTHROPIC_API_KEY"], canaryAPIKey)
		}

		stageDir, err := stageHostEnvSecretsDir("docker", staged)
		if err != nil {
			t.Fatalf("stageHostEnvSecretsDir: %v", err)
		}
		t.Cleanup(func() { stagedsecrets.RemoveHostEnvSecretsDir(stageDir) })
		cfg.envSecretsHostStagingDir = stageDir

		args, err := buildCommonRunArgs(cfg)
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}

		joined := strings.Join(args, "\n")
		if strings.Contains(joined, canaryAPIKey) {
			t.Errorf("container args leaked ANTHROPIC_API_KEY secret value:\n%s", joined)
		}
		if strings.Contains(joined, "ANTHROPIC_API_KEY=") {
			t.Errorf("container args emitted -e ANTHROPIC_API_KEY=... instead of staging:\n%s", joined)
		}
		if !strings.Contains(joined, "SCION_HARNESS_SELECTED_AUTH=anthropic-api-key") {
			t.Errorf("non-secret ResolvedAuth.EnvVars entry missing from args:\n%s", joined)
		}
		if !strings.Contains(joined, "PLAIN_VAR=visible-value") {
			t.Errorf("non-secret config.Env entry missing from args:\n%s", joined)
		}
		if !strings.Contains(joined, stagedsecrets.EnvSecretsDirEnv+"="+containerEnvSecretsDir) {
			t.Errorf("container args missing %s=%s:\n%s", stagedsecrets.EnvSecretsDirEnv, containerEnvSecretsDir, joined)
		}

		got, err := stagedsecrets.TakeEnvSecrets(stageDir)
		if err != nil {
			t.Fatalf("TakeEnvSecrets: %v", err)
		}
		if got["ANTHROPIC_API_KEY"] != canaryAPIKey {
			t.Errorf("staged env-secrets.json ANTHROPIC_API_KEY = %q, want %q", got["ANTHROPIC_API_KEY"], canaryAPIKey)
		}
	})

	t.Run("local_resolved_auth_without_resolved_secrets_unchanged", func(t *testing.T) {
		cfg := RunConfig{
			Harness:      harness.New("claude"),
			Name:         "claude-local-agent",
			UnixUsername: "scion",
			HomeDir:      t.TempDir(),
			Workspace:    t.TempDir(),
			Image:        "scion:test",
			RuntimeName:  "docker",
			ResolvedAuth: &api.ResolvedAuth{
				Method: "anthropic-api-key",
				EnvVars: map[string]string{
					"ANTHROPIC_API_KEY":           "local-host-auth-key",
					"SCION_HARNESS_SELECTED_AUTH": "anthropic-api-key",
				},
			},
		}

		args, err := buildCommonRunArgs(cfg)
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}

		joined := strings.Join(args, "\n")
		if !strings.Contains(joined, "ANTHROPIC_API_KEY=local-host-auth-key") {
			t.Errorf("local-mode ResolvedAuth.EnvVars entry missing from args:\n%s", joined)
		}
		if !strings.Contains(joined, "SCION_HARNESS_SELECTED_AUTH=anthropic-api-key") {
			t.Errorf("SCION_HARNESS_SELECTED_AUTH missing from args:\n%s", joined)
		}
	})
}
