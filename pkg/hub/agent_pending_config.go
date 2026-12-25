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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Held config edits (ptone/scion#3976), behind hub.agent_edit_held.
//
// A config edit the hub cannot apply now is kept as the agent's pending
// config (store.AgentPendingConfig), a stored PATCH body:
//
//   - Container-creation (T1) keys saved while the agent has a live or
//     transitional container (provisioning, cloning, starting, running,
//     stopping) are held and applied at the next container creation: the
//     start fold in startAgentCore covers start, restart, resume (wake) and
//     the starts of create-on-existing.
//   - Provision-rendered (T2) keys are held in every phase, unless the
//     agent's broker re-renders them at start (changedFields,
//     ptone/scion#3982; never secrets): then they are written now in a
//     phase with no container and folded by the next start, which lists
//     them in changed_fields, like container keys. Applying the others at
//     a reincarnation is
//     ptone/scion#3978; until then a reincarnation neither applies nor
//     clears pending edits, so they stay pending, and pending T1 keys are
//     still applied at the next start after a reincarnation. The experiment
//     stays off until that lands.
//   - A start applies only what it brings into effect (planPendingFold):
//     a held key whose edit only a reincarnation brings into effect (a
//     clear or removal the broker does not apply at start, a dropped
//     resources sub-field) stays pending as a whole, the parts a start
//     could apply included, and is not written into the applied config
//     (ptone/scion#5864).
//
// Applying a held edit runs applyAgentConfigPatch, the code the live PATCH
// runs, so held and immediate edits have one meaning (clears, present-key
// overlay, explicit-edit recording, cleared-field hints).
//
// The pending config is written with the agent's state_version
// compare-and-set: by the PATCH's whole-row UpdateAgent, by the start fold
// and by the discard (UpdateAgentConfig, which leaves status columns alone).

// Audit mutation types for pending config edits.
const (
	mutationTypeAgentPendingConfigSaved     = "agent_pending_config_saved"
	mutationTypeAgentPendingConfigApplied   = "agent_pending_config_applied"
	mutationTypeAgentPendingConfigDiscarded = "agent_pending_config_discarded"
)

// Triggers recorded by agent_pending_config_applied.
const (
	pendingFoldTriggerUpdate      = "update"
	pendingFoldTriggerStart       = "start"
	pendingFoldTriggerResume      = "resume"
	pendingFoldTriggerRestart     = "restart"
	pendingFoldTriggerWake        = "wake"
	pendingFoldTriggerReincarnate = "reincarnate"
)

// pendingDiscardTriggerSuperseded is the trigger of an
// agent_pending_config_discarded record for pending keys a config edit
// written through (held edits off) replaced.
const pendingDiscardTriggerSuperseded = "superseded"

// pendingDiscardTriggerExperimentOff is the trigger of an
// agent_pending_config_discarded record for pending keys cleared while
// hub.agent_edit_held is off: lazily, at the agent's next start or config
// edit (ptone/scion#5864).
const pendingDiscardTriggerExperimentOff = "experiment_off"

// pendingDiscardTriggerUnappliable is the trigger of an
// agent_pending_config_discarded record for stored pending keys a fold
// removed because they can never be applied.
const pendingDiscardTriggerUnappliable = "unappliable"

// agentViewEdit is the single-agent GET view (?view=edit) that adds
// effectiveNextRun.
const agentViewEdit = "edit"

// pendingConfigSystemActor is the actor of a pending config audit record
// written with no caller identity.
const pendingConfigSystemActor = "pending_config"

// pendingFoldAttempts bounds the start fold's compare-and-set retries.
const pendingFoldAttempts = 3

// errPendingConfigFold marks a start refused before its dispatch because its
// pending config could not be applied and persisted (the agent's row kept
// changing, or the write failed). Nothing was sent to the broker.
var errPendingConfigFold = errors.New("start not sent: the agent's pending config edits could not be applied")

// heldReincarnateWarningPrefix starts the start warning (and status message)
// naming the provision-rendered keys a start leaves pending.
const heldReincarnateWarningPrefix = "Held for reincarnation: "

// heldReincarnateWarningSuffix ends that warning.
const heldReincarnateWarningSuffix = ". Reincarnate the agent to apply them."

// heldNotRerenderedNote is the PATCH warning for held provision-rendered
// keys a broker that re-renders at start still does not apply (secrets).
const heldNotRerenderedNote = "held in the pending config; a start does not apply this key — reincarnate the agent to apply it"

// heldProvisionNote is the PATCH warning for held provision-rendered keys.
const heldProvisionNote = "held in the pending config; a start does not re-render prompts, skills or services — reincarnate the agent to apply them"

// heldEditsEnabled reports whether hub.agent_edit_held is on.
func (s *Server) heldEditsEnabled() bool {
	return s.experimentEnabled(experiments.AgentEditHeld)
}

// heldEditsClearable reports whether stored pending edits may be cleared
// as inert: hub.agent_edit_held reads off from loaded, well-formed
// operational settings. Any off read means pending edits are not applied
// or returned, but a malformed experiments document (or settings not
// loaded) also reads a server-layer experiment as off, and clearing then
// would turn a transient misconfiguration into the loss of every agent's
// held edits. So the lazy clear runs only on a positive, well-formed off
// (ptone/scion#5864); otherwise the rows stay inert, as before.
func (s *Server) heldEditsClearable() bool {
	if s.GetOperationalSettings() == nil {
		return false
	}
	snap := s.experimentsSnapshot()
	return !snap.Malformed && !s.experimentEnabledIn(snap, experiments.AgentEditHeld)
}

// startApplies reports whether a start, with this broker, applies a
// pending edit of f: a container-creation (T1) config key, or a
// provision-rendered key the broker re-renders at start (not secrets).
func (sup brokerStartSupport) startApplies(f agentEditField) bool {
	return isContainerConfigField(f) || (f.Tier == EditTierProvision && sup.appliesAtStart(f.Key))
}

// isContainerConfigField reports whether f is a container-creation (T1)
// config key: the keys a start applies.
func isContainerConfigField(f agentEditField) bool {
	return f.Tier == EditTierContainer && strings.HasPrefix(f.Key, agentConfigKeyPrefix)
}

// heldConfigUpdate is what applyAgentConfigUpdateHeld did with a PATCH's
// config object.
type heldConfigUpdate struct {
	warnings []string
	// applied, held and heldForReincarnate are the request's changed keys,
	// by when each takes effect (AgentUpdateDisposition).
	applied            []string
	held               []string
	heldForReincarnate []string
	// saved lists the keys this request stored in the pending config, and
	// folded the pending keys applied before the request's own (a PATCH in a
	// phase with no container).
	saved  []string
	folded []string
	// unappliable lists stored pending keys the fold removed because they
	// can never be applied.
	unappliable []string
	// superseded lists pending keys the request wrote now (a phase with no
	// container) that the fold had left pending: a waiting Unlimited
	// (foldKeep), a key only a reincarnation brings into effect, or a key
	// maintenance mode deferred. They are removed, so a stale pending
	// value is never applied later over the newer one.
	superseded []string
	// drops are the pending keys the fold dropped because their saver's
	// re-check did not allow them, by discard trigger.
	drops map[string][]string
}

// applyAgentConfigUpdateHeld is the agent PATCH's config step with held
// edits on. In a phase with no container (created, stopped, error, halted,
// suspended) it first applies any pending T1 keys, so the request lands on
// top of them, then writes the request's T1 keys now; with a live or
// transitional container every config key is held. T2 keys are held in
// every phase. Validation runs first, on the whole request, exactly as the
// live PATCH validates. The writes are in memory; the caller persists the
// agent. On a refusal it writes the response and returns false.
func (s *Server) applyAgentConfigUpdateHeld(ctx context.Context, w http.ResponseWriter, agent *store.Agent, p configPatch) (heldConfigUpdate, bool) {
	var out heldConfigUpdate
	live := phaseHasLiveOrTransitionalContainer(agent.Phase)
	if !live && !configPatchPhase(agent.Phase) {
		Conflict(w, "Config cannot be updated in the agent's current phase")
		return out, false
	}
	if !s.validateAgentConfigPatch(ctx, w, agent, p.cfg, p.raw) {
		return out, false
	}
	canAttachEnv := canViewAgentEnv(ctx, s, agent)
	// What the agent's broker applies at a start (ptone/scion#3982): with
	// changedFields, a provision-rendered key it re-renders is written now
	// in a phase with no container, like a container key, and applied by
	// the next start's fold when held. The request's keys and the pending
	// keys folded below are split by it together, so it is read up front;
	// a record that cannot be read refuses the PATCH before anything is
	// written (ptone/scion#7544).
	sup, err := s.agentBrokerStartSupport(ctx, agent)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, brokerUnavailableMessage, nil)
		return out, false
	}

	unprovisioned := agentProvisionFailed(agent)
	isHeld := func(f agentEditField) bool {
		if live {
			return isContainerConfigField(f) || f.Tier == EditTierProvision
		}
		if unprovisioned {
			return false
		}
		return f.Tier == EditTierProvision && !sup.appliesAtStart(f.Key)
	}
	heldPart := p.subset(isHeld)
	nowPart := p
	if !heldPart.empty() {
		nowPart = p.subset(func(f agentEditField) bool { return !isHeld(f) })
	}

	if !live {
		// The same fold plan as a start's (planPendingFold): keys only a
		// reincarnation brings into effect stay pending, and each key's
		// saver is re-checked. A saver that cannot be re-checked refuses
		// the PATCH before anything is written.
		plan, err := s.planPendingFold(ctx, agent, sup)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", pendingReauthUnavailableMessage, nil)
			return out, false
		}
		out.folded, out.unappliable = s.foldPendingConfig(ctx, agent, plan)
		out.drops = plan.drops
		waiting, deferred := plan.waiting, plan.deferred
		if !nowPart.empty() {
			// The support is known, so the apply cannot fail.
			res, _ := s.applyAgentConfigPatch(ctx, agent, nowPart, canAttachEnv, knownBrokerSupport(sup))
			out.warnings = append(out.warnings, res.warnings...)
			out.applied = res.applied
			out.heldForReincarnate = res.heldForReincarnate
			// A pending key the fold left pending (waiting, held for
			// reincarnation, or deferred) that the request writes now is
			// superseded: the fold used to drain every pending container
			// key before the request, and must still leave none older
			// than this write, so a stale value is never applied over it.
			stay := sortedUnion(sortedUnion(waiting, plan.reincarnate), deferred)
			out.superseded = dropPendingKeysNamed(agent, waitingKeysNamed(stay, nowPart.present))
			waiting = stringsWithout(waiting, out.superseded)
			deferred = stringsWithout(deferred, out.superseded)
		}
		if w := unlimitedWaitsWarning(waiting); w != "" {
			out.warnings = append(out.warnings, w)
		}
		out.warnings = append(out.warnings, pendingFoldWarnings(plan.drops, deferred)...)
	}
	if !heldPart.empty() {
		h := s.holdAgentConfigPatch(ctx, agent, heldPart, canAttachEnv, sup)
		out.warnings = append(out.warnings, h.warnings...)
		out.held = h.held
		out.heldForReincarnate = sortedUnion(out.heldForReincarnate, h.heldForReincarnate)
		out.saved = h.saved
	}
	return out, true
}

// heldPatchResult is what holdAgentConfigPatch stored.
type heldPatchResult struct {
	warnings           []string
	held               []string
	heldForReincarnate []string
	saved              []string
}

// holdAgentConfigPatch merges p into the agent's pending config, in memory,
// with present-key overlay: each key p changes replaces the pending value
// (a stored null clears the key when applied). A key is changed when it
// differs from the agent's next-run value, its applied config with the
// pending config laid over it; an unchanged key is not stored and is in no
// list. Changed keys are split as the fold will apply them for the agent's
// broker (sup), by effect: held (applied at the next container creation) or
// heldForReincarnate (T2 keys the broker does not re-render at start, and
// the clears and removals a start does not apply). That split is decided
// against the applied config, as the fold applies the pending keys to it.
func (s *Server) holdAgentConfigPatch(ctx context.Context, agent *store.Agent, p configPatch, canAttachEnv bool, sup brokerStartSupport) heldPatchResult {
	var out heldPatchResult
	ep := envPatchFrom(p.raw, p.cfg)
	if stripEnvPatchTZ(&ep, p.cfg) {
		out.warnings = append(out.warnings, configEnvTZIgnoredWarning)
	}
	base := effectiveNextRunInline(agent)
	// cmp is the request as it would be applied onto base: the model alias
	// resolved and env merged by key against base. The pending config keeps
	// the model value as sent; it is resolved again when applied.
	cmp := withMergedEnv(p.cfg, base, ep)
	var reqModelSize string
	var reqModelThinkingLevel *int
	if cmp.Model != "" {
		reqModelSize = config.ModelSizeAlias(cmp.Model)
		resolved := s.resolveModelAliasWithLevelForAgent(ctx, agent, cmp.Model)
		cmp.Model = resolved.Model
		reqModelThinkingLevel = resolved.ThinkingLevel
	}
	// changed: the keys this save changes from the next-run value (base);
	// only they are stored and reported.
	changed, _ := configEditDisposition(p.raw, cmp, base, nil, nil, nil)
	// Evaluate post-PATCH alias/thinking-level delta using the same shared
	// helper as applyAgentConfigPatch (ptone/scion#10674).
	var baseState aliasPatchState
	if agent.AppliedConfig != nil {
		baseState = aliasPatchState{
			modelSize:          agent.AppliedConfig.ModelSize,
			modelThinkingLevel: agent.AppliedConfig.ModelThinkingLevel,
			thinkingLevel:      agent.AppliedConfig.ThinkingLevel,
			thinkingExplicit:   thinkingLevelExplicit(agent.AppliedConfig),
		}
	}
	if !agent.PendingConfig.IsEmpty() {
		pend := pendingConfigPatch(agent.PendingConfig)
		if pend.cfg.Model != "" {
			baseState.modelSize = config.ModelSizeAlias(pend.cfg.Model)
			baseState.modelThinkingLevel = s.resolveModelAliasWithLevelForAgent(ctx, agent, pend.cfg.Model).ThinkingLevel
		}
		if pend.present["thinking_level"] {
			baseState.thinkingLevel = pend.cfg.ThinkingLevel
			baseState.thinkingExplicit = pend.cfg.ThinkingLevel != nil
		}
	}
	aliasDelta := evalAliasPatchDelta(
		baseState,
		p.cfg.Model != "", reqModelSize, reqModelThinkingLevel,
		p.present["thinking_level"], p.cfg.ThinkingLevel,
	)
	changedAdded := false
	if aliasDelta.modelAliasChanged && !slices.Contains(changed, agentConfigKeyPrefix+"model") {
		changed = append(changed, agentConfigKeyPrefix+"model")
		changedAdded = true
	}
	if aliasDelta.thinkingLevelOverridesAlias && !slices.Contains(changed, agentConfigKeyPrefix+"thinking_level") {
		changed = append(changed, agentConfigKeyPrefix+"thinking_level")
		changedAdded = true
	}
	if changedAdded {
		sort.Strings(changed)
	}
	// Whether a start applies a changed key is decided as the fold will
	// decide it: by applyAgentConfigPatch's rules, against the applied
	// config (the fold applies the pending keys to it, not to base), with
	// the clears that application would record and the broker's filters.
	// If an earlier pending env edit exists, combine it with ep so
	// classification and persistence reflect the merged pending env patch.
	applied := appliedInlineWithTask(agent.AppliedConfig)
	combinedEP := ep
	if ep.present && agent.PendingConfig != nil && len(agent.PendingConfig.Config) > 0 {
		combinedEP = mergeEnvPatches(parseEnvPatch(agent.PendingConfig.Config), ep)
	}
	classifyRaw := p.raw
	if combinedEP.present {
		if b, err := marshalEnvPatch(combinedEP); err == nil {
			classifyRaw = make(map[string]json.RawMessage, len(p.raw))
			for rk, rv := range p.raw {
				if strings.EqualFold(rk, "env") {
					classifyRaw["env"] = b
				} else {
					classifyRaw[rk] = rv
				}
			}
		}
	}
	c := classifyHeldEdits(applied, cmp, classifyRaw, p.present, canAttachEnv, sup, changed)
	out.held, out.heldForReincarnate = c.held, c.heldForReincarnate
	out.warnings = append(out.warnings, heldEditWarnings(c.provision, c.cleared, c.removed, sup)...)
	out.saved = sortedUnion(out.held, out.heldForReincarnate)
	if len(out.saved) == 0 {
		return out
	}

	raw := canonicalConfigRaw(p)
	if combinedEP.present {
		if b, err := marshalEnvPatch(combinedEP); err == nil {
			raw["env"] = b
		}
	}
	saver := pendingSaverRef(ctx)
	pending := agent.PendingConfig.Clone()
	if pending == nil {
		pending = &store.AgentPendingConfig{}
	}
	if pending.Config == nil {
		pending.Config = map[string]json.RawMessage{}
	}
	for _, key := range out.saved {
		k := strings.TrimPrefix(key, agentConfigKeyPrefix)
		v, ok := raw[k]
		if !ok {
			continue
		}
		pending.Config[k] = v
		if k == "env" {
			pending.EnvSaverCanViewEnv = canAttachEnv
		}
		// The only writer of KeySavers: this save passed agent.update
		// (applyAgentUpdate authorizes before it holds anything), and a
		// fold re-checks this saver's current grants before applying k.
		if pending.KeySavers == nil {
			pending.KeySavers = map[string]string{}
		}
		pending.KeySavers[k] = saver
	}
	pending.SavedBy, pending.SavedByName = pendingSaver(ctx)
	pending.SavedAt = time.Now().UTC()
	pending.BaseGeneration = agent.Generation
	pending.BaseStateVersion = agent.StateVersion
	agent.PendingConfig = pending
	return out
}

// heldEditClass is how classifyHeldEdits split a set of candidate keys.
type heldEditClass struct {
	// held and heldForReincarnate are the candidates (sorted wire keys,
	// in candidate order) a start applies, and those it does not bring
	// into effect, so they wait for a reincarnation.
	held, heldForReincarnate []string
	// provision, cleared and removed are the reasons, for heldEditWarnings.
	provision, cleared []string
	removed            map[string][]string
}

// classifyHeldEdits splits candidates, wire keys of the config patch
// (raw, present) decoded as cmp (the model alias resolved), by whether a
// start with this broker (sup) brings each into effect when applied to
// applied: by applyAgentConfigPatch's rules, with the clears that
// application would record (canAttachEnv decides whether env removals are
// recorded) and the broker's filters. It is pure: no store access and no
// authorization. The save (holdAgentConfigPatch) and the fold
// (planPendingFold) both use it, so a key is reported held for
// reincarnation at save exactly when the fold leaves it pending.
//
// The unit is the whole key: a collection key (env, skills, mcp_servers,
// volumes, resources) any part of whose edit a start does not apply is
// held for reincarnation as a whole, including the parts a start could
// apply (ptone/scion#5864).
func classifyHeldEdits(applied, cmp *api.ScionConfig, raw map[string]json.RawMessage, present map[string]bool, canAttachEnv bool, sup brokerStartSupport, candidates []string) heldEditClass {
	var out heldEditClass
	// Compute post-merge env against applied so env clears, removals and
	// dispositions reflect key-level merge semantics (ptone/scion#5599).
	effective := withMergedEnv(cmp, applied, envPatchFrom(raw, cmp))
	provision, cleared := reincarnateOnlyConfigEdits(raw, effective, applied)
	removed := removedConfigEntries(applied, effective, present, canAttachEnv)
	recorded := nextClearedFields(applied, effective, raw, cleared, canAttachEnv)
	resDropped := droppedResourceSubPaths(applied, effective, present)
	cleared = withDroppedResourcesSubField(cleared, applied, effective, present)
	provision = sup.heldProvisionEdits(provision, applied, effective, recorded)
	cleared = sup.heldClearEdits(cleared, recorded, droppedEnvKeys(applied, effective, present), resDropped)
	removed = sup.heldRemovals(removed, recorded)
	isCandidate := make(map[string]bool, len(candidates))
	for _, k := range candidates {
		isCandidate[k] = true
	}
	onlyCandidates := func(keys []string) []string {
		var out []string
		for _, k := range keys {
			if isCandidate[k] {
				out = append(out, k)
			}
		}
		return out
	}
	provision, cleared = onlyCandidates(provision), onlyCandidates(cleared)
	for k := range removed {
		if !isCandidate[agentConfigKeyPrefix+k] {
			delete(removed, k)
		}
	}
	// A candidate a start never applies on this broker (a provision key it
	// does not re-render; secrets always) stays pending whatever it is set
	// to, even back to its applied value: it waits for a reincarnation.
	for _, k := range candidates {
		if f, ok := agentEditFieldByKey[k]; ok && !sup.startApplies(f) && !slices.Contains(provision, k) {
			provision = append(provision, k)
		}
	}
	sort.Strings(provision)
	notApplied := map[string]bool{}
	for _, k := range provision {
		notApplied[k] = true
	}
	for _, k := range cleared {
		notApplied[k] = true
	}
	for k := range removed {
		notApplied[agentConfigKeyPrefix+k] = true
	}
	for _, k := range candidates {
		if notApplied[k] {
			out.heldForReincarnate = append(out.heldForReincarnate, k)
		} else {
			out.held = append(out.held, k)
		}
	}
	out.provision, out.cleared, out.removed = provision, cleared, removed
	return out
}

// heldWholeKeyNote is the PATCH warning for held provision-rendered keys
// the broker re-renders at start but whose change a start does not apply.
const heldWholeKeyNote = "the whole key's change is kept pending, including any part a start could apply, until a reincarnation applies pending edits (a start does not apply a clear or a removed skill)"

// heldClearNote is the PATCH warning for held clears a start does not apply.
const heldClearNote = "the clear is kept pending until a reincarnation applies pending edits; the agent keeps its current value (a start does not apply a cleared value)"

// heldEditWarnings returns the PATCH warnings for held keys a start does
// not bring into effect, all of which stay pending, whole, through a start
// (ptone/scion#5864): provision-rendered keys the broker (sup) does not
// re-render at start, those it re-renders but whose change a start does
// not apply (a clear, a removed skill), and T1 clears and removals. A
// collection edit that removes anything stays pending as a whole, its
// additions included.
func heldEditWarnings(provision, cleared []string, removed map[string][]string, sup brokerStartSupport) []string {
	var out []string
	var pending, written []string
	for _, k := range provision {
		if sup.appliesAtStart(k) {
			written = append(written, k)
		} else {
			pending = append(pending, k)
		}
	}
	if len(pending) > 0 {
		note := heldProvisionNote
		if sup.ChangedFields {
			// Only what the broker does not re-render stays pending: secrets.
			note = heldNotRerenderedNote
		}
		out = append(out, strings.Join(pending, ", ")+": "+note)
	}
	if len(written) > 0 {
		out = append(out, strings.Join(written, ", ")+": "+heldWholeKeyNote)
	}
	if len(cleared) > 0 {
		out = append(out, strings.Join(cleared, ", ")+": "+heldClearNote)
	}
	for _, w := range []struct{ key, what string }{
		{"env", "variables"}, {"mcp_servers", "MCP servers"}, {"volumes", "volumes"},
	} {
		if r := removed[w.key]; len(r) > 0 {
			out = append(out, "config."+w.key+": the edit removes "+strings.Join(r, ", ")+", so the whole edit, additions included, is kept pending until a reincarnation applies pending edits; the agent keeps its current "+w.what+" (a start does not remove them)")
		}
	}
	return out
}

// canonicalConfigRaw returns the pending-config form of p: each config key
// p names, under its json key, encoded from the decoded config rather than
// copied from the request bytes. So the stored object has the canonical
// shape at every depth (a key the request spelled in another case, which
// encoding/json accepts, is stored under its json key), response redaction
// applies to every key, and env no longer holds the TZ entry stripped from
// it. A value the request sent as null encodes as null (a nil pointer, map
// or slice) or as its zero value, which the apply treats the same way.
func canonicalConfigRaw(p configPatch) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(p.raw))
	if p.cfg == nil {
		return out
	}
	v := reflect.ValueOf(p.cfg).Elem()
	for rk := range p.raw {
		f, ok := agentConfigEditFieldByLowerKey[strings.ToLower(rk)]
		if !ok {
			continue
		}
		k := strings.TrimPrefix(f.Key, agentConfigKeyPrefix)
		if k == "env" {
			ep := envPatchFrom(p.raw, p.cfg)
			if p.cfg.Env != nil {
				if _, hasTZ := p.cfg.Env[agentTZEnvKey]; !hasTZ {
					delete(ep.set, agentTZEnvKey)
					delete(ep.remove, agentTZEnvKey)
				}
			}
			b, err := marshalEnvPatch(ep)
			if err != nil {
				continue
			}
			out[k] = b
			continue
		}
		i, ok := scionConfigFieldByJSONKey[k]
		if !ok {
			continue
		}
		b, err := json.Marshal(v.Field(i).Interface())
		if err != nil {
			continue
		}
		out[k] = b
	}
	return out
}

// pendingSaver returns the saving caller as a principal reference and a
// display name, for AgentPendingConfig.SavedBy and SavedByName.
func pendingSaver(ctx context.Context) (string, string) {
	if u := GetUserIdentityFromContext(ctx); u != nil {
		name := u.DisplayName()
		if name == "" {
			name = u.Email()
		}
		return "user:" + u.ID(), name
	}
	if a := GetAgentIdentityFromContext(ctx); a != nil {
		return "agent:" + a.ID(), ""
	}
	if id := GetIdentityFromContext(ctx); id != nil {
		return id.Type() + ":" + id.ID(), ""
	}
	return "", ""
}

// pendingConfigPatch decodes a pending config into the configPatch it
// stores: the raw object, its present keys and its decoded form.
func pendingConfigPatch(pc *store.AgentPendingConfig) configPatch {
	p := configPatch{cfg: &api.ScionConfig{}, raw: map[string]json.RawMessage{}, present: map[string]bool{}}
	if pc.IsEmpty() {
		return p
	}
	for k, v := range pc.Config {
		p.raw[k] = append(json.RawMessage(nil), v...)
		p.present[strings.ToLower(k)] = true
	}
	// Keys are decoded one at a time, so one value that no longer decodes
	// (a stored value of an older shape) drops only that key.
	for k, v := range p.raw {
		one, err := json.Marshal(map[string]json.RawMessage{k: v})
		if err == nil {
			err = json.Unmarshal(one, p.cfg)
		}
		if err != nil {
			delete(p.raw, k)
			delete(p.present, strings.ToLower(k))
		}
	}
	return p
}

// pendingFoldPlan is what a fold of an agent's pending config applies,
// decided once per compare-and-set attempt on the row that attempt read
// (planPendingFold). Both fold sites use it: the start fold and the fold of
// a PATCH to an agent with no container.
type pendingFoldPlan struct {
	// keep accepts the keys the fold applies now: foldKeep ∧ ¬reincarnate
	// ∧ ¬dropped ∧ ¬deferred.
	keep func(agentEditField) bool
	// waiting: count limits pending as Unlimited the broker cannot apply
	// (foldKeep). reincarnate: keys only a reincarnation brings into
	// effect (classifyHeldEdits). deferred: keys of savers maintenance
	// mode holds back. All three stay pending, and are disjoint.
	waiting, reincarnate, deferred []string
	// drops are the keys removed because their saver's re-check did not
	// allow them, by discard trigger (sorted wire keys).
	drops map[string][]string
	// envCanView is the env saver's current env-view decision: whether the
	// fold applies env removals.
	envCanView bool
	// sup is the broker start support the plan was made with; the fold
	// applies the kept keys with it.
	sup brokerStartSupport
}

// dropped returns every key the plan drops, sorted.
func (p pendingFoldPlan) dropped() []string {
	var out []string
	for _, keys := range p.drops {
		out = append(out, keys...)
	}
	sort.Strings(out)
	return out
}

// planPendingFold decides what a fold of stored's pending config applies
// with the agent's broker (sup), in this order:
//  1. foldKeep: a pending Unlimited the broker cannot apply waits.
//  2. The env key's saver is resolved and its current env-view decision
//     taken (canIdentityViewAgentEnv): the classifier needs it, because
//     env removals depend on it.
//  3. classifyHeldEdits, against the current applied config and broker as
//     a save classifies: the keys only a reincarnation brings into effect
//     stay pending, whole, and are never written into the applied config
//     or the create inputs (ptone/scion#5864).
//  4. Each remaining key's saver is re-checked against its current grants
//     (pendingSaverMayApply): a key whose saver may not apply it is
//     dropped, by trigger; during maintenance a non-admin saver's keys are
//     deferred. Keys that stay pending are re-checked when applied.
//
// A saver that cannot be re-checked (a lookup or authorization fault)
// returns errPendingReauthIndeterminate: the caller drops and writes
// nothing.
func (s *Server) planPendingFold(ctx context.Context, stored *store.Agent, sup brokerStartSupport) (pendingFoldPlan, error) {
	pc := stored.PendingConfig
	keep0, waiting := sup.foldKeep(pc)
	if agentProvisionFailed(stored) {
		baseKeep := keep0
		keep0 = func(f agentEditField) bool {
			return baseKeep(f) || (f.Tier == EditTierProvision && strings.HasPrefix(f.Key, agentConfigKeyPrefix))
		}
	}
	plan := pendingFoldPlan{keep: keep0, waiting: waiting, sup: sup}
	if pc.IsEmpty() {
		return plan, nil
	}
	p := pendingConfigPatch(pc).subset(keep0)
	if p.empty() {
		return plan, nil
	}
	savers := newPendingSaverCache(s, stored)
	if p.present["env"] {
		ref, legacy := pendingKeySaverRef(pc, "env")
		d, err := savers.resolve(ctx, ref, legacy)
		if err != nil {
			return plan, err
		}
		if d.out == saverApply {
			allowed, indeterminate := canIdentityViewAgentEnv(ctx, s, d.identity, stored)
			if indeterminate {
				return plan, errPendingReauthIndeterminate
			}
			plan.envCanView = pc.EnvSaverCanViewEnv && allowed
		}
	}
	var candidates []string
	for _, f := range configPatchKeys(p.raw) {
		candidates = append(candidates, f.Key)
	}
	// cmp is the pending patch as the fold applies it: the model alias
	// resolved, as at save.
	cmp := *p.cfg
	if cmp.Model != "" {
		cmp.Model = s.resolveModelAliasForAgent(ctx, stored, cmp.Model)
	}
	applied := appliedInlineWithTask(stored.AppliedConfig)
	var c heldEditClass
	if agentProvisionFailed(stored) {
		c = heldEditClass{held: candidates}
	} else {
		c = classifyHeldEdits(applied, &cmp, p.raw, p.present, plan.envCanView, sup, candidates)
	}
	plan.reincarnate = c.heldForReincarnate
	skip := make(map[string]bool, len(candidates))
	for _, k := range c.heldForReincarnate {
		skip[k] = true
	}
	envPatchPending := envPatchFrom(p.raw, p.cfg)
	for _, k := range c.held {
		ref, legacy := pendingKeySaverRef(pc, strings.TrimPrefix(k, agentConfigKeyPrefix))
		d, err := savers.mayApply(ctx, ref, legacy)
		if err != nil {
			return plan, err
		}
		// Mirror live PATCH's ActionAttach requirement for config.env edits
		// (ptone/scion#5599, Invariant ruling A).
		if d.out == saverApply && k == agentConfigKeyPrefix+"env" && envPatchPending.hasEdits() && !plan.envCanView {
			d.out, d.reason = saverUnauthorized, "agent.attach denied for config.env"
		}
		// Mirror live PATCH's ActionAttach requirement for config.image edits
		// (including "" and null clears; ptone/scion#3402, Invariant ruling A).
		if d.out == saverApply && k == agentConfigKeyPrefix+"image" && p.present["image"] {
			if err := s.pendingSaverCheckAttach(ctx, stored, &d, "agent.attach denied for config.image"); err != nil {
				return plan, err
			}
		}
		switch d.out {
		case saverApply:
			continue
		case saverDeferred:
			plan.deferred = append(plan.deferred, k)
		default:
			if plan.drops == nil {
				plan.drops = map[string][]string{}
			}
			trigger := d.out.trigger()
			plan.drops[trigger] = append(plan.drops[trigger], k)
			// The specific cause goes to this log line only: the audit
			// record carries the trigger.
			slog.WarnContext(ctx, "pending config: dropping a held edit whose saver may not apply it",
				"agent_id", stored.ID, "key", k, "trigger", trigger, "reason", d.reason)
		}
		skip[k] = true
	}
	plan.keep = func(f agentEditField) bool { return keep0(f) && !skip[f.Key] }
	return plan, nil
}

// foldPendingConfig applies the pending config's keys that plan.keep accepts to
// agent's applied config, through applyAgentConfigPatch, and removes them
// from the pending config, in memory: the caller persists the agent. A
// stored key that can never be applied (it no longer decodes, or the edit
// table no longer knows it) is removed too. It returns the applied keys and
// the removed unappliable keys, each as sorted wire keys (nil when none).
// A caller that persists the result audits and logs the removed keys
// (auditUnappliablePendingKeys); one that reads a scratch copy ignores them.
// Env removals are applied as plan.envCanView decides. The keys plan drops
// are removed too, unapplied.
func (s *Server) foldPendingConfig(ctx context.Context, agent *store.Agent, plan pendingFoldPlan) (folded, unappliable []string) {
	if agent.PendingConfig.IsEmpty() {
		return nil, nil
	}
	full := pendingConfigPatch(agent.PendingConfig)
	rest := agent.PendingConfig.Clone()
	for k := range rest.Config {
		_, decoded := full.raw[k]
		_, known := agentConfigEditFieldByLowerKey[strings.ToLower(k)]
		if !decoded || !known {
			unappliable = append(unappliable, agentConfigKeyPrefix+k)
			delete(rest.Config, k)
		}
	}
	sort.Strings(unappliable)
	p := full.subset(plan.keep)
	if !p.empty() {
		// The plan's support is known, so the apply cannot fail.
		_, _ = s.applyAgentConfigPatch(ctx, agent, p, plan.envCanView, knownBrokerSupport(plan.sup))
		for _, f := range configPatchKeys(p.raw) {
			folded = append(folded, f.Key)
			delete(rest.Config, strings.TrimPrefix(f.Key, agentConfigKeyPrefix))
		}
	}
	// Keys whose saver may not apply them are removed: dropped, never
	// applied (the caller audits them by trigger).
	dropped := plan.dropped()
	for _, k := range dropped {
		delete(rest.Config, strings.TrimPrefix(k, agentConfigKeyPrefix))
	}
	if len(folded) > 0 || len(unappliable) > 0 || len(dropped) > 0 {
		agent.PendingConfig = restOrNil(rest)
	}
	return folded, unappliable
}

// auditUnappliablePendingKeys logs and audits pending keys a persisted fold
// removed because they can never be applied (agent_pending_config_discarded,
// trigger unappliable).
func (s *Server) auditUnappliablePendingKeys(ctx context.Context, agentID string, keys []string) {
	if len(keys) == 0 {
		return
	}
	slog.WarnContext(ctx, "pending config: removed stored keys that cannot be applied", "agent_id", agentID, "keys", keys)
	s.auditPendingConfig(ctx, agentID, mutationTypeAgentPendingConfigDiscarded, keys, pendingDiscardTriggerUnappliable)
}

// restOrNil returns rest, a pending config some keys were removed from, as
// the agent's new pending config: nil when no key is left. Every path that
// removes keys from a pending config ends here, so the savers of removed
// keys are removed with them (and KeySavers is dropped when empty).
func restOrNil(rest *store.AgentPendingConfig) *store.AgentPendingConfig {
	for k := range rest.KeySavers {
		if _, ok := rest.Config[k]; ok {
			continue
		}
		if k == "agentRole" && rest.AgentRole != "" {
			continue
		}
		if k == "gcp_identity" && rest.GCPIdentity != nil {
			continue
		}
		delete(rest.KeySavers, k)
	}
	if len(rest.KeySavers) == 0 {
		rest.KeySavers = nil
	}
	if _, ok := rest.Config["env"]; !ok {
		rest.EnvSaverCanViewEnv = false
	}
	if rest.IsEmpty() {
		return nil
	}
	return rest
}

// dropPendingKeysNamed removes from the agent's pending config, in memory,
// every key present names (the lower-cased config keys of a PATCH the hub
// wrote through, with held edits off), so a stale pending value cannot
// later be applied over the newer one. It returns the removed wire keys,
// sorted.
func dropPendingKeysNamed(agent *store.Agent, present map[string]bool) []string {
	if agent.PendingConfig.IsEmpty() || len(present) == 0 {
		return nil
	}
	rest := agent.PendingConfig.Clone()
	var dropped []string
	for k := range rest.Config {
		if present[strings.ToLower(k)] {
			dropped = append(dropped, agentConfigKeyPrefix+k)
			delete(rest.Config, k)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	agent.PendingConfig = restOrNil(rest)
	sort.Strings(dropped)
	return dropped
}

// pendingConfigKeys returns the pending config's keys as sorted wire keys.
func pendingConfigKeys(pc *store.AgentPendingConfig) []string {
	if pc.IsEmpty() {
		return nil
	}
	out := make([]string, 0, len(pc.Config)+2)
	for k := range pc.Config {
		out = append(out, agentConfigKeyPrefix+k)
	}
	if pc.AgentRole != "" {
		out = append(out, "agentRole")
	}
	if pc.GCPIdentity != nil {
		out = append(out, "gcp_identity")
	}
	sort.Strings(out)
	return out
}

// startFoldTrigger names the start kind for agent_pending_config_applied.
func startFoldTrigger(opts StartOpts) string {
	switch {
	case opts.Kind == store.StartClaimRestart:
		return pendingFoldTriggerRestart
	case opts.Kind == store.StartClaimWake:
		return pendingFoldTriggerWake
	case opts.Resume:
		return pendingFoldTriggerResume
	}
	return pendingFoldTriggerStart
}

// foldPendingConfigAtStart applies the agent's pending T1 keys before a
// start is dispatched: startAgentCore calls it under the start claim, after
// the fence check, so every start path (start, restart, resume and wake,
// and the starts of create-on-existing) dispatches them. Only the keys a
// start brings into effect are applied (planPendingFold): a key whose edit
// only a reincarnation brings into effect stays pending, whole, and is not
// written into the applied config (ptone/scion#5864). It returns the keys
// that stay pending for a reincarnation, for the start's warning. With
// hub.agent_edit_held off nothing is applied: stored pending edits are
// inert, and are cleared (clearPendingConfigExperimentOff) when the off is
// a well-formed one (heldEditsClearable).
//
// The fold runs twice, with the same pending keys. On the stored row, read
// here: its result is persisted with the state_version compare-and-set
// (UpdateAgentConfig, which leaves the row's status columns, already moved
// on by the start, as they are), and a conflict re-reads the row and runs
// again. And on the caller's copy of the agent, whose applied config the
// dispatch sends and may hold start inputs not yet written (a task), so
// they are neither lost nor written early. The caller's copy takes the new
// state version only if it was current; a stale copy keeps its version, so
// its later whole-row write still fails its compare-and-set as before.
// previewPendingConfigForRestart returns a read-only clone of agent with any
// held PendingConfig edits folded in memory (without mutating the database),
// so the pre-stop env check in handleAgentLifecycle (ptone/scion#6109)
// evaluates the exact config the start leg will launch with.
func previewPendingConfigForRestart(ctx context.Context, s *Server, agent *store.Agent) *store.Agent {
	if agent == nil || agent.PendingConfig.IsEmpty() || !s.heldEditsEnabled() {
		return agent
	}
	sup, err := s.agentBrokerStartSupport(ctx, agent)
	if err != nil {
		return agent
	}
	stored, err := s.store.GetAgent(ctx, agent.ID)
	if err != nil || stored == nil {
		return agent
	}
	plan, err := s.planPendingFold(ctx, stored, sup)
	if err != nil {
		return agent
	}
	preview := *agent
	preview.AppliedConfig = cloneAppliedConfig(agent.AppliedConfig)
	preview.PendingConfig = stored.PendingConfig.Clone()
	s.foldPendingConfig(ctx, &preview, plan)
	return &preview
}

func (s *Server) foldPendingConfigAtStart(ctx context.Context, agent *store.Agent, trigger string) (startPendingOutcome, error) {
	var none startPendingOutcome
	if agent.PendingConfig.IsEmpty() {
		return none, nil
	}
	if !s.heldEditsEnabled() {
		if s.heldEditsClearable() {
			s.clearPendingConfigExperimentOff(ctx, agent)
		}
		return none, nil
	}
	// Container keys are applied at every start; provision-rendered keys
	// too when the agent's broker re-renders them at start (changedFields,
	// ptone/scion#3982): applyAgentConfigPatch then lists them in
	// changed_fields. Other pending keys stay pending. A broker record
	// that cannot be read refuses the start before its dispatch, which
	// reads that record too: the fold never guesses (ptone/scion#7544).
	sup, err := s.agentBrokerStartSupport(ctx, agent)
	if err != nil {
		return none, fmt.Errorf("%w: %w", errPendingConfigFold, err)
	}
	lastErr := store.ErrVersionConflict
	for attempt := 0; attempt < pendingFoldAttempts; attempt++ {
		stored, err := s.store.GetAgent(ctx, agent.ID)
		if err != nil {
			return none, fmt.Errorf("%w: %w", errPendingConfigFold, err)
		}
		st := *stored
		st.AppliedConfig = cloneAppliedConfig(stored.AppliedConfig)
		st.PendingConfig = stored.PendingConfig.Clone()
		// A pending Unlimited the broker cannot apply stays pending
		// (foldKeep, ptone/scion#5605), with its own start warning rather
		// than the held-for-reincarnation one; a key only a reincarnation
		// brings into effect stays pending too, and each key's saver is
		// re-checked (planPendingFold).
		plan, err := s.planPendingFold(ctx, stored, sup)
		if err != nil {
			// A saver that could not be re-checked counts as a failed
			// attempt: nothing is dropped or written.
			lastErr = err
			continue
		}
		folded, unappliable := s.foldPendingConfig(ctx, &st, plan)
		// Deferred keys are neither applied nor reported as held for
		// reincarnation: they wait for maintenance to end.
		stay := sortedUnion(plan.waiting, plan.deferred)
		if len(folded) == 0 && len(unappliable) == 0 && len(plan.drops) == 0 {
			// Nothing to apply or remove now (another start applied it,
			// it was discarded, or every key stays pending): the caller's
			// copy follows the stored row.
			agent.PendingConfig = stored.PendingConfig
			addUnlimitedWaitsWarning(ctx, plan.waiting)
			return startPendingOutcome{
				held:     stringsWithout(pendingConfigKeys(stored.PendingConfig), stay),
				deferred: plan.deferred,
			}, nil
		}
		version, err := s.store.UpdateAgentConfig(ctx, agent.ID, stored.StateVersion, st.AppliedConfig, st.PendingConfig)
		if errors.Is(err, store.ErrVersionConflict) {
			lastErr = err
			continue
		}
		if err != nil {
			return none, fmt.Errorf("%w: %w", errPendingConfigFold, err)
		}
		mem := *agent
		mem.AppliedConfig = cloneAppliedConfig(agent.AppliedConfig)
		mem.PendingConfig = stored.PendingConfig.Clone()
		s.foldPendingConfig(ctx, &mem, plan)
		agent.AppliedConfig = mem.AppliedConfig
		agent.PendingConfig = st.PendingConfig
		if agent.StateVersion == stored.StateVersion {
			agent.StateVersion = version
		}
		if len(folded) > 0 {
			s.auditPendingConfig(ctx, agent.ID, mutationTypeAgentPendingConfigApplied, folded, trigger)
		}
		s.auditUnappliablePendingKeys(ctx, agent.ID, unappliable)
		s.auditDroppedPendingKeys(ctx, agent.ID, plan.drops)
		addUnlimitedWaitsWarning(ctx, plan.waiting)
		return startPendingOutcome{
			held:     stringsWithout(pendingConfigKeys(st.PendingConfig), stay),
			drops:    plan.drops,
			deferred: plan.deferred,
		}, nil
	}
	return none, fmt.Errorf("%w: %w", errPendingConfigFold, lastErr)
}

// clearPendingConfigExperimentOff clears the agent's stored pending config
// at a start with hub.agent_edit_held off, where it is inert: written with
// the state_version compare-and-set (UpdateAgentConfig, which leaves the
// status columns alone) and audited as experiment_off. A conflict re-reads
// the row and retries up to pendingFoldAttempts; failing is not fatal to
// the start (the rows stay inert) and is logged. On success the caller's
// copy drops its pending config and takes the new state version only if
// it was current, as the fold hands it over; on failure it is untouched.
func (s *Server) clearPendingConfigExperimentOff(ctx context.Context, agent *store.Agent) {
	for attempt := 0; attempt < pendingFoldAttempts; attempt++ {
		stored, err := s.store.GetAgent(ctx, agent.ID)
		if err != nil {
			slog.WarnContext(ctx, "pending config: reading the agent to clear inert pending edits failed", "agent_id", agent.ID, "error", err)
			return
		}
		keys := pendingConfigKeys(stored.PendingConfig)
		if len(keys) == 0 {
			agent.PendingConfig = nil
			return
		}
		version, err := s.store.UpdateAgentConfig(ctx, agent.ID, stored.StateVersion, stored.AppliedConfig, nil)
		if errors.Is(err, store.ErrVersionConflict) {
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "pending config: clearing inert pending edits failed", "agent_id", agent.ID, "error", err)
			return
		}
		agent.PendingConfig = nil
		if agent.StateVersion == stored.StateVersion {
			agent.StateVersion = version
		}
		s.auditPendingConfig(ctx, agent.ID, mutationTypeAgentPendingConfigDiscarded, keys, pendingDiscardTriggerExperimentOff)
		return
	}
	slog.WarnContext(ctx, "pending config: clearing inert pending edits kept conflicting; they stay inert", "agent_id", agent.ID)
}

// startPendingOutcome is what a start fold left for the start to report:
// the keys held for reincarnation, the keys dropped (by discard trigger)
// and the keys deferred by maintenance mode.
type startPendingOutcome struct {
	held     []string
	drops    map[string][]string
	deferred []string
}

// auditDroppedPendingKeys audits the keys a persisted fold dropped because
// their saver's re-check did not allow them: one
// agent_pending_config_discarded record per trigger, in the fold's own
// sink only.
func (s *Server) auditDroppedPendingKeys(ctx context.Context, agentID string, drops map[string][]string) {
	for _, trigger := range pendingDropTriggers {
		if keys := drops[trigger]; len(keys) > 0 {
			s.auditPendingConfig(ctx, agentID, mutationTypeAgentPendingConfigDiscarded, keys, trigger)
		}
	}
}

// heldForReincarnateWarning is the start warning (and status message) for
// pending keys a start leaves pending, e.g. "Held for reincarnation:
// system prompt, skills. A reincarnation does not apply pending edits yet;
// they stay pending."; "" when there are none.
func heldForReincarnateWarning(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	labels := make([]string, 0, len(keys))
	for _, k := range keys {
		labels = append(labels, strings.ReplaceAll(strings.TrimPrefix(k, agentConfigKeyPrefix), "_", " "))
	}
	return heldReincarnateWarningPrefix + strings.Join(labels, ", ") + heldReincarnateWarningSuffix
}

// noteStartPendingOutcome reports what a start fold left (o): the keys
// held for reincarnation, the dropped keys and the deferred keys, as start
// warnings and as one status message joining them, written when any of the
// three is non-empty. Called after the start's own status write, so the
// message is not cleared by it; a later status report replaces it as
// usual. A start with no caller (a hub-internal wake) has no one to warn,
// so the status message is where its drops are seen.
func (s *Server) noteStartPendingOutcome(ctx context.Context, agent *store.Agent, o startPendingOutcome) {
	var msgs []string
	if w := heldForReincarnateWarning(o.held); w != "" {
		msgs = append(msgs, w)
	}
	msgs = append(msgs, pendingFoldWarnings(o.drops, o.deferred)...)
	if len(msgs) == 0 {
		return
	}
	addDispatchWarnings(ctx, msgs...)
	sentences := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if !strings.HasSuffix(m, ".") {
			m += "."
		}
		sentences = append(sentences, m)
	}
	msg := strings.Join(sentences, " ")
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.store.UpdateAgentStatus(wctx, agent.ID, store.AgentStatusUpdate{Message: msg, PreserveLastSeen: true}); err != nil {
		slog.Warn("start: recording the pending config message failed", "agent_id", agent.ID, "error", err)
		return
	}
	agent.Message = msg
}

// auditPendingConfig writes a pending config audit record: keys are the
// wire keys concerned and trigger, for an application, what applied them.
func (s *Server) auditPendingConfig(ctx context.Context, agentID, mutationType string, keys []string, trigger string) {
	summary := struct {
		Keys    []string `json:"keys"`
		Trigger string   `json:"trigger,omitempty"`
	}{Keys: keys, Trigger: trigger}
	if summary.Keys == nil {
		summary.Keys = []string{}
	}
	after, err := json.Marshal(summary)
	if err != nil {
		after = nil
	}
	rec := &store.MutationAuditRecord{
		MutationType: mutationType,
		TargetType:   "agent",
		TargetID:     agentID,
		AfterSummary: string(after),
	}
	// A start with no caller identity (a hub-internal wake or resume) is
	// recorded as the hub's own action: the actor columns are required.
	if GetIdentityFromContext(ctx) == nil {
		rec.ActorPrincipalKind = "system"
		rec.ActorPrincipalID = pendingConfigSystemActor
	}
	s.emitMutationAudit(ctx, rec)
}

// cloneAppliedConfig returns a deep copy of ac (nil for nil). It round-trips
// through JSON as persistence does, bypassing the response redaction of
// AgentAppliedConfig.MarshalJSON, so Env is copied too.
func cloneAppliedConfig(ac *store.AgentAppliedConfig) *store.AgentAppliedConfig {
	if ac == nil {
		return nil
	}
	type raw store.AgentAppliedConfig
	data, err := json.Marshal((*raw)(ac))
	if err != nil {
		cp := *ac
		return &cp
	}
	var out raw
	if err := json.Unmarshal(data, &out); err != nil {
		cp := *ac
		return &cp
	}
	cfg := store.AgentAppliedConfig(out)
	return &cfg
}

// effectiveNextRunInline returns the agent's inline config as its next run
// would see it: the applied inline config with every pending config key
// laid over it (present-key overlay). It is a fresh copy.
func effectiveNextRunInline(agent *store.Agent) *api.ScionConfig {
	base := appliedInlineWithTask(agent.AppliedConfig)
	if agent.PendingConfig.IsEmpty() {
		return deepCopyScionConfig(base)
	}
	p := pendingConfigPatch(agent.PendingConfig)
	return mergePresentInlineFields(base, withMergedEnv(p.cfg, base, envPatchFrom(p.raw, p.cfg)), p.present)
}

// effectiveNextRun returns the agent's applied config with every pending
// key applied, as applying them would write it (AppliedConfig ⊕
// pendingConfig), without persisting anything. CreateInputs is left out.
// It returns the applied config itself when nothing is pending.
func (s *Server) effectiveNextRun(ctx context.Context, agent *store.Agent) *store.AgentAppliedConfig {
	if agent.PendingConfig.IsEmpty() {
		return agent.AppliedConfig
	}
	scratch := *agent
	scratch.AppliedConfig = cloneAppliedConfig(agent.AppliedConfig)
	scratch.PendingConfig = agent.PendingConfig.Clone()
	// Keep all, with no saver re-check: a read by one principal must not
	// record authorization decisions about another (the savers). So env
	// removals are not shown; the next start applies them if the env
	// saver may still view env.
	_, _ = s.foldPendingConfig(ctx, &scratch, pendingFoldPlan{keep: func(agentEditField) bool { return true }})
	if agent.PendingConfig.AgentRole != "" || agent.PendingConfig.GCPIdentity != nil {
		if scratch.AppliedConfig == nil {
			scratch.AppliedConfig = &store.AgentAppliedConfig{}
		}
		if agent.PendingConfig.AgentRole != "" {
			scratch.AppliedConfig.AgentRole = agent.PendingConfig.AgentRole
		}
		if agent.PendingConfig.GCPIdentity != nil {
			g := *agent.PendingConfig.GCPIdentity
			scratch.AppliedConfig.GCPIdentity = &g
		}
	}
	if scratch.AppliedConfig != nil {
		scratch.AppliedConfig.CreateInputs = nil
	}
	return scratch.AppliedConfig
}

// gcpIdentityEqual reports whether a and b describe the same GCP identity
// mode and (for assign mode) canonical service account ID.
func gcpIdentityEqual(a, b *store.GCPIdentityConfig) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.MetadataMode != b.MetadataMode {
		return false
	}
	if a.MetadataMode == store.GCPMetadataModeAssign {
		return a.ServiceAccountID == b.ServiceAccountID
	}
	return true
}

// holdAgentRolePatch validates, authorizes, and holds a PATCH agentRole edit
// in agent.PendingConfig without modifying AppliedConfig or DelegationEdge
// rows (ptone/scion#3978). On refusal it writes the HTTP error and returns
// ok=false.
func holdAgentRolePatch(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, agent *store.Agent, requestedRole string) (saved, superseded, ok bool) {
	if !ValidAgentRole(AgentRole(requestedRole)) {
		ValidationError(w, fmt.Sprintf("invalid role %q: must be one of none, readonly, baseline, full", requestedRole), map[string]interface{}{"field": "agentRole"})
		return false, false, false
	}
	project, err := s.store.GetProject(ctx, agent.ProjectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false, false, false
	}
	if !s.checkReincarnateRoleLattice(w, r, project, AgentRole(requestedRole)) {
		return false, false, false
	}
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		writeForbidden(w, "Changing an agent's role requires an authenticated requester")
		return false, false, false
	}
	if s.authzService == nil {
		InternalError(w)
		return false, false, false
	}
	decision := s.authzService.CanDelegate(ctx, identity, GrantDescriptor{
		Type:      GrantTypeAgentDelegation,
		AgentRole: requestedRole,
		ProjectID: agent.ProjectID,
		ScopeType: store.RoleScopeProject,
		ScopeID:   agent.ProjectID,
	})
	if !decision.Allowed {
		logAuthzDenial(r, identity, agentResource(agent), ActionUpdate, "CanDelegate denied: "+decision.Reason)
		writeForbidden(w, "Cannot delegate agent authority you do not hold: "+decision.Reason)
		return false, false, false
	}
	storedRole := ""
	if agent.AppliedConfig != nil {
		storedRole = agent.AppliedConfig.AgentRole
	}
	nextRunRole := storedRole
	if agent.PendingConfig != nil && agent.PendingConfig.AgentRole != "" {
		nextRunRole = agent.PendingConfig.AgentRole
	}
	if requestedRole == nextRunRole {
		return false, false, true
	}
	if requestedRole == storedRole {
		if agent.PendingConfig != nil && agent.PendingConfig.AgentRole != "" {
			rest := agent.PendingConfig.Clone()
			rest.AgentRole = ""
			agent.PendingConfig = restOrNil(rest)
			return false, true, true
		}
		return false, false, true
	}
	pending := agent.PendingConfig.Clone()
	if pending == nil {
		pending = &store.AgentPendingConfig{}
	}
	pending.AgentRole = requestedRole
	if pending.KeySavers == nil {
		pending.KeySavers = map[string]string{}
	}
	pending.KeySavers["agentRole"] = pendingSaverRef(ctx)
	pending.SavedBy, pending.SavedByName = pendingSaver(ctx)
	pending.SavedAt = time.Now().UTC()
	pending.BaseGeneration = agent.Generation
	pending.BaseStateVersion = agent.StateVersion
	agent.PendingConfig = pending
	return true, false, true
}

// holdAgentGCPIdentityPatch validates, authorizes, and holds a non-created
// PATCH gcp_identity edit in agent.PendingConfig without modifying
// AppliedConfig or AgentServiceAccountAssignment rows (ptone/scion#3978).
// Passthrough is stored untranslated because sandbox translation depends on
// the target broker at reincarnation time.
func holdAgentGCPIdentityPatch(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, agent *store.Agent, req *GCPIdentityAssignment) (saved, superseded, ok bool) {
	var resolved *store.GCPIdentityConfig
	switch req.MetadataMode {
	case store.GCPMetadataModeBlock:
		resolved = &store.GCPIdentityConfig{
			MetadataMode: store.GCPMetadataModeBlock,
		}
	case store.GCPMetadataModePassthrough:
		if agent.RuntimeBrokerID == "" {
			ValidationError(w, "GCP identity passthrough requires a runtime broker, but this agent has no broker assigned", nil)
			return false, false, false
		}
		broker, err := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return false, false, false
		}
		if !s.authorizePassthroughIdentity(w, r, broker, agent.ProjectID, SurfacePassthroughPatch) {
			return false, false, false
		}
		resolved = &store.GCPIdentityConfig{
			MetadataMode: store.GCPMetadataModePassthrough,
		}
	case store.GCPMetadataModeAssign:
		if req.ServiceAccountID == "" {
			ValidationError(w, "service_account_id is required when metadata_mode is 'assign'", nil)
			return false, false, false
		}
		sa, err := s.resolveGCPServiceAccountRef(ctx, agent.ProjectID, req.ServiceAccountID)
		if err != nil {
			if writeGCPSAAmbiguous(w, err) {
				return false, false, false
			}
			if errors.Is(err, store.ErrNotFound) {
				ValidationError(w, msgSANotAvailableInProject, nil)
				return false, false, false
			}
			writeErrorFromErr(w, err, "")
			return false, false, false
		}
		if !sa.ReachableFromProject(agent.ProjectID) {
			ValidationError(w, msgSANotAvailableInProject, nil)
			return false, false, false
		}
		if !gcpServiceAccountVerified(sa) {
			writeIdentityNotVerified(w, sa)
			return false, false, false
		}
		if !s.authorizeSAAssignment(w, r, sa, agent.ProjectID, SurfaceAgentPatch) {
			return false, false, false
		}
		resolved = &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountID:    sa.ID,
			ServiceAccountEmail: sa.Email,
			ProjectID:           sa.ProjectID,
		}
	default:
		ValidationError(w, "invalid metadata_mode: must be 'block', 'passthrough', or 'assign'", nil)
		return false, false, false
	}

	var stored *store.GCPIdentityConfig
	if agent.AppliedConfig != nil {
		stored = agent.AppliedConfig.GCPIdentity
	}
	nextRun := stored
	if agent.PendingConfig != nil && agent.PendingConfig.GCPIdentity != nil {
		nextRun = agent.PendingConfig.GCPIdentity
	}
	if gcpIdentityEqual(resolved, nextRun) {
		return false, false, true
	}
	if gcpIdentityEqual(resolved, stored) {
		if agent.PendingConfig != nil && agent.PendingConfig.GCPIdentity != nil {
			rest := agent.PendingConfig.Clone()
			rest.GCPIdentity = nil
			agent.PendingConfig = restOrNil(rest)
			return false, true, true
		}
		return false, false, true
	}
	pending := agent.PendingConfig.Clone()
	if pending == nil {
		pending = &store.AgentPendingConfig{}
	}
	pending.GCPIdentity = resolved
	if pending.KeySavers == nil {
		pending.KeySavers = map[string]string{}
	}
	pending.KeySavers["gcp_identity"] = pendingSaverRef(ctx)
	pending.SavedBy, pending.SavedByName = pendingSaver(ctx)
	pending.SavedAt = time.Now().UTC()
	pending.BaseGeneration = agent.Generation
	pending.BaseStateVersion = agent.StateVersion
	agent.PendingConfig = pending
	return true, false, true
}

// agentPendingConfigDiscardResponse is the DELETE pending-config response:
// the agent as written and the keys discarded.
type agentPendingConfigDiscardResponse struct {
	*store.Agent
	Discarded []string `json:"discarded"`
}

// handleAgentPendingConfig serves /api/v1/agents/{id}/pending-config.
func (s *Server) handleAgentPendingConfig(w http.ResponseWriter, r *http.Request, id string) {
	if !s.heldEditsEnabled() {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodDelete {
		MethodNotAllowed(w, http.MethodDelete)
		return
	}
	agent, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.discardAgentPendingConfig(w, r, agent)
}

// discardAgentPendingConfig clears the agent's pending config (agent.update
// on the agent). An optional stateVersion query parameter must match the
// agent's. Discarding nothing answers 200 with no keys and writes nothing.
func (s *Server) discardAgentPendingConfig(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	ctx := r.Context()
	if !s.authorize(w, r, agentResource(agent), ActionUpdate) {
		return
	}
	// S7 (ptone/scion#8812 §3.4): discarding pending launch-config edits on a
	// shell execution container requires owner-human ActionAttach.
	if isShellAgent(agent) && !s.authorizeAgentLifecycle(w, r, agent, ActionAttach) {
		return
	}
	if !agent.DeletedAt.IsZero() {
		Conflict(w, "The agent is deleted and cannot be edited")
		return
	}
	if v := r.URL.Query().Get("stateVersion"); v != "" {
		want, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			BadRequest(w, "stateVersion must be an integer")
			return
		}
		if want != agent.StateVersion {
			Conflict(w, "Version conflict - resource was modified")
			return
		}
	}
	discarded := pendingConfigKeys(agent.PendingConfig)
	if len(discarded) > 0 {
		version, err := s.store.UpdateAgentConfig(ctx, agent.ID, agent.StateVersion, agent.AppliedConfig, nil)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		agent.PendingConfig = nil
		agent.StateVersion = version
		s.auditPendingConfig(ctx, agent.ID, mutationTypeAgentPendingConfigDiscarded, discarded, "")
	} else {
		discarded = []string{}
	}
	writeJSON(w, http.StatusOK, agentPendingConfigDiscardResponse{
		Agent:     redactedAgentCopy(ctx, s, agent),
		Discarded: discarded,
	})
}

// sortedUnion returns the sorted union of a and b, nil when both are empty.
func sortedUnion(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	set := make(map[string]bool, len(a)+len(b))
	for _, k := range a {
		set[k] = true
	}
	for _, k := range b {
		set[k] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// reincarnatePendingClear captures the exact pending-config snapshot values
// that a reincarnation folded, dropped, or superseded, so completion-time
// clearing removes only unchanged entries and preserves concurrent PATCH saves
// (ptone/scion#3978).
type reincarnatePendingClear struct {
	ExperimentOff    bool
	AppliedConfig    map[string]json.RawMessage
	DroppedConfig    map[string]json.RawMessage
	DroppedTriggers  map[string]string
	Unappliable      map[string]json.RawMessage
	ClearAgentRole   *string
	ClearGCPIdentity *store.GCPIdentityConfig
	RoleSuperseded   bool
	GCPSuperseded    bool
}

// reincarnatePendingClearOutcome records which keys applyReincarnatePendingClear
// actually removed from the agent's current PendingConfig at completion time.
type reincarnatePendingClearOutcome struct {
	Applied     []string
	Unappliable []string
	Superseded  []string
	Drops       map[string][]string
	ExpOff      []string
}

// reincarnatePendingFoldResult is the output of prepareReincarnatePendingFold.
type reincarnatePendingFoldResult struct {
	Applied            []string
	Skipped            []PendingSkippedEdit
	Warnings           []string
	AppliedRole        bool
	AppliedGCPIdentity bool
	Clear              *reincarnatePendingClear
}

const (
	pendingSkipSelfT3Reason      = "self-reincarnation cannot apply held role or GCP identity edits"
	pendingSkipShellAttachReason = "applying pending edits on a shell agent requires owner attach permission"
	pendingSkipNoUpdateReason    = "requester lacks agent.update permission"
	pendingSkipOverriddenReason  = "overridden by request"
)

// prepareReincarnatePendingFold evaluates and folds agent.PendingConfig into a
// scratch clone of agent (never mutating agent.AppliedConfig or
// agent.PendingConfig) and merges authorized held T3 edits into a copy of
// patch (ptone/scion#3978).
//
// On a transient authorization or store fault it writes 503 and returns
// ok=false so nothing is claimed or dropped.
func prepareReincarnatePendingFold(
	ctx context.Context,
	s *Server,
	w http.ResponseWriter,
	r *http.Request,
	agent *store.Agent,
	project *store.Project,
	targetBroker *store.RuntimeBroker,
	req ReincarnateAgentRequest,
	patch *reincarnatePatch,
) (scratch *store.Agent, mergedPatch *reincarnatePatch, foldResult *reincarnatePendingFoldResult, ok bool) {
	scratchCopy := *agent
	scratchCopy.AppliedConfig = cloneAppliedConfig(agent.AppliedConfig)
	scratch = &scratchCopy
	mergedPatch = patch

	applyPending := req.ApplyPending == nil || *req.ApplyPending
	if !applyPending {
		return scratch, mergedPatch, nil, true
	}
	if !s.heldEditsEnabled() {
		if s.heldEditsClearable() && !agent.PendingConfig.IsEmpty() {
			return scratch, mergedPatch, &reincarnatePendingFoldResult{
				Clear: &reincarnatePendingClear{ExperimentOff: true},
			}, true
		}
		return scratch, mergedPatch, nil, true
	}
	pc := agent.PendingConfig
	if pc.IsEmpty() {
		return scratch, mergedPatch, nil, true
	}

	res := &reincarnatePendingFoldResult{}
	clear := &reincarnatePendingClear{}

	// S7: implicit pending edits on a shell execution container still require
	// owner-human ActionAttach; a non-owner governance reincarnate skips them
	// into PendingSkipped rather than failing the governance reincarnate.
	if isShellAgent(agent) {
		identity := GetIdentityFromContext(ctx)
		if denial := s.authorizeAgentTargetAction(ctx, identity, agent, ActionAttach); denial != nil {
			if denial.Indeterminate() {
				writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
				return nil, nil, nil, false
			}
			for _, k := range pendingConfigKeys(pc) {
				res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: k, Reason: pendingSkipShellAttachReason})
			}
			res.Warnings = append(res.Warnings, "Held edits skipped: "+pendingSkipShellAttachReason)
			return scratch, mergedPatch, res, true
		}
	}

	// 1. Fold T1/T2 config keys whole (ptone/scion#5864 #1): reincarnation
	// reprovisions from scratch, so no brokerStartSupport pruning applies.
	if len(pc.Config) > 0 {
		full := pendingConfigPatch(pc)
		for k, rawVal := range pc.Config {
			_, decoded := full.raw[k]
			_, known := agentConfigEditFieldByLowerKey[strings.ToLower(k)]
			if !decoded || !known {
				if clear.Unappliable == nil {
					clear.Unappliable = map[string]json.RawMessage{}
				}
				clear.Unappliable[k] = append(json.RawMessage(nil), rawVal...)
			}
		}

		savers := newPendingSaverCache(s, agent)
		envCanView := false
		if full.present["env"] {
			ref, legacy := pendingKeySaverRef(pc, "env")
			d, err := savers.resolve(ctx, ref, legacy)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
				return nil, nil, nil, false
			}
			if d.out == saverApply {
				allowed, indeterminate := canIdentityViewAgentEnv(ctx, s, d.identity, agent)
				if indeterminate {
					writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
					return nil, nil, nil, false
				}
				// Carry-over #5864 #3: require both save-time and fold-time env view.
				envCanView = pc.EnvSaverCanViewEnv && allowed
			}
		}

		envPatchPending := envPatchFrom(full.raw, full.cfg)
		applyKeys := map[string]bool{}
		var drops map[string][]string
		var deferred []string

		for _, f := range configPatchKeys(full.raw) {
			rawKey := strings.TrimPrefix(f.Key, agentConfigKeyPrefix)
			ref, legacy := pendingKeySaverRef(pc, rawKey)
			d, err := savers.mayApply(ctx, ref, legacy)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
				return nil, nil, nil, false
			}
			if d.out == saverApply && f.Key == agentConfigKeyPrefix+"env" && envPatchPending.hasEdits() && !envCanView {
				d.out, d.reason = saverUnauthorized, "agent.attach denied for config.env"
			}
			if d.out == saverApply && f.Key == agentConfigKeyPrefix+"image" && full.present["image"] {
				if err := s.pendingSaverCheckAttach(ctx, agent, &d, "agent.attach denied for config.image"); err != nil {
					writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
					return nil, nil, nil, false
				}
			}
			switch d.out {
			case saverApply:
				applyKeys[f.Key] = true
				if clear.AppliedConfig == nil {
					clear.AppliedConfig = map[string]json.RawMessage{}
				}
				clear.AppliedConfig[rawKey] = append(json.RawMessage(nil), pc.Config[rawKey]...)
				res.Applied = append(res.Applied, f.Key)
			case saverDeferred:
				deferred = append(deferred, f.Key)
				res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: f.Key, Reason: pendingDeferredNote})
			default:
				trigger := d.out.trigger()
				if drops == nil {
					drops = map[string][]string{}
				}
				drops[trigger] = append(drops[trigger], f.Key)
				if clear.DroppedConfig == nil {
					clear.DroppedConfig = map[string]json.RawMessage{}
					clear.DroppedTriggers = map[string]string{}
				}
				clear.DroppedConfig[rawKey] = append(json.RawMessage(nil), pc.Config[rawKey]...)
				clear.DroppedTriggers[rawKey] = trigger
				res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: f.Key, Reason: pendingDropNotes[trigger]})
				slog.WarnContext(ctx, "pending config: dropping a held edit whose saver may not apply it at reincarnation",
					"agent_id", agent.ID, "key", f.Key, "trigger", trigger, "reason", d.reason)
			}
		}
		res.Warnings = append(res.Warnings, pendingFoldWarnings(drops, deferred)...)

		if len(applyKeys) > 0 {
			foldPatch := full.subset(func(f agentEditField) bool { return applyKeys[f.Key] })
			_, _ = s.applyAgentConfigPatch(ctx, scratch, foldPatch, envCanView, knownBrokerSupport(brokerStartSupport{}))
		}
	}

	// 2. Held T3 keys (agentRole, gcp_identity): re-authorized against the
	// reincarnation requester; self-reincarnation never applies held T3 keys.
	ensureMergedPatch := func() *reincarnatePatch {
		if mergedPatch == nil {
			mergedPatch = &reincarnatePatch{}
		} else if mergedPatch == patch {
			cp := *patch
			mergedPatch = &cp
		}
		return mergedPatch
	}

	if pc.AgentRole != "" || pc.GCPIdentity != nil {
		if isSelfRequest(ctx, agent) {
			if pc.AgentRole != "" {
				res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "agentRole", Reason: pendingSkipSelfT3Reason})
			}
			if pc.GCPIdentity != nil {
				res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "gcp_identity", Reason: pendingSkipSelfT3Reason})
			}
			res.Warnings = append(res.Warnings, "Held T3 edits skipped: "+pendingSkipSelfT3Reason)
		} else {
			wantRole := pc.AgentRole != ""
			wantGCP := pc.GCPIdentity != nil

			// Explicit request fields win over held T3 keys; the superseded
			// held value is cleared at completion if still unchanged.
			if wantRole && req.Role != "" {
				roleCopy := pc.AgentRole
				clear.ClearAgentRole = &roleCopy
				clear.RoleSuperseded = true
				res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "agentRole", Reason: pendingSkipOverriddenReason})
				wantRole = false
			}
			if wantGCP && (req.ServiceAccount != "" || req.GCPIdentity != nil) {
				gCopy := *pc.GCPIdentity
				clear.ClearGCPIdentity = &gCopy
				clear.GCPSuperseded = true
				res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "gcp_identity", Reason: pendingSkipOverriddenReason})
				wantGCP = false
			}

			// User requester needs agent.update to apply held T3 keys.
			userCanUpdate := true
			if (wantRole || wantGCP) && GetUserIdentityFromContext(ctx) != nil {
				identity := GetIdentityFromContext(ctx)
				if s.authzService == nil || identity == nil {
					writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
					return nil, nil, nil, false
				}
				dec := s.authzService.CheckAccess(ctx, identity, agentResource(agent), ActionUpdate)
				if !dec.Allowed {
					if pendingFoldDenyIndeterminate(dec) {
						writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
						return nil, nil, nil, false
					}
					userCanUpdate = false
					if wantRole {
						res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "agentRole", Reason: pendingSkipNoUpdateReason})
						res.Warnings = append(res.Warnings, "agentRole: "+pendingSkipNoUpdateReason)
					}
					if wantGCP {
						res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "gcp_identity", Reason: pendingSkipNoUpdateReason})
						res.Warnings = append(res.Warnings, "gcp_identity: "+pendingSkipNoUpdateReason)
					}
				}
			}

			if userCanUpdate && wantRole {
				skipReason, transientErr := evaluateHeldAgentRoleForReincarnate(ctx, s, agent, project, AgentRole(pc.AgentRole))
				if transientErr != nil {
					writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
					return nil, nil, nil, false
				}
				if skipReason != "" {
					res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "agentRole", Reason: skipReason})
					res.Warnings = append(res.Warnings, "agentRole: "+skipReason)
				} else {
					mp := ensureMergedPatch()
					mp.Role = AgentRole(pc.AgentRole)
					res.Applied = append(res.Applied, "agentRole")
					res.AppliedRole = true
					roleCopy := pc.AgentRole
					clear.ClearAgentRole = &roleCopy
				}
			}

			if userCanUpdate && wantGCP {
				resolvedGCP, origin, skipReason, transientErr := evaluateHeldGCPIdentityForReincarnate(ctx, s, r, agent, scratch, project, targetBroker, pc.GCPIdentity)
				if transientErr != nil {
					writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, pendingReauthUnavailableMessage, nil)
					return nil, nil, nil, false
				}
				if skipReason != "" {
					res.Skipped = append(res.Skipped, PendingSkippedEdit{Key: "gcp_identity", Reason: skipReason})
					res.Warnings = append(res.Warnings, "gcp_identity: "+skipReason)
				} else {
					mp := ensureMergedPatch()
					mp.GCPIdentity = resolvedGCP
					mp.GCPIdentityOrigin = origin
					res.Applied = append(res.Applied, "gcp_identity")
					res.AppliedGCPIdentity = true
					gCopy := *pc.GCPIdentity
					clear.ClearGCPIdentity = &gCopy
				}
			}
		}
	}

	sort.Strings(res.Applied)
	sort.Slice(res.Skipped, func(i, j int) bool { return res.Skipped[i].Key < res.Skipped[j].Key })
	if len(clear.AppliedConfig) > 0 || len(clear.DroppedConfig) > 0 || len(clear.Unappliable) > 0 ||
		clear.ClearAgentRole != nil || clear.ClearGCPIdentity != nil {
		res.Clear = clear
	}
	return scratch, mergedPatch, res, true
}

// evaluateHeldAgentRoleForReincarnate re-authorizes a held agentRole against
// the reincarnation requester without writing an HTTP response. A non-nil err
// signals a transient store/ceiling fault (caller returns 503). A non-empty
// skipReason means the requester lacks authority (caller leaves agentRole
// pending and reports it in PendingSkipped).
func evaluateHeldAgentRoleForReincarnate(ctx context.Context, s *Server, agent *store.Agent, project *store.Project, heldRole AgentRole) (skipReason string, err error) {
	if !ValidAgentRole(heldRole) {
		return fmt.Sprintf("invalid held role %q", heldRole), nil
	}
	projectMax := projectMaxAgentRole(project)
	if CompareRoles(heldRole, projectMax) > 0 {
		return fmt.Sprintf("cannot grant agent role %q: project maximum is %q", heldRole, projectMax), nil
	}
	identity := GetIdentityFromContext(ctx)
	if identity == nil || s.authzService == nil {
		return "reincarnation requires an authenticated requester", nil
	}
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent != nil {
		callerRole, _ := s.callerAgentRoleCeiling(ctx, agentIdent.ID())
		if CompareRoles(heldRole, callerRole) > 0 {
			return fmt.Sprintf("cannot grant agent role %q: requesting agent role is %q", heldRole, callerRole), nil
		}
	}
	dec := s.authzService.CanDelegate(ctx, identity, GrantDescriptor{
		Type:      GrantTypeAgentDelegation,
		AgentRole: string(heldRole),
		ProjectID: agent.ProjectID,
		ScopeType: store.RoleScopeProject,
		ScopeID:   agent.ProjectID,
	})
	if !dec.Allowed {
		if pendingFoldDenyIndeterminate(dec) {
			return "", errPendingReauthIndeterminate
		}
		return "cannot delegate agent role: " + dec.Reason, nil
	}
	ceiling, prov, cErr := s.authzService.SourceEffectCeiling(ctx, identity)
	if cErr != nil {
		cause, structural := ceilingDenyCauseForError(cErr)
		if !structural {
			return "", cErr
		}
		return ceilingSourceDenialMessage(cause), nil
	}
	if _, _, allowed := childRoleWithinCeiling(uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling), heldRole, true); !allowed {
		msg, _ := roleCeilingDenialMessage(uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling), heldRole, "the agent's role")
		return msg, nil
	}
	storedRole, _ := agentRoleAndScopes(agent)
	if agentIdent != nil && heldRole != storedRole {
		descends, dErr := s.requesterDescendsFrom(ctx, agentIdent.ID(), agent)
		if dErr != nil {
			return "", dErr
		}
		if descends {
			return "cannot change the role of an agent you descend from", nil
		}
	}
	return "", nil
}

// evaluateHeldGCPIdentityForReincarnate re-authorizes and resolves a held
// gcp_identity edit against the reincarnation requester and effective target
// broker. A non-nil err signals a transient store/authz fault (caller returns
// 503). A non-empty skipReason leaves gcp_identity pending in PendingSkipped.
func evaluateHeldGCPIdentityForReincarnate(
	ctx context.Context,
	s *Server,
	r *http.Request,
	agent *store.Agent,
	scratch *store.Agent,
	project *store.Project,
	targetBroker *store.RuntimeBroker,
	held *store.GCPIdentityConfig,
) (resolved *store.GCPIdentityConfig, origin store.SAAssignmentOrigin, skipReason string, err error) {
	switch held.MetadataMode {
	case store.GCPMetadataModeBlock:
		return &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeBlock}, "", "", nil
	case store.GCPMetadataModePassthrough:
		broker := targetBroker
		if broker == nil {
			if agent.RuntimeBrokerID == "" {
				return nil, "", "GCP identity passthrough requires a runtime broker", nil
			}
			broker, err = s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil, "", "runtime broker not found for passthrough identity", nil
				}
				return nil, "", "", err
			}
		}
		if d := s.evaluatePassthroughIdentity(ctx, r, broker, agent.ProjectID, SurfacePassthroughReincarnate); d != nil {
			if d.retryable {
				return nil, "", "", errPendingReauthIndeterminate
			}
			return nil, "", d.msg, nil
		}
		probe := *scratch
		probe.AppliedConfig = cloneAppliedConfig(scratch.AppliedConfig)
		if probe.AppliedConfig == nil {
			probe.AppliedConfig = &store.AgentAppliedConfig{}
		}
		probe.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode: store.GCPMetadataModePassthrough,
		}
		if tErr := s.translatePassthroughForSandbox(ctx, r, &probe, broker.ID, project); tErr != nil {
			var denied *passthroughTranslationDenied
			if errors.As(tErr, &denied) {
				if denied.status >= http.StatusInternalServerError {
					return nil, "", "", errPendingReauthIndeterminate
				}
				return nil, "", denied.Error(), nil
			}
			return nil, "", "", tErr
		}
		if probe.AppliedConfig.GCPIdentity != nil && probe.AppliedConfig.GCPIdentity.MetadataMode == store.GCPMetadataModeAssign {
			return probe.AppliedConfig.GCPIdentity, store.SAAssignmentOriginHostPassthroughTranslation, "", nil
		}
		return probe.AppliedConfig.GCPIdentity, "", "", nil
	case store.GCPMetadataModeAssign:
		if held.ServiceAccountID == "" {
			return nil, "", "held GCP identity is missing service_account_id", nil
		}
		sa, gErr := s.store.GetGCPServiceAccount(ctx, held.ServiceAccountID)
		if gErr != nil {
			if errors.Is(gErr, store.ErrNotFound) {
				return nil, "", msgSANotAvailableInProject, nil
			}
			return nil, "", "", gErr
		}
		if !sa.ReachableFromProject(agent.ProjectID) {
			return nil, "", msgSANotAvailableInProject, nil
		}
		if !gcpServiceAccountVerified(sa) {
			return nil, "", identityNotVerifiedMessage(sa), nil
		}
		if d := s.evaluateSAAssignment(ctx, r, sa, agent.ProjectID, SurfaceAgentReincarnate); d != nil {
			if pendingFoldDenyCauses[d.cause] == pendingFoldDenyFault {
				return nil, "", "", errPendingReauthIndeterminate
			}
			return nil, "", d.Error(), nil
		}
		return &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountID:    sa.ID,
			ServiceAccountEmail: sa.Email,
			ProjectID:           sa.ProjectID,
		}, store.SAAssignmentOriginReincarnate, "", nil
	default:
		return nil, "", fmt.Sprintf("invalid held GCP metadata mode %q", held.MetadataMode), nil
	}
}

// applyReincarnatePendingClear removes only the pending keys whose current
// stored value still matches clear's snapshot, preserving any concurrent PATCH
// saves that arrived while the reincarnation was in flight.
func applyReincarnatePendingClear(agent *store.Agent, clear *reincarnatePendingClear) reincarnatePendingClearOutcome {
	var out reincarnatePendingClearOutcome
	if clear == nil || agent == nil || agent.PendingConfig.IsEmpty() {
		return out
	}
	if clear.ExperimentOff {
		out.ExpOff = pendingConfigKeys(agent.PendingConfig)
		agent.PendingConfig = nil
		return out
	}
	rest := agent.PendingConfig.Clone()
	changed := false
	for k, snapRaw := range clear.AppliedConfig {
		if curRaw, ok := rest.Config[k]; ok && bytes.Equal(curRaw, snapRaw) {
			delete(rest.Config, k)
			out.Applied = append(out.Applied, agentConfigKeyPrefix+k)
			changed = true
		}
	}
	for k, snapRaw := range clear.DroppedConfig {
		if curRaw, ok := rest.Config[k]; ok && bytes.Equal(curRaw, snapRaw) {
			delete(rest.Config, k)
			trigger := clear.DroppedTriggers[k]
			if out.Drops == nil {
				out.Drops = map[string][]string{}
			}
			out.Drops[trigger] = append(out.Drops[trigger], agentConfigKeyPrefix+k)
			changed = true
		}
	}
	for k, snapRaw := range clear.Unappliable {
		if curRaw, ok := rest.Config[k]; ok && bytes.Equal(curRaw, snapRaw) {
			delete(rest.Config, k)
			out.Unappliable = append(out.Unappliable, agentConfigKeyPrefix+k)
			changed = true
		}
	}
	if clear.ClearAgentRole != nil && rest.AgentRole == *clear.ClearAgentRole {
		rest.AgentRole = ""
		if clear.RoleSuperseded {
			out.Superseded = append(out.Superseded, "agentRole")
		} else {
			out.Applied = append(out.Applied, "agentRole")
		}
		changed = true
	}
	if clear.ClearGCPIdentity != nil && reflect.DeepEqual(rest.GCPIdentity, clear.ClearGCPIdentity) {
		rest.GCPIdentity = nil
		if clear.GCPSuperseded {
			out.Superseded = append(out.Superseded, "gcp_identity")
		} else {
			out.Applied = append(out.Applied, "gcp_identity")
		}
		changed = true
	}
	if changed {
		agent.PendingConfig = restOrNil(rest)
	}
	sort.Strings(out.Applied)
	sort.Strings(out.Unappliable)
	sort.Strings(out.Superseded)
	for _, keys := range out.Drops {
		sort.Strings(keys)
	}
	return out
}

// auditPendingConfigWithActor emits a pending-config mutation audit record
// attributed to actor (falling back to pendingConfigSystemActor when unset).
func auditPendingConfigWithActor(ctx context.Context, s *Server, agentID string, actor AuditActor, mutationType string, keys []string, trigger string) {
	if len(keys) == 0 {
		return
	}
	summary := struct {
		Keys    []string `json:"keys"`
		Trigger string   `json:"trigger,omitempty"`
	}{Keys: keys, Trigger: trigger}
	after, err := json.Marshal(summary)
	if err != nil {
		after = nil
	}
	rec := &store.MutationAuditRecord{
		MutationType: mutationType,
		TargetType:   "agent",
		TargetID:     agentID,
		AfterSummary: string(after),
	}
	actor.ApplyActor(rec)
	if rec.ActorPrincipalKind == "" {
		rec.ActorPrincipalKind = "system"
		rec.ActorPrincipalID = pendingConfigSystemActor
	}
	s.emitMutationAudit(ctx, rec)
}

// auditReincarnatePendingClearOutcome emits audit records for the pending
// config keys cleared upon reincarnation completion.
func auditReincarnatePendingClearOutcome(ctx context.Context, s *Server, agentID string, actor AuditActor, out reincarnatePendingClearOutcome) {
	if len(out.Applied) > 0 {
		auditPendingConfigWithActor(ctx, s, agentID, actor, mutationTypeAgentPendingConfigApplied, out.Applied, pendingFoldTriggerReincarnate)
	}
	if len(out.Unappliable) > 0 {
		slog.WarnContext(ctx, "pending config: removed stored keys that cannot be applied at reincarnation", "agent_id", agentID, "keys", out.Unappliable)
		auditPendingConfigWithActor(ctx, s, agentID, actor, mutationTypeAgentPendingConfigDiscarded, out.Unappliable, pendingDiscardTriggerUnappliable)
	}
	for _, trigger := range pendingDropTriggers {
		if keys := out.Drops[trigger]; len(keys) > 0 {
			auditPendingConfigWithActor(ctx, s, agentID, actor, mutationTypeAgentPendingConfigDiscarded, keys, trigger)
		}
	}
	if len(out.Superseded) > 0 {
		auditPendingConfigWithActor(ctx, s, agentID, actor, mutationTypeAgentPendingConfigDiscarded, out.Superseded, pendingDiscardTriggerSuperseded)
	}
	if len(out.ExpOff) > 0 {
		auditPendingConfigWithActor(ctx, s, agentID, actor, mutationTypeAgentPendingConfigDiscarded, out.ExpOff, pendingDiscardTriggerExperimentOff)
	}
}
