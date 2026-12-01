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
	"crypto/subtle"
	"net/url"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// A PERSONAL git token is a GITHUB_TOKEN that belongs to a user rather than
// to the project: the agent owner's or the project creator's user-scope
// secret, a token from the agent's config or storage env, a token the caller
// supplies at env-gather, or a broker- or hub-scope secret. A project's
// recorded remote (store.Project.GitRemote) is chosen by whoever created the
// project, and a project clone inherits it, so it cannot decide alone where
// such a token goes. A personal token is offered to git only when the
// recorded remote is an owner/repo on the GitHub host: github.com, or the
// host served by the configured GitHub API base URL (GHES / GHE.com). The
// existing binding to the recorded remote (https, same host and owner/repo)
// still applies on top.
//
// Only two tokens are project-bound and keep their existing binding alone:
// a GitHub App installation token minted for the agent's own project in this
// dispatch, and the project's own project-scope GITHUB_TOKEN secret.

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

// personalTokenHostAllowed reports whether a personal GitHub token may be
// offered to gitRemote: true only when gitRemote names an owner/repo on
// gitHubHost, compared with githubapp.RemoteOwnerRepo (canonical host; an
// ssh:// port is ignored, an https port is part of the host, so only the
// default port matches). An empty gitRemote or gitHubHost is never allowed.
func personalTokenHostAllowed(gitRemote, gitHubHost string) bool {
	return personalTokenHostAllowedForProvider(gitRemote, scm.GitHub, gitHubHost)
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

// personalTokenGitHubHost returns the GitHub host personal tokens may go to:
// the web host of the configured GitHub API base URL, github.com when none
// is configured.
func (s *Server) personalTokenGitHubHost() string {
	s.mu.RLock()
	apiBase := s.config.GitHubAppConfig.APIBaseURL
	s.mu.RUnlock()
	return githubapp.WebHostForAPIBaseURL(apiBase)
}

// SetGitHubWebHostProvider sets the source of the GitHub host personal git
// tokens may go to (see personalTokenHostAllowed). Without one, the host is
// github.com.
func (d *HTTPAgentDispatcher) SetGitHubWebHostProvider(fn func() string) {
	d.gitHubWebHost = fn
}

// personalTokenGitHubHost returns the GitHub host personal git tokens may go
// to for this dispatcher.
func (d *HTTPAgentDispatcher) personalTokenGitHubHost() string {
	if d.gitHubWebHost == nil {
		return githubapp.WebHostForAPIBaseURL("")
	}
	return d.gitHubWebHost()
}

// gitTokenDispatch is what a dispatch knows about the GITHUB_TOKEN git will
// see in the agent: the env and secrets it sends, any own-project tokens
// minted by registered CredentialInjectors for the agent's own project, and
// the project-scope GITHUB_TOKEN it put into the env itself ("" when none; the
// no-auth path).
type gitTokenDispatch struct {
	projectID             string
	gitRemote             string
	env                   map[string]string
	secrets               []ResolvedSecret
	boundTokens           []string
	projectToken          string
	multiProvider         bool
	provider              scm.Provider
	resolvedProviderToken string
}

// withholdTokenRemote reports whether the dispatch must send no token remote
// (api.GitCloneConfig.TokenRemote), so that sciontool init, sciontool
// provision and the shared-workspace helper offer git no token at all. It is
// true when the recorded remote is not on the allowed provider host and the
// token git would see is not positively project-bound (gitTokenProjectBound).
func (d *HTTPAgentDispatcher) withholdTokenRemote(td gitTokenDispatch) bool {
	if td.gitRemote == "" {
		return false // no token remote is sent anyway
	}
	if td.multiProvider {
		if !td.provider.Valid() {
			return true
		}
		// Non-GitHub providers: require every GITHUB_TOKEN candidate currently
		// bound for the container to equal the token resolved for td.provider
		// (constant-time). Re-evaluated after finalize-env so a caller-submitted
		// GITHUB_TOKEN PAT can never be offered to gitlab.com or dev.azure.com.
		if td.provider != scm.GitHub && !gitTokenMatchesResolved(td.env, td.secrets, td.resolvedProviderToken) {
			return true
		}
		if personalTokenHostAllowedForProvider(td.gitRemote, td.provider, d.personalTokenGitHubHost()) {
			return false
		}
		return !gitTokenProjectBound(td)
	}
	if personalTokenHostAllowed(td.gitRemote, d.personalTokenGitHubHost()) {
		return false
	}
	return !gitTokenProjectBound(td)
}

// gitTokenMatchesResolved reports whether at least one GITHUB_TOKEN candidate
// is present in env or environment-type secrets and every candidate equals
// resolved in constant time.
func gitTokenMatchesResolved(env map[string]string, secrets []ResolvedSecret, resolved string) bool {
	if resolved == "" {
		return false
	}
	candidates := 0
	for _, s := range secrets {
		if s.Type != "" && s.Type != "environment" {
			continue
		}
		target := s.Target
		if target == "" {
			target = s.Name
		}
		if target != provision.GitTokenEnv {
			continue
		}
		candidates++
		if subtle.ConstantTimeCompare([]byte(s.Value), []byte(resolved)) != 1 {
			return false
		}
	}
	if v := env[provision.GitTokenEnv]; v != "" {
		candidates++
		if subtle.ConstantTimeCompare([]byte(v), []byte(resolved)) != 1 {
			return false
		}
	}
	return candidates > 0
}

// gitTokenProjectBound reports whether every git token the agent can see under
// GITHUB_TOKEN is project-bound. The candidates are the env value and every
// environment-type secret projected to GITHUB_TOKEN. A secret candidate is
// project-bound only when the hub resolved it from the project scope. The env
// value is project-bound only when it equals the App installation token minted
// for the agent's own project in this dispatch, the project-scope token the
// dispatch itself put into the env, or a project-scope secret candidate. No
// candidate at all is not project-bound: the token then comes from somewhere
// the hub does not see (the caller's env at gather, or the broker).
func gitTokenProjectBound(td gitTokenDispatch) bool {
	bound := make([]string, 0, len(td.boundTokens)+1)
	bound = append(bound, td.boundTokens...)
	bound = append(bound, td.projectToken)
	candidates := 0
	for _, s := range td.secrets {
		if s.Type != "" && s.Type != "environment" {
			continue
		}
		target := s.Target
		if target == "" {
			target = s.Name
		}
		if target != provision.GitTokenEnv {
			continue
		}
		candidates++
		if s.Source != secret.ScopeProject {
			return false
		}
		bound = append(bound, s.Value)
	}
	if v := td.env[provision.GitTokenEnv]; v != "" {
		candidates++
		if !slices.ContainsFunc(bound, func(b string) bool {
			return b != "" && subtle.ConstantTimeCompare([]byte(v), []byte(b)) == 1
		}) {
			return false
		}
	}
	return candidates > 0
}

// withoutTokenRemote returns a copy of gc with no TokenRemote, or nil when gc
// is nil.
func withoutTokenRemote(gc *api.GitCloneConfig) *api.GitCloneConfig {
	if gc == nil {
		return nil
	}
	out := *gc
	out.TokenRemote = ""
	return &out
}

// restrictPersonalTokenRemote clears the token remote of both clone settings
// when withholdTokenRemote says so. It only ever clears, so running it again
// after finalize-env is safe.
func (d *HTTPAgentDispatcher) restrictPersonalTokenRemote(td gitTokenDispatch, gitClone, sharedClone **api.GitCloneConfig) {
	if (*gitClone == nil || (*gitClone).TokenRemote == "") && (*sharedClone == nil || (*sharedClone).TokenRemote == "") {
		return
	}
	if d.withholdTokenRemote(td) {
		if td.multiProvider {
			d.log.Info("git token not offered: no credential was resolved for the project's git provider or remote",
				"project_id", td.projectID, "provider", string(td.provider))
		} else {
			d.log.Info("git token not offered: the project's git remote is not on the GitHub host and the token is not the project's own",
				"project_id", td.projectID)
		}
		*gitClone = withoutTokenRemote(*gitClone)
		*sharedClone = withoutTokenRemote(*sharedClone)
		return
	}
}

// restrictCreateRequestTokenRemote applies restrictPersonalTokenRemote to a
// create request, from the env and secrets it carries.
func (d *HTTPAgentDispatcher) restrictCreateRequestTokenRemote(req *RemoteCreateAgentRequest) {
	if req == nil || req.Config == nil {
		return
	}
	projectToken := req.noAuthProjectToken
	if req.scmGitDelivery.clearLegacyProject {
		projectToken = ""
	}
	if req.scmGitDelivery.projectToken != "" {
		projectToken = req.scmGitDelivery.projectToken
	}
	d.restrictPersonalTokenRemote(gitTokenDispatch{
		projectID:             req.ProjectID,
		gitRemote:             req.projectGitRemote,
		env:                   req.ResolvedEnv,
		secrets:               req.ResolvedSecrets,
		boundTokens:           req.projectBoundTokens,
		projectToken:          projectToken,
		multiProvider:         req.scmGitDelivery.multiProvider,
		provider:              req.scmGitDelivery.provider,
		resolvedProviderToken: req.scmGitDelivery.resolvedToken,
	}, &req.Config.GitClone, &req.Config.SharedWorkspaceClone)
}
