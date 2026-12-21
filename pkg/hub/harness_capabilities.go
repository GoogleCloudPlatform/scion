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
	"log/slog"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func canonicalHarnessName(name string) string {
	return store.CanonicalHarnessName(name)
}

func (s *Server) resolveHarnessTypeFromConfigRef(ctx context.Context, projectID, configRef string) string {
	return s.resolveHarnessTypeFromConfigRefMemo(ctx, projectID, configRef, nil)
}

// harnessTypeMemo memoizes harness-config lookups for one request. A
// project-scope result depends on the project and the reference, a
// global-scope result on the reference alone, so a global harness-config
// shared by agents in many projects is read once, not once per project.
type harnessTypeMemo struct {
	project map[harnessRefKey]string
	global  map[string]string
}

// harnessRefKey identifies one project-scope harness-config lookup.
type harnessRefKey struct{ projectID, ref string }

func newHarnessTypeMemo() *harnessTypeMemo {
	return &harnessTypeMemo{project: map[harnessRefKey]string{}, global: map[string]string{}}
}

// projectTable and globalTable return the memo's tables, nil for a nil memo.
func (m *harnessTypeMemo) projectTable() map[harnessRefKey]string {
	if m == nil {
		return nil
	}
	return m.project
}

func (m *harnessTypeMemo) globalTable() map[string]string {
	if m == nil {
		return nil
	}
	return m.global
}

// memoized returns table[key], calling load and storing its result on a
// miss. A nil table (no memo) always calls load and stores nothing.
func memoized[K comparable](table map[K]string, key K, load func() string) string {
	if table == nil {
		return load()
	}
	if h, ok := table[key]; ok {
		return h
	}
	h := load()
	table[key] = h
	return h
}

// harnessTypeOfConfig returns the harness type a stored harness-config
// names, or "" for none (also for a lookup error or a missing record).
func harnessTypeOfConfig(hc *store.HarnessConfig, err error) string {
	if err != nil || hc == nil {
		return ""
	}
	if h := canonicalHarnessName(hc.Harness); h != "" {
		return h
	}
	if inferred := inferHarnessFromName(hc.Harness); inferred != "" {
		return inferred
	}
	return hc.Harness
}

// resolveHarnessTypeFromConfigRefMemo is resolveHarnessTypeFromConfigRef
// with an optional per-request memo (nil = no memo).
func (s *Server) resolveHarnessTypeFromConfigRefMemo(ctx context.Context, projectID, configRef string, memo *harnessTypeMemo) string {
	configRef = strings.TrimSpace(configRef)
	if configRef == "" {
		return ""
	}
	if h := canonicalHarnessName(configRef); h != "" {
		return h
	}

	// The scopes in dispatch's order (resolveHarnessConfigBySlug).
	for _, sc := range s.harnessConfigLookupScopes(projectID) {
		var h string
		if sc.scope == store.HarnessConfigScopeGlobal {
			h = memoized(memo.globalTable(), configRef, func() string {
				return harnessTypeOfConfig(s.store.GetHarnessConfigBySlug(ctx, configRef, store.HarnessConfigScopeGlobal, ""))
			})
		} else {
			h = memoized(memo.projectTable(), harnessRefKey{projectID, configRef}, func() string {
				return harnessTypeOfConfig(s.store.GetHarnessConfigBySlug(ctx, configRef, store.HarnessConfigScopeProject, projectID))
			})
		}
		if h != "" {
			return h
		}
	}

	return inferHarnessFromName(configRef)
}

// resolveAgentHarnessType resolves the agent's harness type live from its
// configuration: inline harness, then its harness-config references. Callers
// that want the agent's effective harness (stamped harness at create first,
// then live config resolution) use effectiveAgentHarnessType instead.
func (s *Server) resolveAgentHarnessType(ctx context.Context, agent *store.Agent) string {
	return s.resolveAgentHarnessTypeMemo(ctx, agent, nil)
}

// inlineHarnessType returns the harness named by ac's inline config,
// canonicalized, or "".
func inlineHarnessType(ac *store.AgentAppliedConfig) string {
	if ac == nil || ac.InlineConfig == nil || ac.InlineConfig.Harness == "" {
		return ""
	}
	if h := canonicalHarnessName(ac.InlineConfig.Harness); h != "" {
		return h
	}
	return ac.InlineConfig.Harness
}

// resolveAgentHarnessTypeMemo is resolveAgentHarnessType with an optional
// per-request memo of harness-config lookups (nil = no memo). With a memo,
// agents that share a harness-config reference cost one lookup chain
// between them, not one each.
func (s *Server) resolveAgentHarnessTypeMemo(ctx context.Context, agent *store.Agent, memo *harnessTypeMemo) string {
	if agent == nil {
		return "generic"
	}

	if h := inlineHarnessType(agent.AppliedConfig); h != "" {
		return h
	}

	var refs []string
	if agent.AppliedConfig != nil {
		refs = append(refs, agent.AppliedConfig.HarnessConfig)
		if agent.AppliedConfig.InlineConfig != nil {
			refs = append(refs, agent.AppliedConfig.InlineConfig.HarnessConfig)
		}
	}
	refs = append(refs, agent.HarnessConfig)

	for _, ref := range refs {
		if h := s.resolveHarnessTypeFromConfigRefMemo(ctx, agent.ProjectID, ref, memo); h != "" {
			return h
		}
	}

	return "generic"
}

// storedAgentHarness returns the agent's harness type from its own record,
// without a store lookup: the harness stamped at create
// (AppliedConfig.Harness), else an inline harness, canonicalized as
// resolveAgentHarnessType does. It returns "" when the record alone does
// not name it, which is the case for an agent created before the stamp
// that names its harness only through a harness-config reference.
func storedAgentHarness(agent *store.Agent) string {
	if agent == nil || agent.AppliedConfig == nil {
		return ""
	}
	if agent.AppliedConfig.Harness != "" {
		if h := canonicalHarnessName(agent.AppliedConfig.Harness); h != "" {
			return h
		}
		return agent.AppliedConfig.Harness
	}
	return inlineHarnessType(agent.AppliedConfig)
}

// stampAgentHarness records the agent's harness type on
// AppliedConfig.Harness at create, unless already set: an inline harness
// first (as resolveAgentHarnessType), then the harness of resolvedHC, the
// hub harness-config create resolved and stamped by ID (the one the broker
// hydrates, possibly from the template default), then
// resolveAgentHarnessType. A harness that does not resolve (the "generic"
// fallback) is not stamped, so a later read resolves it again.
func (s *Server) stampAgentHarness(ctx context.Context, agent *store.Agent, resolvedHC *store.HarnessConfig) {
	if agent == nil || agent.AppliedConfig == nil || agent.AppliedConfig.Harness != "" {
		return
	}
	h := inlineHarnessType(agent.AppliedConfig)
	if h == "" {
		h = harnessTypeOfConfig(resolvedHC, nil)
	}
	if h == "" {
		h = s.resolveAgentHarnessType(ctx, agent)
	}
	if h != "generic" {
		agent.AppliedConfig.Harness = h
	}
}

// effectiveAgentHarnessType resolves the agent's underlying harness type:
// the harness stamped on the agent at create (storedAgentHarness), else the
// type its harness-config references resolve to (resolveAgentHarnessType).
// Single-agent capability resolution, list badges and suspend eligibility
// share this resolver so catalog changes after create cannot split them
// (ptone/scion#8227).
func (s *Server) effectiveAgentHarnessType(ctx context.Context, agent *store.Agent) string {
	return s.effectiveAgentHarnessTypeMemo(ctx, agent, nil)
}

// effectiveAgentHarnessTypeMemo is effectiveAgentHarnessType with an optional
// per-request memo of harness-config lookups (nil = no memo).
func (s *Server) effectiveAgentHarnessTypeMemo(ctx context.Context, agent *store.Agent, memo *harnessTypeMemo) string {
	if h := storedAgentHarness(agent); h != "" {
		return h
	}
	return s.resolveAgentHarnessTypeMemo(ctx, agent, memo)
}

// agentNamesHarness reports whether agent carries any harness type or
// harness-config reference on its record (the same fields
// effectiveAgentHarnessType inspects).
func agentNamesHarness(agent *store.Agent) bool {
	if agent == nil {
		return false
	}
	if storedAgentHarness(agent) != "" || strings.TrimSpace(agent.HarnessConfig) != "" {
		return true
	}
	if agent.AppliedConfig == nil {
		return false
	}
	if strings.TrimSpace(agent.AppliedConfig.HarnessConfig) != "" {
		return true
	}
	return agent.AppliedConfig.InlineConfig != nil && strings.TrimSpace(agent.AppliedConfig.InlineConfig.HarnessConfig) != ""
}

// effectiveAgentModelSize returns the model size alias for agent: the value
// stamped on AppliedConfig.ModelSize, or — when neither ModelSize nor an
// explicit AppliedConfig.Model was recorded and resolvedHarness is known —
// the size alias of that harness's built-in default model (e.g. "auto"). An
// agent with an explicit concrete model ID (AppliedConfig.Model != "" and
// ModelSize == "") returns "".
func effectiveAgentModelSize(agent *store.Agent, resolvedHarness string) string {
	if agent == nil {
		return ""
	}
	if agent.AppliedConfig != nil {
		if agent.AppliedConfig.ModelSize != "" {
			return agent.AppliedConfig.ModelSize
		}
		if agent.AppliedConfig.Model != "" {
			return ""
		}
	}
	if resolvedHarness == "" {
		return ""
	}
	return config.ModelSizeAlias(harness.DefaultModel(resolvedHarness))
}

func agentBadgeHarness(agent *store.Agent, resolved string) string {
	if !agentNamesHarness(agent) {
		return ""
	}
	if resolved == "generic" && !strings.EqualFold(storedAgentHarness(agent), "generic") {
		return ""
	}
	return resolved
}

// setAgentListBadges sets Harness, HarnessVendor and ModelSize on every item of
// an agent list and returns the per-request harness lookup memo so opt-in list
// capability enrichment (include=capabilities) can reuse it without extra
// store reads. The harness comes from effectiveAgentHarnessTypeMemo: no store
// lookup when storedAgentHarness names it, and otherwise at most one lookup
// per distinct project-scope (project, reference) and one per distinct
// global-scope reference across the list.
func (s *Server) setAgentListBadges(ctx context.Context, agents []AgentWithCapabilities) *harnessTypeMemo {
	var memo *harnessTypeMemo
	for i := range agents {
		a := &agents[i].Agent
		if storedAgentHarness(a) == "" && memo == nil {
			memo = newHarnessTypeMemo()
		}
		resolved := s.effectiveAgentHarnessTypeMemo(ctx, a, memo)
		badgeHarness := agentBadgeHarness(a, resolved)
		agents[i].Harness = badgeHarness
		agents[i].HarnessVendor = harness.Vendor(resolved)
		agents[i].ModelSize = effectiveAgentModelSize(a, badgeHarness)
	}
	return memo
}

// populateAgentListCapabilities sets ResolvedHarness and HarnessCapabilities
// on every item of a full-view agent list when include=capabilities is
// requested, reusing memo from setAgentListBadges so no store lookup runs
// twice.
func (s *Server) populateAgentListCapabilities(ctx context.Context, agents []AgentWithCapabilities, memo *harnessTypeMemo) {
	for i := range agents {
		a := &agents[i].Agent
		if storedAgentHarness(a) == "" && memo == nil {
			memo = newHarnessTypeMemo()
		}
		agents[i].ResolvedHarness = s.effectiveAgentHarnessTypeMemo(ctx, a, memo)
	}
	setAgentListCapabilities(agents)
}

type listCapsKey struct {
	harness string
	named   bool
}

// agentHarnessCapabilities returns the capability matrix for agent at
// resolvedHarness. When the agent's record names no harness or harness-config
// at all (!agentNamesHarness), session resume is reported as supported
// (SupportYes) so GET and full-view list responses match suspend eligibility,
// which only rejects suspend when a configured harness explicitly declares
// SupportNo (ptone/scion#8227).
func agentHarnessCapabilities(agent *store.Agent, resolvedHarness string) api.HarnessAdvancedCapabilities {
	h, ok := harness.Lookup(resolvedHarness)
	if !ok && resolvedHarness != "" {
		var agentID string
		if agent != nil {
			agentID = agent.ID
		}
		slog.Warn("unknown harness type when resolving capabilities; falling back to generic harness",
			"harness", resolvedHarness, "agent_id", agentID)
	}
	caps := h.AdvancedCapabilities()
	if !agentNamesHarness(agent) {
		caps.Resume = api.CapabilityField{Support: api.SupportYes}
	}
	return caps
}

// setAgentListCapabilities populates HarnessCapabilities on every item of a
// full-view agent list from its already-resolved ResolvedHarness, memoizing
// capability parsing per distinct (harness, named) pair across the list while
// giving each agent its own struct copy so callers cannot mutate siblings.
func setAgentListCapabilities(agents []AgentWithCapabilities) {
	var capsByKey map[listCapsKey]api.HarnessAdvancedCapabilities
	for i := range agents {
		resolved := agents[i].ResolvedHarness
		if resolved == "" {
			continue
		}
		if capsByKey == nil {
			capsByKey = make(map[listCapsKey]api.HarnessAdvancedCapabilities)
		}
		key := listCapsKey{harness: resolved, named: agentNamesHarness(&agents[i].Agent)}
		caps, ok := capsByKey[key]
		if !ok {
			caps = agentHarnessCapabilities(&agents[i].Agent, resolved)
			capsByKey[key] = caps
		}
		copied := caps
		agents[i].HarnessCapabilities = &copied
	}
}

func (s *Server) resolveAgentHarnessCapabilities(ctx context.Context, agent *store.Agent) (string, api.HarnessAdvancedCapabilities) {
	resolvedHarness := s.effectiveAgentHarnessType(ctx, agent)
	return resolvedHarness, agentHarnessCapabilities(agent, resolvedHarness)
}

// resolveModelAliasForAgent resolves a model size alias (e.g. "extra-large")
// to a concrete model name (e.g. "fable") using the agent's harness config's
// model_aliases map. See resolveModelAliasWithLevelForAgent for the tier order
// and pairing rule.
func (s *Server) resolveModelAliasForAgent(ctx context.Context, agent *store.Agent, model string) string {
	return s.resolveModelAliasWithLevelForAgent(ctx, agent, model).Model
}

// resolveModelAliasWithLevelForAgent resolves a model alias to both a
// concrete model name and optional canonical thinking level using the agent's
// harness config. Each candidate table pairs its own model_aliases and
// model_alias_thinking_levels (stored by ID, stored by slug, or built-in
// defaults) so a record stamped with suffixed model_aliases and no levels
// never borrows built-in levels, while a stale stored table lacking an
// explicit "auto" key still lets a built-in native "auto" mapping win over
// the last-resort auto -> medium fallback.
func (s *Server) resolveModelAliasWithLevelForAgent(ctx context.Context, agent *store.Agent, model string) config.ResolvedModelAlias {
	if agent == nil || agent.AppliedConfig == nil || model == "" {
		return config.ResolvedModelAlias{Model: model}
	}

	var tables []config.ModelAliasTable

	// Try by ID first (fast path — stamped during create)
	if hcID := agent.AppliedConfig.HarnessConfigID; hcID != "" {
		hc, err := s.store.GetHarnessConfig(ctx, hcID)
		if err == nil && hc != nil {
			if aliases, levels := s.modelAliasTableForHarnessConfig(ctx, hc); len(aliases) > 0 {
				tables = append(tables, config.ModelAliasTable{Aliases: aliases, Levels: levels})
			}
		}
	}

	// Fallback: by slug, in dispatch's scope order
	// (resolveHarnessConfigBySlug, which also fails closed on a hosted hub's
	// global lookup error).
	if len(tables) == 0 {
		if hcSlug := agent.AppliedConfig.HarnessConfig; hcSlug != "" {
			hc, _ := s.resolveHarnessConfigBySlug(ctx, agent.ProjectID, hcSlug)
			if hc != nil {
				if aliases, levels := s.modelAliasTableForHarnessConfig(ctx, hc); len(aliases) > 0 {
					tables = append(tables, config.ModelAliasTable{Aliases: aliases, Levels: levels})
				}
			}
		}
	}

	// Built-in fallback table: checked after any stored table (for missing
	// keys such as native "auto", or when no stored harness config carries a
	// model_aliases map).
	if harnessType := s.resolveAgentHarnessType(ctx, agent); harnessType != "" {
		if aliases := harness.DefaultModelAliases(harnessType); len(aliases) > 0 {
			levels := harness.DefaultModelAliasThinkingLevels(harnessType)
			tables = append(tables, config.ModelAliasTable{Aliases: aliases, Levels: levels})
		}
	}

	if len(tables) == 0 {
		return config.ResolvedModelAlias{Model: model}
	}
	return config.ResolveModelAliasWithLevelFromTables(model, tables...)
}

// modelAliasTableForHarnessConfig returns hc's paired model_aliases and
// model_alias_thinking_levels maps, backfilling both from the record's own
// stored bundle when the DB record predates stamping ModelAliases onto
// HarnessConfigData. When the record already has ModelAliases, both maps come
// from hc.Config (even if ModelAliasThinkingLevels is nil) so a pre-slice-2
// record with suffixed IDs does not mix with built-in levels.
func (s *Server) modelAliasTableForHarnessConfig(ctx context.Context, hc *store.HarnessConfig) (map[string]string, map[string]int) {
	if hc == nil {
		return nil, nil
	}
	if hc.Config != nil && len(hc.Config.ModelAliases) > 0 {
		return hc.Config.ModelAliases, hc.Config.ModelAliasThinkingLevels
	}
	stor := s.GetStorage()
	if stor == nil || hc.StoragePath == "" {
		return nil, nil
	}
	entry, ok := s.extractHarnessConfigEntryFromStorage(ctx, stor, hc)
	if !ok {
		return nil, nil
	}
	return entry.ModelAliases, entry.ModelAliasThinkingLevels
}

// defaultHarnessModelForAgent returns the harness config's default `model:`
// (stored HarnessConfigData.Model, else built-in harness.DefaultModel) so that
// an agent created without an explicit model can still inherit the alias's
// declared thinking level (decision D2, ptone/scion#10674).
func (s *Server) defaultHarnessModelForAgent(ctx context.Context, agent *store.Agent, resolvedHC *store.HarnessConfig) string {
	if resolvedHC != nil && resolvedHC.Config != nil && resolvedHC.Config.Model != "" {
		return resolvedHC.Config.Model
	}
	if agent != nil && agent.AppliedConfig != nil {
		if hcID := agent.AppliedConfig.HarnessConfigID; hcID != "" && (resolvedHC == nil || resolvedHC.ID != hcID) {
			if hc, err := s.store.GetHarnessConfig(ctx, hcID); err == nil && hc != nil && hc.Config != nil && hc.Config.Model != "" {
				return hc.Config.Model
			}
		}
		if hcSlug := agent.AppliedConfig.HarnessConfig; hcSlug != "" && resolvedHC == nil {
			if hc, _ := s.resolveHarnessConfigBySlug(ctx, agent.ProjectID, hcSlug); hc != nil && hc.Config != nil && hc.Config.Model != "" {
				return hc.Config.Model
			}
		}
	}
	if harnessType := s.resolveAgentHarnessType(ctx, agent); harnessType != "" {
		return harness.DefaultModel(harnessType)
	}
	return ""
}

func supportReason(field api.CapabilityField) string {
	if field.Reason != "" {
		return field.Reason
	}
	return "Unsupported for this harness"
}

func validateConfigAgainstHarnessCapabilities(cfg *api.ScionConfig, caps api.HarnessAdvancedCapabilities) map[string]interface{} {
	if cfg == nil {
		return nil
	}

	issues := map[string]interface{}{}

	// A count limit is nil (inherit), 0 (no limit) or positive
	// (ptone/scion#5605); a negative value is refused whatever the harness.
	if err := api.ValidateCountLimit("max_turns", cfg.MaxTurns); err != nil {
		issues["max_turns"] = err.Error()
	}
	if err := api.ValidateCountLimit("max_model_calls", cfg.MaxModelCalls); err != nil {
		issues["max_model_calls"] = err.Error()
	}

	if _, limited := cfg.TurnLimit(); limited && caps.Limits.MaxTurns.Support == api.SupportNo {
		issues["max_turns"] = supportReason(caps.Limits.MaxTurns)
	}
	if _, limited := cfg.ModelCallLimit(); limited && caps.Limits.MaxModelCalls.Support == api.SupportNo {
		issues["max_model_calls"] = supportReason(caps.Limits.MaxModelCalls)
	}
	if strings.TrimSpace(cfg.MaxDuration) != "" && caps.Limits.MaxDuration.Support == api.SupportNo {
		issues["max_duration"] = supportReason(caps.Limits.MaxDuration)
	}

	if strings.TrimSpace(cfg.SystemPrompt) != "" && caps.Prompts.SystemPrompt.Support == api.SupportNo {
		issues["system_prompt"] = supportReason(caps.Prompts.SystemPrompt)
	}
	if strings.TrimSpace(cfg.AgentInstructions) != "" && caps.Prompts.AgentInstructions.Support == api.SupportNo {
		issues["agent_instructions"] = supportReason(caps.Prompts.AgentInstructions)
	}

	if cfg.AuthSelectedType != "" {
		switch cfg.AuthSelectedType {
		case "api-key":
			if caps.Auth.APIKey.Support == api.SupportNo {
				issues["auth_selectedType"] = supportReason(caps.Auth.APIKey)
			}
		case "oauth-token":
			if caps.Auth.OAuthToken.Support == api.SupportNo {
				issues["auth_selectedType"] = supportReason(caps.Auth.OAuthToken)
			}
		case "auth-file":
			if caps.Auth.AuthFile.Support == api.SupportNo {
				issues["auth_selectedType"] = supportReason(caps.Auth.AuthFile)
			}
		case "vertex-ai":
			if caps.Auth.VertexAI.Support == api.SupportNo {
				issues["auth_selectedType"] = supportReason(caps.Auth.VertexAI)
			}
		case "bedrock":
			if caps.Auth.Bedrock.Support == "" || caps.Auth.Bedrock.Support == api.SupportNo {
				issues["auth_selectedType"] = supportReason(caps.Auth.Bedrock)
			}
		default:
			issues["auth_selectedType"] = "Unknown auth type"
		}
	}

	if len(issues) == 0 {
		return nil
	}
	return issues
}
