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

package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestValidateRuntimeBrokerInstances_KubernetesGCPServiceAccount(t *testing.T) {
	validate := func(typ, sa string) []ValidationError {
		rt := &V1RuntimeTargetConfig{Type: typ, GCPServiceAccount: sa}
		if typ == RuntimeTargetTypeCloudRun {
			rt = cloudRunTarget()
			rt.GCPServiceAccount = sa
		}
		return ValidateRuntimeBrokerInstances([]V1RuntimeBrokerInstanceConfig{
			{Key: "k8s-a", Name: "K8s A", RuntimeTarget: rt},
		})
	}

	// Valid user-managed custom IAM SA and empty (optional) are accepted on kubernetes.
	for _, sa := range []string{
		"",
		"agents-sa@example-project.iam.gserviceaccount.com",
		"tfha-gke-h3-agent@my-gcp-project.iam.gserviceaccount.com",
		"agents-compute@example-project.iam.gserviceaccount.com",
	} {
		if errs := validate(RuntimeTargetTypeKubernetes, sa); len(errs) != 0 {
			t.Errorf("kubernetes target with gcp_service_account=%q refused: %v", sa, errs)
		}
	}

	// Default Compute Engine and App Engine SAs are explicitly refused.
	for name, sa := range map[string]string{
		"compute default":           "123456789012-compute@developer.gserviceaccount.com",
		"compute default uppercase": "123456789012-COMPUTE@DEVELOPER.GSERVICEACCOUNT.COM",
		"app engine default":        "example-project@appspot.gserviceaccount.com",
		"app engine uppercase":      "Example-Project@APPSPOT.GSERVICEACCOUNT.COM",
	} {
		t.Run(name, func(t *testing.T) {
			errs := validate(RuntimeTargetTypeKubernetes, sa)
			if len(errs) != 1 || errs[0].Path != "server.broker.instances[0].runtime_target.gcp_service_account" ||
				!strings.Contains(errs[0].Message, "default service accounts are not allowed") {
				t.Fatalf("got %#v, want default SA refusal", errs)
			}
		})
	}

	// Malformed, non-IAM, uppercase, and Google-managed service agents are refused.
	for name, sa := range map[string]string{
		"not an email":         "agents",
		"user email":           "dev@example.com",
		"service agent":        "service-123456789012@serverless-robot-prod.iam.gserviceaccount.com",
		"gcp-sa service agent": "service-123456789012@gcp-sa-run.iam.gserviceaccount.com",
		"gcp-sa agent":         "robot-agent@gcp-sa-example1.iam.gserviceaccount.com",
		"uppercase name":       "Agents-Sa@example-project.iam.gserviceaccount.com",
		"uppercase project":    "agents-sa@Example-Project.iam.gserviceaccount.com",
		"developer non-def":    "agents-x@developer.gserviceaccount.com",
		"surrounding space":    " agents-sa@example-project.iam.gserviceaccount.com",
	} {
		t.Run(name, func(t *testing.T) {
			errs := validate(RuntimeTargetTypeKubernetes, sa)
			if len(errs) != 1 || errs[0].Path != "server.broker.instances[0].runtime_target.gcp_service_account" ||
				!strings.Contains(errs[0].Message, "gcp_service_account must be a user-managed service account") {
				t.Fatalf("got %#v, want user-managed SA refusal", errs)
			}
		})
	}

	// Rejected on docker and cloudrun targets.
	for _, typ := range []string{RuntimeTargetTypeDocker, RuntimeTargetTypeCloudRun} {
		errs := validate(typ, "agents-sa@example-project.iam.gserviceaccount.com")
		if len(errs) != 1 || errs[0].Path != "server.broker.instances[0].runtime_target.gcp_service_account" ||
			errs[0].Message != "field not valid for runtime target type "+typ {
			t.Fatalf("%s target with gcp_service_account: got %#v", typ, errs)
		}
	}
}

func TestSettingsV1Schema_KubernetesGCPServiceAccount(t *testing.T) {
	yamlFor := func(typ, sa string) []byte {
		return []byte(fmt.Sprintf(`schema_version: "1"
server:
  broker:
    instances:
      - key: k8s-1
        name: Kubernetes
        runtime_target:
          type: %s
          gcp_service_account: %q
`, typ, sa))
	}

	if errs, err := ValidateSettings(yamlFor("kubernetes", "agents-sa@example-project.iam.gserviceaccount.com"), "1"); err != nil || len(errs) != 0 {
		t.Fatalf("valid kubernetes gcp_service_account refused by schema: err=%v errs=%v", err, errs)
	}
	for _, bad := range []string{
		"123456789012-compute@developer.gserviceaccount.com",
		"example-project@appspot.gserviceaccount.com",
		"service-123456789012@gcp-sa-run.iam.gserviceaccount.com",
		"dev@example.com",
	} {
		if errs, err := ValidateSettings(yamlFor("kubernetes", bad), "1"); err == nil && len(errs) == 0 {
			t.Errorf("schema accepted invalid kubernetes gcp_service_account %q", bad)
		}
	}
	if errs, err := ValidateSettings(yamlFor("docker", "agents-sa@example-project.iam.gserviceaccount.com"), "1"); err == nil && len(errs) == 0 {
		t.Errorf("schema accepted gcp_service_account on docker runtime_target")
	}
}

func TestFlatKubernetesGCPHostPair(t *testing.T) {
	cases := []struct {
		name        string
		inst        V1RuntimeBrokerInstanceConfig
		wantEmail   string
		wantProject string
	}{
		{
			name: "valid custom IAM SA",
			inst: V1RuntimeBrokerInstanceConfig{
				Key: "kubernetes",
				RuntimeTarget: &V1RuntimeTargetConfig{
					Type:              RuntimeTargetTypeKubernetes,
					GCPServiceAccount: "tfha-gke-h3-agent@example-project.iam.gserviceaccount.com",
				},
			},
			wantEmail:   "tfha-gke-h3-agent@example-project.iam.gserviceaccount.com",
			wantProject: "example-project",
		},
		{
			name: "mixed case and surrounding whitespace normalized",
			inst: V1RuntimeBrokerInstanceConfig{
				Key: "kubernetes",
				RuntimeTarget: &V1RuntimeTargetConfig{
					Type:              RuntimeTargetTypeKubernetes,
					GCPServiceAccount: "  Agents-SA@My-GKE-Proj.iam.gserviceaccount.com \n",
				},
			},
			wantEmail:   "agents-sa@my-gke-proj.iam.gserviceaccount.com",
			wantProject: "my-gke-proj",
		},
		{
			name: "non-kubernetes target ignored",
			inst: V1RuntimeBrokerInstanceConfig{
				Key: "docker-1",
				RuntimeTarget: &V1RuntimeTargetConfig{
					Type:              RuntimeTargetTypeDocker,
					GCPServiceAccount: "agents-sa@example-project.iam.gserviceaccount.com",
				},
			},
		},
		{
			name: "nil target",
			inst: V1RuntimeBrokerInstanceConfig{Key: "none"},
		},
		{
			name: "empty gcp_service_account",
			inst: V1RuntimeBrokerInstanceConfig{
				Key:           "kubernetes",
				RuntimeTarget: &V1RuntimeTargetConfig{Type: RuntimeTargetTypeKubernetes},
			},
		},
		{
			name: "default compute SA refused",
			inst: V1RuntimeBrokerInstanceConfig{
				Key: "kubernetes",
				RuntimeTarget: &V1RuntimeTargetConfig{
					Type:              RuntimeTargetTypeKubernetes,
					GCPServiceAccount: "123456789012-compute@developer.gserviceaccount.com",
				},
			},
		},
		{
			name: "default app engine SA refused",
			inst: V1RuntimeBrokerInstanceConfig{
				Key: "kubernetes",
				RuntimeTarget: &V1RuntimeTargetConfig{
					Type:              RuntimeTargetTypeKubernetes,
					GCPServiceAccount: "example-project@appspot.gserviceaccount.com",
				},
			},
		},
		{
			name: "service agent refused",
			inst: V1RuntimeBrokerInstanceConfig{
				Key: "kubernetes",
				RuntimeTarget: &V1RuntimeTargetConfig{
					Type:              RuntimeTargetTypeKubernetes,
					GCPServiceAccount: "service-123456789012@gcp-sa-run.iam.gserviceaccount.com",
				},
			},
		},
		{
			name: "malformed SA refused",
			inst: V1RuntimeBrokerInstanceConfig{
				Key: "kubernetes",
				RuntimeTarget: &V1RuntimeTargetConfig{
					Type:              RuntimeTargetTypeKubernetes,
					GCPServiceAccount: "not-an-iam-sa@example.com",
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotEmail, gotProject := FlatKubernetesGCPHostPair(tc.inst)
			if gotEmail != tc.wantEmail || gotProject != tc.wantProject {
				t.Fatalf("FlatKubernetesGCPHostPair() = (%q, %q), want (%q, %q)", gotEmail, gotProject, tc.wantEmail, tc.wantProject)
			}
		})
	}
}
