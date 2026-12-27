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

// DeliverInitialBacklog registers a reconnect backlog batch (rows with
// CreatedAt < reconnectCutoffAt) under s.mu without emitting per-card cues,
// deduplicating against any fresh live replies already delivered.
//
// Eligibility rules (ptone/scion#12600):
//   - Only verified-parent linked replies (ParentVerified == true) that have
//     not yet been recapped (!Recapped) are eligible for grouped catch-up.
//   - >= 2 eligible items (when present/quiet, no fresh reply is waiting, and
//     catchup_recap_v1 is negotiated) trigger one grouped catch-up recap with
//     zero per-card cues.
//   - Exactly 1 eligible item clears AwaitExplicitSelection so the existing
//     single-reply path plays it normally (when no fresh reply is waiting).
//   - Already-recapped items ("completed" or "stopped") and unlinked items
//     (!ParentVerified) remain visible as source cards with AwaitExplicitSelection
//     set (zero recap, zero cues).
func (s *Session) DeliverInitialBacklog(ctx context.Context, replies []IncomingReply) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(replies) == 0 {
		return nil
	}

	var singleEligible *ReplyRecord
	eligibleCount := 0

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

		if rec.ParentVerified && !rec.Recapped {
			eligibleCount++
			singleEligible = rec
		}
	}

	if !s.canEmitAudioLocked() {
		if eligibleCount > 0 {
			s.returnedWithPending = true
		}
		return nil
	}
	if s.activePlayback != nil || s.inFlightTurnID != 0 || s.activeSynthID != 0 {
		return nil
	}
	// Fresh live arrivals always win over backlog catch-up.
	if s.nextPlayableReplyLocked() != nil {
		s.maybeStartNextPendingReplyLocked(ctx)
		return nil
	}

	if eligibleCount >= 2 && s.catchupRecapV1 {
		s.startGroupedCatchupLocked(ctx)
		return nil
	}
	if eligibleCount == 1 && singleEligible != nil {
		singleEligible.AwaitExplicitSelection = false
		if s.accessAllowedWithUnlockLocked(ctx, singleEligible.SenderAgentID) {
			if !singleEligible.Completed && !singleEligible.Dismissed && s.canEmitAudioLocked() && s.activePlayback == nil && s.activeSynthID == 0 {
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
		if !ok || rec.Completed || rec.Dismissed || rec.Recapped || rec.RecapAttempted {
			continue
		}
		if !rec.IsBacklog || !rec.ParentVerified {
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

// filterLiveRecapIDsLocked returns only recap message IDs that are still
// pending, undismissed, uncompleted, and un-recapped. Caller holds s.mu.
func (s *Session) filterLiveRecapIDsLocked(messageIDs []string) []string {
	live := make([]string, 0, len(messageIDs))
	for _, id := range messageIDs {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed && !rec.Recapped {
			live = append(live, id)
		}
	}
	return live
}

func (s *Session) releaseRecapClaimLocked() {
	if s.activeRecapRelease != nil {
		rel := s.activeRecapRelease
		s.activeRecapRelease = nil
		rel()
	}
}

func (s *Session) takeRecapClaimLocked() func() {
	rel := s.activeRecapRelease
	s.activeRecapRelease = nil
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

// startGroupedCatchupLocked acquires the per-user recap claim (if configured),
// checks pre-recap access, synthesizes one grouped catch-up recap over an
// isolated tool-free provider turn, rechecks post-synthesis access and liveness,
// verifies the transcript fail-closed, and either begins PlaybackKindCatchupRecap
// or falls back to the Hub's deterministic count-only overview with zero
// provider audio frames. Caller holds s.mu.
func (s *Session) startGroupedCatchupLocked(ctx context.Context) {
	if !s.catchupRecapV1 || !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 {
		return
	}
	if s.nextPlayableReplyLocked() != nil {
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	candidates := s.eligibleCatchupRecapRecordsLocked()
	if len(candidates) < 2 {
		return
	}

	candidateIDs := make([]string, len(candidates))
	for i, rec := range candidates {
		candidateIDs[i] = rec.MessageID
	}

	// Reserve synthesis slot and release s.mu while acquiring claim + checking
	// persisted store state + running pre-recap access checks.
	startEpoch := s.epoch
	startFence := s.outputFence
	s.nextSynthID++
	mySynthID := s.nextSynthID
	synthCtx, cancelSynth := context.WithCancel(ctx)
	s.activeSynthID = mySynthID
	s.inFlightSynthCancel = cancelSynth
	s.activeRecapSynthIDs = slices.Clone(candidateIDs)
	claimer := s.recapClaimer
	checker := s.accessChecker
	provider := s.provider
	format := s.audioFormat

	s.mu.Unlock()

	var releaseClaim func()
	liveIDsAfterClaim := candidateIDs
	if claimer != nil {
		var claimed bool
		liveIDsAfterClaim, releaseClaim, claimed = claimer(synthCtx, candidateIDs)
		if !claimed {
			s.mu.Lock()
			cancelSynth()
			if s.activeSynthID == mySynthID {
				s.activeSynthID = 0
				s.inFlightSynthCancel = nil
				s.activeRecapSynthIDs = nil
			}
			// Another tab holds the recap claim: keep source cards silent.
			for _, id := range candidateIDs {
				if rec, ok := s.replies[id]; ok {
					rec.RecapAttempted = true
				}
			}
			// Single-speaker ownership stays with the other tab, but this tab
			// still tells the user why it is quiet instead of leaving a bare cue.
			s.nextCaptionSeq++
			s.emitRecapStatusCaptionLocked(fmt.Sprintf("recap_%04d", s.nextCaptionSeq), RecapStatusCountOnly, candidateIDs, RecapClaimedElsewhereText, false)
			s.maybeStartNextPendingReplyLocked(ctx)
			return
		}
	}

	// Re-acquire s.mu to build the sanitized request from still-live records
	// after claim acquisition.
	s.mu.Lock()
	if !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		if releaseClaim != nil {
			releaseClaim()
		}
		return
	}
	s.activeRecapRelease = releaseClaim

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
		if !ok || rec.Completed || rec.Dismissed || rec.Recapped || !rec.IsBacklog || !rec.ParentVerified {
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
			s.mu.Lock()
			if !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
				cancelSynth()
				if s.activeSynthID == mySynthID {
					s.activeSynthID = 0
					s.inFlightSynthCancel = nil
					s.activeRecapSynthIDs = nil
				}
				s.releaseRecapClaimLocked()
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

	if len(liveRecords) < 2 {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseRecapClaimLocked()
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	req, includedIDs, includedSenders := s.buildCatchupRecapRequestLocked(liveRecords)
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

	synth, hasSynth := provider.(CatchupRecapSynthesizer)
	if !hasSynth {
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.inFlightSynthCancel = nil
			s.activeRecapSynthIDs = nil
		}
		s.releaseRecapClaimLocked()
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_synthesizer_unavailable")
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, includedIDs, formatCountOnlyOverview(req.Groups, len(includedIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	// Unlock s.mu during remote isolated synthesis and post-synthesis access
	// recheck.
	recapCtx := WithSynthesisPurpose(synthCtx, SynthesisPurposeCatchupRecap)
	s.mu.Unlock()

	frames, transcript, synthErr := synth.SynthesizeCatchupRecap(recapCtx, req, format)

	postAccessOK := true
	if synthErr == nil && checker != nil {
		for _, sid := range includedSenders {
			if !checker(synthCtx, sid) {
				postAccessOK = false
				break
			}
		}
	}

	s.mu.Lock()
	cancelSynth()
	if s.activeSynthID == mySynthID {
		s.activeSynthID = 0
		s.inFlightSynthCancel = nil
		s.activeRecapSynthIDs = nil
	}

	if !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
		s.releaseRecapClaimLocked()
		return
	}

	// Post-synthesis access loss or mid-synthesis dismissal/completion/recap:
	// fail closed with 0 provider frames and no stale combined text or retry.
	liveAfterSynth := s.filterLiveRecapIDsLocked(includedIDs)
	if !postAccessOK || len(liveAfterSynth) != len(includedIDs) {
		s.releaseRecapClaimLocked()
		reason := "recap_item_stale"
		if !postAccessOK {
			reason = "recap_access_revoked"
		}
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", reason)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	if synthErr != nil {
		s.releaseRecapClaimLocked()
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_synthesis_failed")
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, includedIDs, formatCountOnlyOverview(req.Groups, len(includedIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if err := validateSynthesizedFrames(frames); err != nil {
		s.releaseRecapClaimLocked()
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_frames_invalid")
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, includedIDs, formatCountOnlyOverview(req.Groups, len(includedIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	if reason := speech.VerifyCatchupRecapTranscript(req, transcript); reason != speech.VerifyOK {
		s.releaseRecapClaimLocked()
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_"+string(reason))
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, includedIDs, formatCountOnlyOverview(req.Groups, len(includedIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	cleanTranscript := strings.TrimSpace(speech.StripPrivate(transcript))
	if err := s.beginRecapPlaybackWithFramesLocked(recapID, includedIDs, cleanTranscript, frames); err != nil {
		s.releaseRecapClaimLocked()
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(includedIDs), "", "recap_playback_start_failed")
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusCountOnly, includedIDs, formatCountOnlyOverview(req.Groups, len(includedIDs)), false)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
}

func (s *Session) beginRecapPlaybackWithFramesLocked(recapID string, messageIDs []string, text string, frames [][]byte) error {
	s.generation++
	s.nextStreamID++
	s.nextPlaybackID++
	pbID := fmt.Sprintf("pb_%04d", s.nextPlaybackID)

	pb := &activePlaybackState{
		PlaybackID:   pbID,
		StreamID:     s.nextStreamID,
		Generation:   s.generation,
		Kind:         PlaybackKindCatchupRecap,
		MessageIDs:   slices.Clone(messageIDs),
		Frames:       frames,
		StartSeq:     0,
		LastSentSeq:  -1,
		LastAckedSeq: -1,
		CaptionText:  text,
		RecapID:      recapID,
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

	s.activePlayback = pb
	s.recordFocusedRecapLocked(messageIDs)
	s.pumpPlaybackFramesLocked()
	return nil
}

// recordFocusedRecapLocked makes the items of a spoken catch-up recap the
// focused answer, in the order the recap named them, so zero-click follow-ups
// ("the second one", "tell me more", "what exactly did it say") resolve to a
// recap item without a manual card selection. Later arrivals never touch the
// ledger. Caller holds s.mu.
func (s *Session) recordFocusedRecapLocked(messageIDs []string) {
	cites := make([]recall.Fact, 0, len(messageIDs))
	for _, id := range messageIDs {
		rec, ok := s.replies[id]
		if !ok || rec.Dismissed || rec.SenderAgentID == "" {
			continue
		}
		cites = append(cites, recall.Fact{
			Kind:      recall.FactReply,
			MessageID: rec.MessageID,
			AgentID:   rec.SenderAgentID,
			Speaker:   rec.Sender,
			Project:   rec.Project,
			Verified:  rec.ParentVerified,
		})
	}
	s.recordFocusedSourcesLocked("", cites)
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
				break
			}
		}
	}
}
