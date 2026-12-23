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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const (
	// mutationTypeArtifactOwnershipTransfer is the mutation audit event type
	// emitted when a steward transfers artifact ownership to another agent.
	mutationTypeArtifactOwnershipTransfer = "artifact.ownership_transfer"

	// transferTargetsLimit caps the agents returned by TransferTargets.
	transferTargetsLimit = 200
)

var (
	_ artifacts.OwnershipTransfer = (*artifactHost)(nil)
	_ artifacts.TransferAuditor   = (*artifactHost)(nil)
)

// SessionCredentialAllowed implements artifacts.OwnershipTransfer: true only
// for interactive sessions and dev credentials (UATs are refused).
func (h *artifactHost) SessionCredentialAllowed(ctx context.Context) bool {
	return sessionCredentialAllowed(ctx)
}

// OwnerLive implements artifacts.OwnershipTransfer: reports whether agent
// ownerAgentID exists and is not soft-deleted. Any lookup failure answers
// (true, err) so callers fail strict (treat as live).
func (h *artifactHost) OwnerLive(ctx context.Context, ownerAgentID string) (bool, error) {
	if h.server == nil || h.server.store == nil {
		return true, errors.New("artifacts: owner liveness: store not available")
	}
	if _, err := uuid.Parse(ownerAgentID); err != nil {
		return false, nil
	}
	agent, err := h.server.store.GetAgent(ctx, ownerAgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return true, err
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		return false, nil
	}
	return true, nil
}

// ControlsAgent implements artifacts.OwnershipTransfer: reports whether the
// caller of ctx controls agentID (issuerControlsAgent on a live row). False
// on any lookup failure.
func (h *artifactHost) ControlsAgent(ctx context.Context, agentID string) bool {
	if h.server == nil || h.server.store == nil || agentID == "" {
		return false
	}
	userID := artifactCallerUserID(ctx)
	if userID == "" {
		return false
	}
	agent, err := h.server.store.GetAgent(ctx, agentID)
	if err != nil || agent == nil || !agent.DeletedAt.IsZero() {
		return false
	}
	return issuerControlsAgent(agent, userID)
}

// artifactCallerAgentID returns the id of the calling token-backed agent
// served by the artifact service, or "" for any other caller.
func artifactCallerAgentID(ctx context.Context) string {
	id, ok := GetIdentityFromContext(ctx).(*agentIdentityWrapper)
	if !ok || !artifactsServeAgent(id) {
		return ""
	}
	return id.ID()
}

// isDirectDelegationChild reports whether agent is a direct delegation child
// of callerAgentID: created directly by callerAgentID (immutable CreatedBy)
// and holding an active delegation edge whose delegator is callerAgentID.
//
// Grandchildren and deeper descendants are refused (direct children only,
// ptone/scion#12576): this keeps agent-initiated ownership transfer aligned
// with direct-child creator authority (ptone/scion#9867), preserves
// intermediate coordinators' ownership boundaries, and avoids transitive
// graph walks during transfer eligibility checks.
func (h *artifactHost) isDirectDelegationChild(ctx context.Context, callerAgentID string, agent *store.Agent) (bool, error) {
	if callerAgentID == "" || agent == nil || agent.ID == "" || agent.ID == callerAgentID {
		return false, nil
	}
	if agent.CreatedBy == "" || agent.CreatedBy != callerAgentID {
		return false, nil
	}
	edges, err := h.server.store.GetDelegationEdgesForDelegate(ctx, store.DelegationPrincipalAgent, agent.ID)
	if err != nil {
		return false, err
	}
	for _, e := range edges {
		if e != nil && e.Active && e.DelegatorType == store.DelegationPrincipalAgent && e.DelegatorID == callerAgentID {
			return true, nil
		}
	}
	return false, nil
}

// eligibleTransferTargetCommon evaluates the caller-independent target-agent
// eligibility checks shared by user and agent transfers (design §4.3):
//   - not being deleted and no reincarnation in flight
//   - good standing (agentStanding == nil)
//   - non-empty DelegatingUser(agent.ID) (becomes new sponsor_ref)
func (h *artifactHost) eligibleTransferTargetCommon(ctx context.Context, agent *store.Agent) (sponsor string, ok bool, reason string, err error) {
	if agent.DeletionState != store.DeletionStateNone || reincarnationInFlight(agent) {
		return "", false, artifacts.TargetReasonStanding, nil
	}
	if stErr := h.server.agentStanding(ctx, agent.ID); stErr != nil {
		if errors.Is(stErr, authz.ErrAgentNotInStanding) {
			return "", false, artifacts.TargetReasonStanding, nil
		}
		return "", false, "", stErr
	}
	sponsor, err = h.DelegatingUser(ctx, agent.ID)
	if err != nil {
		return "", false, "", err
	}
	if sponsor == "" {
		return "", false, artifacts.TargetReasonNoRoot, nil
	}
	return sponsor, true, "", nil
}

// eligibleTransferTarget evaluates the shared target-agent eligibility
// predicate for user callers in both TransferTarget and TransferTargets
// (design §4.3):
//  1. live row (exists, DeletedAt.IsZero())
//  2. same project (agent.ProjectID == homeScope)
//  3. caller controls agent (issuerControlsAgent)
//  4. good standing (agentStanding == nil), not being deleted, and no reincarnation in flight
//  5. non-empty DelegatingUser(agent.ID) (becomes new sponsor_ref)
func (h *artifactHost) eligibleTransferTarget(ctx context.Context, userID, homeScope string, agent *store.Agent) (sponsor string, ok bool, reason string, err error) {
	if agent == nil || !agent.DeletedAt.IsZero() {
		return "", false, artifacts.TargetReasonNotFound, nil
	}
	if agent.ProjectID != homeScope {
		return "", false, artifacts.TargetReasonOtherProject, nil
	}
	if !issuerControlsAgent(agent, userID) {
		return "", false, artifacts.TargetReasonNotControlled, nil
	}
	return h.eligibleTransferTargetCommon(ctx, agent)
}

// eligibleTransferTargetForAgent evaluates target-agent eligibility when the
// caller is the artifact's owning agent (ptone/scion#12576):
//  1. live row (exists, DeletedAt.IsZero())
//  2. same project (agent.ProjectID == homeScope)
//  3. direct delegation child of callerAgentID (CreatedBy + active delegation edge)
//  4. good standing, not being deleted, no reincarnation in flight, and
//     non-empty DelegatingUser(agent.ID) for the new sponsor_ref
func (h *artifactHost) eligibleTransferTargetForAgent(ctx context.Context, callerAgentID, homeScope string, agent *store.Agent) (sponsor string, ok bool, reason string, err error) {
	if agent == nil || !agent.DeletedAt.IsZero() {
		return "", false, artifacts.TargetReasonNotFound, nil
	}
	if agent.ProjectID != homeScope {
		return "", false, artifacts.TargetReasonOtherProject, nil
	}
	directChild, err := h.isDirectDelegationChild(ctx, callerAgentID, agent)
	if err != nil {
		return "", false, "", err
	}
	if !directChild {
		return "", false, artifacts.TargetReasonNotControlled, nil
	}
	return h.eligibleTransferTargetCommon(ctx, agent)
}

// TransferTarget implements artifacts.OwnershipTransfer.
func (h *artifactHost) TransferTarget(ctx context.Context, agentID, homeScope string) (sponsor string, ok bool, reason string, err error) {
	if h.server == nil || h.server.store == nil || h.server.authzService == nil {
		return "", false, "", errors.New("artifacts: transfer target: hub services unavailable")
	}
	userID := artifactCallerUserID(ctx)
	callerAgentID := ""
	if userID == "" {
		callerAgentID = artifactCallerAgentID(ctx)
		if callerAgentID == "" {
			return "", false, artifacts.TargetReasonNotControlled, nil
		}
	}
	if _, err := uuid.Parse(agentID); err != nil {
		return "", false, artifacts.TargetReasonNotFound, nil
	}
	agent, err := h.server.store.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", false, artifacts.TargetReasonNotFound, nil
		}
		return "", false, "", err
	}
	if callerAgentID != "" {
		return h.eligibleTransferTargetForAgent(ctx, callerAgentID, homeScope, agent)
	}
	return h.eligibleTransferTarget(ctx, userID, homeScope, agent)
}

// TransferTargets implements artifacts.OwnershipTransfer: lists agents in
// homeScope that TransferTarget would admit, capped at transferTargetsLimit.
func (h *artifactHost) TransferTargets(ctx context.Context, homeScope string) ([]artifacts.TransferCandidate, bool, error) {
	if h.server == nil || h.server.store == nil || h.server.authzService == nil {
		return nil, false, errors.New("artifacts: transfer targets: hub services unavailable")
	}
	userID := artifactCallerUserID(ctx)
	callerAgentID := ""
	if userID == "" {
		callerAgentID = artifactCallerAgentID(ctx)
	}
	if (userID == "" && callerAgentID == "") || homeScope == "" {
		return []artifacts.TransferCandidate{}, false, nil
	}
	out := make([]artifacts.TransferCandidate, 0)
	cursor := ""
	truncated := false
	for {
		res, err := h.server.store.ListAgents(ctx, store.AgentFilter{ProjectID: homeScope}, store.ListOptions{
			Limit:          200,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, false, err
		}
		for i := range res.Items {
			agent := &res.Items[i]
			var (
				ok  bool
				err error
			)
			if callerAgentID != "" {
				_, ok, _, err = h.eligibleTransferTargetForAgent(ctx, callerAgentID, homeScope, agent)
			} else {
				_, ok, _, err = h.eligibleTransferTarget(ctx, userID, homeScope, agent)
			}
			if err != nil {
				return nil, false, err
			}
			if !ok {
				continue
			}
			if len(out) >= transferTargetsLimit {
				truncated = true
				return out, truncated, nil
			}
			out = append(out, artifacts.TransferCandidate{
				ID:    agent.ID,
				Slug:  agent.Slug,
				Name:  agent.Name,
				Phase: store.EffectiveRestingPhase(agent),
			})
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return out, truncated, nil
}

// RecordTransfer implements artifacts.TransferAuditor: best-effort mirror of
// a committed ownership transfer to the hub mutation audit log.
func (h *artifactHost) RecordTransfer(ctx context.Context, artifactID, fromOwner, toOwner, authority string) {
	if h.server == nil {
		return
	}
	beforeSummary, _ := json.Marshal(map[string]any{"owner": fromOwner})
	afterFields := map[string]any{"owner": toOwner, "authority": authority}
	if authority == artifacts.AuthorityOwner {
		if callerAgentID := artifactCallerAgentID(ctx); callerAgentID != "" {
			afterFields["initiating_agent"] = artifacts.PrincipalRef(artifacts.PrincipalKindAgent, callerAgentID)
		}
	}
	afterSummary, _ := json.Marshal(afterFields)
	rec := &store.MutationAuditRecord{
		MutationType:  mutationTypeArtifactOwnershipTransfer,
		TargetType:    "artifact",
		TargetID:      artifactID,
		BeforeSummary: string(beforeSummary),
		AfterSummary:  string(afterSummary),
	}
	if authority == artifacts.AuthorityAncestorSuccession {
		rec.ActorPrincipalKind = artifacts.ActorKindSystem
		rec.ActorPrincipalID = authority
	}
	h.server.emitMutationAudit(ctx, rec)
}

// notifyArtifactTransfer delivers best-effort system notices after a committed
// ownership transfer: always to the new owner agent, and to the former owner
// agent when it was live and did not initiate the transfer itself. Uses
// SystemCategoryArtifactOwnershipTransferred (event type
// artifact.ownership-transferred) with the same delivery policy as review
// notices: auto-wakes only system-suspended agents, never wakes user-suspended
// agents, and withholds from held agents.
func (s *Server) notifyArtifactTransfer(ctx context.Context, n artifacts.TransferNotice) artifacts.TransferNoticeResult {
	var res artifacts.TransferNoticeResult
	if s == nil || s.store == nil {
		return res
	}
	fromSlug := s.agentSlugOrID(ctx, n.FromAgentID)
	toSlug := s.agentSlugOrID(ctx, n.ToAgentID)

	var newOwnerText string
	if n.ActorAgentID != "" {
		actorSlug := s.agentSlugOrID(ctx, n.ActorAgentID)
		newOwnerText = fmt.Sprintf("You now own artifact %q (%s), transferred by agent %s; publish new versions with `scion artifact publish`.",
			n.Title, artifacts.FormatRef(n.ArtifactID, 0), actorSlug)
	} else {
		actorLabel := s.transferActorLabel(ctx, n.ActorUserID)
		newOwnerText = fmt.Sprintf("You now own artifact %q (%s), transferred by %s from agent %s; publish new versions with `scion artifact publish`.",
			n.Title, artifacts.FormatRef(n.ArtifactID, 0), actorLabel, fromSlug)
	}
	res.NewOwner = s.deliverTransferNoticeToAgent(ctx, n.ArtifactID, n.ToAgentID, newOwnerText)

	if n.FormerOwnerLive && n.ActorAgentID != n.FromAgentID {
		actorLabel := s.transferActorLabel(ctx, n.ActorUserID)
		formerOwnerText := fmt.Sprintf("Ownership of %q was transferred to agent %s by %s; you can no longer publish versions of it.",
			n.Title, toSlug, actorLabel)
		res.FormerOwner = s.deliverTransferNoticeToAgent(ctx, n.ArtifactID, n.FromAgentID, formerOwnerText)
	}
	return res
}

func (s *Server) transferActorLabel(ctx context.Context, userID string) string {
	if userID != "" {
		if u, err := s.store.GetUser(ctx, userID); err == nil && u != nil {
			if label := cleanNotificationText(u.DisplayName, reviewerLabelMaxRunes); label != "" {
				return label
			}
		}
	}
	return "a steward"
}

func (s *Server) agentSlugOrID(ctx context.Context, agentID string) string {
	if agentID == "" {
		return ""
	}
	if a, err := s.store.GetAgent(ctx, agentID); err == nil && a != nil && a.Slug != "" {
		return a.Slug
	}
	return agentID
}

func (s *Server) deliverTransferNoticeToAgent(ctx context.Context, artifactID, agentID, text string) (delivered bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("artifacts: transfer notice panicked",
				"artifact_id", artifactID, "agent_id", agentID, "panic_type", fmt.Sprintf("%T", r))
			delivered = false
		}
	}()
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil || agent == nil || !agent.DeletedAt.IsZero() || reincarnationInFlight(agent) {
		return false
	}
	if heldNoticeWithheld(ctx, s.store, s.recordLog(), agent, heldNoticeArtifactTransfer) {
		return false
	}
	// System-suspended: auto-wake in the background and deliver once woken.
	if s.canAutoWakeActionAsker(ctx, agent) {
		return s.queueAutoWake(agent, s.artifactTransferAutoWakeItem(artifactID, agentID, text))
	}
	// User-suspended: never wake.
	if state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended {
		return false
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), artifactReviewNoticeTimeout)
	defer cancel()
	if _, storeMsg, err := s.dispatchTransferNotice(dctx, agent, text, nil, false); err != nil {
		var idleErr *errAgentIdleSuspending
		if errors.As(err, &idleErr) {
			target := idleErr.agent
			if target == nil {
				target = agent
			}
			if s.canAutoWakeActionAsker(ctx, target) && s.queueAutoWake(target, s.artifactTransferAutoWakeItemWithMessage(artifactID, target.ID, text, storeMsg)) {
				return true
			}
		}
		if storeMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, storeMsg.ID, err.Error())
			fcancel()
		}
		slog.WarnContext(ctx, "artifacts: transfer notice not delivered",
			"artifact_id", artifactID, "agent_id", agentID, "error", err)
		return false
	}
	return true
}

func (s *Server) artifactTransferAutoWakeItem(artifactID, agentID, text string) autoWakeItem {
	return s.artifactTransferAutoWakeItemWithMessage(artifactID, agentID, text, nil)
}

func (s *Server) artifactTransferAutoWakeItemWithMessage(artifactID, agentID, text string, existingMsg *store.Message) autoWakeItem {
	return autoWakeItem{
		deliver: func(ctx context.Context, woken *store.Agent, stillInitializing bool) {
			dctx, cancel := context.WithTimeout(ctx, chatWakeDeliveryBudget)
			defer cancel()
			if _, storeMsg, err := s.dispatchTransferNotice(dctx, woken, text, existingMsg, stillInitializing); err != nil {
				if storeMsg != nil {
					fctx, fcancel := finalizationContext(ctx)
					_ = s.markFailed(fctx, storeMsg.ID, err.Error())
					fcancel()
				}
				slog.WarnContext(dctx, "artifacts: failed to deliver transfer notice after auto-wake",
					"artifact_id", artifactID, "agent_id", woken.ID, "error", err)
			}
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			if existingMsg != nil {
				fctx, fcancel := finalizationContext(ctx)
				_ = s.markFailed(fctx, existingMsg.ID, dmErr.Message)
				fcancel()
			}
			slog.WarnContext(ctx, "artifacts: auto-wake failed for transfer notice",
				"artifact_id", artifactID, "agent_id", agentID, "code", dmErr.Code, "error", dmErr.Message)
		},
	}
}

func (s *Server) dispatchTransferNotice(ctx context.Context, agent *store.Agent, text string, existingMsg *store.Message, stillInitializing bool) (bool, *store.Message, error) {
	if agent == nil || !agent.DeletedAt.IsZero() || reincarnationInFlight(agent) {
		return false, existingMsg, fmt.Errorf("agent unavailable")
	}
	if heldNoticeWithheld(ctx, s.store, s.recordLog(), agent, heldNoticeArtifactTransfer) {
		if existingMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, existingMsg.ID, holdFailReasonSenderUnauthorized)
			fcancel()
		}
		return false, existingMsg, nil
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return false, existingMsg, fmt.Errorf("no dispatcher available")
	}
	msg := newArtifactTransferNoticeStructuredMessage(agent, text, existingMsg)
	storeMsg := existingMsg
	if storeMsg == nil {
		var persistErr error
		storeMsg, persistErr = s.persistArtifactNoticeMessage(ctx, agent, text, msg)
		if persistErr != nil {
			return false, nil, persistErr
		}
	}
	msg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
		MessageID:     storeMsg.ID,
		Msg:           msg,
		CreatedAt:     storeMsg.CreatedAt,
		FirstDelivery: isFirstDeliveryForAgent(ctx, s.store, agent, storeMsg.ID),
	})
	dctx := withDispatchMessageID(ctx, storeMsg.ID)
	if stillInitializing {
		held, holdErr := s.holdMessageAwaitingReady(dctx, agent, storeMsg.ID, storeMsg)
		if holdErr != nil {
			return false, storeMsg, holdErr
		}
		if held {
			return true, storeMsg, nil
		}
	}
	held, err := s.holdOrDispatch(dctx, agent, storeMsg.ID, storeMsg, func() error {
		return dispatchWithBrokerRetry(dctx, s.deliveryMarker(), s.recordLog(), dispatcher, agent, text, false, msg)
	})
	return held, storeMsg, err
}
