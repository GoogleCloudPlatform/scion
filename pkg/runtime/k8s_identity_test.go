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
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestKubernetesRuntime_ResolveKubernetesIdentity(t *testing.T) {
	t.Run("explicit KSA with valid WI annotation", func(t *testing.T) {
		cs := fake.NewClientset(&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "agent-worker-ksa",
				Namespace: "scion-agents",
				Annotations: map[string]string{
					k8s.WorkloadIdentityGSAAnnotation: "worker@my-proj.iam.gserviceaccount.com",
				},
			},
		})
		rt := &KubernetesRuntime{
			Client:           &k8s.Client{Clientset: cs},
			DefaultNamespace: "scion-agents",
		}
		got := rt.ResolveKubernetesIdentity(context.Background(), RunConfig{
			Kubernetes: &api.KubernetesConfig{ServiceAccountName: "agent-worker-ksa"},
		})
		if got == nil {
			t.Fatal("expected non-nil KubernetesIdentity")
		}
		if got.Namespace != "scion-agents" || got.ServiceAccountName != "agent-worker-ksa" || got.GCPServiceAccount != "worker@my-proj.iam.gserviceaccount.com" {
			t.Errorf("got %+v, want namespace=scion-agents ksa=agent-worker-ksa gsa=worker@my-proj.iam.gserviceaccount.com", got)
		}
	})

	t.Run("empty ServiceAccountName resolves to default and reads label namespace", func(t *testing.T) {
		cs := fake.NewClientset(&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "default",
				Namespace: "custom-ns",
			},
		})
		rt := &KubernetesRuntime{
			Client:            &k8s.Client{Clientset: cs},
			DefaultNamespace:  "fallback-ns",
			AllowedNamespaces: []string{"custom-ns"},
		}
		got := rt.ResolveKubernetesIdentity(context.Background(), RunConfig{
			Labels: map[string]string{"scion.namespace": "custom-ns"},
		})
		if got == nil {
			t.Fatal("expected non-nil KubernetesIdentity")
		}
		if got.Namespace != "custom-ns" || got.ServiceAccountName != "default" || got.GCPServiceAccount != "" {
			t.Errorf("got %+v, want namespace=custom-ns ksa=default gsa=''", got)
		}
	})

	t.Run("malformed WI annotation is rejected and omitted", func(t *testing.T) {
		cs := fake.NewClientset(&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "agent-worker-ksa",
				Namespace: "scion-agents",
				Annotations: map[string]string{
					k8s.WorkloadIdentityGSAAnnotation: "evil\x1b[31m@proj.iam.gserviceaccount.com\ninjected",
				},
			},
		})
		rt := &KubernetesRuntime{
			Client:           &k8s.Client{Clientset: cs},
			DefaultNamespace: "scion-agents",
		}
		got := rt.ResolveKubernetesIdentity(context.Background(), RunConfig{
			Kubernetes: &api.KubernetesConfig{ServiceAccountName: "agent-worker-ksa"},
		})
		if got == nil {
			t.Fatal("expected non-nil KubernetesIdentity")
		}
		if got.GCPServiceAccount != "" {
			t.Errorf("expected malformed annotation to be omitted, got %q", got.GCPServiceAccount)
		}
		if got.Namespace != "scion-agents" || got.ServiceAccountName != "agent-worker-ksa" {
			t.Errorf("expected valid namespace/ksa to remain, got %+v", got)
		}
	})

	t.Run("forbidden KSA get fails soft while preserving namespace and KSA", func(t *testing.T) {
		cs := fake.NewClientset()
		cs.PrependReactor("get", "serviceaccounts", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, errors.New("forbidden")
		})
		rt := &KubernetesRuntime{
			Client:           &k8s.Client{Clientset: cs},
			DefaultNamespace: "scion-agents",
		}
		got := rt.ResolveKubernetesIdentity(context.Background(), RunConfig{
			Kubernetes: &api.KubernetesConfig{ServiceAccountName: "agent-worker-ksa"},
		})
		if got == nil {
			t.Fatal("expected non-nil KubernetesIdentity")
		}
		if got.Namespace != "scion-agents" || got.ServiceAccountName != "agent-worker-ksa" || got.GCPServiceAccount != "" {
			t.Errorf("got %+v, want namespace=scion-agents ksa=agent-worker-ksa gsa=''", got)
		}
	})
}
