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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newStaleBusyTestSession(t *testing.T, clock func() time.Time) *Session {
	t.Helper()
	ctx := context.Background()
	sess := NewSession(nil, nil, SessionConfig{
		SessionID: "vs_stale_busy_test",
		UserID:    "user-1",
		Clock:     clock,
	})
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)
	_, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive, CapabilityAppReadinessV1},
		Visible:      true,
		AudioReady:   true,
	})
	require.NoError(t, err)
	_ = sess.DrainOutboundOrdered()
	return sess
}

func boolPtr(v bool) *bool { return &v }

func TestStaleBusy_MicOffAndAwayClearHesitatingAndTalking(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	t.Run("mic_off with omitted user_hesitating clears stale hesitation and talking", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))
		fg := sess.ProactiveForegroundSnapshot()
		require.True(t, fg.UserHesitating)
		require.Equal(t, PresenceTalking, fg.Presence)
		require.True(t, fg.NonProactiveForegroundBusy)

		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:        ProtocolVersion,
			Type:     TypeActivityUpdate,
			Epoch:    sess.Epoch(),
			Presence: PresenceActive,
			MicState: MicStateOff,
		}))
		fg = sess.ProactiveForegroundSnapshot()
		require.False(t, fg.UserHesitating, "mic_off with omitted user_hesitating must clear stale hesitation")
		require.Equal(t, PresenceActive, fg.Presence)
		require.False(t, fg.ForegroundBusy)
		require.False(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("contradictory mic_off with user_hesitating true clears stale hesitation and talking", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))

		// Contradictory PresenceActive + MicStateOff + UserHesitating=true.
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceActive,
			MicState:       MicStateOff,
			UserHesitating: boolPtr(true),
		}))
		fg := sess.ProactiveForegroundSnapshot()
		require.False(t, fg.UserHesitating, "contradictory mic_off + user_hesitating:true must clear hesitation")
		require.Equal(t, PresenceActive, fg.Presence)
		require.False(t, fg.ForegroundBusy)
		require.False(t, fg.NonProactiveForegroundBusy)

		// Contradictory PresenceTalking + MicStateOff + UserHesitating=true with no active input.
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateOff,
			UserHesitating: boolPtr(true),
		}))
		fg = sess.ProactiveForegroundSnapshot()
		require.False(t, fg.UserHesitating)
		require.Equal(t, PresenceActive, fg.Presence, "contradictory talking + mic_off with no activeInput must clear talking")
		require.False(t, fg.ForegroundBusy)
		require.False(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("presence away clears hesitation even when omitted or contradictory true", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			hes  *bool
		}{
			{name: "omitted", hes: nil},
			{name: "contradictory_true", hes: boolPtr(true)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sess := newStaleBusyTestSession(t, clock)
				require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V:              ProtocolVersion,
					Type:           TypeActivityUpdate,
					Epoch:          sess.Epoch(),
					Presence:       PresenceTalking,
					MicState:       MicStateSending,
					UserHesitating: boolPtr(true),
				}))

				require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V:              ProtocolVersion,
					Type:           TypeActivityUpdate,
					Epoch:          sess.Epoch(),
					Presence:       PresenceAway,
					UserHesitating: tc.hes,
				}))
				fg := sess.ProactiveForegroundSnapshot()
				require.Equal(t, PresenceAway, fg.Presence)
				require.False(t, fg.UserHesitating, "PresenceAway must clear userHesitating")
				require.False(t, fg.ForegroundBusy)
				require.False(t, fg.NonProactiveForegroundBusy)

				// Returning active with omitted user_hesitating stays clear.
				require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V:        ProtocolVersion,
					Type:     TypeActivityUpdate,
					Epoch:    sess.Epoch(),
					Presence: PresenceActive,
					MicState: MicStateOff,
				}))
				fg = sess.ProactiveForegroundSnapshot()
				require.Equal(t, PresenceActive, fg.Presence)
				require.False(t, fg.UserHesitating)
				require.False(t, fg.ForegroundBusy)
				require.False(t, fg.NonProactiveForegroundBusy)
			})
		}
	})

	t.Run("app.readiness mic_off clears stale hesitation and talking when no activeInput", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))

		require.NoError(t, sess.HandleAppReadiness(AppReadinessMessage{
			V:          ProtocolVersion,
			Type:       TypeAppReadiness,
			Epoch:      sess.Epoch(),
			Visible:    boolPtr(true),
			AudioReady: boolPtr(true),
			MicState:   MicStateOff,
		}))
		fg := sess.ProactiveForegroundSnapshot()
		require.Equal(t, PresenceActive, fg.Presence)
		require.False(t, fg.UserHesitating)
		require.False(t, fg.ForegroundBusy)
		require.False(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("background with mic_off clears stale hesitation and talking", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))

		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceBackground,
			MicState:       MicStateOff,
			UserHesitating: boolPtr(true),
		}))
		fg := sess.ProactiveForegroundSnapshot()
		require.Equal(t, PresenceBackground, fg.Presence)
		require.False(t, fg.UserHesitating)
		require.False(t, fg.ForegroundBusy)
		require.False(t, fg.NonProactiveForegroundBusy)
	})
}

func TestStaleBusy_AdmitCommitClearsHesitatingAndReconnectResetsFlags(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	t.Run("AdmitCommit discard clears userHesitating and talking", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleInputStart(InputStartMessage{
			V:           ProtocolVersion,
			Type:        TypeInputStart,
			Epoch:       sess.Epoch(),
			UtteranceID: "utt-discard-1",
			StreamID:    1,
			Trigger:     TriggerToggle,
			Audio:       DefaultAudioFormat(),
		}, "req-1", ""))
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))

		res, err := sess.AdmitCommit(ctx, InputEndMessage{
			V:           ProtocolVersion,
			Type:        TypeInputEnd,
			Epoch:       sess.Epoch(),
			UtteranceID: "utt-discard-1",
			StreamID:    1,
			Disposition: InputDispositionDiscard,
			Reason:      InputEndCancel,
		})
		require.NoError(t, err)
		require.Equal(t, AdmitDiscarded, res.Outcome)

		fg := sess.ProactiveForegroundSnapshot()
		require.False(t, fg.UserHesitating, "AdmitCommit must clear userHesitating")
		require.Equal(t, PresenceActive, fg.Presence)
		require.False(t, fg.ForegroundBusy)
		require.False(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("AdmitCommit commit clears userHesitating while queued turn keeps foreground busy", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleInputStart(InputStartMessage{
			V:           ProtocolVersion,
			Type:        TypeInputStart,
			Epoch:       sess.Epoch(),
			UtteranceID: "utt-commit-1",
			StreamID:    1,
			Trigger:     TriggerToggle,
			Audio:       DefaultAudioFormat(),
		}, "req-2", "hello"))
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))

		res, err := sess.AdmitCommit(ctx, InputEndMessage{
			V:           ProtocolVersion,
			Type:        TypeInputEnd,
			Epoch:       sess.Epoch(),
			UtteranceID: "utt-commit-1",
			StreamID:    1,
			Disposition: InputDispositionCommit,
			Reason:      InputEndEOF,
		})
		require.NoError(t, err)
		require.Equal(t, AdmitAdmitted, res.Outcome)

		fg := sess.ProactiveForegroundSnapshot()
		require.False(t, fg.UserHesitating, "AdmitCommit must clear userHesitating immediately")
		require.Equal(t, PresenceActive, fg.Presence)
		require.True(t, fg.ForegroundBusy, "queued committed turn must keep foreground busy")
		require.True(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("reconnect HandleHello resets stale hesitation and talking", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))
		sess.Disconnect()

		_, err := sess.HandleHello(ctx, SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: []string{CapabilityProactive, CapabilityAppReadinessV1},
			Visible:      true,
			AudioReady:   true,
		})
		require.NoError(t, err)

		fg := sess.ProactiveForegroundSnapshot()
		require.False(t, fg.UserHesitating)
		require.Equal(t, PresenceActive, fg.Presence)
		require.False(t, fg.ForegroundBusy)
		require.False(t, fg.NonProactiveForegroundBusy)
	})
}

func TestStaleBusy_DraftExpiryAuthoritativeBoundaryNoMutation(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	sess := newStaleBusyTestSession(t, clock)

	expiresAt := now.Add(DefaultDraftTTL)
	sess.mu.Lock()
	sess.drafts = newDraftStore(now)
	draft := &DraftRecord{
		ID:        "draft-1",
		State:     DraftStateDraft,
		ExpiresAt: expiresAt,
		Body:      "Send the status report",
		Token:     "tok-1",
	}
	sess.drafts.drafts[draft.ID] = draft
	sess.drafts.activeID = draft.ID
	sess.mu.Unlock()

	// Before expiry: live draft blocks foreground busy.
	now = expiresAt.Add(-time.Nanosecond)
	fg := sess.ProactiveForegroundSnapshot()
	require.True(t, fg.ForegroundBusy, "unexpired draft must keep ForegroundBusy true")
	require.True(t, fg.NonProactiveForegroundBusy, "unexpired draft must keep NonProactiveForegroundBusy true")

	// Exact equality boundary (now == ExpiresAt): treated as expired (not busy).
	now = expiresAt
	fg = sess.ProactiveForegroundSnapshot()
	require.False(t, fg.ForegroundBusy, "draft at exact now == ExpiresAt must not block ForegroundBusy")
	require.False(t, fg.NonProactiveForegroundBusy, "draft at exact now == ExpiresAt must not block NonProactiveForegroundBusy")

	// After expiry (now > ExpiresAt): treated as expired (not busy).
	now = expiresAt.Add(time.Second)
	fg = sess.ProactiveForegroundSnapshot()
	require.False(t, fg.ForegroundBusy)
	require.False(t, fg.NonProactiveForegroundBusy)

	// Zero auto-cancel and zero auto-send: busy checks must not mutate the draft or emit frames.
	sess.mu.Lock()
	require.Equal(t, DraftStateDraft, draft.State, "busy check must not auto-cancel or mutate draft state")
	require.Equal(t, draft.ID, sess.drafts.activeID, "busy check must not clear activeID")
	require.Equal(t, "tok-1", draft.Token)
	sess.mu.Unlock()
	require.Empty(t, sess.DrainOutboundOrdered(), "busy check must emit zero outbound frames (no auto-cancel/auto-send)")
}

func TestStaleBusy_PositiveControlsPreserveLiveWork(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	t.Run("live activeInput protects talking and hesitation against mic_off readiness", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleInputStart(InputStartMessage{
			V:           ProtocolVersion,
			Type:        TypeInputStart,
			Epoch:       sess.Epoch(),
			UtteranceID: "utt-live-1",
			StreamID:    1,
			Trigger:     TriggerToggle,
			Audio:       DefaultAudioFormat(),
		}, "req-live", ""))
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceTalking,
			MicState:       MicStateSending,
			UserHesitating: boolPtr(true),
		}))

		// Even a stray mic_off activity/readiness update must not clear live capture state.
		require.NoError(t, sess.HandleAppReadiness(AppReadinessMessage{
			V:          ProtocolVersion,
			Type:       TypeAppReadiness,
			Epoch:      sess.Epoch(),
			Visible:    boolPtr(true),
			AudioReady: boolPtr(true),
			MicState:   MicStateOff,
		}))
		fg := sess.ProactiveForegroundSnapshot()
		require.True(t, fg.UserHesitating)
		require.Equal(t, PresenceTalking, fg.Presence)
		require.True(t, fg.ForegroundBusy)
		require.True(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("genuine hesitation during active listening keeps foreground busy", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:              ProtocolVersion,
			Type:           TypeActivityUpdate,
			Epoch:          sess.Epoch(),
			Presence:       PresenceActive,
			MicState:       MicStateOnDevice,
			UserHesitating: boolPtr(true),
		}))
		fg := sess.ProactiveForegroundSnapshot()
		require.True(t, fg.UserHesitating)
		require.True(t, fg.ForegroundBusy)
		require.True(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("active talking without mic_off keeps foreground busy", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		require.NoError(t, sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V:        ProtocolVersion,
			Type:     TypeActivityUpdate,
			Epoch:    sess.Epoch(),
			Presence: PresenceTalking,
		}))
		fg := sess.ProactiveForegroundSnapshot()
		require.Equal(t, PresenceTalking, fg.Presence)
		require.True(t, fg.ForegroundBusy)
		require.True(t, fg.NonProactiveForegroundBusy)
	})

	t.Run("in-flight turn and active non-proactive playback keep foreground busy", func(t *testing.T) {
		sess := newStaleBusyTestSession(t, clock)
		sess.mu.Lock()
		sess.inFlightTurnID = 42
		sess.mu.Unlock()
		fg := sess.ProactiveForegroundSnapshot()
		require.True(t, fg.ForegroundBusy)
		require.True(t, fg.NonProactiveForegroundBusy)

		sess.mu.Lock()
		sess.inFlightTurnID = 0
		sess.activePlayback = &activePlaybackState{
			PlaybackID: "pb-reply-1",
			Kind:       PlaybackKindReply,
		}
		sess.mu.Unlock()
		fg = sess.ProactiveForegroundSnapshot()
		require.True(t, fg.ForegroundBusy)
		require.True(t, fg.NonProactiveForegroundBusy)
	})
}
