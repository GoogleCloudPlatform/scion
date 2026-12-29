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
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// DigestCandidate pairs a deduplicated, live-authorized proactive update with
// its resolved access metadata for grouped catch-up digest speech.
type DigestCandidate struct {
	Update    *store.VoiceProactiveUpdate
	Sender    string
	Project   string
	Sensitive bool
}

// digestExclusion pairs an ephemeral per-evaluation candidate row identity
// with its closed exclusion reason so single-item fallback deduplicates only
// repeated observations of the same candidate and reason within one cycle.
// Never persisted or exported in diagnostics.
type digestExclusion struct {
	updateID string
	reason   ProactiveGateReason
}

// DigestPlan is the result of collecting, deduplicating, and live-rechecking
// catch-up digest candidates (vm-pa-design.md §4.4).
type DigestPlan struct {
	Items           []DigestCandidate
	ProjectCount    int
	HasCatchUp      bool
	ExcludedReasons []ProactiveGateReason
	exclusions      []digestExclusion
}

// Eligible reports whether this plan meets the §4.4 grouped catch-up digest
// trigger threshold: >= 2 current authorized items, OR >= 1 item in catch_up /
// older than 2 minutes.
func (p DigestPlan) Eligible() bool {
	if len(p.Items) >= 2 {
		return true
	}
	return len(p.Items) >= 1 && p.HasCatchUp
}

type digestTopicKey struct {
	projectID     string
	senderAgentID string
	topic         string
}

// DeduplicateDigestCandidates filters to open, non-dismissed, non-expired,
// non-snoozed rows in pending or catch_up status and collapses topic rows by
// (project_id, sender_agent_id, topic) keeping ONLY the latest revision.
// Superseded and resolved rows are excluded before counting. Standalone rows
// (empty topic) remain distinct by ID.
func DeduplicateDigestCandidates(rows []*store.VoiceProactiveUpdate, now time.Time) []*store.VoiceProactiveUpdate {
	if len(rows) == 0 {
		return nil
	}
	latestByTopic := make(map[digestTopicKey]*store.VoiceProactiveUpdate)
	standalone := make(map[string]*store.VoiceProactiveUpdate)

	for _, r := range rows {
		if r == nil || r.ID == "" {
			continue
		}
		// Exclude superseded, resolved, dismissed, snoozed, expired, or already
		// spoken/claimed rows before counting.
		if r.TopicState != store.VoiceProactiveTopicOpen {
			continue
		}
		if r.DeliveryStatus != store.VoiceProactiveStatusPending && r.DeliveryStatus != store.VoiceProactiveStatusCatchUp {
			continue
		}
		if r.DismissedAt != nil {
			continue
		}
		if !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now) {
			continue
		}

		topic := strings.TrimSpace(r.Topic)
		if topic == "" {
			standalone[r.ID] = r
			continue
		}
		key := digestTopicKey{
			projectID:     r.ProjectID,
			senderAgentID: r.SenderAgentID,
			topic:         topic,
		}
		prev, exists := latestByTopic[key]
		if !exists || isNewerTopicRow(r, prev) {
			latestByTopic[key] = r
		}
	}

	out := make([]*store.VoiceProactiveUpdate, 0, len(latestByTopic)+len(standalone))
	for _, r := range latestByTopic {
		out = append(out, r)
	}
	for _, r := range standalone {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *store.VoiceProactiveUpdate) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.CursorSeq, b.CursorSeq); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func isNewerTopicRow(cand, cur *store.VoiceProactiveUpdate) bool {
	if cand.TopicRevision != cur.TopicRevision {
		return cand.TopicRevision > cur.TopicRevision
	}
	if cand.CursorSeq != cur.CursorSeq {
		return cand.CursorSeq > cur.CursorSeq
	}
	return cand.CreatedAt.After(cur.CreatedAt)
}

func checkScopePreferences(prefs *store.VoiceProactivePreferences, u *store.VoiceProactiveUpdate) ProactiveGateReason {
	if prefs == nil || u == nil {
		return GateReasonPreferencesUnavailable
	}
	switch prefs.ProjectScope {
	case store.VoiceProactiveProjectScopeNone:
		return GateReasonProjectScopePolicy
	case store.VoiceProactiveProjectScopeSelected:
		if u.ProjectID == "" || !slices.Contains(prefs.AllowedProjectIDs, u.ProjectID) {
			return GateReasonProjectScopePolicy
		}
	case store.VoiceProactiveProjectScopeAll:
		// All projects allowed.
	default:
		return GateReasonProjectScopePolicy
	}
	switch prefs.AgentScope {
	case store.VoiceProactiveAgentScopeAllInProjects:
		// All agents in allowed projects.
	case store.VoiceProactiveAgentScopeSelected:
		if u.SenderAgentID == "" || !slices.Contains(prefs.AllowedAgentIDs, u.SenderAgentID) {
			return GateReasonAgentScopePolicy
		}
	default:
		return GateReasonAgentScopePolicy
	}
	return GateReasonNone
}

func checkDigestPreferences(prefs *store.VoiceProactivePreferences, u *store.VoiceProactiveUpdate) ProactiveGateReason {
	if prefs == nil || u == nil {
		return GateReasonPreferencesUnavailable
	}
	if slices.Contains(prefs.MutedAgentIDs, u.SenderAgentID) {
		return GateReasonSuppressed
	}
	if !slices.Contains(prefs.AllowedCategories, u.Category) {
		return GateReasonCategoryPolicy
	}
	return checkScopePreferences(prefs, u)
}

// BuildDigestPlan deduplicates raw candidate rows, filters by account
// preferences, and live-rechecks membership, project access, source message
// visibility, and decision pending state fail-closed.
func BuildDigestPlan(
	ctx context.Context,
	rows []*store.VoiceProactiveUpdate,
	prefs *store.VoiceProactivePreferences,
	snap AuthSnapshot,
	now time.Time,
	catchUpWindow time.Duration,
	verifyAccess func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error),
) DigestPlan {
	deduped := DeduplicateDigestCandidates(rows, now)
	if len(deduped) == 0 {
		return DigestPlan{}
	}
	// Fast-path: a single fresh (< catchUpWindow) pending update can never
	// meet the §4.4 digest threshold (>= 2 items or >= 1 catch_up / >= 2m item),
	// so skip redundant verifyAccess calls and let single-item speech handle it.
	if len(deduped) == 1 {
		only := deduped[0]
		isCatchUp := only.DeliveryStatus == store.VoiceProactiveStatusCatchUp ||
			(!only.CreatedAt.IsZero() && now.Sub(only.CreatedAt) >= catchUpWindow)
		if !isCatchUp {
			return DigestPlan{}
		}
	}

	projects := make(map[string]struct{})
	plan := DigestPlan{
		Items: make([]DigestCandidate, 0, len(deduped)),
	}
	recordExcluded := func(cand *store.VoiceProactiveUpdate, reason ProactiveGateReason) {
		plan.ExcludedReasons = append(plan.ExcludedReasons, reason)
		plan.exclusions = append(plan.exclusions, digestExclusion{updateID: cand.ID, reason: reason})
	}

	for _, cand := range deduped {
		if ctx.Err() != nil {
			return DigestPlan{}
		}
		if prefReason := checkDigestPreferences(prefs, cand); prefReason != GateReasonNone {
			recordExcluded(cand, prefReason)
			continue
		}

		var acc SourceAccessResult
		if verifyAccess != nil {
			var err error
			acc, err = verifyAccess(ctx, snap, cand)
			if err != nil {
				recordExcluded(cand, GateReasonSourceAccessError)
				continue
			}
			if !acc.Allowed {
				recordExcluded(cand, GateReasonSourceAccessDenied)
				continue
			}
		} else {
			acc = SourceAccessResult{
				Allowed:         true,
				SenderAgentSlug: cand.SenderAgentSlug,
				ProjectSlug:     cand.ProjectSlug,
			}
		}

		// Fail-closed on resolved/non-pending decisions.
		if cand.Category == store.VoiceProactiveCategoryDecision &&
			acc.DecisionStatus != "" && acc.DecisionStatus != "pending" {
			recordExcluded(cand, GateReasonDecisionNotPending)
			continue
		}

		sender := acc.SenderAgentSlug
		if sender == "" {
			sender = cand.SenderAgentSlug
		}
		project := acc.ProjectSlug
		if project == "" {
			project = cand.ProjectSlug
		}

		plan.Items = append(plan.Items, DigestCandidate{
			Update:    cand,
			Sender:    sender,
			Project:   project,
			Sensitive: acc.Sensitive,
		})
		if cand.ProjectID != "" {
			projects[cand.ProjectID] = struct{}{}
		}
		if cand.DeliveryStatus == store.VoiceProactiveStatusCatchUp ||
			(!cand.CreatedAt.IsZero() && now.Sub(cand.CreatedAt) >= catchUpWindow) {
			plan.HasCatchUp = true
		}
	}

	plan.ProjectCount = len(projects)
	return plan
}

// isDigestAlreadyOffered reports whether every item in items has already been
// included in a digest offer during this session (preventing repeat spam while
// still allowing a fresh offer if a new item arrives).
func (s *ProactiveScheduler) isDigestAlreadyOffered(items []DigestCandidate) bool {
	if len(items) == 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.offeredDigestIDs) == 0 {
		return false
	}
	for _, it := range items {
		if _, seen := s.offeredDigestIDs[it.Update.ID]; !seen {
			return false
		}
	}
	return true
}

func (s *ProactiveScheduler) recordOfferedDigestIDsLocked(items []DigestCandidate) {
	if s.offeredDigestIDs == nil {
		s.offeredDigestIDs = make(map[string]struct{}, len(items))
	}
	for _, it := range items {
		s.offeredDigestIDs[it.Update.ID] = struct{}{}
	}
}

// tryOfferDigest evaluates whether rawRows qualify for a grouped catch-up
// digest offer (§4.4). Returns handled=true when the scheduler took ownership
// of the cycle (either spoke a digest offer, suppressed a repeat offer, or hit
// a rate/lease/synth stop) so single-item speech does not double-speak items
// belonging to the digest. When handled=false, exclusions carries any candidate
// exclusion reasons observed during BuildDigestPlan so EvaluateAndSpeak can
// record them if no pending single-item candidates remain without double-counting
// items that fall back to single-item evaluation.
func (s *ProactiveScheduler) tryOfferDigest(
	ctx context.Context,
	now time.Time,
	leaseGen int64,
	prefs *store.VoiceProactivePreferences,
	snap AuthSnapshot,
	rawRows []*store.VoiceProactiveUpdate,
) (handled bool, started bool, exclusions []digestExclusion) {
	plan := BuildDigestPlan(ctx, rawRows, prefs, snap, now, s.catchUpWindow, s.verifyAccess)
	if !plan.Eligible() {
		return false, false, plan.exclusions
	}
	if s.isDigestAlreadyOffered(plan.Items) {
		s.recordGate(GateReasonDigestAlreadyOffered)
		return true, false, nil
	}
	for _, r := range plan.ExcludedReasons {
		s.recordGate(r)
	}

	digestID := uuid.New().String()
	updateIDs := make([]string, 0, len(plan.Items))
	refs := make([]voiceproto.ProactiveUpdateRef, 0, len(plan.Items))
	oldestCreated := time.Time{}

	for _, it := range plan.Items {
		u := it.Update
		updateIDs = append(updateIDs, u.ID)
		if oldestCreated.IsZero() || (!u.CreatedAt.IsZero() && u.CreatedAt.Before(oldestCreated)) {
			oldestCreated = u.CreatedAt
		}
		refs = append(refs, voiceproto.ProactiveUpdateRef{
			UpdateID:        u.ID,
			Revision:        u.Revision,
			SenderAgentID:   u.SenderAgentID,
			Sender:          it.Sender,
			ProjectID:       u.ProjectID,
			Project:         it.Project,
			Category:        u.Category,
			Topic:           u.Topic,
			Summary:         u.Summary,
			SourceMessageID: u.SourceMessageID,
			ConversationID:  u.SourceConversationID,
			DecisionID:      u.DecisionID,
			Sensitive:       it.Sensitive,
			PresentedAt:     now,
		})
	}

	digestMsg := voiceproto.ProactiveDigestMessage{
		DigestID:     digestID,
		UpdateIDs:    updateIDs,
		UpdateCount:  len(plan.Items),
		ProjectCount: plan.ProjectCount,
	}

	// revalidate fails closed on the live eligibility of the whole batch. It
	// runs before the arrival cue and again immediately before the claim.
	revalidate := func(callCtx context.Context) error {
		if !s.isExperimentEnabled() {
			return revalidateError{reason: GateReasonExperimentOff}
		}
		liveFG := s.rec.Session.ProactiveForegroundSnapshot()
		if !liveFG.Connected {
			return revalidateError{reason: GateReasonNotConnected}
		}
		if !liveFG.ProactiveGranted {
			return revalidateError{reason: GateReasonNotGranted}
		}
		livePrefs, pErr := s.store.GetPreferences(callCtx, s.userID)
		if pErr != nil || livePrefs == nil {
			return revalidateError{reason: GateReasonPreferencesUnavailable}
		}
		if !livePrefs.Enabled {
			return revalidateError{reason: GateReasonAccountDisabled}
		}
		if livePrefs.DeliveryMode != store.VoiceProactiveDeliverySpoken {
			return revalidateError{reason: GateReasonCardsOnly}
		}
		if IsInQuietHours(livePrefs, s.now()) {
			return revalidateError{reason: GateReasonQuietHours}
		}
		livePerm, dErr := s.store.GetDevicePermission(callCtx, s.userID, s.installationID)
		if dErr != nil || livePerm == nil {
			return revalidateError{reason: GateReasonDevicePermissionUnavailable}
		}
		if !livePerm.AllowAnnouncements {
			return revalidateError{reason: GateReasonAnnouncementsOff}
		}
		if livePerm.Muted {
			return revalidateError{reason: GateReasonDeviceMuted}
		}

		// Live-recheck all offered items fail-closed immediately before claim.
		liveSnap := s.rec.CurrentAuthSnapshot()
		for _, it := range plan.Items {
			if prefReason := checkDigestPreferences(livePrefs, it.Update); prefReason != GateReasonNone {
				return revalidateError{reason: prefReason}
			}
			liveAcc, lErr := s.checkSourceAccess(callCtx, liveSnap, it.Update)
			if lErr != nil {
				return revalidateError{reason: GateReasonSourceAccessError}
			}
			if !liveAcc.Allowed {
				return revalidateError{reason: GateReasonSourceAccessDenied}
			}
			if it.Update.Category == store.VoiceProactiveCategoryDecision &&
				liveAcc.DecisionStatus != "" && liveAcc.DecisionStatus != "pending" {
				return revalidateError{reason: GateReasonDecisionNotPending}
			}
		}
		return nil
	}

	// One nonverbal arrival cue per batch of fresh arrivals. A history-only
	// offer (catch_up or older than the catch-up window) is spoken without a
	// chime; mixed batches chime for their fresh identities only.
	var freshIDs []string
	for _, it := range plan.Items {
		u := it.Update
		history := u.DeliveryStatus == store.VoiceProactiveStatusCatchUp ||
			(!u.CreatedAt.IsZero() && now.Sub(u.CreatedAt) >= s.catchUpWindow)
		if !history {
			freshIDs = append(freshIDs, u.ID)
		}
	}
	s.emitArrivalCue(ctx, freshIDs, leaseGen, revalidate)

	var claimedAttemptID string
	onBeforeFrames := func(callCtx context.Context) error {
		if err := revalidate(callCtx); err != nil {
			return err
		}

		claimRes, claimErr := s.store.ClaimDigestOffer(callCtx, store.VoiceProactiveDigestClaimInput{
			OwnerUserID:     s.userID,
			DigestID:        digestID,
			DeviceID:        s.leaseCtrl.DeviceID(),
			LeaseGeneration: leaseGen,
			Now:             s.now(),
		})
		if claimErr != nil {
			return claimErr
		}
		claimedAttemptID = claimRes.AttemptID
		s.mu.Lock()
		s.activeDigestID = digestID
		s.activeDigestAttemptID = claimRes.AttemptID
		s.activeDigestLeaseGen = leaseGen
		s.recordOfferedDigestIDsLocked(plan.Items)
		s.mu.Unlock()

		s.metrics.RecordDigestOffer()
		if !oldestCreated.IsZero() {
			s.metrics.RecordHoldTime(s.now().Sub(oldestCreated))
		}
		return nil
	}

	outcome, speakErr := s.rec.Session.SpeakProactiveDigestOffer(ctx, digestMsg, refs, onBeforeFrames)
	switch outcome {
	case voiceproto.ProactiveSpeechStarted:
		return true, true, nil

	case voiceproto.ProactiveSpeechInterruptedAfterClaim:
		_, attID := s.clearActiveDigest()
		if attID == "" {
			attID = claimedAttemptID
		}
		s.settleDigestAttempt(ctx, attID, false)
		s.metrics.RecordInterruption(ProactiveInterruptOther)
		return true, false, nil

	case voiceproto.ProactiveSpeechClaimRejected:
		s.recordClaimRefusal(speakErr)
		return true, false, nil

	case voiceproto.ProactiveSpeechSynthFailed:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeSynthFailed)
		return true, false, nil

	case voiceproto.ProactiveSpeechVerifyRejected:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeVerifyRejected)
		return true, false, nil

	case voiceproto.ProactiveSpeechInterrupted:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeInterruptedBeforeClaim)
		return true, false, nil

	case voiceproto.ProactiveSpeechSkippedBusy:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeSkippedBusy)
		return true, false, nil
	}
	return true, false, nil
}

func (s *ProactiveScheduler) recordClaimRefusal(err error) {
	var revalErr revalidateError
	if errors.As(err, &revalErr) {
		s.recordGate(revalErr.reason)
		return
	}
	switch {
	case errors.Is(err, store.ErrVoiceProactiveRateLimited):
		s.metrics.RecordRefusal(ProactiveRefusalRateLimited)
	case errors.Is(err, store.ErrVoicePlaybackLeaseLost):
		s.metrics.RecordRefusal(ProactiveRefusalLeaseLost)
	case errors.Is(err, store.ErrVoiceProactiveNotClaimable):
		// ErrVoiceProactiveNotClaimable covers missing row, closed topic,
		// expiry, revision conflict, or concurrent claim without positive
		// claim evidence; record the neutral not_claimable code.
		s.metrics.RecordRefusal(ProactiveRefusalNotClaimable)
	default:
		s.metrics.RecordRefusal(ProactiveRefusalClaimError)
	}
}
