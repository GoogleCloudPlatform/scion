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

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeGlobalSettingsForValidate points HOME at a fresh temp dir, chdirs into
// it (so project-root discovery can't wander up into a real checkout's
// .scion directory), and writes data as the global settings.yaml.
func writeGlobalSettingsForValidate(t *testing.T, data string) {
	t.Helper()

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Chdir(tmpHome)

	oldProjectPath := projectPath
	projectPath = ""
	t.Cleanup(func() { projectPath = oldProjectPath })

	oldFormat := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = oldFormat })

	globalDir, err := config.GetGlobalDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(globalDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(data), 0644))
}

// runConfigValidate invokes configValidateCmd.RunE and captures its stdout.
// The command's returned error is a generic "validation failed" sentinel;
// the per-file, per-field cause is only in the printed "ERROR: ..." lines,
// so tests that need to pin the cause must inspect the captured output.
func runConfigValidate(t *testing.T) (output string, err error) {
	t.Helper()

	cmd := configValidateCmd
	output = captureStdout(t, func() {
		err = cmd.RunE(cmd, nil)
	})
	return output, err
}

func TestConfigValidateCmd_SubstrateEgressTrustBundleValid(t *testing.T) {
	writeGlobalSettingsForValidate(t, `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_trust_bundle: egress-mitm.ate.dev
`)

	cmd := configValidateCmd
	err := cmd.RunE(cmd, nil)
	require.NoError(t, err, "a documented egress_trust_bundle value should validate cleanly via `scion config validate`")
}

func TestConfigValidateCmd_SubstrateRouterTLSFieldsValid(t *testing.T) {
	writeGlobalSettingsForValidate(t, `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      ca_file: "/run/podidentity.podcert.ate.dev/servicedns-ca/trust-bundle.pem"
      router_ca_file: "/run/podidentity.podcert.ate.dev/servicedns-ca/trust-bundle.pem"
      router_client_cert_file: "/run/podidentity.podcert.ate.dev/credential-bundle.pem"
      router_server_name: "atenet-router.ate-system.svc"
      router_connect_endpoint: "atenet-router.ate-system.svc:8444"
      api_client_cert_file: "/run/podidentity.podcert.ate.dev/credential-bundle.pem"
`)

	cmd := configValidateCmd
	err := cmd.RunE(cmd, nil)
	require.NoError(t, err, "documented router and ateapi TLS fields should validate cleanly via `scion config validate`")
}

func TestConfigValidateCmd_SubstrateBogusKeyFails(t *testing.T) {
	writeGlobalSettingsForValidate(t, `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      bogus_field: "nope"
`)

	output, err := runConfigValidate(t)
	require.Error(t, err, "an unknown key in the substrate object should fail `scion config validate`")
	assert.Contains(t, output, "runtimes/substrate-prod/substrate",
		"the error output should name the substrate object path that failed validation")
}

func TestConfigValidateCmd_SubstrateEgressTrustBundleInvalidValue(t *testing.T) {
	writeGlobalSettingsForValidate(t, `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_trust_bundle: some-other-bundle
`)

	output, err := runConfigValidate(t)
	require.Error(t, err, "an unsupported egress_trust_bundle value should fail `scion config validate`")
	assert.Contains(t, output, "runtimes/substrate-prod/substrate/egress_trust_bundle",
		"the error output should name the egress_trust_bundle field that failed validation")
}

func TestConfigValidateCmd_SubstrateDualTrustAndEgressRulesValid(t *testing.T) {
	writeGlobalSettingsForValidate(t, `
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
      egress_default_protocol: tls_passthrough
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          protocol: https
          replace_headers:
            - header: x-api-key
              credential_uri: ate-secret://k8s.io/default/scion-creds/anthropic/api-key
              placeholder_env: ANTHROPIC_API_KEY
`)

	cmd := configValidateCmd
	err := cmd.RunE(cmd, nil)
	require.NoError(t, err, "dual trust bundles and egress_rules should validate cleanly via `scion config validate`")
}
