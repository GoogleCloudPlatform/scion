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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestAgentInfoToResponse_KubernetesIdentityFollowsConfigResolved(t *testing.T) {
	k8sID := &api.AgentKubernetesIdentity{
		Namespace:          "scion-agents",
		ServiceAccountName: "agent-worker-ksa",
		GCPServiceAccount:  "worker@my-proj.iam.gserviceaccount.com",
		MetadataMode:       "assign",
	}

	resolved := AgentInfoToResponse(api.AgentInfo{
		Name:               "a1",
		ConfigResolved:     true,
		KubernetesIdentity: k8sID,
	})
	if resolved.KubernetesIdentity == nil {
		t.Fatal("expected KubernetesIdentity when ConfigResolved is true")
	}
	if *resolved.KubernetesIdentity != *k8sID {
		t.Errorf("got %+v, want %+v", resolved.KubernetesIdentity, k8sID)
	}
	// Mutating the response copy must not mutate the source struct.
	resolved.KubernetesIdentity.Namespace = "mutated"
	if k8sID.Namespace != "scion-agents" {
		t.Error("expected KubernetesIdentity to be cloned")
	}

	unresolved := AgentInfoToResponse(api.AgentInfo{
		Name:               "a2",
		ConfigResolved:     false,
		KubernetesIdentity: k8sID,
	})
	if unresolved.KubernetesIdentity != nil {
		t.Errorf("expected nil KubernetesIdentity when ConfigResolved is false, got %+v", unresolved.KubernetesIdentity)
	}

	nonK8s := AgentInfoToResponse(api.AgentInfo{
		Name:           "a3",
		ConfigResolved: true,
	})
	if nonK8s.KubernetesIdentity != nil {
		t.Errorf("expected nil KubernetesIdentity for non-Kubernetes agent, got %+v", nonK8s.KubernetesIdentity)
	}
}
