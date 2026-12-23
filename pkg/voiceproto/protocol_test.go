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
	"strings"
	"testing"
	"time"
)

func TestUnmarshalMessageValidationRejections(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "unsupported_version",
			raw:     `{"v":2,"type":"session.close","code":"normal"}`,
			wantErr: "unsupported protocol version",
		},
		{
			name:    "unknown_message_type",
			raw:     `{"v":1,"type":"session.magic"}`,
			wantErr: "unknown message type",
		},
		{
			name:    "leaked_provider_tool_call_id_rejected",
			raw:     `{"v":1,"type":"tool.result","epoch":1,"request_id":"req-1","tool_call_id":"call_abc","outcome":"accepted","message_id":"msg-1","recipient":"build-red"}`,
			wantErr: "unknown field",
		},
		{
			name:    "ambiguous_with_message_id_rejected",
			raw:     `{"v":1,"type":"tool.result","epoch":1,"request_id":"req-2","outcome":"ambiguous","message_id":"msg-bad","candidates":[{"agent_id":"a","project":"p1"},{"agent_id":"b","project":"p2"}]}`,
			wantErr: "must have empty message_id",
		},
		{
			name:    "ambiguous_with_single_candidate_rejected",
			raw:     `{"v":1,"type":"tool.result","epoch":1,"request_id":"req-2","outcome":"ambiguous","candidates":[{"agent_id":"a","project":"p1"}]}`,
			wantErr: "at least 2 candidates",
		},
		{
			name:    "accepted_without_message_id_rejected",
			raw:     `{"v":1,"type":"tool.result","epoch":1,"request_id":"req-3","outcome":"accepted","recipient":"build-red"}`,
			wantErr: "requires non-empty message_id",
		},
		{
			name:    "denied_with_message_id_rejected",
			raw:     `{"v":1,"type":"tool.result","epoch":1,"request_id":"req-4","outcome":"denied","message_id":"msg-bad"}`,
			wantErr: "must have empty message_id",
		},
		{
			name:    "unknown_with_message_id_rejected",
			raw:     `{"v":1,"type":"tool.result","epoch":1,"request_id":"req-5","outcome":"unknown","message_id":"msg-bad"}`,
			wantErr: "must have empty message_id",
		},
		{
			name:    "input_end_commit_with_cancel_reason_rejected",
			raw:     `{"v":1,"type":"input.end","epoch":1,"utterance_id":"u1","stream_id":1,"disposition":"commit","reason":"cancel"}`,
			wantErr: "requires discard disposition",
		},
		{
			name:    "session_ready_zero_epoch_rejected",
			raw:     `{"v":1,"type":"session.ready","session_id":"s1","epoch":0,"audio":{"encoding":"pcm16","sample_rate_hz":24000,"channels":1,"frame_duration_ms":20},"credit_window_frames":12,"idle_timeout_ms":60000}`,
			wantErr: "epoch must be >= 1",
		},
		{
			name:    "session_ready_excessive_credit_window_rejected",
			raw:     `{"v":1,"type":"session.ready","session_id":"s1","epoch":1,"audio":{"encoding":"pcm16","sample_rate_hz":24000,"channels":1,"frame_duration_ms":20},"credit_window_frames":128,"idle_timeout_ms":60000}`,
			wantErr: "credit_window_frames",
		},
		{
			name:    "playback_ack_zero_generation_rejected",
			raw:     `{"v":1,"type":"playback.ack","epoch":1,"playback_id":"pb1","generation":0,"seq":0,"status":"progress"}`,
			wantErr: "generation must be >= 1",
		},
		{
			name:    "cursor_committed_behind_acked_rejected",
			raw:     `{"v":1,"type":"session.hello","client_kind":"web","audio":{"encoding":"pcm16","sample_rate_hz":24000,"channels":1,"frame_duration_ms":20},"cursor":{"last_acked_seq":5,"committed_seq":4,"buffered_seq":5}}`,
			wantErr: "committed_seq",
		},
		{
			name:    "trailing_json_rejected",
			raw:     `{"v":1,"type":"session.close","code":"normal"}{"extra":1}`,
			wantErr: "after top-level value",
		},
		{
			name:    "session_error_invalid_stage_rejected",
			raw:     `{"v":1,"type":"session.error","epoch":1,"code":"provider_error","stage":"raw upstream error: sk-secret","message":"failed","recoverable":true}`,
			wantErr: "invalid error stage",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := UnmarshalMessage([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestAudioFormatHelpers(t *testing.T) {
	f := DefaultAudioFormat()
	if err := f.Validate(); err != nil {
		t.Fatalf("default format invalid: %v", err)
	}
	if got := f.SamplesPerFrame(); got != 480 {
		t.Fatalf("SamplesPerFrame = %d, want 480", got)
	}
	if got := f.BytesPerFrame(); got != 960 {
		t.Fatalf("BytesPerFrame = %d, want 960", got)
	}
}

func TestSessionHelloTimeZoneWireShape(t *testing.T) {
	h := SessionHelloMessage{V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat()}
	raw, err := MarshalMessage(h)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "time_zone") {
		t.Fatalf("empty time_zone must be omitted: %s", raw)
	}
	if got := h.WithNegotiatedTimeZone("scion.voice.v1.feed", "Europe/Berlin").TimeZone; got != "" {
		t.Fatalf("time_zone set without negotiation: %q", got)
	}
	if got := h.WithNegotiatedTimeZone("", "Europe/Berlin").TimeZone; got != "" {
		t.Fatalf("time_zone set without negotiation: %q", got)
	}
	nz := h.WithNegotiatedTimeZone(SubprotocolV1FeedTimeZone, "Europe/Berlin")
	raw, err = MarshalMessage(nz)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := UnmarshalMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if msg.(SessionHelloMessage).TimeZone != "Europe/Berlin" {
		t.Fatalf("round trip lost time_zone: %s", raw)
	}
	nz.TimeZone = strings.Repeat("a", 65)
	if _, err := MarshalMessage(nz); err == nil {
		t.Fatal("over-long time_zone accepted")
	}
}

func TestSessionListenerContextPrecedence(t *testing.T) {
	now := time.Date(2026, 12, 22, 3, 7, 0, 0, time.UTC)
	s := NewSession(nil, nil, SessionConfig{SessionID: "s", Clock: func() time.Time { return now }})
	if z := s.ListenerContext("").Zone; z != nil {
		t.Fatalf("no zone known but got %v", z)
	}
	s.SetBrowserTimeZone("America/Los_Angeles")
	if z := s.ListenerContext("").Zone; z == nil || z.String() != "America/Los_Angeles" {
		t.Fatalf("browser zone = %v", z)
	}
	if z := s.ListenerContext("Asia/Tokyo").Zone; z == nil || z.String() != "Asia/Tokyo" {
		t.Fatalf("preference must win, got %v", z)
	}
	if z := s.ListenerContext("Bad/Zone").Zone; z == nil || z.String() != "America/Los_Angeles" {
		t.Fatalf("invalid preference must fall to browser, got %v", z)
	}
	s.SetBrowserTimeZone("Bad/Zone")
	if z := s.ListenerContext("").Zone; z != nil {
		t.Fatalf("invalid browser zone must clear, got %v", z)
	}
	if !s.ListenerContext("Asia/Tokyo").Now().Equal(now) {
		t.Fatal("context must use the session clock")
	}
}

func TestDiagnosticsV1OptionalFields(t *testing.T) {
	if CapabilityDiagnosticsV1 != "diag_v1" || len(CapabilityDiagnosticsV1) > MaxCapabilityLen {
		t.Fatalf("unexpected CapabilityDiagnosticsV1 = %q", CapabilityDiagnosticsV1)
	}

	// Unset optional fields must be omitted so strict legacy decoders never see them.
	ready := SessionReadyMessage{
		V:                  ProtocolVersion,
		Type:               TypeSessionReady,
		SessionID:          "vs_test",
		Epoch:              1,
		Audio:              DefaultAudioFormat(),
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeoutMs:      DefaultIdleTimeoutMs,
		Reconciled:         true,
	}
	raw, err := MarshalMessage(ready)
	if err != nil {
		t.Fatalf("MarshalMessage(ready): %v", err)
	}
	if strings.Contains(string(raw), "diag_v1") || strings.Contains(string(raw), "support_ref") {
		t.Fatalf("unset diag_v1 fields leaked into JSON: %s", raw)
	}

	const sampleRef = "vref-0123456789abcdefghjkmnpqrs"
	ready.DiagV1 = true
	ready.SupportRef = sampleRef
	raw, err = MarshalMessage(ready)
	if err != nil {
		t.Fatalf("MarshalMessage(ready diag): %v", err)
	}
	gotReady, err := UnmarshalMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalMessage(ready diag): %v", err)
	}
	if got := gotReady.(SessionReadyMessage); !got.DiagV1 || got.SupportRef != sampleRef {
		t.Fatalf("round-trip ready = %+v", got)
	}

	// SessionErrorMessage optional diag fields.
	se := SessionErrorMessage{
		V:                  ProtocolVersion,
		Type:               TypeSessionError,
		Epoch:              1,
		Code:               ErrCodePolicyViolation,
		Message:            "limit exceeded",
		SupportRef:         sampleRef,
		CloseReason:        "size_limit",
		SpeechFailedReason: "transcript_partial",
	}
	rawErr, err := MarshalMessage(se)
	if err != nil {
		t.Fatalf("MarshalMessage(error diag): %v", err)
	}
	gotErr, err := UnmarshalMessage(rawErr)
	if err != nil {
		t.Fatalf("UnmarshalMessage(error diag): %v", err)
	}
	if got := gotErr.(SessionErrorMessage); got.SupportRef != se.SupportRef || got.CloseReason != se.CloseReason || got.SpeechFailedReason != se.SpeechFailedReason {
		t.Fatalf("round-trip error = %+v", got)
	}

	// ReplyCardMessage optional speech_failed_reason.
	card := ReplyCardMessage{
		V:                  ProtocolVersion,
		Type:               TypeReplyCard,
		Epoch:              1,
		MessageID:          "msg-1",
		Sender:             "build-agent",
		Project:            "demo",
		Summary:            "Done.",
		ArrivalSeq:         1,
		PlaybackState:      CardPlaybackSpeechFailed,
		SpeechFailedReason: "transcript_partial",
	}
	rawCard, err := MarshalMessage(card)
	if err != nil {
		t.Fatalf("MarshalMessage(card diag): %v", err)
	}
	gotCard, err := UnmarshalMessage(rawCard)
	if err != nil {
		t.Fatalf("UnmarshalMessage(card diag): %v", err)
	}
	if got := gotCard.(ReplyCardMessage); got.SpeechFailedReason != "transcript_partial" {
		t.Fatalf("round-trip card = %+v", got)
	}

	// Over-long fields rejected.
	over := strings.Repeat("x", MaxIdentifierLen+1)
	badReady := ready
	badReady.SupportRef = over
	if err := badReady.Validate(); err == nil {
		t.Fatal("expected over-long support_ref to fail validation")
	}
	badErr := se
	badErr.CloseReason = over
	if err := badErr.Validate(); err == nil {
		t.Fatal("expected over-long close_reason to fail validation")
	}
	badCard := card
	badCard.SpeechFailedReason = over
	if err := badCard.Validate(); err == nil {
		t.Fatal("expected over-long speech_failed_reason to fail validation")
	}
}

func TestSubprotocolPredicates_AndWithNegotiatedTimeZone(t *testing.T) {
	for _, tc := range []struct {
		proto    string
		wantFeed bool
		wantTZ   bool
	}{
		{SubprotocolV1, false, false},
		{SubprotocolV1Feed, true, false},
		{SubprotocolV1FeedTimeZone, true, true},
		{SubprotocolV1Recall, true, true},
		{SubprotocolV1Ext, true, true},
		{"scion.voice.unknown", false, false},
	} {
		if got := SubprotocolSupportsFeed(tc.proto); got != tc.wantFeed {
			t.Errorf("SubprotocolSupportsFeed(%q) = %v, want %v", tc.proto, got, tc.wantFeed)
		}
		if got := SubprotocolSupportsTimeZone(tc.proto); got != tc.wantTZ {
			t.Errorf("SubprotocolSupportsTimeZone(%q) = %v, want %v", tc.proto, got, tc.wantTZ)
		}
		h := SessionHelloMessage{
			V:          ProtocolVersion,
			Type:       TypeSessionHello,
			ClientKind: ClientKindWeb,
			Audio:      DefaultAudioFormat(),
		}.WithNegotiatedTimeZone(tc.proto, "America/Los_Angeles")
		if tc.wantTZ && h.TimeZone != "America/Los_Angeles" {
			t.Errorf("WithNegotiatedTimeZone(%q) = %q, want America/Los_Angeles", tc.proto, h.TimeZone)
		}
		if !tc.wantTZ && h.TimeZone != "" {
			t.Errorf("WithNegotiatedTimeZone(%q) = %q, want empty", tc.proto, h.TimeZone)
		}
	}
}

func TestErrorStageCommit_Valid(t *testing.T) {
	if !ErrorStageCommit.Valid() {
		t.Fatal("ErrorStageCommit must be valid")
	}
	errMsg := SessionErrorMessage{
		V:           ProtocolVersion,
		Type:        TypeSessionError,
		Epoch:       1,
		Code:        ErrCodeStorageUnavailable,
		Stage:       ErrorStageCommit,
		Message:     "voice continuity storage is temporarily unavailable",
		Recoverable: true,
		RequestID:   "req-1",
	}
	raw, err := MarshalMessage(errMsg)
	if err != nil {
		t.Fatalf("MarshalMessage: %v", err)
	}
	dec, err := UnmarshalMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalMessage: %v", err)
	}
	got, ok := dec.(SessionErrorMessage)
	if !ok || got.Code != ErrCodeStorageUnavailable || got.Stage != ErrorStageCommit {
		t.Fatalf("unexpected decoded error message: %#v", dec)
	}
}

func TestContinuityEnvelopes_CodecRoundTripAndBounds(t *testing.T) {
	hello := SessionHelloMessage{
		V:              ProtocolVersion,
		Type:           TypeSessionHello,
		ClientKind:     ClientKindWeb,
		Audio:          DefaultAudioFormat(),
		Capabilities:   []string{CapabilityContinuity, CapabilityRecall, CapabilityAutoTurns, CapabilityDiagnosticsV1, CapabilityPlayRetryV1, CapabilityCatchupRecapV1},
		TimeZone:       "UTC",
		ContinuationID: "vc_token123",
		DeviceID:       "vd_tab1",
		InstallationID: "inst_browser1",
		ClaimPlayback:  true,
		Visible:        true,
		AudioReady:     true,
	}
	if !hello.HasExtFields() {
		t.Fatal("expected HasExtFields() == true")
	}
	raw, err := MarshalMessage(hello)
	if err != nil {
		t.Fatalf("MarshalMessage(hello): %v", err)
	}
	dec, err := UnmarshalMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalMessage(hello): %v", err)
	}
	gotHello := dec.(SessionHelloMessage)
	if gotHello.InstallationID != "inst_browser1" || gotHello.DeviceID != "vd_tab1" || !gotHello.Visible || !gotHello.AudioReady {
		t.Fatalf("round-trip mismatch: %#v", gotHello)
	}

	// Reject installation_id > 128 bytes (#12549 Ask #1).
	badHello := hello
	badHello.InstallationID = string(make([]byte, MaxIdentifierLen+1))
	if err := badHello.Validate(); err == nil {
		t.Fatal("expected validation failure for installation_id > 128 bytes")
	}

	// Reject control / NUL bytes in continuation_id, device_id, installation_id.
	for _, tc := range []struct {
		name string
		mut  func(*SessionHelloMessage)
	}{
		{"continuation_id_nul", func(h *SessionHelloMessage) { h.ContinuationID = "vc_abc\x00def" }},
		{"device_id_ctrl", func(h *SessionHelloMessage) { h.DeviceID = "vd_tab\n1" }},
		{"installation_id_nul", func(h *SessionHelloMessage) { h.InstallationID = "inst_\x001" }},
		{"installation_id_del", func(h *SessionHelloMessage) { h.InstallationID = "inst_\x7f1" }},
	} {
		h := hello
		tc.mut(&h)
		if err := h.Validate(); err == nil {
			t.Errorf("%s: expected validation failure for control/NUL byte", tc.name)
		}
	}

	// Round-trip TurnCommittedMessage, PlaybackClaimMessage, PlaybackLeaseMessage.
	msgs := []Message{
		TurnCommittedMessage{
			V:           ProtocolVersion,
			Type:        TypeTurnCommitted,
			Epoch:       1,
			RequestID:   "req-1",
			UtteranceID: "utt-1",
			Stage:       "committed",
			CreatedAt:   "2026-12-23T12:00:00Z",
		},
		PlaybackClaimMessage{
			V:      ProtocolVersion,
			Type:   TypePlaybackClaim,
			Epoch:  1,
			Action: PlaybackClaimActionClaim,
		},
		PlaybackLeaseMessage{
			V:           ProtocolVersion,
			Type:        TypePlaybackLease,
			Epoch:       1,
			Owner:       false,
			Generation:  3,
			Reason:      "taken_over",
			HolderLabel: "another tab or device",
		},
	}
	for _, m := range msgs {
		b, err := MarshalMessage(m)
		if err != nil {
			t.Fatalf("MarshalMessage(%s): %v", m.MessageType(), err)
		}
		if _, err := UnmarshalMessage(b); err != nil {
			t.Fatalf("UnmarshalMessage(%s): %v", m.MessageType(), err)
		}
	}
}
