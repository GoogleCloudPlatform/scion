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
	"math"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// ---------------------------------------------------------------------------
// Agent DM Operation — typed input, result, and errors (#1688)
// ---------------------------------------------------------------------------
//
// ExecuteAgentDM is the single internal operation for agent-to-agent direct
// message delivery. Both the outbound handler (handleAgentOutboundMessage,
// deliveryAgentDM path) and the structured/inbound handler
// (handleAgentMessage, agent-to-agent path) route their DM branches
// through this operation.
//
// The operation consolidates:
//   - Aggregate send budget (rate limiting) — AC-2
//   - Message length validation — AC-3
//   - Authorization (mode + cross-project) — AC-3
//   - Foreign attachment rejection (#1687) — AC-3
//   - Attachment ingestion
//   - Message persistence
//   - SSE event publication
//   - Delivery text rendering
//   - Dispatch to target agent runtime
//   - Observer publication
//
// Adapters retain HTTP serialization, routing/conversation resolution,
// group/human routing, wake handling, mention processing, and notification
// subscription. These concerns are outside the core DM operation.

// AgentDMInput is the typed, normalized input for the shared agent DM
// operation. Adapters construct this from their respective request formats
// after resolving routing and conversation context.
type AgentDMInput struct {
	// SenderAgent is the agent originating the DM (freshly read from store).
	SenderAgent *store.Agent

	// SenderIdentity is the authenticated caller identity. Used for
	// authorization checks.
	SenderIdentity Identity

	// TargetAgent is the agent receiving the DM (freshly read from store).
	TargetAgent *store.Agent

	// Msg is the plain text message body.
	Msg string

	// Plain requests that the target agent's runtime receive the message
	// body verbatim, submitted normally (Enter), with no envelope.
	// Hub-set delivery option (from trigger/scheduled payloads and AgentDM).
	Plain bool

	// Type is the message type (e.g. "input-needed", "instruction").
	// Used for rate limit class derivation. The type-class reservation
	// system is preserved: the aggregate ceiling is always charged, so
	// relabelling traffic cannot buy extra allowance.
	Type string

	// Urgent requests priority delivery to the target agent.
	Urgent bool

	// Interrupt requests that the target agent's harness be interrupted
	// before delivery (structured/inbound path only).
	Interrupt bool

	// Attachments are file paths for attachment ingestion. Cross-project
	// DMs reject non-empty attachments before ingestion.
	Attachments []string

	// AttachRefs are the attachments stored as artifacts the sender
	// named by id (attachment_ids), validated by the adapter
	// (validateAttachmentIDs) and built by newArtifactAttachmentRef. They
	// are bound to this message once it is stored (ptone/scion#4596). They
	// carry no host path, so the cross-project path refusal (ptone/scion#1687) does
	// not apply to them.
	AttachRefs []AttachmentRef

	// Deliveries, for a copy of another message (a mention copy),
	// are the bound attachments of that primary message, delivered into the
	// target's home with this copy. Ignored when AttachRefs is set.
	Deliveries []messages.AttachmentDelivery

	// Metadata is the message metadata map.
	Metadata map[string]string

	// ConversationID is the resolved conversation UUID. May be empty when
	// conversation resolution was skipped.
	ConversationID string

	// ConvResult holds the full conversation metadata when resolution
	// succeeded. Nil when conversation resolution was skipped or failed.
	ConvResult *messaging.ConversationResult

	// Asserted is true when the caller supplied an explicit conversation_id
	// that was authorized. False for derived conversations.
	Asserted bool

	// Channel is the delivery channel (e.g. "web", "discord").
	Channel string

	// ThreadID is the thread/DM key for the message.
	ThreadID string

	// ProjectID is the project context for the message store record.
	// Adapters set this from their own convention (sender's or target's
	// project, depending on the path).
	ProjectID string

	// GroupID correlates group-set messages in the store. Empty for
	// direct 1:1 DMs.
	GroupID string

	// ReplyToMessageID is an optional validated parent message ID (UUID) in
	// the same conversation that this message replies to. Empty when omitted.
	ReplyToMessageID string

	// Wake requests that the target agent be resumed from a suspended
	// state before message delivery. When true and the target is
	// suspended, the operation resumes the agent and waits for readiness
	// before dispatching. Wake runs after all admission checks so that
	// denied requests cannot resume an agent (#1691 AC-2).
	Wake bool

	// BeforeWake, when set, runs once the admission checks have passed and
	// right before the wake, so an HTTP adapter can extend its response
	// write deadline over the resume and readiness wait (ptone/scion#4178).
	BeforeWake func()

	// SkipPhaseGate bypasses the target-phase admission check (Phase 1b)
	// that otherwise rejects delivery to a non-running target when Wake is
	// false. It has effect ONLY when Type is messages.TypeMention and Wake
	// is false — set it only from the agent mention fan-out path
	// (agent_mention_fanout.go), never from a primary send. Every other
	// admission check (rate budget, message length, authorization, foreign
	// attachment rejection, dispatch availability) and every side
	// effect (persistence, SSE, audit, dispatch) is unaffected: a mention to
	// a non-running agent — stopped, suspended, errored, or any other
	// not-yet-running phase (created, provisioning, starting, etc.) — still
	// gets its row and a buffered dispatch attempt, matching how
	// processMentions and chat v2 secondaries have always treated
	// unreachable mention recipients: they dispatch through the broker
	// without ever checking phase at all, relying on the broker to buffer,
	// for every non-running phase alike. There is no product reason to
	// distinguish stopped/suspended/errored from any other non-running
	// phase here — an agent that merely hasn't finished starting yet is
	// exactly as unable to see the mention right now as a stopped one.
	SkipPhaseGate bool

	// AttachmentAddressee is the attachment addressee row the caller
	// recorded for this delivery (recordAttachmentAddressee), or "". The
	// caller settles it from the result, except on AgentDMWakeQueued:
	// then the background wake settles it when it delivers or fails.
	AttachmentAddressee string

	// RecordLogged reports that the adapter already wrote this message's
	// record to the message log (or writes it via OnAdmitted). When set, the
	// operation does not write another at step 8c.
	RecordLogged bool

	// OnAdmitted, when set, runs once Phase 1 and Phase 1b admission and
	// phase checks have passed and right before Phase 2 side effects, so an
	// HTTP adapter can log its acceptance record ("message received for
	// delivery") only after validation succeeds (ptone/scion#4650).
	OnAdmitted func()

	// Unexported copy-provenance and pre-effect mention fields (M3 Slice B).
	// copyIntent is the sole mode discriminator: set to true ONLY by
	// deliverAgentMentionCopy (enforced by TestCopyIntent_ASTGuard).
	copyIntent                bool
	copyFanoutCopy            bool
	copyAdmission             *derivedAdmission
	copyBoundAttachmentCount  int
	copyParentMessageID       string
	mentionExplicit           []string
	mentionParentConv         *messaging.ConversationResult
	mentionParentConvVerified bool
	mentionHumanMembers       []chatMemberEntry
}

// AgentDMOutcome enumerates the possible delivery result states.
// The contract distinguishes accepted, failed, and ambiguous delivery;
// no API claims exactly-once or automatic replay (AC-5).
type AgentDMOutcome string

const (
	// AgentDMAccepted: message persisted and broker/managed-runtime
	// accepted the dispatch. The message row is in "dispatched" state.
	// API wording is "dispatched" — does not promise harness consumption.
	AgentDMAccepted AgentDMOutcome = "accepted"

	// AgentDMWakeQueued: the target is auto-wake eligible (auto_wake.go)
	// and the message was persisted as pending; it is dispatched after a
	// background wake, or marked failed if the wake fails. Only a mention
	// from the fan-out (SkipPhaseGate) gets it.
	AgentDMWakeQueued AgentDMOutcome = "wake_queued"

	// AgentDMFailed: a pre-flight check failed (rate limit, authorization,
	// validation, attachment rejection), persistence failed, or dispatch
	// was definitively rejected. Pre-flight failures produce no side
	// effects; post-persistence failures persist the "failed" state on
	// the message row and return non-2xx with the message ID.
	AgentDMFailed AgentDMOutcome = "failed"

	// AgentDMAmbiguous: message was persisted and dispatch may or may not
	// have succeeded — e.g. a dispatch deadline expired mid-flight (row
	// finalized as "failed" unless already "delivered", ptone/scion#5111),
	// or the broker accepted the message and the MarkMessageDispatched CAS
	// failed (row still "pending"). Callers must NOT assume delivery and
	// must NOT automatically replay. No blind retry guidance is returned.
	AgentDMAmbiguous AgentDMOutcome = "ambiguous"

	// AgentDMDeferred: the target agent is mid-`scion reincarnate` (design
	// agent-reincarnate §3.7, migration gate). The message was persisted
	// with DispatchState "deferred" — visible in conversation history and
	// on the new generation's catch-up — but dispatch was deliberately
	// never attempted. Not a failure: callers should tell the sender the
	// message is saved and will be seen on catch-up, not that it failed.
	AgentDMDeferred AgentDMOutcome = "deferred"
)

// AgentDMResult is the typed result of the shared agent DM operation.
type AgentDMResult struct {
	// Outcome is the delivery result state.
	Outcome AgentDMOutcome

	// Held is true when the message was persisted and placed in an
	// awaiting_session hold (for example hold_kind=ready after a wake
	// readiness timeout; ptone/scion#10319, or hold_kind=suspended when
	// queued for a suspended agent; ptone/scion#8363).
	Held bool

	// HoldKind records the hold kind when Held is true (e.g. "suspended", "ready").
	HoldKind string

	// MessageID is the persisted message's UUID. Empty when Outcome is
	// AgentDMFailed (no persistence occurred).
	MessageID string

	// Recipient is the wire-format recipient (e.g. "agent:my-agent").
	Recipient string

	// RecipientID is the target agent's UUID.
	RecipientID string

	// ConversationID is the conversation the message was persisted in.
	// Empty when conversation resolution was skipped or failed.
	ConversationID string

	// DispatchErr is non-nil when Outcome is AgentDMAmbiguous. It
	// captures the dispatch failure reason for logging/diagnostics.
	// Callers should NOT expose this to end users.
	DispatchErr error

	// ArtifactWarning is set when artifact references the request named
	// were not attached (admitMessageArtifacts).
	ArtifactWarning string

	// AttachmentWarnings lists the attachments the hub could not record
	// (ptone/scion#3667). The message was still sent; adapters return these
	// to the sender as an additive response field.
	AttachmentWarnings []AttachmentWarning

	// BoundAttachments are the artifact attachments bound to the message
	// (ptone/scion#4596): the references of AttachRefs that bound.
	BoundAttachments []AttachmentRef

	// Unexported pre-resolved mention plan and derived copy admission handed
	// back to E3a/E3b adapters so delivery consumes the exact set planned by
	// the origin gate without re-resolving (M3 Slice B, Contract §6).
	copyPlan      *resolvedMentionPlan
	copyAdmission *derivedAdmission
}

// AgentDMError is a typed error from the shared DM operation. It carries
// enough information for adapters to render the appropriate HTTP response
// without re-evaluating the failure.
type AgentDMError struct {
	// Code is the machine-readable error code (e.g. ErrCodeRateLimited).
	Code string

	// Message is the human-readable error description.
	Message string

	// HTTPStatus is the appropriate HTTP status code for this error.
	HTTPStatus int

	// Details is an optional map of structured error metadata.
	Details map[string]interface{}

	// RetryAfter is set when the error is a rate-limit rejection.
	// Adapters should set the Retry-After header to this duration.
	RetryAfter time.Duration

	// StandingRefused reports whether a startGate standing check (a held
	// agent, held ancestor, or root user out of standing) refused a wake.
	StandingRefused bool
}

func (e *AgentDMError) Error() string { return e.Message }

// ExecuteAgentDM is the single internal operation for agent-to-agent DM
// delivery. It performs all admission checks before any side effects, then
// persists, publishes, and dispatches the message.
//
// Returns (*AgentDMResult, nil) on success or ambiguous delivery, or
// (nil, *AgentDMError) on pre-flight failure.
func (s *Server) ExecuteAgentDM(ctx context.Context, input *AgentDMInput) (dmRes *AgentDMResult, dmErr *AgentDMError) {
	var (
		dmPolicyRes h2PolicyOutcome
		dmCopyPlan  *resolvedMentionPlan
	)
	defer func() {
		if dmPolicyRes.copyAdmission != nil {
			if dmRes != nil && dmErr == nil {
				dmRes.copyPlan = dmCopyPlan
				dmRes.copyAdmission = dmPolicyRes.copyAdmission
			} else {
				dmPolicyRes.copyAdmission.Close()
			}
		} else if dmRes != nil && dmErr == nil && dmCopyPlan != nil {
			dmRes.copyPlan = dmCopyPlan
		}
	}()
	// ── Phase 0: Input validation ───────────────────────────────────────
	// Guard against nil pointer dereferences from malformed caller input.
	if input == nil || input.SenderAgent == nil || input.TargetAgent == nil || input.SenderIdentity == nil {
		return nil, &AgentDMError{
			Code:       ErrCodeValidationError,
			Message:    "ExecuteAgentDM: required input fields (input, SenderAgent, TargetAgent, SenderIdentity) must not be nil",
			HTTPStatus: http.StatusBadRequest,
		}
	}
	if isReservedSystemChannel(input.Channel) {
		dmErr := &AgentDMError{
			Code:       ErrCodeValidationError,
			Message:    fmt.Sprintf("channel %q is reserved for internal use", input.Channel),
			HTTPStatus: http.StatusBadRequest,
		}
		LogDMAdmission(DMAuditEntryForDenial(input, ErrCodeValidationError, "reserved channel"))
		return nil, dmErr
	}

	// ── Phase 1: Admission checks (no side effects) ─────────────────────
	// All checks must pass before any content/lifecycle effects (AC-3).

	// 1. Rate limit — the agent's send budget (AC-2).
	rateLimitDecision := s.chatSendLimiter.Allow(input.SenderAgent.ID, chatSenderAgent)
	if !rateLimitDecision.Allowed {
		seconds := int(math.Ceil(rateLimitDecision.RetryAfter.Seconds()))
		dmErr := &AgentDMError{
			Code: ErrCodeRateLimited,
			Message: fmt.Sprintf("send rate limit exceeded (%d messages per minute); retry in %ds",
				int(rateLimitDecision.Limit), seconds),
			HTTPStatus: http.StatusTooManyRequests,
			RetryAfter: rateLimitDecision.RetryAfter,
		}
		// Audit: body-free denial record (#1690).
		LogDMAdmission(DMAuditEntryForDenial(input, ErrCodeRateLimited, dmErr.Message))
		return nil, dmErr
	}

	// 2. Message length validation.
	if msgLen := utf8.RuneCountInString(input.Msg); msgLen > messages.MaxMessageLength {
		dmErr := &AgentDMError{
			Code: ErrCodeValidationError,
			Message: fmt.Sprintf("message exceeds %d character limit (current: %d chars). Consider splitting into multiple messages using multiple scion message invocations",
				messages.MaxMessageLength, msgLen),
			HTTPStatus: http.StatusUnprocessableEntity,
		}
		// Audit: body-free denial record (#1690).
		LogDMAdmission(DMAuditEntryForDenial(input, ErrCodeValidationError, "message length exceeded"))
		return nil, dmErr
	}

	// 3. Authorization — mode + cross-project checks.
	allowed, reason, authDecision := s.authorizeAgentMessage(ctx, input.SenderIdentity, input.TargetAgent, false)
	if !allowed {
		denialCode := mapReasonToCode(reason)
		if authDecision != nil && authDecision.Code != "" {
			denialCode = string(authDecision.Code)
		}
		s.messageLog.Warn("agent DM authorization denied",
			"sender_id", input.SenderAgent.ID,
			"target_agent_id", input.TargetAgent.ID,
			"reason", reason,
			"denial_code", denialCode,
		)
		// Audit: body-free denial record with policy revisions (#1690).
		// CrossProject is derived from agent records by DMAuditEntryFromInput,
		// not from the decision — avoids relying on the authorization path
		// to set it.
		auditDecision := &MessageDecision{
			Allowed: false,
			Code:    MessageDenialCode(denialCode),
			Reason:  reason,
		}
		if authDecision != nil {
			auditDecision.HubPolicyRevision = authDecision.HubPolicyRevision
			auditDecision.ProjectPolicyRevision = authDecision.ProjectPolicyRevision
		}
		LogDMAdmission(DMAuditEntryFromInput(input, auditDecision))
		return nil, &AgentDMError{
			Code:       ErrCodeMessageDenied,
			Message:    "Message delivery denied",
			HTTPStatus: http.StatusForbidden,
			Details: map[string]interface{}{
				"reason":        denialCode,
				"senderMode":    input.SenderAgent.MessageMode,
				"recipientMode": input.TargetAgent.MessageMode,
			},
		}
	}

	// 4. Foreign attachment rejection (#1687).
	// Cross-project DMs are text-only until managed transfer is implemented.
	if len(input.Attachments) > 0 && input.SenderAgent.ProjectID != input.TargetAgent.ProjectID {
		// Audit: body-free denial record (#1690).
		LogDMAdmission(DMAuditEntryForDenial(input, string(MessageDenialCrossProjectAttachUnsupported),
			"cross-project attachment transfer not supported"))
		return nil, &AgentDMError{
			Code:       ErrCodeUnsupportedCapability,
			Message:    "cross-project attachment transfer is not supported; send text-only messages across projects",
			HTTPStatus: http.StatusUnprocessableEntity,
			Details: map[string]interface{}{
				"reason": string(MessageDenialCrossProjectAttachUnsupported),
			},
		}
	}

	// 4b. Raw keystroke delivery through messages has been removed. Message
	// ingresses reject a request carrying the retired raw field before this
	// function is reached (raw_tombstone.go); keystrokes use the keys route.

	// 5. Dispatch availability pre-check (#1689).
	// Verify dispatch infrastructure before persistence so that missing
	// dispatcher/broker does not leave orphaned pending rows or falsely
	// report success. This is a pre-flight check: managed-runtime backend
	// resolution and actual dispatch errors are handled post-persistence.
	if dmErr := s.checkDispatchAvailability(ctx, input); dmErr != nil {
		return nil, dmErr
	}

	// 5b. Message policy gate (origin mode) or derived admission verify (copy
	// mode) — M3 Slice B (Contract §§5B, 6, 8). Placed strictly after rate,
	// authz, foreign attachment rejection, and dispatch pre-check, and strictly
	// before migration and Phase 1b. Independent of wake/auto-suspend internals.
	if input.copyIntent {
		if s.experimentEnabled(experiments.MessagePolicies) {
			if admErr := s.verifyCopyAdmissionAtDelivery(ctx, input); admErr != nil {
				return nil, &AgentDMError{
					Code:       ErrCodeMessageDenied,
					Message:    admErr.Error(),
					HTTPStatus: http.StatusForbidden,
				}
			}
		}
	} else {
		dmCopyPlan = s.resolveMentionCopyTargets(ctx, agentMentionFanoutInput{
			Sender:                  input.SenderAgent,
			SenderIdent:             input.SenderIdentity,
			Primary:                 input.TargetAgent,
			Msg:                     input.Msg,
			Type:                    input.Type,
			Explicit:                input.mentionExplicit,
			ParentConv:              input.mentionParentConv,
			ParentConvVerified:      input.mentionParentConvVerified,
			ParentInlineAttachments: input.Attachments,
			Channel:                 input.Channel,
			HumanMembers:            input.mentionHumanMembers,
			HasPendingAttachments:   len(input.AttachRefs) > 0,
		})
		if s.experimentEnabled(experiments.MessagePolicies) {
			convKind := "direct"
			if input.ConvResult != nil && input.ConvResult.Kind == "group" {
				convKind = "group"
			}
			originSnap := h2FactSnapshot{
				surface:         messagepolicy.SurfaceAgentDM,
				projectID:       input.SenderAgent.ProjectID,
				senderID:        input.SenderAgent.ID,
				senderSlug:      input.SenderAgent.Slug,
				recipientKind:   "agent",
				recipientID:     input.TargetAgent.ID,
				recipientSlug:   input.TargetAgent.Slug,
				msgType:         input.Type,
				introBody:       input.Msg,
				msgBody:         input.Msg,
				urgent:          input.Urgent,
				attachmentCount: len(input.Attachments) + len(input.AttachRefs),
				convKind:        convKind,
				convID:          input.ConversationID,
			}
			var copyTargets []resolvedCopyTarget
			if dmCopyPlan != nil {
				copyTargets = dmCopyPlan.AuthorizedOrdered
			}
			var rej *originPolicyRejection
			dmPolicyRes, rej = s.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
				sender:                 input.SenderAgent,
				senderIdent:            input.SenderIdentity,
				requireActorCrossCheck: true,
				originSnap:             originSnap,
				copyTargets:            copyTargets,
				copyBody:               input.Msg,
				copyAttachmentCount:    len(input.AttachRefs) + len(input.Attachments),
				copyUrgent:             false,
				preloadedHumans:        input.mentionHumanMembers,
				humansLoaded:           input.mentionHumanMembers != nil,
			})
			if rej != nil {
				return nil, rej.toAgentDMError()
			}
		}
	}

	// Migration gate (design agent-reincarnate §3.7, Amendment A25 2a.2):
	// while the target is mid-`scion reincarnate`, the message is persisted
	// below (visible on catch-up) but never dispatched — the old container
	// may already be stopped and the new one may not be listening yet.
	// Computed here, before Phase 1b, so a migrating target — necessarily
	// non-"running" for most of the migration — skips both the wake attempt
	// (resuming a mid-migration agent makes no sense) and the ordinary
	// phase-conflict error below, in favor of the deferred outcome.
	deferred := reincarnationInFlight(input.TargetAgent)

	// ── Phase 1b: Hold check, then wake handling (#1691) ────────────────
	// A held target (ptone/scion#3433) is never dispatched to, whether or
	// not wake was requested (ptone/scion#6859): a mention is kept,
	// undispatched, like a migrating target; any other send is refused like
	// a suspended target, and is never woken. A lookup fault refuses.
	//
	// Wake runs after all admission checks so that denied, oversized, or
	// unauthorized requests cannot resume an agent (AC-2). Resume failure
	// or readiness timeout returns an explicit error and no message is
	// dispatched (AC-4).
	//
	// Auto-wake (ptone/scion#7826, auto_wake.go): a target the hub suspended
	// (shouldAutoWake) is woken as if Wake were set, without the lifecycle
	// permission check: the delivery authorization above suffices. A mention
	// from the fan-out cannot wait for a resume inside its budget, so it is
	// stored now and dispatched after a background wake (wakeQueued).
	// A target whose hub wake is already in flight (autoWakeAwait) is
	// waited for, then delivered to; a mention to it keeps today's
	// buffered dispatch, which a starting agent receives once up.
	autoWake := false
	wakeQueued := false
	wakeStillInitializing := false
	holdSuspended := false
	holdStarting := false
	if isShellAgent(input.TargetAgent) {
		return nil, shellAgentNotMessageableError(input.TargetAgent)
	}
	if !deferred {
		held, holdErr := s.agentHeld(ctx, input.TargetAgent.ID)
		mode := autoWakeNone
		if !held && holdErr == nil {
			mode = s.autoWakeModeOf(input.TargetAgent)
		}
		isFanoutMention := input.SkipPhaseGate && input.Type == messages.TypeMention
		claimActive := s.isHubAutoSuspending(input.TargetAgent)
		autoWake = mode == autoWakeResume || (mode == autoWakeAwait && (!isFanoutMention || claimActive))
		switch {
		case holdErr != nil:
			return nil, heldLookupFaultDMError()
		case held && input.SkipPhaseGate && input.Type == messages.TypeMention:
			deferred = true
		case held:
			return nil, heldTargetDMError(input.TargetAgent)
		case autoWake && isFanoutMention:
			wakeQueued = true
		case input.Wake || autoWake:
			if !autoWake {
				if denial := s.wakeResumeDenial(ctx, input.SenderIdentity, input.TargetAgent); denial != nil {
					LogDMAdmission(DMAuditEntryForDenial(input, denial.Code, denial.Message))
					return nil, denial
				}
			}
			if ctx.Err() != nil {
				return nil, requestEndedRefusal().dmError()
			}
			if input.BeforeWake != nil {
				input.BeforeWake()
			}
			// Detach from client cancellation once the wake starts so a
			// sender that disconnects or times out during a slow resume does
			// not abort persistence and delivery after the agent wakes
			// (ptone/scion#9757). Any tighter caller deadline is preserved.
			var cancelWakeSend context.CancelFunc
			ctx, cancelWakeSend = detachDMWakeSend(ctx)
			defer cancelWakeSend()
			endWakeDelivery := s.beginWakeDelivery(input.TargetAgent.ID)
			defer endWakeDelivery()
			wakeCtx := ctx
			if input.SenderAgent != nil && input.SenderAgent.Slug != "" {
				wakeCtx = withWakeResumeCause(wakeCtx, WakeResumeCause{Sender: "agent:" + input.SenderAgent.Slug})
			}
			if autoWake {
				// The hub's own wakes (other new work for this agent) are
				// routine and the sender cannot know about them: wait for
				// a start already in progress and deliver to it, instead
				// of keeping the message deferred (wakeOrAwaitStart).
				stillInit, dmErr, awaitErr := s.wakeOrAwaitStart(wakeCtx, input.TargetAgent)
				if dmErr != nil {
					return nil, dmErr
				}
				if awaitErr != nil {
					return nil, startInProgressDMError(input.TargetAgent, awaitErr)
				}
				if stillInit {
					wakeStillInitializing = true
				}
				break
			}
			wakeResult, wakeErr := s.wakeAgentForDMAuthorized(wakeCtx, input.TargetAgent, s.explicitWakeAuthorize(wakeCtx, input.SenderIdentity))
			if wakeErr != nil {
				if wakeErr.Code == ErrCodeForbidden {
					LogDMAdmission(DMAuditEntryForDenial(input, wakeErr.Code, wakeErr.Message))
				}
				return nil, wakeErr
			}
			if wakeResult != nil && wakeResult.Outcome == WakeDeferred {
				// Another start is in progress: keep the message, deferred.
				deferred = true
			}
			if wakeResult != nil && wakeResult.StillInitializing {
				wakeStillInitializing = true
			}
		case !input.SkipPhaseGate || input.Type != messages.TypeMention:
			// SkipPhaseGate applies only to mention deliveries — a non-mention
			// send always gets the phase gate, regardless of the flag, so a
			// caller cannot use it to bypass phase checks for a primary send.
			if !input.Wake && s.canQueueForSuspendedAgent(ctx, input.TargetAgent) {
				holdSuspended = true
			} else if !input.Wake && canQueueForStartingAgent(ctx, s, input.TargetAgent) {
				holdStarting = true
			} else if phaseErr := s.validateAgentDeliverable(input.TargetAgent); phaseErr != nil {
				return nil, phaseErr
			}
		default:
			// Fan-out mention to a non-auto-waking suspended or starting agent:
			// queue rather than attempting live broker dispatch (ptone/scion#8363, #11698).
			if !input.Wake && s.canQueueForSuspendedAgent(ctx, input.TargetAgent) {
				holdSuspended = true
			} else if !input.Wake && canQueueForStartingAgent(ctx, s, input.TargetAgent) {
				holdStarting = true
			}
		}
	}

	// ── Phase 2: Side effects ───────────────────────────────────────────
	if input.OnAdmitted != nil {
		input.OnAdmitted()
	}

	// Re-check shutdown after Phase 1b (which may have waited on a wake):
	// refuse with retryable 503 before ingesting attachments or persisting a
	// pending row that dispatchShutdownGate would immediately reject
	// (ptone/scion#7405).
	if s.ShuttingDown() {
		return nil, shuttingDownDMError("")
	}

	// 6. Attachment ingestion. Mention copies carry the parent's inline
	// attachment paths without re-ingesting them into the web chat store.
	var attachmentRefs []AttachmentRef
	var attachmentWarnings []AttachmentWarning
	if !input.copyIntent {
		attachmentRefs, attachmentWarnings = s.ingestAgentAttachments(ctx, input.ProjectID, input.SenderAgent.ID, input.Attachments)
	}

	// 7. Build store message.
	// DispatchState is set to "pending" — the message row is its own
	// durable dispatch intent. It transitions to "dispatched" only after
	// broker/managed-runtime acceptance (AC-1, #1689). For a migrating
	// target it is set to "deferred" instead, since dispatch (step 11
	// below) is deliberately skipped rather than merely pending.
	msgID := api.NewUUID()
	now := time.Now()

	initialDispatchState := store.MessageDispatchPending
	if deferred {
		initialDispatchState = store.MessageDispatchDeferred
	}

	var fanoutPrimaryID string
	if input.copyFanoutCopy && input.copyParentMessageID != "" {
		fanoutPrimaryID = input.copyParentMessageID
	}
	storeMsg := &store.Message{
		ID:               msgID,
		ProjectID:        input.ProjectID,
		Sender:           "agent:" + input.SenderAgent.Slug,
		SenderID:         input.SenderAgent.ID,
		Recipient:        "agent:" + input.TargetAgent.Slug,
		RecipientID:      input.TargetAgent.ID,
		Msg:              input.Msg,
		Type:             input.Type,
		Urgent:           input.Urgent,
		AgentID:          input.SenderAgent.ID,
		Channel:          input.Channel,
		ConversationID:   input.ConversationID,
		GroupID:          input.GroupID,
		ReplyToMessageID: input.ReplyToMessageID,
		CreatedAt:        now,
		DispatchState:    initialDispatchState,
		FanoutCopy:       input.copyFanoutCopy,
		FanoutPrimaryID:  fanoutPrimaryID,
	}

	// 7a. Stamp server-derived provenance (#1690).
	// SenderProjectID and RecipientProjectID are always derived from the
	// authoritative agent records, never from client-supplied metadata.
	StampProvenance(storeMsg, input.SenderAgent, input.TargetAgent)

	// 7b. Build structured message for dispatch and observer publication.
	structuredMsg := &messages.StructuredMessage{
		Version:              messages.Version,
		Timestamp:            storeMsg.CreatedAt.UTC().Format(time.RFC3339),
		Sender:               storeMsg.Sender,
		SenderID:             storeMsg.SenderID,
		Recipient:            storeMsg.Recipient,
		RecipientID:          storeMsg.RecipientID,
		Msg:                  storeMsg.Msg,
		Type:                 storeMsg.Type,
		Plain:                input.Plain,
		Urgent:               storeMsg.Urgent,
		Attachments:          input.Attachments,
		Channel:              input.Channel,
		Metadata:             input.Metadata,
		ConversationID:       input.ConversationID,
		ConversationAsserted: input.Asserted,
	}

	// #2257 step 7b (design auto-offload-large-dm §4.2 item 1): strip
	// hub-reserved offload metadata keys before this StructuredMessage is
	// rendered or dispatched, so a client can never spoof
	// body_offloaded/body_chars/body_sha256. This covers the outbound
	// endpoint, the handleAgentMessage agent fork, and #2083's agent mention
	// fan-out (fanOutAgentMentions builds fresh metadata anyway, so this is
	// a no-op on that path).
	//
	// admitMessageArtifacts performs that strip and then re-adds only the
	// artifact references the sender can read under its own request
	// credential (ptone/scion#3222).
	var artifactRefs []artifacts.MessageRef
	var artifactWarning string
	structuredMsg.Metadata, artifactRefs, artifactWarning = s.admitMessageArtifacts(ctx, structuredMsg.Metadata,
		directAgentRecipient(input.TargetAgent, input.GroupID))
	structuredMsg.ArtifactRefsAdmitted = len(artifactRefs) > 0

	// Stamp attachment metadata onto the structured message.
	if encoded, ok := attachmentRefsMetadata(attachmentRefs); ok {
		if structuredMsg.Metadata == nil {
			structuredMsg.Metadata = make(map[string]string, 1)
		}
		structuredMsg.Metadata[attachmentsMetadataKey] = encoded
	}

	// 8. Persist message (AC-3: CreateMessage failure prevents dispatch).
	if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
		s.messageLog.Error("agent DM: failed to persist message", "error", err)
		return nil, persistFailedDMError()
	}
	if input.copyIntent {
		if input.copyParentMessageID != "" {
			via := "mention"
			if input.Metadata != nil && input.Metadata["mention_position"] == "default_agent" {
				via = "default-agent"
			}
			s.recordMessageRecipient(ctx, input.copyParentMessageID, input.TargetAgent.ID, via)
		}
	} else {
		s.recordMessageRecipient(ctx, storeMsg.ID, input.TargetAgent.ID, "direct")
	}
	s.logMessageEnteredPending(pendingPathAgentDM, storeMsg)
	s.recordAdmittedH2PolicyDecisions(ctx, &dmPolicyRes, msgID)

	// Post-persist and post-policy chat trigger emission for agent mention copy
	// units (copyIntent=true). Agent-originated DMs (copyIntent=false) never
	// emit direct chat trigger events (only native user->agent DMs do).
	if input.copyIntent && storeMsg.ConversationID != "" && input.ProjectID != "" {
		via := "body-mention"
		if input.Metadata != nil && input.Metadata["mention_position"] == "default_agent" {
			via = "default-agent"
		}
		s.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
			ProjectID:       input.ProjectID,
			ConversationID:  storeMsg.ConversationID,
			MessageID:       storeMsg.ID,
			CreatedAt:       storeMsg.CreatedAt,
			MessageType:     storeMsg.Type,
			Body:            storeMsg.Msg, // [D2]: persisted Msg
			Urgent:          storeMsg.Urgent,
			AttachmentCount: len(input.Attachments),
			ArtifactCount:   len(input.Deliveries),
			SenderKind:      "agent", // arch-go-v1 pin (d): agent copies stay OriginAgent even when Delegated
			SenderID:        input.SenderAgent.ID,
			SenderSlug:      input.SenderAgent.Slug,
			SenderName:      input.SenderAgent.Name,
			SenderProjectID: input.SenderAgent.ProjectID,
			SenderAgent:     input.SenderAgent,
			RecipientKind:   "agent",
			RecipientID:     input.TargetAgent.ID,
			RecipientAgent:  input.TargetAgent, // arch-go-v1: ExecuteAgentDM copies set RecipientEnd
			Delegated:       isDelegatedAgentIdentity(input.SenderIdentity),
			DeliverySurface: "mention_delivery",
			DeliveryVia:     via,
			Copy:            true,
			FanoutCopy:      storeMsg.FanoutCopy,
			DedupKey:        storeMsg.FanoutPrimaryID,
		})
	}

	// 8. (cont.) Link ingested legacy attachments to the persisted message
	// before publishing SSE, matching the outbound and broker paths
	// (ptone/scion#3672).
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	linkAttachmentRefs(ctx, wcs, msgID, attachmentRefs, s.messageLog)
	if storeMsg.ReplyToMessageID != "" && wcs != nil {
		if err := wcs.SetMessageReplyTo(ctx, msgID, storeMsg.ReplyToMessageID); err != nil {
			s.messageLog.Error("agent DM: failed to store reply_to_id",
				"message_id", msgID, "reply_to_id", storeMsg.ReplyToMessageID, "error", err)
		}
	}

	// 8. (cont.) Record the admitted artifact references for the web chat.
	recordedRefs := s.recordMessageArtifacts(ctx, msgID, artifactRefs)

	// 8. (cont.) Bind the attachments stored as artifacts the sender named
	// to the stored message (ptone/scion#4596), before the SSE publish and
	// the delivery render, and list what the dispatch delivers: the bound
	// attachments, or for a copy the primary's.
	boundAttachments, bindWarnings := s.bindChatAttachments(ctx, artifacts.PrincipalKindAgent, input.SenderAgent.ID, msgID,
		s.bindProject(ctx, storeMsg, input.AttachRefs), input.AttachRefs)
	if len(bindWarnings) > 0 {
		attachmentWarnings = append(attachmentWarnings, bindWarnings...)
	}
	if len(input.AttachRefs) > 0 {
		structuredMsg.AttachmentDeliveries = attachmentDeliveries(msgID, boundAttachments)
	} else {
		structuredMsg.AttachmentDeliveries = input.Deliveries
	}

	// 8a. Audit: body-free admission allow record (#1690).
	// Logged after persistence so the message ID is available as correlation.
	// CrossProject is derived from agent records by DMAuditEntryFromInput,
	// not from the decision.
	allowDecision := &MessageDecision{Allowed: true}
	if authDecision != nil {
		allowDecision.HubPolicyRevision = authDecision.HubPolicyRevision
		allowDecision.ProjectPolicyRevision = authDecision.ProjectPolicyRevision
	}
	admissionEntry := DMAuditEntryFromInput(input, allowDecision)
	admissionEntry.CorrelationID = msgID
	LogDMAdmission(admissionEntry)

	// 8b. Validate persisted provenance against authoritative records (#1690).
	if !ValidateProvenance(storeMsg, input.SenderAgent, input.TargetAgent) {
		s.messageLog.Error("agent DM: provenance validation failed after persist",
			"message_id", msgID,
			"sender_agent_id", input.SenderAgent.ID,
			"target_agent_id", input.TargetAgent.ID,
		)
	}

	// 8c. Message record: one per message, written once the message is
	// persisted and before the dispatch outcome, unless the adapter already
	// wrote it (RecordLogged).
	if !input.RecordLogged {
		logMessageRecord(s.recordLog(), input.TargetAgent, structuredMsg)
	}

	// 9. Publish SSE event.
	s.events.PublishUserMessage(ctx, storeMsg, append(append([]AttachmentRef(nil), attachmentRefs...), boundAttachments...), recordedRefs)

	// 10. Render delivery text envelope. IsMention marks the envelope as a
	// mention (not a message) for Type mention deliveries, matching how chat
	// v2 and broker-inbound already render their secondary/fan-out
	// recipients.
	// The attachments delivered with this message are planned for the
	// target once, before any render; the dispatcher issues their
	// capabilities from the plan (ptone/scion#4596).
	s.applyAttachmentPlan(ctx, input.TargetAgent, structuredMsg)
	firstDelivery := isFirstDeliveryForAgent(ctx, s.store, input.TargetAgent, storeMsg.ID)
	structuredMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
		MessageID:     storeMsg.ID,
		ConvResult:    input.ConvResult,
		Msg:           structuredMsg,
		CreatedAt:     storeMsg.CreatedAt,
		IsMention:     input.Type == messages.TypeMention,
		ReplyToID:     storeMsg.ReplyToMessageID,
		Plan:          structuredMsg.AttachmentPlan,
		FirstDelivery: firstDelivery,
	})

	// 11. Dispatch to target agent runtime (#1689).
	// Migration gate: skip dispatch entirely for a migrating target — the
	// message is already persisted (step 8) with DispatchState "deferred".
	if deferred {
		LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchDeferred, nil)
		return &AgentDMResult{
			Outcome:            AgentDMDeferred,
			MessageID:          msgID,
			Recipient:          storeMsg.Recipient,
			RecipientID:        storeMsg.RecipientID,
			ConversationID:     storeMsg.ConversationID,
			AttachmentWarnings: attachmentWarnings,
			ArtifactWarning:    artifactWarning,
			BoundAttachments:   boundAttachments,
		}, nil
	}

	// 10b. Offload (#2257, design auto-offload-large-dm §4.4): replace the
	// DISPATCHED copy's body with a stub when it qualifies and a usable
	// fetch form exists. The persisted row (storeMsg), the rendered
	// structuredMsg.DeliveryText above, and every observer (step 13) keep
	// the full body unchanged — dispatchMsg is used for render (just above,
	// when offloaded) and dispatch only, never for anything derived after
	// dispatch (mention fan-out, observers, responses).
	dispatchMsg := structuredMsg
	pol := s.offloadPolicy()
	if messaging.Qualifies(storeMsg.Msg, structuredMsg.Plain, pol) {
		// No caller has to remember to hold a *store.Conversation: this is
		// the one place ExecuteAgentDM looks it up, and only on the
		// over-threshold path — a small DM pays nothing extra (design §4.3).
		var conv *store.Conversation
		if input.ConversationID != "" {
			conv, _ = s.store.GetConversation(ctx, input.ConversationID)
		}
		canRead := conv != nil && s.recipientCanReadConversation(ctx, conv, input.TargetAgent)

		deliverMsg, off := messaging.OffloadForDelivery(messaging.OffloadInput{
			Msg:                  structuredMsg,
			PersistedBody:        storeMsg.Msg,
			MessageID:            msgID,
			ConversationID:       storeMsg.ConversationID,
			RecipientCanReadConv: canRead,
			FetchByID:            false, // P1/P2: literal false (design §8.1, §10 P1/P2).
		}, pol)
		if off.Offloaded {
			deliverMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
				MessageID:     storeMsg.ID,
				ConvResult:    input.ConvResult,
				Msg:           deliverMsg,
				CreatedAt:     storeMsg.CreatedAt,
				IsMention:     input.Type == messages.TypeMention,
				ReplyToID:     storeMsg.ReplyToMessageID,
				Plan:          deliverMsg.AttachmentPlan,
				FirstDelivery: firstDelivery,
			})
			dispatchMsg = deliverMsg
		}
	}

	// Auto-wake of a mention target (see Phase 1b): the row stays pending
	// and the dispatch runs after the background wake. A hub that is
	// shutting down cannot start the wake; the mention then takes the
	// dispatch below, as it would without auto-wake.
	isFanoutMention := input.SkipPhaseGate && input.Type == messages.TypeMention
	if wakeQueued && s.queueAutoWake(input.TargetAgent, s.agentDMAutoWakeItem(input, storeMsg, structuredMsg, dispatchMsg)) {
		return &AgentDMResult{
			Outcome:            AgentDMWakeQueued,
			MessageID:          msgID,
			Recipient:          storeMsg.Recipient,
			RecipientID:        storeMsg.RecipientID,
			ConversationID:     storeMsg.ConversationID,
			AttachmentWarnings: attachmentWarnings,
			ArtifactWarning:    artifactWarning,
			BoundAttachments:   boundAttachments,
		}, nil
	}

	// Dispatch outcome determines the final message state:
	//   - Success → CAS pending→dispatched (AC-1)
	//   - Definite failure → persist failed state, return non-2xx (AC-2)
	//   - Ambiguous (dispatch deadline) → finalize failed unless delivered, return ambiguous (AC-4, ptone/scion#5111)
	//
	// The dispatch runs on dispatchContext: detached from the caller's
	// cancellation, so a caller that goes away (a client that disconnects,
	// a sender agent being deleted) cannot abort a dispatch whose row is
	// already persisted and strand that row in pending (ptone/scion#4827).
	// The caller's deadline still applies, and agentDMDispatchTimeout caps
	// the dispatch, so only a deadline can leave a row ambiguous.
	dctx, dcancel := dispatchContext(ctx, agentDMDispatchTimeout)
	defer dcancel()
	// The request was admitted before shutdown and its row is already
	// persisted; allow this in-flight dispatch to finish during HTTP drain
	// rather than failing at dispatchShutdownGate.
	dctx = withShutdownDrainDispatch(dctx)
	var dispatchErr error
	var held bool
	if holdSuspended {
		held, dispatchErr = s.holdMessageAwaitingResume(dctx, input.TargetAgent, msgID, storeMsg)
	} else if wakeStillInitializing || holdStarting {
		held, dispatchErr = s.holdMessageAwaitingReady(dctx, input.TargetAgent, msgID, storeMsg)
	}
	if !held && dispatchErr == nil {
		if isManagedAgentRuntime(input.TargetAgent.Runtime) {
			// D4: managed runtimes stay unconverted — a managed agent may not
			// have the scion CLI to fetch with. Unchanged: input.Msg, full body.
			dispatchErr = s.managedAgentMessage(dctx, input.TargetAgent, input.Msg, input.Urgent || input.Interrupt)
		} else if dispatcher := s.GetDispatcher(); dispatcher != nil && input.TargetAgent.RuntimeBrokerID != "" {
			var retryOpts []dispatchRetryOption
			if !isFanoutMention {
				retryOpts = append(retryOpts, withSyncAutoWakeHook(func(_ context.Context, target *store.Agent) (context.Context, context.CancelFunc, error) {
					if input.BeforeWake != nil {
						input.BeforeWake()
					}
					wctx, wcancel := dispatchContext(ctx, scheduledWakeBudget)
					defer wcancel()
					var cause WakeResumeCause
					cause.MessageID = msgID
					if input.SenderAgent != nil && input.SenderAgent.Slug != "" {
						cause.Sender = "agent:" + input.SenderAgent.Slug
					}
					wctx = withWakeResumeCause(wctx, cause)
					endWakeDelivery := s.beginWakeDelivery(target.ID)
					if err := s.syncWakeForDM(wctx, target, input.Wake, input.SenderIdentity); err != nil {
						if errors.Is(err, errWakeStillInitializing) && msgID != "" {
							holdCtx, holdCancel := dispatchContext(ctx, agentDMDispatchTimeout)
							heldAfterWake, holdErr := s.holdMessageAwaitingReady(holdCtx, target, msgID, storeMsg)
							holdCancel()
							if holdErr != nil {
								endWakeDelivery()
								return nil, nil, holdErr
							}
							if heldAfterWake {
								endWakeDelivery()
								return nil, nil, errHeldAfterAutoWake
							}
						} else {
							endWakeDelivery()
							return nil, nil, err
						}
					}
					freshCtx, freshCancel := dispatchContext(ctx, agentDMDispatchTimeout)
					freshCtx = withDispatchMessageID(freshCtx, msgID)
					if err := s.refreshHoldLaunchAfterWake(freshCtx, target, msgID, storeMsg); err != nil {
						freshCancel()
						endWakeDelivery()
						return nil, nil, err
					}
					return freshCtx, func() {
						freshCancel()
						endWakeDelivery()
					}, nil
				}))
			}
			held, dispatchErr = s.holdOrDispatch(dctx, input.TargetAgent, msgID, storeMsg, func() error {
				return dispatchWithBrokerRetry(withDispatchMessageID(dctx, msgID), s.deliveryMarker(), nil, dispatcher, input.TargetAgent, dispatchMsg.Msg, input.Urgent || input.Interrupt, dispatchMsg, retryOpts...)
			})
		}
	}

	// 12. Finalize dispatch state (#1689).
	// Race recovery (ptone/scion#8363): if a live dispatch raced with a
	// concurrent suspend (broker answered agent_not_running or delivery gate
	// reported errAgentIdleSuspending) and the target is now suspended without
	// auto-wake or explicit --wake, queue the persisted row for resume instead
	// of marking it failed.
	if dispatchErr != nil && !holdSuspended && !input.Wake && msgID != "" {
		var raceIdleErr *errAgentIdleSuspending
		if isBrokerAgentNotFound(dispatchErr) || errors.As(dispatchErr, &raceIdleErr) {
			if fresh, gerr := s.store.GetAgent(dctx, input.TargetAgent.ID); gerr == nil && fresh != nil &&
				!s.shouldQueueAutoWake(fresh) && s.canQueueForSuspendedAgent(dctx, fresh) {
				heldRace, holdErr := s.holdMessageAwaitingResume(dctx, fresh, msgID, storeMsg)
				if holdErr != nil {
					dispatchErr = holdErr
				} else if heldRace {
					held = true
					dispatchErr = nil
				}
			}
		}
	}
	if dispatchErr != nil {
		if isHoldQueueLimitErr(dispatchErr) {
			qErr := s.agentMessageQueueFullError(input.TargetAgent, dispatchErr)
			s.finishAttachmentAddressee(dctx, input.AttachmentAddressee, errors.New(qErr.Message))
			_ = s.markFailed(ctx, msgID, qErr.Message)
			LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchFailed, errors.New(qErr.Message))
			return nil, qErr
		}
		var idleErr *errAgentIdleSuspending
		if isFanoutMention && errors.As(dispatchErr, &idleErr) &&
			s.shouldQueueAutoWake(input.TargetAgent) &&
			!s.agentHeldOrUnknown(ctx, input.TargetAgent.ID) &&
			s.queueAutoWake(input.TargetAgent, s.agentDMAutoWakeItem(input, storeMsg, structuredMsg, dispatchMsg)) {
			return &AgentDMResult{
				Outcome:            AgentDMWakeQueued,
				MessageID:          msgID,
				Recipient:          storeMsg.Recipient,
				RecipientID:        storeMsg.RecipientID,
				ConversationID:     storeMsg.ConversationID,
				AttachmentWarnings: attachmentWarnings,
				ArtifactWarning:    artifactWarning,
				BoundAttachments:   boundAttachments,
			}, nil
		}
		var wakeRefused *errAutoWakeRefused
		if errors.As(dispatchErr, &wakeRefused) && wakeRefused.dmErr != nil {
			s.finishAttachmentAddressee(dctx, input.AttachmentAddressee, errors.New(wakeRefused.dmErr.Message))
			_ = s.markFailed(dctx, msgID, wakeRefused.dmErr.Message)
			LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchFailed, errors.New(wakeRefused.dmErr.Message))
			return nil, wakeRefused.dmErr
		}
		if isAmbiguousDispatchError(dispatchErr) {
			// Ambiguous: dispatch may have succeeded but confirmation was
			// lost (a dispatch deadline expired mid-flight; the caller's
			// cancellation no longer reaches the dispatch, see dispatchContext).
			// Finalize the row as failed straight away with
			// dispatchOutcomeUnknownReason instead of leaving it pending for
			// the 24h TTL; MarkMessageFailed leaves a row already marked
			// delivered untouched (ptone/scion#5111). Return ambiguous outcome
			// so callers do not blindly retry (AC-4).
			s.messageLog.Warn("agent DM: dispatch ambiguous (message finalized as failed)",
				"sender_id", input.SenderAgent.ID,
				"target_agent_id", input.TargetAgent.ID,
				"message_id", msgID,
				"error", dispatchErr,
			)
			// Audit: dispatch outcome (#1690).
			LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchFailed, dispatchErr)
			if markErr := s.markFailed(ctx, msgID, dispatchOutcomeUnknownReason); markErr != nil {
				s.messageLog.Error("agent DM: failed to mark message failed",
					"message_id", msgID, "error", markErr)
			}
			return &AgentDMResult{
				Outcome:            AgentDMAmbiguous,
				MessageID:          msgID,
				Recipient:          storeMsg.Recipient,
				RecipientID:        storeMsg.RecipientID,
				ConversationID:     storeMsg.ConversationID,
				DispatchErr:        dispatchErr,
				AttachmentWarnings: attachmentWarnings,
				ArtifactWarning:    artifactWarning,
				BoundAttachments:   boundAttachments,
			}, nil
		}

		// Definite failure: dispatch was not accepted by the broker or
		// managed runtime (AC-2). Record the failed state.
		s.messageLog.Error("agent DM: dispatch failed (message persisted)",
			"sender_id", input.SenderAgent.ID,
			"target_agent_id", input.TargetAgent.ID,
			"message_id", msgID,
			"error", dispatchErr,
		)
		// Audit: dispatch outcome (#1690).
		LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchFailed, dispatchErr)
		if markErr := s.markFailed(ctx, msgID, dispatchErr.Error()); markErr != nil {
			s.messageLog.Error("agent DM: failed to mark message failed",
				"message_id", msgID, "error", markErr)
		}
		if errors.Is(dispatchErr, ErrHubShuttingDown) {
			return nil, shuttingDownDMError(msgID)
		}
		if isBrokerAgentNotFound(dispatchErr) {
			return nil, agentNotRunningDispatchError(msgID)
		}
		return nil, dispatchFailedError(msgID)
	}

	// Dispatch succeeded — CAS pending→dispatched (AC-1), unless holdOrDispatch
	// already moved the row directly to awaiting_session (ptone/scion#7881).
	if !held {
		dispatched, casErr := s.markDispatched(ctx, msgID)
		if casErr != nil {
			// Store failure after broker acceptance: the message IS dispatched
			// but our state tracking is uncertain (AC-3). For retryable store
			// errors, markDispatched has queued the message ID for deferred
			// background reconciliation (ptone/scion#7495) so the row flips to
			// dispatched once the store recovers without redelivering to the
			// broker. Return ambiguous with the stable message ID so the caller
			// can correlate.
			s.messageLog.Error("agent DM: MarkMessageDispatched store error (message dispatched)",
				"message_id", msgID, "error", casErr)
			// Audit: dispatch outcome (#1690) — dispatch succeeded but state tracking failed.
			LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchSucceeded, casErr)
			return &AgentDMResult{
				Outcome:            AgentDMAmbiguous,
				MessageID:          msgID,
				Recipient:          storeMsg.Recipient,
				RecipientID:        storeMsg.RecipientID,
				ConversationID:     storeMsg.ConversationID,
				DispatchErr:        fmt.Errorf("dispatch succeeded but state transition failed: %w", casErr),
				AttachmentWarnings: attachmentWarnings,
				ArtifactWarning:    artifactWarning,
				BoundAttachments:   boundAttachments,
			}, nil
		}
		if !dispatched {
			// CAS miss — already transitioned by a concurrent process (for
			// example, a fast interrupt DM whose broker delivery confirmation
			// already transitioned pending->delivered before this call ran).
			// The dispatch itself succeeded; keep at Debug to avoid Warn noise.
			s.messageLog.Debug("agent DM: MarkMessageDispatched CAS miss (already transitioned)",
				"message_id", msgID)
		}
	}

	// Audit: dispatch outcome (#1690).
	LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchSucceeded, nil)

	// 13. Observer publication.
	s.publishAgentDMObserver(ctx, input, structuredMsg)

	// 14. Log delivery. The message record was written at 8c (or by the
	// adapter), so this outcome line is a lifecycle entry.
	dmLogAttrs := []any{
		"sender_agent_id", input.SenderAgent.ID,
		"target_agent_id", input.TargetAgent.ID,
		"project_id", input.ProjectID,
		"message_id", msgID,
		logging.AttrLogKind, logging.LogKindEvent,
		logging.AttrSender, structuredMsg.Sender,
		logging.AttrSenderID, structuredMsg.SenderID,
		logging.AttrRecipient, structuredMsg.Recipient,
		logging.AttrRecipientID, structuredMsg.RecipientID,
	}
	if input.ConversationID != "" {
		dmLogAttrs = append(dmLogAttrs, "conversation_id", input.ConversationID)
	}
	s.logMessage("agent DM: message dispatched", dmLogAttrs...)

	// Return accepted result.
	return &AgentDMResult{
		Outcome:            AgentDMAccepted,
		Held:               held,
		HoldKind:           storeMsg.HoldKind,
		MessageID:          msgID,
		Recipient:          storeMsg.Recipient,
		RecipientID:        storeMsg.RecipientID,
		ConversationID:     storeMsg.ConversationID,
		AttachmentWarnings: attachmentWarnings,
		ArtifactWarning:    artifactWarning,
		BoundAttachments:   boundAttachments,
	}, nil
}

// publishAgentDMObserver publishes the observer-only copy of an agent DM for
// agent-to-agent visibility. ConversationAsserted is forced false on the
// observer copy to preserve the pre-refactor observer envelope shape.
// Cross-project DMs strip body and attachment metadata from the observer
// message (#1687).
func (s *Server) publishAgentDMObserver(ctx context.Context, input *AgentDMInput, structuredMsg *messages.StructuredMessage) {
	bp := s.GetMessageBrokerProxy()
	if bp == nil {
		return
	}
	observerMsg := *structuredMsg
	observerMsg.ObserverOnly = true
	observerMsg.AttachmentDeliveries = nil
	observerMsg.AttachmentPlan = nil
	observerMsg.ConversationAsserted = false
	if input.SenderAgent.ProjectID != input.TargetAgent.ProjectID {
		sanitizeCrossProjectObserver(&observerMsg)
	}
	if err := bp.PublishMessage(ctx, input.TargetAgent.ProjectID, &observerMsg); err != nil {
		s.messageLog.Error("agent DM: observer publish failed",
			"target_agent_id", input.TargetAgent.ID, "error", err)
	}
}

// agentDMAutoWakeItem is the work queued behind the background wake of an
// agent DM's target (a mention from the fan-out): once the target is
// ready, dispatch the stored message (pending) to the woken run and record
// the outcome as the synchronous path does; if the wake fails, mark the
// message failed with the reason, so the sender's conversation shows it.
func (s *Server) agentDMAutoWakeItem(input *AgentDMInput, storeMsg *store.Message, structuredMsg, dispatchMsg *messages.StructuredMessage) autoWakeItem {
	msgID := storeMsg.ID
	return autoWakeItem{
		deliver: func(ctx context.Context, woken *store.Agent, stillInitializing bool) {
			// Re-check that the persisted row is still in dispatch_state='pending'
			// before dispatching (ptone/scion#7405): if a long serial auto-wake
			// queue kept this item in flight past stuckMessageExpireTTL (or the
			// recipient sweep already failed the row), do not deliver it late
			// after the sender has already been notified.
			var curMsg *store.Message
			rerr := retryFinalization(ctx, func(finCtx context.Context) error {
				var err error
				curMsg, err = s.store.GetMessage(finCtx, msgID)
				return err
			})
			if rerr != nil {
				fctx, fcancel := finalizationContext(ctx)
				defer fcancel()
				s.finishAttachmentAddressee(fctx, input.AttachmentAddressee, rerr)
				LogDMDispatchOutcome(input.SenderAgent, woken, msgID, DispatchFailed, rerr)
				if !errors.Is(rerr, store.ErrNotFound) {
					if markErr := s.markFailed(fctx, msgID, rerr.Error()); markErr != nil {
						s.messageLog.Error("agent DM: failed to mark message failed",
							"message_id", msgID, "error", markErr)
					}
				}
				return
			}
			if curMsg == nil || curMsg.DispatchState != store.MessageDispatchPending {
				fctx, fcancel := finalizationContext(ctx)
				defer fcancel()
				s.finishAttachmentAddressee(fctx, input.AttachmentAddressee, errors.New("message no longer pending before auto-wake dispatch"))
				return
			}

			dctx, cancel := context.WithTimeout(ctx, agentDMDispatchTimeout)
			defer cancel()
			var err error
			var held bool
			if stillInitializing && msgID != "" && !isManagedAgentRuntime(woken.Runtime) {
				held, err = s.holdMessageAwaitingReady(dctx, woken, msgID, nil)
			}
			if !held && err == nil {
				if isManagedAgentRuntime(woken.Runtime) {
					err = s.managedAgentMessage(dctx, woken, input.Msg, input.Urgent || input.Interrupt)
				} else if dispatcher := s.GetDispatcher(); dispatcher != nil && woken.RuntimeBrokerID != "" {
					held, err = s.holdOrDispatch(dctx, woken, msgID, nil, func() error {
						return dispatchWithBrokerRetry(withDispatchMessageID(dctx, msgID), s.deliveryMarker(), nil, dispatcher, woken, dispatchMsg.Msg, input.Urgent || input.Interrupt, dispatchMsg)
					})
				} else {
					// No pre-check ran this late (the sync path's
					// checkDispatchAvailability did, before the wake): nothing
					// can be dispatched, so it is a definite failure.
					err = errors.New("dispatch not available")
				}
			}
			// The settle writes run on a short detached context, so a wake
			// cut short at shutdown still records its outcome.
			fctx, fcancel := finalizationContext(ctx)
			defer fcancel()
			// As the synchronous fan-out settles it: an ambiguous dispatch
			// counts as delivered, a definite failure as failed.
			if err != nil && !isAmbiguousDispatchError(err) {
				s.finishAttachmentAddressee(fctx, input.AttachmentAddressee, err)
			} else {
				s.finishAttachmentAddressee(fctx, input.AttachmentAddressee, nil)
			}
			if err != nil {
				LogDMDispatchOutcome(input.SenderAgent, woken, msgID, DispatchFailed, err)
				if isAmbiguousDispatchError(err) {
					// The synchronous caller already received AgentDMWakeQueued
					// ("delivered"), so no HTTP response can inform it of the
					// ambiguous dispatch. Finalize immediately as failed
					// (ptone/scion#5111) via atomic CAS and send the sender one
					// DELIVERY_UNCONFIRMED notice only when this call owns the
					// transition (leaving already-delivered or already-failed
					// rows untouched and preventing duplicate sweep notices).
					won, markErr := s.failUndelivered(fctx, msgID, dispatchOutcomeUnknownReason)
					if markErr != nil {
						s.messageLog.Error("agent DM: failed to mark message failed",
							"message_id", msgID, "error", markErr)
					} else if won {
						s.notifyStoredMessageSenderUnconfirmed(fctx, woken, curMsg)
					}
					return
				}
				if markErr := s.markFailed(fctx, msgID, err.Error()); markErr != nil {
					s.messageLog.Error("agent DM: failed to mark message failed",
						"message_id", msgID, "error", markErr)
				}
				return
			}
			if !held {
				if _, casErr := s.markDispatched(fctx, msgID); casErr != nil {
					s.messageLog.Error("agent DM: MarkMessageDispatched store error (message dispatched)",
						"message_id", msgID, "error", casErr)
				}
			}
			LogDMDispatchOutcome(input.SenderAgent, woken, msgID, DispatchSucceeded, nil)
			s.publishAgentDMObserver(fctx, input, structuredMsg)
			s.logMessage("agent DM: message dispatched after auto-wake",
				"sender_agent_id", input.SenderAgent.ID,
				"target_agent_id", woken.ID,
				"message_id", msgID,
				logging.AttrLogKind, logging.LogKindEvent)
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			fctx, fcancel := finalizationContext(ctx)
			defer fcancel()
			err := fmt.Errorf("auto-wake failed: %s", dmErr.Message)
			s.finishAttachmentAddressee(fctx, input.AttachmentAddressee, err)
			LogDMDispatchOutcome(input.SenderAgent, input.TargetAgent, msgID, DispatchFailed, err)
			if markErr := s.markFailed(fctx, msgID, err.Error()); markErr != nil {
				s.messageLog.Error("agent DM: failed to mark message failed",
					"message_id", msgID, "error", markErr)
			}
		},
	}
}

// wakeResumeDenial applies the rule that resuming a suspended agent to
// deliver a message requires the lifecycle permission that starting the
// agent requires (agentLifecycleAllowed). It returns a 403 error when target's
// effective resting phase is suspended or a hub auto-suspend is in flight and
// identity lacks that permission, and nil otherwise.
func (s *Server) wakeResumeDenial(ctx context.Context, identity Identity, target *store.Agent) *AgentDMError {
	if state.Phase(store.EffectiveRestingPhase(target)) != state.PhaseSuspended &&
		!s.isHubAutoSuspending(target) {
		return nil
	}
	if s.agentLifecycleAllowed(ctx, identity, target) {
		return nil
	}
	return &AgentDMError{
		Code:       ErrCodeForbidden,
		Message:    fmt.Sprintf("not permitted to resume agent %s", target.Slug),
		HTTPStatus: http.StatusForbidden,
	}
}

// WriteAgentDMError writes an AgentDMError as an HTTP response. Adapters
// call this to translate operation errors into wire format.
func WriteAgentDMError(w http.ResponseWriter, dmErr *AgentDMError) {
	if dmErr.RetryAfter > 0 {
		seconds := int(math.Ceil(dmErr.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", fmt.Sprintf("%d", seconds))
	}
	writeError(w, dmErr.HTTPStatus, dmErr.Code, dmErr.Message, dmErr.Details)
}

// WriteAgentDMResult writes an AgentDMResult as an HTTP JSON response.
// Adapters call this to translate operation results into wire format.
//
// The status wording is "dispatched" (not "sent" or "delivered") to indicate
// that the broker/managed-runtime accepted the message without promising
// harness consumption (AC-1, #1689).
//
// Ambiguous outcomes (dispatch succeeded but state tracking failed) use
// HTTP 202 Accepted with status "ambiguous" and the stable message ID
// for caller correlation. No blind retry guidance is returned (AC-4).
// mentionResults is included in the response when non-empty; pass nil when
// there are none to report.
func WriteAgentDMResult(w http.ResponseWriter, result *AgentDMResult, mentionResults []messages.MentionResult) {
	status := "dispatched"
	httpStatus := http.StatusOK
	var deferredNote string
	switch result.Outcome {
	case AgentDMAmbiguous:
		status = "ambiguous"
		httpStatus = http.StatusAccepted
	case AgentDMDeferred:
		// Design agent-reincarnate §3.7: the target is mid-migration. The
		// literal "deferred" field is the contract callers key on; the
		// envelope also carries message_id/recipient for correlation, same
		// as every other outcome.
		status = "deferred"
		httpStatus = http.StatusAccepted
		deferredNote = "agent is reincarnating"
	}
	body := map[string]interface{}{
		"message_id":   result.MessageID,
		"status":       status,
		"recipient":    result.Recipient,
		"recipient_id": result.RecipientID,
	}
	if result.ConversationID != "" {
		body["conversation_id"] = result.ConversationID
	}
	if deferredNote != "" {
		body["deferred"] = deferredNote
	}
	if len(mentionResults) > 0 {
		body["mention_results"] = mentionResults
	}
	if len(result.AttachmentWarnings) > 0 {
		body["attachment_warnings"] = result.AttachmentWarnings
	}
	if result.ArtifactWarning != "" {
		body["artifact_warning"] = result.ArtifactWarning
	}
	writeJSON(w, httpStatus, body)
}

// persistFailedDMError is the refusal of an agent send whose message could
// not be stored: it is not dispatched (AC-3).
func persistFailedDMError() *AgentDMError {
	return &AgentDMError{
		Code:       ErrCodeInternalError,
		Message:    "Failed to persist message",
		HTTPStatus: http.StatusInternalServerError,
	}
}
