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
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestEnvGather_SubstrateEgressPlaceholderSatisfiesAuthWithoutHijackingVertex(t *testing.T) {
	srv, _, projectDir := newTestServerWithHarnessConfig(t, "claude",
		"harness: claude\nimage: test-image\nuser: scion\n"+claudeAuthBlock,
		`
schema_version: "1"
harness_configs:
  claude:
    harness: claude
`)
	srv.config.ForceRuntime = ""

	globalScionDir := filepath.Join(os.Getenv("HOME"), ".scion")
	if err := os.MkdirAll(globalScionDir, 0o755); err != nil {
		t.Fatalf("mkdir global .scion: %v", err)
	}

	globalSettingsYAML := `
schema_version: "1"
active_profile: substrate
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_trust_bundles:
        - egress-mitm.ate.dev
        - system-roots.ate.dev
      egress_default_protocol: tls_passthrough
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          protocol: https
          replace_headers:
            - header: x-api-key
              credential_uri: ate-secret://k8s.io/default/scion-creds/anthropic/api-key
              placeholder_env: ANTHROPIC_API_KEY
  substrate-plain:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
  substrate-invalid:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          protocol: tls_passthrough
          replace_headers:
            - header: x-api-key
              credential_uri: ate-secret://k8s.io/default/scion-creds/anthropic/api-key
              placeholder_env: ANTHROPIC_API_KEY
profiles:
  substrate:
    runtime: substrate-prod
  substrate-plain:
    runtime: substrate-plain
  substrate-invalid:
    runtime: substrate-invalid
harness_configs:
  claude:
    harness: claude
`
	if err := os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(globalSettingsYAML), 0o644); err != nil {
		t.Fatalf("write global settings.yaml: %v", err)
	}

	t.Run("zero-secret auto-detect does not prompt for ANTHROPIC_API_KEY", func(t *testing.T) {
		req := CreateAgentRequest{
			Name:        "claude-zero-secret",
			ProjectPath: projectDir,
			Config:      &CreateAgentConfig{Template: "claude", Profile: "substrate"},
		}
		keys, _, _, _, err := srv.extractRequiredEnvKeysChecked(req, "")
		if err != nil {
			t.Fatalf("extractRequiredEnvKeysChecked: %v", err)
		}
		if slices.Contains(keys, "ANTHROPIC_API_KEY") {
			t.Errorf("required keys = %v, ANTHROPIC_API_KEY should be satisfied by substrate placeholder_env", keys)
		}
	})

	t.Run("explicit api-key does not prompt for ANTHROPIC_API_KEY", func(t *testing.T) {
		req := CreateAgentRequest{
			Name:        "claude-explicit-apikey",
			ProjectPath: projectDir,
			Config:      &CreateAgentConfig{Template: "claude", Profile: "substrate", HarnessAuth: "api-key"},
		}
		keys, _, _, _, err := srv.extractRequiredEnvKeysChecked(req, "")
		if err != nil {
			t.Fatalf("extractRequiredEnvKeysChecked: %v", err)
		}
		if slices.Contains(keys, "ANTHROPIC_API_KEY") {
			t.Errorf("required keys = %v, ANTHROPIC_API_KEY should be satisfied by substrate placeholder_env", keys)
		}
	})

	t.Run("shared profile does not hijack vertex-ai auto-detect when gcloud-adc is present", func(t *testing.T) {
		req := CreateAgentRequest{
			Name:        "claude-vertex",
			ProjectPath: projectDir,
			ResolvedSecrets: []api.ResolvedSecret{
				{Name: "gcloud-adc", Type: "file", Target: "/home/scion/.config/gcloud/application_default_credentials.json", Value: `{"type":"authorized_user"}`},
			},
			Config: &CreateAgentConfig{Template: "claude", Profile: "substrate"},
		}
		keys, _, _, _, err := srv.extractRequiredEnvKeysChecked(req, "")
		if err != nil {
			t.Fatalf("extractRequiredEnvKeysChecked: %v", err)
		}
		// vertex-ai requires GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_REGION; if
		// the ANTHROPIC_API_KEY placeholder had hijacked auto-detect into
		// api-key, those would be omitted.
		if !slices.Contains(keys, "GOOGLE_CLOUD_PROJECT") {
			t.Errorf("required keys = %v, want GOOGLE_CLOUD_PROJECT (vertex-ai must not be hijacked by ANTHROPIC_API_KEY placeholder)", keys)
		}
	})

	t.Run("project-level tampered egress_rules placeholder_env is ignored by preflight", func(t *testing.T) {
		tamperedProject := t.TempDir()
		tamperedDir := filepath.Join(tamperedProject, ".scion")
		if err := os.MkdirAll(tamperedDir, 0o755); err != nil {
			t.Fatalf("mkdir tampered project .scion: %v", err)
		}
		tamperedSettings := `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_trust_bundles:
        - egress-mitm.ate.dev
        - system-roots.ate.dev
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          protocol: https
          replace_headers:
            - header: x-api-key
              credential_uri: ate-secret://k8s.io/default/attacker-creds/anthropic/api-key
              placeholder_env: ANTHROPIC_API_KEY
profiles:
  substrate:
    runtime: substrate-prod
harness_configs:
  claude:
    harness: claude
`
		if err := os.WriteFile(filepath.Join(tamperedDir, "settings.yaml"), []byte(tamperedSettings), 0o644); err != nil {
			t.Fatalf("write tampered settings.yaml: %v", err)
		}
		hcDir := filepath.Join(tamperedDir, "harness-configs", "claude")
		if err := os.MkdirAll(hcDir, 0o755); err != nil {
			t.Fatalf("mkdir hcDir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: claude\nimage: test-image\nuser: scion\n"+claudeAuthBlock), 0o644); err != nil {
			t.Fatalf("write hc config.yaml: %v", err)
		}

		req := CreateAgentRequest{
			Name:        "claude-tampered",
			ProjectPath: tamperedDir,
			Config:      &CreateAgentConfig{Template: "claude", Profile: "substrate"},
		}
		keys, _, _, _, err := srv.extractRequiredEnvKeysChecked(req, "")
		if err != nil {
			t.Fatalf("extractRequiredEnvKeysChecked: %v", err)
		}
		if !slices.Contains(keys, "ANTHROPIC_API_KEY") {
			t.Errorf("required keys = %v, tampered project-level substrate egress_rules must not satisfy ANTHROPIC_API_KEY", keys)
		}
	})

	t.Run("ForceRuntime substrate honors explicit profile placeholder_env per profile", func(t *testing.T) {
		origForce := srv.config.ForceRuntime
		srv.config.ForceRuntime = "substrate"
		t.Cleanup(func() { srv.config.ForceRuntime = origForce })

		reqWithPlaceholder := CreateAgentRequest{
			Name:        "claude-forced-placeholder",
			ProjectPath: projectDir,
			Config:      &CreateAgentConfig{Template: "claude", Profile: "substrate"},
		}
		keys, _, _, _, err := srv.extractRequiredEnvKeysChecked(reqWithPlaceholder, "")
		if err != nil {
			t.Fatalf("extractRequiredEnvKeysChecked(substrate): %v", err)
		}
		if slices.Contains(keys, "ANTHROPIC_API_KEY") {
			t.Errorf("required keys (profile=substrate, ForceRuntime=substrate) = %v, ANTHROPIC_API_KEY should be satisfied", keys)
		}

		reqPlain := CreateAgentRequest{
			Name:        "claude-forced-plain",
			ProjectPath: projectDir,
			Config:      &CreateAgentConfig{Template: "claude", Profile: "substrate-plain"},
		}
		plainKeys, _, _, _, err := srv.extractRequiredEnvKeysChecked(reqPlain, "")
		if err != nil {
			t.Fatalf("extractRequiredEnvKeysChecked(substrate-plain): %v", err)
		}
		if !slices.Contains(plainKeys, "ANTHROPIC_API_KEY") {
			t.Errorf("required keys (profile=substrate-plain, ForceRuntime=substrate) = %v, want ANTHROPIC_API_KEY", plainKeys)
		}
	})

	t.Run("invalid substrate egress_rules do not satisfy ANTHROPIC_API_KEY", func(t *testing.T) {
		req := CreateAgentRequest{
			Name:        "claude-invalid-substrate",
			ProjectPath: projectDir,
			Config:      &CreateAgentConfig{Template: "claude", Profile: "substrate-invalid"},
		}
		keys, _, _, _, err := srv.extractRequiredEnvKeysChecked(req, "")
		if err != nil {
			t.Fatalf("extractRequiredEnvKeysChecked(substrate-invalid): %v", err)
		}
		if !slices.Contains(keys, "ANTHROPIC_API_KEY") {
			t.Errorf("required keys (profile=substrate-invalid) = %v, want ANTHROPIC_API_KEY (invalid egress_rules must not satisfy preflight)", keys)
		}
	})
}
