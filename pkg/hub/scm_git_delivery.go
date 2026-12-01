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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SetSCMMultiProviderEnabledProvider sets the callback reporting whether the
// scm.multi_provider experiment is enabled, read on each dispatch.
func (d *HTTPAgentDispatcher) SetSCMMultiProviderEnabledProvider(fn func() bool) {
	d.scmMultiProviderEnabledProvider = fn
}

func (d *HTTPAgentDispatcher) scmMultiProviderEnabled() bool {
	if d.scmMultiProviderEnabledProvider == nil {
		return false
	}
	return d.scmMultiProviderEnabledProvider()
}

// scmGitDeliveryResult carries the outcome of deliverSCMGitToken so
// restrictPersonalTokenRemote / restrictCreateRequestTokenRemote can enforce
// host-binding and cross-provider isolation on TokenRemote.
// All fields are in-memory only and never serialized.
type scmGitDeliveryResult struct {
	multiProvider      bool
	provider           scm.Provider
	projectToken       string
	resolvedToken      string
	clearLegacyProject bool
}

// gitProviderContainerPrecheck refuses agent dispatch when scm.multi_provider
// is enabled and the agent's project uses a git provider (such as Bitbucket,
// which requires username=x-token-auth rather than oauth2) that is not yet
// supported in agent containers. Hub-side and broker host-side clones still
// work via HostGitRemoteEnvForProvider.
func (d *HTTPAgentDispatcher) gitProviderContainerPrecheck(ctx context.Context, agent *store.Agent) error {
	if !d.scmMultiProviderEnabled() || d.store == nil || agent == nil || agent.ProjectID == "" {
		return nil
	}
	project, err := d.store.GetProject(ctx, agent.ProjectID)
	if err != nil || project == nil || project.GitRemote == "" {
		return nil
	}
	repo, ok := parseProjectSCMRemote(project.GitRemote, d.personalTokenGitHubHost())
	if !ok || repo.Provider != scm.Bitbucket {
		return nil
	}
	return &RuntimeTargetRefusal{
		Code:    api.LaunchCodeGitProviderUnsupported,
		Status:  http.StatusPreconditionFailed,
		Message: "git provider is not yet supported in agent containers",
		Details: map[string]interface{}{"provider": string(repo.Provider)},
	}
}

// deliverSCMGitToken resolves and delivers provider-appropriate git HTTPS
// credentials for an agent dispatch when scm.multi_provider is enabled.
//
// When scm.multi_provider is disabled, it is a no-op so all providers behave
// byte-identically to main.
//
// When enabled:
//   - Unknown provider remotes receive no git credential (and TokenRemote is
//     withheld downstream).
//   - GitHub remotes keep GitHub App precedence (#1) and add D4b project
//     convention keys (GH_*) before project/user GITHUB_TOKEN (#2), unless
//     GitHubTokenPreference == "installation".
//   - GitLab and Azure DevOps remotes resolve keys exclusively from their own
//     provider (project scmauth.Keys(R) > project DefaultKey > owner user
//     DefaultKey when personalTokenHostAllowedForProvider) and deliver under
//     GITHUB_TOKEN (which uses the existing oauth2 helper path that both
//     providers accept, scoped to the bound TokenRemote). When nothing is
//     resolved for the remote's own provider, TokenRemote is withheld so an
//     unrelated GITHUB_TOKEN is never offered to gitlab.com or dev.azure.com.
//   - Bitbucket launches are refused by gitProviderContainerPrecheck; as
//     defense in depth, deliverSCMGitToken also withholds credentials for
//     Bitbucket.
func (d *HTTPAgentDispatcher) deliverSCMGitToken(
	ctx context.Context,
	sel *deliverySelector,
	agent *store.Agent,
	gitRemote string,
	resolvedEnv map[string]string,
	envClassifications *map[string]api.EnvKind,
	resolvedSecrets []ResolvedSecret,
	ownAppToken string,
	noAuth bool,
) ([]ResolvedSecret, scmGitDeliveryResult) {
	if !d.scmMultiProviderEnabled() {
		return resolvedSecrets, scmGitDeliveryResult{}
	}
	if gitRemote == "" {
		return resolvedSecrets, scmGitDeliveryResult{}
	}

	ghHost := d.personalTokenGitHubHost()
	repo, ok := parseProjectSCMRemote(gitRemote, ghHost)
	if isShellAgent(agent) || agent == nil {
		// Shell agents receive no delivered git token (matching
		// deliverGitHubToken's shell carve-out), while preserving the parsed
		// provider so GitHub shell agents keep main's TokenRemote behavior and
		// non-GitHub / unknown shell agents withhold TokenRemote.
		if !ok {
			return resolvedSecrets, scmGitDeliveryResult{multiProvider: true}
		}
		return resolvedSecrets, scmGitDeliveryResult{
			multiProvider: true,
			provider:      repo.Provider,
		}
	}
	if !ok {
		if noAuth && resolvedEnv != nil {
			delete(resolvedEnv, provision.GitTokenEnv)
			if envClassifications != nil && *envClassifications != nil {
				delete(*envClassifications, provision.GitTokenEnv)
			}
		}
		return resolvedSecrets, scmGitDeliveryResult{
			multiProvider:      true,
			clearLegacyProject: noAuth,
		}
	}

	p := repo.Provider
	if p == scm.GitHub {
		res := scmGitDeliveryResult{
			multiProvider: true,
			provider:      scm.GitHub,
		}
		if usesInstallationGitHubToken(agent) || ownAppToken != "" {
			res.resolvedToken = ownAppToken
			return resolvedSecrets, res
		}
		// D4b: project convention keys (GH_{OWNER}__{REPO}, GH_{OWNER}) take
		// precedence over GITHUB_TOKEN when no GitHub App token was minted.
		// Candidates flow through selectDeliverySecretsForKeys so delivery
		// authorization, DeliverableType/on_demand shadowing, and InjectionMode
		// rules apply identically to standard secret delivery.
		convKeys := scmauth.Keys(repo)
		if agent.ProjectID != "" && len(convKeys) > 0 {
			if sel == nil {
				sel = newDeliverySelector(d.authzService, agent, PurposeDispatch)
			}
			candidates, err := d.selectDeliverySecretsForKeys(ctx, sel, agent, scmKeySet(convKeys))
			if err == nil {
				if val := pickSCMKeyFromCandidates(candidates, store.ScopeProject, convKeys); val != "" {
					if resolvedEnv != nil {
						resolvedEnv[provision.GitTokenEnv] = val
						classifyEnv(envClassifications, provision.GitTokenEnv, api.EnvKindSecretFetchable)
					}
					resolvedSecrets = dropEnvResolvedSecretsForTarget(resolvedSecrets, provision.GitTokenEnv)
					res.projectToken = val
					res.resolvedToken = val
				}
			}
		}
		return resolvedSecrets, res
	}

	// Non-GitHub provider (GitLab, Azure DevOps, Bitbucket).
	// Under noAuth, clear any legacy GITHUB_TOKEN placed by the GitHub-only
	// noAuth path so a GitHub token is never offered to a non-GitHub remote.
	if noAuth && resolvedEnv != nil {
		delete(resolvedEnv, provision.GitTokenEnv)
		if envClassifications != nil && *envClassifications != nil {
			delete(*envClassifications, provision.GitTokenEnv)
		}
	}

	if p == scm.Bitbucket {
		// Defense in depth: gitProviderContainerPrecheck refuses Bitbucket
		// launches in agent containers.
		return resolvedSecrets, scmGitDeliveryResult{
			multiProvider:      true,
			provider:           p,
			clearLegacyProject: noAuth,
		}
	}

	// In-container GitLab and Azure DevOps tokens are delivered under
	// GITHUB_TOKEN so existing brokers and sciontool use the oauth2 helper path
	// (which both providers accept), scoped to the bound TokenRemote.
	// Candidates are selected through selectDeliverySecretsForKeys so
	// delivery authorization, DeliverableType/on_demand shadowing, and
	// InjectionMode rules apply identically to standard secret delivery.
	convKeys := scmauth.Keys(repo)
	defaultKey := scmauth.DefaultKey(p)
	wanted := scmKeySet(convKeys)
	if defaultKey != "" {
		wanted[defaultKey] = struct{}{}
	}

	if sel == nil {
		sel = newDeliverySelector(d.authzService, agent, PurposeDispatch)
	}
	candidates, err := d.selectDeliverySecretsForKeys(ctx, sel, agent, wanted)

	var token string
	var projectBound bool
	if err == nil && len(candidates) > 0 {
		// (2) Project-scope convention keys scmauth.Keys(R), deepest-first.
		if agent.ProjectID != "" && len(convKeys) > 0 {
			if val := pickSCMKeyFromCandidates(candidates, store.ScopeProject, convKeys); val != "" {
				token = val
				projectBound = true
			}
		}
		// (3) Project-scope default key.
		if token == "" && agent.ProjectID != "" && defaultKey != "" {
			if val := pickSCMKeyFromCandidates(candidates, store.ScopeProject, []string{defaultKey}); val != "" {
				token = val
				projectBound = true
			}
		}
		// (4) Owner's user-scope default key, only when the recorded remote is
		// on the provider's allowed host. selectDeliverySecretsCore already
		// enforces startOpts.UserScopeCheck on the owner's provider row itself,
		// so noAuth agents do not depend on an unrelated GITHUB_TOKEN row.
		if token == "" && defaultKey != "" && personalTokenHostAllowedForProvider(gitRemote, p, ghHost) {
			if agent.OwnerID != "" {
				if val := pickSCMKeyFromCandidates(candidates, store.ScopeUser, []string{defaultKey}); val != "" {
					token = val
				}
			}
		}
	}

	res := scmGitDeliveryResult{
		multiProvider:      true,
		provider:           p,
		clearLegacyProject: noAuth,
	}
	if token != "" {
		if resolvedEnv != nil {
			resolvedEnv[provision.GitTokenEnv] = token
			classifyEnv(envClassifications, provision.GitTokenEnv, api.EnvKindSecretFetchable)
		}
		resolvedSecrets = dropEnvResolvedSecretsForTarget(resolvedSecrets, provision.GitTokenEnv)
		res.resolvedToken = token
		if projectBound {
			res.projectToken = token
		}
	}
	return resolvedSecrets, res
}

func scmKeySet(keys []string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k != "" {
			set[k] = struct{}{}
		}
	}
	return set
}

// pickSCMKeyFromCandidates returns the value of the first non-empty candidate
// in orderedKeys order whose Source equals scope.
func pickSCMKeyFromCandidates(candidates []ResolvedSecret, scope string, orderedKeys []string) string {
	byName := make(map[string]string, len(candidates))
	for _, c := range candidates {
		if c.Source == scope && c.Value != "" {
			if _, exists := byName[c.Name]; !exists {
				byName[c.Name] = c.Value
			}
		}
	}
	for _, k := range orderedKeys {
		if v := byName[k]; v != "" {
			return v
		}
	}
	return ""
}

// dropEnvResolvedSecretsForTarget removes environment-type resolved secrets
// whose target env var equals targetEnv so that ResolvedEnv[targetEnv] is
// authoritative and cannot be overwritten by a lower-precedence secret.
func dropEnvResolvedSecretsForTarget(secrets []ResolvedSecret, targetEnv string) []ResolvedSecret {
	if len(secrets) == 0 || targetEnv == "" {
		return secrets
	}
	out := make([]ResolvedSecret, 0, len(secrets))
	for _, s := range secrets {
		if s.Type == "" || s.Type == "environment" {
			target := s.Target
			if target == "" {
				target = s.Name
			}
			if target == targetEnv {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}
