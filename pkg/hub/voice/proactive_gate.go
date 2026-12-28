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
	GateReasonNotVisible
	GateReasonNotAudioReady
	GateReasonAway
	GateReasonReadinessStale
	GateReasonForegroundBusy
	GateReasonLeaseNotOwner
	GateReasonLeaseDegraded
	GateReasonLeaseVerifyFailed
	GateReasonPreferencesUnavailable
	GateReasonCardsOnly
	GateReasonQuietHours
	GateReasonDeviceUnknown
	GateReasonDeviceMuted
	GateReasonRateLimited

	gateReasonCount // sentinel; keep last
)

var gateReasonNames = [gateReasonCount]string{
	GateReasonNone:                   "none",
	GateReasonExperimentOff:          "experiment_off",
	GateReasonNotConnected:           "not_connected",
	GateReasonNotVisible:             "not_visible",
	GateReasonNotAudioReady:          "not_audio_ready",
	GateReasonAway:                   "away",
	GateReasonReadinessStale:         "readiness_stale",
	GateReasonForegroundBusy:         "foreground_busy",
	GateReasonLeaseNotOwner:          "lease_not_owner",
	GateReasonLeaseDegraded:          "lease_degraded",
	GateReasonLeaseVerifyFailed:      "lease_verify_failed",
	GateReasonPreferencesUnavailable: "preferences_unavailable",
	GateReasonCardsOnly:              "cards_only",
	GateReasonQuietHours:             "quiet_hours",
	GateReasonDeviceUnknown:          "device_unknown",
	GateReasonDeviceMuted:            "device_muted",
	GateReasonRateLimited:            "rate_limited",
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
	case !fg.Connected || !fg.ProactiveGranted:
		return nil, GateReasonNotConnected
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
	if !prefs.Enabled || prefs.DeliveryMode != store.VoiceProactiveDeliverySpoken {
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
	if err != nil || perm == nil || !perm.AllowAnnouncements {
		return nil, GateReasonDeviceUnknown
	}
	if perm.Muted {
		return nil, GateReasonDeviceMuted
	}
	return &gatePass{leaseGen: leaseGen, prefs: prefs}, GateReasonNone
}
