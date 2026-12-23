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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

const (
	// ProposalTTL bounds how long a server-held propose_memory preview remains
	// eligible for POST /api/v1/voice/memory confirmation.
	ProposalTTL = 5 * time.Minute

	memoryPausedCaption = "Memory is paused. Resume it in Profile -> Voice -> Memory to save new memories."
	memoryChangedPrompt = "Your saved memory or project access changed. Which project or agent did you mean?"
)

// ProposalState tracks the lifecycle of a server-held voice memory proposal.
type ProposalState string

const (
	ProposalStatePending    ProposalState = "pending"
	ProposalStateSaving     ProposalState = "saving"
	ProposalStateSaved      ProposalState = "saved"
	ProposalStateCanceled   ProposalState = "canceled"
	ProposalStateSuperseded ProposalState = "superseded"
	ProposalStateExpired    ProposalState = "expired"
	ProposalStatePaused     ProposalState = "paused"
)

// ProposalCheckOutcome classifies Session.VerifyProposal results.
type ProposalCheckOutcome int

const (
	ProposalCheckNotFound ProposalCheckOutcome = iota
	ProposalCheckInvalidated
	ProposalCheckPaused
	ProposalCheckValid
)

// ServerProposal is held in Session memory (zero DB writes) until the user
// explicitly saves via POST /api/v1/voice/memory or cancels via card.action.
type ServerProposal struct {
	ProposalID            string
	ProposalMemoryVersion int64
	State                 ProposalState
	CreatedAt             time.Time
	ExpiresAt             time.Time
}

// MemoryProposalPrepareResult is returned by MemorySessionHooks.PrepareProposal
// after running read-only content validation, scope resolution, duplicate-key
// detection, and 20-entry limit checks. Zero DB writes occur here.
type MemoryProposalPrepareResult struct {
	Rejected           bool
	RejectCaption      string
	Kind               string
	Key                string
	Value              string
	DisplayText        string
	Scope              string // "global" | "project"
	ProjectID          string
	ProjectLabel       string
	AtLimit            bool
	ConflictExistingID string
	MemoryVersion      int64
}

// MemoryListResult is returned by MemorySessionHooks.ListMemory for the
// deterministic "What do you remember about me?" read-only tool call.
type MemoryListResult struct {
	State         memory.MemoryState
	MemoryVersion int64
	Caption       string
	Used          []memory.UsedRef
	Entries       []memory.HydratedEntry
}

// MemorySessionHooks supplies optional Hub-owned read-only callbacks for
// personal memory without coupling pkg/voiceproto to pkg/hub or pkg/store.
type MemorySessionHooks struct {
	PrepareProposal  func(ctx context.Context, call memory.ProposeMemoryCall) (MemoryProposalPrepareResult, error)
	VerifyBeforeEmit func(ctx context.Context, turnMemoryVersion int64, snap memory.MemorySnapshot) (ok bool, newSnap memory.MemorySnapshot, reason MemoryInvalidatedReason, invalidatedIDs []string)
	RetryHydrate     func(ctx context.Context) (memory.MemorySnapshot, error)
	ListMemory       func(ctx context.Context) (MemoryListResult, error)
}

// SetMemoryAllowed records whether hub.voice_memory is enabled for this session.
func (s *Session) SetMemoryAllowed(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memoryAllowed = allowed
}

// MemoryNegotiated reports whether the "memory" capability was negotiated for
// the active session epoch.
func (s *Session) MemoryNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memoryNegotiated
}

// SetMemoryHooks registers optional Hub-owned memory callbacks.
func (s *Session) SetMemoryHooks(hooks MemorySessionHooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memoryHooks = hooks
}

// MemoryVersion returns the session's current monotonic memory version.
func (s *Session) MemoryVersion() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memoryVersion
}

// MemorySnapshot returns a deep copy of the session's current memory snapshot.
func (s *Session) MemorySnapshot() memory.MemorySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memorySnapshot.Clone()
}

// SetMemorySnapshot sets the initial hydrated memory snapshot at session start
// (before HandleHello).
func (s *Session) SetMemorySnapshot(snap memory.MemorySnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memorySnapshot = snap.Clone()
	if snap.Version > s.memoryVersion {
		s.memoryVersion = snap.Version
	}
}

// ApplyMemorySnapshot applies a newly hydrated MemorySnapshot using monotonic
// version ordering so an older in-flight retry_memory result can never
// overwrite a newer Pause or mutation (higher memory_version).
//
// Returns true if snap was applied, false if discarded as stale.
func (s *Session) ApplyMemorySnapshot(snap memory.MemorySnapshot, emitStatus bool) bool {
	var provider Provider
	var notify func()
	var applied bool

	s.mu.Lock()
	if s.shouldAcceptMemorySnapshotLocked(snap) {
		s.memorySnapshot = snap.Clone()
		if snap.Version > s.memoryVersion {
			s.memoryVersion = snap.Version
		}
		if snap.State == memory.StatePaused {
			s.supersedePendingProposalsLocked(ProposalStatePaused)
		}
		provider = s.provider
		if emitStatus && s.connected && s.reconciled && s.memoryNegotiated {
			_ = s.emitMemoryStatusLocked(nil)
			notify = s.onOutboundReady
		}
		applied = true
	}
	s.mu.Unlock()

	if applied {
		if rp, ok := provider.(memory.MemoryRefreshProvider); ok && rp != nil {
			rp.RefreshMemoryContext(snap.Clone())
		}
		if notify != nil {
			notify()
		}
	}
	return applied
}

func (s *Session) shouldAcceptMemorySnapshotLocked(snap memory.MemorySnapshot) bool {
	// Never regress to a lower memory_version.
	if snap.Version < s.memoryVersion {
		return false
	}
	// At equal version, never overwrite an authoritative paused state with a
	// non-paused snapshot (a resume always increments memory_version).
	if snap.Version == s.memoryVersion && s.memorySnapshot.State == memory.StatePaused && snap.State != memory.StatePaused {
		return false
	}
	return true
}

// InvalidateMemory handles a cross-Hub or mid-flight memory change:
//   - ignores stale versions (< s.memoryVersion),
//   - cancels any in-flight turn and synthesis (bumping outputFence),
//   - discards non-reply active playback audio,
//   - supersedes any pending proposals,
//   - updates snapshot/version and refreshes provider context (outside s.mu),
//   - emits memory.invalidated, memory.status, and (when a turn was in flight)
//     a neutral recovery caption.
func (s *Session) InvalidateMemory(newVersion int64, reason MemoryInvalidatedReason, invalidatedIDs []string, newSnap memory.MemorySnapshot) bool {
	var provider Provider
	var notify func()

	s.mu.Lock()
	effectiveVersion := newVersion
	if newSnap.Version > effectiveVersion {
		effectiveVersion = newSnap.Version
	}
	if effectiveVersion > 0 && effectiveVersion < s.memoryVersion {
		s.mu.Unlock()
		return false
	}
	isDegraded := newSnap.State == memory.StateDegradedSlow || newSnap.State == memory.StateUnavailable
	if isDegraded {
		// Do not version-pin s.memoryVersion to an unhydrated degraded snapshot
		// so the next pre-turn check or retry_memory re-hydrates cleanly.
		newSnap.Version = 0
		newSnap.Entries = nil
		newSnap.LoadedCount = 0
		s.memorySnapshot = newSnap.Clone()
	} else {
		if effectiveVersion > s.memoryVersion {
			s.memoryVersion = effectiveVersion
		}
		newSnap.Version = s.memoryVersion
		s.memorySnapshot = newSnap.Clone()
	}

	// Ensure the provider drops any stale entries immediately even when the
	// snapshot is degraded, without pinning a lower version that would be
	// ignored by RefreshMemoryContext's monotonic version guard.
	providerSnap := newSnap.Clone()
	if isDegraded {
		providerVer := s.memoryVersion
		if effectiveVersion > providerVer {
			providerVer = effectiveVersion
		}
		providerSnap.Version = providerVer
	}

	hadInFlight := s.inFlightTurnID != 0 || s.activeSynthID != 0
	inFlightUtteranceID := s.runningUtteranceID

	if reason == MemoryInvalidatedPaused {
		s.supersedePendingProposalsLocked(ProposalStatePaused)
	} else {
		s.supersedePendingProposalsLocked(ProposalStateSuperseded)
	}

	if hadInFlight {
		s.cancelInFlightTurnLocked()
		s.cancelInFlightSynthLocked()
		if s.activePlayback != nil && s.activePlayback.Kind != PlaybackKindReply {
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "memory invalidated",
				timelineDetail: "memory_invalidated",
				replyState:     CardPlaybackInterrupted,
			})
		}
	}

	provider = s.provider
	if s.connected && s.reconciled && s.memoryNegotiated {
		_ = s.emitMessageLocked(MemoryInvalidatedMessage{
			V:                   ProtocolVersion,
			Type:                TypeMemoryInvalidated,
			Epoch:               s.epoch,
			UtteranceID:         inFlightUtteranceID,
			MemoryVersion:       s.memoryVersion,
			InvalidatedEntryIDs: invalidatedIDs,
			Reason:              reason,
		})
		_ = s.emitMemoryStatusLocked(invalidatedIDs)
		if hadInFlight {
			s.emitTextReceiptLocked("", inFlightUtteranceID, memoryChangedPrompt)
		}
		notify = s.onOutboundReady
	}
	s.mu.Unlock()

	if rp, ok := provider.(memory.MemoryRefreshProvider); ok && rp != nil {
		rp.RefreshMemoryContext(providerSnap)
	}
	if notify != nil {
		notify()
	}
	return true
}

// ClearMemoryContext resets the session's personal memory snapshot and version
// to 0, supersedes any pending proposals, and clears the provider's memory
// context. Resetting memoryVersion to 0 ensures a subsequent memory-negotiated
// reconnect re-hydrates cleanly even if DB memory_version has not changed.
func (s *Session) ClearMemoryContext() {
	emptySnap := memory.MemorySnapshot{
		State:   memory.StateEmpty,
		Version: 0,
	}
	s.mu.Lock()
	s.memoryVersion = 0
	s.memorySnapshot = emptySnap.Clone()
	s.supersedePendingProposalsLocked(ProposalStateSuperseded)
	provider := s.provider
	s.mu.Unlock()

	if lp, ok := provider.(memory.MemoryLifecycleProvider); ok && lp != nil {
		lp.ClearMemoryContext()
	} else if rp, ok := provider.(memory.MemoryRefreshProvider); ok && rp != nil {
		rp.RefreshMemoryContext(emptySnap.Clone())
	}
}

// EnableMemoryContext applies a freshly hydrated memory snapshot on a
// memory-negotiated reconnect, enabling personal memory on the provider and
// refreshing provider context.
func (s *Session) EnableMemoryContext(snap memory.MemorySnapshot) {
	s.mu.Lock()
	s.memorySnapshot = snap.Clone()
	s.memoryVersion = snap.Version
	provider := s.provider
	s.mu.Unlock()

	if lp, ok := provider.(memory.MemoryLifecycleProvider); ok && lp != nil {
		lp.SetMemoryEnabled(true)
	}
	if rp, ok := provider.(memory.MemoryRefreshProvider); ok && rp != nil {
		rp.RefreshMemoryContext(snap.Clone())
	}
}

// BeginProposalSave atomically checks whether proposalID is a live, pending
// server-held proposal in this Session matching currentMemoryVersion (and not
// paused or expired) and transitions it from pending -> saving under s.mu so
// concurrent POST requests with the same proposal_id cannot both proceed.
func (s *Session) BeginProposalSave(proposalID string, proposalMemoryVersion *int64, currentMemoryVersion int64, paused bool) ProposalCheckOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.proposals[proposalID]
	if !ok {
		return ProposalCheckNotFound
	}
	if paused || s.memorySnapshot.State == memory.StatePaused {
		return ProposalCheckPaused
	}
	now := s.clock()
	if !now.Before(p.ExpiresAt) {
		if p.State == ProposalStatePending || p.State == ProposalStateSaving {
			p.State = ProposalStateExpired
		}
		return ProposalCheckInvalidated
	}
	if p.State != ProposalStatePending {
		return ProposalCheckInvalidated
	}
	if p.ProposalMemoryVersion != currentMemoryVersion {
		p.State = ProposalStateSuperseded
		return ProposalCheckInvalidated
	}
	if proposalMemoryVersion != nil && *proposalMemoryVersion != p.ProposalMemoryVersion {
		return ProposalCheckInvalidated
	}
	p.State = ProposalStateSaving
	return ProposalCheckValid
}

// ReleaseProposalSave transitions a reserved proposal back from saving ->
// pending so a retryable replacement flow (e.g. after 409 memory_limit_reached)
// can reuse the same proposal_id. If the proposal was canceled, superseded,
// paused, or expired while saving, it remains invalidated.
func (s *Session) ReleaseProposalSave(proposalID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.proposals[proposalID]
	if !ok || p.State != ProposalStateSaving {
		return
	}
	if !s.clock().Before(p.ExpiresAt) {
		p.State = ProposalStateExpired
		return
	}
	p.State = ProposalStatePending
}

// ProposalState returns the current lifecycle state of proposalID, or "" if
// not present in this session.
func (s *Session) ProposalState(proposalID string) ProposalState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.proposals[proposalID]; ok {
		return p.State
	}
	return ""
}

// MarkProposalSaved transitions a reserved proposal from saving -> saved
// strictly after POST /api/v1/voice/memory succeeds with 201 Created.
func (s *Session) MarkProposalSaved(proposalID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.proposals[proposalID]
	if !ok || p.State != ProposalStateSaving {
		return false
	}
	p.State = ProposalStateSaved
	return true
}

func (s *Session) supersedePendingProposalsLocked(newState ProposalState) {
	for _, p := range s.proposals {
		if p.State == ProposalStatePending || p.State == ProposalStateSaving {
			p.State = newState
		}
	}
}

func (s *Session) emitMemoryStatusLocked(invalidatedIDs []string) error {
	state := s.memorySnapshot.State
	if !state.Valid() {
		state = memory.StateEmpty
	}
	loaded := s.memorySnapshot.LoadedCount
	if loaded == 0 && len(s.memorySnapshot.Entries) > 0 {
		loaded = len(s.memorySnapshot.Entries)
	}
	return s.emitMessageLocked(MemoryStatusMessage{
		V:                   ProtocolVersion,
		Type:                TypeMemoryStatus,
		Epoch:               s.epoch,
		State:               state,
		MemoryVersion:       s.memoryVersion,
		LoadedCount:         loaded,
		SavedCount:          s.memorySnapshot.SavedCount,
		InvalidatedEntryIDs: invalidatedIDs,
	})
}

func (s *Session) handleProposeMemoryTurnLocked(
	turnCtx context.Context,
	turnEpoch, turnID uint64,
	turnMemoryVersion int64,
	utteranceID string,
	call memory.ProposeMemoryCall,
) error {
	if !s.memoryNegotiated {
		s.emitTextReceiptLocked("", utteranceID, "Personal memory is not enabled for this session.")
		s.mu.Unlock()
		return nil
	}
	if s.memorySnapshot.State == memory.StatePaused {
		s.emitTextReceiptLocked("", utteranceID, memoryPausedCaption)
		s.mu.Unlock()
		return nil
	}

	prepareFn := s.memoryHooks.PrepareProposal
	curVer := s.memoryVersion
	s.mu.Unlock()

	var prep MemoryProposalPrepareResult
	if prepareFn != nil {
		var err error
		prep, err = prepareFn(turnCtx, call)
		if err != nil {
			s.mu.Lock()
			if s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
				s.emitTextReceiptLocked("", utteranceID, "Unable to prepare memory preview right now.")
			}
			s.mu.Unlock()
			return nil
		}
	} else {
		prep = MemoryProposalPrepareResult{
			Kind:          strings.TrimSpace(call.Kind),
			Key:           strings.TrimSpace(call.Key),
			Value:         strings.TrimSpace(call.Value),
			DisplayText:   strings.TrimSpace(call.DisplayText),
			Scope:         "global",
			MemoryVersion: curVer,
		}
	}

	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_propose_memory")
		s.mu.Unlock()
		return nil
	}
	if s.memorySnapshot.State == memory.StatePaused {
		s.emitTextReceiptLocked("", utteranceID, memoryPausedCaption)
		s.mu.Unlock()
		return nil
	}
	if prep.Rejected {
		caption := strings.TrimSpace(prep.RejectCaption)
		if caption == "" {
			caption = "That cannot be saved to personal memory."
		}
		s.emitTextReceiptLocked("", utteranceID, caption)
		s.mu.Unlock()
		return nil
	}

	if prep.DisplayText == "" {
		prep.DisplayText = fmt.Sprintf("%s -> %s", prep.Key, prep.Value)
	}
	if prep.Scope == "" {
		prep.Scope = "global"
	}

	// Supersede any prior pending proposal before recording the new one.
	s.supersedePendingProposalsLocked(ProposalStateSuperseded)
	s.nextProposalSeq++
	proposalID := fmt.Sprintf("prop_%s_%d", s.sessionID, s.nextProposalSeq)
	now := s.clock()
	if s.proposals == nil {
		s.proposals = make(map[string]*ServerProposal)
	}
	s.proposals[proposalID] = &ServerProposal{
		ProposalID:            proposalID,
		ProposalMemoryVersion: prep.MemoryVersion,
		State:                 ProposalStatePending,
		CreatedAt:             now,
		ExpiresAt:             now.Add(ProposalTTL),
	}

	msg := MemoryProposalMessage{
		V:                     ProtocolVersion,
		Type:                  TypeMemoryProposal,
		Epoch:                 s.epoch,
		UtteranceID:           utteranceID,
		ProposalID:            proposalID,
		ProposalMemoryVersion: prep.MemoryVersion,
		Kind:                  prep.Kind,
		Key:                   prep.Key,
		Value:                 prep.Value,
		DisplayText:           prep.DisplayText,
		Scope:                 prep.Scope,
		ProjectID:             prep.ProjectID,
		ProjectLabel:          prep.ProjectLabel,
		AtLimit:               prep.AtLimit,
		ConflictExistingID:    prep.ConflictExistingID,
	}
	if err := msg.Validate(); err != nil {
		delete(s.proposals, proposalID)
		s.emitTextReceiptLocked("", utteranceID, "Unable to prepare memory preview right now.")
		s.mu.Unlock()
		return nil
	}
	_ = s.emitMessageLocked(msg)
	s.mu.Unlock()
	return nil
}

// HandleMemoryCardAction processes cancel_memory and retry_memory card actions
// after validating the envelope, epoch, and reconciled session state.
func (s *Session) HandleMemoryCardAction(ctx context.Context, msg CardActionMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()
	_, err := s.handleMemoryCardActionLocked(ctx, msg)
	return err
}

func (s *Session) handleMemoryCardActionLocked(ctx context.Context, msg CardActionMessage) (bool, error) {
	switch msg.Action {
	case CardActionCancelMemory:
		if !s.memoryNegotiated {
			return true, errors.New("memory capability is not negotiated")
		}
		if p, ok := s.proposals[msg.ProposalID]; ok && (p.State == ProposalStatePending || p.State == ProposalStateSaving) {
			p.State = ProposalStateCanceled
		}
		return true, nil

	case CardActionRetryMemory:
		if !s.memoryNegotiated {
			return true, errors.New("memory capability is not negotiated")
		}
		retryFn := s.memoryHooks.RetryHydrate
		if retryFn == nil {
			_ = s.emitMemoryStatusLocked(nil)
			return true, nil
		}
		s.mu.Unlock()
		newSnap, err := retryFn(ctx)
		if err != nil {
			newSnap = memory.MemorySnapshot{
				State: memory.StateUnavailable,
			}
		}
		s.ApplyMemorySnapshot(newSnap, true)
		s.mu.Lock()
		return true, nil
	default:
		return false, nil
	}
}

// checkMemoryBeforeEmit runs the Layer 3 pre-emit DB version and live authz
// recheck when the turn had active hydrated memory. Caller must NOT hold s.mu.
// Returns true if the turn is still valid to emit, false if it was invalidated
// and discarded.
func (s *Session) checkMemoryBeforeEmit(turnCtx context.Context, turnMemoryVersion int64, turnSnap memory.MemorySnapshot) bool {
	if turnSnap.State != memory.StateActive || len(turnSnap.Entries) == 0 {
		return true
	}
	s.mu.Lock()
	verifyFn := s.memoryHooks.VerifyBeforeEmit
	s.mu.Unlock()
	if verifyFn == nil {
		return true
	}
	ok, newSnap, reason, invalidatedIDs := verifyFn(turnCtx, turnMemoryVersion, turnSnap)
	if ok {
		return true
	}
	if reason == "" {
		reason = MemoryInvalidatedAccessChanged
	}
	s.InvalidateMemory(newSnap.Version, reason, invalidatedIDs, newSnap)
	return false
}

// FormatDeterministicMemorySummary renders a deterministic Hub-authored spoken
// and captioned summary of currently authorized personal memory entries for
// "What do you remember about me?", bypassing #12544 verbatim-reply quote rules.
func FormatDeterministicMemorySummary(state memory.MemoryState, entries []memory.HydratedEntry) string {
	switch state {
	case memory.StatePaused:
		return "Memory is paused. Resume it in Profile -> Voice -> Memory to use your saved memories."
	case memory.StateUnavailable, memory.StateDegradedSlow:
		return "Saved memory is unavailable right now."
	}
	if len(entries) == 0 {
		return "You don't have any saved memories right now. You can add one in Profile -> Voice -> Memory."
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		scopeLabel := strings.TrimSpace(e.ScopeLabel)
		if scopeLabel == "" {
			if e.Scope == "project" {
				scopeLabel = "Project"
			} else {
				scopeLabel = "Global"
			}
		}
		if e.Kind == "alias" {
			parts = append(parts, fmt.Sprintf("'%s' means %s (%s)", e.NormalizedKey, e.NormalizedValue, scopeLabel))
		} else if dt := strings.TrimSpace(e.DisplayText); dt != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", dt, scopeLabel))
		} else {
			parts = append(parts, fmt.Sprintf("%s: %s (%s)", e.NormalizedKey, e.NormalizedValue, scopeLabel))
		}
	}
	if len(parts) == 1 {
		return fmt.Sprintf("I remember 1 thing: %s. You can edit or forget it in Profile -> Voice -> Memory.", parts[0])
	}
	list := strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1]
	return fmt.Sprintf("I remember %d things: %s. You can edit or forget them in Profile -> Voice -> Memory.", len(parts), list)
}

// UsedRefsFromHydrated converts hydrated entries into client-facing UsedRef
// attribution items for answer.source.memory_used.
func UsedRefsFromHydrated(entries []memory.HydratedEntry) []memory.UsedRef {
	if len(entries) == 0 {
		return nil
	}
	out := make([]memory.UsedRef, 0, min(len(entries), memory.MaxUsedRefs))
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		if len(out) >= memory.MaxUsedRefs {
			break
		}
		if e.ID == "" || seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		scope := e.Scope
		if scope != "project" {
			scope = "global"
		}
		scopeLabel := strings.TrimSpace(e.ScopeLabel)
		if scopeLabel == "" {
			if scope == "project" {
				scopeLabel = "Project"
			} else {
				scopeLabel = "Global"
			}
		}
		displayLabel := fmt.Sprintf("%s → %s", e.NormalizedKey, e.NormalizedValue)
		if e.Kind != "alias" && strings.TrimSpace(e.DisplayText) != "" {
			displayLabel = strings.TrimSpace(e.DisplayText)
		}
		ref := memory.UsedRef{
			EntryID:      e.ID,
			Kind:         e.Kind,
			Key:          e.NormalizedKey,
			Value:        e.NormalizedValue,
			Scope:        scope,
			ScopeLabel:   scopeLabel,
			DisplayLabel: displayLabel,
		}
		if ref.Validate() == nil {
			out = append(out, ref)
		}
	}
	return out
}

func (s *Session) handleListMemoryTurnLocked(
	turnCtx context.Context,
	turnEpoch, turnID uint64,
	turnMemoryVersion int64,
	utteranceID, reqID string,
	call memory.ListMemoryCall,
) error {
	if !s.memoryNegotiated {
		s.emitTextReceiptLocked("", utteranceID, "Personal memory is not enabled for this session.")
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", utteranceID)
		if s.inFlightTurnID == turnID {
			s.inFlightTurnID = 0
			s.inFlightCancel = nil
		}
		s.mu.Unlock()
		return nil
	}
	if call.RequestID != "" {
		reqID = call.RequestID
	}
	if s.memorySnapshot.State == memory.StatePaused {
		s.emitTextReceiptLocked("", utteranceID, FormatDeterministicMemorySummary(memory.StatePaused, nil))
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", utteranceID)
		if s.inFlightTurnID == turnID {
			s.inFlightTurnID = 0
			s.inFlightCancel = nil
		}
		s.mu.Unlock()
		return nil
	}

	listFn := s.memoryHooks.ListMemory
	fallbackSnap := s.memorySnapshot.Clone()
	s.mu.Unlock()

	var res MemoryListResult
	if listFn != nil {
		var err error
		res, err = listFn(turnCtx)
		if err != nil {
			res = MemoryListResult{
				State:   memory.StateUnavailable,
				Caption: FormatDeterministicMemorySummary(memory.StateUnavailable, nil),
			}
		}
	} else {
		res = MemoryListResult{
			State:         fallbackSnap.State,
			MemoryVersion: fallbackSnap.Version,
			Caption:       FormatDeterministicMemorySummary(fallbackSnap.State, fallbackSnap.Entries),
			Used:          UsedRefsFromHydrated(fallbackSnap.Entries),
			Entries:       fallbackSnap.Entries,
		}
	}

	if len(res.Entries) > 0 {
		checkVer := turnMemoryVersion
		if res.MemoryVersion > checkVer {
			checkVer = res.MemoryVersion
		}
		checkSnap := memory.MemorySnapshot{
			State:   memory.StateActive,
			Version: checkVer,
			Entries: res.Entries,
		}
		if !s.checkMemoryBeforeEmit(turnCtx, checkVer, checkSnap) {
			return nil
		}
	}

	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_list_memory")
		s.mu.Unlock()
		return nil
	}
	if strings.TrimSpace(res.Caption) == "" {
		res.Caption = FormatDeterministicMemorySummary(res.State, res.Entries)
	}
	if len(res.Used) > 0 && (s.recall.enabled || s.memoryNegotiated) {
		_ = s.emitMessageLocked(AnswerSourceMessage{
			V:           ProtocolVersion,
			Type:        TypeAnswerSource,
			Epoch:       s.epoch,
			UtteranceID: utteranceID,
			RequestID:   reqID,
			State:       AnswerSourceVerified,
			AnswerKind:  AnswerKindRecall,
			MemoryUsed:  res.Used,
			AsOf:        s.clock().UTC(),
		})
	}
	s.emitTextReceiptLocked("", utteranceID, res.Caption)
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", utteranceID)
	if s.inFlightTurnID == turnID {
		s.inFlightTurnID = 0
		s.inFlightCancel = nil
	}
	if s.canEmitAudioLocked() && s.activePlayback == nil {
		s.drainOrOfferCatchupLocked(turnCtx)
	}
	s.mu.Unlock()
	return nil
}
