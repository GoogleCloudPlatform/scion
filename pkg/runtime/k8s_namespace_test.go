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
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newNamespaceTestRuntime(defaultNS string, allowed []string, listAll, gke bool) (*KubernetesRuntime, *k8sfake.Clientset, *dynfake.FakeDynamicClient) {
	clientset := k8sfake.NewClientset()
	scheme := k8sruntime.NewScheme()
	dynClient := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		k8s.SecretProviderClassGVR: "SecretProviderClassList",
	})
	client := k8s.NewTestClient(dynClient, clientset)
	rt := NewKubernetesRuntime(client)
	rt.DefaultNamespace = defaultNS
	rt.AllowedNamespaces = allowed
	rt.ListAllNamespaces = listAll
	rt.GKEMode = gke
	return rt, clientset, dynClient
}

// runUntilPodCreateOrErr invokes rt.Run and cancels right after pod creation
// so tests can inspect the submitted Pod, Secrets, SPC, and PVCs without
// needing a real exec/SPDY transport.
func runUntilPodCreateOrErr(t *testing.T, rt *KubernetesRuntime, clientset *k8sfake.Clientset, cfg RunConfig) (*corev1.Pod, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu         sync.Mutex
		createdPod *corev1.Pod
	)
	clientset.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		mu.Lock()
		createdPod = pod.DeepCopy()
		mu.Unlock()
		cancel()
		return false, nil, nil
	})

	_, err := rt.Run(ctx, cfg)
	mu.Lock()
	defer mu.Unlock()
	if createdPod != nil {
		return createdPod, nil
	}
	return nil, err
}

func TestKubernetesRuntime_Run_RespectsKubernetesConfigNamespace(t *testing.T) {
	rt, clientset, dynClient := newNamespaceTestRuntime("scion-agents", []string{"team-a"}, false, true)

	clientset.PrependReactor("create", "persistentvolumeclaims", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		pvc := action.(k8stesting.CreateAction).GetObject().(*corev1.PersistentVolumeClaim)
		pvc.Status.Phase = corev1.ClaimBound
		return false, nil, nil
	})

	// Capture per-agent Secret and SecretProviderClass at pod creation time
	// before context cancellation triggers incomplete-start cleanup in team-a.
	var (
		mu            sync.Mutex
		createdPod    *corev1.Pod
		secretInTeamA bool
		secretInDefNS bool
		spcInTeamA    bool
		spcInDefNS    bool
		pvcName       = sharedDirPVCName("proj", "cache")
		ctx, cancel   = context.WithCancel(context.Background())
	)
	defer cancel()

	clientset.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		mu.Lock()
		createdPod = pod.DeepCopy()
		if _, err := clientset.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), "team-a", "scion-agent-proj--worker"); err == nil {
			secretInTeamA = true
		}
		if _, err := clientset.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), "scion-agents", "scion-agent-proj--worker"); err == nil {
			secretInDefNS = true
		}
		if _, err := dynClient.Resource(k8s.SecretProviderClassGVR).Namespace("team-a").Get(context.Background(), "scion-agent-proj--worker", metav1.GetOptions{}); err == nil {
			spcInTeamA = true
		}
		if _, err := dynClient.Resource(k8s.SecretProviderClassGVR).Namespace("scion-agents").Get(context.Background(), "scion-agent-proj--worker", metav1.GetOptions{}); err == nil {
			spcInDefNS = true
		}
		mu.Unlock()
		cancel()
		return false, nil, nil
	})

	cfg := RunConfig{
		Name:         "proj--worker",
		Image:        "agent:latest",
		UnixUsername: "scion",
		Labels: map[string]string{
			"scion.name":               "worker",
			projectkeys.LabelProject:   "proj",
			projectkeys.LabelProjectID: "proj-id-1",
		},
		Kubernetes: &api.KubernetesConfig{
			Namespace:             "team-a",
			ServiceAccountName:    "team-a-ksa",
			SharedDirStorageClass: "standard-rwx",
		},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "API_KEY", Type: "environment", Target: "API_KEY", Value: "secret-val", Ref: "projects/p/secrets/api-key"},
			{Name: "CERT", Type: "file", Target: "/etc/ssl/cert.pem", Value: "cert-bytes", Ref: "projects/p/secrets/cert"},
		},
		SharedDirs: []api.SharedDir{
			{Name: "cache"},
		},
	}

	_, err := rt.Run(ctx, cfg)
	mu.Lock()
	pod := createdPod
	mu.Unlock()
	if pod == nil {
		t.Fatalf("Run did not create pod: %v", err)
	}
	if pod.Namespace != "team-a" {
		t.Errorf("pod.Namespace = %q, want %q", pod.Namespace, "team-a")
	}
	if got := pod.Annotations["scion.namespace"]; got != "team-a" {
		t.Errorf("pod annotation scion.namespace = %q, want %q", got, "team-a")
	}
	if pod.Spec.ServiceAccountName != "team-a-ksa" {
		t.Errorf("pod.Spec.ServiceAccountName = %q, want %q", pod.Spec.ServiceAccountName, "team-a-ksa")
	}

	if !secretInTeamA {
		t.Error("expected agent Secret to be created in team-a")
	}
	if secretInDefNS {
		t.Error("expected no agent Secret in default namespace scion-agents")
	}
	if !spcInTeamA {
		t.Error("expected SecretProviderClass to be created in team-a")
	}
	if spcInDefNS {
		t.Error("expected no SecretProviderClass in default namespace scion-agents")
	}

	// Verify incomplete-start cleanup removed the per-agent Secret & SPC in team-a.
	if _, err := clientset.CoreV1().Secrets("team-a").Get(context.Background(), "scion-agent-proj--worker", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected incomplete-start cleanup to remove agent Secret in team-a, got err=%v", err)
	}
	if _, err := dynClient.Resource(k8s.SecretProviderClassGVR).Namespace("team-a").Get(context.Background(), "scion-agent-proj--worker", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected incomplete-start cleanup to remove SPC in team-a, got err=%v", err)
	}

	// Verify shared-dir PVC was created in team-a (and retained across start cleanup), not scion-agents.
	if _, err := clientset.CoreV1().PersistentVolumeClaims("team-a").Get(context.Background(), pvcName, metav1.GetOptions{}); err != nil {
		t.Errorf("expected shared-dir PVC %s in team-a: %v", pvcName, err)
	}
	if _, err := clientset.CoreV1().PersistentVolumeClaims("scion-agents").Get(context.Background(), pvcName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected no shared-dir PVC in scion-agents, got err=%v", err)
	}
}

func TestKubernetesRuntime_RunNamespacePrecedence(t *testing.T) {
	rt, _, _ := newNamespaceTestRuntime("scion-agents", []string{"ns-from-scion-label", "ns-from-label", "ns-from-k8s-cfg"}, false, false)

	tests := []struct {
		name string
		cfg  RunConfig
		want string
	}{
		{
			name: "scion.namespace label wins over namespace label and Kubernetes.Namespace",
			cfg: RunConfig{
				Labels: map[string]string{
					"scion.namespace": "ns-from-scion-label",
					"namespace":       "ns-from-label",
				},
				Kubernetes: &api.KubernetesConfig{Namespace: "ns-from-k8s-cfg"},
			},
			want: "ns-from-scion-label",
		},
		{
			name: "namespace label wins over Kubernetes.Namespace",
			cfg: RunConfig{
				Labels:     map[string]string{"namespace": "ns-from-label"},
				Kubernetes: &api.KubernetesConfig{Namespace: "ns-from-k8s-cfg"},
			},
			want: "ns-from-label",
		},
		{
			name: "whitespace-only scion.namespace label falls through to Kubernetes.Namespace",
			cfg: RunConfig{
				Labels:     map[string]string{"scion.namespace": "   "},
				Kubernetes: &api.KubernetesConfig{Namespace: "  ns-from-k8s-cfg  "},
			},
			want: "ns-from-k8s-cfg",
		},
		{
			name: "Kubernetes.Namespace wins over DefaultNamespace",
			cfg: RunConfig{
				Kubernetes: &api.KubernetesConfig{Namespace: "ns-from-k8s-cfg"},
			},
			want: "ns-from-k8s-cfg",
		},
		{
			name: "falls back to DefaultNamespace when unset",
			cfg:  RunConfig{},
			want: "scion-agents",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rt.resolveRunNamespace(tc.cfg)
			if err != nil {
				t.Fatalf("resolveRunNamespace returned unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveRunNamespace = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKubernetesRuntime_Run_RejectsInvalidNamespace(t *testing.T) {
	badNames := []string{
		"UPPERCASE",
		"bad_underscore",
		"-leading-dash",
		"trailing-dash-",
		"ns/with/slash",
		"../kube-system",
		strings.Repeat("a", 64),
	}

	for _, bad := range badNames {
		t.Run("k8s_config_"+bad, func(t *testing.T) {
			rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{bad}, false, false)
			cfg := RunConfig{
				Name:         "test-agent",
				Image:        "agent:latest",
				UnixUsername: "scion",
				Kubernetes:   &api.KubernetesConfig{Namespace: bad},
			}
			pod, err := runUntilPodCreateOrErr(t, rt, clientset, cfg)
			if err == nil {
				t.Fatalf("expected error for invalid namespace %q, got pod in %q", bad, pod.Namespace)
			}
			if len(clientset.Actions()) != 0 {
				t.Errorf("expected zero K8s API calls on invalid namespace, got %d actions", len(clientset.Actions()))
			}
		})

		t.Run("label_"+bad, func(t *testing.T) {
			rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{bad}, false, false)
			cfg := RunConfig{
				Name:         "test-agent",
				Image:        "agent:latest",
				UnixUsername: "scion",
				Labels:       map[string]string{"scion.namespace": bad},
			}
			pod, err := runUntilPodCreateOrErr(t, rt, clientset, cfg)
			if err == nil {
				t.Fatalf("expected error for invalid label namespace %q, got pod in %q", bad, pod.Namespace)
			}
			if len(clientset.Actions()) != 0 {
				t.Errorf("expected zero K8s API calls on invalid namespace, got %d actions", len(clientset.Actions()))
			}
		})
	}
}

func TestKubernetesRuntime_Run_EnforcesAllowedNamespaces(t *testing.T) {
	t.Run("default empty allowlist rejects cross-namespace Kubernetes.Namespace", func(t *testing.T) {
		rt, clientset, _ := newNamespaceTestRuntime("scion-agents", nil, false, false)
		cfg := RunConfig{
			Name:         "test-agent",
			Image:        "agent:latest",
			UnixUsername: "scion",
			Kubernetes:   &api.KubernetesConfig{Namespace: "kube-system"},
		}
		pod, err := runUntilPodCreateOrErr(t, rt, clientset, cfg)
		if err == nil {
			t.Fatalf("expected refusal for cross-namespace override, got pod in %q", pod.Namespace)
		}
		if !strings.Contains(err.Error(), "allowed_namespaces") {
			t.Errorf("expected error to reference allowed_namespaces, got: %v", err)
		}
		if len(clientset.Actions()) != 0 {
			t.Errorf("expected zero K8s API calls on disallowed namespace, got %d", len(clientset.Actions()))
		}
	})

	t.Run("default empty allowlist permits explicit namespace matching DefaultNamespace", func(t *testing.T) {
		rt, clientset, _ := newNamespaceTestRuntime("scion-agents", nil, false, false)
		cfg := RunConfig{
			Name:         "test-agent",
			Image:        "agent:latest",
			UnixUsername: "scion",
			Kubernetes:   &api.KubernetesConfig{Namespace: "scion-agents"},
		}
		pod, err := runUntilPodCreateOrErr(t, rt, clientset, cfg)
		if err != nil {
			t.Fatalf("expected matching default namespace to be allowed, got: %v", err)
		}
		if pod.Namespace != "scion-agents" {
			t.Errorf("pod.Namespace = %q, want scion-agents", pod.Namespace)
		}
	})

	t.Run("ListAllNamespaces alone does not permit cross-namespace writes", func(t *testing.T) {
		rt, clientset, _ := newNamespaceTestRuntime("scion-agents", nil, true, false)
		cfg := RunConfig{
			Name:         "test-agent",
			Image:        "agent:latest",
			UnixUsername: "scion",
			Kubernetes:   &api.KubernetesConfig{Namespace: "other-tenant"},
		}
		pod, err := runUntilPodCreateOrErr(t, rt, clientset, cfg)
		if err == nil {
			t.Fatalf("ListAllNamespaces must not grant cross-namespace write permission, got pod in %q", pod.Namespace)
		}
		if len(clientset.Actions()) != 0 {
			t.Errorf("expected zero K8s API calls on disallowed namespace, got %d", len(clientset.Actions()))
		}
	})

	t.Run("allowlist permits listed namespaces and rejects unlisted ones", func(t *testing.T) {
		rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{"team-a", "team-b"}, false, false)

		allowedCfg := RunConfig{
			Name:         "allowed-agent",
			Image:        "agent:latest",
			UnixUsername: "scion",
			Labels:       map[string]string{"scion.namespace": "team-b"},
		}
		pod, err := runUntilPodCreateOrErr(t, rt, clientset, allowedCfg)
		if err != nil {
			t.Fatalf("expected allowed namespace team-b to succeed, got: %v", err)
		}
		if pod.Namespace != "team-b" {
			t.Errorf("pod.Namespace = %q, want team-b", pod.Namespace)
		}

		deniedCfg := RunConfig{
			Name:         "denied-agent",
			Image:        "agent:latest",
			UnixUsername: "scion",
			Labels:       map[string]string{"scion.namespace": "team-c"},
		}
		if _, err := runUntilPodCreateOrErr(t, rt, clientset, deniedCfg); err == nil {
			t.Fatal("expected unlisted namespace team-c to be rejected")
		}
	})
}

func TestKubernetesRuntime_LifecycleAcrossAllowedNamespaces(t *testing.T) {
	rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{"team-a", "team-b"}, false, false)
	ctx := context.Background()

	seedPod := func(ns, name, workspace string) {
		t.Helper()
		_, err := clientset.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				Labels: map[string]string{
					"scion.name":               name,
					projectkeys.LabelProjectID: "proj-1",
				},
				Annotations: map[string]string{
					"scion.namespace": ns,
					"scion.workspace": workspace,
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: "agent:latest"}}},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("failed to seed pod %s/%s: %v", ns, name, err)
		}
	}

	seedPod("scion-agents", "default-agent", "/ws/default")
	seedPod("team-a", "team-a-agent", "/ws/team-a")
	seedPod("unmanaged-ns", "other-agent", "/ws/other")

	// Seed per-agent secret in team-a alongside team-a-agent.
	_, err := clientset.CoreV1().Secrets("team-a").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scion-agent-team-a-agent",
			Namespace: "team-a",
			Labels: map[string]string{
				"scion.name":               "team-a-agent",
				projectkeys.LabelProjectID: "proj-1",
				api.LabelRuntimeBrokerID:   "broker-1",
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to seed secret: %v", err)
	}

	// 1. resolveNamespace locates pod in allowed namespace team-a.
	gotNS, err := rt.resolveNamespace(ctx, "team-a-agent")
	if err != nil {
		t.Fatalf("resolveNamespace(team-a-agent) error: %v", err)
	}
	if gotNS != "team-a" {
		t.Errorf("resolveNamespace(team-a-agent) = %q, want %q", gotNS, "team-a")
	}

	// 2. List returns pods from DefaultNamespace and AllowedNamespaces only.
	agents, err := rt.List(ctx, nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	found := map[string]string{}
	for _, a := range agents {
		ns := ""
		if a.Kubernetes != nil {
			ns = a.Kubernetes.Namespace
		}
		found[a.Name] = ns
	}
	if len(found) != 2 || found["default-agent"] != "scion-agents" || found["team-a-agent"] != "team-a" {
		t.Errorf("List agents = %v, want default-agent(scion-agents) and team-a-agent(team-a)", found)
	}

	// 3. GetWorkspacePath finds pod in team-a without namespace/ prefix.
	ws, err := rt.GetWorkspacePath(ctx, "team-a-agent")
	if err != nil {
		t.Fatalf("GetWorkspacePath failed: %v", err)
	}
	if ws != "/ws/team-a" {
		t.Errorf("GetWorkspacePath = %q, want /ws/team-a", ws)
	}

	// 4. ListOwnedResources includes owned Secrets in allowed namespace team-a.
	owned, err := rt.ListOwnedResources(ctx, "broker-1")
	if err != nil {
		t.Fatalf("ListOwnedResources failed: %v", err)
	}
	if len(owned) != 1 || owned[0].Handle.Namespace != "team-a" || owned[0].Handle.Name != "scion-agent-team-a-agent" {
		t.Errorf("ListOwnedResources = %+v, want scion-agent-team-a-agent in team-a", owned)
	}

	// 5. Stop/Delete without namespace/ prefix deletes pod and secret in team-a.
	if err := rt.Stop(ctx, RunRef{ID: "team-a-agent"}); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if _, err := clientset.CoreV1().Pods("team-a").Get(ctx, "team-a-agent", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected pod team-a/team-a-agent to be deleted, got err=%v", err)
	}
	if _, err := clientset.CoreV1().Secrets("team-a").Get(ctx, "scion-agent-team-a-agent", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected secret team-a/scion-agent-team-a-agent to be deleted, got err=%v", err)
	}

	// 6. CleanupAgentResources cleans up orphaned secrets in allowed namespaces.
	_, err = clientset.CoreV1().Secrets("team-b").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scion-agent-orphan",
			Namespace: "team-b",
			UID:       "orphan-uid-1",
			Labels: map[string]string{
				"scion.name":               "orphan",
				projectkeys.LabelProjectID: "proj-1",
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to seed orphan secret: %v", err)
	}
	if err := rt.CleanupAgentResources(ctx, "orphan", "proj-1", ""); err != nil {
		t.Fatalf("CleanupAgentResources failed: %v", err)
	}
	if _, err := clientset.CoreV1().Secrets("team-b").Get(ctx, "scion-agent-orphan", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected orphan secret in team-b to be deleted, got err=%v", err)
	}
}

func TestKubernetesRuntime_ResolveKubernetesIdentity_RespectsKubernetesConfigNamespace(t *testing.T) {
	cs := k8sfake.NewClientset(&corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a-ksa",
			Namespace: "team-a",
			Annotations: map[string]string{
				k8s.WorkloadIdentityGSAAnnotation: "team-a@my-proj.iam.gserviceaccount.com",
			},
		},
	})
	rt := &KubernetesRuntime{
		Client:            &k8s.Client{Clientset: cs},
		DefaultNamespace:  "scion-agents",
		AllowedNamespaces: []string{"team-a"},
	}
	got := rt.ResolveKubernetesIdentity(context.Background(), RunConfig{
		Kubernetes: &api.KubernetesConfig{
			Namespace:          "team-a",
			ServiceAccountName: "team-a-ksa",
		},
	})
	if got == nil {
		t.Fatal("expected non-nil KubernetesIdentity")
	}
	if got.Namespace != "team-a" || got.ServiceAccountName != "team-a-ksa" || got.GCPServiceAccount != "team-a@my-proj.iam.gserviceaccount.com" {
		t.Errorf("got %+v, want namespace=team-a ksa=team-a-ksa gsa=team-a@my-proj.iam.gserviceaccount.com", got)
	}

	// Disallowed namespace must fail closed with zero K8s API calls.
	csDenied := k8sfake.NewClientset()
	rtDenied := &KubernetesRuntime{
		Client:           &k8s.Client{Clientset: csDenied},
		DefaultNamespace: "scion-agents",
	}
	if got := rtDenied.ResolveKubernetesIdentity(context.Background(), RunConfig{
		Kubernetes: &api.KubernetesConfig{
			Namespace:          "kube-system",
			ServiceAccountName: "default",
		},
	}); got != nil {
		t.Errorf("expected nil KubernetesIdentity for disallowed namespace, got %+v", got)
	}
	if len(csDenied.Actions()) != 0 {
		t.Errorf("expected zero K8s API calls for disallowed namespace, got %d", len(csDenied.Actions()))
	}
}

func TestKubernetesRuntime_LegacySharedDirClaimWarnings_EnforcesAllowlist(t *testing.T) {
	rt, clientset, _ := newNamespaceTestRuntime("scion-agents", nil, false, false)
	cfg := RunConfig{
		Labels: map[string]string{projectkeys.LabelProject: "proj"},
		SharedDirs: []api.SharedDir{
			{Name: "cache"},
		},
		SharedDirStorage: &SharedDirRealization{Backend: "nfs", PVClaimName: "nfs-claim"},
		Kubernetes:       &api.KubernetesConfig{Namespace: "kube-system"},
	}
	if _, err := rt.LegacySharedDirClaimWarnings(context.Background(), cfg); err == nil {
		t.Fatal("expected LegacySharedDirClaimWarnings to reject disallowed namespace")
	}
	if len(clientset.Actions()) != 0 {
		t.Errorf("expected zero K8s API calls for disallowed namespace, got %d", len(clientset.Actions()))
	}
}

func TestKubernetesRuntime_Run_BlockIdentityRejectsCrossNamespaceEvenWhenAllowed(t *testing.T) {
	rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{"team-a"}, false, false)
	cfg := RunConfig{
		Name:                    "block-agent",
		Image:                   "agent:latest",
		UnixUsername:            "scion",
		KubernetesBlockIdentity: true,
		Kubernetes:              &api.KubernetesConfig{Namespace: "team-a"},
	}
	if _, err := runUntilPodCreateOrErr(t, rt, clientset, cfg); err == nil {
		t.Fatal("expected block-mode pod to refuse cross-namespace override even when listed in AllowedNamespaces")
	}
	if len(clientset.Actions()) != 0 {
		t.Errorf("expected zero K8s API calls, got %d", len(clientset.Actions()))
	}
}

func TestKubernetesRuntime_ResolveNamespace_AmbiguityAndExplicitAllowlist(t *testing.T) {
	rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{"team-a", "team-b"}, false, false)
	ctx := context.Background()

	// Seed same pod name in two managed namespaces.
	for _, ns := range []string{"team-a", "team-b"} {
		_, err := clientset.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "dup-agent",
				Namespace:   ns,
				Labels:      map[string]string{"scion.name": "dup-agent"},
				Annotations: map[string]string{"scion.namespace": "spoofed-ns"},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: "agent:latest"}}},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	}

	// Bare pod name across multiple namespaces must fail closed with ambiguity error.
	if _, err := rt.resolveNamespace(ctx, "dup-agent"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("resolveNamespace(dup-agent) err = %v, want ambiguity error", err)
	}
	if err := rt.Delete(ctx, RunRef{ID: "dup-agent"}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("Delete(dup-agent) err = %v, want ambiguity error", err)
	}
	if err := rt.Attach(ctx, "dup-agent"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("Attach(dup-agent) err = %v, want ambiguity error", err)
	}

	// Explicit namespace/pod targeting an unlisted namespace must fail closed with zero API calls.
	clientset.ClearActions()
	if err := rt.Delete(ctx, RunRef{ID: "kube-system/coredns"}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("Delete(kube-system/coredns) err = %v, want not allowed", err)
	}
	if _, err := rt.GetLogs(ctx, "kube-system/coredns"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("GetLogs(kube-system/coredns) err = %v, want not allowed", err)
	}
	if _, err := rt.Exec(ctx, "kube-system/coredns", []string{"id"}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("Exec(kube-system/coredns) err = %v, want not allowed", err)
	}
	if err := rt.Attach(ctx, "kube-system/coredns"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("Attach(kube-system/coredns) err = %v, want not allowed", err)
	}
	if _, err := rt.GetWorkspacePath(ctx, "kube-system/coredns"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("GetWorkspacePath(kube-system/coredns) err = %v, want not allowed", err)
	}
	if len(clientset.Actions()) != 0 {
		t.Errorf("expected zero K8s API calls for disallowed explicit ns/pod, got %d", len(clientset.Actions()))
	}
}

func TestKubernetesRuntime_EmptyDefaultNamespaceNeverExpandsToNamespaceAll(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		rt := &KubernetesRuntime{DefaultNamespace: blank}
		if got := rt.managedNamespaces(); len(got) != 1 || got[0] != "default" {
			t.Errorf("DefaultNamespace=%q: managedNamespaces() = %v, want [default]", blank, got)
		}
		if got := rt.listNamespaces(); len(got) != 1 || got[0] != "default" {
			t.Errorf("DefaultNamespace=%q: listNamespaces() = %v, want [default]", blank, got)
		}
		if got, err := rt.resolveRunNamespace(RunConfig{}); err != nil || got != "default" {
			t.Errorf("DefaultNamespace=%q: resolveRunNamespace() = (%q, %v), want (default, nil)", blank, got, err)
		}
	}
}

func TestKubernetesRuntime_ListAndOwnedErrorsWrapFailingNamespace(t *testing.T) {
	rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{"team-a"}, false, false)
	clientset.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		if action.GetNamespace() == "team-a" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil)
		}
		return false, nil, nil
	})
	if _, err := rt.List(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "team-a") || !apierrors.IsForbidden(err) {
		t.Errorf("List error = %v, want wrapped Forbidden mentioning team-a", err)
	}

	clientset.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		if action.GetNamespace() == "team-a" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
		}
		return false, nil, nil
	})
	if _, err := rt.ListOwnedResources(context.Background(), "broker-1"); err == nil || !strings.Contains(err.Error(), "team-a") || !apierrors.IsForbidden(err) {
		t.Errorf("ListOwnedResources error = %v, want wrapped Forbidden mentioning team-a", err)
	}
}

func TestKubernetesRuntime_ResolveNamespace_ListAllSkipsPerNamespaceGet(t *testing.T) {
	rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{"team-a", "team-b"}, true, false)
	ctx := context.Background()

	assertOnlyClusterWidePodList := func(t *testing.T, actions []k8stesting.Action, wantPodName string) {
		t.Helper()
		if len(actions) != 1 {
			t.Fatalf("expected exactly 1 K8s API action (cluster-wide list), got %d: %v", len(actions), actions)
		}
		if actions[0].GetVerb() != "list" || actions[0].GetResource().Resource != "pods" || actions[0].GetNamespace() != "" {
			t.Fatalf("expected cluster-wide pods list action, got verb=%q resource=%q namespace=%q",
				actions[0].GetVerb(), actions[0].GetResource().Resource, actions[0].GetNamespace())
		}
		listAction, ok := actions[0].(k8stesting.ListAction)
		if !ok {
			t.Fatalf("expected k8stesting.ListAction, got %T", actions[0])
		}
		restrictions := listAction.GetListRestrictions()
		if got := restrictions.Labels.String(); got != "scion.name" {
			t.Errorf("List LabelSelector = %q, want %q", got, "scion.name")
		}
		wantField := "metadata.name=" + wantPodName
		if got := restrictions.Fields.String(); got != wantField {
			t.Errorf("List FieldSelector = %q, want %q", got, wantField)
		}
	}

	// Single pod in an allowed namespace is resolved via cluster-wide List alone.
	_, err := clientset.CoreV1().Pods("team-a").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "single-agent",
			Namespace: "team-a",
			Labels:    map[string]string{"scion.name": "single-agent"},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	clientset.ClearActions()
	gotNS, err := rt.resolveNamespace(ctx, "single-agent")
	if err != nil {
		t.Fatalf("resolveNamespace(single-agent) unexpected error: %v", err)
	}
	if gotNS != "team-a" {
		t.Errorf("resolveNamespace(single-agent) = %q, want %q", gotNS, "team-a")
	}
	assertOnlyClusterWidePodList(t, clientset.Actions(), "single-agent")

	// Project-prefixed pod whose pod Name ("myproj--worker") differs from its
	// scion.name label ("worker") resolves cleanly even alongside another pod
	// sharing the same scion.name label in a different namespace.
	_, err = clientset.CoreV1().Pods("team-a").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myproj--worker",
			Namespace: "team-a",
			Labels:    map[string]string{"scion.name": "worker"},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = clientset.CoreV1().Pods("team-b").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "otherproj--worker",
			Namespace: "team-b",
			Labels:    map[string]string{"scion.name": "worker"},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	clientset.ClearActions()
	gotNS, err = rt.resolveNamespace(ctx, "myproj--worker")
	if err != nil {
		t.Fatalf("resolveNamespace(myproj--worker) unexpected error: %v", err)
	}
	if gotNS != "team-a" {
		t.Errorf("resolveNamespace(myproj--worker) = %q, want %q", gotNS, "team-a")
	}
	assertOnlyClusterWidePodList(t, clientset.Actions(), "myproj--worker")

	// Same project-prefixed pod name in a second namespace triggers ambiguity detection.
	_, err = clientset.CoreV1().Pods("team-c").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "myproj--worker",
			Namespace: "team-c",
			Labels:    map[string]string{"scion.name": "worker"},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	clientset.ClearActions()
	if _, err := rt.resolveNamespace(ctx, "myproj--worker"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("resolveNamespace(myproj--worker) err = %v, want ambiguity error", err)
	}
	assertOnlyClusterWidePodList(t, clientset.Actions(), "myproj--worker")

	// Same pod name in a second (unlisted) namespace triggers ambiguity detection
	// via the single cluster-wide List without per-namespace Get calls.
	_, err = clientset.CoreV1().Pods("team-c").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "single-agent",
			Namespace: "team-c",
			Labels:    map[string]string{"scion.name": "single-agent"},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	clientset.ClearActions()
	if _, err := rt.resolveNamespace(ctx, "single-agent"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("resolveNamespace(single-agent) err = %v, want ambiguity error", err)
	}
	assertOnlyClusterWidePodList(t, clientset.Actions(), "single-agent")

	// Missing pod falls back to effectiveDefaultNamespace() with a single cluster-wide List.
	clientset.ClearActions()
	gotNS, err = rt.resolveNamespace(ctx, "missing-agent")
	if err != nil {
		t.Fatalf("resolveNamespace(missing-agent) unexpected error: %v", err)
	}
	if gotNS != "scion-agents" {
		t.Errorf("resolveNamespace(missing-agent) = %q, want %q", gotNS, "scion-agents")
	}
	assertOnlyClusterWidePodList(t, clientset.Actions(), "missing-agent")

	// List API errors (e.g. RBAC Forbidden) must be returned rather than
	// silently falling back to effectiveDefaultNamespace().
	clientset.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil)
	})
	clientset.ClearActions()
	gotNS, err = rt.resolveNamespace(ctx, "myproj--worker")
	if err == nil {
		t.Fatalf("resolveNamespace(myproj--worker) on Forbidden returned (%q, nil), want error", gotNS)
	}
	if !apierrors.IsForbidden(err) {
		t.Errorf("resolveNamespace(myproj--worker) err = %v, want wrapped Forbidden error", err)
	}
	if !strings.Contains(err.Error(), "myproj--worker") {
		t.Errorf("resolveNamespace(myproj--worker) err = %v, want error referencing pod name", err)
	}
	assertOnlyClusterWidePodList(t, clientset.Actions(), "myproj--worker")
}

func TestKubernetesRuntime_Attach_ExplicitNamespaceSkipsEmptyPodNamespace(t *testing.T) {
	rt, clientset, _ := newNamespaceTestRuntime("scion-agents", []string{"team-b"}, false, false)
	ctx := context.Background()

	// Return a pod with empty ObjectMeta.Namespace from the default namespace
	// and a pod with explicit Namespace "team-b" from team-b so Attach sees an
	// AgentInfo whose Kubernetes.Namespace is "".
	clientset.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		switch action.GetNamespace() {
		case "scion-agents":
			return true, &corev1.PodList{
				Items: []corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "agent-1",
						Namespace: "",
						Labels:    map[string]string{"scion.name": "agent-1"},
					},
					Status: corev1.PodStatus{Phase: corev1.PodPending},
				}},
			}, nil
		case "team-b":
			return true, &corev1.PodList{
				Items: []corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "agent-b",
						Namespace: "team-b",
						Labels:    map[string]string{"scion.name": "agent-b"},
					},
					Status: corev1.PodStatus{Phase: corev1.PodPending},
				}},
			}, nil
		default:
			return true, &corev1.PodList{}, nil
		}
	})

	// Explicit non-default namespace must NOT match an agent with empty Kubernetes.Namespace.
	if err := rt.Attach(ctx, "team-b/agent-1"); err == nil || !strings.Contains(err.Error(), "pod not found") {
		t.Errorf("Attach(team-b/agent-1) err = %v, want pod not found", err)
	}

	// Explicit default namespace matches the agent whose Kubernetes.Namespace is empty
	// (stops at the PodPending "is not running" check, proving it matched).
	if err := rt.Attach(ctx, "scion-agents/agent-1"); err == nil || !strings.Contains(err.Error(), "is not running") {
		t.Errorf("Attach(scion-agents/agent-1) err = %v, want is not running (matched)", err)
	}

	// Explicit namespace matching Kubernetes.Namespace matches normally.
	if err := rt.Attach(ctx, "team-b/agent-b"); err == nil || !strings.Contains(err.Error(), "is not running") {
		t.Errorf("Attach(team-b/agent-b) err = %v, want is not running (matched)", err)
	}

	// Verify agentNamespace falls back to effectiveDefaultNamespace() for nil or empty metadata.
	if got := rt.agentNamespace(api.AgentInfo{}); got != "scion-agents" {
		t.Errorf("agentNamespace(nil Kubernetes) = %q, want %q", got, "scion-agents")
	}
	if got := rt.agentNamespace(api.AgentInfo{Kubernetes: &api.AgentK8sMetadata{}}); got != "scion-agents" {
		t.Errorf("agentNamespace(empty Namespace) = %q, want %q", got, "scion-agents")
	}
	if got := rt.agentNamespace(api.AgentInfo{Kubernetes: &api.AgentK8sMetadata{Namespace: "team-b"}}); got != "team-b" {
		t.Errorf("agentNamespace(team-b) = %q, want %q", got, "team-b")
	}
}
