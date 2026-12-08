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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// authorizeScheduledEventAccess is the project-level gate the scheduled-event
// and schedule routers run before any row lookup. It fails closed for every
// caller kind. See scheduledEventAccessDecision for the rule.
func (s *Server) authorizeScheduledEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action Action) bool {
	return s.authorizeScheduledEventRow(w, r, projectID, action, nil)
}

// authorizeScheduledEventRow decides action on one scheduled row (nil for
// the project-level gate) and writes the 403 for a denial. Per-ID handlers
// call it with the row they loaded, after their project check and before
// any other work.
func (s *Server) authorizeScheduledEventRow(w http.ResponseWriter, r *http.Request, projectID string, action Action, row *scheduledEventRow) bool {
	return s.authorizeScheduledEventRowOr(w, r, projectID, action, row, nil)
}

// authorizeScheduledEventRowOr is authorizeScheduledEventRow with an
// exception: when the decision denies the request, fallback (if non-nil) is
// consulted before the denial is logged and the 403 written, and the
// request is allowed if it returns true. The decision itself is made once.
func (s *Server) authorizeScheduledEventRowOr(w http.ResponseWriter, r *http.Request, projectID string, action Action, row *scheduledEventRow, fallback func() bool) bool {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return false
	}
	if row != nil && identity.Type() != "agent" {
		// Only an agent caller's decision depends on the row. For every
		// other caller the router gate already decided this action for
		// this request, so it is not decided (or audited) a second time.
		return true
	}
	d := s.scheduledEventAccessDecision(r.Context(), projectID, action, row)
	if d.allowed {
		return true
	}
	if fallback != nil && fallback() {
		return true
	}
	logAuthzDenial(r, identity, scheduledEventResource(projectID), action, d.reason)
	if d.byPolicy {
		writeForbidden(w, "You don't have permission to access scheduled events in this project")
	} else if d.notHeldByAgent {
		writeForbidden(w, "Schedule or scheduled event is not visible to this agent (agent callers can only access schedules and events they hold)")
	} else {
		writeForbidden(w, "")
	}
	return false
}

// scheduledEventAccess is the outcome of scheduledEventAccessDecision.
type scheduledEventAccess struct {
	allowed bool
	// reason is logged for a denial.
	reason string
	// byPolicy is true when the authorization service denied the request,
	// the one user denial authorizeScheduledEventRow explains to the caller.
	byPolicy bool
	// notHeldByAgent is true when an agent caller addressed a row in its
	// project whose authority is held by another principal (or legacy unknown).
	notHeldByAgent bool
}

// scheduledEventRow is the row a scheduled-event decision is about: a
// schedule or a scheduled event, by its current initiator attribution.
type scheduledEventRow struct {
	attribution store.InitiatorAttribution
	// edit marks a PATCH of a schedule definition. Pause and resume share
	// ActionUpdate with it, so agentScheduleEditAllowed keys on this flag.
	edit bool
}

func scheduleRow(sc *store.Schedule) *scheduledEventRow {
	return &scheduledEventRow{attribution: sc.InitiatorAttribution}
}

func scheduleEditRow(sc *store.Schedule) *scheduledEventRow {
	return &scheduledEventRow{attribution: sc.InitiatorAttribution, edit: true}
}

func scheduledEventRowOf(evt *store.ScheduledEvent) *scheduledEventRow {
	return &scheduledEventRow{attribution: evt.InitiatorAttribution}
}

// agentScheduleEditAllowed is the single switch for whether an agent caller
// may PATCH a schedule definition it holds. Agent callers do not edit
// schedule definitions; a user edits them.
const agentScheduleEditAllowed = false

// scheduledEventResource is the resource a scheduled event decision is
// about: scheduled events under projectID.
func scheduledEventResource(projectID string) Resource {
	return Resource{
		Type:       "scheduled_event",
		ParentType: "project",
		ParentID:   projectID,
	}
}

// scheduledEventAccessDecision decides whether the identity in ctx may
// perform action on the scheduled events and schedules of projectID,
// without writing a response. It fails closed. Every router, list filter
// and the health summary decide through it.
//
// A user caller is decided by the authorization service on
// scheduled_event.<action>; row is not consulted.
//
// An agent caller manages only the rows it holds authority for: the row's
// current initiator principal (scheduledInitiator, never CreatedBy) must
// be that agent. A LegacyUnknown row is held by no agent. With row nil
// (the project-level gate the routers run before a lookup) an agent is let
// through: create keeps its own checks, and every other agent request is
// decided again with its row before a row is returned or changed. Agent
// project isolation and read scope are enforced on the request path (see
// handleSchedules and healthSummaryCanReadSchedules).
func (s *Server) scheduledEventAccessDecision(ctx context.Context, projectID string, action Action, row *scheduledEventRow) scheduledEventAccess {
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		return scheduledEventAccess{reason: "no identity"}
	}
	switch identity.Type() {
	case "agent":
		if row == nil || action == ActionCreate {
			return scheduledEventAccess{allowed: true}
		}
		if row.edit && !agentScheduleEditAllowed {
			return scheduledEventAccess{reason: "agent callers do not edit schedule definitions"}
		}
		if !s.agentHoldsScheduledRow(identity, row.attribution) {
			return scheduledEventAccess{
				reason:         "agent does not hold authority for this scheduled row",
				notHeldByAgent: true,
			}
		}
		return scheduledEventAccess{allowed: true}

	case "user", "dev", "federated_user":
		userIdent, ok := identity.(UserIdentity)
		if !ok {
			return scheduledEventAccess{reason: "invalid user identity"}
		}
		if s.authzService == nil {
			return scheduledEventAccess{reason: "authorization service is uninitialized"}
		}
		// Pass the canonical permission ID so the kernel evaluates
		// scheduled_event permissions through system-scoped role bindings.
		permissionID := "scheduled_event." + string(action)
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   scheduledEventResource(projectID),
			Action:     action,
			Permission: permissionID,
		})
		if !decision.Allowed {
			return scheduledEventAccess{reason: decision.Reason, byPolicy: true}
		}
		return scheduledEventAccess{allowed: true}

	default:
		return scheduledEventAccess{reason: "identity type may not access scheduled events"}
	}
}

// agentHoldsScheduledRow reports whether agent is the current initiator
// principal of a scheduled row. A LegacyUnknown row is held by no agent.
func (s *Server) agentHoldsScheduledRow(agent Identity, attr store.InitiatorAttribution) bool {
	initiator := s.scheduledInitiator(attr)
	return !initiator.LegacyUnknown &&
		initiator.PrincipalKind == "agent" &&
		initiator.PrincipalID != "" &&
		initiator.PrincipalID == agent.ID()
}

// isAgentCaller reports whether the identity in ctx is an agent.
func isAgentCaller(ctx context.Context) bool {
	id := GetIdentityFromContext(ctx)
	return id != nil && id.Type() == "agent"
}

// agentListFilter returns the agent ID an agent caller's list is narrowed
// to in the store, so its pages fill with the rows it holds ("" for any
// other caller). ok is false for an agent caller with an empty ID, which
// holds no rows: its list is empty and the store is not read.
func agentListFilter(ctx context.Context) (agentID string, ok bool) {
	if !isAgentCaller(ctx) {
		return "", true
	}
	agentID = GetIdentityFromContext(ctx).ID()
	return agentID, agentID != ""
}
