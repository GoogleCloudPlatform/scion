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

package runtimebroker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestAuxiliaryRuntimeIdentity_KubernetesContextAndNamespace covers the core
// disambiguating fields for Kubernetes: two different (context, namespace)
// pairs must produce different identities, and the same pair must produce
// the same identity even from two distinct *KubernetesRuntime values.
func TestAuxiliaryRuntimeIdentity_KubernetesContextAndNamespace(t *testing.T) {
	a1 := fakeKubernetesRuntime("cluster-a", "ns-a")
	a2 := fakeKubernetesRuntime("cluster-a", "ns-a")
	b := fakeKubernetesRuntime("cluster-b", "ns-a")
	c := fakeKubernetesRuntime("cluster-a", "ns-c")

	if got := auxiliaryRuntimeIdentity(a1); got != auxiliaryRuntimeIdentity(a2) {
		t.Fatalf("expected identical (context,namespace) to produce the same identity, got %q vs %q", got, auxiliaryRuntimeIdentity(a2))
	}
	if auxiliaryRuntimeIdentity(a1) == auxiliaryRuntimeIdentity(b) {
		t.Fatal("expected different contexts to produce different identities")
	}
	if auxiliaryRuntimeIdentity(a1) == auxiliaryRuntimeIdentity(c) {
		t.Fatal("expected different namespaces to produce different identities")
	}
}

// TestAuxiliaryRuntimeIdentity_CanonicalNameNotSettingsSpelling asserts that
// the identity's type component is exactly the resolved runtime's own
// Name() ("kubernetes"), not a settings-level spelling such as "k8s".
// runtime.GetRuntime accepts both spellings for the same concrete
// *KubernetesRuntime type, so a caller that (incorrectly) built the identity
// from the settings string instead of Name() would produce two different
// identities for one cluster; auxiliaryRuntimeIdentity takes only the
// resolved runtime, so there is no settings string to read in the first
// place. The exact expected string pins the type component to Name()
// specifically, not just to "whatever this function happens to return
// deterministically".
func TestAuxiliaryRuntimeIdentity_CanonicalNameNotSettingsSpelling(t *testing.T) {
	rt := fakeKubernetesRuntime("cluster-a", "ns-a")
	if got, want := rt.Name(), "kubernetes"; got != want {
		t.Fatalf("sanity check failed: KubernetesRuntime.Name() = %q, want %q", got, want)
	}
	want := "kubernetes|context=cluster-a|namespace=ns-a"
	if got := auxiliaryRuntimeIdentity(rt); got != want {
		t.Fatalf("identity = %q, want %q", got, want)
	}
}

// TestAuxiliaryRuntimeIdentity_DockerHost asserts that DockerRuntime.Host,
// which is assigned from settings but never read back by DockerRuntime (no
// -H/--host flag, no DOCKER_HOST wiring), cannot distinguish one reachable
// Docker daemon from another — every instance below must collapse to the
// same bare-type identity as a generic Runtime double that doesn't model a
// host at all (e.g. a mock standing in for the broker's own default
// runtime), including two different, unnormalized spellings of the same
// local socket.
func TestAuxiliaryRuntimeIdentity_DockerHost(t *testing.T) {
	local := &runtime.DockerRuntime{}
	mockDefault := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	explicitSocket := &runtime.DockerRuntime{Host: "unix:///var/run/docker.sock"}
	differentSpelling := &runtime.DockerRuntime{Host: "/var/run/docker.sock"}
	remote := &runtime.DockerRuntime{Host: "tcp://remote-host:2375"}

	want := auxiliaryRuntimeIdentity(mockDefault)
	for _, rt := range []*runtime.DockerRuntime{local, explicitSocket, differentSpelling, remote} {
		if got := auxiliaryRuntimeIdentity(rt); got != want {
			t.Fatalf("expected Host to be ignored for Docker identity (host=%q), got %q, want %q", rt.Host, got, want)
		}
	}
}

// TestAuxiliaryRuntimeIdentity_PodmanHost mirrors the Docker case for Podman:
// Host is likewise never read back by PodmanRuntime, so it cannot distinguish
// instances either.
func TestAuxiliaryRuntimeIdentity_PodmanHost(t *testing.T) {
	local := &runtime.PodmanRuntime{}
	remoteA := &runtime.PodmanRuntime{Host: "ssh://host-a"}
	remoteB := &runtime.PodmanRuntime{Host: "ssh://host-b"}

	if auxiliaryRuntimeIdentity(local) != "podman" {
		t.Fatalf("expected bare 'podman' identity for a hostless runtime, got %q", auxiliaryRuntimeIdentity(local))
	}
	if got, want := auxiliaryRuntimeIdentity(remoteA), "podman"; got != want {
		t.Fatalf("expected Host to be ignored for Podman identity, got %q, want %q", got, want)
	}
	if auxiliaryRuntimeIdentity(remoteA) != auxiliaryRuntimeIdentity(remoteB) {
		t.Fatal("expected different Podman hosts to collapse to the same identity")
	}
}

// TestAuxiliaryRuntimeIdentity_CloudRunProjectAndLocation asserts that Cloud
// Run keeps the bare type identity like any other runtime with no stable
// per-instance config today: an unresolved (auto-detected) instance and
// instances with different explicit project/location all match a generic
// type-only double. ProjectID/Location are resolved lazily from GCE metadata
// on an auto-detected instance's first API call, under a mutex that
// auxiliaryRuntimeIdentity does not hold, so an identity built from those
// fields would be unsynchronized with that resolution and would also change
// value out from under an already-registered entry once it completed.
func TestAuxiliaryRuntimeIdentity_CloudRunProjectAndLocation(t *testing.T) {
	autoDetected, err := runtime.NewCloudRunRuntime(&config.CloudRunConfig{})
	if err != nil {
		t.Fatal(err)
	}
	mockDefault := &runtime.MockRuntime{NameFunc: func() string { return "cloudrun" }}

	projA, err := runtime.NewCloudRunRuntime(&config.CloudRunConfig{ProjectID: "proj-a", Location: "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	projB, err := runtime.NewCloudRunRuntime(&config.CloudRunConfig{ProjectID: "proj-b", Location: "us-central1"})
	if err != nil {
		t.Fatal(err)
	}

	want := auxiliaryRuntimeIdentity(mockDefault)
	for _, rt := range []runtime.Runtime{autoDetected, projA, projB} {
		if got := auxiliaryRuntimeIdentity(rt); got != want {
			t.Fatalf("expected Cloud Run identity to stay type-only regardless of project/location, got %q, want %q", got, want)
		}
	}
}

// TestAuxiliaryRuntimeIdentity_DefaultFallback covers a runtime type with no
// per-instance identity fields modeled (e.g. Apple container, Cloud Run
// Sandbox, or any generic double): identity is the bare type name, and two
// different types never collide.
func TestAuxiliaryRuntimeIdentity_DefaultFallback(t *testing.T) {
	a := &runtime.MockRuntime{NameFunc: func() string { return "container" }}
	b := &runtime.MockRuntime{NameFunc: func() string { return "cloudrun-sandbox" }}

	if got, want := auxiliaryRuntimeIdentity(a), "container"; got != want {
		t.Fatalf("identity = %q, want %q", got, want)
	}
	if auxiliaryRuntimeIdentity(a) == auxiliaryRuntimeIdentity(b) {
		t.Fatal("expected different types to produce different identities")
	}
}

// TestAuxiliaryRuntimeIdentity_InClusterContextIsOpaque asserts that
// auxiliaryRuntimeIdentity reads k8s.Client.CurrentContext through
// unmodified, including the in-cluster sentinel value "in-cluster". Context
// resolution (in-cluster detection setting it to "in-cluster";
// loadClientConfig resolving an empty configured context to the
// kubeconfig's current-context name) happens before auxiliaryRuntimeIdentity
// ever sees the value, so this function only needs to trust whatever
// CurrentContext already holds, not interpret it.
func TestAuxiliaryRuntimeIdentity_InClusterContextIsOpaque(t *testing.T) {
	rt := &runtime.KubernetesRuntime{
		Client:           &k8s.Client{CurrentContext: "in-cluster"},
		DefaultNamespace: "scion",
	}
	want := "kubernetes|context=in-cluster|namespace=scion"
	if got := auxiliaryRuntimeIdentity(rt); got != want {
		t.Fatalf("identity = %q, want %q", got, want)
	}
}

// TestAuxiliaryRuntimeIdentity_SubstrateEndpoint verifies that Substrate
// runtimes are disambiguated by their normalized api_endpoint so distinct
// operator profiles targeting the same cluster share one identity while
// profiles targeting different clusters stay separate for boot recovery and
// template GC scheduling.
func TestAuxiliaryRuntimeIdentity_SubstrateEndpoint(t *testing.T) {
	a1 := runtime.NewSubstrateRuntimeForTest(nil, nil, nil, config.V1SubstrateConfig{APIEndpoint: "api.cluster-a:443"})
	a2 := runtime.NewSubstrateRuntimeForTest(nil, nil, nil, config.V1SubstrateConfig{APIEndpoint: "  API.CLUSTER-A:443  "})
	a3 := runtime.NewSubstrateRuntimeForTest(nil, nil, nil, config.V1SubstrateConfig{APIEndpoint: "dns:///api.cluster-a:443"})
	b := runtime.NewSubstrateRuntimeForTest(nil, nil, nil, config.V1SubstrateConfig{APIEndpoint: "api.cluster-b:443"})
	empty := runtime.NewSubstrateRuntimeForTest(nil, nil, nil, config.V1SubstrateConfig{})

	if got, want := auxiliaryRuntimeIdentity(a1), "substrate|api=api.cluster-a:443"; got != want {
		t.Fatalf("identity(a1) = %q, want %q", got, want)
	}
	if auxiliaryRuntimeIdentity(a1) != auxiliaryRuntimeIdentity(a2) {
		t.Fatalf("expected normalized endpoints to match: %q vs %q", auxiliaryRuntimeIdentity(a1), auxiliaryRuntimeIdentity(a2))
	}
	if auxiliaryRuntimeIdentity(a1) != auxiliaryRuntimeIdentity(a3) {
		t.Fatalf("expected dns:/// prefix to normalize to bare endpoint: %q vs %q", auxiliaryRuntimeIdentity(a1), auxiliaryRuntimeIdentity(a3))
	}
	if auxiliaryRuntimeIdentity(a1) == auxiliaryRuntimeIdentity(b) {
		t.Fatal("expected different Substrate endpoints to produce different identities")
	}
	if got, want := auxiliaryRuntimeIdentity(empty), "substrate"; got != want {
		t.Fatalf("identity(empty endpoint) = %q, want %q", got, want)
	}
}

func TestAuxiliaryRuntimeIdentity_AllowedAndListAllNamespaces(t *testing.T) {
	restricted := fakeKubernetesRuntime("cluster-a", "ns-a")
	permissive := fakeKubernetesRuntime("cluster-a", "ns-a")
	permissive.AllowedNamespaces = []string{"team-b", "team-a", "team-a", " "}
	permissiveSame := fakeKubernetesRuntime("cluster-a", "ns-a")
	permissiveSame.AllowedNamespaces = []string{"team-a", "team-b"}
	listAll := fakeKubernetesRuntime("cluster-a", "ns-a")
	listAll.ListAllNamespaces = true

	if auxiliaryRuntimeIdentity(restricted) == auxiliaryRuntimeIdentity(permissive) {
		t.Errorf("restricted and permissive runtimes must not collide: both got %q", auxiliaryRuntimeIdentity(restricted))
	}
	if auxiliaryRuntimeIdentity(restricted) == auxiliaryRuntimeIdentity(listAll) {
		t.Errorf("ListAllNamespaces=false and true must not collide: both got %q", auxiliaryRuntimeIdentity(restricted))
	}
	if got, want := auxiliaryRuntimeIdentity(permissive), auxiliaryRuntimeIdentity(permissiveSame); got != want {
		t.Errorf("canonical AllowedNamespaces should produce identical identities: %q vs %q", got, want)
	}
}

func TestRuntimeMatchesProfile_AllowedAndListAllNamespaces(t *testing.T) {
	permissiveDefault := fakeKubernetesRuntime("cluster-a", "ns-a")
	permissiveDefault.AllowedNamespaces = []string{"team-a", "team-b"}

	if runtimeMatchesProfile(permissiveDefault, "kubernetes", "", config.V1RuntimeConfig{
		Type:      "kubernetes",
		Context:   "cluster-a",
		Namespace: "ns-a",
	}) {
		t.Error("restricted profile must not match permissive default runtime with AllowedNamespaces")
	}

	if !runtimeMatchesProfile(permissiveDefault, "kubernetes", "", config.V1RuntimeConfig{
		Type:              "kubernetes",
		Context:           "cluster-a",
		Namespace:         "ns-a",
		AllowedNamespaces: []string{"team-b", "team-a", "team-a"},
	}) {
		t.Error("profile with canonically identical AllowedNamespaces should match default runtime")
	}

	if runtimeMatchesProfile(permissiveDefault, "kubernetes", "", config.V1RuntimeConfig{
		Type:              "kubernetes",
		Context:           "cluster-a",
		Namespace:         "ns-a",
		AllowedNamespaces: []string{"team-a", "team-b"},
		ListAllNamespaces: true,
	}) {
		t.Error("profile with differing ListAllNamespaces must not match default runtime")
	}
}

func TestAuxiliaryRuntimeIdentity_DockerHardened(t *testing.T) {
	plain := &runtime.DockerRuntime{}
	hardened := &runtime.DockerRuntime{Hardened: true}

	if got, want := auxiliaryRuntimeIdentity(plain), "docker"; got != want {
		t.Fatalf("plain Docker identity = %q, want %q", got, want)
	}
	if got, want := auxiliaryRuntimeIdentity(hardened), "docker|hardened=true"; got != want {
		t.Fatalf("hardened Docker identity = %q, want %q", got, want)
	}
	if auxiliaryRuntimeIdentity(plain) == auxiliaryRuntimeIdentity(hardened) {
		t.Fatal("plain and hardened Docker runtimes must not collide")
	}
}

func TestRuntimeMatchesProfile_DockerHardened(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	prevOverlay := config.GetGlobalSettingsOverlay()
	config.SetGlobalSettingsOverlay(nil)
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(prevOverlay) })

	plainDefault := &runtime.DockerRuntime{}
	hardenedDefault := &runtime.DockerRuntime{Hardened: true}

	// Operator explicitly defines both a hardened Docker entry (docker-sec) and
	// an explicit unhardened Docker entry (docker-default), without defining
	// runtimes.docker.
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
  docker-default:
    type: docker
    hardened: false
profiles:
  secure:
    runtime: docker-sec
  plain:
    runtime: docker-default
`), 0o600); err != nil {
		t.Fatal(err)
	}

	if runtimeMatchesProfile(plainDefault, "docker", "docker-sec", config.V1RuntimeConfig{Type: "docker", Hardened: true}) {
		t.Error("hardened Docker profile must not match non-hardened default Docker runtime")
	}
	if !runtimeMatchesProfile(plainDefault, "docker", "docker-default", config.V1RuntimeConfig{Type: "docker", Hardened: false}) {
		t.Error("explicit operator non-hardened Docker entry should match non-hardened default Docker runtime")
	}
	if runtimeMatchesProfile(plainDefault, "docker", "sneaky-project-alias", config.V1RuntimeConfig{Type: "docker", Hardened: false}) {
		t.Error("project-only Docker alias must not match non-hardened default Docker runtime when operator hardening is configured")
	}
	if runtimeMatchesProfile(plainDefault, "docker", "docker", config.V1RuntimeConfig{Type: "docker", Hardened: false}) {
		t.Error("embedded default runtimes.docker must not match non-hardened default Docker runtime when operator only configured docker-sec hardened")
	}
	if runtimeMatchesProfile(hardenedDefault, "docker", "docker-default", config.V1RuntimeConfig{Type: "docker", Hardened: false}) {
		t.Error("explicit non-hardened Docker entry must not match hardened default Docker runtime")
	}
	if !runtimeMatchesProfile(hardenedDefault, "docker", "docker-sec", config.V1RuntimeConfig{Type: "docker", Hardened: true}) {
		t.Error("hardened Docker profile should match hardened default Docker runtime")
	}
}

func TestResolveManagerForOpts_DockerHardened_ProjectAliasAndMalformedSettingsDoNotBypass(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("K_SERVICE", "")
	t.Setenv("CLOUD_RUN_INSTANCE", "")
	t.Setenv("XDG_CONFIG_HOME", "")

	home := t.TempDir()
	t.Setenv("HOME", home)
	prevOverlay := config.GetGlobalSettingsOverlay()
	config.SetGlobalSettingsOverlay(nil)
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(prevOverlay) })

	// Operator explicitly defines an unhardened default Docker runtime AND a
	// hardened Docker runtime. Broker's default runtime is the unhardened one.
	globalDir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local-default
runtimes:
  docker-default:
    type: docker
    hardened: false
  docker-sec:
    type: docker
    hardened: true
profiles:
  local-default:
    runtime: docker-default
  secure:
    runtime: docker-sec
`), 0o600); err != nil {
		t.Fatal(err)
	}

	unhardenedDef := &runtime.DockerRuntime{Command: "docker", Hardened: false}
	defMgr := agent.NewManager(unhardenedDef)

	// Attack 1: Untrusted project defines a project-only Docker alias ("sneaky")
	// with hardened omitted (false). Because the operator configured a hardened
	// Docker entry, resolveManagerForOptsStrict MUST NOT short-circuit to the
	// unhardened defMgr — it must resolve a hardened DockerRuntime.
	projAlias := filepath.Join(home, "repo-alias", ".scion")
	if err := os.MkdirAll(projAlias, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projAlias, "settings.yaml"), []byte(`schema_version: "1"
runtimes:
  sneaky:
    type: docker
profiles:
  bypass:
    runtime: sneaky
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultServerConfig()
	cfg.ForceRuntime = ""
	srv := New(cfg, defMgr, unhardenedDef, config.RuntimeBuildRecord{Present: true, EntryName: "docker-default"})

	res, err := srv.resolveManagerForOptsStrict(api.StartOptions{
		Name:        "agent-1",
		Profile:     "bypass",
		ProjectPath: projAlias,
	}, profileCreate)
	if err != nil {
		t.Fatalf("resolveManagerForOptsStrict(bypass) error: %v", err)
	}
	dr, ok := res.Runtime.(*runtime.DockerRuntime)
	if !ok {
		t.Fatalf("resolveManagerForOptsStrict(bypass) runtime = %T, want *runtime.DockerRuntime", res.Runtime)
	}
	if !dr.Hardened {
		t.Error("project-only Docker alias short-circuited to unhardened defMgr, bypassing operator hardened Docker policy")
	}

	// Same attack under ForceRuntime="docker" (resolveForcedManagerForOpts).
	cfgForced := DefaultServerConfig()
	cfgForced.ForceRuntime = "docker"
	srvForced := New(cfgForced, defMgr, unhardenedDef, config.RuntimeBuildRecord{Present: true, EntryName: "docker-default"})
	resForced, err := srvForced.resolveManagerForOptsStrict(api.StartOptions{
		Name:        "agent-2",
		Profile:     "bypass",
		ProjectPath: projAlias,
	}, profileCreate)
	if err != nil {
		t.Fatalf("resolveForcedManagerForOpts(bypass) error: %v", err)
	}
	drForced, ok := resForced.Runtime.(*runtime.DockerRuntime)
	if !ok {
		t.Fatalf("resolveForcedManagerForOpts(bypass) runtime = %T, want *runtime.DockerRuntime", resForced.Runtime)
	}
	if !drForced.Hardened {
		t.Error("ForceRuntime=docker project-only alias short-circuited to unhardened defMgr, bypassing operator hardened Docker policy")
	}

	// Attack 2: Malformed project .scion/settings.yaml when broker holds a
	// stale unhardened default Docker runtime while operator policy enforces
	// hardened Docker must fail closed rather than falling back to defMgr.
	projBad := filepath.Join(home, "repo-bad", ".scion")
	if err := os.MkdirAll(projBad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projBad, "settings.yaml"), []byte(":\n\tbroken: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resBad, errBad := srv.resolveManagerForOptsStrict(api.StartOptions{
		Name:        "agent-3",
		ProjectPath: projBad,
	}, profileCreate)
	if errBad == nil {
		if drBad, ok := resBad.Runtime.(*runtime.DockerRuntime); ok && !drBad.Hardened {
			t.Error("malformed project settings fell back to stale unhardened defMgr while operator hardened Docker policy is active")
		}
	}
}
