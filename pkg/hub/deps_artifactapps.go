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
	"net/http"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Compile-time assertions that all Hub broker clients implement
// artifactapps.AppReferenceBrokerClient.
var (
	_ artifactapps.AppReferenceBrokerClient = (*HTTPRuntimeBrokerClient)(nil)
	_ artifactapps.AppReferenceBrokerClient = (*AuthenticatedBrokerClient)(nil)
	_ artifactapps.AppReferenceBrokerClient = (*ControlChannelBrokerClient)(nil)
	_ artifactapps.AppReferenceBrokerClient = (*HybridBrokerClient)(nil)
)

// ArtifactAppDispatcher returns the Hub's interactive artifact app dispatcher.
func (s *Server) ArtifactAppDispatcher() *artifactapps.Dispatcher {
	s.mu.RLock()
	d := s.artifactAppDisp
	s.mu.RUnlock()
	return d
}

// SetArtifactAppTransport installs the Runtime Broker reference transport on
// the interactive artifact app dispatcher (wired by Slice 2 or tests).
func (s *Server) SetArtifactAppTransport(t artifactapps.AppReferenceTransport) {
	if d := s.ArtifactAppDispatcher(); d != nil {
		d.SetTransport(t)
	}
}

// artifactAppHost implements artifacts.AppHost on top of *Server.
type artifactAppHost struct {
	server *Server
}

var (
	_ artifacts.AppHost                 = (*artifactAppHost)(nil)
	_ artifacts.AppExecAdmissionChecker = (*artifactAppHost)(nil)
)

func newArtifactAppHost(s *Server) *artifactAppHost {
	return &artifactAppHost{server: s}
}

func (h *artifactAppHost) AppFeatureEnabled(_ context.Context) bool {
	return h.server != nil && h.server.experimentEnabled(experiments.ArtifactsApps)
}

func (h *artifactAppHost) AppBindingKeys() artifacts.AppBindingKeys {
	if h.server == nil {
		return artifacts.AppBindingKeys{}
	}
	h.server.mu.RLock()
	k := h.server.artifactAppBindingKeys
	h.server.mu.RUnlock()
	if !k.configured() {
		return artifacts.AppBindingKeys{}
	}
	return artifacts.AppBindingKeys{Ring: k.ring, Purpose: k.purpose, Now: k.now}
}

func (h *artifactAppHost) CheckViewerCanInvoke(ctx context.Context, projectID, ownerAgentID string, requireRunning bool) (artifacts.AppViewerCheckResult, error) {
	if h.server == nil || h.server.store == nil {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}
	snap, err := buildViewerAuthoritySnapshot(ctx, h.server, GetIdentityFromContext(ctx), projectID)
	if err != nil {
		return artifacts.AppViewerCheckResult{}, err
	}
	status, targetAgent, err := evaluateAppViewerEligibility(ctx, h.server, projectID, ownerAgentID, snap)
	if err != nil {
		return artifacts.AppViewerCheckResult{}, err
	}
	switch status {
	case appViewerIneligible:
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppViewerIneligible
	case appViewerForbidden:
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}

	displayName := targetAgent.Name
	if displayName == "" {
		displayName = targetAgent.Slug
	}
	availability := classifyAppOwnerAvailability(ctx, h.server, targetAgent)
	waking := isAppOwnerWaking(ctx, h.server, targetAgent)
	canResume := h.server.agentLifecycleAllowed(ctx, GetIdentityFromContext(ctx), targetAgent)
	res := artifacts.AppViewerCheckResult{
		OwnerDisplayName:  displayName,
		OwnerAvailability: availability,
		OwnerWaking:       waking,
		CanResumeOwner:    canResume,
	}
	if requireRunning {
		if targetAgent.Phase != "running" {
			if availability == artifacts.AppOwnerAvailabilityAutoWake {
				return res, nil
			}
			return res, artifacts.ErrAppAgentTemporarilyUnavailable
		}
		if d := h.server.ArtifactAppDispatcher(); d != nil {
			placement, perr := d.ResolveTarget(ctx, projectID, ownerAgentID)
			if perr != nil || !placement.Running || !placement.Compatible {
				if availability == artifacts.AppOwnerAvailabilityAutoWake {
					return res, nil
				}
				return res, artifacts.ErrAppAgentTemporarilyUnavailable
			}
		}
	}
	return res, nil
}

// canAutoWakeAppOwner reports whether targetAgent is eligible for automatic
// Hub wake on interactive app invocation: lifecycle.idle_suspend is enabled,
// the Hub suspended the agent (idle/stalled) or an idle-suspend/auto-wake is
// in flight, and the agent is not deleted, reincarnating, or held.
func canAutoWakeAppOwner(ctx context.Context, s *Server, targetAgent *store.Agent) bool {
	if s == nil || targetAgent == nil || !targetAgent.DeletedAt.IsZero() || reincarnationInFlight(targetAgent) {
		return false
	}
	if s.canAutoWakeActionAsker(ctx, targetAgent) {
		return true
	}
	if state.Phase(targetAgent.Phase) == state.PhaseStarting &&
		s.autoWakeModeOf(targetAgent) == autoWakeAwait &&
		!s.agentHeldOrUnknown(ctx, targetAgent.ID) {
		return true
	}
	return false
}

// classifyAppOwnerAvailability computes the non-secret viewer-facing
// availability state of an interactive app's owning agent.
func classifyAppOwnerAvailability(ctx context.Context, s *Server, targetAgent *store.Agent) string {
	if s == nil || targetAgent == nil || !targetAgent.DeletedAt.IsZero() || targetAgent.DeletionHoldsRow(time.Now()) {
		return artifacts.AppOwnerAvailabilityUnavailable
	}
	if isShellAgent(targetAgent) {
		return artifacts.AppOwnerAvailabilityUnavailable
	}
	if canAutoWakeAppOwner(ctx, s, targetAgent) {
		if targetAgent.RuntimeBrokerID != "" && s.store != nil {
			if broker, err := s.store.GetRuntimeBroker(ctx, targetAgent.RuntimeBrokerID); err == nil && broker != nil {
				if broker.Capabilities == nil || !broker.Capabilities.ArtifactAppReferenceV1 {
					return artifacts.AppOwnerAvailabilityUnavailable
				}
			}
		}
		return artifacts.AppOwnerAvailabilityAutoWake
	}
	if targetAgent.Phase == string(state.PhaseRunning) && !s.isHubAutoSuspending(targetAgent) {
		return artifacts.AppOwnerAvailabilityAvailable
	}
	if state.Phase(store.EffectiveRestingPhase(targetAgent)) == state.PhaseSuspended ||
		state.Phase(targetAgent.Phase) == state.PhaseSuspended {
		return artifacts.AppOwnerAvailabilitySuspended
	}
	return artifacts.AppOwnerAvailabilityUnavailable
}

// isAppOwnerWaking reports whether targetAgent is already starting up on a
// compatible broker so clients can recheck readiness without issuing a
// duplicate start request.
func isAppOwnerWaking(ctx context.Context, s *Server, targetAgent *store.Agent) bool {
	if s == nil || targetAgent == nil || !targetAgent.DeletedAt.IsZero() || targetAgent.DeletionHoldsRow(time.Now()) {
		return false
	}
	if isShellAgent(targetAgent) || reincarnationInFlight(targetAgent) {
		return false
	}
	if state.Phase(targetAgent.Phase) != state.PhaseStarting {
		return false
	}
	if targetAgent.RuntimeBrokerID != "" && s.store != nil {
		if broker, err := s.store.GetRuntimeBroker(ctx, targetAgent.RuntimeBrokerID); err == nil && broker != nil {
			if broker.Capabilities == nil || !broker.Capabilities.ArtifactAppReferenceV1 {
				return false
			}
		}
	}
	return true
}

func artifactAppAutoWakeItem(s *Server, targetAgentID string) autoWakeItem {
	return autoWakeItem{
		key:   "artifact-app",
		cause: WakeResumeCause{Kind: "an interactive app request"},
		deliver: func(_ context.Context, woken *store.Agent, _ bool) {
			id := targetAgentID
			if woken != nil && woken.ID != "" {
				id = woken.ID
			}
			if d := s.ArtifactAppDispatcher(); d != nil {
				d.Nudge(id)
			}
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			var code, msg string
			if dmErr != nil {
				code = dmErr.Code
				msg = dmErr.Message
			}
			s.messageLog.WarnContext(ctx, "artifacts: auto-wake failed for interactive app request",
				"agent_id", targetAgentID, "code", code, "error", msg)
			if d := s.ArtifactAppDispatcher(); d != nil {
				d.Nudge(targetAgentID)
			}
		},
	}
}

func (h *artifactAppHost) EvaluateAppInputPolicy(ctx context.Context, projectID, ownerAgentID, action, canonicalInputJSON string) error {
	if h.server == nil {
		return artifacts.ErrAppPolicyDenied
	}
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return artifacts.ErrAppPolicyDenied
	}
	targetAgent, err := h.server.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		return artifacts.ErrAppPolicyDenied
	}
	return evaluateAppInputMessagePolicies(ctx, h.server, projectID, identity.ID(), ownerAgentID, targetAgent.Slug, action, canonicalInputJSON)
}

func (h *artifactAppHost) SnapshotViewerAuthority(ctx context.Context, projectID string) (artifacts.AppAuthoritySnapshot, error) {
	if h.server == nil {
		return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppForbidden
	}
	return buildViewerAuthoritySnapshot(ctx, h.server, GetIdentityFromContext(ctx), projectID)
}

func buildViewerAuthoritySnapshot(ctx context.Context, s *Server, identity Identity, projectID string) (artifacts.AppAuthoritySnapshot, error) {
	if isNilIdentity(identity) {
		return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppForbidden
	}
	snap := artifacts.AppAuthoritySnapshot{
		PrincipalKind: artifacts.PrincipalKindUser,
		PrincipalID:   identity.ID(),
		ProjectID:     projectID,
	}
	switch id := identity.(type) {
	case *AuthenticatedUser:
		snap.CredentialKind = "session"
	case *DevUser:
		snap.CredentialKind = "dev"
	case *ScopedUserIdentity:
		switch id.CredentialKind() {
		case CredentialKindUAT:
			if id.CredentialID() == "" {
				return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppViewerIneligible
			}
			snap.CredentialKind = string(CredentialKindUAT)
			snap.RevocableGrantID = id.CredentialID()
			snap.Audience = id.OAuthResource()
			snap.ScopeCeiling = slices.Clone(id.ScopedScopes())
		case CredentialKindOAuth:
			if s == nil || s.store == nil || id.CredentialID() == "" || id.OAuthResource() == "" {
				return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppViewerIneligible
			}
			scopes := id.ScopedScopes()
			if !slices.Contains(scopes, mcpoauth.ScopeArtifactRead) || !slices.Contains(scopes, mcpoauth.ScopeArtifactInvoke) {
				return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppViewerIneligible
			}
			tok, err := s.store.GetMCPOAuthAccessToken(ctx, id.CredentialID())
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppViewerIneligible
				}
				return artifacts.AppAuthoritySnapshot{}, err
			}
			if tok == nil || tok.UserID != id.ID() || tok.GrantID == "" || tok.ClientID == "" || tok.Resource == "" || tok.Resource != id.OAuthResource() {
				return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppViewerIneligible
			}
			exp := tok.ExpiresAt.UTC()
			snap.CredentialKind = string(CredentialKindOAuth)
			snap.RevocableGrantID = tok.GrantID
			snap.OAuthAccessTokenID = tok.ID
			snap.OAuthClientID = tok.ClientID
			snap.Audience = tok.Resource
			snap.ExpiresAt = &exp
			snap.ScopeCeiling = slices.Clone(tok.Scopes)
		default:
			return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppViewerIneligible
		}
	default:
		return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppViewerIneligible
	}
	return snap, nil
}

type appViewerEligibility int

const (
	appViewerEligible appViewerEligibility = iota
	appViewerIneligible
	appViewerForbidden
)

// evaluateAppViewerEligibility is the single viewer eligibility predicate
// shared across live load/admission (CheckViewerCanInvoke) and deferred
// revalidation before delivery/Exec (revalidateDeferredAppViewer).
//
// It requires an active ordinary human user (store.User.IsHumanKind), a
// supported credential kind (session, dev, or a valid non-revoked UAT with
// artifact:read, artifact_app:invoke, and agent:message scopes within project
// boundary), and current effective project + owner-contact authority.
func evaluateAppViewerEligibility(ctx context.Context, s *Server, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (appViewerEligibility, *store.Agent, error) {
	if s == nil || s.store == nil || s.authzService == nil {
		return appViewerForbidden, nil, nil
	}
	if snap.PrincipalKind != artifacts.PrincipalKindUser || snap.PrincipalID == "" || snap.ProjectID != projectID {
		return appViewerIneligible, nil, nil
	}
	now := time.Now().UTC()
	if snap.ExpiresAt != nil && !snap.ExpiresAt.After(now) {
		return appViewerForbidden, nil, nil
	}

	user, err := s.store.GetUser(ctx, snap.PrincipalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return appViewerIneligible, nil, nil
		}
		return appViewerForbidden, nil, err
	}
	if user.Status != store.UserStatusActive || !user.IsHumanKind() {
		return appViewerIneligible, nil, nil
	}

	baseUser := applyViewAsMemberFromContext(ctx, NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "app-deferred"))
	var ident Identity = baseUser

	// Explicitly validate snap.CredentialKind and reconstruct scoped UAT
	// identities rather than widening them to an unscoped AuthenticatedUser.
	// Fail closed on unknown credential kinds or missing grant IDs.
	switch snap.CredentialKind {
	case "session", "dev":
		// Unscoped local human session or dev identity.
	case string(CredentialKindUAT):
		if snap.RevocableGrantID == "" {
			return appViewerIneligible, nil, nil
		}
		tok, err := s.store.GetUserAccessToken(ctx, snap.RevocableGrantID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return appViewerForbidden, nil, nil
			}
			return appViewerForbidden, nil, err
		}
		if tok == nil || tok.UserID != user.ID || tok.Revoked || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
			return appViewerForbidden, nil, nil
		}
		if err := tok.ValidateBoundary(); err != nil {
			return appViewerForbidden, nil, nil
		}
		if !slices.Contains(snap.ScopeCeiling, "artifact:read") ||
			!slices.Contains(snap.ScopeCeiling, "artifact_app:invoke") ||
			!slices.Contains(snap.ScopeCeiling, "agent:message") {
			return appViewerForbidden, nil, nil
		}
		boundary := TokenBoundary{Kind: BoundaryKind(tok.BoundaryKind), ProjectID: tok.ProjectID}
		if boundary.Kind == BoundaryKindProject && boundary.ProjectID != projectID {
			return appViewerForbidden, nil, nil
		}
		ceiling := s.effectiveUATCeiling(tok)
		ident = NewScopedUserIdentityWithBoundary(baseUser, boundary, tok.Scopes, tok.ID, ceiling)
	case string(CredentialKindOAuth):
		if snap.OAuthAccessTokenID == "" || snap.RevocableGrantID == "" || snap.OAuthClientID == "" || snap.Audience == "" {
			return appViewerIneligible, nil, nil
		}
		if !slices.Contains(snap.ScopeCeiling, mcpoauth.ScopeArtifactRead) ||
			!slices.Contains(snap.ScopeCeiling, mcpoauth.ScopeArtifactInvoke) {
			return appViewerIneligible, nil, nil
		}
		oauthIdent, err := s.mcpOAuthArea().ValidateAccessTokenForDeferred(ctx, mcpoauth.DeferredAccessTokenCheck{
			AccessTokenID:       snap.OAuthAccessTokenID,
			GrantID:             snap.RevocableGrantID,
			UserID:              user.ID,
			ClientID:            snap.OAuthClientID,
			Audience:            snap.Audience,
			ProjectID:           projectID,
			RequiredScopes:      []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke},
			RequiredPermissions: []string{"artifact.read", "artifact.app.invoke"},
			BaseUser:            baseUser,
		})
		if err != nil {
			if errors.Is(err, mcpoauth.ErrInvalidToken) || errors.Is(err, mcpoauth.ErrUserSuspended) {
				return appViewerForbidden, nil, nil
			}
			return appViewerForbidden, nil, err
		}
		ident = oauthIdent
	default:
		return appViewerIneligible, nil, nil
	}

	// Re-check artifact.read and artifact.app.invoke under current project policy.
	artRes := Resource{Type: permissions.ResourceArtifact, ParentType: permissions.ResourceProject, ParentID: projectID}
	if !s.authzService.CheckAccess(ctx, ident, artRes, Action(permissions.ActionRead)).Allowed {
		return appViewerForbidden, nil, nil
	}
	if !s.authzService.CheckAccess(ctx, ident, artRes, Action(permissions.ActionAppInvoke)).Allowed {
		return appViewerForbidden, nil, nil
	}

	targetAgent, err := s.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return appViewerForbidden, nil, nil
		}
		return appViewerForbidden, nil, err
	}
	if targetAgent.ProjectID != projectID {
		return appViewerForbidden, nil, nil
	}
	authzSvc := s.authorizeSvc()
	allowed, _ := authzSvc.AuthorizeAppOwnerContact(ctx, ident, targetAgent)
	if !allowed {
		return appViewerForbidden, nil, nil
	}
	return appViewerEligible, targetAgent, nil
}

func (h *artifactAppHost) RevalidateDeferredViewer(ctx context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
	return revalidateDeferredAppViewer(ctx, h.server, projectID, ownerAgentID, snap)
}

func revalidateDeferredAppViewer(ctx context.Context, s *Server, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
	if s == nil || s.store == nil || s.authzService == nil {
		return false, nil
	}
	// Owner-initiated handler self-test requests (ptone/scion#12748) carry an
	// agent-owned self_test authority snapshot rather than a human viewer.
	if snap.CredentialKind == artifacts.AppCredentialKindSelfTest {
		if snap.PrincipalKind != artifacts.PrincipalKindAgent || snap.PrincipalID != ownerAgentID || snap.ProjectID != projectID {
			return false, nil
		}
		targetAgent, err := s.store.GetAgent(ctx, ownerAgentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if targetAgent.ProjectID != projectID || !targetAgent.DeletedAt.IsZero() {
			return false, nil
		}
		return true, nil
	}
	status, _, err := evaluateAppViewerEligibility(ctx, s, projectID, ownerAgentID, snap)
	if err != nil {
		return false, err
	}
	return status == appViewerEligible, nil
}

func (h *artifactAppHost) NotifyAppRequestAdmitted(targetAgentID string) {
	if h.server == nil {
		return
	}
	if h.server.store != nil && targetAgentID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		agent, err := h.server.store.GetAgent(ctx, targetAgentID)
		if err == nil && agent != nil && canAutoWakeAppOwner(ctx, h.server, agent) {
			_ = h.server.queueAutoWake(agent, artifactAppAutoWakeItem(h.server, agent.ID))
		}
		cancel()
	}
	if d := h.server.ArtifactAppDispatcher(); d != nil {
		d.Nudge(targetAgentID)
	}
}

func (h *artifactAppHost) CheckExecTargetReady(ctx context.Context, projectID, ownerAgentID string) error {
	if h.server == nil {
		return artifacts.ErrAppAgentTemporarilyUnavailable
	}
	d := h.server.ArtifactAppDispatcher()
	if d == nil {
		return artifacts.ErrAppAgentTemporarilyUnavailable
	}
	placement, err := d.ResolveExecTarget(ctx, projectID, ownerAgentID)
	if err != nil || !placement.Running || !placement.Compatible {
		return artifacts.ErrAppAgentTemporarilyUnavailable
	}
	return nil
}

func agentAdvertisesAppReferenceControl(ctx context.Context, s *Server, agent *store.Agent) bool {
	if s == nil || agent == nil || !s.conduitDeliverEnabled() {
		return false
	}
	rtr := s.conduitRouter()
	if rtr == nil {
		return false
	}
	req := router.Request{
		Op:    router.OpStatefulRPC,
		Kind:  registry.PrincipalAgent,
		ID:    agent.ID,
		Want:  registry.Want{ProjectID: agent.ProjectID},
		Agent: agentIncarnationFacts(agent),
	}
	advertised := false
	err := rtr.Do(ctx, req, func(_ context.Context, res router.Resolved) error {
		advertised = slices.Contains(res.Session.Info().Capabilities.GetRpc(), agentcontrol.RouteDeliverAppReference)
		return nil
	})
	return err == nil && advertised
}

func agentAdvertisesArtifactAppExec(ctx context.Context, s *Server, agent *store.Agent) bool {
	if s == nil || agent == nil || !s.experimentEnabled(experiments.ArtifactsApps) || !s.experimentEnabled(conduitExperiment) || !s.conduitRoutable() {
		return false
	}
	rtr := s.conduitRouter()
	if rtr == nil {
		return false
	}
	req := router.Request{
		Op:    router.OpStatefulRPC,
		Kind:  registry.PrincipalAgent,
		ID:    agent.ID,
		Want:  registry.Want{ProjectID: agent.ProjectID},
		Agent: agentIncarnationFacts(agent),
	}
	compatible := false
	err := rtr.Do(ctx, req, func(_ context.Context, res router.Resolved) error {
		if res.Record.EndpointIncarnation != agent.RunID || res.Want.Incarnation != agent.RunID {
			return nil
		}
		caps := res.Session.Info().Capabilities
		rpc := caps.GetRpc()
		features := caps.GetFeatures()
		compatible = slices.Contains(rpc, agentcontrol.RouteExecStart) &&
			slices.Contains(rpc, agentcontrol.RouteExecStatus) &&
			slices.Contains(features, agentcontrol.FeatureExecContextV1) &&
			slices.Contains(features, agentcontrol.FeatureExecWorkdir)
		return nil
	})
	return err == nil && compatible
}

type hubArtifactAppExecTransport struct {
	server *Server
}

var _ artifactapps.AppExecTransport = (*hubArtifactAppExecTransport)(nil)

func newArtifactAppExecTransport(s *Server) artifactapps.AppExecTransport {
	return &hubArtifactAppExecTransport{server: s}
}

func (t *hubArtifactAppExecTransport) ResolveExecTarget(ctx context.Context, projectID, agentID string) (artifactapps.TargetPlacement, error) {
	if t == nil || t.server == nil || t.server.store == nil {
		return artifactapps.TargetPlacement{AgentID: agentID, ProjectID: projectID, Running: false, Compatible: false}, nil
	}
	prep, err := t.server.store.PrepareAppDispatch(ctx, agentID, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return artifactapps.TargetPlacement{AgentID: agentID, ProjectID: projectID, Running: false, Compatible: false}, nil
		}
		return artifactapps.TargetPlacement{}, err
	}
	out := artifactapps.TargetPlacement{
		AgentID:    prep.AgentID,
		ProjectID:  prep.ProjectID,
		RunID:      prep.RunID,
		BrokerID:   prep.RuntimeBrokerID,
		Running:    prep.Running,
		Held:       prep.Held || !prep.Ready,
		RetryAfter: 2 * time.Second,
	}
	if !prep.Running {
		return out, nil
	}
	agent, err := t.server.store.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			out.Running = false
			return out, nil
		}
		return artifactapps.TargetPlacement{}, err
	}
	if isShellAgent(agent) {
		out.Compatible = false
		return out, nil
	}
	out.Compatible = agentAdvertisesArtifactAppExec(ctx, t.server, agent)
	return out, nil
}

func (t *hubArtifactAppExecTransport) StartExec(ctx context.Context, req artifactapps.AppExecDispatch) (artifactapps.AppExecOutcome, error) {
	if t == nil || t.server == nil || t.server.store == nil {
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
	}
	// Parity with BrokerTransport: invoke both PrepareAppDispatch and
	// PrepareMarkedDispatch immediately before StartAgentExecRun.
	prep, err := t.server.store.PrepareAppDispatch(ctx, req.AgentID, req.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		}
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
	}
	if !prep.Running {
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
	}
	if prep.Held || !prep.Ready || prep.RunID != req.RunID {
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
	}

	agent, err := t.server.store.GetAgent(ctx, req.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		}
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
	}
	if isShellAgent(agent) {
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
	}
	if merr := prepareMarkedAgentDispatch(ctx, t.server.deliveryMarker(), agent); merr != nil {
		var (
			notMsgErr *errAgentNotMessageable
			idleErr   *errAgentIdleSuspending
		)
		if errors.As(merr, &notMsgErr) || errors.As(merr, &idleErr) {
			return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		}
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
	}
	if agent.RunID != req.RunID {
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
	}

	// Strictly reference-only SCION_TRIGGER_CONTEXT: zero viewer input bytes,
	// zero viewer ID, zero lease ID, zero secrets.
	tcBytes, err := json.Marshal(artifactapps.AppExecTriggerContext{
		V:          artifactapps.AppExecTriggerContextVersion,
		Kind:       artifactapps.AppExecTriggerContextKind,
		ArtifactID: req.ArtifactID,
		RequestID:  req.RequestID,
		Action:     req.Action,
		Seq:        req.Seq,
		Deadline:   req.Deadline.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorCannotAnswer}, nil
	}

	workdir := req.Workdir
	if workdir == "" {
		workdir = artifacts.DefaultAppHandlerWorkdir
	}
	execReq := agentcontrol.ExecStartRequest{
		RunID:          req.DeliveryID,
		Argv:           req.Argv,
		TimeoutS:       req.TimeoutS,
		Workdir:        workdir,
		NotAfterUnixMS: req.NotAfterUnixMS,
		TriggerContext: string(tcBytes),
	}
	res, err := t.server.StartAgentExecRun(ctx, execOwnerArtifactApp, req.AgentID, req.RunID, execReq)
	if err != nil {
		switch {
		case errors.Is(err, ErrArtifactAppsDisabled), errors.Is(err, ErrArtifactAppTargetIsShell), errors.Is(err, ErrAgentExecLaunchChanged):
			return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		case errors.Is(err, router.ErrNoSession),
			errors.Is(err, ErrAgentControlNotAdvertised),
			errors.Is(err, ErrAgentExecContextUnsupported),
			errors.Is(err, ErrAgentExecWorkdirUnsupported):
			return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
		default:
			return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecAmbiguous}, nil
		}
	}

	switch res.Status {
	case http.StatusAccepted, http.StatusOK:
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecStarted}, nil
	case http.StatusConflict:
		if res.Outcome == "mismatch" {
			return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorCannotAnswer}, nil
		}
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecDeferred, RetryAfter: 2 * time.Second}, nil
	case http.StatusRequestTimeout, http.StatusBadRequest:
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecPermanentFailure, ErrorCode: artifacts.AppErrorCannotAnswer}, nil
	default:
		return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecAmbiguous}, nil
	}
}

func (t *hubArtifactAppExecTransport) PollExecStatus(ctx context.Context, agentID, launchID, deliveryID string) (artifactapps.AppExecStatusResult, error) {
	if t == nil || t.server == nil {
		return artifactapps.AppExecStatusResult{}, errors.New("server is nil")
	}
	res, err := t.server.AgentExecRunStatus(ctx, agentID, launchID, deliveryID, "")
	if err != nil {
		if errors.Is(err, ErrAgentExecLaunchChanged) {
			return artifactapps.AppExecStatusResult{Finished: true, Outcome: "launch_changed"}, nil
		}
		return artifactapps.AppExecStatusResult{}, err
	}
	if res.Status == http.StatusNotFound || res.State == agentcontrol.ExecStateUnknown {
		return artifactapps.AppExecStatusResult{Unknown: true, Outcome: "unknown"}, nil
	}
	if res.State == agentcontrol.ExecStateRunning {
		return artifactapps.AppExecStatusResult{Running: true}, nil
	}
	if res.State == agentcontrol.ExecStateFinished {
		ec := res.ExitCode
		return artifactapps.AppExecStatusResult{
			Finished:   true,
			Outcome:    res.Outcome,
			ExitCode:   &ec,
			DurationMS: res.DurationMS,
		}, nil
	}
	return artifactapps.AppExecStatusResult{}, nil
}

func newArtifactAppTransport(s *Server) artifactapps.AppReferenceTransport {
	return artifactapps.NewBrokerTransport(artifactapps.BrokerTransportDeps{
		PrepareAppDispatch: func(ctx context.Context, agentID, projectID string) (store.PrepareAppDispatchResult, error) {
			if s == nil || s.store == nil {
				return store.PrepareAppDispatchResult{}, store.ErrNotFound
			}
			return s.store.PrepareAppDispatch(ctx, agentID, projectID)
		},
		GetAgent: func(ctx context.Context, agentID string) (*store.Agent, error) {
			if s == nil || s.store == nil {
				return nil, store.ErrNotFound
			}
			return s.store.GetAgent(ctx, agentID)
		},
		GetBroker: func(ctx context.Context, brokerID string) (*store.RuntimeBroker, error) {
			if s == nil || s.store == nil {
				return nil, store.ErrNotFound
			}
			return s.store.GetRuntimeBroker(ctx, brokerID)
		},
		IsShellAgent: isShellAgent,
		PrepareMarkedDispatch: func(ctx context.Context, agent *store.Agent) (bool, error) {
			if s == nil {
				return false, errors.New("server is nil")
			}
			err := prepareMarkedAgentDispatch(ctx, s.deliveryMarker(), agent)
			if err == nil {
				return false, nil
			}
			var idleErr *errAgentIdleSuspending
			if errors.As(err, &idleErr) {
				target := idleErr.agent
				if target == nil {
					target = agent
				}
				if s.canAutoWakeActionAsker(ctx, target) && s.queueAutoWake(target, artifactAppAutoWakeItem(s, target.ID)) {
					return false, err
				}
				return true, err
			}
			var notMsgErr *errAgentNotMessageable
			if errors.As(err, &notMsgErr) {
				return true, err
			}
			return false, err
		},
		ConduitSessionCompatible: func(ctx context.Context, agent *store.Agent) bool {
			return agentAdvertisesAppReferenceControl(ctx, s, agent)
		},
		IsAutoWaking: func(_ context.Context, agentID string) bool {
			return s != nil && s.hasActiveAutoWake(agentID)
		},
		BrokerClient: func() artifactapps.AppReferenceBrokerClient {
			if s == nil {
				return nil
			}
			disp := s.GetDispatcher()
			if hd, ok := disp.(*HTTPAgentDispatcher); ok && hd != nil {
				if c, ok := hd.client.(artifactapps.AppReferenceBrokerClient); ok {
					return c
				}
			}
			return nil
		},
	})
}

func handleBrokerAgentDeliverAppReference(s *Server, w http.ResponseWriter, r *http.Request, brokerID, agentID string) {
	artifactapps.HandleDeliverAppReference(w, r, brokerID, agentID, artifactapps.CallbackDeps{
		FeatureEnabled: func() bool {
			return s != nil && s.experimentEnabled(experiments.ArtifactsApps)
		},
		ConduitEnabled: func() bool {
			return s != nil && s.conduitDeliverEnabled()
		},
		AuthenticatedBrokerID: func(ctx context.Context) string {
			ident := GetBrokerIdentityFromContext(ctx)
			if ident == nil {
				return ""
			}
			return ident.BrokerID()
		},
		ArtifactStore: func() artifacts.Store {
			if s == nil {
				return nil
			}
			return s.ArtifactStore()
		},
		GetAgent: func(ctx context.Context, id string) (*store.Agent, error) {
			if s == nil || s.store == nil {
				return nil, store.ErrNotFound
			}
			return s.store.GetAgent(ctx, id)
		},
		PrepareAppDispatch: func(ctx context.Context, id, projectID string) (store.PrepareAppDispatchResult, error) {
			if s == nil || s.store == nil {
				return store.PrepareAppDispatchResult{}, store.ErrNotFound
			}
			return s.store.PrepareAppDispatch(ctx, id, projectID)
		},
		RevalidateViewer: func(ctx context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
			return revalidateDeferredAppViewer(ctx, s, projectID, ownerAgentID, snap)
		},
		CallAgentControl: func(ctx context.Context, id, route string, payload []byte, timeout time.Duration) (int, []byte, error) {
			return s.callAgentControlJSON(ctx, id, route, payload, timeout)
		},
		IsNotAdvertised: func(err error) bool {
			return errors.Is(err, ErrAgentControlNotAdvertised)
		},
		OnRequestChanged: func(requestID string) {
			if d := s.ArtifactAppDispatcher(); d != nil {
				d.NotifyChanged(requestID)
			}
		},
	})
}
