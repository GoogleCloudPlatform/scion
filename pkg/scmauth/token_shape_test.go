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

package scmauth

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

func TestTokenPrefixes(t *testing.T) {
	if got := TokenPrefixes(scm.GitHub); len(got) == 0 {
		t.Fatal("expected non-empty GitHub token prefixes")
	}
	if got := TokenPrefixes(scm.GitLab); len(got) == 0 {
		t.Fatal("expected non-empty GitLab token prefixes")
	}
	if got := TokenPrefixes(scm.Bitbucket); len(got) == 0 {
		t.Fatal("expected non-empty Bitbucket token prefixes")
	}
	if got := TokenPrefixes(scm.AzureDevOps); got != nil {
		t.Fatalf("expected nil AzureDevOps token prefixes, got %v", got)
	}
	if got := TokenPrefixes(scm.Provider("unknown")); got != nil {
		t.Fatalf("expected nil unknown provider token prefixes, got %v", got)
	}

	// Verify returned slice is a copy (mutating it does not affect subsequent calls).
	cp := TokenPrefixes(scm.GitLab)
	cp[0] = "mutated-"
	if TokenPrefixes(scm.GitLab)[0] == "mutated-" {
		t.Fatal("TokenPrefixes returned an aliased slice")
	}
}

func TestTokenShaped(t *testing.T) {
	// Assemble synthetic token-shaped strings at runtime so secret scanners
	// do not flag test vectors.
	ghp := "ghp_" + strings.Repeat("aB3_", 9)
	ghPat := "github" + "_pat_" + "11" + strings.Repeat("A", 20) + "_" + strings.Repeat("b9", 10)
	glPat := "glpat-" + strings.Repeat("xY9_", 5)
	glRoutable := "glpat-" + "abc123.01.def456"
	glOAuth := "gloas-" + strings.Repeat("a1", 10)
	glDeploy := "gldt-" + strings.Repeat("b2", 10)
	glRunner := "glrt-" + strings.Repeat("c3", 10)
	bbAccess := "ATCTT" + "3xFfGN0" + strings.Repeat("Ab12", 5) + "=0123ABCD"
	bbAppPwd := "ATBB" + strings.Repeat("Cd34", 5)
	bbAPI := "ATATT" + "3xFfGN0" + strings.Repeat("Ef56", 5)
	openAIKey := "sk-" + "proj-" + strings.Repeat("z9", 16)
	adoPAT := strings.Repeat("a2b3", 13)

	tests := []struct {
		name     string
		provider scm.Provider
		value    string
		want     bool
	}{
		// GitHub valid
		{"github_ghp", scm.GitHub, ghp, true},
		{"github_gho", scm.GitHub, "gho_abc123", true},
		{"github_ghu", scm.GitHub, "ghu_abc123", true},
		{"github_ghs", scm.GitHub, "ghs_abc123", true},
		{"github_ghr", scm.GitHub, "ghr_abc123", true},
		{"github_fine_grained", scm.GitHub, ghPat, true},
		// GitHub invalid
		{"github_empty", scm.GitHub, "", false},
		{"github_prefix_only", scm.GitHub, "ghp_", false},
		{"github_wrong_case", scm.GitHub, "GHP_abc123", false},
		{"github_hyphen_in_rest", scm.GitHub, "ghp_abc-123", false},
		{"github_space", scm.GitHub, "ghp_abc 123", false},
		{"github_newline", scm.GitHub, "ghp_abc123\n", false},
		{"github_bearer_prefix", scm.GitHub, "Bearer ghp_abc123", false},
		{"github_gitlab_token", scm.GitHub, glPat, false},
		{"github_openai_key", scm.GitHub, openAIKey, false},

		// GitLab valid
		{"gitlab_glpat", scm.GitLab, glPat, true},
		{"gitlab_routable", scm.GitLab, glRoutable, true},
		{"gitlab_gloas", scm.GitLab, glOAuth, true},
		{"gitlab_gldt", scm.GitLab, glDeploy, true},
		{"gitlab_glrt", scm.GitLab, glRunner, true},
		{"gitlab_glcbt", scm.GitLab, "glcbt-abc123", true},
		{"gitlab_glimt", scm.GitLab, "glimt-abc123", true},
		{"gitlab_glft", scm.GitLab, "glft-abc123", true},
		{"gitlab_glsoat", scm.GitLab, "glsoat-abc123", true},
		{"gitlab_glagent", scm.GitLab, "glagent-abc123", true},
		// GitLab invalid
		{"gitlab_empty", scm.GitLab, "", false},
		{"gitlab_prefix_only", scm.GitLab, "glpat-", false},
		{"gitlab_wrong_case", scm.GitLab, "GLPAT-abc123", false},
		{"gitlab_space", scm.GitLab, "glpat-abc 123", false},
		{"gitlab_newline", scm.GitLab, "glpat-abc123\n", false},
		{"gitlab_github_token", scm.GitLab, ghp, false},
		{"gitlab_bitbucket_token", scm.GitLab, bbAccess, false},
		{"gitlab_openai_key", scm.GitLab, openAIKey, false},

		// Bitbucket valid
		{"bitbucket_atctt", scm.Bitbucket, bbAccess, true},
		{"bitbucket_atbb", scm.Bitbucket, bbAppPwd, true},
		{"bitbucket_atatt", scm.Bitbucket, bbAPI, true},
		// Bitbucket invalid
		{"bitbucket_empty", scm.Bitbucket, "", false},
		{"bitbucket_prefix_only", scm.Bitbucket, "ATCTT", false},
		{"bitbucket_wrong_case", scm.Bitbucket, "atctt1234", false},
		{"bitbucket_space", scm.Bitbucket, "ATCTT123 456", false},
		{"bitbucket_newline", scm.Bitbucket, "ATCTT123456\n", false},
		{"bitbucket_github_token", scm.Bitbucket, ghp, false},
		{"bitbucket_gitlab_token", scm.Bitbucket, glPat, false},
		{"bitbucket_openai_key", scm.Bitbucket, openAIKey, false},

		// Azure DevOps: no fixed prefix, always false
		{"ado_pat", scm.AzureDevOps, adoPAT, false},
		{"ado_github_token", scm.AzureDevOps, ghp, false},
		{"ado_gitlab_token", scm.AzureDevOps, glPat, false},
		{"ado_empty", scm.AzureDevOps, "", false},

		// Unknown provider
		{"unknown_provider", scm.Provider("other"), ghp, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := TokenShaped(tc.provider, tc.value); got != tc.want {
				t.Errorf("TokenShaped(%q, %q) = %v, want %v", tc.provider, tc.value, got, tc.want)
			}
		})
	}
}

func TestTokenParamAllowed(t *testing.T) {
	ghp := "ghp_" + strings.Repeat("aB3_", 9)
	glPat := "glpat-" + strings.Repeat("xY9_", 5)
	bbAccess := "ATCTT" + "3xFfGN0" + strings.Repeat("Ab12", 5) + "=0123ABCD"
	openAIKey := "sk-" + "proj-" + strings.Repeat("z9", 16)
	adoPAT := strings.Repeat("a2b3", 13)

	tests := []struct {
		name       string
		provider   scm.Provider
		secretName string
		value      string
		want       bool
	}{
		// Arbitrary secret refused across all providers
		{"openai_on_github", scm.GitHub, "OPENAI_API_KEY", openAIKey, false},
		{"openai_on_gitlab", scm.GitLab, "OPENAI_API_KEY", openAIKey, false},
		{"openai_on_ado", scm.AzureDevOps, "OPENAI_API_KEY", openAIKey, false},
		{"openai_on_bitbucket", scm.Bitbucket, "OPENAI_API_KEY", openAIKey, false},

		// GitHub: value-shaped only (preserves existing behavior where GH_ACME with non-shaped value via ?token= is rejected)
		{"github_custom_name_shaped", scm.GitHub, "MY_SKILL_TOKEN", ghp, true},
		{"github_gh_prefix_unshaped_rejected", scm.GitHub, "GH_ACME", "not-shaped-value", false},
		{"github_gitlab_token_rejected", scm.GitHub, "MY_TOKEN", glPat, false},
		{"github_foreign_gl_prefix_even_with_ghp_val_rejected", scm.GitHub, "GL_TEAM", ghp, false},
		{"github_foreign_gitlab_default_even_with_ghp_val_rejected", scm.GitHub, "GITLAB_TOKEN", ghp, false},
		{"github_foreign_ado_prefix_even_with_ghp_val_rejected", scm.GitHub, "ADO_ORG", ghp, false},
		{"github_foreign_bb_default_even_with_ghp_val_rejected", scm.GitHub, "BITBUCKET_TOKEN", ghp, false},

		// GitLab: token-shaped value OR GL_ name prefix
		{"gitlab_custom_name_shaped", scm.GitLab, "MY_CUSTOM_TOKEN", glPat, true},
		{"gitlab_prefix_name_arbitrary_val", scm.GitLab, "GL_TEAM_TOKEN", "opaque-self-managed-pat", true},
		{"gitlab_bare_prefix_rejected", scm.GitLab, "GL_", "opaque-val", false},
		{"gitlab_empty_value_rejected", scm.GitLab, "GL_TEAM_TOKEN", "", false},
		{"gitlab_cross_provider_bb_name_rejected", scm.GitLab, "BB_TEAM_TOKEN", "opaque-val", false},
		{"gitlab_cross_provider_gh_token_rejected", scm.GitLab, "MY_TOKEN", ghp, false},

		// Azure DevOps: ADO_ name prefix (no fixed token prefix)
		{"ado_prefix_name_allowed", scm.AzureDevOps, "ADO_TEAM_PAT", adoPAT, true},
		{"ado_bare_prefix_rejected", scm.AzureDevOps, "ADO_", adoPAT, false},
		{"ado_unprefixed_name_rejected", scm.AzureDevOps, "MY_ADO_PAT", adoPAT, false},
		{"ado_cross_provider_gl_name_rejected", scm.AzureDevOps, "GL_TEAM_TOKEN", glPat, false},

		// Bitbucket: token-shaped value OR BB_ name prefix
		{"bitbucket_custom_name_shaped", scm.Bitbucket, "MY_BB_TOKEN", bbAccess, true},
		{"bitbucket_prefix_name_arbitrary_val", scm.Bitbucket, "BB_TEAM_TOKEN", "opaque-bb-token", true},
		{"bitbucket_bare_prefix_rejected", scm.Bitbucket, "BB_", "opaque-bb-token", false},
		{"bitbucket_cross_provider_gl_name_rejected", scm.Bitbucket, "GL_TEAM_TOKEN", "opaque-val", false},
		{"bitbucket_cross_provider_gl_val_rejected", scm.Bitbucket, "MY_TOKEN", glPat, false},

		// Unknown provider
		{"unknown_provider_rejected", scm.Provider("other"), "GL_TOKEN", glPat, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := TokenParamAllowed(tc.provider, tc.secretName, tc.value); got != tc.want {
				t.Errorf("TokenParamAllowed(%q, %q, <val>) = %v, want %v", tc.provider, tc.secretName, got, tc.want)
			}
		})
	}
}

func TestForeignProviderForSecretName(t *testing.T) {
	tests := []struct {
		target      scm.Provider
		secretName  string
		wantForeign scm.Provider
		wantOK      bool
	}{
		{scm.GitHub, "GH_ACME", "", false},
		{scm.GitHub, "GITHUB_TOKEN", "", false},
		{scm.GitHub, "CUSTOM_TOKEN", "", false},
		{scm.GitHub, "GL_GRP", scm.GitLab, true},
		{scm.GitHub, "GITLAB_TOKEN", scm.GitLab, true},
		{scm.GitHub, "ADO_ORG", scm.AzureDevOps, true},
		{scm.GitHub, "AZURE_DEVOPS_EXT_PAT", scm.AzureDevOps, true},
		{scm.GitHub, "BB_WS", scm.Bitbucket, true},
		{scm.GitHub, "BITBUCKET_TOKEN", scm.Bitbucket, true},

		{scm.GitLab, "GL_GRP", "", false},
		{scm.GitLab, "GITLAB_TOKEN", "", false},
		{scm.GitLab, "GH_ACME", scm.GitHub, true},
		{scm.GitLab, "GITHUB_TOKEN", scm.GitHub, true},
		{scm.GitLab, "ADO_ORG", scm.AzureDevOps, true},
		{scm.GitLab, "BB_WS", scm.Bitbucket, true},

		{scm.AzureDevOps, "ADO_ORG", "", false},
		{scm.AzureDevOps, "AZURE_DEVOPS_EXT_PAT", "", false},
		{scm.AzureDevOps, "GH_ACME", scm.GitHub, true},
		{scm.AzureDevOps, "GL_GRP", scm.GitLab, true},
		{scm.AzureDevOps, "BITBUCKET_TOKEN", scm.Bitbucket, true},

		{scm.Bitbucket, "BB_WS", "", false},
		{scm.Bitbucket, "BITBUCKET_TOKEN", "", false},
		{scm.Bitbucket, "GH_ACME", scm.GitHub, true},
		{scm.Bitbucket, "GITLAB_TOKEN", scm.GitLab, true},
		{scm.Bitbucket, "AZURE_DEVOPS_EXT_PAT", scm.AzureDevOps, true},
	}
	for _, tc := range tests {
		got, ok := ForeignProviderForSecretName(tc.target, tc.secretName)
		if got != tc.wantForeign || ok != tc.wantOK {
			t.Errorf("ForeignProviderForSecretName(%q, %q) = (%q, %v), want (%q, %v)",
				tc.target, tc.secretName, got, ok, tc.wantForeign, tc.wantOK)
		}
	}
}
