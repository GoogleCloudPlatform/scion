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
	"encoding/json"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const (
	// HeaderVoiceContinuation carries the client's opaque continuation token on
	// GET /api/v1/voice/continuity for read-only verification.
	HeaderVoiceContinuation = "X-Voice-Continuation"
	// HeaderVoiceDeviceID carries the client's ephemeral per-tab device ID on
	// GET /api/v1/voice/continuity so playback_lease.owner reflects this tab.
	HeaderVoiceDeviceID = "X-Voice-Device-ID"
)

// ContinuityPlaybackLeaseResponse describes the caller's playback lease status
// on GET /api/v1/voice/continuity. Never exposes another tab's device_id or
// hub_instance_id.
type ContinuityPlaybackLeaseResponse struct {
	Owner           bool  `json:"owner"`
	ActiveElsewhere bool  `json:"active_elsewhere"`
	Generation      int64 `json:"generation"`
}

// ContinuityStatusResponse is the JSON payload returned by
// GET /api/v1/voice/continuity (§8.4).
type ContinuityStatusResponse struct {
	Degraded              bool                                 `json:"degraded"`
	ContinuationVerified  bool                                 `json:"continuation_verified"`
	PlaybackLease         ContinuityPlaybackLeaseResponse      `json:"playback_lease"`
	UnresolvedIntents     []voiceproto.UnresolvedIntentSummary `json:"unresolved_intents"`
	ReplayOfferedReplyIDs []string                             `json:"replay_offered_reply_ids"`
}

type continuityUnavailableResponse struct {
	Code             string   `json:"code"`
	Message          string   `json:"message"`
	DegradedFeatures []string `json:"degraded_features"`
}

func isSafeHeaderIdentifier(s string) bool {
	if len(s) > voiceproto.MaxIdentifierLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func writeContinuityStorageUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(continuityUnavailableResponse{
		Code:             string(voiceproto.ErrCodeStorageUnavailable),
		Message:          "Voice continuity storage is temporarily unavailable.",
		DegradedFeatures: []string{"send_intent", "reconciliation", "playback_lease"},
	})
}

// checkContinuityOrigin permits same-origin browser GET requests that omit
// Origin and send Sec-Fetch-Site: same-origin (standard Fetch GET behavior),
// while preserving strict CheckOrigin enforcement for all other cases
// (including cross-site requests, mismatched Origin, or missing Origin without
// Sec-Fetch-Site: same-origin).
func checkContinuityOrigin(checkOrigin func(*http.Request) bool, r *http.Request) bool {
	if r.Method == http.MethodGet &&
		r.Header.Get("Origin") == "" &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") {
		return true
	}
	return checkOrigin(r)
}

// ServeContinuityHTTP serves GET /api/v1/voice/continuity: an owner-scoped
// read of unresolved send intents (reconciled against messages without ever
// auto-resending), active playback lease state, and replay-offered reply IDs.
func (h *Handler) ServeContinuityHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET is allowed on /api/v1/voice/continuity")
		return
	}
	if !h.deps.ExperimentEnabled() {
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "voice mode is not enabled")
		return
	}
	if r.URL.RawQuery != "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "query parameters are not permitted on /api/v1/voice/continuity")
		return
	}
	if !checkContinuityOrigin(h.deps.CheckOrigin, r) {
		writeJSONError(w, http.StatusForbidden, "origin_forbidden", "cross-origin or invalid origin request rejected")
		return
	}

	admit := h.deps.AdmitRequest(r)
	if admit.Status != http.StatusOK {
		status := admit.Status
		if status == 0 {
			status = http.StatusForbidden
		}
		code := admit.Code
		if code == "" {
			code = "forbidden"
		}
		msg := admit.Message
		if msg == "" {
			msg = "voice continuity endpoint access denied"
		}
		writeJSONError(w, status, code, msg)
		return
	}

	ctx := r.Context()
	snap := admit.Snapshot
	if standing := h.deps.RecheckStanding(ctx, snap); standing != StandingAllowed {
		switch standing {
		case StandingExperimentDisabled:
			writeJSONError(w, http.StatusNotFound, "experiment_disabled", "voice mode is not enabled")
		case StandingForbidden:
			writeJSONError(w, http.StatusForbidden, "forbidden", "account access revoked")
		default:
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
		}
		return
	}

	if h.cfg.ContinuityStore == nil {
		writeContinuityStorageUnavailable(w)
		return
	}

	contToken := strings.TrimSpace(r.Header.Get(HeaderVoiceContinuation))
	deviceID := strings.TrimSpace(r.Header.Get(HeaderVoiceDeviceID))
	if !isSafeHeaderIdentifier(contToken) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid X-Voice-Continuation header")
		return
	}
	if !isSafeHeaderIdentifier(deviceID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid X-Voice-Device-ID header")
		return
	}

	contVerified, err := h.cfg.ContinuityStore.VerifyContinuationToken(ctx, snap.UserID, contToken)
	if err != nil {
		h.logger().Warn("voice continuity HTTP verify token failed",
			"user_id", snap.UserID,
			"error", err,
		)
		writeContinuityStorageUnavailable(w)
		return
	}

	if err := h.ReconcileOwnerIntentsHTTP(ctx, snap); err != nil {
		h.logger().Warn("voice continuity HTTP intent reconciliation failed",
			"user_id", snap.UserID,
			"error", err,
		)
		writeContinuityStorageUnavailable(w)
		return
	}

	leaseStatus, err := h.cfg.ContinuityStore.GetPlaybackLeaseStatus(ctx, snap.UserID, deviceID)
	if err != nil {
		h.logger().Warn("voice continuity HTTP lease status failed",
			"user_id", snap.UserID,
			"error", err,
		)
		writeContinuityStorageUnavailable(w)
		return
	}

	summaries, err := h.BuildUnresolvedIntentSummaries(ctx, snap.UserID)
	if err != nil {
		h.logger().Warn("voice continuity HTTP list intents failed",
			"user_id", snap.UserID,
			"error", err,
		)
		writeContinuityStorageUnavailable(w)
		return
	}
	if summaries == nil {
		summaries = []voiceproto.UnresolvedIntentSummary{}
	}

	replayIDs, err := h.cfg.ContinuityStore.ListReplayOfferedReplyIDs(ctx, snap.UserID)
	if err != nil {
		h.logger().Warn("voice continuity HTTP list replay offered IDs failed",
			"user_id", snap.UserID,
			"error", err,
		)
		writeContinuityStorageUnavailable(w)
		return
	}
	if replayIDs == nil {
		replayIDs = []string{}
	}

	resp := ContinuityStatusResponse{
		Degraded:             false,
		ContinuationVerified: contVerified,
		PlaybackLease: ContinuityPlaybackLeaseResponse{
			Owner:           leaseStatus.Owner,
			ActiveElsewhere: leaseStatus.ActiveElsewhere,
			Generation:      leaseStatus.Generation,
		},
		UnresolvedIntents:     summaries,
		ReplayOfferedReplyIDs: replayIDs,
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}
