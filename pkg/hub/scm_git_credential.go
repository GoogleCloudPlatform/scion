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

package hub

import (
	"context"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// parseProjectSCMRemote resolves a project's recorded git remote (full URL,
// scp-style SSH, or util.NormalizeGitRemote's bare "host/path" form) into a
// known scm.Repo. When gitHubHost is configured to a non-github.com host
// (GHES / GHE.com), remotes matching that host resolve as scm.GitHub.
// Unknown hosts or invalid remotes return (scm.Repo{}, false).
func parseProjectSCMRemote(gitRemote, gitHubHost string) (scm.Repo, bool) {
	s := strings.TrimSpace(gitRemote)
	if s == "" {
		return scm.Repo{}, false
	}
	if gitHubHost != "" && !strings.EqualFold(gitHubHost, "github.com") {
		if owner, repoName, ok := githubapp.RemoteOwnerRepo(s, gitHubHost); ok {
			return scm.Repo{
				Provider: scm.GitHub,
				Host:     githubapp.CanonicalHost(gitHubHost),
				Path:     scm.RepoPath{owner, repoName},
			}, true
		}
	}
	if repo, err := scm.ParseRemote(s, nil); err == nil && repo.Provider.Valid() {
		return repo, true
	}
	// util.NormalizeGitRemote produces bare "host/path" without a scheme.
	// Retry as https:// when there is no scheme and no colon before the first
	// slash (not scp-style and not host:port).
	if !strings.Contains(s, "://") && !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, ".") {
		if slash := strings.Index(s, "/"); slash > 0 && !strings.Contains(s[:slash], ":") {
			if repo, err := scm.ParseRemote("https://"+s, nil); err == nil && repo.Provider.Valid() {
				return repo, true
			}
		}
	}
	return scm.Repo{}, false
}

// personalTokenHostAllowedForProvider reports whether a personal (user-scope)
// default token for provider may be offered to gitRemote.
//
// For scm.GitHub, gitRemote must match gitHubHost via githubapp.RemoteOwnerRepo
// (supporting github.com as well as configured GHES / GHE.com hosts).
// For other built-in SaaS providers (GitLab, Azure DevOps, Bitbucket),
// gitRemote must parse to that exact provider on its built-in host with no
// non-default HTTPS/HTTP port. Unknown providers and empty remotes are never
// allowed.
func personalTokenHostAllowedForProvider(gitRemote string, provider scm.Provider, gitHubHost string) bool {
	if gitRemote == "" || !provider.Valid() {
		return false
	}
	if provider == scm.GitHub {
		if gitHubHost == "" {
			return false
		}
		_, _, ok := githubapp.RemoteOwnerRepo(gitRemote, gitHubHost)
		return ok
	}

	raw := strings.TrimSpace(gitRemote)
	lower := strings.ToLower(raw)
	isSSH := strings.HasPrefix(lower, "ssh://") || strings.HasPrefix(lower, "git+ssh://") || strings.HasPrefix(lower, "ssh+git://")
	if !isSSH {
		if strings.Contains(raw, "://") {
			u, err := url.Parse(raw)
			if err != nil || u.Port() != "" {
				return false
			}
		} else {
			normalized := util.NormalizeGitRemote(raw)
			if normalized == "" || strings.Contains(normalized, "@") {
				return false
			}
			host, _, ok := strings.Cut(normalized, "/")
			if !ok || strings.Contains(host, ":") {
				return false
			}
		}
	}

	repo, ok := parseProjectSCMRemote(raw, gitHubHost)
	return ok && repo.Provider == provider
}

// resolveProjectOnlyGitCredential resolves only project-scoped HTTPS git
// credentials (GitHub App installation token or project-scoped secret), never
// falling back to user-scoped secrets. When dryRun is true, GitHub App token
// minting uses read-only seams so project.GitHubAppStatus is never mutated.
func (s *Server) resolveProjectOnlyGitCredential(ctx context.Context, project *store.Project, cloneURL string, dryRun bool) (scm.Provider, string, bool) {
	if project == nil || !provision.CloneTokenBound(project.GitRemote, cloneURL) {
		return "", "", false
	}

	mintGitHubApp := s.MintGitHubAppTokenForProject
	if dryRun {
		mintGitHubApp = func(ctx context.Context, proj *store.Project) (string, string, error) {
			return MintGitHubAppTokenForProjectReadOnly(ctx, s, proj)
		}
	}

	if !s.experimentEnabled(experiments.SCMMultiProvider) {
		if project.GitHubInstallationID != nil {
			token, _, err := mintGitHubApp(ctx, project)
			if err == nil && token != "" {
				return scm.GitHub, token, true
			}
		}
		if personalTokenHostAllowed(project.GitRemote, s.personalTokenGitHubHost()) {
			if val := s.credentialForImport(ctx, secret.ScopeProject, project.ID, "GITHUB_TOKEN"); val != "" {
				return scm.GitHub, val, true
			}
		}
		return "", "", false
	}

	ghHost := s.personalTokenGitHubHost()
	repo, ok := parseProjectSCMRemote(project.GitRemote, ghHost)
	if !ok {
		return "", "", false
	}
	p := repo.Provider

	if p == scm.GitHub && project.GitHubInstallationID != nil {
		token, _, err := mintGitHubApp(ctx, project)
		if err == nil && token != "" {
			return p, token, true
		}
	}

	if val, _ := s.scmConventionCredential(ctx, secret.ScopeProject, project.ID, repo); val != "" {
		return p, val, true
	}

	defaultKey := scmauth.DefaultKey(p)
	if defaultKey == "" {
		return p, "", false
	}
	if val := s.credentialForImport(ctx, secret.ScopeProject, project.ID, defaultKey); val != "" {
		return p, val, true
	}

	return p, "", false
}
