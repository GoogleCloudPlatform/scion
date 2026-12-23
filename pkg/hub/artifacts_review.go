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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactmentions"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Review notices (ptone/scion#3229, design §8.2, ptone/scion#8946). When a
// review version of an artifact is finalized, the hub tells the artifact's
// owning agent with a system message (category artifact-review) that names
// the version and how to fetch it. The notice is the hub's own message: it
// is sent as "system", never as the reviewer, and it carries the reference
// in its body only (not in the artifacts metadata key, which is admitted
// only under a sender's credential). Whether the owner may read the version
// is decided when it runs the command, as for every reference. A user owner
// gets an in-app notification instead, for a review by an authorized
// reviewer other than the owner (notifyArtifactReviewSummary); the artifact
// page shows the review-on-latest state as well.
//
// Suspension handling (ptone/scion#8946):
//   - System-suspended (idle/stalled under lifecycle.idle_suspend): auto-wakes
//     in the background via the shared auto-wake queue (canAutoWakeActionAsker
//     + queueAutoWake) and delivers the review notice once ready.
//   - User-suspended: offerArtifactReviewWake offers a 409 wake confirmation
//     using the exact chat wake-offer payload when the caller may wake the
//     agent (suspendedPrimaryWakeable). On finalize with Wake=true, the hub
//     checks agentLifecycleAllowed and resumes via wakeAgentForDM; a refused
//     or failed wake never discards the already-saved review.

// artifactReviewNoticeTimeout bounds the background delivery of one notice.
const artifactReviewNoticeTimeout = 30 * time.Second

// errOwnerAgentDeleted marks that deliverArtifactReviewNotice found the owning
// agent deleted (purged or soft-deleted) and routed the notice to the steward.
var errOwnerAgentDeleted = errors.New("owner agent deleted")

// ownerAgentDeleted reports whether agentID is confirmed deleted (hard-deleted
// via ErrNotFound or soft-deleted via DeletedAt). Transient store errors return
// false (fail closed).
func (s *Server) ownerAgentDeleted(ctx context.Context, agentID string) bool {
	if s == nil || s.store == nil || agentID == "" {
		return false
	}
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		return errors.Is(err, store.ErrNotFound)
	}
	return agent == nil || !agent.DeletedAt.IsZero()
}

// offerArtifactReviewWake implements the pre-finalize wake-offer check for
// reviews of user-suspended agents. It returns nil for non-agent owners,
// running agents, system-suspended agents (which auto-wake without prompting),
// and callers without lifecycle permission on the owner.
func (s *Server) offerArtifactReviewWake(ctx context.Context, a *artifacts.Artifact) *artifacts.ReviewWakeOffer {
	if a == nil || a.OwnerKind != artifacts.PrincipalKindAgent || a.OwnerRef == "" {
		return nil
	}
	user := GetUserIdentityFromContext(ctx)
	if isNilIdentity(user) {
		return nil
	}
	agent, err := s.store.GetAgent(ctx, a.OwnerRef)
	if err != nil || agent == nil {
		return nil
	}
	if s.canAutoWakeActionAsker(ctx, agent) {
		return nil
	}
	if !s.suspendedPrimaryWakeable(ctx, user, agent) {
		return nil
	}
	return &artifacts.ReviewWakeOffer{
		AgentID:   agent.ID,
		AgentSlug: agent.Slug,
		Phase:     agent.Phase,
	}
}

// notifyArtifactReview is the artifact service's review notifier. For a
// user owner it stores the review summary notification. For an agent owner
// it delegates to notifyArtifactReviewWithDelivery.
func (s *Server) notifyArtifactReview(ctx context.Context, n artifacts.ReviewNotice) {
	_ = s.notifyArtifactReviewWithDelivery(ctx, nil, n)
}

// canReadArtifactOwnerAgent reports whether the caller holds ActionRead on
// agent (or authz is unset). Both reviewDelivery.status and
// reviewDelivery.agentSlug are gated on this check so a cross-project review
// grantee who cannot read the owning agent learns neither its slug nor its
// suspension state via reviewDelivery.
func (s *Server) canReadArtifactOwnerAgent(ctx context.Context, agent *store.Agent) bool {
	if agent == nil {
		return false
	}
	if s.authzService == nil {
		return true
	}
	caller := GetIdentityFromContext(ctx)
	if isNilIdentity(caller) {
		return false
	}
	return s.authzService.CheckAccess(ctx, caller, agentResource(agent), ActionRead).Allowed
}

// notifyArtifactReviewWithDelivery handles post-finalize review notification
// and returns optional delivery/wake metadata when the owning agent was
// suspended. For running agents, user owners, and callers without ActionRead
// on the owning agent it returns nil.
//
// Authorization invariants (ptone/scion#8946):
//   - System-suspended (idle/stalled under lifecycle.idle_suspend): auto-wake
//     needs no lifecycle permission because the hub suspended the agent
//     (same rule as chat and Decisions #8517).
//   - User-suspended without Wake=true: never wakes the agent.
//   - User-suspended with Wake=true: requires agentLifecycleAllowed(ctx,
//     caller, agent), the exact same check as chat. A refused or failed wake
//     never discards the already-committed review.
func (s *Server) notifyArtifactReviewWithDelivery(ctx context.Context, w http.ResponseWriter, n artifacts.ReviewNotice) *artifacts.ReviewDeliveryInfo {
	isSelfReview := n.ReviewerKind == n.OwnerKind && n.ReviewerRef == n.OwnerRef
	var delivery *artifacts.ReviewDeliveryInfo
	var ownerNotified bool
	var skipPrincipals []artifactmentions.Principal
	if !isSelfReview {
		delivery, ownerNotified, skipPrincipals = notifyArtifactReviewOwner(ctx, s, w, n)
	}
	if !n.SuppressMentionNotifications && s.experimentEnabled(experiments.ArtifactsReviewMentions) && n.BaseSeq > 0 {
		dispatchArtifactReviewMentions(ctx, s, n, ownerNotified, skipPrincipals)
	}
	return delivery
}

func notifyArtifactReviewOwner(ctx context.Context, s *Server, w http.ResponseWriter, n artifacts.ReviewNotice) (*artifacts.ReviewDeliveryInfo, bool, []artifactmentions.Principal) {
	if n.OwnerKind == artifacts.PrincipalKindUser {
		s.notifyArtifactReviewSummary(ctx, n)
		return nil, n.SubmitAuthorized, nil
	}
	if n.OwnerKind != artifacts.PrincipalKindAgent || n.OwnerRef == "" {
		return nil, false, nil
	}
	stewardSkip := func(stewardID string) []artifactmentions.Principal {
		if stewardID != "" {
			return []artifactmentions.Principal{{Kind: artifacts.PrincipalKindUser, Ref: stewardID}}
		}
		return nil
	}
	agent, err := s.store.GetAgent(ctx, n.OwnerRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, stewardSkip(s.notifyArtifactReviewSteward(ctx, n))
		}
		slog.WarnContext(ctx, "artifacts: review notice owner lookup failed",
			"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", n.OwnerRef, "error", err)
		return nil, false, nil
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		return nil, false, stewardSkip(s.notifyArtifactReviewSteward(ctx, n))
	}
	if reincarnationInFlight(agent) {
		return nil, false, nil
	}
	// A held owner gets no notice (ptone/scion#7145); the drop is logged
	// on the message record log.
	if heldNoticeWithheld(ctx, s.store, s.recordLog(), agent, heldNoticeArtifactReview) {
		return nil, false, nil
	}

	canRead := s.canReadArtifactOwnerAgent(ctx, agent)
	deliveryInfo := func(status, message string) *artifacts.ReviewDeliveryInfo {
		if !canRead {
			return nil
		}
		return &artifacts.ReviewDeliveryInfo{
			Status:    status,
			AgentID:   agent.ID,
			AgentSlug: agent.Slug,
			Message:   message,
		}
	}

	// System-suspended (idle/stalled) or idle-suspending: auto-wake in the
	// background using the same helper and queue as Decisions (#8517).
	if s.canAutoWakeActionAsker(ctx, agent) {
		if s.queueAutoWake(agent, s.artifactReviewAutoWakeItem(n)) {
			return deliveryInfo(artifacts.ReviewDeliveryAutoWaking, ""), true, nil
		}
		return deliveryInfo(artifacts.ReviewDeliveryWakeFailed, "hub is shutting down; could not wake agent"), false, nil
	}

	// User-suspended (or suspended while lifecycle.idle_suspend is off):
	// never auto-wake. Honor explicit Wake=true only when authorized; a
	// refused or failed wake leaves the saved review intact and reports why.
	if state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended {
		if !n.Wake {
			return deliveryInfo(artifacts.ReviewDeliverySuspended, ""), false, nil
		}
		caller := GetIdentityFromContext(ctx)
		if isNilIdentity(caller) || !s.agentLifecycleAllowed(ctx, caller, agent) {
			return deliveryInfo(artifacts.ReviewDeliveryWakeRefused, "You do not have permission to wake this agent"), false, nil
		}
		if s.agentHeldOrUnknown(ctx, agent.ID) {
			return deliveryInfo(artifacts.ReviewDeliveryWakeRefused, "Agent is held and cannot be woken"), false, nil
		}
		if w != nil {
			extendWriteDeadlineForWake(w, 1)
		}
		wakeCtx, cancelWake := context.WithTimeout(context.WithoutCancel(ctx), chatWakeResumeBudget)
		defer cancelWake()
		endWakeDelivery := s.beginWakeDelivery(agent.ID)
		defer endWakeDelivery()
		wakeRes, wakeErr := s.wakeAgentForDMAuthorized(wakeCtx, agent, s.explicitWakeAuthorize(wakeCtx, caller))
		if wakeErr != nil {
			sctx, cancelSteward := context.WithTimeout(context.WithoutCancel(ctx), artifactReviewNoticeTimeout)
			defer cancelSteward()
			if s.ownerAgentDeleted(sctx, n.OwnerRef) {
				s.notifyArtifactReviewSteward(sctx, n)
			}
			status := artifacts.ReviewDeliveryWakeFailed
			if isWakeRefusal(wakeErr) {
				status = artifacts.ReviewDeliveryWakeRefused
			}
			slog.WarnContext(ctx, "artifacts: wake for review failed",
				"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", agent.ID, "code", wakeErr.Code, "error", wakeErr.Message)
			return deliveryInfo(status, wakeErr.Message), false, nil
		}
		if wakeRes != nil && wakeRes.Outcome == WakeDeferred {
			if agent.StartClaimKind == store.StartClaimStop {
				return deliveryInfo(artifacts.ReviewDeliveryWakeFailed, s.deferredReason(agent)), false, nil
			}
			target := *agent
			endDeferredWake := s.beginWakeDelivery(target.ID)
			if !s.autoWakeWork.goTracked(func(bgCtx context.Context) {
				defer endDeferredWake()
				// A notice is best effort: a panic while waiting or sending it
				// must not take the hub down.
				defer func() {
					if r := recover(); r != nil {
						slog.Error("artifacts: panic delivering review notice after deferred wake",
							"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", target.ID, "panic_type", fmt.Sprintf("%T", r))
					}
				}()
				waitCtx, cancelWait := context.WithTimeout(bgCtx, chatWakeResumeBudget)
				defer cancelWait()
				stillInit, err := s.awaitStartInProgress(waitCtx, &target)
				if err != nil {
					if s.ownerAgentDeleted(bgCtx, n.OwnerRef) {
						s.notifyArtifactReviewSteward(bgCtx, n)
						return
					}
					slog.WarnContext(bgCtx, "artifacts: deferred wake did not become ready for review notice",
						"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", target.ID, "error", err)
					return
				}
				dctx, cancelDispatch := context.WithTimeout(bgCtx, artifactReviewNoticeTimeout)
				defer cancelDispatch()
				if _, _, err := s.deliverArtifactReviewNotice(dctx, n, nil, stillInit); err != nil && !errors.Is(err, errOwnerAgentDeleted) {
					slog.WarnContext(dctx, "artifacts: failed to deliver review notice after deferred wake",
						"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", target.ID, "error", err)
				}
			}) {
				endDeferredWake()
				return deliveryInfo(artifacts.ReviewDeliveryWakeFailed, "hub is shutting down; could not deliver review after wake"), false, nil
			}
			return deliveryInfo(artifacts.ReviewDeliveryWaking, ""), true, nil
		}
		dctx, cancelDispatch := context.WithTimeout(context.WithoutCancel(ctx), artifactReviewNoticeTimeout)
		defer cancelDispatch()
		stillInit := wakeRes != nil && wakeRes.StillInitializing
		held, _, err := s.deliverArtifactReviewNotice(dctx, n, nil, stillInit)
		if err != nil {
			if errors.Is(err, errOwnerAgentDeleted) {
				return nil, false, nil
			}
			slog.WarnContext(ctx, "artifacts: review notice not delivered after wake",
				"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", agent.ID, "error", err)
			return deliveryInfo(artifacts.ReviewDeliveryWakeFailed, "agent was woken, but the review notice could not be delivered"), false, nil
		}
		if held {
			return deliveryInfo(artifacts.ReviewDeliveryWaking, ""), true, nil
		}
		return deliveryInfo(artifacts.ReviewDeliveryWoken, ""), true, nil
	}

	// Running (or other non-suspended phase): keep existing async delivery
	// unchanged so finalize does not wait on a broker.
	go func() {
		// A notice is best effort: a panic while sending it must not take
		// the hub down.
		defer func() {
			if r := recover(); r != nil {
				slog.Error("artifacts: review notice panicked",
					"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", n.OwnerRef, "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), artifactReviewNoticeTimeout)
		defer cancel()
		if err := s.deliverArtifactReview(dctx, n); err != nil {
			slog.WarnContext(dctx, "artifacts: review notice not delivered",
				"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", n.OwnerRef, "error", err)
		}
	}()
	return nil, true, nil
}

// artifactReviewAutoWakeItem queues delivery of a review notice behind a
// background auto-wake of the owning agent.
func (s *Server) artifactReviewAutoWakeItem(n artifacts.ReviewNotice) autoWakeItem {
	return s.artifactReviewAutoWakeItemWithMessage(n, nil)
}

func (s *Server) artifactReviewAutoWakeItemWithMessage(n artifacts.ReviewNotice, existingMsg *store.Message) autoWakeItem {
	return autoWakeItem{
		deliver: func(ctx context.Context, woken *store.Agent, stillInitializing bool) {
			dctx, cancel := context.WithTimeout(ctx, chatWakeDeliveryBudget)
			defer cancel()
			if _, _, err := s.deliverArtifactReviewNotice(dctx, n, existingMsg, stillInitializing); err != nil && !errors.Is(err, errOwnerAgentDeleted) {
				slog.WarnContext(dctx, "artifacts: failed to deliver review notice after auto-wake",
					"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", woken.ID, "error", err)
			}
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			if existingMsg != nil {
				fctx, fcancel := finalizationContext(ctx)
				_ = s.markFailed(fctx, existingMsg.ID, dmErr.Message)
				fcancel()
			}
			if s.ownerAgentDeleted(ctx, n.OwnerRef) {
				s.notifyArtifactReviewSteward(ctx, n)
				return
			}
			slog.WarnContext(ctx, "artifacts: auto-wake failed for review notice",
				"artifact_id", n.ArtifactID, "seq", n.Seq, "agent_id", n.OwnerRef, "code", dmErr.Code, "error", dmErr.Message)
		},
	}
}

// deliverArtifactReview dispatches the review notice to the owning agent.
func (s *Server) deliverArtifactReview(ctx context.Context, n artifacts.ReviewNotice) error {
	_, _, err := s.deliverArtifactReviewNotice(ctx, n, nil, false)
	if errors.Is(err, errOwnerAgentDeleted) {
		return nil
	}
	return err
}

// deliverArtifactReviewNotice persists (or reuses existingMsg) and delivers or
// holds (hold_kind=ready when stillInitializing) a review notice for n's owning
// agent (ptone/scion#10417).
func (s *Server) deliverArtifactReviewNotice(ctx context.Context, n artifacts.ReviewNotice, existingMsg *store.Message, stillInitializing bool) (bool, *store.Message, error) {
	agent, err := s.store.GetAgent(ctx, n.OwnerRef)
	if err != nil {
		if existingMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, existingMsg.ID, err.Error())
			fcancel()
		}
		if errors.Is(err, store.ErrNotFound) {
			s.notifyArtifactReviewSteward(ctx, n)
			return false, existingMsg, errOwnerAgentDeleted
		}
		return false, existingMsg, fmt.Errorf("owner agent: %w", err)
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		if existingMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, existingMsg.ID, errOwnerAgentDeleted.Error())
			fcancel()
		}
		s.notifyArtifactReviewSteward(ctx, n)
		return false, existingMsg, errOwnerAgentDeleted
	}
	if reincarnationInFlight(agent) {
		if existingMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, existingMsg.ID, "owner agent is reincarnating")
			fcancel()
		}
		return false, existingMsg, fmt.Errorf("owner agent is reincarnating")
	}
	// A held owner gets no notice (ptone/scion#7145); the drop is logged
	// on the message record log.
	if heldNoticeWithheld(ctx, s.store, s.recordLog(), agent, heldNoticeArtifactReview) {
		if existingMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, existingMsg.ID, holdFailReasonSenderUnauthorized)
			fcancel()
		}
		return false, existingMsg, nil
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		if existingMsg != nil {
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, existingMsg.ID, "no dispatcher available")
			fcancel()
		}
		return false, existingMsg, fmt.Errorf("no dispatcher available")
	}
	text := artifactReviewNoticeText(n)
	msg := newArtifactNoticeStructuredMessage(agent, text, existingMsg)
	attachArtifactReviewEvent(msg, buildArtifactReviewEvent(ctx, s, agent, n.ArtifactID, n.Seq, n.ReviewerKind, n.ReviewerRef, nil))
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
			fctx, fcancel := finalizationContext(ctx)
			_ = s.markFailed(fctx, storeMsg.ID, holdErr.Error())
			fcancel()
			return false, storeMsg, holdErr
		}
		if held {
			return true, storeMsg, nil
		}
	}
	held, err := s.holdOrDispatch(dctx, agent, storeMsg.ID, storeMsg, func() error {
		return dispatchWithBrokerRetry(dctx, s.deliveryMarker(), s.recordLog(), dispatcher, agent, text, false, msg)
	})
	if err != nil {
		var idleErr *errAgentIdleSuspending
		if errors.As(err, &idleErr) {
			target := idleErr.agent
			if target == nil {
				target = agent
			}
			if s.canAutoWakeActionAsker(ctx, target) && s.queueAutoWake(target, s.artifactReviewAutoWakeItemWithMessage(n, storeMsg)) {
				return false, storeMsg, nil
			}
		}
		fctx, fcancel := finalizationContext(ctx)
		_ = s.markFailed(fctx, storeMsg.ID, err.Error())
		fcancel()
		return false, storeMsg, err
	}
	return held, storeMsg, nil
}

// artifactReviewNoticeText is the body of a review notice. It is built from
// the notice alone, with the same fetch-hint line as a message reference.
func artifactReviewNoticeText(n artifacts.ReviewNotice) string {
	ref := n.Ref()
	var b strings.Builder
	by := "someone else"
	switch n.ReviewerKind {
	case artifacts.PrincipalKindAgent:
		by = "an agent"
	case artifacts.PrincipalKindUser:
		by = "a user"
	}
	fmt.Fprintf(&b, "A review (v%d, by %s) was published on your artifact; it is now the current version.\n", n.Seq, by)
	fmt.Fprintf(&b, "Artifact: v%d - scion artifact get %s\n", n.Seq, ref)
	fmt.Fprintf(&b, "Without the marks: scion artifact get %s --clean\n", ref)
	fmt.Fprintf(&b, "Review comments: scion artifact comments %s\n", ref)
	fmt.Fprintf(&b, "Apply or answer the marks, then publish the result as the next version: scion artifact publish <file> --version-of %s",
		artifacts.FormatRef(n.ArtifactID, 0))
	return b.String()
}

// deliverReviewRequestDismissToAgent sends a SystemCategoryArtifactReview
// system message to an agent owner or requester when a reviewer dismisses a
// review request (design §4.7 [D: dismiss-agent-delivery], ptone/scion#5548).
// Wake and hold behavior match review notices:
//   - held agents receive no notice (heldNoticeWithheld, ptone/scion#7145);
//   - system-suspended agents auto-wake via the shared auto-wake queue;
//   - user-suspended agents are never woken;
//   - running agents receive the notice via dispatchWithBrokerRetry.
func (s *Server) deliverReviewRequestDismissToAgent(ctx context.Context, n artifacts.ReviewRequestDismissNotice, agentID string, isRequester bool) (delivered bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("artifacts: review request dismiss notice panicked",
				"artifact_id", n.ArtifactID, "agent_id", agentID, "panic_type", fmt.Sprintf("%T", r))
			delivered = false
		}
	}()
	if s.store == nil || agentID == "" {
		return false
	}
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil || agent == nil || !agent.DeletedAt.IsZero() || reincarnationInFlight(agent) {
		return false
	}
	if heldNoticeWithheld(ctx, s.store, s.recordLog(), agent, heldNoticeArtifactReview) {
		return false
	}
	text := s.artifactReviewDismissNoticeText(ctx, n, isRequester)
	// System-suspended: auto-wake in the background and deliver once woken.
	if s.canAutoWakeActionAsker(ctx, agent) {
		return s.queueAutoWake(agent, s.artifactReviewDismissAutoWakeItem(n.ArtifactID, agentID, text))
	}
	// User-suspended: never wake.
	if state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended {
		return false
	}
	// Running (or other non-suspended phase): dispatch asynchronously in a
	// tracked goroutine so the reviewer's dismiss request never blocks on a
	// broker (matches notifyArtifactReviewWithDelivery).
	target := *agent
	return s.autoWakeWork.goTracked(func(bgCtx context.Context) {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("artifacts: review request dismiss notice panicked",
					"artifact_id", n.ArtifactID, "agent_id", target.ID, "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		dctx, cancel := context.WithTimeout(bgCtx, artifactReviewNoticeTimeout)
		defer cancel()
		if _, storeMsg, err := s.dispatchReviewRequestDismissNotice(dctx, &target, text, nil, nil, false); err != nil {
			var idleErr *errAgentIdleSuspending
			if errors.As(err, &idleErr) {
				idleTarget := idleErr.agent
				if idleTarget == nil {
					idleTarget = &target
				}
				if s.canAutoWakeActionAsker(bgCtx, idleTarget) && s.queueAutoWake(idleTarget, s.artifactReviewDismissAutoWakeItemWithMessage(n.ArtifactID, idleTarget.ID, text, storeMsg)) {
					return
				}
			}
			if storeMsg != nil {
				fctx, fcancel := finalizationContext(bgCtx)
				_ = s.markFailed(fctx, storeMsg.ID, err.Error())
				fcancel()
			}
			slog.WarnContext(bgCtx, "artifacts: review request dismiss notice not delivered",
				"artifact_id", n.ArtifactID, "agent_id", target.ID, "error", err)
		}
	})
}

func (s *Server) artifactReviewDismissAutoWakeItem(artifactID, agentID, text string) autoWakeItem {
	return s.artifactReviewDismissAutoWakeItemWithMessage(artifactID, agentID, text, nil)
}

func (s *Server) artifactReviewDismissAutoWakeItemWithMessage(artifactID, agentID, text string, existingMsg *store.Message) autoWakeItem {
	return autoWakeItem{
		deliver: func(ctx context.Context, woken *store.Agent, stillInitializing bool) {
			dctx, cancel := context.WithTimeout(ctx, chatWakeDeliveryBudget)
			defer cancel()
			if _, storeMsg, err := s.dispatchReviewRequestDismissNotice(dctx, woken, text, nil, existingMsg, stillInitializing); err != nil {
				if storeMsg != nil {
					fctx, fcancel := finalizationContext(ctx)
					_ = s.markFailed(fctx, storeMsg.ID, err.Error())
					fcancel()
				}
				slog.WarnContext(dctx, "artifacts: failed to deliver review request dismiss notice after auto-wake",
					"artifact_id", artifactID, "agent_id", woken.ID, "error", err)
			}
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			if existingMsg != nil {
				fctx, fcancel := finalizationContext(ctx)
				_ = s.markFailed(fctx, existingMsg.ID, dmErr.Message)
				fcancel()
			}
			slog.WarnContext(ctx, "artifacts: auto-wake failed for review request dismiss notice",
				"artifact_id", artifactID, "agent_id", agentID, "code", dmErr.Code, "error", dmErr.Message)
		},
	}
}

func (s *Server) dispatchReviewRequestDismissNotice(ctx context.Context, agent *store.Agent, text string, event *messaging.EventBody, existingMsg *store.Message, stillInitializing bool) (bool, *store.Message, error) {
	if agent == nil || !agent.DeletedAt.IsZero() || reincarnationInFlight(agent) {
		return false, existingMsg, fmt.Errorf("agent unavailable")
	}
	if heldNoticeWithheld(ctx, s.store, s.recordLog(), agent, heldNoticeArtifactReview) {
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
	msg := newArtifactNoticeStructuredMessage(agent, text, existingMsg)
	attachArtifactReviewEvent(msg, event)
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

func (s *Server) artifactReviewDismissNoticeText(ctx context.Context, n artifacts.ReviewRequestDismissNotice, isRequester bool) string {
	title := cleanNotificationText(n.ArtifactTitle, reviewRequestTitleMaxRunes)
	if title == "" {
		title = "untitled"
	}
	reviewer := "A reviewer"
	if n.ReviewerKind == artifacts.PrincipalKindUser && n.ReviewerRef != "" && s.store != nil {
		if u, err := s.store.GetUser(ctx, n.ReviewerRef); err == nil && u != nil {
			if dn := cleanNotificationText(u.DisplayName, 80); dn != "" && !strings.Contains(dn, "@") {
				reviewer = dn
			}
		}
	}
	var b strings.Builder
	if isRequester {
		fmt.Fprintf(&b, "%s dismissed your review request on %q (%s).", reviewer, title, artifacts.FormatRef(n.ArtifactID, 0))
	} else {
		fmt.Fprintf(&b, "%s dismissed a review request on %q (%s).", reviewer, title, artifacts.FormatRef(n.ArtifactID, 0))
	}
	if note := cleanNotificationText(n.ResponseNote, reviewExcerptMaxRunes); note != "" {
		fmt.Fprintf(&b, "\nNote: %s", note)
	}
	fmt.Fprintf(&b, "\nReview requests: scion artifact review-requests %s", artifacts.FormatRef(n.ArtifactID, 0))
	return b.String()
}

// dispatchArtifactReviewMentions extracts new/changed CriticMarkup comments
// from the finalized review and dispatches deduplicated mention notifications
// via pkg/hub/artifactmentions. Strictly best-effort.
func dispatchArtifactReviewMentions(
	ctx context.Context,
	s *Server,
	n artifacts.ReviewNotice,
	ownerNotified bool,
	skipPrincipals []artifactmentions.Principal,
) {
	if !requestCredentialBindsIdentity(ctx) {
		return
	}
	svc := s.artifactRefResolver()
	if svc == nil || s.store == nil {
		return
	}
	rawComments, err := svc.ExtractNewReviewComments(ctx, n.ArtifactID, n.BaseSeq, n.Seq)
	if err != nil {
		slog.WarnContext(ctx, "artifacts: extract new review comments for mentions failed",
			"artifact_id", n.ArtifactID, "seq", n.Seq, "base_seq", n.BaseSeq, "error", err)
		return
	}
	if len(rawComments) == 0 {
		return
	}
	comments := make([]artifactmentions.CommentExcerpt, len(rawComments))
	for i, c := range rawComments {
		comments[i] = artifactmentions.CommentExcerpt{
			Path:  c.Path,
			Index: c.Index,
			Text:  c.Text,
		}
	}
	artifactmentions.Dispatch(ctx, &artifactMentionDeps{s: s, svc: svc}, artifactmentions.DispatchInput{
		Notice:           n,
		Comments:         comments,
		CodeSpanMentions: s.experimentEnabled(experiments.CodeSpanMentions),
		OwnerNotified:    ownerNotified,
		SkipPrincipals:   skipPrincipals,
	})
}

// artifactMentionDeps bridges Server and artifacts.Service into
// artifactmentions.Deps without adding new *Server methods or pkg/hub files.
type artifactMentionDeps struct {
	s   *Server
	svc *artifacts.Service
}

func (d *artifactMentionDeps) ListReadableUsers(ctx context.Context, reviewerKind, _, homeScope string) ([]artifactmentions.UserCandidate, error) {
	if d.s == nil || d.s.store == nil {
		return nil, nil
	}
	// Agent reviewers: restrict to active/invited users bound to the artifact's
	// home project, and only when the calling agent belongs to that same project.
	if reviewerKind == artifacts.PrincipalKindAgent {
		caller, ok := GetIdentityFromContext(ctx).(*agentIdentityWrapper)
		if !ok || caller == nil || !canonicalUUID(homeScope) || caller.ProjectID() != homeScope {
			return nil, nil
		}
		bindings, err := d.s.store.ListRoleBindingsForScope(ctx, store.RoleScopeProject, homeScope)
		if err != nil {
			return nil, err
		}
		seenUID := make(map[string]bool)
		var out []artifactmentions.UserCandidate
		addUser := func(uid string) {
			if uid == "" || seenUID[uid] {
				return
			}
			seenUID[uid] = true
			u, err := d.s.store.GetUser(ctx, uid)
			if err != nil || u == nil || !userAccountActiveOrInvited(u) {
				return
			}
			out = append(out, artifactmentions.UserCandidate{
				ID:          u.ID,
				Email:       u.Email,
				DisplayName: u.DisplayName,
				Status:      u.Status,
			})
		}
		for _, b := range bindings {
			switch b.PrincipalType {
			case store.RoleBindingPrincipalUser:
				addUser(b.PrincipalID)
			case store.RoleBindingPrincipalGroup:
				members, merr := d.s.store.GetGroupMembers(ctx, b.PrincipalID)
				if merr != nil {
					continue
				}
				for _, m := range members {
					if m.MemberType == store.GroupMemberTypeUser {
						addUser(m.MemberID)
					}
				}
			}
		}
		return out, nil
	}

	// Interactive user reviewers: resolve only against active/invited users on
	// whom the caller holds ActionRead (matching GET /api/v1/users and
	// MayNotifyGrant).
	caller := GetIdentityFromContext(ctx)
	if isNilIdentity(caller) && d.s.authzService != nil {
		return nil, nil
	}
	var allUsers []store.User
	cursor := ""
	for page := 0; page < 10; page++ {
		res, err := d.s.store.ListUsers(ctx, store.UserFilter{}, store.ListOptions{Limit: 200, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for i := range res.Items {
			if userAccountActiveOrInvited(&res.Items[i]) {
				allUsers = append(allUsers, res.Items[i])
			}
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	if len(allUsers) == 0 {
		return nil, nil
	}
	out := make([]artifactmentions.UserCandidate, 0, len(allUsers))
	if d.s.authzService != nil {
		_, isToken := caller.(*ScopedUserIdentity)
		resources := make([]Resource, len(allUsers))
		for i := range allUsers {
			if isToken {
				resources[i] = hubScopedResource("user", allUsers[i].ID)
			} else {
				resources[i] = userResource(&allUsers[i])
			}
		}
		caps := d.s.authzService.ComputeCapabilitiesForActions(ctx, caller, resources, []Action{ActionRead})
		for i := range allUsers {
			if !capabilityAllows(caps[i], ActionRead) {
				continue
			}
			out = append(out, artifactmentions.UserCandidate{
				ID:          allUsers[i].ID,
				Email:       allUsers[i].Email,
				DisplayName: allUsers[i].DisplayName,
				Status:      allUsers[i].Status,
			})
		}
		return out, nil
	}
	for i := range allUsers {
		out = append(out, artifactmentions.UserCandidate{
			ID:          allUsers[i].ID,
			Email:       allUsers[i].Email,
			DisplayName: allUsers[i].DisplayName,
			Status:      allUsers[i].Status,
		})
	}
	return out, nil
}

func (d *artifactMentionDeps) ListReadableAgents(ctx context.Context, reviewerKind, _, homeScope string) ([]artifactmentions.AgentCandidate, error) {
	if d.s == nil || d.s.store == nil {
		return nil, nil
	}
	// Agent reviewers (including delegated agents whose route capabilities are
	// scoped to the artifact target): restrict to non-deleted agents in the
	// artifact's home project, and only when the calling agent belongs to that
	// same project.
	if reviewerKind == artifacts.PrincipalKindAgent {
		caller, ok := GetIdentityFromContext(ctx).(*agentIdentityWrapper)
		if !ok || caller == nil || !canonicalUUID(homeScope) || caller.ProjectID() != homeScope {
			return nil, nil
		}
		var out []artifactmentions.AgentCandidate
		cursor := ""
		for page := 0; page < 10; page++ {
			res, err := d.s.store.ListAgents(ctx, store.AgentFilter{ProjectID: homeScope}, store.ListOptions{Limit: 200, Cursor: cursor})
			if err != nil {
				return nil, err
			}
			for i := range res.Items {
				if !res.Items[i].DeletedAt.IsZero() {
					continue
				}
				out = append(out, artifactmentions.AgentCandidate{
					ID:        res.Items[i].ID,
					Slug:      res.Items[i].Slug,
					Name:      res.Items[i].Name,
					ProjectID: res.Items[i].ProjectID,
				})
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
		return out, nil
	}

	caller := GetIdentityFromContext(ctx)
	if isNilIdentity(caller) && d.s.authzService != nil {
		return nil, nil
	}
	var allAgents []store.Agent
	cursor := ""
	for page := 0; page < 10; page++ {
		res, err := d.s.store.ListAgents(ctx, store.AgentFilter{}, store.ListOptions{Limit: 200, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for i := range res.Items {
			if res.Items[i].DeletedAt.IsZero() {
				allAgents = append(allAgents, res.Items[i])
			}
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	if len(allAgents) == 0 {
		return nil, nil
	}
	out := make([]artifactmentions.AgentCandidate, 0, len(allAgents))
	if d.s.authzService != nil {
		resources := make([]Resource, len(allAgents))
		for i := range allAgents {
			resources[i] = agentResource(&allAgents[i])
		}
		caps := d.s.authzService.ComputeCapabilitiesForActions(ctx, caller, resources, []Action{ActionRead})
		for i := range allAgents {
			if !capabilityAllows(caps[i], ActionRead) {
				continue
			}
			out = append(out, artifactmentions.AgentCandidate{
				ID:        allAgents[i].ID,
				Slug:      allAgents[i].Slug,
				Name:      allAgents[i].Name,
				ProjectID: allAgents[i].ProjectID,
			})
		}
		return out, nil
	}
	for i := range allAgents {
		out = append(out, artifactmentions.AgentCandidate{
			ID:        allAgents[i].ID,
			Slug:      allAgents[i].Slug,
			Name:      allAgents[i].Name,
			ProjectID: allAgents[i].ProjectID,
		})
	}
	return out, nil
}

func (d *artifactMentionDeps) CanPrincipalRead(ctx context.Context, artifactID, kind, ref string) (bool, error) {
	return d.svc.PrincipalCanRead(ctx, artifactID, kind, ref)
}

func (d *artifactMentionDeps) IsUserInProject(ctx context.Context, userID, projectID string) (bool, error) {
	if d.s == nil || userID == "" || projectID == "" {
		return false, nil
	}
	mem := d.s.CheckEffectiveMembership(ctx, userID, projectID)
	if mem.Err != nil {
		return false, mem.Err
	}
	return mem.IsMember, nil
}

func (d *artifactMentionDeps) ReviewerLabel(ctx context.Context, kind, ref string) string {
	return d.s.reviewerLabel(ctx, kind, ref)
}

func (d *artifactMentionDeps) SendUserMentionNotification(ctx context.Context, req artifactmentions.UserMentionNotification) error {
	var seqPtr *int
	if req.VersionSeq > 0 {
		seq := req.VersionSeq
		seqPtr = &seq
	}
	var idxPtr *int
	if req.CommentIndex > 0 {
		idx := req.CommentIndex
		idxPtr = &idx
	}
	return d.s.writeUserNotification(ctx, userNotice{
		Kind:             store.NotificationKindArtifactReviewMention,
		ResourceType:     store.NotificationResourceArtifact,
		ResourceID:       req.ArtifactID,
		Status:           store.NotificationStatusArtifactReviewMentioned,
		ProjectID:        req.ProjectID,
		SubscriberUserID: req.SubscriberUserID,
		Message:          req.Message,
		Excerpt:          req.Excerpt,
		VersionSeq:       seqPtr,
		CommentIndex:     idxPtr,
	})
}

func (d *artifactMentionDeps) SendAgentMentionMessage(ctx context.Context, req artifactmentions.AgentMentionMessage) {
	if d.s == nil || d.s.store == nil || req.AgentID == "" {
		return
	}
	agent, err := d.s.store.GetAgent(ctx, req.AgentID)
	if err != nil || agent == nil || !agent.DeletedAt.IsZero() || reincarnationInFlight(agent) {
		return
	}
	if heldNoticeWithheld(ctx, d.s.store, d.s.recordLog(), agent, heldNoticeArtifactReview) {
		return
	}
	event := buildArtifactReviewEvent(ctx, d.s, agent, req.ArtifactID, req.VersionSeq, req.ReviewerKind, req.ReviewerRef, req.CommentIndexes)
	// System-suspended: auto-wake in the background and deliver once woken.
	if d.s.canAutoWakeActionAsker(ctx, agent) {
		_ = d.s.queueAutoWake(agent, artifactNoticeAutoWakeItem(d.s, req.ArtifactID, req.AgentID, req.Body, event, "review mention notice", nil))
		return
	}
	// User-suspended: never auto-wake and never offer a 409 wake prompt.
	if state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended {
		return
	}
	target := *agent
	_ = d.s.autoWakeWork.goTracked(func(bgCtx context.Context) {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("artifacts: review mention notice panicked",
					"artifact_id", req.ArtifactID, "agent_id", target.ID, "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		dctx, cancel := context.WithTimeout(bgCtx, artifactReviewNoticeTimeout)
		defer cancel()
		if _, storeMsg, err := d.s.dispatchReviewRequestDismissNotice(dctx, &target, req.Body, event, nil, false); err != nil {
			var idleErr *errAgentIdleSuspending
			if errors.As(err, &idleErr) {
				idleTarget := idleErr.agent
				if idleTarget == nil {
					idleTarget = &target
				}
				if d.s.canAutoWakeActionAsker(bgCtx, idleTarget) && d.s.queueAutoWake(idleTarget, artifactNoticeAutoWakeItem(d.s, req.ArtifactID, idleTarget.ID, req.Body, event, "review mention notice", storeMsg)) {
					return
				}
			}
			if storeMsg != nil {
				fctx, fcancel := finalizationContext(bgCtx)
				_ = d.s.markFailed(fctx, storeMsg.ID, err.Error())
				fcancel()
			}
			slog.WarnContext(bgCtx, "artifacts: review mention notice not delivered",
				"artifact_id", req.ArtifactID, "agent_id", target.ID, "error", err)
		}
	})
}

func artifactNoticeAutoWakeItem(s *Server, artifactID, agentID, text string, event *messaging.EventBody, noticeKind string, existingMsg *store.Message) autoWakeItem {
	return autoWakeItem{
		deliver: func(ctx context.Context, woken *store.Agent, stillInitializing bool) {
			dctx, cancel := context.WithTimeout(ctx, chatWakeDeliveryBudget)
			defer cancel()
			if _, storeMsg, err := s.dispatchReviewRequestDismissNotice(dctx, woken, text, event, existingMsg, stillInitializing); err != nil {
				if storeMsg != nil {
					fctx, fcancel := finalizationContext(ctx)
					_ = s.markFailed(fctx, storeMsg.ID, err.Error())
					fcancel()
				}
				slog.WarnContext(ctx, "artifacts: failed to deliver "+noticeKind+" after auto-wake",
					"artifact_id", artifactID, "agent_id", woken.ID, "error", err)
			}
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			if existingMsg != nil {
				fctx, fcancel := finalizationContext(ctx)
				_ = s.markFailed(fctx, existingMsg.ID, dmErr.Message)
				fcancel()
			}
			slog.WarnContext(ctx, "artifacts: auto-wake failed for "+noticeKind,
				"artifact_id", artifactID, "agent_id", agentID, "code", dmErr.Code, "error", dmErr.Message)
		},
	}
}

// buildArtifactReviewEvent constructs the structured artifact.review EventBody
// carrying artifact context and reviewer identity for agent-facing review
// mention and owner review notices. For user reviewers, reviewer_email is
// emitted only when the reviewer is an active or invited user who is an
// effective member of recipientAgent's own project, and the stored email is
// unchanged by cleanNoticeText and within noticeLabelMaxRunes; reviewer_name
// is cleaned and capped with sanitizeNoticeLabel.
func buildArtifactReviewEvent(
	ctx context.Context,
	s *Server,
	recipientAgent *store.Agent,
	artifactID string,
	versionSeq int,
	reviewerKind string,
	reviewerRef string,
	commentIndexes []int,
) *messaging.EventBody {
	ev := &messaging.EventBody{
		Type: messaging.EventArtifactReview,
	}
	attrs := make(map[string]string)
	if artifactID != "" {
		ev.Subject = "artifact:" + artifactID
		attrs["artifact_id"] = artifactID
	}
	if versionSeq > 0 {
		attrs["version_seq"] = strconv.Itoa(versionSeq)
	}
	switch reviewerKind {
	case artifacts.PrincipalKindUser:
		attrs["reviewer_kind"] = artifacts.PrincipalKindUser
		if reviewerRef != "" {
			attrs["reviewer_id"] = reviewerRef
			if s != nil && s.store != nil && recipientAgent != nil && canonicalUUID(recipientAgent.ProjectID) {
				if u, err := s.store.GetUser(ctx, reviewerRef); err == nil && u != nil && userAccountActiveOrInvited(u) {
					email := cleanNoticeText(u.Email, -1)
					if email != "" && email == u.Email && utf8.RuneCountInString(email) <= noticeLabelMaxRunes {
						if mem := s.CheckEffectiveMembership(ctx, reviewerRef, recipientAgent.ProjectID); mem.Err == nil && mem.IsMember {
							attrs["reviewer_email"] = email
						}
					}
				}
			}
		}
	case artifacts.PrincipalKindAgent:
		attrs["reviewer_kind"] = artifacts.PrincipalKindAgent
		if reviewerRef != "" {
			attrs["reviewer_id"] = reviewerRef
			if s != nil && s.store != nil {
				if a, err := s.store.GetAgent(ctx, reviewerRef); err == nil && a != nil {
					name := sanitizeNoticeLabel(a.Slug)
					if name == "" {
						name = sanitizeNoticeLabel(a.Name)
					}
					if name != "" {
						attrs["reviewer_name"] = name
					}
				}
			}
		}
	}
	if len(attrs) > 0 {
		ev.Attributes = attrs
	}
	if len(commentIndexes) > 0 {
		var indexes []string
		for _, idx := range commentIndexes {
			if idx > 0 {
				indexes = append(indexes, strconv.Itoa(idx))
			}
		}
		if len(indexes) > 0 {
			ev.Lists = map[string][]string{
				"comment_indexes": indexes,
			}
		}
	}
	return ev
}

func attachArtifactReviewEvent(msg *messages.StructuredMessage, ev *messaging.EventBody) {
	if msg == nil || ev == nil {
		return
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	msg.Event = raw
}

// checkArtifactMentions bridges POST /api/v1/artifacts/{id}/mentions/check into
// pkg/hub/artifactmentions.Check without adding new *Server methods.
func checkArtifactMentions(
	ctx context.Context,
	s *Server,
	svc *artifacts.Service,
	in artifacts.MentionsCheckInput,
) artifacts.MentionsCheckResponse {
	if s == nil || svc == nil || in.Artifact == nil {
		return artifacts.MentionsCheckResponse{
			Recipients: []artifacts.MentionsCheckRecipient{},
			Unresolved: []string{},
		}
	}
	principals := make([]artifactmentions.PrincipalRef, len(in.Principals))
	for i, p := range in.Principals {
		principals[i] = artifactmentions.PrincipalRef{Kind: p.Kind, Ref: p.Ref}
	}
	res := artifactmentions.Check(ctx, &artifactMentionDeps{s: s, svc: svc}, artifactmentions.CheckInput{
		ArtifactID:     in.Artifact.ID,
		ScopeKind:      in.Artifact.ScopeKind,
		ScopeRef:       in.Artifact.ScopeRef,
		CallerKind:     in.CallerKind,
		CallerRef:      in.CallerRef,
		CallerCanGrant: in.CallerCanGrant,
		Handles:        in.Handles,
		Principals:     principals,
	})
	recipients := make([]artifacts.MentionsCheckRecipient, len(res.Recipients))
	for i, r := range res.Recipients {
		recipients[i] = artifacts.MentionsCheckRecipient{
			Handle:                  r.Handle,
			Kind:                    r.Kind,
			Ref:                     r.Ref,
			DisplayName:             r.DisplayName,
			AccountStatus:           r.AccountStatus,
			Status:                  r.Status,
			CanRead:                 r.CanRead,
			CanGrant:                r.CanGrant,
			AllowedGrantPermissions: r.AllowedGrantPermissions,
			DefaultGrantPermission:  r.DefaultGrantPermission,
		}
	}
	return artifacts.MentionsCheckResponse{
		CanGrant:   res.CanGrant,
		Recipients: recipients,
		Unresolved: res.Unresolved,
		Truncated:  res.Truncated,
	}
}

// isSameProjectMentionTarget verifies that a grant-at-submit target is
// caller-readable, active/non-deleted, and belongs to projectID.
func isSameProjectMentionTarget(ctx context.Context, s *Server, projectID, kind, ref string) (bool, error) {
	if s == nil || s.store == nil || !canonicalUUID(projectID) || ref == "" {
		return false, nil
	}
	caller := GetIdentityFromContext(ctx)
	_, callerIsAgent := caller.(*agentIdentityWrapper)
	if isNilIdentity(caller) && s.authzService != nil {
		return false, nil
	}

	switch kind {
	case artifacts.PrincipalKindUser:
		u, err := s.store.GetUser(ctx, ref)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if u == nil || !userAccountActiveOrInvited(u) {
			return false, nil
		}
		if s.authzService != nil && !callerIsAgent {
			var res Resource
			if _, isToken := caller.(*ScopedUserIdentity); isToken {
				res = hubScopedResource("user", u.ID)
			} else {
				res = userResource(u)
			}
			if !s.authzService.CheckAccess(ctx, caller, res, ActionRead).Allowed {
				return false, nil
			}
		}
		mem := s.CheckEffectiveMembership(ctx, u.ID, projectID)
		if mem.Err != nil {
			return false, mem.Err
		}
		return mem.IsMember, nil

	case artifacts.PrincipalKindAgent:
		a, err := s.store.GetAgent(ctx, ref)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if a == nil || !a.DeletedAt.IsZero() || a.ProjectID != projectID {
			return false, nil
		}
		if s.authzService != nil && !callerIsAgent {
			if !s.authzService.CheckAccess(ctx, caller, agentResource(a), ActionRead).Allowed {
				return false, nil
			}
		}
		return true, nil

	default:
		return false, nil
	}
}
