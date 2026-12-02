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
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// Documented token prefixes per provider.
//
// GitHub: personal access tokens (classic ghp_, fine-grained github_pat_),
// OAuth (gho_), GitHub App user-to-server (ghu_), installation (ghs_), and
// refresh (ghr_) tokens.
//
// GitLab: personal/project/group access tokens (glpat-), OAuth application
// secrets (gloas-), deploy tokens (gldt-), runner authentication tokens
// (glrt-), CI/CD job tokens (glcbt-), incoming mail tokens (glimt-), feed
// tokens (glft-), SCIM OAuth tokens (glsoat-), and agent tokens (glagent-).
//
// Bitbucket Cloud: repository/project/workspace access tokens (ATCTT),
// app passwords (ATBB), and Atlassian API tokens (ATATT).
//
// Azure DevOps PATs carry no fixed prefix; TokenPrefixes(scm.AzureDevOps)
// returns nil and TokenShaped always returns false for Azure DevOps.
var (
	githubTokenPrefixes    = []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"}
	gitlabTokenPrefixes    = []string{"glpat-", "gloas-", "gldt-", "glrt-", "glcbt-", "glimt-", "glft-", "glsoat-", "glagent-"}
	bitbucketTokenPrefixes = []string{"ATCTT", "ATBB", "ATATT"}
)

// TokenPrefixes returns a copy of the documented token prefix list for p, or
// nil if p has no fixed token prefixes (such as Azure DevOps) or is unknown.
func TokenPrefixes(p scm.Provider) []string {
	switch p {
	case scm.GitHub:
		return slices.Clone(githubTokenPrefixes)
	case scm.GitLab:
		return slices.Clone(gitlabTokenPrefixes)
	case scm.Bitbucket:
		return slices.Clone(bitbucketTokenPrefixes)
	default:
		return nil
	}
}

// TokenShaped reports whether v looks like a token issued by p: one of p's
// documented prefixes followed by a non-empty suffix containing only valid
// token characters for that provider.
//
// For Azure DevOps (whose PATs have no fixed prefix) or an unknown provider,
// TokenShaped always returns false.
func TokenShaped(p scm.Provider, v string) bool {
	switch p {
	case scm.GitHub:
		return hasPrefixAndValidRest(v, githubTokenPrefixes, isGitHubTokenChar)
	case scm.GitLab:
		return hasPrefixAndValidRest(v, gitlabTokenPrefixes, isGitLabTokenChar)
	case scm.Bitbucket:
		return hasPrefixAndValidRest(v, bitbucketTokenPrefixes, isBitbucketTokenChar)
	default:
		return false
	}
}

var allSCMProviders = []scm.Provider{
	scm.GitHub,
	scm.GitLab,
	scm.AzureDevOps,
	scm.Bitbucket,
}

// ForeignProviderForSecretName reports whether secretName carries another SCM
// provider's convention prefix (GH_, GL_, ADO_, BB_) or default key
// (GITHUB_TOKEN, GITLAB_TOKEN, AZURE_DEVOPS_EXT_PAT, BITBUCKET_TOKEN).
//
// It is used by both Hub delivery validation (TokenParamAllowed) and Runtime
// Broker skill resolvers (GitHubSkillResolver.lookupToken and
// SCMSkillResolver.lookupToken) to prevent cross-provider credential use.
func ForeignProviderForSecretName(target scm.Provider, secretName string) (scm.Provider, bool) {
	for _, p := range allSCMProviders {
		if p == target {
			continue
		}
		if def := DefaultKey(p); def != "" && secretName == def {
			return p, true
		}
		if prefix := Prefix(p); prefix != "" && strings.HasPrefix(secretName, prefix) {
			return p, true
		}
	}
	return "", false
}

// TokenParamAllowed reports whether a secret named secretName with value
// may be delivered to a runtime broker solely because a skill reference for
// provider p named it via ?token=NAME (and no bare ref used it as a
// convention key of the same provider).
//
// Rules:
//   - Any secretName carrying another provider's convention prefix or default
//     key (ForeignProviderForSecretName) is always refused.
//   - GitHub: value must be GitHub-token shaped (TokenShaped(scm.GitHub, value)).
//   - GitLab, Azure DevOps, Bitbucket: either value is token-shaped for p
//     (TokenShaped(p, value)), OR secretName starts with p's convention prefix
//     (GL_, ADO_, BB_) followed by at least one character.
//   - Any unknown provider: always false.
//
// This prevents arbitrary project secrets (such as OPENAI_API_KEY) or
// cross-provider secrets (such as GL_TOKEN on a bb:// or gh:// ref) from being
// delivered to a broker via ?token=.
func TokenParamAllowed(p scm.Provider, secretName, value string) bool {
	if value == "" {
		return false
	}
	if _, foreign := ForeignProviderForSecretName(p, secretName); foreign {
		return false
	}
	switch p {
	case scm.GitHub:
		return TokenShaped(scm.GitHub, value)
	case scm.GitLab, scm.AzureDevOps, scm.Bitbucket:
		if TokenShaped(p, value) {
			return true
		}
		prefix := Prefix(p)
		return prefix != "" && len(secretName) > len(prefix) && strings.HasPrefix(secretName, prefix)
	default:
		return false
	}
}

func hasPrefixAndValidRest(v string, prefixes []string, validChar func(byte) bool) bool {
	for _, p := range prefixes {
		rest, ok := strings.CutPrefix(v, p)
		if !ok {
			continue
		}
		if rest == "" {
			return false
		}
		for i := 0; i < len(rest); i++ {
			if !validChar(rest[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func isASCIIAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isGitHubTokenChar(c byte) bool {
	return isASCIIAlphaNum(c) || c == '_'
}

func isGitLabTokenChar(c byte) bool {
	return isASCIIAlphaNum(c) || c == '_' || c == '-' || c == '.'
}

func isBitbucketTokenChar(c byte) bool {
	return isASCIIAlphaNum(c) || c == '_' || c == '-' || c == '.' || c == '='
}
