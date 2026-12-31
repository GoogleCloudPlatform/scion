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
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Honest dispatch state for buffered broker delivery (ptone/scion#1820).
//
// The runtime broker accepts non-interrupt messages into a short debounce
// buffer and answers 200 before the message is actually typed into the
// agent's terminal. The hub therefore marks the row "dispatched" before the
// real delivery attempt. When the buffer later fails to deliver (container
// gone, tmux exec error), the broker reports the hub message IDs back through
// POST /api/v1/runtime-brokers/{id}/message-failures so the row can be moved
// to "failed" instead of silently remaining "dispatched".
//
// The hub message ID is carried to the broker out-of-band via the request
// context (never via client-controllable StructuredMessage fields), so only
// hub code paths that explicitly opt in can cause a row to be reported on.

type dispatchMessageIDKey struct{}

// withDispatchMessageID attaches the persisted hub message ID to ctx so that
// broker clients include it on the wire as MessageRequest.message_id.
func withDispatchMessageID(ctx context.Context, messageID string) context.Context {
	if messageID == "" {
		return ctx
	}
	return context.WithValue(ctx, dispatchMessageIDKey{}, messageID)
}

// dispatchMessageIDFromContext returns the hub message ID attached with
// withDispatchMessageID, or "" if none.
func dispatchMessageIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(dispatchMessageIDKey{}).(string)
	return id
}

// maxMessageFailuresPerReport bounds the work a single report can trigger.
//
// Failures are applied sequentially (one GetMessage/GetAgent/markFailed per
// entry): the store has no batch dispatch-state update, and reports are small
// in practice. The runtime broker sends one report per failed buffered
// message as flushes fail, so failures trickle in rather than arriving in
// bulk. The cap keeps a single request's worst-case cost low; a broker with
// more to report can split it across requests.
const maxMessageFailuresPerReport = 50

const (
	messageFailureCodeAwaitingSession       = "awaiting_session"
	messageFailureReasonNotReady            = "not_ready"
	messageFailureReasonContainerNotRunning = "container_not_running"
)

// Hold-until-session bounds (ptone/scion#7881; H2 confirmed). Variables so
// tests can exercise bounds without waiting minutes.
var (
	messageHoldTTL                 = 10 * time.Minute
	defaultMessageReadyHoldTTL     = 5 * time.Minute
	minMessageReadyHoldTTL         = 90 * time.Second
	defaultMessageSuspendedHoldTTL = 10 * time.Minute
	maxMessageSuspendedHoldTTL     = 15 * time.Minute
	maxHoldBufferAge               = 10 * time.Minute
	messageHoldMaxProofAge         = 2 * time.Minute
	maxHeldMessagesPerAgent        = 10
	hubConduitDeliverRuntimes      = map[string]bool{
		"cloudrun":           true,
		"cloudrun-instances": true,
	}
)

// maxHoldBufferAgeForServer returns the non-sliding episode age window for an
// agent's held-message buffer: maxHoldBufferAge (default 10m), raised to
// server.hub.message_ready_hold when explicitly configured above it.
func maxHoldBufferAgeForServer(s *Server) time.Duration {
	age := maxHoldBufferAge
	if readyTTL := s.messageReadyHoldTTL(); readyTTL > age {
		age = readyTTL
	}
	return age
}

// messageReadyHoldTTL returns the configured TTL for hold_kind=ready messages
// (server.hub.message_ready_hold, default 5m, floor 90s; ptone/scion#10319).
func (s *Server) messageReadyHoldTTL() time.Duration {
	if s != nil && s.config.MessageReadyHold > 0 {
		if s.config.MessageReadyHold < minMessageReadyHoldTTL {
			return minMessageReadyHoldTTL
		}
		return s.config.MessageReadyHold
	}
	return defaultMessageReadyHoldTTL
}

// messageSuspendedHoldTTL returns the configured TTL for hold_kind=suspended
// messages (default 24h, capped at 48h; ptone/scion#8363).
func (s *Server) messageSuspendedHoldTTL() time.Duration {
	if s != nil && s.config.MessageSuspendedHold > 0 {
		if s.config.MessageSuspendedHold > maxMessageSuspendedHoldTTL {
			return maxMessageSuspendedHoldTTL
		}
		return s.config.MessageSuspendedHold
	}
	return defaultMessageSuspendedHoldTTL
}

// messageDeliveryFailure is one failed delivery reported by a broker.
type messageDeliveryFailure struct {
	MessageID string                 `json:"messageId"`
	AgentID   string                 `json:"agentId,omitempty"`
	ProjectID string                 `json:"projectId,omitempty"`
	Code      string                 `json:"code,omitempty"`
	Reason    string                 `json:"reason,omitempty"`
	ReadyDiag *tmuxdeliver.ReadyDiag `json:"readyDiag,omitempty"`
}

// messageDeliveryConfirmation is one delivery outcome reported by a broker
// (ptone/scion#9015, #4484 / #9749). Outcome fields are optional and additive.
type messageDeliveryConfirmation struct {
	MessageID string `json:"messageId"`
	AgentID   string `json:"agentId,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Stage     string `json:"stage,omitempty"`
	Verified  *bool  `json:"verified,omitempty"`
	Verify    string `json:"verify,omitempty"`
	Attempts  int    `json:"attempts,omitempty"`
}

// messageDeliveryFailuresRequest is the body of a message-failures report.
type messageDeliveryFailuresRequest struct {
	Failures []messageDeliveryFailure `json:"failures"`
	// Deliveries are hub messages whose session injection succeeded on the
	// broker (ptone/scion#9015). Optional and additive for mixed-version hubs.
	Deliveries []messageDeliveryConfirmation `json:"deliveries,omitempty"`
	// AttachmentOutcomes are the per-file outcomes of attachment deliveries
	// (ptone/scion#4596); logged and counted only.
	AttachmentOutcomes []attachmentDeliveryOutcome `json:"attachmentOutcomes,omitempty"`
}

// attachmentDeliveryOutcome is one file's delivery outcome reported by a
// broker.
type attachmentDeliveryOutcome struct {
	MessageID    string `json:"messageId"`
	AgentID      string `json:"agentId,omitempty"`
	AttachmentID string `json:"attachmentId,omitempty"`
	Outcome      string `json:"outcome"`
	Reason       string `json:"reason,omitempty"`
}

// attachmentOutcomeCounter counts the attachment delivery outcomes brokers
// report, by key (attachmentOutcomeKey).
type attachmentOutcomeCounter struct {
	mu     sync.Mutex
	counts map[string]int64
}

// Inc adds one to key.
func (c *attachmentOutcomeCounter) Inc(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[key]++
}

// Snapshot returns a copy of the counts.
func (c *attachmentOutcomeCounter) Snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.counts))
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}

// attachmentDeliveryOutcomes counts the attachment delivery outcomes
// brokers report, by outcome and reason (ptone/scion#4596). It stays
// unexported until a metrics collector reads it.
var attachmentDeliveryOutcomes = &attachmentOutcomeCounter{counts: map[string]int64{}}

// maxAttachmentOutcomesPerReport bounds the outcomes one report logs.
const maxAttachmentOutcomesPerReport = 100

// messageDeliveryFailuresResponse reports how many rows were updated.
type messageDeliveryFailuresResponse struct {
	Marked    int `json:"marked"`
	Delivered int `json:"delivered,omitempty"`
	Held      int `json:"held,omitempty"`
	Ignored   int `json:"ignored"`
}

// handleBrokerMessageFailures processes a broker's report of messages that
// were accepted into its delivery buffer but could not be delivered.
//
// Only the broker itself may report, and only for messages whose recipient
// agent is assigned to that broker. Rows not in pending, dispatched,
// delivering or partial state are left untouched, so a report can never
// resurrect or overwrite a terminal state set by the hub (delivered,
// failed, deferred, no_recipient).
func (s *Server) handleBrokerMessageFailures(w http.ResponseWriter, r *http.Request, brokerID string) {
	ctx := r.Context()

	brokerIdent := GetBrokerIdentityFromContext(ctx)
	if brokerIdent == nil || brokerIdent.BrokerID() != brokerID {
		logAuthzDenial(r, GetIdentityFromContext(ctx), Resource{Type: permissions.ResourceBroker, ID: brokerID}, ActionUpdate,
			"message-failures may only be reported by the broker itself")
		Forbidden(w)
		return
	}

	var req messageDeliveryFailuresRequest
	if !decodeJSONWithLimit(w, r, maxBrokerSignedJSONBodySize, brokerSignedBodyTooLargeMsg, &req) {
		return
	}
	if len(req.Failures) > maxMessageFailuresPerReport {
		BadRequest(w, "too many failures in one report")
		return
	}
	if len(req.Deliveries) > maxMessageFailuresPerReport {
		BadRequest(w, "too many deliveries in one report")
		return
	}
	for _, f := range req.Failures {
		if f.Code != "" && f.Code != messageFailureCodeAwaitingSession {
			BadRequest(w, "invalid failure code")
			return
		}
	}
	if len(req.AttachmentOutcomes) > maxAttachmentOutcomesPerReport {
		BadRequest(w, "too many attachment outcomes in one report")
		return
	}
	for _, o := range req.AttachmentOutcomes {
		key := attachmentOutcomeKey(o)
		attachmentDeliveryOutcomes.Inc(key)
		s.messageLog.Info("attachment delivery outcome", "broker_id", brokerID, "message_id", o.MessageID,
			"agent_id", o.AgentID, "attachment_id", o.AttachmentID, "outcome", o.Outcome, "reason", o.Reason)
	}

	resp := messageDeliveryFailuresResponse{}
	notReadyRecorded := make(map[string]*store.ReadinessStreak)
	for _, f := range req.Failures {
		switch s.applyBrokerMessageFailureOutcomeWithStreak(ctx, brokerID, f, notReadyRecorded) {
		case brokerFailureMarked:
			resp.Marked++
		case brokerFailureHeld:
			resp.Held++
		default:
			resp.Ignored++
		}
	}
	for _, d := range req.Deliveries {
		if s.applyBrokerMessageDeliveryOutcome(ctx, brokerID, d) {
			resp.Delivered++
		} else {
			resp.Ignored++
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

type brokerFailureOutcome int

const (
	brokerFailureIgnored brokerFailureOutcome = iota
	brokerFailureMarked
	brokerFailureHeld
)

// agentUsesConduitDelivery reports whether target's runtime uses Conduit
// deliver-message rather than exec. Checks recorded Runtime first, falling
// back to PinnedRuntimeTargetType and broker runtime resolution while an
// agent is still starting before its first heartbeat.
func (s *Server) agentUsesConduitDelivery(ctx context.Context, agent *store.Agent) bool {
	if agent == nil {
		return false
	}
	rt := strings.ToLower(strings.TrimSpace(agent.Runtime))
	if rt == "" {
		rt = strings.ToLower(strings.TrimSpace(agent.PinnedRuntimeTargetType))
	}
	if rt == "" && agent.RuntimeBrokerID != "" && s.store != nil {
		if b, err := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID); err == nil && b != nil {
			if flatCloudRunBroker(b) {
				return true
			}
			if b.RuntimeTarget != nil {
				if _, canonical := flatTargetTypeCheck(b.RuntimeTarget.Type); canonical && b.RuntimeTarget.Type != "" {
					rt = strings.ToLower(strings.TrimSpace(b.RuntimeTarget.Type))
				}
			} else if resolved := resolveAgentRuntime(agent, b); resolved != "" {
				rt = strings.ToLower(strings.TrimSpace(resolved))
			}
		}
	}
	return hubConduitDeliverRuntimes[rt]
}

// applyBrokerMessageFailureOutcome validates and applies one reported failure.
func (s *Server) applyBrokerMessageFailureOutcome(ctx context.Context, brokerID string, f messageDeliveryFailure) brokerFailureOutcome {
	return s.applyBrokerMessageFailureOutcomeWithStreak(ctx, brokerID, f, nil)
}

func (s *Server) applyBrokerMessageFailureOutcomeWithStreak(ctx context.Context, brokerID string, f messageDeliveryFailure, notReadyRecorded map[string]*store.ReadinessStreak) brokerFailureOutcome {
	if f.MessageID == "" {
		return brokerFailureIgnored
	}
	msg, err := s.store.GetMessage(ctx, f.MessageID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("message-failures: message lookup failed",
				"broker_id", brokerID, "message_id", f.MessageID, "error", err)
		}
		return brokerFailureIgnored
	}

	// Ownership: the recipient agent must be assigned to the reporting broker.
	// Always derive ownership from the stored msg.RecipientID; request body
	// agentId and projectId are informational only and never trusted.
	recipientAgentID := msg.RecipientID
	if recipientAgentID == "" || !strings.HasPrefix(msg.Recipient, "agent:") {
		return brokerFailureIgnored
	}
	agent, err := s.store.GetAgent(ctx, recipientAgentID)
	if err != nil || agent == nil || agent.RuntimeBrokerID != brokerID {
		slog.Warn("message-failures: broker reported failure for message it does not own",
			"broker_id", brokerID, "message_id", f.MessageID)
		return brokerFailureIgnored
	}

	// Hold-until-resume / ready CAS (ptone/scion#9593): when a broker reports
	// code=awaiting_session with reason=container_not_running for a provably
	// pre-paste async buffer flush failure, transition the pending/dispatched
	// row into durable hold instead of failing it:
	//   - If the agent is auto-suspending or suspended (any reason), hold with
	//     hold_kind=suspended (aligned with ptone/scion#8363) and trigger a
	//     background auto-wake when policy allows (AutoWakes + idle_suspend).
	//   - If the agent has already restarted (provisioning/starting/running
	//     and not auto-suspending), hold with hold_kind=ready (rebinding
	//     hold_launch_id to the new RunID) and immediately nudge redrive.
	//   - Otherwise (deleted, stopped/error/halted, held, or cap reached),
	//     fall through to FailUndeliveredMessage.
	var holdQueueLimitErr error
	isContainerNotRunning := f.Code == messageFailureCodeAwaitingSession &&
		strings.EqualFold(strings.TrimSpace(f.Reason), messageFailureReasonContainerNotRunning)
	if isContainerNotRunning &&
		(msg.DispatchState == store.MessageDispatchDispatched || msg.DispatchState == store.MessageDispatchPending) {
		autoSuspending := s.isHubAutoSuspending(agent)
		targetPhase := state.Phase(agent.Phase)
		var holdKind string
		var holdTTL time.Duration
		var outcomeJSON string
		switch {
		case autoSuspending || targetPhase == state.PhaseSuspended:
			holdKind = store.MessageHoldKindSuspended
			holdTTL = s.messageSuspendedHoldTTL()
		case heldMessageTargetPhaseEligible(agent.Phase):
			holdKind = store.MessageHoldKindReady
			holdTTL = s.messageReadyHoldTTL()
			outcomeJSON = `{"outcome":"not_ready","stage":"ready"}`
		}
		if holdKind != "" {
			finCtx, finCancel := finalizationContext(ctx)
			held, hErr := s.store.HoldMessageAwaitingSession(finCtx, store.HoldMessageParams{
				MessageID:       msg.ID,
				AgentID:         agent.ID,
				HoldTTL:         holdTTL,
				MaxHeld:         s.heldMessagesCap(),
				MaxBufferAge:    maxHoldBufferAgeForServer(s),
				HoldKind:        holdKind,
				DeliveryOutcome: outcomeJSON,
				RebindLaunchID:  true,
			})
			finCancel()
			if hErr != nil {
				if isHoldQueueLimitErr(hErr) {
					holdQueueLimitErr = hErr
					slog.Warn("message-failures: hold container_not_running rejected by queue limit",
						"broker_id", brokerID, "message_id", msg.ID, "agent_id", agent.ID, "hold_kind", holdKind, "error", hErr)
				} else {
					slog.Error("message-failures: hold container_not_running CAS failed",
						"broker_id", brokerID, "message_id", msg.ID, "agent_id", agent.ID, "hold_kind", holdKind, "error", hErr)
				}
			} else if held {
				if s.messageLog != nil {
					s.messageLog.Info("message held after async container_not_running flush failure",
						"message_id", msg.ID,
						"agent_id", agent.ID,
						"project_id", agent.ProjectID,
						"broker_id", brokerID,
						"hold_kind", holdKind,
					)
				}
				if holdKind == store.MessageHoldKindSuspended {
					if s.shouldQueueAutoWake(agent) {
						s.queueAutoWake(agent, autoWakeItem{
							key: "held-redrive:" + agent.ID,
							deliver: func(wctx context.Context, woken *store.Agent, stillInit bool) {
								if !stillInit {
									s.maybeScheduleHeldMessageRedriveIfReady(wctx, woken.ID)
								}
								s.maybeScheduleHeldMessageRedriveIfConnected(woken.ID)
							},
						})
					}
				} else {
					s.maybeScheduleHeldMessageRedriveIfReady(ctx, agent.ID)
					s.maybeScheduleHeldMessageRedriveIfConnected(agent.ID)
				}
				return brokerFailureHeld
			}
		}
	}

	// Hold-until-ready CAS (ptone/scion#10319, W3; design §3.2/§3.3): when a
	// broker reports code=awaiting_session with reason=not_ready (e.g.
	// in-container not_ready_timeout), hold the pending/dispatched row with
	// hold_kind=ready and the structured not_ready outcome on both exec and
	// Conduit runtimes.
	isNotReady := f.Code == messageFailureCodeAwaitingSession &&
		strings.EqualFold(strings.TrimSpace(f.Reason), messageFailureReasonNotReady)
	var readyReason, readyDetail string
	if isNotReady {
		readyReason, readyDetail = sanitizeReadyDiag(f.ReadyDiag)
	}
	if isNotReady && msg.DispatchState == store.MessageDispatchDelivering {
		// Another delivery attempt is already actively bound in /deliver; a
		// stale async not_ready report from an earlier attempt must never fail
		// or re-hold it (ptone/scion#11062).
		return brokerFailureIgnored
	}
	if isNotReady &&
		(msg.DispatchState == store.MessageDispatchDispatched || msg.DispatchState == store.MessageDispatchPending) {
		outcomeBytes, _ := json.Marshal(store.DeliveryOutcome{
			Outcome:     agentcontrol.OutcomeNotReady,
			Stage:       agentcontrol.StageReady,
			ReadyReason: readyReason,
		})
		finCtx, finCancel := finalizationContext(ctx)
		held, hErr := s.store.HoldMessageAwaitingSession(finCtx, store.HoldMessageParams{
			MessageID:       msg.ID,
			AgentID:         agent.ID,
			HoldTTL:         s.messageReadyHoldTTL(),
			MaxHeld:         s.heldMessagesCap(),
			MaxBufferAge:    maxHoldBufferAgeForServer(s),
			HoldKind:        store.MessageHoldKindReady,
			DeliveryOutcome: string(outcomeBytes),
		})
		finCancel()
		if hErr != nil {
			if isHoldQueueLimitErr(hErr) {
				holdQueueLimitErr = hErr
				slog.Warn("message-failures: hold awaiting ready rejected by queue limit",
					"broker_id", brokerID, "message_id", msg.ID, "agent_id", agent.ID, "error", hErr)
			} else {
				slog.Error("message-failures: hold awaiting ready CAS failed",
					"broker_id", brokerID, "message_id", msg.ID, "agent_id", agent.ID, "error", hErr)
			}
		} else if held {
			if s.messageLog != nil {
				s.messageLog.Info("message held awaiting agent readiness",
					"message_id", msg.ID,
					"agent_id", agent.ID,
					"project_id", agent.ProjectID,
					"broker_id", brokerID,
					"ready_reason", readyReason,
					"ready_detail", readyDetail,
				)
			}
			// Wait for a readiness/activity change or backoff rather than
			// immediately re-driving into an unready terminal (ptone/scion#11062).
			s.recordNotReadyBackoff(agent.ID)
			s.recordBrokerNotReadyStreakOnce(ctx, agent, readyReason, readyDetail, notReadyRecorded)
			return brokerFailureHeld
		}
	}

	// Hold-until-session CAS (ptone/scion#7881): only when the broker sent
	// code=awaiting_session, hold is enabled, the agent uses conduit delivery,
	// and the store CAS verifies a fresh hub-stamped no_session proof on a
	// dispatched row under the per-agent cap. Otherwise fall through and fail
	// the row as today.
	if f.Code == messageFailureCodeAwaitingSession &&
		msg.DispatchState == store.MessageDispatchDispatched &&
		s.conduitDeliverEnabled() &&
		s.agentUsesConduitDelivery(ctx, agent) {
		finCtx, finCancel := finalizationContext(ctx)
		held, hErr := s.store.HoldMessageAwaitingSession(finCtx, store.HoldMessageParams{
			MessageID:    msg.ID,
			AgentID:      agent.ID,
			MaxProofAge:  messageHoldMaxProofAge,
			HoldTTL:      messageHoldTTL,
			MaxHeld:      s.heldMessagesCap(),
			MaxBufferAge: maxHoldBufferAgeForServer(s),
		})
		finCancel()
		if hErr != nil {
			if isHoldQueueLimitErr(hErr) {
				holdQueueLimitErr = hErr
				slog.Warn("message-failures: hold awaiting_session rejected by queue limit",
					"broker_id", brokerID, "message_id", msg.ID, "agent_id", agent.ID, "error", hErr)
			} else {
				slog.Error("message-failures: hold awaiting_session CAS failed",
					"broker_id", brokerID, "message_id", msg.ID, "agent_id", agent.ID, "error", hErr)
			}
		} else if held {
			if s.messageLog != nil {
				s.messageLog.Info("message held awaiting conduit session",
					"message_id", msg.ID,
					"agent_id", agent.ID,
					"project_id", agent.ProjectID,
					"broker_id", brokerID,
				)
			}
			// If a conduit session advertising deliver-message connected in the
			// window between /deliver's 503 and this hold CAS committing (M-09),
			// trigger re-drive immediately rather than waiting for the 30s sweep.
			s.maybeScheduleHeldMessageRedriveIfConnected(agent.ID)
			return brokerFailureHeld
		}
	}

	switch msg.DispatchState {
	case store.MessageDispatchDispatched, store.MessageDispatchPending:
	case store.MessageDispatchPartial, store.MessageDispatchDelivering:
		// A conduit delivery that may have pasted (gap G5 of the v2.22
		// freeze): the row is failed and the sender told, as with a
		// partial exec delivery. delivery_id and delivery_outcome stay, so
		// a same-id /deliver still replays without calling the agent. A
		// delivered row is never failed.
	default:
		return brokerFailureIgnored
	}

	reason := sanitizeFailureReason(f.Reason)
	if holdQueueLimitErr != nil {
		if errors.Is(holdQueueLimitErr, store.ErrMessageHoldAgeExceeded) {
			reason = "agent message queue age limit exceeded"
		} else {
			reason = "agent message queue is full"
		}
	} else if isNotReady {
		reason = "agent harness did not become ready"
	} else if isContainerNotRunning {
		reason = "agent container is not running"
	} else if reason == "" {
		reason = "broker delivery failed after buffering"
	}
	// One conditional write decides (review R4): a /deliver finish racing
	// this report wins or loses atomically, a delivered row is never
	// failed, and the notices below go out only when this call made the
	// transition.
	finCtx, finCancel := finalizationContext(ctx)
	won, err := s.store.FailUndeliveredMessage(finCtx, msg.ID, reason)
	finCancel()
	if err != nil {
		slog.Error("message-failures: failed to mark message failed",
			"broker_id", brokerID, "message_id", msg.ID, "error", err)
		return brokerFailureIgnored
	}
	if !won {
		return brokerFailureIgnored
	}
	if s.messageLog != nil {
		logAttrs := []any{
			"message_id", msg.ID,
			"agent_id", agent.ID,
			"project_id", agent.ProjectID,
			"broker_id", brokerID,
			"reason", reason,
		}
		if isNotReady && (readyReason != "" || readyDetail != "") {
			logAttrs = append(logAttrs, "ready_reason", readyReason, "ready_detail", readyDetail)
		}
		s.messageLog.Warn("message delivery failed after broker acceptance; marked failed", logAttrs...)
	}

	noticeReason := reason
	if isNotReady {
		streak := s.recordBrokerNotReadyStreakOnce(ctx, agent, readyReason, readyDetail, notReadyRecorded)
		outcome := msg.DeliveryOutcome
		if readyReason != "" {
			outcome = &store.DeliveryOutcome{
				Outcome:     agentcontrol.OutcomeNotReady,
				Stage:       agentcontrol.StageReady,
				ReadyReason: readyReason,
			}
		}
		recipientSlug := agent.Slug
		if recipientSlug == "" {
			recipientSlug = strings.TrimPrefix(msg.Recipient, "agent:")
		}
		noticeReason = formatNotReadyReason(reason, outcome, streak, recipientSlug)
	}
	s.notifyStoredMessageSenderFailed(ctx, agent, msg, noticeReason)
	return brokerFailureMarked
}

func (s *Server) recordBrokerNotReadyStreakOnce(ctx context.Context, agent *store.Agent, reason, detail string, recorded map[string]*store.ReadinessStreak) *store.ReadinessStreak {
	if agent == nil {
		return nil
	}
	if recorded != nil {
		if st, seen := recorded[agent.ID]; seen {
			return st
		}
	}
	st := s.recordReadinessStreakNotReady(ctx, agent.ID, agent.RunID, reason, detail)
	if recorded != nil {
		recorded[agent.ID] = st
	}
	return st
}

// applyBrokerMessageDeliveryOutcome validates broker ownership and atomically
// transitions a pending/dispatched message row to delivered, pushing a live
// SSE update to human senders (ptone/scion#9015).
func (s *Server) applyBrokerMessageDeliveryOutcome(ctx context.Context, brokerID string, d messageDeliveryConfirmation) bool {
	if d.MessageID == "" {
		return false
	}
	msg, err := s.store.GetMessage(ctx, d.MessageID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("message-failures: delivery message lookup failed",
				"broker_id", brokerID, "message_id", d.MessageID, "error", err)
		}
		return false
	}

	// Ownership: the recipient agent must be assigned to the reporting broker.
	// Always derive ownership from the stored msg.RecipientID; request body
	// agentId and projectId are informational only and never trusted.
	recipientAgentID := msg.RecipientID
	if recipientAgentID == "" || !strings.HasPrefix(msg.Recipient, "agent:") {
		return false
	}
	agent, err := s.store.GetAgent(ctx, recipientAgentID)
	if err != nil || agent == nil || agent.RuntimeBrokerID != brokerID {
		slog.Warn("message-failures: broker reported delivery for message it does not own",
			"broker_id", brokerID, "message_id", d.MessageID)
		return false
	}

	switch msg.DispatchState {
	case store.MessageDispatchDispatched, store.MessageDispatchPending:
	default:
		return false
	}

	finCtx, finCancel := finalizationContext(ctx)
	defer finCancel()

	outcomeJSON := marshalBrokerDeliveryOutcome(d)
	switch d.Outcome {
	case "unconfirmed":
		won, err := s.store.MarkMessageUnconfirmed(finCtx, msg.ID, outcomeJSON)
		if err != nil {
			slog.Error("message-failures: failed to mark message unconfirmed",
				"broker_id", brokerID, "message_id", msg.ID, "error", err)
			return false
		}
		if !won {
			return false
		}
		if s.messageLog != nil {
			s.messageLog.Warn("message delivery unconfirmed by broker; marked partial",
				"message_id", msg.ID,
				"agent_id", agent.ID,
				"project_id", agent.ProjectID,
				"broker_id", brokerID,
				"attempts", d.Attempts,
			)
		}
		s.resetReadinessStreak(finCtx, agent.ID)
		s.notifyStoredMessageSenderPartial(finCtx, msg)
		return true
	case "", "delivered":
		won, err := s.store.MarkMessageDelivered(finCtx, msg.ID, outcomeJSON)
		if err != nil {
			slog.Error("message-failures: failed to mark message delivered",
				"broker_id", brokerID, "message_id", msg.ID, "error", err)
			return false
		}
		if !won {
			return false
		}
		if s.messageLog != nil {
			s.messageLog.Info("message delivery confirmed by broker; marked delivered",
				"message_id", msg.ID,
				"agent_id", agent.ID,
				"project_id", agent.ProjectID,
				"broker_id", brokerID,
			)
		}

		s.resetReadinessStreak(finCtx, agent.ID)
		s.notifyStoredMessageSenderDelivered(finCtx, msg)
		return true
	default:
		slog.Warn("message-failures: ignoring unknown broker delivery outcome",
			"broker_id", brokerID, "message_id", msg.ID, "outcome", d.Outcome)
		return false
	}
}

func marshalBrokerDeliveryOutcome(d messageDeliveryConfirmation) string {
	if d.Outcome == "" && d.Stage == "" && d.Verified == nil && d.Verify == "" && d.Attempts == 0 {
		return ""
	}
	out := store.DeliveryOutcome{
		Outcome:  d.Outcome,
		Stage:    d.Stage,
		Verified: d.Verified,
		Verify:   d.Verify,
		Attempts: d.Attempts,
	}
	if out.Outcome == "" {
		out.Outcome = "delivered"
	}
	b, err := json.Marshal(out)
	if err != nil || len(b) > 256 {
		return ""
	}
	return string(b)
}

// notifyStoredMessageSenderDelivered pushes a live SSE update to connected
// human browser clients after dispatch_state=delivered has committed.
func (s *Server) notifyStoredMessageSenderDelivered(ctx context.Context, msg *store.Message) {
	if msg == nil {
		return
	}
	if strings.HasPrefix(msg.Sender, "user:") && s.events != nil {
		cp := *msg
		cp.DispatchState = store.MessageDispatchDelivered
		s.events.PublishUserMessage(ctx, &cp, nil, nil, s.decisionResponseEventOption(ctx, &cp))
	}
}

// notifyStoredMessageSenderPartial pushes a live SSE update to connected
// human browser clients after dispatch_state=partial has committed, so web
// senders see the unconfirmed/partial state without refreshing.
func (s *Server) notifyStoredMessageSenderPartial(ctx context.Context, msg *store.Message) {
	if msg == nil {
		return
	}
	if strings.HasPrefix(msg.Sender, "user:") && s.events != nil {
		cp := *msg
		cp.DispatchState = store.MessageDispatchPartial
		cp.DeliveryStatus = store.DeliveryStatusUnconfirmed
		s.events.PublishUserMessage(ctx, &cp, nil, nil, s.decisionResponseEventOption(ctx, &cp))
	}
}

// notifyStoredMessageSenderFailed notifies an agent sender (via DELIVERY_FAILED
// notice) or connected human browser clients (via PublishUserMessage) after the
// stored message row's dispatch_state=failed write has already committed.
func (s *Server) notifyStoredMessageSenderFailed(ctx context.Context, agent *store.Agent, msg *store.Message, reason string) {
	if msg == nil || msg.Type == messages.TypeReactionNotice {
		return
	}
	// Tell an agent sender its message was not delivered, mirroring the
	// DELIVERY_FAILED notice sent for synchronous broker failures.
	if proxy := s.GetMessageBrokerProxy(); proxy != nil && strings.HasPrefix(msg.Sender, "agent:") && msg.SenderID != "" {
		var projectID, agentSlug string
		if agent != nil {
			projectID = agent.ProjectID
			agentSlug = agent.Slug
		} else {
			projectID = msg.ProjectID
			agentSlug = strings.TrimPrefix(msg.Recipient, "agent:")
		}
		proxy.publishDeliveryFailed(ctx, projectID, agentSlug, &messages.StructuredMessage{
			Sender:   msg.Sender,
			SenderID: msg.SenderID,
		}, errors.New(reason))
	}

	// A human sender has no terminal to inject a DELIVERY_FAILED notice
	// into. Instead, re-publish the message so any connected browser
	// showing this conversation gets the updated dispatch state pushed live
	// (rather than only on next reload) and renders the "Failed" delivery
	// badge the web chat client already supports for its own outbound
	// messages (ptone/scion#1866).
	if strings.HasPrefix(msg.Sender, "user:") && s.events != nil {
		cp := *msg
		cp.DispatchState = store.MessageDispatchFailed
		cp.DispatchFailureReason = &reason
		s.events.PublishUserMessage(ctx, &cp, nil, nil, s.decisionResponseEventOption(ctx, &cp))
	}

	// Scheduled message creator failure notification (ptone/scion#13099):
	// scheduled messages preserve Sender="scheduler" / SenderID="SCHEDULER" on
	// the wire; update the linked scheduled event and notify the schedule's
	// creator (rate-limited per (schedule_id, target_agent_id)) when
	// lifecycle.session_start_stall_detection is enabled.
	if s.experimentEnabled(experiments.SessionStartStallDetection) &&
		msg.Sender == "scheduler" && msg.SenderID == "SCHEDULER" && msg.ScheduledEventID != "" {
		notifyScheduledMessageCreatorFailed(ctx, s, agent, msg, reason)
	}
}

func notifyScheduledMessageCreatorFailed(ctx context.Context, s *Server, agent *store.Agent, msg *store.Message, reason string) {
	if s == nil || s.store == nil || msg == nil || msg.ScheduledEventID == "" {
		return
	}
	if msg.Type != messages.TypeSystem {
		return
	}
	if msg.ProjectID == "" {
		return
	}
	evt, err := s.store.GetScheduledEvent(ctx, msg.ScheduledEventID)
	if err != nil || evt == nil {
		return
	}
	if evt.ProjectID == "" || evt.ProjectID != msg.ProjectID {
		return
	}

	sanitizedReason := sanitizeFailureReason(reason)
	if evt.Status == store.ScheduledEventFired {
		if uerr := s.store.UpdateScheduledEventStatus(ctx, evt.ID, store.ScheduledEventFailed, evt.FiredAt, sanitizedReason); uerr != nil {
			slog.WarnContext(ctx, "scheduler delivery failure: failed to update linked scheduled event status",
				"event_id", evt.ID, "message_id", msg.ID, "error", uerr)
		}
	}

	creatorID := evt.CreatedBy
	if creatorID == "" {
		return
	}
	scheduleKey := evt.ScheduleID
	if scheduleKey == "" {
		scheduleKey = evt.ID
	}
	targetAgentID := msg.RecipientID
	if targetAgentID == "" && agent != nil {
		targetAgentID = agent.ID
	}
	projectID := evt.ProjectID
	if projectID == "" {
		projectID = msg.ProjectID
	}
	var agentSlug string
	if agent != nil && agent.Slug != "" {
		agentSlug = agent.Slug
	} else {
		agentSlug = strings.TrimPrefix(msg.Recipient, "agent:")
	}

	// Resolve creator before consuming the cooldown window so a missing,
	// deleted, or cross-project creator lookup does not burn the 1h bucket.
	var creatorAgent *store.Agent
	var creatorUser *store.User
	if evt.InitiatorPrincipalKind == "agent" || evt.InitiatorPrincipalKind == "" {
		if a, aerr := s.store.GetAgent(ctx, creatorID); aerr == nil && a != nil {
			if projectID != "" && a.ProjectID != projectID {
				return
			}
			// Skip self-callback DELIVERY_FAILED notices: a session-stalled
			// target agent cannot consume its own failure notice.
			if a.ID == targetAgentID {
				return
			}
			creatorAgent = a
		} else if evt.InitiatorPrincipalKind == "agent" {
			return
		}
	}
	if creatorAgent == nil {
		u, uerr := s.store.GetUser(ctx, creatorID)
		if uerr != nil || u == nil {
			return
		}
		creatorUser = u
	}

	if !s.holdRuntime().schedDeliveryFailCooldown.Allow(scheduleKey, targetAgentID, s.fireNotifyNow(), DefaultFireNotifyCooldown) {
		return
	}

	if creatorAgent != nil {
		if proxy := s.GetMessageBrokerProxy(); proxy != nil {
			proxy.publishDeliveryFailed(ctx, projectID, agentSlug, &messages.StructuredMessage{
				Sender:   "agent:" + creatorAgent.Slug,
				SenderID: creatorAgent.ID,
			}, errors.New(sanitizedReason))
		}
		return
	}

	noticeMsg := fmt.Sprintf("Scheduled message delivery failed to agent %q: %s", agentSlug, sanitizedReason)
	if werr := s.writeUserNotification(ctx, userNotice{
		Kind:             store.NotificationKindScheduleWakeFailed,
		ResourceType:     store.NotificationResourceScheduledEvent,
		ResourceID:       evt.ID,
		Status:           "DELIVERY_FAILED",
		ProjectID:        projectID,
		SubscriberUserID: creatorUser.ID,
		AgentID:          targetAgentID,
		Message:          noticeMsg,
	}); werr != nil {
		slog.WarnContext(ctx, "scheduler delivery failure: failed to write creator user notification",
			"event_id", evt.ID, "creator_id", creatorUser.ID, "error", werr)
	}
}

// notifyStoredMessageSenderUnconfirmed notifies an agent sender (via
// DELIVERY_UNCONFIRMED notice) or connected human browser clients (via
// PublishUserMessage with dispatchFailureCode=delivery_unconfirmed) after
// dispatch_state=failed has been committed for an ambiguous delivery outcome —
// either when ExpireAndListStuckPendingMessages expires a stuck pending row
// with store.MessageExpiredStuckPendingReason (ptone/scion#7405) or when a
// background auto-wake dispatch finalizes an ambiguous timeout/cancellation
// via FailUndeliveredMessage with dispatchOutcomeUnknownReason. In both cases
// delivery may have occurred, so unconfirmed wording tells the sender to check
// before resending.
func (s *Server) notifyStoredMessageSenderUnconfirmed(ctx context.Context, agent *store.Agent, msg *store.Message) {
	if msg == nil || msg.Type == messages.TypeReactionNotice {
		return
	}
	if proxy := s.GetMessageBrokerProxy(); proxy != nil && strings.HasPrefix(msg.Sender, "agent:") && msg.SenderID != "" {
		var agentSlug string
		if agent != nil && agent.Slug != "" {
			agentSlug = agent.Slug
		} else {
			agentSlug = strings.TrimPrefix(msg.Recipient, "agent:")
		}
		proxy.publishDeliveryUnconfirmed(ctx, agentSlug, &messages.StructuredMessage{
			Sender:   msg.Sender,
			SenderID: msg.SenderID,
		})
	}

	if strings.HasPrefix(msg.Sender, "user:") && s.events != nil {
		cp := *msg
		cp.DispatchState = store.MessageDispatchFailed
		reason := store.MessageExpiredStuckPendingReason
		cp.DispatchFailureReason = &reason
		s.events.PublishUserMessage(ctx, &cp, nil, nil, s.decisionResponseEventOption(ctx, &cp))
	}
}

// maxFailureReasonBytes bounds the broker-supplied failure reason that is
// stored on the message row and echoed to the sender.
const maxFailureReasonBytes = 512

// maxFailureReasonScanBytes bounds how much input sanitizeFailureReason
// scans. It matches the 64KiB cap already applied to broker error bodies,
// so dropped runes ahead of the real text (e.g. a long run of zero-width
// characters) cannot push that text out of the scanned window; the scan
// stops early once the output is full, so typical inputs cost no more.
const maxFailureReasonScanBytes = 64 << 10

// sanitizeFailureReason makes a broker-supplied reason safe to store and to
// deliver into another agent's terminal: invalid UTF-8 is dropped, and of
// the display-unsafe runes (isDisplayUnsafeRune: Cc, Cf, Zl, Zp) the line
// breaking and whitespace ones (LF, CR, TAB, NEL, U+2028, U+2029) become
// spaces while all others (ESC, BEL, NUL, C1 controls, bidi overrides and
// isolates, zero-width characters, BOM, ...) are removed. The result is
// truncated to maxFailureReasonBytes on a rune boundary.
func sanitizeFailureReason(reason string) string {
	// Bound the work on arbitrarily large input. A rune split by this cut
	// decodes as invalid UTF-8 and is dropped below.
	if len(reason) > maxFailureReasonScanBytes {
		reason = reason[:maxFailureReasonScanBytes]
	}
	var b strings.Builder
	b.Grow(min(len(reason), maxFailureReasonBytes))
	for i := 0; i < len(reason); {
		r, size := utf8.DecodeRuneInString(reason[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			continue // invalid UTF-8
		}
		if isDisplayUnsafeRune(r) {
			if !unicode.IsSpace(r) {
				continue
			}
			r = ' '
		}
		if b.Len()+utf8.RuneLen(r) > maxFailureReasonBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

var readyDiagReasonRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

// sanitizeReadyDiag validates and sanitizes an untrusted container-supplied
// ReadyDiag (design §4.3, ptone/scion#11376):
//   - detail is passed through sanitizeFailureReason and capped at
//     tmuxdeliver.MaxReadyDetailBytes (240 bytes) on a UTF-8 rune boundary.
//   - reason must match ^[a-z][a-z0-9_]{0,47}$; if it does not, it falls back
//     to tmuxdeliver.ReadyReasonPaneUnmatched when detail is non-empty, or is
//     dropped otherwise.
func sanitizeReadyDiag(d *tmuxdeliver.ReadyDiag) (reason, detail string) {
	if d == nil {
		return "", ""
	}
	if d.Detail != "" {
		detail = truncateUTF8Bytes(sanitizeFailureReason(d.Detail), tmuxdeliver.MaxReadyDetailBytes)
		detail = strings.TrimSpace(detail)
	}
	if readyDiagReasonRE.MatchString(d.Reason) {
		reason = d.Reason
	} else if detail != "" {
		reason = tmuxdeliver.ReadyReasonPaneUnmatched
	}
	return reason, detail
}

// attachmentOutcomeKey is the counter key of a reported outcome: one of a
// fixed set, so a report cannot add keys.
func attachmentOutcomeKey(o attachmentDeliveryOutcome) string {
	if o.Outcome == "delivered" {
		return "delivered"
	}
	switch o.Reason {
	case messaging.AttachmentReasonNotDownloaded, messaging.AttachmentReasonVerification, messaging.AttachmentReasonNotWritten:
		return "not_delivered: " + o.Reason
	}
	return "not_delivered: other"
}
