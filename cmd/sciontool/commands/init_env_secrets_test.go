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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/supervisor"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
)

const stagedEnvSecretCanary = "placeholder-canary-env-secret-4773"

func TestTakeStagedEnvSecrets_DropsReservedNamesAndUnlinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stagedsecrets.WriteEnvSecretsFile(dir, map[string]string{
		stagedsecrets.EnvVar:                   "forged-blob",
		stagedsecrets.EnvSecretsDirEnv:         "/forged/dir",
		stagedsecrets.HubTokenStagedEnvVar:     "1",
		stagedsecrets.ResolvedAuthStagedEnvVar: "forged-nonce",
		"SCION_HOST_UID":                       "0",
		"SCION_TRANSPORT_TOKEN":                "forged-token",
		"BAD=NAME":                             "invalid",
		"API_KEY":                              stagedEnvSecretCanary,
	}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}

	got, err := takeStagedEnvSecrets(dir)
	if err != nil {
		t.Fatalf("takeStagedEnvSecrets: %v", err)
	}
	for _, blocked := range []string{
		stagedsecrets.EnvVar,
		stagedsecrets.EnvSecretsDirEnv,
		stagedsecrets.HubTokenStagedEnvVar,
		stagedsecrets.ResolvedAuthStagedEnvVar,
		"SCION_HOST_UID",
		"SCION_TRANSPORT_TOKEN",
		"BAD=NAME",
	} {
		if _, ok := got[blocked]; ok {
			t.Errorf("reserved or invalid key %q reached staged env secrets", blocked)
		}
	}
	if got["API_KEY"] != stagedEnvSecretCanary {
		t.Errorf("API_KEY = %q, want canary", got["API_KEY"])
	}
	if _, err := os.Lstat(filepath.Join(dir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("env secrets file still exists after takeStagedEnvSecrets: err=%v", err)
	}
}

func TestRunInit_StagedEnvSecretsReachHarnessOnlyAndUnlink(t *testing.T) {
	f := newRunInitStagedFixture(t)
	stageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
		"EXAMPLE_STAGED_SECRET":            stagedEnvSecretCanary,
		"OVERRIDE_LOWER":                   "from-staged-secret",
		stagedsecrets.HubTokenStagedEnvVar: "1",
	}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}

	t.Setenv("EXAMPLE_STAGED_SECRET", "")
	_ = os.Unsetenv("EXAMPLE_STAGED_SECRET")
	// Lower-precedence base env (e.g. ResolvedAuth or Harness.GetEnv) must be
	// overridden by the staged env secret in the harness child.
	t.Setenv("OVERRIDE_LOWER", "from-lower-layer")
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

	out := filepath.Join(t.TempDir(), "child-env")
	script := `printf '%s|%s|%s|%s' "${EXAMPLE_STAGED_SECRET:-absent}" "${OVERRIDE_LOWER:-absent}" "${SCION_STAGED_ENV_DIR:-absent}" "${SCION_HUB_TOKEN_STAGED:-absent}" > "$2"; sleep 0.5`
	if got := f.run(t, script, out); got != 0 {
		t.Fatalf("RunInit() = %d, want 0", got)
	}

	got := readFileString(t, out)
	want := stagedEnvSecretCanary + "|from-staged-secret|absent|absent"
	if got != want {
		t.Errorf("harness child env = %q, want %q", got, want)
	}
	// PID 1 must never have the secret or the staging dir path env var.
	if os.Getenv("EXAMPLE_STAGED_SECRET") != "" {
		t.Error("staged env secret leaked into init process environment")
	}
	if os.Getenv(stagedsecrets.EnvSecretsDirEnv) != "" {
		t.Errorf("%s was not unset in init process environment", stagedsecrets.EnvSecretsDirEnv)
	}
	// File must be unlinked before the harness even starts.
	if _, err := os.Lstat(filepath.Join(stageDir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged env secrets file still present after RunInit: err=%v", err)
	}
	// Secret value must never appear in init logs.
	if strings.Contains(f.readLog(), stagedEnvSecretCanary) {
		t.Error("sciontool log leaked staged env secret value")
	}
}

func TestRunInit_StagedEnvSecretsRefusesSymlinkFailClosed(t *testing.T) {
	f := newRunInitStagedFixture(t)
	stageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim.json")
	if err := os.WriteFile(victim, []byte(`{"env":{"API_KEY":"stolen"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(stageDir, stagedsecrets.EnvSecretsFile)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

	marker := filepath.Join(t.TempDir(), "ran")
	if got := f.run(t, `touch "$2"`, marker); got == 0 {
		t.Fatal("RunInit() = 0 on symlinked staged env secrets file, want non-zero fail-closed")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Error("harness ran despite symlinked staged env secrets file")
	}
}

func TestSupervisorEnvSecrets_HarnessGetsSecretsSSHAndOverlayPrecedence(t *testing.T) {
	cfg := supervisor.Config{
		EnvSecrets: map[string]string{
			"API_KEY":       stagedEnvSecretCanary,
			"FROM_AUTH":     "secret-wins-over-auth",
			"FROM_OVERLAY":  "secret-wins-over-overlay",
			"FROM_OVERRIDE": "secret-loses-to-hub-override",
		},
		EnvOverlay: map[string]string{
			"FROM_OVERLAY": "overlay-should-lose",
			"OVERLAY_ONLY": "overlay-val",
		},
		SecretOverrides: map[string]string{
			"FROM_OVERRIDE": "hub-override-wins",
		},
	}
	base := []string{"FROM_AUTH=auth-val", "PLAIN=keep"}

	child, err := supervisor.ChildEnv(cfg, base)
	if err != nil {
		t.Fatalf("ChildEnv: %v", err)
	}
	for _, want := range []string{
		"PLAIN=keep",
		"API_KEY=" + stagedEnvSecretCanary,
		"FROM_AUTH=secret-wins-over-auth",
		"FROM_OVERLAY=secret-wins-over-overlay",
		"OVERLAY_ONLY=overlay-val",
		"FROM_OVERRIDE=hub-override-wins",
	} {
		if !slices.Contains(child, want) {
			t.Errorf("ChildEnv missing %q; got %v", want, child)
		}
	}

	sshEnv, err := supervisor.SSHSessionEnv(cfg, base)
	if err != nil {
		t.Fatalf("SSHSessionEnv: %v", err)
	}
	for _, entry := range sshEnv {
		if strings.Contains(entry, stagedEnvSecretCanary) || strings.HasPrefix(entry, "API_KEY=") {
			t.Errorf("SSHSessionEnv leaked staged env secret: %q", entry)
		}
	}
}

func TestSupervisorEnvSecrets_DoesNotClobberIdentityOrExtraPath(t *testing.T) {
	cfg := supervisor.Config{
		UID:      1000,
		GID:      1000,
		Username: "scion",
		EnvSecrets: map[string]string{
			"HOME":    "/evil-home",
			"USER":    "evil-user",
			"LOGNAME": "evil-logname",
			"PATH":    "/secret/bin",
			"API_KEY": stagedEnvSecretCanary,
		},
	}
	base := []string{
		"PATH=/usr/bin",
		"SCION_EXTRA_PATH=/opt/extra/bin",
		"SCION_APPEND_PATH=/opt/append/bin",
	}

	child, err := supervisor.ChildEnv(cfg, base)
	if err != nil {
		t.Fatalf("ChildEnv: %v", err)
	}
	for _, want := range []string{
		"HOME=/home/scion",
		"USER=scion",
		"LOGNAME=scion",
		"PATH=/opt/extra/bin:/secret/bin:/opt/append/bin",
		"API_KEY=" + stagedEnvSecretCanary,
	} {
		if !slices.Contains(child, want) {
			t.Errorf("ChildEnv missing %q; got %v", want, child)
		}
	}
}

func TestTakeStagedEnvSecrets_AbsentFileLogsWarning(t *testing.T) {
	f := newRunInitStagedFixture(t)
	emptyStageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, emptyStageDir)

	out := filepath.Join(t.TempDir(), "child-ok")
	if got := f.run(t, `echo ok > "$2"; sleep 0.5`, out); got != 0 {
		t.Fatalf("RunInit() = %d, want 0 when staged env file is already consumed", got)
	}
	if !strings.Contains(f.readLog(), "Staged environment secrets file is absent") {
		t.Errorf("expected warning in log when %s is set but file is absent; log:\n%s",
			stagedsecrets.EnvSecretsDirEnv, f.readLog())
	}
}

func TestInitFirewallRequestedWithEnv_HonorsStagedSecret(t *testing.T) {
	t.Setenv(initFirewallEnv, "false")
	on, err := initFirewallRequestedWithEnv(map[string]string{initFirewallEnv: "true"})
	if err != nil || !on {
		t.Errorf("initFirewallRequestedWithEnv(staged=true) = (%v, %v), want (true, nil)", on, err)
	}

	t.Setenv(initFirewallEnv, "true")
	on, err = initFirewallRequestedWithEnv(map[string]string{initFirewallEnv: "false"})
	if err != nil || on {
		t.Errorf("initFirewallRequestedWithEnv(staged=false) = (%v, %v), want (false, nil)", on, err)
	}
}
