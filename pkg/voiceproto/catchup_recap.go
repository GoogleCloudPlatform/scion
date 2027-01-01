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
	"fmt"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// Type aliases sharing the canonical Hub-grouped untrusted-data recap payload
// between pkg/voiceproto, pkg/voiceproto/speech, and provider adapters.
type (
	CatchupRecapItem    = speech.CatchupRecapItem
	CatchupRecapGroup   = speech.CatchupRecapGroup
	CatchupRecapRequest = speech.CatchupRecapRequest
)

// CatchupRecapSynthesizer is an optional Provider capability for isolated,
// tool-free grouped catch-up summarization over Hub-grouped, sanitized JSON
// inputs. Both Gemini and OpenAI adapters implement this alongside
// TranscriptSynthesizer without altering the 3-method Provider interface.
type CatchupRecapSynthesizer interface {
	SynthesizeCatchupRecap(ctx context.Context, req CatchupRecapRequest, format AudioFormat) (frames [][]byte, transcript string, err error)
}

// ReplyRecapAckEvent records a settled grouped catch-up recap outcome
// ("completed" or "stopped") ready to be persisted by the Hub via
// MarkDelegateRepliesRecapped. Release, when non-nil, MUST be invoked by the
// Hub AFTER durable persistence finishes so per-user recap claims are held
// through the durable write.
type ReplyRecapAckEvent struct {
	MessageIDs []string
	Outcome    string
	Release    func()
}

// maxCatchupRecapItems bounds how many linked backlog replies are included in
// one grouped recap synthesis request.
const maxCatchupRecapItems = 12

// maxCatchupRecapBodyRunes bounds each pre-sanitized reply body sent to the
// provider summarizer.
const maxCatchupRecapBodyRunes = 400

// SetAccessChecker configures a live per-agent authorization recheck callback
// used before speaking queued replies and before/after grouped catch-up
// synthesis. Passing nil disables the callback (allowing all senders in
// standalone unit tests).
func (s *Session) SetAccessChecker(fn func(ctx context.Context, senderAgentID string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accessChecker = fn
}

// CatchupRecapNegotiated reports whether the active session epoch negotiated
// the catchup_recap_v1 capability.
func (s *Session) CatchupRecapNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.catchupRecapV1
}

// SetRecapClaimer configures the Hub's per-user single-speaker recap claim +
// post-acquire persisted-state recheck callback. Passing nil allows standalone
// protocol tests to exercise grouped catch-up without a Hub registry.
func (s *Session) SetRecapClaimer(fn func(ctx context.Context, messageIDs []string) (liveMessageIDs []string, release func(), ok bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recapClaimer = fn
}

// DrainReplyRecapAcks drains pending grouped catch-up recap settlement events
// ("completed" or "stopped") for durable persistence by the Hub.
func (s *Session) DrainReplyRecapAcks() []ReplyRecapAckEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingRecapAcks) == 0 {
		return nil
	}
	out := s.pendingRecapAcks
	s.pendingRecapAcks = nil
	return out
}

// isGroupedCatchupEligible reports whether rec carries trusted provenance and
// positive non-sensitive authorization required for grouped catch-up
// summarization: non-empty SourceKey (never defaulted from MessageID), explicit
// SensitivityChecked == true, Sensitive == false, and either a verified parent
// (ParentVerified == true) or an explicit Hub-verified #13355 ordinary Live
// provenance binding (OrdinaryLiveAuthorized == true with non-empty
// SenderAgentID and empty ReplyToMessageID, never fabricating ParentVerified).
func (rec *ReplyRecord) isGroupedCatchupEligible() bool {
	if rec == nil || rec.Completed || rec.Dismissed || rec.Recapped {
		return false
	}
	hasProvenance := rec.ParentVerified ||
		(rec.OrdinaryLiveAuthorized &&
			strings.TrimSpace(rec.SenderAgentID) != "" &&
			strings.TrimSpace(rec.ReplyToMessageID) == "")
	return rec.IsBacklog &&
		hasProvenance &&
		strings.TrimSpace(rec.SourceKey) != "" &&
		rec.SensitivityChecked &&
		!rec.Sensitive
}

// DeliverInitialBacklog registers a reconnect backlog batch (rows with
// CreatedAt < reconnectCutoffAt) under s.mu without emitting per-card cues,
// deduplicating against any fresh live replies already delivered.
//
// Eligibility rules (ptone/scion#12600):
//   - Only verified-parent linked replies (ParentVerified == true) with trusted
//     non-empty SourceKey and explicit non-sensitive authorization
//     (SensitivityChecked == true && !Sensitive) that have not yet been recapped
//     (!Recapped) are eligible for grouped catch-up.
//   - >= 2 eligible items (when present/quiet, no fresh reply is waiting, and
//     catchup_recap_v1 is negotiated) trigger one grouped catch-up recap with
//     zero per-card cues.
//   - Exactly 1 non-sensitive verified-parent item clears AwaitExplicitSelection
//     so the existing single-reply path plays it normally (when no fresh reply
//     is waiting).
//   - Already-recapped items ("completed" or "stopped"), sensitive items, and
//     unlinked items (!ParentVerified) remain visible as source cards with
//     AwaitExplicitSelection set (zero recap, zero cues).
func (s *Session) DeliverInitialBacklog(ctx context.Context, replies []IncomingReply) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(replies) == 0 {
		return nil
	}

	var singleEligible *ReplyRecord
	singleEligibleCount := 0
	groupedEligibleCount := 0

	for _, reply := range replies {
		if reply.MessageID == "" || reply.Sender == "" || reply.Project == "" || reply.Summary == "" {
			continue
		}
		// Never demote an already-registered fresh reply to backlog.
		if _, exists := s.replies[reply.MessageID]; exists {
			continue
		}

		s.nextArrivalSeq++
		rec := &ReplyRecord{
			IncomingReply:          reply,
			ArrivalSeq:             s.nextArrivalSeq,
			PlaybackState:          CardPlaybackPending,
			IsBacklog:              true,
			AwaitExplicitSelection: true,
			Recapped:               reply.Recapped,
			RecapOutcome:           reply.RecapOutcome,
		}
		s.replies[reply.MessageID] = rec
		s.pendingOrder = append(s.pendingOrder, reply.MessageID)
		s.recordTimelineLocked(TimelineArrival, s.generation, reply.MessageID, "", "backlog_from="+reply.Sender)

		if s.connected && s.reconciled {
			s.emitReplyCardLocked(rec)
		}

		if rec.ParentVerified && !rec.Recapped && !rec.Sensitive {
			singleEligibleCount++
			singleEligible = rec
		}
		if rec.isGroupedCatchupEligible() {
			groupedEligibleCount++
		}
	}

	// Flush all backlog reply.cards to the transport before any synthesis or
	// linked-recap rendering starts so a slow or stalled render/TTS never
	// delays visible cards.
	startEpoch := s.epoch
	startCancelSeq := s.cancelSeq
	if notify := s.onOutboundReady; notify != nil {
		s.mu.Unlock()
		notify()
		s.mu.Lock()
		if !s.connected || !s.reconciled || s.epoch != startEpoch || s.cancelSeq != startCancelSeq {
			return nil
		}
	}

	if !s.canEmitAudioLocked() {
		if groupedEligibleCount > 0 || singleEligibleCount > 0 {
			s.returnedWithPending = true
		}
		return nil
	}
	if s.autoReplyDeferredLocked() ||
		s.pendingReplyPlay != nil || s.activeReplyPlay != nil {
		// Never cancel or overlap active spoken playback (e.g. clarification).
		// Defer grouped catch-up until the active exchange resolves.
		if groupedEligibleCount >= replyrender.MinLinkedRecapItems && s.catchupRecapV1 {
			s.deferredGroupedCatchup = true
		}
		return nil
	}
	// Fresh live arrivals always win over backlog catch-up.
	if s.nextPlayableReplyLocked() != nil {
		s.maybeStartNextPendingReplyLocked(ctx)
		return nil
	}

	if groupedEligibleCount >= replyrender.MinLinkedRecapItems && s.catchupRecapV1 {
		s.startGroupedCatchupLocked(ctx)
		return nil
	}
	if singleEligibleCount == 1 && singleEligible != nil {
		if singleEligible.Completed || singleEligible.Dismissed {
			return nil
		}
		accessEpoch := s.epoch
		accessCancelSeq := s.cancelSeq
		allowed := s.accessAllowedWithUnlockLocked(ctx, singleEligible.SenderAgentID)
		if s.epoch != accessEpoch {
			return nil
		}
		if s.cancelSeq != accessCancelSeq {
			if !singleEligible.Completed && !singleEligible.Dismissed {
				singleEligible.AwaitExplicitSelection = true
			}
			return nil
		}
		if allowed {
			if !singleEligible.Completed && !singleEligible.Dismissed &&
				s.canEmitAudioLocked() &&
				!s.autoReplyDeferredLocked() &&
				s.pendingReplyPlay == nil && s.activeReplyPlay == nil {
				singleEligible.AwaitExplicitSelection = false
				s.playReplyWithCueLocked(ctx, singleEligible, "arrival_cue_"+singleEligible.MessageID, "", false)
			}
		} else {
			singleEligible.AwaitExplicitSelection = true
		}
	}
	return nil
}

// eligibleCatchupRecapRecordsLocked returns backlog linked replies eligible for
// grouped catch-up in arrival order. Caller holds s.mu.
func (s *Session) eligibleCatchupRecapRecordsLocked() []*ReplyRecord {
	var out []*ReplyRecord
	for _, id := range s.pendingOrder {
		rec, ok := s.replies[id]
		if !ok || rec.RecapAttempted || !rec.isGroupedCatchupEligible() {
			continue
		}
		out = append(out, rec)
		if len(out) >= maxCatchupRecapItems {
			break
		}
	}
	return out
}

// buildCatchupRecapRequestLocked partitions records by canonical
// (SenderAgentID, ProjectID) in arrival order, detects same-name sender
// collisions across projects, sanitizes each body via speech.Body, and
// populates verified ParentLabel only (never inferred). Caller holds s.mu.
func (s *Session) buildCatchupRecapRequestLocked(records []*ReplyRecord) (CatchupRecapRequest, []string, []string) {
	type groupKey struct {
		senderKey  string
		projectKey string
	}
	groupIdx := make(map[groupKey]int)
	var groups []CatchupRecapGroup
	msgIDs := make([]string, 0, len(records))
	senderAgentIDs := make([]string, 0, len(records))
	seenSenderAgent := make(map[string]struct{}, len(records))

	for _, rec := range records {
		sKey := rec.SenderAgentID
		if sKey == "" {
			sKey = strings.ToLower(strings.TrimSpace(rec.Sender))
		}
		pKey := rec.ProjectID
		if pKey == "" {
			pKey = strings.ToLower(strings.TrimSpace(rec.Project))
		}
		key := groupKey{senderKey: sKey, projectKey: pKey}

		idx, exists := groupIdx[key]
		if !exists {
			sender := spokenName(rec.Sender)
			if sender == "" {
				sender = speech.GenericSender
			}
			project := spokenName(rec.Project)
			if project == "" {
				project = speech.GenericProject
			}
			idx = len(groups)
			groupIdx[key] = idx
			groups = append(groups, CatchupRecapGroup{
				Sender:          sender,
				Project:         project,
				ProjectRequired: s.senderCollidesAcrossProjectsLocked(rec),
			})
		}

		parentLabel := ""
		if rec.ParentVerified {
			if rec.ParentLabel != "" {
				parentLabel = requestLabel(rec.ParentLabel)
			} else if rec.ReplyToMessageID != "" {
				for _, sr := range s.sentRequests {
					if sr.MessageID == rec.ReplyToMessageID && strings.EqualFold(sr.Recipient, rec.Sender) {
						parentLabel = sr.Label
						break
					}
				}
			}
		}

		spokenBody, _ := speech.Body(rec.Summary)
		spokenBody = truncateRunes(strings.TrimSpace(spokenBody), maxCatchupRecapBodyRunes)

		groups[idx].Items = append(groups[idx].Items, CatchupRecapItem{
			MessageID:   rec.MessageID,
			ParentLabel: parentLabel,
			Body:        spokenBody,
		})
		if rec.SenderAgentID != "" {
			if _, seen := seenSenderAgent[rec.SenderAgentID]; !seen {
				seenSenderAgent[rec.SenderAgentID] = struct{}{}
				senderAgentIDs = append(senderAgentIDs, rec.SenderAgentID)
			}
		}
	}

	// Message IDs follow the order the recap is spoken (grouped by sender and
	// project), not arrival order, so ordinal follow-ups match what was heard.
	for _, g := range groups {
		for _, it := range g.Items {
			msgIDs = append(msgIDs, it.MessageID)
		}
	}

	return CatchupRecapRequest{Groups: groups}, msgIDs, senderAgentIDs
}

func (s *Session) senderCollidesAcrossProjectsLocked(rec *ReplyRecord) bool {
	for _, other := range s.replies {
		if other.MessageID == rec.MessageID {
			continue
		}
		if !strings.EqualFold(other.Sender, rec.Sender) {
			continue
		}
		if rec.ProjectID != "" && other.ProjectID != "" {
			if rec.ProjectID != other.ProjectID {
				return true
			}
		} else if !strings.EqualFold(other.Project, rec.Project) {
			return true
		}
	}
	for _, sr := range s.sentRequests {
		if strings.EqualFold(sr.Recipient, rec.Sender) && sr.Project != "" && !strings.EqualFold(sr.Project, rec.Project) {
			return true
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(rs[:maxRunes]))
}

// LastLinkedRecapProvenance returns a defensive copy of the linked provenance
// records (MessageID, SourceKey, ReplyToMessageID, Sender, Project, CreatedAt)
// preserved for the most recently started grouped catch-up recap.
func (s *Session) LastLinkedRecapProvenance() []replyrender.LinkedRecapProvenance {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lastLinkedRecapProvenance) == 0 {
		return nil
	}
	return slices.Clone(s.lastLinkedRecapProvenance)
}

func (s *Session) buildLinkedRecapRequestLocked(records []*ReplyRecord) (replyrender.LinkedRecapRequest, CatchupRecapRequest, []string, []string) {
	req, msgIDs, senderAgentIDs := s.buildCatchupRecapRequestLocked(records)
	items := make([]replyrender.LinkedRecapItem, 0, len(records))
	for _, rec := range records {
		parentLabel := ""
		if rec.ParentVerified {
			if rec.ParentLabel != "" {
				parentLabel = requestLabel(rec.ParentLabel)
			} else if rec.ReplyToMessageID != "" {
				for _, sr := range s.sentRequests {
					if sr.MessageID == rec.ReplyToMessageID && strings.EqualFold(sr.Recipient, rec.Sender) {
						parentLabel = sr.Label
						break
					}
				}
			}
		}
		// Use an explicit Hub-authorized RecapPreview when provided; leave
		// unqualified Summary untouched so existing over-limit (>400 rune)
		// exclusion in RenderLinkedRecap is preserved without blanket clipping.
		recapBody := rec.Summary
		if strings.TrimSpace(rec.RecapPreview) != "" {
			recapBody = rec.RecapPreview
		}
		items = append(items, replyrender.LinkedRecapItem{
			MessageID:        rec.MessageID,
			SourceKey:        strings.TrimSpace(rec.SourceKey),
			ReplyToMessageID: strings.TrimSpace(rec.ReplyToMessageID),
			SenderAgentID:    strings.TrimSpace(rec.SenderAgentID),
			Sender:           spokenName(rec.Sender),
			ProjectID:        strings.TrimSpace(rec.ProjectID),
			Project:          spokenName(rec.Project),
			ProjectRequired:  s.senderCollidesAcrossProjectsLocked(rec),
			ParentVerified:   rec.ParentVerified,
			AllowParentless:  !rec.ParentVerified && rec.OrdinaryLiveAuthorized && strings.TrimSpace(rec.SenderAgentID) != "" && strings.TrimSpace(rec.ReplyToMessageID) == "",
			ParentLabel:      parentLabel,
			Body:             recapBody,
			Sensitive:        rec.Sensitive || !rec.SensitivityChecked,
			AlreadyRecapped:  rec.Recapped,
			CreatedAt:        rec.CreatedAt,
		})
	}
	return replyrender.LinkedRecapRequest{Items: items}, req, msgIDs, senderAgentIDs
}

// bindLinkedRecapOutputLocked verifies that renderRes.IncludedIDs and
// renderRes.Provenance are strictly bound to the authorized input batch,
// contain at least replyrender.MinLinkedRecapItems (2) distinct currently-live
// eligible replies, and have zero invented, duplicate, mismatched, or
// unauthorized IDs or provenance entries. Caller holds s.mu.
func (s *Session) bindLinkedRecapOutputLocked(
	authorizedIDs []string,
	renderRes replyrender.LinkedRecapResult,
	requireSenderAgentID bool,
) (boundIDs []string, boundProvenance []replyrender.LinkedRecapProvenance, boundSenders []string, ok bool) {
	if len(renderRes.IncludedIDs) < replyrender.MinLinkedRecapItems ||
		len(renderRes.Provenance) != len(renderRes.IncludedIDs) {
		return nil, nil, nil, false
	}

	authorizedSet := make(map[string]struct{}, len(authorizedIDs))
	for _, id := range authorizedIDs {
		authorizedSet[id] = struct{}{}
	}

	seenID := make(map[string]struct{}, len(renderRes.IncludedIDs))
	seenSource := make(map[string]struct{}, len(renderRes.IncludedIDs))
	seenSender := make(map[string]struct{}, len(renderRes.IncludedIDs))

	boundIDs = make([]string, 0, len(renderRes.IncludedIDs))
	boundProvenance = make([]replyrender.LinkedRecapProvenance, 0, len(renderRes.Provenance))
	boundSenders = make([]string, 0, len(renderRes.IncludedIDs))

	for i, id := range renderRes.IncludedIDs {
		if _, allowed := authorizedSet[id]; !allowed {
			return nil, nil, nil, false
		}
		if _, dup := seenID[id]; dup {
			return nil, nil, nil, false
		}
		rec, exists := s.replies[id]
		if !exists || !rec.isGroupedCatchupEligible() {
			return nil, nil, nil, false
		}
		wantSourceKey := strings.TrimSpace(rec.SourceKey)
		if wantSourceKey == "" {
			return nil, nil, nil, false
		}
		prov := renderRes.Provenance[i]
		if prov.MessageID != id ||
			prov.SourceKey != wantSourceKey ||
			prov.ReplyToMessageID != strings.TrimSpace(rec.ReplyToMessageID) ||
			prov.SenderAgentID != strings.TrimSpace(rec.SenderAgentID) {
			return nil, nil, nil, false
		}
		if _, dup := seenSource[prov.SourceKey]; dup {
			return nil, nil, nil, false
		}
		senderID := strings.TrimSpace(rec.SenderAgentID)
		if requireSenderAgentID && senderID == "" {
			return nil, nil, nil, false
		}

		seenID[id] = struct{}{}
		seenSource[prov.SourceKey] = struct{}{}
		boundIDs = append(boundIDs, id)
		boundProvenance = append(boundProvenance, prov)
		if senderID != "" {
			if _, dup := seenSender[senderID]; !dup {
				seenSender[senderID] = struct{}{}
				boundSenders = append(boundSenders, senderID)
			}
		}
	}

	if len(boundIDs) < replyrender.MinLinkedRecapItems {
		return nil, nil, nil, false
	}
	return boundIDs, boundProvenance, boundSenders, true
}

// filterLiveRecapIDsLocked returns only recap message IDs that are still
// pending, undismissed, uncompleted, non-sensitive, sensitivity-checked,
// source-keyed, and un-recapped. Caller holds s.mu.
func (s *Session) filterLiveRecapIDsLocked(messageIDs []string) []string {
	live := make([]string, 0, len(messageIDs))
	for _, id := range messageIDs {
		if rec, ok := s.replies[id]; ok && rec.isGroupedCatchupEligible() {
			live = append(live, id)
		}
	}
	return live
}

func (s *Session) releaseRecapClaimLocked() {
	if s.activeRecapRelease != nil {
		rel := s.activeRecapRelease
		s.activeRecapRelease = nil
		s.activeRecapClaimSynthID = 0
		rel()
	}
}

// releaseOwnRecapClaimLocked releases the active recap claim only if it still
// belongs to synthID, so a stale goroutine waking up after an epoch change or
// cancellation can never release a newer recap's claim. Caller holds s.mu.
func (s *Session) releaseOwnRecapClaimLocked(synthID uint64) {
	if s.activeRecapRelease != nil && s.activeRecapClaimSynthID == synthID {
		rel := s.activeRecapRelease
		s.activeRecapRelease = nil
		s.activeRecapClaimSynthID = 0
		rel()
	}
}

func (s *Session) takeRecapClaimLocked() func() {
	rel := s.activeRecapRelease
	s.activeRecapRelease = nil
	s.activeRecapClaimSynthID = 0
	return rel
}

// accessAllowedWithUnlockLocked checks per-agent access outside s.mu and
// re-acquires s.mu. Returns true only when no AccessChecker is configured;
// fails closed when an AccessChecker is configured and senderAgentID is empty.
func (s *Session) accessAllowedWithUnlockLocked(ctx context.Context, senderAgentID string) bool {
	checker := s.accessChecker
	if checker == nil {
		return true
	}
	if senderAgentID == "" {
		return false
	}
	s.mu.Unlock()
	allowed := checker(ctx, senderAgentID)
	s.mu.Lock()
	return allowed
}

// checkSendersAllowed runs checker against every sender agent ID in senders
// outside s.mu. Returns true when checker is nil; fails closed on any empty
// senderAgentID or denied sender when checker is configured.
func checkSendersAllowed(ctx context.Context, checker func(ctx context.Context, senderAgentID string) bool, senders []string) bool {
	if checker == nil {
		return true
	}
	for _, sid := range senders {
		if sid == "" || !checker(ctx, sid) {
			return false
		}
	}
	return true
}

// startGroupedCatchupLocked acquires the per-user recap claim (if configured),
// checks the Hub playback gate and pre-recap access, summarizes via the shared
// *replyrender.Renderer, rechecks gate/access/liveness before TTS and after
// synthesis (including on error paths), verifies the transcript fail-closed,
// and either begins PlaybackKindCatchupRecap or falls back to the Hub's
// deterministic count-only overview with zero provider audio frames.
// Caller holds s.mu.
func (s *Session) startGroupedCatchupLocked(ctx context.Context) {
	s.startGroupedCatchupWithModeLocked(ctx, true)
}

func (s *Session) startForegroundGroupedCatchupLocked(ctx context.Context) {
	s.startGroupedCatchupWithModeLocked(ctx, false)
}

func (s *Session) startGroupedCatchupWithModeLocked(ctx context.Context, automatic bool) {
	if !s.catchupRecapV1 || !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 {
		return
	}
	if s.nextPlayableReplyLocked() != nil {
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	candidates := s.eligibleCatchupRecapRecordsLocked()
	if len(candidates) < replyrender.MinLinkedRecapItems {
		return
	}

	candidateIDs := make([]string, len(candidates))
	candidateSenders := make([]string, 0, len(candidates))
	seenCandSender := make(map[string]struct{}, len(candidates))
	for i, rec := range candidates {
		candidateIDs[i] = rec.MessageID
		if rec.SenderAgentID != "" {
			if _, seen := seenCandSender[rec.SenderAgentID]; !seen {
				seenCandSender[rec.SenderAgentID] = struct{}{}
				candidateSenders = append(candidateSenders, rec.SenderAgentID)
			}
		}
	}

	// Reserve synthesis slot and release s.mu while checking the Hub playback
	// lease gate, acquiring claim, and running pre-recap access checks.
	startEpoch := s.epoch
	startFence := s.outputFence
	s.nextSynthID++
	mySynthID := s.nextSynthID
	synthCtx, cancelSynth := context.WithCancel(ctx)
	s.activeSynthID = mySynthID
	s.activeSynthAutomatic = automatic
	s.inFlightSynthCancel = cancelSynth
	s.activeRecapSynthIDs = slices.Clone(candidateIDs)
	claimer := s.recapClaimer
	checker := s.accessChecker
	baseGate := s.playbackGate
	autoGate := s.autoPlaybackGate
	var gate func(context.Context) bool
	if baseGate != nil || (automatic && autoGate != nil) {
		gate = func(gctx context.Context) bool {
			if baseGate != nil && !baseGate(gctx) {
				return false
			}
			if automatic && autoGate != nil && !autoGate(gctx) {
				return false
			}
			return true
		}
	}
	provider := s.provider
	format := s.audioFormat

	s.mu.Unlock()

	// Honor the Hub playback lease gate before claiming or rendering: preserve
	// original cards with zero renderer/TTS calls, zero fallback, and zero credit.
	if gate != nil && !gate(synthCtx) {
		s.mu.Lock()
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		return
	}

	var releaseClaim func()
	liveIDsAfterClaim := candidateIDs
	if claimer != nil {
		var claimed bool
		liveIDsAfterClaim, releaseClaim, claimed = claimer(synthCtx, candidateIDs)
		if !claimed {
			claimFailGateOK := gate == nil || gate(synthCtx)
			claimFailAccessOK := checkSendersAllowed(synthCtx, checker, candidateSenders)
			s.mu.Lock()
			cancelSynth()
			stale := s.activeSynthID != mySynthID
			if !stale {
				s.activeSynthID = 0
				s.inFlightSynthCancel = nil
				s.activeRecapSynthIDs = nil
			}
			if stale || !claimFailGateOK || !claimFailAccessOK || !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
				return
			}
			liveOnClaimLoss := s.filterLiveRecapIDsLocked(candidateIDs)
			if len(liveOnClaimLoss) < replyrender.MinLinkedRecapItems {
				s.maybeStartNextPendingReplyLocked(ctx)
				return
			}
			// Another tab holds the recap claim: keep source cards silent.
			for _, id := range liveOnClaimLoss {
				if rec, ok := s.replies[id]; ok {
					rec.RecapAttempted = true
				}
			}
			// Single-speaker ownership stays with the other tab, but this tab
			// still tells the user why it is quiet instead of leaving a bare cue.
			s.nextCaptionSeq++
			s.emitRecapStatusCaptionLocked(fmt.Sprintf("recap_%04d", s.nextCaptionSeq), RecapStatusCountOnly, liveOnClaimLoss, RecapClaimedElsewhereText, false)
			s.maybeStartNextPendingReplyLocked(ctx)
			return
		}
	}

	// Re-acquire s.mu to build the sanitized request from still-live records
	// after claim acquisition.
	s.mu.Lock()
	if s.activeSynthID != mySynthID || !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		if releaseClaim != nil {
			releaseClaim()
		}
		return
	}
	s.activeRecapRelease = releaseClaim
	s.activeRecapClaimSynthID = mySynthID

	allowedSet := make(map[string]bool, len(liveIDsAfterClaim))
	for _, id := range liveIDsAfterClaim {
		allowedSet[id] = true
	}

	liveRecords := make([]*ReplyRecord, 0, len(liveIDsAfterClaim))
	uniqueSenders := make([]string, 0, len(liveIDsAfterClaim))
	seenSender := make(map[string]struct{})
	for _, id := range s.pendingOrder {
		if !allowedSet[id] {
			continue
		}
		rec, ok := s.replies[id]
		if !ok || !rec.isGroupedCatchupEligible() {
			continue
		}
		liveRecords = append(liveRecords, rec)
		if rec.SenderAgentID != "" {
			if _, seen := seenSender[rec.SenderAgentID]; !seen {
				seenSender[rec.SenderAgentID] = struct{}{}
				uniqueSenders = append(uniqueSenders, rec.SenderAgentID)
			}
		}
	}

	// Pre-recap per-agent access check outside s.mu. When checker is
	// configured, records with empty SenderAgentID fail closed even if no
	// non-empty sender IDs are present.
	if checker != nil {
		allowedSenders := make(map[string]bool, len(uniqueSenders))
		if len(uniqueSenders) > 0 {
			s.mu.Unlock()
			for _, sid := range uniqueSenders {
				allowedSenders[sid] = checker(synthCtx, sid)
			}
			preGateOK := gate == nil || gate(synthCtx)
			s.mu.Lock()
			if s.activeSynthID != mySynthID || !preGateOK || !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
				cancelSynth()
				if s.activeSynthID == mySynthID {
					s.activeSynthID = 0
					s.inFlightSynthCancel = nil
					s.activeRecapSynthIDs = nil
				}
				s.releaseOwnRecapClaimLocked(mySynthID)
				return
			}
		}
		filtered := liveRecords[:0]
		for _, rec := range liveRecords {
			if rec.SenderAgentID != "" && allowedSenders[rec.SenderAgentID] {
				filtered = append(filtered, rec)
			}
		}
		liveRecords = filtered
	}

	if len(liveRecords) < replyrender.MinLinkedRecapItems {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseOwnRecapClaimLocked(mySynthID)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	linkedReq, req, includedIDs, includedSenders := s.buildLinkedRecapRequestLocked(liveRecords)
	s.activeRecapSynthIDs = slices.Clone(includedIDs)
	s.nextCaptionSeq++
	recapID := fmt.Sprintf("recap_%04d", s.nextCaptionSeq)

	// Mark RecapAttempted so an involuntary interruption or fallback never loops
	// automatically inside the same session.
	for _, id := range includedIDs {
		if rec, ok := s.replies[id]; ok {
			rec.RecapAttempted = true
		}
	}

	// Slice C (#12179/#12600): route grouped linked-reply catch-up exclusively
	// through the shared *replyrender.Renderer + verified TranscriptSynthesizer
	// TTS playback. Zero fallback to Realtime CatchupRecapSynthesizer.
	var linkedRenderer replyrender.LinkedRecapRenderer
	if s.replyRendererAllowed && s.replyRenderer != nil {
		linkedRenderer, _ = s.replyRenderer.(replyrender.LinkedRecapRenderer)
	}
	ts, hasVerifiedTTS := provider.(TranscriptSynthesizer)
	if linkedRenderer == nil || !hasVerifiedTTS {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseOwnRecapClaimLocked(mySynthID)
		reason := "recap_renderer_unavailable"
		if linkedRenderer != nil && !hasVerifiedTTS {
			reason = "recap_verified_tts_unavailable"
		}
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", reason)
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, includedIDs, formatCountOnlyOverview(req.Groups, len(includedIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	// Stage 1: Summarize via shared *replyrender.Renderer outside s.mu, then
	// unconditionally recheck the playback gate and sender access before
	// emitting any success or error-path fallback output.
	rendererUserID := s.replyRendererUserID
	s.mu.Unlock()

	renderRes := linkedRenderer.RenderLinkedRecap(synthCtx, rendererUserID, linkedReq)
	postRenderGateOK := gate == nil || gate(synthCtx)
	postRenderAccessOK := checkSendersAllowed(synthCtx, checker, includedSenders)

	s.mu.Lock()
	// Recheck epoch, output fence, synth ownership, playback gate, and access
	// before emitting any caption (including renderer-error fallback) or
	// releasing any claim.
	staleAfterRender := s.activeSynthID != mySynthID
	if staleAfterRender || !postRenderGateOK || !postRenderAccessOK || !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
		cancelSynth()
		if !staleAfterRender {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseOwnRecapClaimLocked(mySynthID)
		if !staleAfterRender && !postRenderAccessOK && postRenderGateOK && s.canEmitAudioLocked() && s.epoch == startEpoch && s.outputFence == startFence && s.activePlayback == nil {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_access_revoked")
			s.maybeStartNextPendingReplyLocked(ctx)
		}
		return
	}

	// Fail closed on renderer error, timeout, budget/rate limit, unconfigured,
	// or unsafe/unverified output — zero Realtime summarization fallback.
	if !renderRes.IsSummary || renderRes.Outcome != replyrender.OutcomeSummarized || strings.TrimSpace(renderRes.Spoken) == "" {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseOwnRecapClaimLocked(mySynthID)
		// Revalidate exact local eligible membership before emitting count-only.
		if len(s.filterLiveRecapIDsLocked(includedIDs)) != len(includedIDs) {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_item_stale")
			s.maybeStartNextPendingReplyLocked(ctx)
			return
		}
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_render_"+string(renderRes.Outcome))
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, includedIDs, formatCountOnlyOverview(req.Groups, len(includedIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	// Bind returned IncludedIDs and Provenance strictly to the authorized
	// input batch and recheck local item liveness before spending a TTS call.
	boundIDs, boundProvenance, boundSenders, bindOK := s.bindLinkedRecapOutputLocked(includedIDs, renderRes, checker != nil)
	if !bindOK {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseOwnRecapClaimLocked(mySynthID)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_item_stale")
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	s.activeRecapSynthIDs = slices.Clone(boundIDs)

	// Stage 2: Recheck playback gate and sender access before TTS, then
	// synthesize the validated summary via verified TranscriptSynthesizer
	// outside s.mu, followed by unconditional post-synthesis gate and access
	// rechecks (even on synthErr != nil so revoked senders never leak into
	// error-path count captions).
	recapCtx := WithSynthesisPurpose(synthCtx, SynthesisPurposeCatchupRecap)
	s.mu.Unlock()

	if (gate != nil && !gate(synthCtx)) || !checkSendersAllowed(synthCtx, checker, boundSenders) {
		s.mu.Lock()
		cancelSynth()
		stale := s.activeSynthID != mySynthID
		if !stale {
			s.activeSynthID = 0
			s.activeSynthAutomatic = false
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseOwnRecapClaimLocked(mySynthID)
		if !stale && s.canEmitAudioLocked() && s.epoch == startEpoch && s.outputFence == startFence && s.activePlayback == nil {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(boundIDs), "", "recap_access_revoked")
			s.maybeStartNextPendingReplyLocked(ctx)
		}
		return
	}

	frames, transcript, synthErr := ts.SynthesizeSpeechWithTranscript(recapCtx, recapID, renderRes.Spoken, format, 4)

	// Unconditionally recheck playback gate and sender access after synthesis
	// (including when synthErr != nil) before emitting any audio or fallback.
	postGateOK := gate == nil || gate(synthCtx)
	postAccessOK := checkSendersAllowed(synthCtx, checker, boundSenders)

	s.mu.Lock()
	cancelSynth()
	stale := s.activeSynthID != mySynthID
	if !stale {
		s.activeSynthID = 0
		s.activeSynthAutomatic = false
		s.inFlightSynthCancel = nil
		s.activeRecapSynthIDs = nil
	}

	if stale || !postGateOK || !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
		s.releaseOwnRecapClaimLocked(mySynthID)
		return
	}

	// Post-synthesis access loss or mid-synthesis dismissal/completion/recap:
	// fail closed with 0 provider frames and no stale combined text or retry.
	liveAfterSynth := s.filterLiveRecapIDsLocked(boundIDs)
	if !postAccessOK || len(liveAfterSynth) != len(boundIDs) {
		s.releaseOwnRecapClaimLocked(mySynthID)
		reason := "recap_item_stale"
		if !postAccessOK {
			reason = "recap_access_revoked"
		}
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(boundIDs), "", reason)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	if synthErr != nil {
		s.releaseOwnRecapClaimLocked(mySynthID)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(boundIDs), "", "recap_synthesis_failed")
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, boundIDs, formatCountOnlyOverview(renderRes.VerifyReq.Groups, len(boundIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if err := validateSynthesizedFrames(frames); err != nil {
		s.releaseOwnRecapClaimLocked(mySynthID)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(boundIDs), "", "recap_frames_invalid")
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, boundIDs, formatCountOnlyOverview(renderRes.VerifyReq.Groups, len(boundIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	// Fail-closed double verification on the TTS transcript:
	// 1. Exact grouped recap faithfulness against renderRes.VerifyReq.
	// 2. Exact spoken-transcript fidelity against the approved summary.
	if reason := speech.VerifyCatchupRecapTranscript(renderRes.VerifyReq, transcript); reason != speech.VerifyOK {
		s.releaseOwnRecapClaimLocked(mySynthID)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(boundIDs), "", "recap_"+string(reason))
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, boundIDs, formatCountOnlyOverview(renderRes.VerifyReq.Groups, len(boundIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if reason := speech.VerifyTranscript(renderRes.Spoken, transcript); reason != speech.VerifyOK {
		s.releaseOwnRecapClaimLocked(mySynthID)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(boundIDs), "", "recap_tts_"+string(reason))
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, boundIDs, formatCountOnlyOverview(renderRes.VerifyReq.Groups, len(boundIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	s.lastLinkedRecapProvenance = slices.Clone(boundProvenance)
	cleanTranscript := strings.TrimSpace(speech.StripPrivate(renderRes.Caption))
	orderedSlotsUnambiguous := s.recapOrderedSlotsUnambiguousLocked(cleanTranscript, includedIDs, boundIDs, boundProvenance, renderRes.VerifyReq)
	if err := s.beginRecapPlaybackWithFramesLocked(recapID, boundIDs, cleanTranscript, frames, orderedSlotsUnambiguous, automatic); err != nil {
		s.releaseOwnRecapClaimLocked(mySynthID)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(boundIDs), "", "recap_playback_start_failed")
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, boundIDs, formatCountOnlyOverview(renderRes.VerifyReq.Groups, len(boundIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
}

func (s *Session) beginRecapPlaybackWithFramesLocked(recapID string, messageIDs []string, text string, frames [][]byte, orderedSlotsUnambiguous bool, automatic bool) error {
	s.generation++
	s.nextStreamID++
	s.nextPlaybackID++
	pbID := fmt.Sprintf("pb_%04d", s.nextPlaybackID)

	pb := &activePlaybackState{
		PlaybackID:              pbID,
		StreamID:                s.nextStreamID,
		Epoch:                   s.epoch,
		Generation:              s.generation,
		Kind:                    PlaybackKindCatchupRecap,
		Automatic:               automatic,
		MessageIDs:              slices.Clone(messageIDs),
		Frames:                  frames,
		StartSeq:                0,
		LastSentSeq:             -1,
		LastAckedSeq:            -1,
		CaptionText:             text,
		RecapID:                 recapID,
		RecapSources:            s.freezeRecapSourcesLocked(messageIDs),
		OrderedSlotsUnambiguous: orderedSlotsUnambiguous,
	}

	startMsg := PlaybackStartMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackStart,
		Epoch:       s.epoch,
		PlaybackID:  pb.PlaybackID,
		StreamID:    pb.StreamID,
		Generation:  pb.Generation,
		MessageIDs:  slices.Clone(pb.MessageIDs),
		Kind:        PlaybackKindCatchupRecap,
		Audio:       s.audioFormat,
		TotalFrames: len(pb.Frames),
		StartSeq:    0,
	}
	if s.extSubprotocol && !automatic {
		startMsg.UserInitiated = true
	}
	if err := s.emitMessageLocked(startMsg); err != nil {
		return err
	}

	s.nextCaptionSeq++
	captionMsg := CaptionUpdateMessage{
		V:           ProtocolVersion,
		Type:        TypeCaptionUpdate,
		Epoch:       s.epoch,
		Speaker:     CaptionSpeakerAssistant,
		SpanID:      fmt.Sprintf("cap_%04d", s.nextCaptionSeq),
		Seq:         s.nextCaptionSeq,
		Text:        text,
		Final:       true,
		PlaybackID:  pb.PlaybackID,
		Generation:  pb.Generation,
		RecapID:     recapID,
		RecapStatus: RecapStatusPlaying,
		MessageIDs:  slices.Clone(pb.MessageIDs),
	}
	if err := s.emitMessageLocked(captionMsg); err != nil {
		return err
	}

	pb.StartedAt = s.clock()
	s.activePlayback = pb
	// Do not bind focus or summarySources at playback.start; clear and fence
	// prior focus/summary state until presentation is confirmed via foreground
	// recap.presented or validated playback.ack(completed) at EOF.
	s.deferredGroupedCatchup = false
	if s.summaryClarify.Epoch == s.epoch && len(s.summaryClarify.Entries) > 0 {
		s.staleSummaryClarify = s.summaryClarify
		s.staleSummaryClarify.CreatedAt = s.clock()
	} else if s.staleSummaryClarify.Epoch == s.epoch && len(s.staleSummaryClarify.Entries) > 0 {
		s.staleSummaryClarify.CreatedAt = s.clock()
	}
	s.summaryClarify = summaryClarifyState{}
	s.summarySources = summarySourcesState{}
	s.recall.focus = nil
	s.recall.focusRefusedEpoch = 0
	s.recall.incompleteRecapEpoch = s.epoch
	s.spokenPresented = spokenPresentation{Epoch: s.epoch, Fenced: true}
	s.pumpPlaybackFramesLocked()
	return nil
}

// recapOrderedSlotsUnambiguousLocked reports whether a grouped catch-up recap
// has an unambiguous 1-to-1 ordered presentation suitable for ordinal binding:
// a verified complete caption for the presented set, no dropped slots relative
// to includedIDs, and exactly one item per group in matching bound order and
// provenance. Count equality (len(Groups) == len(boundIDs)) alone is never
// sufficient. Caller holds s.mu.
func (s *Session) recapOrderedSlotsUnambiguousLocked(
	cleanCaption string,
	includedIDs []string,
	boundIDs []string,
	boundProvenance []replyrender.LinkedRecapProvenance,
	verifyReq CatchupRecapRequest,
) bool {
	if cleanCaption == "" || len(boundIDs) < replyrender.MinLinkedRecapItems {
		return false
	}
	if speech.VerifyCatchupRecapTranscript(verifyReq, cleanCaption) != speech.VerifyOK {
		return false
	}
	if len(boundIDs) != len(includedIDs) || len(boundProvenance) != len(boundIDs) {
		return false
	}
	if len(verifyReq.Groups) != len(boundIDs) {
		return false
	}
	for i, id := range boundIDs {
		g := verifyReq.Groups[i]
		wantOrdinalID := fmt.Sprintf("item_%d", i+1)
		if len(g.Items) != 1 || g.Items[0].MessageID != wantOrdinalID {
			return false
		}
		prov := boundProvenance[i]
		if prov.MessageID != id || strings.TrimSpace(prov.SourceKey) == "" || strings.TrimSpace(prov.SenderAgentID) == "" {
			return false
		}
		rec, ok := s.replies[id]
		if !ok || rec.Dismissed || rec.SenderAgentID == "" {
			return false
		}
		if prov.SenderAgentID != strings.TrimSpace(rec.SenderAgentID) ||
			prov.SourceKey != strings.TrimSpace(rec.SourceKey) ||
			prov.ReplyToMessageID != strings.TrimSpace(rec.ReplyToMessageID) {
			return false
		}
		if !strings.EqualFold(strings.TrimSpace(g.Sender), strings.TrimSpace(spokenName(rec.Sender))) {
			return false
		}
		if (g.ProjectRequired || strings.TrimSpace(g.Project) != "") &&
			!strings.EqualFold(strings.TrimSpace(g.Project), strings.TrimSpace(spokenName(rec.Project))) {
			return false
		}
	}
	return true
}

// freezeRecapSourcesLocked captures the exact presented order of a grouped
// catch-up recap at playback start. Missing or dismissed entries keep an
// unavailable slot so later ordinals never shift onto a neighbour. Caller
// holds s.mu.
func (s *Session) freezeRecapSourcesLocked(messageIDs []string) []focusedSourceRef {
	sources := make([]focusedSourceRef, len(messageIDs))
	for i, id := range messageIDs {
		rec, ok := s.replies[id]
		if !ok || rec.Dismissed || rec.SenderAgentID == "" {
			sources[i] = focusedSourceRef{Unavailable: true}
			continue
		}
		sources[i] = focusedSourceRef{
			MessageID: rec.MessageID,
			AgentID:   rec.SenderAgentID,
			Speaker:   rec.Sender,
			Project:   rec.Project,
			Kind:      recall.FactReply,
			Verified:  rec.ParentVerified,
		}
	}
	return sources
}

// commitRecapSourcesLocked commits the frozen presentation order of a
// confirmed catch-up recap into the focus ledger and spoken-play list. Any
// slot whose reply was removed or dismissed before commit stays unavailable at
// its original index so later ordinals never shift. Caller holds s.mu.
func (s *Session) commitRecapSourcesLocked(frozen []focusedSourceRef) {
	if len(frozen) == 0 {
		return
	}
	sources := make([]focusedSourceRef, len(frozen))
	for i, src := range frozen {
		if src.Unavailable || src.MessageID == "" || src.AgentID == "" {
			sources[i] = focusedSourceRef{Unavailable: true}
			continue
		}
		rec, ok := s.replies[src.MessageID]
		if !ok || rec.Dismissed || rec.SenderAgentID != src.AgentID {
			sources[i] = focusedSourceRef{Unavailable: true}
			continue
		}
		src.Verified = rec.ParentVerified
		sources[i] = src
	}
	s.recall.focus = &focusedAnswer{Epoch: s.epoch, Sources: sources}
	s.recall.focusRefusedEpoch = 0
	s.recall.incompleteRecapEpoch = 0
	if len(sources) == 1 && !sources[0].Unavailable {
		s.noteForegroundPrimaryFocusLocked(sources[0].AgentID, sources[0].Speaker, sources[0].Project, "")
	}
	s.bindSpokenPresentedToFocusLocked(sources)
}

// commitSummarySourcesLocked commits the unordered sender-to-source ledger for
// a confirmed catch-up summary. Unlike commitRecapSourcesLocked, this runs
// even when OrderedSlotsUnambiguous is false so unambiguous named-sender
// requests resolve strictly against the presented summary snapshot without
// relaxing grouped ordinal fencing. Caller holds s.mu.
func (s *Session) commitSummarySourcesLocked(recapID string, messageIDs []string) {
	if len(messageIDs) == 0 {
		return
	}
	entries := make([]summarySourceEntry, 0, len(messageIDs))
	for _, id := range messageIDs {
		rec, ok := s.replies[id]
		if !ok || rec.Dismissed || rec.SenderAgentID == "" {
			continue
		}
		entries = append(entries, summarySourceEntry{
			MessageID:     rec.MessageID,
			SenderAgentID: rec.SenderAgentID,
			Sender:        rec.Sender,
			ProjectID:     rec.ProjectID,
			Project:       rec.Project,
			TopicLabel:    strings.TrimSpace(rec.ParentLabel),
			CreatedAt:     rec.CreatedAt,
		})
	}
	s.summarySources = summarySourcesState{
		Epoch:   s.epoch,
		RecapID: recapID,
		Entries: entries,
	}
	s.summaryClarify = summaryClarifyState{}
}

// recordFocusedRecapLocked makes the items of a spoken catch-up recap the
// focused answer, in the order the recap named them, preserving unavailable
// slots for missing or dismissed items so later ordinals never shift.
// Caller holds s.mu.
func (s *Session) recordFocusedRecapLocked(messageIDs []string) {
	s.commitRecapSourcesLocked(s.freezeRecapSourcesLocked(messageIDs))
}

func (s *Session) emitRecapStatusCaptionLocked(recapID, status string, messageIDs []string, text string, interrupted bool) {
	if !s.catchupRecapV1 || !s.connected || !s.reconciled {
		return
	}
	s.nextCaptionSeq++
	_ = s.emitMessageLocked(CaptionUpdateMessage{
		V:           ProtocolVersion,
		Type:        TypeCaptionUpdate,
		Epoch:       s.epoch,
		Speaker:     CaptionSpeakerAssistant,
		SpanID:      fmt.Sprintf("cap_%04d", s.nextCaptionSeq),
		Seq:         s.nextCaptionSeq,
		Text:        text,
		Final:       true,
		Interrupted: interrupted,
		RecapID:     recapID,
		RecapStatus: status,
		MessageIDs:  slices.Clone(messageIDs),
	})
}

// RecapClaimedElsewhereText is the written limitation shown when another open
// tab already owns the catch-up recap for this user.
const RecapClaimedElsewhereText = "Another window is already reading your catch-up recap, so I won't read it here. Select a reply to play it."

func formatCountOnlyOverview(groups []CatchupRecapGroup, total int) string {
	if total <= 0 {
		return "You have replies waiting. Select a reply to play it."
	}
	return formatCountLead(groups, total) + ". Select a reply to play it."
}

// formatCountLead is the count-and-names sentence of the overview, without a
// trailing period or any screen-dependent next step.
func formatCountLead(groups []CatchupRecapGroup, total int) string {
	noun := "replies"
	if total == 1 {
		noun = "reply"
	}
	if len(groups) == 1 {
		g := groups[0]
		if g.Sender != "" && g.Project != "" {
			return fmt.Sprintf("You have %d %s waiting from %s in the %s project", total, noun, g.Sender, g.Project)
		}
		if g.Sender != "" {
			return fmt.Sprintf("You have %d %s waiting from %s", total, noun, g.Sender)
		}
	}
	if len(groups) > 1 {
		labels := make([]string, 0, len(groups))
		for _, g := range groups {
			lbl := g.Sender
			if g.ProjectRequired && g.Project != "" {
				lbl = fmt.Sprintf("%s in the %s project", g.Sender, g.Project)
			}
			if lbl != "" {
				labels = append(labels, lbl)
			}
		}
		if len(labels) == 2 {
			return fmt.Sprintf("You have %d %s waiting from %s and %s", total, noun, labels[0], labels[1])
		}
		if len(labels) > 2 {
			return fmt.Sprintf("You have %d %s waiting from %s, and %s", total, noun, strings.Join(labels[:len(labels)-1], ", "), labels[len(labels)-1])
		}
	}
	return fmt.Sprintf("You have %d %s waiting", total, noun)
}

// ActiveRecapSenderAgentIDs returns the unique non-empty sender agent IDs
// referenced by any currently synthesizing or playing grouped catch-up recap.
// Used by the Hub to recheck per-agent access during active recap playback.
func (s *Session) ActiveRecapSenderAgentIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var msgIDs []string
	if len(s.activeRecapSynthIDs) > 0 {
		msgIDs = append(msgIDs, s.activeRecapSynthIDs...)
	}
	if pb := s.activePlayback; pb != nil && pb.Kind == PlaybackKindCatchupRecap {
		msgIDs = append(msgIDs, pb.MessageIDs...)
	}
	if len(msgIDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(msgIDs))
	out := make([]string, 0, len(msgIDs))
	for _, id := range msgIDs {
		rec, ok := s.replies[id]
		if !ok || rec.SenderAgentID == "" {
			continue
		}
		if _, dup := seen[rec.SenderAgentID]; dup {
			continue
		}
		seen[rec.SenderAgentID] = struct{}{}
		out = append(out, rec.SenderAgentID)
	}
	return out
}

// InterruptRecapOnAccessLoss stops any active or synthesizing grouped catch-up
// recap referencing senderAgentID, releases its claim, emits 0 further audio
// frames, and clears stale combined recap text completely.
func (s *Session) InterruptRecapOnAccessLoss(senderAgentID string) {
	if senderAgentID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.activeRecapSynthIDs) > 0 {
		for _, id := range s.activeRecapSynthIDs {
			if rec, ok := s.replies[id]; ok && rec.SenderAgentID == senderAgentID {
				for _, sid := range s.activeRecapSynthIDs {
					if r, exists := s.replies[sid]; exists && !r.Completed && !r.Dismissed {
						r.AwaitExplicitSelection = true
						r.RecapAttempted = true
					}
				}
				s.cancelInFlightSynthLocked()
				s.activeRecapSynthIDs = nil
				s.releaseRecapClaimLocked()
				break
			}
		}
	}
	if pb := s.activePlayback; pb != nil && pb.Kind == PlaybackKindCatchupRecap {
		for _, id := range pb.MessageIDs {
			if rec, ok := s.replies[id]; ok && rec.SenderAgentID == senderAgentID {
				recapID := pb.RecapID
				for _, pid := range pb.MessageIDs {
					if r, exists := s.replies[pid]; exists && !r.Completed && !r.Dismissed {
						r.AwaitExplicitSelection = true
						r.RecapAttempted = true
					}
				}
				s.stopActivePlaybackLocked(stopPlaybackOptions{
					emitCancel:     true,
					cancelMessage:  "access to replying agent revoked",
					timelineDetail: "recap_access_revoked",
				})
				s.releaseRecapClaimLocked()
				s.emitRecapStatusCaptionLocked(recapID, RecapStatusInterrupted, nil, "", true)
				s.pruneFocusedAgentsLocked(s.epoch, map[string]bool{senderAgentID: true})
				break
			}
		}
	}
}
