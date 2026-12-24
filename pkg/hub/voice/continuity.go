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
	"log/slog"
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
	publish         func(ownerUserID string, hint ContinuityHint)
	logger          *slog.Logger
}

func (h *continuityHooks) log() *slog.Logger {
	if h != nil && h.logger != nil {
		return h.logger
	}
	return slog.Default()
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

// ensureCommittedIntent persists a pre-dispatch "committed" intent row for
// non-speech origins entering Session.guardedSend directly (ui_gesture,
// draft_confirmed). Fails closed if continuity storage is degraded or errors.
func (h *continuityHooks) ensureCommittedIntent(ctx context.Context, ownerUserID, requestID, utteranceID string) error {
	if h == nil || h.store == nil {
		return nil
	}
	if h.state == nil {
		return store.ErrVoiceContinuityStale
	}
	cont, _, degraded := h.state.Snapshot()
	if degraded || cont.ID == "" {
		return store.ErrVoiceContinuityStale
	}
	window := h.reconcileWindow
	if window <= 0 {
		window = DefaultReconcileWindow
	}
	_, err := h.store.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     ownerUserID,
		ContinuationID:  cont.ID,
		RequestID:       requestID,
		UtteranceID:     utteranceID,
		OwnerGeneration: cont.TransportEpoch,
		ReconcileWindow: window,
	})
	if err != nil {
		h.log().Warn("voice guarded send intent commit failed; refusing send",
			"user_id", ownerUserID,
			"request_id", requestID,
			"error", err,
		)
	}
	return err
}

// settleAbortedIntent settles a still-committed intent that aborted inside
// Session.guardedSend before reaching Dispatcher.Dispatch.
func (h *continuityHooks) settleAbortedIntent(ctx context.Context, ownerUserID, requestID, reason string) {
	if h == nil || h.store == nil || requestID == "" {
		return
	}
	if _, _, err := h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:            ownerUserID,
		RequestID:              requestID,
		Stage:                  store.VoiceSendIntentDenied,
		OutcomeReason:          reason,
		RequireOwnerGeneration: h.ownerGeneration(),
		OnlyFromCommitted:      true,
	}); err != nil {
		h.log().Warn("voice aborted guarded send intent settlement failed",
			"user_id", ownerUserID,
			"request_id", requestID,
			"reason", reason,
			"error", err,
		)
	}
}

// claimForDispatch executes the committed -> dispatching CAS fenced by the
// session's current transport_epoch before external delegate dispatch.
func (h *continuityHooks) claimForDispatch(ctx context.Context, ownerUserID string, req voiceproto.DispatchRequest) (bool, error) {
	if h == nil || h.store == nil {
		return true, nil
	}
	if h.state == nil {
		return false, store.ErrVoiceContinuityStale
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
	if err != nil {
		h.log().Warn("voice dispatch intent claim failed",
			"user_id", ownerUserID,
			"request_id", req.RequestID,
			"error", err,
		)
	}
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
	if updated, ok, err := h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:            ownerUserID,
		RequestID:              receipt.RequestID,
		Stage:                  stage,
		MessageID:              receipt.MessageID,
		TargetAgentSlug:        receipt.Recipient,
		TargetProjectSlug:      receipt.Project,
		OutcomeReason:          reason,
		RequireOwnerGeneration: h.ownerGeneration(),
	}); err != nil {
		h.log().Warn("voice post-dispatch intent settlement failed",
			"user_id", ownerUserID,
			"request_id", receipt.RequestID,
			"stage", string(stage),
			"error", err,
		)
	} else if ok && h.publish != nil {
		h.publish(ownerUserID, ContinuityHint{
			Kind:      "intent_updated",
			RequestID: receipt.RequestID,
			Revision:  updated.Revision,
		})
	}
}

// settleAfterReconcile commits definitive reconciliation outcomes to
// voice_send_intents before Session.ReconcileUnknown emits tool.result.
// Non-definitive/transient reconciliation denials leave the intent unresolved
// so a later reconnect can still reconcile a possibly-delivered message.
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
		if updated, ok, err := h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
			OwnerUserID:       ownerUserID,
			RequestID:         receipt.RequestID,
			Stage:             store.VoiceSendIntentAccepted,
			MessageID:         receipt.MessageID,
			TargetAgentSlug:   receipt.Recipient,
			TargetProjectSlug: receipt.Project,
			OutcomeReason:     receipt.Reason,
		}); err != nil {
			h.log().Warn("voice reconcile intent settlement failed",
				"user_id", ownerUserID,
				"request_id", receipt.RequestID,
				"stage", string(store.VoiceSendIntentAccepted),
				"error", err,
			)
		} else if ok && h.publish != nil {
			h.publish(ownerUserID, ContinuityHint{
				Kind:      "intent_updated",
				RequestID: receipt.RequestID,
				Revision:  updated.Revision,
			})
		}
	case voiceproto.ToolOutcomeDenied:
		// Only an explicit delivery failure from the messages table is
		// definitive; transient standing/auth/reconcile denials leave the
		// intent unresolved until reconcile_deadline_at, after which it ages
		// to unconfirmed so the bounded LIMIT 32 ASC scan cannot starve.
		if receipt.Reason != "message delivery to target agent failed" {
			if !h.now().Before(intent.ReconcileDeadlineAt) {
				if updated, ok, err := h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
					OwnerUserID:   ownerUserID,
					RequestID:     receipt.RequestID,
					Stage:         store.VoiceSendIntentUnconfirmed,
					OutcomeReason: "reconcile_deadline_exceeded",
				}); err != nil {
					h.log().Warn("voice reconcile intent settlement failed",
						"user_id", ownerUserID,
						"request_id", receipt.RequestID,
						"stage", string(store.VoiceSendIntentUnconfirmed),
						"error", err,
					)
				} else if ok && h.publish != nil {
					h.publish(ownerUserID, ContinuityHint{
						Kind:      "intent_updated",
						RequestID: receipt.RequestID,
						Revision:  updated.Revision,
					})
				}
			}
			return
		}
		if updated, ok, err := h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
			OwnerUserID:       ownerUserID,
			RequestID:         receipt.RequestID,
			Stage:             store.VoiceSendIntentFailed,
			TargetAgentSlug:   receipt.Recipient,
			TargetProjectSlug: receipt.Project,
			OutcomeReason:     receipt.Reason,
		}); err != nil {
			h.log().Warn("voice reconcile intent settlement failed",
				"user_id", ownerUserID,
				"request_id", receipt.RequestID,
				"stage", string(store.VoiceSendIntentFailed),
				"error", err,
			)
		} else if ok && h.publish != nil {
			h.publish(ownerUserID, ContinuityHint{
				Kind:      "intent_updated",
				RequestID: receipt.RequestID,
				Revision:  updated.Revision,
			})
		}
	case voiceproto.ToolOutcomeUnknown:
		if !h.now().Before(intent.ReconcileDeadlineAt) {
			if updated, ok, err := h.store.SettleSendIntent(ctx, store.SettleSendIntentInput{
				OwnerUserID:   ownerUserID,
				RequestID:     receipt.RequestID,
				Stage:         store.VoiceSendIntentUnconfirmed,
				OutcomeReason: "reconcile_deadline_exceeded",
			}); err != nil {
				h.log().Warn("voice reconcile intent settlement failed",
					"user_id", ownerUserID,
					"request_id", receipt.RequestID,
					"stage", string(store.VoiceSendIntentUnconfirmed),
					"error", err,
				)
			} else if ok && h.publish != nil {
				h.publish(ownerUserID, ContinuityHint{
					Kind:      "intent_updated",
					RequestID: receipt.RequestID,
					Revision:  updated.Revision,
				})
			}
		}
	}
}

// attachContinuation attaches or creates a durable voice_continuations row for
// the session. When requestedToken is non-empty (from session.hello under
// scion.voice.v1.ext), or when the in-memory SessionRecord already holds a
// non-degraded continuation token on same-session reconnect, it re-attaches
// and monotonically bumps transport_epoch (SEC-3). If continuity storage is
// unavailable, the session is marked degraded so subsequent commits fail closed.
func (h *Handler) attachContinuation(ctx context.Context, rec *SessionRecord, snap AuthSnapshot, requestedToken, deviceID string) {
	if h.cfg.ContinuityStore == nil || rec == nil {
		return
	}
	token := requestedToken
	if token == "" {
		if existing, _, degraded := rec.continuityState().Snapshot(); !degraded && existing.ContinuationToken != "" {
			token = existing.ContinuationToken
		}
	}
	ttl := h.cfg.ContinuationTTL
	if ttl <= 0 {
		ttl = DefaultContinuationTTL
	}
	res, err := h.cfg.ContinuityStore.AttachOrCreateContinuation(
		ctx,
		snap.UserID,
		token,
		deviceID,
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
	if res.Verified && h.cfg.PublishContinuityHint != nil {
		h.cfg.PublishContinuityHint(snap.UserID, ContinuityHint{
			Kind:           "continuation_superseded",
			TransportEpoch: res.Continuation.TransportEpoch,
		})
	}
}

// persistCommitIntent persists a pre-dispatch voice_send_intents row in stage
// "committed" before AdmitCommit enqueues the turn. Returns a non-nil error if
// continuity storage is unavailable (caller must fail closed and never dispatch).
func (h *Handler) persistCommitIntent(ctx context.Context, rec *SessionRecord, snap AuthSnapshot, requestID, utteranceID string) (store.VoiceSendIntent, bool, error) {
	if h.cfg.ContinuityStore == nil || h.cfg.EnforcePreSendGround || h.cfg.DeferSpeechCommitIntent || rec == nil {
		return store.VoiceSendIntent{}, false, nil
	}
	cont, _, degraded := rec.continuityState().Snapshot()
	if degraded || cont.ID == "" {
		return store.VoiceSendIntent{}, false, store.ErrVoiceContinuityStale
	}
	window := h.cfg.ReconcileWindow
	if window <= 0 {
		window = DefaultReconcileWindow
	}
	intent, err := h.cfg.ContinuityStore.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     snap.UserID,
		ContinuationID:  cont.ID,
		RequestID:       requestID,
		UtteranceID:     utteranceID,
		OwnerGeneration: cont.TransportEpoch,
		ReconcileWindow: window,
	})
	if err != nil {
		return store.VoiceSendIntent{}, false, err
	}
	return intent, true, nil
}

// settleNonDispatchedTurn marks a committed intent that finished without
// dispatching a delegate message (e.g. informational reply, clarification, or
// draft creation) as denied ("no_send_required") so it never triggers a false
// 30s unconfirmed deadline.
func (h *Handler) settleNonDispatchedTurn(ctx context.Context, rec *SessionRecord, snap AuthSnapshot, requestID string) {
	h.settleCommittedIntentReason(ctx, rec, snap, requestID, "no_send_required")
}

// settleCommittedIntentReason settles a still-committed intent that was
// rejected before dispatch or completed without dispatching.
func (h *Handler) settleCommittedIntentReason(ctx context.Context, rec *SessionRecord, snap AuthSnapshot, requestID, reason string) {
	if h.cfg.ContinuityStore == nil || rec == nil || requestID == "" {
		return
	}
	cont, _, degraded := rec.continuityState().Snapshot()
	if degraded || cont.ID == "" {
		return
	}
	// The caller already proved a terminal non-send for this request, so the
	// write must survive connection teardown. The committed-only CAS fences it
	// against a concurrent dispatch claim. transport_epoch is deliberately not
	// required: a resume may have bumped it since the commit, and the intent is
	// still this turn's own row.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, ok, err := h.cfg.ContinuityStore.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:       snap.UserID,
		RequestID:         requestID,
		Stage:             store.VoiceSendIntentDenied,
		OutcomeReason:     reason,
		OnlyFromCommitted: true,
	})
	if err != nil {
		h.logger().Warn("voice committed intent settlement failed",
			"session_id", rec.SessionID,
			"user_id", snap.UserID,
			"request_id", requestID,
			"reason", reason,
			"error", err,
		)
		return
	}
	if !ok {
		h.logger().Debug("voice committed intent not settled; already claimed or settled",
			"session_id", rec.SessionID,
			"user_id", snap.UserID,
			"request_id", requestID,
			"reason", reason,
		)
	}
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

// ReconcileOwnerIntentsHTTP reconciles all unresolved voice_send_intents for
// snap.UserID on GET /api/v1/voice/continuity without requiring an active
// WebSocket session and without ever auto-resending.
func (h *Handler) ReconcileOwnerIntentsHTTP(ctx context.Context, snap AuthSnapshot) error {
	if h.cfg.ContinuityStore == nil {
		return nil
	}
	intents, err := h.cfg.ContinuityStore.ListUnresolvedSendIntents(ctx, snap.UserID, DefaultMaxUnresolvedIntentsPerUser)
	if err != nil {
		return err
	}
	hooks := h.newContinuityHooks(nil)
	for _, intent := range intents {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		receipt, recErr := h.deps.ReconcileDelegate(ctx, snap, intent.RequestID)
		if recErr != nil {
			h.logger().Warn("voice HTTP intent reconciliation failed",
				"user_id", snap.UserID,
				"request_id", intent.RequestID,
				"error", recErr,
			)
			continue
		}
		if receipt.RequestID == "" {
			receipt.RequestID = intent.RequestID
		}
		hooks.settleAfterReconcile(ctx, snap.UserID, receipt)
	}
	return nil
}

// BuildUnresolvedIntentSummaries builds client-facing intent summaries
// (unresolved + recent unconfirmed intents within the 5-minute duplicate-send
// warning lookback) for session.ready and GET /api/v1/voice/continuity.
func (h *Handler) BuildUnresolvedIntentSummaries(ctx context.Context, ownerUserID string) ([]voiceproto.UnresolvedIntentSummary, error) {
	if h.cfg.ContinuityStore == nil {
		return nil, nil
	}
	unresolved, err := h.cfg.ContinuityStore.ListUnresolvedSendIntents(ctx, ownerUserID, DefaultMaxUnresolvedIntentsPerUser)
	if err != nil {
		return nil, err
	}
	now := h.cfg.Clock().UTC()
	recent, err := h.cfg.ContinuityStore.ListRecentSendIntents(ctx, ownerUserID, now.Add(-5*time.Minute), DefaultMaxUnresolvedIntentsPerUser)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(unresolved)+len(recent))
	out := make([]voiceproto.UnresolvedIntentSummary, 0, len(unresolved)+len(recent))
	addIntent := func(it store.VoiceSendIntent) {
		if _, dup := seen[it.RequestID]; dup {
			return
		}
		seen[it.RequestID] = struct{}{}
		out = append(out, voiceproto.UnresolvedIntentSummary{
			RequestID:           it.RequestID,
			UtteranceID:         it.UtteranceID,
			Stage:               string(it.Stage),
			TargetAgentSlug:     it.TargetAgentSlug,
			TargetProjectSlug:   it.TargetProjectSlug,
			MessageID:           it.MessageID,
			CreatedAt:           it.CreatedAt.UTC().Format(time.RFC3339),
			ReconcileDeadlineAt: it.ReconcileDeadlineAt.UTC().Format(time.RFC3339),
		})
	}
	for _, it := range unresolved {
		addIntent(it)
	}
	for _, it := range recent {
		if it.Stage == store.VoiceSendIntentUnconfirmed || it.Stage == store.VoiceSendIntentAccepted || it.Stage == store.VoiceSendIntentFailed {
			addIntent(it)
		}
	}
	return out, nil
}
