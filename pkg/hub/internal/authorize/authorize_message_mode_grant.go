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

package authorize

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// MessageModeGrantDecision is the result of AuthorizeMessageModeGrant.
type MessageModeGrantDecision struct {
	Allowed bool
	Reason  string
}

// AuthorizeMessageModeGrant checks whether the authenticated actor may grant
// the resolved message mode to the target agent. This is the shared guard
// called from all effective-mode mutation paths: explicit creation, template
// resolution, parent inheritance, default resolution, existing-agent mode
// changes, and cascades.
//
// Contract:
//   - Canonical mode lattice: none < owner < direct < tree < project < hub.
//   - Invalid resolvedMode or nil actor fails closed.
//   - If human caller ("user", "dev", "federated_user"): retain existing
//     action-specific human authorization. A user access token granting hub
//     mode additionally needs a hub boundary.
//   - If agent caller:
//   - Load caller's current stored record; lookup failure denies the grant.
//   - Require caller's project == target project.
//   - Require resolvedMode <= caller's live stored MessageMode (fail closed
//     on invalid/empty stored mode).
//   - When granting hub mode, additionally require caller's stored role ==
//     full and authenticated ScopeAgentSetMessageMode scope.
//   - Otherwise deny.
//
// This function does NOT check whether the actor has existing action-specific
// authorization (e.g. set_message_mode permission, project ownership, lineage
// ownership). That check must happen before calling this function. This guard
// adds the monotonic non-escalation ceiling on top of existing authorization.
//
// For existing-agent mutations (set_message_mode and cascade), callers check
// IsModeIncrease so no-ops and narrowings are not blocked.
func (s *AuthorizeService) AuthorizeMessageModeGrant(
	ctx context.Context,
	actor principal.Identity,
	targetProjectID string,
	resolvedMode string,
) MessageModeGrantDecision {
	if store.MessageModeRank(resolvedMode) < 0 {
		return MessageModeGrantDecision{
			Allowed: false,
			Reason:  fmt.Sprintf("invalid message mode %q", resolvedMode),
		}
	}

	if principal.IsNilIdentity(actor) {
		return MessageModeGrantDecision{Allowed: false, Reason: "no authenticated identity"}
	}

	switch actor.Type() {
	case "user", "dev", "federated_user":
		if resolvedMode == store.MessageModeHub {
			// A user access token grants hub mode only on a hub boundary: hub
			// mode reaches agents in every project, beyond a project boundary.
			// A boundary that is not the hub, or not known, denies.
			if scoped, ok := actor.(*principal.ScopedUserIdentity); ok {
				if scoped.Boundary().Kind != principal.BoundaryKindHub {
					return MessageModeGrantDecision{Allowed: false, Reason: "a user access token grants hub mode only on a hub boundary"}
				}
			}
		}
		// Human callers retain existing action-specific authorization.
		// If they passed the existing authorization checks (project owner,
		// lineage owner, super-admin), they may grant the mode.
		return MessageModeGrantDecision{Allowed: true, Reason: "human caller authorized"}

	case "agent":
		return s.authorizeAgentModeGrant(ctx, actor, targetProjectID, resolvedMode)

	default:
		return MessageModeGrantDecision{
			Allowed: false,
			Reason:  fmt.Sprintf("identity type %q cannot grant %s mode", actor.Type(), resolvedMode),
		}
	}
}

// authorizeAgentModeGrant implements the agent-caller monotonic message-mode
// ceiling check. An agent caller may only grant a resolvedMode that is less
// than or equal to its own live stored MessageMode within the same project.
// Granting hub mode additionally requires full stored role and the
// project:agent:set_message_mode scope.
func (s *AuthorizeService) authorizeAgentModeGrant(
	ctx context.Context,
	actor principal.Identity,
	targetProjectID string,
	resolvedMode string,
) MessageModeGrantDecision {
	agentIdent, ok := actor.(principal.AgentIdentity)
	if !ok {
		return MessageModeGrantDecision{
			Allowed: false,
			Reason:  "invalid agent identity",
		}
	}

	st := s.store()
	if st == nil {
		return MessageModeGrantDecision{
			Allowed: false,
			Reason:  "failed to load caller agent record",
		}
	}

	// Load the caller's current stored record. Lookup failure denies the grant.
	callerAgent, err := st.GetAgent(ctx, agentIdent.ID())
	if err != nil {
		slog.Warn("AuthorizeMessageModeGrant: failed to load caller agent record",
			"caller_id", agentIdent.ID(), "error", err)
		return MessageModeGrantDecision{
			Allowed: false,
			Reason:  "failed to load caller agent record",
		}
	}

	// Require caller's project == target project.
	if agentIdent.ProjectID() != targetProjectID {
		return MessageModeGrantDecision{
			Allowed: false,
			Reason:  "agent caller is in a different project than the target",
		}
	}

	// Enforce monotonic ceiling: resolvedMode <= callerAgent.MessageMode.
	callerRank := store.MessageModeRank(callerAgent.MessageMode)
	if callerRank < 0 {
		return MessageModeGrantDecision{
			Allowed: false,
			Reason:  fmt.Sprintf("agent caller message mode %q is invalid", callerAgent.MessageMode),
		}
	}
	targetRank := store.MessageModeRank(resolvedMode)
	if targetRank > callerRank {
		return MessageModeGrantDecision{
			Allowed: false,
			Reason: fmt.Sprintf(
				"agent caller message mode is %q, cannot grant higher mode %q",
				callerAgent.MessageMode, resolvedMode),
		}
	}

	// Granting hub mode additionally requires full stored role and
	// project:agent:set_message_mode scope.
	if resolvedMode == store.MessageModeHub {
		callerRole, _ := agentrole.AgentRoleAndScopes(callerAgent)
		if callerRole != agentrole.AgentRoleFull {
			return MessageModeGrantDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("agent caller role is %q, must be %q to grant hub mode", callerRole, agentrole.AgentRoleFull),
			}
		}
		if !agentIdent.HasScope(principal.ScopeAgentSetMessageMode) {
			return MessageModeGrantDecision{
				Allowed: false,
				Reason:  "agent lacks project:agent:set_message_mode scope",
			}
		}
	}

	return MessageModeGrantDecision{Allowed: true, Reason: "agent caller within message mode ceiling"}
}

// IsModeIncrease returns true if changing an agent from currentMode to
// resolvedMode widens its messaging boundary according to the canonical
// lattice (none < owner < direct < tree < project < hub).
// A no-op (same mode) or narrowing is not an increase. An unrecognized
// currentMode or resolvedMode fails closed (returns true).
func IsModeIncrease(currentMode, resolvedMode string) bool {
	targetRank := store.MessageModeRank(resolvedMode)
	if targetRank < 0 {
		return true
	}
	currentRank := store.MessageModeRank(currentMode)
	return targetRank > currentRank
}
