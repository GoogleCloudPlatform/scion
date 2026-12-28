// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package voiceproto

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// Synthetic, offline coverage of the playback/ack half of the content-free
// reason vocabulary. Expected values are literal wire strings, never derived
// from the constants under test.

var reasonCodeShape = regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)

func TestPlaybackAckReasons_DebugPlaybackStatusReasonExactCodes(t *testing.T) {
	want := map[DebugPlaybackStatusReason]string{
		DebugPlaybackReasonAudioContextFailed: "audio_context_failed",
		DebugPlaybackReasonWorkletFailed:      "worklet_failed",
		DebugPlaybackReasonAwayWhileHidden:    "away_while_hidden",
		DebugPlaybackReasonInterrupted:        "interrupted",
		DebugPlaybackReasonSuperseded:         "superseded",
	}
	seen := map[string]bool{}
	for r, lit := range want {
		if string(r) != lit {
			t.Errorf("reason %q != wire literal %q", r, lit)
		}
		if !r.Valid() {
			t.Errorf("%q must be valid", lit)
		}
		if !reasonCodeShape.MatchString(lit) {
			t.Errorf("%q is not a closed snake_case code", lit)
		}
		if seen[lit] {
			t.Errorf("duplicate code %q", lit)
		}
		seen[lit] = true
	}
	if !DebugPlaybackReasonNone.Valid() || string(DebugPlaybackReasonNone) != "" {
		t.Error("absent reason must be empty and valid")
	}
}

func TestPlaybackAckReasons_DebugPlaybackStatusRejectsUnknownReasons(t *testing.T) {
	unknown := []string{
		"unknown", "none", "AUDIO_CONTEXT_FAILED", " worklet_failed", "worklet_failed ",
		"away_while_hidden\n", "interrupt", "superseded_by_new_turn",
		// Reasons from sibling vocabularies must not be accepted here.
		"readiness_stale", "lease_not_owner", "quiet_hours", "disconnected_before_ack",
		"playback_start_failed", "client_cancelled",
		// Content-bearing strings must never validate.
		"Build blocked for Atlas",
	}
	for _, u := range unknown {
		if DebugPlaybackStatusReason(u).Valid() {
			t.Errorf("reason %q must fail closed", u)
		}
		msg := DebugPlaybackStatusMessage{
			V: ProtocolVersion, Type: TypeDebugPlaybackStatus, Epoch: 1,
			SpeechPlayback: PlaybackStatusFailed, Reason: DebugPlaybackStatusReason(u),
		}
		err := msg.Validate()
		if err == nil {
			t.Errorf("Validate accepted reason %q", u)
			continue
		}
		if !strings.Contains(err.Error(), "invalid debug playback status reason") {
			t.Errorf("reason %q rejected for the wrong cause: %v", u, err)
		}
	}
}

func TestPlaybackAckReasons_DebugPlaybackStatusWireDecode(t *testing.T) {
	frame := func(reason string) []byte {
		return []byte(fmt.Sprintf(
			`{"v":1,"type":"debug.playback.status","epoch":1,"playback_id":"pb_1","speech_playback":"failed","reason":%q}`, reason))
	}
	for _, ok := range []string{"audio_context_failed", "worklet_failed", "away_while_hidden", "interrupted", "superseded", ""} {
		raw := frame(ok)
		if ok == "" {
			raw = []byte(`{"v":1,"type":"debug.playback.status","epoch":1,"playback_id":"pb_1","speech_playback":"failed"}`)
		}
		m, err := UnmarshalMessage(raw)
		if err != nil {
			t.Fatalf("reason %q rejected on wire: %v", ok, err)
		}
		if got := string(m.(DebugPlaybackStatusMessage).Reason); got != ok {
			t.Errorf("decoded reason = %q, want %q", got, ok)
		}
	}
	for _, bad := range []string{"mystery", "Worklet_Failed", "away"} {
		if _, err := UnmarshalMessage(frame(bad)); err == nil {
			t.Errorf("wire decode accepted unknown reason %q", bad)
		}
	}
	// A free-text field alongside the reason is schema drift and is rejected.
	leak := []byte(`{"v":1,"type":"debug.playback.status","epoch":1,"speech_playback":"failed","reason":"worklet_failed","detail":"secret text"}`)
	if _, err := UnmarshalMessage(leak); err == nil {
		t.Error("unknown content-bearing field must be rejected")
	}
}

func TestPlaybackAckReasons_DebugPlaybackStatusRequiresAnOutcome(t *testing.T) {
	// A reason alone, with no cue/speech outcome, is not a playback status.
	m := DebugPlaybackStatusMessage{
		V: ProtocolVersion, Type: TypeDebugPlaybackStatus, Epoch: 1,
		Reason: DebugPlaybackReasonWorkletFailed,
	}
	if err := m.Validate(); err == nil {
		t.Error("reason without any playback outcome must be rejected")
	}
	for _, st := range []PlaybackOutcomeStatus{"bogus", "OK"} {
		m := DebugPlaybackStatusMessage{
			V: ProtocolVersion, Type: TypeDebugPlaybackStatus, Epoch: 1, SpeechPlayback: st,
		}
		if err := m.Validate(); err == nil {
			t.Errorf("speech status %q must be rejected", st)
		}
	}
}

func TestPlaybackAckReasons_PlaybackAckStatusIsClosed(t *testing.T) {
	base := func(status string) []byte {
		return []byte(fmt.Sprintf(
			`{"v":1,"type":"playback.ack","epoch":1,"playback_id":"pb_1","generation":1,"seq":0,"status":%q}`, status))
	}
	for _, ok := range []string{"progress", "completed", "interrupted"} {
		m, err := UnmarshalMessage(base(ok))
		if err != nil {
			t.Fatalf("status %q rejected: %v", ok, err)
		}
		if string(m.(PlaybackAckMessage).Status) != ok {
			t.Errorf("status %q not preserved", ok)
		}
	}
	// Failure reasons belong to debug.playback.status, never to playback.ack.
	for _, bad := range []string{"", "failed", "skipped", "Completed", "completed ", "worklet_failed", "superseded"} {
		if _, err := UnmarshalMessage(base(bad)); err == nil {
			t.Errorf("playback.ack accepted status %q", bad)
		}
	}
	reasoned := []byte(`{"v":1,"type":"playback.ack","epoch":1,"playback_id":"pb_1","generation":1,"seq":0,"status":"interrupted","reason":"worklet_failed"}`)
	if _, err := UnmarshalMessage(reasoned); err == nil {
		t.Error("playback.ack must not carry a free reason field")
	}
}

func TestPlaybackAckReasons_DebugReasonTokensDistinctAndContentFree(t *testing.T) {
	want := map[string]string{
		"TruncatedMaxBytes": "truncated_max_bytes", "StreamInterrupted": "stream_interrupted",
		"ProviderEmpty": "provider_empty", "ASREmpty": "asr_empty",
		"TextOnlyFallback": "text_only_fallback", "VerifyRejected": "verify_rejected",
		"Superseded": "superseded", "AwayWhileHidden": "away_while_hidden",
		"NotApplicable": "not_applicable", "NotEnabled": "not_enabled",
		"NotSupported": "not_supported", "ProviderUnsupported": "provider_unsupported",
		"DisconnectedBeforeAck": "disconnected_before_ack", "NonVerbalCue": "non_verbal_cue",
		"AudioContextFailed": "audio_context_failed", "WorkletFailed": "worklet_failed",
		"SynthesisFailed": "synthesis_failed", "LocalCue": "local_cue",
		"CanonicalFallback": "canonical_fallback", "TranscriptPartial": "transcript_partial",
		"ClientInterrupted": "client_interrupted", "ClientCancelled": "client_cancelled",
		"PlaybackStartFailed": "playback_start_failed", "NoCueEmitted": "no_cue_emitted",
		"PendingAck": "pending_ack", "NoAudio": "no_audio",
	}
	got := map[string]string{
		"TruncatedMaxBytes": DebugReasonTruncatedMaxBytes, "StreamInterrupted": DebugReasonStreamInterrupted,
		"ProviderEmpty": DebugReasonProviderEmpty, "ASREmpty": DebugReasonASREmpty,
		"TextOnlyFallback": DebugReasonTextOnlyFallback, "VerifyRejected": DebugReasonVerifyRejected,
		"Superseded": DebugReasonSuperseded, "AwayWhileHidden": DebugReasonAwayWhileHidden,
		"NotApplicable": DebugReasonNotApplicable, "NotEnabled": DebugReasonNotEnabled,
		"NotSupported": DebugReasonNotSupported, "ProviderUnsupported": DebugReasonProviderUnsupported,
		"DisconnectedBeforeAck": DebugReasonDisconnectedBeforeAck, "NonVerbalCue": DebugReasonNonVerbalCue,
		"AudioContextFailed": DebugReasonAudioContextFailed, "WorkletFailed": DebugReasonWorkletFailed,
		"SynthesisFailed": DebugReasonSynthesisFailed, "LocalCue": DebugReasonLocalCue,
		"CanonicalFallback": DebugReasonCanonicalFallback, "TranscriptPartial": DebugReasonTranscriptPartial,
		"ClientInterrupted": DebugReasonClientInterrupted, "ClientCancelled": DebugReasonClientCancelled,
		"PlaybackStartFailed": DebugReasonPlaybackStartFailed, "NoCueEmitted": DebugReasonNoCueEmitted,
		"PendingAck": DebugReasonPendingAck, "NoAudio": DebugReasonNoAudio,
	}
	seen := map[string]string{}
	for name, lit := range want {
		if got[name] != lit {
			t.Errorf("DebugReason%s = %q, want %q", name, got[name], lit)
		}
		if !reasonCodeShape.MatchString(lit) {
			t.Errorf("%q is not a closed snake_case code", lit)
		}
		if prev, dup := seen[lit]; dup {
			t.Errorf("%s and %s conflate to %q", prev, name, lit)
		}
		seen[lit] = name
	}
	// Every browser-reportable playback reason must map onto a debug-transcript
	// token of the same spelling, so the two vocabularies cannot drift apart.
	for _, r := range []DebugPlaybackStatusReason{
		DebugPlaybackReasonAudioContextFailed, DebugPlaybackReasonWorkletFailed,
		DebugPlaybackReasonAwayWhileHidden, DebugPlaybackReasonSuperseded,
	} {
		if _, ok := seen[string(r)]; !ok {
			t.Errorf("playback reason %q has no matching debug transcript token", r)
		}
	}
}
