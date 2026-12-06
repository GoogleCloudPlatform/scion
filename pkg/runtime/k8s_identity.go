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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	gcputil "github.com/GoogleCloudPlatform/scion/pkg/util/gcp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// k8sIdentityLookupTimeout bounds the best-effort Kubernetes ServiceAccount
// annotation read performed after pod launch to report the resolved identity.
const k8sIdentityLookupTimeout = 2 * time.Second

// KubernetesIdentityResolver is an optional interface implemented by
// KubernetesRuntime to report the resolved Kubernetes pod identity after a
// successful launch. Non-Kubernetes runtimes do not implement it.
type KubernetesIdentityResolver interface {
	ResolveKubernetesIdentity(ctx context.Context, config RunConfig) *api.AgentKubernetesIdentity
}

// ResolveKubernetesIdentity returns the namespace, Kubernetes ServiceAccount
// name, and (best-effort) iam.gke.io/gcp-service-account annotation resolved
// for the launched pod. Fails soft on any API error or malformed annotation.
func (r *KubernetesRuntime) ResolveKubernetesIdentity(ctx context.Context, config RunConfig) *api.AgentKubernetesIdentity {
	if r == nil {
		return nil
	}
	namespace := r.runNamespace(config.Labels)
	if namespace == "" {
		namespace = "default"
	}
	ksaName := "default"
	if config.Kubernetes != nil && config.Kubernetes.ServiceAccountName != "" {
		ksaName = config.Kubernetes.ServiceAccountName
	}

	var gcpSA string
	if r.Client != nil && r.Client.Clientset != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		lookupCtx, cancel := context.WithTimeout(ctx, k8sIdentityLookupTimeout)
		defer cancel()
		sa, err := r.Client.Clientset.CoreV1().ServiceAccounts(namespace).Get(lookupCtx, ksaName, metav1.GetOptions{})
		if err == nil && sa != nil && sa.Annotations != nil {
			raw := strings.TrimSpace(sa.Annotations[k8s.WorkloadIdentityGSAAnnotation])
			if gcputil.IsValidGCPIdentityValue(raw) {
				gcpSA = raw
			}
		}
	}

	return &api.AgentKubernetesIdentity{
		Namespace:          namespace,
		ServiceAccountName: ksaName,
		GCPServiceAccount:  gcpSA,
	}
}
