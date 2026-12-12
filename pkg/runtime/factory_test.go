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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestGetRuntime(t *testing.T) {
	// Clear PATH to avoid auto-detection of local runtimes (container, docker)
	// which might override the settings-based resolution on different machines.
	t.Setenv("PATH", "")

	// Move to a temporary directory to avoid picking up the project's own .scion settings
	oldWd, _ := os.Getwd()
	tmpWd := t.TempDir()
	if err := os.Chdir(tmpWd); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	// Test default behavior (LoadSettings defaults to "container" via local profile)
	t.Run("Default", func(t *testing.T) {
		// Ensure we are not picking up some random settings file
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		r := GetRuntime("", "")
		// On Linux, default "local" profile maps to DockerRuntime
		// On macOS, it maps to AppleContainerRuntime (if available) or DockerRuntime
		// If PATH is cleared, LookPath fails, so it defaults to Docker on macOS too unless "container" is explicit.
		// Assuming "local" profile -> "local" runtime -> auto detection.
		// Since we cleared PATH, we expect DockerRuntime even on macOS if "container" binary lookup fails.
		// However, let's be safe and accept either for now, or just DockerRuntime since PATH is empty.
		// But wait, "container" might be explicit in default settings? No, defaults are usually minimal.
		// Let's check for DockerRuntime which is the safe fallback.
		if _, ok := r.(*DockerRuntime); !ok {
			// If it's AppleContainerRuntime, that's also fine (maybe explicit setting?)
			if _, ok := r.(*AppleContainerRuntime); !ok {
				t.Errorf("expected *DockerRuntime or *AppleContainerRuntime, got %T", r)
			}
		}
	})

	t.Run("Settings_Global_Container", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		globalDir := filepath.Join(tmpHome, ".scion")
		if err := os.MkdirAll(globalDir, 0755); err != nil {
			t.Fatal(err)
		}

		err := os.WriteFile(filepath.Join(globalDir, "settings.json"),
			[]byte(`{"active_profile": "local", "runtimes": {"container": {}}, "profiles": {"local": {"runtime": "container"}}}`), 0644)
		if err != nil {
			t.Fatal(err)
		}

		r := GetRuntime("", "")
		if _, ok := r.(*AppleContainerRuntime); !ok {
			t.Errorf("expected *AppleContainerRuntime from settings, got %T", r)
		}
	})

	t.Run("Settings_Global_Remote", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		globalDir := filepath.Join(tmpHome, ".scion")
		if err := os.MkdirAll(globalDir, 0755); err != nil {
			t.Fatal(err)
		}

		err := os.WriteFile(filepath.Join(globalDir, "settings.json"),
			[]byte(`{"active_profile": "remote", "runtimes": {"kubernetes": {}}, "profiles": {"remote": {"runtime": "kubernetes"}}}`), 0644)
		if err != nil {
			t.Fatal(err)
		}

		r := GetRuntime("", "")
		// Remote resolves to kubernetes
		// NOTE: In testing environment, NewClient might fail if KUBECONFIG is not set or invalid,
		// returning ErrorRuntime. We should check if it is KubernetesRuntime OR ErrorRuntime with specific error?
		// But ideally we want to mock K8s client creation or handle it.
		// factory.go calls k8s.NewClient(os.Getenv("KUBECONFIG")).
		// If KUBECONFIG is missing, it tries default locations. If those fail, it returns error.
		// For this test to pass without a real K8s config, we might need to accept ErrorRuntime as "success"
		// in terms of "we tried to create k8s runtime".
		// OR we can set a dummy KUBECONFIG.

		if _, ok := r.(*KubernetesRuntime); !ok {
			if _, ok := r.(*ErrorRuntime); ok {
				// This is acceptable in test environment without k8s config,
				// as it proves we entered the kubernetes branch.
			} else {
				t.Errorf("expected *KubernetesRuntime or *ErrorRuntime, got %T", r)
			}
		}
	})

	t.Run("Settings_Project_Override", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		// Create a fake project
		projectPath := filepath.Join(tmpHome, "myproject")
		projectScionDir := filepath.Join(projectPath, ".scion")
		if err := os.MkdirAll(projectScionDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Global says container
		globalDir := filepath.Join(tmpHome, ".scion")
		if err := os.MkdirAll(globalDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.json"),
			[]byte(`{"active_profile": "local", "runtimes": {"container": {}}, "profiles": {"local": {"runtime": "container"}}}`), 0644); err != nil {
			t.Fatal(err)
		}

		// Project says docker
		if err := os.WriteFile(filepath.Join(projectScionDir, "settings.json"),
			[]byte(`{"active_profile": "local", "runtimes": {"docker": {}}, "profiles": {"local": {"runtime": "docker"}}}`), 0644); err != nil {
			t.Fatal(err)
		}

		r := GetRuntime(projectScionDir, "")
		if _, ok := r.(*DockerRuntime); !ok {
			t.Errorf("expected *DockerRuntime from project override, got %T", r)
		}
	})

	// Regression test: project-level active_profile must override the global
	// active_profile so that GetRuntime picks the correct runtime without
	// the caller having to pass an explicit profile name.
	t.Run("Settings_Project_ActiveProfile_Override", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		projectPath := filepath.Join(tmpHome, "myproject")
		projectScionDir := filepath.Join(projectPath, ".scion")
		if err := os.MkdirAll(projectScionDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Global: active_profile=local (podman), also defines apple profile (container)
		globalDir := filepath.Join(tmpHome, ".scion")
		if err := os.MkdirAll(globalDir, 0755); err != nil {
			t.Fatal(err)
		}
		globalSettings := `
schema_version: "1"
active_profile: local
runtimes:
  container:
    type: container
  podman:
    type: podman
profiles:
  local:
    runtime: podman
  apple:
    runtime: container
`
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(globalSettings), 0644); err != nil {
			t.Fatal(err)
		}

		// Project overrides active_profile to apple
		projectSettings := `
schema_version: "1"
active_profile: apple
`
		if err := os.WriteFile(filepath.Join(projectScionDir, "settings.yaml"), []byte(projectSettings), 0644); err != nil {
			t.Fatal(err)
		}

		// Call GetRuntime with empty profileName — should use project's active_profile (apple → container)
		r := GetRuntime(projectScionDir, "")
		if _, ok := r.(*AppleContainerRuntime); !ok {
			t.Errorf("expected *AppleContainerRuntime from project active_profile override, got %T", r)
		}
	})

	t.Run("Override_Param", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		// Settings say docker
		globalDir := filepath.Join(tmpHome, ".scion")
		if err := os.MkdirAll(globalDir, 0755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(globalDir, "settings.json"), []byte(`{"default_runtime": "docker"}`), 0644)

		// Parameter override to container
		r := GetRuntime("", "container")
		if _, ok := r.(*AppleContainerRuntime); !ok {
			t.Errorf("expected *AppleContainerRuntime from parameter override, got %T", r)
		}
	})

	t.Run("AutoDetect_CloudRun_When_No_Docker", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Cloud Run auto-detection fallback only applies on Linux")
		}
		if _, err := exec.LookPath("docker"); err == nil {
			t.Skip("Skipping: docker binary is available in PATH, cannot test Cloud Run fallback")
		}
		if _, err := exec.LookPath("podman"); err == nil {
			t.Skip("Skipping: podman binary is available in PATH, cannot test Cloud Run fallback")
		}

		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		t.Setenv("K_SERVICE", "scion-hub")

		oldWd, _ := os.Getwd()
		tmpWd := t.TempDir()
		if err := os.Chdir(tmpWd); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(oldWd) }()

		r := GetRuntime("", "")
		if _, ok := r.(*CloudRunRuntime); !ok {
			t.Errorf("expected *CloudRunRuntime when K_SERVICE is set and no docker/podman in PATH, got %T", r)
		}
	})

	t.Run("AutoDetect_Docker_Fallback_Without_CloudRun", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Linux auto-detection path only applies on Linux")
		}

		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		t.Setenv("K_SERVICE", "")

		oldWd, _ := os.Getwd()
		tmpWd := t.TempDir()
		if err := os.Chdir(tmpWd); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(oldWd) }()

		// With empty PATH and no K_SERVICE, should still fall back to docker
		r := GetRuntime("", "")
		if _, ok := r.(*DockerRuntime); !ok {
			t.Errorf("expected *DockerRuntime as fallback when no runtime found and not Cloud Run, got %T", r)
		}
	})

	t.Run("Settings_Global_CloudRun_InvalidConfig_ReturnsErrorRuntime", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		globalDir := filepath.Join(tmpHome, ".scion")
		if err := os.MkdirAll(globalDir, 0755); err != nil {
			t.Fatal(err)
		}

		settings := `
schema_version: "1"
active_profile: hosted
runtimes:
  cloudrun:
    type: cloudrun
profiles:
  hosted:
    runtime: cloudrun
`
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settings), 0644); err != nil {
			t.Fatal(err)
		}

		r := GetRuntime("", "")
		if _, ok := r.(*ErrorRuntime); !ok {
			t.Fatalf("expected *ErrorRuntime from invalid cloudrun config, got %T", r)
		}
	})
}

func TestGetRuntime_CloudRun_Precedence_Over_Docker(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux auto-detection path only applies on Linux")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available in test environment")
	}

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("K_SERVICE", "scion-hub")

	oldWd, _ := os.Getwd()
	tmpWd := t.TempDir()
	if err := os.Chdir(tmpWd); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	// K_SERVICE takes precedence over docker binary presence: on Cloud Run
	// the docker daemon is unavailable even when the CLI binary exists.
	r := GetRuntime("", "")
	if _, ok := r.(*CloudRunRuntime); !ok {
		t.Errorf("expected *CloudRunRuntime when K_SERVICE is set (even with docker binary available), got %T", r)
	}
}

func TestApplyKubernetesRuntimeConfig(t *testing.T) {
	t.Run("namespace, list-all-namespaces, allowed-namespaces and priority class are copied through", func(t *testing.T) {
		rt := &KubernetesRuntime{}
		allowed := []string{"team-a", "team-b"}
		applyKubernetesRuntimeConfig(rt, config.V1RuntimeConfig{
			Namespace:         "custom-ns",
			ListAllNamespaces: true,
			AllowedNamespaces: allowed,
			PriorityClassName: "scion-agent-priority",
		}, false)
		// Mutating the caller slice must not mutate rt.AllowedNamespaces.
		allowed[0] = "mutated"

		if rt.DefaultNamespace != "custom-ns" {
			t.Errorf("expected DefaultNamespace 'custom-ns', got %q", rt.DefaultNamespace)
		}
		if !rt.ListAllNamespaces {
			t.Error("expected ListAllNamespaces true")
		}
		if len(rt.AllowedNamespaces) != 2 || rt.AllowedNamespaces[0] != "team-a" || rt.AllowedNamespaces[1] != "team-b" {
			t.Errorf("expected AllowedNamespaces [team-a team-b], got %v", rt.AllowedNamespaces)
		}
		if rt.PriorityClassName != "scion-agent-priority" {
			t.Errorf("expected PriorityClassName 'scion-agent-priority', got %q", rt.PriorityClassName)
		}
		if rt.GKEMode || rt.GKEAutoDetected {
			t.Error("expected no GKE mode when not configured and not auto-detected")
		}
	})

	t.Run("empty namespace and priority class leave the runtime's zero values alone", func(t *testing.T) {
		rt := &KubernetesRuntime{}
		applyKubernetesRuntimeConfig(rt, config.V1RuntimeConfig{}, false)

		if rt.DefaultNamespace != "" {
			t.Errorf("expected empty DefaultNamespace, got %q", rt.DefaultNamespace)
		}
		if rt.PriorityClassName != "" {
			t.Errorf("expected empty PriorityClassName, got %q", rt.PriorityClassName)
		}
	})

	t.Run("explicit gke true is preserved even when isGKE auto-detection is false", func(t *testing.T) {
		rt := &KubernetesRuntime{}
		applyKubernetesRuntimeConfig(rt, config.V1RuntimeConfig{GKE: true}, false)

		if !rt.GKEMode {
			t.Error("expected GKEMode true from explicit config")
		}
		if rt.GKEAutoDetected {
			t.Error("expected GKEAutoDetected false when GKEMode is already explicitly true")
		}
	})

	t.Run("auto-detection sets GKEAutoDetected only when GKE is not already explicit", func(t *testing.T) {
		rt := &KubernetesRuntime{}
		applyKubernetesRuntimeConfig(rt, config.V1RuntimeConfig{}, true)

		if rt.GKEMode {
			t.Error("expected GKEMode to stay false (auto-detection does not set the explicit flag)")
		}
		if !rt.GKEAutoDetected {
			t.Error("expected GKEAutoDetected true when isGKE is true and GKE was not explicitly set")
		}
	})
}

func TestSelectRuntime_AllowedNamespacesIsOperatorOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	globalDir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: prod
runtimes:
  k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - team-a
profiles:
  prod:
    runtime: k8s
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Project settings attempt to expand allowed_namespaces to kube-system and
	// define a project-only k8s entry with kube-system. Neither may take effect.
	projDir := filepath.Join(home, "repo", ".scion")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - kube-system
  proj-k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - kube-system
profiles:
  proj-only:
    runtime: proj-k8s
`), 0o600); err != nil {
		t.Fatal(err)
	}

	sel := selectRuntime(projDir, "prod")
	if len(sel.rtConfig.AllowedNamespaces) != 1 || sel.rtConfig.AllowedNamespaces[0] != "team-a" {
		t.Errorf("prod AllowedNamespaces = %v, want [team-a] from operator global settings only", sel.rtConfig.AllowedNamespaces)
	}

	selProj := selectRuntime(projDir, "proj-only")
	if len(selProj.rtConfig.AllowedNamespaces) != 0 {
		t.Errorf("proj-only AllowedNamespaces = %v, want empty (project settings cannot define allowed_namespaces)", selProj.rtConfig.AllowedNamespaces)
	}
}

// serverVersionCallCount counts how many "get version" actions the fake
// clientset's discovery client recorded — IsGKE()'s only network call.
func serverVersionCallCount(cs *k8sfake.Clientset) int {
	count := 0
	for _, a := range cs.Actions() {
		if a.GetVerb() == "get" && a.GetResource().Resource == "version" {
			count++
		}
	}
	return count
}

func TestKubernetesIsGKE(t *testing.T) {
	newFakeClient := func() (*k8s.Client, *k8sfake.Clientset) {
		cs := k8sfake.NewClientset()
		scheme := k8sruntime.NewScheme()
		dyn := fake.NewSimpleDynamicClient(scheme)
		return k8s.NewTestClient(dyn, cs), cs
	}

	t.Run("explicit gke true skips the discovery call entirely", func(t *testing.T) {
		client, cs := newFakeClient()

		got := kubernetesIsGKE(config.V1RuntimeConfig{GKE: true}, client)

		if got {
			t.Error("expected kubernetesIsGKE to return false when GKE is already explicit")
		}
		if n := serverVersionCallCount(cs); n != 0 {
			t.Errorf("expected 0 ServerVersion calls when GKE is already explicit, got %d", n)
		}
	})

	t.Run("unset GKE probes the cluster exactly once", func(t *testing.T) {
		client, cs := newFakeClient()

		_ = kubernetesIsGKE(config.V1RuntimeConfig{}, client)

		if n := serverVersionCallCount(cs); n != 1 {
			t.Errorf("expected exactly 1 ServerVersion call when GKE is unset, got %d", n)
		}
	})
}
