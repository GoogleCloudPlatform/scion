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
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// buildFreshAppliedConfig replays create's config-resolution pipeline against
// the current template/harness-config catalog, for a `scion reincarnate`
// request (design §3.3, Amendment A1). It builds a
// brand-new AgentAppliedConfig — never mutating agent.AppliedConfig —
// containing:
//   - fields kept verbatim from the agent's CURRENT AppliedConfig: only the
//     ones deriveAgentConfig's pipeline never touches at all — identity-
//     adjacent fields, GitClone, Workspace, Branch, and GCPIdentity (an
//     input the auto-no-auth check reads, not something the pipeline
//     derives; access checks for it stay in the create handler and are not
//     re-run here, matching "kept");
//   - the requester's original explicit inputs (Image, Model, Env,
//     InlineConfig, HarnessConfig, HarnessAuth, Profile, ThinkingLevel), from
//     AppliedConfig.CreateInputs, or a heuristic reconstruction for an agent
//     that predates that field. Since Option C (ptone/scion#2493),
//     CreateInputs also picks up any later PATCH /api/v1/agents/{id} edit
//     that changed one of these fields' (or an Env key's) live value — see
//     recordExplicitEdits — so "explicit inputs" here means the create
//     request plus any explicit edit made since, not just what create itself
//     saw. HarnessConfig is pinned from the live AppliedConfig when
//     CreateInputs.HarnessConfig is empty (ptone/scion#7918) so a changed
//     default never implicitly switches an agent's harness; HarnessAuth is
//     dual-purpose like Model and left empty when unset so deriveAgentConfig
//     fills it fresh from the current catalog;
//   - then deriveAgentConfig run on THAT fresh config: harness-config
//     resolution, applyProjectDefaults, applyHubAgentDefaults, then
//     populateAgentConfig/resolveDerivedConfig — so every derived slot is
//     recomputed against the current catalog exactly the way create computes
//     it, per-field precedence included (see deriveAgentConfig's doc
//     comment: Model is request > project > template > hub, HarnessConfig is
//     request > project > template > hub).
//
// Returns the fresh config, any warnings to surface on the plan (e.g. the
// legacy-fallback notice), and an error only for a genuine failure (missing
// AppliedConfig, or a workspace storage timeout from deriveAgentConfig,
// which wraps errWorkspaceStorageUnavailable).
func (s *Server) buildFreshAppliedConfig(ctx context.Context, agent *store.Agent, project *store.Project, imageRegistry string) (*store.AgentAppliedConfig, []string, error) {
	return s.buildPatchedAppliedConfig(ctx, agent, project, fixedImageRegistry(imageRegistry), nil, nil, nil)
}

// imageRegistryResolver returns the registry the hub rewrites an agent's
// explicit image to for the new generation's profile ("" = no rewrite). It
// is bound to the broker the new generation runs on (ptone/scion#3916).
type imageRegistryResolver func(profile string) string

// imageTagResolver returns the image_tag the hub applies to an agent's
// images for the new generation's profile ("" = none), bound to the broker
// the new generation runs on (ptone/scion#6625). Nil = none.
type imageTagResolver func(profile string) string

// fixedImageRegistry is an imageRegistryResolver that ignores the profile.
func fixedImageRegistry(registry string) imageRegistryResolver {
	return func(string) string { return registry }
}

// buildPatchedAppliedConfig is buildFreshAppliedConfig with an optional,
// already-authorized reincarnate patch (ptone/scion#3302). The patch's
// Image/Model/ThinkingLevel/HarnessAuth are recorded into a copy of
// CreateInputs (recordReincarnatePatchEdits) before the pipeline runs, so
// they take the explicit-input slot and the new generation keeps them; its
// Role and GCPIdentity replace the kept values. A nil patch is exactly
// buildFreshAppliedConfig. agent.AppliedConfig is never mutated.
//
// resolveRegistry and resolveTag (nil = no tag) are called once the new
// generation's profile is settled, so the stored image is rewritten for
// that profile and the target broker. targetBroker is the Runtime Broker the
// new generation runs on (the current broker for in-place reincarnation or
// the destination broker for a move); when it is a flat Runtime Broker, any
// stored legacy Runtime Broker Profile is dropped with a warning.
func (s *Server) buildPatchedAppliedConfig(ctx context.Context, agent *store.Agent, project *store.Project, resolveRegistry imageRegistryResolver, resolveTag imageTagResolver, patch *reincarnatePatch, targetBroker *store.RuntimeBroker) (*store.AgentAppliedConfig, []string, error) {
	old := agent.AppliedConfig
	if old == nil {
		return nil, nil, fmt.Errorf("agent %s has no applied config", agent.ID)
	}

	// Resolve the template (no template row field feeds the legacy-fallback
	// env reconstruction below; ptone/scion#4224).
	var resolvedTemplate *store.Template
	if agent.Template != "" {
		tmpl, err := s.resolveTemplate(ctx, agent.Template, agent.ProjectID, agent.OwnerID)
		if err != nil {
			s.agentLifecycleLog.Warn("reincarnate: failed to re-resolve template; continuing without one",
				"agent_id", agent.ID, "template", agent.Template, "error", err)
		} else {
			resolvedTemplate = tmpl
		}
	}

	// Adopt a legacy env TZ into ExplicitTimezone before anything reads
	// old's env: legacyCreateInputsFromAppliedConfig below would otherwise
	// replay it as a create-time env value instead of a carried-forward pin.
	adoptLegacyTZ(old)

	createInputs := old.CreateInputs
	var warnings []string
	if createInputs == nil {
		createInputs, warnings = legacyCreateInputsFromAppliedConfig(old)
	}
	// Pin the agent's live harness config when the request did not ask for a
	// switch and CreateInputs did not record one (ptone/scion#7918). Never
	// mutate old.CreateInputs (aliased into PreviousAppliedConfig).
	if createInputs.HarnessConfig == "" && (patch == nil || patch.HarnessConfig == nil) && old.HarnessConfig != "" {
		createInputs = cloneCreateInputs(createInputs)
		createInputs.HarnessConfig = old.HarnessConfig
	}
	if patch != nil {
		// A copy: createInputs may be the outgoing generation's own record
		// (old.CreateInputs, also saved as PreviousAppliedConfig).
		createInputs = cloneCreateInputs(createInputs)
		dropped := recordReincarnatePatchEdits(createInputs, patch)
		if dropped.Image != "" {
			warnings = append(warnings, fmt.Sprintf("explicit image %s dropped (images are harness-specific); pass --image to pin one", dropped.Image))
		}
		if dropped.Model != "" {
			warnings = append(warnings, fmt.Sprintf("explicit model %s dropped (models are harness-specific); pass --model to set one", dropped.Model))
		}
		for _, f := range dropped.Fields {
			warnings = append(warnings, fmt.Sprintf("explicit %s dropped (it belongs to the previous harness)", f))
		}
		if patch.HarnessConfig != nil {
			if w := s.templateForeignHarnessDirWarning(ctx, agent, resolvedTemplate, harnessTypeOfConfig(patch.HarnessConfig, nil)); w != "" {
				warnings = append(warnings, w)
			}
		}
	}

	// Sticky fail-closed: keep "installation" if either AppliedConfig or
	// CreateInputs carries it so reincarnation can never downgrade an
	// installation-only agent back to user_preferred.
	githubTokenPref := createInputs.GitHubTokenPreference
	if old.GitHubTokenPreference == DispatchAgentGitHubTokenInstallation ||
		createInputs.GitHubTokenPreference == DispatchAgentGitHubTokenInstallation {
		githubTokenPref = DispatchAgentGitHubTokenInstallation
		createInputs.GitHubTokenPreference = DispatchAgentGitHubTokenInstallation
	}

	fresh := &store.AgentAppliedConfig{
		// Kept verbatim: identity-adjacent fields the pipeline never touches,
		// and (for Phase 1, which accepts no --harness/--reset-overrides/etc.
		// request overrides) never overridden by the request either.
		// WorkspaceStoragePath (with its bucket) and AgentRoleGrandfathered
		// are kept too: without the storage path a remote broker gets the
		// hub-local path populateAgentConfig stamps for an empty Workspace
		// instead of the GCS path it actually needs, without the bucket a
		// broker with no bucket setting cannot download it
		// (ptone/scion#3422), and grandfathered-role provenance is
		// audit data, not something to re-derive.
		Attach:                 old.Attach,
		CreatorName:            old.CreatorName,
		AgentRole:              old.AgentRole,
		AgentRoleGrandfathered: old.AgentRoleGrandfathered,
		GitHubTokenPreference:  githubTokenPref,
		GitClone:               old.GitClone,
		Workspace:              old.Workspace,
		WorkspaceStoragePath:   old.WorkspaceStoragePath,
		WorkspaceStorageBucket: old.WorkspaceStorageBucket,
		Branch:                 old.Branch,
		GCPIdentity:            old.GCPIdentity,

		// Writer (d) of ExplicitTimezone: the pin, its legacy label and the
		// unpin record are carried forward. deriveAgentConfig's create-time
		// capture never overwrites a non-empty pin and moves nothing when
		// the agent was unpinned, so only an agent with neither re-derives
		// its timezone from CreateInputs and the current template.
		ExplicitTimezone:         old.ExplicitTimezone,
		ExplicitTimezoneLegacy:   old.ExplicitTimezoneLegacy,
		ExplicitTimezoneUnpinned: old.ExplicitTimezoneUnpinned,

		// Explicit-only (except HarnessConfig, which was pinned from old
		// above when unset so a changed default cannot implicitly switch
		// harnesses): empty here lets deriveAgentConfig's pipeline fill
		// HarnessAuth/Profile/ThinkingLevel fresh from the CURRENT
		// project/template/hub configuration when the requester never set them.
		HarnessConfig: createInputs.HarnessConfig,
		HarnessAuth:   createInputs.HarnessAuth,
		Profile:       createInputs.Profile,
		ThinkingLevel: createInputs.ThinkingLevel,

		// Explicit inputs, replayed. CreateInputs (Amendment A1) captured
		// this InlineConfig before resolveDerivedConfig or mergeInjectedSkills
		// ever touched it, so — unlike the live InlineConfig — its Skills
		// field holds only what the requester actually asked for, and is
		// safe to feed back into mergeInjectedSkills as "template-scope"
		// input (see resolveDerivedConfig's doc comment).
		CreateInputs: createInputs,
	}

	// Pin the existing profile for shell execution containers when no explicit
	// profile was recorded so reincarnate does not re-derive a project active
	// profile changed by a project admin (ptone/scion#8818).
	if isShellAgent(agent) && fresh.Profile == "" && old.Profile != "" {
		fresh.Profile = old.Profile
	}

	// Kept fields a reincarnate patch replaces. Set before NoAuth is
	// derived below (role=none implies NoAuth) and before deriveAgentConfig
	// (GCPIdentity feeds its auto-no-auth check).
	if patch != nil {
		if patch.Role != "" {
			fresh.AgentRole = string(patch.Role)
			// An explicitly patched role is not a backfilled one.
			fresh.AgentRoleGrandfathered = false
		}
		if patch.GCPIdentity != nil {
			g := *patch.GCPIdentity
			fresh.GCPIdentity = &g
		}
	}

	// Design §3.5: make an empty (implicit-default) branch explicit, so a
	// template change cannot silently rename it. Today's implicit default
	// for clone-per-agent (init.go) and the value here are the same
	// slug-derived name, so this is a no-op for the resolved branch itself;
	// it just stops leaving it to be re-derived independently by two
	// generations that could in principle diverge.
	if fresh.GitClone != nil && fresh.Branch == "" {
		fresh.Branch = "scion/" + agent.Slug
	}

	// Do NOT alias Image/Model/Env to InlineConfig's backing map (design
	// §3.3 A1 addendum 2, rule 3): InlineConfig is a fresh, independent copy,
	// and Env gets its own clone (as buildAppliedConfig does on create), so
	// the auto-expose project tier below cannot write through to
	// CreateInputs.InlineConfig.Env or leave the new InlineConfig carrying
	// derived values it didn't have explicitly.
	if createInputs.InlineConfig != nil {
		fresh.InlineConfig = deepCopyScionConfig(createInputs.InlineConfig)
		fresh.Image = fresh.InlineConfig.Image
		fresh.Model = fresh.InlineConfig.Model
		fresh.Env = maps.Clone(fresh.InlineConfig.Env)
	}

	// SECURITY (design §3.4 Amendment A3.1): NoAuth must be re-derived from
	// every source that can produce it at create time, not just an explicit
	// HarnessAuth="none".
	// createInputs.NoAuth carries an explicit --no-auth AND a role=none
	// mapping (role is itself kept, so its NoAuth consequence must be too —
	// see AgentCreateInputs.NoAuth's doc comment). Missing this let a
	// role=none or --no-auth agent — including every scheduled-dispatch
	// agent — reincarnate with NoAuth reset to false and regain injected
	// secrets on its next start. This is OR'd, never overwritten: nothing
	// here can flip a true back to false.
	if createInputs.NoAuth || harness.IsNoAuthType(fresh.HarnessAuth) || fresh.AgentRole == string(AgentRoleNone) {
		fresh.NoAuth = true
	}

	if targetBroker != nil && targetBroker.IsFlat() {
		droppedProfile := fresh.Profile
		if droppedProfile == "" && fresh.CreateInputs != nil {
			droppedProfile = fresh.CreateInputs.Profile
		}
		if droppedProfile == "" {
			droppedProfile = old.Profile
		}
		fresh.Profile = ""
		if fresh.CreateInputs != nil && fresh.CreateInputs.Profile != "" {
			fresh.CreateInputs = cloneCreateInputs(fresh.CreateInputs)
			fresh.CreateInputs.Profile = ""
		}
		if droppedProfile != "" {
			warnings = append(warnings, fmt.Sprintf(
				"previous Runtime Broker Profile %q was dropped: target Runtime Broker %s serves a single runtime target (%s)",
				droppedProfile, brokerDisplayName(targetBroker), targetBroker.RuntimeTarget.Type))
		}
	}

	freshAgent := &store.Agent{
		ID:            agent.ID,
		ProjectID:     agent.ProjectID,
		OwnerID:       agent.OwnerID,
		Template:      agent.Template,
		Ancestry:      agent.Ancestry,
		AppliedConfig: fresh,
		// The pin is kept across generations; a pinned (flat) agent does
		// not re-derive a default Runtime Broker Profile.
		RuntimeBrokerID:         agent.RuntimeBrokerID,
		PinnedRuntimeBrokerID:   agent.PinnedRuntimeBrokerID,
		PinnedRuntimeTargetID:   agent.PinnedRuntimeTargetID,
		PinnedRuntimeTargetType: agent.PinnedRuntimeTargetType,
	}
	if targetBroker != nil && targetBroker.IsFlat() {
		freshAgent.RuntimeBrokerID = targetBroker.ID
		freshAgent.PinnedRuntimeBrokerID = targetBroker.ID
		freshAgent.PinnedRuntimeTargetID = targetBroker.RuntimeTarget.ID
		freshAgent.PinnedRuntimeTargetType = targetBroker.RuntimeTarget.Type
	}
	// deriveAgentConfig — not resolveDerivedConfig directly — replays the
	// FULL create pipeline (applyProjectDefaults, then applyHubAgentDefaults,
	// then populateAgentConfig/resolveDerivedConfig). Calling
	// resolveDerivedConfig alone would skip the project/hub defaulting step
	// and let the template win over a project or hub default (design §3.3
	// Amendment A1 property 1).
	if err := s.deriveAgentConfig(ctx, freshAgent, project, resolvedTemplate); err != nil {
		return nil, nil, err
	}

	// Design §3.4 Amendment A11.1(a): fill Image from Hub settings, then the
	// resolved harness config, when deriveAgentConfig still left it empty.
	// resolveDerivedConfig only fills Image from an explicit inline config or
	// the template (see its own Image-fill code) — it never reads a Hub
	// settings harness_configs entry or a harness config's own image at all.
	// On create, that gap is invisible because the broker resolves and
	// echoes the actual image back (applyBrokerResponse), and the create
	// response handler persists it. The reincarnate plan has no broker round
	// trip to see that value before deciding what to show, so it is resolved
	// here instead.
	//
	// This preserves the broker's own image-resolution precedence (fixed by
	// ptone/scion#2156, amended by ptone/scion#1799 — an explicit profile
	// harness_overrides image is applied just below, above the template):
	// explicit inline, then template, then Hub settings
	// harness_configs.<name> (profiles.<p>.harness_overrides.<name>
	// outranking the base entry), then the harness config's own stored
	// image. fresh.Image already reflects "explicit inline, then template"
	// by this point (set from CreateInputs.InlineConfig.Image above, then
	// possibly filled from the template by resolveDerivedConfig inside
	// deriveAgentConfig) — see pkg/agent/provision.go's merge order (inline
	// is merged over the template first; that combined result is then
	// merged, as the higher-precedence side, over a harness-config-or-
	// settings base: `finalScionCfg = config.MergeScionConfig(hcCfg,
	// finalScionCfg)`) and pkg/config/templates.go's MergeScionConfig, whose
	// override side (`if override.Image != "" { result.Image =
	// override.Image }`) only wins when non-empty — so filling only when
	// fresh.Image is still empty here reproduces that exact order.
	//
	// Deliberately NOT added to resolveDerivedConfig itself: that would
	// change create's own behavior, which the Phase 0 golden test pins.
	var hc *store.HarnessConfig
	if fresh.HarnessConfigID != "" {
		var err error
		hc, err = s.store.GetHarnessConfig(ctx, fresh.HarnessConfigID)
		if err != nil {
			s.agentLifecycleLog.Warn("reincarnate: failed to resolve harness config for the image fallback",
				"agent_id", agent.ID, "harness_config_id", fresh.HarnessConfigID, "error", err)
			hc = nil
		}
	}
	// ptone/scion#1799: an EXPLICIT profiles.<p>.harness_overrides.<hc>.image
	// outranks the template (and inline) image the broker would otherwise
	// pick; only the user's explicit request image ranks above it. Apply
	// that here so the plan approximates what the broker will run. The plan
	// is an approximation from the hub's view: it starts from an image the
	// hub template record may carry (which the broker no longer applies), and
	// with no harness-config key (the broker resolves it) the profile
	// override cannot be looked up. The broker resolves the final image and
	// reports it. The plain harness_configs.<hc>.image default does not gain
	// this priority and stays in the fallback below.
	//
	// The hub's effective settings are loaded once for both this step and
	// the settings fallback below.
	vs := s.reincarnateImageSettings()
	// A pinned (flat) agent never takes Runtime Broker Profile-tier settings:
	// no profile harness_overrides image and no active_profile fallback, in
	// either image step below (flat Runtime Brokers contract, section 10).
	if vs != nil && freshAgent.IsPinned() {
		vs = vs.ForProfileResolution(config.ProfileResolutionFlatInstance)
	}
	if explicitDispatchImage(fresh) == "" {
		overrideKey := fresh.HarnessConfig
		if overrideKey == "" && hc != nil {
			overrideKey = hc.Slug
		}
		if img := settingsProfileOverrideImage(vs, overrideKey, fresh.Profile); img != "" {
			fresh.Image = img
		}
	}
	if fresh.Image == "" && hc != nil {
		// Look up settings by the same key the broker dispatches with —
		// fresh.HarnessConfig is the harness-config slug/name as resolved
		// for this dispatch (GetHarnessConfigBySlug's input, echoed through
		// opts.HarnessConfig), not hc.Name (the harness config's own
		// display name, which can differ from its slug). Fall back to
		// hc.Slug only if fresh.HarnessConfig is somehow unset.
		settingsKey := fresh.HarnessConfig
		if settingsKey == "" {
			settingsKey = hc.Slug
		}
		fresh.Image = settingsHarnessConfigImage(vs, settingsKey, fresh.Profile)
	}
	if fresh.Image == "" && hc != nil && hc.Config != nil && hc.Config.Image != "" {
		fresh.Image = hc.Config.Image
	}

	// Store the image in the form the broker actually runs: the dispatcher
	// rewrites every image to its registry at send time and the broker echoes
	// that form back. RewriteImageRegistry is a no-op for an empty registry
	// and for an already-qualified name. The registry is the one for the
	// new generation's profile on the broker it runs on. The image_tag
	// for that profile and broker is applied first (RewriteImageRef), as
	// the dispatcher and the broker apply it (ptone/scion#6625).
	tag := ""
	if resolveTag != nil {
		tag = resolveTag(fresh.Profile)
	}
	fresh.Image = config.RewriteImageRef(fresh.Image, resolveRegistry(fresh.Profile), tag)

	// deriveAgentConfig's timezone capture already stripped TZ from the
	// fresh env copies; strip again so no step after it can leave one.
	stripAgentEnvTZ(fresh)
	return fresh, warnings, nil
}

// reincarnateImageSettings loads the hub's effective settings for the
// reincarnate plan's image steps, or returns nil (logged) if they cannot be
// loaded, in which case those steps contribute nothing.
//
// The settings view comes from the hub's own config.LoadEffectiveSettings
// of its global settings directory (never a project found from the process
// working directory, ptone/scion#5363), which — in postgres mode — already
// reflects DB-backed harness_configs and
// profiles through the process-global settings overlay that
// OperationalSettings.Refresh populates (pkg/config/settings_overlay.go), the
// same overlay a co-located broker's own LoadEffectiveSettings call sees. In
// file/SQLite mode it reads the hub's settings.yaml directly.
func (s *Server) reincarnateImageSettings() *config.VersionedSettings {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		s.agentLifecycleLog.Warn("reincarnate: failed to resolve the global settings directory for the image plan", "error", err)
		return nil
	}
	vs, _, err := config.LoadEffectiveSettings(globalDir)
	if err != nil {
		s.agentLifecycleLog.Warn("reincarnate: failed to load settings for the image plan", "error", err)
		return nil
	}
	return vs
}

// settingsHarnessConfigImage resolves the Hub settings image for a named
// harness-config (harness_configs.<name>.image, with
// profiles.<profileName>.harness_overrides.<name>.image outranking the base
// entry — same precedence as pkg/config.VersionedSettings.ResolveHarnessConfig,
// which this reuses directly). Returns "" when settings has no image for
// this harness-config, in which case the caller falls back to the harness
// config's own stored default.
func settingsHarnessConfigImage(vs *config.VersionedSettings, harnessConfigName, profileName string) string {
	if vs == nil || harnessConfigName == "" {
		return ""
	}
	resolved, err := vs.ResolveHarnessConfig(profileName, harnessConfigName)
	if err != nil {
		return ""
	}
	return resolved.Image
}

// settingsProfileOverrideImage returns the image that
// profiles.<profileName>.harness_overrides.<harnessConfigName>.image sets
// explicitly in vs, or "" when unset.
func settingsProfileOverrideImage(vs *config.VersionedSettings, harnessConfigName, profileName string) string {
	if vs == nil {
		return ""
	}
	return vs.ProfileHarnessOverrideImage(profileName, harnessConfigName)
}

// imageRegistryProvider is implemented by dispatchers that rewrite image
// names to a registry before sending them to a broker.
type imageRegistryProvider interface {
	ImageRegistryFor(brokerID, profile string) string
}

// imageTagProvider is implemented by dispatchers that apply image_tag to
// the images they send (ptone/scion#6625).
type imageTagProvider interface {
	ImageTagFor(brokerID, profile string) string
}

// agentImageRegistryTarget returns the broker and profile an agent's image
// registry is resolved for: its runtime broker and its saved profile.
func agentImageRegistryTarget(agent *store.Agent) (brokerID, profile string) {
	if agent == nil {
		return "", ""
	}
	if agent.AppliedConfig != nil {
		profile = agent.AppliedConfig.Profile
	}
	return agent.RuntimeBrokerID, profile
}

// dispatchImageRegistry returns the registry the dispatcher rewrites the
// agent's images to (for its broker and profile), or "" when it does not
// rewrite them.
func dispatchImageRegistry(dispatcher AgentDispatcher, agent *store.Agent) string {
	brokerID, profile := agentImageRegistryTarget(agent)
	return dispatchImageRegistryForTarget(dispatcher, brokerID, profile)
}

// dispatchImageRegistryForTarget is dispatchImageRegistry for an explicit
// broker and profile.
func dispatchImageRegistryForTarget(dispatcher AgentDispatcher, brokerID, profile string) string {
	if p, ok := dispatcher.(imageRegistryProvider); ok {
		return p.ImageRegistryFor(brokerID, profile)
	}
	return ""
}

// reincarnateImageRegistry returns the resolver for a reincarnation's new
// generation on brokerID: the target broker of a move, or the agent's own
// broker in place (ptone/scion#3916). The source broker's or the old
// profile's registry is never used.
func reincarnateImageRegistry(dispatcher AgentDispatcher, brokerID string) imageRegistryResolver {
	return func(profile string) string {
		return dispatchImageRegistryForTarget(dispatcher, brokerID, profile)
	}
}

// reincarnateImageTag returns the image_tag resolver for a reincarnation's
// new generation on brokerID, as reincarnateImageRegistry does for the
// registry.
func reincarnateImageTag(dispatcher AgentDispatcher, brokerID string) imageTagResolver {
	return func(profile string) string {
		if p, ok := dispatcher.(imageTagProvider); ok {
			return p.ImageTagFor(brokerID, profile)
		}
		return ""
	}
}

// legacyCreateInputsFromAppliedConfig reconstructs a best-effort
// AgentCreateInputs for an agent created before AppliedConfig.CreateInputs
// existed (design §3.3 Amendment A1's skills and env addenda). It cannot
// reliably tell "the requester set this" from "the template/hub/project
// defaulted it", so it is deliberately conservative:
//
//   - InlineConfig.Skills is dropped entirely, not filtered. mergeInjectedSkills
//     requires its input to hold only the requester's explicit inline-config
//     skills; a legacy agent's live Skills is already the merged
//     hub/user/project/template-labeled result, and there is no way to tell
//     which entries were originally explicit. Keeping any of them risks
//     freezing stale injected skills in as template scope (see
//     resolveDerivedConfig's doc comment). The caller must surface the
//     dropped refs as a plan warning.
//   - InlineConfig.Telemetry is dropped: it is always a hub/project/template
//     default once populated (see resolveDerivedConfig), never something the
//     requester provided directly in a way this reconstruction could trust.
//   - InlineConfig.Env["SCION_AUTO_EXPOSE_PORTS"] is stripped: on a legacy
//     agent it is usually the project or hub default an older hub stamped
//     there, and cannot be told apart from an explicit value. The caller then
//     re-derives the project and template tiers through deriveAgentConfig
//     (resolveAutoExposeEnv), exactly as for an agent with CreateInputs.
//   - Every other InlineConfig.Env key is kept as explicit, but flagged: it
//     may equally be a stale default the requester never asked for. The hub
//     that created a legacy agent aliased AppliedConfig.Env to
//     InlineConfig.Env, so residue an older hub copied from the template
//     row's stored env is replayed as explicit env too. The drop-only
//     filter that once removed keys the template row's env defined is
//     retired with that column (ptone/scion#4224): rekeying it on the
//     template's file env would drop a requester's own keys that share a
//     name with it, which is worse.
//   - Everything else (HarnessConfig name, HarnessAuth, Profile,
//     ThinkingLevel, Branch, Workspace, and any InlineConfig.Env key not
//     covered above) is taken from the live AppliedConfig verbatim. These are
//     single-source fields that resolveDerivedConfig never overwrites once
//     set (HarnessAuth aside, whose auto-no-auth fallback Phase 1 does not
//     attempt to distinguish from an explicit "none" for a legacy agent), so
//     reading them from the live config carries no staleness risk.
func legacyCreateInputsFromAppliedConfig(old *store.AgentAppliedConfig) (*store.AgentCreateInputs, []string) {
	warnings := []string{"explicit inputs reconstructed heuristically (agent predates CreateInputs)"}

	var inline *api.ScionConfig
	if old.InlineConfig != nil {
		inline = deepCopyScionConfig(old.InlineConfig)
		// cleared_fields belongs to the live generation: a reincarnation
		// provisions afresh, so the new generation starts with no clears
		// (ptone/scion#3906).
		inline.ClearedFields = nil
		// So does changed_fields: the reprovision renders every
		// provision-rendered key afresh (ptone/scion#3982).
		inline.ChangedFields = nil

		if len(inline.Skills) > 0 {
			refs := make([]string, 0, len(inline.Skills))
			for _, sk := range inline.Skills {
				refs = append(refs, sk.URI)
			}
			warnings = append(warnings, fmt.Sprintf(
				"dropped %d injected skill reference(s) that cannot be told apart from explicit ones on a legacy agent: %s",
				len(refs), strings.Join(refs, ", ")))
			inline.Skills = nil
		}

		inline.Telemetry = nil

		if inline.Env != nil {
			if _, ok := inline.Env["SCION_AUTO_EXPOSE_PORTS"]; ok {
				delete(inline.Env, "SCION_AUTO_EXPOSE_PORTS")
				warnings = append(warnings, "stripped SCION_AUTO_EXPOSE_PORTS (a project/hub default, not an explicit input) from the reconstructed config")
			}

			// Every other key is kept as explicit, but flagged. The
			// drop-only filter keyed on the template row's stored env is
			// retired with that column (ptone/scion#4224).
			var kept []string
			for k := range inline.Env {
				kept = append(kept, k)
			}
			if len(kept) > 0 {
				sort.Strings(kept)
				warnings = append(warnings, fmt.Sprintf(
					"kept %d env key(s) as explicit; may be a stale default from an earlier template that no longer defines them: %s",
					len(kept), strings.Join(kept, ", ")))
			}
		}
	}

	return &store.AgentCreateInputs{
		InlineConfig: inline,
		// NoAuth: carried forward only when already true. A legacy agent's
		// live NoAuth cannot be told apart from an explicit request versus
		// the auto-no-auth fallback (resolveDerivedConfig), so a true value
		// is kept (the safe direction) but a false value is
		// NOT trusted as "definitely never wanted no-auth"; fresh.AgentRole
		// and buildFreshAppliedConfig's own HarnessAuth=="none" check still
		// apply independently below.
		NoAuth:                old.NoAuth,
		HarnessConfig:         old.HarnessConfig,
		HarnessAuth:           old.HarnessAuth,
		Profile:               old.Profile,
		ThinkingLevel:         old.ThinkingLevel,
		Branch:                old.Branch,
		Workspace:             old.Workspace,
		GitHubTokenPreference: old.GitHubTokenPreference,
	}, warnings
}

// planImageContext describes how the hub resolved the new generation's image
// for computeReincarnationPlan (ptone/scion#7917).
type planImageContext struct {
	Registry   string // resolveRegistry(fresh.Profile): "" when the hub leaves the rewrite to the broker
	Tag        string // resolveTag(fresh.Profile)
	SameBroker bool   // in place (true) vs move (false)
}

// sameImageModuloBrokerRewrite reports whether oldImg and a short-form
// freshImg name the same image when the broker owns the registry/tag rewrite.
// It compares only the last path component (name[:tag]), tolerating the
// broker's image_tag rewrite for scion-* images whose fresh tag is "latest"
// or absent (mirroring config.retagBasename).
func sameImageModuloBrokerRewrite(oldImg, freshImg string) bool {
	if oldImg == "" || freshImg == "" {
		return false
	}
	oldBase := config.ImageBasename(oldImg)
	freshBase := config.ImageBasename(freshImg)
	if oldBase == freshBase {
		return true
	}
	if strings.Contains(oldBase, "@") || strings.Contains(freshBase, "@") {
		return false
	}
	oldName, _, _ := strings.Cut(oldBase, ":")
	freshName, freshTag, freshHasTag := strings.Cut(freshBase, ":")
	return oldName == freshName &&
		strings.HasPrefix(freshName, "scion-") &&
		(!freshHasTag || freshTag == config.ImageTagLatest)
}

// computeReincarnationPlan diffs the outgoing generation's AppliedConfig
// against the freshly resolved one, for the ReincarnateAgentResponse (design
// §3.2). Env key names only are compared, never values.
//
// Image comparison matches the ownership of the registry/tag rewrite
// (ptone/scion#7917):
//   - When the hub owns the rewrite (fresh.Image is qualified, or img.Registry
//     is non-empty), old.Image is normalized with config.RewriteImageRef; if it
//     equals fresh.Image, Old is set to New so the plan shows unchanged.
//   - When the broker owns the rewrite (fresh.Image is short-form and
//     img.Registry is empty), images are compared modulo the broker's rewrite:
//     an in-place match collapses to Old = New = old.Image, while a move keeps
//     old -> short fresh because the target broker can resolve a different
//     registry.
//
// modelEffortSuffixes maps trailing effort suffixes used by legacy model
// strings (e.g. "gemini-4-neon-medium") to their canonical 0-100 thinking
// level so computeReincarnationPlan can compare model and effort independently
// when effort moves between a model suffix and a separate setting.
var modelEffortSuffixes = []struct {
	suffix string
	level  int
}{
	{"-xhigh", 100},
	{"-low", 25},
	{"-medium", 50},
	{"-high", 75},
	{"-max", 100},
}

// splitModelEffortSuffix strips a trailing effort suffix from model when a
// non-empty base remains, returning the base model and the implied thinking
// level (nil when no suffix matched).
func splitModelEffortSuffix(model string) (string, *int) {
	lower := strings.ToLower(model)
	for _, s := range modelEffortSuffixes {
		if strings.HasSuffix(lower, s.suffix) && len(model) > len(s.suffix) {
			level := s.level
			return model[:len(model)-len(s.suffix)], &level
		}
	}
	return model, nil
}

// planModelAndThinking resolves the normalized model name and effective
// thinking level for one generation's AppliedConfig. An explicit, alias, or
// default thinking level takes precedence over an effort suffix embedded in
// the model string.
func planModelAndThinking(ac *store.AgentAppliedConfig) (string, string) {
	if ac == nil {
		return "", ""
	}
	baseModel, suffixLevel := splitModelEffortSuffix(ac.Model)
	level := effectiveThinkingLevel(ac)
	if level == nil {
		level = suffixLevel
	}
	return baseModel, thinkingLevelLabel(level)
}

func computeReincarnationPlan(old, fresh *store.AgentAppliedConfig, warnings []string, img planImageContext) ReincarnationPlan {
	oldModel, oldThinking := planModelAndThinking(old)
	freshModel, freshThinking := planModelAndThinking(fresh)
	plan := ReincarnationPlan{
		Template:      FieldChange{Old: old.TemplateHash, New: fresh.TemplateHash},
		Image:         FieldChange{Old: old.Image, New: fresh.Image},
		HarnessCfg:    FieldChange{Old: old.HarnessConfigHash, New: fresh.HarnessConfigHash},
		HarnessName:   fresh.HarnessConfig,
		Model:         FieldChange{Old: oldModel, New: freshModel},
		ThinkingLevel: &FieldChange{Old: oldThinking, New: freshThinking},
		EnvKeys:       diffEnvKeys(old.Env, fresh.Env),
		Branch:        fresh.Branch,
		Warnings:      warnings,
	}
	if !config.IsShortFormImage(fresh.Image) || img.Registry != "" {
		if old.Image != "" && config.RewriteImageRef(old.Image, img.Registry, img.Tag) == fresh.Image {
			plan.Image.Old = fresh.Image
		}
		return plan
	}
	if old.Image != "" && sameImageModuloBrokerRewrite(old.Image, fresh.Image) {
		if img.SameBroker {
			plan.Image.Old = old.Image
			plan.Image.New = old.Image
			plan.Image.Reason = "registry resolved by broker"
		} else {
			plan.Image.Reason = "same image; registry resolved by target broker"
		}
		return plan
	}
	plan.Image.Reason = "registry resolved by broker"
	return plan
}

// addPlanReasons populates FieldChange.Reason on plan entries so clients can
// explain why each changed field differs (ptone/scion#7918). Unchanged fields
// leave Reason empty, except for broker-resolved image notes already set by
// computeReincarnationPlan.
func (s *Server) addPlanReasons(ctx context.Context, plan *ReincarnationPlan, old, fresh *store.AgentAppliedConfig, req ReincarnateAgentRequest, runAs *store.Agent) {
	if plan == nil || old == nil || fresh == nil {
		return
	}
	setRequested := func(c *FieldChange) {
		if c != nil && c.Old != c.New {
			c.Reason = "requested"
		}
	}
	if req.Role != "" {
		setRequested(plan.Role)
	}
	if req.ServiceAccount != "" {
		setRequested(plan.ServiceAccount)
	}
	if plan.ThinkingLevel != nil && plan.ThinkingLevel.Old != plan.ThinkingLevel.New {
		if req.ThinkingLevel != nil {
			plan.ThinkingLevel.Reason = "requested"
		} else if !thinkingLevelExplicit(fresh) {
			if fresh.ModelThinkingLevel != nil {
				if fresh.HarnessConfig != "" {
					plan.ThinkingLevel.Reason = fmt.Sprintf("resolved from harness config %q", fresh.HarnessConfig)
				} else {
					plan.ThinkingLevel.Reason = "resolved from model alias"
				}
			} else if fresh.ThinkingLevel != nil {
				plan.ThinkingLevel.Reason = "not set at create; re-resolved from current project/template/hub default"
			}
		}
	}
	if req.HarnessAuth != "" {
		setRequested(plan.HarnessAuth)
	}
	if req.HarnessConfig != "" {
		setRequested(plan.Harness)
	}

	if plan.Template.Old != plan.Template.New {
		plan.Template.Reason = "template content updated"
	}

	if plan.HarnessCfg.Old != plan.HarnessCfg.New {
		if req.HarnessConfig != "" && old.HarnessConfig != fresh.HarnessConfig {
			plan.HarnessCfg.Reason = "requested"
		} else if fresh.HarnessConfig != "" {
			plan.HarnessCfg.Reason = fmt.Sprintf("harness config %q content updated", fresh.HarnessConfig)
		} else {
			plan.HarnessCfg.Reason = "harness config content updated"
		}
	}

	if plan.Model.Old != plan.Model.New {
		if req.Model != "" {
			plan.Model.Reason = "requested"
		} else {
			explicitModel := ""
			if fresh.CreateInputs != nil && fresh.CreateInputs.InlineConfig != nil {
				explicitModel = fresh.CreateInputs.InlineConfig.Model
			}
			if explicitModel == "" {
				plan.Model.Reason = "not set at create; re-resolved from current project/template/hub default"
			} else if s.resolveModelAliasForAgent(ctx, runAs, explicitModel) != explicitModel {
				if fresh.HarnessConfig != "" {
					plan.Model.Reason = fmt.Sprintf("alias %q re-resolved by harness config %q", explicitModel, fresh.HarnessConfig)
				} else {
					plan.Model.Reason = fmt.Sprintf("alias %q re-resolved", explicitModel)
				}
			}
		}
	}

	if plan.Image.Old != plan.Image.New {
		if req.Image != "" {
			plan.Image.Reason = "requested"
		} else if plan.Image.Reason == "" && explicitDispatchImage(fresh) == "" {
			plan.Image.Reason = "harness config default image changed"
		}
	}
}

// diffEnvKeys compares two env maps by key name only (never values, per
// design §3.2's "names only, not values" — env values may be secrets).
func diffEnvKeys(oldEnv, newEnv map[string]string) KeyDiff {
	var diff KeyDiff
	for k := range newEnv {
		if _, ok := oldEnv[k]; !ok {
			diff.Added = append(diff.Added, k)
		} else if oldEnv[k] != newEnv[k] {
			diff.Changed = append(diff.Changed, k)
		}
	}
	for k := range oldEnv {
		if _, ok := newEnv[k]; !ok {
			diff.Removed = append(diff.Removed, k)
		}
	}
	sort.Strings(diff.Added)
	sort.Strings(diff.Removed)
	sort.Strings(diff.Changed)
	return diff
}

// templateForeignHarnessDirWarning is a best-effort plan warning for a
// harness switch (ptone/scion#7757 §3.3.3): the agent's template ships files
// in its home under the config dir of the harness the agent leaves, which
// the new harness does not use. It never blocks, and returns "" when the
// template manifest is unknown or nothing matches.
func (s *Server) templateForeignHarnessDirWarning(ctx context.Context, agent *store.Agent, tmpl *store.Template, targetHarness string) string {
	if tmpl == nil || len(tmpl.Files) == 0 {
		return ""
	}
	oldHarness := s.resolveAgentHarnessType(ctx, agent)
	if oldHarness == "" || oldHarness == targetHarness {
		return ""
	}
	oldH, oldOK := harness.Lookup(oldHarness)
	if !oldOK {
		slog.WarnContext(ctx, "unknown harness type when checking template config dir; falling back to generic harness",
			"harness", oldHarness, "role", "old")
	}
	oldDir := oldH.DefaultConfigDir()
	if oldDir == "" || oldDir == ".scion" {
		return ""
	}
	targetH, targetOK := harness.Lookup(targetHarness)
	if !targetOK && targetHarness != "" {
		slog.WarnContext(ctx, "unknown harness type when checking template config dir; falling back to generic harness",
			"harness", targetHarness, "role", "target")
	}
	if oldDir == targetH.DefaultConfigDir() {
		return ""
	}
	prefix := "home/" + strings.Trim(oldDir, "/") + "/"
	for _, f := range tmpl.Files {
		if strings.HasPrefix(f.Path, prefix) {
			return fmt.Sprintf("template %s ships files under %s, the config dir of harness %s; the new harness %s does not use them",
				tmpl.Slug, oldDir, oldHarness, targetHarness)
		}
	}
	return ""
}

// resetHomeRuntimeRefusal returns the 412 message for a harness switch on
// runtime rt, which resets the agent's home, when the broker cannot reset a
// home there (supported is its ReprovisionResetHomeRuntimes), or "" when it
// can (ptone/scion#7757). An empty runtime is refused.
func resetHomeRuntimeRefusal(rt string, supported []string) string {
	switch {
	case rt == "":
		return "cannot determine the agent's runtime, so its home cannot be reset; --harness is refused"
	case rt == "cloudrun-sandbox" || rt == "substrate":
		return fmt.Sprintf("--harness (a home reset) is not supported on runtime %s", rt)
	case !slices.Contains(supported, rt):
		return fmt.Sprintf("runtime broker cannot reset an agent home on runtime %s; upgrade the broker", rt)
	}
	return ""
}

// reincarnateHomeResetWarning is the plan's first warning on a harness
// switch: the agent's home is lost (ptone/scion#7757; warning only, no
// acknowledgment).
func reincarnateHomeResetWarning(newHarnessConfig string, unchanged bool) string {
	head := "HOME RESET: the agent's home directory will be deleted and rebuilt for harness config " + newHarnessConfig + "."
	if unchanged {
		head = "HOME RESET: harness config " + newHarnessConfig + " is unchanged; the agent's home directory will still be deleted and rebuilt."
	}
	return head + " Lost: the harness session and transcripts, harness memory edits, skills/tools/caches the agent " +
		"installed in $HOME, shell history and dotfile edits. There is no rollback. " +
		"Kept: the workspace and branch, hub conversations and history, and the handoff, which is the " +
		"only continuity into the new generation."
}

// addHarnessSwitchToPlan adds a harness switch to plan: the harness-config
// name change, the harness auth change (always shown on a switch),
// HomeReset, and the home-reset warning ahead of every other warning.
// A nil or non-switching patch leaves plan unchanged.
func addHarnessSwitchToPlan(plan *ReincarnationPlan, old, fresh *store.AgentAppliedConfig, patch *reincarnatePatch) {
	if patch == nil || patch.HarnessConfig == nil {
		return
	}
	oldName := ""
	if old != nil {
		oldName = old.HarnessConfig
	}
	plan.Harness = &FieldChange{Old: oldName, New: fresh.HarnessConfig}
	oldAuth := ""
	if old != nil {
		oldAuth = old.HarnessAuth
	}
	plan.HarnessAuth = &FieldChange{Old: oldAuth, New: fresh.HarnessAuth}
	plan.HomeReset = true
	if fresh.NoAuth && fresh.CreateInputs != nil && fresh.CreateInputs.NoAuth {
		plan.Warnings = append(plan.Warnings, reincarnateSwitchNoAuthKeptWarning)
	}
	plan.Warnings = append([]string{reincarnateHomeResetWarning(fresh.HarnessConfig, oldName == fresh.HarnessConfig)}, plan.Warnings...)
}

// reincarnateSwitchNoAuthKeptWarning is the plan warning for a harness
// switch of an agent whose create-time no-credentials request is kept.
const reincarnateSwitchNoAuthKeptWarning = "the agent keeps running with no injected credentials on the new harness: it was created with --no-auth or role none, and reincarnate keeps that setting"

// implicitHarnessSwitch reports a harness-config change the request did not
// ask for: no explicit --harness patch was requested, the agent's live
// harness config is non-empty, and the freshly resolved config would run a
// different harness config (ptone/scion#7918).
func implicitHarnessSwitch(old, fresh *store.AgentAppliedConfig, patch *reincarnatePatch) (from, to string, ok bool) {
	if old == nil || fresh == nil {
		return "", "", false
	}
	if patch != nil && patch.HarnessConfig != nil {
		return "", "", false
	}
	if old.HarnessConfig == "" || fresh.HarnessConfig == old.HarnessConfig {
		return "", "", false
	}
	return old.HarnessConfig, fresh.HarnessConfig, true
}

// implicitHarnessSwitchMessage builds the 412 error message for an unrequested
// harness-config change, including any recorded-harness drop warning and the
// experiment-gated --harness instruction.
func implicitHarnessSwitchMessage(from, to string, dropWarnings []string) string {
	detail := ""
	for _, w := range dropWarnings {
		if strings.Contains(w, "harness config") {
			detail = fmt.Sprintf(" (the recorded harness config is no longer usable: %s)", w)
			break
		}
	}
	target := to
	if target == "" {
		target = "<name>"
	}
	return fmt.Sprintf("reincarnate would change harness config from %q to %q%s. Pass --harness %s to switch (resets the agent's home; --harness requires the %s experiment), or restore harness config %q.",
		from, to, detail, target, experiments.ReincarnateHarnessSwitch, from)
}
