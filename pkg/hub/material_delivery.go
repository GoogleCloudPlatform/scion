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

// Launch material selection (ptone/scion#2129).
//
// The start and restart paths (buildStartEnv) select the stored env vars and
// secrets an agent receives through a deliverySelector. Every project-, hub-
// and broker-scope item is authorized, one by one, by
// Decide(secret.deliver | env_var.deliver, ActionDeliver) under the internal
// delivery credential (hubDeliveryIdentity) bound to the agent, before any
// secret value is read:
//
//  1. enumerate: env var rows from the store, secret metadata from the
//     secret backend's List (no values);
//  2. mint: the delivery credential is built from the stored agent the
//     first time an item needs authorizing (newHubDeliveryIdentity); a
//     failure fails the whole start;
//  3. authorize: each associated item through Decide; a denied item is
//     not delivered and does not mask a lower-scope item for the same key
//     or target (precedence runs after authorization). An agent whose
//     delegation chain fails the admission walk only because of legacy
//     provenance is admitted by the legacy fallback, with a rate-limited
//     Warn per item (authz_material_delivery_legacy.go);
//  4. fetch: secret values only for authorized items, by recorded metadata
//     (FetchValues), so no value is read before the credential is minted
//     and the item admitted;
//  5. precedence: runtime_broker < hub < project < user, as before.
//
// User-scope rows and progeny rows are not authorized under the delivery
// credential. They get the start-time checks resolveSecrets applies
// (startSecretResolveOpts): the owner path's user-scope check and the
// agent's own progeny decision.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// errDeliveryAuthzUnavailable is returned when an associated item needs
// authorizing and the dispatcher has no authorization service. The start
// fails closed.
var errDeliveryAuthzUnavailable = errors.New("material delivery: authorization service not available")

// deliverySelector authorizes launch material for one agent and one
// purpose under the delivery credential. It is created per start or
// restart and never reused, so every selection re-reads the agent, the
// material records and the delegation chain.
type deliverySelector struct {
	authz   *AuthzService
	agent   *store.Agent
	purpose MaterialPurpose
	// ident is minted on the first authorize call (mint).
	ident *hubDeliveryIdentity
	// denied counts items Decide refused (the per-start Warn summary).
	denied int
}

// logger is the authorization service's logger, or the default logger.
func (s *deliverySelector) logger() *slog.Logger {
	if s.authz != nil && s.authz.Logger() != nil {
		return s.authz.Logger()
	}
	return slog.Default()
}

func newDeliverySelector(authz *AuthzService, agent *store.Agent, purpose MaterialPurpose) *deliverySelector {
	return &deliverySelector{authz: authz, agent: agent, purpose: purpose}
}

// mint builds the delivery credential from the stored agent, once, with an
// admission memo so the items of this selection share one admission walk
// per permission. It fails when there is no authorization service, when
// the stored agent is missing, deleted or has no project, or when the
// stored agent's project differs from the copy being started.
func (s *deliverySelector) mint(ctx context.Context) error {
	if s.ident != nil {
		return nil
	}
	if s.authz == nil {
		return errDeliveryAuthzUnavailable
	}
	if s.agent == nil || s.agent.ID == "" {
		return errors.New("material delivery: no target agent")
	}
	h, err := s.authz.NewLaunchDeliveryIdentity(ctx, s.agent.ID, legacyDeliveryFallbackPurpose(s.purpose))
	if err != nil {
		return fmt.Errorf("material delivery: %w", err)
	}
	if h.ProjectID() != s.agent.ProjectID {
		return fmt.Errorf("material delivery: agent %s project changed", s.agent.ID)
	}
	s.ident = h
	return nil
}

// deliveryDecisionTimeout bounds one start or restart delivery decision,
// which runs on a context detached from the request's cancellation
// (deliverySelector.decisionContext).
const deliveryDecisionTimeout = 30 * time.Second

// decisionContext returns the context one delivery decision of s runs on,
// and its cancel.
//
// For a start or restart (PurposeDispatch, PurposeRestart) it is ctx
// detached from cancellation (context.WithoutCancel keeps ctx's values)
// with its own bound, deliveryDecisionTimeout. A start or restart selects
// and delivers its launch material even when the request that began it
// has ended (only the Warns go quiet), so its authorization decisions must
// run in full on complete store reads rather than stop at the request's
// end: the credential is minted and every check is evaluated on its merits,
// a revoked, suspended or constraint-excluded principal is still refused,
// and a store fault, or the bound running out, still fails closed with its
// WARN. Nothing is skipped or defaulted to allow. The request-end refusal
// of ptone/scion#6012 stays for every request-scoped check, including the
// availability probe, which keeps ctx.
func (s *deliverySelector) decisionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.purpose != PurposeDispatch && s.purpose != PurposeRestart {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), deliveryDecisionTimeout)
}

// authorize decides one associated item. It returns an error only when the
// credential cannot be minted; a denial is (false, nil). The credential and
// the decision use s.decisionContext(ctx); whether the request has ended
// (the quiet Warns below) is read from ctx itself.
func (s *deliverySelector) authorize(ctx context.Context, kind MaterialKind, record MaterialRecordKind, id, key, scope, scopeID string) (bool, error) {
	grant, ok := grantForDeliveryScope(scope)
	if !ok {
		return false, nil
	}
	dctx, cancel := s.decisionContext(ctx)
	defer cancel()
	if err := s.mint(dctx); err != nil {
		return false, err
	}
	res := materialDeliveryResource(kind, record, id, key, scope, scopeID, s.agent.ID, grant, s.purpose)
	d := s.authz.Decide(dctx, deliveryAuthzRequest(s.ident, kind, res))
	if !d.Allowed {
		s.denied++
		// A launch item the delivery decision refuses is withheld from the
		// start or restart (the start itself goes ahead). Say so at Warn,
		// with the item's name, scope and the deny cause, never its value, so
		// an operator can see why an agent came up without it. The create-time
		// availability probe decides nothing for delivery and stays quiet.
		// Not logged once the request has ended: a decision under a
		// cancelled or expired ctx is the caller's cancel, not a refusal
		// worth an operator's attention.
		if (s.purpose == PurposeDispatch || s.purpose == PurposeRestart) && ctx.Err() == nil {
			s.logger().WarnContext(ctx, "launch material withheld: not authorized for delivery",
				"agent_id", s.agent.ID, "purpose", string(s.purpose), "kind", string(kind),
				"key", key, "scope", scope, "scope_id", scopeID,
				"deny_cause", string(d.DenyCause), "reason", d.Reason)
		}
	}
	if d.Allowed {
		s.warnLegacyFallback(ctx, kind, key, scope, scopeID)
	}
	return d.Allowed, nil
}

// warnLegacyFallback logs, at Warn and rate-limited per agent, cohort and
// item (AuthzService.legacyDeliveryLog), an item delivered only through the legacy
// fallback (authz_material_delivery_legacy.go): names and cohort, never a value.
// The admission memo holds the outcome step 10 used for this permission.
// The availability probe delivers nothing and stays quiet. Once the request
// has ended nothing is logged and the rate-limit slot is not used, so a
// later live delivery of the item is still logged.
func (s *deliverySelector) warnLegacyFallback(ctx context.Context, kind MaterialKind, key, scope, scopeID string) {
	if s.purpose == PurposeAvailabilityProbe || s.ident == nil || ctx.Err() != nil {
		return
	}
	o, ok := s.ident.AdmissionOutcome(deliverPermissionForKind(kind))
	if !ok || !o.OK() || o.LegacyCohort() == "" {
		return
	}
	dedupKey := s.agent.ID + "\x00" + o.LegacyCohort() + "\x00" + string(kind) + "\x00" + scope + "\x00" + scopeID + "\x00" + key
	if !s.authz.LegacyDeliveryLogFirst(dedupKey, time.Now()) {
		return
	}
	s.logger().WarnContext(ctx, "launch material delivered through the legacy fallback",
		"agent_id", s.agent.ID, "purpose", string(s.purpose), "cohort", o.LegacyCohort(),
		"exception", "legacy",
		"kind", string(kind), "key", key, "scope", scope, "scope_id", scopeID,
		"reason", o.Reason())
}

// deliveryAuthzRequest is the Decide request for one launch item. Explain
// is never set: the hub_delivery step-10 trace names delegation edge,
// delegator and root user IDs, and no launch caller needs or returns it.
// The decision's reason is not returned to any caller either (see
// deliverySelector's callers).
func deliveryAuthzRequest(h *hubDeliveryIdentity, kind MaterialKind, res Resource) AuthzRequest {
	return AuthzRequest{
		Principal:  principalContextForIdentity(h),
		Credential: credentialContextForIdentity(h),
		Resource:   res,
		Action:     ActionDeliver,
		Permission: deliverPermissionForKind(kind),
	}
}

// envVarDeliveryKind is the material kind of a stored env var row: a legacy
// row flagged secret is a secret, any other row a plain env var.
func envVarDeliveryKind(v store.EnvVar) MaterialKind {
	if v.Secret {
		return MaterialKindSecret
	}
	return MaterialKindEnvVar
}

// gatheredEnvPick is the as_needed env row selectDeliveryEnvWith keeps for
// one canonical key: the highest scope wins, and within a scope a row stored
// under the canonical name wins over one stored under an alternative name.
type gatheredEnvPick struct {
	value     string
	scopeIdx  int
	canonical bool
}

// selectDeliveryEnvWith is resolveEnvFromStorage for the start and restart
// paths, with every project-, hub- and broker-scope row authorized under
// the delivery credential before it is used. The scopes, their order, the
// as_needed and reserved-target skips, the progeny pass and the error
// contract are resolveEnvFromStorage's; TZ rows, which buildStartEnv
// discards, are skipped. A credential that cannot be minted is an error,
// like a store read error. The owner's user-scope rows not shared with
// progeny are held to the owner material chain rule, as there.
//
// credNames are the credential env names for an agent without credentials
// (launchesWithoutCredentials; read once by the caller with
// noAuthCredentialEnvNames), and nil for an agent with credentials. For an
// agent without credentials a setting noAuthKeepsStoredEnv withholds is
// skipped before it is authorized or decided. Such an agent with nil
// credNames is an error: the selection never runs without the rule.
//
// For an agent with credentials, selectDeliveryEnvWith also admits the
// as_needed rows stored under a name gathered records (reprovisionGatheredEnv).
// Such a row is authorized exactly like an always row, is returned under its
// canonical key, is never plain, and fills only a key no other row (progeny
// included) set. A nil gathered admits no as_needed row.
func (d *HTTPAgentDispatcher) selectDeliveryEnvWith(ctx context.Context, sel *deliverySelector, agent *store.Agent, credNames credentialEnvNames, gathered *reprovisionGatheredEnv) (map[string]string, map[string]bool, error) {
	env, plain, _, err := d.selectDeliveryEnvForStart(ctx, sel, agent, credNames, gathered, false)
	return env, plain, err
}

// selectDeliveryEnvForStart is selectDeliveryEnvWith that, when
// collectAvailable is true (and credNames == nil), also returns the authorized
// key names of all as_needed env vars the agent may receive in pass 2
// (ptone/scion#6101).
func (d *HTTPAgentDispatcher) selectDeliveryEnvForStart(ctx context.Context, sel *deliverySelector, agent *store.Agent, credNames credentialEnvNames, gathered *reprovisionGatheredEnv, collectAvailable bool) (map[string]string, map[string]bool, []string, error) {
	if launchesWithoutCredentials(agent) && credNames == nil {
		return nil, nil, nil, errors.New("material delivery: credential names not read for an agent without credentials")
	}
	result := make(map[string]string)
	plain := make(map[string]bool)
	if agent == nil {
		return result, plain, nil, nil
	}

	// The owner material chain rule for the owner's rows not shared with
	// progeny (authz_owner_material_chain.go). Its chain lookups, and the
	// dispatch memo they fill, run on the selection's decision context
	// (sel.decisionContext), as authorize's decisions do: for a start or
	// restart they complete after the request has ended, and a lookup
	// fault still withholds the row. The counts are reported on ctx.
	gctx, gcancel := sel.decisionContext(ctx)
	defer gcancel()
	gate := d.newOwnerMaterialGate(agent)
	defer gate.flush(ctx, ownerMaterialSiteLaunchEnv)
	picks := make(map[string]gatheredEnvPick)
	var availableAsNeeded map[string]struct{}
	for scopeIdx, filter := range d.envScopesForDispatch(ctx, agent) {
		vars, err := d.store.ListEnvVars(ctx, filter)
		if err != nil {
			return nil, nil, nil, &envStorageReadError{Scope: filter.Scope, Err: err}
		}
		for _, v := range vars {
			asNeededKey := ""
			isAsNeeded := v.InjectionMode == store.InjectionModeAsNeeded
			if isAsNeeded {
				if credNames != nil {
					continue
				}
				if secret.IsReservedEnvTarget(v.Key) || v.Key == agentTZEnvKey {
					continue
				}
				installationOnly := usesInstallationGitHubToken(agent)
				if installationOnly && isBlockedInstallationGitHubEnvKey(v.Key) {
					continue
				}
				canonical, ok := gathered.canonicalKey(v.Key)
				if ok && !secret.IsReservedEnvTarget(canonical) && canonical != agentTZEnvKey && (!installationOnly || !isBlockedInstallationGitHubEnvKey(canonical)) {
					asNeededKey = canonical
				} else if !collectAvailable {
					continue
				}
			}
			if secret.IsReservedEnvTarget(v.Key) {
				continue
			}
			// The agent TZ resolver owns TZ: buildStartEnv never takes it
			// from stored env, so a TZ row is neither authorized nor
			// returned.
			if v.Key == agentTZEnvKey {
				continue
			}
			// Withheld for an agent without credentials before it is
			// authorized or decided, so no decision is spent on it.
			if credNames != nil && !noAuthKeepsStoredEnv(v.Key, v.Secret, noAuthStoredScopeAllowed(filter.Scope), credNames) {
				continue
			}
			if filter.Scope == store.ScopeUser {
				if !gate.allowEnvRow(gctx, filter, v) {
					continue
				}
			} else {
				allowed, err := sel.authorize(ctx, envVarDeliveryKind(v), MaterialRecordEnvVar, v.ID, v.Key, filter.Scope, filter.ScopeID)
				if err != nil {
					return nil, nil, nil, err
				}
				if !allowed {
					continue
				}
			}
			if isAsNeeded {
				if collectAvailable {
					if availableAsNeeded == nil {
						availableAsNeeded = make(map[string]struct{})
					}
					availableAsNeeded[v.Key] = struct{}{}
				}
				if asNeededKey != "" {
					isCanonical := v.Key == asNeededKey
					if p, ok := picks[asNeededKey]; !ok || scopeIdx > p.scopeIdx || (scopeIdx == p.scopeIdx && isCanonical && !p.canonical) {
						picks[asNeededKey] = gatheredEnvPick{value: v.Value, scopeIdx: scopeIdx, canonical: isCanonical}
					}
				}
				continue
			}
			result[v.Key] = v.Value
			plain[v.Key] = !v.Secret
		}
	}

	// Progeny env vars: unchanged from resolveEnvFromStorage.
	// Shell execution containers receive no progeny env vars (ptone/scion#8817 H2).
	if len(agent.Ancestry) > 1 && !isShellAgent(agent) {
		progenyVars, err := d.store.ListProgenyEnvVars(ctx, agent.Ancestry)
		if err != nil {
			return nil, nil, nil, &envStorageReadError{Scope: envSourceProgeny, Err: err}
		}
		for _, v := range progenyVars {
			if secret.IsReservedEnvTarget(v.Key) || v.Key == agentTZEnvKey {
				continue
			}
			if credNames != nil && !noAuthKeepsStoredEnv(v.Key, v.Secret, noAuthStoredScopeAllowed(envSourceProgeny), credNames) {
				continue
			}
			if _, exists := result[v.Key]; exists {
				continue
			}
			result[v.Key] = v.Value
			plain[v.Key] = !v.Secret
		}
	}

	// The admitted as_needed rows fill only keys nothing above set.
	for key, p := range picks {
		if _, exists := result[key]; exists {
			continue
		}
		result[key] = p.value
		plain[key] = false
	}
	var avail []string
	if len(availableAsNeeded) > 0 {
		avail = make([]string, 0, len(availableAsNeeded))
		for k := range availableAsNeeded {
			avail = append(avail, k)
		}
		sort.Strings(avail)
	}
	return result, plain, avail, nil
}

// secretDeliveryCandidate is one secret selected for fetch.
type secretDeliveryCandidate struct {
	meta      secret.SecretMeta // as listed; FetchValues matches on it
	scopeRank int               // index in scopes (lowest-to-highest precedence)
	progeny   bool
}

// selectDeliverySecrets is resolveSecrets for the start and restart paths.
// It returns the same list resolveSecrets returned (as_needed environment
// secrets and reserved targets dropped, test-admin scope restriction
// applied), built as follows:
//
//   - broker, hub and project secrets are listed by metadata and each one
//     is authorized under the delivery credential;
//   - owner user-scope secrets are listed by metadata and held to the
//     start-time owner-path check, and progeny secrets to the agent's own
//     progeny decision, both from startSecretResolveOpts, as resolveSecrets
//     applies them;
//   - values are fetched only for the kept secrets, by recorded metadata,
//     after every authorization, and not for a scope the test-admin
//     restriction withholds. An item whose record is gone since it was
//     listed (store.ErrNotFound), whose Secret Manager read fails
//     (secret.ErrValueAccess), or for which the backend returned no
//     result, is skipped, as Resolve skips it, and returned in skipped
//     (classes not_found, access and missing) so the caller can warn
//     that the agent goes without it. An item the test-admin restriction
//     withholds or the delivery decision refuses is never in skipped:
//     that is policy, not a read failure. Any other
//     fetch failure fails the selection, as it fails Resolve: stored
//     values that cannot be decrypted are reported together as one
//     *secret.ResolveDecryptError (errors.Is secret.ErrResolveDecrypt),
//     so no agent starts with an apparently complete but partial set and
//     no lower-scope item stands in for the failed one;
//   - each delivered secret's Ref is the external reference the backend
//     read its value from (FetchResult.Ref), in the form Resolve reported:
//     for Secret Manager, the projects/<p>/secrets/<name> resource path
//     brokers mount, including the computed name for a record with no
//     stored ref;
//   - precedence: a higher scope's secret replaces a lower scope's secret
//     of the same name, a progeny secret fills only names no scope set,
//     then the highest scope wins per type and target.
//
// A list error, a credential that cannot be minted or a fetch failure other
// than the ones skipped above is an error; skipped is then nil.
//
// For an agent without credentials (launchesWithoutCredentials) only the git
// token candidates are selected (noAuthKeepsSecretCandidate: GITHUB_TOKEN in
// the project scope and the owner's user scope), before any authorization,
// and no progeny secret; each candidate still passes the same authorization,
// owner-path check, test-admin restriction and fetch, and is skipped and
// reported the same way. The result is then the delivered candidates, each
// with its scope as Source, with no precedence applied between them: the
// caller picks one (pickNoAuthGitTokenFrom) and sends none of them as
// resolved secrets.
func (d *HTTPAgentDispatcher) selectDeliverySecrets(ctx context.Context, sel *deliverySelector, agent *store.Agent) ([]ResolvedSecret, []skippedSecret, error) {
	result, _, skipped, err := d.selectDeliverySecretsWith(ctx, sel, agent, nil)
	return result, skipped, err
}

// selectDeliverySecretsWith is selectDeliverySecrets that also returns, in
// asNeededEnv, the as_needed environment secrets whose target is a name
// gathered records (reprovisionGatheredEnv), keyed by canonical key. They go
// through the same listing, authorization, fetch and precedence as every
// other secret; selectDeliverySecrets drops them at the end. As the gather's
// second pass does, they are env values, not entries of the returned list.
// A secret stored under the canonical name wins over one stored under an
// alternative name. A nil gathered returns no asNeededEnv.
func (d *HTTPAgentDispatcher) selectDeliverySecretsWith(ctx context.Context, sel *deliverySelector, agent *store.Agent, gathered *reprovisionGatheredEnv) ([]ResolvedSecret, map[string]string, []skippedSecret, error) {
	secrets, asNeededEnv, _, skipped, err := d.selectDeliverySecretsForStart(ctx, sel, agent, gathered, false)
	return secrets, asNeededEnv, skipped, err
}

// selectDeliverySecretsForStart is selectDeliverySecretsWith that also
// avoids fetching values for unadmitted as_needed environment secrets and,
// when collectAvailable is true (and !noAuth), returns their authorized target
// key names in availableAsNeeded for broker auth auto-detect (ptone/scion#6101).
func (d *HTTPAgentDispatcher) selectDeliverySecretsForStart(ctx context.Context, sel *deliverySelector, agent *store.Agent, gathered *reprovisionGatheredEnv, collectAvailable bool) ([]ResolvedSecret, map[string]string, []string, []skippedSecret, error) {
	if d.secretBackend == nil || agent == nil {
		return nil, nil, nil, nil, nil
	}

	type scopeEntry struct{ scope, scopeID string }
	scopes := make([]scopeEntry, 0, 5)
	if isShellAgent(agent) {
		// Shell execution containers receive only the owning user's user-scope
		// secrets, never broker, hub, project, agent, or progeny secrets (ptone/scion#8817 H2).
		if agent.OwnerID != "" {
			scopes = append(scopes, scopeEntry{store.ScopeUser, agent.OwnerID})
		}
	} else {
		if agent.RuntimeBrokerID != "" {
			scopes = append(scopes, scopeEntry{store.ScopeRuntimeBroker, agent.RuntimeBrokerID})
		}
		scopes = append(scopes, scopeEntry{store.ScopeHub, d.secretBackend.HubID()})
		if agent.ProjectID != "" {
			scopes = append(scopes, scopeEntry{store.ScopeProject, agent.ProjectID})
		}
		if agent.OwnerID != "" {
			scopes = append(scopes, scopeEntry{store.ScopeUser, agent.OwnerID})
		}
		if d.agentSecretsEnabled() && agent.ID != "" {
			scopes = append(scopes, scopeEntry{store.ScopeAgent, agent.ID})
		}
	}

	// The test-admin scope restriction, evaluated once: the start-time
	// checks' keep decision and the withholding below use this one result.
	ta := d.testAdminScopesFor(ctx, agent)
	restricted, allowedScopes, testAdminRoot := ta.restricted, ta.allowed, ta.root
	withheld := func(scope string) bool { return restricted && !allowedScopes[scope] }

	// The start-time owner-path and progeny checks resolveSecrets applies
	// through the backend's Resolve. Nil without an authorization service.
	// They run on the selection's decision context (sel.decisionContext),
	// as authorize's decisions do: the owner material chain lookups, the
	// dispatch memo they fill, the parent ceiling and the progeny decision
	// complete after the request of a start or restart has ended, and a
	// fault still withholds the secret. The counts are reported on ctx.
	gctx, gcancel := sel.decisionContext(ctx)
	defer gcancel()
	startOpts, gate := d.startSecretResolveOpts(gctx, agent, &ta)
	defer gate.flush(ctx, ownerMaterialSiteLaunchSecrets)
	noAuth := launchesWithoutCredentials(agent)

	var kept []secretDeliveryCandidate
	// shadowed records the highest scope rank at which a non-deliverable,
	// non-internal secret (such as on_demand or an unknown type) occupies a
	// key name. That row is never fetched or delivered, and it shadows any
	// lower-precedence scope row matching by name or effective env target and
	// blocks progeny fill. Internal rows and hub rows excluded by
	// HubSecretDeliverable do not shadow (matching HubSecretDeliverable's
	// contract).
	var shadowed secret.ShadowedKeys
	for scopeRank, sc := range scopes {
		metas, err := d.secretBackend.List(ctx, secret.Filter{Scope: sc.scope, ScopeID: sc.scopeID})
		if err != nil {
			return nil, nil, nil, nil, err
		}
		for _, m := range metas {
			if m.SecretType == store.SecretTypeInternal {
				continue
			}
			// The same hub-scope rule as the backends' Resolve, applied
			// before authorization and before any value is read, so an
			// excluded hub row never shadows a broker-scope row.
			if sc.scope == store.ScopeHub {
				m.Scope = store.ScopeHub
				if !secret.HubSecretDeliverable(m) {
					continue
				}
			}
			// Hosted-mode reserved non-hub secrets (name scion-telemetry-gcp-credentials
			// of any type, or file secrets targeting .scion/telemetry-gcp-credentials.json)
			// must be dropped BEFORE non-deliverable shadow recording and merging so an
			// existing non-hub row (including on_demand) can neither displace nor shadow
			// the hub-scoped telemetry credential.
			if d.hostedMode && secret.IsReservedNonHubSecret(sc.scope, m.Name, m.SecretType, m.Target) {
				if !noAuth && !withheld(sc.scope) {
					warn := true
					if sc.scope == store.ScopeUser {
						if startOpts != nil && startOpts.UserScopeCheck != nil && !startOpts.UserScopeCheck(m) {
							warn = false
						}
					} else {
						allowed, err := sel.authorize(ctx, MaterialKindSecret, MaterialRecordSecret, m.ID, m.Name, sc.scope, sc.scopeID)
						if err != nil {
							return nil, nil, nil, nil, err
						}
						if !allowed {
							warn = false
						}
					}
					if warn {
						d.warnReservedTelemetryCredentialSecret(ctx, agent, m.Name, sc.scope)
					}
				}
				continue
			}
			// Record non-deliverable, non-internal rows (e.g. on_demand) in
			// shadowed before the NoAuth candidate filter so an agent-scope
			// on_demand GITHUB_TOKEN shadows lower-scope tokens on both start
			// and create without reading any value.
			if !secret.DeliverableType(m.SecretType) {
				shadowed.Record(m.Name, scopeRank)
				continue
			}
			// An agent without credentials: only the git token candidates
			// are considered, in every scope including the owner's.
			if noAuth && !noAuthKeepsSecretCandidate(sc.scope, m.Name) {
				continue
			}
			if sc.scope != store.ScopeUser {
				allowed, err := sel.authorize(ctx, MaterialKindSecret, MaterialRecordSecret, m.ID, m.Name, sc.scope, sc.scopeID)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				if !allowed {
					continue
				}
			} else if startOpts != nil && startOpts.UserScopeCheck != nil && !startOpts.UserScopeCheck(m) {
				// Skipped before any value is read, so a lower-scope
				// row with the same name stays in effect.
				continue
			}
			kept = append(kept, secretDeliveryCandidate{meta: m, scopeRank: scopeRank})
		}
	}

	// Progeny secrets: the agent's own progeny decision, as resolveSecrets.
	// startSecretResolveOpts sets AuthzCheck only for an agent with more
	// than one ancestry entry.
	if !noAuth && !isShellAgent(agent) && startOpts != nil && startOpts.AuthzCheck != nil {
		progeny, err := d.store.ListProgenySecrets(ctx, agent.Ancestry)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		check := startOpts.AuthzCheck
		for i := range progeny {
			m := *secretMetaFromStore(&progeny[i])
			if !secret.DeliverableType(m.SecretType) {
				continue
			}
			if shadowed.ShadowsProgeny(m) {
				continue
			}
			if !check(m) {
				continue
			}
			if d.hostedMode && secret.IsReservedNonHubSecret(m.Scope, m.Name, m.SecretType, m.Target) {
				if !withheld(m.Scope) {
					d.warnReservedTelemetryCredentialSecret(ctx, agent, m.Name, m.Scope)
				}
				continue
			}
			kept = append(kept, secretDeliveryCandidate{meta: m, progeny: true})
		}
	}

	// Drop any lower-precedence scope candidate shadowed by a higher-precedence
	// non-deliverable row before FetchValues so its value is never read.
	if len(shadowed) > 0 && len(kept) > 0 {
		filtered := kept[:0]
		for _, c := range kept {
			if !c.progeny && shadowed.ShadowsScope(c.meta, c.scopeRank) {
				continue
			}
			filtered = append(filtered, c)
		}
		kept = filtered
	}

	// Not logged once the request has ended (see authorize).
	if sel.denied > 0 && ctx.Err() == nil {
		d.log.WarnContext(ctx, "launch material withheld: items not authorized for delivery", "agent_id", agent.ID, "purpose", string(sel.purpose), "count", sel.denied)
	}
	if len(kept) == 0 {
		return nil, nil, nil, nil, nil
	}

	// Skip fetching values for unadmitted as_needed environment secrets:
	// their values are never delivered unless gathered names their target,
	// while keeping them in precedence/shadowing and availableAsNeededKeys.
	installationOnly := usesInstallationGitHubToken(agent)
	isUnadmittedAsNeededEnvSecret := func(m secret.SecretMeta) bool {
		if m.InjectionMode != store.InjectionModeAsNeeded {
			return false
		}
		if m.SecretType != store.SecretTypeEnvironment && m.SecretType != "" {
			return false
		}
		target := m.Target
		if target == "" {
			target = m.Name
		}
		if installationOnly && isBlockedInstallationGitHubSecret(m.SecretType, m.Name, target) {
			return true
		}
		_, admitted := gathered.canonicalKey(target)
		return !admitted
	}

	// The test-admin scope restriction was decided before the fetch, so no
	// value is read for a scope it withholds. A withheld item is still
	// placed in precedence below, without a value: as when it was fetched
	// and dropped afterwards, it outranks a lower-scope item of the same
	// name or target, and the restriction then drops it. The one
	// difference is fail-closed: a withheld item whose value could not
	// have been read still outranks that lower-scope item.
	metas := make([]secret.SecretMeta, 0, len(kept))
	for _, c := range kept {
		if withheld(c.meta.Scope) {
			continue
		}
		if !noAuth && isUnadmittedAsNeededEnvSecret(c.meta) {
			continue
		}
		metas = append(metas, c.meta)
	}
	var values map[string]secret.FetchResult
	if len(metas) > 0 {
		var err error
		values, err = d.secretBackend.FetchValues(ctx, metas)
		if err != nil {
			return nil, nil, nil, nil, err
		}
	}

	merged := make(map[string]secret.SecretWithValue)
	var skipped []skippedSecret
	var decryptFailures []secret.ResolveFailure
	var tokenCandidates []ResolvedSecret
	for _, c := range kept {
		// A progeny secret fills only names no scope set (kept lists every
		// scope secret before any progeny secret). It is checked before its
		// fetch result, as Resolve skips it before reading its value.
		if c.progeny {
			if _, exists := merged[c.meta.Name]; exists {
				continue
			}
		}
		sv := secret.SecretWithValue{SecretMeta: c.meta}
		if !withheld(c.meta.Scope) && (noAuth || !isUnadmittedAsNeededEnvSecret(c.meta)) {
			r, ok := values[c.meta.ID]
			if class := deliverySkipClass(r, ok); class != "" {
				skipped = append(skipped, skippedSecret{Name: c.meta.Name, Scope: c.meta.Scope, Class: class})
				continue
			}
			if r.Err != nil {
				var rde *secret.ResolveDecryptError
				if errors.As(r.Err, &rde) {
					decryptFailures = append(decryptFailures, rde.Failures...)
					continue
				}
				return nil, nil, nil, nil, fmt.Errorf("fetching secret %s (%s scope): %w", c.meta.Name, c.meta.Scope, r.Err)
			}
			sv.Value = r.Value
			// The backend's external reference for the value it read, in
			// the form Resolve reported (for Secret Manager, the resource
			// path brokers mount, never the stored "gcpsm:" form).
			sv.SecretRef = r.Ref
		}
		if noAuth {
			// A withheld (test-admin) candidate has no value and is not
			// delivered; the next candidate stands in for it.
			if sv.Value != "" {
				tokenCandidates = append(tokenCandidates, ResolvedSecret{
					Name: sv.Name, Type: sv.SecretType, Target: sv.Target,
					Value: sv.Value, Source: sv.Scope, Ref: sv.SecretRef,
				})
			}
			continue
		}
		if sv.SecretType == "" {
			sv.SecretType = store.SecretTypeEnvironment
		}
		if sv.Target == "" {
			sv.Target = sv.Name
		}
		merged[c.meta.Name] = sv
	}
	if len(decryptFailures) > 0 {
		return nil, nil, nil, nil, &secret.ResolveDecryptError{Failures: decryptFailures}
	}
	if noAuth {
		return tokenCandidates, nil, nil, skipped, nil
	}
	names := make([]string, 0, len(merged))
	for n := range merged {
		names = append(names, n)
	}
	sort.Strings(names)
	resolved := make([]secret.SecretWithValue, 0, len(merged))
	for _, n := range names {
		resolved = append(resolved, merged[n])
	}
	resolved = secret.DeduplicateByTarget(resolved)
	resolved = d.applyTestAdminSecretScopes(ctx, agent, resolved, restricted, allowedScopes, testAdminRoot)

	result := make([]ResolvedSecret, 0, len(resolved))
	var asNeededEnv map[string]string
	var availableAsNeeded map[string]struct{}
	asNeededCanonical := make(map[string]bool)
	for _, sv := range resolved {
		// applyTestAdminSecretScopes has dropped every withheld item; this
		// keeps an unfetched one from ever being delivered.
		if withheld(sv.Scope) || !secret.DeliverableType(sv.SecretType) {
			continue
		}
		if (sv.SecretType == store.SecretTypeEnvironment || sv.SecretType == "") && secret.IsReservedEnvTarget(sv.Target) {
			continue
		}
		if sv.InjectionMode == store.InjectionModeAsNeeded && (sv.SecretType == store.SecretTypeEnvironment || sv.SecretType == "") {
			if installationOnly && isBlockedInstallationGitHubSecret(sv.SecretType, sv.Name, sv.Target) {
				continue
			}
			if collectAvailable && sv.Target != "" && sv.Target != agentTZEnvKey {
				if availableAsNeeded == nil {
					availableAsNeeded = make(map[string]struct{})
				}
				availableAsNeeded[sv.Target] = struct{}{}
			}
			// Left for the gather's second pass, unless gathered names it.
			canonical, ok := gathered.canonicalKey(sv.Target)
			if !ok || secret.IsReservedEnvTarget(canonical) || canonical == agentTZEnvKey || (installationOnly && isBlockedInstallationGitHubEnvKey(canonical)) {
				continue
			}
			isCanonical := sv.Target == canonical
			if _, set := asNeededEnv[canonical]; set && (asNeededCanonical[canonical] || !isCanonical) {
				continue
			}
			if asNeededEnv == nil {
				asNeededEnv = make(map[string]string)
			}
			asNeededEnv[canonical] = sv.Value
			asNeededCanonical[canonical] = isCanonical
			continue
		}
		rs := ResolvedSecret{
			Name:   sv.Name,
			Type:   sv.SecretType,
			Target: sv.Target,
			Value:  sv.Value,
			Source: sv.Scope,
			Ref:    sv.SecretRef,
		}
		if sv.SecretType == store.SecretTypeFile {
			rs.UpdatedAt = sv.Updated
			rs.Version = sv.Version
			if sv.AllowAuthRefresh && (sv.Scope == store.ScopeProject || sv.Scope == store.ScopeUser) {
				rs.RefreshWriteback = true
			}
		}
		result = append(result, rs)
	}
	var avail []string
	if len(availableAsNeeded) > 0 {
		avail = make([]string, 0, len(availableAsNeeded))
		for k := range availableAsNeeded {
			avail = append(avail, k)
		}
		sort.Strings(avail)
	}
	return result, asNeededEnv, avail, skipped, nil
}

// deliverySkipClass is the skip class of a fetch result r (ok is false when
// the backend returned none), or "" when the item is not skipped: its value
// was read, or its error fails the selection.
func deliverySkipClass(r secret.FetchResult, ok bool) string {
	switch {
	case !ok:
		return skipClassMissing
	case errors.Is(r.Err, store.ErrNotFound):
		return skipClassNotFound
	case errors.Is(r.Err, secret.ErrValueAccess):
		return skipClassAccess
	}
	return ""
}

// secretMetaFromStore converts a stored secret row to backend metadata,
// field for field as the local backend does.
func secretMetaFromStore(s *store.Secret) *secret.SecretMeta {
	return &secret.SecretMeta{
		ID:               s.ID,
		Name:             s.Key,
		SecretType:       s.SecretType,
		Target:           s.Target,
		Scope:            s.Scope,
		ScopeID:          s.ScopeID,
		Description:      s.Description,
		InjectionMode:    s.InjectionMode,
		SecretRef:        s.SecretRef,
		AllowProgeny:     s.AllowProgeny,
		AllowAuthRefresh: s.AllowAuthRefresh,
		Version:          s.Version,
		Created:          s.Created,
		Updated:          s.Updated,
		CreatedBy:        s.CreatedBy,
		UpdatedBy:        s.UpdatedBy,
	}
}

// probe reports whether a project- or hub-scope record the auth credential
// probe found would be delivered to the agent at start: Decide(*.deliver)
// under the delivery credential, with no value read.
//
// A nil selector is the create-time probe, which runs before the agent row
// and its delegation edge are written, so there is no target to authorize
// against: the record counts by existence (true), and every item is still
// authorized at start before any value is read. A credential that cannot
// be minted for an existing agent is an error.
func (s *deliverySelector) probe(ctx context.Context, kind MaterialKind, record MaterialRecordKind, id, key, scope, scopeID string) (bool, error) {
	if s == nil {
		return true, nil
	}
	return s.authorize(ctx, kind, record, id, key, scope, scopeID)
}

// newProbeDeliverySelector returns the selector the auth credential probe
// uses for agent, or nil when the agent's record does not exist yet (the
// create-time probe). A lookup error other than not-found is returned.
func (s *Server) newProbeDeliverySelector(ctx context.Context, agent *store.Agent) (*deliverySelector, error) {
	if agent == nil || agent.ID == "" || s.store == nil {
		return nil, nil
	}
	stored, err := s.store.GetAgent(ctx, agent.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, nil
	}
	return newDeliverySelector(s.authzService, stored, PurposeAvailabilityProbe), nil
}
