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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type manualPlayTestDeps struct {
	*testProactiveDeps
	mu           sync.Mutex
	wakes        []ProactiveWakeEvent
	verifyAccess func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
}

func newManualPlayTestDeps(ps ProactiveStore, userID string) *manualPlayTestDeps {
	return &manualPlayTestDeps{
		testProactiveDeps: &testProactiveDeps{store: ps, userID: userID},
	}
}

func (d *manualPlayTestDeps) PublishWake(_ context.Context, _ string, evt ProactiveWakeEvent) {
	d.mu.Lock()
	d.wakes = append(d.wakes, evt)
	d.mu.Unlock()
}

func (d *manualPlayTestDeps) VerifyUpdateSourceAccess(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
	if d.verifyAccess != nil {
		return d.verifyAccess(ctx, snap, u)
	}
	return SourceAccessResult{
		Allowed:         true,
		SenderAgentSlug: u.SenderAgentSlug,
		ProjectSlug:     u.ProjectSlug,
	}, nil
}

func (d *manualPlayTestDeps) drainWakes() []ProactiveWakeEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]ProactiveWakeEvent, len(d.wakes))
	copy(out, d.wakes)
	d.wakes = nil
	return out
}

// dispatchProactiveWake mirrors handler.go's exact wake routing:
// manual Play wakes route strictly to PlayPendingManual and never fall through
// to EvaluateAndSpeak.
func dispatchProactiveWake(ctx context.Context, sched *ProactiveScheduler, wake ProactiveWakeEvent) bool {
	sched.HandleWake(ctx, wake)
	if wake.Kind == "update_changed" && wake.Action == "play" {
		if sched.HasPendingManualPlay() {
			return sched.PlayPendingManual(ctx)
		}
		return false
	}
	if !sched.IsBusy() {
		return sched.EvaluateAndSpeak(ctx)
	}
	return false
}

func seedUpdateWithStatus(t *testing.T, h *parityHarness, status, summary string, createdAt time.Time) *store.VoiceProactiveUpdate {
	t.Helper()
	u, err := h.ps.CreateUpdate(context.Background(), &store.VoiceProactiveUpdate{
		OwnerUserID:          h.ownerID,
		SourceKey:            "message:" + uuid.NewString(),
		SourceMessageID:      uuid.NewString(),
		SourceConversationID: uuid.NewString(),
		ProjectID:            h.projectID,
		SenderAgentID:        h.agentID,
		SenderAgentSlug:      "Build",
		ProjectSlug:          "Atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		Topic:                "topic-" + uuid.NewString()[:8],
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              summary,
		DeliveryStatus:       status,
		AttemptState:         store.VoiceProactiveAttemptNone,
		CreatedAt:            createdAt,
		UpdatedAt:            createdAt,
		ExpiresAt:            createdAt.Add(24 * time.Hour),
	})
	require.NoError(t, err)
	return u
}

func postPlayAction(t *testing.T, httpHandler *ProactiveHTTPHandler, updateID string, expectedRev int64, installationID string) *store.VoiceProactiveUpdate {
	t.Helper()
	payload := map[string]any{
		"action":            "play",
		"expected_revision": expectedRev,
	}
	if installationID != "" {
		payload["installation_id"] = installationID
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/updates/"+updateID+"/action", strings.NewReader(string(raw)))
	req.SetPathValue("id", updateID)
	rec := httptest.NewRecorder()
	httpHandler.HandleUpdateAction(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	var resp postUpdateActionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Update)
	require.Equal(t, expectedRev+1, resp.Update.Revision)
	return resp.Update
}

func inspectManualOutbound(items []voiceproto.OutboundItem) (
	playStarts []voiceproto.PlaybackStartMessage,
	digests int,
	chimes int,
	audioUnavailable int,
	audioFrames int,
) {
	for _, it := range items {
		if it.Frame != nil {
			audioFrames++
		}
		if _, ok := it.Message.(voiceproto.ProactiveDigestMessage); ok {
			digests++
		}
		if m, ok := it.Message.(voiceproto.PlaybackStartMessage); ok {
			switch m.Kind {
			case voiceproto.PlaybackKindCue:
				chimes++
			case voiceproto.PlaybackKindProactiveDigest:
				digests++
			case voiceproto.PlaybackKindProactiveUpdate:
				playStarts = append(playStarts, m)
			}
		}
		if c, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok {
			if c.Final && c.Text == voiceproto.AudioUnavailableText && c.PlaybackID == "" {
				audioUnavailable++
			}
		}
	}
	return playStarts, digests, chimes, audioUnavailable, audioFrames
}

func wireSchedulerWakeCapture(h *parityHarness, captured *[]ProactiveWakeEvent, mu *sync.Mutex) {
	h.sched.publishWake = func(_ context.Context, _ string, evt ProactiveWakeEvent) {
		mu.Lock()
		*captured = append(*captured, evt)
		mu.Unlock()
	}
}

func TestProactiveManualPlay_CardOnlyEligible_SpeaksOnce(t *testing.T) {
	for _, prov := range []string{"gemini", "openai"} {
		t.Run(prov, func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			var schedWakes []ProactiveWakeEvent
			var wakeMu sync.Mutex
			wireSchedulerWakeCapture(h, &schedWakes, &wakeMu)

			// Configure cards_only + announcements off + quiet hours active (all automatic gates blocked).
			prefs, err := h.ps.GetPreferences(ctx, h.ownerID)
			require.NoError(t, err)
			startMin, endMin := 0, 1439
			prefs.DeliveryMode = store.VoiceProactiveDeliveryCardsOnly
			prefs.QuietHoursEnabled = true
			prefs.QuietTimezone = "UTC"
			prefs.QuietStartMinute = &startMin
			prefs.QuietEndMinute = &endMin
			_, err = h.ps.SavePreferences(ctx, prefs, prefs.Revision)
			require.NoError(t, err)

			perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
			require.NoError(t, err)
			perm.AllowAnnouncements = false
			perm.Muted = false
			_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
			require.NoError(t, err)

			u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Synthetic card_only release check", h.clock())
			// Note: intentionally do NOT advance past 1.5s quiet gate — manual Play bypasses it.

			deps := newManualPlayTestDeps(h.ps, h.ownerID)
			httpHandler := NewProactiveHTTPHandler(deps)
			postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)

			wakes := deps.drainWakes()
			require.Len(t, wakes, 1)
			require.Equal(t, "play", wakes[0].Action)
			require.Equal(t, u.ID, wakes[0].UpdateID)
			require.Equal(t, u.Revision+1, wakes[0].Revision)
			require.Equal(t, h.installationID, wakes[0].InstallationID)
			require.NotEmpty(t, wakes[0].PlayToken)

			require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))

			calls, _, tools := h.mock.snapshot()
			require.Equal(t, 1, calls, "expected exactly 1 provider synthesis call")
			require.Equal(t, []int{0}, tools, "synthesis must be strictly tool-free (zero sends)")

			items := h.rec.Session.DrainOutboundOrdered()
			starts, digests, chimes, unavail, frames := inspectManualOutbound(items)
			require.Len(t, starts, 1)
			require.Equal(t, []string{u.ID}, starts[0].MessageIDs)
			require.Equal(t, 0, digests)
			require.Equal(t, 0, chimes, "manual Play must never emit arrival chime")
			require.Equal(t, 0, unavail)
			require.Greater(t, frames, 0)

			// Verify update_changed published on claim.
			wakeMu.Lock()
			require.Len(t, schedWakes, 1, "expected update_changed published on claim")
			require.Equal(t, "update_changed", schedWakes[0].Kind)
			require.Empty(t, schedWakes[0].Action)
			wakeMu.Unlock()

			// Before ack: row is claiming, NOT spoken.
			mid, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusClaiming, mid.DeliveryStatus)
			require.Equal(t, store.VoiceProactiveAttemptStarted, mid.AttemptState)

			// Zero automatic rate-budget rows consumed.
			rateCount, err := h.client.VoiceProactiveRateEvent.Query().Where(voiceproactiverateevent.OwnerUserIDEQ(uuid.MustParse(h.ownerID))).Count(ctx)
			require.NoError(t, err)
			require.Equal(t, 0, rateCount)

			// Completed ack establishes Played (spoken) and publishes update_changed.
			require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
				V:          voiceproto.ProtocolVersion,
				Type:       voiceproto.TypePlaybackAck,
				Epoch:      h.rec.Session.Epoch(),
				PlaybackID: starts[0].PlaybackID,
				Generation: starts[0].Generation,
				Seq:        int64(frames - 1),
				Status:     voiceproto.PlaybackAckCompleted,
			}))
			h.sched.FlushAcks(ctx)

			done, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusSpoken, done.DeliveryStatus)
			require.Equal(t, store.VoiceProactiveAttemptCompleted, done.AttemptState)
			require.Nil(t, done.DismissedAt, "manual Play must never dismiss card")

			wakeMu.Lock()
			require.Len(t, schedWakes, 2, "expected update_changed published on settlement")
			wakeMu.Unlock()

			// Preferences and device permissions were never mutated.
			prefsAfter, err := h.ps.GetPreferences(ctx, h.ownerID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveDeliveryCardsOnly, prefsAfter.DeliveryMode)
			permAfter, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
			require.NoError(t, err)
			require.False(t, permAfter.AllowAnnouncements)

			// Subsequent EvaluateAndSpeak emits zero additional calls.
			h.advance(3 * time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			callsAfter, _, _ := h.mock.snapshot()
			require.Equal(t, 1, callsAfter)
		})
	}
}

func TestProactiveManualPlay_CatchUpEligible_SpeaksTargetNotDigest(t *testing.T) {
	modes := []struct {
		name               string
		deliveryMode       string
		allowAnnouncements bool
	}{
		{"cards_only_announcements_off", store.VoiceProactiveDeliveryCardsOnly, false},
		{"spoken_when_eligible_announcements_on", store.VoiceProactiveDeliverySpoken, true},
	}
	for _, prov := range []string{"gemini", "openai"} {
		for _, tc := range modes {
			t.Run(prov+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				h := newParityHarness(t, prov, false, "")

				prefs, err := h.ps.GetPreferences(ctx, h.ownerID)
				require.NoError(t, err)
				prefs.DeliveryMode = tc.deliveryMode
				_, err = h.ps.SavePreferences(ctx, prefs, prefs.Revision)
				require.NoError(t, err)

				perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
				require.NoError(t, err)
				perm.AllowAnnouncements = tc.allowAnnouncements
				_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
				require.NoError(t, err)

				older := h.clock().Add(-5 * time.Minute)
				u1 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCatchUp, "First catch_up item", older)
				u2 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCatchUp, "Second catch_up item", older.Add(time.Second))

				h.advance(2 * time.Second)
				deps := newManualPlayTestDeps(h.ps, h.ownerID)
				httpHandler := NewProactiveHTTPHandler(deps)
				postPlayAction(t, httpHandler, u2.ID, u2.Revision, h.installationID)

				wakes := deps.drainWakes()
				require.Len(t, wakes, 1)
				require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))

				items := h.rec.Session.DrainOutboundOrdered()
				starts, digests, chimes, unavail, frames := inspectManualOutbound(items)
				require.Equal(t, 0, digests, "manual Play on catch_up must never be hijacked into digest")
				require.Equal(t, 0, chimes)
				require.Equal(t, 0, unavail)
				require.Len(t, starts, 1)
				require.Equal(t, []string{u2.ID}, starts[0].MessageIDs)
				require.Greater(t, frames, 0)

				// Complete ack -> u2 becomes spoken, u1 remains catch_up.
				require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
					V:          voiceproto.ProtocolVersion,
					Type:       voiceproto.TypePlaybackAck,
					Epoch:      h.rec.Session.Epoch(),
					PlaybackID: starts[0].PlaybackID,
					Generation: starts[0].Generation,
					Seq:        int64(frames - 1),
					Status:     voiceproto.PlaybackAckCompleted,
				}))
				h.sched.FlushAcks(ctx)

				got1, err := h.ps.GetUpdate(ctx, h.ownerID, u1.ID)
				require.NoError(t, err)
				require.Equal(t, store.VoiceProactiveStatusCatchUp, got1.DeliveryStatus)
				got2, err := h.ps.GetUpdate(ctx, h.ownerID, u2.ID)
				require.NoError(t, err)
				require.Equal(t, store.VoiceProactiveStatusSpoken, got2.DeliveryStatus)
				require.Nil(t, got2.DismissedAt)

				// Zero rate-budget rows consumed.
				rateCount, err := h.client.VoiceProactiveRateEvent.Query().Count(ctx)
				require.NoError(t, err)
				require.Equal(t, 0, rateCount)
			})
		}
	}
}

func TestProactiveManualPlay_TwoDevices_StrictInstallationBinding(t *testing.T) {
	ctx := context.Background()
	hA := newParityHarness(t, "gemini", false, "")
	u := seedUpdateWithStatus(t, hA, store.VoiceProactiveStatusCardOnly, "Target device A only", hA.clock())

	// Build a second session B for the same user on installation B.
	instB := "vi_phone_B"
	devB := "vd_tab_B"
	_, err := hA.ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
		OwnerUserID:        hA.ownerID,
		InstallationID:     instB,
		DeviceLabel:        "Phone B",
		AllowAnnouncements: true,
		Muted:              false,
	}, 0)
	require.NoError(t, err)
	mockB := newGeminiParityMock(t, false, "")
	sessB := voiceproto.NewSession(mockB.provider, nil, voiceproto.SessionConfig{
		SessionID: "vs_device_B",
		UserID:    hA.ownerID,
		Clock:     hA.clock,
	})
	sessB.SetExtSubprotocol(true)
	sessB.SetProactiveAllowed(true)
	_, err = sessB.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		Capabilities:   []string{voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive},
		DeviceID:       devB,
		InstallationID: instB,
		Visible:        true,
		AudioReady:     true,
		ClaimPlayback:  false,
	})
	require.NoError(t, err)
	_ = sessB.DrainOutboundOrdered()
	recB := &SessionRecord{SessionID: "vs_device_B", Session: sessB}
	recB.SetAuthSnapshot(AuthSnapshot{UserID: hA.ownerID})
	schedB := NewProactiveScheduler(ProactiveSchedulerConfig{
		Store:          hA.ps,
		LeaseCtrl:      hA.leaseCtrl, // even if leaseCtrl were shared, installation_id mismatch must block
		SessionRec:     recB,
		UserID:         hA.ownerID,
		InstallationID: instB,
		Enabled:        func() bool { return true },
		Clock:          hA.clock,
	})

	deps := newManualPlayTestDeps(hA.ps, hA.ownerID)
	httpHandler := NewProactiveHTTPHandler(deps)
	postPlayAction(t, httpHandler, u.ID, u.Revision, hA.installationID)
	wakes := deps.drainWakes()
	require.Len(t, wakes, 1)

	// Fan out the same wake to B first, then A.
	require.False(t, dispatchProactiveWake(ctx, schedB, wakes[0]), "device B must ignore wake targeted to device A")
	callsB, _, _ := mockB.snapshot()
	require.Equal(t, 0, callsB, "device B must never synthesize audio for device A's click")
	require.Empty(t, sessB.DrainOutboundOrdered())

	require.True(t, dispatchProactiveWake(ctx, hA.sched, wakes[0]), "device A must play its own targeted wake")
	callsA, _, _ := hA.mock.snapshot()
	require.Equal(t, 1, callsA)
}

func TestProactiveManualPlay_MissingInstallationID_NoWildcardNoInterruptNoAutoSpeech(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")

	// Seed an eligible pending update (for automatic speech) and a card_only update.
	uAuto := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusPending, "Unrelated pending automatic item", h.clock())
	uCard := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Untargeted manual click item", h.clock())
	h.advance(2 * time.Second)

	// 1. Untargeted click (missing installation_id) must NOT play uCard AND must
	// NOT trigger unrelated automatic speech for uAuto!
	deps := newManualPlayTestDeps(h.ps, h.ownerID)
	httpHandler := NewProactiveHTTPHandler(deps)
	postPlayAction(t, httpHandler, uCard.ID, uCard.Revision, "")
	wakes := deps.drainWakes()
	require.Len(t, wakes, 1)
	require.Empty(t, wakes[0].InstallationID)

	require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
	calls, _, _ := h.mock.snapshot()
	require.Equal(t, 0, calls, "rejected manual wake must not speak target or trigger unrelated automatic speech")
	require.Empty(t, h.rec.Session.DrainOutboundOrdered())

	// 2. Now start playing uAuto, then send an untargeted manual wake AND a
	// wrong-installation manual wake: neither may interrupt uAuto!
	require.True(t, h.sched.EvaluateAndSpeak(ctx))
	_ = h.rec.Session.DrainOutboundOrdered()
	require.True(t, h.sched.IsBusy())

	// Untargeted wake while uAuto is playing.
	uCard2 := postPlayAction(t, httpHandler, uCard.ID, uCard.Revision+1, "")
	for _, w := range deps.drainWakes() {
		require.False(t, dispatchProactiveWake(ctx, h.sched, w))
	}
	// Wrong-installation wake while uAuto is playing.
	postPlayAction(t, httpHandler, uCard2.ID, uCard2.Revision, "vi_other_tab")
	for _, w := range deps.drainWakes() {
		require.False(t, dispatchProactiveWake(ctx, h.sched, w))
	}

	// Active stream uAuto must still be playing (zero session.cancel emitted).
	for _, it := range h.rec.Session.DrainOutboundOrdered() {
		if _, ok := it.Message.(voiceproto.SessionCancelMessage); ok {
			t.Fatalf("rejected manual wake must never interrupt an active stream")
		}
	}
	gotAuto, err := h.ps.GetUpdate(ctx, h.ownerID, uAuto.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusClaiming, gotAuto.DeliveryStatus)

	// 3. Session with empty installation_id also rejects targeted wakes (no wildcard).
	hEmpty := newParityHarness(t, "gemini", false, "")
	hEmpty.sched.installationID = ""
	uEmpty := seedUpdateWithStatus(t, hEmpty, store.VoiceProactiveStatusCardOnly, "Session missing installation_id", hEmpty.clock())
	depsEmpty := newManualPlayTestDeps(hEmpty.ps, hEmpty.ownerID)
	httpEmpty := NewProactiveHTTPHandler(depsEmpty)
	postPlayAction(t, httpEmpty, uEmpty.ID, uEmpty.Revision, "vi_laptop_1")
	for _, w := range depsEmpty.drainWakes() {
		require.False(t, dispatchProactiveWake(ctx, hEmpty.sched, w))
	}
	callsEmpty, _, _ := hEmpty.mock.snapshot()
	require.Equal(t, 0, callsEmpty)
}

func TestProactiveManualPlay_DuplicateWake_InFlightAndAfterSettlement_AndFreshReplay(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Replayable card_only item", h.clock())

	deps := newManualPlayTestDeps(h.ps, h.ownerID)
	httpHandler := NewProactiveHTTPHandler(deps)
	postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)
	wakes := deps.drainWakes()
	require.Len(t, wakes, 1)
	firstWake := wakes[0]

	// First delivery succeeds.
	require.True(t, dispatchProactiveWake(ctx, h.sched, firstWake))
	items := h.rec.Session.DrainOutboundOrdered()
	starts, _, _, _, frames1 := inspectManualOutbound(items)
	require.Len(t, starts, 1)

	// Duplicate wake while in-flight is ignored without interrupting!
	require.False(t, dispatchProactiveWake(ctx, h.sched, firstWake))
	for _, it := range h.rec.Session.DrainOutboundOrdered() {
		if _, ok := it.Message.(voiceproto.SessionCancelMessage); ok {
			t.Fatalf("duplicate wake in-flight must not interrupt active playback")
		}
	}

	// Settle via completed ack.
	require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypePlaybackAck,
		Epoch:      h.rec.Session.Epoch(),
		PlaybackID: starts[0].PlaybackID,
		Generation: starts[0].Generation,
		Seq:        int64(frames1 - 1),
		Status:     voiceproto.PlaybackAckCompleted,
	}))
	h.sched.FlushAcks(ctx)

	// Duplicate wake AFTER settlement must NOT replay (even if redelivered).
	require.False(t, dispatchProactiveWake(ctx, h.sched, firstWake))
	callsAfterDup, _, _ := h.mock.snapshot()
	require.Equal(t, 1, callsAfterDup, "duplicate wake after settlement must not replay")

	// Fresh explicit replay (new click, new revision, new PlayToken) DOES play once!
	settled, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusSpoken, settled.DeliveryStatus)
	postPlayAction(t, httpHandler, u.ID, settled.Revision, h.installationID)
	replayWakes := deps.drainWakes()
	require.Len(t, replayWakes, 1)
	require.NotEqual(t, firstWake.PlayToken, replayWakes[0].PlayToken)

	require.True(t, dispatchProactiveWake(ctx, h.sched, replayWakes[0]))
	callsAfterReplay, _, _ := h.mock.snapshot()
	require.Equal(t, 2, callsAfterReplay, "fresh explicit replay must synthesize and play once")
	replayStarts, _, _, _, replayFrames := inspectManualOutbound(h.rec.Session.DrainOutboundOrdered())
	require.Len(t, replayStarts, 1)
	require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypePlaybackAck,
		Epoch:      h.rec.Session.Epoch(),
		PlaybackID: replayStarts[0].PlaybackID,
		Generation: replayStarts[0].Generation,
		Seq:        int64(replayFrames - 1),
		Status:     voiceproto.PlaybackAckCompleted,
	}))
	h.sched.FlushAcks(ctx)
	finalRow, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusSpoken, finalRow.DeliveryStatus)
}

func TestProactiveManualPlay_ChangedRevision_RejectedWithoutSpeakingStaleContent(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Original summary", h.clock())

	deps := newManualPlayTestDeps(h.ps, h.ownerID)
	httpHandler := NewProactiveHTTPHandler(deps)
	afterClick := postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)
	wakes := deps.drainWakes()
	require.Len(t, wakes, 1)

	// Mutate the card after click (bumping revision) before the wake is processed.
	afterClick.Summary = "Changed summary after click"
	_, err := h.ps.UpdateItemCAS(ctx, afterClick, afterClick.Revision)
	require.NoError(t, err)

	require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
	calls, _, _ := h.mock.snapshot()
	require.Equal(t, 0, calls, "stale revision must be rejected before synthesis")
	require.Empty(t, h.rec.Session.DrainOutboundOrdered())
}

func TestProactiveManualPlay_SourceMuteAllowedWithoutUnmuting_DeviceMuteBlocks(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")

	// Mute the sender agent in preferences.
	prefs, err := h.ps.MuteAgentSource(ctx, h.ownerID, h.agentID)
	require.NoError(t, err)
	require.Contains(t, prefs.MutedAgentIDs, h.agentID)
	prefsRevBefore := prefs.Revision

	u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Existing authorized card from muted agent", h.clock())

	deps := newManualPlayTestDeps(h.ps, h.ownerID)
	httpHandler := NewProactiveHTTPHandler(deps)

	// 1. Device muted -> blocks cleanly with zero Audio unavailable.
	perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
	require.NoError(t, err)
	perm.Muted = true
	perm, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
	require.NoError(t, err)

	uAfterMutedClick := postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)
	for _, w := range deps.drainWakes() {
		require.False(t, dispatchProactiveWake(ctx, h.sched, w))
	}
	callsMuted, _, _ := h.mock.snapshot()
	require.Equal(t, 0, callsMuted, "device.muted must block manual Play")
	_, _, _, unavailMuted, framesMuted := inspectManualOutbound(h.rec.Session.DrainOutboundOrdered())
	require.Equal(t, 0, unavailMuted, "device.muted is deliberate mute, not Audio unavailable")
	require.Equal(t, 0, framesMuted)
	permCheck, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
	require.NoError(t, err)
	require.True(t, permCheck.Muted, "device.muted must remain true")

	// 2. Unmute device -> muted agent's existing authorized card plays once
	// WITHOUT unmuting the agent (zero preference writes).
	perm.Muted = false
	_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
	require.NoError(t, err)

	postPlayAction(t, httpHandler, u.ID, uAfterMutedClick.Revision, h.installationID)
	wakes := deps.drainWakes()
	require.Len(t, wakes, 1)
	require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))

	callsUnmuted, _, _ := h.mock.snapshot()
	require.Equal(t, 1, callsUnmuted, "muted agent's existing card must play once on explicit Play")

	prefsAfter, err := h.ps.GetPreferences(ctx, h.ownerID)
	require.NoError(t, err)
	require.Equal(t, prefsRevBefore, prefsAfter.Revision, "manual Play must not write preferences")
	require.Contains(t, prefsAfter.MutedAgentIDs, h.agentID, "agent must remain muted for future automatic speech")
}

type staticTextOnlyRenderer struct {
	spoken string
	calls  int
}

func (r *staticTextOnlyRenderer) Render(_ context.Context, _ string, _ replyrender.Request) replyrender.Result {
	r.calls++
	return replyrender.Result{
		Outcome:   replyrender.OutcomeSummarized,
		IsSummary: true,
		Spoken:    r.spoken,
	}
}

func TestProactiveManualPlay_FailureAndAckSemantics_SelectedSpeechOnly(t *testing.T) {
	failureCases := []struct {
		name          string
		failSynth     bool
		badTranscript string
		wantOutcome   ProactiveSpeechOutcomeReason
	}{
		{"synth_failed", true, "", ProactiveSpeechOutcomeSynthFailed},
		{"verify_rejected", false, "completely unrelated hallucinated words", ProactiveSpeechOutcomeVerifyRejected},
	}

	for _, prov := range []string{"gemini", "openai"} {
		for _, tc := range failureCases {
			t.Run(prov+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				h := newParityHarness(t, prov, tc.failSynth, tc.badTranscript)
				h.sched.metrics = NewProactiveMetrics()

				// Attach a text-only summarizer that succeeds — verify it NEVER
				// speaks on its own when the selected speech provider fails (#13056).
				renderer := &staticTextOnlyRenderer{spoken: "Summarized by text-only renderer."}
				h.sched.replyRenderer = renderer
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "Build",
					ProjectSlug:        "Atlas",
					FullBodyAuthorized: true,
					SourceMessageBody:  "Full authorized body for text-only summarizer.",
				}

				u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCatchUp, "Synthetic failure test item", h.clock().Add(-5*time.Minute))
				deps := newManualPlayTestDeps(h.ps, h.ownerID)
				httpHandler := NewProactiveHTTPHandler(deps)
				postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)
				wakes := deps.drainWakes()
				require.Len(t, wakes, 1)

				require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))

				items := h.rec.Session.DrainOutboundOrdered()
				starts, digests, chimes, unavail, frames := inspectManualOutbound(items)
				require.Empty(t, starts, "failed speech must emit zero playback.start frames")
				require.Equal(t, 0, digests)
				require.Equal(t, 0, chimes)
				require.Equal(t, 0, frames, "failed speech must emit zero audio frames")
				require.Equal(t, 1, unavail, "eligible speech failure must emit display-only Audio unavailable. exactly once")

				// Card status preserved (still catch_up, never mutated to spoken or card_only).
				got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
				require.NoError(t, err)
				require.Equal(t, store.VoiceProactiveStatusCatchUp, got.DeliveryStatus)
				require.Equal(t, store.VoiceProactiveAttemptNone, got.AttemptState)
				require.Nil(t, got.DismissedAt)

				// Metric records the single visible reason.
				snap := h.sched.Metrics().Snapshot()
				require.Equal(t, int64(1), snap.SpeechOutcomes[tc.wantOutcome])
			})
		}
	}

	t.Run("interrupted_ack_does_not_establish_played", func(t *testing.T) {
		ctx := context.Background()
		h := newParityHarness(t, "gemini", false, "")
		var schedWakes []ProactiveWakeEvent
		var wakeMu sync.Mutex
		wireSchedulerWakeCapture(h, &schedWakes, &wakeMu)

		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Interrupted manual play item", h.clock())
		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)

		wakes := deps.drainWakes()
		require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		starts, _, _, _, _ := inspectManualOutbound(h.rec.Session.DrainOutboundOrdered())
		require.Len(t, starts, 1)

		// Interrupted ack must NOT establish spoken/Played.
		require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypePlaybackAck,
			Epoch:      h.rec.Session.Epoch(),
			PlaybackID: starts[0].PlaybackID,
			Generation: starts[0].Generation,
			Status:     voiceproto.PlaybackAckInterrupted,
		}))
		h.sched.FlushAcks(ctx)

		got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusInterrupted, got.DeliveryStatus)
		require.Equal(t, store.VoiceProactiveAttemptInterrupted, got.AttemptState)
		require.Nil(t, got.DismissedAt)

		wakeMu.Lock()
		require.Len(t, schedWakes, 2, "expected update_changed on claim and interrupted settlement")
		wakeMu.Unlock()
	})
}

func TestProactiveManualPlay_AccessRevoked_Sensitive_AndForegroundBusy(t *testing.T) {
	t.Run("access_revoked_fails_closed_no_audio_unavailable", func(t *testing.T) {
		ctx := context.Background()
		h := newParityHarness(t, "gemini", false, "")
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Revoked item", h.clock())

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)
		wakes := deps.drainWakes()

		// Revoke access before scheduler runs.
		h.mu.Lock()
		h.accessResult = SourceAccessResult{Allowed: false}
		h.mu.Unlock()

		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls)
		_, _, _, unavail, frames := inspectManualOutbound(h.rec.Session.DrainOutboundOrdered())
		require.Equal(t, 0, unavail)
		require.Equal(t, 0, frames)
	})

	t.Run("sensitive_speaks_generic_notice_only", func(t *testing.T) {
		ctx := context.Background()
		h := newParityHarness(t, "gemini", false, "")
		secretSummary := "TOP_SECRET_CREDENTIAL_STRING"
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, secretSummary, h.clock())
		h.mu.Lock()
		h.accessResult = SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Build",
			ProjectSlug:     "Atlas",
			Sensitive:       true,
		}
		h.mu.Unlock()

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)
		wakes := deps.drainWakes()

		require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		_, prompts, tools := h.mock.snapshot()
		require.Len(t, prompts, 1)
		require.NotContains(t, prompts[0], secretSummary, "sensitive summary must never be sent to TTS")
		require.Equal(t, []int{0}, tools)
	})

	t.Run("foreground_busy_rejected_and_does_not_replay_later", func(t *testing.T) {
		ctx := context.Background()
		h := newParityHarness(t, "gemini", false, "")
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Busy foreground item", h.clock())

		// Put session into active talking/hesitation foreground state.
		hesTrue := true
		require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
			V:              voiceproto.ProtocolVersion,
			Type:           voiceproto.TypeActivityUpdate,
			Epoch:          h.rec.Session.Epoch(),
			Presence:       voiceproto.PresenceActive,
			UserHesitating: &hesTrue,
		}))

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, h.installationID)
		wakes := deps.drainWakes()

		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls)

		// Clear foreground — previously rejected manual Play must NOT replay later!
		hesFalse := false
		require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
			V:              voiceproto.ProtocolVersion,
			Type:           voiceproto.TypeActivityUpdate,
			Epoch:          h.rec.Session.Epoch(),
			Presence:       voiceproto.PresenceActive,
			UserHesitating: &hesFalse,
		}))
		h.advance(3 * time.Second)
		require.False(t, h.sched.HasPendingManualPlay())
		require.False(t, h.sched.PlayPendingManual(ctx))
		callsLater, _, _ := h.mock.snapshot()
		require.Equal(t, 0, callsLater, fmt.Sprintf("expected 0 calls after foreground cleared, got %d", callsLater))
	})
}
