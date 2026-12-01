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
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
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
type scmGitDeliveryResult struct {
	multiProvider       bool
	provider            scm.Provider
	tokenEnv            string
	projectToken        string
	resolvedForProvider bool
	clearLegacyProject  bool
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
	if isShellAgent(agent) || agent == nil {
		return resolvedSecrets, scmGitDeliveryResult{multiProvider: true}
	}

	ghHost := d.personalTokenGitHubHost()
	repo, ok := parseProjectSCMRemote(gitRemote, ghHost)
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
			tokenEnv:      provision.GitTokenEnv,
		}
		if usesInstallationGitHubToken(agent) || ownAppToken != "" {
			res.resolvedForProvider = ownAppToken != ""
			return resolvedSecrets, res
		}
		// D4b: project convention keys (GH_{OWNER}__{REPO}, GH_{OWNER}) take
		// precedence over GITHUB_TOKEN when no GitHub App token was minted.
		if agent.ProjectID != "" {
			if val, _ := d.lookupScopedSCMKeys(ctx, secret.ScopeProject, agent.ProjectID, scmauth.Keys(repo)); val != "" {
				if resolvedEnv != nil {
					resolvedEnv[provision.GitTokenEnv] = val
					classifyEnv(envClassifications, provision.GitTokenEnv, api.EnvKindSecretFetchable)
				}
				resolvedSecrets = dropEnvResolvedSecretsForTarget(resolvedSecrets, provision.GitTokenEnv)
				res.projectToken = val
				res.resolvedForProvider = true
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
	targetEnv := provision.GitTokenEnv

	var token string
	var projectBound bool
	defaultKey := scmauth.DefaultKey(p)

	// (2) Project-scope convention keys scmauth.Keys(R), deepest-first.
	if agent.ProjectID != "" {
		if val, _ := d.lookupScopedSCMKeys(ctx, secret.ScopeProject, agent.ProjectID, scmauth.Keys(repo)); val != "" {
			token = val
			projectBound = true
		}
	}
	// (3) Project-scope default key.
	if token == "" && agent.ProjectID != "" && defaultKey != "" {
		if val, _ := d.lookupScopedSCMKeys(ctx, secret.ScopeProject, agent.ProjectID, []string{defaultKey}); val != "" {
			token = val
			projectBound = true
		}
	}
	// (4) Owner's user-scope default key, only when the recorded remote is on
	// the provider's allowed host.
	if token == "" && defaultKey != "" && personalTokenHostAllowedForProvider(gitRemote, p, ghHost) {
		if agent.OwnerID != "" && (!noAuth || d.ownerCloneTokenAllowed(ctx, agent)) {
			if val, _ := d.lookupScopedSCMKeys(ctx, secret.ScopeUser, agent.OwnerID, []string{defaultKey}); val != "" {
				token = val
			}
		}
		if token == "" && !noAuth && resolvedEnv != nil && resolvedEnv[defaultKey] != "" {
			token = resolvedEnv[defaultKey]
		}
	}

	res := scmGitDeliveryResult{
		multiProvider:      true,
		provider:           p,
		tokenEnv:           targetEnv,
		clearLegacyProject: noAuth,
	}
	if token != "" {
		if resolvedEnv != nil {
			resolvedEnv[targetEnv] = token
			classifyEnv(envClassifications, targetEnv, api.EnvKindSecretFetchable)
		}
		resolvedSecrets = dropEnvResolvedSecretsForTarget(resolvedSecrets, targetEnv)
		res.resolvedForProvider = true
		if projectBound {
			res.projectToken = token
		}
	}
	return resolvedSecrets, res
}

// lookupScopedSCMKeys looks up orderedKeys in (scope, scopeID) via List +
// FetchValues, enforcing isProvisionCredentialSecretType and returning the
// first non-empty value in orderedKeys precedence order.
func (d *HTTPAgentDispatcher) lookupScopedSCMKeys(ctx context.Context, scope, scopeID string, orderedKeys []string) (value, name string) {
	if d.secretBackend == nil || scopeID == "" || len(orderedKeys) == 0 {
		return "", ""
	}
	wanted := make(map[string]struct{}, len(orderedKeys))
	for _, k := range orderedKeys {
		if k != "" {
			wanted[k] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return "", ""
	}
	metas, err := d.secretBackend.List(ctx, secret.Filter{
		Scope:   scope,
		ScopeID: scopeID,
	})
	if err != nil || len(metas) == 0 {
		return "", ""
	}
	var matching []secret.SecretMeta
	for _, m := range metas {
		if !isProvisionCredentialSecretType(m.SecretType) {
			continue
		}
		if _, ok := wanted[m.Name]; ok {
			matching = append(matching, m)
		}
	}
	if len(matching) == 0 {
		return "", ""
	}
	vals, err := d.secretBackend.FetchValues(ctx, matching)
	if err != nil {
		return "", ""
	}
	byName := make(map[string]string, len(matching))
	for _, m := range matching {
		if fr, ok := vals[m.ID]; ok && fr.Err == nil && fr.Value != "" {
			byName[m.Name] = fr.Value
		}
	}
	for _, k := range orderedKeys {
		if v := byName[k]; v != "" {
			return v, k
		}
	}
	return "", ""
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
