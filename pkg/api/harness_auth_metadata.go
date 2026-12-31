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

package api

import (
	"encoding/json"

	"gopkg.in/yaml.v3"
)

// HarnessAuthMetadata contains declarative auth preflight metadata.
type HarnessAuthMetadata struct {
	DefaultType string                             `json:"default_type,omitempty" yaml:"default_type,omitempty" koanf:"default_type"`
	Types       map[string]HarnessAuthTypeMetadata `json:"types,omitempty" yaml:"types,omitempty" koanf:"types"`
	Autodetect  HarnessAuthAutodetect              `json:"autodetect,omitempty" yaml:"autodetect,omitempty" koanf:"autodetect"`
}

// UnmarshalYAML decodes HarnessAuthMetadata and fills in built-in autodetect
// defaults that cannot be written into bundled config.yaml without breaking
// pre-#3698 schema validation (TestHarnessConfigs_ValidateAgainstPre3698Schema).
// Defined on HarnessAuthMetadata (never embedded with yaml:",inline") rather
// than HarnessConfigEntry so inline embeds of HarnessConfigEntry preserve all
// outer struct fields.
func (a *HarnessAuthMetadata) UnmarshalYAML(value *yaml.Node) error {
	type plain HarnessAuthMetadata
	if err := value.Decode((*plain)(a)); err != nil {
		return err
	}
	ApplyHarnessAuthMetadataDefaults(a)
	return nil
}

// UnmarshalJSON mirrors UnmarshalYAML for JSON-decoded settings and overlays.
func (a *HarnessAuthMetadata) UnmarshalJSON(data []byte) error {
	type plain HarnessAuthMetadata
	if err := json.Unmarshal(data, (*plain)(a)); err != nil {
		return err
	}
	ApplyHarnessAuthMetadataDefaults(a)
	return nil
}

// defaultRefreshableAuthFileNames lists the bundled JSON OAuth credential file
// secret names that harnesses refresh in place and that cannot declare
// `refreshable: true` inside bundled harnesses/*/config.yaml without breaking
// pre-#3698 schema validation (TestHarnessConfigs_ValidateAgainstPre3698Schema).
// Static credentials (gcloud-adc) and SQLite-backed stores (OPENCODE_AUTH) are
// intentionally excluded.
var defaultRefreshableAuthFileNames = map[string]bool{
	"CODEX_AUTH":         true,
	"CLAUDE_AUTH":        true,
	"GEMINI_OAUTH_CREDS": true,
	"AGY_TOKEN":          true,
	"COPILOT_CONFIG":     true,
	"PI_AUTH":            true,
	"GROK_AUTH":          true,
}

// ApplyHarnessAuthMetadataDefaults fills in auth metadata defaults implied by
// auth.types that cannot live in bundled config.yaml without failing
// pre-#3698 schema validation.
//
//   - When auth.types declares "bedrock" requiring AWS_BEARER_TOKEN_BEDROCK,
//     auth.autodetect.env maps AWS_BEARER_TOKEN_BEDROCK -> "bedrock" unless
//     that key is already mapped. CLAUDE_CODE_USE_BEDROCK is intentionally
//     excluded (matching CLAUDE_CODE_USE_VERTEX) so falsy values like "0" or
//     "false" never falsely trigger Bedrock auto-detection or get classified
//     as secrets.
//   - Any required_files entry whose Name is one of the 7 bundled JSON OAuth
//     credentials (defaultRefreshableAuthFileNames) gets Refreshable = true.
func ApplyHarnessAuthMetadataDefaults(a *HarnessAuthMetadata) {
	if a == nil {
		return
	}
	for typeName, tm := range a.Types {
		changed := false
		for i := range tm.RequiredFiles {
			if !tm.RequiredFiles[i].Refreshable && defaultRefreshableAuthFileNames[tm.RequiredFiles[i].Name] {
				tm.RequiredFiles[i].Refreshable = true
				changed = true
			}
		}
		if changed {
			a.Types[typeName] = tm
		}
	}
	bedrockType, hasBedrock := a.Types["bedrock"]
	if !hasBedrock {
		return
	}
	hasBearerToken := false
	for _, req := range bedrockType.RequiredEnv {
		for _, k := range req.AnyOf {
			if k == "AWS_BEARER_TOKEN_BEDROCK" {
				hasBearerToken = true
				break
			}
		}
		if hasBearerToken {
			break
		}
	}
	if !hasBearerToken {
		return
	}
	if a.Autodetect.Env == nil {
		a.Autodetect.Env = make(map[string]string)
	}
	if _, exists := a.Autodetect.Env["AWS_BEARER_TOKEN_BEDROCK"]; !exists {
		a.Autodetect.Env["AWS_BEARER_TOKEN_BEDROCK"] = "bedrock"
	}
}

type HarnessAuthTypeMetadata struct {
	RequiredEnv   []HarnessAuthEnvRequirement  `json:"required_env,omitempty" yaml:"required_env,omitempty" koanf:"required_env"`
	RequiredFiles []HarnessAuthFileRequirement `json:"required_files,omitempty" yaml:"required_files,omitempty" koanf:"required_files"`
}

type HarnessAuthEnvRequirement struct {
	AnyOf []string `json:"any_of,omitempty" yaml:"any_of,omitempty" koanf:"any_of"`
}

type HarnessAuthFileRequirement struct {
	Name        string `json:"name,omitempty" yaml:"name,omitempty" koanf:"name"`
	Type        string `json:"type,omitempty" yaml:"type,omitempty" koanf:"type"`
	Description string `json:"description,omitempty" yaml:"description,omitempty" koanf:"description"`
	// TargetSuffix is the in-container projection target suffix. Used
	// together with the broker's home dir resolution, e.g. "/.claude/.credentials.json".
	TargetSuffix string `json:"target_suffix,omitempty" yaml:"target_suffix,omitempty" koanf:"target_suffix"`
	// Field maps this file requirement to the corresponding AuthConfig
	// struct field name (e.g. "ClaudeAuthFile"). Used by
	// OverlayFileSecrets to set auth fields without hardcoded
	// switch statements.
	Field string `json:"field,omitempty" yaml:"field,omitempty" koanf:"field"`
	// AlternativeEnvKeys lists env vars that satisfy this file requirement
	// in lieu of the file itself (e.g. GOOGLE_APPLICATION_CREDENTIALS for
	// gcloud-adc).
	AlternativeEnvKeys []string `json:"alternative_env_keys,omitempty" yaml:"alternative_env_keys,omitempty" koanf:"alternative_env_keys"`
	// SkippedWhenGCPServiceAccountAssigned drops this requirement when a
	// GCP workload identity is attached, because the metadata server stands
	// in for the credential file.
	SkippedWhenGCPServiceAccountAssigned bool `json:"skipped_when_gcp_service_account_assigned,omitempty" yaml:"skipped_when_gcp_service_account_assigned,omitempty" koanf:"skipped_when_gcp_service_account_assigned"`
	// Required marks the file as a broker-side required secret: the broker
	// must locate it (via Hub secrets, CLI gather, or alternatives) before
	// dispatching the agent. When false the file is documentary -- the auth
	// type uses it, but the broker is not responsible for sourcing it (the
	// user mounts a locally-resolved file).
	Required bool `json:"required,omitempty" yaml:"required,omitempty" koanf:"required"`
	// Refreshable marks a harness-managed credential file that the harness
	// updates in place (e.g., OAuth access/refresh token JSON). When true
	// and hub.preserve_refreshed_auth_on_resume is enabled, resume staging
	// preserves an existing in-container file whose mtime is newer than the
	// Hub secret's UpdatedAt timestamp.
	Refreshable bool `json:"refreshable,omitempty" yaml:"refreshable,omitempty" koanf:"refreshable"`
}

type HarnessAuthAutodetect struct {
	Env   map[string]string `json:"env,omitempty" yaml:"env,omitempty" koanf:"env"`
	Files map[string]string `json:"files,omitempty" yaml:"files,omitempty" koanf:"files"`
}
