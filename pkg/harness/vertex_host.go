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

package harness

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// vertexRegionLabelPattern matches a single valid DNS label (lowercase
// letters, digits, and interior hyphens only — RFC 1123, not starting or
// ending with a hyphen). A region value must match this exactly, or
// ResolveVertexAIHost refuses it: this is the security-load-bearing check,
// not a formatting nicety. A region of "*" fed unchecked into
// "<region>-aiplatform.googleapis.com" would construct
// "*-aiplatform.googleapis.com" — a wildcard host. A region containing "."
// could construct an extra label Google's own regional endpoints never have.
// Uppercase is refused rather than silently lowercased so misconfiguration
// surfaces instead of being papered over.
var vertexRegionLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

const (
	vertexGlobalHost  = "aiplatform.googleapis.com"
	vertexHostSuffix  = "-aiplatform.googleapis.com"
	vertexLabelSuffix = "-aiplatform"
	maxDNSLabelLen    = 63
)

// IsTruthyEnvFlag reports whether a boolean environment flag is explicitly
// enabled ("1" or "true", case-insensitive, ignoring surrounding whitespace).
// Falsy values such as "", "0", and "false" return false.
func IsTruthyEnvFlag(v string) bool {
	trimmed := strings.TrimSpace(v)
	return trimmed == "1" || strings.EqualFold(trimmed, "true")
}

func hasEnvOrStaged(env map[string]string, stagedEnvKeys map[string]struct{}, key string) bool {
	if env[key] != "" {
		return true
	}
	_, ok := stagedEnvKeys[key]
	return ok
}

// IsClaudeBedrockRuntimeActive reports whether the runtime env or staged secret
// files actively configure Claude AWS Bedrock auth: either a truthy
// CLAUDE_CODE_USE_BEDROCK ("1" or "true", case-insensitive — falsy values like
// "0" or "false" return false), or AWS_BEARER_TOKEN_BEDROCK paired with
// AWS_REGION or AWS_DEFAULT_REGION (in plain env or staged secret files).
func IsClaudeBedrockRuntimeActive(env map[string]string, stagedEnvKeys map[string]struct{}) bool {
	if IsTruthyEnvFlag(env["CLAUDE_CODE_USE_BEDROCK"]) {
		return true
	}
	hasToken := hasEnvOrStaged(env, stagedEnvKeys, "AWS_BEARER_TOKEN_BEDROCK")
	hasRegion := hasEnvOrStaged(env, stagedEnvKeys, "AWS_REGION") ||
		hasEnvOrStaged(env, stagedEnvKeys, "AWS_DEFAULT_REGION")
	return hasToken && hasRegion
}

// ResolveVertexAIHost derives the outbound Vertex AI endpoint hostname
// ("<region>-aiplatform.googleapis.com", or bare "aiplatform.googleapis.com"
// for "global" or an unset region) from the harness name, resolved runtime
// env, and staged auth file mappings — without relying on host-side
// builtin-era Claude Vertex env translation.
//
// Returns ("", false, nil) when Vertex AI auth is not in play.
//
// Detection rules:
//  1. Explicit/legacy Claude Vertex env vars (CLAUDE_CODE_USE_VERTEX,
//     ANTHROPIC_VERTEX_PROJECT_ID, or CLOUD_ML_REGION) always indicate Vertex AI
//     for compatibility with direct user/template/harness configuration.
//  2. Explicit auth selection (SCION_HARNESS_SELECTED_AUTH == "vertex-ai")
//     always indicates Vertex AI; any other non-empty SCION_HARNESS_SELECTED_AUTH
//     (e.g. "api-key", "bedrock", "oauth-token", "auth-file") suppresses
//     auto-detection from GOOGLE_CLOUD_PROJECT/region.
//  3. Auto-detection (SCION_HARNESS_SELECTED_AUTH == "") for Claude (or when
//     harnessName is empty) matches harnesses/claude/provision.py's AUTH order:
//     GOOGLE_CLOUD_PROJECT plus a non-empty region (GOOGLE_CLOUD_LOCATION,
//     GOOGLE_CLOUD_REGION, or CLOUD_ML_REGION), and no higher-priority Claude
//     credential (ANTHROPIC_API_KEY, Bedrock auth, CLAUDE_CODE_OAUTH_TOKEN, or
//     the Claude auth file ~/.claude/.credentials.json). Non-Claude harnesses
//     do not auto-detect Vertex AI here.
//
// Region precedence:
//   - CLOUD_ML_REGION first when explicitly set in runtime env (sciontool's
//     MergeEnvOverlay preserves existing runtime env over provision.py's overlay),
//   - then GOOGLE_CLOUD_LOCATION,
//   - then GOOGLE_CLOUD_REGION.
//
// An invalid region fails closed with an error naming the offending env var.
func ResolveVertexAIHost(harnessName string, env map[string]string, resolvedFiles []api.FileMapping) (string, bool, error) {
	return ResolveVertexAIHostWithStaged(harnessName, env, nil, resolvedFiles)
}

// ResolveVertexAIHostWithStaged is ResolveVertexAIHost with optional staged
// env-secret key names (for example from auth-candidates.json's
// env_secret_files) so higher-priority Claude credentials delivered only as
// staged secret files (such as AWS_BEARER_TOKEN_BEDROCK, ANTHROPIC_API_KEY, or
// CLAUDE_CODE_OAUTH_TOKEN) also suppress Vertex AI auto-detection.
func ResolveVertexAIHostWithStaged(harnessName string, env map[string]string, stagedEnvKeys map[string]struct{}, resolvedFiles []api.FileMapping) (string, bool, error) {
	explicitLegacy := env["CLAUDE_CODE_USE_VERTEX"] != "" ||
		env["ANTHROPIC_VERTEX_PROJECT_ID"] != "" ||
		env["CLOUD_ML_REGION"] != ""

	regionKey, region := vertexHostRegion(env)

	usesVertex := explicitLegacy
	if !usesVertex {
		selectedAuth := env["SCION_HARNESS_SELECTED_AUTH"]
		switch selectedAuth {
		case "vertex-ai":
			usesVertex = true
		case "":
			if (harnessName == "" || harnessName == "claude") &&
				env["GOOGLE_CLOUD_PROJECT"] != "" &&
				region != "" &&
				!hasHigherPriorityClaudeRuntimeAuth(env, stagedEnvKeys, resolvedFiles) {
				usesVertex = true
			}
		}
	}
	if !usesVertex {
		return "", false, nil
	}

	if region == "" || region == "global" {
		return vertexGlobalHost, true, nil
	}
	if len(region)+len(vertexLabelSuffix) > maxDNSLabelLen || !vertexRegionLabelPattern.MatchString(region) {
		return "", false, fmt.Errorf("%s %q is not a single valid DNS label; refusing to construct a Vertex AI egress host from it", regionKey, region)
	}
	return region + vertexHostSuffix, true, nil
}

// vertexHostRegion returns the env key and value that determine the Vertex AI
// region for an agent's runtime environment. CLOUD_ML_REGION takes precedence
// when explicitly set in runtime env because sciontool's MergeEnvOverlay keeps
// existing runtime env entries over provision.py's overlay; otherwise
// GOOGLE_CLOUD_LOCATION > GOOGLE_CLOUD_REGION matches provision.py.
func vertexHostRegion(env map[string]string) (key, val string) {
	for _, k := range []string{"CLOUD_ML_REGION", "GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_REGION"} {
		if v := env[k]; v != "" {
			return k, v
		}
	}
	return "", ""
}

// hasHigherPriorityClaudeRuntimeAuth reports whether the runtime env, staged
// env-secret keys, or staged auth files carry a Claude credential that
// provision.py's AUTH order tries before vertex-ai: api-key
// (ANTHROPIC_API_KEY), bedrock (truthy CLAUDE_CODE_USE_BEDROCK, or
// AWS_BEARER_TOKEN_BEDROCK + AWS_REGION/AWS_DEFAULT_REGION), oauth-token
// (CLAUDE_CODE_OAUTH_TOKEN), or auth-file (~/.claude/.credentials.json).
func hasHigherPriorityClaudeRuntimeAuth(env map[string]string, stagedEnvKeys map[string]struct{}, resolvedFiles []api.FileMapping) bool {
	if hasEnvOrStaged(env, stagedEnvKeys, "ANTHROPIC_API_KEY") ||
		hasEnvOrStaged(env, stagedEnvKeys, "CLAUDE_CODE_OAUTH_TOKEN") {
		return true
	}
	if IsClaudeBedrockRuntimeActive(env, stagedEnvKeys) {
		return true
	}
	for _, f := range resolvedFiles {
		if strings.HasSuffix(f.ContainerPath, "/.claude/.credentials.json") {
			return true
		}
	}
	return false
}
