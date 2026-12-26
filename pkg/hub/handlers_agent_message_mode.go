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
	"net/http"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// retiredMessageModeHintSuffix returns a parenthetical rename hint when mode
// is a retired message mode name, or "" otherwise.
func retiredMessageModeHintSuffix(mode string, templateContext bool) string {
	repl, ok := api.RetiredMessageModeHint(mode)
	if !ok {
		return ""
	}
	if templateContext {
		return fmt.Sprintf(" (%q was renamed to %q; update message_mode in the template's scion-agent.yaml)", mode, repl)
	}
	return fmt.Sprintf(" (%q was renamed to %q)", mode, repl)
}

// ---------------------------------------------------------------------------
// set_message_mode endpoint types (D7, D10)
// ---------------------------------------------------------------------------

// SetMessageModeRequest is the request body for the set_message_mode action.
type SetMessageModeRequest struct {
	Mode    string `json:"mode"`              // Required: "none", "owner", "direct", "tree", "project", "hub"
	Cascade bool   `json:"cascade,omitempty"` // Optional: apply to all descendants
}

// SetMessageModeResponse is the response for the set_message_mode action.
type SetMessageModeResponse struct {
	AgentID  string         `json:"agent_id"`
	Mode     string         `json:"mode"`
	Previous string         `json:"previous_mode"`
	Cascade  *CascadeResult `json:"cascade,omitempty"`
}

// CascadeAgentDetail describes a single agent's mode transition in a cascade operation.
type CascadeAgentDetail struct {
	AgentID     string `json:"agent_id"`
	AgentName   string `json:"agent_name"`
	CurrentMode string `json:"current_mode"`
	NewMode     string `json:"new_mode"`
	Skipped     bool   `json:"skipped,omitempty"`
	SkipReason  string `json:"skip_reason,omitempty"`
}

// CascadeResult describes which descendants were updated (or would be updated) in a cascade operation.
type CascadeResult struct {
	Count           int                  `json:"count"`                       // Number of descendants updated
	AgentIDs        []string             `json:"agent_ids"`                   // IDs of updated descendants
	SkippedCount    int                  `json:"skipped_count,omitempty"`     // Number of descendants skipped
	SkippedAgentIDs []string             `json:"skipped_agent_ids,omitempty"` // IDs of skipped descendants
	Details         []CascadeAgentDetail `json:"details,omitempty"`           // Per-agent transition details (populated for dryRun and cascade)
}

// isAgentUnseal reports whether a non-human caller is attempting to transition
// a quarantined (none-mode) agent to a non-none mode. Fail-closed: only human
// identity types ("user", "dev", "federated_user") may unseal a none-mode
// agent; nil and all other identity types are denied.
func isAgentUnseal(identity Identity, currentMode, requestedMode string) bool {
	if currentMode != store.MessageModeNone || requestedMode == store.MessageModeNone {
		return false
	}
	if identity == nil {
		return true
	}
	switch identity.Type() {
	case "user", "dev", "federated_user":
		return false
	default:
		return true
	}
}

// ---------------------------------------------------------------------------
// Handler
// ---------------------------------------------------------------------------

// handleSetMessageMode handles the set_message_mode action on an agent.
//
// Authorization enforces D7 (amended): human users and full-role agents
// within the same project may change message mode. The following callers
// are denied:
//   - Agents without project:agent:set_message_mode scope (requires full role)
//   - Agents targeting agents in a different project
//   - Agents targeting an agent they are not an ancestor of (a project
//     peer, or the agent itself)
//   - Project admins who are not also project owners or lineage owners
//   - Federated agents
//
// Allowed callers: super-admin, project owner, lineage owner (user in the
// agent's ancestry chain), full-role agent (same project) that is an
// ancestor of the target. A user access
// token of an allowed user needs the agent:set_message_mode selector and a
// boundary that contains the agent's project; the project-admin denial and
// the lineage-owner rule apply to it as to the user's session.
//
// Mode changes are live (D10): the new mode takes effect on the next message
// delivery. Every change emits an audit record. Human owners may perform any
// transition; agent callers may not unseal a none-mode (quarantined) agent
// (direct unseal returns 403, and agent-initiated cascades skip none-mode
// descendants). See docs/messaging-authorization.md for the full API reference.
func (s *Server) handleSetMessageMode(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	// 0. Check for dryRun query parameter.
	dryRun := r.URL.Query().Get("dryRun") == "true"

	// 1. Fetch the target agent.
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// 2. D7 (amended): allow "user", "dev", "federated_user", and
	// "agent" callers with full role. All other identity types denied.
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "Authentication required", nil)
		return
	}
	agentCallerAuthorized := false
	switch identity.Type() {
	case "user", "dev", "federated_user":
		// Allowed identity types — continue to user-specific checks below.
	case "agent":
		// D7 amendment: full-role agents may call set_message_mode.
		agentIdent, ok := identity.(AgentIdentity)
		if !ok {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"invalid agent identity", nil)
			return
		}

		// Verify the agent has the required scope.
		if !agentIdent.HasScope(ScopeAgentSetMessageMode) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"agent lacks project:agent:set_message_mode scope (requires full role)", nil)
			return
		}

		// Project constraint: agent can only set modes within its own project.
		// Answer with 404 instead of 403 to prevent cross-project existence oracle.
		if agentIdent.ProjectID() != agent.ProjectID {
			NotFound(w, "Agent")
			return
		}

		// Lineage constraint: an agent changes the message mode only of
		// its own descendants. Message mode controls who may reach an
		// agent and whether it is quarantined, and the agents in a project
		// belong to different users, so a project peer (or the agent
		// itself) is refused, the same rule as the ancestor relationship
		// that grants agent.set_message_mode to agent principals.
		if !slices.Contains(agent.Ancestry, agentIdent.ID()) || agent.ID == agentIdent.ID() {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"an agent may change the message mode only of agents it started (directly or through its descendants)", nil)
			return
		}

		agentCallerAuthorized = true
	default:
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Only human users or full-role agents can change message mode", nil)
		return
	}

	if !agentCallerAuthorized {
		// 3. D7: DENY project admins (non-owners). A user access token is
		// checked against its holder's membership here, and against its
		// selector and boundary by the authorization in step 4.
		// The generic authz bypass grants project admins full access, but D7
		// restricts set_message_mode to project owners, lineage owners, and
		// super-admins. Project admins who are NOT super-admins must be denied.
		if userIdent, ok := identity.(UserIdentity); ok && !IsUnscopedLocalPlatformAdmin(userIdent) {
			membership, err := s.store.GetProjectMembership(ctx, agent.ProjectID, userIdent.ID())
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				// Fail closed: if we can't verify role, deny rather than skip the check.
				slog.Error("failed to check project membership for set_message_mode",
					"user_id", userIdent.ID(), "project_id", agent.ProjectID, "error", err)
				RuntimeError(w, "Failed to verify project membership")
				return
			}
			// ErrNotFound means the caller has no project membership row at
			// all (a non-member) -- membership stays nil and falls through
			// to the same authorize() call every other caller goes through
			// below, which denies with 403 rather than the 500-class error
			// above. Only an actual lookup failure hits that error path.
			// Also check ancestry before denying admins — a user who is both admin
			// AND lineage owner should be allowed via lineage ownership (LOW-3).
			isLineageOwner := false
			for _, ancestorID := range agent.Ancestry {
				if ancestorID == userIdent.ID() {
					isLineageOwner = true
					break
				}
			}
			if !isLineageOwner && membership != nil && membership.Role == store.ProjectRoleAdmin {
				writeError(w, http.StatusForbidden, ErrCodeForbidden,
					"Project admins cannot change message mode (D7: owner-only operation)", nil)
				return
			}
		}

		// 4. Authorize: agent.set_message_mode permission (CapabilityResource).
		// This checks: lineage owner (ancestry), project owner, super-admin,
		// and for a user access token the agent:set_message_mode selector
		// and the token boundary.
		if !s.authorize(w, r, agentResource(agent), ActionSetMessageMode) {
			return // authorize writes 403
		}
	}

	// 5. Parse request body (after target-level authorization).
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024) // 64KB limit
	var req SetMessageModeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		ValidationError(w, "invalid request body", nil)
		return
	}

	// When dryRun=true, treat as implicit cascade — the purpose of dry-run
	// is to preview cascade effects.
	if dryRun && !req.Cascade {
		req.Cascade = true
	}

	// 6. Validate mode value.
	if !store.IsValidMessageMode(req.Mode) {
		msg := fmt.Sprintf("invalid message mode: must be one of %s%s",
			strings.Join(store.MessageModes(), ", "),
			retiredMessageModeHintSuffix(req.Mode, false))
		ValidationError(w, msg, nil)
		return
	}

	// 6b. Quarantine seal guard (D7): non-human callers cannot unseal a
	// none-mode (quarantined) agent; only a human owner may unseal it.
	// Setting none -> none remains a harmless no-op.
	if isAgentUnseal(identity, agent.MessageMode, req.Mode) {
		slog.Warn("direct unseal denied for none-mode agent",
			"agent_id", agent.ID, "caller_id", identity.ID(), "requested_mode", req.Mode)
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"agents cannot unseal a none-mode (quarantined) agent; only a human owner may unseal it", nil)
		return
	}

	// 7. Message-mode ceiling guard: if the requested mode widens the agent's
	// current mode, apply the monotonic non-escalation check.
	if isModeIncrease(agent.MessageMode, req.Mode) {
		decision := s.AuthorizeMessageModeGrant(ctx, identity, agent.ProjectID, req.Mode)
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				fmt.Sprintf("Cannot grant %s message mode: %s", req.Mode, decision.Reason), nil)
			return
		}
	}

	// 8. Record previous mode.
	previousMode := agent.MessageMode

	// --- Dry-run path: preview cascade effects without applying changes ---
	if dryRun {
		cascadeResult, err := s.cascadeMessageMode(ctx, agent, req.Mode, true)
		if err != nil {
			slog.Error("dry-run cascade message mode failed", "agent_id", agent.ID, "error", err)
			RuntimeError(w, "Failed to preview cascade")
			return
		}
		// Include the root agent in the preview details.
		rootDetail := CascadeAgentDetail{
			AgentID:     agent.ID,
			AgentName:   agentDisplayName(agent),
			CurrentMode: previousMode,
			NewMode:     req.Mode,
		}
		cascadeResult.Details = append([]CascadeAgentDetail{rootDetail}, cascadeResult.Details...)
		// Root is counted only if its mode would actually change.
		if previousMode != req.Mode {
			cascadeResult.Count++
			cascadeResult.AgentIDs = append([]string{agent.ID}, cascadeResult.AgentIDs...)
		}

		resp := SetMessageModeResponse{
			AgentID:  agent.ID,
			Mode:     req.Mode,
			Previous: previousMode,
			Cascade:  cascadeResult,
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// 8. No-op check: same mode, no cascade.
	if previousMode == req.Mode && !req.Cascade {
		writeJSON(w, http.StatusOK, SetMessageModeResponse{
			AgentID:  agent.ID,
			Mode:     req.Mode,
			Previous: previousMode,
		})
		return
	}

	// 9. Update the agent's message mode.
	if previousMode != req.Mode {
		agent.MessageMode = req.Mode
		if err := s.store.UpdateAgent(ctx, agent); err != nil {
			slog.Error("failed to update agent message mode",
				"agent_id", agent.ID, "error", err)
			RuntimeError(w, "Failed to update agent message mode")
			return
		}

		// 10. Audit event for the primary agent.
		s.emitMutationAudit(ctx, &store.MutationAuditRecord{
			MutationType:  "agent_set_message_mode",
			TargetType:    "agent",
			TargetID:      agent.ID,
			BeforeSummary: previousMode,
			AfterSummary:  req.Mode,
		})
	}

	// 11. Cascade (if requested).
	var cascadeResult *CascadeResult
	if req.Cascade {
		cascadeResult, err = s.cascadeMessageMode(ctx, agent, req.Mode, false)
		if err != nil {
			// Primary agent was updated, but cascade failed — log and return partial.
			slog.Error("cascade message mode failed", "agent_id", agent.ID, "error", err)
			// Still return success for the primary agent.
		}
	}

	// 12. Response.
	resp := SetMessageModeResponse{
		AgentID:  agent.ID,
		Mode:     req.Mode,
		Previous: previousMode,
		Cascade:  cascadeResult,
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// Cascade
// ---------------------------------------------------------------------------

// cascadeMessageMode applies a message mode to all descendants of the root agent.
// When dryRun is true, it computes which agents would be affected but does not
// modify any records — this uses the same code path so the preview cannot
// disagree with what a real apply would do.
//
// The quarantine seal guard (D7) skips none-mode descendants when the caller
// is an agent cascading a non-none mode, reporting them explicitly in both live
// and dry-run results. The hub-mode grant guard is applied to each descendant
// that would newly receive hub mode, using the same check as the direct
// mutation path. Dry-run uses the same guards so previews cannot disagree with
// real execution.
//
// Best-effort per agent: a failure to update one descendant does not stop the rest.
func (s *Server) cascadeMessageMode(ctx context.Context, root *store.Agent, mode string, dryRun bool) (*CascadeResult, error) {
	// Resolve the identity of the caller for hub grant checks.
	identity := GetIdentityFromContext(ctx)

	descendants, err := s.store.ListAgents(ctx, store.AgentFilter{
		ProjectID:  root.ProjectID,
		AncestorID: root.ID,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return nil, fmt.Errorf("listing descendants: %w", err)
	}

	result := &CascadeResult{
		AgentIDs: make([]string, 0, len(descendants.Items)),
		Details:  make([]CascadeAgentDetail, 0, len(descendants.Items)),
	}

	for i := range descendants.Items {
		desc := &descendants.Items[i]
		if desc.ID == root.ID {
			continue // root handled separately
		}
		oldMode := desc.MessageMode
		if oldMode == mode {
			continue // already at target mode
		}

		// Quarantine seal guard (D7): non-human callers cannot unseal a
		// none-mode (quarantined) descendant during cascade. Skip it and
		// report it explicitly in both live and dry-run results.
		if isAgentUnseal(identity, oldMode, mode) {
			callerID := ""
			if identity != nil {
				callerID = identity.ID()
			}
			slog.Warn("cascade unseal denied for none-mode descendant",
				"agent_id", desc.ID, "caller_id", callerID, "requested_mode", mode)
			result.SkippedCount++
			result.SkippedAgentIDs = append(result.SkippedAgentIDs, desc.ID)
			result.Details = append(result.Details, CascadeAgentDetail{
				AgentID:     desc.ID,
				AgentName:   agentDisplayName(desc),
				CurrentMode: oldMode,
				NewMode:     oldMode,
				Skipped:     true,
				SkipReason:  "agents cannot unseal a none-mode (quarantined) agent",
			})
			continue
		}

		// Message-mode ceiling guard for each descendant whose mode would increase.
		if isModeIncrease(oldMode, mode) {
			if identity == nil {
				slog.Warn("cascade message mode grant denied: no authenticated identity",
					"agent_id", desc.ID, "requested_mode", mode)
				result.SkippedCount++
				result.SkippedAgentIDs = append(result.SkippedAgentIDs, desc.ID)
				result.Details = append(result.Details, CascadeAgentDetail{
					AgentID:     desc.ID,
					AgentName:   agentDisplayName(desc),
					CurrentMode: oldMode,
					NewMode:     oldMode,
					Skipped:     true,
					SkipReason:  "no authenticated identity",
				})
				continue
			}
			decision := s.AuthorizeMessageModeGrant(ctx, identity, desc.ProjectID, mode)
			if !decision.Allowed {
				slog.Warn("cascade message mode grant denied for descendant",
					"agent_id", desc.ID, "requested_mode", mode, "reason", decision.Reason)
				// Do not silently clamp — skip this descendant and record the denial.
				result.SkippedCount++
				result.SkippedAgentIDs = append(result.SkippedAgentIDs, desc.ID)
				result.Details = append(result.Details, CascadeAgentDetail{
					AgentID:     desc.ID,
					AgentName:   agentDisplayName(desc),
					CurrentMode: oldMode,
					NewMode:     oldMode, // unchanged — grant denied
					Skipped:     true,
					SkipReason:  decision.Reason,
				})
				continue
			}
		}

		if dryRun {
			// Preview only — record what would change without modifying.
			result.Count++
			result.AgentIDs = append(result.AgentIDs, desc.ID)
			result.Details = append(result.Details, CascadeAgentDetail{
				AgentID:     desc.ID,
				AgentName:   agentDisplayName(desc),
				CurrentMode: oldMode,
				NewMode:     mode,
			})
			continue
		}

		// Apply the change.
		desc.MessageMode = mode
		if err := s.store.UpdateAgent(ctx, desc); err != nil {
			slog.Error("cascade message mode update failed",
				"agent_id", desc.ID, "error", err)
			continue // best-effort per agent
		}
		result.Count++
		result.AgentIDs = append(result.AgentIDs, desc.ID)
		result.Details = append(result.Details, CascadeAgentDetail{
			AgentID:     desc.ID,
			AgentName:   agentDisplayName(desc),
			CurrentMode: oldMode,
			NewMode:     mode,
		})

		// Audit each descendant update.
		s.emitMutationAudit(ctx, &store.MutationAuditRecord{
			MutationType:  "agent_set_message_mode_cascade",
			TargetType:    "agent",
			TargetID:      desc.ID,
			BeforeSummary: oldMode,
			AfterSummary:  mode,
		})
	}

	return result, nil
}

// agentDisplayName returns the best available display name for an agent.
// Prefers Name, falls back to Slug, then ID.
func agentDisplayName(a *store.Agent) string {
	if a.Name != "" {
		return a.Name
	}
	if a.Slug != "" {
		return a.Slug
	}
	return a.ID
}
