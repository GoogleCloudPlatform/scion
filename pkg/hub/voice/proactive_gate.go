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
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
)

// ProactiveGateReason is a closed, content-free code naming the first
// eligibility gate that stopped an EvaluateAndSpeak cycle. It carries no
// identifiers, text or error strings and is for internal counts only.
type ProactiveGateReason uint8

const (
	// GateReasonNone means every pre-candidate gate passed.
	GateReasonNone ProactiveGateReason = iota
	GateReasonExperimentOff
	GateReasonNotConnected
	GateReasonNotGranted
	GateReasonNotVisible
	GateReasonNotAudioReady
	GateReasonAway
	GateReasonReadinessStale
	GateReasonForegroundBusy
	GateReasonLeaseNotOwner
	GateReasonLeaseDegraded
	GateReasonLeaseVerifyFailed
	GateReasonPreferencesUnavailable
	GateReasonAccountDisabled
	GateReasonCardsOnly
	// GateReasonQuietHours covers every IsInQuietHours refusal, including the
	// fail-closed result for an unverified or invalid time zone. It must never
	// be projected directly as "Quiet hours active."; user-facing copy needs
	// separate authoritative quiet-hours evidence.
	GateReasonQuietHours
	GateReasonDeviceUnknown
	GateReasonDevicePermissionUnavailable
	GateReasonAnnouncementsOff
	GateReasonDeviceMuted
	GateReasonRateBudgetUnavailable
	GateReasonRateLimited
	// Post-gate refusals: the pre-candidate gates passed but no update was
	// spoken. Each code is recorded once per refused candidate, and none
	// carries an ID, name or message text.
	GateReasonNoCandidates
	GateReasonSuppressed
	GateReasonCategoryPolicy
	GateReasonSourceAccessDenied
	GateReasonSourceAccessError
	// Digest-specific candidate exclusion and whole-offer suppression codes
	// (ptone/scion#12978). Closed, content-free, and distinct from downstream
	// speech/ack outcomes tracked on ProactiveMetrics.
	GateReasonProjectScopePolicy
	GateReasonAgentScopePolicy
	GateReasonDecisionNotPending
	GateReasonDigestAlreadyOffered

	gateReasonCount // sentinel; keep last
)

var gateReasonNames = [gateReasonCount]string{
	GateReasonNone:                        "none",
	GateReasonExperimentOff:               "experiment_off",
	GateReasonNotConnected:                "not_connected",
	GateReasonNotGranted:                  "proactive_not_granted",
	GateReasonNotVisible:                  "not_visible",
	GateReasonNotAudioReady:               "not_audio_ready",
	GateReasonAway:                        "away",
	GateReasonReadinessStale:              "readiness_stale",
	GateReasonForegroundBusy:              "foreground_busy",
	GateReasonLeaseNotOwner:               "lease_not_owner",
	GateReasonLeaseDegraded:               "lease_degraded",
	GateReasonLeaseVerifyFailed:           "lease_verify_failed",
	GateReasonPreferencesUnavailable:      "preferences_unavailable",
	GateReasonAccountDisabled:             "account_disabled",
	GateReasonCardsOnly:                   "cards_only",
	GateReasonQuietHours:                  "quiet_hours",
	GateReasonDeviceUnknown:               "device_unknown",
	GateReasonDevicePermissionUnavailable: "device_permission_unavailable",
	GateReasonAnnouncementsOff:            "announcements_off",
	GateReasonDeviceMuted:                 "device_muted",
	GateReasonRateBudgetUnavailable:       "rate_budget_unavailable",
	GateReasonRateLimited:                 "rate_limited",
	GateReasonNoCandidates:                "no_candidates",
	GateReasonSuppressed:                  "suppressed",
	GateReasonCategoryPolicy:              "category_policy",
	GateReasonSourceAccessDenied:          "source_access_denied",
	GateReasonSourceAccessError:           "source_access_error",
	GateReasonProjectScopePolicy:          "project_scope_policy",
	GateReasonAgentScopePolicy:            "agent_scope_policy",
	GateReasonDecisionNotPending:          "decision_not_pending",
	GateReasonDigestAlreadyOffered:        "digest_already_offered",
}

// revalidateError carries the closed ProactiveGateReason that caused a pre-cue
// or pre-claim revalidation check to fail. It intentionally does not wrap
// store.ErrVoiceProactiveNotClaimable so recordClaimRefusal never misclassifies
// a revalidation refusal as ProactiveRefusalAlreadyClaimed.
type revalidateError struct {
	reason ProactiveGateReason
}

func (e revalidateError) Error() string {
	return "proactive revalidate refused: " + e.reason.String()
}

// String returns the stable snake_case code, or "unknown" for out-of-range values.
func (r ProactiveGateReason) String() string {
	if r >= gateReasonCount {
		return "unknown"
	}
	return gateReasonNames[r]
}

// gateCounters holds bounded per-reason counts (one slot per enum value).
type gateCounters [gateReasonCount]atomic.Int64

func (s *ProactiveScheduler) recordGate(r ProactiveGateReason) {
	if r < gateReasonCount {
		s.gateCounts[r].Add(1)
		livediag.Record(livediag.SignalGate, r.String())
	}
}

// GateReasonCounts returns a snapshot of non-zero per-reason counts keyed by
// reason code.
func (s *ProactiveScheduler) GateReasonCounts() map[string]int64 {
	out := map[string]int64{}
	if s == nil {
		return out
	}
	for i := range s.gateCounts {
		if n := s.gateCounts[i].Load(); n > 0 {
			out[ProactiveGateReason(i).String()] = n
		}
	}
	return out
}

// gatePass carries values the later scheduling stages need once all
// pre-candidate gates have passed.
type gatePass struct {
	leaseGen int64
	prefs    *store.VoiceProactivePreferences
}

// evaluateGates runs the pre-candidate eligibility gates in their fixed order,
// short-circuiting on the first failure. It returns GateReasonNone and a
// non-nil pass on success.
func (s *ProactiveScheduler) evaluateGates(ctx context.Context, now time.Time) (*gatePass, ProactiveGateReason) {
	if !s.isExperimentEnabled() {
		return nil, GateReasonExperimentOff
	}

	fg := s.rec.Session.ProactiveForegroundSnapshot()
	switch {
	case !fg.Connected:
		return nil, GateReasonNotConnected
	case !fg.ProactiveGranted:
		return nil, GateReasonNotGranted
	case !fg.Visible:
		return nil, GateReasonNotVisible
	case !fg.AudioReady:
		return nil, GateReasonNotAudioReady
	case fg.Presence != voiceproto.PresenceActive:
		return nil, GateReasonAway
	}
	if fg.ReadinessRequired {
		// Negotiated quiet mic-off playback needs a fresh current-epoch
		// app.readiness receipt; activity and pongs cannot stand in for it.
		if fg.LastReadiness.IsZero() || now.Sub(fg.LastReadiness) > s.leaseTTL {
			return nil, GateReasonReadinessStale
		}
	} else if !fg.LastActivity.IsZero() && now.Sub(fg.LastActivity) > s.leaseTTL {
		return nil, GateReasonReadinessStale
	}
	if fg.ForegroundBusy || fg.ForegroundClearAt.IsZero() || now.Sub(fg.ForegroundClearAt) < s.quietGate {
		return nil, GateReasonForegroundBusy
	}

	// Must hold the active #12550 playback lease.
	if s.leaseCtrl == nil || !s.leaseCtrl.Enabled() {
		return nil, GateReasonLeaseNotOwner
	}
	owner, leaseGen, degraded := s.leaseCtrl.Status()
	if degraded {
		return nil, GateReasonLeaseDegraded
	}
	if !owner || leaseGen <= 0 {
		return nil, GateReasonLeaseNotOwner
	}
	ok, lostNow, latestGen, lostReason := s.leaseCtrl.VerifyForSynthesis(ctx)
	if !ok {
		if lostNow && s.onLeaseLost != nil {
			s.onLeaseLost(latestGen, lostReason)
		}
		return nil, GateReasonLeaseVerifyFailed
	}

	// Account enabled, spoken_when_eligible, and not in quiet hours
	// (fail-closed on unverified timezone).
	prefs, err := s.store.GetPreferences(ctx, s.userID)
	if err != nil || prefs == nil {
		return nil, GateReasonPreferencesUnavailable
	}
	if !prefs.Enabled {
		return nil, GateReasonAccountDisabled
	}
	if prefs.DeliveryMode != store.VoiceProactiveDeliverySpoken {
		return nil, GateReasonCardsOnly
	}
	if IsInQuietHours(prefs, now) {
		return nil, GateReasonQuietHours
	}

	// Device permission allow_announcements == true && muted == false.
	if s.installationID == "" {
		return nil, GateReasonDeviceUnknown
	}
	perm, err := s.store.GetDevicePermission(ctx, s.userID, s.installationID)
	if err != nil || perm == nil {
		return nil, GateReasonDevicePermissionUnavailable
	}
	if !perm.AllowAnnouncements {
		return nil, GateReasonAnnouncementsOff
	}
	if perm.Muted {
		return nil, GateReasonDeviceMuted
	}
	return &gatePass{leaseGen: leaseGen, prefs: prefs}, GateReasonNone
}
