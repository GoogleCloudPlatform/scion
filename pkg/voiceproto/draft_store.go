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

package voiceproto

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultDraftTTL is the server-authoritative draft expiry window (design O6).
	DefaultDraftTTL = 120 * time.Second
	// maxRetainedDrafts bounds per-session in-memory draft records.
	maxRetainedDrafts = 64
	// defaultComposeRatePerSec and defaultComposeBurst bound user-initiated
	// blank composer submissions per session.
	defaultComposeRatePerSec = 20.0 / 60.0
	defaultComposeBurst      = 6.0
)

// DraftCounters tracks separate server-authoritative counts for drafts,
// user-composed sends, cancellations, and actual dispatches (amendment 1 & O4).
type DraftCounters struct {
	DraftsCreated      uint64
	DraftsSent         uint64
	DraftsEdited       uint64
	DraftsCanceled     uint64
	DraftsCanceledUser uint64
	DraftsSuperseded   uint64
	DraftsWithdrawn    uint64
	DraftsExpired      uint64
	UserComposedSends  uint64
	Dispatches         uint64
	ComposerOffers     uint64
}

// DraftRecord is the server-authoritative state of a single in-memory
// session-scoped draft bound to (user, session, conversation, turn, dest,
// draft_id, revision, token).
type DraftRecord struct {
	ID              string
	UserID          string
	SessionID       string
	ConversationID  string
	TurnKey         EvidenceTurnKey
	RequestID       string
	DerivedReqID    string
	UtteranceID     string
	PendingActionID string
	// Spoken marks a spoken-confirmation pending request; no wire snapshots.
	Spoken         bool
	Dest           ResolvedTarget
	Body           string
	ReasonCategory string
	Revision       int
	Seq            uint64
	Token          string
	State          DraftState
	ExpiresAt      time.Time
	MessageID      string
	FailureCode    DraftFailureCode
	CancelReason   DraftCancelReason
}

// draftStore is the in-memory, session-scoped draft state machine owned by a
// Session and guarded by s.mu. Drafts are never persisted to the Hub DB and
// are never restored across transport reconnect (design §4.1, O13).
type draftStore struct {
	activeID       string
	drafts         map[string]*DraftRecord
	draftOrder     []string
	composerOffers map[string]*DraftRecord
	nextID         uint64
	// nextSeq is a strictly monotonic per-session snapshot sequence number
	// preserved across transport reconnects so post-reconnect check_status and
	// unknown_draft snapshots always carry a seq greater than any prior frame.
	nextSeq  uint64
	counters DraftCounters

	composeRate   float64
	composeBurst  float64
	composeTokens float64
	composeLast   time.Time
}

func newDraftStore(now time.Time) *draftStore {
	return &draftStore{
		drafts:         make(map[string]*DraftRecord),
		composerOffers: make(map[string]*DraftRecord),
		composeRate:    defaultComposeRatePerSec,
		composeBurst:   defaultComposeBurst,
		composeTokens:  defaultComposeBurst,
		composeLast:    now,
	}
}

func (ds *draftStore) allowCompose(now time.Time) bool {
	if ds.composeLast.IsZero() {
		ds.composeLast = now
	}
	if elapsed := now.Sub(ds.composeLast).Seconds(); elapsed > 0 {
		ds.composeTokens += elapsed * ds.composeRate
		if ds.composeTokens > ds.composeBurst {
			ds.composeTokens = ds.composeBurst
		}
		ds.composeLast = now
	}
	if ds.composeTokens < 1.0 {
		return false
	}
	ds.composeTokens -= 1.0
	return true
}

// DeriveDraftRequestID deterministically derives the idempotent delegate
// request key from (userID, draftID, revision) so a double tap, retry, or
// post-reconnect Check Status resolves to the exact same key (design §4.3/§4.5).
func DeriveDraftRequestID(userID, draftID string, revision int) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "voice_draft_v1|%d:%s|%d:%s|%d", len(userID), userID, len(draftID), draftID, revision)
	return "drf_" + hex.EncodeToString(h.Sum(nil))[:32]
}

func newDraftToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "tok_" + hex.EncodeToString(b[:]), nil
}

func newRandomID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func draftActionsForState(state DraftState) []DraftActionKind {
	switch state {
	case DraftStateDraft:
		return []DraftActionKind{DraftActionSend, DraftActionEdit, DraftActionCancel}
	case DraftStateDeliveryUnconfirmed:
		return []DraftActionKind{DraftActionCheckStatus, DraftActionDismiss}
	case DraftStateComposer:
		return []DraftActionKind{DraftActionCompose, DraftActionDismiss}
	default:
		return []DraftActionKind{}
	}
}

func draftRecipientLabel(t ResolvedTarget) string {
	if s := strings.TrimSpace(t.DisplayName); s != "" {
		return s
	}
	if s := strings.TrimSpace(t.AgentSlug); s != "" {
		return s
	}
	return strings.TrimSpace(t.AgentID)
}

func draftProjectLabel(t ResolvedTarget) string {
	if s := strings.TrimSpace(t.ProjectName); s != "" {
		return s
	}
	if s := strings.TrimSpace(t.ProjectSlug); s != "" {
		return s
	}
	return strings.TrimSpace(t.ProjectID)
}

func mapReceiptFailureCode(reason string) DraftFailureCode {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(reason)), "_", " ")
	switch {
	case strings.Contains(norm, "rate limit"):
		return DraftFailureRateLimited
	case strings.Contains(norm, "stale") || strings.Contains(norm, "pinned destination changed"):
		return DraftFailureStaleDestination
	default:
		// Revoked, deleted, or forbidden all map to unavailable (no existence leak, §4.3).
		return DraftFailureUnavailable
	}
}

func (s *Session) nextDraftSeqLocked() uint64 {
	if s.drafts == nil {
		s.drafts = newDraftStore(s.clock())
	}
	s.drafts.nextSeq++
	return s.drafts.nextSeq
}

func (s *Session) draftSnapshotLocked(d *DraftRecord, lastAction *DraftActionResult) DraftUpdateMessage {
	d.Seq = s.nextDraftSeqLocked()
	msg := DraftUpdateMessage{
		V:              ProtocolVersion,
		Type:           TypeDraftUpdate,
		Epoch:          s.epoch,
		DraftID:        d.ID,
		Revision:       d.Revision,
		Seq:            d.Seq,
		State:          d.State,
		RecipientLabel: draftRecipientLabel(d.Dest),
		ProjectLabel:   draftProjectLabel(d.Dest),
		Body:           d.Body,
		ReasonCategory: d.ReasonCategory,
		Actions:        draftActionsForState(d.State),
		RequestID:      d.RequestID,
		MessageID:      d.MessageID,
		FailureCode:    d.FailureCode,
		CancelReason:   d.CancelReason,
		LastAction:     lastAction,
	}
	if d.State == DraftStateDraft {
		msg.Token = d.Token
		msg.ExpiresAt = d.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if d.State == DraftStateComposer {
		// Enforce content-free invariant (amendment 1).
		msg.RecipientLabel = ""
		msg.ProjectLabel = ""
		msg.Body = ""
		msg.Token = ""
		msg.ExpiresAt = ""
	}
	return msg
}

func (s *Session) emitDraftSnapshotLocked(d *DraftRecord, lastAction *DraftActionResult) {
	if !s.connected || !s.reconciled || !s.draftNegotiated || d.Spoken {
		return
	}
	_ = s.emitMessageLocked(s.draftSnapshotLocked(d, lastAction))
}

func (s *Session) emitUnknownDraftRejectionLocked(msg DraftActionMessage) {
	if !s.connected || !s.reconciled || !s.draftNegotiated {
		return
	}
	rev := msg.Revision
	if rev < 1 {
		rev = 1
	}
	draftID := msg.DraftID
	if draftID == "" {
		draftID = "unknown"
	}
	_ = s.emitMessageLocked(DraftUpdateMessage{
		V:              ProtocolVersion,
		Type:           TypeDraftUpdate,
		Epoch:          s.epoch,
		DraftID:        draftID,
		Revision:       rev,
		Seq:            s.nextDraftSeqLocked(),
		State:          DraftStateCanceled,
		RecipientLabel: "",
		ProjectLabel:   "",
		Body:           "",
		Actions:        []DraftActionKind{},
		RequestID:      DeriveDraftRequestID(s.userID, draftID, rev),
		CancelReason:   DraftCancelUser,
		LastAction: &DraftActionResult{
			ActionID: msg.ActionID,
			Outcome:  DraftActionOutcomeRejected,
			Code:     DraftRejectUnknownDraft,
		},
	})
}

func (s *Session) pruneDraftsLocked() {
	if s.drafts == nil || len(s.drafts.draftOrder) <= maxRetainedDrafts {
		return
	}
	for len(s.drafts.draftOrder) > maxRetainedDrafts {
		victimIdx := -1
		for i, id := range s.drafts.draftOrder {
			if id == s.drafts.activeID {
				continue
			}
			rec, ok := s.drafts.drafts[id]
			if !ok || rec.State.Terminal() {
				victimIdx = i
				break
			}
		}
		if victimIdx == -1 {
			break
		}
		vid := s.drafts.draftOrder[victimIdx]
		s.drafts.draftOrder = slices.Delete(s.drafts.draftOrder, victimIdx, victimIdx+1)
		delete(s.drafts.drafts, vid)
	}
}

// clearActiveDraftsOnReconnectLocked invalidates all in-memory drafts on
// disconnect/reconnect/close (design §4.5, O13: drafts are never restored).
func (s *Session) clearActiveDraftsOnReconnectLocked() {
	if s.spokenConfirm != nil {
		// Outstanding spoken approvals are never restored on resume.
		s.spokenConfirm.pending = nil
		s.spokenConfirm.armed = ""
		s.spokenConfirm.staleNext = true
		s.spokenConfirm.fence.Invalidate()
	}
	if s.drafts == nil {
		return
	}
	s.drafts.activeID = ""
	s.drafts.drafts = make(map[string]*DraftRecord)
	s.drafts.draftOrder = nil
	s.drafts.composerOffers = make(map[string]*DraftRecord)
}

// createSessionDraftLocked creates a new server-authoritative draft inside the
// session's in-memory draft store, superseding any existing active draft, and
// emits the resulting draft.update snapshot(s). Caller holds s.mu.
func (s *Session) createSessionDraftLocked(proposal DraftProposal) (string, error) {
	if s.drafts == nil {
		s.drafts = newDraftStore(s.clock())
	}
	// Max one active draft per session (§4.1): supersede prior active draft.
	if s.drafts.activeID != "" {
		if prev, ok := s.drafts.drafts[s.drafts.activeID]; ok && prev.State == DraftStateDraft {
			prev.State = DraftStateCanceled
			prev.CancelReason = DraftCancelSuperseded
			prev.Token = ""
			s.drafts.counters.DraftsCanceled++
			s.drafts.counters.DraftsSuperseded++
			s.emitDraftSnapshotLocked(prev, nil)
		}
		s.drafts.activeID = ""
	}

	tok, err := newDraftToken()
	if err != nil {
		return "", err
	}
	s.drafts.nextID++
	draftID := newRandomID("drf")
	now := s.clock()
	ttl := s.draftTTL
	if ttl <= 0 {
		ttl = DefaultDraftTTL
	}
	rec := &DraftRecord{
		ID:             draftID,
		UserID:         s.userID,
		SessionID:      s.sessionID,
		ConversationID: s.conversationID,
		TurnKey:        proposal.TurnKey,
		RequestID:      proposal.RequestID,
		UtteranceID:    proposal.UtteranceID,
		Dest:           proposal.Target,
		Body:           proposal.Body,
		ReasonCategory: string(proposal.Reason),
		Revision:       1,
		Token:          tok,
		State:          DraftStateDraft,
		ExpiresAt:      now.Add(ttl),
		Spoken:         proposal.Spoken,
	}
	s.drafts.activeID = draftID
	s.drafts.drafts[draftID] = rec
	s.drafts.draftOrder = append(s.drafts.draftOrder, draftID)
	s.drafts.counters.DraftsCreated++
	s.pruneDraftsLocked()
	s.emitDraftSnapshotLocked(rec, nil)
	return draftID, nil
}

// emitComposerOfferLocked emits a content-free draft.update(state="composer")
// offering the user-initiated blank composer path when a provider model
// proposed a send with unbound/unavailable evidence (amendment 1).
func (s *Session) emitComposerOfferLocked(requestID, reasonCategory string) string {
	if s.drafts == nil {
		s.drafts = newDraftStore(s.clock())
	}
	if !s.connected || !s.reconciled || !s.draftNegotiated {
		return ""
	}
	offerID := newRandomID("cmp")
	rec := &DraftRecord{
		ID:             offerID,
		UserID:         s.userID,
		SessionID:      s.sessionID,
		ConversationID: s.conversationID,
		RequestID:      requestID,
		ReasonCategory: reasonCategory,
		Revision:       1,
		State:          DraftStateComposer,
	}
	// Bound composer offers to avoid unbounded growth.
	if len(s.drafts.composerOffers) >= maxRetainedDrafts {
		s.drafts.composerOffers = make(map[string]*DraftRecord)
	}
	s.drafts.composerOffers[offerID] = rec
	s.drafts.counters.ComposerOffers++
	s.emitDraftSnapshotLocked(rec, nil)
	return offerID
}

// cancelActiveDraftWithdrawnLocked cancels any currently active draft when a
// speech withdrawal phrase or same-turn cancel arrives (design §4.4, O12).
func (s *Session) cancelActiveDraftWithdrawnLocked() bool {
	if s.drafts == nil || s.drafts.activeID == "" {
		return false
	}
	d, ok := s.drafts.drafts[s.drafts.activeID]
	if !ok || d.State != DraftStateDraft {
		s.drafts.activeID = ""
		return false
	}
	d.State = DraftStateCanceled
	d.CancelReason = DraftCancelWithdrawn
	d.Token = ""
	s.drafts.activeID = ""
	s.drafts.counters.DraftsCanceled++
	s.drafts.counters.DraftsWithdrawn++
	s.emitDraftSnapshotLocked(d, nil)
	return true
}

func (s *Session) sweepExpiredDraftsLocked() int {
	if s.drafts == nil || s.drafts.activeID == "" {
		return 0
	}
	d, ok := s.drafts.drafts[s.drafts.activeID]
	if !ok || d.State != DraftStateDraft {
		s.drafts.activeID = ""
		return 0
	}
	if s.clock().Before(d.ExpiresAt) {
		return 0
	}
	d.State = DraftStateExpired
	d.Token = ""
	s.drafts.activeID = ""
	s.drafts.counters.DraftsExpired++
	s.emitDraftSnapshotLocked(d, nil)
	return 1
}

// SweepExpiredDrafts checks the active draft against the session clock and
// transitions an expired draft to DraftStateExpired, emitting a draft.update
// snapshot. Returns the number of drafts expired (0 or 1).
func (s *Session) SweepExpiredDrafts() int {
	s.mu.Lock()
	n := s.sweepExpiredDraftsLocked()
	notify := s.onOutboundReady
	s.mu.Unlock()
	if n > 0 && notify != nil {
		notify()
	}
	return n
}

// DraftCounters returns a thread-safe snapshot of the session's separate
// counters for drafts, user-composed sends, cancellations, and dispatches.
func (s *Session) DraftCounters() DraftCounters {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drafts == nil {
		return DraftCounters{}
	}
	return s.drafts.counters
}

// ActiveDraft returns a copy of the session's currently active draft, if any.
func (s *Session) ActiveDraft() (DraftRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drafts == nil || s.drafts.activeID == "" {
		return DraftRecord{}, false
	}
	d, ok := s.drafts.drafts[s.drafts.activeID]
	if !ok || d.State != DraftStateDraft {
		return DraftRecord{}, false
	}
	return *d, true
}

// SetDraftAllowed controls whether the session may grant the independent
// "draft" capability during session.hello (defaults to true per O10).
func (s *Session) SetDraftAllowed(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draftAllowed = allowed
}

// DraftNegotiated reports whether the current epoch negotiated the "draft"
// capability.
func (s *Session) DraftNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draftNegotiated
}

// SetRecallAllowed controls whether the session may grant the independent
// "recall" capability during session.hello.
func (s *Session) SetRecallAllowed(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recallAllowed = allowed
}

// RecallNegotiated reports whether the current epoch negotiated the "recall"
// capability.
func (s *Session) RecallNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recallNegotiated
}

type draftActionIDCtxKey struct{}

func withDraftActionID(ctx context.Context, actionID string) context.Context {
	if actionID == "" {
		return ctx
	}
	return context.WithValue(ctx, draftActionIDCtxKey{}, actionID)
}

func draftActionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(draftActionIDCtxKey{}).(string)
	return v
}

// sessionDraftSink adapts Session's built-in in-memory draftStore to the
// DraftSink seam (CreateDraft / ConsumeDraft / SettleDraft). Every method
// acquires s.mu internally and must be invoked with s.mu released.
type sessionDraftSink struct {
	s *Session
}

var _ DraftSink = (*sessionDraftSink)(nil)

func (k *sessionDraftSink) CreateDraft(_ context.Context, proposal DraftProposal) (string, error) {
	k.s.mu.Lock()
	draftID, err := k.s.createSessionDraftLocked(proposal)
	notify := k.s.onOutboundReady
	k.s.mu.Unlock()
	if err == nil && notify != nil {
		notify()
	}
	return draftID, err
}

func (k *sessionDraftSink) ConsumeDraft(ctx context.Context, sessionID, requestID string, ref DraftRef, pinnedAgentID, pinnedFingerprint, body string) (ConsumedDraft, error) {
	s := k.s
	if hook := s.onBeforeConsumeDraft; hook != nil {
		hook()
	}
	s.mu.Lock()
	if s.drafts == nil {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("draft store unavailable")
	}
	s.sweepExpiredDraftsLocked()
	d, ok := s.drafts.drafts[ref.DraftID]
	if !ok || d == nil {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("unknown draft")
	}
	if d.State != DraftStateDraft {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("draft is not consumable")
	}
	if d.SessionID != sessionID || ref.SessionID != sessionID {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("draft session mismatch")
	}
	if d.Revision != ref.Revision {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("draft revision mismatch")
	}
	if d.Dest.AgentID != pinnedAgentID || d.Dest.Fingerprint != pinnedFingerprint {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("draft destination pin mismatch")
	}
	if d.Body != body {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("draft body mismatch")
	}
	if s.isTurnWithdrawnLocked(d.TurnKey) {
		d.State = DraftStateCanceled
		d.CancelReason = DraftCancelWithdrawn
		d.Token = ""
		if s.drafts.activeID == d.ID {
			s.drafts.activeID = ""
		}
		s.drafts.counters.DraftsCanceled++
		s.drafts.counters.DraftsWithdrawn++
		s.emitDraftSnapshotLocked(d, nil)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return ConsumedDraft{}, errors.New("draft turn withdrawn")
	}
	derivedReqID := DeriveDraftRequestID(d.UserID, d.ID, d.Revision)
	if requestID != derivedReqID || ref.RequestID != derivedReqID {
		s.mu.Unlock()
		return ConsumedDraft{}, errors.New("draft request key mismatch")
	}

	// Single atomic consume-once CAS: draft -> sending. Token is wiped and the
	// winning action_id is recorded exclusively inside the CAS before releasing
	// s.mu so racing Sends can never misattribute last_action.
	d.State = DraftStateSending
	d.Token = ""
	d.PendingActionID = draftActionIDFromContext(ctx)
	if s.drafts.activeID == d.ID {
		s.drafts.activeID = ""
	}
	d.DerivedReqID = derivedReqID
	d.RequestID = derivedReqID
	s.drafts.counters.DraftsSent++

	var lastAct *DraftActionResult
	if d.PendingActionID != "" {
		lastAct = &DraftActionResult{
			ActionID: d.PendingActionID,
			Outcome:  DraftActionOutcomeOK,
		}
	}
	s.emitDraftSnapshotLocked(d, lastAct)
	out := ConsumedDraft{
		DraftID:           d.ID,
		Revision:          d.Revision,
		Body:              d.Body,
		PinnedAgentID:     d.Dest.AgentID,
		PinnedFingerprint: d.Dest.Fingerprint,
		RequestKey:        derivedReqID,
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return out, nil
}

func (k *sessionDraftSink) SettleDraft(_ context.Context, sessionID string, ref DraftRef, outcome DraftOutcome, rec *DispatchReceipt, reason string) {
	s := k.s
	s.mu.Lock()
	if s.drafts == nil {
		s.mu.Unlock()
		return
	}
	d, ok := s.drafts.drafts[ref.DraftID]
	if !ok || d == nil || d.SessionID != sessionID || d.State != DraftStateSending {
		s.mu.Unlock()
		return
	}
	switch outcome {
	case DraftOutcomeAccepted:
		d.State = DraftStateAccepted
		if rec != nil {
			d.MessageID = rec.MessageID
		}
	case DraftOutcomeDeliveryUnconfirmed:
		d.State = DraftStateDeliveryUnconfirmed
	case DraftOutcomeAborted:
		if reason == "withdrawn" {
			d.State = DraftStateCanceled
			d.CancelReason = DraftCancelWithdrawn
			s.drafts.counters.DraftsCanceled++
			s.drafts.counters.DraftsWithdrawn++
		} else {
			d.State = DraftStateFailed
			d.FailureCode = mapReceiptFailureCode(reason)
		}
	default:
		d.State = DraftStateFailed
		d.FailureCode = mapReceiptFailureCode(reason)
	}
	var lastAct *DraftActionResult
	if d.PendingActionID != "" {
		lastAct = &DraftActionResult{
			ActionID: d.PendingActionID,
			Outcome:  DraftActionOutcomeOK,
		}
	}
	s.emitDraftSnapshotLocked(d, lastAct)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// ErrDraftNotNegotiated is returned when a client sends draft.action on a
// session epoch that did not negotiate the "draft" capability.
var ErrDraftNotNegotiated = errors.New("draft capability not negotiated")

// ErrDraftObsolete is returned when a client sends draft.action to a session
// that uses spoken confirmation, where manual and draft sends no longer exist.
var ErrDraftObsolete = errors.New("draft actions are obsolete: sending is spoken only")

// HandleDraftAction processes a client draft.action envelope against the
// session's server-authoritative draft state machine or user-initiated blank
// composer path.
func (s *Session) HandleDraftAction(ctx context.Context, msg DraftActionMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		s.mu.Unlock()
		return err
	}
	if !s.draftNegotiated {
		s.emitErrorLocked(ErrCodeInvalidMessage, "draft capability not negotiated for this session", false, "")
		s.mu.Unlock()
		return ErrDraftNotNegotiated
	}
	s.lastActivity = s.clock()
	if s.drafts == nil {
		s.drafts = newDraftStore(s.clock())
	}
	if s.spokenConfirm != nil {
		// Manual and draft sends are obsolete: sending is spoken only. No
		// frame can send, edit or compose; nothing is claimed or dispatched.
		s.spokenConfirm.counters.Refusals++
		s.emitErrorLocked(ErrCodeInvalidMessage, "draft actions are not supported; sending is spoken only", false, "")
		s.mu.Unlock()
		return ErrDraftObsolete
	}
	s.sweepExpiredDraftsLocked()

	switch msg.Action {
	case DraftActionCompose:
		return s.handleComposeActionLocked(ctx, msg)
	case DraftActionSend:
		return s.handleSendDraftActionLocked(ctx, msg)
	case DraftActionEdit:
		return s.handleEditDraftActionLocked(msg)
	case DraftActionCancel:
		return s.handleCancelDraftActionLocked(msg)
	case DraftActionCheckStatus:
		return s.handleCheckStatusActionLocked(ctx, msg)
	case DraftActionDismiss:
		return s.handleDismissDraftActionLocked(msg)
	default:
		s.mu.Unlock()
		return fmt.Errorf("unsupported draft action %q", msg.Action)
	}
}

// handleComposeActionLocked handles user-initiated blank composer submission
// (origin=ui_gesture through Session.guardedSend). Caller holds s.mu and this
// method always releases s.mu before returning.
func (s *Session) handleComposeActionLocked(ctx context.Context, msg DraftActionMessage) error {
	now := s.clock()
	composeReqID := newRandomID("cmp_req")
	if !s.drafts.allowCompose(now) {
		_, emitErr := s.emitGateToolResultLocked(composeReqID, "", msg.ActionID, ToolOutcomeDenied, nil, string(DraftFailureRateLimited))
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return emitErr
	}

	// If submitted from a content-free composer offer card, close that offer.
	if msg.DraftID != "" {
		if offer, ok := s.drafts.composerOffers[msg.DraftID]; ok {
			delete(s.drafts.composerOffers, msg.DraftID)
			offer.State = DraftStateCanceled
			offer.CancelReason = DraftCancelUser
			s.emitDraftSnapshotLocked(offer, &DraftActionResult{
				ActionID: msg.ActionID,
				Outcome:  DraftActionOutcomeOK,
			})
		}
	}

	dispatcher := s.dispatcher
	turnEpoch := s.epoch
	if dispatcher == nil {
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "voice dispatcher is not configured", true, composeReqID)
		s.mu.Unlock()
		return &ProviderStageError{Stage: ErrorStageDispatch, Err: ErrProviderUnavailable}
	}
	s.mu.Unlock()

	// Authorize the user-selected recipient against the live authorized
	// directory and obtain its live fingerprint before entering guardedSend.
	res, resolveErr := dispatcher.ResolveTarget(ctx, ResolveTargetRequest{
		PinnedAgentID: strings.TrimSpace(msg.AgentID),
	})
	if resolveErr != nil {
		s.mu.Lock()
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to resolve compose target", true, composeReqID)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return &ProviderStageError{Stage: ErrorStageDispatch, Err: resolveErr}
	}
	if res.Outcome != ResolveOutcomeResolved || res.Target == nil || strings.TrimSpace(res.Target.AgentID) == "" || strings.TrimSpace(res.Target.Fingerprint) == "" {
		s.mu.Lock()
		_, emitErr := s.emitGateToolResultLocked(composeReqID, "", msg.ActionID, ToolOutcomeDenied, nil, string(DraftFailureUnavailable))
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return emitErr
	}

	sendIn, inputErr := NewUIGestureSendInput(UIGestureSendRequest{
		TurnEpoch:         turnEpoch,
		RequestID:         composeReqID,
		ActionID:          msg.ActionID,
		PinnedAgentID:     res.Target.AgentID,
		PinnedFingerprint: res.Target.Fingerprint,
		Body:              msg.Body,
	})
	if inputErr != nil {
		s.mu.Lock()
		_, emitErr := s.emitGateToolResultLocked(composeReqID, "", msg.ActionID, ToolOutcomeDenied, nil, string(DraftFailureUnavailable))
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return emitErr
	}

	s.mu.Lock()
	s.drafts.counters.UserComposedSends++
	s.mu.Unlock()

	_, sendErr := s.guardedSend(ctx, sendIn)
	return sendErr
}

// handleSendDraftActionLocked performs consume-once atomic CAS draft->sending
// and routes the confirmed send through Session.guardedSend with origin
// draft_confirmed and pinned agent ID + fingerprint. Caller holds s.mu and
// this method always releases s.mu before returning.
func (s *Session) handleSendDraftActionLocked(ctx context.Context, msg DraftActionMessage) error {
	d, ok := s.drafts.drafts[msg.DraftID]
	if !ok || d.SessionID != s.sessionID || (s.userID != "" && d.UserID != s.userID) {
		s.emitUnknownDraftRejectionLocked(msg)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	switch d.State {
	case DraftStateSending:
		s.emitDraftSnapshotLocked(d, &DraftActionResult{
			ActionID: msg.ActionID,
			Outcome:  DraftActionOutcomeRejected,
			Code:     DraftRejectAlreadySending,
		})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	case DraftStateExpired:
		s.emitDraftSnapshotLocked(d, &DraftActionResult{
			ActionID: msg.ActionID,
			Outcome:  DraftActionOutcomeRejected,
			Code:     DraftRejectExpired,
		})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	case DraftStateDraft:
		// proceed to binding and CAS checks below
	default:
		s.emitDraftSnapshotLocked(d, &DraftActionResult{
			ActionID: msg.ActionID,
			Outcome:  DraftActionOutcomeRejected,
			Code:     DraftRejectAlreadyTerminal,
		})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	// Withdrawal check before delegating to guardedSend / ConsumeDraft (D3).
	if s.isTurnWithdrawnLocked(d.TurnKey) {
		d.State = DraftStateCanceled
		d.CancelReason = DraftCancelWithdrawn
		d.Token = ""
		if s.drafts.activeID == d.ID {
			s.drafts.activeID = ""
		}
		s.drafts.counters.DraftsCanceled++
		s.drafts.counters.DraftsWithdrawn++
		s.emitDraftSnapshotLocked(d, &DraftActionResult{
			ActionID: msg.ActionID,
			Outcome:  DraftActionOutcomeRejected,
			Code:     DraftRejectAlreadyTerminal,
		})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	// Strict binding tuple check (design §4.2): revision + constant-time token.
	if d.Revision != msg.Revision || subtle.ConstantTimeCompare([]byte(d.Token), []byte(msg.Token)) != 1 {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{
			ActionID: msg.ActionID,
			Outcome:  DraftActionOutcomeRejected,
			Code:     DraftRejectStaleRevision,
		})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	derivedReqID := DeriveDraftRequestID(d.UserID, d.ID, d.Revision)
	sendIn, inputErr := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
		TurnEpoch: s.epoch,
		TurnKey:   d.TurnKey,
		RequestID: derivedReqID,
		ActionID:  msg.ActionID,
		DraftRef: DraftRef{
			DraftID:   d.ID,
			SessionID: s.sessionID,
			RequestID: derivedReqID,
			Revision:  d.Revision,
		},
		PinnedAgentID:     d.Dest.AgentID,
		PinnedFingerprint: d.Dest.Fingerprint,
		Body:              d.Body,
	})
	if inputErr != nil {
		d.State = DraftStateFailed
		d.FailureCode = DraftFailureUnavailable
		d.Token = ""
		if s.drafts.activeID == d.ID {
			s.drafts.activeID = ""
		}
		s.emitDraftSnapshotLocked(d, &DraftActionResult{
			ActionID: msg.ActionID,
			Outcome:  DraftActionOutcomeOK,
		})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	sendIn.UtteranceID = d.UtteranceID
	s.mu.Unlock()

	// Dispatch outside s.mu through the single choke point Session.guardedSend.
	// sessionDraftSink.ConsumeDraft performs the single atomic CAS draft->sending
	// and sessionDraftSink.SettleDraft transitions to the terminal state.
	outcome, sendErr := s.guardedSend(ctx, sendIn)
	if outcome.Kind == SendOutcomeBlocked && sendErr == nil {
		// If another concurrent action won the ConsumeDraft CAS first, emit a
		// truthful rejection snapshot correlated to msg.ActionID.
		s.mu.Lock()
		if cur, ok := s.drafts.drafts[msg.DraftID]; ok && cur.PendingActionID != msg.ActionID {
			code := DraftRejectAlreadyTerminal
			switch cur.State {
			case DraftStateSending:
				code = DraftRejectAlreadySending
			case DraftStateExpired:
				code = DraftRejectExpired
			}
			s.emitDraftSnapshotLocked(cur, &DraftActionResult{
				ActionID: msg.ActionID,
				Outcome:  DraftActionOutcomeRejected,
				Code:     code,
			})
			notify := s.onOutboundReady
			s.mu.Unlock()
			if notify != nil {
				notify()
			}
			return nil
		}
		s.mu.Unlock()
	}
	return sendErr
}

func (s *Session) handleEditDraftActionLocked(msg DraftActionMessage) error {
	d, ok := s.drafts.drafts[msg.DraftID]
	if !ok || d.SessionID != s.sessionID || (s.userID != "" && d.UserID != s.userID) {
		s.emitUnknownDraftRejectionLocked(msg)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.State == DraftStateSending {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectAlreadySending})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.State == DraftStateExpired {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectExpired})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.State != DraftStateDraft {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectAlreadyTerminal})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.Revision != msg.Revision || subtle.ConstantTimeCompare([]byte(d.Token), []byte(msg.Token)) != 1 {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectStaleRevision})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	trimmed := strings.TrimSpace(msg.Body)
	if trimmed == "" || len(msg.Body) > MaxDraftBodyBytes {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectInvalidBody})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	newTok, err := newDraftToken()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	ttl := s.draftTTL
	if ttl <= 0 {
		ttl = DefaultDraftTTL
	}
	d.Revision++
	d.Token = newTok
	d.Body = msg.Body
	d.ExpiresAt = s.clock().Add(ttl)
	s.drafts.counters.DraftsEdited++

	s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeOK})
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return nil
}

func (s *Session) handleCancelDraftActionLocked(msg DraftActionMessage) error {
	d, ok := s.drafts.drafts[msg.DraftID]
	if !ok || d.SessionID != s.sessionID || (s.userID != "" && d.UserID != s.userID) {
		s.emitUnknownDraftRejectionLocked(msg)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.State == DraftStateSending {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectAlreadySending})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.State == DraftStateExpired {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectExpired})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.State != DraftStateDraft {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectAlreadyTerminal})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.Revision != msg.Revision || subtle.ConstantTimeCompare([]byte(d.Token), []byte(msg.Token)) != 1 {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectStaleRevision})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	d.State = DraftStateCanceled
	d.CancelReason = DraftCancelUser
	d.Token = ""
	if s.drafts.activeID == d.ID {
		s.drafts.activeID = ""
	}
	s.drafts.counters.DraftsCanceled++
	s.drafts.counters.DraftsCanceledUser++

	s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeOK})
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return nil
}

// handleCheckStatusActionLocked invokes read-only Dispatcher.Reconcile using
// the deterministic (user, draft_id, revision) key — never re-dispatching.
// Works both in the originating session and after reconnect (design §4.5).
func (s *Session) handleCheckStatusActionLocked(ctx context.Context, msg DraftActionMessage) error {
	d := s.drafts.drafts[msg.DraftID]
	if d != nil && d.State != DraftStateDeliveryUnconfirmed {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectNotAllowed})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	dispatcher := s.dispatcher
	if dispatcher == nil {
		s.mu.Unlock()
		return errors.New("voice dispatcher is not configured")
	}
	reqID := DeriveDraftRequestID(s.userID, msg.DraftID, msg.Revision)
	if d != nil && d.DerivedReqID != "" {
		reqID = d.DerivedReqID
	}
	turnEpoch := s.epoch
	s.mu.Unlock()

	rec, err := dispatcher.Reconcile(ctx, reqID)

	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.mu.Unlock()
		return nil
	}
	// Re-lookup after re-acquiring s.mu in case a concurrent dismiss or
	// reconnect cleared the prior record while Reconcile was in flight.
	d = s.drafts.drafts[msg.DraftID]
	if d == nil {
		// Post-reconnect check_status: synthesize a non-restored status record
		// for this snapshot without restoring any sendable draft.
		d = &DraftRecord{
			ID:           msg.DraftID,
			UserID:       s.userID,
			SessionID:    s.sessionID,
			RequestID:    reqID,
			DerivedReqID: reqID,
			Revision:     msg.Revision,
			State:        DraftStateDeliveryUnconfirmed,
		}
	}
	switch {
	case err != nil || rec.Outcome == ToolOutcomeUnknown:
		// Absence of a row is not proof of non-delivery for an in-flight send (§4.5).
		d.State = DraftStateDeliveryUnconfirmed
	case rec.Outcome == ToolOutcomeAccepted:
		d.State = DraftStateAccepted
		d.MessageID = rec.MessageID
		if rec.Recipient != "" && d.Dest.DisplayName == "" {
			d.Dest.DisplayName = rec.Recipient
			d.Dest.ProjectName = rec.Project
		}
		toolMsg := ToolResultMessage{
			V:         ProtocolVersion,
			Type:      TypeToolResult,
			Epoch:     s.epoch,
			RequestID: reqID,
			ActionID:  msg.ActionID,
			Outcome:   ToolOutcomeAccepted,
			MessageID: rec.MessageID,
			Recipient: rec.Recipient,
			Project:   rec.Project,
		}
		if toolMsg.Validate() == nil {
			_ = s.emitMessageLocked(toolMsg)
		}
	case rec.Outcome == ToolOutcomeDenied:
		d.State = DraftStateFailed
		d.FailureCode = DraftFailureUnavailable
	default:
		d.State = DraftStateDeliveryUnconfirmed
	}
	s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeOK})
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return nil
}

func (s *Session) handleDismissDraftActionLocked(msg DraftActionMessage) error {
	if offer, ok := s.drafts.composerOffers[msg.DraftID]; ok {
		delete(s.drafts.composerOffers, msg.DraftID)
		offer.State = DraftStateCanceled
		offer.CancelReason = DraftCancelUser
		s.emitDraftSnapshotLocked(offer, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeOK})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	d, ok := s.drafts.drafts[msg.DraftID]
	if !ok || d.SessionID != s.sessionID || (s.userID != "" && d.UserID != s.userID) {
		s.emitUnknownDraftRejectionLocked(msg)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if d.State != DraftStateDeliveryUnconfirmed {
		s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeRejected, Code: DraftRejectNotAllowed})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	delete(s.drafts.drafts, d.ID)
	s.drafts.draftOrder = slices.DeleteFunc(s.drafts.draftOrder, func(id string) bool {
		return id == d.ID
	})
	d.State = DraftStateCanceled
	d.CancelReason = DraftCancelUser
	s.emitDraftSnapshotLocked(d, &DraftActionResult{ActionID: msg.ActionID, Outcome: DraftActionOutcomeOK})
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return nil
}
