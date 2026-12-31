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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func sampleProvisionGitSSH() *api.ProvisionGitSSH {
	return &api.ProvisionGitSSH{
		Key:        "-----BEGIN OPENSSH PRIVATE KEY-----\nunit-test-key-secret-canary-98765\n-----END OPENSSH PRIVATE KEY-----\n",
		KnownHosts: "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n",
		Remote:     "git@github.com:org/repo.git",
		Version:    2,
	}
}

func TestDockerAndPodman_GitSSHHostTmpfsBindMountAndCleanup(t *testing.T) {
	// Requires a real host tmpfs (/dev/shm or $XDG_RUNTIME_DIR on tmpfs).
	if probe, err := stageHostGitSSHDir("docker", sampleProvisionGitSSH()); err != nil {
		t.Skipf("host tmpfs unavailable in test environment: %v", err)
	} else {
		_ = os.RemoveAll(probe)
	}

	fakeContainerID := strings.Repeat("a", 64)
	gitSSH := sampleProvisionGitSSH()
	keyRawCanary := "unit-test-key-secret-canary-98765"
	keyB64Canary := base64.StdEncoding.EncodeToString([]byte(gitSSH.Key))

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
		suffix := ":" + containerGitSSHSourceDir + ":ro"
		for i := 0; i < len(argvLines)-1; i++ {
			if argvLines[i] == "-v" && strings.HasSuffix(argvLines[i+1], suffix) {
				return strings.TrimSuffix(argvLines[i+1], suffix)
			}
		}
		t.Fatalf("missing read-only bind mount for %s in argv: %v", containerGitSSHSourceDir, argvLines)
		return ""
	}

	for _, rtKind := range []string{"docker", "podman"} {
		t.Run(rtKind+"_success_and_stop_delete_cleanup", func(t *testing.T) {
			for _, cleanupAction := range []string{"stop", "delete"} {
				t.Run(cleanupAction, func(t *testing.T) {
					cliPath, argvLog, envLog := makeFakeCLI(t, 0)
					var rt Runtime
					if rtKind == "docker" {
						rt = &DockerRuntime{Command: cliPath}
					} else {
						rt = &PodmanRuntime{Command: cliPath}
					}

					cfg := RunConfig{
						Name:      "agent-ssh-" + rtKind + "-" + cleanupAction,
						Image:     "scion:test",
						HomeDir:   t.TempDir(),
						Workspace: t.TempDir(),
						Harness:   &harness.Generic{},
						GitSSH:    gitSSH,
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

					// Key bytes (raw or base64) MUST NOT appear in argv or CLI env.
					for _, needle := range []string{keyRawCanary, keyB64Canary} {
						if strings.Contains(argvStr, needle) {
							t.Errorf("%s argv leaked key material", rtKind)
						}
						if strings.Contains(envStr, needle) {
							t.Errorf("%s CLI env leaked key material", rtKind)
						}
					}

					argvLines := strings.Split(strings.TrimSpace(argvStr), "\n")
					hostDir := extractHostStageDir(t, argvLines)

					// Verify host staging directory permissions and files while running.
					di, err := os.Stat(hostDir)
					if err != nil {
						t.Fatalf("stat host staging dir %s: %v", hostDir, err)
					}
					if got := di.Mode().Perm(); got != 0o700 {
						t.Errorf("host staging dir perm = %04o, want 0700", got)
					}
					idInfo, err := os.Stat(filepath.Join(hostDir, stagedsecrets.GitSSHKeyFile))
					if err != nil {
						t.Fatalf("stat staged id: %v", err)
					}
					if got := idInfo.Mode().Perm(); got != 0o400 {
						t.Errorf("staged id perm = %04o, want 0400", got)
					}

					// Verify container tmpfs mount + source/target env vars.
					if !strings.Contains(argvStr, "type=tmpfs,destination="+k8sMemDir) {
						t.Errorf("%s argv missing tmpfs mount for %s", rtKind, k8sMemDir)
					}
					if !strings.Contains(argvStr, stagedsecrets.GitSSHSourceDirEnv+"="+containerGitSSHSourceDir) {
						t.Errorf("%s argv missing %s", rtKind, stagedsecrets.GitSSHSourceDirEnv)
					}
					if !strings.Contains(argvStr, stagedsecrets.GitSSHDirEnv+"="+containerGitSSHDir) {
						t.Errorf("%s argv missing %s", rtKind, stagedsecrets.GitSSHDirEnv)
					}

					// Cleanup via Stop or Delete must remove the host tmpfs directory.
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
			if rtKind == "docker" {
				rt = &DockerRuntime{Command: cliPath}
			} else {
				rt = &PodmanRuntime{Command: cliPath}
			}
			cfg := RunConfig{
				Name:      "agent-ssh-fail-" + rtKind,
				Image:     "scion:test",
				HomeDir:   t.TempDir(),
				Workspace: t.TempDir(),
				Harness:   &harness.Generic{},
				GitSSH:    gitSSH,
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

		t.Run(rtKind+"_cleanup_across_broker_restart", func(t *testing.T) {
			for _, cleanupAction := range []string{"stop", "delete"} {
				t.Run(cleanupAction, func(t *testing.T) {
					dir := t.TempDir()
					labelFile := filepath.Join(dir, "label.txt")
					cliPath := filepath.Join(dir, "fake-cli-restart")
					script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "run" ]; then
  for arg in "$@"; do
    case "$arg" in
      %s=*)
        printf '%%s\n' "${arg#*=}" > %q
        ;;
    esac
  done
  echo %q
  exit 0
fi
if [ "$1" = "inspect" ]; then
  cat %q
  exit 0
fi
exit 0
`, labelGitSSHStagingDir, labelFile, fakeContainerID, labelFile)
					if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
						t.Fatalf("write fake CLI: %v", err)
					}

					var rtBefore, rtAfter RestartableRuntime
					if rtKind == "docker" {
						rtBefore = &DockerRuntime{Command: cliPath}
						rtAfter = &DockerRuntime{Command: cliPath}
					} else {
						rtBefore = &PodmanRuntime{Command: cliPath}
						rtAfter = &PodmanRuntime{Command: cliPath}
					}

					cfg := RunConfig{
						Name:      "agent-ssh-restart-" + rtKind + "-" + cleanupAction,
						Image:     "scion:test",
						HomeDir:   t.TempDir(),
						Workspace: t.TempDir(),
						Harness:   &harness.Generic{},
						GitSSH:    gitSSH,
					}
					id, err := rtBefore.Run(context.Background(), cfg)
					if err != nil {
						t.Fatalf("%s Run failed: %v", rtKind, err)
					}
					hostDirBytes, err := os.ReadFile(labelFile)
					if err != nil {
						t.Fatalf("read recorded label: %v", err)
					}
					hostDir := strings.TrimSpace(string(hostDirBytes))
					if hostDir == "" {
						t.Fatalf("expected %s label to be recorded", labelGitSSHStagingDir)
					}
					if _, err := os.Stat(hostDir); err != nil {
						t.Fatalf("expected host dir %s to exist before restart cleanup: %v", hostDir, err)
					}

					// Call Stop/Delete on a fresh runtime instance (empty in-memory tracker).
					if cleanupAction == "stop" {
						if err := rtAfter.Stop(context.Background(), RunRef{ID: id}); err != nil {
							t.Fatalf("Stop after restart: %v", err)
						}
					} else {
						if err := rtAfter.Delete(context.Background(), RunRef{ID: id}); err != nil {
							t.Fatalf("Delete after restart: %v", err)
						}
					}
					if _, err := os.Stat(hostDir); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("host staging dir %s still exists after broker restart + %s: err=%v", hostDir, cleanupAction, err)
					}
				})
			}
		})
	}
}

type RestartableRuntime interface {
	Run(ctx context.Context, config RunConfig) (string, error)
	Stop(ctx context.Context, ref RunRef) error
	Delete(ctx context.Context, ref RunRef) error
}

func TestKubernetesRuntime_GitSSHSecretVolumeSpecAndCleanup(t *testing.T) {
	t.Run("nfs_pod_spec_and_secret_creation", func(t *testing.T) {
		cs := fake.NewClientset()
		rt := &KubernetesRuntime{
			Client: &k8s.Client{Clientset: cs},
		}

		gitSSH := sampleProvisionGitSSH()
		cfg := RunConfig{
			Name:                 "agent-k8s-ssh",
			Image:                "scion:test",
			UnixUsername:         "scion",
			ProjectID:            "proj-1",
			Labels:               map[string]string{api.LabelRunID: "run-123"},
			GitSSH:               gitSSH,
			WorkspaceBackendName: "nfs",
			NFSPVClaimName:       "scion-workspaces",
			NFSSubPath:           "projects/proj-1/workspace",
			GitCloneForInit:      &api.GitCloneConfig{URL: gitSSH.Remote, Branch: "main"},
		}

		if err := rt.createGitSSHSecretWithHooks(context.Background(), "default", cfg.Name, cfg.GitSSH, cfg.Labels, launchHooks{}); err != nil {
			t.Fatalf("createGitSSHSecretWithHooks: %v", err)
		}
		names := k8sAgentObjectNames(cfg.Name, "run-123")
		sec, err := cs.CoreV1().Secrets("default").Get(context.Background(), names.GitSSH, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Get Secret %s: %v", names.GitSSH, err)
		}
		if string(sec.Data[stagedsecrets.GitSSHKeyFile]) != gitSSH.Key {
			t.Errorf("secret id mismatch")
		}
		if string(sec.Data[stagedsecrets.GitSSHKnownHostsFile]) != gitSSH.KnownHosts {
			t.Errorf("secret known_hosts mismatch")
		}
		if string(sec.Data[stagedsecrets.GitSSHRemoteFile]) != gitSSH.Remote+"\n" {
			t.Errorf("secret remote = %q, want %q", string(sec.Data[stagedsecrets.GitSSHRemoteFile]), gitSSH.Remote+"\n")
		}
		if !perRunNameMatches("Secret", names.GitSSH, cfg.Name, "run-123") {
			t.Errorf("perRunNameMatches failed for %s", names.GitSSH)
		}
		if pod, ok := podNameForAgentObject(agentGitSSHSecretPrefix + cfg.Name); !ok || pod != cfg.Name {
			t.Errorf("podNameForAgentObject(%s) = (%q, %v), want (%q, true)", agentGitSSHSecretPrefix+cfg.Name, pod, ok, cfg.Name)
		}

		pod, err := rt.buildPod("default", cfg)
		if err != nil {
			t.Fatalf("buildPod: %v", err)
		}

		var gitSSHVol *corev1.Volume
		for i := range pod.Spec.Volumes {
			if pod.Spec.Volumes[i].Name == k8sGitSSHVolume {
				gitSSHVol = &pod.Spec.Volumes[i]
				break
			}
		}
		if gitSSHVol == nil || gitSSHVol.Secret == nil {
			t.Fatalf("pod missing Secret volume %s", k8sGitSSHVolume)
		}
		if gitSSHVol.Secret.SecretName != names.GitSSH {
			t.Errorf("SecretName = %q, want %q", gitSSHVol.Secret.SecretName, names.GitSSH)
		}
		modes := map[string]int32{}
		for _, item := range gitSSHVol.Secret.Items {
			if item.Mode != nil {
				modes[item.Path] = *item.Mode
			}
		}
		if modes[stagedsecrets.GitSSHKeyFile] != 0o440 {
			t.Errorf("id mode = %04o, want 0440", modes[stagedsecrets.GitSSHKeyFile])
		}
		if modes[stagedsecrets.GitSSHKnownHostsFile] != 0o444 {
			t.Errorf("known_hosts mode = %04o, want 0444", modes[stagedsecrets.GitSSHKnownHostsFile])
		}
		if modes[stagedsecrets.GitSSHRemoteFile] != 0o444 {
			t.Errorf("remote mode = %04o, want 0444", modes[stagedsecrets.GitSSHRemoteFile])
		}

		mainC := pod.Spec.Containers[0]
		foundMainMount := false
		for _, vm := range mainC.VolumeMounts {
			if vm.Name == k8sGitSSHVolume && vm.MountPath == k8sGitSSHDir && vm.ReadOnly {
				foundMainMount = true
			}
		}
		if !foundMainMount {
			t.Errorf("main container missing read-only mount %s at %s", k8sGitSSHVolume, k8sGitSSHDir)
		}
		foundMainEnv := false
		for _, ev := range mainC.Env {
			if ev.Name == stagedsecrets.GitSSHDirEnv && ev.Value == k8sGitSSHDir {
				foundMainEnv = true
			}
		}
		if !foundMainEnv {
			t.Errorf("main container missing %s=%s", stagedsecrets.GitSSHDirEnv, k8sGitSSHDir)
		}

		foundInitMount := false
		foundInitEnv := false
		for _, ic := range pod.Spec.InitContainers {
			for _, vm := range ic.VolumeMounts {
				if vm.Name == k8sGitSSHVolume && vm.MountPath == k8sGitSSHDir && vm.ReadOnly {
					foundInitMount = true
				}
			}
			for _, ev := range ic.Env {
				if ev.Name == stagedsecrets.GitSSHDirEnv && ev.Value == k8sGitSSHDir {
					foundInitEnv = true
				}
			}
		}
		if !foundInitMount || !foundInitEnv {
			t.Errorf("workspace-provision init container missing git-ssh mount (%v) or env (%v)", foundInitMount, foundInitEnv)
		}
	})

	t.Run("local_backend_non_nfs_pod_spec", func(t *testing.T) {
		cs := fake.NewClientset()
		rt := &KubernetesRuntime{
			Client: &k8s.Client{Clientset: cs},
		}
		cfg := RunConfig{
			Name:         "agent-k8s-local",
			Image:        "scion:test",
			UnixUsername: "scion",
			GitSSH:       sampleProvisionGitSSH(),
		}
		pod, err := rt.buildPod("default", cfg)
		if err != nil {
			t.Fatalf("buildPod: %v", err)
		}
		foundVol := false
		for _, v := range pod.Spec.Volumes {
			if v.Name == k8sGitSSHVolume && v.Secret != nil && v.Secret.SecretName == agentGitSSHSecretPrefix+cfg.Name {
				foundVol = true
			}
		}
		if !foundVol {
			t.Errorf("local-backend pod missing Secret volume %s for %s", k8sGitSSHVolume, agentGitSSHSecretPrefix+cfg.Name)
		}
		foundEnv := false
		for _, ev := range pod.Spec.Containers[0].Env {
			if ev.Name == stagedsecrets.GitSSHDirEnv && ev.Value == k8sGitSSHDir {
				foundEnv = true
			}
		}
		if !foundEnv {
			t.Errorf("local-backend pod missing %s=%s", stagedsecrets.GitSSHDirEnv, k8sGitSSHDir)
		}
	})

	t.Run("fixed_name_cleanupAgentSecrets_and_Delete_without_runID", func(t *testing.T) {
		ctx := context.Background()
		for _, via := range []string{"cleanupAgentSecrets", "Delete"} {
			t.Run(via, func(t *testing.T) {
				cs := fake.NewClientset()
				rt := &KubernetesRuntime{
					Client:           &k8s.Client{Clientset: cs},
					DefaultNamespace: "default",
				}
				agentName := "agent-fixed-ssh"
				if err := rt.createGitSSHSecretWithHooks(ctx, "default", agentName, sampleProvisionGitSSH(), map[string]string{}, launchHooks{}); err != nil {
					t.Fatalf("createGitSSHSecretWithHooks: %v", err)
				}
				fixedName := k8sAgentObjectNames(agentName, "").GitSSH
				if _, err := cs.CoreV1().Secrets("default").Get(ctx, fixedName, metav1.GetOptions{}); err != nil {
					t.Fatalf("expected fixed Secret %s to exist before cleanup: %v", fixedName, err)
				}

				if via == "cleanupAgentSecrets" {
					rt.cleanupAgentSecrets(ctx, "default", agentName)
				} else {
					if err := rt.Delete(ctx, RunRef{ID: agentName}); err != nil {
						t.Fatalf("Delete: %v", err)
					}
				}

				if _, err := cs.CoreV1().Secrets("default").Get(ctx, fixedName, metav1.GetOptions{}); !k8serrors.IsNotFound(err) {
					t.Fatalf("expected fixed Secret %s to be deleted after %s, got err=%v", fixedName, via, err)
				}
			})
		}
	})

	t.Run("Run_creates_secret_and_rolls_back_on_pod_create_failure", func(t *testing.T) {
		ctx := context.Background()
		cs := fake.NewClientset()
		var createdSecretName string
		cs.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			ca := action.(k8stesting.CreateAction)
			sec := ca.GetObject().(*corev1.Secret)
			if strings.Contains(sec.Name, "git-ssh") {
				createdSecretName = sec.Name
			}
			return false, nil, nil
		})
		cs.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, errors.New("simulated pod create error")
		})

		rt := &KubernetesRuntime{
			Client:           &k8s.Client{Clientset: cs},
			DefaultNamespace: "default",
		}
		cfg := RunConfig{
			Name:         "agent-k8s-rollback",
			Image:        "scion:test",
			UnixUsername: "scion",
			Labels:       map[string]string{api.LabelRunID: "run-rb-1"},
			GitSSH:       sampleProvisionGitSSH(),
		}
		if _, err := rt.Run(ctx, cfg); err == nil {
			t.Fatal("expected Run to fail on simulated pod create error")
		}
		if createdSecretName == "" {
			t.Fatal("expected Run to create git-ssh Secret before pod create")
		}
		if _, err := cs.CoreV1().Secrets("default").Get(ctx, createdSecretName, metav1.GetOptions{}); !k8serrors.IsNotFound(err) {
			t.Fatalf("expected git-ssh Secret %s to be rolled back on pod create failure, got err=%v", createdSecretName, err)
		}
	})
}

func TestUnsupportedRuntimes_GitSSHRefusedWithTypedFailure(t *testing.T) {
	checkRefusal := func(t *testing.T, rt Runtime, name string) {
		t.Helper()
		home := t.TempDir()
		ws := t.TempDir()
		cfg := RunConfig{
			Name:      "agent-unsupported-" + name,
			Image:     "scion:test",
			HomeDir:   home,
			Workspace: ws,
			ProjectID: "proj-1",
			GitSSH:    sampleProvisionGitSSH(),
		}
		_, err := rt.Run(context.Background(), cfg)
		if err == nil {
			t.Fatalf("%s: expected error, got nil", name)
		}
		var lf *LaunchFailure
		if !errors.As(err, &lf) {
			t.Fatalf("%s: expected *LaunchFailure, got %T: %v", name, err, err)
		}
		if lf.Code != api.LaunchCodeGitSSHUnsupportedByRuntime {
			t.Errorf("%s: Code = %q, want %q", name, lf.Code, api.LaunchCodeGitSSHUnsupportedByRuntime)
		}
		if lf.Step != api.LaunchStepLaunching {
			t.Errorf("%s: Step = %q, want %q", name, lf.Step, api.LaunchStepLaunching)
		}
		for _, dir := range []string{home, ws} {
			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Errorf("%s: expected nothing written to %s, got %d entries", name, dir, len(entries))
			}
		}
	}

	t.Run("apple-container", func(t *testing.T) {
		checkRefusal(t, &AppleContainerRuntime{Command: "container"}, "apple-container")
	})
	t.Run("cloudrun", func(t *testing.T) {
		checkRefusal(t, &CloudRunRuntime{}, "cloudrun")
	})
	t.Run("cloudrun-sandbox", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &CloudRunSandboxRuntime{
			state: &sandboxStateStore{path: filepath.Join(stateDir, "state.json")},
		}
		checkRefusal(t, rt, "cloudrun-sandbox")
		if _, err := os.Stat(filepath.Join(stateDir, "state.json")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("cloudrun-sandbox wrote state file on refusal: %v", err)
		}
	})
	t.Run("substrate", func(t *testing.T) {
		checkRefusal(t, &SubstrateRuntime{}, "substrate")
	})
}

func TestBuildCommonRunArgs_StripsSpoofedGitSSHStagingDirLabel(t *testing.T) {
	extractStagingLabels := func(args []string) []string {
		var vals []string
		prefix := labelGitSSHStagingDir + "="
		for i := 0; i < len(args); i++ {
			if args[i] == "--label" && i+1 < len(args) {
				if strings.HasPrefix(args[i+1], prefix) {
					vals = append(vals, strings.TrimPrefix(args[i+1], prefix))
				}
				i++
			}
		}
		return vals
	}

	hasArgPair := func(args []string, flag, val string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag && args[i+1] == val {
				return true
			}
		}
		return false
	}

	baseCfg := func(stagedDir string) RunConfig {
		return RunConfig{
			Name:                 "agent-label-spoof",
			Image:                "scion:test",
			HomeDir:              t.TempDir(),
			Workspace:            t.TempDir(),
			Harness:              &harness.Generic{},
			UnixUsername:         "scion",
			Labels:               map[string]string{labelGitSSHStagingDir: "/etc", "scion.caller_label": "ok"},
			Annotations:          map[string]string{labelGitSSHStagingDir: "/etc", "scion.caller_ann": "ok"},
			gitSSHHostStagingDir: stagedDir,
		}
	}

	t.Run("nothing_staged_emits_no_staging_label", func(t *testing.T) {
		args, err := buildCommonRunArgs(baseCfg(""))
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		if got := extractStagingLabels(args); len(got) != 0 {
			t.Fatalf("expected no %s labels when nothing staged, got %v", labelGitSSHStagingDir, got)
		}
		if !hasArgPair(args, "--label", "scion.caller_label=ok") {
			t.Errorf("expected unrelated caller label to be preserved")
		}
		if !hasArgPair(args, "--label", "scion.caller_ann=ok") {
			t.Errorf("expected unrelated caller annotation to be preserved")
		}
	})

	t.Run("dir_staged_emits_only_runtime_path", func(t *testing.T) {
		tmpDir := t.TempDir()
		resolvedTmpDir, err := filepath.EvalSymlinks(tmpDir)
		if err != nil {
			t.Fatalf("EvalSymlinks(%q): %v", tmpDir, err)
		}
		stagedDir := filepath.Join(tmpDir, "scion-ssh-stage-real")
		wantDir := filepath.Join(resolvedTmpDir, "scion-ssh-stage-real")
		args, err := buildCommonRunArgs(baseCfg(stagedDir))
		if err != nil {
			t.Fatalf("buildCommonRunArgs: %v", err)
		}
		got := extractStagingLabels(args)
		if len(got) != 1 || got[0] != wantDir {
			t.Fatalf("expected exactly one %s label %q, got %v", labelGitSSHStagingDir, wantDir, got)
		}
	})
}
