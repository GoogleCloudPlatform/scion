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

var _ artifacts.AppHost = (*artifactAppHost)(nil)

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
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}
	// Only local human principals (session, scoped UAT, dev) may invoke.
	// Refuse visitors, federated users, agents, and brokers.
	switch identity.(type) {
	case *AuthenticatedUser, *ScopedUserIdentity, *DevUser:
	default:
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}

	targetAgent, err := h.server.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
		}
		return artifacts.AppViewerCheckResult{}, err
	}
	if targetAgent.ProjectID != projectID {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}

	// Ordinary viewer-to-owner message authorization with system-plane bypass OFF.
	allowed, _, _ := h.server.authorizeAgentMessage(ctx, identity, targetAgent, false)
	if !allowed {
		return artifacts.AppViewerCheckResult{}, artifacts.ErrAppForbidden
	}

	displayName := targetAgent.Name
	if displayName == "" {
		displayName = targetAgent.Slug
	}
	availability := classifyAppOwnerAvailability(ctx, h.server, targetAgent)
	res := artifacts.AppViewerCheckResult{
		OwnerDisplayName:  displayName,
		OwnerAvailability: availability,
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
	return buildViewerAuthoritySnapshot(GetIdentityFromContext(ctx), projectID)
}

func buildViewerAuthoritySnapshot(identity Identity, projectID string) (artifacts.AppAuthoritySnapshot, error) {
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
		snap.CredentialKind = string(id.CredentialKind())
		snap.RevocableGrantID = id.CredentialID()
		snap.Audience = id.OAuthResource()
		snap.ScopeCeiling = slices.Clone(id.ScopedScopes())
	default:
		return artifacts.AppAuthoritySnapshot{}, artifacts.ErrAppForbidden
	}
	return snap, nil
}

func (h *artifactAppHost) RevalidateDeferredViewer(ctx context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
	return revalidateDeferredAppViewer(ctx, h.server, projectID, ownerAgentID, snap)
}

func revalidateDeferredAppViewer(ctx context.Context, s *Server, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
	if s == nil || s.store == nil || s.authzService == nil {
		return false, nil
	}
	if snap.PrincipalKind != artifacts.PrincipalKindUser || snap.PrincipalID == "" || snap.ProjectID != projectID {
		return false, nil
	}
	now := time.Now().UTC()
	if snap.ExpiresAt != nil && !snap.ExpiresAt.After(now) {
		return false, nil
	}

	user, err := s.store.GetUser(ctx, snap.PrincipalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if user.Status != store.UserStatusActive || !user.IsHumanKind() {
		return false, nil
	}

	baseUser := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "app-deferred")
	var ident Identity = baseUser

	// Explicitly validate snap.CredentialKind and reconstruct scoped UAT
	// identities rather than widening them to an unscoped AuthenticatedUser.
	// Fail closed on unknown credential kinds or missing grant IDs.
	switch snap.CredentialKind {
	case "session", "dev":
		// Unscoped local human session or dev identity.
	case string(CredentialKindUAT):
		if snap.RevocableGrantID == "" {
			return false, nil
		}
		tok, err := s.store.GetUserAccessToken(ctx, snap.RevocableGrantID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if tok == nil || tok.UserID != user.ID || tok.Revoked || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
			return false, nil
		}
		if err := tok.ValidateBoundary(); err != nil {
			return false, nil
		}
		if !slices.Contains(snap.ScopeCeiling, "artifact:read") ||
			!slices.Contains(snap.ScopeCeiling, "artifact_app:invoke") ||
			!slices.Contains(snap.ScopeCeiling, "agent:message") {
			return false, nil
		}
		boundary := TokenBoundary{Kind: BoundaryKind(tok.BoundaryKind), ProjectID: tok.ProjectID}
		if boundary.Kind == BoundaryKindProject && boundary.ProjectID != projectID {
			return false, nil
		}
		ceiling := s.effectiveUATCeiling(tok)
		ident = NewScopedUserIdentityWithBoundary(baseUser, boundary, tok.Scopes, tok.ID, ceiling)
	default:
		return false, nil
	}

	// Re-check artifact.read and artifact.app.invoke under current project policy.
	artRes := Resource{Type: permissions.ResourceArtifact, ParentType: permissions.ResourceProject, ParentID: projectID}
	if !s.authzService.CheckAccess(ctx, ident, artRes, Action(permissions.ActionRead)).Allowed {
		return false, nil
	}
	if !s.authzService.CheckAccess(ctx, ident, artRes, Action(permissions.ActionAppInvoke)).Allowed {
		return false, nil
	}

	targetAgent, err := s.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if targetAgent.ProjectID != projectID {
		return false, nil
	}
	allowed, _, _ := s.authorizeAgentMessage(ctx, ident, targetAgent, false)
	return allowed, nil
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
