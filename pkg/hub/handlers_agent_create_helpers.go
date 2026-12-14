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
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/templateoverrides"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// userIDFromIdentity returns the user's ID when identity is a non-nil
// UserIdentity, and "" for agents, brokers, or nil identities.
func userIDFromIdentity(identity Identity) string {
	if isNilIdentity(identity) {
		return ""
	}
	if u, ok := identity.(UserIdentity); ok {
		return u.ID()
	}
	return ""
}

// resolveTemplate looks up a template by ID or name/slug.
// It tries: 1) by ID, 2) by slug in project scope (when projectID != ""),
// 3) by slug in user scope (when userID != ""), 4) by slug in global scope.
// Returns nil if not found, or an error for actual failures.
func (s *Server) resolveTemplate(ctx context.Context, templateRef, projectID, userID string) (*store.Template, error) {
	return resolveTemplateRef(ctx, s.store, templateRef, projectID, userID)
}

// resolveTemplateForIdentity resolves templateRef for an authenticated caller
// in the documented scope order (ID -> project -> user -> global), skipping
// slug-resolved candidates the caller is not authorized to read (mirroring the
// CLI's scopeNotVisible fallback in cmd/template_resolution.go). A candidate
// matched by explicit ID is returned unfiltered so the caller's
// authorizeResolvedTemplate gate turns an unauthorized cross-scope ID into
// not-found rather than falling through to another template.
func (s *Server) resolveTemplateForIdentity(ctx context.Context, identity Identity, templateRef, projectID string) (*store.Template, error) {
	return resolveTemplateRefWithFilter(ctx, s.store, templateRef, projectID, userIDFromIdentity(identity), func(tmpl *store.Template) bool {
		return s.authorizeResolvedTemplate(ctx, identity, tmpl)
	})
}

// resolveTemplateRef resolves templateRef by ID, then by slug in the
// project's scope (when projectID != ""), then by slug in the user's scope
// (when userID != ""), then by slug in the global scope. It returns nil and
// no error when nothing matches.
func resolveTemplateRef(ctx context.Context, st store.Store, templateRef, projectID, userID string) (*store.Template, error) {
	return resolveTemplateRefWithFilter(ctx, st, templateRef, projectID, userID, nil)
}

func resolveTemplateRefWithFilter(ctx context.Context, st store.Store, templateRef, projectID, userID string, allowSlug func(*store.Template) bool) (*store.Template, error) {
	// Try looking up by ID first (the CLI typically resolves names to IDs)
	template, err := st.GetTemplate(ctx, templateRef)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if template != nil {
		return template, nil
	}

	// Try by slug/name within project scope
	if projectID != "" {
		template, err = st.GetTemplateBySlug(ctx, templateRef, store.TemplateScopeProject, projectID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if template != nil && (allowSlug == nil || allowSlug(template)) {
			return template, nil
		}
	}

	// Try by slug/name within user scope
	if userID != "" {
		template, err = st.GetTemplateBySlug(ctx, templateRef, store.TemplateScopeUser, userID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if template != nil && (allowSlug == nil || allowSlug(template)) {
			return template, nil
		}
	}

	// Try global scope
	template, err = st.GetTemplateBySlug(ctx, templateRef, store.TemplateScopeGlobal, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if template != nil && (allowSlug == nil || allowSlug(template)) {
		return template, nil
	}
	return nil, nil
}

// authorizeResolvedTemplate reports whether identity may read the resolved
// template candidate before it is used to populate a new agent's applied
// config. resolveTemplate's first lookup arm resolves by ID across every
// scope, so a candidate it returns is not yet known to be one the caller may
// see — this establishes that, mirroring the read-authorization gate every
// other template read surface applies via templateResource (ptone/scion#1916).
//
// A nil template needs no check. A nil identity is fail-closed, not a
// pass: both of this gate's callers already require an identity before they
// can reach it (createAgentInProject runs behind authorizeAgentCreate, which
// rejects a nil identity outright, and the scheduler path's creatorIdentity
// is resolved from a scheduled event's CreatedBy before dispatch ever calls
// this — an empty/unresolvable creator fails the dispatch first). A
// background/system context that has no principal to check against, such as
// ValidateStartupDefaults, must not call this gate at all — it calls
// resolveTemplate directly and never surfaces the candidate to a caller, so
// there is nothing here for it to pass through. If a genuine internal path
// ever needs to bypass this check, it must do so explicitly (e.g. a
// documented system-principal Identity), not by leaving identity nil.
// A global-scope template is the hub-wide catalog — no confidentiality
// boundary applies, the same rule filterHubWideTemplateGrants encodes for
// the curated hub-member/hub-viewer grant (ptone/scion#1901/#1916). It is
// checked directly here, rather than relying on that grant, because it must
// also cover agent and broker principals, which never hold a
// hub-member-equivalent grant of their own but must still be able to resolve
// the hub-wide default template (e.g. a delegate agent's scheduled dispatch
// applying the hub's DefaultTemplate setting). A broker identity is scoped
// by brokerMayReadCatalogResource for the same reason getTemplateV2 and
// handleTemplateDownload use it: brokers read templates during agent
// creation (hydration) over HMAC auth, not as user principals, but that is
// authority to hydrate the projects they serve plus the hub-wide catalog —
// already covered by the global-scope check above — not every project's or
// user's private template.
func (s *Server) authorizeResolvedTemplate(ctx context.Context, identity Identity, tmpl *store.Template) bool {
	if tmpl == nil {
		return true
	}
	if identity == nil {
		return false
	}
	if tmpl.Scope == store.TemplateScopeGlobal {
		return true
	}
	if broker := GetBrokerIdentityFromContext(ctx); broker != nil {
		return s.brokerMayReadCatalogResource(ctx, broker, tmpl.Scope, tmpl.ScopeID)
	}
	if s.authzService == nil {
		return false
	}
	return s.authzService.CheckAccess(ctx, identity, templateResource(tmpl), ActionRead).Allowed
}

// templateHarnessConfigName is the single source of the template rung's
// harness-config name: the template's declared harness_config /
// default_harness_config (both land in Template.DefaultHarnessConfig), or ""
// when it declares none. Both template rungs (deriveAgentConfig and
// resolveDerivedConfig's own fallback) use it so they cannot drift.
//
// It deliberately does NOT fall back to Template.Harness (ptone/scion#601
// item 2, product decision (a)). That field is a harness *type* — and for any
// template whose name merely contains claude/gemini/opencode/codex it is
// inferred from the name (inferHarnessFromName) — not a harness-config slug.
// Using it as one filled the slot before applyHubAgentDefaults, so a hub
// operator's agent_defaults.default_harness_config silently lost to a
// name-inferred type, and it diverged from the broker resolver
// (pkg/config.ResolveHarnessConfigName), which never treats a template's
// harness type as a config name. With no declared name, the hub default and
// then broker-side resolution (profile / settings defaults) decide.
func templateHarnessConfigName(template *store.Template) string {
	if template == nil {
		return ""
	}
	return template.DefaultHarnessConfig
}

type templateDefaultHarnessConfigCtxKey struct{}

// withTemplateDefaultHarnessConfig records on ctx that the template rung of
// deriveAgentConfig supplied the agent's harness-config name from the
// template's explicit default_harness_config (not its bare Harness type), so
// resolveDerivedConfig can WARN when that name does not resolve
// (ptone/scion#620). Carried rather than inferred, like
// withHubDefaultHarnessConfig.
func withTemplateDefaultHarnessConfig(ctx context.Context) context.Context {
	return context.WithValue(ctx, templateDefaultHarnessConfigCtxKey{}, true)
}

// templateDefaultHarnessConfigFromContext reports whether the agent's
// harness-config name came from the template's default_harness_config.
func templateDefaultHarnessConfigFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(templateDefaultHarnessConfigCtxKey{}).(bool)
	return v
}

type projectTemplateOverrideHarnessConfigCtxKey struct{}

// withProjectTemplateOverrideHarnessConfig records on ctx that the
// project per-template override rung of deriveAgentConfig supplied the
// agent's harness-config name, so resolveDerivedConfig can WARN when that
// name does not resolve in the Hub catalog.
func withProjectTemplateOverrideHarnessConfig(ctx context.Context) context.Context {
	return context.WithValue(ctx, projectTemplateOverrideHarnessConfigCtxKey{}, true)
}

// projectTemplateOverrideHarnessConfigFromContext reports whether the agent's
// harness-config name came from a project per-template override.
func projectTemplateOverrideHarnessConfigFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(projectTemplateOverrideHarnessConfigCtxKey{}).(bool)
	return v
}

// effectiveTemplateSlug returns the normalized template slug used to look up
// project per-template overrides. Prefers resolvedTemplate.Slug so creating an
// agent by template UUID still matches a slug-keyed override, falling back to
// agentTemplate for broker-local templates not registered on the Hub.
func effectiveTemplateSlug(resolvedTemplate *store.Template, agentTemplate string) string {
	if resolvedTemplate != nil && resolvedTemplate.Slug != "" {
		return templateoverrides.NormalizeSlug(resolvedTemplate.Slug)
	}
	return templateoverrides.NormalizeSlug(agentTemplate)
}

// lookupProjectTemplateOverride reads the project's scion.dev/template-overrides
// annotation and returns the override for slug, or nil if absent. Malformed
// stored JSON logs a WARN and degrades gracefully to nil (never fails create).
func lookupProjectTemplateOverride(agent *store.Agent, project *store.Project, slug string) *hubclient.ProjectTemplateOverride {
	if project == nil || project.Annotations == nil || slug == "" {
		return nil
	}
	raw := project.Annotations[projectSettingTemplateOverrides]
	if raw == "" {
		return nil
	}
	ov, err := templateoverrides.Lookup(raw, slug)
	if err != nil {
		agentName, agentID := "", ""
		if agent != nil {
			agentName, agentID = agent.Name, agent.ID
		}
		slog.Warn("ignoring invalid project template overrides annotation",
			"agent", agentName, "agent_id", agentID, "project_id", project.ID, "error", err)
		return nil
	}
	return ov
}

// buildAppliedConfig constructs an AgentAppliedConfig from a CreateAgentRequest.
// When req.Config is a ScionConfig, its fields are extracted into the applied config
// and the full ScionConfig is preserved as InlineConfig for threading to the broker.
func (s *Server) buildAppliedConfig(req CreateAgentRequest, creatorName string, effectiveRole AgentRole) *store.AgentAppliedConfig {
	ac := &store.AgentAppliedConfig{
		DockerCheck: req.DockerCheck,
		Profile:     req.Profile,
		// HarnessConfig starts at the requester's explicit value only.
		// Project-annotation and template-default resolution happen later, in
		// deriveAgentConfig — not here — so this stays a true record of what
		// the requester asked for (CreateInputs relies on that below).
		HarnessConfig: req.HarnessConfig,
		HarnessAuth:   req.HarnessAuth,
		Task:          req.Task,
		Attach:        req.Attach,
		Branch:        req.Branch,
		Workspace:     req.Workspace,
		CreatorName:   creatorName,
		AgentRole:     string(effectiveRole),
	}

	ac.NoAuth = req.NoAuth

	if req.Config != nil {
		// cleared_fields is hub bookkeeping for clears made after creation
		// (nextClearedFields); a new agent starts with none, whatever the
		// request carries (ptone/scion#3906).
		req.Config.ClearedFields = nil
		// changed_fields likewise records changes made after creation
		// (nextChangedFields; ptone/scion#3982).
		req.Config.ChangedFields = nil
		ac.Image = req.Config.Image
		// Env gets its own map, never req.Config.Env itself: ac.InlineConfig
		// below IS req.Config, so sharing the map would let every later
		// AppliedConfig.Env writer (the project auto-expose tier, the
		// post-dispatch resolved-env merge) leak into InlineConfig.Env,
		// which holds the requester's explicit keys only.
		ac.Env = maps.Clone(req.Config.Env)
		ac.Model = req.Config.Model
		ac.ThinkingLevel = req.Config.ThinkingLevel

		// Extract ScionConfig-specific fields. Explicit top-level CLI flags
		// (req.HarnessConfig) outrank inline --config values; within the inline
		// config, default_harness_config wins over harness_config to match
		// config.ResolveHarnessConfigName (ptone/scion#11241).
		if ac.HarnessConfig == "" {
			if req.Config.DefaultHarnessConfig != "" {
				ac.HarnessConfig = req.Config.DefaultHarnessConfig
			} else if req.Config.HarnessConfig != "" {
				ac.HarnessConfig = req.Config.HarnessConfig
			}
		}
		if req.Config.AuthSelectedType != "" {
			ac.HarnessAuth = req.Config.AuthSelectedType
		}
		if req.Config.Task != "" && ac.Task == "" {
			ac.Task = req.Config.Task
		}

		// Preserve the full inline config for the broker
		ac.InlineConfig = req.Config
	}

	if harness.IsNoAuthType(ac.HarnessAuth) {
		ac.NoAuth = true
	}

	// Snapshot the explicit inputs now, before resolveDerivedConfig (called
	// later, from populateAgentConfig) has a chance to fill in template/
	// harness-config/hub-default values on top of them. This is the only
	// point at which "explicit" and "derived" are still distinguishable —
	// several of these fields (Image, Model, Env, HarnessAuth, Workspace,
	// Branch) are dual-purpose: resolveDerivedConfig/populateAgentConfig only
	// fill them when empty, so a later read of agent.AppliedConfig cannot
	// tell "the user set this" from "the template/hub defaulted it".
	// `scion reincarnate` (design §3.3 Amendment A1) replays CreateInputs,
	// not the live AppliedConfig, so a migrated agent's derived fields are
	// recomputed fresh instead of inheriting a stale generation's values.
	//
	// InlineConfig is deep-copied rather than aliased: resolveDerivedConfig
	// mutates agent.AppliedConfig.InlineConfig in place (e.g. stamping hub
	// telemetry defaults), and CreateInputs must not observe that mutation
	// through a shared pointer.
	ac.CreateInputs = &store.AgentCreateInputs{
		InlineConfig: deepCopyScionConfig(req.Config),
		// NoAuth is req.NoAuth, NOT ac.NoAuth: by this point ac.NoAuth may
		// already have been flipped true by the ac.HarnessAuth=="none" check
		// just above, which is a derived consequence of an explicit
		// HarnessAuth request, not an explicit NoAuth request in its own
		// right. req.NoAuth already reflects the role=none mapping the
		// caller applies before calling buildAppliedConfig (role is itself a
		// kept field, so its NoAuth consequence must be captured as
		// explicit too — see design §3.4 Amendment A3.1 and
		// AgentCreateInputs.NoAuth's doc comment).
		NoAuth:        req.NoAuth,
		HarnessConfig: ac.HarnessConfig,
		HarnessAuth:   ac.HarnessAuth,
		Profile:       ac.Profile,
		ThinkingLevel: ac.ThinkingLevel,
		Branch:        ac.Branch,
		Workspace:     ac.Workspace,
	}

	return ac
}

// deepCopyScionConfig returns an independent copy of cfg via a JSON
// marshal/unmarshal round trip, so the caller can hold onto a snapshot that
// later in-place mutation of the original cannot reach. Returns nil for a nil
// input, and nil (with the error swallowed) if marshaling ever fails — that
// can only happen for a pathological ScionConfig (e.g. a channel or func
// field, none of which the type has today), and a snapshot miss here is not
// worth failing agent creation over.
func deepCopyScionConfig(cfg *api.ScionConfig) *api.ScionConfig {
	if cfg == nil {
		return nil
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil
	}
	var out api.ScionConfig
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return &out
}

// populateAgentConfig enriches an agent's AppliedConfig with project-derived and
// template-derived fields after the initial config block has been set up.
// It populates GitClone config from project labels for git-anchored projects, and
// sets template ID, hash, and hub access scopes from the resolved template.
//
// It returns an error only when the project workspace path could not be
// resolved because workspace storage is unavailable (wraps
// errWorkspaceStorageUnavailable). Creating the agent anyway would leave
// Workspace empty, and the broker would fall back to the legacy local
// project path: the agent would run against the wrong workspace. Every other
// failure here stays best-effort.
func (s *Server) populateAgentConfig(ctx context.Context, agent *store.Agent, project *store.Project, resolvedTemplate *store.Template) error {
	if agent.AppliedConfig == nil {
		return nil
	}

	// Populate GitClone config for git-anchored projects (per-agent clone mode).
	// Shared-workspace git projects skip clone — agents mount the shared workspace instead.
	// The shared workspace's own clone settings travel separately, at
	// dispatch time (sharedWorkspaceCloneConfig), so they never turn on the
	// broker's per-agent clone mode.
	if project != nil && project.GitRemote != "" && !project.IsSharedWorkspace() {
		cloneURL, defaultBranch := projectCloneSource(project)
		defaultDepth := 1
		agent.AppliedConfig.GitClone = &api.GitCloneConfig{
			URL:    cloneURL,
			Branch: defaultBranch,
			Depth:  &defaultDepth,
		}
	}

	// Populate workspace path for hub-managed projects and shared-workspace git projects.
	// When the user provided a relative workspace (project subdirectory), preserve it
	// verbatim -- the broker will resolve it against its own project root.
	// Empty-per-agent projects are skipped: Workspace stays empty and the
	// broker provisions a private per-agent directory (design #2703 §2.1).
	if mountsHubProjectWorkspace(project) {
		existingWorkspace := agent.AppliedConfig.Workspace
		if existingWorkspace == "" {
			resolved, err := s.projectWorkspaceResolved(project)
			switch {
			case err != nil:
				if errors.Is(err, errWorkspaceStorageUnavailable) {
					return err
				}
			case s.remoteBrokerWithoutProjectPath(ctx, project, agent.RuntimeBrokerID):
				// A remote broker with no local path for the project
				// resolves the workspace itself: on the hub's shared
				// storage through its own mount of the share (its
				// workspace backend places the agent on the project's
				// leaf); for a non-git project on a local-backend hub in
				// its own project directory, populated by the CLI
				// workspace bootstrap (the linked non-git exception). The hub's path
				// need not exist on that broker, so it is not recorded;
				// later dispatches are built from this row.
			default:
				// On a shared backend the workspace leaf is created here
				// if missing, through the layout authority's Provisioner
				// (the same leaf contract the brokers use), so the
				// co-located broker given this path finds it. The hub
				// used to create its own copy at project create.
				if resolved.Backend.Shared() {
					p, leafErr := s.leafProvisioner(resolved)
					if leafErr == nil {
						_, leafErr = p.EnsureLeaf(resolved)
					}
					if leafErr != nil {
						s.projectsLogger().Warn("failed to create the project workspace on shared storage",
							"project_id", project.ID, "error", leafErr)
						return fmt.Errorf("project workspace: %w", errWorkspaceStorageUnavailable)
					}
				}
				agent.AppliedConfig.Workspace = resolved.HostPath
			}
		}
	}

	// For shared-workspace git projects, default the branch to the project's
	// default branch (the workspace's current branch) instead of the agent slug.
	if project != nil && project.IsSharedWorkspace() && agent.AppliedConfig.Branch == "" {
		defaultBranch := project.Labels[store.LabelDefaultBranch]
		if defaultBranch == "" {
			defaultBranch = "main"
		}
		agent.AppliedConfig.Branch = defaultBranch
	}

	if err := s.resolveDerivedConfig(ctx, agent, project, resolvedTemplate); err != nil {
		return err
	}
	if guard := noAuthFallbackGuardFrom(ctx); guard != nil && guard.refused {
		return errNoAuthFallbackRefused
	}
	return nil
}

// errNoAuthFallbackRefused reports an agent create refused because it would
// have fallen back to no credentials (NoAuth) while the caller forbade that
// fallback (withNoAuthFallbackForbidden).
var errNoAuthFallbackRefused = errors.New("the agent has no credentials for its harness, and the no-auth fallback is not allowed for this create")

type managedAgentCreateKey struct{}

// withManagedAgentCreate marks ctx as a hub-direct managed-agent create so
// config derivation (deriveAgentConfig, profileDefaultSAUnlessPinned) never
// stamps a Runtime Broker default profile onto the agent before agent.Runtime
// is recorded by managedAgentCreate.
func withManagedAgentCreate(ctx context.Context) context.Context {
	return context.WithValue(ctx, managedAgentCreateKey{}, true)
}

func managedAgentCreateFrom(ctx context.Context) bool {
	v, _ := ctx.Value(managedAgentCreateKey{}).(bool)
	return v
}

type noAuthFallbackGuardKey struct{}

// noAuthFallbackGuard records whether a create carrying it was refused.
type noAuthFallbackGuard struct{ refused bool }

// withNoAuthFallbackForbidden marks ctx so that an agent create on it never
// takes the auto no-auth fallback (drop-to-shell with no credentials): the
// create fails with errNoAuthFallbackRefused before any agent is stored. It
// is internal to the hub; no request field reaches it. The welcome project's
// coordinator uses it.
func withNoAuthFallbackForbidden(ctx context.Context) context.Context {
	return context.WithValue(ctx, noAuthFallbackGuardKey{}, &noAuthFallbackGuard{})
}

func noAuthFallbackGuardFrom(ctx context.Context) *noAuthFallbackGuard {
	g, _ := ctx.Value(noAuthFallbackGuardKey{}).(*noAuthFallbackGuard)
	return g
}

// remoteBrokerWithoutProjectPath reports whether brokerID names a remote
// (non-embedded) runtime broker that has no local path for project.
func (s *Server) remoteBrokerWithoutProjectPath(ctx context.Context, project *store.Project, brokerID string) bool {
	if brokerID == "" || s.isEmbeddedBroker(brokerID) {
		return false
	}
	provider, err := s.store.GetProjectProvider(ctx, project.ID, brokerID)
	return err != nil || provider.LocalPath == ""
}

// projectCloneSource returns the URL and branch to clone a git-anchored
// project from: the clone-url label (or the git remote), and the
// default-branch label (or "main").
func projectCloneSource(project *store.Project) (cloneURL, branch string) {
	cloneURL = resolveCloneURL(project.Labels[store.LabelCloneURL], project.GitRemote)
	branch = project.Labels[store.LabelDefaultBranch]
	if branch == "" {
		branch = "main"
	}
	return cloneURL, branch
}

// sharedWorkspaceCloneConfig returns the clone settings for the workspace of
// a shared-plain git project, or nil for any other project. They describe
// the same full clone of the default branch the hub makes for the project's
// own workspace (cloneSharedWorkspaceProject), with TokenRemote set to the
// project's recorded git remote so the git token is offered only to a clone
// of that remote.
//
// They are sent to the broker separately from AppliedConfig.GitClone, which
// stays nil for these projects: GitClone would make the broker clone into a
// per-agent workspace. Only the Kubernetes runtime uses these settings, in
// the workspace-provision init container of an NFS-backed workspace
// (RunConfig.GitCloneForInit), where the first agent to start clones the
// repository into the shared workspace.
func sharedWorkspaceCloneConfig(project *store.Project) *api.GitCloneConfig {
	if project == nil || !project.IsSharedWorkspace() {
		return nil
	}
	cloneURL, branch := projectCloneSource(project)
	if cloneURL == "" {
		return nil
	}
	fullClone := 0
	return &api.GitCloneConfig{URL: cloneURL, Branch: branch, Depth: &fullClone, TokenRemote: project.GitRemote}
}

// deriveAgentConfig is create's whole config-resolution pipeline, run after
// an agent's explicit inputs are set up (buildAppliedConfig on the create
// path; the scheduled-dispatch path's equivalent inline setup in server.go):
// resolve the harness-config name (project annotation, then template
// default, when the requester didn't give one explicitly), apply
// project-level defaults, then hub operational defaults (recording via ctx
// whether the hub default supplied HarnessConfig, for
// resolveDerivedConfig's not-found log-level attribution), then the full
// populateAgentConfig pass (GitClone/Workspace/Branch, then
// resolveDerivedConfig).
//
// Both agent-create call sites call this instead of open-coding these steps
// — the harness-config rung included — so the two pipelines cannot drift,
// and a future change here cannot silently go missing from one of them (or
// from a hand-written "recipe" comment: see resolveDerivedConfig's doc
// comment for why that's a rule here rather than a list). `scion
// reincarnate` calls it too, on a freshly built AppliedConfig containing
// only kept fields and explicit inputs — including GCPIdentity, which the
// auto-no-auth check below reads — never on an existing agent's config.
//
// Per-field precedence differs by field, because of where each tier is
// applied:
//   - Model: request > project > template > hub (ptone/scion#4222). The
//     template rung (from the template's AgentConfig snapshot) runs here,
//     after applyProjectDefaults and before applyHubAgentDefaults, so the
//     hub default fills only when the template and the project both leave
//     the model unset.
//   - ThinkingLevel: request > project > template > hub (ptone/scion#4223),
//     with its template rung placed exactly like the model rung.
//   - HarnessConfig: request > project > template > hub. The template rung
//     also runs here, but BEFORE applyHubAgentDefaults, so the hub-wide
//     default only fills a slot that request, project, AND template all
//     left empty (design §5.2 risk (b);
//     TestCreateAgent_HubDefaultHarnessConfig_LosesToTemplate pins this).
//     "Template" means only the template's declared harness_config/
//     default_harness_config, never its harness type (ptone/scion#601
//     item 2), so a harness-type-only template leaves the slot to the hub
//     default.
//
// It returns populateAgentConfig's error: non-nil only when workspace
// storage is unavailable (errWorkspaceStorageUnavailable). Callers must not create the agent then.
func (s *Server) deriveAgentConfig(ctx context.Context, agent *store.Agent, project *store.Project, resolvedTemplate *store.Template) error {
	if agent.IsDockerCheck() {
		// Keep the launch record faithful to the pinned executable. No
		// model, interactive defaults, auto-auth or templates apply here.
		ac := agent.AppliedConfig
		hc, err := s.resolveActiveHarnessConfigBySlug(ctx, agent.ProjectID, ac.HarnessConfig)
		if err != nil || hc == nil {
			return err // validDockerCheckLaunch requires a synced ID and hash.
		}
		hook, err := s.store.GetActiveProjectPreStartHook(ctx, agent.ProjectID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if hook != nil {
			ac.ProjectPreStartHookID = hook.ID // Refuse without copying the script.
		}
		ac.HarnessConfigID, ac.HarnessConfigHash = hc.ID, hc.ContentHash
		s.stampAgentHarness(ctx, agent, hc)
		return nil
	}
	// Harness-config resolution: request (already on AppliedConfig.HarnessConfig
	// from the explicit-inputs setup) > project annotation > template default.
	// A default that is not a harness-config name is dropped with a warning
	// naming its tier (dropUnusableDefaultHarnessConfig), so it is never
	// stored or dispatched. So is an explicit value replayed from an agent's
	// recorded create inputs (reincarnate) that predates the request check.
	dropUnusableDefaultHarnessConfig(ctx, agent, harnessConfigTierRecorded)

	// Project per-template override rung (ptone/scion#7880): evaluated between
	// explicit request inputs and project-wide defaults when
	// hub.project_template_overrides is enabled.
	var templateOverride *hubclient.ProjectTemplateOverride
	if s.experimentEnabled(experiments.ProjectTemplateOverrides) {
		slug := effectiveTemplateSlug(resolvedTemplate, agent.Template)
		templateOverride = lookupProjectTemplateOverride(agent, project, slug)
		if agent.AppliedConfig.HarnessConfig == "" && templateOverride != nil && templateOverride.HarnessConfig != "" {
			if templateoverrides.IsReservedShellHarnessConfig(templateOverride.HarnessConfig) {
				slog.Warn("project template override harness config ignored: reserved shell harness",
					"agent", agent.Name, "agent_id", agent.ID, "template", slug)
			} else {
				agent.AppliedConfig.HarnessConfig = templateOverride.HarnessConfig
				if !dropUnusableDefaultHarnessConfig(ctx, agent, harnessConfigTierProjectTemplate) {
					ctx = withProjectTemplateOverrideHarnessConfig(ctx)
				}
			}
		}
	}

	if agent.AppliedConfig.HarnessConfig == "" && project != nil && project.Annotations != nil {
		agent.AppliedConfig.HarnessConfig = project.Annotations[projectSettingDefaultHarnessConfig]
		dropUnusableDefaultHarnessConfig(ctx, agent, harnessConfigTierProject)
	}
	if agent.AppliedConfig.HarnessConfig == "" {
		if name := templateHarnessConfigName(resolvedTemplate); name != "" {
			agent.AppliedConfig.HarnessConfig = name
			if !dropUnusableDefaultHarnessConfig(ctx, agent, harnessConfigTierTemplate) {
				ctx = withTemplateDefaultHarnessConfig(ctx)
			}
		}
	}

	// Per-template model and thinking-level overrides fill empty slots ahead
	// of project-wide defaults (request > project-template-override > project).
	if templateOverride != nil {
		if agent.AppliedConfig.Model == "" && templateOverride.Model != "" {
			agent.AppliedConfig.Model = templateOverride.Model
		}
		if agent.AppliedConfig.ThinkingLevel == nil && templateOverride.ThinkingLevel != nil {
			level := *templateOverride.ThinkingLevel
			agent.AppliedConfig.ThinkingLevel = &level
		}
	}

	// Project-level defaults: limits, resources, and any of HarnessConfig/
	// HarnessAuth/Model/ThinkingLevel/Profile the rungs above left empty. Its
	// own harness-config fill is a no-op here in practice (the rung above
	// already applied the same annotation), kept for parity with the
	// non-harness-config fields it also fills. It never fills a value that
	// is not a harness-config name, so a project default the rung above
	// dropped stays dropped.
	// A pinned (flat) agent takes no default Runtime Broker Profile: the
	// project active profile is dropped with a dispatch warning. A hub-direct
	// managed agent has no Runtime Broker at all and silently ignores any
	// project active profile without emitting a flat-broker warning.
	priorProfile := agent.AppliedConfig.Profile
	applyProjectDefaults(agent.AppliedConfig, project)
	if managedAgentCreateFrom(ctx) || isManagedAgentRuntime(agent.Runtime) {
		agent.AppliedConfig.Profile = priorProfile
	} else if agent.IsPinned() && agent.AppliedConfig.Profile != priorProfile {
		dropped := agent.AppliedConfig.Profile
		agent.AppliedConfig.Profile = priorProfile
		addDispatchWarnings(ctx, flatDefaultProfileDroppedWarning(dropped, agent.PinnedRuntimeBrokerID))
		slog.Warn("default Runtime Broker Profile not applied to a flat Runtime Broker agent",
			"agent", agent.Name, "agent_id", agent.ID, "profile", dropped, "runtime_broker_id", agent.PinnedRuntimeBrokerID)
	}

	// Template model and thinking-level rungs — after the request and
	// project tiers, before the hub default (ptone/scion#4222): request >
	// project > template > hub. The model is a job key read from the
	// template's job config (its stripped AgentConfig snapshot).
	//
	// Thinking level is a job key too and takes the same rung
	// (ptone/scion#4223), so the hub default_thinking_level fills only when
	// the request, the project and the template all leave it unset.
	if agent.AppliedConfig.Model == "" || agent.AppliedConfig.ThinkingLevel == nil {
		if jc := s.templateJobConfig(ctx, resolvedTemplate); jc != nil {
			if agent.AppliedConfig.Model == "" && jc.Model != "" {
				agent.AppliedConfig.Model = jc.Model
			}
			if agent.AppliedConfig.ThinkingLevel == nil && jc.ThinkingLevel != nil {
				level := *jc.ThinkingLevel
				agent.AppliedConfig.ThinkingLevel = &level
			}
		}
	}

	// No broker gets more than the requester's telemetry on/off
	// (dispatchTelemetry); say so when the request set more.
	s.warnRequesterTelemetryDropped(ctx, agent)

	// Hub operational agent_defaults — strictly between applyProjectDefaults
	// (and the template model and thinking-level rungs) and
	// populateAgentConfig. See
	// applyHubAgentDefaults for why that placement is the whole point:
	// running it before the template rungs above would let the hub default
	// beat the template for HarnessConfig, Model and ThinkingLevel.
	if applyHubAgentDefaults(agent.AppliedConfig, s.hubAgentDefaults()) {
		if !dropUnusableDefaultHarnessConfig(ctx, agent, harnessConfigTierHub) {
			ctx = withHubDefaultHarnessConfig(ctx)
		}
	}

	return s.populateAgentConfig(ctx, agent, project, resolvedTemplate)
}

// resolveDerivedConfig is fill-if-empty, not recompute-against-the-catalog:
// for most fields (HarnessConfigID/Hash, ProjectPreStartHookID/Script) it
// only writes a slot on agent.AppliedConfig that is still empty, and leaves
// an already-populated slot alone. Calling it on an agent's EXISTING
// (already-derived) AppliedConfig therefore keeps every stale value from
// that derivation — it cannot tell "the caller set this explicitly" from
// "a previous call to this function derived it".
//
// This function alone does not reproduce what create does to an agent's
// config: a hand-written recipe of "call this plus N other steps" is fragile,
// because a future change to the pipeline can add a step and update only one
// caller. So this is a rule, not a list: a caller that
// wants create's result — `scion reincarnate` is the only one — must reuse
// create's own code for everything from harness-config resolution through
// populateAgentConfig, not re-derive a shortened version of it. That shared
// code is the deriveAgentConfig helper (design §3.3 Amendment A1); call
// deriveAgentConfig on a freshly built AppliedConfig holding only kept
// fields and explicit inputs, never on an existing agent's config, and never
// call this function on its own expecting it to stand in for that helper.
//
// The fresh config must also carry AppliedConfig.GCPIdentity (a kept field,
// copied from the outgoing generation) before deriveAgentConfig runs: the
// auto-no-auth fallback below reads it, through
// hasRequiredAuthCredentials -> agentGCPCredentialsAvailable, and a config
// missing it can flip NoAuth/HarnessAuth where create did not.
//
// For context, not as a substitute for reusing deriveAgentConfig: the
// resulting per-field precedence differs by field, because of *where* each
// tier is applied. Model and ThinkingLevel are request > project >
// template > hub, all four applied by deriveAgentConfig before this function
// runs. HarnessConfig is request > project > template > hub, because
// deriveAgentConfig fills the harness-config rung (request > project
// annotation > template) before applyProjectDefaults/applyHubAgentDefaults
// run — so the hub-wide default_harness_config only applies when the
// request, the project annotation and the template all left the slot empty.
// applyHubAgentDefaults reports whether it supplied HarnessConfig via its
// bool return; it does not set the ctx flag itself — the caller does that by
// wrapping ctx with withHubDefaultHarnessConfig, and this function reads
// that wrapped ctx.
//
// Exceptions — these ignore whether the slot is already set:
//   - TemplateID and TemplateHash are replaced whenever resolvedTemplate is
//     non-nil. A template no longer sets HubAccessScopes (ptone/scion#4224);
//     an existing value is left as-is.
//   - Model-alias resolution: when AppliedConfig.Model is an alias, rewrites
//     it to the resolved concrete name, and overwrites a non-empty
//     InlineConfig.Model with that same resolved value (InlineConfig.Model
//     is untouched if it was already empty, and unaffected if
//     AppliedConfig.Model was not an alias).
//   - The auto-no-auth fallback can flip NoAuth to true and HarnessAuth from
//     "" to "none" based on a live credential check, and, once written, that
//     result is indistinguishable from an explicit --harness-auth none.
//   - InlineConfig.Skills is always rewritten by mergeInjectedSkills, and it
//     is neither fill-if-empty nor additive: whatever is already in Skills
//     on entry is relabeled Scope="template" (highest precedence), merged
//     with the *current* hub/user/project injections, and the result
//     overwrites Skills. The precondition this assumes is that incoming
//     Skills holds only the requester's explicit inline-config skills
//     (req.Config.Skills on create) — which this function labels
//     Scope="template" — and nothing a previous merge produced. (The Hub
//     template's own skills are not read here; dispatch adds them
//     separately.) Calling this on a config whose Skills was already merged
//     (by a prior call to this function) promotes every hub/user/project
//     skill in it to template scope, permanently outranking the live
//     injections — deleting the injection can no longer remove it. A caller
//     reconstructing explicit inputs for reincarnate must capture Skills
//     before this ever runs, not read it back out afterward, and a legacy
//     caller with no such capture must drop Skills entirely rather than pass
//     through whatever InlineConfig currently has.
//
// InlineConfig is not a record of the requester's explicit inputs after this
// runs: this function creates it when nil (mergeInjectedSkills always does,
// which is why a bare create's InlineConfig is never nil) and writes into it
// — the resolved Model alias and InlineConfig.Skills (see above). It no
// longer writes InlineConfig.Telemetry: hub and project telemetry are
// resolved per dispatch (dispatchTelemetry, ptone/scion#4222). The create
// path's config builder, buildAppliedConfig, sets AppliedConfig.InlineConfig
// to req.Config itself, so every InlineConfig write listed above also
// mutates the request. A caller that needs the original explicit request
// inputs (reincarnate does) must capture them before this runs, not read them
// back out of InlineConfig afterward.
//
// InlineConfig.Env is the exception: nothing here writes it. AppliedConfig.Env
// is a separate map (buildAppliedConfig clones it), so the
// SCION_AUTO_EXPOSE_PORTS project tier (resolveAutoExposeEnv) land in
// AppliedConfig.Env only, and InlineConfig.Env keeps the requester's explicit
// keys.
//
// Precondition: agent.AppliedConfig must be non-nil (populateAgentConfig's
// caller-facing guard covers today's only call site; a direct caller must
// check first).
//
// This is the tail end of populateAgentConfig, which is itself only part of
// create's config-resolution pipeline (see deriveAgentConfig). It is not, on
// its own or combined with just two apply-steps, a stand-in for that whole
// pipeline — see the rule above. What it deliberately does NOT touch:
// GitClone, Workspace, and Branch (kept verbatim across a reincarnation per
// design §3.3) — those are populated by populateAgentConfig above this call,
// before AppliedConfig is handed here.
func (s *Server) resolveDerivedConfig(ctx context.Context, agent *store.Agent, project *store.Project, resolvedTemplate *store.Template) error {
	// Populate template ID and hash if template was resolved. The agent role
	// determines hub access scopes; a template sets none (ptone/scion#4224).
	if resolvedTemplate != nil {
		agent.AppliedConfig.TemplateID = resolvedTemplate.ID
		agent.AppliedConfig.TemplateHash = resolvedTemplate.ContentHash
		agent.AppliedConfig.TemplateSourceURL = resolvedTemplate.SourceURL
		agent.AppliedConfig.TemplateSourceCommit = resolvedTemplate.SourceCommit

		// The template's job keys are not copied here. Its model is filled
		// by deriveAgentConfig's template rung, from the AgentConfig
		// snapshot. Its image, env and telemetry are not copied at all, for
		// any broker (ptone/scion#4222): image and telemetry are
		// environment keys a template cannot set (ptone/scion#4524), and
		// the template's own env reaches the agent from its file on the
		// broker, ranked by the environment-variable order.
	}

	// Populate harness config ID and hash for broker hydration.
	// Mirrors the template ID/hash stamping above: resolve the harness config
	// by slug (project scope first, then global) and stamp its ID and content
	// hash so the broker can fetch it from Hub storage.
	hcName := agent.AppliedConfig.HarnessConfig
	// Record where the name came from, for the not-found log level below. A
	// name that arrived from the project's default-harness-config annotation
	// is operator-supplied and displaced the template, so failing to resolve
	// it is worth a warning. Other provenances are classified below; a name
	// supplied on the request stays at DEBUG (see the level table).
	hcFromProjectTemplateOverride := hcName != "" && projectTemplateOverrideHarnessConfigFromContext(ctx)
	hcFromProjectAnnotation := hcName != "" && !hcFromProjectTemplateOverride && project != nil && project.Annotations != nil &&
		project.Annotations[projectSettingDefaultHarnessConfig] == hcName
	// A third provenance: the hub operational default_harness_config, applied
	// by applyHubAgentDefaults just above the call to this function. Carried on
	// the context rather than inferred by comparing hcName back against the
	// setting — that comparison cannot tell "the hub defaulted it" from "the
	// user named the same config the hub defaults to". Without this an operator
	// cannot tell a bad hub default from a bad project annotation in the log.
	// The !hcFromProjectAnnotation conjunct cannot currently be false when the
	// ctx flag is true — if the annotation supplied the name then the slot was
	// occupied and applyHubAgentDefaults never fired — so it is defence in
	// depth, not a live case. Kept so the two provenances stay mutually
	// exclusive by construction rather than by that reasoning holding.
	hcFromHubDefault := hcName != "" && !hcFromProjectTemplateOverride && !hcFromProjectAnnotation && hubDefaultHarnessConfigFromContext(ctx)
	// A fourth provenance (ptone/scion#620): the template's declared
	// harness_config/default_harness_config. It names a harness-config slug
	// on purpose, so failing to resolve it means the template author's choice
	// is silently replaced by whatever the broker finds on disk. Carried on
	// the context by deriveAgentConfig's template rung (same reason as the
	// hub default: a request naming the same slug is request provenance, not
	// template provenance), or set directly below when this function's own
	// template fallback fills it.
	hcFromTemplateDefault := hcName != "" && !hcFromProjectTemplateOverride && !hcFromProjectAnnotation && !hcFromHubDefault &&
		templateDefaultHarnessConfigFromContext(ctx)
	if hcName == "" && resolvedTemplate != nil {
		// A template default that is not a harness-config name was dropped
		// by deriveAgentConfig; it is not looked up here either.
		if name := templateHarnessConfigName(resolvedTemplate); harnessConfigNameAllowed(name) {
			hcName = name
		}
		hcFromTemplateDefault = hcName != ""
	}
	// resolvedHC is the hub harness config resolved below, if any; the
	// timezone capture at the end of this function reads its env.
	var resolvedHC *store.HarnessConfig
	if hcName != "" && agent.AppliedConfig.HarnessConfigID == "" {
		projectID := ""
		if project != nil {
			projectID = project.ID
		}
		// A non-active match refuses the create/reincarnate instead of falling
		// through to broker-local resolution. Any other lookup error is logged
		// by the resolver and the create goes on as for a name the hub does not
		// know.
		hc, err := s.resolveActiveHarnessConfigBySlug(ctx, projectID, hcName)
		if err != nil {
			var notActive *harnessConfigNotActiveError
			if errors.As(err, &notActive) {
				return err
			}
		}
		if hc != nil {
			resolvedHC = hc
			agent.AppliedConfig.HarnessConfigID = hc.ID
			agent.AppliedConfig.HarnessConfigHash = hc.ContentHash

			// Auto no-auth fallback: when auth is "auto" (empty) and the harness
			// config declares no_auth.behavior=drop-to-shell, check whether the
			// required auth credentials are available. If not, enable NoAuth so
			// the broker doesn't reject the agent for missing env vars.
			if !agent.AppliedConfig.NoAuth &&
				agent.AppliedConfig.HarnessAuth == "" &&
				hc.Config != nil &&
				hc.Config.NoAuthBehavior == "drop-to-shell" {
				hasCreds, err := s.hasRequiredAuthCredentials(ctx, agent, hc.Harness, hc.Config.AuthMeta)
				if guard := noAuthFallbackGuardFrom(ctx); guard != nil && (err != nil || !hasCreds) {
					// The caller forbade the fallback: refuse the create
					// instead of starting the agent with no credentials.
					guard.refused = true
					s.agentLifecycleLog.Info("Auto no-auth fallback refused by the caller: no credentials found",
						"agent_id", agent.ID, "harness", hc.Harness)
				} else if err != nil {
					s.agentLifecycleLog.Error("Failed to check auth credentials for fallback", "agent_id", agent.ID, "error", err)
				} else if !hasCreds {
					agent.AppliedConfig.NoAuth = true
					agent.AppliedConfig.HarnessAuth = harness.AuthTypeNone
					s.agentLifecycleLog.Info("Auto no-auth fallback: harness supports drop-to-shell and no credentials found",
						"agent_id", agent.ID, "harness", hc.Harness)
				}
			}
		} else {
			// Not-found is not an error here — the broker may still resolve the
			// name from its own search path — but it should not be entirely
			// silent either. The level tracks provenance:
			//
			//   WARN  — the name came from the project's
			//           scion.io/default-harness-config annotation. That
			//           annotation now outranks the template, so a stale or
			//           misspelled value displaced a known-good template value
			//           and the agent dispatches with no ID or hash for the
			//           broker to hydrate from Hub storage. An operator can fix
			//           it, so say so loudly.
			//
			//   WARN  — the name came from the hub operational
			//           agent_defaults.default_harness_config. Same argument,
			//           one tier lower and deployment-wide: a stale hub default
			//           silently costs every agent in the deployment its ID and
			//           hash. The two are distinguished in the log attributes
			//           so an operator knows which knob to turn.
			//
			//   WARN  — the name is the template's explicit
			//           default_harness_config (ptone/scion#620). The template
			//           author named a specific harness-config; if the hub has
			//           no record of it the agent silently runs on whatever
			//           the broker has on disk. Observability only — dispatch
			//           still proceeds (product decision on #620).
			//
			//   DEBUG — anything else: in practice a name supplied explicitly
			//           on the request (or carried over from an existing
			//           agent's config). The template's bare Harness type used
			//           to land here as the common case; since
			//           ptone/scion#601 item 2 it is never used as a
			//           harness-config name (see templateHarnessConfigName).
			projectID := ""
			if project != nil {
				projectID = project.ID
			}
			level := slog.LevelDebug
			if hcFromProjectTemplateOverride || hcFromProjectAnnotation || hcFromHubDefault || hcFromTemplateDefault {
				level = slog.LevelWarn
			}
			s.agentLifecycleLog.Log(ctx, level,
				"harness config not found in project or global scope; "+
					"agent will be dispatched without a config ID/hash and the broker must resolve it locally",
				"slug", hcName, "agent_id", agent.ID, "project_id", projectID,
				"from_project_template_override", hcFromProjectTemplateOverride,
				"from_project_annotation", hcFromProjectAnnotation,
				"from_hub_default", hcFromHubDefault,
				"from_template_default", hcFromTemplateDefault)
		}
	}

	// Stamp the pre-start hook for broker delivery.
	// Resolve the active hook and inline its script content into AppliedConfig
	// so the broker can stage it without an extra Hub round-trip. Mirrors the
	// HarnessConfigID stamping pattern above.
	//
	// Resolution is a two-step fallback (see
	// .design/project-prestart-hooks-extensions.md section 1):
	//   1. The project's active hook wins outright.
	//   2. Otherwise the hub-wide active hook applies, if any.
	//   3. Neither → no script staged.
	// Either way the broker stages a single file (30-project-custom) and
	// AppliedConfig.ProjectPreStartHookID records which hook it came from, so
	// no scope-specific fields are needed downstream.
	//
	// The hub fallback is entered only on a definitive "no project hook"
	// (ErrNotFound). Any other project-lookup failure (DB blip, duplicate rows)
	// is ambiguous: the project may well have an override we simply failed to
	// read, and silently staging the hub script in that case would run the
	// wrong code. On an ambiguous error we log and stage nothing.
	if isShellAgent(agent) {
		// Shell execution containers never run project or hub pre-start hooks
		// (security audit H3 / ptone/scion#8812 I1).
		if agent.AppliedConfig != nil {
			agent.AppliedConfig.ProjectPreStartHookID = ""
			agent.AppliedConfig.ProjectPreStartHookScript = ""
		}
	} else if project != nil && agent.AppliedConfig != nil && agent.AppliedConfig.ProjectPreStartHookID == "" {
		hook, hookErr := s.store.GetActiveProjectPreStartHook(ctx, project.ID)
		switch {
		case hookErr == nil:
			// 1. Project-scoped hook found — it takes precedence.
		case errors.Is(hookErr, store.ErrNotFound):
			// 2. No project hook — fall back to the hub-scoped hook, if any.
			var hubErr error
			hook, hubErr = s.store.GetActiveHubPreStartHook(ctx)
			if hubErr != nil {
				if !errors.Is(hubErr, store.ErrNotFound) {
					s.agentLifecycleLog.Warn("failed to resolve hub pre-start hook", "error", hubErr)
				}
				hook = nil
			}
		default:
			// 3. Ambiguous project lookup failure — stage nothing.
			s.agentLifecycleLog.Warn("failed to resolve project pre-start hook; skipping hook staging",
				"project_id", project.ID, "error", hookErr)
			hook = nil
		}

		if hook != nil {
			agent.AppliedConfig.ProjectPreStartHookID = hook.ID
			agent.AppliedConfig.ProjectPreStartHookScript = hook.Script
		}
	}

	// Record the resolved harness type for agent lists and events, which
	// derive the harness vendor from it without a harness-config lookup.
	s.stampAgentHarness(ctx, agent, resolvedHC)

	// Record the model size alias before it is resolved below. Every
	// precedence layer (request > project > template > hub) has already
	// written AppliedConfig.Model by now, so this is the alias of whichever
	// layer supplied the model. An explicit model ID or no model records
	// no size.
	if size := config.ModelSizeAlias(agent.AppliedConfig.Model); size != "" {
		agent.AppliedConfig.ModelSize = size
	}

	// Resolve model size aliases (e.g. "extra-large" → "fable") so that
	// AppliedConfig.Model and InlineConfig.Model carry the concrete model
	// name, and record any alias-declared thinking level on
	// AppliedConfig.ModelThinkingLevel for P2 precedence at dispatch.
	// When no rung set a model (decision D2), check the harness config's
	// default `model:` alias for its thinking level while leaving
	// AppliedConfig.Model empty so the broker resolves the model as today.
	if agent.AppliedConfig.Model != "" {
		resolved := s.resolveModelAliasWithLevelForAgent(ctx, agent, agent.AppliedConfig.Model)
		agent.AppliedConfig.ModelThinkingLevel = resolved.ThinkingLevel
		if resolved.Model != agent.AppliedConfig.Model {
			agent.AppliedConfig.Model = resolved.Model
			if agent.AppliedConfig.InlineConfig != nil && agent.AppliedConfig.InlineConfig.Model != "" {
				agent.AppliedConfig.InlineConfig.Model = resolved.Model
			}
		}
	} else if defaultModel := s.defaultHarnessModelForAgent(ctx, agent, resolvedHC); config.ModelSizeAlias(defaultModel) != "" {
		resolved := s.resolveModelAliasWithLevelForAgent(ctx, agent, defaultModel)
		agent.AppliedConfig.ModelThinkingLevel = resolved.ThinkingLevel
	} else {
		agent.AppliedConfig.ModelThinkingLevel = nil
	}

	// Telemetry is not written here (ptone/scion#4222). The hub telemetry
	// default and the project's TelemetryEnabled policy are resolved at each
	// dispatch from their live sources (dispatchTelemetry), so the agent
	// record keeps only the requester's own telemetry.

	// SCION_AUTO_EXPOSE_PORTS: explicit and project tiers. The hub default
	// is never written here; see resolveAutoExposeEnv.
	// Explicit keys come from explicitEnvOf.
	if agent.AppliedConfig != nil {
		resolveAutoExposeEnv(agent.AppliedConfig, project, explicitEnvOf(agent.AppliedConfig))
	}

	// Merge injected skills from hub/user/project scopes into InlineConfig.Skills
	// so the provisioner's existing Step 3b handles them.
	s.mergeInjectedSkills(ctx, agent, project)

	// Writer (a) of ExplicitTimezone, run unconditionally and last so that
	// creates with or without a template or harness config are covered: a
	// create-time TZ (request config.env, else the hub harness config; a
	// template cannot set TZ, ptone/scion#4524) becomes the agent's pin, and TZ
	// leaves the env records. Every create entry point (HTTP create,
	// scheduled spawn and reincarnate) reaches this via deriveAgentConfig.
	s.captureCreateTimezone(ctx, agent, resolvedHC)
	return nil
}

// resolveAutoExposeEnv resolves SCION_AUTO_EXPOSE_PORTS into ac.Env by the
// B1 order in settings-precedence.md, highest first:
//
//  1. user-explicit: the key is in explicit (the request's env snapshot,
//     CreateInputs.InlineConfig.Env). That value is already in ac.Env, so
//     nothing is written.
//  2. project annotation scion.io/auto-expose-ports-enabled: written into
//     ac.Env.
//  3. hub AutoExposePortsDefault: never written to the agent record. The
//     dispatcher sends it in api.HubAgentDefaults and the broker's
//     buildAgentEnv applies it only when no higher tier set the key;
//     harness-config env applies at the broker too.
//
// A template is not a tier: SCION_* is a reserved key a template cannot set
// (ptone/scion#4524), and the hub does not copy template env into the agent
// (ptone/scion#4222).
//
// explicit must be the request snapshot, not ac.Env, so a derived value is
// never mistaken for an explicit one. Neither InlineConfig.Env nor
// CreateInputs is written: the resolved value is derived, not explicit.
func resolveAutoExposeEnv(ac *store.AgentAppliedConfig, project *store.Project, explicit map[string]string) {
	if ac == nil {
		return
	}
	if _, ok := explicit[api.EnvAutoExposePorts]; ok {
		return
	}
	if project == nil || project.Annotations == nil {
		return
	}
	val, ok := project.Annotations[projectSettingAutoExposePortsEnabled]
	if !ok {
		return
	}
	enabled, err := strconv.ParseBool(val)
	if err != nil {
		return
	}
	if ac.Env == nil {
		ac.Env = make(map[string]string)
	}
	ac.Env[api.EnvAutoExposePorts] = strconv.FormatBool(enabled)
}

// explicitEnvOf returns the requester's explicit env for ac: the
// CreateInputs snapshot every create path takes before derivation, or, for a
// config without CreateInputs, InlineConfig.Env, which holds explicit keys
// only. The returned map is not a copy.
func explicitEnvOf(ac *store.AgentAppliedConfig) map[string]string {
	if ac == nil {
		return nil
	}
	if ci := ac.CreateInputs; ci != nil {
		if ci.InlineConfig != nil {
			return ci.InlineConfig.Env
		}
		return nil
	}
	if ac.InlineConfig != nil {
		return ac.InlineConfig.Env
	}
	return nil
}

// mergeInjectedSkills fetches injected-skills refs from hub, user, and project
// scopes and merges them with template-level skills (highest precedence) into
// agent.AppliedConfig.InlineConfig.Skills. Fetches are best-effort: errors are
// logged and that scope's skills are omitted for this provisioning.
func (s *Server) mergeInjectedSkills(ctx context.Context, agent *store.Agent, project *store.Project) {
	if isShellAgent(agent) {
		// Shell execution containers have no LLM harness and do not consume
		// skills; skip hub/user/project skill injection and clear any refs.
		if agent.AppliedConfig != nil && agent.AppliedConfig.InlineConfig != nil {
			agent.AppliedConfig.InlineConfig.Skills = nil
		}
		return
	}
	if agent.AppliedConfig.InlineConfig == nil {
		agent.AppliedConfig.InlineConfig = &api.ScionConfig{}
	}

	// Fetch hub-scope injected skills (system + user_defined).
	// ErrNotFound is the normal case when no hub skills are configured; all
	// other errors are unexpected and logged as warnings (best-effort).
	var hubRefs []api.SkillReference
	if hs, err := s.store.GetHubSetting(ctx, "injected_skills"); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("mergeInjectedSkills: failed to fetch hub injected skills setting", "error", err)
		}
	} else {
		var setting api.HubSkillInjectionSetting
		if err := json.Unmarshal(hs.Value, &setting); err != nil {
			slog.Warn("mergeInjectedSkills: failed to unmarshal hub injected skills setting", "error", err)
		} else {
			hubRefs = append(setting.System, setting.UserDefined...)
		}
	}
	for i := range hubRefs {
		hubRefs[i].Scope = "hub"
	}

	// Fetch user-scope injected skills.
	var userRefs []api.SkillReference
	if agent.OwnerID != "" {
		if sis, err := s.store.ListSkillInjections(ctx, store.SkillInjectionScopeUser, agent.OwnerID); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				slog.Warn("mergeInjectedSkills: failed to fetch user injected skills", "error", err)
			}
			// continue, best-effort
		} else {
			for _, si := range sis {
				userRefs = append(userRefs, si.ToSkillReference())
			}
		}
	}

	// Progeny skill resolution: when the agent has ancestry, include
	// user-scoped skill injections marked allowProgeny whose creator is in
	// the ancestry chain. These are added at user-scope precedence,
	// following the same pattern as resolveEnvFromStorage for env vars.
	if agent != nil && len(agent.Ancestry) > 1 {
		if progenySkills, err := s.store.ListProgenySkillInjections(ctx, agent.Ancestry); err != nil {
			slog.Warn("mergeInjectedSkills: failed to fetch progeny skill injections", "error", err)
		} else {
			// Deduplicate against already-included user refs by base URI.
			existingURIs := make(map[string]bool, len(userRefs))
			for _, ref := range userRefs {
				existingURIs[api.SkillBaseURI(ref.URI)] = true
			}
			for _, si := range progenySkills {
				ref := si.ToSkillReference()
				if !existingURIs[api.SkillBaseURI(ref.URI)] {
					userRefs = append(userRefs, ref)
					existingURIs[api.SkillBaseURI(ref.URI)] = true
				}
			}
		}
	}

	for i := range userRefs {
		userRefs[i].Scope = "user"
	}

	// Fetch project-scope injected skills.
	var projectRefs []api.SkillReference
	if project != nil {
		if sis, err := s.store.ListSkillInjections(ctx, store.SkillInjectionScopeProject, project.ID); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				slog.Warn("mergeInjectedSkills: failed to fetch project injected skills", "error", err)
			}
			// continue, best-effort
		} else {
			for _, si := range sis {
				projectRefs = append(projectRefs, si.ToSkillReference())
			}
		}
	}
	// Copy the slice to avoid mutating the original SkillReference values.
	if len(projectRefs) > 0 {
		copied := make([]api.SkillReference, len(projectRefs))
		copy(copied, projectRefs)
		projectRefs = copied
	}
	for i := range projectRefs {
		projectRefs[i].Scope = "project"
	}

	// Template refs are already in InlineConfig.Skills (highest precedence).
	// Copy the slice to avoid mutating the caller's InlineConfig.Skills in place.
	var templateRefs []api.SkillReference
	if len(agent.AppliedConfig.InlineConfig.Skills) > 0 {
		templateRefs = make([]api.SkillReference, len(agent.AppliedConfig.InlineConfig.Skills))
		copy(templateRefs, agent.AppliedConfig.InlineConfig.Skills)
		for i := range templateRefs {
			templateRefs[i].Scope = "template"
		}
	}

	// Merge: hub → user → project → template (lowest to highest precedence).
	merged := mergeSkillRefs(hubRefs, userRefs, projectRefs, templateRefs)
	agent.AppliedConfig.InlineConfig.Skills = merged
}

// mergeSkillRefs deduplicates skill references by base URI across multiple scope
// slices. Later slices have higher precedence. When the same base URI appears in
// multiple scopes with different version pins, the higher-precedence entry wins.
// A single warning is emitted per base URI where the winning version differs from
// the first-seen version (version conflict). The result is returned in ascending
// base-URI order for deterministic output.
func mergeSkillRefs(scopes ...[]api.SkillReference) []api.SkillReference {
	// seen holds the current winner (last write wins — highest precedence).
	// first holds the initial entry per base URI so we can detect version conflicts
	// without firing intermediate warnings for every overwrite in a 3+ scope chain.
	seen := map[string]api.SkillReference{}
	first := map[string]api.SkillReference{}
	for _, refs := range scopes {
		for _, ref := range refs {
			base := api.SkillBaseURI(ref.URI)
			if _, ok := seen[base]; !ok {
				first[base] = ref
			}
			seen[base] = ref
		}
	}
	// Warn once per base URI where the final winner has a different version than
	// the first-seen entry. This avoids misleading log noise when 3+ scopes
	// conflict (e.g. labelling transient intermediates as "winner").
	for base, winner := range seen {
		orig := first[base]
		if orig.URI != winner.URI {
			slog.Warn("possible skill injection version conflict or duplicate URI",
				"base_uri", base, "winner", winner.URI, "original", orig.URI)
		}
	}
	// Build the result slice from the keys already stored in `seen`, so the sort
	// does not recompute the key on every comparison.
	type entry struct {
		base string
		ref  api.SkillReference
	}
	entries := make([]entry, 0, len(seen))
	for base, ref := range seen {
		entries = append(entries, entry{base, ref})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].base < entries[j].base
	})
	result := make([]api.SkillReference, len(entries))
	for i, e := range entries {
		result[i] = e.ref
	}
	return result
}

// existingAgentResult describes the outcome of handleExistingAgent.
type existingAgentResult int

const (
	// existingAgentNone means no existing agent was found (or it was nil).
	existingAgentNone existingAgentResult = iota
	// existingAgentDeleted means the stale agent was cleaned up; caller should fall through to create.
	existingAgentDeleted
	// existingAgentStarted means the existing agent was (re)started; response already written.
	existingAgentStarted
	// existingAgentErrored means an error occurred; response already written.
	existingAgentErrored
	// existingAgentConflict means an active agent with the same slug exists; caller should return 409.
	existingAgentConflict
)

// createNotifySubscription creates a notification subscription for the given agent
// if notify is true and a subscriber has been identified.
func (s *Server) createNotifySubscription(ctx context.Context, agentID, projectID, notifySubscriberType, notifySubscriberID, createdBy string) {
	sub := newNotifySubscription(projectID, notifySubscriberType, notifySubscriberID, createdBy)
	if sub == nil {
		return
	}
	sub.AgentID = agentID
	if err := s.store.CreateNotificationSubscription(ctx, sub); err != nil {
		s.agentLifecycleLog.Warn("Failed to create notification subscription",
			"agent_id", agentID, "subscriber", notifySubscriberID, "error", err)
	} else {
		s.agentLifecycleLog.Debug("Created notification subscription",
			"subscriptionID", sub.ID, "agent_id", agentID,
			"subscriberType", notifySubscriberType, "subscriberID", notifySubscriberID)
	}
}

// newNotifySubscription builds the agent-scoped notification subscription a
// create with notify=true records, without its AgentID. It returns nil when
// there is no subscriber.
func newNotifySubscription(projectID, notifySubscriberType, notifySubscriberID, createdBy string) *store.NotificationSubscription {
	if notifySubscriberID == "" {
		return nil
	}
	return &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeAgent,
		SubscriberType:    notifySubscriberType,
		SubscriberID:      notifySubscriberID,
		ProjectID:         projectID,
		TriggerActivities: []string{"COMPLETED", "WAITING_FOR_INPUT", "LIMITS_EXCEEDED", "STALLED", "ERROR", NotificationStatusHarnessError, NotificationStatusQuotaExhausted, NotificationStatusDegenerateOutput, NotificationStatusHalted, "STOPPED"},
		CreatedAt:         time.Now(),
		CreatedBy:         createdBy,
	}
}

// resumeInPlaceDecision decides whether an existing agent in a terminal-ish
// phase may be restarted in place rather than rejected as a duplicate, and
// whether the harness should be handed its resume flag when that happens.
//
// Local (non-Hub) mode applies the same contract in localResumeDecision
// (cmd/common.go); keep the two in step.
//
// A stopped agent restarts with a *fresh* harness session even when resume was
// requested, mirroring the local CLI's effectiveResume. A forced recovery is
// the opposite case: the agent died without a clean shutdown (typically a host
// crash), so the whole point is to continue the interrupted session.
//
// phase=running is deliberately not forceable. A live agent must not be
// recreated out from under itself, and an operator who truly wants that can
// stop it first.
func resumeInPlaceDecision(phase string, resume, force bool) (resumeInPlace, forcedRecovery bool) {
	if !resume {
		return false, false
	}
	if force && phase == string(state.PhaseError) {
		return true, true
	}
	return phase == string(state.PhaseStopped) || phase == string(state.PhaseHalted), false
}

// existingAgentBranch is the branch handleExistingAgent takes for a request,
// decided without executing it.
type existingAgentBranch int

const (
	// existingBranchNone: no dispatch (a duplicate-name conflict).
	existingBranchNone existingAgentBranch = iota
	// existingBranchStart: resume or start the agent in place.
	existingBranchStart
	// existingBranchRecreate: delete the agent and create it anew.
	existingBranchRecreate
)

// classifyExistingAgent mirrors handleExistingAgent's decision tree
// read-only. Both read the agent's effective resting phase
// (store.EffectiveRestingPhase, ptone/scion#4669), never its stored phase:
// an error row that remembers the phase a failed asynchronous start began
// from takes the branch that phase would take.
func classifyExistingAgent(a *store.Agent, req CreateAgentRequest) existingAgentBranch {
	rest := store.EffectiveRestingPhase(a)
	switch {
	case !req.ProvisionOnly && (rest == string(state.PhaseSuspended) || a.IdleSuspendClaimActive):
		if req.Resume {
			return existingBranchStart
		}
		return existingBranchNone
	case !req.ProvisionOnly && (rest == string(state.PhaseRunning) || rest == string(state.PhaseStopped) || rest == string(state.PhaseError) || rest == string(state.PhaseHalted)):
		if inPlace, _ := resumeInPlaceDecision(rest, req.Resume, req.ForceResume); inPlace {
			return existingBranchStart
		}
		return existingBranchNone
	case req.GatherEnv && rest == string(state.PhaseProvisioning):
		return existingBranchRecreate
	case !req.ProvisionOnly && (rest == string(state.PhaseCreated) || rest == string(state.PhaseProvisioning)):
		return existingBranchStart
	}
	return existingBranchNone
}

// isResumableExistingAgent reports whether an existing agent is in a resting
// phase that can be resumed or restarted in place only with an explicit Resume
// request (suspended, stopped, halted, or an active idle-suspend claim).
func isResumableExistingAgent(a *store.Agent, rest string) bool {
	return rest == string(state.PhaseSuspended) ||
		rest == string(state.PhaseStopped) ||
		rest == string(state.PhaseHalted) ||
		a.IdleSuspendClaimActive
}

// writeAgentExistsResumable writes a 409 agent_exists_resumable response naming
// the agent's phase and hinting scion resume, delete, or using another name.
func writeAgentExistsResumable(w http.ResponseWriter, slug, storedPhase, rest string, idleSuspendClaimActive bool) {
	phaseDesc := rest
	details := map[string]interface{}{
		"agent": slug,
		"phase": storedPhase,
	}
	switch {
	case idleSuspendClaimActive && rest != string(state.PhaseSuspended):
		phaseDesc = fmt.Sprintf("%s (suspending)", storedPhase)
		details["restingPhase"] = string(state.PhaseSuspended)
	case rest != storedPhase && storedPhase != "":
		phaseDesc = fmt.Sprintf("%s, resumes as %s", storedPhase, rest)
		details["resumePhase"] = rest
	}
	msg := fmt.Sprintf("agent %q already exists (phase: %s); run 'scion resume %s' to resume it, delete it, or use another name",
		slug, phaseDesc, slug)
	writeError(w, http.StatusConflict, ErrCodeAgentExistsResumable, msg, details)
}

// existingAgentFlatChecks applies the flat Runtime Broker checks for the
// branch handleExistingAgent is about to take:
//   - starting in place on the agent's own Runtime Broker: the lifecycle
//     checks against that Runtime Broker and the agent's pin (no
//     experiment refusal);
//   - starting an agent that has no Runtime Broker on the resolved one: the
//     new-create checks; when the resolved row is flat, the pin and
//     runtime_broker_id are written together (bumping state_version) before
//     any dispatch, and *agent is replaced with the stored row;
//   - delete and recreate: the new-create checks, before the delete.
//
// It reports done=true after writing a response.
func (s *Server) existingAgentFlatChecks(ctx context.Context, w http.ResponseWriter, agent **store.Agent, runtimeBrokerID string, req CreateAgentRequest) (existingAgentResult, bool) {
	a := *agent
	branch := classifyExistingAgent(a, req)
	newCreate := func() (store.PinnedPlacement, bool) {
		var broker *store.RuntimeBroker
		if runtimeBrokerID != "" {
			b, err := s.store.GetRuntimeBroker(ctx, runtimeBrokerID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				writeErrorFromErr(w, err, "")
				return store.PinnedPlacement{}, false
			}
			broker = b
		}
		p, err := s.flatCreatePlacement(ctx, broker, req.Profile, req.ExpectedRuntimeTargetID)
		if err != nil {
			writeRuntimeTargetRefusal(w, err)
			return store.PinnedPlacement{}, false
		}
		return p, true
	}
	switch branch {
	case existingBranchStart:
		if a.RuntimeBrokerID != "" {
			if err := s.lifecyclePlacementCheck(ctx, a, req.Profile, req.ExpectedRuntimeTargetID); err != nil {
				if !writeRuntimeTargetRefusal(w, err) {
					writeErrorFromErr(w, err, "")
				}
				return existingAgentErrored, true
			}
			return existingAgentNone, false
		}
		if runtimeBrokerID == "" {
			return existingAgentNone, false
		}
		p, ok := newCreate()
		if !ok {
			return existingAgentErrored, true
		}
		if p.RuntimeTargetID == "" {
			return existingAgentNone, false
		}
		// First placement of an agent with no Runtime Broker on a flat row.
		// It stays persisted even if the start below fails.
		updated, err := s.store.SetAgentPinnedRuntimeTarget(ctx, a.ID, store.PinnedPlacement{}, p)
		if err != nil {
			if errors.Is(err, store.ErrPinnedPlacementChanged) {
				Conflict(w, "agent placement changed concurrently; retry")
			} else {
				writeErrorFromErr(w, err, "")
			}
			return existingAgentErrored, true
		}
		*agent = updated
		return existingAgentNone, false
	case existingBranchRecreate:
		if _, ok := newCreate(); !ok {
			return existingAgentErrored, true
		}
	}
	return existingAgentNone, false
}

// handleExistingAgent encapsulates the full decision tree for an agent that
// already exists (same slug, same project) when a create request arrives. It
// either writes the HTTP response itself or tells the caller what to do.
//
// Gates, in order, before any branch acts:
//   - Lifecycle authz: the caller must be allowed to manage this specific
//     agent (the same check the /start route enforces). A denial returns
//     existingAgentConflict, so the caller learns only that the name is taken.
//   - Start gate: an agent whose create/start is already in flight is
//     returned as it is (200, request not applied) → existingAgentStarted;
//     any other start-gate refusal is written → existingAgentErrored.
//
// Branches (all but branch 0 and env-gather are skipped for req.ProvisionOnly):
//  0. Resumable without req.Resume (suspended, stopped, halted, or an active
//     idle-suspend claim): refuse immediately with 409 agent_exists_resumable
//     naming the phase and hinting `scion resume <name>`, delete, or another
//     name → existingAgentErrored (no dispatch, no idle-suspend wait).
//  1. Suspended (with req.Resume): restart in place, preserving harness state.
//     Re-reserves quota, records run intent, dispatches start with the harness
//     resume flag set, marks the agent running → existingAgentStarted.
//  2. Running/stopped/error/halted: resumeInPlaceDecision decides. A stopped or
//     halted agent with req.Resume restarts in place with a fresh harness
//     session; an errored agent with req.Resume and req.ForceResume is
//     force-resumed (crash recovery), continuing the interrupted session.
//     Either path re-reserves quota and dispatches start → existingAgentStarted.
//     When req.Resume is set and resumeInPlaceDecision returns false:
//     - running: idempotent 200 OK with AlreadyRunning=true (unless
//     createSecrets or ForceResume is set, which returns 409) →
//     existingAgentStarted / existingAgentErrored.
//     - error (without ForceResume): 409 explaining the error phase and
//     suggesting --force or checking logs → existingAgentErrored.
//     Non-resume requests against running/error agents remain duplicate-name
//     conflicts → existingAgentConflict. Existing agents are never deleted here.
//  3. Env-gather re-provisioning (provisioning + req.GatherEnv): record run
//     intent stopped, dispatch a broker delete when both a dispatcher and a
//     runtime broker are set (skipped otherwise; a delete failure aborts
//     unless cleanupMode=force), revoke the agent's credentials, then remove
//     the row conditionally, as compensateAgentCreate does
//     (FinalizeAgentDeletion with createRowHeldCheck). When a delete holds
//     the row (a live deleting claim, or finalizing), or the row is already
//     gone or soft-deleted, the row and its quotas are left to that delete,
//     nothing is created, and 409 delete_in_progress is answered →
//     existingAgentErrored. Otherwise (no delete, a failed delete, or a
//     deleting row whose lease lapsed) the row is hard-deleted and its quotas
//     released → existingAgentDeleted, and the caller creates a fresh agent.
//  4. Restart (created/provisioning): recover the broker ID if unset, apply
//     task/attach, record run intent and dispatch start without resume (the
//     agent keeps the quota reservation taken at create) → existingAgentStarted.
//  5. Otherwise (e.g. any provision-only request outside branch 3) →
//     existingAgentConflict.
//
// Branches 1, 2 and 4 write an error response → existingAgentErrored when
// they cannot dispatch (no dispatcher or runtime broker), have a GCP
// identity the token-mint gate would refuse (gcpIdentityStartRefusal,
// checked before quota and run intent), fail the start-dispatch setup
// (beginStartDispatchHTTP, branches 1 and 2: the quota reservation, the
// starting-phase write, or a delete claim taking the row) or run-intent
// bookkeeping, or get a dispatch error, or find, after a start dispatch that
// landed, that a delete won, in the post-start step or at the final check
// before the answer (409 delete_in_progress; existingAgentDeleteWon,
// existingAgentDeleteWonBeforeAnswer). The one exception is a
// dispatch-time start-guard refusal reporting a launch already in flight,
// which is answered like the start gate above → existingAgentStarted.
// Branch 3 writes an error → existingAgentErrored when recording run intent,
// the broker delete (unless cleanupMode=force) or the row delete fails, or
// when a delete holds the row (409 delete_in_progress).
// existingAgentNone is returned only when existingAgent is nil, and the
// caller proceeds with a normal create.
// adoptExistingAgentBroker assigns runtimeBrokerID to a brokerless existing
// agent when resuming or starting it. For a shell execution container (L4,
// ptone/scion#8818), choosing its first broker placement is launch-shaping and
// requires owner-human ActionAttach via authorizeAgentTargetAction; on denial
// it writes the error response and returns false.
func (s *Server) adoptExistingAgentBroker(ctx context.Context, w http.ResponseWriter, existingAgent *store.Agent, runtimeBrokerID string) bool {
	if existingAgent.RuntimeBrokerID != "" || runtimeBrokerID == "" {
		return true
	}
	if isShellAgent(existingAgent) {
		identity := GetIdentityFromContext(ctx)
		if denial := s.authorizeAgentTargetAction(ctx, identity, existingAgent, ActionAttach); denial != nil {
			writeAgentTargetDenial(w, nil, identity, existingAgent, ActionAttach, denial)
			return false
		}
	}
	existingAgent.RuntimeBrokerID = runtimeBrokerID
	return true
}

// persistExistingAgentAfterStart records the post-start runtime status of a
// create-on-existing start/resume via UpdateAgentStatus (no whole-row
// StateVersion CAS, matching writeStartedStatus in start_claim.go) so
// concurrent metadata PATCHes or held config edits while the broker dispatch
// is in flight never cause a version conflict that drops the status update or
// clobbers those concurrent edits (ptone/scion#5725).
//
// Only when handleExistingAgent itself mutated RuntimeBrokerID (broker
// adoption on a brokerless row) or AppliedConfig.Task/Attach (req.Task != "")
// does it follow up with a targeted re-read-and-merge UpdateAgent retry for
// those specific fields alone.
func (s *Server) persistExistingAgentAfterStart(
	ctx context.Context,
	existingAgent *store.Agent,
	op string,
	adoptedBrokerID string,
	task string,
	attach bool,
) error {
	// Clear any exit reason/code and prior-generation remnants in memory before
	// writing status and before serializing the HTTP response. Leaving Activity
	// empty preserves any live activity (e.g. idle) the resumed container
	// already reported before afterStart ran (ptone/scion#9859).
	existingAgent.ExitReason = ""
	existingAgent.ExitCode = nil
	existingAgent.Activity = ""
	existingAgent.ToolName = ""
	existingAgent.Message = ""
	existingAgent.StalledFromActivity = ""

	if err := s.persistDispatchedStatus(ctx, existingAgent, false); err != nil {
		s.agentLifecycleLog.Warn("Failed to update agent status after "+op, "agent_id", existingAgent.ID, "error", err)
		return err
	}
	if adoptedBrokerID == "" && task == "" {
		return nil
	}
	if err := s.persistExistingAgentStartMetadata(ctx, existingAgent.ID, adoptedBrokerID, task, attach); err != nil {
		s.agentLifecycleLog.Warn("Failed to update agent start metadata after "+op, "agent_id", existingAgent.ID, "error", err)
		return err
	}
	return nil
}

func (s *Server) persistExistingAgentStartMetadata(
	ctx context.Context,
	agentID string,
	adoptedBrokerID string,
	task string,
	attach bool,
) error {
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		latest, err := s.store.GetAgent(ctx, agentID)
		if err != nil {
			return err
		}
		if !latest.DeletedAt.IsZero() {
			// Soft-deleted while dispatch was in flight: leave the row to the delete.
			return nil
		}
		changed := false
		if adoptedBrokerID != "" && latest.RuntimeBrokerID == "" {
			latest.RuntimeBrokerID = adoptedBrokerID
			changed = true
		}
		if task != "" {
			cfg := cloneAppliedConfig(latest.AppliedConfig)
			if cfg == nil {
				cfg = &store.AgentAppliedConfig{}
			}
			cfg.Task = task
			cfg.Attach = attach
			latest.AppliedConfig = cfg
			changed = true
		}
		if !changed {
			return nil
		}
		lastErr = s.store.UpdateAgent(ctx, latest)
		if lastErr == nil || !errors.Is(lastErr, store.ErrVersionConflict) {
			return lastErr
		}
	}
	return lastErr
}

func (s *Server) handleExistingAgent(
	ctx context.Context,
	w http.ResponseWriter,
	existingAgent *store.Agent,
	project *store.Project,
	runtimeBrokerID string,
	req CreateAgentRequest,
	notifySubscriberType, notifySubscriberID, createdBy string,
	carriedSecrets *[]*secret.SecretWithValue,
	createSecrets []validatedAgentSecret,
) existingAgentResult {
	if existingAgent == nil {
		return existingAgentNone
	}

	// Authorization: every branch below starts, resumes, or restarts
	// existingAgent -- an agent that may belong to a different owner than the
	// caller of this create request. The only check the caller
	// (createAgentInProject) has made so far is authorizeAgentCreate, which
	// confirms the caller may create SOME agent in this project; it says
	// nothing about managing this SPECIFIC pre-existing one. Without this
	// gate, any project member who could create an agent could resume or
	// restart another member's agent by name, and get its response body
	// (including, pre-redaction, its applied config) back.
	//
	// Gate with the same lifecycle authorization the /start route enforces,
	// before any branch below acts. A denial folds into the ordinary
	// name-conflict result (existingAgentConflict) rather than a 403, so a
	// caller who cannot manage the colliding agent learns only that the name
	// is taken -- not who owns it, its phase, or its configuration.
	if !s.agentLifecycleAllowed(ctx, GetIdentityFromContext(ctx), existingAgent) {
		return existingAgentConflict
	}

	// A check must be fresh. Never adopt an in-flight launch or recreate a
	// colliding agent, regardless of which side requested the check.
	if req.DockerCheck || existingAgent.IsDockerCheck() {
		return existingAgentConflict
	}

	// Changing suspendPolicy on an existing agent requires PATCH with audit.
	// Refuse a mismatched non-empty suspendPolicy with 409 before startGate or
	// existingAgentFlatChecks can answer 200 (in-flight create) or persist a
	// broker pin; empty or matching values pass through.
	// Exception: the env-gather recreate branch (existingBranchRecreate)
	// hard-deletes the existing row and creates a fresh agent from req, so it
	// honors req.SuspendPolicy like any other create-time field.
	if req.SuspendPolicy != "" && classifyExistingAgent(existingAgent, req) != existingBranchRecreate {
		existingPolicy := existingAgent.SuspendPolicy
		if existingPolicy == "" {
			existingPolicy = store.SuspendPolicyAuto
		}
		if req.SuspendPolicy != existingPolicy {
			writeError(w, http.StatusConflict, ErrCodeSuspendPolicyCreateOnly,
				"suspendPolicy cannot be changed through create/start on an existing agent; use PATCH /api/v1/agents/{id} to update it",
				map[string]interface{}{
					"current":   existingPolicy,
					"requested": req.SuspendPolicy,
				})
			return existingAgentErrored
		}
	}

	// Start gate (design ptone/scion#2483 §2.1): every branch below
	// starts, resumes, restarts or recreates existingAgent, so the shared
	// start gate runs first, after the lifecycle authz above. An agent whose
	// create is in flight is returned as it is, without applying the
	// request.
	if ref := s.startGate(ctx, existingAgent, startEntryCreateExisting); ref.refuses() {
		if ref.InFlight {
			if len(createSecrets) > 0 {
				Conflict(w, "agent start is already in flight; cannot apply secrets until the agent stops")
				return existingAgentErrored
			}
			s.writeExistingAgentLaunching(ctx, w, existingAgent, project, req)
			return existingAgentStarted
		}
		ref.write(w)
		return existingAgentErrored
	}

	// Managed and container execution modes never cross-adopt or cross-start a
	// pre-existing agent row with the same slug: a managed create colliding
	// with a container row, or a container create colliding with a managed row,
	// returns 409 Conflict before any broker/pin mutation runs.
	if req.ManagedAgent != isManagedAgentRuntime(existingAgent.Runtime) {
		return existingAgentConflict
	}

	// Shell execution containers never accept an initial task (ptone/scion#8812 §3.2).
	if isShellAgent(existingAgent) && strings.TrimSpace(req.Task) != "" {
		writeError(w, http.StatusBadRequest, ErrCodeTaskNotSupported,
			"execution containers do not support an initial task", nil)
		return existingAgentErrored
	}

	// Flat Runtime Broker checks for the branch this request takes, before
	// any of the branch's writes (section 9 step 4 of the flat contract).
	if res, done := s.existingAgentFlatChecks(ctx, w, &existingAgent, runtimeBrokerID, req); done {
		return res
	}

	// rest is the phase the branches below are chosen by: the effective
	// resting phase (store.EffectiveRestingPhase, ptone/scion#4669), which
	// for an error row that remembers the phase a failed asynchronous start
	// began from is that phase. It is never written to existingAgent.Phase,
	// which the whole-row post-start writes would persist. storedPhase is
	// the stored phase, for the post-start "did the broker set a phase"
	// checks.
	if !req.ProvisionOnly && req.Resume && existingAgent.IdleSuspendClaimActive {
		s.waitForIdleSuspendBeforeUserStart(ctx, existingAgent)
	}
	rest := store.EffectiveRestingPhase(existingAgent)
	storedPhase := existingAgent.Phase

	s.agentLifecycleLog.Info("handleExistingAgent: found existing agent",
		"slug", existingAgent.Slug,
		"existing_agent_id", existingAgent.ID,
		"existing_owner_id", existingAgent.OwnerID,
		"existing_phase", existingAgent.Phase,
		"resting_phase", rest,
		"caller_id", createdBy,
	)
	cleanupMode := req.CleanupMode
	if cleanupMode == "" {
		cleanupMode = "strict"
	}

	// Resumable resting phases (suspended, stopped, halted, or an active
	// idle-suspend claim) are never reused implicitly: require req.Resume and
	// refuse with 409 agent_exists_resumable plus a hint.
	if !req.Resume && isResumableExistingAgent(existingAgent, rest) {
		writeAgentExistsResumable(w, existingAgent.Slug, storedPhase, rest, existingAgent.IdleSuspendClaimActive)
		return existingAgentErrored
	}

	// Branch 1: Suspended agents (or agents mid-idle-suspend claim that have not yet settled)
	// with Resume=true are restarted in-place (not deleted), preserving harness state.
	if !req.ProvisionOnly && req.Resume && (rest == string(state.PhaseSuspended) || existingAgent.IdleSuspendClaimActive) {
		prevBrokerID := existingAgent.RuntimeBrokerID
		if !s.adoptExistingAgentBroker(ctx, w, existingAgent, runtimeBrokerID) {
			return existingAgentErrored
		}
		adoptedBrokerID := ""
		if prevBrokerID == "" && existingAgent.RuntimeBrokerID != "" {
			adoptedBrokerID = existingAgent.RuntimeBrokerID
		}

		dispatcher := s.GetDispatcher()
		if dispatcher == nil || existingAgent.RuntimeBrokerID == "" {
			writeError(w, http.StatusBadRequest, ErrCodeValidationError,
				"cannot resume agent: no runtime broker available", nil)
			return existingAgentErrored
		}

		// Fail fast on a GCP identity the token-mint gate would refuse,
		// before any quota reservation or run-intent write.
		if s.gcpIdentityStartRefusal(ctx, w, existingAgent, "resume") {
			return existingAgentErrored
		}

		// Upsert create-time secrets onto the existing agent (requires agent.update)
		// before starting/resuming so delivery picks them up (design §4.5).
		if !s.upsertExistingAgentSecrets(ctx, w, existingAgent, createSecrets, createdBy) {
			return existingAgentErrored
		}

		if req.Task != "" {
			if existingAgent.AppliedConfig == nil {
				existingAgent.AppliedConfig = &store.AgentAppliedConfig{}
			}
			existingAgent.AppliedConfig.Task = req.Task
			existingAgent.AppliedConfig.Attach = req.Attach
		}

		// From here the start no longer follows the client
		// (ptone/scion#1961); its dispatch is bounded by syncDispatch
		// (SyncDispatchBound).
		ctx = detachLaunchFromClient(ctx)
		// The response waits on the start for up to syncDispatchTimeout:
		// extend this request's write deadline to cover it
		// (ptone/scion#3890, as ptone/scion#3850 did for create).
		extendWriteDeadlineForSyncDispatch(ctx, w, s.config.WriteTimeout)
		// This branch only runs for suspended agents, so resume the harness
		// session (Claude --continue) rather than starting fresh.
		resume := rest == string(state.PhaseSuspended) || existingAgent.IdleSuspendClaimActive
		// The post-start write runs inside the start claim, before it is
		// released, so it never overwrites a newer start's status.
		var afterErr error // a post-start write error, answered after the start
		var answered bool  // the post-start step answered a delete that won
		afterStart := func(ctx context.Context, _ startedState) error {
			// A delete that won while the broker call was in flight: answer it
			// before writing anything to the row.
			if s.existingAgentDeleteWon(ctx, w, existingAgent.ID) {
				answered = true
				return nil
			}
			if existingAgent.ContainerStatus == "created" {
				if existingAgent.Phase == "" || existingAgent.Phase == string(state.PhaseSuspended) || existingAgent.Phase == storedPhase {
					existingAgent.Phase = string(state.PhaseCreated)
				}
			} else if existingAgent.Phase == "" || existingAgent.Phase == string(state.PhaseSuspended) || existingAgent.Phase == storedPhase {
				existingAgent.Phase = string(state.PhaseRunning)
			}
			if err := s.persistExistingAgentAfterStart(ctx, existingAgent, "resume", adoptedBrokerID, req.Task, req.Attach); err != nil {
				afterErr = err
			}
			return nil
		}
		// The start runs under a start claim, which records run intent running,
		// reserves the broker capacity and marks the agent starting for the
		// dispatch (ptone/scion#1963, ptone/scion#2014; rolled back if the
		// start fails) and runs afterStart while the claim is held.
		// launchAccepted: the start was accepted as an asynchronous launch
		// (ptone/scion#4669); afterStart did not run.
		var launchAccepted bool
		if err := s.startAgentCore(ctx, existingAgent, StartOpts{Kind: store.StartClaimUser, Task: req.Task, Resume: resume, AfterStart: afterStart, SyncDispatchBound: true,
			AcceptAsyncLaunch: req.AcceptAsyncLaunch, OnLaunchAccepted: func(context.Context, *store.Agent) { launchAccepted = true }}); answered || err != nil {
			if answered {
				return existingAgentErrored
			}
			if writeTokenBudgetAdmissionError(w, err) {
				return existingAgentErrored
			}
			if writeBrokerPolicyErrorCtx(ctx, w, nil, err) {
				return existingAgentErrored
			}
			if writeAgentTokenRecordError(w, err) {
				return existingAgentErrored
			}
			if s.writeStartClaimError(ctx, w, err, existingAgent.ID) || writeStartQuotaError(w, err) {
				return existingAgentErrored
			}
			if res, ok := s.writeExistingAgentGuardError(ctx, w, existingAgent, project, req, err); ok {
				return res
			}
			// A flat Runtime Broker refusal is a definite start failure: record
			// it on the agent before it is relayed.
			s.settleRuntimeTargetRefusal(ctx, existingAgent, err)
			switch {
			case errors.Is(err, store.ErrDeleteInProgress):
				deleteInProgressRefusal(existingAgent.ID).write(w)
			case writeAgentTokenIssueError(w, err):
				// Response written.
			case writeSecretResolutionError(w, err):
				// 503: the agent's secrets or stored env settings could not be read; nothing was sent.
			case writeWorkspaceModeCapabilityError(w, err):
				// 412 already written (design #2703 D3).
			case relayDispatchRefusal(w, err):
				// Required-skill resolution failure relayed with the broker's status.
			case s.relayProjectPathRefusal(ctx, w, existingAgent, err):
				// The broker's project path is not initialized (ptone/scion#6647).
			case relayBrokerRefusal(w, err):
				// Broker refusal relayed with the broker's status.
			case relayIdentityMappingError(w, err):
				// Kubernetes identity mapping refusal relayed as a 400.
			default:
				RuntimeError(w, "Failed to resume suspended agent: "+err.Error())
			}
			return existingAgentErrored
		}

		if launchAccepted {
			// A delete that won during the send answers as for a
			// synchronous start; the delete ends the launch.
			if s.existingAgentDeleteWonBeforeAnswer(ctx, w, existingAgent.ID, nil) {
				return existingAgentErrored
			}
			if req.Notify {
				s.createNotifySubscription(ctx, existingAgent.ID, existingAgent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
			}
			s.writeExistingAgentLaunchAccepted(ctx, w, existingAgent, project)
			return existingAgentStarted
		}

		if s.existingAgentDeleteWonBeforeAnswer(ctx, w, existingAgent.ID, afterErr) {
			return existingAgentErrored
		}

		if req.Notify {
			s.createNotifySubscription(ctx, existingAgent.ID, existingAgent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
		}

		s.enrichAgent(ctx, existingAgent, project, nil)
		writeJSON(w, http.StatusOK, CreateAgentResponse{
			Agent:             redactedAgentCopy(ctx, s, existingAgent),
			Warnings:          dispatchWarningsFromContext(ctx),
			TrajectoryCapture: s.trajectoryCaptureStatusForProject(ctx, project),
		})
		return existingAgentStarted
	}

	// Branch 2: Agent is running/stopped/error/halted.
	// Resume=true for stopped or halted agents restarts in-place; otherwise reject as duplicate.
	if !req.ProvisionOnly &&
		(rest == string(state.PhaseRunning) ||
			rest == string(state.PhaseStopped) ||
			rest == string(state.PhaseError) ||
			rest == string(state.PhaseHalted)) {

		resumeInPlace, forcedRecovery := resumeInPlaceDecision(rest, req.Resume, req.ForceResume)
		if resumeInPlace {
			prevBrokerID := existingAgent.RuntimeBrokerID
			if !s.adoptExistingAgentBroker(ctx, w, existingAgent, runtimeBrokerID) {
				return existingAgentErrored
			}
			adoptedBrokerID := ""
			if prevBrokerID == "" && existingAgent.RuntimeBrokerID != "" {
				adoptedBrokerID = existingAgent.RuntimeBrokerID
			}

			dispatcher := s.GetDispatcher()
			if dispatcher == nil || existingAgent.RuntimeBrokerID == "" {
				writeError(w, http.StatusBadRequest, ErrCodeValidationError,
					"cannot resume agent: no runtime broker available", nil)
				return existingAgentErrored
			}

			// Fail fast on a GCP identity the token-mint gate would refuse,
			// before any quota reservation or run-intent write.
			if s.gcpIdentityStartRefusal(ctx, w, existingAgent, "resume") {
				return existingAgentErrored
			}

			// Upsert create-time secrets onto the existing agent (requires agent.update)
			// before starting/resuming so delivery picks them up (design §4.5).
			if !s.upsertExistingAgentSecrets(ctx, w, existingAgent, createSecrets, createdBy) {
				return existingAgentErrored
			}

			if req.Task != "" {
				if existingAgent.AppliedConfig == nil {
					existingAgent.AppliedConfig = &store.AgentAppliedConfig{}
				}
				existingAgent.AppliedConfig.Task = req.Task
				existingAgent.AppliedConfig.Attach = req.Attach
			}

			// A stopped agent restarts with a fresh harness session even when
			// resume was requested (mirrors the local CLI's effectiveResume).
			// A forced recovery is the opposite: the whole point is to continue
			// the session the crash interrupted, so the harness resume flag is
			// passed through.
			if forcedRecovery {
				s.agentLifecycleLog.Warn("Force-resuming agent from error phase",
					"agent_id", existingAgent.ID, "agent", existingAgent.Name,
					"container_status", existingAgent.ContainerStatus)
			}
			// From here the start no longer follows the client
			// (ptone/scion#1961); its dispatch is bounded by syncDispatch
			// (SyncDispatchBound).
			ctx = detachLaunchFromClient(ctx)
			// The response waits on the start for up to syncDispatchTimeout:
			// extend this request's write deadline to cover it
			// (ptone/scion#3890, as ptone/scion#3850 did for create).
			extendWriteDeadlineForSyncDispatch(ctx, w, s.config.WriteTimeout)
			// The post-start write runs inside the start claim, before it is
			// released, so it never overwrites a newer start's status.
			var afterErr error // a post-start write error, answered after the start
			var answered bool  // the post-start step answered a delete that won
			afterStart := func(ctx context.Context, _ startedState) error {
				// A delete that won while the broker call was in flight: answer it
				// before writing anything to the row.
				if s.existingAgentDeleteWon(ctx, w, existingAgent.ID) {
					answered = true
					return nil
				}
				if existingAgent.ContainerStatus == "created" {
					if existingAgent.Phase == "" || existingAgent.Phase == string(state.PhaseRunning) ||
						existingAgent.Phase == string(state.PhaseStopped) || existingAgent.Phase == string(state.PhaseError) ||
						existingAgent.Phase == string(state.PhaseHalted) || existingAgent.Phase == string(state.PhaseStarting) {
						existingAgent.Phase = string(state.PhaseCreated)
					}
				} else {
					existingAgent.Phase = string(state.PhaseRunning)
				}
				if err := s.persistExistingAgentAfterStart(ctx, existingAgent, "resume", adoptedBrokerID, req.Task, req.Attach); err != nil {
					afterErr = err
				}
				return nil
			}
			// The start runs under a start claim, which records run intent running,
			// reserves the broker capacity and marks the agent starting for the
			// dispatch (ptone/scion#1963, ptone/scion#2014; rolled back if the
			// start fails) and runs afterStart while the claim is held.
			// launchAccepted: the start was accepted as an asynchronous launch
			// (ptone/scion#4669); afterStart did not run.
			var launchAccepted bool
			if err := s.startAgentCore(ctx, existingAgent, StartOpts{Kind: store.StartClaimUser, Task: req.Task, Resume: forcedRecovery, AfterStart: afterStart, SyncDispatchBound: true,
				AcceptAsyncLaunch: req.AcceptAsyncLaunch, OnLaunchAccepted: func(context.Context, *store.Agent) { launchAccepted = true }}); answered || err != nil {
				if answered {
					return existingAgentErrored
				}
				if writeTokenBudgetAdmissionError(w, err) {
					return existingAgentErrored
				}
				if writeBrokerPolicyErrorCtx(ctx, w, nil, err) {
					return existingAgentErrored
				}
				if writeAgentTokenRecordError(w, err) {
					return existingAgentErrored
				}
				if s.writeStartClaimError(ctx, w, err, existingAgent.ID) || writeStartQuotaError(w, err) {
					return existingAgentErrored
				}
				if res, ok := s.writeExistingAgentGuardError(ctx, w, existingAgent, project, req, err); ok {
					return res
				}
				// A flat Runtime Broker refusal is a definite start failure: record
				// it on the agent before it is relayed.
				s.settleRuntimeTargetRefusal(ctx, existingAgent, err)
				switch {
				case errors.Is(err, store.ErrDeleteInProgress):
					deleteInProgressRefusal(existingAgent.ID).write(w)
				case writeAgentTokenIssueError(w, err):
					// Response written.
				case writeSecretResolutionError(w, err):
					// 503: the agent's secrets or stored env settings could not be read; nothing was sent.
				case writeWorkspaceModeCapabilityError(w, err):
					// 412 already written (design #2703 D3).
				case relayDispatchRefusal(w, err):
					// Required-skill resolution failure relayed with the broker's status.
				case s.relayProjectPathRefusal(ctx, w, existingAgent, err):
					// The broker's project path is not initialized (ptone/scion#6647).
				case relayBrokerRefusal(w, err):
					// Broker refusal relayed with the broker's status.
				case relayIdentityMappingError(w, err):
					// Kubernetes identity mapping refusal relayed as a 400.
				default:
					RuntimeError(w, "Failed to resume stopped agent: "+err.Error())
				}
				return existingAgentErrored
			}

			if launchAccepted {
				// A delete that won during the send answers as for a
				// synchronous start; the delete ends the launch.
				if s.existingAgentDeleteWonBeforeAnswer(ctx, w, existingAgent.ID, nil) {
					return existingAgentErrored
				}
				if req.Notify {
					s.createNotifySubscription(ctx, existingAgent.ID, existingAgent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
				}
				s.writeExistingAgentLaunchAccepted(ctx, w, existingAgent, project)
				return existingAgentStarted
			}

			if s.existingAgentDeleteWonBeforeAnswer(ctx, w, existingAgent.ID, afterErr) {
				return existingAgentErrored
			}

			if req.Notify {
				s.createNotifySubscription(ctx, existingAgent.ID, existingAgent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
			}

			s.enrichAgent(ctx, existingAgent, project, nil)
			writeJSON(w, http.StatusOK, CreateAgentResponse{
				Agent:             redactedAgentCopy(ctx, s, existingAgent),
				Warnings:          dispatchWarningsFromContext(ctx),
				TrajectoryCapture: s.trajectoryCaptureStatusForProject(ctx, project),
			})
			return existingAgentStarted
		}

		if req.Resume {
			details := map[string]interface{}{
				"agent": existingAgent.Slug,
				"phase": storedPhase,
			}
			switch rest {
			case string(state.PhaseRunning):
				if len(createSecrets) > 0 {
					writeError(w, http.StatusConflict, ErrCodeConflict,
						fmt.Sprintf("agent %q is already running; cannot apply secrets until the agent stops", existingAgent.Slug),
						details)
					return existingAgentErrored
				}
				if req.ForceResume {
					writeError(w, http.StatusConflict, ErrCodeConflict,
						fmt.Sprintf("agent %q is already running; --force only applies to agents in the error phase", existingAgent.Slug),
						details)
					return existingAgentErrored
				}
				var warnings []string
				if strings.TrimSpace(req.Task) != "" {
					warnings = append(warnings, "agent is already running; task was not applied (use 'scion message' to send a task to a running agent)")
				}
				s.enrichAgent(ctx, existingAgent, project, nil)
				writeJSON(w, http.StatusOK, CreateAgentResponse{
					Agent:             redactedAgentCopy(ctx, s, existingAgent),
					AlreadyRunning:    true,
					Warnings:          warnings,
					TrajectoryCapture: s.trajectoryCaptureStatusForProject(ctx, project),
				})
				return existingAgentStarted
			case string(state.PhaseError):
				writeError(w, http.StatusConflict, ErrCodeConflict,
					fmt.Sprintf("agent %q is in the error phase and cannot be resumed without --force; inspect its logs or run 'scion resume --force %s' to recover",
						existingAgent.Slug, existingAgent.Slug),
					details)
				return existingAgentErrored
			}
		}

		return existingAgentConflict
	}

	// Branch 3: Env-gather re-provisioning — provisioning + GatherEnv requested.
	if req.GatherEnv && rest == string(state.PhaseProvisioning) {
		// Check raw-token budget exhaustion before tearing down the existing
		// provisioning row or its secrets so a budget refusal does not lose them.
		// Harness-dependent unmeasured policy is evaluated by the fall-through
		// create path against the new request's resolved config.
		if !req.ProvisionOnly {
			if err := s.checkTokenBudgetExhaustionOnly(ctx, existingAgent, project); err != nil {
				if !writeTokenBudgetAdmissionError(w, err) {
					writeErrorFromErr(w, err, "")
				}
				return existingAgentErrored
			}
		}
		// If the recreate flips auto -> never, check never-suspend headroom
		// before tearing down the existing provisioning row so an over-cap
		// request does not destroy the row and then fail at commitAgentCreate.
		if req.SuspendPolicy == store.SuspendPolicyNever && existingAgent.SuspendPolicy != store.SuspendPolicyNever {
			if err := s.checkNeverSuspendQuotaHeadroom(ctx, createdBy, existingAgent.ProjectID); err != nil {
				writeQuotaReserveError(w, store.LimitMaxNeverSuspendAgentsPerProject, err)
				return existingAgentErrored
			}
		}
		// Snapshot any agent-scoped secrets before tearing down the existing
		// provisioning agent so they survive recreate under the replacement
		// agent's new ID. Fail closed on read error before deleting anything.
		snap, err := s.snapshotAgentSecrets(ctx, existingAgent.ID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return existingAgentErrored
		}
		// Flat placement pre-check on the agent being replaced, before its
		// stop intent: the recreate deletes it on its Runtime Broker.
		if _, err := s.pinnedPlacementBroker(ctx, existingAgent); err != nil {
			if !writeRuntimeTargetRefusal(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return existingAgentErrored
		}
		if _, err := s.recordRunIntent(ctx, existingAgent, store.RunIntentStopped); err != nil {
			writeErrorFromErr(w, err, "")
			return existingAgentErrored
		}
		dispatcher := s.GetDispatcher()
		if dispatcher != nil && existingAgent.RuntimeBrokerID != "" {
			if err := dispatcher.DispatchAgentDelete(ctx, existingAgent, false, false, false, time.Time{}); err != nil {
				// The agent's saved placement is inconsistent, and the
				// dispatcher's placement backstop sent nothing
				// (requirePinnedPlacement): as for a run mismatch,
				// removing the row could leave a running workload with no
				// row, so the recreate is refused with the placement 409,
				// and cleanupMode=force does not override it.
				if refusal, ok := placementRefusalOf(err); ok {
					s.agentLifecycleLog.Warn("Env-gather recreate: agent placement is inconsistent; not removing the agent",
						"agent_id", existingAgent.ID, "code", refusal.Code, "cleanup_mode", cleanupMode)
					writeError(w, refusal.Status, refusal.Code, refusal.Message, refusal.Details)
					return existingAgentErrored
				}
				// The broker holds a different run of the agent than the
				// row records and deleted nothing (ptone/scion#3080):
				// removing the row would leave that run with no row.
				// Whether force overrides it is decided in one place,
				// refuseDeleteRunMismatch.
				var refused *DeleteRunMismatchError
				if errors.As(err, &refused) && refuseDeleteRunMismatch(cleanupMode == "force", false) {
					s.agentLifecycleLog.Warn("Env-gather recreate: broker holds a different run than the hub recorded; not removing the agent",
						"agent_id", existingAgent.ID, "hub_run_id", refused.RequestedRunID,
						"broker_run_id", refused.CurrentRunID, "cleanup_mode", cleanupMode)
					Conflict(w, "Failed to clean up existing provisioning agent before env-gather recreate: "+deleteRunMismatchMessage(refused))
					return existingAgentErrored
				}
				if cleanupMode != "force" {
					RuntimeError(w, "Failed to clean up existing provisioning agent before env-gather recreate: "+err.Error())
					return existingAgentErrored
				}
				s.agentLifecycleLog.Warn("Proceeding after env-gather cleanup failure due to cleanupMode=force",
					"agent_id", existingAgent.ID, "agentName", existingAgent.Name, "error", err)
			}
		}
		// This removes existingAgent unless a delete holds it, the same way
		// the main delete handler does, just reached via env-gather
		// re-provisioning rather than an explicit DELETE — so it revokes with
		// the same reason first (ptone/scion#1956), including when a concurrent
		// delete holds the row below after the broker teardown above ran.
		revokeAgentCredentialsBestEffort(ctx, s.store, existingAgent.ID, agentCredentialRevokeReasonDeleted)
		// The row is removed the way a create rollback removes its row
		// (compensateAgentCreate): conditionally, in one transaction that
		// reads the row (locked where supported), removes it, checks that no
		// delete holds it (createRowHeldCheck) and then revokes any remaining
		// active credentials with reason agent_deleted, deactivates its
		// delegation edges and service-account assignments, runs the
		// hard-delete hooks and writes the agent_hard_delete audit record
		// (hardDeleteAgentTx). Revoking inside the transaction ensures that a
		// revoke failure rolls the row delete back before the fall-through
		// create below can mint a credential for the new agent row's distinct
		// ID. A delete can claim the row after the start gate, while the
		// broker delete above runs; when a delete holds the row, or the row is
		// already gone or soft-deleted, the refused check rolls everything
		// back and the row and its quotas are left to that delete: nothing is
		// created and the answer is 409 delete_in_progress, as the start gate
		// answers. A failed delete, or a deleting row whose lease lapsed, does
		// not hold the row, so it is removed as before.
		actor := auditActorFromContext(ctx)
		rbCtx := lifecycleCreateRollback(ctx, "env_gather_recreate")
		n, err := s.withAgentSecretCleanup(rbCtx, existingAgent.ID, func(txCtx context.Context) (int, error) {
			return s.store.FinalizeAgentDeletion(txCtx, existingAgent.ID, createRowCompensable(), store.DeletionFinalizeHard, store.DeletionFields{},
				createRowHeldCheck(func(tx store.Store) error {
					return s.hardDeleteAgentTx(txCtx, tx, existingAgent, actor)
				}))
		})
		if errors.Is(err, errCreateRowDeleteHeld) || (err == nil && n == 0) {
			deleteInProgressRefusal(existingAgent.ID).write(w)
			return existingAgentErrored
		}
		if err != nil {
			// If the hard-delete commit actually landed before reporting an
			// error, release the absent row's quotas atomically; if any row
			// still exists (tx rolled back, or a live/delete-held row),
			// OnlyIfAgentAbsent refuses and keeps the slot (ptone/scion#4121).
			s.releaseAgentQuotasIf(ctx, existingAgent, existingAgent.RuntimeBrokerID, store.AgentReleaseCond{
				OnlyIfAgentAbsent: true,
			})
			writeErrorFromErr(w, err, "")
			return existingAgentErrored
		}
		if carriedSecrets != nil && len(snap) > 0 {
			*carriedSecrets = snap
		}
		// Reached only when this path removed the row; a row a delete holds
		// keeps its quotas for that delete. Conditional release inside the
		// store transaction guarantees we never release a live row's slot
		// (ptone/scion#1963, ptone/scion#2087, ptone/scion#4121).
		s.releaseAgentQuotasIf(ctx, existingAgent, existingAgent.RuntimeBrokerID, store.AgentReleaseCond{
			OnlyIfAgentAbsent: true,
		})
		return existingAgentDeleted
	}

	// Branch 4: Restart — agent was provisioned/created and needs to be started.
	if !req.ProvisionOnly &&
		(rest == string(state.PhaseCreated) ||
			rest == string(state.PhaseProvisioning)) {

		// Recover RuntimeBrokerID from the freshly-resolved value if the stored one is empty.
		prevBrokerID := existingAgent.RuntimeBrokerID
		if !s.adoptExistingAgentBroker(ctx, w, existingAgent, runtimeBrokerID) {
			return existingAgentErrored
		}
		adoptedBrokerID := ""
		if prevBrokerID == "" && existingAgent.RuntimeBrokerID != "" {
			adoptedBrokerID = existingAgent.RuntimeBrokerID
		}

		dispatcher := s.GetDispatcher()
		if dispatcher == nil || existingAgent.RuntimeBrokerID == "" {
			writeError(w, http.StatusBadRequest, ErrCodeValidationError,
				"cannot start agent: no runtime broker available", nil)
			return existingAgentErrored
		}

		// Fail fast on a GCP identity the token-mint gate would refuse,
		// before any quota reservation or run-intent write.
		if s.gcpIdentityStartRefusal(ctx, w, existingAgent, "start") {
			return existingAgentErrored
		}

		// Upsert create-time secrets onto the existing agent (requires agent.update)
		// before starting so delivery picks them up (design §4.5).
		if !s.upsertExistingAgentSecrets(ctx, w, existingAgent, createSecrets, createdBy) {
			return existingAgentErrored
		}

		// Update applied config with the task/attach if provided.
		if req.Task != "" {
			if existingAgent.AppliedConfig == nil {
				existingAgent.AppliedConfig = &store.AgentAppliedConfig{}
			}
			existingAgent.AppliedConfig.Task = req.Task
			existingAgent.AppliedConfig.Attach = req.Attach
		}

		// No quota re-reserve here (ptone/scion#1963): created/provisioning is
		// a counted phase (isBrokerQuotaCountedPhase), so this agent already
		// holds the reservation createAgentInProject took at CreateAgent time
		// — it was never released. Re-reserving would be a no-op anyway
		// (CheckAndReserve is idempotent per resource) but the point is this
		// path never lost its slot to begin with.
		//
		// Dispatch start action — DispatchAgentStart applies the broker's
		// response (status, container info) onto existingAgent in-place.
		// A created/provisioning agent has no prior session to resume.
		// From here the start no longer follows the client
		// (ptone/scion#1961); its dispatch is bounded by syncDispatch
		// (SyncDispatchBound).
		ctx = detachLaunchFromClient(ctx)
		// The response waits on the start for up to syncDispatchTimeout:
		// extend this request's write deadline to cover it
		// (ptone/scion#3890, as ptone/scion#3850 did for create).
		extendWriteDeadlineForSyncDispatch(ctx, w, s.config.WriteTimeout)
		// The post-start write runs inside the start claim, before it is
		// released, so it never overwrites a newer start's status.
		var afterErr error // a post-start write error, answered after the start
		var answered bool  // the post-start step answered a delete that won
		afterStart := func(ctx context.Context, _ startedState) error {
			// A delete that won while the broker call was in flight: answer it
			// before writing anything to the row.
			if s.existingAgentDeleteWon(ctx, w, existingAgent.ID) {
				answered = true
				return nil
			}
			if existingAgent.ContainerStatus == "created" {
				if existingAgent.Phase == "" {
					existingAgent.Phase = string(state.PhaseCreated)
				}
			} else if existingAgent.Phase == "" ||
				existingAgent.Phase == string(state.PhaseCreated) ||
				existingAgent.Phase == string(state.PhaseProvisioning) ||
				existingAgent.Phase == storedPhase {
				existingAgent.Phase = string(state.PhaseRunning)
			}
			if err := s.persistExistingAgentAfterStart(ctx, existingAgent, "start", adoptedBrokerID, req.Task, req.Attach); err != nil {
				// Log (inside helper) and continue — agent was started.
				afterErr = err
			}
			return nil
		}
		// The start runs under a start claim, which records run intent running,
		// reserves the broker capacity (rolled back if the start fails) and
		// runs afterStart while the claim is held.
		// launchAccepted: the start was accepted as an asynchronous launch
		// (ptone/scion#4669); afterStart did not run.
		var launchAccepted bool
		if err := s.startAgentCore(ctx, existingAgent, StartOpts{Kind: store.StartClaimUser, Task: req.Task, Resume: false, AfterStart: afterStart, SyncDispatchBound: true,
			AcceptAsyncLaunch: req.AcceptAsyncLaunch, OnLaunchAccepted: func(context.Context, *store.Agent) { launchAccepted = true }}); answered || err != nil {
			if answered {
				return existingAgentErrored
			}
			if writeTokenBudgetAdmissionError(w, err) {
				return existingAgentErrored
			}
			if writeBrokerPolicyErrorCtx(ctx, w, nil, err) {
				return existingAgentErrored
			}
			if writeAgentTokenRecordError(w, err) {
				return existingAgentErrored
			}
			if s.writeStartClaimError(ctx, w, err, existingAgent.ID) || writeStartQuotaError(w, err) {
				return existingAgentErrored
			}
			if res, ok := s.writeExistingAgentGuardError(ctx, w, existingAgent, project, req, err); ok {
				return res
			}
			// A flat Runtime Broker refusal is a definite start failure: record
			// it on the agent before it is relayed.
			s.settleRuntimeTargetRefusal(ctx, existingAgent, err)
			switch {
			case errors.Is(err, store.ErrDeleteInProgress):
				deleteInProgressRefusal(existingAgent.ID).write(w)
			case writeAgentTokenIssueError(w, err):
				// Response written.
			case writeSecretResolutionError(w, err):
				// 503: the agent's secrets or stored env settings could not be read; nothing was sent.
			case writeWorkspaceModeCapabilityError(w, err):
				// 412 already written (design #2703 D3).
			case relayDispatchRefusal(w, err):
				// Required-skill resolution failure relayed with the broker's status.
			case s.relayProjectPathRefusal(ctx, w, existingAgent, err):
				// The broker's project path is not initialized (ptone/scion#6647).
			case relayBrokerRefusal(w, err):
				// Broker refusal relayed with the broker's status.
			case relayIdentityMappingError(w, err):
				// Kubernetes identity mapping refusal relayed as a 400.
			default:
				RuntimeError(w, "Failed to start agent: "+err.Error())
			}
			return existingAgentErrored
		}

		if launchAccepted {
			// A delete that won during the send answers as for a
			// synchronous start; the delete ends the launch.
			if s.existingAgentDeleteWonBeforeAnswer(ctx, w, existingAgent.ID, nil) {
				return existingAgentErrored
			}
			if req.Notify {
				s.createNotifySubscription(ctx, existingAgent.ID, existingAgent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
			}
			s.writeExistingAgentLaunchAccepted(ctx, w, existingAgent, project)
			return existingAgentStarted
		}

		if s.existingAgentDeleteWonBeforeAnswer(ctx, w, existingAgent.ID, afterErr) {
			return existingAgentErrored
		}

		// Create notification subscription if requested.
		if req.Notify {
			s.createNotifySubscription(ctx, existingAgent.ID, existingAgent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
		}

		// Enrich and return the existing agent.
		s.enrichAgent(ctx, existingAgent, project, nil)
		writeJSON(w, http.StatusOK, CreateAgentResponse{
			Agent:             redactedAgentCopy(ctx, s, existingAgent),
			Warnings:          dispatchWarningsFromContext(ctx),
			TrajectoryCapture: s.trajectoryCaptureStatusForProject(ctx, project),
		})
		return existingAgentStarted
	}

	if !req.ProvisionOnly && req.Resume {
		details := map[string]interface{}{
			"agent": existingAgent.Slug,
			"phase": storedPhase,
		}
		switch rest {
		case string(state.PhaseStopping):
			writeError(w, http.StatusConflict, ErrCodeConflict,
				fmt.Sprintf("agent %q is currently stopping; wait for it to finish stopping and retry 'scion resume %s'",
					existingAgent.Slug, existingAgent.Slug),
				details)
			return existingAgentErrored
		case string(state.PhaseStarting), string(state.PhaseCloning):
			writeError(w, http.StatusConflict, ErrCodeConflict,
				fmt.Sprintf("agent %q is currently %s; wait for the transition to complete before resuming",
					existingAgent.Slug, rest),
				details)
			return existingAgentErrored
		}
	}

	return existingAgentConflict
}

// resolveRuntimeBroker determines which runtime broker should run the agent.
// Priority order:
//  1. Explicitly specified broker (requestedBrokerID) - verified to be a provider
//  2. Project's default runtime broker - verified to be available (online)
//  3. Single provider (any status) - used automatically
//  4. Multiple providers with online brokers - returns error requiring explicit selection
//  5. No providers - returns error
//
// Returns the runtime broker ID or an error (after writing the HTTP error response).
func (s *Server) resolveRuntimeBroker(ctx context.Context, w http.ResponseWriter, requestedBrokerID string, project *store.Project) (string, error) {
	// Get ALL providers for this project (regardless of status)
	allProviders, err := s.store.GetProjectProviders(ctx, project.ID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return "", err
	}

	// Get available brokers (online provider rows whose broker is present)
	// for fallback logic
	availableBrokers, err := s.getAvailableBrokersForProject(ctx, project.ID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return "", err
	}

	slog.Debug("Resolving runtime broker",
		"project_id", project.ID, "projectName", project.Name,
		"requestedBroker", requestedBrokerID,
		"totalProviders", len(allProviders),
		"onlineProviders", len(availableBrokers),
		"defaultBroker", project.DefaultRuntimeBrokerID,
		"isHubNative", project.GitRemote == "")

	// Convert to summary for error responses, marking and prioritizing the default broker
	brokerSummaries := make([]RuntimeBrokerSummary, 0, len(availableBrokers))
	var defaultBrokerSummary *RuntimeBrokerSummary
	for _, h := range availableBrokers {
		summary := RuntimeBrokerSummary{
			ID:        h.ID,
			Name:      h.Name,
			Status:    h.Status,
			IsDefault: h.ID == project.DefaultRuntimeBrokerID,
		}
		if summary.IsDefault {
			defaultBrokerSummary = &summary
		} else {
			brokerSummaries = append(brokerSummaries, summary)
		}
	}
	// Prepend default broker if found (so it appears first in the list)
	if defaultBrokerSummary != nil {
		brokerSummaries = append([]RuntimeBrokerSummary{*defaultBrokerSummary}, brokerSummaries...)
	}

	// Every error response below lists only the brokers the caller may use
	// for this project (online providers that pass canUseBrokerForProject),
	// default first. Computed only on error paths: it costs a dispatch check
	// per online provider.
	usableBrokers := func() []RuntimeBrokerSummary {
		return s.usableBrokerSummaries(ctx, brokerSummaries, availableBrokers, project)
	}

	// Case 1: Explicit runtime broker specified
	if requestedBrokerID != "" {

		// acceptProvider resolves to an existing provider of this project,
		// refusing it with 503 if its broker record shows it offline. If the
		// broker record cannot be read (rec == nil), let it through, as
		// brokerReachable does.
		acceptProvider := func(brokerID string, rec *store.RuntimeBroker) (string, error) {
			if rec != nil && !s.brokerRecordReachable(ctx, rec) {
				// The broker exists but is offline: refuse at resolution,
				// before any agent row is created (ptone/scion#2715).
				slog.Warn("Requested broker is offline during agent creation",
					"requestedBrokerID", requestedBrokerID, "brokerID", rec.ID,
					"status", rec.Status, "project_id", project.ID)
				RuntimeBrokerUnavailable(w, requestedBrokerID, usableBrokers())
				return "", store.ErrNotFound
			}
			return brokerID, nil
		}

		// Check if the requested broker is a provider to this project. Match
		// the ID exactly and the live broker record's name/slug
		// case-insensitively (p.BrokerName is a denormalized copy from link
		// time and can be stale after a rename, ptone/scion#2910), the same
		// way findBrokerByIDOrSlug does, so a case variant of an existing
		// provider never falls through to the auto-link path below (which
		// would rewrite the provider row).
		if matchedID, matched, matchedErr, ok := s.matchProjectProviderBroker(ctx, allProviders, requestedBrokerID); ok {
			if matchedErr != nil {
				matched = nil
			}
			return acceptProvider(matchedID, matched)
		}

		// Broker is not yet a provider — try to auto-link it.
		// The user explicitly selected this broker, so we honor that by linking it
		// to the project as a provider. This is common for hub-managed projects where
		// providers aren't established via CLI registration.
		broker, err := s.findBrokerByIDOrSlug(ctx, requestedBrokerID)
		if errors.Is(err, store.ErrNotFound) {
			// Exact ID, name, and slug all missed — check for a unique prefix
			// match on Name or Slug among brokers the caller may use for this
			// project (ptone/scion#8453). Hidden/unusable brokers and message-
			// broker plugins are excluded so prefix resolution never acts as an
			// existence oracle.
			var candidates []store.RuntimeBroker
			broker, candidates, err = s.findBrokerByPrefix(ctx, requestedBrokerID, project)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				writeErrorFromErr(w, err, "")
				return "", err
			}
			if len(candidates) > 1 {
				writeRuntimeBrokerPrefixAmbiguous(w, requestedBrokerID, candidates, project.DefaultRuntimeBrokerID)
				return "", store.ErrNotFound
			}
		}
		if err == nil && broker != nil {
			// The lookup can find a broker that already is a provider even
			// though the passes above missed it, e.g. by a prefix match.
			// Treat that as the provider match: never re-link (the upsert
			// would rewrite the provider row) or require project update.
			for _, p := range allProviders {
				if p.BrokerID == broker.ID {
					return acceptProvider(broker.ID, broker)
				}
			}

			// A flat Runtime Broker is never linked here: it reaches a
			// project only through an explicit link. Dispatch authorization
			// (canDispatchToBroker) is answered first, then the create is
			// refused without writing anything.
			//
			// This check uses IsFlat (a stored target ID), while
			// canUseBrokerForProject uses hasRuntimeTargetDescriptor (any
			// descriptor). They differ only for a row whose descriptor has no
			// ID, which the store never loads (it builds a descriptor only
			// when the target ID is set). Such a row would take the legacy
			// path below: linking still needs project update, and the later
			// dispatch decision (checkBrokerDispatchAccess, through
			// canUseBrokerForProject) still decides it with
			// canDispatchToBroker. The difference admits no additional
			// caller.
			if broker.IsFlat() {
				if s.brokerPolicyRefuses(broker) {
					writeBrokerPolicyDenialCtx(ctx, w, nil, brokerPolicyOpDispatch, broker, "", nil)
					return "", store.ErrNotFound
				}
				if !s.canDispatchToBroker(ctx, broker) {
					writeBrokerDispatchForbidden(w)
					return "", store.ErrNotFound
				}
				writeRuntimeTargetRefusal(w, runtimeBrokerNotLinkedRefusal(broker.ID, project.ID))
				return "", store.ErrNotFound
			}

			// Linking a new provider (and possibly setting it as the project
			// default) changes where the project's agents may run, so it
			// requires the same authorization as the providers-add endpoint:
			// project update.
			//
			// SECURITY-GATE: CheckAccess — deny before any state is written;
			// no provider row and no default broker may persist on denial.
			identity := GetIdentityFromContext(ctx)
			if identity == nil {
				Unauthorized(w)
				return "", store.ErrNotFound
			}
			decision := s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionUpdate)
			if !decision.Allowed {
				logAuthzDenial(nil, identity, projectResource(project), ActionUpdate, decision.Reason)
				writeForbiddenStructured(w, fmt.Sprintf(
					"Runtime Broker %s is not linked to project %s, and you don't have permission to link it. Ask a project owner or broker admin to add it in Project Settings → Brokers.",
					broker.ID, project.ID), projectResource(project).Type, ActionUpdate)
				return "", store.ErrNotFound
			}

			// SECURITY-GATE: broker-side consent — the same decision as
			// authorizeBrokerProvide: broker.update on this broker (its
			// owner or a super-admin). Denied before any state is written.
			if allowed, reason, deniedBy := s.brokerProvideDecision(ctx, identity, broker); !allowed {
				writeBrokerProvideDenial(w, nil, identity, broker, reason, deniedBy)
				return "", store.ErrNotFound
			}

			// Do not link (or dispatch to) a broker that exists but is
			// offline: 503 before anything is written (ptone/scion#2715).
			if !s.brokerRecordReachable(ctx, broker) {
				slog.Warn("Requested broker is offline during agent creation",
					"requestedBrokerID", requestedBrokerID, "brokerID", broker.ID,
					"status", broker.Status, "project_id", project.ID)
				RuntimeBrokerUnavailable(w, requestedBrokerID, usableBrokers())
				return "", store.ErrNotFound
			}

			provider := &store.ProjectProvider{
				ProjectID:  project.ID,
				BrokerID:   broker.ID,
				BrokerName: broker.Name,
				Status:     broker.Status,
				LinkedBy:   linkedByForProvider(GetUserIdentityFromContext(ctx)),
			}
			// linkProjectProvider also retains the project's activeProfile
			// built-in before this request dispatches (ptone/scion#5113).
			if addErr := s.linkProjectProvider(ctx, provider); addErr != nil {
				slog.Warn("Failed to auto-link broker during agent creation",
					"broker", broker.Name, "project_id", project.ID, "error", addErr)
				RuntimeBrokerUnavailable(w, requestedBrokerID, usableBrokers())
				return "", store.ErrNotFound
			}
			slog.Info("Auto-linked broker as project provider",
				"broker", broker.Name, "brokerID", broker.ID, "project_id", project.ID)
			LogLinkEvent(ctx, s.auditLogger, broker.ID, broker.Name, project.ID, provider.LinkedBy, "",
				mergeBrokerAuditDetails(brokerAuditCredentialDetails(ctx), "path", "agent_create"))

			// Set as default if project has none
			if project.DefaultRuntimeBrokerID == "" {
				project.DefaultRuntimeBrokerID = broker.ID
				if updateErr := s.store.UpdateProject(ctx, project); updateErr != nil {
					slog.Warn("Failed to set default runtime broker",
						"broker", broker.Name, "project_id", project.ID, "error", updateErr)
				}
			}
			return broker.ID, nil
		}

		// Broker doesn't exist at all (not by ID, name or slug). This is a
		// 404, not a 503: nothing is unavailable, the name is simply wrong
		// (ptone/scion#2715). The message lists the brokers the caller can
		// actually dispatch to for this project.
		slog.Warn("Requested broker not found during agent creation",
			"requestedBrokerID", requestedBrokerID, "project_id", project.ID,
			"providerCount", len(allProviders))
		RuntimeBrokerNotFound(w, requestedBrokerID, usableBrokers())
		return "", store.ErrNotFound
	}

	// Cases 2-4: no explicit broker. selectProjectRuntimeBroker is shared
	// with scheduled dispatch (ptone/scion#7868), so both paths pick the same
	// broker.
	brokerID, refusal, policyErr := s.selectProjectRuntimeBrokerInternal(ctx, project, allProviders, availableBrokers)
	if policyErr != nil {
		writeBrokerPolicyErrorCtx(ctx, w, nil, policyErr)
		return "", store.ErrNotFound
	}
	if refusal != "" {
		NoRuntimeBroker(w, refusal, usableBrokers())
		return "", store.ErrNotFound
	}
	return brokerID, nil
}

// selectProjectRuntimeBroker picks the runtime broker for an agent created in
// project when no broker was requested. It writes no HTTP response and is
// used by both interactive create (resolveRuntimeBroker) and scheduled
// dispatch (dispatchAgentEventHandler). Every broker it returns has passed
// canUseBrokerForProject for the identity in ctx. Priority order:
//  1. Project's default runtime broker - must be online and usable; when it
//     is not, there is no fallback
//  2. Hub-level default broker - used only if it is a provider of the
//     project and is online and usable; otherwise fall through
//  3. Single provider (any status) - used if its broker is present and usable
//  4. Multiple providers - the single online, usable one; none or several is
//     a refusal
//
// allProviders is every provider of the project; availableBrokers is the
// subset returned by getAvailableBrokersForProject. On refusal it returns ""
// and a non-empty message for the caller to report.
func (s *Server) selectProjectRuntimeBroker(ctx context.Context, project *store.Project, allProviders []store.ProjectProvider, availableBrokers []store.RuntimeBroker) (brokerID, refusal string) {
	brokerID, refusal, _ = s.selectProjectRuntimeBrokerInternal(ctx, project, allProviders, availableBrokers)
	return brokerID, refusal
}

func selectionBrokerPolicyError(b *store.RuntimeBroker) *brokerPolicyError {
	remedy := "0 eligible brokers available. " + brokerPolicyRemedy(brokerPolicyOpDispatch, b)
	return &brokerPolicyError{
		Operation:    brokerPolicyOpDispatch,
		Broker:       b,
		Remedy:       remedy,
		ExtraDetails: map[string]interface{}{"eligibleBrokers": 0},
	}
}

func (s *Server) selectProjectRuntimeBrokerInternal(ctx context.Context, project *store.Project, allProviders []store.ProjectProvider, availableBrokers []store.RuntimeBroker) (brokerID, refusal string, policyErr *brokerPolicyError) {
	// anyUsable reports whether an online provider passes
	// canUseBrokerForProject. Computed only on refusal paths: it costs a
	// dispatch check per online provider.
	anyUsable := func() bool {
		for i := range availableBrokers {
			if s.canUseBrokerForProject(ctx, &availableBrokers[i], project) {
				return true
			}
		}
		return false
	}

	// Case 1: Use project's default runtime broker (must be online and dispatchable)
	if project.DefaultRuntimeBrokerID != "" {
		// Check if the default broker is still available
		var defaultBroker *store.RuntimeBroker
		for i := range availableBrokers {
			if availableBrokers[i].ID == project.DefaultRuntimeBrokerID {
				h := availableBrokers[i]
				if s.canUseBrokerForProject(ctx, &h, project) {
					return project.DefaultRuntimeBrokerID, "", nil
				}
				defaultBroker = &h
				// Default broker exists but user can't dispatch to it — fall through
				break
			}
		}
		// Default broker is not available or not dispatchable
		if anyUsable() {
			return "", "Default runtime broker is unavailable; specify an alternative", nil
		}
		if defaultBroker != nil && s.brokerRejectedOnlyByPolicy(ctx, defaultBroker, project) {
			pe := selectionBrokerPolicyError(defaultBroker)
			return "", pe.Error(), pe
		}
		return "", "Default runtime broker is unavailable and no alternatives found", nil
	}

	// Case 2: Hub-level default broker (from hub operational agent_defaults).
	// Used when the project has no default broker set. The hub default must be a
	// provider for this project and must be online and dispatchable.
	if hubDefault := s.hubAgentDefaults().DefaultRuntimeBroker; hubDefault != "" {
		for _, h := range availableBrokers {
			if h.ID == hubDefault || strings.EqualFold(h.Name, hubDefault) || strings.EqualFold(h.Slug, hubDefault) {
				if s.canUseBrokerForProject(ctx, &h, project) {
					slog.Info("Using hub-level default runtime broker",
						"broker", h.Name, "brokerID", h.ID, "project_id", project.ID)
					return h.ID, "", nil
				}
				break
			}
		}
		// Hub default is set but not available/dispatchable for this project — fall through.
		slog.Debug("Hub-level default broker not available for project, falling through to auto-select",
			"hubDefault", hubDefault, "project_id", project.ID)
	}

	// Case 3: No default and no explicit broker - auto-select only when there is
	// exactly one provider and its broker is present (brokerPresence) and
	// dispatchable.
	if len(allProviders) == 1 {
		broker, brokerErr := s.store.GetRuntimeBroker(ctx, allProviders[0].BrokerID)
		present := brokerErr == nil && s.brokerPresence(ctx, broker).Connected
		if present && s.canUseBrokerForProject(ctx, broker, project) {
			return allProviders[0].BrokerID, "", nil
		}
		if present {
			if s.brokerRejectedOnlyByPolicy(ctx, broker, project) {
				pe := selectionBrokerPolicyError(broker)
				return "", pe.Error(), pe
			}
			return "", "No runtime brokers available for this project that you have permission to use", nil
		}
		return "", "This project's only runtime broker is offline", nil
	}

	// Case 4: Multiple providers - filter to dispatchable brokers, then require selection
	var dispatchable []store.RuntimeBroker
	for _, h := range availableBrokers {
		if s.canUseBrokerForProject(ctx, &h, project) {
			dispatchable = append(dispatchable, h)
		}
	}

	switch len(dispatchable) {
	case 0:
		if len(availableBrokers) > 0 {
			// Online brokers exist, but none the caller may use. When every
			// online candidate was rejected only by broker_policy.admin_managed_only
			// (design §4.3.C), surface the policy refusal with eligible count (0)
			// and remedy. Mixed cases keep the generic permission message.
			var policyRejected []store.RuntimeBroker
			for i := range availableBrokers {
				if s.brokerRejectedOnlyByPolicy(ctx, &availableBrokers[i], project) {
					policyRejected = append(policyRejected, availableBrokers[i])
				}
			}
			if len(policyRejected) == len(availableBrokers) {
				var single *store.RuntimeBroker
				if len(policyRejected) == 1 {
					single = &policyRejected[0]
				}
				pe := selectionBrokerPolicyError(single)
				return "", pe.Error(), pe
			}
			return "", "No runtime brokers available for this project that you have permission to use", nil
		} else if len(allProviders) == 0 {
			return "", "No runtime brokers available for this project; register a runtime broker first", nil
		}
		return "", "None of this project's runtime brokers are online", nil
	case 1:
		return dispatchable[0].ID, "", nil
	default:
		// Multiple dispatchable brokers - require explicit selection
		return "", "Multiple runtime brokers available for this project; specify runtimeBrokerId to select one", nil
	}
}

// brokerServesProject reports whether the broker is linked to the project as one
// of its providers.
//
// This is the "same project" test for agent-initiated dispatch. A broker is not
// owned by a project — the association is the project_providers link — so an
// agent's project can only be compared against a broker via this lookup. It is a
// shared helper rather than an inlined query so that callers of
// canDispatchToBroker cannot drift on the definition.
func (s *Server) brokerServesProject(ctx context.Context, brokerID, projectID string) bool {
	if brokerID == "" || projectID == "" {
		return false
	}
	provider, err := s.store.GetProjectProvider(ctx, projectID, brokerID)
	return err == nil && provider != nil
}

// canDispatchToBroker reports whether the caller may have an agent dispatched to
// this broker. It writes no HTTP response.
//
// Dispatch here is not a standalone permission: it is the broker-selection step
// inside agent creation, reached only after authorizeAgentCreate has already
// authorized the create itself. So agents may dispatch only to brokers that serve
// their own project, and only when their template granted ScopeAgentCreate —
// re-asserting the create gate rather than widening the Part 2 read-class baseline
// to ActionDispatch.
//
// Auto-provide brokers are shared infrastructure (e.g. a combo hub-broker server's
// default broker) and stay dispatchable by any authenticated caller. That check is
// deliberately kept ahead of the identity switch: it is a property of the broker,
// not of the caller.
//
// Broker-typed callers reach default: and are denied. CheckAccess already answered
// them with "unknown identity type"; the nil branch this replaced was the only
// thing admitting them, and it admitted everyone (#591).
//
// A user caller needs broker.dispatch on the broker. canUseBrokerForProject is
// the project-aware form used on the agent-creation path; both share the
// auto-provide, agent and default arms through brokerDispatchAllowed, so the
// rule is written once. checkBrokerDispatchAccess (handlers_runtime_brokers.go)
// is the response-writing wrapper around canUseBrokerForProject. Do not
// reintroduce a second transcription of the identity switch — add response
// behaviour to the wrapper and user rules to the userAllowed callback instead.
func (s *Server) canDispatchToBroker(ctx context.Context, broker *store.RuntimeBroker) bool {
	return s.brokerDispatchAllowed(ctx, broker, func(user UserIdentity) bool {
		return s.userHoldsBrokerDispatch(ctx, user, broker)
	})
}

// canRunBrokerImageOps reports whether the caller may pull or remove an
// image on broker (the harness-config image operations with broker_id). It
// writes no HTTP response.
//
// When broker_policy.admin_managed_only is active, non-managed brokers are
// refused first (before the broker.dispatch arm, with no super-admin
// exemption; design ptone/scion#7829 §4.3.C). Dispatch authority is checked
// next: a user or dev caller holding broker.dispatch on the broker passes. A
// user or dev caller whose credential is not an interactive session or dev
// credential (sessionCredentialAllowed) is then refused, so the broker's
// auto-provide setting never admits a user access token or any other
// non-session credential. Every other caller is decided by
// canDispatchToBroker, the shared-broker rule agent creation uses. Agent
// creation itself keeps canUseBrokerForProject.
func (s *Server) canRunBrokerImageOps(ctx context.Context, broker *store.RuntimeBroker) bool {
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) || broker == nil {
		return false
	}
	if s.brokerPolicyRefuses(broker) {
		return false
	}
	if user, ok := identity.(UserIdentity); ok && (identity.Type() == "user" || identity.Type() == "dev") {
		if s.userHoldsBrokerDispatch(ctx, user, broker) {
			return true
		}
		if !sessionCredentialAllowed(ctx) {
			return false
		}
	}
	return s.canDispatchToBroker(ctx, broker)
}

// canUseBrokerForProject reports whether the caller, already authorized to
// create an agent in project, may have it dispatched to broker. It writes no
// HTTP response. Auto-provide brokers are open to every authenticated caller.
// An agent caller keeps canDispatchToBroker's rule. A user caller (including
// a user access token) may use a broker that is a provider of the project
// with its owner's consent (brokerProviderHasOwnerConsent), or any broker on
// which it holds broker.dispatch. A nil project leaves only the
// broker.dispatch arm for users.
func (s *Server) canUseBrokerForProject(ctx context.Context, broker *store.RuntimeBroker, project *store.Project) bool {
	// A Runtime Broker row that stores any runtime target descriptor (a flat
	// Runtime Broker, or an incomplete descriptor) is decided by
	// canDispatchToBroker alone: the owner-consented provider arm below
	// applies to legacy Runtime Brokers only. The descriptor comes from the
	// stored row, never from the request.
	if hasRuntimeTargetDescriptor(broker) {
		return s.canDispatchToBroker(ctx, broker)
	}
	return s.brokerDispatchAllowed(ctx, broker, func(user UserIdentity) bool {
		if project != nil && s.brokerProviderHasOwnerConsent(ctx, broker, project.ID) {
			return true
		}
		return s.userHoldsBrokerDispatch(ctx, user, broker)
	})
}

// brokerRejectedOnlyByPolicy reports whether broker is refused by
// broker_policy.admin_managed_only and would otherwise be usable by the caller
// in ctx for project.
func (s *Server) brokerRejectedOnlyByPolicy(ctx context.Context, broker *store.RuntimeBroker, project *store.Project) bool {
	if broker == nil || !s.brokerPolicyRefuses(broker) {
		return false
	}
	if hasRuntimeTargetDescriptor(broker) {
		return s.brokerDispatchAllowedWithoutPolicy(ctx, broker, func(user UserIdentity) bool {
			return s.userHoldsBrokerDispatch(ctx, user, broker)
		})
	}
	return s.brokerDispatchAllowedWithoutPolicy(ctx, broker, func(user UserIdentity) bool {
		if project != nil && s.brokerProviderHasOwnerConsent(ctx, broker, project.ID) {
			return true
		}
		return s.userHoldsBrokerDispatch(ctx, user, broker)
	})
}

// brokerDispatchAllowed is the single identity switch behind
// canDispatchToBroker and canUseBrokerForProject. An unauthenticated caller
// is denied; when broker_policy.admin_managed_only is active, non-managed
// brokers are refused before the AutoProvide arm (no super-admin exemption);
// an auto-provide broker is allowed for every authenticated caller; a user or
// dev caller is decided by userAllowed; an agent caller needs ScopeAgentCreate
// and a broker that serves its own project; every other identity type is denied.
func (s *Server) brokerDispatchAllowed(ctx context.Context, broker *store.RuntimeBroker, userAllowed func(UserIdentity) bool) bool {
	if broker != nil && s.brokerPolicyRefuses(broker) {
		return false
	}
	return s.brokerDispatchAllowedWithoutPolicy(ctx, broker, userAllowed)
}

func (s *Server) brokerDispatchAllowedWithoutPolicy(ctx context.Context, broker *store.RuntimeBroker, userAllowed func(UserIdentity) bool) bool {
	identity := GetIdentityFromContext(ctx)
	if identity == nil || broker == nil {
		// Unauthenticated. Note this branch is inverted from allow to deny, not
		// deleted: GetIdentityFromContext returns a literal nil interface, which
		// panics CheckAccess on identity.Type().
		return false
	}
	if broker.AutoProvide {
		return true
	}
	switch identity.Type() {
	case "user", "dev":
		user, ok := identity.(UserIdentity)
		if !ok {
			return false
		}
		return userAllowed(user)
	case "agent":
		agentIdent, ok := identity.(AgentIdentity)
		if !ok {
			return false
		}
		return agentIdent.HasScope(ScopeAgentCreate) &&
			s.brokerServesProject(ctx, broker.ID, agentIdent.ProjectID())
	default:
		return false
	}
}

// hasRuntimeTargetDescriptor reports whether the stored Runtime Broker row
// carries a runtime target descriptor at all: a flat row (IsFlat), or a
// descriptor without an ID. canUseBrokerForProject decides every such row by
// canDispatchToBroker alone.
func hasRuntimeTargetDescriptor(broker *store.RuntimeBroker) bool {
	return broker != nil && broker.RuntimeTarget != nil
}

// userHoldsBrokerDispatch reports whether user holds broker.dispatch on
// broker (its owner or a super-admin).
func (s *Server) userHoldsBrokerDispatch(ctx context.Context, user UserIdentity, broker *store.RuntimeBroker) bool {
	return s.authzService.CheckAccess(ctx, user, brokerResource(broker), ActionDispatch).Allowed
}

// brokerProviderHasOwnerConsent reports whether broker is a provider of the
// project and the association carries its owner's consent. The evidence is
// derived from the provider row's LinkedBy:
//   - the broker has no recorded owner (an operator-provisioned broker);
//   - LinkedBy is the broker's owner;
//   - LinkedBy is "auto-provide" (linked by autoLinkProviders, which only
//     links brokers whose auto-provide setting was authorized); or
//   - LinkedBy is an active user who is currently a super-admin.
//
// Every association through authorizeBrokerProvide records the linking
// user, who holds broker.update, so it meets one of these. A provider row
// with an empty or placeholder LinkedBy and an owned broker carries no
// consent, and the broker stays limited to holders of broker.dispatch.
func (s *Server) brokerProviderHasOwnerConsent(ctx context.Context, broker *store.RuntimeBroker, projectID string) bool {
	if broker == nil || projectID == "" {
		return false
	}
	provider, err := s.store.GetProjectProvider(ctx, projectID, broker.ID)
	if err != nil || provider == nil {
		return false
	}
	if broker.CreatedBy == "" {
		return true
	}
	switch provider.LinkedBy {
	case "":
		return false
	case broker.CreatedBy, autoProvideLinkedBy:
		return true
	}
	linker, err := s.store.GetUser(ctx, provider.LinkedBy)
	if err != nil || !userAccountActive(linker) {
		return false
	}
	return s.authzService.IsSystemAdmin(ctx, provider.LinkedBy)
}

// getAvailableBrokersForProject returns the runtime brokers that are online
// providers to the project and are present (brokerPresence, design v2.21.50
// §3.4). The provider row must still be online.
func (s *Server) getAvailableBrokersForProject(ctx context.Context, projectID string) ([]store.RuntimeBroker, error) {
	// Get providers for this project
	providers, err := s.store.GetProjectProviders(ctx, projectID)
	if err != nil {
		return nil, err
	}

	// Filter to online provider rows whose broker is present
	var availableBrokers []store.RuntimeBroker
	for _, provider := range providers {
		if provider.Status == store.BrokerStatusOnline {
			broker, err := s.store.GetRuntimeBroker(ctx, provider.BrokerID)
			if err != nil {
				continue // Skip brokers we can't fetch
			}
			if s.brokerPresence(ctx, broker).Connected {
				availableBrokers = append(availableBrokers, *broker)
			}
		}
	}

	return availableBrokers, nil
}

// usableBrokerSummaries filters summaries (already default-first) down to the
// brokers the caller may use for project (canUseBrokerForProject), preserving
// order. available is the project's online providers that summaries was
// built from.
func (s *Server) usableBrokerSummaries(ctx context.Context, summaries []RuntimeBrokerSummary, available []store.RuntimeBroker, project *store.Project) []RuntimeBrokerSummary {
	usable := make([]RuntimeBrokerSummary, 0, len(summaries))
	for _, summary := range summaries {
		for i := range available {
			if available[i].ID == summary.ID && s.canUseBrokerForProject(ctx, &available[i], project) {
				usable = append(usable, summary)
				break
			}
		}
	}
	return usable
}

// matchProjectProviderBroker matches ref against a project's providers by exact
// BrokerID first, then by the live runtime broker record's Name and Slug
// case-insensitively (p.BrokerName is a denormalized copy from link time and
// can be stale after a rename; ptone/scion#2910, ptone/scion#10491).
//
// When ref matches a provider's BrokerID directly, it fetches that broker once
// and returns (brokerID, broker, err, true) so callers can distinguish a
// matched ID whose record could not be read from no match. When ID does not
// match, it fetches each provider's live broker record at most once, preserving
// Name-over-Slug precedence (matching findBrokerByIDOrSlug) and skipping
// providers whose broker record cannot be read.
func (s *Server) matchProjectProviderBroker(ctx context.Context, providers []store.ProjectProvider, ref string) (string, *store.RuntimeBroker, error, bool) {
	for _, p := range providers {
		if p.BrokerID == ref {
			b, err := s.store.GetRuntimeBroker(ctx, p.BrokerID)
			return p.BrokerID, b, err, true
		}
	}
	var slugMatchedID string
	var slugMatched *store.RuntimeBroker
	for _, p := range providers {
		b, err := s.store.GetRuntimeBroker(ctx, p.BrokerID)
		if err != nil || b == nil {
			continue
		}
		if strings.EqualFold(b.Name, ref) {
			return b.ID, b, nil, true
		}
		if slugMatchedID == "" && b.Slug != "" && strings.EqualFold(b.Slug, ref) {
			slugMatchedID, slugMatched = b.ID, b
		}
	}
	if slugMatchedID != "" {
		return slugMatchedID, slugMatched, nil, true
	}
	return "", nil, nil, false
}

// findBrokerByIDOrSlug looks up a runtime broker by ID, slug, or name.
func (s *Server) findBrokerByIDOrSlug(ctx context.Context, identifier string) (*store.RuntimeBroker, error) {
	// Try by ID first
	broker, err := s.store.GetRuntimeBroker(ctx, identifier)
	if err == nil {
		return broker, nil
	}

	// Try by name (case-insensitive)
	broker, err = s.store.GetRuntimeBrokerByName(ctx, identifier)
	if err == nil {
		return broker, nil
	}

	// Try by slug (case-insensitive, matching the hub-default lookup). The
	// store has no slug index for brokers; the broker table is small, so a
	// bounded scan is fine (same pattern as broker_quota.go).
	result, err := s.store.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{Limit: 10000})
	if err != nil {
		return nil, err
	}
	for i := range result.Items {
		if result.Items[i].Slug != "" && strings.EqualFold(result.Items[i].Slug, identifier) {
			return &result.Items[i], nil
		}
	}

	return nil, store.ErrNotFound
}

const brokerPrefixListPageSize = 200

// findBrokerByPrefix resolves a runtime broker name or slug prefix (case-
// insensitive) among non-plugin runtime brokers usable by the caller in
// project. Returns:
//   - (broker, nil, nil) when exactly one broker matches;
//   - (nil, candidates, nil) when more than one broker matches, sorted by
//     case-folded Name, Name, and ID;
//   - (nil, nil, store.ErrNotFound) when nothing matches or prefix is blank.
func (s *Server) findBrokerByPrefix(ctx context.Context, prefix string, project *store.Project) (*store.RuntimeBroker, []store.RuntimeBroker, error) {
	if strings.TrimSpace(prefix) == "" {
		return nil, nil, store.ErrNotFound
	}
	prefixLower := strings.ToLower(prefix)
	var matches []store.RuntimeBroker
	seenIDs := make(map[string]struct{})
	seenCursors := make(map[string]struct{})
	cursor := ""
	for {
		page, err := s.store.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{},
			store.ListOptions{Limit: brokerPrefixListPageSize, Cursor: cursor, SkipTotalCount: true})
		if err != nil {
			return nil, nil, err
		}
		if page == nil {
			break
		}
		for i := range page.Items {
			b := &page.Items[i]
			if isPluginBroker(b) {
				continue
			}
			if _, dup := seenIDs[b.ID]; dup {
				continue
			}
			nameMatch := b.Name != "" && strings.HasPrefix(strings.ToLower(b.Name), prefixLower)
			slugMatch := b.Slug != "" && strings.HasPrefix(strings.ToLower(b.Slug), prefixLower)
			if (!nameMatch && !slugMatch) || !s.canUseBrokerForProject(ctx, b, project) {
				continue
			}
			seenIDs[b.ID] = struct{}{}
			matches = append(matches, *b)
		}
		if page.NextCursor == "" {
			break
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			return nil, nil, fmt.Errorf("listing runtime brokers for prefix match: pagination returned repeated cursor %q", page.NextCursor)
		}
		seenCursors[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
	switch len(matches) {
	case 0:
		return nil, nil, store.ErrNotFound
	case 1:
		return &matches[0], nil, nil
	default:
		sort.Slice(matches, func(i, j int) bool {
			li, lj := strings.ToLower(matches[i].Name), strings.ToLower(matches[j].Name)
			if li != lj {
				return li < lj
			}
			if matches[i].Name != matches[j].Name {
				return matches[i].Name < matches[j].Name
			}
			return matches[i].ID < matches[j].ID
		})
		return nil, matches, nil
	}
}

// writeRuntimeBrokerPrefixAmbiguous writes a 409 runtime_broker_ambiguous
// response when a broker prefix matches multiple usable brokers, suggesting
// their canonical names (and IDs when two candidates share a case-folded name).
func writeRuntimeBrokerPrefixAmbiguous(w http.ResponseWriter, requested string, candidates []store.RuntimeBroker, defaultBrokerID string) {
	nameCounts := make(map[string]int, len(candidates))
	for _, b := range candidates {
		nameCounts[strings.ToLower(b.Name)]++
	}
	labels := make([]string, 0, len(candidates))
	summaries := make([]RuntimeBrokerSummary, 0, len(candidates))
	for _, b := range candidates {
		if nameCounts[strings.ToLower(b.Name)] > 1 {
			labels = append(labels, fmt.Sprintf("%q (%s)", b.Name, b.ID))
		} else {
			labels = append(labels, fmt.Sprintf("%q", b.Name))
		}
		summaries = append(summaries, RuntimeBrokerSummary{
			ID:        b.ID,
			Name:      b.Name,
			Status:    b.Status,
			IsDefault: defaultBrokerID != "" && b.ID == defaultBrokerID,
		})
	}
	message := fmt.Sprintf("Runtime broker prefix %q is ambiguous; matching brokers: %s",
		requested, strings.Join(labels, ", "))
	writeError(w, http.StatusConflict, ErrCodeRuntimeBrokerAmbiguous, message, map[string]interface{}{
		"requestedBrokerId": requested,
		"candidates":        summaries,
	})
}

// agentHasGCPIdentityAssigned returns true when the agent's own GCPIdentity
// config has MetadataMode set to assign or passthrough, mirroring the
// broker's own preflight check (pkg/runtimebroker/handlers.go's
// extractRequiredEnvKeys, via effectiveGCPMetadataMode in start_context.go).
//
// Known limitation (ptone/scion#2328): a nil GCPIdentity here returns false
// ("no GCP credentials"), even though a Kubernetes dispatch with nothing
// configured resolves to passthrough at the broker — a runtime this function
// cannot see, because nothing upstream of it resolves a per-dispatch profile
// to a concrete runtime type today (the broker-side profile/settings
// resolution this mirrors, resolveManagerForOpts, has no Hub-side
// equivalent; see ptone/scion#2009 for the closest related work). In
// practice this only affects hub-side callers of this function — e.g.
// auth-secret-requirement checks — for an agent whose stored GCPIdentity is
// nil and that happens to land on Kubernetes; the broker's
// own preflight (which does know the runtime) is not affected. Fix
// properly once the Hub can resolve a dispatch's target runtime with
// confidence; until then this is a documented gap, not a silent one.
func agentHasGCPIdentityAssigned(agent *store.Agent) bool {
	if agent == nil || agent.AppliedConfig == nil || agent.AppliedConfig.GCPIdentity == nil {
		return false
	}
	mode := agent.AppliedConfig.GCPIdentity.MetadataMode
	return mode == store.GCPMetadataModeAssign || mode == store.GCPMetadataModePassthrough
}

// agentGCPCredentialsAvailable reports whether the agent will have GCP
// credentials from the metadata server at runtime, so file requirements marked
// SkippedWhenGCPServiceAccountAssigned can be treated as satisfied.
//
// An agent whose GCPIdentity is explicitly block gets no metadata server, so
// the project's verified service accounts do not count (ptone/scion#7733):
// the broker auto-detects a non-GCP auth type for it, and the hub must agree
// or it skips the no-auth fallback. On a flat Cloud Run Runtime Broker, unset
// and confined passthrough dispatches downgrade to block_service_account with
// SCION_METADATA_MODE=block, so only assign or unconfined passthrough gives
// the container metadata credentials. Otherwise a verified project-scope
// service account or the agent's own assign/passthrough identity counts. A nil
// GCPIdentity on a non-flat-Cloud-Run target still counts the project SA,
// since the hub cannot see whether the broker will default it to block or
// passthrough (see agentHasGCPIdentityAssigned).
func (s *Server) agentGCPCredentialsAvailable(ctx context.Context, agent *store.Agent) (bool, error) {
	if agentGCPIdentityBlocked(agent) {
		return false, nil
	}
	flatCR, err := s.agentTargetsFlatCloudRun(ctx, agent)
	if err != nil {
		return false, err
	}
	if flatCR {
		if agent == nil || agent.AppliedConfig == nil || agent.AppliedConfig.GCPIdentity == nil {
			return false, nil
		}
		gcp := agent.AppliedConfig.GCPIdentity
		if gcp.MetadataMode == store.GCPMetadataModeAssign {
			return true, nil
		}
		if gcp.MetadataMode == store.GCPMetadataModePassthrough && !gcp.RequireLocalRuntime {
			return true, nil
		}
		return false, nil
	}
	if agentHasGCPIdentityAssigned(agent) {
		return true, nil
	}
	return s.projectHasVerifiedGCPSA(ctx, agent.ProjectID)
}

// agentTargetsFlatCloudRun reports whether agent is pinned or assigned to a
// flat Cloud Run Runtime Broker.
func (s *Server) agentTargetsFlatCloudRun(ctx context.Context, agent *store.Agent) (bool, error) {
	if agent == nil {
		return false, nil
	}
	if agent.PinnedRuntimeTargetType == flatCloudRunTargetType {
		return true, nil
	}
	brokerID := agent.RuntimeBrokerID
	if brokerID == "" {
		brokerID = agent.PinnedRuntimeBrokerID
	}
	if brokerID == "" || s.store == nil {
		return false, nil
	}
	broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return flatCloudRunBroker(broker), nil
}

// pinResolvedCreateProfile records the Hub project's active runtime profile
// onto an agent's AppliedConfig when the create request did not name a
// profile. Called right after buildAppliedConfig — before GCP identity
// resolution, passthrough translation, and deriveAgentConfig — so the stored
// profile and every decision derived from it use the same profile and cannot
// diverge, and so later starts, restarts and reincarnations keep the
// create-time profile even if the project's active profile changes.
func pinResolvedCreateProfile(agent *store.Agent, project *store.Project, broker *store.RuntimeBroker, managed bool) {
	if agent == nil || agent.AppliedConfig == nil || agent.AppliedConfig.Profile != "" {
		return
	}
	if managed || isManagedAgentRuntime(agent.Runtime) || agent.IsPinned() || (broker != nil && broker.IsFlat()) {
		return
	}
	pinResolvedProfile(agent.AppliedConfig, effectiveRuntimeProfileName("", project))
}

// agentGCPIdentityBlocked returns true when the agent's own GCPIdentity
// config explicitly sets MetadataMode to block.
func agentGCPIdentityBlocked(agent *store.Agent) bool {
	if agent == nil || agent.AppliedConfig == nil || agent.AppliedConfig.GCPIdentity == nil {
		return false
	}
	return agent.AppliedConfig.GCPIdentity.MetadataMode == store.GCPMetadataModeBlock
}

// hasRequiredAuthCredentials checks whether the required auth environment
// variables and file secrets for the given harness type are available in the
// agent's env, or in the hub's env/secret stores (user and project scopes).
//
// When authMeta is non-nil (config-driven harness), file requirements from
// required_files are also evaluated. Files marked with
// SkippedWhenGCPServiceAccountAssigned are treated as satisfied when
// agentGCPCredentialsAvailable reports GCP credentials for the agent.
func (s *Server) hasRequiredAuthCredentials(ctx context.Context, agent *store.Agent, harnessType string, authMeta *config.HarnessAuthMetadata) (bool, error) {
	// One owner material chain verdict for the whole probe: every hasAnyKey
	// call below decides the agent's chain on it.
	ctx = withOwnerChainMemo(ctx)
	// When authMeta defines auth types and no explicit type was selected,
	// check ALL config-defined auth types and return true if ANY is fully
	// satisfiable. This prevents the compiled default (api-key) from
	// short-circuiting before config-driven types like vertex-ai are checked.
	if authMeta != nil && agent.AppliedConfig.HarnessAuth == "" && len(authMeta.Types) > 0 {
		gcpSAAssigned, err := s.agentGCPCredentialsAvailable(ctx, agent)
		if err != nil {
			return false, err
		}
		for authType := range authMeta.Types {
			satisfied, err := s.isAuthTypeSatisfied(ctx, agent, authMeta, authType, gcpSAAssigned)
			if err != nil {
				return false, err
			}
			if satisfied {
				return true, nil
			}
		}
		return false, nil
	}

	// Explicit auth type selected or no authMeta — use config-driven check when available.
	keyGroups := harness.RequiredAuthEnvKeysFromConfig(authMeta, agent.AppliedConfig.HarnessAuth)
	if len(keyGroups) == 0 && authMeta == nil {
		return true, nil
	}
	for _, group := range keyGroups {
		found, err := s.hasAnyKey(ctx, agent, group)
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
	}

	// Check config-driven file requirements (e.g. gcloud-adc for vertex-ai).
	if authMeta != nil {
		gcpSAAssigned, err := s.agentGCPCredentialsAvailable(ctx, agent)
		if err != nil {
			return false, err
		}
		fileSecrets := harness.RequiredAuthSecretsFromConfig(authMeta, agent.AppliedConfig.HarnessAuth, gcpSAAssigned)
		for _, fs := range fileSecrets {
			keys := append([]string{fs.Key}, fs.AlternativeEnvKeys...)
			found, err := s.hasAnyKey(ctx, agent, keys)
			if err != nil {
				return false, err
			}
			if !found {
				return false, nil
			}
		}
	}

	return true, nil
}

// isAuthTypeSatisfied checks whether all env-var and file-secret requirements
// for a single auth type (as declared in authMeta) are met. Unlike the broker
// preflight (which only enforces required: true files), this checks ALL listed
// files so the hub can determine whether the auth type is viable.
//
// When gcpSAAssigned is true and the auth type is GCP-backed (has files with
// SkippedWhenGCPServiceAccountAssigned), env-var requirements are also treated
// as satisfied. This is because GCP-backed auth types (e.g. vertex-ai) get
// their env vars (GOOGLE_CLOUD_PROJECT, GOOGLE_CLOUD_REGION) injected at
// runtime by the broker's resolveAuthEnvOverlay from settings.yaml or GCP
// metadata — credentials the Hub cannot see at preflight time (#1165).
func (s *Server) isAuthTypeSatisfied(ctx context.Context, agent *store.Agent, authMeta *config.HarnessAuthMetadata, authType string, gcpSAAssigned bool) (bool, error) {
	if authMeta == nil {
		return false, nil
	}

	// Determine whether this is a GCP-backed auth type whose runtime
	// environment will be provided by the broker/GCP metadata server.
	gcpRuntime := false
	if gcpSAAssigned {
		if t, ok := authMeta.Types[authType]; ok {
			for _, f := range t.RequiredFiles {
				if f.SkippedWhenGCPServiceAccountAssigned {
					gcpRuntime = true
					break
				}
			}
		}
	}

	// When gcpRuntime is true, skip the env-var check: the broker's
	// resolveAuthEnvOverlay and GCP metadata will provide the required
	// env vars at runtime, but they are invisible to the Hub's storage-only
	// hasAnyKey check, causing a false NoAuth trigger.
	if !gcpRuntime {
		keyGroups := harness.RequiredAuthEnvKeysFromConfig(authMeta, authType)
		for _, group := range keyGroups {
			found, err := s.hasAnyKey(ctx, agent, group)
			if err != nil {
				return false, err
			}
			if !found {
				return false, nil
			}
		}
	}

	t, ok := authMeta.Types[authType]
	if ok {
		for _, f := range t.RequiredFiles {
			if f.SkippedWhenGCPServiceAccountAssigned && gcpSAAssigned {
				continue
			}
			keys := []string{f.Name}
			keys = append(keys, f.AlternativeEnvKeys...)
			found, err := s.hasAnyKey(ctx, agent, keys)
			if err != nil {
				return false, err
			}
			if !found {
				return false, nil
			}
		}
	}

	return true, nil
}

// projectHasVerifiedGCPSA returns true if the project has at least one
// verified GCP service account, meaning the GCE metadata server can provide
// application default credentials at runtime.
func (s *Server) projectHasVerifiedGCPSA(ctx context.Context, projectID string) (bool, error) {
	if projectID == "" {
		return false, nil
	}
	sas, err := s.store.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
		Scope:   "project",
		ScopeID: projectID,
	})
	if err != nil {
		return false, err
	}
	for _, sa := range sas {
		if gcpServiceAccountVerified(&sa) {
			return true, nil
		}
	}
	return false, nil
}

// hasAnyKey returns true if at least one of the keys is present in the
// agent's env, or in the hub's env/secret stores at user, project, or hub scope.
// For progeny agents (those with ancestry len > 1), it also checks for
// allowProgeny secrets and env vars inherited through the ancestry chain.
//
// A project- or hub-scope record counts only if it would be delivered to the
// agent at start: once the agent's own record exists, each such record is
// authorized under the delivery credential (Decide *.deliver, no value
// read; deliverySelector.probe). Before that (the create-time probe)
// there is no target to authorize against and the record counts by
// existence, as the start still authorizes every item before delivery.
// Once the agent's own record exists (newProbeOwnerChainCheck), an owner's
// user-scope row not shared with progeny counts only when the owner material
// chain rule would deliver it (authz_owner_material_chain.go), and an
// owner's secret shared with progeny or an ancestor's progeny secret counts
// only when start delivers it too (ownerChainCheck.allowsSecretRow and
// sharedChainWithheld). Before the agent is stored (the create-time probe)
// the creating owner's rows count by existence, and start enforces the rule
// once the agent and its delegation edge are stored.
// A hub-scope secret counts only if secret.HubSecretDeliverable admits it,
// at either time, since no other hub-scope secret is ever delivered.
func (s *Server) hasAnyKey(ctx context.Context, agent *store.Agent, keys []string) (bool, error) {
	var sel *deliverySelector
	selReady := false
	probe := func(kind MaterialKind, record MaterialRecordKind, id, key, scope, scopeID string) (bool, error) {
		if !selReady {
			var err error
			sel, err = s.newProbeDeliverySelector(ctx, agent)
			if err != nil {
				return false, err
			}
			selReady = true
		}
		return sel.probe(ctx, kind, record, id, key, scope, scopeID)
	}
	// An owner's user row the owner material chain rule withholds at start
	// does not count as present (decided without a report). Before the agent
	// record is stored (the create-time probe), newProbeOwnerChainCheck
	// returns nil, mirroring newProbeDeliverySelector.
	var ownerRows *ownerChainCheck
	ownerRowsReady := false
	ownerCheck := func() (*ownerChainCheck, error) {
		if !ownerRowsReady {
			var err error
			ownerRows, err = s.newProbeOwnerChainCheck(ctx, agent)
			if err != nil {
				return nil, err
			}
			ownerRowsReady = true
		}
		return ownerRows, nil
	}
	for _, key := range keys {
		if agent.AppliedConfig != nil && agent.AppliedConfig.Env != nil {
			if _, ok := agent.AppliedConfig.Env[key]; ok {
				return true, nil
			}
		}
		if agent.OwnerID != "" {
			ev, err := s.store.GetEnvVar(ctx, key, "user", agent.OwnerID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
			if ev != nil {
				oc, err := ownerCheck()
				if err != nil {
					return false, err
				}
				if oc.AllowsRow(ctx, ev.AllowProgeny, ownerRowScope(ev.ScopeID, agent.OwnerID)) {
					return true, nil
				}
			}
			sec, err := s.store.GetSecret(ctx, key, "user", agent.OwnerID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
			if sec != nil {
				oc, err := ownerCheck()
				if err != nil {
					return false, err
				}
				if oc.AllowsSecretRow(ctx, sec.AllowProgeny, ownerRowScope(sec.ScopeID, agent.OwnerID)) {
					return true, nil
				}
			}
		}
		for _, sc := range []struct{ scope, scopeID string }{
			{store.ScopeProject, agent.ProjectID},
			{store.ScopeHub, s.hubID},
		} {
			if sc.scopeID == "" {
				continue
			}
			ev, err := s.store.GetEnvVar(ctx, key, sc.scope, sc.scopeID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
			if ev != nil {
				ok, err := probe(envVarDeliveryKind(*ev), MaterialRecordEnvVar, ev.ID, ev.Key, sc.scope, sc.scopeID)
				if err != nil {
					return false, err
				}
				if ok {
					return true, nil
				}
			}
			sec, err := s.store.GetSecret(ctx, key, sc.scope, sc.scopeID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
			if sec != nil && sc.scope == store.ScopeHub {
				meta := secretMetaFromStore(sec)
				meta.Scope = store.ScopeHub
				if !secret.HubSecretDeliverable(*meta) {
					sec = nil
				}
			}
			if sec != nil {
				ok, err := probe(MaterialKindSecret, MaterialRecordSecret, sec.ID, sec.Key, sc.scope, sc.scopeID)
				if err != nil {
					return false, err
				}
				if ok {
					return true, nil
				}
			}
		}
	}

	// Progeny resolution: when the agent has ancestry (len > 1 means it is a
	// progeny agent, not a direct user agent), check for allowProgeny secrets
	// and env vars inherited through the ancestry chain. This parallels the
	// resolution in pkg/secret/localbackend.go.
	if len(agent.Ancestry) > 1 {
		keySet := make(map[string]struct{}, len(keys))
		for _, k := range keys {
			keySet[k] = struct{}{}
		}

		// Start refuses every progeny secret to an agent whose chain is
		// not recorded or cannot be evaluated (the runtime chain verdict;
		// sharedChainWithheld), so none of them counts as present then.
		oc, err := ownerCheck()
		if err != nil {
			return false, err
		}
		if !oc.SharedChainWithheld(ctx) {
			progenySecrets, err := s.store.ListProgenySecrets(ctx, agent.Ancestry)
			if err != nil {
				return false, err
			}
			for _, ps := range progenySecrets {
				if _, ok := keySet[ps.Key]; ok {
					return true, nil
				}
			}
		}

		progenyEnvVars, err := s.store.ListProgenyEnvVars(ctx, agent.Ancestry)
		if err != nil {
			return false, err
		}
		for _, pev := range progenyEnvVars {
			if _, ok := keySet[pev.Key]; ok {
				return true, nil
			}
		}
	}

	return false, nil
}

// existingAgentDeleteWon answers 409 delete_in_progress when the broker start
// of an existing agent landed but a delete won while the broker call was in
// flight (deleteWonAfterLanding), as the lifecycle start does
// (ptone/scion#3255). The dispatch has already tried to remove the landed run
// (compensateLandedRun); its outcome is in the dispatch warnings. The delete
// engine owns the row and its reservation. Called from the post-start step,
// before the full-row write, so nothing is written for a delete that won,
// and again before the answer (existingAgentDeleteWonBeforeAnswer). It
// reports whether it answered.
func (s *Server) existingAgentDeleteWon(ctx context.Context, w http.ResponseWriter, agentID string) bool {
	if !s.deleteWonAfterLanding(ctx, agentID) {
		return false
	}
	writeDeleteWon(w, agentID, deletedWhileStartingMessage, dispatchWarningsFromContext(ctx))
	return true
}

// existingAgentDeleteWonBeforeAnswer is the final check of a start of an
// existing agent, run after startAgentCore returned and before the 200
// answer (and before any notify subscription): it answers 409
// delete_in_progress, with no agent body and nothing published, when the
// post-start write found the row gone (afterErr, existingAgentGoneAfterLanding)
// or when a re-read of the row finds it gone or delete-won
// (existingAgentDeleteWon, deleteWonOnRead's rule), as the lifecycle start
// does after its final write (ptone/scion#3546, ptone/scion#3711). A delete
// that claimed the row after the post-start step's re-read is caught here; a
// failed delete, or a deleting row whose lease expired, is a live agent and
// still answers 200, as does a re-read that fails for another reason. A
// delete that claims the row after this check can still see a 200: a start
// that completed and then a delete is a valid order. It reports whether it
// answered.
func (s *Server) existingAgentDeleteWonBeforeAnswer(ctx context.Context, w http.ResponseWriter, agentID string, afterErr error) bool {
	// The post-start write already found the row gone: answer from that
	// rather than rely on the re-read below, which could fail transiently
	// (any read error other than "row gone" reports no delete) and answer
	// 200 for an agent whose delete won.
	// TestCreateExisting_DeleteWinsAfterReRead_HardDelete409 pins this.
	if afterErr != nil && s.existingAgentGoneAfterLanding(ctx, w, agentID, afterErr) {
		return true
	}
	return s.existingAgentDeleteWon(ctx, w, agentID)
}

// existingAgentGoneAfterLanding is the same answer when the post-start write
// finds the row gone (hard-deleted after the re-read). It reports whether it
// answered.
func (s *Server) existingAgentGoneAfterLanding(ctx context.Context, w http.ResponseWriter, agentID string, err error) bool {
	if !errors.Is(err, store.ErrNotFound) {
		return false
	}
	writeDeleteWon(w, agentID, deletedWhileStartingMessage, dispatchWarningsFromContext(ctx))
	return true
}

// harnessConfigNotActiveError reports that a harness config matched by slug
// exists in the store, but its status is not active (for example "archived"
// or "pending"). Returning a typed error rather than treating it as not-found
// prevents callers from falling through to a lower scope or to broker-local
// fallback resolution.
type harnessConfigNotActiveError struct {
	Name   string
	Scope  string
	Status string
}

func (e *harnessConfigNotActiveError) Error() string {
	status := e.Status
	if status == "" {
		status = "inactive"
	}
	return fmt.Sprintf("harness config %q is not active (status: %s)", e.Name, status)
}

// writeHarnessConfigNotActive writes a 400 validation error for a
// *harnessConfigNotActiveError in err and reports whether it did.
func writeHarnessConfigNotActive(w http.ResponseWriter, err error) bool {
	var notActive *harnessConfigNotActiveError
	if !errors.As(err, &notActive) {
		return false
	}
	details := map[string]interface{}{
		"harnessConfig": notActive.Name,
		"status":        notActive.Status,
	}
	if notActive.Scope != "" {
		details["scope"] = notActive.Scope
	}
	ValidationError(w, notActive.Error(), details)
	return true
}

// resolveHarnessConfigBySlug looks up the hub harness config named name in
// the scopes harnessConfigLookupScopes gives: project then global on a
// workstation hub, global then project on a hosted hub. It returns (nil, nil)
// when no scope has one. A store failure other than not-found is logged; on
// a workstation hub the next scope is still tried and the failure returned
// with a nil config if none matches, while on a hosted hub a failed global
// lookup is returned at once, so the project scope is never consulted
// without knowing whether a global config of that slug exists.
//
// This lookup is status-agnostic so existing-agent readers (capabilities,
// model-alias fallback, usage reads) continue to resolve configs that were
// archived after the agent was created. Callers selecting a harness config
// for a new generation (create or reincarnate) should use
// resolveActiveHarnessConfigBySlug instead.
func (s *Server) resolveHarnessConfigBySlug(ctx context.Context, projectID, name string) (*store.HarnessConfig, error) {
	if s == nil || s.store == nil {
		return nil, nil
	}
	return s.resolveHarnessConfigBySlugWith(projectID, name, func(slug, scope, scopeID string) (*store.HarnessConfig, error) {
		return s.store.GetHarnessConfigBySlug(ctx, slug, scope, scopeID)
	})
}

// resolveActiveHarnessConfigBySlug resolves name via resolveHarnessConfigBySlug
// and enforces that the first matching row in scope order is active. Non-active
// rows (e.g. archived or pending) return (nil, *harnessConfigNotActiveError)
// immediately without falling through to a lower scope or broker-local
// fallback.
func (s *Server) resolveActiveHarnessConfigBySlug(ctx context.Context, projectID, name string) (*store.HarnessConfig, error) {
	hc, err := s.resolveHarnessConfigBySlug(ctx, projectID, name)
	if err != nil || hc == nil {
		return nil, err
	}
	if hc.Status != store.HarnessConfigStatusActive {
		return nil, &harnessConfigNotActiveError{
			Name:   name,
			Scope:  hc.Scope,
			Status: hc.Status,
		}
	}
	return hc, nil
}
