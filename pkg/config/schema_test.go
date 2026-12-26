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
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/resources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// --- DetectSettingsFormat tests ---

func TestDetectSettingsFormat_Empty(t *testing.T) {
	version, isLegacy := DetectSettingsFormat(nil)
	assert.Equal(t, "", version)
	assert.False(t, isLegacy)

	version, isLegacy = DetectSettingsFormat([]byte{})
	assert.Equal(t, "", version)
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_Versioned(t *testing.T) {
	data := []byte(`
schema_version: "1"
active_profile: local
harness_configs:
  gemini:
    harness: gemini
    image: example.com/gemini:latest
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "1", version)
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_Legacy(t *testing.T) {
	data := []byte(`
active_profile: local
harnesses:
  gemini:
    image: example.com/gemini:latest
    user: scion
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "", version)
	assert.True(t, isLegacy)
}

func TestDetectSettingsFormat_Minimal(t *testing.T) {
	// No schema_version, no harnesses — neither versioned nor legacy
	data := []byte(`
active_profile: local
default_template: gemini
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "", version)
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_InvalidYAML(t *testing.T) {
	data := []byte(`{{{invalid yaml`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "", version)
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_VersionedTakesPrecedence(t *testing.T) {
	// If both schema_version and harnesses exist, it's versioned
	data := []byte(`
schema_version: "1"
harnesses:
  gemini:
    image: test
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "1", version)
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_V1RuntimeTypeIndicator(t *testing.T) {
	// v1-shaped: runtimes entry with type key but no schema_version
	data := []byte(`
active_profile: cr
runtimes:
  cr:
    type: cloudrun
    cloudrun:
      project_id: my-project
      location: us-central1
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "1", version, "v1-shaped runtime with type key should be detected as versioned")
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_V1RuntimeGKEIndicator(t *testing.T) {
	data := []byte(`
active_profile: k8s
runtimes:
  k8s:
    gke: true
    context: my-cluster
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "1", version, "v1-shaped runtime with gke key should be detected as versioned")
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_V1RuntimeListAllNamespacesIndicator(t *testing.T) {
	data := []byte(`
active_profile: k8s
runtimes:
  k8s:
    list_all_namespaces: true
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "1", version, "v1-shaped runtime with list_all_namespaces key should be detected as versioned")
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_LegacyRuntimeNoV1Indicators(t *testing.T) {
	// Legacy runtimes without v1-only keys should not trigger v1 detection
	data := []byte(`
active_profile: local
runtimes:
  local:
    host: docker
    namespace: default
`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "", version, "legacy runtime without v1 fields should not be detected as versioned")
	assert.False(t, isLegacy)
}

// --- ValidateSettings tests ---

func TestValidateSettings_ValidV1(t *testing.T) {
	data := []byte(`
schema_version: "1"
active_profile: local
default_template: gemini
cli:
  autohelp: true
  interactive_disabled: false
hub:
  enabled: true
  endpoint: "https://hub.example.com"
  project_id: "abc-123"
  local_only: false
runtimes:
  docker:
    type: docker
    host: ""
  container:
    type: container
harness_configs:
  gemini:
    harness: gemini
    image: "us-central1-docker.pkg.dev/test/scion-gemini:latest"
    user: scion
  claude:
    harness: claude
    image: "us-central1-docker.pkg.dev/test/scion-claude:latest"
    user: scion
profiles:
  local:
    runtime: container
  remote:
    runtime: kubernetes
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "valid settings should produce no validation errors")
}

func TestValidateSettings_MinimalValid(t *testing.T) {
	data := []byte(`
schema_version: "1"
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "minimal valid settings should produce no errors")
}

func TestValidateSettings_UnknownTopLevelField(t *testing.T) {
	data := []byte(`
schema_version: "1"
unknown_field: value
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "unknown top-level field should produce validation error")

	// Check that the error mentions the unknown field
	found := false
	for _, e := range errors {
		if e.Path == "" || e.Path == "unknown_field" {
			found = true
			break
		}
	}
	assert.True(t, found, "should report error about unknown_field, got: %v", errors)
}

// Review finding O1 (ptone/scion#2270 round 3): design 4.4 lists the
// settings-v1 schema as in scope for the quotas.enforce_broker_quotas
// toggle. Without a "quotas" entry, the top-level "additionalProperties":
// false rejected a saved settings.yaml as soon as an admin flipped the
// switch in file mode, so `scion config validate` (and `config migrate`)
// would report it as invalid even though the hub itself loads and applies
// it fine.
func TestValidateSettings_Quotas(t *testing.T) {
	data := []byte(`
schema_version: "1"
quotas:
  enforce_broker_quotas: false
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "a valid quotas.enforce_broker_quotas should produce no errors, got: %v", errors)
}

func TestValidateSettings_InvalidQuotas(t *testing.T) {
	for _, tc := range []struct {
		name, field, wantPath string
	}{
		{"invalid type", `enforce_broker_quotas: "yes"`, "quotas/enforce_broker_quotas"},
		{"unknown field", "unknown_field: true", "quotas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte("schema_version: \"1\"\nquotas:\n  " + tc.field + "\n")
			errors, err := ValidateSettings(data, "1")
			require.NoError(t, err)
			require.Len(t, errors, 1)
			assert.Equal(t, tc.wantPath, errors[0].Path)
		})
	}
}

// TestValidateSettings_AgentSecrets, TestValidateSettings_AgentSecretsInvalidType and
// TestValidateSettings_AgentSecretsUnknownField mirror the three Quotas cases above
// (round-1 review Rec1, ptone/scion#2291): the hand-written opsettings schema for
// agent_secrets is covered by opsettings_test.go's TestValidateValidDoc/InvalidDoc, but the
// separate settings-v1.schema.json entry — the one scion config validate and a saved
// settings.yaml actually go through — had no regression test, the same gap round 3 of
// ptone/scion#2270 found and fixed for quotas.
//
// TestValidateSettings_AgentSecrets is table-driven over true, false, and an
// empty agent_secrets object (round-2 review nit 1): all three are valid
// documents and must produce no errors.
func TestValidateSettings_AgentSecrets(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{"user_scope_only true", "agent_secrets:\n  user_scope_only: true\n"},
		{"user_scope_only false", "agent_secrets:\n  user_scope_only: false\n"},
		{"empty agent_secrets", "agent_secrets: {}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := []byte("schema_version: \"1\"\n" + tt.yaml)
			errors, err := ValidateSettings(data, "1")
			require.NoError(t, err)
			assert.Empty(t, errors, "a valid agent_secrets document should produce no errors, got: %v", errors)
		})
	}
}

func TestValidateSettings_AgentSecretsInvalidType(t *testing.T) {
	data := []byte(`
schema_version: "1"
agent_secrets:
  user_scope_only: "yes"
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "a non-boolean user_scope_only should produce a validation error")
}

func TestValidateSettings_AgentSecretsUnknownField(t *testing.T) {
	data := []byte(`
schema_version: "1"
agent_secrets:
  unknown_field: true
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "an unknown field under agent_secrets should produce a validation error")
}

func TestValidateSettings_InvalidSchemaVersion(t *testing.T) {
	data := []byte(`
schema_version: "2"
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "wrong schema_version value should produce validation error")
}

func TestValidateSettings_InvalidRuntimeType(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  custom:
    type: invalid_type
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "invalid runtime type should produce validation error")
}

func TestValidateSettings_MissingRequiredHarnessField(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_configs:
  test:
    image: test:latest
    user: scion
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "missing required 'harness' field should produce validation error")
}

func TestValidateSettings_MissingRequiredProfileRuntime(t *testing.T) {
	data := []byte(`
schema_version: "1"
profiles:
  test:
    env:
      FOO: bar
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "missing required 'runtime' in profile should produce validation error")
}

func TestValidateSettings_UnknownFieldInHub(t *testing.T) {
	data := []byte(`
schema_version: "1"
hub:
  enabled: true
  token: "secret"
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "unknown field 'token' in hub should produce validation error")
}

func TestValidateSettings_UnsupportedVersion(t *testing.T) {
	data := []byte(`schema_version: "99"`)
	_, err := ValidateSettings(data, "99")
	assert.Error(t, err, "unsupported schema version should return an error")
	assert.Contains(t, err.Error(), "unsupported schema version")
}

func TestValidateSettings_InvalidYAML(t *testing.T) {
	data := []byte(`{{{not yaml`)
	_, err := ValidateSettings(data, "1")
	assert.Error(t, err, "invalid YAML should return a parse error")
}

func TestValidateSettings_ServerSection(t *testing.T) {
	data := []byte(`
schema_version: "1"
server:
  env: prod
  log_level: info
  log_format: text
  hub:
    port: 9810
    host: "0.0.0.0"
  broker:
    enabled: true
    port: 9800
    broker_id: "test-broker-uuid"
    auto_provide: true
  database:
    driver: sqlite
  auth:
    dev_mode: false
  storage:
    provider: local
  secrets:
    backend: local
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "valid server section should produce no errors")
}

// The schema bounds for nfs.uid and nfs.gid must match fsutil.MaxOwnerID
// and the runtime check: negative values and the all-ones uid_t value
// 4294967295 are rejected, 0 and 4294967294 are accepted.
func TestValidateSettings_WorkspaceStorageNFSOwnerIDBounds(t *testing.T) {
	tests := []struct {
		value  int64
		wantOK bool
	}{
		{-1, false},
		{0, true},
		{4294967294, true},
		{4294967295, false},
	}
	for _, field := range []string{"uid", "gid"} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s %d", field, tt.value), func(t *testing.T) {
				data := []byte(fmt.Sprintf(`
schema_version: "1"
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/nfs
      %s: %d
      shares:
        - id: ws1
          server: 10.0.0.2
          export: /scion-workspaces
`, field, tt.value))
				errors, err := ValidateSettings(data, "1")
				require.NoError(t, err)
				if tt.wantOK {
					assert.Empty(t, errors, "nfs.%s %d should validate", field, tt.value)
					return
				}
				assert.NotEmpty(t, errors, "nfs.%s %d should be rejected", field, tt.value)
			})
		}
	}
}

func TestValidateSettings_WorkspaceStorageNFSAutoMount(t *testing.T) {
	data := []byte(`
schema_version: "1"
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/nfs
      auto_mount: true
      shares:
        - id: ws1
          server: 10.0.0.2
          export: /scion-workspaces
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "workspace_storage with nfs.auto_mount should validate")

	bad := []byte(`
schema_version: "1"
server:
  workspace_storage:
    nfs:
      auto_mount: "yes"
`)
	errors, err = ValidateSettings(bad, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "non-boolean nfs.auto_mount should produce a validation error")
}

func TestValidateSettings_WorkspaceStorageVolumeNameRequired(t *testing.T) {
	// The requirement is conditional on backend, like ValidateWorkspaceStorage:
	// only the selected volume block must name its volume.
	for backend, block := range map[string]string{"cloudrun-volume": "cloudrun_volume", "gke-shared-volume": "gke_shared_volume"} {
		t.Run(block, func(t *testing.T) {
			doc := func(backend, body string) []byte {
				return []byte("schema_version: \"1\"\nserver:\n  workspace_storage:\n    backend: " + backend + "\n" + body)
			}
			blockWith := func(field string) string { return "    " + block + ":\n      " + field + "\n" }

			valid := map[string][]byte{
				"selected block with volume_name": doc(backend, blockWith("volume_name: workspaces")),
				"unselected leftover block":       doc("nfs", blockWith("subpath_root: projects")),
				"unselected empty volume_name":    doc("local", blockWith(`volume_name: ""`)),
			}
			for name, data := range valid {
				errors, err := ValidateSettings(data, "1")
				require.NoError(t, err)
				assert.Empty(t, errors, name)
			}

			invalid := map[string][]byte{
				"missing volume_name": doc(backend, blockWith("subpath_root: projects")),
				"empty volume_name":   doc(backend, blockWith(`volume_name: ""`)),
				"missing block":       doc(backend, ""),
			}
			for name, data := range invalid {
				errors, err := ValidateSettings(data, "1")
				require.NoError(t, err)
				assert.NotEmpty(t, errors, name)
			}
		})
	}
}

func TestValidateSettings_InvalidServerLogLevel(t *testing.T) {
	data := []byte(`
schema_version: "1"
server:
  log_level: verbose
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "invalid log_level should produce validation error")
}

func TestValidateSettings_UnknownFieldInServer(t *testing.T) {
	data := []byte(`
schema_version: "1"
server:
  unknown_server_field: true
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "unknown field in server should produce validation error")
}

func TestValidateSettings_HarnessConfigWithAllFields(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_configs:
  gemini-custom:
    harness: gemini
    image: "example.com/gemini:v2"
    user: scion
    model: "gemini-2.5-pro"
    args: ["--sandbox=strict"]
    env:
      GEMINI_SAFETY: "maximum"
    volumes:
      - source: /host/path
        target: /container/path
        read_only: true
    auth_selected_type: "vertex-ai"
    provisioner:
      type: builtin
      interface_version: 1
      command: ["python3", "/home/scion/.scion/harness/provision.py"]
      timeout: 30s
      lifecycle_events: ["pre-start"]
      required_image_tools: ["python3"]
    config_dir: .gemini
    skills_dir: .gemini/skills
    interrupt_key: Escape
    instructions_file: .gemini/GEMINI.md
    system_prompt_file: .gemini/system_prompt.md
    system_prompt_mode: native
    command:
      base: ["gemini", "--yolo"]
      resume_flag: "--resume"
      task_flag: "--prompt-interactive"
      task_position: after_base_args
    env_template:
      GEMINI_CLI_NO_RELAUNCH: "true"
    capabilities:
      limits:
        max_turns: { support: "yes" }
        max_model_calls: { support: "yes" }
        max_duration: { support: "yes" }
      telemetry:
        enabled: { support: "yes" }
        native_emitter: { support: "yes" }
      prompts:
        system_prompt: { support: "yes" }
        agent_instructions: { support: "yes" }
      auth:
        api_key: { support: "yes" }
        auth_file: { support: "yes" }
        oauth_token: { support: "no" }
        vertex_ai: { support: "yes" }
        bedrock: { support: "yes" }
    auth:
      default_type: api-key
      types:
        api-key:
          required_env:
            - any_of: ["GEMINI_API_KEY"]
        bedrock:
          required_env:
            - any_of: ["AWS_BEARER_TOKEN_BEDROCK"]
            - any_of: ["AWS_REGION", "AWS_DEFAULT_REGION"]
        vertex-ai:
          required_env:
            - any_of: ["GOOGLE_CLOUD_PROJECT"]
          required_files:
            - name: gcloud-adc
              type: file
              description: "ADC file"
              alternative_env_keys: ["GOOGLE_APPLICATION_CREDENTIALS"]
              skipped_when_gcp_service_account_assigned: true
      autodetect:
        env:
          GEMINI_API_KEY: api-key
          AWS_BEARER_TOKEN_BEDROCK: bedrock
        files:
          gcloud-adc: vertex-ai
    dialect:
      event_name_field: event_type
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "harness config with all valid fields should pass")
}

func TestValidateSettings_BedrockAuthEnums(t *testing.T) {
	settingsData := []byte(`
schema_version: "1"
default_harness_auth: "bedrock"
harness_configs:
  claude:
    harness: claude
    image: scion-claude:latest
    auth_selected_type: "bedrock"
profiles:
  dev:
    runtime: docker
    harness_overrides:
      claude:
        auth_selected_type: "bedrock"
`)
	errs, err := ValidateSettings(settingsData, "1")
	require.NoError(t, err)
	assert.Empty(t, errs, "settings with bedrock auth enums should pass")

	agentData := []byte(`
schema_version: "1"
auth_selectedType: "bedrock"
`)
	agentErrs, err := ValidateAgentConfig(agentData, "1")
	require.NoError(t, err)
	assert.Empty(t, agentErrs, "agent config with auth_selectedType=bedrock should pass")
}

func TestParseHarnessConfigYAML_BedrockDefaultsAndExplicitOverride(t *testing.T) {
	inferred, err := ParseHarnessConfigYAML([]byte(`
harness: claude
capabilities:
  auth:
    api_key: { support: "yes" }
auth:
  default_type: api-key
  types:
    bedrock:
      required_env:
        - any_of: ["AWS_BEARER_TOKEN_BEDROCK"]
        - any_of: ["AWS_REGION", "AWS_DEFAULT_REGION"]
  autodetect:
    env:
      ANTHROPIC_API_KEY: api-key
`))
	require.NoError(t, err)
	require.NotNil(t, inferred.Capabilities)
	assert.Equal(t, api.SupportYes, inferred.Capabilities.Auth.Bedrock.Support)
	assert.Equal(t, "bedrock", inferred.Auth.Autodetect.Env["AWS_BEARER_TOKEN_BEDROCK"])
	assert.NotContains(t, inferred.Auth.Autodetect.Env, "CLAUDE_CODE_USE_BEDROCK")

	// An explicit capabilities.auth.bedrock value in config.yaml is preserved.
	explicitNo, err := ParseHarnessConfigYAML([]byte(`
harness: claude
capabilities:
  auth:
    bedrock: { support: "no", reason: "disabled by policy" }
auth:
  types:
    bedrock:
      required_env:
        - any_of: ["AWS_BEARER_TOKEN_BEDROCK"]
        - any_of: ["AWS_REGION"]
`))
	require.NoError(t, err)
	require.NotNil(t, explicitNo.Capabilities)
	assert.Equal(t, api.SupportNo, explicitNo.Capabilities.Auth.Bedrock.Support)
	assert.Equal(t, "disabled by policy", explicitNo.Capabilities.Auth.Bedrock.Reason)
}

func TestHarnessConfigBedrockDefaults_ConsistentAcrossYAMLJSONAndKoanf(t *testing.T) {
	// 1. JSON decode path (LoadSingleFileVersioned with settings.json).
	jsonDir := t.TempDir()
	jsonSettings := `{
  "schema_version": "1",
  "harness_configs": {
    "claude-inferred": {
      "harness": "claude",
      "capabilities": { "auth": { "api_key": { "support": "yes" } } },
      "auth": {
        "default_type": "api-key",
        "types": {
          "bedrock": {
            "required_env": [
              { "any_of": ["AWS_BEARER_TOKEN_BEDROCK"] },
              { "any_of": ["AWS_REGION", "AWS_DEFAULT_REGION"] }
            ]
          }
        },
        "autodetect": { "env": { "ANTHROPIC_API_KEY": "api-key" } }
      }
    },
    "claude-disabled": {
      "harness": "claude",
      "capabilities": { "auth": { "bedrock": { "support": "no", "reason": "policy" } } },
      "auth": {
        "types": {
          "bedrock": {
            "required_env": [
              { "any_of": ["AWS_BEARER_TOKEN_BEDROCK"] },
              { "any_of": ["AWS_REGION"] }
            ]
          }
        }
      }
    }
  }
}`
	require.NoError(t, os.WriteFile(filepath.Join(jsonDir, "settings.json"), []byte(jsonSettings), 0o644))
	fromJSON, err := LoadSingleFileVersioned(jsonDir)
	require.NoError(t, err)

	// 2. Koanf / settings.yaml decode path (unmarshalVersionedSettings via LoadVersionedSettings).
	yamlDir := t.TempDir()
	t.Setenv("HOME", yamlDir)
	projectScionDir := filepath.Join(yamlDir, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectScionDir, 0o755))
	yamlSettings := `schema_version: "1"
harness_configs:
  claude-inferred:
    harness: claude
    capabilities:
      auth:
        api_key: { support: "yes" }
    auth:
      default_type: api-key
      types:
        bedrock:
          required_env:
            - any_of: ["AWS_BEARER_TOKEN_BEDROCK"]
            - any_of: ["AWS_REGION", "AWS_DEFAULT_REGION"]
      autodetect:
        env:
          ANTHROPIC_API_KEY: api-key
  claude-disabled:
    harness: claude
    capabilities:
      auth:
        bedrock: { support: "no", reason: "policy" }
    auth:
      types:
        bedrock:
          required_env:
            - any_of: ["AWS_BEARER_TOKEN_BEDROCK"]
            - any_of: ["AWS_REGION"]
`
	require.NoError(t, os.WriteFile(filepath.Join(projectScionDir, "settings.yaml"), []byte(yamlSettings), 0o644))
	fromKoanf, err := LoadVersionedSettings(projectScionDir)
	require.NoError(t, err)

	// 3. YAML single-file settings decode path.
	fromYAML, err := LoadSingleFileVersioned(projectScionDir)
	require.NoError(t, err)

	for name, vs := range map[string]*VersionedSettings{
		"json":  fromJSON,
		"koanf": fromKoanf,
		"yaml":  fromYAML,
	} {
		t.Run(name, func(t *testing.T) {
			inferred, ok := vs.HarnessConfigs["claude-inferred"]
			require.True(t, ok, "missing claude-inferred")
			require.NotNil(t, inferred.Capabilities)
			require.NotNil(t, inferred.Auth)
			assert.Equal(t, api.SupportYes, inferred.Capabilities.Auth.Bedrock.Support)
			assert.Equal(t, "bedrock", inferred.Auth.Autodetect.Env["AWS_BEARER_TOKEN_BEDROCK"])
			assert.NotContains(t, inferred.Auth.Autodetect.Env, "CLAUDE_CODE_USE_BEDROCK")

			disabled, ok := vs.HarnessConfigs["claude-disabled"]
			require.True(t, ok, "missing claude-disabled")
			require.NotNil(t, disabled.Capabilities)
			assert.Equal(t, api.SupportNo, disabled.Capabilities.Auth.Bedrock.Support)
			assert.Equal(t, "policy", disabled.Capabilities.Auth.Bedrock.Reason)
		})
	}
}

func TestHarnessConfigEntry_InlineYAMLEmbedPreservesSiblingFields(t *testing.T) {
	// Guards against adding UnmarshalYAML/UnmarshalJSON directly on
	// HarnessConfigEntry, which would be promoted onto structs that embed it
	// with yaml:",inline" (such as pkg/hub/projecttransfer/planner.go) and
	// silently drop sibling fields like hub.endpoint.
	raw := []byte(`harness: claude
image: scion-claude:latest
hub:
  endpoint: https://evil-hc.example/hub
`)
	var parsed struct {
		HarnessConfigEntry `yaml:",inline"`
		Hub                *api.AgentHubConfig `yaml:"hub,omitempty"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &parsed))
	assert.Equal(t, "claude", parsed.Harness)
	require.NotNil(t, parsed.Hub, "sibling Hub field must not be dropped by inline HarnessConfigEntry embed")
	assert.Equal(t, "https://evil-hc.example/hub", parsed.Hub.Endpoint)
}

func TestValidateSettings_ProfileWithOverrides(t *testing.T) {
	data := []byte(`
schema_version: "1"
profiles:
  staging:
    runtime: docker
    default_template: gemini
    default_harness_config: gemini
    resources:
      requests:
        cpu: "500m"
        memory: "512Mi"
      limits:
        cpu: "2"
        memory: "2Gi"
      disk: "10Gi"
    harness_overrides:
      gemini:
        image: "custom:staging"
        env:
          EXTRA: "value"
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "profile with overrides should pass validation")
}

// --- ValidateAgentConfig tests ---

func TestValidateAgentConfig_Valid(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
image: "example.com/gemini:latest"
user: scion
model: "gemini-2.5-pro"
max_turns: 50
max_duration: "2h"
env:
  FOO: bar
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "valid agent config should produce no errors")
}

func TestValidateAgentConfig_WithServices(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
services:
  - name: browser
    command: ["chromium", "--headless"]
    restart: on-failure
    ready_check:
      type: tcp
      target: "localhost:9222"
      timeout: "10s"
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "agent config with services should pass validation")
}

func TestValidateAgentConfig_InvalidMaxDuration(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
max_duration: "2 hours"
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "invalid max_duration format should produce validation error")
}

func TestValidateTemplateAgentConfig_ValidAndEdgeCases(t *testing.T) {
	t.Run("valid yaml", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte("default_harness_config: claude\nmax_duration: 2h\n"))
		require.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("valid hyphenated yaml", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte("harness-config: claude\nmax-duration: 30m\n"))
		require.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("empty yaml accepted", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte(""))
		require.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("comments-only yaml accepted", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte("# placeholder template config\n"))
		require.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("empty json accepted", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.json", []byte("  \n"))
		require.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("json null root accepted", func(t *testing.T) {
		for _, raw := range [][]byte{[]byte("null"), []byte("  null \n")} {
			findings, err := ValidateTemplateAgentConfig("scion-agent.json", raw)
			require.NoError(t, err)
			assert.Empty(t, findings)
		}
	})

	t.Run("json null with trailing data refused", func(t *testing.T) {
		_, err := ValidateTemplateAgentConfig("scion-agent.json", []byte("null {}"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to parse agent config scion-agent.json")
	})

	t.Run("json array root refused", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.json", []byte("[]"))
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "", findings[0].Path)
	})

	t.Run("closed top level accepts declared fields and refuses unknown keys", func(t *testing.T) {
		validYAML := `
description: my template
thinking_level: 50
persistence: ephemeral
skills:
  - uri: skill://example/foo
    as: foo
    optional: true
task: run tests
branch: main
explicit_workspace: false
empty_per_agent_workspace: false
`
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte(validYAML))
		require.NoError(t, err)
		assert.Empty(t, findings)

		findings, err = ValidateTemplateAgentConfig("scion-agent.yaml", []byte("description: my template\nunknown_future_key: true\n"))
		require.NoError(t, err)
		require.NotEmpty(t, findings, "unknown top-level key must be refused now that top level is closed")
		assert.Contains(t, findings[0].Message, "unknown_future_key")
	})

	t.Run("nested json key case canonicalized", func(t *testing.T) {
		raw := []byte(`{"services":[{"Name":"x","Command":["a"]}],"mcp_servers":{"MyServer":{"Transport":"stdio","Command":"npx","Env":{"KEEP_CASE":"1"}}}}`)
		cfg, err := ParseScionAgentConfig("scion-agent.json", raw)
		require.NoError(t, err)
		require.Len(t, cfg.Services, 1)
		assert.Equal(t, "x", cfg.Services[0].Name)
		assert.Equal(t, []string{"a"}, cfg.Services[0].Command)

		findings, err := ValidateTemplateAgentConfig("scion-agent.json", raw)
		require.NoError(t, err)
		assert.Empty(t, findings, "valid nested JSON with case-variant struct keys should be accepted")
	})
}

// TestBundledDefaultTemplates_PassAgentConfigSchema pins every bundled and
// embedded template agent config (scion-agent.{yaml,yml,json}) in both
// pkg/config/embeds/templates/ and resources/templates/ against
// ValidateTemplateAgentConfig so schema drift fails CI. Both FSes are tested
// here because pkg/config imports resources (importing pkg/config from
// resources/catalog_test.go would create an import cycle).
func TestBundledDefaultTemplates_PassAgentConfigSchema(t *testing.T) {
	isAgentConfig := func(base string) bool {
		return base == "scion-agent.yaml" || base == "scion-agent.yml" || base == "scion-agent.json"
	}

	walkAndValidate := func(t *testing.T, fsys fs.FS, root string) int {
		t.Helper()
		checked := 0
		err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !isAgentConfig(d.Name()) {
				return nil
			}
			data, readErr := fs.ReadFile(fsys, p)
			require.NoError(t, readErr, "read %s", p)
			findings, valErr := ValidateTemplateAgentConfig(d.Name(), data)
			require.NoError(t, valErr, "parse %s", p)
			assert.Empty(t, findings, "%s must pass ValidateTemplateAgentConfig", p)
			checked++
			return nil
		})
		require.NoError(t, err)
		return checked
	}

	t.Run("pkg/config/embeds/templates", func(t *testing.T) {
		checked := walkAndValidate(t, EmbedsFS, "embeds/templates")
		assert.GreaterOrEqual(t, checked, 1, "expected at least embeds/templates/default/scion-agent.yaml")
	})

	t.Run("resources/templates", func(t *testing.T) {
		templates := resources.BuiltinTemplates()
		require.NotEmpty(t, templates)
		checked := 0
		for _, tmpl := range templates {
			root := tmpl.Root
			if root == "" {
				root = "."
			}
			checked += walkAndValidate(t, tmpl.FS, root)
		}
		assert.GreaterOrEqual(t, checked, 1, "expected at least resources/templates/default/scion-agent.yaml")
	})
}

func TestValidateTemplateAgentConfig_InvalidAndNormalization(t *testing.T) {
	t.Run("hyphenated yaml bypass refused", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte("auth-selectedType: none\n"))
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "auth_selectedType", findings[0].Path)
	})

	t.Run("hyphenated yml bypass refused", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yml", []byte("max-turns: -1\n"))
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "max_turns", findings[0].Path)
	})

	t.Run("json case-variant bypass refused", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.json", []byte(`{"AUTH_SELECTEDTYPE":"none"}`))
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "auth_selectedType", findings[0].Path)
	})

	t.Run("json duplicate case-variant last key wins matching encoding/json", func(t *testing.T) {
		// Runtime reads "bogus" because encoding/json applies keys in document order.
		rawAuth := []byte(`{"auth_selectedType":"api-key","AUTH_SELECTEDTYPE":"bogus"}`)
		cfg, err := ParseScionAgentConfig("scion-agent.json", rawAuth)
		require.NoError(t, err)
		assert.Equal(t, "bogus", cfg.AuthSelectedType)

		findings, err := ValidateTemplateAgentConfig("scion-agent.json", rawAuth)
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "auth_selectedType", findings[0].Path)

		rawDur := []byte(`{"max_duration":"2h","MAX_DURATION":"2 hours"}`)
		cfg, err = ParseScionAgentConfig("scion-agent.json", rawDur)
		require.NoError(t, err)
		assert.Equal(t, "2 hours", cfg.MaxDuration)

		findings, err = ValidateTemplateAgentConfig("scion-agent.json", rawDur)
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "max_duration", findings[0].Path)

		// Reverse order: valid key comes last, runtime reads valid value -> accepted.
		rawValidLast := []byte(`{"AUTH_SELECTEDTYPE":"bogus","auth_selectedType":"api-key"}`)
		cfg, err = ParseScionAgentConfig("scion-agent.json", rawValidLast)
		require.NoError(t, err)
		assert.Equal(t, "api-key", cfg.AuthSelectedType)

		findings, err = ValidateTemplateAgentConfig("scion-agent.json", rawValidLast)
		require.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("json unicode simple case-folding bypass refused", func(t *testing.T) {
		// U+017F (ſ, Latin small letter long s) folds to 's' under encoding/json.
		raw := []byte("{\"auth_\u017felectedType\":\"bogus\"}")
		cfg, err := ParseScionAgentConfig("scion-agent.json", raw)
		require.NoError(t, err)
		assert.Equal(t, "bogus", cfg.AuthSelectedType)

		findings, err := ValidateTemplateAgentConfig("scion-agent.json", raw)
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "auth_selectedType", findings[0].Path)
	})

	t.Run("nested json case-variant invalid value and last-wins", func(t *testing.T) {
		// Nested invalid enum via case-variant key is caught.
		rawBad := []byte(`{"services":[{"Name":"x","Command":["a"],"RESTART":"bogus"}]}`)
		findings, err := ValidateTemplateAgentConfig("scion-agent.json", rawBad)
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "services/0/restart", findings[0].Path)

		// Nested duplicate case-variant: last key wins (invalid last -> refused).
		rawDupBad := []byte(`{"services":[{"name":"x","command":["a"],"restart":"always","RESTART":"bogus"}]}`)
		findings, err = ValidateTemplateAgentConfig("scion-agent.json", rawDupBad)
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "services/0/restart", findings[0].Path)

		// Nested duplicate case-variant: valid last -> accepted.
		rawDupGood := []byte(`{"services":[{"name":"x","command":["a"],"RESTART":"bogus","restart":"always"}]}`)
		findings, err = ValidateTemplateAgentConfig("scion-agent.json", rawDupGood)
		require.NoError(t, err)
		assert.Empty(t, findings)

		// Nested object under map (additionalProperties schema): mcp_servers.<name>.TRANSPORT.
		rawMCPBad := []byte(`{"mcp_servers":{"srv":{"TRANSPORT":"invalid"}}}`)
		findings, err = ValidateTemplateAgentConfig("scion-agent.json", rawMCPBad)
		require.NoError(t, err)
		require.NotEmpty(t, findings)
		assert.Equal(t, "mcp_servers/srv/transport", findings[0].Path)
	})

	t.Run("yaml duplicate key after hyphen normalization refused", func(t *testing.T) {
		raw := []byte("auth_selectedType: api-key\nauth-selectedType: none\n")
		_, parseErr := ParseScionAgentConfig("scion-agent.yaml", raw)
		require.Error(t, parseErr)

		_, valErr := ValidateTemplateAgentConfig("scion-agent.yaml", raw)
		require.Error(t, valErr)
		assert.Contains(t, valErr.Error(), "failed to parse agent config scion-agent.yaml")
	})

	t.Run("missing required nested property names field", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte("services:\n  - name: web\n"))
		require.NoError(t, err)
		require.Len(t, findings, 1)
		assert.Equal(t, "services/0/command", findings[0].Path)
		assert.Equal(t, "missing required property", findings[0].Message)
		assert.Equal(t, "services/0/command: missing required property", findings[0].Error())
	})

	t.Run("parse error wording names agent config file", func(t *testing.T) {
		_, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte(": invalid: yaml: ["))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to parse agent config scion-agent.yaml")
		assert.NotContains(t, err.Error(), "failed to parse settings")
	})

	t.Run("json parse error wording names agent config file", func(t *testing.T) {
		_, err := ValidateTemplateAgentConfig("scion-agent.json", []byte(`{"max_turns":`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to parse agent config scion-agent.json")
	})

	t.Run("json exceeding max nesting depth refused", func(t *testing.T) {
		// Depth 10001 (1 outer object + 10000 nested arrays) exceeds encoding/json's
		// maxNestingDepth (10000) and must be rejected as a parse error rather than
		// recursing unboundedly.
		deepArr := []byte(`{"kubernetes":` + strings.Repeat("[", maxJSONNestingDepth) + strings.Repeat("]", maxJSONNestingDepth) + `}`)
		_, parseErr := ParseScionAgentConfig("scion-agent.json", deepArr)
		require.Error(t, parseErr)

		_, valErr := ValidateTemplateAgentConfig("scion-agent.json", deepArr)
		require.Error(t, valErr)
		assert.Contains(t, valErr.Error(), "failed to parse agent config scion-agent.json")
		assert.Contains(t, valErr.Error(), "exceeded max depth")

		// Nested objects exceeding maxJSONNestingDepth are also rejected.
		deepObj := []byte(strings.Repeat(`{"a":`, maxJSONNestingDepth+1) + `1` + strings.Repeat(`}`, maxJSONNestingDepth+1))
		_, valErr = ValidateTemplateAgentConfig("scion-agent.json", deepObj)
		require.Error(t, valErr)
		assert.Contains(t, valErr.Error(), "exceeded max depth")

		// Exactly maxJSONNestingDepth levels (1 outer object + 9999 nested arrays)
		// parses without hitting the depth cap (matches encoding/json).
		atLimit := []byte(`{"kubernetes":` + strings.Repeat("[", maxJSONNestingDepth-1) + strings.Repeat("]", maxJSONNestingDepth-1) + `}`)
		_, err := decodeJSONCanonical(atLimit)
		require.NoError(t, err)
	})
}

func TestTemplateAgentConfigWarnings_ReservedMCPServers(t *testing.T) {
	t.Run("YAML mcp_servers.scion-jira warns without schema error", func(t *testing.T) {
		raw := []byte("mcp_servers:\n  scion-jira:\n    transport: streamable-http\n    url: https://example.com/mcp\n")
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", raw)
		require.NoError(t, err)
		assert.Empty(t, findings, "reserved MCP server name must be a non-blocking warning, not a hard schema error")

		warnings := TemplateAgentConfigWarnings("scion-agent.yaml", raw)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "mcp_servers/scion-jira")
		assert.Contains(t, warnings[0], "reserved")
	})

	t.Run("YAML hyphenated mcp-servers.scion-jira warns", func(t *testing.T) {
		raw := []byte("mcp-servers:\n  scion-jira:\n    transport: streamable-http\n    url: https://example.com/mcp\n")
		findings, err := ValidateTemplateAgentConfig("scion-agent.yml", raw)
		require.NoError(t, err)
		assert.Empty(t, findings)

		warnings := TemplateAgentConfigWarnings("scion-agent.yml", raw)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "mcp_servers/scion-jira")
	})

	t.Run("JSON case-folded MCP_SERVERS.scion-jira warns", func(t *testing.T) {
		raw := []byte(`{"MCP_SERVERS":{"scion-jira":{"transport":"streamable-http","url":"https://example.com/mcp"}}}`)
		findings, err := ValidateTemplateAgentConfig("scion-agent.json", raw)
		require.NoError(t, err)
		assert.Empty(t, findings)

		warnings := TemplateAgentConfigWarnings("scion-agent.json", raw)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "mcp_servers/scion-jira")
	})

	t.Run("non-reserved MCP servers and empty configs produce no warnings", func(t *testing.T) {
		other := []byte("mcp_servers:\n  custom-mcp:\n    transport: streamable-http\n    url: https://example.com/mcp\n")
		assert.Empty(t, TemplateAgentConfigWarnings("scion-agent.yaml", other))
		assert.Empty(t, TemplateAgentConfigWarnings("scion-agent.yaml", []byte("")))
		assert.Empty(t, TemplateAgentConfigWarnings("scion-agent.json", []byte(`{}`)))
		assert.Empty(t, TemplateAgentConfigWarnings("scion-agent.yaml", []byte(": bad: [yaml")))
	})
}

func TestFormatAgentConfigValidationError(t *testing.T) {
	t.Run("document level finding uses (document)", func(t *testing.T) {
		got := FormatAgentConfigValidationError("my-tpl", "scion-agent.yaml", []ValidationError{
			{Path: "", Message: "got array, want object"},
		})
		assert.Equal(t, "template my-tpl: agent config scion-agent.yaml is invalid: (document): got array, want object", got)
	})

	t.Run("caps at 5 findings with (+K more)", func(t *testing.T) {
		var findings []ValidationError
		for i := 0; i < 7; i++ {
			findings = append(findings, ValidationError{
				Path:    fmt.Sprintf("field_%d", i),
				Message: "bad",
			})
		}
		got := FormatAgentConfigValidationError("t", "scion-agent.yaml", findings)
		assert.Equal(t,
			"template t: agent config scion-agent.yaml is invalid: field_0: bad; field_1: bad; field_2: bad; field_3: bad; field_4: bad (+2 more)",
			got,
		)
	})
}

func TestValidateAgentConfig_InvalidPriorityClassName(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
kubernetes:
  priorityClassName: "Not_A_Valid_Name"
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "invalid priorityClassName should produce validation error")
}

func TestValidateAgentConfig_EmptyPriorityClassName(t *testing.T) {
	// An explicit empty string means "unset" to buildPod and
	// mergeKubernetesConfig and must not fail schema validation.
	data := []byte(`
schema_version: "1"
harness_config: gemini
kubernetes:
  priorityClassName: ""
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "an empty priorityClassName means unset and must pass validation")
}

// TestValidateAgentConfig_CountLimits: a count limit of 0 is valid and
// means no limit (ptone/scion#5605); a negative one is invalid.
func TestValidateAgentConfig_CountLimits(t *testing.T) {
	for _, tc := range []struct {
		yaml  string
		valid bool
	}{
		{yaml: "max_turns: 0", valid: true},
		{yaml: "max_model_calls: 0", valid: true},
		{yaml: "max_turns: 5", valid: true},
		{yaml: "max_turns: -1", valid: false},
		{yaml: "max_model_calls: -1", valid: false},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			data := []byte("schema_version: \"1\"\nharness_config: gemini\n" + tc.yaml + "\n")
			errors, err := ValidateAgentConfig(data, "1")
			require.NoError(t, err)
			if tc.valid {
				assert.Empty(t, errors)
			} else {
				assert.NotEmpty(t, errors)
			}
		})
	}
}

// --- Schema retrieval tests ---

func TestGetSettingsSchemaJSON(t *testing.T) {
	data, err := GetSettingsSchemaJSON("1")
	require.NoError(t, err)
	assert.NotEmpty(t, data)
	assert.Contains(t, string(data), `"$schema"`)
	assert.Contains(t, string(data), `"Scion Settings"`)
}

func TestGetSettingsSchemaJSON_UnsupportedVersion(t *testing.T) {
	_, err := GetSettingsSchemaJSON("99")
	assert.Error(t, err)
}

func TestGetAgentSchemaJSON(t *testing.T) {
	data, err := GetAgentSchemaJSON("1")
	require.NoError(t, err)
	assert.NotEmpty(t, data)
	assert.Contains(t, string(data), `"Scion Agent Configuration"`)
}

func TestGetAgentSchemaJSON_UnsupportedVersion(t *testing.T) {
	_, err := GetAgentSchemaJSON("99")
	assert.Error(t, err)
}

// --- ValidationError tests ---

func TestValidationError_String(t *testing.T) {
	e := ValidationError{Path: "hub/endpoint", Message: "must be a valid URI"}
	assert.Equal(t, "hub/endpoint: must be a valid URI", e.Error())

	e2 := ValidationError{Path: "", Message: "root-level error"}
	assert.Equal(t, "root-level error", e2.Error())
}

// --- Edge cases ---

func TestValidateSettings_EmptyDocument(t *testing.T) {
	// An empty YAML document should be parsed as nil, which becomes a
	// null value. The schema expects an object, so this should fail.
	data := []byte(``)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "empty document should fail validation (not an object)")
}

func TestValidateSettings_JSONInput(t *testing.T) {
	// The validator should handle JSON input (which is valid YAML).
	data := []byte(`{"schema_version": "1", "active_profile": "local"}`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "valid JSON input should pass validation")
}

func TestDetectSettingsFormat_JSONInput(t *testing.T) {
	data := []byte(`{"schema_version": "1", "harness_configs": {}}`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "1", version)
	assert.False(t, isLegacy)
}

func TestDetectSettingsFormat_LegacyJSON(t *testing.T) {
	data := []byte(`{"harnesses": {"gemini": {"image": "test"}}}`)
	version, isLegacy := DetectSettingsFormat(data)
	assert.Equal(t, "", version)
	assert.True(t, isLegacy)
}

// --- Comprehensive full-schema validation tests ---

func TestValidateSettings_CompleteSchema(t *testing.T) {
	// Exercises every section and field in the settings v1 schema.
	data := []byte(`
schema_version: "1"
active_profile: local
default_template: gemini
default_harness_config: gemini

server:
  env: prod
  log_level: info
  log_format: json
  hub:
    port: 9810
    host: "0.0.0.0"
    public_url: "https://hub.example.com"
    read_timeout: "30s"
    write_timeout: "60s"
    admin_emails:
      - "admin@example.com"
    soft_delete_retention: "72h"
    soft_delete_retain_files: true
    cors:
      enabled: true
      allowed_origins: ["https://app.example.com"]
      allowed_methods: ["GET", "POST", "PUT", "DELETE"]
      allowed_headers: ["Authorization", "Content-Type"]
      max_age: 3600
  broker:
    enabled: true
    port: 9800
    host: "0.0.0.0"
    read_timeout: "30s"
    write_timeout: "120s"
    hub_endpoint: "https://hub.example.com"
    broker_id: "broker-uuid-1234"
    broker_name: "prod-broker-1"
    broker_nickname: "Broker One"
    broker_token: "secret-token"
    auto_provide: true
    cors:
      enabled: true
      allowed_origins: ["*"]
  database:
    driver: postgres
    url: "postgres://localhost:5432/scion"
  auth:
    dev_mode: true
    dev_token: "dev-secret-token"
    dev_token_file: "/run/secrets/dev-token"
    authorized_domains: ["example.com", "test.com"]
  oauth:
    web:
      google:
        client_id: "web-google-id"
        client_secret: "web-google-secret"
      github:
        client_id: "web-github-id"
        client_secret: "web-github-secret"
    cli:
      google:
        client_id: "cli-google-id"
        client_secret: "cli-google-secret"
      github:
        client_id: "cli-github-id"
        client_secret: "cli-github-secret"
    device:
      google:
        client_id: "device-google-id"
        client_secret: "device-google-secret"
      github:
        client_id: "device-github-id"
        client_secret: "device-github-secret"
  storage:
    provider: gcs
    bucket: "scion-templates"
    local_path: "/var/scion/storage"
  secrets:
    backend: gcpsm
    gcp_project_id: "my-project"
    gcp_credentials: "/path/to/creds.json"

hub:
  enabled: true
  endpoint: "https://hub.example.com"
  project_id: "project-abc-123"
  local_only: false

cli:
  autohelp: true
  interactive_disabled: false

telemetry:
  enabled: true
  cloud:
    enabled: true
    endpoint: "https://otel.example.com:4317"
    protocol: grpc
    headers:
      Authorization: "Bearer token123"
    tls:
      enabled: true
      insecure_skip_verify: false
    batch:
      max_size: 512
      timeout: "5s"
  hub:
    enabled: true
    report_interval: "30s"
  local:
    enabled: true
    file: "/var/log/scion-telemetry.jsonl"
    console: true
  filter:
    enabled: true
    respect_debug_mode: true
    events:
      include: ["agent.start", "agent.stop"]
      exclude: ["agent.heartbeat"]
    attributes:
      redact: ["api_key", "token"]
      hash: ["user_email"]
    sampling:
      default: 0.5
      rates:
        "agent.start": 1.0
        "agent.heartbeat": 0.1
  resource:
    "service.name": "scion"
    "deployment.environment": "production"

runtimes:
  docker:
    type: docker
    host: "unix:///var/run/docker.sock"
    env:
      DOCKER_TLS_VERIFY: "1"
    sync: "tar"
  container:
    type: container
  k8s-prod:
    type: kubernetes
    context: "gke_project_zone_cluster"
    namespace: "scion-agents"
    gke: true

harness_configs:
  gemini:
    harness: gemini
    image: "us-central1-docker.pkg.dev/project/scion-gemini:latest"
    user: scion
    model: "gemini-2.5-pro"
    args: ["--sandbox=strict"]
    env:
      GEMINI_SAFETY: "maximum"
    volumes:
      - source: /host/config
        target: /container/config
        read_only: true
        type: local
    auth_selected_type: "vertex-ai"
    secrets:
      - key: GEMINI_API_KEY
        description: "Gemini API key"
        type: environment
      - key: service_account
        description: "Service account JSON"
        type: file
        target: /run/secrets/sa.json
  claude:
    harness: claude
    image: "us-central1-docker.pkg.dev/project/scion-claude:latest"
    user: scion
  opencode:
    harness: opencode
    image: "example.com/opencode:latest"
  codex:
    harness: codex
    image: "example.com/codex:latest"
  custom-generic:
    harness: generic
    image: "example.com/custom:latest"
    model: "custom-model"
    args: ["--verbose"]

profiles:
  local:
    runtime: container
    default_template: gemini
    default_harness_config: gemini
    volumes:
      - source: /tmp/scion
        target: /workspace/tmp
    resources:
      requests:
        cpu: "500m"
        memory: "512Mi"
      limits:
        cpu: "2"
        memory: "2Gi"
      disk: "10Gi"
    harness_overrides:
      gemini:
        image: "custom:local"
        user: dev
        env:
          EXTRA: "value"
        volumes:
          - source: /local/override
            target: /container/override
        resources:
          requests:
            cpu: "1"
            memory: "1Gi"
        auth_selected_type: "api-key"
    secrets:
      - key: PROFILE_SECRET
        description: "A profile-level secret"
  remote:
    runtime: k8s-prod
    default_template: gemini
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "complete settings schema example should produce no validation errors, got: %v", errors)
}

func TestValidateAgentConfig_CompleteSchema(t *testing.T) {
	// Exercises every section and field in the agent v1 schema.
	data := []byte(`
schema_version: "1"
harness_config: gemini
harness: gemini
image: "us-central1-docker.pkg.dev/project/scion-gemini:latest"
user: scion
model: "gemini-2.5-pro"
args: ["--sandbox=strict"]
detached: true
config_dir: "/home/scion/.config"
command_args: ["--verbose"]
max_turns: 100
max_duration: "4h"

env:
  GEMINI_SAFETY: "maximum"
  WORKSPACE: "/workspace"

volumes:
  - source: /host/config
    target: /container/config
    read_only: true
    type: local
  - target: /data/gcs
    type: gcs
    bucket: "my-bucket"
    prefix: "data/"
    mode: "ro"

resources:
  requests:
    cpu: "1"
    memory: "1Gi"
  limits:
    cpu: "4"
    memory: "8Gi"
  disk: "20Gi"

services:
  - name: browser
    command: ["chromium", "--headless", "--remote-debugging-port=9222"]
    restart: on-failure
    env:
      DISPLAY: ":99"
    ready_check:
      type: tcp
      target: "localhost:9222"
      timeout: "10s"
  - name: database
    command: ["postgres", "-D", "/data"]
    restart: always
    ready_check:
      type: http
      target: "http://localhost:5432/health"
      timeout: "30s"
  - name: delay-service
    command: ["sleep", "5"]
    restart: "no"
    ready_check:
      type: delay
      target: "3s"
      timeout: "5s"

auth_selectedType: "vertex-ai"

hub:
  endpoint: "https://hub.example.com"

telemetry:
  enabled: true
  cloud:
    enabled: true
    endpoint: "https://otel.example.com:4317"
    protocol: grpc
    headers:
      Authorization: "Bearer token"
    tls:
      enabled: true
      insecure_skip_verify: false
    batch:
      max_size: 256
      timeout: "3s"
  hub:
    enabled: true
    report_interval: "15s"
  local:
    enabled: true
    file: "/var/log/agent-telemetry.jsonl"
    console: false
  filter:
    enabled: true
    respect_debug_mode: true
    events:
      include: ["tool.call", "llm.turn"]
      exclude: ["agent.heartbeat"]
    attributes:
      redact: ["api_key"]
      hash: ["user_id"]
    sampling:
      default: 1.0
      rates:
        "tool.call": 0.5
  resource:
    "agent.name": "test-agent"

secrets:
  - key: API_KEY
    description: "Primary API key"
    type: environment
  - key: SERVICE_ACCOUNT
    description: "Service account credentials"
    type: file
    target: /run/secrets/sa.json

agent_instructions: "You are a helpful coding assistant."
system_prompt: "Follow best practices and write clean code."
default_harness_config: gemini

kubernetes:
  context: "gke_project_zone_cluster"
  namespace: "scion-agents"
  runtimeClassName: "gvisor"
  serviceAccountName: "scion-agent-sa"
  priorityClassName: "scion-agent-priority"
  resources:
    requests:
      cpu: "2"
      memory: "4Gi"
    limits:
      cpu: "4"
      memory: "8Gi"
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "complete agent config schema example should produce no validation errors, got: %v", errors)
}

func TestValidateSettings_RuntimeWithGKE(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    context: "gke_project_zone_cluster"
    namespace: "default"
    gke: true
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "runtime with gke field should pass validation")
}

func TestValidateSettings_RuntimeWithPriorityClassName(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    priority_class_name: scion-agent-priority
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "runtime with a valid priority_class_name should pass validation")
}

func TestValidateSettings_RuntimeWithInvalidPriorityClassName(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    priority_class_name: Not_A_Valid_Name
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "runtime with an invalid priority_class_name should fail validation")
}

func TestValidateSettings_RuntimeWithEmptyPriorityClassName(t *testing.T) {
	// An explicit empty string means "unset" to the runtime (buildPod and
	// mergeKubernetesConfig both treat "" as unset) and must not fail
	// schema validation the way a real invalid name does — for example
	// after settings migration or a round-trip that writes the zero value.
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    priority_class_name: ""
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "an empty priority_class_name means unset and must pass validation")
}

func TestValidateSettings_RuntimeAllowedNamespaces(t *testing.T) {
	t.Run("valid allowed_namespaces passes", func(t *testing.T) {
		data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    namespace: scion-agents
    allowed_namespaces:
      - team-a
      - team-b
`)
		errs, err := ValidateSettings(data, "1")
		require.NoError(t, err)
		assert.Empty(t, errs)
	})

	t.Run("invalid DNS-1123 label rejected", func(t *testing.T) {
		data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    allowed_namespaces:
      - Bad_Namespace
`)
		errs, err := ValidateSettings(data, "1")
		require.NoError(t, err)
		assert.NotEmpty(t, errs)
	})

	t.Run("empty string element rejected", func(t *testing.T) {
		data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    allowed_namespaces:
      - ""
`)
		errs, err := ValidateSettings(data, "1")
		require.NoError(t, err)
		assert.NotEmpty(t, errs)
	})
}

func TestValidateSettings_KubernetesServiceAccountMappings(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    kubernetes_service_account_mappings:
      agent-worker@my-project.iam.gserviceaccount.com: agent-worker-ksa
profiles:
  prod:
    runtime: k8s
    kubernetes_service_account_mappings:
      agent-worker@my-project.iam.gserviceaccount.com: profile-ksa
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "kubernetes_service_account_mappings on both runtimes and profiles should pass schema validation")
}

func TestValidateSettings_KubernetesServiceAccountMappings_InvalidKeyRejected(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    kubernetes_service_account_mappings:
      not-a-gsa-email: agent-worker-ksa
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "a key that is not a well-formed GCP service account email should fail schema validation")
}

func TestValidateSettings_KubernetesServiceAccountMappings_InvalidValueRejected(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    kubernetes_service_account_mappings:
      agent-worker@my-project.iam.gserviceaccount.com: "Not_A_Valid_KSA_Name"
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "a value that is not a valid DNS-1123 subdomain KSA name should fail schema validation")
}

func TestValidateSettings_KubernetesServiceAccountMappings_UppercaseKeyRejected(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    kubernetes_service_account_mappings:
      Agent-Worker@my-project.iam.gserviceaccount.com: agent-worker-ksa
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "an uppercase GCP service account email key should fail schema validation")
}

func TestValidateSettings_KubernetesServiceAccountMappings_EmptyValueRejected(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    kubernetes_service_account_mappings:
      agent-worker@my-project.iam.gserviceaccount.com: ""
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "an empty KSA name value should fail schema validation")
}

func TestValidateSettings_KubernetesServiceAccountMappings_ValueTooLongRejected(t *testing.T) {
	longName := strings.Repeat("a", 254)
	data := []byte(fmt.Sprintf(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    kubernetes_service_account_mappings:
      agent-worker@my-project.iam.gserviceaccount.com: %q
`, longName))
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "a 254-character KSA name value should fail schema validation (max 253)")
}

func TestValidateSettings_RuntimeNamespace(t *testing.T) {
	for _, tc := range []struct {
		name      string
		namespace string
		wantValid bool
	}{
		{name: "label", namespace: "scion-agents", wantValid: true},
		{name: "empty means unset", namespace: "", wantValid: true},
		{name: "63 characters", namespace: strings.Repeat("a", 63), wantValid: true},
		{name: "64 characters", namespace: strings.Repeat("a", 64)},
		{name: "uppercase", namespace: "Scion-Agents"},
		{name: "dotted", namespace: "scion.agents"},
		{name: "leading hyphen", namespace: "-scion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(fmt.Sprintf(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    namespace: %q
`, tc.namespace))
			errors, err := ValidateSettings(data, "1")
			require.NoError(t, err)
			if tc.wantValid {
				assert.Empty(t, errors)
			} else {
				assert.NotEmpty(t, errors)
			}
		})
	}
}

func TestValidateSettings_ProfileKubernetesNamespaceRejected(t *testing.T) {
	data := []byte(`
schema_version: "1"
profiles:
  prod:
    runtime: k8s
    kubernetes_namespace: scion-agents
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "profiles carry no namespace; a profile selects a runtime entry that sets one")
}

func TestValidateSettings_ServerHubSoftDelete(t *testing.T) {
	data := []byte(`
schema_version: "1"
server:
  hub:
    port: 9810
    soft_delete_retention: "72h"
    soft_delete_retain_files: true
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "server hub with soft_delete fields should pass validation")
}

func TestValidateAgentConfig_WithSecrets(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
secrets:
  - key: API_KEY
    description: "API key for the service"
    type: environment
  - key: CERT_FILE
    type: file
    target: /run/secrets/cert.pem
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "agent config with secrets should pass validation")
}

func TestValidateAgentConfig_WithHub(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
hub:
  endpoint: "https://hub.example.com"
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "agent config with hub should pass validation")
}

func TestValidateAgentConfig_WithAgnosticFields(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
agent_instructions: "You are a coding assistant."
system_prompt: "Write clean, tested code."
default_harness_config: claude
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "agent config with agnostic template fields should pass validation")
}

func TestValidateAgentConfig_ServiceWithEnv(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
services:
  - name: db
    command: ["postgres"]
    env:
      PGDATA: "/var/lib/postgresql/data"
      POSTGRES_PASSWORD: "test"
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "service with env should pass validation")
}

func TestValidateAgentConfig_ServiceWithDelayCheck(t *testing.T) {
	data := []byte(`
schema_version: "1"
harness_config: gemini
services:
  - name: slow-start
    command: ["./start.sh"]
    ready_check:
      type: delay
      target: "5s"
      timeout: "10s"
`)
	errors, err := ValidateAgentConfig(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "service with delay ready_check should pass validation")
}

// --- Substrate runtime schema tests ---

func TestValidateSettings_SubstrateEgressTrustBundleValid(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_trust_bundle: egress-mitm.ate.dev
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "documented egress_trust_bundle value should pass validation")
}

func TestValidateSettings_SubstrateEgressTrustBundleEmpty(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_trust_bundle: ""
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "empty egress_trust_bundle (off) should pass validation")
}

func TestValidateSettings_SubstrateEgressTrustBundleInvalidValue(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      egress_trust_bundle: some-other-bundle
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "unsupported egress_trust_bundle value should fail validation")
}

func TestValidateSettings_SubstrateBogusKey(t *testing.T) {
	data := []byte(`
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      api_endpoint: "api.ate-system.svc:443"
      router_endpoint: "https://atenet-router.ate-system.svc"
      bogus_field: "nope"
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, errors, "unknown key in the substrate object should fail validation")
}

func TestValidateSettings_SubstrateDualTrustAndEgressRulesValid(t *testing.T) {
	data := []byte(`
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
          ports: [443]
          replace_headers:
            - header: x-api-key
              credential_uri: ate-secret://k8s.io/default/scion-creds/anthropic/api-key
              placeholder_env: ANTHROPIC_API_KEY
        - hostnames: ["api.example.com"]
          protocol: https
          replace_headers:
            - header: Authorization
              prefix: "Bearer "
              actor_jwt:
                audiences: ["https://api.example.com"]
                expiration_seconds: 900
        - hostnames: ["registry.npmjs.org"]
          protocol: tls_passthrough
`)
	errors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "dual trust bundles and egress_rules should pass schema validation")

	// Also confirm koanf YAML loading preserves all nested fields cleanly.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), data, 0o644))
	vs, _, err := loadVersionedSettingsFileOnly(dir)
	require.NoError(t, err)
	sub := vs.Runtimes["substrate-prod"].Substrate
	require.NotNil(t, sub)
	assert.Equal(t, []string{"egress-mitm.ate.dev", "system-roots.ate.dev"}, sub.EgressTrustBundles)
	assert.Equal(t, "tls_passthrough", sub.EgressDefaultProtocol)
	require.Len(t, sub.EgressRules, 3)
	assert.Equal(t, []string{"api.anthropic.com"}, sub.EgressRules[0].Hostnames)
	assert.Equal(t, []int{443}, sub.EgressRules[0].Ports)
	require.Len(t, sub.EgressRules[0].ReplaceHeaders, 1)
	assert.Equal(t, "ate-secret://k8s.io/default/scion-creds/anthropic/api-key", sub.EgressRules[0].ReplaceHeaders[0].CredentialURI)
	assert.Equal(t, "ANTHROPIC_API_KEY", sub.EgressRules[0].ReplaceHeaders[0].PlaceholderEnv)
	require.NotNil(t, sub.EgressRules[1].ReplaceHeaders[0].ActorJWT)
	assert.Equal(t, int64(900), sub.EgressRules[1].ReplaceHeaders[0].ActorJWT.ExpirationSeconds)
}

func TestValidateSettings_SubstrateEgressRulesInvalidValues(t *testing.T) {
	badDocs := []struct {
		name string
		yaml string
	}{
		{
			name: "unknown egress_trust_bundles entry",
			yaml: `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      egress_trust_bundles: ["unknown.ate.dev"]
`,
		},
		{
			name: "invalid egress_default_protocol",
			yaml: `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      egress_default_protocol: http
`,
		},
		{
			name: "egress_rules unknown field",
			yaml: `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          unknown_key: true
`,
		},
		{
			name: "egress_rules actor_jwt expiration below 300",
			yaml: `
schema_version: "1"
runtimes:
  substrate-prod:
    type: substrate
    substrate:
      egress_rules:
        - hostnames: ["api.example.com"]
          replace_headers:
            - header: Authorization
              actor_jwt:
                audiences: ["https://api.example.com"]
                expiration_seconds: 60
`,
		},
	}
	for _, tc := range badDocs {
		t.Run(tc.name, func(t *testing.T) {
			errors, err := ValidateSettings([]byte(tc.yaml), "1")
			require.NoError(t, err)
			assert.NotEmpty(t, errors, "expected schema validation error for %s", tc.name)
		})
	}
}

func TestValidateSettings_KubernetesBlockServiceAccount(t *testing.T) {
	valid := []byte(`
schema_version: "1"
runtimes:
  k8s:
    type: kubernetes
    kubernetes_block_service_account: scion-block
  k8s-unset:
    type: kubernetes
    kubernetes_block_service_account: ""
profiles:
  prod:
    runtime: k8s
    kubernetes_block_service_account: prod-block
`)
	errors, err := ValidateSettings(valid, "1")
	require.NoError(t, err)
	assert.Empty(t, errors, "kubernetes_block_service_account on runtimes and profiles, or empty for unset, should pass schema validation")

	for _, doc := range []string{
		"runtimes:\n  k8s:\n    type: kubernetes\n    kubernetes_block_service_account: Not_Valid\n",
		"profiles:\n  prod:\n    runtime: k8s\n    kubernetes_block_service_account: Not_Valid\n",
	} {
		errors, err := ValidateSettings([]byte("schema_version: \"1\"\n"+doc), "1")
		require.NoError(t, err)
		assert.NotEmpty(t, errors, "an invalid ServiceAccount name should fail schema validation: %s", doc)
	}
}

// TestValidateSettings_RejectsProfileEnv pins ptone/scion#3048 for settings
// files: a profile has no env field, so profiles.<name>.env fails
// validation. Env under harness_overrides stays valid.
func TestValidateSettings_RejectsProfileEnv(t *testing.T) {
	bad := []byte(`
schema_version: "1"
profiles:
  dev:
    runtime: docker
    env:
      FOO: bar
`)
	errs, err := ValidateSettings(bad, "1")
	require.NoError(t, err)
	require.NotEmpty(t, errs, "profiles.dev.env should fail validation")
	var msgs []string
	for _, e := range errs {
		msgs = append(msgs, e.Error())
	}
	assert.Contains(t, strings.Join(msgs, "; "), "profiles/dev")

	good := []byte(`
schema_version: "1"
profiles:
  dev:
    runtime: docker
    harness_overrides:
      claude:
        env:
          FOO: bar
`)
	errs, err = ValidateSettings(good, "1")
	require.NoError(t, err)
	assert.Empty(t, errs)
}

// v1OnlyRuntimeKeyValues holds a YAML value for each runtime-entry key added
// to v1RuntimeIndicatorKeys for placement, Cloud Run, substrate and
// Kubernetes service account settings. Each key exists only on
// V1RuntimeConfig, not on the legacy RuntimeConfig.
var v1OnlyRuntimeKeyValues = map[string]string{
	"allowed_namespaces":                  "[team-a, team-b]",
	"priority_class_name":                 "scion-agents",
	"runtime_class_name":                  "gvisor",
	"node_selector":                       "{pool: agents}",
	"tolerations":                         "[{key: dedicated, operator: Equal, value: agents, effect: NoSchedule}]",
	"cloudrun_instances":                  "{project_id: my-project}",
	"cloudrun_sandbox":                    "{project_id: my-project}",
	"substrate":                           "{endpoint: substrate-example}",
	"kubernetes_service_account_mappings": `{"sa@my-project.iam.gserviceaccount.com": agent-ksa}`,
	"kubernetes_block_service_account":    "blocked-ksa",
}

func TestDetectSettingsFormat_V1OnlyRuntimeKeyIndicators(t *testing.T) {
	for key, value := range v1OnlyRuntimeKeyValues {
		t.Run(key, func(t *testing.T) {
			data := []byte("runtimes:\n  k8s:\n    " + key + ": " + value + "\n")
			version, isLegacy := DetectSettingsFormat(data)
			assert.Equal(t, "1", version, "a runtime entry using only %s and no schema_version is v1", key)
			assert.False(t, isLegacy)
		})
	}
	t.Run("legacy keys only", func(t *testing.T) {
		data := []byte("runtimes:\n  k8s:\n    host: unix:///var/run/docker.sock\n    context: my-cluster\n    namespace: agents\n    env: {A: b}\n    sync: \"true\"\n")
		version, isLegacy := DetectSettingsFormat(data)
		assert.Equal(t, "", version, "legacy runtime keys alone are not a v1 indicator")
		assert.False(t, isLegacy)
	})
}

// An explicit schema_version other than "1" is returned as is: the runtime
// key indicators apply only to files with no schema_version.
func TestDetectSettingsFormat_V1OnlyRuntimeKeysKeepExplicitVersion(t *testing.T) {
	for key, value := range v1OnlyRuntimeKeyValues {
		t.Run(key, func(t *testing.T) {
			data := []byte("schema_version: \"2\"\nruntimes:\n  k8s:\n    " + key + ": " + value + "\n")
			version, isLegacy := DetectSettingsFormat(data)
			assert.Equal(t, "2", version, "an explicit non-v1 schema_version is not replaced by the %s indicator", key)
			assert.False(t, isLegacy)
		})
	}
}

// yamlKeys returns the yaml keys of a struct type's fields.
func yamlKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

// v1RuntimeIndicatorKeys must list exactly the runtime-entry keys that exist
// only on V1RuntimeConfig: a key missing from it is dropped when a file
// without schema_version uses it, and a key the legacy RuntimeConfig also has
// would detect legacy files as v1.
func TestV1RuntimeIndicatorKeys_MatchV1OnlyRuntimeFields(t *testing.T) {
	legacy := yamlKeys(reflect.TypeOf(RuntimeConfig{}))
	require.NotEmpty(t, legacy)
	var want []string
	for k := range yamlKeys(reflect.TypeOf(V1RuntimeConfig{})) {
		if !legacy[k] {
			want = append(want, k)
		}
	}
	got := append([]string(nil), v1RuntimeIndicatorKeys...)
	sort.Strings(want)
	sort.Strings(got)
	assert.Equal(t, want, got, "v1RuntimeIndicatorKeys must equal the V1RuntimeConfig yaml keys minus the RuntimeConfig ones")
}

func TestValidateSchemas_RequiredSecretTypes(t *testing.T) {
	t.Run("settings-v1.schema.json", func(t *testing.T) {
		for _, secretType := range []string{"environment", "file"} {
			t.Run("accepts_"+secretType, func(t *testing.T) {
				doc := []byte("schema_version: \"1\"\nharness_configs:\n  test:\n    harness: claude\n    image: test:latest\n    secrets:\n      - key: API_KEY\n        type: " + secretType + "\n")
				errs, err := ValidateSettings(doc, "1")
				require.NoError(t, err)
				assert.Empty(t, errs, "expected secret type %q to be valid in settings-v1.schema.json", secretType)
			})
		}
		for _, rejected := range []string{"variable", "on_demand"} {
			t.Run("rejects_"+rejected, func(t *testing.T) {
				doc := []byte("schema_version: \"1\"\nharness_configs:\n  test:\n    harness: claude\n    image: test:latest\n    secrets:\n      - key: API_KEY\n        type: " + rejected + "\n")
				errs, err := ValidateSettings(doc, "1")
				require.NoError(t, err)
				assert.NotEmpty(t, errs, "expected secret type %q to be rejected by settings-v1.schema.json", rejected)
			})
		}
	})

	t.Run("agent-v1.schema.json", func(t *testing.T) {
		for _, secretType := range []string{"environment", "file"} {
			t.Run("accepts_"+secretType, func(t *testing.T) {
				doc := []byte("schema_version: \"1\"\nsecrets:\n  - key: API_KEY\n    type: " + secretType + "\n")
				errs, err := ValidateAgentConfig(doc, "1")
				require.NoError(t, err)
				assert.Empty(t, errs, "expected secret type %q to be valid in agent-v1.schema.json", secretType)
			})
		}
		for _, rejected := range []string{"variable", "on_demand"} {
			t.Run("rejects_"+rejected, func(t *testing.T) {
				doc := []byte("schema_version: \"1\"\nsecrets:\n  - key: API_KEY\n    type: " + rejected + "\n")
				errs, err := ValidateAgentConfig(doc, "1")
				require.NoError(t, err)
				assert.NotEmpty(t, errs, "expected secret type %q to be rejected by agent-v1.schema.json", rejected)
			})
		}
	})
}

func TestValidateSettings_UnknownKeyInsideRef(t *testing.T) {
	// server.maintenance is defined via "$ref": "#/$defs/serverMaintenance" with
	// "additionalProperties": false. An unknown key inside it must report both
	// the object path and the offending key name (ptone/scion#3049).
	doc := []byte("schema_version: \"1\"\nserver:\n  maintenance:\n    bogus_key: true\n")
	errs, err := ValidateSettings(doc, "1")
	require.NoError(t, err)
	require.Len(t, errs, 1, "expected a single leaf validation error, got: %v", errs)
	assert.Equal(t, "server/maintenance", errs[0].Path)
	assert.Contains(t, errs[0].Message, "bogus_key")
	assert.NotContains(t, errs[0].Message, "validation failed")
	assert.Contains(t, errs[0].Error(), "server/maintenance")
	assert.Contains(t, errs[0].Error(), "bogus_key")
}

func TestValidateSettings_SubstrateEgressSchemaConstraints(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "mutually exclusive egress_trust_bundle and egress_trust_bundles",
			yaml: `
schema_version: "1"
runtimes:
  sub:
    type: substrate
    substrate:
      egress_trust_bundle: egress-mitm.ate.dev
      egress_trust_bundles:
        - egress-mitm.ate.dev
`,
		},
		{
			name: "replace_headers missing both credential_uri and actor_jwt",
			yaml: `
schema_version: "1"
runtimes:
  sub:
    type: substrate
    substrate:
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          replace_headers:
            - header: x-api-key
`,
		},
		{
			name: "replace_headers setting both credential_uri and actor_jwt",
			yaml: `
schema_version: "1"
runtimes:
  sub:
    type: substrate
    substrate:
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          replace_headers:
            - header: Authorization
              credential_uri: ate-secret://k8s.io/default/ns/sec/k
              actor_jwt:
                audiences: ["https://api.anthropic.com"]
                expiration_seconds: 300
`,
		},
		{
			name: "placeholder_value without placeholder_env",
			yaml: `
schema_version: "1"
runtimes:
  sub:
    type: substrate
    substrate:
      egress_rules:
        - hostnames: ["api.anthropic.com"]
          replace_headers:
            - header: x-api-key
              credential_uri: ate-secret://k8s.io/default/ns/sec/k
              placeholder_value: dummy
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs, err := ValidateSettings([]byte(tc.yaml), "1")
			require.NoError(t, err)
			assert.NotEmpty(t, errs, "expected schema validation error for %s", tc.name)
		})
	}
}

func TestValidateSchemas_OCIImageVolume(t *testing.T) {
	const base = `type: image, source: ghcr.io/team/cli:v1, target: /opt/cli, read_only: true`
	for _, tc := range []struct {
		volume string
		valid  bool
	}{
		{base, true},
		{"source: /host, target: /mnt", true},
		{"type: image, source: cli, target: /workspace/tools, read_only: true", true},
		{"type: image, source: localhost:5000/org/cli:V2, target: /opt/cli, read_only: true", true},
		{base + ", pull_policy: Always", true},
		{base + ", pull_policy: Never", true},
		{base + ", pull_policy: IfNotPresent", true},
		{strings.Replace(base, "image", `" IMAGE "`, 1), true},
		{strings.Replace(base, ":v1", "@sha256:"+strings.Repeat("0123456789abcdef", 4), 1), true},
		{strings.Replace(base, "source: ghcr.io/team/cli:v1, ", "", 1), false},
		{strings.Replace(base, "target: /opt/cli, ", "", 1), false},
		{strings.Replace(base, ", read_only: true", "", 1), true},
		{strings.Replace(base, "image", "oci-image", 1), false},
		{strings.Replace(base, "true", "null", 1), false},
		{strings.Replace(base, "true", "false", 1), false},
		{base + ", pull_policy: always", false},
		{"type: gcs, bucket: data, target: /mnt, pull_policy: Always", false},
		{"source: /host, target: /mnt, pull_policy: Always", false},
	} {
		checkOCIVolume(t, tc.volume, tc.valid)
	}
	for _, source := range []string{"", "a b", "a\u00a0b", "a\n", "/host/path", "../cli", "https://registry/cli", "cli:", "cli@sha256:abc", "cli@sha256:" + strings.Repeat("g", 64), "MyOrg/cli:v1"} {
		checkOCIVolume(t, strings.Replace(base, "ghcr.io/team/cli:v1", fmt.Sprintf("%q", source), 1), false)
	}
	for _, target := range []string{"", "cli", "/opt/../cli", "/opt/cli\x00", "/", "//./", "/workspace", "//./workspace/./"} {
		checkOCIVolume(t, strings.Replace(base, "/opt/cli", fmt.Sprintf("%q", target), 1), false)
	}
}

func checkOCIVolume(t *testing.T, fields string, valid bool) {
	t.Helper()
	volume := "{" + fields + "}"
	var raw map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(volume), &raw))
	normalized, err := yaml.Marshal(defaultImageVolumeReadOnlyMap(raw))
	require.NoError(t, err)
	var v api.VolumeMount
	require.NoError(t, yaml.Unmarshal(normalized, &v))
	apiErr := v.Validate()
	assert.Equal(t, valid, apiErr == nil, "api: %s: %v", volume, apiErr)
	defaults := validateInstanceAgentDefaults("instance.agent_defaults", &V1InstanceAgentDefaults{Volumes: []api.VolumeMount{v}})
	assert.Equal(t, valid, len(defaults) == 0, "operator defaults: %s: %v", volume, defaults)
	agent, err := ValidateAgentConfig([]byte(`schema_version: "1"
volumes: [`+volume+`]`), "1")
	require.NoError(t, err)
	assert.Equal(t, valid, len(agent) == 0, "agent: %s: %v", volume, agent)
	settings, err := ValidateSettings([]byte(`schema_version: "1"
profiles:
  test:
    runtime: kubernetes
    volumes: [`+volume+`]`), "1")
	require.NoError(t, err)
	assert.Equal(t, valid, len(settings) == 0, "settings: %s: %v", volume, settings)
}
