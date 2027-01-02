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
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

const (
	// DefaultProactiveQuietGate is the minimum post-foreground quiet period
	// required before automatic proactive speech may begin (vm-pa-design.md §4.2).
	DefaultProactiveQuietGate = 1500 * time.Millisecond

	// DefaultProactiveCatchUpWindow is the maximum age of a pending update
	// eligible for automatic single-item speech before transitioning to catch_up.
	DefaultProactiveCatchUpWindow = 2 * time.Minute

	// DefaultProactivePollInterval is the fallback scheduler evaluation cadence
	// for live proactive sessions (wake events trigger evaluation immediately;
	// idle sessions with no pending updates skip DB polling until a wake or the
	// maintenance interval elapses).
	DefaultProactivePollInterval = 1 * time.Second

	// DefaultProactiveMaintenanceInterval throttles periodic expiry and
	// 2-minute catch-up maintenance write transactions per session.
	DefaultProactiveMaintenanceInterval = 10 * time.Second

	// DefaultProactiveRatePruneInterval is the cadence for pruning 15-minute
	// rate-budget ledger rows.
	DefaultProactiveRatePruneInterval = 5 * time.Minute
)

// IsInQuietHours reports whether now falls inside the user's configured quiet
// hours window in their verified IANA time zone. Fails closed (returns true)
// whenever quiet hours are enabled with an empty, invalid, or unverified time
// zone or missing bounds.
func IsInQuietHours(prefs *store.VoiceProactivePreferences, now time.Time) bool {
	if prefs == nil || !prefs.QuietHoursEnabled {
		return false
	}
	if !IsVerifiedTimezone(prefs.QuietTimezone) {
		return true
	}
	if prefs.QuietStartMinute == nil || prefs.QuietEndMinute == nil {
		return true
	}
	start, end := *prefs.QuietStartMinute, *prefs.QuietEndMinute
	if start < 0 || start >= 1440 || end < 0 || end >= 1440 {
		return true
	}
	loc, err := time.LoadLocation(strings.TrimSpace(prefs.QuietTimezone))
	if err != nil {
		return true
	}
	localNow := now.In(loc)
	curMin := localNow.Hour()*60 + localNow.Minute()
	if start == end {
		// Fail-closed 24h quiet window when start == end.
		return true
	}
	if start < end {
		return curMin >= start && curMin < end
	}
	// Overnight wrap (e.g., 22:00 .. 07:00).
	return curMin >= start || curMin < end
}

// ProactiveReadyProjection holds the additive session.ready fields projected
// when SubprotocolV1Ext negotiates CapabilityProactive.
type ProactiveReadyProjection struct {
	AccountEnabled             bool
	DeliveryMode               string
	DeviceAnnouncementsAllowed bool
	DeviceMuted                bool
	PendingCount               int
}

// ProactiveSchedulerConfig configures a per-connection ProactiveScheduler.
type ProactiveSchedulerConfig struct {
	Store                ProactiveStore
	LeaseCtrl            *playbackLeaseController
	SessionRec           *SessionRecord
	UserID               string
	InstallationID       string
	Enabled              func() bool
	VerifyAccess         func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
	ReplyRenderer        replyrender.ReplyRenderer
	ReplyRendererEnabled func() bool
	Clock                func() time.Time
	QuietGate            time.Duration
	CatchUpWindow        time.Duration
	MaintenanceInterval  time.Duration
	LeaseTTL             time.Duration
	OnLeaseLost          func(generation int64, reason string)
	PublishWake          func(ctx context.Context, ownerUserID string, evt ProactiveWakeEvent)
	Metrics              *ProactiveMetrics
	Logger               *slog.Logger
	// CueMemory carries arrival-cue memory across scheduler replacement
	// (reconnect). Nil gives this scheduler private memory.
	CueMemory *ProactiveCueMemory
}

type proactiveRenderKey struct {
	updateID string
	revision int64
}

type manualPlayRequest struct {
	updateID        string
	revision        int64
	installationID  string
	deviceID        string
	sessionID       string
	sessionEpoch    uint64
	leaseGeneration int64
	dedupeKey       string
}

const maxSeenManualPlays = 256

// ProactiveScheduler enforces Stage 2 opted-in automatic proactive speech
// eligibility, 1.5s post-foreground quiet + hesitation gating, quiet hours,
// 2-minute catch-up transitions, atomic ClaimForSpeech (VerifyLeaseInTx + rate
// budget + voice_playback_attempts), and immediate barge-in/mute/resolution
// cancellation for a single live Voice Mode session.
type ProactiveScheduler struct {
	store                ProactiveStore
	leaseCtrl            *playbackLeaseController
	rec                  *SessionRecord
	userID               string
	installationID       string
	enabled              func() bool
	verifyAccess         func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
	replyRenderer        replyrender.ReplyRenderer
	replyRendererEnabled func() bool
	clock                func() time.Time
	quietGate            time.Duration
	catchUpWindow        time.Duration
	maintenanceInterval  time.Duration
	leaseTTL             time.Duration
	onLeaseLost          func(generation int64, reason string)
	publishWake          func(ctx context.Context, ownerUserID string, evt ProactiveWakeEvent)
	metrics              *ProactiveMetrics
	logger               *slog.Logger
	gateCounts           gateCounters
	cueMemory            *ProactiveCueMemory

	mu                    sync.Mutex
	evaluating            bool
	lastMaintenanceAt     time.Time
	idleCleanUntil        time.Time
	wakeGen               uint64
	activeUpdateID        string
	activeAttemptID       string
	activeLeaseGen        int64
	activeSenderID        string
	activeProjectID       string
	activeIsManual        bool
	pendingManualPlay     *manualPlayRequest
	seenManualPlays       map[string]struct{}
	seenManualOrder       []string
	activeDigestID        string
	activeDigestAttemptID string
	activeDigestLeaseGen  int64
	offeredDigestIDs      map[string]struct{}
	attemptedSummaries    map[proactiveRenderKey]string
}

// NewProactiveScheduler constructs a ProactiveScheduler for a live session.
func NewProactiveScheduler(cfg ProactiveSchedulerConfig) *ProactiveScheduler {
	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}
	qg := cfg.QuietGate
	if qg <= 0 {
		qg = DefaultProactiveQuietGate
	}
	cw := cfg.CatchUpWindow
	if cw <= 0 {
		cw = DefaultProactiveCatchUpWindow
	}
	mi := cfg.MaintenanceInterval
	if mi <= 0 {
		mi = DefaultProactiveMaintenanceInterval
	}
	ttl := cfg.LeaseTTL
	if ttl <= 0 {
		ttl = DefaultPlaybackLeaseTTL
	}
	lg := cfg.Logger
	if lg == nil {
		lg = slog.Default()
	}
	metrics := cfg.Metrics
	if metrics == nil {
		metrics = DefaultProactiveMetrics()
	}
	cueMem := cfg.CueMemory
	if cueMem == nil {
		cueMem = NewProactiveCueMemory()
	}
	return &ProactiveScheduler{
		store:                cfg.Store,
		leaseCtrl:            cfg.LeaseCtrl,
		rec:                  cfg.SessionRec,
		userID:               cfg.UserID,
		installationID:       strings.TrimSpace(cfg.InstallationID),
		enabled:              cfg.Enabled,
		verifyAccess:         cfg.VerifyAccess,
		replyRenderer:        cfg.ReplyRenderer,
		replyRendererEnabled: cfg.ReplyRendererEnabled,
		clock:                clk,
		quietGate:            qg,
		catchUpWindow:        cw,
		maintenanceInterval:  mi,
		leaseTTL:             ttl,
		onLeaseLost:          cfg.OnLeaseLost,
		publishWake:          cfg.PublishWake,
		metrics:              metrics,
		logger:               lg,
		seenManualPlays:      make(map[string]struct{}),
		attemptedSummaries:   make(map[proactiveRenderKey]string),
		cueMemory:            cueMem,
	}
}

func (s *ProactiveScheduler) now() time.Time {
	return s.clock().UTC()
}

func (s *ProactiveScheduler) isExperimentEnabled() bool {
	return s != nil && s.store != nil && s.enabled != nil && s.enabled()
}

// IsBusy reports whether an evaluation or active proactive playback is already
// in progress on this scheduler.
func (s *ProactiveScheduler) IsBusy() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evaluating || s.activeUpdateID != "" || s.activeDigestID != ""
}

// MarkDirty clears the idle no-pending-updates fast-path backoff and advances
// wakeGen so an in-flight empty poll cannot re-engage backoff over a concurrent
// wake event.
func (s *ProactiveScheduler) MarkDirty() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.wakeGen++
	s.idleCleanUntil = time.Time{}
	s.mu.Unlock()
}

func (s *ProactiveScheduler) clearActiveLocked() (updateID, attemptID string, leaseGen int64) {
	updateID = s.activeUpdateID
	attemptID = s.activeAttemptID
	leaseGen = s.activeLeaseGen
	s.activeUpdateID = ""
	s.activeAttemptID = ""
	s.activeLeaseGen = 0
	s.activeSenderID = ""
	s.activeProjectID = ""
	s.activeIsManual = false
	return updateID, attemptID, leaseGen
}

func (s *ProactiveScheduler) publishUpdateChanged(ctx context.Context, u *store.VoiceProactiveUpdate) {
	if s == nil || s.publishWake == nil || u == nil {
		return
	}
	s.publishWake(ctx, s.userID, ProactiveWakeEvent{
		Kind:       "update_changed",
		CursorSeq:  u.CursorSeq,
		TopicState: u.TopicState,
	})
}

func (s *ProactiveScheduler) publishManualPlayRefused(ctx context.Context, req *manualPlayRequest, reason string) {
	if s == nil || req == nil || reason == "" {
		return
	}
	if s.logger != nil {
		s.logger.Info("voice proactive manual play refused",
			"reason", reason,
		)
	}
	if s.publishWake == nil {
		return
	}
	s.publishWake(ctx, s.userID, ProactiveWakeEvent{
		Kind:            "update_changed",
		Action:          "play_refused",
		UpdateID:        req.updateID,
		Revision:        req.revision,
		Reason:          reason,
		InstallationID:  req.installationID,
		DeviceID:        req.deviceID,
		SessionID:       req.sessionID,
		SessionEpoch:    req.sessionEpoch,
		LeaseGeneration: req.leaseGeneration,
	})
}

func (s *ProactiveScheduler) logManualPlayWakeDropped(reason string) {
	if s == nil || s.logger == nil || reason == "" {
		return
	}
	s.logger.Debug("voice proactive manual play wake dropped",
		"reason", reason,
	)
}

func (s *ProactiveScheduler) recordSeenManualPlayLocked(key string) bool {
	if key == "" {
		return false
	}
	if _, exists := s.seenManualPlays[key]; exists {
		return false
	}
	if len(s.seenManualOrder) >= maxSeenManualPlays {
		evict := s.seenManualOrder[0]
		s.seenManualOrder = s.seenManualOrder[1:]
		delete(s.seenManualPlays, evict)
	}
	s.seenManualPlays[key] = struct{}{}
	s.seenManualOrder = append(s.seenManualOrder, key)
	return true
}

// HasPendingManualPlay reports whether a strictly targeted, deduplicated manual
// Play request is queued for PlayPendingManual.
func (s *ProactiveScheduler) HasPendingManualPlay() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingManualPlay != nil
}

func (s *ProactiveScheduler) clearActive() (updateID, attemptID string, leaseGen int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clearActiveLocked()
}

func (s *ProactiveScheduler) clearActiveDigestLocked() (digestID, attemptID string) {
	digestID = s.activeDigestID
	attemptID = s.activeDigestAttemptID
	s.activeDigestID = ""
	s.activeDigestAttemptID = ""
	s.activeDigestLeaseGen = 0
	return digestID, attemptID
}

func (s *ProactiveScheduler) clearActiveDigest() (digestID, attemptID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clearActiveDigestLocked()
}

// recordCandidateListFailure reports a failed candidate read to live
// diagnostics. A cancelled evaluation is not a failure.
func (s *ProactiveScheduler) recordCandidateListFailure(ctx context.Context) {
	if ctx.Err() == nil {
		livediag.Record(livediag.SignalGate, "candidate_list_failed")
	}
}

// Metrics returns the content-free ProactiveMetrics collector attached to this
// scheduler.
func (s *ProactiveScheduler) Metrics() *ProactiveMetrics {
	if s == nil {
		return nil
	}
	return s.metrics
}

// BuildReadyProjection loads the account, device, and actionable-count state
// projected onto session.ready when CapabilityProactive is negotiated.
func (s *ProactiveScheduler) BuildReadyProjection(ctx context.Context) (ProactiveReadyProjection, bool) {
	if s == nil || s.store == nil || s.userID == "" {
		return ProactiveReadyProjection{}, false
	}
	prefs, err := s.store.GetPreferences(ctx, s.userID)
	if err != nil {
		return ProactiveReadyProjection{}, false
	}
	proj := ProactiveReadyProjection{
		AccountEnabled: prefs.Enabled,
		DeliveryMode:   prefs.DeliveryMode,
	}
	if s.installationID != "" {
		if perm, pErr := s.store.GetDevicePermission(ctx, s.userID, s.installationID); pErr == nil && perm != nil {
			proj.DeviceAnnouncementsAllowed = perm.AllowAnnouncements
			proj.DeviceMuted = perm.Muted
		}
	}
	if cnt, cErr := s.store.CountActionableUpdates(ctx, s.userID); cErr == nil {
		proj.PendingCount = cnt
	}
	return proj, true
}

// TouchHeartbeat updates voice_device_permissions.last_seen_at without bumping
// revision.
func (s *ProactiveScheduler) TouchHeartbeat(ctx context.Context) {
	if s == nil || s.store == nil || s.userID == "" || s.installationID == "" {
		return
	}
	if err := s.store.TouchDeviceLastSeen(ctx, s.userID, s.installationID, s.now()); err != nil {
		s.logger.Debug("voice proactive touch device last_seen_at failed",
			"user_id", s.userID,
			"error", err,
		)
	}
}

// AbandonStaleAttempts marks uncertain claiming/started proactive updates from
// prior lease generations as interrupted/abandoned so returning devices offer
// "Play again" without automatic replay.
func (s *ProactiveScheduler) AbandonStaleAttempts(ctx context.Context, beforeLeaseGen int64) {
	if s == nil || s.store == nil || s.userID == "" {
		return
	}
	if _, err := s.store.AbandonStaleSpeechAttempt(ctx, s.userID, beforeLeaseGen, s.now()); err != nil {
		s.logger.Warn("voice proactive abandon stale speech attempts failed",
			"user_id", s.userID,
			"before_lease_gen", beforeLeaseGen,
			"error", err,
		)
	}
}

// EvaluateAndSpeak runs one scheduling cycle: sweeps expired items, moves
// pending items older than 2 minutes to catch_up, enforces all 7 eligibility
// conditions, synthesizes via the tool-free verified path, atomically commits
// ClaimForSpeech before frames, and starts playback for at most one update.
func (s *ProactiveScheduler) EvaluateAndSpeak(ctx context.Context) bool {
	if s == nil || s.store == nil || s.rec == nil || s.rec.Session == nil {
		return false
	}

	s.mu.Lock()
	if s.evaluating || s.activeUpdateID != "" || s.activeDigestID != "" {
		s.mu.Unlock()
		return false
	}
	s.evaluating = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.evaluating = false
		s.mu.Unlock()
	}()

	now := s.now()

	// Fast-path: when a recent poll observed zero pending updates and no wake
	// event has arrived since, skip all DB queries until idleCleanUntil elapses.
	s.mu.Lock()
	if !s.idleCleanUntil.IsZero() && now.Before(s.idleCleanUntil) {
		s.mu.Unlock()
		return false
	}
	runMaintenance := s.lastMaintenanceAt.IsZero() || now.Sub(s.lastMaintenanceAt) >= s.maintenanceInterval
	if runMaintenance {
		s.lastMaintenanceAt = now
	}
	s.mu.Unlock()
	if runMaintenance {
		swept, sweepErr := s.store.SweepExpiredUpdates(ctx, s.userID, now)
		moved, moveErr := s.store.MoveExpiredPendingToCatchUp(ctx, s.userID, now.Add(-s.catchUpWindow), now)
		changed := 0
		if sweepErr == nil && swept > 0 {
			changed += swept
		}
		if moveErr == nil && moved > 0 {
			changed += moved
		}
		if changed > 0 && s.publishWake != nil {
			s.publishWake(ctx, s.userID, ProactiveWakeEvent{
				Kind: "update_changed",
			})
		}
	}

	// Pre-candidate gates (experiment, session/foreground, lease, prefs,
	// quiet hours, device permission); see evaluateGates for the fixed order.
	pass, reason := s.evaluateGates(ctx, now)
	if reason != GateReasonNone {
		s.recordGate(reason)
		return false
	}
	leaseGen, prefs := pass.leaseGen, pass.prefs

	// Candidate selection: snapshot wakeGen before reading so a concurrent
	// MarkDirty() arriving while listing runs prevents re-engaging the
	// idleCleanUntil backoff.
	s.mu.Lock()
	listWakeGen := s.wakeGen
	s.mu.Unlock()

	digestRows, err := s.store.ListUpdatesForDigest(ctx, s.userID, 100)
	if err != nil {
		s.recordCandidateListFailure(ctx)
		return false
	}
	if len(digestRows) == 0 {
		s.mu.Lock()
		if s.wakeGen == listWakeGen {
			s.idleCleanUntil = now.Add(s.maintenanceInterval)
		}
		s.mu.Unlock()
		s.recordGate(GateReasonNoCandidates)
		return false
	}

	// Read-only DB-clock rate-budget preflight so rate-limited pending/catch_up
	// updates do not trigger wasted provider TTS calls before ClaimForSpeech /
	// ClaimDigestOffer rejects them. The in-tx check remains authoritative.
	rateAllowed, rateErr := s.store.CheckRateBudget(ctx, s.userID)
	if rateErr != nil {
		s.recordGate(GateReasonRateBudgetUnavailable)
		return false
	}
	if !rateAllowed {
		s.recordGate(GateReasonRateLimited)
		return false
	}

	snap := s.rec.CurrentAuthSnapshot()

	// Stage 4 grouped catch-up digest (§4.4): when >= 2 current authorized
	// items (or >= 1 item older than 2 minutes / in catch_up) remain after
	// topic deduplication and live recheck, offer 1 grouped digest instead of
	// reading individual items aloud.
	handled, started, digestExclusions := s.tryOfferDigest(ctx, now, leaseGen, prefs, snap, digestRows)
	if handled {
		return started
	}

	candidates, err := s.store.ListPendingUpdatesForSpeech(ctx, s.userID, 10)
	if err != nil {
		s.recordCandidateListFailure(ctx)
		return false
	}
	// Preserve every candidate exclusion observed during BuildDigestPlan once,
	// deduplicating only repeated observations of the same (candidate, reason)
	// pair within this evaluation cycle without persisting IDs, changing
	// speech, or issuing extra access reads.
	var remainingDigestExclusions map[digestExclusion]struct{}
	if len(digestExclusions) > 0 {
		remainingDigestExclusions = make(map[digestExclusion]struct{}, len(digestExclusions))
		for _, ex := range digestExclusions {
			remainingDigestExclusions[ex] = struct{}{}
		}
	}
	recordSingleExclusion := func(updateID string, r ProactiveGateReason) {
		if len(remainingDigestExclusions) > 0 {
			delete(remainingDigestExclusions, digestExclusion{updateID: updateID, reason: r})
		}
		s.recordGate(r)
	}
	defer func() {
		for ex := range remainingDigestExclusions {
			s.recordGate(ex.reason)
		}
	}()
	if len(candidates) == 0 {
		if len(digestExclusions) == 0 {
			s.recordGate(GateReasonNoCandidates)
		}
		return false
	}
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return false
		}
		if now.Sub(cand.CreatedAt) >= s.catchUpWindow || !cand.ExpiresAt.After(now) {
			continue
		}
		if prefReason := checkDigestPreferences(prefs, cand); prefReason != GateReasonNone {
			recordSingleExclusion(cand.ID, prefReason)
			continue
		}

		// Gate 7 (pre-synthesis): live source visibility & membership check.
		acc, accErr := s.checkSourceAccess(ctx, snap, cand)
		if accErr != nil {
			recordSingleExclusion(cand.ID, GateReasonSourceAccessError)
			continue
		}
		if !acc.Allowed {
			recordSingleExclusion(cand.ID, GateReasonSourceAccessDenied)
			continue
		}
		if isDecisionNotPending(cand, acc) {
			recordSingleExclusion(cand.ID, GateReasonDecisionNotPending)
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
		summary := cand.Summary
		if acc.Sensitive {
			// Never send sensitive text to TTS; speech.ProactiveUpdate renders
			// the generic attributed notice.
			summary = ""
		}
		rendition := speech.ProactiveUpdate(sender, project, cand.Category, summary)
		usedSummary := false
		if !acc.Sensitive && acc.FullBodyAuthorized {
			if spoken, ok := s.renderProactiveSummary(ctx, cand, sender, project, acc); ok {
				rendition = speech.Rendition{Spoken: spoken, Caption: spoken}
				usedSummary = true
			}
		}

		// revalidate re-verifies all eligibility + live source access. It runs
		// before the arrival cue and again immediately before ClaimForSpeech.
		revalidate := func(callCtx context.Context) error {
			// Re-verify all eligibility + live source access immediately before
			// committing ClaimForSpeech and releasing frames.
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
			if prefReason := checkDigestPreferences(livePrefs, cand); prefReason != GateReasonNone {
				return revalidateError{reason: prefReason}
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
			liveAcc, lErr := s.checkSourceAccess(callCtx, s.rec.CurrentAuthSnapshot(), cand)
			if lErr != nil {
				return revalidateError{reason: GateReasonSourceAccessError}
			}
			if !liveAcc.Allowed {
				return revalidateError{reason: GateReasonSourceAccessDenied}
			}
			if isDecisionNotPending(cand, liveAcc) {
				return revalidateError{reason: GateReasonDecisionNotPending}
			}
			if !acc.Sensitive && liveAcc.Sensitive {
				return revalidateError{reason: GateReasonSourceAccessDenied}
			}
			if usedSummary && (!liveAcc.FullBodyAuthorized || liveAcc.Sensitive || strings.TrimSpace(liveAcc.SourceMessageBody) == "") {
				return revalidateError{reason: GateReasonSourceAccessDenied}
			}
			return nil
		}

		// Nonverbal arrival cue: local chime only, fail-closed on the same
		// revalidation plus the store-verified lease generation held for this
		// cycle. Never consumes rate budget or a claim.
		s.emitArrivalCue(ctx, []string{cand.ID}, leaseGen, revalidate)

		var claimedAttemptID string
		onBeforeFrames := func(callCtx context.Context) error {
			if err := revalidate(callCtx); err != nil {
				return err
			}
			claimRes, claimErr := s.store.ClaimForSpeech(callCtx, store.VoiceProactiveSpeechClaimInput{
				OwnerUserID:     s.userID,
				UpdateID:        cand.ID,
				DeviceID:        s.leaseCtrl.DeviceID(),
				LeaseGeneration: leaseGen,
				RateKind:        store.VoiceProactiveRateSingleUpdate,
				Now:             s.now(),
			})
			if claimErr != nil {
				return claimErr
			}
			claimedAttemptID = claimRes.AttemptID
			claimedRev := cand.Revision + 1
			if claimRes.Update != nil && claimRes.Update.Revision > 0 {
				claimedRev = claimRes.Update.Revision
			}
			s.mu.Lock()
			s.activeUpdateID = cand.ID
			s.activeAttemptID = claimRes.AttemptID
			s.activeLeaseGen = leaseGen
			s.activeSenderID = cand.SenderAgentID
			s.activeProjectID = cand.ProjectID
			s.mu.Unlock()
			if !cand.CreatedAt.IsZero() {
				s.metrics.RecordHoldTime(s.now().Sub(cand.CreatedAt))
			}
			// Record activeUpdateRef as soon as speech is claimed/starting so a
			// user asking "What failed?" right as or after it speaks always
			// finds the presented ref.
			s.rec.Session.RecordSpokenProactiveUpdate(voiceproto.ProactiveUpdateRef{
				UpdateID:        cand.ID,
				Revision:        claimedRev,
				SenderAgentID:   cand.SenderAgentID,
				Sender:          sender,
				ProjectID:       cand.ProjectID,
				Project:         project,
				Category:        cand.Category,
				Topic:           cand.Topic,
				Summary:         cand.Summary,
				SourceMessageID: cand.SourceMessageID,
				ConversationID:  cand.SourceConversationID,
				DecisionID:      cand.DecisionID,
				Sensitive:       acc.Sensitive,
				PresentedAt:     s.now(),
			})
			return nil
		}

		outcome, speakErr := s.rec.Session.SpeakProactiveUpdate(ctx, cand.ID, rendition, onBeforeFrames)
		switch outcome {
		case voiceproto.ProactiveSpeechStarted:
			return true

		case voiceproto.ProactiveSpeechSynthFailed:
			s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeSynthFailed)
			s.markUpdateCardOnly(ctx, cand.ID)
			return false

		case voiceproto.ProactiveSpeechVerifyRejected:
			s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeVerifyRejected)
			s.markUpdateCardOnly(ctx, cand.ID)
			return false

		case voiceproto.ProactiveSpeechInterruptedAfterClaim:
			uid, attID, gen := s.clearActive()
			if uid == "" {
				uid = cand.ID
				attID = claimedAttemptID
				gen = leaseGen
			}
			s.settleAttempt(ctx, uid, attID, gen, false)
			s.metrics.RecordInterruption(ProactiveInterruptOther)
			return false

		case voiceproto.ProactiveSpeechClaimRejected:
			s.recordClaimRefusal(speakErr)
			if errors.Is(speakErr, store.ErrVoiceProactiveRateLimited) || errors.Is(speakErr, store.ErrVoicePlaybackLeaseLost) {
				return false
			}
			// Item was resolved/superseded/claimed elsewhere; try next candidate.
			continue

		case voiceproto.ProactiveSpeechInterrupted:
			s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeInterruptedBeforeClaim)
			return false

		case voiceproto.ProactiveSpeechSkippedBusy:
			s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeSkippedBusy)
			return false
		}
	}
	return false
}

// markUpdateCardOnly withholds audio and transitions a failed-synth or
// verification-rejected update to card_only with zero automatic retries.
func (s *ProactiveScheduler) markUpdateCardOnly(ctx context.Context, updateID string) {
	if _, mErr := s.store.MarkUpdateCardOnly(ctx, s.userID, updateID, s.now()); mErr != nil {
		s.logger.Warn("voice proactive mark card_only failed",
			"user_id", s.userID,
			"update_id", updateID,
			"error", mErr,
		)
	}
}

// emitArrivalCue plays at most one arrival cue for a batch of update
// identities. A cue is skipped when every identity already had one (an earlier
// single-update cue, or a retried or linked digest of the same arrivals). The
// cue is keyed by the first identity not yet cued, so a batch that loses its
// first member still maps onto identities already remembered. Memory is owner-scoped
// and outlives the scheduler (see ProactiveCueMemory).
func (s *ProactiveScheduler) emitArrivalCue(ctx context.Context, ids []string, leaseGen int64, revalidate func(context.Context) error) {
	fresh := s.cueMemory.unseen(ids)
	if len(fresh) == 0 {
		return
	}
	outcome, _ := s.rec.Session.EmitProactiveArrivalCue(ctx, s.cueMemory.state, fresh[0], func(callCtx context.Context) error {
		if err := s.verifyCueLease(callCtx, leaseGen); err != nil {
			return err
		}
		return revalidate(callCtx)
	})
	switch outcome {
	case voiceproto.ProactiveCueEmitted, voiceproto.ProactiveCueDuplicate, voiceproto.ProactiveCueCoalesced:
		s.cueMemory.remember(ids)
	}
}

// verifyCueLease confirms against the store that this device still owns the
// playback lease generation held for the current cycle. The arrival cue
// fails closed on any loss, degradation or storage error.
func (s *ProactiveScheduler) verifyCueLease(ctx context.Context, leaseGen int64) error {
	if s.leaseCtrl == nil {
		return store.ErrVoicePlaybackLeaseLost
	}
	if owner, gen, degraded := s.leaseCtrl.Status(); degraded || !owner || gen != leaseGen {
		return store.ErrVoicePlaybackLeaseLost
	}
	ok, lostNow, latestGen, lostReason := s.leaseCtrl.VerifyForSynthesis(ctx)
	if !ok {
		if lostNow && s.onLeaseLost != nil {
			s.onLeaseLost(latestGen, lostReason)
		}
		return store.ErrVoicePlaybackLeaseLost
	}
	return nil
}

func (s *ProactiveScheduler) checkSourceAccess(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
	if s.verifyAccess == nil {
		return SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: u.SenderAgentSlug,
			ProjectSlug:     u.ProjectSlug,
		}, nil
	}
	return s.verifyAccess(ctx, snap, u)
}

// renderProactiveSummary attempts at most one ModeProactiveSummary render per
// (updateID, revision) using only the verified, non-sensitive full original
// source message body (never the 180-char preview). Returns ("", false) when
// sensitive, unconfigured, disabled, empty, bypassed, or unsafe so the caller
// retains the authorized preview without ever auto-reading the full body.
func (s *ProactiveScheduler) renderProactiveSummary(
	ctx context.Context,
	cand *store.VoiceProactiveUpdate,
	sender string,
	project string,
	acc SourceAccessResult,
) (string, bool) {
	if !acc.Allowed || acc.Sensitive || !acc.FullBodyAuthorized || s.replyRenderer == nil {
		return "", false
	}
	if s.replyRendererEnabled != nil && !s.replyRendererEnabled() {
		return "", false
	}
	body := strings.TrimSpace(acc.SourceMessageBody)
	if body == "" {
		return "", false
	}
	key := proactiveRenderKey{updateID: cand.ID, revision: cand.Revision}
	s.mu.Lock()
	if cached, attempted := s.attemptedSummaries[key]; attempted {
		s.mu.Unlock()
		return cached, cached != ""
	}
	s.mu.Unlock()

	res := s.replyRenderer.Render(ctx, s.userID, replyrender.Request{
		Sender:         sender,
		Project:        project,
		SenderCollides: s.proactiveSenderCollides(ctx, cand, sender, project),
		ParentQuestion: "",
		ReplyBody:      body,
		Mode:           replyrender.ModeProactiveSummary,
	})
	spoken := ""
	if res.Outcome == replyrender.OutcomeSummarized && res.IsSummary && strings.TrimSpace(res.Spoken) != "" {
		spoken = strings.TrimSpace(res.Spoken)
	}
	s.mu.Lock()
	if len(s.attemptedSummaries) >= 256 {
		clear(s.attemptedSummaries)
	}
	s.attemptedSummaries[key] = spoken
	s.mu.Unlock()
	return spoken, spoken != ""
}

const (
	senderCollidesPageSize        = 100
	senderCollidesMaxPages        = 5
	senderCollidesMaxAccessChecks = 100
)

type senderProjectKey struct {
	agentID   string
	projectID string
}

// isDecisionNotPending reports whether a decision update fails the live
// pending-decision requirement. Rows carrying a DecisionID require positive
// DecisionStatus == "pending" (so loss to empty status fails closed).
func isDecisionNotPending(u *store.VoiceProactiveUpdate, acc SourceAccessResult) bool {
	if u == nil || u.Category != store.VoiceProactiveCategoryDecision {
		return false
	}
	if strings.TrimSpace(u.DecisionID) != "" {
		return acc.DecisionStatus != "pending"
	}
	return acc.DecisionStatus != "" && acc.DecisionStatus != "pending"
}

// proactiveSenderCollides reports whether another live-authorized agent known
// to the session or the owner's proactive feed shares sender's live slug in a
// different project so the summary prompt disambiguates by project. It never
// pre-filters on stale stored slugs, paginates boundedly across the feed,
// ignores definitively unauthorized rows (Allowed == false), and fails closed
// (returns true) on any store/access error or cap-truncated lookup rather than
// treating an incomplete scan as uniqueness.
func (s *ProactiveScheduler) proactiveSenderCollides(
	ctx context.Context,
	cand *store.VoiceProactiveUpdate,
	sender string,
	project string,
) bool {
	sender = strings.TrimSpace(sender)
	project = strings.TrimSpace(project)
	if sender == "" || project == "" {
		return false
	}
	if s.rec != nil && s.rec.Session != nil {
		if pf, ok := s.rec.Session.PrimaryFocus(); ok {
			pfLabel := strings.TrimSpace(pf.Label)
			pfProject := strings.TrimSpace(pf.Project)
			if strings.EqualFold(pfLabel, sender) && pfProject != "" && !strings.EqualFold(pfProject, project) {
				return true
			}
		}
	}
	if s.store == nil {
		return true
	}

	snap := s.rec.CurrentAuthSnapshot()
	checkedAuthorized := make(map[senderProjectKey]struct{})
	accessChecks := 0
	var cursor int64

	for page := 0; page < senderCollidesMaxPages; page++ {
		rows, err := s.store.ListUpdates(ctx, s.userID, store.VoiceProactiveUpdateListOptions{
			Cursor: cursor,
			Limit:  senderCollidesPageSize,
		})
		if err != nil {
			return true
		}
		for _, other := range rows {
			if other == nil || other.ID == cand.ID || other.DismissedAt != nil {
				continue
			}
			if cand.ProjectID != "" && other.ProjectID == cand.ProjectID {
				continue
			}
			key := senderProjectKey{agentID: other.SenderAgentID, projectID: other.ProjectID}
			if key.agentID != "" && key.projectID != "" {
				if _, seen := checkedAuthorized[key]; seen {
					continue
				}
			}
			if accessChecks >= senderCollidesMaxAccessChecks {
				return true
			}
			accessChecks++
			otherAcc, accErr := s.checkSourceAccess(ctx, snap, other)
			if accErr != nil {
				return true
			}
			if !otherAcc.Allowed {
				continue
			}
			liveSender := strings.TrimSpace(otherAcc.SenderAgentSlug)
			if liveSender == "" {
				liveSender = strings.TrimSpace(other.SenderAgentSlug)
			}
			liveProject := strings.TrimSpace(otherAcc.ProjectSlug)
			if liveProject == "" {
				liveProject = strings.TrimSpace(other.ProjectSlug)
			}
			if strings.EqualFold(liveSender, sender) && liveProject != "" && !strings.EqualFold(liveProject, project) {
				return true
			}
			if key.agentID != "" && key.projectID != "" {
				checkedAuthorized[key] = struct{}{}
			}
		}
		if len(rows) < senderCollidesPageSize {
			return false
		}
		nextCursor := rows[len(rows)-1].CursorSeq
		if nextCursor <= cursor {
			return true
		}
		cursor = nextCursor
	}
	// Page cap exhausted without reaching the end of the feed: fail closed.
	return true
}

// FlushAcks drains terminal proactive playback outcomes from Session and
// settles the corresponding update and voice_playback_attempts rows.
func (s *ProactiveScheduler) FlushAcks(ctx context.Context) {
	if s == nil || s.store == nil || s.rec == nil || s.rec.Session == nil {
		return
	}
	acks := s.rec.Session.DrainProactiveAcks()
	for _, ack := range acks {
		completed := ack.Status == voiceproto.PlaybackAckCompleted
		if completed {
			s.metrics.RecordAckOutcome(ProactiveAckOutcomeCompleted)
		} else {
			s.metrics.RecordAckOutcome(ProactiveAckOutcomeInterrupted)
		}
		if ack.Kind == voiceproto.PlaybackKindProactiveDigest {
			s.mu.Lock()
			attID := ""
			if s.activeDigestID == ack.UpdateID {
				_, attID = s.clearActiveDigestLocked()
			}
			s.mu.Unlock()
			s.settleDigestAttempt(ctx, attID, completed)
			if !completed {
				s.metrics.RecordInterruptionRaw(ack.Reason)
			}
			continue
		}
		s.mu.Lock()
		attID := ""
		leaseGen := int64(0)
		if s.activeUpdateID == ack.UpdateID {
			_, attID, leaseGen = s.clearActiveLocked()
		}
		s.mu.Unlock()
		s.settleAttempt(ctx, ack.UpdateID, attID, leaseGen, completed)
		if !completed {
			s.metrics.RecordInterruptionRaw(ack.Reason)
		}
	}
}

func (s *ProactiveScheduler) settleDigestAttempt(ctx context.Context, attemptID string, completed bool) {
	if s == nil || s.store == nil || attemptID == "" {
		return
	}
	if err := s.store.SettleDigestAttempt(ctx, s.userID, attemptID, completed, s.now()); err != nil {
		s.logger.Warn("voice proactive digest attempt settlement failed",
			"user_id", s.userID,
			"completed", completed,
			"error", err,
		)
	}
}

func (s *ProactiveScheduler) settleAttempt(ctx context.Context, updateID, attemptID string, leaseGen int64, completed bool) {
	if s == nil || s.store == nil || updateID == "" {
		return
	}
	var (
		saved *store.VoiceProactiveUpdate
		err   error
	)
	if completed {
		saved, err = s.store.CompleteSpeechAttempt(ctx, s.userID, updateID, attemptID, leaseGen, s.now())
	} else {
		saved, err = s.store.InterruptSpeechAttempt(ctx, s.userID, updateID, attemptID, leaseGen, s.now())
	}
	if err != nil {
		s.logger.Warn("voice proactive attempt settlement failed",
			"user_id", s.userID,
			"update_id", updateID,
			"completed", completed,
			"error", err,
		)
		return
	}
	if saved != nil && s.rec != nil && s.rec.Session != nil {
		s.rec.Session.UpdateActiveUpdateRevision(saved.ID, saved.Revision)
	}
	s.publishUpdateChanged(ctx, saved)
}

// PlayPendingManual executes at most one queued explicit manual Play request.
// It strictly binds to the requesting installation_id and live playback lease,
// validates all preconditions before interrupting any active stream, bypasses
// only automatic delivery gates (cards_only, allow_announcements, quiet_hours,
// 1.5s quiet gate, automatic rate budget, digest grouping, arrival chime, and
// source mute on an existing authorized card), preserves device.muted and live
// source authorization, claims via ClaimForManualSpeech with ExpectedRevision,
// and emits display-only "Audio unavailable." once only on eligible speech
// synthesis or verification failure.
func (s *ProactiveScheduler) PlayPendingManual(ctx context.Context) bool {
	if s == nil || s.store == nil || s.rec == nil || s.rec.Session == nil {
		return false
	}

	s.mu.Lock()
	req := s.pendingManualPlay
	s.pendingManualPlay = nil
	if req == nil {
		s.mu.Unlock()
		return false
	}
	if s.evaluating {
		s.mu.Unlock()
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeSkippedBusy)
		s.publishManualPlayRefused(ctx, req, string(ProactiveSpeechOutcomeSkippedBusy))
		return false
	}
	s.evaluating = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.evaluating = false
		s.mu.Unlock()
	}()

	now := s.now()
	refuseGate := func(r ProactiveGateReason) bool {
		s.recordGate(r)
		s.publishManualPlayRefused(ctx, req, r.String())
		return false
	}

	// 1. Experiment & strict binding (installation, tab/device, live session,
	// session epoch, and lease generation — never wildcard).
	if !s.isExperimentEnabled() {
		return refuseGate(GateReasonExperimentOff)
	}
	if req.installationID == "" || s.installationID == "" || req.installationID != s.installationID {
		return refuseGate(GateReasonDeviceUnknown)
	}
	if req.deviceID == "" || req.sessionID == "" || strings.TrimSpace(s.rec.SessionID) != req.sessionID ||
		req.sessionEpoch == 0 || req.leaseGeneration <= 0 {
		return refuseGate(GateReasonDeviceUnknown)
	}

	// 2. Session foreground & readiness gates (no 1.5s quiet gate; allows
	// superseding another proactive playback only after all validations pass).
	fg := s.rec.Session.ProactiveForegroundSnapshot()
	switch {
	case !fg.Connected || fg.Epoch != req.sessionEpoch:
		return refuseGate(GateReasonNotConnected)
	case !fg.ProactiveGranted:
		return refuseGate(GateReasonNotGranted)
	case !fg.Visible:
		return refuseGate(GateReasonNotVisible)
	case !fg.AudioReady:
		return refuseGate(GateReasonNotAudioReady)
	case fg.Presence != voiceproto.PresenceActive:
		return refuseGate(GateReasonAway)
	}
	if fg.ReadinessRequired {
		if fg.LastReadiness.IsZero() || now.Sub(fg.LastReadiness) > s.leaseTTL {
			return refuseGate(GateReasonReadinessStale)
		}
	} else if !fg.LastActivity.IsZero() && now.Sub(fg.LastActivity) > s.leaseTTL {
		return refuseGate(GateReasonReadinessStale)
	}
	if fg.NonProactiveForegroundBusy {
		return refuseGate(GateReasonForegroundBusy)
	}

	// 3. Active playback lease ownership & strict tab/device/generation binding.
	if s.leaseCtrl == nil || !s.leaseCtrl.Enabled() {
		return refuseGate(GateReasonLeaseNotOwner)
	}
	leaseInst := strings.TrimSpace(s.leaseCtrl.InstallationID())
	leaseDev := strings.TrimSpace(s.leaseCtrl.DeviceID())
	if leaseInst == "" || leaseInst != req.installationID || leaseDev == "" || leaseDev != req.deviceID {
		return refuseGate(GateReasonDeviceUnknown)
	}
	owner, leaseGen, degraded := s.leaseCtrl.Status()
	if degraded {
		return refuseGate(GateReasonLeaseDegraded)
	}
	if !owner || leaseGen <= 0 || leaseGen != req.leaseGeneration {
		return refuseGate(GateReasonLeaseNotOwner)
	}
	ok, lostNow, latestGen, lostReason := s.leaseCtrl.VerifyForSynthesis(ctx)
	if !ok {
		if lostNow && s.onLeaseLost != nil {
			s.onLeaseLost(latestGen, lostReason)
		}
		return refuseGate(GateReasonLeaseVerifyFailed)
	}
	if liveOwner, liveGen, liveDegraded := s.leaseCtrl.Status(); liveDegraded || !liveOwner || liveGen != req.leaseGeneration {
		return refuseGate(GateReasonLeaseVerifyFailed)
	}

	// 4. Account proactive enablement (prefs.Enabled) and live project/agent
	// scope still apply; automatic delivery gates (cards_only, quiet_hours,
	// muted_agent_ids, categories) are bypassed for explicit manual Play on an
	// existing authorized card.
	prefs, pErr := s.store.GetPreferences(ctx, s.userID)
	if pErr != nil || prefs == nil {
		return refuseGate(GateReasonPreferencesUnavailable)
	}
	if !prefs.Enabled {
		return refuseGate(GateReasonAccountDisabled)
	}

	// 5. Device mute still blocks; allow_announcements is not required.
	perm, err := s.store.GetDevicePermission(ctx, s.userID, s.installationID)
	if err != nil || perm == nil {
		return refuseGate(GateReasonDevicePermissionUnavailable)
	}
	if perm.Muted {
		return refuseGate(GateReasonDeviceMuted)
	}

	// 6. Target update existence, revision match, claimable state, and live
	// project/agent scope.
	target, err := s.store.GetUpdate(ctx, s.userID, req.updateID)
	if err != nil || target == nil {
		s.metrics.RecordRefusal(ProactiveRefusalNotClaimable)
		s.publishManualPlayRefused(ctx, req, string(ProactiveRefusalNotClaimable))
		return false
	}
	if target.Revision != req.revision ||
		target.TopicState != store.VoiceProactiveTopicOpen ||
		!target.ExpiresAt.After(now) ||
		target.DismissedAt != nil ||
		!isActiveProactiveDeliveryStatus(target.DeliveryStatus) ||
		target.DeliveryStatus == store.VoiceProactiveStatusClaiming {
		s.metrics.RecordRefusal(ProactiveRefusalNotClaimable)
		s.publishManualPlayRefused(ctx, req, string(ProactiveRefusalNotClaimable))
		return false
	}
	if scopeReason := checkScopePreferences(prefs, target); scopeReason != GateReasonNone {
		return refuseGate(scopeReason)
	}

	// 7. Live source authorization and pending decision check (pre-synthesis).
	snap := s.rec.CurrentAuthSnapshot()
	acc, accErr := s.checkSourceAccess(ctx, snap, target)
	if accErr != nil {
		return refuseGate(GateReasonSourceAccessError)
	}
	if !acc.Allowed {
		return refuseGate(GateReasonSourceAccessDenied)
	}
	if isDecisionNotPending(target, acc) {
		return refuseGate(GateReasonDecisionNotPending)
	}

	// 8. All validations passed: supersede any currently active proactive
	// update or digest stream cleanly before synthesizing the new manual Play.
	s.mu.Lock()
	hasActiveProactive := s.activeUpdateID != "" || s.activeDigestID != ""
	s.mu.Unlock()
	if hasActiveProactive || fg.ForegroundBusy {
		s.InterruptActive(ctx, "manual_play_superseded")
	}

	sender := acc.SenderAgentSlug
	if sender == "" {
		sender = target.SenderAgentSlug
	}
	project := acc.ProjectSlug
	if project == "" {
		project = target.ProjectSlug
	}
	summary := target.Summary
	if acc.Sensitive {
		summary = ""
	}
	rendition := speech.ProactiveUpdate(sender, project, target.Category, summary)
	usedSummary := false
	if !acc.Sensitive && acc.FullBodyAuthorized {
		if spoken, ok := s.renderProactiveSummary(ctx, target, sender, project, acc); ok {
			rendition = speech.Rendition{Spoken: spoken, Caption: spoken}
			usedSummary = true
		}
	}

	revalidate := func(callCtx context.Context) error {
		if !s.isExperimentEnabled() {
			return revalidateError{reason: GateReasonExperimentOff}
		}
		liveFG := s.rec.Session.ProactiveForegroundSnapshot()
		if !liveFG.Connected || liveFG.Epoch != req.sessionEpoch {
			return revalidateError{reason: GateReasonNotConnected}
		}
		if !liveFG.ProactiveGranted {
			return revalidateError{reason: GateReasonNotGranted}
		}
		if strings.TrimSpace(s.rec.SessionID) != req.sessionID ||
			strings.TrimSpace(s.leaseCtrl.InstallationID()) != req.installationID ||
			strings.TrimSpace(s.leaseCtrl.DeviceID()) != req.deviceID {
			return revalidateError{reason: GateReasonDeviceUnknown}
		}
		if curOwner, curGen, curDegraded := s.leaseCtrl.Status(); curDegraded {
			return revalidateError{reason: GateReasonLeaseDegraded}
		} else if !curOwner || curGen != req.leaseGeneration {
			return revalidateError{reason: GateReasonLeaseNotOwner}
		}
		livePrefs, lPErr := s.store.GetPreferences(callCtx, s.userID)
		if lPErr != nil || livePrefs == nil {
			return revalidateError{reason: GateReasonPreferencesUnavailable}
		}
		if !livePrefs.Enabled {
			return revalidateError{reason: GateReasonAccountDisabled}
		}
		if scopeReason := checkScopePreferences(livePrefs, target); scopeReason != GateReasonNone {
			return revalidateError{reason: scopeReason}
		}
		livePerm, dErr := s.store.GetDevicePermission(callCtx, s.userID, s.installationID)
		if dErr != nil || livePerm == nil {
			return revalidateError{reason: GateReasonDevicePermissionUnavailable}
		}
		if livePerm.Muted {
			return revalidateError{reason: GateReasonDeviceMuted}
		}
		liveAcc, lErr := s.checkSourceAccess(callCtx, s.rec.CurrentAuthSnapshot(), target)
		if lErr != nil {
			return revalidateError{reason: GateReasonSourceAccessError}
		}
		if !liveAcc.Allowed {
			return revalidateError{reason: GateReasonSourceAccessDenied}
		}
		if isDecisionNotPending(target, liveAcc) {
			return revalidateError{reason: GateReasonDecisionNotPending}
		}
		if !acc.Sensitive && liveAcc.Sensitive {
			return revalidateError{reason: GateReasonSourceAccessDenied}
		}
		if usedSummary && (!liveAcc.FullBodyAuthorized || liveAcc.Sensitive || strings.TrimSpace(liveAcc.SourceMessageBody) == "") {
			return revalidateError{reason: GateReasonSourceAccessDenied}
		}
		return nil
	}

	var claimedAttemptID string
	onBeforeFrames := func(callCtx context.Context) error {
		if err := revalidate(callCtx); err != nil {
			return err
		}
		claimRes, claimErr := s.store.ClaimForManualSpeech(callCtx, store.VoiceProactiveSpeechClaimInput{
			OwnerUserID:      s.userID,
			UpdateID:         target.ID,
			DeviceID:         req.deviceID,
			LeaseGeneration:  req.leaseGeneration,
			ExpectedRevision: req.revision,
			Now:              s.now(),
		})
		if claimErr != nil {
			return claimErr
		}
		claimedAttemptID = claimRes.AttemptID
		claimedRev := target.Revision + 1
		if claimRes.Update != nil && claimRes.Update.Revision > 0 {
			claimedRev = claimRes.Update.Revision
		}
		s.mu.Lock()
		s.activeUpdateID = target.ID
		s.activeAttemptID = claimRes.AttemptID
		s.activeLeaseGen = leaseGen
		s.activeSenderID = target.SenderAgentID
		s.activeProjectID = target.ProjectID
		s.activeIsManual = true
		s.mu.Unlock()
		s.rec.Session.RecordSpokenProactiveUpdate(voiceproto.ProactiveUpdateRef{
			UpdateID:        target.ID,
			Revision:        claimedRev,
			SenderAgentID:   target.SenderAgentID,
			Sender:          sender,
			ProjectID:       target.ProjectID,
			Project:         project,
			Category:        target.Category,
			Topic:           target.Topic,
			Summary:         target.Summary,
			SourceMessageID: target.SourceMessageID,
			ConversationID:  target.SourceConversationID,
			DecisionID:      target.DecisionID,
			Sensitive:       acc.Sensitive,
			PresentedAt:     s.now(),
		})
		s.publishUpdateChanged(callCtx, claimRes.Update)
		return nil
	}

	outcome, speakErr := s.rec.Session.SpeakProactiveUpdate(ctx, target.ID, rendition, onBeforeFrames)
	switch outcome {
	case voiceproto.ProactiveSpeechStarted:
		return true

	case voiceproto.ProactiveSpeechSynthFailed:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeSynthFailed)
		s.rec.Session.EmitProactiveAudioUnavailable(req.sessionEpoch)
		s.publishManualPlayRefused(ctx, req, string(ProactiveSpeechOutcomeSynthFailed))
		return false

	case voiceproto.ProactiveSpeechVerifyRejected:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeVerifyRejected)
		s.rec.Session.EmitProactiveAudioUnavailable(req.sessionEpoch)
		s.publishManualPlayRefused(ctx, req, string(ProactiveSpeechOutcomeVerifyRejected))
		return false

	case voiceproto.ProactiveSpeechInterruptedAfterClaim:
		uid, attID, gen := s.clearActive()
		if uid == "" {
			uid = target.ID
			attID = claimedAttemptID
			gen = leaseGen
		}
		s.settleAttempt(ctx, uid, attID, gen, false)
		s.metrics.RecordInterruption(ProactiveInterruptOther)
		return false

	case voiceproto.ProactiveSpeechClaimRejected:
		s.recordClaimRefusal(speakErr)
		var revErr revalidateError
		switch {
		case errors.As(speakErr, &revErr):
			s.publishManualPlayRefused(ctx, req, revErr.reason.String())
		case errors.Is(speakErr, store.ErrVoicePlaybackLeaseLost):
			s.publishManualPlayRefused(ctx, req, string(ProactiveRefusalLeaseLost))
		case errors.Is(speakErr, store.ErrVoiceProactiveNotClaimable):
			s.publishManualPlayRefused(ctx, req, string(ProactiveRefusalNotClaimable))
		default:
			s.publishManualPlayRefused(ctx, req, string(ProactiveRefusalClaimError))
		}
		return false

	case voiceproto.ProactiveSpeechInterrupted:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeInterruptedBeforeClaim)
		s.publishManualPlayRefused(ctx, req, string(ProactiveSpeechOutcomeInterruptedBeforeClaim))
		return false

	case voiceproto.ProactiveSpeechSkippedBusy:
		s.metrics.RecordSpeechOutcome(ProactiveSpeechOutcomeSkippedBusy)
		s.publishManualPlayRefused(ctx, req, string(ProactiveSpeechOutcomeSkippedBusy))
		return false
	}
	return false
}

// InterruptActive cancels any in-flight or playing proactive speech on this
// session and settles the active attempt as interrupted.
func (s *ProactiveScheduler) InterruptActive(ctx context.Context, reason string) {
	if s == nil || s.rec == nil || s.rec.Session == nil {
		return
	}
	uid, attID, leaseGen := s.clearActive()
	digestID, digestAttID := s.clearActiveDigest()

	s.rec.Session.CancelProactiveSpeech(reason)
	if uid != "" {
		s.settleAttempt(ctx, uid, attID, leaseGen, false)
	}
	if digestID != "" {
		s.settleDigestAttempt(ctx, digestAttID, false)
	}
	if uid != "" || digestID != "" {
		s.metrics.RecordInterruptionRaw(reason)
	}
	s.FlushAcks(ctx)
}

// HandleWake processes a content-free ProactiveWakeEvent on
// user.<ownerID>.voice.proactive, immediately cancelling active playback if
// preferences disabled/muted the source, the device was muted/disallowed, or
// the active update was resolved/superseded/dismissed.
func (s *ProactiveScheduler) HandleWake(ctx context.Context, evt ProactiveWakeEvent) {
	if s == nil || s.store == nil || s.rec == nil || s.rec.Session == nil {
		return
	}

	if evt.Kind == "update_changed" && evt.Action == "play_refused" {
		// Content-free UI feedback event emitted when a manual Play attempt is
		// refused; never triggers automatic speech or interrupts active streams.
		return
	}
	if evt.Kind == "update_changed" && evt.Action == "play" {
		// Strict binding across installation_id, per-tab device_id, live
		// session_id, session_epoch, and lease_generation (never wildcard),
		// plus deduplication before queueing. Never interrupt an active stream
		// or mark dirty for a rejected manual wake.
		reqInst := strings.TrimSpace(evt.InstallationID)
		reqDev := strings.TrimSpace(evt.DeviceID)
		reqSess := strings.TrimSpace(evt.SessionID)
		if reqInst == "" || s.installationID == "" || reqInst != s.installationID {
			s.logManualPlayWakeDropped("installation_mismatch")
			return
		}
		if reqDev == "" || s.leaseCtrl == nil || strings.TrimSpace(s.leaseCtrl.DeviceID()) != reqDev {
			s.logManualPlayWakeDropped("device_mismatch")
			return
		}
		if reqSess == "" || strings.TrimSpace(s.rec.SessionID) != reqSess {
			s.logManualPlayWakeDropped("session_mismatch")
			return
		}
		if evt.SessionEpoch == 0 || s.rec.Session.Epoch() != evt.SessionEpoch {
			s.logManualPlayWakeDropped("session_epoch_mismatch")
			return
		}
		if evt.LeaseGeneration <= 0 {
			s.logManualPlayWakeDropped("lease_generation_invalid")
			return
		}
		uid := strings.TrimSpace(evt.UpdateID)
		if uid == "" || evt.Revision <= 0 {
			s.logManualPlayWakeDropped("update_target_invalid")
			return
		}
		dedupeKey := strings.TrimSpace(evt.PlayToken)
		if dedupeKey == "" {
			dedupeKey = fmt.Sprintf("%s:%d", uid, evt.Revision)
		}
		s.mu.Lock()
		queued := s.recordSeenManualPlayLocked(dedupeKey)
		if queued {
			s.pendingManualPlay = &manualPlayRequest{
				updateID:        uid,
				revision:        evt.Revision,
				installationID:  reqInst,
				deviceID:        reqDev,
				sessionID:       reqSess,
				sessionEpoch:    evt.SessionEpoch,
				leaseGeneration: evt.LeaseGeneration,
				dedupeKey:       dedupeKey,
			}
		}
		s.mu.Unlock()
		if !queued {
			s.logManualPlayWakeDropped("duplicate_play_wake")
		}
		return
	}

	s.MarkDirty()

	s.mu.Lock()
	activeUID := s.activeUpdateID
	activeSender := s.activeSenderID
	activeProject := s.activeProjectID
	activeManual := s.activeIsManual
	s.mu.Unlock()

	switch evt.Kind {
	case "prefs_changed":
		prefs, err := s.store.GetPreferences(ctx, s.userID)
		activeOutOfScope := activeUID != "" && prefs != nil &&
			checkScopePreferences(prefs, &store.VoiceProactiveUpdate{
				ProjectID:     activeProject,
				SenderAgentID: activeSender,
			}) != GateReasonNone
		if activeManual {
			if err != nil || prefs == nil || !prefs.Enabled || activeOutOfScope {
				s.InterruptActive(ctx, "proactive_prefs_changed")
			}
		} else if err != nil || prefs == nil || !prefs.Enabled ||
			prefs.DeliveryMode != store.VoiceProactiveDeliverySpoken ||
			activeOutOfScope ||
			(activeSender != "" && slices.Contains(prefs.MutedAgentIDs, activeSender)) ||
			IsInQuietHours(prefs, s.now()) {
			s.InterruptActive(ctx, "proactive_prefs_changed")
		}

	case "device_changed":
		if evt.InstallationID != "" && s.installationID != "" && evt.InstallationID != s.installationID {
			return
		}
		if s.installationID == "" {
			return
		}
		perm, err := s.store.GetDevicePermission(ctx, s.userID, s.installationID)
		if activeManual {
			if err != nil || perm == nil || perm.Muted {
				s.InterruptActive(ctx, "proactive_device_muted")
			}
		} else if err != nil || perm == nil || !perm.AllowAnnouncements || perm.Muted {
			s.InterruptActive(ctx, "proactive_device_muted")
		}

	case "update_changed":
		if activeUID != "" {
			u, err := s.store.GetUpdate(ctx, s.userID, activeUID)
			if err != nil || u == nil ||
				u.TopicState != store.VoiceProactiveTopicOpen ||
				u.DeliveryStatus == store.VoiceProactiveStatusResolved ||
				u.DeliveryStatus == store.VoiceProactiveStatusSuperseded ||
				u.DeliveryStatus == store.VoiceProactiveStatusDismissed ||
				u.DeliveryStatus == store.VoiceProactiveStatusExpired {
				s.InterruptActive(ctx, "proactive_topic_closed")
			}
		} else if evt.TopicState == store.VoiceProactiveTopicResolved || evt.TopicState == store.VoiceProactiveTopicSuperseded {
			// Cancel only in-flight proactive synthesis if a queued topic was
			// resolved or superseded before playback frames were released,
			// leaving normal foreground replies untouched.
			s.rec.Session.CancelProactiveSpeech("proactive_topic_closed")
		}
	}
}
