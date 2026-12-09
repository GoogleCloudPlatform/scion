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
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

const twoK8sProfilesSettings = `schema_version: "1"
active_profile: k8s-a
profiles:
  k8s-a:
    runtime: k8s-a
  k8s-b:
    runtime: k8s-b
runtimes:
  k8s-a:
    type: kubernetes
    context: cluster-a
    namespace: ns-a
  k8s-b:
    type: kubernetes
    context: cluster-b
    namespace: ns-b
`

func TestResolveManagerForOptsStrict_ForceRuntime_DefaultSameTypeSecondProfile(t *testing.T) {
	clearSCIONEnv(t)
	t.Setenv("K_SERVICE", "")
	t.Setenv("CLOUD_RUN_INSTANCE", "")
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	projectDir := t.TempDir()
	writeProjectSettings(t, projectDir, twoK8sProfilesSettings)

	rtA := fakeKubernetesRuntime("cluster-a", "ns-a")
	rtB := fakeKubernetesRuntime("cluster-b", "ns-b")
	recA := config.RuntimeBuildRecord{Present: true, EntryName: "k8s-a", KubeconfigContext: "cluster-a"}
	recB := config.RuntimeBuildRecord{Present: true, EntryName: "k8s-b", KubeconfigContext: "cluster-b"}

	defMgr := agent.NewManager(rtA)
	t.Cleanup(defMgr.Close)
	cfg := DefaultServerConfig()
	cfg.ForceRuntime = "kubernetes"
	srv := New(cfg, defMgr, rtA, recA)

	var resolverCalls []string
	srv.resolveAuxiliaryRuntime = func(_, _, profile string) (runtime.Runtime, config.RuntimeBuildRecord) {
		resolverCalls = append(resolverCalls, profile)
		switch profile {
		case "k8s-a":
			return rtA, recA
		case "k8s-b":
			return rtB, recB
		default:
			t.Fatalf("unexpected resolver call for profile %q", profile)
			return nil, config.RuntimeBuildRecord{}
		}
	}

	// Empty profile keeps the fast ForceRuntime default path without calling the resolver.
	resEmpty, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-0", ProjectPath: projectDir}, profileCreate)
	if err != nil {
		t.Fatalf("empty profile: unexpected error: %v", err)
	}
	if resEmpty.Manager != defMgr || resEmpty.Runtime != runtime.Runtime(rtA) || resEmpty.How != resolutionForced {
		t.Fatalf("empty profile: got {mgr=%v rt=%v how=%v}, want defMgr/rtA/forced", resEmpty.Manager, resEmpty.Runtime, resEmpty.How)
	}
	if len(resolverCalls) != 0 {
		t.Fatalf("empty profile should not invoke resolver, got calls %v", resolverCalls)
	}

	// Profile A matches the default Kubernetes runtime (cluster-a/ns-a).
	resA, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-a", Profile: "k8s-a", ProjectPath: projectDir}, profileCreate)
	if err != nil {
		t.Fatalf("profile k8s-a: unexpected error: %v", err)
	}
	if resA.Manager != defMgr || resA.Runtime != runtime.Runtime(rtA) || resA.Record != recA || resA.How != resolutionForced {
		t.Fatalf("profile k8s-a: got {mgr=%v rt=%v rec=%+v how=%v}, want defMgr/rtA/recA/forced", resA.Manager, resA.Runtime, resA.Record, resA.How)
	}

	// Profile B has a different Kubernetes cluster/namespace and must reach B's own config, not defMgr.
	resB, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-b", Profile: "k8s-b", ProjectPath: projectDir}, profileCreate)
	if err != nil {
		t.Fatalf("profile k8s-b: unexpected error: %v", err)
	}
	if resB.Manager == defMgr {
		t.Fatalf("profile k8s-b: got defMgr; ForceRuntime short-circuited instead of resolving profile B")
	}
	if resB.Runtime != runtime.Runtime(rtB) {
		t.Fatalf("profile k8s-b: got runtime %v, want rtB (cluster-b/ns-b)", resB.Runtime)
	}
	if resB.Record != recB {
		t.Fatalf("profile k8s-b: got record %+v, want %+v", resB.Record, recB)
	}
	if resB.How != resolutionForced || resB.Profile != "k8s-b" || resB.DispatchEntry != "k8s-b" {
		t.Fatalf("profile k8s-b: got {how=%v profile=%q entry=%q}, want {forced k8s-b k8s-b}", resB.How, resB.Profile, resB.DispatchEntry)
	}

	// Unknown profile must fail closed rather than silently falling back to profile A.
	for _, tc := range []struct {
		name    string
		mode    profileResolution
		wantErr error
	}{
		{name: "create", mode: profileCreate, wantErr: errProfileUnresolved},
		{name: "lenient", mode: profileLenient, wantErr: errProfileUnresolved},
		{name: "strict", mode: profileStrict, wantErr: errSavedProfileUnresolved},
	} {
		t.Run("unknown_profile_"+tc.name, func(t *testing.T) {
			_, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-u", Profile: "does-not-exist", ProjectPath: projectDir}, tc.mode)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("unknown profile (%s): err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestResolveManagerForOptsStrict_ForceRuntime_AuxSameTypeSecondProfile(t *testing.T) {
	clearSCIONEnv(t)
	t.Setenv("K_SERVICE", "")
	t.Setenv("CLOUD_RUN_INSTANCE", "")
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	projectDir := t.TempDir()
	writeProjectSettings(t, projectDir, twoK8sProfilesSettings)

	srv := newDiscoveryTestServer(t, "docker")
	srv.config.ForceRuntime = "kubernetes"

	rtA := fakeKubernetesRuntime("cluster-a", "ns-a")
	rtB := fakeKubernetesRuntime("cluster-b", "ns-b")
	recA := config.RuntimeBuildRecord{Present: true, EntryName: "k8s-a", KubeconfigContext: "cluster-a"}
	recB := config.RuntimeBuildRecord{Present: true, EntryName: "k8s-b", KubeconfigContext: "cluster-b"}

	mgrA := agent.NewManager(rtA)
	t.Cleanup(mgrA.Close)
	srv.auxiliaryRuntimesMu.Lock()
	srv.auxiliaryRuntimes[auxiliaryRuntimeIdentity(rtA)] = auxiliaryRuntime{Runtime: rtA, Manager: mgrA, Record: recA}
	srv.auxiliaryRuntimesMu.Unlock()

	srv.resolveAuxiliaryRuntime = func(_, _, profile string) (runtime.Runtime, config.RuntimeBuildRecord) {
		switch profile {
		case "k8s-a":
			return rtA, recA
		case "k8s-b":
			return rtB, recB
		default:
			t.Fatalf("unexpected resolver call for profile %q", profile)
			return nil, config.RuntimeBuildRecord{}
		}
	}

	resA, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-a", Profile: "k8s-a", ProjectPath: projectDir}, profileCreate)
	if err != nil {
		t.Fatalf("profile k8s-a: unexpected error: %v", err)
	}
	if resA.Runtime != runtime.Runtime(rtA) || resA.Record != recA || resA.How != resolutionForced {
		t.Fatalf("profile k8s-a: got {rt=%v rec=%+v how=%v}, want rtA/recA/forced", resA.Runtime, resA.Record, resA.How)
	}

	resB, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-b", Profile: "k8s-b", ProjectPath: projectDir}, profileCreate)
	if err != nil {
		t.Fatalf("profile k8s-b: unexpected error: %v", err)
	}
	if resB.Runtime != runtime.Runtime(rtB) || resB.Record != recB || resB.How != resolutionForced {
		t.Fatalf("profile k8s-b: got {rt=%v rec=%+v how=%v}, want rtB/recB/forced", resB.Runtime, resB.Record, resB.How)
	}
	if resA.Manager == resB.Manager {
		t.Fatalf("expected distinct managers for k8s-a and k8s-b under ForceRuntime")
	}

	if _, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-u", Profile: "unknown-k8s", ProjectPath: projectDir}, profileCreate); !errors.Is(err, errProfileUnresolved) {
		t.Fatalf("unknown profile: err = %v, want %v", err, errProfileUnresolved)
	}
}

func TestResolveManagerForOptsStrict_ForceRuntime_PerProfileInstancesCapability(t *testing.T) {
	clearSCIONEnv(t)
	t.Setenv("K_SERVICE", "")
	t.Setenv("CLOUD_RUN_INSTANCE", "")
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	projectDir := twoDockerProfilesProject(t)
	defRT := &perProfileRuntime{
		MockRuntime: &runtime.MockRuntime{NameFunc: func() string { return "docker" }},
		perProfile:  true,
	}
	rtA := &perProfileRuntime{
		MockRuntime: &runtime.MockRuntime{NameFunc: func() string { return "docker" }},
		perProfile:  true,
	}
	rtB := &perProfileRuntime{
		MockRuntime: &runtime.MockRuntime{NameFunc: func() string { return "docker" }},
		perProfile:  true,
	}
	recA := config.RuntimeBuildRecord{Present: true, EntryName: "docker"}
	recB := config.RuntimeBuildRecord{Present: true, EntryName: "docker-alt"}

	srv := newResolveTestServer(t, defRT)
	srv.config.ForceRuntime = "docker"
	srv.resolveAuxiliaryRuntime = func(_, _, profile string) (runtime.Runtime, config.RuntimeBuildRecord) {
		switch profile {
		case "local":
			return rtA, recA
		case "local-alt":
			return rtB, recB
		default:
			t.Fatalf("unexpected resolver call for profile %q", profile)
			return nil, config.RuntimeBuildRecord{}
		}
	}

	resA, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-a", Profile: "local", ProjectPath: projectDir}, profileCreate)
	if err != nil {
		t.Fatalf("profile local: unexpected error: %v", err)
	}
	if resA.Runtime != runtime.Runtime(rtA) || resA.Record != recA || resA.How != resolutionForced {
		t.Fatalf("profile local: got {rt=%v rec=%+v how=%v}, want rtA/recA/forced", resA.Runtime, resA.Record, resA.How)
	}

	resB, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-b", Profile: "local-alt", ProjectPath: projectDir}, profileCreate)
	if err != nil {
		t.Fatalf("profile local-alt: unexpected error: %v", err)
	}
	if resB.Manager == srv.manager || resB.Runtime != runtime.Runtime(rtB) || resB.Record != recB || resB.How != resolutionForced {
		t.Fatalf("profile local-alt: got {mgr=%v rt=%v rec=%+v how=%v}, want non-default mgr/rtB/recB/forced", resB.Manager, resB.Runtime, resB.Record, resB.How)
	}

	if _, err := srv.resolveManagerForOptsStrict(api.StartOptions{Name: "agent-u", Profile: "no-such-profile", ProjectPath: projectDir}, profileCreate); !errors.Is(err, errProfileUnresolved) {
		t.Fatalf("unknown profile: err = %v, want %v", err, errProfileUnresolved)
	}
}

func TestResolveManagerForOptsStrict_ForceRuntime_SingleProfileKeepsCurrentBehaviour(t *testing.T) {
	f := newBRFixture(t)
	f.srv.config.ForceRuntime = "docker"

	resLocal, err := f.srv.resolveManagerForOptsStrict(f.opts("local"), profileCreate)
	if err != nil {
		t.Fatalf("single profile local: unexpected error: %v", err)
	}
	if resLocal.Manager != agent.Manager(f.defMgr) || resLocal.How != resolutionForced {
		t.Fatalf("single profile local: got {mgr=%v how=%v}, want defMgr/forced", resLocal.Manager, resLocal.How)
	}

	resUnknown, err := f.srv.resolveManagerForOptsStrict(f.opts("unknown-single"), profileCreate)
	if err != nil {
		t.Fatalf("single profile unknown: unexpected error: %v", err)
	}
	if resUnknown.Manager != agent.Manager(f.defMgr) || resUnknown.How != resolutionForced {
		t.Fatalf("single profile unknown: got {mgr=%v how=%v}, want defMgr/forced", resUnknown.Manager, resUnknown.How)
	}
}
