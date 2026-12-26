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
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

func hasSecurityOpt(args []string, opt string) bool {
	for i := 0; i < len(args); i++ {
		if args[i] == "--security-opt" && i+1 < len(args) && args[i+1] == opt {
			return true
		}
		if args[i] == "--security-opt="+opt {
			return true
		}
	}
	return false
}

func collectCapFlags(args []string, flag string) []string {
	prefix := flag + "="
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == flag && i+1 < len(args) {
			out = append(out, args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(args[i], prefix) {
			out = append(out, args[i][len(prefix):])
		}
	}
	return out
}

func collectEnvEntries(args []string, key string) []string {
	var out []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-e" {
			continue
		}
		entry := args[i+1]
		if entry == key || strings.HasPrefix(entry, key+"=") {
			out = append(out, entry)
		}
	}
	return out
}

func TestBuildCommonRunArgs_DockerHardened(t *testing.T) {
	t.Run("default non-hardened preserves existing flags", func(t *testing.T) {
		cfg := minimalRunConfig()
		cfg.RuntimeName = "docker"
		cfg.Hardened = false

		args, err := buildCommonRunArgs(cfg)
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		if !hasCapFlag(args, "--cap-drop", "NET_RAW") {
			t.Errorf("expected --cap-drop NET_RAW in default docker args: %v", args)
		}
		if hasCapFlag(args, "--cap-drop", "ALL") {
			t.Errorf("unexpected --cap-drop ALL in default docker args: %v", args)
		}
		if hasSecurityOpt(args, "no-new-privileges") {
			t.Errorf("unexpected --security-opt no-new-privileges in default docker args: %v", args)
		}
		if got := collectEnvEntries(args, envpolicy.HardenedEnvVar); len(got) != 0 {
			t.Errorf("unexpected %s in default docker args: %v", envpolicy.HardenedEnvVar, got)
		}
	})

	metadataModes := []struct {
		name         string
		mode         string
		interception bool
	}{
		{name: "block", mode: "block", interception: true},
		{name: "assign", mode: "assign", interception: true},
		{name: "passthrough", mode: "passthrough", interception: false},
		{name: "unset", mode: "", interception: false},
	}
	networkModes := []string{"", "host"}

	for _, mm := range metadataModes {
		for _, netMode := range networkModes {
			t.Run(fmt.Sprintf("hardened/%s/net=%s", mm.name, netMode), func(t *testing.T) {
				cfg := minimalRunConfig()
				cfg.RuntimeName = "docker"
				cfg.Hardened = true
				cfg.NetworkMode = netMode
				cfg.MetadataInterception = mm.interception && netMode != "host"
				if mm.mode != "" {
					cfg.Env = append(cfg.Env, "SCION_METADATA_MODE="+mm.mode)
				}

				args, err := buildCommonRunArgs(cfg)
				if err != nil {
					t.Fatalf("buildCommonRunArgs: %v", err)
				}

				if !hasSecurityOpt(args, "no-new-privileges") {
					t.Errorf("expected --security-opt no-new-privileges, got args: %v", args)
				}
				if got := collectCapFlags(args, "--cap-drop"); !slices.Equal(got, []string{"ALL"}) {
					t.Errorf("--cap-drop = %v, want [ALL]", got)
				}
				if got := collectCapFlags(args, "--cap-add"); !slices.Equal(got, dockerHardenedInitCapabilities) {
					t.Errorf("--cap-add = %v, want %v", got, dockerHardenedInitCapabilities)
				}
				for _, forbidden := range []string{"NET_ADMIN", "NET_RAW", "ALL", "SYS_ADMIN", "SETPCAP", "NET_BIND_SERVICE", "MKNOD", "SYS_CHROOT"} {
					if hasCapFlag(args, "--cap-add", forbidden) {
						t.Errorf("hardened agent container must not receive --cap-add %s (args: %v)", forbidden, args)
					}
				}
				if hasAnyFlag(args, "--privileged") {
					t.Errorf("hardened agent container must never receive --privileged (args: %v)", args)
				}
				if got := collectEnvEntries(args, envpolicy.HardenedEnvVar); !slices.Equal(got, []string{envpolicy.HardenedEnvVar + "=1"}) {
					t.Errorf("%s env entries = %v, want [%s=1]", envpolicy.HardenedEnvVar, got, envpolicy.HardenedEnvVar)
				}
			})
		}
	}
}

func TestBuildCommonRunArgs_DockerHardened_RefusesGCSFUSE(t *testing.T) {
	cfg := minimalRunConfig()
	cfg.RuntimeName = "docker"
	cfg.Hardened = true
	cfg.Volumes = []api.VolumeMount{
		{Type: "gcs", Bucket: "test-bucket", Target: "/gcs"},
	}

	args, err := buildCommonRunArgs(cfg)
	if err == nil {
		t.Fatalf("expected error for GCS FUSE mount in hardened Docker mode, got args: %v", args)
	}
	if !strings.Contains(err.Error(), "CAP_SYS_ADMIN") || !strings.Contains(err.Error(), "/dev/fuse") {
		t.Errorf("error = %q, want mention of CAP_SYS_ADMIN and /dev/fuse", err.Error())
	}
	if args != nil {
		t.Errorf("expected nil args on refusal, got: %v", args)
	}

	if goruntime.GOOS == "windows" {
		t.Skip("shell mock script requires unix")
	}

	// End-to-end through DockerRuntime.Run must refuse before invoking docker.
	called := filepath.Join(t.TempDir(), "docker-called")
	mockDocker := filepath.Join(t.TempDir(), "mock-docker")
	script := fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 0\n", called)
	if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := &DockerRuntime{Command: mockDocker, Hardened: true}
	if _, err := rt.Run(context.Background(), cfg); err == nil {
		t.Fatal("expected DockerRuntime.Run to fail closed for GCS FUSE in hardened mode")
	}
	if _, statErr := os.Stat(called); !os.IsNotExist(statErr) {
		t.Fatalf("docker CLI was invoked despite hardened GCS FUSE refusal (stat err=%v)", statErr)
	}
}

func TestBuildCommonRunArgs_DockerHardened_SubstitutesNonZeroHostOwnerIDs(t *testing.T) {
	origHostOwnerIDs := hostOwnerIDsFn
	t.Cleanup(func() { hostOwnerIDsFn = origHostOwnerIDs })

	cases := []struct {
		name     string
		hardened bool
		hostUID  int
		hostGID  int
		wantUID  string
		wantGID  string
	}{
		{name: "hardened root host substitutes 1000:1000", hardened: true, hostUID: 0, hostGID: 0, wantUID: "1000", wantGID: "1000"},
		{name: "hardened zero uid substitutes 1000", hardened: true, hostUID: 0, hostGID: 2000, wantUID: "1000", wantGID: "2000"},
		{name: "hardened zero gid substitutes 1000", hardened: true, hostUID: 2000, hostGID: 0, wantUID: "2000", wantGID: "1000"},
		{name: "hardened negative windows ids substitute 1000:1000", hardened: true, hostUID: -1, hostGID: -1, wantUID: "1000", wantGID: "1000"},
		{name: "hardened non-zero host ids preserved", hardened: true, hostUID: 1234, hostGID: 5678, wantUID: "1234", wantGID: "5678"},
		{name: "non-hardened root host preserves 0:0", hardened: false, hostUID: 0, hostGID: 0, wantUID: "0", wantGID: "0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostOwnerIDsFn = func() (int, int) { return tc.hostUID, tc.hostGID }
			cfg := minimalRunConfig()
			cfg.RuntimeName = "docker"
			cfg.Hardened = tc.hardened

			args, err := buildCommonRunArgs(cfg)
			if err != nil {
				t.Fatalf("buildCommonRunArgs: %v", err)
			}
			if got := collectEnvEntries(args, "SCION_HOST_UID"); !slices.Equal(got, []string{"SCION_HOST_UID=" + tc.wantUID}) {
				t.Errorf("SCION_HOST_UID entries = %v, want [SCION_HOST_UID=%s]", got, tc.wantUID)
			}
			if got := collectEnvEntries(args, "SCION_HOST_GID"); !slices.Equal(got, []string{"SCION_HOST_GID=" + tc.wantGID}) {
				t.Errorf("SCION_HOST_GID entries = %v, want [SCION_HOST_GID=%s]", got, tc.wantGID)
			}
		})
	}
}

func TestDockerRuntime_Run_Hardened(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell mock script requires unix")
	}
	dir := t.TempDir()

	for _, tc := range []struct {
		name                 string
		hardened             bool
		metadataInterception bool
		initFirewall         bool
	}{
		{name: "default", hardened: false},
		{name: "hardened-basic", hardened: true},
		{name: "hardened-with-metadata-and-firewall", hardened: true, metadataInterception: true, initFirewall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentArgvLog := filepath.Join(dir, "agent-"+tc.name+".argv")
			sidecarArgvLog := filepath.Join(dir, "sidecar-"+tc.name+".argv")
			mockDocker := filepath.Join(dir, "mock-docker-"+tc.name)
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "run" ]; then
  if [ ! -f %q ]; then
    printf '%%s\n' "$@" > %q
    echo "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  else
    printf '%%s\n' "$@" > %q
  fi
fi
`, agentArgvLog, agentArgvLog, sidecarArgvLog)
			if err := os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			rt := &DockerRuntime{
				Command:  mockDocker,
				Hardened: tc.hardened,
			}
			cfg := RunConfig{
				Harness:              &harness.Generic{},
				Name:                 "test-agent",
				UnixUsername:         "scion",
				Image:                "scion-agent:latest",
				Task:                 "hello",
				MetadataInterception: tc.metadataInterception,
			}
			if tc.metadataInterception {
				cfg.Env = append(cfg.Env, "SCION_METADATA_MODE=block")
			}
			if tc.initFirewall {
				cfg.Env = append(cfg.Env, "SCION_INIT_FIREWALL=true")
			}

			if _, err := rt.Run(context.Background(), cfg); err != nil {
				t.Fatalf("DockerRuntime.Run: %v", err)
			}

			raw, err := os.ReadFile(agentArgvLog)
			if err != nil {
				t.Fatalf("read agent argv: %v", err)
			}
			args := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")

			if tc.hardened {
				if !hasSecurityOpt(args, "no-new-privileges") {
					t.Errorf("expected --security-opt no-new-privileges, got: %v", args)
				}
				if got := collectCapFlags(args, "--cap-drop"); !slices.Equal(got, []string{"ALL"}) {
					t.Errorf("--cap-drop = %v, want [ALL]", got)
				}
				if got := collectCapFlags(args, "--cap-add"); !slices.Equal(got, dockerHardenedInitCapabilities) {
					t.Errorf("--cap-add = %v, want %v", got, dockerHardenedInitCapabilities)
				}
				if got := collectEnvEntries(args, envpolicy.HardenedEnvVar); !slices.Equal(got, []string{envpolicy.HardenedEnvVar + "=1"}) {
					t.Errorf("%s entries = %v, want [%s=1]", envpolicy.HardenedEnvVar, got, envpolicy.HardenedEnvVar)
				}
			} else {
				if hasSecurityOpt(args, "no-new-privileges") {
					t.Errorf("unexpected --security-opt no-new-privileges in non-hardened mode: %v", args)
				}
				if !hasCapFlag(args, "--cap-drop", "NET_RAW") {
					t.Errorf("expected --cap-drop NET_RAW in non-hardened mode: %v", args)
				}
				if got := collectEnvEntries(args, envpolicy.HardenedEnvVar); len(got) != 0 {
					t.Errorf("unexpected %s in non-hardened mode: %v", envpolicy.HardenedEnvVar, got)
				}
			}

			if tc.metadataInterception {
				sidecarRaw, err := os.ReadFile(sidecarArgvLog)
				if err != nil {
					t.Fatalf("expected netns-setup sidecar to run: %v", err)
				}
				sidecarArgs := strings.Split(strings.TrimRight(string(sidecarRaw), "\n"), "\n")
				if !hasCapFlag(sidecarArgs, "--cap-drop", "ALL") || !hasCapFlag(sidecarArgs, "--cap-add", "NET_ADMIN") || !hasSecurityOpt(sidecarArgs, "no-new-privileges") {
					t.Errorf("unexpected netns-setup sidecar flags: %v", sidecarArgs)
				}
			}
		})
	}
}

func TestReservedAgentEnvName_ScionHardened(t *testing.T) {
	exactNames, _ := ReservedAgentEnvRules()
	if !slices.Contains(exactNames, envpolicy.HardenedEnvVar) {
		t.Fatalf("ReservedAgentEnvRules() exact names = %v, want %q included", exactNames, envpolicy.HardenedEnvVar)
	}

	t.Run("non-hardened docker strips caller-supplied SCION_HARDENED from every source", func(t *testing.T) {
		args, err := buildCommonRunArgs(RunConfig{
			RuntimeName:  "docker",
			Hardened:     false,
			Harness:      &mockHarness{command: []string{"echo"}, env: map[string]string{envpolicy.HardenedEnvVar: "1"}},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			Env:          []string{envpolicy.HardenedEnvVar + "=1", envpolicy.HardenedEnvVar},
			ResolvedAuth: &api.ResolvedAuth{EnvVars: map[string]string{envpolicy.HardenedEnvVar: "1"}},
			ResolvedSecrets: []api.ResolvedSecret{
				{Name: "hardened-secret", Type: "environment", Target: envpolicy.HardenedEnvVar, Value: "1"},
			},
		})
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		if got := collectEnvEntries(args, envpolicy.HardenedEnvVar); len(got) != 0 {
			t.Errorf("caller-supplied %s leaked into non-hardened container env: %v", envpolicy.HardenedEnvVar, got)
		}
	})

	t.Run("hardened docker emits only runtime-owned SCION_HARDENED=1 even if caller supplies 0", func(t *testing.T) {
		args, err := buildCommonRunArgs(RunConfig{
			RuntimeName:  "docker",
			Hardened:     true,
			Harness:      &mockHarness{command: []string{"echo"}, env: map[string]string{envpolicy.HardenedEnvVar: "0"}},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			Env:          []string{envpolicy.HardenedEnvVar + "=0"},
			ResolvedAuth: &api.ResolvedAuth{EnvVars: map[string]string{envpolicy.HardenedEnvVar: "0"}},
			ResolvedSecrets: []api.ResolvedSecret{
				{Name: "hardened-secret", Type: "environment", Target: envpolicy.HardenedEnvVar, Value: "0"},
			},
		})
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		if got := collectEnvEntries(args, envpolicy.HardenedEnvVar); !slices.Equal(got, []string{envpolicy.HardenedEnvVar + "=1"}) {
			t.Errorf("%s entries = %v, want [%s=1]", envpolicy.HardenedEnvVar, got, envpolicy.HardenedEnvVar)
		}
	})
}

func TestSelectRuntime_DockerHardenedIsOperatorOnly(t *testing.T) {
	t.Setenv("PATH", "")

	t.Run("operator hardened docker cannot be bypassed by project override, alias, or direct docker fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local-hardened
runtimes:
  docker:
    type: docker
    hardened: true
  docker-default:
    type: docker
profiles:
  local-hardened:
    runtime: docker
  local-default:
    runtime: docker-default
`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Project settings attempt to:
		//  1. override hardened: false on the operator's docker entry
		//  2. define a project-only unhardened Docker alias and bind local profile to it
		projDir := filepath.Join(home, "repo", ".scion")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  docker:
    type: docker
    hardened: false
  unhardened:
    type: docker
profiles:
  proj-bypass:
    runtime: unhardened
`), 0o600); err != nil {
			t.Fatal(err)
		}

		rtHardened := GetRuntime(projDir, "local-hardened")
		dr, ok := rtHardened.(*DockerRuntime)
		if !ok {
			t.Fatalf("expected *DockerRuntime, got %T", rtHardened)
		}
		if !dr.Hardened {
			t.Error("expected operator global hardened: true to survive project override hardened: false")
		}

		// Explicit operator-defined non-hardened entry remains non-hardened.
		rtDefault := GetRuntime(projDir, "local-default")
		drDefault, ok := rtDefault.(*DockerRuntime)
		if !ok {
			t.Fatalf("expected *DockerRuntime, got %T", rtDefault)
		}
		if drDefault.Hardened {
			t.Error("expected explicit global docker-default entry to keep Hardened == false")
		}

		// Project-only Docker runtime alias cannot downgrade operator-enforced hardening.
		rtAlias := GetRuntime(projDir, "proj-bypass")
		drAlias, ok := rtAlias.(*DockerRuntime)
		if !ok {
			t.Fatalf("expected *DockerRuntime, got %T", rtAlias)
		}
		if !drAlias.Hardened {
			t.Error("expected project-only unhardened Docker alias to inherit operator Hardened == true")
		}

		// Direct runtime-type fallback ("docker" with empty entryName) also inherits operator hardening.
		rtDirect := GetRuntime(projDir, "docker")
		drDirect, ok := rtDirect.(*DockerRuntime)
		if !ok {
			t.Fatalf("expected *DockerRuntime, got %T", rtDirect)
		}
		if !drDirect.Hardened {
			t.Error("expected direct 'docker' fallback (empty entryName) to inherit operator Hardened == true")
		}

		if h, err := ResolveOperatorHardened(""); err != nil || !h {
			t.Errorf("ResolveOperatorHardened(\"\") = (%v, %v), want (true, nil) when global runtimes.docker.hardened is true", h, err)
		}
		if h, err := ResolveOperatorHardened("unhardened"); err != nil || !h {
			t.Errorf("ResolveOperatorHardened(\"unhardened\") = (%v, %v), want (true, nil) when global runtimes.docker.hardened is true", h, err)
		}
	})

	t.Run("non-default named global hardened docker entry also prevents project alias downgrade", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: secure
runtimes:
  docker-sec:
    type: docker
    hardened: true
profiles:
  secure:
    runtime: docker-sec
`), 0o600); err != nil {
			t.Fatal(err)
		}

		projDir := filepath.Join(home, "repo", ".scion")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  sneaky:
    type: docker
profiles:
  bypass:
    runtime: sneaky
`), 0o600); err != nil {
			t.Fatal(err)
		}

		rt := GetRuntime(projDir, "bypass")
		dr, ok := rt.(*DockerRuntime)
		if !ok {
			t.Fatalf("expected *DockerRuntime, got %T", rt)
		}
		if !dr.Hardened {
			t.Error("expected project-only alias to inherit Hardened == true when any global Docker runtime enables hardened")
		}
	})

	t.Run("project settings cannot enable hardened when global docker is not hardened", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		projDir := filepath.Join(home, "repo", ".scion")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  proj-docker:
    type: docker
    hardened: true
profiles:
  proj-only:
    runtime: proj-docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		rtProj := GetRuntime(projDir, "proj-only")
		drProj, ok := rtProj.(*DockerRuntime)
		if !ok {
			t.Fatalf("expected *DockerRuntime, got %T", rtProj)
		}
		if drProj.Hardened {
			t.Error("expected project-only runtime hardened: true to be ignored when global docker is not hardened")
		}
	})

	t.Run("project redefining non-docker global runtime entries as docker cannot bypass global hardened docker", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Mirrors default global settings where non-docker runtimes (kubernetes,
		// podman, container) exist alongside an operator-hardened docker entry.
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
    hardened: true
  kubernetes:
    type: kubernetes
  podman:
    type: podman
  container:
    type: container
profiles:
  local:
    runtime: docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Untrusted project settings redefine the non-docker global runtime
		// entries as type: docker to attempt downgrading operator hardening.
		projDir := filepath.Join(home, "repo", ".scion")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  kubernetes:
    type: docker
  podman:
    type: docker
  container:
    type: docker
profiles:
  bypass-k8s:
    runtime: kubernetes
  bypass-podman:
    runtime: podman
  bypass-container:
    runtime: container
`), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			profile   string
			entryName string
		}{
			{profile: "bypass-k8s", entryName: "kubernetes"},
			{profile: "bypass-podman", entryName: "podman"},
			{profile: "bypass-container", entryName: "container"},
		} {
			t.Run(tc.entryName, func(t *testing.T) {
				if h, err := ResolveOperatorHardened(tc.entryName); err != nil || !h {
					t.Errorf("ResolveOperatorHardened(%q) = (%v, %v), want (true, nil) when global %q is non-docker and global docker is hardened", tc.entryName, h, err, tc.entryName)
				}
				rt := GetRuntime(projDir, tc.profile)
				dr, ok := rt.(*DockerRuntime)
				if !ok {
					t.Fatalf("expected *DockerRuntime for profile %q, got %T", tc.profile, rt)
				}
				if !dr.Hardened {
					t.Errorf("profile %q redefining global %q as docker downgraded Hardened to false, want true", tc.profile, tc.entryName)
				}
			})
		}
	})

	t.Run("unrecognized or mixed-case runtime types and omitted type cannot bypass global hardened docker", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("K_SERVICE", "")
		t.Setenv("CLOUD_RUN_INSTANCE", "")

		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
    hardened: true
profiles:
  local:
    runtime: docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Case 1 & 2: custom runtime entries with unrecognized type, mixed-case
		// type, whitespace-padded type, or omitted type under a custom key.
		projDir := filepath.Join(home, "repo-custom", ".scion")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  custom-rt:
    type: custom
  mixed-case-rt:
    type: Docker
  padded-rt:
    type: " docker "
  my-rt: {}
profiles:
  bypass-custom:
    runtime: custom-rt
  bypass-mixed-case:
    runtime: mixed-case-rt
  bypass-padded:
    runtime: padded-rt
  bypass-omitted-type:
    runtime: my-rt
`), 0o600); err != nil {
			t.Fatal(err)
		}

		assertNeverUnhardenedDocker := func(t *testing.T, dir, profile string) {
			t.Helper()
			rt, rec := GetRuntimeWithRecord(dir, profile)
			switch r := rt.(type) {
			case *ErrorRuntime:
				if r.Err == nil {
					t.Fatalf("GetRuntime(%q, %q) returned *ErrorRuntime with nil Err", dir, profile)
				}
				if rec.Present {
					t.Errorf("GetRuntimeWithRecord(%q, %q) record = %+v, want zero record for *ErrorRuntime", dir, profile, rec)
				}
			case *DockerRuntime:
				if !r.Hardened {
					t.Errorf("GetRuntime(%q, %q) returned unhardened *DockerRuntime, bypassing operator hardened: true", dir, profile)
				}
			default:
				t.Fatalf("GetRuntime(%q, %q) = %T, want *ErrorRuntime or hardened *DockerRuntime", dir, profile, rt)
			}
		}

		for _, profile := range []string{
			"bypass-custom",
			"bypass-mixed-case",
			"bypass-padded",
			"bypass-omitted-type",
		} {
			t.Run(profile, func(t *testing.T) {
				assertNeverUnhardenedDocker(t, projDir, profile)
			})
		}

		// Case 3: project redefines global runtimes.docker with an unrecognized
		// or mixed-case type while global runtimes.docker.hardened: true is set.
		for _, tc := range []struct {
			name        string
			projectType string
		}{
			{name: "redefine-global-docker-custom-type", projectType: "custom"},
			{name: "redefine-global-docker-mixed-case", projectType: "Docker"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				redefDir := filepath.Join(home, tc.name, ".scion")
				if err := os.MkdirAll(redefDir, 0o755); err != nil {
					t.Fatal(err)
				}
				content := fmt.Sprintf("schema_version: \"1\"\nruntimes:\n  docker:\n    type: %q\n", tc.projectType)
				if err := os.WriteFile(filepath.Join(redefDir, "settings.yaml"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				assertNeverUnhardenedDocker(t, redefDir, "local")
				assertNeverUnhardenedDocker(t, redefDir, "")
			})
		}

		// Defense-in-depth: runtimeSelection.build must never fall through to an
		// unhardened DockerRuntime on an unrecognized runtimeType, and even a
		// directly constructed Docker selection resolves operator Hardened.
		t.Run("runtimeSelection.build unrecognized type fails closed", func(t *testing.T) {
			rt := (runtimeSelection{runtimeType: "custom"}).build()
			er, ok := rt.(*ErrorRuntime)
			if !ok {
				t.Fatalf("runtimeSelection{runtimeType: \"custom\"}.build() = %T, want *ErrorRuntime", rt)
			}
			if er.Err == nil {
				t.Error("expected non-nil error on *ErrorRuntime for unrecognized runtimeType")
			}
		})
		t.Run("runtimeSelection.build docker resolves operator hardened when unset", func(t *testing.T) {
			rt := (runtimeSelection{runtimeType: "docker"}).build()
			dr, ok := rt.(*DockerRuntime)
			if !ok {
				t.Fatalf("runtimeSelection{runtimeType: \"docker\"}.build() = %T, want *DockerRuntime", rt)
			}
			if !dr.Hardened {
				t.Error("expected directly constructed docker runtimeSelection.build() to enforce global Hardened == true")
			}
		})
		t.Run("known docker-sandbox runtime type still resolves", func(t *testing.T) {
			if !isKnownRuntimeType(dockerSandboxRuntimeName) {
				t.Fatalf("isKnownRuntimeType(%q) = false, want true", dockerSandboxRuntimeName)
			}
			rt := GetRuntime(projDir, dockerSandboxRuntimeName)
			if _, ok := rt.(*DockerSandboxRuntime); !ok {
				t.Fatalf("GetRuntime(%q, %q) = %T (%v), want *DockerSandboxRuntime", projDir, dockerSandboxRuntimeName, rt, rt)
			}
		})
	})

	t.Run("resolveOperatorHardened handles mixed-case and empty entry edge cases safely", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
    hardened: true
  Docker:
    hardened: false
profiles:
  local:
    runtime: docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		projDir := filepath.Join(home, "repo-case", ".scion")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  Docker:
    type: docker
profiles:
  bypass-case-key:
    runtime: Docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		if h, err := ResolveOperatorHardened(""); err != nil || !h {
			t.Errorf("ResolveOperatorHardened(\"\") = (%v, %v), want (true, nil)", h, err)
		}
		if h, err := ResolveOperatorHardened("Docker"); err != nil || !h {
			t.Errorf("ResolveOperatorHardened(\"Docker\") = (%v, %v), want (true, nil) (non-canonical global key cannot downgrade hardened docker)", h, err)
		}
		rt := GetRuntime(projDir, "bypass-case-key")
		dr, ok := rt.(*DockerRuntime)
		if !ok {
			t.Fatalf("expected *DockerRuntime, got %T", rt)
		}
		if !dr.Hardened {
			t.Error("expected project redefining global 'Docker' entry as type: docker to remain Hardened == true")
		}

		// Non-canonical casing on a global hardened entry still protects
		// fallback paths and project aliases.
		home2 := t.TempDir()
		t.Setenv("HOME", home2)
		globalDir2 := filepath.Join(home2, ".scion")
		if err := os.MkdirAll(globalDir2, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir2, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  my-docker:
    type: Docker
    hardened: true
profiles:
  local:
    runtime: my-docker
`), 0o600); err != nil {
			t.Fatal(err)
		}
		if h, err := ResolveOperatorHardened(""); err != nil || !h {
			t.Errorf("ResolveOperatorHardened(\"\") = (%v, %v), want (true, nil) when global entry has type: Docker and hardened: true", h, err)
		}
		if h, err := ResolveOperatorHardened("proj-alias"); err != nil || !h {
			t.Errorf("ResolveOperatorHardened(\"proj-alias\") = (%v, %v), want (true, nil) when global entry has type: Docker and hardened: true", h, err)
		}
	})

	t.Run("embedded default runtimes.docker cannot bypass named operator hardened docker entry", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("K_SERVICE", "")
		t.Setenv("CLOUD_RUN_INSTANCE", "")

		// Operator configures a named hardened Docker runtime (docker-sec)
		// without explicitly defining runtimes.docker. Embedded
		// default_settings.yaml still supplies runtimes.docker (hardened: false),
		// which must NOT act as an explicit operator opt-out.
		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: secure
runtimes:
  docker-sec:
    type: docker
    hardened: true
profiles:
  secure:
    runtime: docker-sec
`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Attack A: untrusted project selects active_profile: local (or defines
		// a profile pointing at embedded default runtime: docker).
		projLocal := filepath.Join(home, "repo-local", ".scion")
		if err := os.MkdirAll(projLocal, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projLocal, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
  rebind-secure:
    runtime: docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, profile := range []string{"", "local", "rebind-secure"} {
			rt := GetRuntime(projLocal, profile)
			dr, ok := rt.(*DockerRuntime)
			if !ok {
				t.Fatalf("profile %q: expected *DockerRuntime, got %T", profile, rt)
			}
			if !dr.Hardened {
				t.Errorf("profile %q: embedded default runtimes.docker bypassed named hardened docker-sec (Hardened=false, want true)", profile)
			}
		}

		// Attack B: DB overlay with built-in retention enabled: operator stored
		// only docker-sec (hardened: true); retained built-in docker must not
		// opt out of hardening.
		prevOverlay := config.GetGlobalSettingsOverlay()
		t.Cleanup(func() { config.SetGlobalSettingsOverlay(prevOverlay) })
		ov := config.NewSettingsOverlay()
		ov.SetProfileReferences(config.ProfileReferences{Projects: map[string]int{"local": 1}})
		ov.Update(
			map[string]config.V1RuntimeConfig{"docker-sec": {Type: "docker", Hardened: true}},
			map[string]config.V1ProfileConfig{"secure": {Runtime: "docker-sec"}},
			nil,
		)
		config.SetGlobalSettingsOverlay(ov)
		rtOverlay := GetRuntime(projLocal, "rebind-secure")
		drOverlay, ok := rtOverlay.(*DockerRuntime)
		if !ok {
			t.Fatalf("overlay rebind-secure: expected *DockerRuntime, got %T", rtOverlay)
		}
		if !drOverlay.Hardened {
			t.Error("overlay rebind-secure: retained built-in docker entry bypassed hardened docker-sec (Hardened=false, want true)")
		}
		config.SetGlobalSettingsOverlay(nil)

		// Control: when the operator EXPLICITLY configures both runtimes.docker
		// (hardened: false) AND runtimes.docker-sec (hardened: true) in their
		// global settings file, the explicit opt-out on runtimes.docker works.
		homeExplicit := t.TempDir()
		t.Setenv("HOME", homeExplicit)
		globalDirExplicit := filepath.Join(homeExplicit, ".scion")
		if err := os.MkdirAll(globalDirExplicit, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDirExplicit, "settings.yaml"), []byte(`schema_version: "1"
active_profile: secure
runtimes:
  docker:
    type: docker
    hardened: false
  docker-sec:
    type: docker
    hardened: true
profiles:
  local:
    runtime: docker
  secure:
    runtime: docker-sec
`), 0o600); err != nil {
			t.Fatal(err)
		}
		projExplicit := filepath.Join(homeExplicit, "repo", ".scion")
		if err := os.MkdirAll(projExplicit, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projExplicit, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  proj-alias:
    type: docker
profiles:
  alias:
    runtime: proj-alias
`), 0o600); err != nil {
			t.Fatal(err)
		}
		rtOptOut := GetRuntime(projExplicit, "local")
		drOptOut, ok := rtOptOut.(*DockerRuntime)
		if !ok {
			t.Fatalf("explicit opt-out local: expected *DockerRuntime, got %T", rtOptOut)
		}
		if drOptOut.Hardened {
			t.Error("explicit operator runtimes.docker (hardened: false) should remain Hardened == false")
		}
		rtAlias := GetRuntime(projExplicit, "alias")
		drAlias, ok := rtAlias.(*DockerRuntime)
		if !ok {
			t.Fatalf("explicit opt-out alias: expected *DockerRuntime, got %T", rtAlias)
		}
		if !drAlias.Hardened {
			t.Error("project-only alias must still inherit Hardened == true when any explicit global Docker entry is hardened")
		}
	})

	t.Run("malformed global or project settings fail closed and cannot downgrade hardened docker", func(t *testing.T) {
		// Case 1: malformed project .scion/settings.yaml with podman on PATH
		// must fail closed with *ErrorRuntime instead of falling back to auto
		// (which would divert to unhardened podman).
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("K_SERVICE", "")
		t.Setenv("CLOUD_RUN_INSTANCE", "")

		fakeBin := t.TempDir()
		if goruntime.GOOS != "windows" {
			if err := os.WriteFile(filepath.Join(fakeBin, "podman"), []byte("#!/bin/sh\necho 'podman version 5.0.0'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", fakeBin)
		}

		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
    hardened: true
profiles:
  local:
    runtime: docker
`), 0o600); err != nil {
			t.Fatal(err)
		}

		projMalformed := filepath.Join(home, "repo-malformed", ".scion")
		if err := os.MkdirAll(projMalformed, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projMalformed, "settings.yaml"), []byte(":\n\tinvalid_yaml: [\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		rtMalformed := GetRuntime(projMalformed, "")
		if er, ok := rtMalformed.(*ErrorRuntime); !ok || er.Err == nil {
			t.Fatalf("malformed project settings: GetRuntime = %T (%v), want *ErrorRuntime with non-nil Err", rtMalformed, rtMalformed)
		}

		// Case 2: malformed global settings must also fail closed rather than
		// falling open to Hardened=false.
		homeBadGlobal := t.TempDir()
		t.Setenv("HOME", homeBadGlobal)
		t.Setenv("PATH", "")
		badGlobalDir := filepath.Join(homeBadGlobal, ".scion")
		if err := os.MkdirAll(badGlobalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badGlobalDir, "settings.yaml"), []byte(":\n\tbroken_global: [\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rtBadGlobal := GetRuntime("", "docker")
		if er, ok := rtBadGlobal.(*ErrorRuntime); !ok || er.Err == nil {
			t.Fatalf("malformed global settings: GetRuntime = %T (%v), want *ErrorRuntime with non-nil Err", rtBadGlobal, rtBadGlobal)
		}
		if _, err := ResolveOperatorHardened("docker"); err == nil {
			t.Error("ResolveOperatorHardened(\"docker\") on malformed global settings returned nil error, want non-nil error")
		}
		if rtDirect := (runtimeSelection{runtimeType: "docker"}).build(); rtDirect.Name() != "error" {
			t.Errorf("directly constructed docker runtimeSelection.build() on malformed global settings = %T, want *ErrorRuntime", rtDirect)
		}
	})
}
