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

package voice

import (
	"context"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// continuityState tracks the durable continuation checkpoint bound to a live
// in-memory SessionRecord.
type continuityState struct {
	mu           sync.RWMutex
	continuation store.VoiceContinuation
	verified     bool
	degraded     bool
}

func (c *continuityState) Set(cont store.VoiceContinuation, verified bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.continuation = cont
	c.verified = verified
	c.degraded = false
}

func (c *continuityState) SetDegraded() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.continuation = store.VoiceContinuation{}
	c.verified = false
	c.degraded = true
}

func (c *continuityState) Snapshot() (cont store.VoiceContinuation, verified bool, degraded bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.continuation, c.verified, c.degraded
}

// continuityHooks binds a per-session delegateDispatcher to the optional
// ContinuityStore so Dispatch executes the committed -> dispatching CAS and
// commits post-dispatch outcomes before emitting tool.result, and Reconcile
// commits reconciliation outcomes before emitting tool.result.
type continuityHooks struct {
	store           ContinuityStore
	state           *continuityState
	clock           func() time.Time
	reconcileWindow time.Duration
}

func (h *continuityHooks) now() time.Time {
	if h != nil && h.clock != nil {
		return h.clock().UTC()
	}
	return time.Now().UTC()
}

func (h *continuityHooks) ownerGeneration() int64 {
	if h == nil || h.state == nil {
		return 1
	}
	cont, _, _ := h.state.Snapshot()
	if cont.TransportEpoch <= 0 {
		return 1
	}
	return cont.TransportEpoch
}

// claimForDispatch executes the committed -> dispatching CAS fenced by the
// session's current transport_epoch before external delegate dispatch.
func (h *continuityHooks) claimForDispatch(ctx context.Context, ownerUserID string, req voiceproto.DispatchRequest) (bool, error) {
	if h == nil || h.store == nil {
		return true, nil
	}
	_, _, degraded := h.state.Snapshot()
	if degraded {
		return false, store.ErrVoiceContinuityStale
	}
	_, won, err := h.store.ClaimIntentForDispatch(ctx, ownerUserID, req.RequestID, h.ownerGeneration(), store.VoiceSendIntentTarget{
		AgentID:     req.PinnedAgentID,
		AgentSlug:   req.TargetHint,
		ProjectSlug: req.ProjectHint,
	})
	return won, err
}

// settleAfterDispatch commits the post-dispatch outcome to voice_send_intents
// before tool.result is emitted. ToolOutcomeUnknown leaves the row in
// "dispatching" so failover/reconnect reconciliation can settle it truthfully.
func (h *continuityHooks) settleAfterDispatch(ctx context.Context, ownerUserID string, receipt voiceproto.DispatchReceipt) {
	if h == nil || h.store == nil || receipt.RequestID == "" {
		return
	}
	var stage store.VoiceSendIntentStage
	reason := receipt.Reason
	switch receipt.Outcome {
	case voiceproto.ToolOutcomeAccepted:
		stage = store.VoiceSendIntentAccepted
	case voiceproto.ToolOutcomeDenied:
		stage = store.VoiceSendIntentDenied
	case voiceproto.ToolOutcomeAmbiguous:
		stage = store.VoiceSendIntentDenied
		if reason == "" {
			reason = "ambiguous_target"
		}
	case voiceproto.ToolOutcomeUnknown:
		// Keep in dispatching; reconciliation will settle or mark unconfirmed
		// once reconcile_deadline_at is reached.
		return
	default:
		return
	}
	_, _, _ = h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:            ownerUserID,
		RequestID:              receipt.RequestID,
		Stage:                  stage,
		MessageID:              receipt.MessageID,
		TargetAgentSlug:        receipt.Recipient,
		TargetProjectSlug:      receipt.Project,
		OutcomeReason:          reason,
		RequireOwnerGeneration: h.ownerGeneration(),
	})
}

// settleAfterReconcile commits a reconciliation outcome to voice_send_intents
// before Session.ReconcileUnknown emits tool.result.
func (h *continuityHooks) settleAfterReconcile(ctx context.Context, ownerUserID string, receipt voiceproto.DispatchReceipt) {
	if h == nil || h.store == nil || receipt.RequestID == "" {
		return
	}
	intent, err := h.store.GetSendIntent(ctx, ownerUserID, receipt.RequestID)
	if err != nil || intent == nil {
		return
	}
	switch receipt.Outcome {
	case voiceproto.ToolOutcomeAccepted:
		_, _, _ = h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
			OwnerUserID:       ownerUserID,
			RequestID:         receipt.RequestID,
			Stage:             store.VoiceSendIntentAccepted,
			MessageID:         receipt.MessageID,
			TargetAgentSlug:   receipt.Recipient,
			TargetProjectSlug: receipt.Project,
			OutcomeReason:     receipt.Reason,
		})
	case voiceproto.ToolOutcomeDenied:
		stage := store.VoiceSendIntentDenied
		if receipt.Reason == "message delivery to target agent failed" {
			stage = store.VoiceSendIntentFailed
		}
		_, _, _ = h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
			OwnerUserID:       ownerUserID,
			RequestID:         receipt.RequestID,
			Stage:             stage,
			TargetAgentSlug:   receipt.Recipient,
			TargetProjectSlug: receipt.Project,
			OutcomeReason:     receipt.Reason,
		})
	case voiceproto.ToolOutcomeUnknown:
		if !h.now().Before(intent.ReconcileDeadlineAt) {
			_, _, _ = h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
				OwnerUserID:   ownerUserID,
				RequestID:     receipt.RequestID,
				Stage:         store.VoiceSendIntentUnconfirmed,
				OutcomeReason: "reconcile_deadline_exceeded",
			})
		}
	}
}

// attachContinuation attaches or creates a durable voice_continuations row for
// the session. If continuity storage is unavailable, the session is marked
// degraded so subsequent commits fail closed without crashing the socket.
func (h *Handler) attachContinuation(ctx context.Context, rec *SessionRecord, snap AuthSnapshot) {
	if h.cfg.ContinuityStore == nil || rec == nil {
		return
	}
	ttl := h.cfg.ContinuationTTL
	if ttl <= 0 {
		ttl = DefaultContinuationTTL
	}
	res, err := h.cfg.ContinuityStore.AttachOrCreateContinuation(
		ctx,
		snap.UserID,
		"",
		"",
		h.cfg.HubInstanceID,
		ttl,
	)
	if err != nil {
		h.logger().Warn("voice continuity storage unavailable on session attach",
			"session_id", rec.SessionID,
			"user_id", snap.UserID,
			"error", err,
		)
		rec.continuityState().SetDegraded()
		return
	}
	rec.continuityState().Set(res.Continuation, res.Verified)
}

// persistCommitIntent persists a pre-dispatch voice_send_intents row in stage
// "committed" before AdmitCommit enqueues the turn. Returns a non-nil error if
// continuity storage is unavailable (caller must fail closed and never dispatch).
func (h *Handler) persistCommitIntent(ctx context.Context, rec *SessionRecord, snap AuthSnapshot, requestID, utteranceID string) error {
	if h.cfg.ContinuityStore == nil || h.cfg.DeferSpeechCommitIntent || rec == nil {
		return nil
	}
	cont, _, degraded := rec.continuityState().Snapshot()
	if degraded || cont.ID == "" {
		return store.ErrVoiceContinuityStale
	}
	window := h.cfg.ReconcileWindow
	if window <= 0 {
		window = DefaultReconcileWindow
	}
	_, err := h.cfg.ContinuityStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     snap.UserID,
		ContinuationID:  cont.ID,
		RequestID:       requestID,
		UtteranceID:     utteranceID,
		OwnerGeneration: cont.TransportEpoch,
		ReconcileWindow: window,
	})
	return err
}

// settleNonDispatchedTurn marks a committed intent that finished without
// dispatching a delegate message (e.g. informational reply, clarification, or
// draft creation) as denied ("no_send_required") so it never triggers a false
// 30s unconfirmed deadline.
func (h *Handler) settleNonDispatchedTurn(ctx context.Context, rec *SessionRecord, snap AuthSnapshot, requestID string) {
	if h.cfg.ContinuityStore == nil || rec == nil || requestID == "" {
		return
	}
	cont, _, degraded := rec.continuityState().Snapshot()
	if degraded || cont.ID == "" {
		return
	}
	_, _, _ = h.cfg.ContinuityStore.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:            snap.UserID,
		RequestID:              requestID,
		Stage:                  store.VoiceSendIntentDenied,
		OutcomeReason:          "no_send_required",
		RequireOwnerGeneration: cont.TransportEpoch,
		OnlyFromCommitted:      true,
	})
}

// ReconcileOwnerIntents reconciles all unresolved voice_send_intents for
// snap.UserID (independent of continuation focus) on reconnect by invoking
// Session.ReconcileUnknownWithUtterance. Never automatically resends.
func (h *Handler) ReconcileOwnerIntents(ctx context.Context, snap AuthSnapshot, sess *voiceproto.Session) ([]voiceproto.ToolResultMessage, error) {
	if h.cfg.ContinuityStore == nil || sess == nil {
		return nil, nil
	}
	intents, err := h.cfg.ContinuityStore.ListUnresolvedSendIntents(ctx, snap.UserID, DefaultMaxUnresolvedIntentsPerUser)
	if err != nil {
		return nil, err
	}
	results := make([]voiceproto.ToolResultMessage, 0, len(intents))
	for _, intent := range intents {
		if ctx.Err() != nil {
			return results, ctx.Err()
		}
		res, recErr := sess.ReconcileUnknownWithUtterance(ctx, intent.RequestID, intent.UtteranceID)
		if recErr != nil {
			h.logger().Warn("voice intent reconciliation failed",
				"user_id", snap.UserID,
				"request_id", intent.RequestID,
				"error", recErr,
			)
			continue
		}
		results = append(results, res)
	}
	return results, nil
}
