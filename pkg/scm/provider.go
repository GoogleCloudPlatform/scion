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

package scm

import (
	"encoding/base64"
	"strings"
)

// Provider identifies a supported source-code management provider.
type Provider string

const (
	GitHub      Provider = "github"
	GitLab      Provider = "gitlab"
	AzureDevOps Provider = "azuredevops"
	Bitbucket   Provider = "bitbucket"
)

// Valid reports whether p is one of the known SCM providers.
func (p Provider) Valid() bool {
	switch p {
	case GitHub, GitLab, AzureDevOps, Bitbucket:
		return true
	default:
		return false
	}
}

// DisplayName returns the human-readable name for p.
func (p Provider) DisplayName() string {
	switch p {
	case GitHub:
		return "GitHub"
	case GitLab:
		return "GitLab"
	case AzureDevOps:
		return "Azure DevOps"
	case Bitbucket:
		return "Bitbucket"
	default:
		return "SCM"
	}
}

// GitAuth is the fixed per-provider HTTPS git credential convention.
type GitAuth struct {
	// Username is the fixed HTTPS git credential-helper username:
	// github "oauth2", gitlab "oauth2", azuredevops "pat", bitbucket "x-token-auth".
	Username string
	// EnvName is the fixed container environment variable carrying the git token:
	// GITHUB_TOKEN, GITLAB_TOKEN, AZURE_DEVOPS_EXT_PAT, BITBUCKET_TOKEN.
	EnvName string
}

// GitAuth returns the fixed HTTPS git credential convention for p.
// Unknown providers return the zero GitAuth.
func (p Provider) GitAuth() GitAuth {
	switch p {
	case GitHub:
		return GitAuth{Username: "oauth2", EnvName: "GITHUB_TOKEN"}
	case GitLab:
		return GitAuth{Username: "oauth2", EnvName: "GITLAB_TOKEN"}
	case AzureDevOps:
		return GitAuth{Username: "pat", EnvName: "AZURE_DEVOPS_EXT_PAT"}
	case Bitbucket:
		return GitAuth{Username: "x-token-auth", EnvName: "BITBUCKET_TOKEN"}
	default:
		return GitAuth{}
	}
}

// APIAuth builds the Authorization header value for API/raw calls:
//   - github, gitlab, bitbucket access token: "Bearer <token>"
//   - azuredevops PAT: "Basic base64(':'+token)"
//
// Returns "" if token is empty or p is unknown.
func (p Provider) APIAuth(token string) string {
	if token == "" {
		return ""
	}
	switch p {
	case GitHub, GitLab, Bitbucket:
		return "Bearer " + token
	case AzureDevOps:
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+token))
	default:
		return ""
	}
}

// SkillScheme returns the short skill URI scheme for p ("gh", "gl", "ado",
// "bb"), or "" for an unknown provider.
func (p Provider) SkillScheme() string {
	switch p {
	case GitHub:
		return "gh"
	case GitLab:
		return "gl"
	case AzureDevOps:
		return "ado"
	case Bitbucket:
		return "bb"
	default:
		return ""
	}
}

// ProviderForSkillScheme maps a short skill URI scheme ("gh", "gl", "ado",
// "bb", case-insensitive) to its Provider.
func ProviderForSkillScheme(scheme string) (Provider, bool) {
	switch strings.ToLower(scheme) {
	case "gh":
		return GitHub, true
	case "gl":
		return GitLab, true
	case "ado":
		return AzureDevOps, true
	case "bb":
		return Bitbucket, true
	default:
		return "", false
	}
}
