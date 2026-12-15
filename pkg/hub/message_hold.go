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
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// reservedSchedulerChannel and reservedTriggerChannel are the internal channel
// values stamped exclusively by persistScheduledMessageEvent and
// persistTriggerMessageEvent. External/client/agent/broker callers are never
// allowed to set them (REQ-1 defense-in-depth alongside ScheduledEventID /
// TriggerFireID).
const (
	reservedSchedulerChannel = "scheduler"
	reservedTriggerChannel   = "trigger"
)

// reservedArtifactReviewChannel, reservedArtifactTransferChannel,
// artifactNoticeSender, and artifactNoticeSenderID are the immutable hub-only
// provenance tuple stamped exclusively by persistArtifactNoticeMessage for
// artifact review, review-request dismiss, and ownership transfer notices
// (ptone/scion#10417). External/client/agent/broker callers are never allowed
// to set reservedArtifactReviewChannel or reservedArtifactTransferChannel.
const (
	reservedArtifactReviewChannel   = "artifact-review"
	reservedArtifactTransferChannel = "artifact-ownership-transferred"
	artifactNoticeSender            = "system"
	artifactNoticeSenderID          = "system:artifact-notice"
)

// holdFailReasonPrepareFailed is the fixed failure reason recorded when
// PrepareOrHoldMessage fails before broker dispatch (ptone/scion#7881,
// A2-S8, RV3-N2), preventing store error strings from reaching senders.
const holdFailReasonPrepareFailed = "message hold check failed"

var (
	errHoldPrepareFailed           = errors.New(holdFailReasonPrepareFailed)
	errHeldAfterAutoWake           = errors.New("message held awaiting session after auto-wake")
	errDispatchedEventDuplicateRow = errors.New("dispatched event message already persisted for fire")
)

func isReservedSystemChannel(ch string) bool {
	trimmed := strings.TrimSpace(ch)
	return strings.EqualFold(trimmed, reservedSchedulerChannel) ||
		strings.EqualFold(trimmed, reservedTriggerChannel) ||
		strings.EqualFold(trimmed, reservedArtifactReviewChannel) ||
		strings.EqualFold(trimmed, reservedArtifactTransferChannel)
}

func isArtifactNoticeMessageRow(row *store.Message) bool {
	return row != nil &&
		row.Sender == artifactNoticeSender &&
		row.SenderID == artifactNoticeSenderID &&
		row.Type == messages.TypeSystem &&
		(row.Channel == reservedArtifactReviewChannel || row.Channel == reservedArtifactTransferChannel)
}

func artifactNoticeSystemCategory(channel string) string {
	if channel == reservedArtifactTransferChannel {
		return messages.SystemCategoryArtifactOwnershipTransferred
	}
	return messages.SystemCategoryArtifactReview
}

// holdOrDispatch enforces the per-agent awaiting_session hold gate before a
// persisted message is dispatched to a runtime broker (ptone/scion#7881,
// AC A2-3, A2-S2).
//
// When hub.conduit_deliver is enabled, the target agent uses conduit delivery,
// and messageID names a persisted store.Message row:
//   - When the idle-suspend delivery gate is active, pre-dispatch
//     errAgentIdleSuspending and errDeliveryMarkFailed pass straight through
//     without creating or joining a session hold on the stopping container.
//   - PrepareOrHoldMessage atomically stamps the target's current RunID onto
//     hold_launch_id and, if an agent_delivery_holds marker is active (under
//     maxHeldMessagesPerAgent), moves the row directly to awaiting_session
//     without calling dispatchFn.
//   - When the row is held, holdOrDispatch updates storeMsg (if non-nil) to
//     reflect awaiting_session, logs a content-free event, nudges the re-drive
//     runner if a session is already connected, and returns (true, nil).
//
// In all other cases (experiment off, non-conduit runtime, unpersisted message,
// no active hold marker, or per-agent hold cap reached), holdOrDispatch runs
// dispatchFn and returns (false, err).
func (s *Server) holdOrDispatch(
	ctx context.Context,
	agent *store.Agent,
	messageID string,
	storeMsg *store.Message,
	dispatchFn func() error,
) (bool, error) {
	if s == nil || s.store == nil || agent == nil || messageID == "" {
		err := dispatchFn()
		if errors.Is(err, errHeldAfterAutoWake) {
			return true, nil
		}
		return false, err
	}
	conduitPath := s.conduitDeliverEnabled() && s.agentUsesConduitDelivery(ctx, agent)
	if !conduitPath {
		// On non-Conduit (exec) agents, still queue behind an active delivery
		// hold (e.g. a hold_kind=ready hold created by a wake timeout) so live
		// sends never overtake earlier held messages (ptone/scion#10319).
		finCtx, finCancel := finalizationContext(ctx)
		hasHold, hErr := s.store.HasAgentDeliveryHold(finCtx, agent.ID)
		finCancel()
		if hErr != nil {
			slog.Error("message-hold: check delivery hold failed",
				"agent_id", agent.ID, "message_id", messageID, "error", hErr)
			return false, errHoldPrepareFailed
		}
		if !hasHold {
			err := dispatchFn()
			if errors.Is(err, errHeldAfterAutoWake) {
				return true, nil
			}
			return false, err
		}
	}

	rowClaim := agent.IdleSuspendClaimActive || agent.IdleSuspendClaimUntil != nil
	if s.idleSuspendDeliveryGateActive() || rowClaim {
		precheckMark := rowClaim
		if !precheckMark {
			finCtx, finCancel := finalizationContext(ctx)
			hasHold, hErr := s.store.HasAgentDeliveryHold(finCtx, agent.ID)
			finCancel()
			if hErr != nil {
				slog.Error("message-hold: check delivery hold failed",
					"agent_id", agent.ID, "message_id", messageID, "error", hErr)
				return false, errHoldPrepareFailed
			}
			precheckMark = hasHold
		}
		if precheckMark {
			if err := markAgentForDispatch(ctx, s.deliveryMarker(), agent); err != nil {
				var markErr *errDeliveryMarkFailed
				if errors.As(err, &markErr) {
					return false, err
				}
				derr := dispatchFn()
				if errors.Is(derr, errHeldAfterAutoWake) {
					return true, nil
				}
				return false, derr
			}
		}
	}

	queueMode := store.HoldQueueModeAny
	if !conduitPath {
		queueMode = store.HoldQueueModeReadyOnly
	}
	held, err := s.applyPrepareOrHold(ctx, agent, messageID, storeMsg, queueMode)
	if err != nil {
		return false, err
	}
	if held {
		return true, nil
	}
	err = dispatchFn()
	if errors.Is(err, errHeldAfterAutoWake) {
		return true, nil
	}
	return false, err
}

func isHoldQueueLimitErr(err error) bool {
	return errors.Is(err, store.ErrMessageHoldCapReached) ||
		errors.Is(err, store.ErrMessageHoldAgeExceeded)
}

func formatHoldDuration(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	if d >= time.Second && d%time.Second == 0 {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}

func (s *Server) applyPrepareOrHold(
	ctx context.Context,
	agent *store.Agent,
	messageID string,
	storeMsg *store.Message,
	queueMode store.HoldQueueMode,
) (bool, error) {
	finCtx, finCancel := finalizationContext(ctx)
	res, err := s.store.PrepareOrHoldMessage(finCtx, agent.ID, messageID, s.heldMessagesCap(), queueMode, maxHoldBufferAgeForServer(s))
	finCancel()
	if err != nil {
		if isHoldQueueLimitErr(err) {
			return false, err
		}
		slog.Error("message-hold: prepare or hold message failed",
			"agent_id", agent.ID, "message_id", messageID, "error", err)
		return false, errHoldPrepareFailed
	}
	if storeMsg != nil {
		storeMsg.HoldLaunchID = res.HoldLaunchID
		if res.Held {
			storeMsg.DispatchState = store.MessageDispatchAwaitingSession
			storeMsg.HoldUntil = res.HoldUntil
			storeMsg.HoldKind = res.HoldKind
			storeMsg.DispatchedAt = nil
		}
	}
	if res.Held {
		if s.messageLog != nil {
			s.messageLog.Info("message queued behind awaiting_session hold",
				"message_id", messageID,
				"agent_id", agent.ID,
				"project_id", agent.ProjectID,
				"hold_kind", res.HoldKind,
			)
		}
		if res.HoldKind == store.MessageHoldKindReady || res.HoldKind == store.MessageHoldKindSuspended {
			s.maybeScheduleHeldMessageRedriveIfReady(ctx, agent.ID)
		} else {
			s.maybeScheduleHeldMessageRedriveIfConnected(agent.ID)
		}
		return true, nil
	}
	return false, nil
}

// holdMessageAwaitingReady transitions a persisted message row directly into
// awaiting_session with HoldKind="ready" and TTL server.hub.message_ready_hold
// (default 5m) when a wake timed out with errStillInitializing
// (ptone/scion#10319). If the agent became ready while the hold was committing,
// it immediately nudges redrive rather than waiting for the 30s backstop sweep.
func (s *Server) holdMessageAwaitingReady(
	ctx context.Context,
	agent *store.Agent,
	messageID string,
	storeMsg *store.Message,
) (bool, error) {
	if s == nil || s.store == nil || agent == nil || messageID == "" {
		return false, nil
	}
	finCtx, finCancel := finalizationContext(ctx)
	held, err := s.store.HoldMessageAwaitingSession(finCtx, store.HoldMessageParams{
		MessageID:    messageID,
		AgentID:      agent.ID,
		HoldTTL:      s.messageReadyHoldTTL(),
		MaxHeld:      s.heldMessagesCap(),
		MaxBufferAge: maxHoldBufferAgeForServer(s),
		HoldKind:     store.MessageHoldKindReady,
	})
	finCancel()
	if err != nil {
		if isHoldQueueLimitErr(err) {
			return false, err
		}
		slog.Error("message-hold: hold awaiting ready failed",
			"agent_id", agent.ID, "message_id", messageID, "error", err)
		return false, errHoldPrepareFailed
	}
	if !held {
		return false, nil
	}
	if storeMsg != nil {
		storeMsg.DispatchState = store.MessageDispatchAwaitingSession
		storeMsg.HoldKind = store.MessageHoldKindReady
		storeMsg.HoldLaunchID = agent.RunID
		storeMsg.DispatchedAt = nil
	}
	if s.messageLog != nil {
		s.messageLog.Info("message held awaiting agent readiness",
			"message_id", messageID,
			"agent_id", agent.ID,
			"project_id", agent.ProjectID,
		)
	}
	s.maybeScheduleHeldMessageRedriveIfReady(ctx, agent.ID)
	return true, nil
}

// canQueueForSuspendedAgent reports whether a message addressed to agent should
// be durably queued with hold_kind=suspended until resume (ptone/scion#8363).
// Deleted, deleting, reincarnating, shell, Docker check, and governance-held
// (AgentHold) agents never queue messages.
func (s *Server) canQueueForSuspendedAgent(ctx context.Context, agent *store.Agent) bool {
	if s == nil || agent == nil || !agent.DeletedAt.IsZero() ||
		agent.DeletionHoldsRow(time.Now()) || reincarnationInFlight(agent) || agentNotMessageable(agent) {
		return false
	}
	if state.Phase(agent.Phase) != state.PhaseSuspended && !s.isHubAutoSuspending(agent) {
		return false
	}
	return !s.agentHeldOrUnknown(ctx, agent.ID)
}

// canQueueForStartingAgent reports whether a message addressed to agent should
// be durably held with hold_kind=ready until the agent finishes starting and
// becomes ready to accept input (ptone/scion#11698).
// Deleted, deleting, reincarnating, shell, Docker check, idle-suspending, and
// governance-held (AgentHold) agents never queue messages.
func canQueueForStartingAgent(ctx context.Context, s *Server, agent *store.Agent) bool {
	if s == nil || agent == nil || !agent.DeletedAt.IsZero() ||
		agent.DeletionHoldsRow(time.Now()) || reincarnationInFlight(agent) || agentNotMessageable(agent) ||
		s.isHubAutoSuspending(agent) {
		return false
	}
	switch state.Phase(agent.Phase) {
	case state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting:
	default:
		return false
	}
	return !s.agentHeldOrUnknown(ctx, agent.ID)
}

// agentMessageQueueFullError builds the 409 Conflict error returned when an
// agent's held message queue has reached its count cap or max buffer age.
func (s *Server) agentMessageQueueFullError(agent *store.Agent, err error) *AgentDMError {
	maxCap := s.heldMessagesCap()
	label := agentTargetLabel(agent)
	stateDesc := "restarting or not yet ready"
	if agent != nil && state.Phase(agent.Phase) == state.PhaseSuspended {
		stateDesc = "suspended"
	}
	if errors.Is(err, store.ErrMessageHoldAgeExceeded) {
		maxAge := maxHoldBufferAgeForServer(s)
		return &AgentDMError{
			Code:       ErrCodeAgentMessageQueueFull,
			Message:    fmt.Sprintf("agent %q is %s and its message queue has exceeded the %s age limit", label, stateDesc, formatHoldDuration(maxAge)),
			HTTPStatus: http.StatusConflict,
			Details: map[string]interface{}{
				"maxQueuedMessages":   maxCap,
				"maxBufferAgeSeconds": int(maxAge / time.Second),
				"reason":              "age_limit",
			},
		}
	}
	return &AgentDMError{
		Code:       ErrCodeAgentMessageQueueFull,
		Message:    fmt.Sprintf("agent %q is %s and its message queue is full (max %d messages)", label, stateDesc, maxCap),
		HTTPStatus: http.StatusConflict,
		Details: map[string]interface{}{
			"maxQueuedMessages": maxCap,
			"reason":            "count_limit",
		},
	}
}

// holdMessageAwaitingResume transitions a persisted message row directly into
// awaiting_session with HoldKind="suspended" and TTL messageSuspendedHoldTTL
// (default 10m, max 15m). Returns store.ErrMessageHoldCapReached or
// store.ErrMessageHoldAgeExceeded when the per-agent queue cap or buffer-age
// limit is exceeded. If the agent concurrently resumed and became ready while
// the hold was committing, it nudges redrive immediately.
func (s *Server) holdMessageAwaitingResume(
	ctx context.Context,
	agent *store.Agent,
	messageID string,
	storeMsg *store.Message,
) (bool, error) {
	if s == nil || s.store == nil || agent == nil || messageID == "" {
		return false, nil
	}
	finCtx, finCancel := finalizationContext(ctx)
	held, err := s.store.HoldMessageAwaitingSession(finCtx, store.HoldMessageParams{
		MessageID:    messageID,
		AgentID:      agent.ID,
		HoldTTL:      s.messageSuspendedHoldTTL(),
		MaxHeld:      s.heldMessagesCap(),
		MaxBufferAge: maxHoldBufferAgeForServer(s),
		HoldKind:     store.MessageHoldKindSuspended,
	})
	finCancel()
	if err != nil {
		if isHoldQueueLimitErr(err) {
			return false, err
		}
		slog.Error("message-hold: hold awaiting resume failed",
			"agent_id", agent.ID, "message_id", messageID, "error", err)
		return false, errHoldPrepareFailed
	}
	if !held {
		return false, nil
	}
	if storeMsg != nil {
		storeMsg.DispatchState = store.MessageDispatchAwaitingSession
		storeMsg.HoldKind = store.MessageHoldKindSuspended
		storeMsg.HoldLaunchID = agent.RunID
		storeMsg.DispatchedAt = nil
	}
	if s.messageLog != nil {
		s.messageLog.Info("message held awaiting agent resume",
			"message_id", messageID,
			"agent_id", agent.ID,
			"project_id", agent.ProjectID,
		)
	}
	s.maybeScheduleHeldMessageRedriveIfReady(ctx, agent.ID)
	return true, nil
}

// refreshHoldLaunchAfterWake re-runs PrepareOrHoldMessage against the newly
// started container incarnation after synchronous auto-wake, updating
// hold_launch_id on messageID (and queueing behind any active hold marker on
// the woken run) before the post-wake broker dispatch runs.
func (s *Server) refreshHoldLaunchAfterWake(
	ctx context.Context,
	agent *store.Agent,
	messageID string,
	storeMsg *store.Message,
) error {
	if s == nil || s.store == nil || agent == nil || messageID == "" {
		return nil
	}
	conduitPath := s.conduitDeliverEnabled() && s.agentUsesConduitDelivery(ctx, agent)
	if !conduitPath {
		finCtx, finCancel := finalizationContext(ctx)
		hasHold, hErr := s.store.HasAgentDeliveryHold(finCtx, agent.ID)
		finCancel()
		if hErr != nil {
			slog.Error("message-hold: check delivery hold failed",
				"agent_id", agent.ID, "message_id", messageID, "error", hErr)
			return errHoldPrepareFailed
		}
		if !hasHold {
			return nil
		}
	}
	queueMode := store.HoldQueueModeAny
	if !conduitPath {
		queueMode = store.HoldQueueModeReadyOnly
	}
	held, err := s.applyPrepareOrHold(ctx, agent, messageID, storeMsg, queueMode)
	if err != nil {
		return err
	}
	if held {
		return errHeldAfterAutoWake
	}
	return nil
}

// persistScheduledMessageEvent persists a store.Message row for a scheduler
// "message" event fire before dispatch so Conduit row binding and
// awaiting_session hold/re-drive cover scheduled messages including wake fires
// (ptone/scion#7881, Q5=a, AC A2-10).
//
// Scheduled system messages are timer/cron-originated rather than part of a
// two-party chat conversation, so ConversationID is intentionally empty
// (matching broadcastDirect); ScheduledEventID records immutable hub-only
// provenance (never exposed or writable via client APIs) so re-drive
// re-evaluates the scheduled event's authority and fire-time authorization.
func (s *Server) persistScheduledMessageEvent(
	ctx context.Context,
	projectID string,
	scheduledEventID string,
	agent *store.Agent,
	payload MessageEventPayload,
	structuredMsg *messages.StructuredMessage,
) (*store.Message, error) {
	createdAt := time.Now().UTC()
	senderProjID := projectID
	recipProjID := agent.ProjectID
	storeMsg := &store.Message{
		ID:                 api.NewUUID(),
		ProjectID:          agent.ProjectID,
		Sender:             structuredMsg.Sender,
		SenderID:           structuredMsg.SenderID,
		SenderProjectID:    &senderProjID,
		Recipient:          structuredMsg.Recipient,
		RecipientID:        agent.ID,
		RecipientProjectID: &recipProjID,
		Msg:                payload.Message,
		Type:               structuredMsg.Type,
		Urgent:             payload.Interrupt,
		AgentID:            agent.ID,
		Channel:            reservedSchedulerChannel,
		ScheduledEventID:   scheduledEventID,
		DispatchState:      store.MessageDispatchDispatched,
		CreatedAt:          createdAt,
	}
	if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
		return nil, fmt.Errorf("failed to persist scheduled message: %w", err)
	}
	structuredMsg.StoredMessageID = storeMsg.ID
	return storeMsg, nil
}

// persistDispatchedMessageEvent persists a store.Message row for either a
// scheduled or trigger-defined "message" fire. Named source-neutrally so
// action_message.go satisfies TestFireCoreContainment.
func (s *Server) persistDispatchedMessageEvent(
	ctx context.Context,
	req hubfire.FireRequest,
	agent *store.Agent,
	payload MessageEventPayload,
	structuredMsg *messages.StructuredMessage,
) (*store.Message, error) {
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger {
		return s.persistTriggerMessageEvent(ctx, req.ProjectID, req.Authority.FireID, agent, payload, structuredMsg)
	}
	return s.persistScheduledMessageEvent(ctx, req.ProjectID, req.Authority.FireID, agent, payload, structuredMsg)
}

// persistTriggerMessageEvent persists an internal Option A store.Message row
// for a trigger-defined "message" fire so it participates in Phase 2A's durable
// hold_kind=ready hold and redrive (ptone/scion#10417). A unique-constraint
// violation on messages.trigger_fire_id is wrapped with
// errDispatchedEventDuplicateRow so action_message.go maps it to content-free
// FireStatusLeaseLost without creating a second row.
func (s *Server) persistTriggerMessageEvent(
	ctx context.Context,
	projectID string,
	triggerFireID string,
	agent *store.Agent,
	payload MessageEventPayload,
	structuredMsg *messages.StructuredMessage,
) (*store.Message, error) {
	createdAt := time.Now().UTC()
	senderProjID := projectID
	recipProjID := agent.ProjectID
	sender := structuredMsg.Sender
	senderID := structuredMsg.SenderID
	if sender == "" || sender == "scheduler" {
		sender = "trigger"
		senderID = "TRIGGER"
		structuredMsg.Sender = sender
		structuredMsg.SenderID = senderID
	}
	storeMsg := &store.Message{
		ID:                 api.NewUUID(),
		ProjectID:          agent.ProjectID,
		Sender:             sender,
		SenderID:           senderID,
		SenderProjectID:    &senderProjID,
		Recipient:          structuredMsg.Recipient,
		RecipientID:        agent.ID,
		RecipientProjectID: &recipProjID,
		Msg:                payload.Message,
		Type:               structuredMsg.Type,
		Urgent:             payload.Interrupt,
		AgentID:            agent.ID,
		Channel:            reservedTriggerChannel,
		TriggerFireID:      triggerFireID,
		DispatchState:      store.MessageDispatchDispatched,
		CreatedAt:          createdAt,
	}
	if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return nil, fmt.Errorf("%w: %w", errDispatchedEventDuplicateRow, err)
		}
		return nil, fmt.Errorf("failed to persist trigger message: %w", err)
	}
	structuredMsg.StoredMessageID = storeMsg.ID
	return storeMsg, nil
}

// persistArtifactNoticeMessage persists an internal agent-delivery store.Message
// row for a hub-authored artifact review, review-request dismiss, or ownership
// transfer notice so it participates in Phase 2A's durable hold_kind=ready hold
// and redrive without appearing in human conversation timelines (ptone/scion#10417,
// visibility option A: ConversationID is intentionally empty and Channel is the
// reserved hub-only reservedArtifactReviewChannel or reservedArtifactTransferChannel).
func (s *Server) persistArtifactNoticeMessage(
	ctx context.Context,
	agent *store.Agent,
	text string,
	structuredMsg *messages.StructuredMessage,
) (*store.Message, error) {
	createdAt := time.Now().UTC()
	recipProjID := agent.ProjectID
	channel := structuredMsg.Channel
	if channel != reservedArtifactTransferChannel {
		channel = reservedArtifactReviewChannel
	}
	storeMsg := &store.Message{
		ID:                 api.NewUUID(),
		ProjectID:          agent.ProjectID,
		Sender:             artifactNoticeSender,
		SenderID:           artifactNoticeSenderID,
		Recipient:          structuredMsg.Recipient,
		RecipientID:        agent.ID,
		RecipientProjectID: &recipProjID,
		Msg:                text,
		Type:               messages.TypeSystem,
		AgentID:            agent.ID,
		Channel:            channel,
		DispatchState:      store.MessageDispatchDispatched,
		CreatedAt:          createdAt,
	}
	if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
		return nil, fmt.Errorf("failed to persist artifact notice: %w", err)
	}
	structuredMsg.StoredMessageID = storeMsg.ID
	return storeMsg, nil
}

func newArtifactNoticeStructuredMessage(agent *store.Agent, text string, storeMsg *store.Message) *messages.StructuredMessage {
	return newArtifactNoticeStructuredMessageWithChannel(agent, text, reservedArtifactReviewChannel, storeMsg)
}

func newArtifactTransferNoticeStructuredMessage(agent *store.Agent, text string, storeMsg *store.Message) *messages.StructuredMessage {
	return newArtifactNoticeStructuredMessageWithChannel(agent, text, reservedArtifactTransferChannel, storeMsg)
}

func newArtifactNoticeStructuredMessageWithChannel(agent *store.Agent, text, channel string, storeMsg *store.Message) *messages.StructuredMessage {
	msg := messages.NewSystemMessage(artifactNoticeSender, "agent:"+agent.Slug, text, artifactNoticeSystemCategory(channel))
	msg.SenderID = artifactNoticeSenderID
	msg.RecipientID = agent.ID
	msg.Channel = channel
	if storeMsg != nil {
		msg.StoredMessageID = storeMsg.ID
	}
	return msg
}
