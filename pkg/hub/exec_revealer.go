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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type resolvedScheduleCreator struct {
	name string
	kind string
}

// execRevealer decides, once per target agent per request, whether the
// request's caller may see exec argv: live agent.attach on the target
// through authorizeAgentTargetAction with the caller's current credential.
// It also memoizes schedule creator resolution across rows of one response.
type execRevealer struct {
	s                 *Server
	ctx               context.Context
	identity          Identity
	never             bool
	memo              map[string]bool
	creators          map[string]resolvedScheduleCreator
	projects          map[string]*store.Project
	agentRoleCeilings map[string]AgentRole
}

// newExecRevealer returns the revealer of the request in ctx. A revealer
// for the admin view (never) reveals nothing.
func (s *Server) newExecRevealer(ctx context.Context) *execRevealer {
	return &execRevealer{
		s:        s,
		ctx:      ctx,
		identity: GetIdentityFromContext(ctx),
		memo:     map[string]bool{},
		creators: map[string]resolvedScheduleCreator{},
	}
}

// noExecRevealer reveals no exec argv (/admin/scheduler), while still carrying
// the caller's identity so schedule creator resolution is authorized per viewer.
func (s *Server) noExecRevealer(ctx context.Context) *execRevealer {
	return &execRevealer{
		s:        s,
		ctx:      ctx,
		identity: GetIdentityFromContext(ctx),
		never:    true,
		creators: map[string]resolvedScheduleCreator{},
	}
}

// canReadCreatorUser mirrors getUser (handlers_users_core.go) so schedule
// responses never widen who can see another user's display name or email.
func (r *execRevealer) canReadCreatorUser(userID string) bool {
	if r.identity == nil {
		return false
	}
	if _, isAgent := r.identity.(AgentIdentity); isAgent {
		return false
	}
	if token, isToken := r.identity.(*ScopedUserIdentity); isToken {
		if r.s.authzService == nil {
			return false
		}
		return r.s.authzService.Decide(r.ctx, AuthzRequest{
			Principal:  principalContextForIdentity(token),
			Credential: credentialContextForIdentity(token),
			Resource:   hubScopedResource("user", userID),
			Action:     ActionRead,
			Permission: "user.read",
		}).Allowed
	}
	return true
}

// canReadCreatorAgent reports whether the caller may read agent's identity.
func (r *execRevealer) canReadCreatorAgent(agent *store.Agent) bool {
	if r.identity == nil {
		return false
	}
	if agentIdent, isAgent := r.identity.(AgentIdentity); isAgent {
		return agentIdent.ID() == agent.ID
	}
	if r.s.authzService == nil {
		return false
	}
	return r.s.authzService.CheckAccess(r.ctx, r.identity, agentResource(agent), ActionRead).Allowed
}

// resolveCreatorUser formats a user creator if the caller is allowed to read it.
func (r *execRevealer) resolveCreatorUser(user *store.User) resolvedScheduleCreator {
	if user == nil || !r.canReadCreatorUser(user.ID) {
		return resolvedScheduleCreator{}
	}
	name := user.DisplayName
	if name == "" {
		name = user.Email
	}
	if name == "" {
		return resolvedScheduleCreator{}
	}
	return resolvedScheduleCreator{name: name, kind: "user"}
}

// resolveCreatorAgent formats an agent creator if active and readable by the caller.
func (r *execRevealer) resolveCreatorAgent(agent *store.Agent) resolvedScheduleCreator {
	if agent == nil || !agent.DeletedAt.IsZero() || !r.canReadCreatorAgent(agent) {
		return resolvedScheduleCreator{}
	}
	name := agent.Slug
	if name == "" {
		name = agent.Name
	}
	if name == "" {
		return resolvedScheduleCreator{}
	}
	return resolvedScheduleCreator{name: name, kind: "agent"}
}

// preloadCreators batch-resolves all unique schedule CreatedBy IDs in at most
// two store lookups (GetUsersByIDs, then GetAgentsByIDs for remaining IDs) and
// populates r.creators so buildScheduleResponse does not issue per-row queries.
func (r *execRevealer) preloadCreators(schedules []store.Schedule) {
	if r == nil || r.s == nil || r.s.store == nil || r.identity == nil || len(schedules) == 0 {
		return
	}
	if r.creators == nil {
		r.creators = make(map[string]resolvedScheduleCreator, len(schedules))
	}
	seen := make(map[string]struct{}, len(schedules))
	ids := make([]string, 0, len(schedules))
	for i := range schedules {
		id := schedules[i].CreatedBy
		if id == "" {
			continue
		}
		if _, cached := r.creators[id]; cached {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return
	}

	users, err := r.s.store.GetUsersByIDs(r.ctx, ids)
	if err != nil {
		slog.WarnContext(r.ctx, "schedule response: batch user lookup failed", "error", err)
	}

	remaining := make([]string, 0, len(ids))
	for _, id := range ids {
		if user, ok := users[id]; ok && user != nil {
			r.creators[id] = r.resolveCreatorUser(user)
		} else {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) == 0 {
		return
	}

	agents, err := r.s.store.GetAgentsByIDs(r.ctx, remaining)
	if err != nil {
		slog.WarnContext(r.ctx, "schedule response: batch agent lookup failed", "error", err)
	}
	for _, id := range remaining {
		if agent, ok := agents[id]; ok && agent != nil {
			r.creators[id] = r.resolveCreatorAgent(agent)
		} else {
			r.creators[id] = resolvedScheduleCreator{}
		}
	}
}

// resolveCreator resolves a schedule's CreatedBy UUID to a readable name and
// principal kind ("user" or "agent") without widening caller visibility.
func (r *execRevealer) resolveCreator(createdBy string) (string, string) {
	if r == nil || r.s == nil || r.s.store == nil || r.identity == nil || createdBy == "" {
		return "", ""
	}
	if r.creators != nil {
		if cached, ok := r.creators[createdBy]; ok {
			return cached.name, cached.kind
		}
	}
	var resolved resolvedScheduleCreator
	if user, err := r.s.store.GetUser(r.ctx, createdBy); err == nil && user != nil {
		resolved = r.resolveCreatorUser(user)
	} else if agent, err := r.s.store.GetAgent(r.ctx, createdBy); err == nil && agent != nil {
		resolved = r.resolveCreatorAgent(agent)
	}
	if r.creators != nil {
		r.creators[createdBy] = resolved
	}
	return resolved.name, resolved.kind
}

// reveals reports whether the caller may see the argv of an exec row
// targeting agentID. Any lookup failure hides it.
func (r *execRevealer) reveals(agentID string) bool {
	if r == nil || r.never || r.identity == nil || agentID == "" {
		return false
	}
	if v, ok := r.memo[agentID]; ok {
		return v
	}
	reveal := false
	if target, err := r.s.store.GetAgent(r.ctx, agentID); err == nil && target != nil && target.DeletedAt.IsZero() {
		reveal = r.s.authorizeAgentTargetAction(r.ctx, r.identity, target, ActionAttach) == nil
	}
	r.memo[agentID] = reveal
	return reveal
}

// payloadFor returns the payload of a row of eventType a caller sees.
// Any row whose eventType is exec OR whose stored payload carries exec
// content is redacted fail-closed unless the caller holds live agent.attach
// on the stored target.
func (r *execRevealer) payloadFor(eventType, raw string) string {
	if eventType != scheduledEventTypeExec && !payloadHasExecContent(raw) {
		return raw
	}
	if r.reveals(execPayloadTarget(raw)) {
		return raw
	}
	return redactExecPayload(raw)
}

var _ Revealer = (*execRevealer)(nil)

// PayloadFor implements Revealer.
func (r *execRevealer) PayloadFor(eventType, raw string) string {
	return r.payloadFor(eventType, raw)
}

// ResolveCreator implements Revealer.
func (r *execRevealer) ResolveCreator(createdBy string) (string, string) {
	return r.resolveCreator(createdBy)
}

// PreloadCreators implements Revealer.
func (r *execRevealer) PreloadCreators(schedules []store.Schedule) {
	r.preloadCreators(schedules)
}

// Reveals implements Revealer.
func (r *execRevealer) Reveals(agentID string) bool {
	return r.reveals(agentID)
}

// effectiveDispatchAgentRole computes the live effective agentRole for a
// dispatch_agent action in GET/LIST/POST/PATCH/resume responses (ptone/scion#9837 O-a, RQ-C).
// For defaulted roles (installation_default or ladder) and empty stored roles
// ("" = resolved at fire), this returns min(base, project/hub max, parent-agent
// role, recorded delegation ceiling) so a lowered cap or fire-time ladder value
// is visible beside the unchanged stored role.
func (rev *execRevealer) effectiveDispatchAgentRole(tr store.Trigger, spec TriggerActionSpec) string {
	if spec.NoAuth {
		return string(AgentRoleNone)
	}
	stored := AgentRole(spec.AgentRole)
	isDefaulted := stored == "" ||
		spec.AgentRoleSource == AgentRoleSourceInstallationDefault ||
		spec.AgentRoleSource == AgentRoleSourceLadder
	if !isDefaulted || rev == nil || rev.s == nil || rev.s.store == nil {
		return string(stored)
	}
	ctx := rev.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if rev.projects == nil {
		rev.projects = map[string]*store.Project{}
	}
	proj, ok := rev.projects[tr.ProjectID]
	if !ok {
		if p, err := rev.s.store.GetProject(ctx, tr.ProjectID); err == nil {
			proj = p
		}
		rev.projects[tr.ProjectID] = proj
	}
	eff := stored
	if eff == "" {
		effTok := resolveEffectiveDispatchGitHubToken(spec.GithubToken, tr.SourceKind)
		if effTok == DispatchAgentGitHubTokenInstallation {
			eff = rev.s.projectDefaultInstallationAgentRole(proj)
		} else {
			eff = rev.s.projectDefaultAgentRole(proj)
		}
	}
	if proj != nil {
		eff = minRole(eff, rev.s.effectiveMaxAgentRole(proj))
	}
	if tr.InitiatorPrincipalKind == store.DelegationPrincipalAgent && tr.InitiatorPrincipalID != "" {
		if rev.agentRoleCeilings == nil {
			rev.agentRoleCeilings = map[string]AgentRole{}
		}
		parentRole, cached := rev.agentRoleCeilings[tr.InitiatorPrincipalID]
		if !cached {
			parentRole, _ = rev.s.callerAgentRoleCeiling(ctx, tr.InitiatorPrincipalID)
			rev.agentRoleCeilings[tr.InitiatorPrincipalID] = parentRole
		}
		eff = minRole(eff, parentRole)
	}
	if tr.AuthorityCeiling.Kind != store.EffectCeilingUnrecorded {
		if capped, _, fits := childRoleWithinCeiling(tr.AuthorityCeiling, eff, false); fits {
			eff = capped
		}
	}
	return string(eff)
}

// EffectiveDispatchAgentRole implements TriggerRevealer.
func (rev *execRevealer) EffectiveDispatchAgentRole(tr store.Trigger, spec TriggerActionSpec) string {
	return rev.effectiveDispatchAgentRole(tr, spec)
}

// ResolveEffectiveDispatchGitHubToken implements TriggerRevealer.
func (rev *execRevealer) ResolveEffectiveDispatchGitHubToken(stored, sourceKind string) string {
	return resolveEffectiveDispatchGitHubToken(stored, sourceKind)
}
