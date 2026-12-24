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
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// configPatch is the config object of an agent PATCH body: cfg is its
// decoded form, raw the raw object (keys as the request spelled them) and
// present its keys, lower-cased (encoding/json matches field names
// case-insensitively, and the presence checks must agree with it).
//
// A pending edit (store.AgentPendingConfig) is a stored configPatch, so the
// live PATCH and the application of a held edit run the same code:
// applyAgentConfigPatch.
type configPatch struct {
	cfg     *api.ScionConfig
	raw     map[string]json.RawMessage
	present map[string]bool
}

// empty reports whether p names no key.
func (p configPatch) empty() bool {
	return p.cfg == nil || len(p.present) == 0
}

// subset returns the part of p that names only the keys whose table row
// keep accepts. Config keys the table does not know are dropped (they were
// not decoded either). The decoded config is a copy with every other field
// zeroed, so p is left as it was.
func (p configPatch) subset(keep func(agentEditField) bool) configPatch {
	out := configPatch{
		raw:     map[string]json.RawMessage{},
		present: map[string]bool{},
	}
	for rk, rv := range p.raw {
		f, ok := agentConfigEditFieldByLowerKey[strings.ToLower(rk)]
		if !ok || !keep(f) {
			continue
		}
		out.raw[rk] = rv
		out.present[strings.ToLower(rk)] = true
	}
	if p.cfg == nil {
		return out
	}
	// A struct copy, not a JSON round trip: the omitempty tags would turn
	// an explicit empty value (an emptied env map) into an absent one. Env
	// is copied, since the TZ strip edits it in place.
	cp := *p.cfg
	cp.Env = maps.Clone(p.cfg.Env)
	out.cfg = &cp
	v := reflect.ValueOf(out.cfg).Elem()
	for i := 0; i < v.NumField(); i++ {
		k := scionConfigJSONKey(v.Type().Field(i))
		if k == "" || out.present[strings.ToLower(k)] {
			continue
		}
		v.Field(i).Set(reflect.Zero(v.Field(i).Type()))
	}
	return out
}

// envPatch is the key-level env edit decoded from a PATCH's raw "env" JSON
// object: set holds keys with a string value (added or updated), remove holds
// keys explicitly set to JSON null (removed), and keys absent from the object
// are untouched. A missing or top-level-null "env" has present == false and
// edits nothing.
type envPatch struct {
	present bool
	set     map[string]string
	remove  map[string]bool
}

// hasEdits reports whether ep sets or removes any env key (ignoring TZ,
// which config.env never owns and strips).
func (ep envPatch) hasEdits() bool {
	for k := range ep.set {
		if k != agentTZEnvKey {
			return true
		}
	}
	for k := range ep.remove {
		if k != agentTZEnvKey {
			return true
		}
	}
	return false
}

// rawEnvJSON returns the raw JSON value of the "env" key in rawConfig,
// matching encoding/json's case-insensitive fallback when exact "env" is
// absent.
func rawEnvJSON(rawConfig map[string]json.RawMessage) (json.RawMessage, bool) {
	if raw, ok := rawConfig["env"]; ok {
		return raw, true
	}
	var bestKey string
	var bestVal json.RawMessage
	for k, v := range rawConfig {
		if strings.EqualFold(k, "env") && (bestKey == "" || k < bestKey) {
			bestKey = k
			bestVal = v
		}
	}
	if bestKey != "" {
		return bestVal, true
	}
	return nil, false
}

// parseEnvPatch decodes the raw "env" object from rawConfig into an envPatch.
// Absent or top-level-null "env" yields present == false (no-op).
func parseEnvPatch(rawConfig map[string]json.RawMessage) envPatch {
	raw, ok := rawEnvJSON(rawConfig)
	if !ok {
		return envPatch{}
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return envPatch{}
	}
	var m map[string]*string
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return envPatch{}
	}
	ep := envPatch{
		present: true,
		set:     make(map[string]string),
		remove:  make(map[string]bool),
	}
	for k, v := range m {
		if v == nil {
			ep.remove[k] = true
		} else {
			ep.set[k] = *v
		}
	}
	return ep
}

// envPatchFrom parses rawConfig when non-nil, or falls back to cfg.Env when
// called without raw JSON.
func envPatchFrom(rawConfig map[string]json.RawMessage, cfg *api.ScionConfig) envPatch {
	if rawConfig != nil {
		return parseEnvPatch(rawConfig)
	}
	if cfg == nil || cfg.Env == nil {
		return envPatch{}
	}
	return envPatch{
		present: true,
		set:     maps.Clone(cfg.Env),
		remove:  map[string]bool{},
	}
}

// applyEnvPatch returns base with ep's set keys written and remove keys
// deleted. Absent keys are kept unchanged. base is not modified.
func applyEnvPatch(base map[string]string, ep envPatch) map[string]string {
	out := maps.Clone(base)
	if !ep.present {
		return out
	}
	if out == nil && len(ep.set) > 0 {
		out = make(map[string]string, len(ep.set))
	}
	for k, v := range ep.set {
		out[k] = v
	}
	for k := range ep.remove {
		delete(out, k)
	}
	return out
}

// mergeEnvPatches overlays one envPatch onto another (for combining consecutive
// held config.env edits): overlay's sets override earlier sets/removals, and
// overlay's removals override earlier sets.
func mergeEnvPatches(base, overlay envPatch) envPatch {
	if !base.present {
		return overlay
	}
	if !overlay.present {
		return base
	}
	out := envPatch{
		present: true,
		set:     maps.Clone(base.set),
		remove:  maps.Clone(base.remove),
	}
	if out.set == nil {
		out.set = make(map[string]string)
	}
	if out.remove == nil {
		out.remove = make(map[string]bool)
	}
	for k, v := range overlay.set {
		out.set[k] = v
		delete(out.remove, k)
	}
	for k := range overlay.remove {
		delete(out.set, k)
		out.remove[k] = true
	}
	return out
}

// marshalEnvPatch encodes ep as a JSON object preserving explicit null
// removals, or JSON null when ep.present is false.
func marshalEnvPatch(ep envPatch) (json.RawMessage, error) {
	if !ep.present {
		return json.RawMessage("null"), nil
	}
	m := make(map[string]*string, len(ep.set)+len(ep.remove))
	for k, v := range ep.set {
		val := v
		m[k] = &val
	}
	for k := range ep.remove {
		m[k] = nil
	}
	return json.Marshal(m)
}

// withMergedEnv returns a shallow copy of cfg whose Env is base.Env merged
// with ep. Neither cfg nor base is modified.
func withMergedEnv(cfg, base *api.ScionConfig, ep envPatch) *api.ScionConfig {
	if cfg == nil {
		return nil
	}
	var baseEnv map[string]string
	if base != nil {
		baseEnv = base.Env
	}
	cp := *cfg
	cp.Env = applyEnvPatch(baseEnv, ep)
	return &cp
}

// validateAgentConfigPatch runs the agent PATCH's config validation, which
// writes nothing: the harness capability check, the reserved env keys, on
// a hosted hub the member config check (hostedConfigRefusal, so the live
// PATCH and a held edit saved through agent_pending_config.go are refused
// when written), and the thinking-level range. On a failure it writes the
// error response and returns false. A held edit is validated by the same
// call when it is saved; the harness is fixed after create, so the check
// still holds when the edit is applied.
func (s *Server) validateAgentConfigPatch(ctx context.Context, w http.ResponseWriter, agent *store.Agent, cfg *api.ScionConfig, rawConfig map[string]json.RawMessage) bool {
	if isShellAgent(agent) && cfg != nil && strings.TrimSpace(cfg.Task) != "" {
		writeError(w, http.StatusBadRequest, ErrCodeTaskNotSupported, "execution containers do not support an initial task", nil)
		return false
	}
	if cfg != nil {
		if err := api.ValidateDurationLimit("max_duration", cfg.MaxDuration); err != nil {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), map[string]interface{}{
				"field":  "max_duration",
				"fields": map[string]interface{}{"max_duration": err.Error()},
			})
			return false
		}
		if len(cfg.MCPServers) > 0 {
			if err := api.ValidateMCPServers(cfg.MCPServers); err != nil {
				writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), map[string]interface{}{
					"field":  "mcp_servers",
					"fields": map[string]interface{}{"mcp_servers": err.Error()},
				})
				return false
			}
		}
		if err := api.ValidateContexts(cfg.Contexts); err != nil {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), map[string]interface{}{
				"field":  "contexts",
				"fields": map[string]interface{}{"contexts": err.Error()},
			})
			return false
		}
	}
	resolvedHarness, harnessCaps := s.resolveAgentHarnessCapabilities(ctx, agent)
	if issues := validateConfigAgainstHarnessCapabilities(cfg, harnessCaps); len(issues) > 0 {
		ValidationError(w, "Config contains unsupported fields for harness "+resolvedHarness, map[string]interface{}{
			"harness": resolvedHarness,
			"fields":  issues,
		})
		return false
	}
	// config.env never adds, changes or removes a reserved control-plane
	// key (SCION_*, GCE_METADATA_*; secret.IsReservedEnvTarget, the helper
	// the env submit and env-secret refusals use): the SCION_METADATA_*
	// keys carry the hub's own GCP identity decision to the broker. The only
	// exception is the exact names in patchableReservedEnvKeys, the
	// user-facing auto-expose keys (patchReservedEnvKey). A key stored with
	// the agent may be sent back byte-identical, except the native Cloud Run
	// marker, which is always refused when set (removing it with null is
	// allowed). Keys absent from the patch are preserved untouched. The
	// stored env compared is the one this request read, and the write is a
	// compare-and-set on that same state version, so a concurrent change of
	// it makes the write fail instead.
	var stored map[string]string
	if agent != nil && agent.AppliedConfig != nil {
		stored = agent.AppliedConfig.Env
	}
	ep := envPatchFrom(rawConfig, cfg)
	if key := reservedEnvEditKey(stored, ep); key != "" {
		ValidationError(w, "config.env may not add, change or remove a key reserved for scion's own control-plane environment variables", map[string]interface{}{
			"field": "env",
			"value": key,
		})
		return false
	}
	// On a hosted hub the config a member stores may not name host
	// resources (hostedguard), as at create; a stored edit would otherwise
	// be refused only at the agent's next dispatch. Env entries sent back
	// unchanged from the stored env are not checked: a caller may echo keys
	// the hub wrote itself (a trigger-created agent's SCION_TRIGGER_* keys,
	// persisted resolved env). Explicit null removals are not checked.
	if !s.workstation {
		if err := hostedConfigRefusal(withChangedEnvOnly(cfg, stored, ep), hostedRuntimeKind(ctx, s.store, agent)); err != nil {
			writeRuntimeTargetRefusal(w, err)
			return false
		}
	}
	if cfg.ThinkingLevel != nil {
		if tl := *cfg.ThinkingLevel; tl < 0 || tl > 100 {
			BadRequest(w, "thinking_level must be between 0 and 100")
			return false
		}
	}
	if ceilings := s.agentLimitCeilings(); !ceilings.IsEmpty() {
		if v := validateScionConfigAgainstCeilings(cfg, ceilings); v != nil {
			writeLimitCeilingRefusal(w, v)
			return false
		}
	}
	if s.telemetryEnforced() {
		patchCfg := withChangedEnvOnly(cfg, stored, ep)
		if agentHasStoredTelemetryFalse(agent) && patchCfg != nil && patchCfg.Telemetry != nil && patchCfg.Telemetry.Enabled != nil && !*patchCfg.Telemetry.Enabled {
			cp := *patchCfg
			cp.Telemetry = nil
			patchCfg = &cp
		}
		if field, disabled := configDisablesTelemetry(patchCfg); disabled {
			writeTelemetryEnforcedRefusal(w, field)
			return false
		}
	}
	return s.validateUnlimitedCounts(ctx, w, agent, cfg)
}

// withChangedEnvOnly returns cfg with its env narrowed to the entries in ep.set
// that add or change a value against stored, the agent's stored env, for the
// hosted member config check of an edit. Explicit null removals (ep.remove)
// are excluded so removing a key is never refused. Other fields are kept. cfg
// is not modified.
func withChangedEnvOnly(cfg *api.ScionConfig, stored map[string]string, ep envPatch) *api.ScionConfig {
	if cfg == nil {
		return cfg
	}
	if !ep.present || len(ep.set) == 0 {
		if len(cfg.Env) == 0 {
			return cfg
		}
		cp := *cfg
		cp.Env = nil
		return &cp
	}
	cp := *cfg
	cp.Env = make(map[string]string, len(ep.set))
	for k, v := range ep.set {
		if sv, ok := stored[k]; ok && sv == v {
			continue
		}
		cp.Env[k] = v
	}
	return &cp
}

// withoutHostedEnvEchoes returns ep without the set entries a hosted hub
// keeps out of the agent's inline config on an edit: an entry sent back
// unchanged from storedEnv (the agent's env before the edit) that the inline
// config did not hold and that the member config check would refuse. Such an
// entry was written by the hub (a trigger-created agent's SCION_TRIGGER_*
// keys, persisted resolved env); it still reaches the broker through the
// agent's env, and kept in the inline config it would be refused at the
// agent's next dispatch (hostedConfigPrecheck). ep is not modified.
func withoutHostedEnvEchoes(ep envPatch, storedEnv map[string]string, oldInline *api.ScionConfig) envPatch {
	if !ep.present || len(ep.set) == 0 {
		return ep
	}
	var inlineEnv map[string]string
	if oldInline != nil {
		inlineEnv = oldInline.Env
	}
	var drop []string
	for k, v := range ep.set {
		if sv, ok := storedEnv[k]; !ok || sv != v {
			continue
		}
		if _, ok := inlineEnv[k]; ok {
			continue
		}
		if hostedguard.CheckMemberEnv(map[string]string{k: v}, hostedguard.Origin{Kind: hostedguard.OriginAgentConfig}) == nil {
			continue
		}
		drop = append(drop, k)
	}
	if len(drop) == 0 {
		return ep
	}
	out := envPatch{
		present: ep.present,
		set:     maps.Clone(ep.set),
		remove:  maps.Clone(ep.remove),
	}
	for _, k := range drop {
		delete(out.set, k)
	}
	return out
}

// patchableReservedEnvKeys are the reserved env keys (by exact name, never
// a prefix) that config.env may add, change or remove: those
// api.MemberSettableEnv lists for agent config edits, the user-facing
// auto-expose keys, which the configure page sends and sciontool reads (the
// same set as autoExposeEnvKeys). Their values are not validated here:
// sciontool parses them leniently. A name is added there only with a test
// that patches it.
var patchableReservedEnvKeys = api.MemberSettableEnvNames(api.MemberEnvEdit)

// patchReservedEnvKey reports whether k is a reserved key a config patch
// must not add, change or remove.
func patchReservedEnvKey(k string) bool {
	return secret.IsReservedEnvTarget(k) && !patchableReservedEnvKeys[k]
}

// reservedEnvEditKey returns, in sorted order, the first reserved env key
// (patchReservedEnvKey) that ep would add, change or remove against stored,
// or "". The native Cloud Run marker counts whenever ep sets it, and its
// explicit null removal does not. An absent ep edits nothing. Only key names
// are returned, never values.
func reservedEnvEditKey(stored map[string]string, ep envPatch) string {
	if !ep.present {
		return ""
	}
	var keys []string
	for k, v := range ep.set {
		if !patchReservedEnvKey(k) {
			continue
		}
		if sv, ok := stored[k]; k == envNativeCloudRun || !ok || sv != v {
			keys = append(keys, k)
		}
	}
	for k := range ep.remove {
		// Removing the marker is allowed: it is refused whenever set, so
		// dropping it is the only edit that leaves an env holding it.
		if k != envNativeCloudRun && patchReservedEnvKey(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	return keys[0]
}

// validateUnlimitedCounts refuses a change of a count limit to Unlimited (0)
// that the agent's broker cannot apply (ptone/scion#5605): 422 with the
// per-field reasons, or 503 when the broker record cannot be read. Only a
// change counts, against the value the agent's next run would otherwise
// use: with held edits on, the applied inline config overlaid by the
// pending config, except that a count limit pending as 0 counts at its
// applied value (unlimitedCheckBase); with them off, pending rows are
// inert, so the applied inline config alone. The broker is looked up only when there is such a
// change. It runs for the live PATCH and for the held save alike.
func (s *Server) validateUnlimitedCounts(ctx context.Context, w http.ResponseWriter, agent *store.Agent, cfg *api.ScionConfig) bool {
	var applied *api.ScionConfig
	if agent != nil && agent.AppliedConfig != nil {
		applied = agent.AppliedConfig.InlineConfig
	}
	base := applied
	if s.heldEditsEnabled() {
		base = unlimitedCheckBase(agent, applied)
	}
	fields, err := s.unlimitedCountRefusal(ctx, agent, cfg, base)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"The agent's runtime broker could not be read to check that it supports Unlimited; retry", nil)
		return false
	}
	if len(fields) == 0 {
		return true
	}
	details := make(map[string]interface{}, len(fields))
	for k, v := range fields {
		details[k] = v
	}
	writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
		"Unlimited is not supported for this agent's runtime broker; reload the page, or upgrade the broker",
		map[string]interface{}{"fields": details})
	return false
}

// configPatchResult is what applyAgentConfigPatch did: the warnings for the
// response, and the changed keys split by when they take effect (see
// configEditDisposition).
type configPatchResult struct {
	warnings           []string
	applied            []string
	heldForReincarnate []string
}

// stripConfigEnvTZ removes TZ from cfg's env: config.env never sets the
// agent timezone; explicitTimezone does. It reports whether a non-empty TZ
// was dropped, which the response warns about (an empty value is a marker
// the configure page may round-trip, so it is dropped silently).
func stripConfigEnvTZ(cfg *api.ScionConfig) bool {
	if cfg == nil {
		return false
	}
	v, ok := cfg.Env[agentTZEnvKey]
	if !ok {
		return false
	}
	delete(cfg.Env, agentTZEnvKey)
	return v != ""
}

// stripEnvPatchTZ removes TZ from both ep and cfg's env. It reports whether
// a non-empty TZ value was dropped.
func stripEnvPatchTZ(ep *envPatch, cfg *api.ScionConfig) bool {
	warned := false
	if ep != nil {
		if v, ok := ep.set[agentTZEnvKey]; ok {
			delete(ep.set, agentTZEnvKey)
			if v != "" {
				warned = true
			}
		}
		delete(ep.remove, agentTZEnvKey)
	}
	if stripConfigEnvTZ(cfg) {
		warned = true
	}
	return warned
}

// applyAgentConfigPatch writes an agent PATCH's config object into the
// agent's applied config, in memory: the caller persists the agent. It is
// the single apply path of config edits, for a live PATCH and for a held
// edit applied later (foldPendingConfig). p must have passed
// validateAgentConfigPatch. canAttachEnv is whether the caller who sent the
// edit could read the agent's env (canViewAgentEnv): it gates the env
// removal rules. supFor yields the agent's broker start support; it is
// called only when the disposition depends on the broker (a
// provision-rendered key, a clear or a removal changes), and its error is
// returned with the agent's in-memory writes left for the caller to
// discard.
func (s *Server) applyAgentConfigPatch(ctx context.Context, agent *store.Agent, p configPatch, canAttachEnv bool, supFor brokerSupportSource) (configPatchResult, error) {
	var res configPatchResult
	if agent.AppliedConfig == nil {
		agent.AppliedConfig = &store.AgentAppliedConfig{}
	}
	cfg := p.cfg
	ep := envPatchFrom(p.raw, cfg)
	var modelSize string
	var modelThinkingLevel *int
	if cfg.Model != "" {
		// Resolved here, ahead of both recordExplicitEdits and the live
		// write below, so both compare/store the same resolved value
		// the requester's alias (if any) maps to -- not the raw alias
		// they typed. This also ensures InlineConfig (set later)
		// carries the resolved value.
		// The size alias, if any, is taken first: it replaces the
		// recorded size with the model below, so an explicit ID
		// clears it. Declined limitation (#5502 review M2):
		// CreateInputs records the resolved model, not the alias, so
		// a reincarnation after this PATCH re-derives no size. The
		// badge is display-only, and keeping the alias would change
		// the reincarnate explicit-input contract.
		modelSize = config.ModelSizeAlias(cfg.Model)
		resolved := s.resolveModelAliasWithLevelForAgent(ctx, agent, cfg.Model)
		cfg.Model = resolved.Model
		modelThinkingLevel = resolved.ThinkingLevel
	}

	// old is a snapshot of the live config exactly as it stood before
	// any of the writes below, for recordExplicitEdits' diff (Option C,
	// ptone/scion#2493, invariant E). Taken after thinking-level
	// validation and model-alias resolution (pure reads) but before the
	// first assignment into agent.AppliedConfig itself.
	old := *agent.AppliedConfig

	// The TZ strip runs here, between the `old` snapshot above and the
	// recordExplicitEdits call below -- never after it. See
	// recordExplicitEdits' doc comment for why.
	if stripEnvPatchTZ(&ep, cfg) {
		res.warnings = append(res.warnings, configEnvTZIgnoredWarning)
	}
	// Compute post-PATCH alias/thinking-level delta before recordExplicitEdits
	// mutates agent.AppliedConfig.CreateInputs (shared by live and held paths).
	aliasDelta := evalAliasPatchDelta(
		aliasPatchState{
			modelSize:          old.ModelSize,
			modelThinkingLevel: old.ModelThinkingLevel,
			thinkingLevel:      old.ThinkingLevel,
			thinkingExplicit:   thinkingLevelExplicit(&old),
		},
		cfg.Model != "", modelSize, modelThinkingLevel,
		p.present["thinking_level"], cfg.ThinkingLevel,
	)

	// canAttachEnv is the same attach-equivalent-access gate the GET
	// response's Env redaction uses (ResponseView). A caller who fails
	// it never saw the live Env to begin with -- see recordExplicitEdits'
	// env-removal gate. It also gates the env removals below
	// (removedConfigEntries, nextClearedFields).
	if agent.AppliedConfig.CreateInputs != nil {
		recordExplicitEdits(agent.AppliedConfig.CreateInputs, &old, cfg, p.present, ep,
			dispatchImageRegistry(s.GetDispatcher(), agent), canAttachEnv, aliasDelta.thinkingLevelBecomesExplicit)
	}

	if cfg.Image != "" {
		agent.AppliedConfig.Image = cfg.Image
	}
	if cfg.Model != "" {
		agent.AppliedConfig.Model = cfg.Model
		agent.AppliedConfig.ModelSize = modelSize
		agent.AppliedConfig.ModelThinkingLevel = modelThinkingLevel
	}
	// Thinking level is applied only when the request names it; an
	// explicit null unsets it, an absent key leaves it alone.
	if p.present["thinking_level"] {
		agent.AppliedConfig.ThinkingLevel = cfg.ThinkingLevel
	}
	// Task is applied only when the request names it; an explicit null or
	// empty string clears the stored task, an absent key leaves it alone.
	if p.present["task"] {
		agent.AppliedConfig.Task = cfg.Task
	}
	if cfg.AuthSelectedType != "" {
		agent.AppliedConfig.HarnessAuth = cfg.AuthSelectedType
	}
	if ep.present {
		// Merge env by key (ptone/scion#5599): keys in ep.set are written,
		// keys in ep.remove (explicit null) are deleted, and keys absent
		// from the request are preserved unchanged. AppliedConfig.Env is a
		// fresh copy, so the auto-expose resolution below never leaks a
		// derived value into InlineConfig.Env.
		agent.AppliedConfig.Env = applyEnvPatch(old.Env, ep)
		project, err := s.store.GetProject(ctx, agent.ProjectID)
		if err != nil {
			slog.WarnContext(ctx, "applyAgentUpdate: project lookup failed; auto-expose project tier not re-derived",
				"agent", agent.ID, "project", agent.ProjectID, "error", err)
			project = nil
		}
		applyPatchAutoExposeEnv(agent.AppliedConfig, &old, project, ep)
	}
	dropEchoedInlineImage(cfg, &old, dispatchImageRegistry(s.GetDispatcher(), agent))
	// Start from the live InlineConfig and overlay only the keys the
	// request names (ptone/scion#3901). For env, merge by key against
	// old.InlineConfig.Env (ptone/scion#5599) so absent keys are preserved.
	// The harness cannot change here: harness and harness_config are
	// fixed keys, refused when they would change. So the harness check of
	// validateAgentConfigPatch covers every key the request sends, and
	// kept keys are left as they were.
	inlineEP := ep
	if !s.workstation {
		inlineEP = withoutHostedEnvEchoes(ep, old.Env, old.InlineConfig)
	}
	effectiveCfg := withMergedEnv(cfg, old.InlineConfig, inlineEP)
	merged := mergePresentInlineFields(old.InlineConfig, effectiveCfg, p.present)
	agent.AppliedConfig.InlineConfig = merged
	// provision, cleared and removed are computed once and drive both
	// the reincarnation warnings and the disposition, so a key warned
	// as taking effect at the next reincarnation is the key reported
	// held for it. storedInline fills Task from old.Task when the task
	// was set at creation (only on AppliedConfig.Task) so clearing it is
	// detected as a change and reported in disposition.
	storedInline := appliedInlineWithTask(&old)
	if agentProvisionFailed(agent) {
		// Nothing was provisioned on the broker yet: the first start
		// provisions from scratch using the updated inline config, so
		// every changed key applies directly without waiting for a
		// reincarnation or needing start-time re-render/clear hints
		// (ptone/scion#7546).
		res.applied, res.heldForReincarnate = configEditDisposition(p.raw, effectiveCfg, storedInline, nil, nil, nil)
	} else {
		provision, cleared := reincarnateOnlyConfigEdits(p.raw, effectiveCfg, storedInline)
		removed := removedConfigEntries(old.InlineConfig, effectiveCfg, p.present, canAttachEnv)
		// The broker's start-time merge keeps a previous value the inline
		// config leaves empty; the cleared paths it sends with each start
		// let the broker remove them (ptone/scion#3906).
		merged.ClearedFields = nextClearedFields(old.InlineConfig, effectiveCfg, p.raw, cleared, canAttachEnv)
		// The provision-rendered keys changed since creation, which a
		// broker with changedFields re-renders at start; for such a broker
		// they take effect at the next start, not at the next
		// reincarnation (ptone/scion#3982).
		merged.ChangedFields = nextChangedFields(old.InlineConfig, provision)
		// A resources edit that drops a stored sub-field is recorded above
		// as a resources.<sub-field> clear (ptone/scion#5676); it counts as a
		// clear of config.resources, which a broker with
		// clearedResourceSubfields applies at the next start.
		resDropped := droppedResourceSubPaths(old.InlineConfig, effectiveCfg, p.present)
		cleared = withDroppedResourcesSubField(cleared, old.InlineConfig, effectiveCfg, p.present)
		// A broker with clearedFields applies the clears recorded above at
		// the next start (ptone/scion#4890), so only the rest are held.
		// What is reported applied follows what was recorded above. With
		// none of these, the disposition does not depend on the broker.
		var sup brokerStartSupport
		if len(provision) > 0 || len(cleared) > 0 || len(removed) > 0 {
			var err error
			if sup, err = supFor(); err != nil {
				return res, err
			}
		}
		provision = sup.heldProvisionEdits(provision, old.InlineConfig, effectiveCfg, merged.ClearedFields)
		cleared = sup.heldClearEdits(cleared, merged.ClearedFields, droppedEnvKeys(old.InlineConfig, effectiveCfg, p.present), resDropped)
		removed = sup.heldRemovals(removed, merged.ClearedFields)
		res.warnings = append(res.warnings, sup.reincarnateOnlyEditWarnings(provision, cleared)...)
		res.warnings = append(res.warnings, removedEntriesWarnings(removed)...)
		res.applied, res.heldForReincarnate = configEditDisposition(p.raw, effectiveCfg, storedInline, provision, cleared, removed)
	}
	// A model PATCH between aliases that share a base model ID (e.g.
	// antigravity xl -> large) changes ModelSize / ModelThinkingLevel even
	// though resolved Model is unchanged; report config.model as applied.
	if aliasDelta.modelAliasChanged &&
		!slices.Contains(res.applied, agentConfigKeyPrefix+"model") &&
		!slices.Contains(res.heldForReincarnate, agentConfigKeyPrefix+"model") {
		res.applied = append(res.applied, agentConfigKeyPrefix+"model")
		sort.Strings(res.applied)
	}
	return res, nil
}

// appliedInlineWithTask returns ac.InlineConfig, or a shallow copy with Task
// populated from ac.Task when ac.Task is non-empty and InlineConfig.Task is
// empty (as happens when a task was set via CreateAgentRequest.Task rather
// than config.task). Used as the stored baseline for PATCH diff/disposition
// and held-edit classification so clearing a create-time task is detected.
func appliedInlineWithTask(ac *store.AgentAppliedConfig) *api.ScionConfig {
	if ac == nil {
		return nil
	}
	if ac.Task == "" || (ac.InlineConfig != nil && ac.InlineConfig.Task != "") {
		return ac.InlineConfig
	}
	var cp api.ScionConfig
	if ac.InlineConfig != nil {
		cp = *ac.InlineConfig
	}
	cp.Task = ac.Task
	return &cp
}

// unlimitedCheckBase is the base validateUnlimitedCounts compares a request
// with when held edits are on: the agent's next-run inline config
// (effectiveNextRunInline), but with each count limit pending as 0 taken
// from applied instead. A pending 0 may be waiting for a broker that can
// apply it (foldKeep), so it is not known to be the next run's value, and a
// request that sends 0 again must still be checked against the broker:
// otherwise a PATCH of an agent with no container would write the 0 to the
// applied config and report it applied on a broker that keeps the inherited
// limit. On a capable broker the extra check refuses nothing.
func unlimitedCheckBase(agent *store.Agent, applied *api.ScionConfig) *api.ScionConfig {
	base := effectiveNextRunInline(agent)
	if agent.PendingConfig.IsEmpty() {
		return base
	}
	p := pendingConfigPatch(agent.PendingConfig)
	if base == nil {
		base = &api.ScionConfig{}
	}
	var appliedTurns, appliedCalls *int
	if applied != nil {
		appliedTurns, appliedCalls = applied.MaxTurns, applied.MaxModelCalls
	}
	if p.present["max_turns"] && api.IsUnlimitedCount(p.cfg.MaxTurns) {
		base.MaxTurns = api.CloneIntPtr(appliedTurns)
	}
	if p.present["max_model_calls"] && api.IsUnlimitedCount(p.cfg.MaxModelCalls) {
		base.MaxModelCalls = api.CloneIntPtr(appliedCalls)
	}
	return base
}
