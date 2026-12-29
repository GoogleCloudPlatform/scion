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

//go:build !no_sqlite

package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type capturedLogEntry struct {
	Level   slog.Level
	Message string
	Attrs   map[string]string
}

type capturingLogHandler struct {
	mu      sync.Mutex
	entries []capturedLogEntry
	prefix  []slog.Attr
}

func (h *capturingLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	for _, a := range h.prefix {
		attrs[a.Key] = a.Value.String()
	}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.entries = append(h.entries, capturedLogEntry{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *capturingLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	combined := make([]slog.Attr, 0, len(h.prefix)+len(attrs))
	combined = append(combined, h.prefix...)
	combined = append(combined, attrs...)
	return &capturingLogHandler{prefix: combined}
}

func (h *capturingLogHandler) WithGroup(_ string) slog.Handler { return h }

func (h *capturingLogHandler) snapshot() []capturedLogEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLogEntry, len(h.entries))
	copy(out, h.entries)
	return out
}

func (h *capturingLogHandler) assertNoForbiddenSubstrings(t *testing.T, forbidden []string) {
	t.Helper()
	for _, e := range h.snapshot() {
		rendered := e.Message
		for k, v := range e.Attrs {
			rendered += " " + k + "=" + v
		}
		for _, secret := range forbidden {
			if secret == "" {
				continue
			}
			require.NotContains(t, rendered, secret,
				"content-free log invariant violated: log line leaked forbidden value %q: %s", secret, rendered)
		}
	}
}

func redBoolPtr(b bool) *bool { return &b }

func redNegotiateAppReadiness(t *testing.T, ctx context.Context, h *parityHarness) {
	t.Helper()
	_, err := h.rec.Session.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
		Capabilities: []string{
			voiceproto.CapabilityContinuity,
			voiceproto.CapabilityProactive,
			voiceproto.CapabilityAppReadinessV1,
		},
		Visible:    true,
		AudioReady: true,
	})
	require.NoError(t, err)
}

func redSetCardsOnly(t *testing.T, ctx context.Context, h *parityHarness) {
	t.Helper()
	prefs, err := h.ps.GetPreferences(ctx, h.ownerID)
	require.NoError(t, err)
	prefs.DeliveryMode = store.VoiceProactiveDeliveryCardsOnly
	_, err = h.ps.SavePreferences(ctx, prefs, prefs.Revision)
	require.NoError(t, err)
}

// ============================================================================
// COALESCED MAINTENANCE WAKES & CONTENT-FREE PLAY REFUSAL/DROP REASON CODES
// ============================================================================

// TestVM13151_Red_CatchUpMaintenancePublishesSingleCoalescedWake asserts that
// after MoveExpiredPendingToCatchUp mutates >= 1 rows for an owner,
// EvaluateAndSpeak publishes exactly ONE coalesced per-owner content-free
// update_changed wake preserving cursor safety.
func TestVM13151_Red_CatchUpMaintenancePublishesSingleCoalescedWake(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	redSetCardsOnly(t, ctx, h)

	var wakeMu sync.Mutex
	var wakeUsers []string
	var wakes []ProactiveWakeEvent
	h.sched.publishWake = func(_ context.Context, userID string, evt ProactiveWakeEvent) {
		wakeMu.Lock()
		wakeUsers = append(wakeUsers, userID)
		wakes = append(wakes, evt)
		wakeMu.Unlock()
	}

	// Seed 2 pending open updates for the same owner so both transition together.
	u1 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusPending, "Synthetic catch-up item one.", h.clock())
	u2 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusPending, "Synthetic catch-up item two.", h.clock())

	h.advance(DefaultProactiveCatchUpWindow + 15*time.Second)
	_ = h.sched.EvaluateAndSpeak(ctx)

	after1, err := h.ps.GetUpdate(ctx, h.ownerID, u1.ID)
	require.NoError(t, err)
	after2, err := h.ps.GetUpdate(ctx, h.ownerID, u2.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusCatchUp, after1.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveStatusCatchUp, after2.DeliveryStatus)
	require.Equal(t, u1.Revision+1, after1.Revision)
	require.Equal(t, u2.Revision+1, after2.Revision)
	maxCursor := after1.CursorSeq
	if after2.CursorSeq > maxCursor {
		maxCursor = after2.CursorSeq
	}

	wakeMu.Lock()
	gotUsers := append([]string(nil), wakeUsers...)
	gotWakes := append([]ProactiveWakeEvent(nil), wakes...)
	wakeMu.Unlock()

	require.Len(t, gotWakes, 1, "2 mutated rows for one owner must coalesce into exactly 1 update_changed wake")
	require.Equal(t, []string{h.ownerID}, gotUsers)
	require.Equal(t, "update_changed", gotWakes[0].Kind)
	require.Empty(t, gotWakes[0].Action, "maintenance wake must not carry a manual play/play_refused action")
	require.LessOrEqual(t, gotWakes[0].CursorSeq, maxCursor, "wake cursor_seq must never exceed committed DB cursor")
}

// TestVM13151_Red_SweepExpiredUpdatesPublishesSingleCoalescedWake asserts that
// after SweepExpiredUpdates mutates >= 1 rows for an owner, EvaluateAndSpeak
// publishes exactly ONE coalesced per-owner content-free update_changed wake.
func TestVM13151_Red_SweepExpiredUpdatesPublishesSingleCoalescedWake(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	redSetCardsOnly(t, ctx, h)

	var wakeMu sync.Mutex
	var wakes []ProactiveWakeEvent
	wireSchedulerWakeCapture(h, &wakes, &wakeMu)

	u1 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Synthetic expiring card one.", h.clock())
	u2 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCatchUp, "Synthetic expiring card two.", h.clock())

	// Advance past ExpiresAt so SweepExpiredUpdates transitions both to expired.
	expiryDelta := u2.ExpiresAt.Sub(h.clock()) + 2*time.Minute
	h.advance(expiryDelta)
	_ = h.sched.EvaluateAndSpeak(ctx)

	after1, err := h.ps.GetUpdate(ctx, h.ownerID, u1.ID)
	require.NoError(t, err)
	after2, err := h.ps.GetUpdate(ctx, h.ownerID, u2.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusExpired, after1.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveStatusExpired, after2.DeliveryStatus)
	maxCursor := after1.CursorSeq
	if after2.CursorSeq > maxCursor {
		maxCursor = after2.CursorSeq
	}

	wakeMu.Lock()
	gotWakes := append([]ProactiveWakeEvent(nil), wakes...)
	wakeMu.Unlock()

	require.Len(t, gotWakes, 1, "SweepExpiredUpdates mutating 2 rows must coalesce into exactly 1 update_changed wake")
	require.Equal(t, "update_changed", gotWakes[0].Kind)
	require.Empty(t, gotWakes[0].Action)
	require.LessOrEqual(t, gotWakes[0].CursorSeq, maxCursor)
}

// TestVM13151_Red_CombinedSweepAndCatchUpCoalesceToSingleWake asserts that
// when both SweepExpiredUpdates and MoveExpiredPendingToCatchUp mutate rows in
// the same maintenance cycle for an owner, they coalesce into a SINGLE
// update_changed wake (not 2).
func TestVM13151_Red_CombinedSweepAndCatchUpCoalesceToSingleWake(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	redSetCardsOnly(t, ctx, h)

	var wakeMu sync.Mutex
	var wakes []ProactiveWakeEvent
	wireSchedulerWakeCapture(h, &wakes, &wakeMu)

	// uExp expires soon; uPending is created later so it is past 2m catch-up but NOT expired.
	uExp := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Synthetic old expiring card.", h.clock())
	// Jump close to uExp's expiry, then seed uPending so uPending has a fresh expiry.
	h.advance(uExp.ExpiresAt.Sub(h.clock()) - 1*time.Minute)
	uPending := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusPending, "Synthetic pending becoming catch-up.", h.clock())
	// Advance 3m: uExp is now expired (+2m past ExpiresAt) and uPending is >2m old (catch-up) but not expired.
	h.advance(DefaultProactiveCatchUpWindow + 1*time.Minute)

	_ = h.sched.EvaluateAndSpeak(ctx)

	afterExp, err := h.ps.GetUpdate(ctx, h.ownerID, uExp.ID)
	require.NoError(t, err)
	afterPending, err := h.ps.GetUpdate(ctx, h.ownerID, uPending.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusExpired, afterExp.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveStatusCatchUp, afterPending.DeliveryStatus)

	wakeMu.Lock()
	gotWakes := append([]ProactiveWakeEvent(nil), wakes...)
	wakeMu.Unlock()

	require.Len(t, gotWakes, 1, "SweepExpiredUpdates + MoveExpiredPendingToCatchUp in one cycle must coalesce to 1 wake")
	require.Equal(t, "update_changed", gotWakes[0].Kind)
	require.Empty(t, gotWakes[0].Action)
}

// TestVM13151_Red_PlayRefusalLogsContentFreeReasonCode asserts that
// PlayPendingManual refusals emit a content-free structured log containing the
// refusal reason code, with ZERO user content, identifiers (user_id, update_id,
// session_id, device_id, installation_id), or tokens.
func TestVM13151_Red_PlayRefusalLogsContentFreeReasonCode(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	logCap := &capturingLogHandler{}
	h.sched.logger = slog.New(logCap)

	var schedWakes []ProactiveWakeEvent
	var wakeMu sync.Mutex
	wireSchedulerWakeCapture(h, &schedWakes, &wakeMu)

	httpDeps := newManualPlayTestDeps(h.ps, h.ownerID)
	httpHandler := NewProactiveHTTPHandler(httpDeps)
	redNegotiateAppReadiness(t, ctx, h)

	const secretSummary = "SYNTHETIC-CONFIDENTIAL-SUMMARY-991"
	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, secretSummary, h.clock())

	require.NoError(t, h.rec.Session.HandleAppReadiness(voiceproto.AppReadinessMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeAppReadiness,
		Epoch:      h.rec.Session.Epoch(),
		Visible:    redBoolPtr(true),
		AudioReady: redBoolPtr(true),
		MicState:   voiceproto.MicStateOff,
	}))
	h.advance(DefaultPlaybackLeaseTTL + 1*time.Second)
	lost, _, _ := h.leaseCtrl.Renew(ctx)
	require.False(t, lost)

	_ = postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
	wakes := httpDeps.drainWakes()
	require.Len(t, wakes, 1)
	ok := dispatchProactiveWake(ctx, h.sched, wakes[0])
	require.False(t, ok)

	entries := logCap.snapshot()
	foundReason := false
	for _, e := range entries {
		if strings.Contains(e.Message, "readiness_stale") {
			foundReason = true
		}
		for _, v := range e.Attrs {
			if v == "readiness_stale" {
				foundReason = true
			}
		}
	}
	require.True(t, foundReason, "Play refusal must emit a structured log with reason code 'readiness_stale'; got %d log entries", len(entries))

	logCap.assertNoForbiddenSubstrings(t, []string{
		secretSummary,
		h.ownerID,
		u.ID,
		h.rec.SessionID,
		h.deviceID,
		h.installationID,
		wakes[0].PlayToken,
	})
}

// TestVM13151_Red_HandleWakeSilentDropLogsContentFreeReasonCode asserts that
// HandleWake silent drops (e.g. session_epoch mismatch) emit a content-free
// structured log with a drop reason code, and ZERO content, identifiers, or
// tokens.
func TestVM13151_Red_HandleWakeSilentDropLogsContentFreeReasonCode(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	logCap := &capturingLogHandler{}
	h.sched.logger = slog.New(logCap)

	const secretSummary = "SYNTHETIC-CONFIDENTIAL-DROP-882"
	const secretToken = "tok-secret-drop-882"
	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, secretSummary, h.clock())
	bind := bindingForHarness(h)

	h.sched.HandleWake(ctx, ProactiveWakeEvent{
		Kind:            "update_changed",
		Action:          "play",
		UpdateID:        u.ID,
		Revision:        u.Revision + 1,
		PlayToken:       secretToken,
		InstallationID:  bind.InstallationID,
		DeviceID:        bind.DeviceID,
		SessionID:       bind.SessionID,
		SessionEpoch:    bind.SessionEpoch + 42, // drifted epoch
		LeaseGeneration: bind.LeaseGeneration,
	})
	require.False(t, h.sched.HasPendingManualPlay(), "drifted epoch wake must still be dropped")

	entries := logCap.snapshot()
	foundDropReason := false
	for _, e := range entries {
		rendered := strings.ToLower(e.Message)
		for k, v := range e.Attrs {
			rendered += " " + strings.ToLower(k) + "=" + strings.ToLower(v)
		}
		if strings.Contains(rendered, "epoch") || strings.Contains(rendered, "reason=") || strings.Contains(rendered, "mismatch") {
			foundDropReason = true
		}
	}
	require.True(t, foundDropReason, "HandleWake silent drop must emit a content-free reason-coded log; got %d log entries", len(entries))

	logCap.assertNoForbiddenSubstrings(t, []string{
		secretSummary,
		h.ownerID,
		u.ID,
		h.rec.SessionID,
		h.deviceID,
		h.installationID,
		secretToken,
	})
}

// ============================================================================
// CONTROL TESTS
// ============================================================================

// TestVM13151_Control_MaintenanceNoOpPublishesZeroWakes verifies designer
// guidance (1) no-op silence: when 0 rows are mutated by SweepExpiredUpdates
// and MoveExpiredPendingToCatchUp, ZERO update_changed wakes are published.
func TestVM13151_Control_MaintenanceNoOpPublishesZeroWakes(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	redSetCardsOnly(t, ctx, h)

	var wakeMu sync.Mutex
	var wakes []ProactiveWakeEvent
	wireSchedulerWakeCapture(h, &wakes, &wakeMu)

	// Fresh pending update: neither expired nor past the 2m catch-up window.
	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusPending, "Synthetic fresh pending card.", h.clock())
	_ = h.sched.EvaluateAndSpeak(ctx)

	after, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusPending, after.DeliveryStatus)
	require.Equal(t, u.Revision, after.Revision)

	wakeMu.Lock()
	gotWakes := append([]ProactiveWakeEvent(nil), wakes...)
	wakeMu.Unlock()
	require.Empty(t, gotWakes, "no-op maintenance (0 rows mutated) must publish 0 wakes")
}

// TestVM13151_Control_PassiveReclaimNeverTakesOverActiveDevice verifies
// designer guidance (4): passive reclaim must NEVER take over a lease held by
// another active device.
func TestVM13151_Control_PassiveReclaimNeverTakesOverActiveDevice(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")

	// Device A (h.leaseCtrl) already holds the active lease.
	okA, _, _, _ := h.leaseCtrl.VerifyForSynthesis(ctx)
	require.True(t, okA, "Device A must hold active lease")

	// Device B attaches for the same owner with a distinct deviceID/installationID.
	contB, err := h.cs.AttachOrCreateContinuation(ctx, h.ownerID, "", "vd_other_device_2", "hub-1", time.Hour)
	require.NoError(t, err)
	leaseB := newPlaybackLeaseController(
		h.cs, h.ownerID, "vd_other_device_2", "vi_other_laptop_2",
		contB.Continuation.ID, "hub-1", 15*time.Second, h.clock, nil, nil,
	)
	ownerB, _, degradedB := leaseB.InitOnHello(ctx, true, false, true, true)
	require.False(t, degradedB)
	require.False(t, ownerB, "Device B must not take over Device A's active lease on passive hello")

	leaseB.SetPassiveEligible(true)
	reclaimed, _ := leaseB.TryPassiveReclaim(ctx)
	require.False(t, reclaimed, "passive reclaim must never steal an active device's lease")

	okAAfter, _, _, _ := h.leaseCtrl.VerifyForSynthesis(ctx)
	require.True(t, okAAfter, "Device A must remain authoritative lease owner")
}

// TestVM13151_Control_ManualPlayDoesNotAutoReplayOnRevisionConflict verifies
// designer guidance (2): manual retry stays explicit — HTTP 409 revision_conflict
// emits 0 play wakes and mutates 0 rows.
func TestVM13151_Control_ManualPlayDoesNotAutoReplayOnRevisionConflict(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	httpDeps := newManualPlayTestDeps(h.ps, h.ownerID)
	httpHandler := NewProactiveHTTPHandler(httpDeps)

	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusPending, "Synthetic conflict control.", h.clock())
	staleRev := u.Revision
	// Bump revision via MoveExpiredPendingToCatchUp directly.
	h.advance(DefaultProactiveCatchUpWindow + 15*time.Second)
	moved, err := h.ps.MoveExpiredPendingToCatchUp(ctx, h.ownerID, h.clock().Add(-DefaultProactiveCatchUpWindow), h.clock())
	require.NoError(t, err)
	require.Equal(t, 1, moved)

	bind := bindingForHarness(h)
	body, err := json.Marshal(map[string]any{
		"action":            "play",
		"expected_revision": staleRev,
		"installation_id":   bind.InstallationID,
		"device_id":         bind.DeviceID,
		"session_id":        bind.SessionID,
		"session_epoch":     bind.SessionEpoch,
		"lease_generation":  bind.LeaseGeneration,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/voice/updates/%s/action", u.ID), strings.NewReader(string(body)))
	req.SetPathValue("id", u.ID)
	rec := httptest.NewRecorder()
	httpHandler.HandleUpdateAction(rec, req)

	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), `"revision_conflict"`)
	require.Empty(t, httpDeps.drainWakes(), "409 revision_conflict must emit 0 play wakes")
}

type maintenanceFaultProactiveStore struct {
	ProactiveStore
	sweepCount int
	sweepErr   error
	moveCount  int
	moveErr    error
}

func (s *maintenanceFaultProactiveStore) SweepExpiredUpdates(ctx context.Context, ownerUserID string, now time.Time) (int, error) {
	if s.sweepErr != nil {
		return s.sweepCount, s.sweepErr
	}
	return s.ProactiveStore.SweepExpiredUpdates(ctx, ownerUserID, now)
}

func (s *maintenanceFaultProactiveStore) MoveExpiredPendingToCatchUp(ctx context.Context, ownerUserID string, cutoff time.Time, now time.Time) (int, error) {
	if s.moveErr != nil {
		return s.moveCount, s.moveErr
	}
	return s.ProactiveStore.MoveExpiredPendingToCatchUp(ctx, ownerUserID, cutoff, now)
}

// TestVM13151_MaintenanceCommitErrorPublishesZeroWakes verifies that failed
// maintenance commits emit zero update_changed wakes even if a store reports a
// non-zero count alongside an error, while a second committed maintenance pass
// still emits a single coalesced wake.
func TestVM13151_MaintenanceCommitErrorPublishesZeroWakes(t *testing.T) {
	ctx := context.Background()

	t.Run("both fail emits zero wakes", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		redSetCardsOnly(t, ctx, h)
		h.sched.store = &maintenanceFaultProactiveStore{
			ProactiveStore: h.ps,
			sweepCount:     2,
			sweepErr:       errors.New("synthetic sweep commit failure"),
			moveCount:      3,
			moveErr:        errors.New("synthetic catch-up commit failure"),
		}

		var wakeMu sync.Mutex
		var wakes []ProactiveWakeEvent
		wireSchedulerWakeCapture(h, &wakes, &wakeMu)

		_ = h.sched.EvaluateAndSpeak(ctx)

		wakeMu.Lock()
		gotWakes := append([]ProactiveWakeEvent(nil), wakes...)
		wakeMu.Unlock()
		require.Empty(t, gotWakes, "failed maintenance commits must publish zero wakes")
	})

	t.Run("sweep fails but catch-up commits emits single wake", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		redSetCardsOnly(t, ctx, h)
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusPending, "Synthetic partial commit item.", h.clock())
		h.advance(DefaultProactiveCatchUpWindow + 15*time.Second)

		h.sched.store = &maintenanceFaultProactiveStore{
			ProactiveStore: h.ps,
			sweepCount:     1,
			sweepErr:       errors.New("synthetic sweep commit failure"),
		}

		var wakeMu sync.Mutex
		var wakes []ProactiveWakeEvent
		wireSchedulerWakeCapture(h, &wakes, &wakeMu)

		_ = h.sched.EvaluateAndSpeak(ctx)

		after, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusCatchUp, after.DeliveryStatus)

		wakeMu.Lock()
		gotWakes := append([]ProactiveWakeEvent(nil), wakes...)
		wakeMu.Unlock()
		require.Len(t, gotWakes, 1)
		require.Equal(t, "update_changed", gotWakes[0].Kind)
		require.Empty(t, gotWakes[0].Action)
	})
}

// TestVM13151_HandleWakeAllDropBranchesLogContentFreeReasonCodes verifies that
// every manual Play wake drop branch emits its content-free reason code with
// zero user content, identifiers, or tokens.
func TestVM13151_HandleWakeAllDropBranchesLogContentFreeReasonCodes(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	const secretSummary = "SYNTHETIC-CONFIDENTIAL-BRANCH-773"
	const secretToken = "tok-secret-branch-773"
	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, secretSummary, h.clock())
	bind := bindingForHarness(h)

	cases := []struct {
		name       string
		wantReason string
		mutate     func(evt *ProactiveWakeEvent)
		preSeed    bool
	}{
		{
			name:       "installation_mismatch",
			wantReason: "installation_mismatch",
			mutate:     func(e *ProactiveWakeEvent) { e.InstallationID = "vi_wrong_install" },
		},
		{
			name:       "device_mismatch",
			wantReason: "device_mismatch",
			mutate:     func(e *ProactiveWakeEvent) { e.DeviceID = "vd_wrong_device" },
		},
		{
			name:       "session_mismatch",
			wantReason: "session_mismatch",
			mutate:     func(e *ProactiveWakeEvent) { e.SessionID = "vs_wrong_session" },
		},
		{
			name:       "session_epoch_mismatch",
			wantReason: "session_epoch_mismatch",
			mutate:     func(e *ProactiveWakeEvent) { e.SessionEpoch = bind.SessionEpoch + 7 },
		},
		{
			name:       "lease_generation_invalid",
			wantReason: "lease_generation_invalid",
			mutate:     func(e *ProactiveWakeEvent) { e.LeaseGeneration = 0 },
		},
		{
			name:       "update_target_invalid",
			wantReason: "update_target_invalid",
			mutate:     func(e *ProactiveWakeEvent) { e.UpdateID = "" },
		},
		{
			name:       "duplicate_play_wake",
			wantReason: "duplicate_play_wake",
			preSeed:    true,
			mutate:     func(_ *ProactiveWakeEvent) {},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logCap := &capturingLogHandler{}
			h.sched.logger = slog.New(logCap)

			evt := ProactiveWakeEvent{
				Kind:            "update_changed",
				Action:          "play",
				UpdateID:        u.ID,
				Revision:        u.Revision + 1,
				PlayToken:       secretToken,
				InstallationID:  bind.InstallationID,
				DeviceID:        bind.DeviceID,
				SessionID:       bind.SessionID,
				SessionEpoch:    bind.SessionEpoch,
				LeaseGeneration: bind.LeaseGeneration,
			}
			if tc.preSeed {
				h.sched.HandleWake(ctx, evt)
				require.True(t, h.sched.HasPendingManualPlay())
				// Clear pending request while keeping seenManualPlays populated.
				h.sched.mu.Lock()
				h.sched.pendingManualPlay = nil
				h.sched.mu.Unlock()
			}
			tc.mutate(&evt)
			h.sched.HandleWake(ctx, evt)
			require.False(t, h.sched.HasPendingManualPlay())

			entries := logCap.snapshot()
			require.Len(t, entries, 1)
			require.Equal(t, tc.wantReason, entries[0].Attrs["reason"])
			logCap.assertNoForbiddenSubstrings(t, []string{
				secretSummary,
				h.ownerID,
				u.ID,
				h.rec.SessionID,
				h.deviceID,
				h.installationID,
				secretToken,
				"vi_wrong_install",
				"vd_wrong_device",
				"vs_wrong_session",
			})
		})
	}
}
