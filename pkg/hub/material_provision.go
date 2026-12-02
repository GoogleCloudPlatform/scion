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

// Provision credentials (ptone/scion#2129).
//
// The broker uses ProvisionCredentials only as GitHub bearer credentials
// for the agent's gh:// skills (agent.GitHubSkillResolver); they never
// reach the container. The hub sends only the project-scope secrets those
// skills can use, each authorized for delivery to the agent under the
// delivery credential before its value is read. A secret named only by a
// ?token= reference is sent only when its value is shaped like a GitHub
// token (githubTokenShaped).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ghauth"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ghCredentialKeysForSkills returns the secret names the broker's GitHub
// skill resolver can look up for refs, sorted and without duplicates, and
// the subset of those names that only a ?token= reference names (tokenOnly;
// nil when there is none). It
// follows the resolver's lookup (GitHubSkillResolver.lookupToken and
// NewGitHubSkillResolverWithCredentials) for every ref the broker routes to
// it (gh:// and github.com URLs, agent.ParseGitHubSkillURI):
//
//   - a ref with ?token=NAME uses only NAME;
//   - any other ref uses its repo key GH_{OWNER}__{REPO}, its owner key
//     GH_{OWNER} and, when the broker has no other default token,
//     GITHUB_TOKEN.
//
// Refs that are not GitHub skill refs add nothing, so an agent with no
// gh:// refs gets no keys.
//
// A name that is also a convention key of a bare ref (GH_*, GITHUB_TOKEN)
// is not in tokenOnly: the broker uses it for that ref whatever its value.
func ghCredentialKeysForSkills(refs []api.SkillReference) (keys []string, tokenOnly map[string]bool) {
	keys, tokenProviders, _ := scmCredentialKeysForSkills(refs, false)
	if len(tokenProviders) == 0 {
		return keys, nil
	}
	tokenOnly = make(map[string]bool, len(tokenProviders))
	for k := range tokenProviders {
		tokenOnly[k] = true
	}
	return keys, tokenOnly
}

// scmCredentialKeysForSkills generalizes ghCredentialKeysForSkills across
// multi-provider SCM skill references (gl://, ado://, bb://, and their HTTPS
// web URLs) when multiProvider is true. When multiProvider is false, only
// GitHub refs are considered and the output is byte-identical to
// ghCredentialKeysForSkills.
//
// For each parsed non-GitHub ref:
//   - a ref with ?token=NAME records NAME under ref.Provider in tokenOnly
//     unless NAME is a convention key of the same provider;
//   - any other ref emits scmauth.Keys(ref.Repo) and scmauth.DefaultKey(ref.Provider)
//     under its provider in conventionKeys.
//
// tokenOnly maps each ?token= secret name (for providers where it is not a
// same-provider convention key) to the sorted, deduplicated list of those
// providers, so delivery enforces provider-scoped token-shape / prefix
// validation (scmauth.TokenParamAllowed). conventionKeys is the set of keys
// needed by at least one bare ref (so a cross-provider ?token= ref naming
// another bare ref's convention key still triggers the warning without
// stripping the key from its owning bare ref; both GitHubSkillResolver.lookupToken
// and SCMSkillResolver.lookupToken refuse cross-provider ?token= names on the
// broker before any network call).
func scmCredentialKeysForSkills(refs []api.SkillReference, multiProvider bool) (keys []string, tokenOnly map[string][]scm.Provider, conventionKeys map[string]bool) {
	named := make(map[string][]scm.Provider)
	conventionByProvider := make(map[scm.Provider]map[string]bool)
	conventionKeys = make(map[string]bool)
	addNamed := func(name string, p scm.Provider) {
		if !slices.Contains(named[name], p) {
			named[name] = append(named[name], p)
		}
	}
	addConvention := func(p scm.Provider, key string) {
		if conventionByProvider[p] == nil {
			conventionByProvider[p] = make(map[string]bool)
		}
		conventionByProvider[p][key] = true
		conventionKeys[key] = true
	}
	for _, ref := range refs {
		if gh, err := agent.ParseGitHubSkillURI(ref.URI); err == nil {
			if gh.TokenSecretName != "" {
				addNamed(gh.TokenSecretName, scm.GitHub)
				continue
			}
			addConvention(scm.GitHub, ghauth.RepoKey(gh.Owner, gh.Repo))
			addConvention(scm.GitHub, ghauth.OwnerKey(gh.Owner))
			addConvention(scm.GitHub, ghauth.DefaultKey)
			continue
		}
		if !multiProvider {
			continue
		}
		scmRef, err := agent.ParseSCMSkillURI(ref.URI)
		if err != nil {
			continue
		}
		if scmRef.TokenSecretName != "" {
			addNamed(scmRef.TokenSecretName, scmRef.Provider)
			continue
		}
		for _, k := range scmauth.Keys(scmRef.Repo) {
			addConvention(scmRef.Provider, k)
		}
		if def := scmauth.DefaultKey(scmRef.Provider); def != "" {
			addConvention(scmRef.Provider, def)
		}
	}
	emitted := make(map[string]bool, len(conventionKeys)+len(named))
	for k := range conventionKeys {
		keys = append(keys, k)
		emitted[k] = true
	}
	for k, providers := range named {
		var checked []scm.Provider
		for _, p := range providers {
			if conventionByProvider[p][k] {
				continue
			}
			checked = append(checked, p)
		}
		if len(checked) == 0 {
			continue
		}
		if !emitted[k] {
			keys = append(keys, k)
			emitted[k] = true
		}
		if tokenOnly == nil {
			tokenOnly = make(map[string][]scm.Provider)
		}
		slices.Sort(checked)
		tokenOnly[k] = checked
	}
	sort.Strings(keys)
	return keys, tokenOnly, conventionKeys
}

// githubTokenShaped reports whether v looks like a GitHub token: a
// documented prefix followed by one or more ASCII letters, digits or
// underscores, and nothing else.
func githubTokenShaped(v string) bool {
	return scmauth.TokenShaped(scm.GitHub, v)
}

// isProvisionCredentialSecretType reports whether a secret of type t may be
// used as a GitHub bearer credential — both for broker-side ProvisionCredentials
// (gh:// skill resolution) and for Hub-side githubCredential lookups
// (credentialForImport). on_demand is intentionally allowed here alongside
// environment, "" and file because these credentials are never forwarded to the
// agent container environment (see pkg/runtimebroker/handlers.go). Internal and
// unknown types are excluded on metadata before use.
func isProvisionCredentialSecretType(t string) bool {
	return secret.DeliverableType(t) || t == store.SecretTypeOnDemand
}

// resolveProvisionCredentials returns the provision credentials for agent:
// its project-scope secrets whose names are in the key set of its merged
// skill references (scmCredentialKeysForSkills, gated on scm.multi_provider for
// gl://, ado://, and bb:// refs), each one authorized as a project-association
// delivery to the agent (Decide(secret.deliver) under the delivery credential)
// before any value is read. Values are then fetched by recorded metadata
// (FetchValues). A secret named by a ?token= reference that is not a convention
// or default key of a bare ref for the same provider is validated with
// scmauth.TokenParamAllowed for the requesting provider(s), so arbitrary
// project secrets (such as OPENAI_API_KEY) and cross-provider credentials are
// not delivered for that reference. User-scope secrets are never sent. With no
// matching SCM skill references, nothing is listed, authorized or sent.
//
// It is shared by the create, start and restart paths, so an SCM skill
// re-provisioned through any of them gets the same credentials. Failures
// do not fail the dispatch: they are logged at Warn and the affected
// credentials are left out, so the skill resolves with the default
// credential or none; once ctx has ended those Warns are not written, since
// the failure is then the caller's cancel or deadline. callerName prefixes
// every log message this function writes, at any level; no value is ever
// logged.
func (d *HTTPAgentDispatcher) resolveProvisionCredentials(ctx context.Context, agent *store.Agent, callerName string) map[string]string {
	if agent == nil || agent.ProjectID == "" || d.secretBackend == nil {
		return nil
	}
	var keys []string
	var tokenOnly map[string][]scm.Provider
	var conventionKeys map[string]bool
	if d.skillRefLister != nil {
		keys, tokenOnly, conventionKeys = scmCredentialKeysForSkills(d.skillRefLister(ctx, agent), d.scmMultiProviderEnabled())
	}
	if len(keys) == 0 {
		d.log.Info(callerName+": ProvisionCredentials resolved",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "count", 0)
		return nil
	}
	wanted := make(map[string]bool, len(keys))
	for _, k := range keys {
		wanted[k] = true
	}

	projectSecrets, listErr := d.secretBackend.List(ctx, secret.Filter{
		Scope:   secret.ScopeProject,
		ScopeID: agent.ProjectID,
	})
	if listErr != nil {
		// Logged regardless of debug: without these credentials a private
		// gh:// skill silently resolves with the default credential (or none).
		// Not logged once the request has ended: that failure is the caller's
		// cancel or deadline, not a backend fault.
		if ctx.Err() == nil {
			d.log.Warn(callerName+": failed to list project secrets for ProvisionCredentials",
				"agent_id", agent.ID, "project_id", agent.ProjectID, "error", listErr)
		}
		return nil
	}

	sel := newDeliverySelector(d.authzService, agent, PurposeProvisionCredential)
	var kept []secret.SecretMeta
	var refused []string
	for _, m := range projectSecrets {
		if !isProvisionCredentialSecretType(m.SecretType) || !wanted[m.Name] {
			continue
		}
		allowed, err := sel.authorize(ctx, MaterialKindSecret, MaterialRecordSecret, m.ID, m.Name, store.ScopeProject, agent.ProjectID)
		if err != nil {
			if ctx.Err() == nil {
				d.log.Warn(callerName+": ProvisionCredentials not authorized; none sent",
					"agent_id", agent.ID, "project_id", agent.ProjectID, "error", err)
			}
			return nil
		}
		if allowed {
			kept = append(kept, m)
		} else {
			refused = append(refused, m.Name)
		}
	}
	// Not logged once the request has ended (a cancel, not a refusal).
	if len(refused) > 0 && ctx.Err() == nil {
		// Names only: a refused secret that is set would otherwise look,
		// from the broker's skill error, as if it were missing.
		sort.Strings(refused)
		d.log.Warn(callerName+": ProvisionCredentials not authorized for delivery to the agent; not sent",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "secrets", refused)
	}
	if len(kept) == 0 {
		d.log.Info(callerName+": ProvisionCredentials resolved",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "count", 0)
		return nil
	}

	values, fetchErr := d.secretBackend.FetchValues(ctx, kept)
	if fetchErr != nil {
		if ctx.Err() == nil {
			d.log.Warn(callerName+": failed to fetch project secrets for ProvisionCredentials",
				"agent_id", agent.ID, "project_id", agent.ProjectID, "error", fetchErr)
		}
		return nil
	}

	creds := make(map[string]string, len(kept))
	// interrupted counts secrets not fetched because ctx was cancelled or
	// timed out. Those are reported once below rather than once per secret.
	interrupted := 0
	// interruptCause is the first per-item context error, reported when ctx
	// itself has not ended.
	var interruptCause error
	for _, m := range kept {
		r, ok := values[m.ID]
		if !ok {
			if ctx.Err() != nil {
				interrupted++
				continue
			}
			// FetchValues returns every requested ID; a backend that does
			// not still gets the secret reported, by name only.
			d.log.Warn(callerName+": failed to get project secret for ProvisionCredentials",
				"agent_id", agent.ID, "project_id", agent.ProjectID, "secret", m.Name, "error", "no result returned")
			continue
		}
		if r.Err != nil {
			if ctx.Err() != nil || errors.Is(r.Err, context.Canceled) || errors.Is(r.Err, context.DeadlineExceeded) {
				interrupted++
				if interruptCause == nil {
					interruptCause = r.Err
				}
				continue
			}
			// Secret name and project only; never the value.
			d.log.Warn(callerName+": failed to get project secret for ProvisionCredentials",
				"agent_id", agent.ID, "project_id", agent.ProjectID, "secret", m.Name, "error", r.Err)
			continue
		}
		if r.Value == "" {
			continue
		}
		if providers, isTokenOnly := tokenOnly[m.Name]; isTokenOnly {
			allowed := false
			for _, p := range providers {
				if scmauth.TokenParamAllowed(p, m.Name, r.Value) {
					allowed = true
					break
				}
			}
			if !allowed {
				// Secret name only; never the value or any part of it.
				if conventionKeys[m.Name] {
					d.log.Warn(callerName+": ProvisionCredentials ?token= use refused for foreign provider; delivered only for its own provider's convention ref",
						"agent_id", agent.ID, "project_id", agent.ProjectID, "secret", m.Name)
				} else {
					if len(providers) == 1 && providers[0] == scm.GitHub {
						d.log.Warn(callerName+": ProvisionCredentials ?token= secret is not a GitHub token; not sent",
							"agent_id", agent.ID, "project_id", agent.ProjectID, "secret", m.Name)
					} else {
						d.log.Warn(callerName+": ProvisionCredentials ?token= secret does not match provider token shape or prefix; not sent",
							"agent_id", agent.ID, "project_id", agent.ProjectID, "secret", m.Name)
					}
					continue
				}
			}
		}
		creds[m.Name] = r.Value
	}
	if interrupted > 0 {
		cause := ctx.Err()
		if cause == nil {
			cause = interruptCause
		}
		d.log.Warn(callerName+": ProvisionCredentials fetch stopped early; some project secrets were not fetched",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "not_fetched", interrupted, "error", cause)
	}
	d.log.Info(callerName+": ProvisionCredentials resolved",
		"agent_id", agent.ID, "project_id", agent.ProjectID, "count", len(creds))
	if len(creds) == 0 {
		return nil
	}
	return creds
}

// scmSkillProvidersForRefs returns the sorted, deduplicated non-GitHub SCM
// provider names (e.g. "gitlab", "azuredevops", "bitbucket") required by refs.
func scmSkillProvidersForRefs(refs []api.SkillReference) []string {
	var providers []string
	for _, ref := range refs {
		if _, err := agent.ParseGitHubSkillURI(ref.URI); err == nil {
			continue
		}
		scmRef, err := agent.ParseSCMSkillURI(ref.URI)
		if err != nil || scmRef.Provider == "" {
			continue
		}
		p := string(scmRef.Provider)
		if !slices.Contains(providers, p) {
			providers = append(providers, p)
		}
	}
	slices.Sort(providers)
	return providers
}

// scmSkillProviderPrecheck refuses dispatch when scm.multi_provider is active,
// the agent's merged skill references include a gl://, ado://, or bb:// (or
// provider web URL) ref, and the target runtime broker does not advertise that
// provider in Capabilities.SCMSkillProviders (ptone/scion#1421).
func (d *HTTPAgentDispatcher) scmSkillProviderPrecheck(ctx context.Context, agent *store.Agent) error {
	if !d.scmMultiProviderEnabled() {
		return nil
	}
	if d.skillRefLister == nil || d.store == nil || agent == nil || agent.RuntimeBrokerID == "" {
		return nil
	}
	required := scmSkillProvidersForRefs(d.skillRefLister(ctx, agent))
	if len(required) == 0 {
		return nil
	}
	broker, err := d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("resolve runtime broker %s for SCM skill provider check: %w (%w)", agent.RuntimeBrokerID, err, errStartRequestNotSent)
	}
	var supported []string
	if broker != nil && broker.Capabilities != nil {
		supported = broker.Capabilities.SCMSkillProviders
	}
	var missing []string
	for _, p := range required {
		if !slices.Contains(supported, p) {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	d.log.Warn("Dispatch refused: runtime broker lacks required SCMSkillProviders capability",
		"agent_id", agent.ID,
		"broker_id", agent.RuntimeBrokerID,
		"missing_providers", missing,
		"code", api.LaunchCodeSkillSchemeUnsupportedByBroker)
	return &RuntimeTargetRefusal{
		Code:    api.LaunchCodeSkillSchemeUnsupportedByBroker,
		Status:  http.StatusPreconditionFailed,
		Message: fmt.Sprintf("the runtime broker does not support the skill provider; upgrade the broker (missing: %s)", strings.Join(missing, ", ")),
		Details: map[string]interface{}{
			"brokerId":         agent.RuntimeBrokerID,
			"capability":       "scmSkillProviders",
			"missingProviders": missing,
		},
	}
}
