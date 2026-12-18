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
	"errors"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Start-time owner material and the agent's recorded chain.
//
// At create, start and restart the dispatcher reads user-scope material
// (secrets and env vars) keyed on agent.OwnerID. A row the owner shares
// with progeny (AllowProgeny) is held to the user-scope secret parent
// ceiling (startSecretResolveOpts) for secrets, and is unchanged for env
// vars. A row not shared with progeny is the owner's own material: it is
// delivered only along the agent's recorded chain. The rule, per row of
// owner R:
//
//   - the agent's stored ancestry, when it has one, starts at R
//     (Ancestry[0], the provenance root the runtime read is keyed on);
//   - the agent's recorded delegation chain, followed edge by edge in the
//     agent's project, ends at user R.
//
// When either does not hold, the row is withheld from the start (a
// lower-scope row with the same key stays in effect). This is the case of
// an agent whose authority was re-recorded to another user (for example a
// reincarnation by another user): its ancestry still starts at its creator,
// but its chain now ends at the other user, so the creator's own rows stop
// reaching it.
//
// The rule is about who the chain ends at, not what it allows: the chain's
// permission clauses (effect ceilings, held or inactive principals, project
// admission) are not applied to these rows, so a user's own agent at any
// role keeps the user's own rows as before.
//
// An agent whose chain is not recorded is withheld too, with the cohort as
// the reason: its own edge is missing (legacy_no_edge), is the migration
// sentinel (legacy_sentinel_edge), carries no recorded provenance
// (legacy_unadopted_edge), is one of several active edges
// (legacy_ambiguous_edges), or records a principal that does not
// type-check (legacy_inconsistent_principal).
//
// An adopted edge (source system_migration) and an edge recorded from a
// user access token (source uat) are recorded edges: their delegator is
// the user, so the owner's own agent passes. A row's CreatedBy is not
// consulted (rows written before it was recorded have none).
//
// Fail closed: a store error while following the chain, a depth or cycle
// violation, or a hop above the agent's own edge without recorded
// provenance (including several active edges there) withholds every such
// row.
//
// One verdict per dispatch: each dispatch entry point installs a memo
// (withOwnerChainMemo), so every site of one create, start or restart uses
// the same verdict and the chain is followed once.
//
// The read-only reports (the env source labels, the required-key probe,
// the env-gather response, and the TZ shown by the agent view, the edit
// response and the labels: viewAgentTZ) apply the same row decisions
// without counting or logging (ownerChainCheck.allowsRow for env vars,
// allowsSecretRow for secrets, including the owner's secrets shared with
// progeny that start withholds), so they never report a withheld row as
// present. Only delivery sites report.

// newProbeOwnerChainCheck returns the ownerChainCheck the auth credential
// probe uses for agent, or nil when the agent's record does not exist yet
// (the create-time probe, before the agent and its delegation edge are
// stored; nothing is delivered to it, and every start applies the rule once
// stored). A lookup error other than not-found is returned so a store fault
// fails closed instead of looking like a new agent.
func (s *Server) newProbeOwnerChainCheck(ctx context.Context, agent *store.Agent) (*ownerChainCheck, error) {
	if s == nil || s.authzService == nil || agent == nil || agent.ID == "" || s.store == nil {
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
	return newOwnerChainCheck(s.authzService, stored), nil
}

// ownerMaterialChainWarnInterval is the shortest gap between two Warn lines
// for the same agent, site and reason.
const ownerMaterialChainWarnInterval = 10 * time.Minute

// ownerMaterialGate applies the owner material chain rule to the non-shared
// user-scope rows of one start-time site, for one agent, and counts the
// withheld rows by reason; flush reports them. A nil gate allows every row (no authorization service
// is configured).
type ownerMaterialGate struct {
	d     *HTTPAgentDispatcher
	check *ownerChainCheck

	counts map[ownerMaterialCountKey]*ownerMaterialCounts
}

// ownerMaterialCountKey groups counted rows by outcome and reason.
type ownerMaterialCountKey struct{ outcome, reason string }

func (d *HTTPAgentDispatcher) newOwnerMaterialGate(agent *store.Agent) *ownerMaterialGate {
	if d == nil {
		return nil
	}
	check := newOwnerChainCheck(d.authzService, agent)
	if check == nil {
		return nil
	}
	return &ownerMaterialGate{d: d, check: check}
}

// allow reports whether a non-shared user-scope row of rowOwner, of kind
// (ownerMaterialKindSecret or ownerMaterialKindEnvVar), may be delivered.
func (g *ownerMaterialGate) allow(ctx context.Context, kind, rowOwner string) bool {
	if g == nil {
		return true
	}
	o := g.check.Decide(ctx, rowOwner)
	if o.Outcome() != "" {
		g.count(o.Outcome(), o.Reason(), kind)
	}
	return o.Deliver()
}

// withholdShared counts an owner row shared with progeny that start-time
// delivery withholds because the agent's chain is not recorded
// (chain_unrecorded, as the runtime read refuses it), and returns false.
// A nil gate counts nothing and still withholds.
func (g *ownerMaterialGate) withholdShared(kind string) bool {
	if g != nil {
		g.count(ownerRowOutcomeWithheld, ReasonChainUnrecorded, kind)
	}
	return false
}

// allowSharedNoAncestry reports whether an owner row shared with progeny,
// of rowOwner and kind, may be delivered to an agent with no stored
// ancestry (ownerChainCheck.decideShared), and counts a withheld row. A nil
// gate withholds and counts nothing. newOwnerMaterialGate returns nil only
// when newOwnerChainCheck does: no authorization service (start installs no
// owner path then), no owner (no owner path), or an agent without an ID
// (the create-time probe, before the agent is stored). An owned agent with
// no ID and no stored ancestry is unreachable, since every create path
// stores a non-empty ancestry for an owned agent (round 8 notes, item 5).
// So a nil gate here is a fault, and the row fails closed.
func (g *ownerMaterialGate) allowSharedNoAncestry(ctx context.Context, kind, rowOwner string) bool {
	if g == nil {
		return false
	}
	o := g.check.DecideShared(ctx, rowOwner)
	if o.Outcome() != "" {
		g.count(o.Outcome(), o.Reason(), kind)
	}
	return o.Deliver()
}

// count adds one row of kind under outcome and reason.
func (g *ownerMaterialGate) count(outcome, reason, kind string) {
	if g.counts == nil {
		g.counts = make(map[ownerMaterialCountKey]*ownerMaterialCounts)
	}
	k := ownerMaterialCountKey{outcome: outcome, reason: reason}
	if g.counts[k] == nil {
		g.counts[k] = &ownerMaterialCounts{}
	}
	g.counts[k].Add(kind)
}

// allowEnvRow applies the rule to a stored env var row listed under filter:
// a user-scope row not shared with progeny (plain or secret-flagged) must
// pass allow; every other row is not the gate's to decide.
func (g *ownerMaterialGate) allowEnvRow(ctx context.Context, filter store.EnvVarFilter, v store.EnvVar) bool {
	if g == nil || filter.Scope != store.ScopeUser || v.AllowProgeny {
		return true
	}
	return g.allow(ctx, ownerMaterialKindEnvVar, envRowOwner(filter, v))
}

// ownerRowScope is a row's owner: its scope ID, or the scope it was looked
// up in when the row does not carry one.
func ownerRowScope(scopeID, lookedUp string) string {
	if scopeID != "" {
		return scopeID
	}
	return lookedUp
}

// envRowOwner is the owner of a user-scope env var row listed under filter.
func envRowOwner(filter store.EnvVarFilter, v store.EnvVar) string {
	if v.ScopeID != "" {
		return v.ScopeID
	}
	return filter.ScopeID
}

// ownerMaterialWithheldMsg is the Warn message of the owner material chain
// rule, for every withhold reason; the reason field carries the cause.
const ownerMaterialWithheldMsg = "start-time user material withheld by the owner material chain rule"

// flush reports the rows counted since the last flush, for site, and
// resets the counts. Every count is recorded in the metric. The Warn lines
// name the agent, the counts and the reason, never a key or a value: one
// per agent, site and reason.
func (g *ownerMaterialGate) flush(ctx context.Context, site string) {
	if g == nil {
		return
	}
	a := g.d.authzService
	agent := g.check.Agent()
	log := g.d.log
	if log == nil {
		log = slog.Default()
	}
	for k, c := range g.counts {
		a.RecordOwnerMaterialChain(ctx, site, k.outcome, k.reason, c)
		if !g.d.admitOwnerChainWarn(agent.ID+"/"+site, k.outcome+"/"+k.reason) {
			continue
		}
		log.WarnContext(ctx, ownerMaterialWithheldMsg,
			"site", site, "agent_id", agent.ID, "reason", k.reason,
			"secret_count", c.Secrets(), "env_var_count", c.EnvVars())
	}
	g.counts = nil
}

// admitOwnerChainWarn rate limits the owner material chain Warn per key and
// cause. Without a limiter every line is logged.
func (d *HTTPAgentDispatcher) admitOwnerChainWarn(key, cause string) bool {
	if d.ownerChainWarn == nil {
		return true
	}
	record, _ := d.ownerChainWarn.Admit(key, cause)
	return record
}

func newOwnerMaterialChainLimiter() *hookRefusalLimiter {
	return newHookRefusalLimiter(ownerMaterialChainWarnInterval, time.Now)
}

// SetOwnerMaterialChainMetrics installs the owner material chain counter.
func (s *Server) SetOwnerMaterialChainMetrics(m ownerMaterialChainMetrics) {
	if s == nil || s.authzService == nil {
		return
	}
	s.authzService.SetOwnerMaterialChainMetrics(m)
}

// testAdminScopes is one evaluation of testAdminRootScopes for an agent.
// A start-time site computes it once and passes the same value to the
// owner material chain rule's keep decision (startSecretResolveOpts) and to
// the test-admin scope restriction it applies (applyTestAdminSecretScopes,
// or the launch selection's withholding), so the two cannot diverge.
type testAdminScopes struct {
	restricted bool
	allowed    map[string]bool
	root       string
}

// testAdminScopesFor evaluates testAdminRootScopes once for agent.
func (d *HTTPAgentDispatcher) testAdminScopesFor(ctx context.Context, agent *store.Agent) testAdminScopes {
	restricted, allowed, root := d.testAdminRootScopes(ctx, agent)
	return testAdminScopes{restricted: restricted, allowed: allowed, root: root}
}

// withholdsUser reports whether the restriction withholds the user scope.
// A nil value (no restriction applied afterwards) withholds nothing.
func (t *testAdminScopes) withholdsUser() bool {
	return t != nil && t.restricted && !t.allowed[store.ScopeUser]
}

// ownerCloneTokenAllowed applies the start-time user-scope checks
// (startSecretResolveOpts: the parent ceiling for a shared row, the owner
// material chain rule for a row not shared) to the owner's GITHUB_TOKEN row
// before the NoAuth clone-token fallback reads it by name. A missing row,
// or one whose metadata cannot be read, is not read either way: the read
// that follows would find nothing usable, and refusing on a fault is fail
// closed. Without an authorization service the row is not checked, as
// Resolve does not check it then.
func (d *HTTPAgentDispatcher) ownerCloneTokenAllowed(ctx context.Context, agent *store.Agent) bool {
	// The by-name read applies no test-admin scope restriction afterwards,
	// so the check runs without the test-admin keep (nil).
	opts, gate := d.startSecretResolveOpts(ctx, agent, nil)
	if opts == nil || opts.UserScopeCheck == nil {
		return true
	}
	defer gate.flush(ctx, ownerMaterialSiteCloneToken)
	meta, err := d.secretBackend.GetMeta(ctx, "GITHUB_TOKEN", store.ScopeUser, agent.OwnerID)
	if err != nil || meta == nil {
		return false
	}
	return opts.UserScopeCheck(*meta)
}
