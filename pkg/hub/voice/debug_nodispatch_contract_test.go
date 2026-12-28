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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// Offline synthetic contract tests for the ratified ptone/scion#12597 D1(b)
// status-only no-dispatch recording target and D2 store-level zero-event
// exclusions.
//
// NOTE: Production no-dispatch paths currently emit 0 debug events (pinned
// explicitly in pkg/voiceproto/debug_nodispatch_contract_test.go). These store
// tests exercise the TARGET D1(b) status-only fixture shape and D2 capture
// lifecycle exclusions against DebugCaptureStore without modifying production
// behavior or expanding capture defaults.

// d1bStatusOnlyNoDispatchEvent builds a synthetic target D1(b) status-only
// TurnCaptureEvent for an authorized ordinary no-plan turn at session.go:2315.
// All four text fields (input, translation, intended speech, provider
// transcript) are strictly absent (Text == nil).
func d1bStatusOnlyNoDispatchEvent(
	captureGen uint64,
	playbackID string,
	intendedSource voiceproto.IntendedSpeechSource,
	intendedReason string,
	providerStatus voiceproto.TaggedStatus,
	providerReason string,
	verify voiceproto.VerifyOutcome,
	speechPlayback voiceproto.PlaybackOutcome,
) voiceproto.TurnCaptureEvent {
	return voiceproto.TurnCaptureEvent{
		EntryKind:              voiceproto.DebugEntryOrdinaryTurn,
		TurnGroupKey:           "nodispatch_turn_1",
		AttemptSeq:             1,
		PlaybackID:             playbackID,
		CaptureGen:             captureGen,
		UserInputTranscription: voiceproto.DefaultUserInputTranscriptionV1(),
		Translation:            voiceproto.DefaultTranslationUnavailable(),
		IntendedSpeech: voiceproto.IntendedSpeechField{
			TaggedText: voiceproto.NewTaggedTextSkipped(intendedReason),
			Source:     intendedSource,
		},
		ProviderOutputTranscript: voiceproto.ProviderOutputTranscriptField{
			TaggedText: voiceproto.TaggedText{
				Status: providerStatus,
				Reason: providerReason,
				Text:   nil,
			},
			VerifyOutcome:     verify,
			InvariantOverride: voiceproto.InvariantOverrideNone,
			ProviderFamily:    "openai",
		},
		BrowserPlaybackStatus: voiceproto.PlaybackStatus{
			CuePlayback:         voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusSkipped, Reason: voiceproto.DebugReasonNoCueEmitted},
			SpeechPlayback:      speechPlayback,
			PlaybackAckReceived: false,
		},
	}
}

// Target D1(b) status-only contract on synthetic fixtures through
// DebugCaptureStore: all four text fields are absent, the four failure modes
// are pairwise distinct via closed status/reason/verify codes, raw errors and
// "Audio unavailable." never appear, and failures receive zero playback credit
// or ack.
func TestDebugNoDispatch_D1bStatusOnlyFixtureContract(t *testing.T) {
	type failureCase struct {
		name           string
		providerStatus voiceproto.TaggedStatus
		providerReason string
		verify         voiceproto.VerifyOutcome
		speechPlayback voiceproto.PlaybackOutcome
	}
	cases := []failureCase{
		{
			name:           "synthesis_failure",
			providerStatus: voiceproto.TaggedStatusUnavailable,
			providerReason: voiceproto.DebugReasonSynthesisFailed,
			verify:         voiceproto.VerifyOutcomeSkipped,
			speechPlayback: voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusFailed, Reason: voiceproto.DebugReasonSynthesisFailed},
		},
		{
			name:           "no_transcript",
			providerStatus: voiceproto.TaggedStatusUnavailable,
			providerReason: voiceproto.DebugReasonProviderUnsupported,
			verify:         voiceproto.VerifyOutcomeUnavailable,
			speechPlayback: voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusFailed, Reason: voiceproto.DebugReasonVerifyRejected},
		},
		{
			name:           "empty_transcript",
			providerStatus: voiceproto.TaggedStatusEmpty,
			providerReason: voiceproto.DebugReasonProviderEmpty,
			verify:         voiceproto.VerifyOutcomeMissing,
			speechPlayback: voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusFailed, Reason: voiceproto.DebugReasonVerifyRejected},
		},
		{
			name:           "verification_mismatch",
			providerStatus: voiceproto.TaggedStatusSkipped,
			providerReason: voiceproto.DebugReasonVerifyRejected,
			verify:         voiceproto.VerifyOutcomeMismatch,
			speechPlayback: voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusFailed, Reason: voiceproto.DebugReasonVerifyRejected},
		},
		{
			name:           "playback_gate_denied",
			providerStatus: voiceproto.TaggedStatusUnavailable,
			providerReason: voiceproto.DebugReasonPlaybackStartFailed,
			verify:         voiceproto.VerifyOutcomeSkipped,
			speechPlayback: voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusFailed, Reason: voiceproto.DebugReasonPlaybackStartFailed},
		},
	}

	// Verify the four primary failure modes are pairwise distinct on their
	// closed (status, reason, verify_outcome) tuple.
	type codeTuple struct {
		status voiceproto.TaggedStatus
		reason string
		verify voiceproto.VerifyOutcome
	}
	seen := make(map[codeTuple]string, len(cases))
	for _, tc := range cases {
		key := codeTuple{tc.providerStatus, tc.providerReason, tc.verify}
		if prev, dup := seen[key]; dup {
			t.Fatalf("failure modes %q and %q collide on closed tuple %+v", prev, tc.name, key)
		}
		seen[key] = tc.name
	}

	allowedTopKeys := map[string]bool{
		"entry_id": true, "log_session_id": true, "turn_group_key": true, "attempt_seq": true,
		"entry_kind": true, "created_at": true, "expires_at": true, "conn_ref": true, "turn_ref": true,
		"reply_ref": true, "play_ref": true, "user_input_transcription": true, "translation": true,
		"intended_speech": true, "provider_output_transcript": true, "browser_playback_status": true,
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := newTestDebugStore(DebugCaptureConfig{})
			_, err := st.Start("u1")
			require.NoError(t, err)
			sink := st.Sink("u1", allowAll)
			gen := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
			require.NotZero(t, gen)

			ev := d1bStatusOnlyNoDispatchEvent(
				gen,
				"",
				voiceproto.IntendedSourceCaptionOnly,
				voiceproto.DebugReasonTextOnlyFallback,
				tc.providerStatus,
				tc.providerReason,
				tc.verify,
				tc.speechPlayback,
			)
			sink.RecordTurn(ev)

			// A late playback update with an empty playback ID must never
			// grant playback credit or ack to a failure entry.
			sink.UpdatePlaybackStatus("", voiceproto.PlaybackStatus{
				SpeechPlayback:      voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusOK},
				PlaybackAckReceived: true,
			})

			_, entries, err := st.Entries("u1", "")
			require.NoError(t, err)
			require.Len(t, entries, 1)
			got := entries[0]

			// All four text fields must be absent.
			assert.Nil(t, got.UserInputTranscription.Text, "user input text must be absent")
			assert.Nil(t, got.Translation.Text, "translation text must be absent")
			assert.Nil(t, got.IntendedSpeech.Text, "intended speech text must be absent")
			assert.Nil(t, got.ProviderOutputTranscript.Text, "provider text must be absent")

			// Closed status/reason/verify codes preserved faithfully.
			assert.True(t, got.ProviderOutputTranscript.Status.Valid())
			assert.Equal(t, tc.providerStatus, got.ProviderOutputTranscript.Status)
			assert.Equal(t, tc.providerReason, got.ProviderOutputTranscript.Reason)
			assert.Equal(t, tc.verify, got.ProviderOutputTranscript.VerifyOutcome)
			assert.Equal(t, voiceproto.InvariantOverrideNone, got.ProviderOutputTranscript.InvariantOverride)

			// Zero playback credit or ack on failure.
			assert.NotEqual(t, voiceproto.PlaybackStatusOK, got.BrowserPlaybackStatus.SpeechPlayback.Status)
			assert.Equal(t, tc.speechPlayback, got.BrowserPlaybackStatus.SpeechPlayback)
			assert.False(t, got.BrowserPlaybackStatus.PlaybackAckReceived)

			// Wire JSON: allowlisted keys only, zero raw errors, zero display suffix.
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			body := string(raw)
			assert.NotContains(t, body, voiceproto.AudioUnavailableText)
			assert.NotContains(t, body, strings.TrimSpace(voiceproto.NoDispatchAudioUnavailableSuffix))
			for _, banned := range []string{"upstream down", "dial tcp", "err=", "request_id", "message_id", "utterance_id", "pcm", "token", "credential"} {
				assert.NotContains(t, body, banned)
			}
			var top map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &top))
			for k := range top {
				assert.Truef(t, allowedTopKeys[k], "unexpected stored entry key %q", k)
			}
		})
	}
}

// Target D1(b) verified-speech contract: when verified speech begins on a
// no-dispatch turn, the initial status-only record distinguishes pending
// (unavailable / pending_ack, ack=false) from actual browser evidence (either
// playback.ack or debug.playback.status failure).
func TestDebugNoDispatch_D1bVerifiedSpeechPendingVsBrowserEvidence(t *testing.T) {
	newPending := func(t *testing.T) (*DebugCaptureStore, voiceproto.DebugTranscriptSink) {
		t.Helper()
		st, _ := newTestDebugStore(DebugCaptureConfig{})
		_, err := st.Start("u1")
		require.NoError(t, err)
		sink := st.Sink("u1", allowAll)
		gen := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
		ev := d1bStatusOnlyNoDispatchEvent(
			gen,
			"pb_nodispatch_1",
			voiceproto.IntendedSourceSynthesisInput,
			voiceproto.DebugReasonNotApplicable,
			voiceproto.TaggedStatusSkipped,
			voiceproto.DebugReasonNotApplicable,
			voiceproto.VerifyOutcomeOK,
			voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusUnavailable, Reason: voiceproto.DebugReasonPendingAck},
		)
		sink.RecordTurn(ev)
		return st, sink
	}

	t.Run("initial_state_is_pending_not_ok", func(t *testing.T) {
		st, _ := newPending(t)
		_, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		require.Len(t, entries, 1)
		got := entries[0]

		assert.Nil(t, got.UserInputTranscription.Text)
		assert.Nil(t, got.Translation.Text)
		assert.Nil(t, got.IntendedSpeech.Text)
		assert.Nil(t, got.ProviderOutputTranscript.Text)
		assert.Equal(t, voiceproto.VerifyOutcomeOK, got.ProviderOutputTranscript.VerifyOutcome)

		assert.Equal(t, voiceproto.PlaybackStatusUnavailable, got.BrowserPlaybackStatus.SpeechPlayback.Status)
		assert.Equal(t, voiceproto.DebugReasonPendingAck, got.BrowserPlaybackStatus.SpeechPlayback.Reason)
		assert.NotEqual(t, voiceproto.PlaybackStatusOK, got.BrowserPlaybackStatus.SpeechPlayback.Status)
		assert.False(t, got.BrowserPlaybackStatus.PlaybackAckReceived)
	})

	t.Run("browser_ack_transitions_pending_to_ok", func(t *testing.T) {
		st, sink := newPending(t)
		sink.UpdatePlaybackStatus("pb_nodispatch_1", voiceproto.PlaybackStatus{
			CuePlayback:         voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusSkipped, Reason: voiceproto.DebugReasonNoCueEmitted},
			SpeechPlayback:      voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusOK},
			PlaybackAckReceived: true,
		})
		_, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, voiceproto.PlaybackStatusOK, entries[0].BrowserPlaybackStatus.SpeechPlayback.Status)
		assert.True(t, entries[0].BrowserPlaybackStatus.PlaybackAckReceived)
	})

	t.Run("browser_failure_transitions_pending_to_failed_without_ack", func(t *testing.T) {
		st, sink := newPending(t)
		sink.UpdatePlaybackStatus("pb_nodispatch_1", voiceproto.PlaybackStatus{
			CuePlayback:         voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusSkipped, Reason: voiceproto.DebugReasonNoCueEmitted},
			SpeechPlayback:      voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusFailed, Reason: voiceproto.DebugReasonAudioContextFailed},
			PlaybackAckReceived: false,
		})
		_, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, voiceproto.PlaybackStatusFailed, entries[0].BrowserPlaybackStatus.SpeechPlayback.Status)
		assert.Equal(t, voiceproto.DebugReasonAudioContextFailed, entries[0].BrowserPlaybackStatus.SpeechPlayback.Reason)
		assert.False(t, entries[0].BrowserPlaybackStatus.PlaybackAckReceived)
	})
}

// D2 store-level zero-event exclusions and original admission generation
// (CaptureGen) enforcement, paired with a working positive control proving the
// sink is live and recording on eligible turns.
func TestDebugNoDispatch_D2StoreExclusionsAndOriginalCaptureGen(t *testing.T) {
	makeSample := func(gen uint64) voiceproto.TurnCaptureEvent {
		return d1bStatusOnlyNoDispatchEvent(
			gen,
			"pb_nd_gen",
			voiceproto.IntendedSourceCaptionOnly,
			voiceproto.DebugReasonTextOnlyFallback,
			voiceproto.TaggedStatusUnavailable,
			voiceproto.DebugReasonSynthesisFailed,
			voiceproto.VerifyOutcomeSkipped,
			voiceproto.PlaybackOutcome{Status: voiceproto.PlaybackStatusFailed, Reason: voiceproto.DebugReasonSynthesisFailed},
		)
	}

	t.Run("positive_control_records_with_active_capture_and_original_gen", func(t *testing.T) {
		st, _ := newTestDebugStore(DebugCaptureConfig{})
		_, err := st.Start("u1")
		require.NoError(t, err)
		sink := st.Sink("u1", allowAll)
		require.True(t, sink.Active())
		gen := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
		require.NotZero(t, gen)

		sink.RecordTurn(makeSample(gen))
		_, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		require.Len(t, entries, 1, "working positive control must record on active capture")
	})

	t.Run("pre_start_records_zero_and_never_backfills", func(t *testing.T) {
		st, _ := newTestDebugStore(DebugCaptureConfig{})
		sink := st.Sink("u1", allowAll)
		assert.False(t, sink.Active())
		preStartGen := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
		assert.Zero(t, preStartGen)

		// Event admitted before Start carries CaptureGen == 0.
		sink.RecordTurn(makeSample(preStartGen))

		// Even after Start is called, a turn admitted pre-Start (CaptureGen == 0)
		// must still be rejected (no backfill).
		_, err := st.Start("u1")
		require.NoError(t, err)
		sink.RecordTurn(makeSample(preStartGen))

		_, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("stale_zero_or_mismatched_gen_records_zero", func(t *testing.T) {
		st, _ := newTestDebugStore(DebugCaptureConfig{})
		_, err := st.Start("u1")
		require.NoError(t, err)
		sink := st.Sink("u1", allowAll)
		gen := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()

		sink.RecordTurn(makeSample(0))
		sink.RecordTurn(makeSample(gen + 99))

		_, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("revoked_capture_records_zero", func(t *testing.T) {
		st, _ := newTestDebugStore(DebugCaptureConfig{})
		_, err := st.Start("u1")
		require.NoError(t, err)
		eligible := true
		sink := st.Sink("u1", func() bool { return eligible })
		gen := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
		require.NotZero(t, gen)

		// Losing eligibility permanently revokes capture; later recovery does
		// not resume it.
		eligible = false
		assert.False(t, sink.Active())
		sink.RecordTurn(makeSample(gen))

		eligible = true
		assert.False(t, sink.Active(), "revocation must be permanent until a fresh Start")
		sink.RecordTurn(makeSample(gen))

		status, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		assert.Empty(t, entries)
		require.NotNil(t, status.StopReason)
		assert.Equal(t, DebugStopRevoked, *status.StopReason)
	})

	t.Run("expired_capture_records_zero", func(t *testing.T) {
		st, clk := newTestDebugStore(DebugCaptureConfig{CaptureWindow: 5 * time.Minute, Retention: 15 * time.Minute})
		_, err := st.Start("u1")
		require.NoError(t, err)
		sink := st.Sink("u1", allowAll)
		gen := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()

		clk.advance(5 * time.Minute)
		assert.False(t, sink.Active())
		sink.RecordTurn(makeSample(gen))

		status, entries, err := st.Entries("u1", "")
		require.NoError(t, err)
		assert.Empty(t, entries)
		require.NotNil(t, status.StopReason)
		assert.Equal(t, DebugStopCaptureExpired, *status.StopReason)
	})

	t.Run("replaced_capture_rejects_old_gen_and_accepts_new_gen", func(t *testing.T) {
		st, _ := newTestDebugStore(DebugCaptureConfig{})
		s1, err := st.Start("u1")
		require.NoError(t, err)
		sink := st.Sink("u1", allowAll)
		gen1 := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
		require.NotZero(t, gen1)

		st.Stop("u1")
		s2, err := st.Start("u1")
		require.NoError(t, err)
		require.NotEqual(t, *s1.LogSessionID, *s2.LogSessionID)
		gen2 := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
		require.NotEqual(t, gen1, gen2)

		// Turn admitted under gen1 finishes after gen2 started -> dropped.
		sink.RecordTurn(makeSample(gen1))
		_, entries2, err := st.Entries("u1", *s2.LogSessionID)
		require.NoError(t, err)
		assert.Empty(t, entries2, "event from replaced capture gen1 must not land in gen2")

		// Positive control: turn admitted under gen2 lands in gen2.
		sink.RecordTurn(makeSample(gen2))
		_, entries2, err = st.Entries("u1", *s2.LogSessionID)
		require.NoError(t, err)
		assert.Len(t, entries2, 1)
	})
}
