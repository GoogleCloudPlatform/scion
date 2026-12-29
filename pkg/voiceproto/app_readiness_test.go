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
)

func TestAppReadinessMessage_DecodeAndValidate(t *testing.T) {
	ok := `{"v":1,"type":"app.readiness","epoch":2,"visible":true,"audio_ready":false,"mic_state":"mic_off"}`
	msg, err := UnmarshalMessage([]byte(ok))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	m := msg.(AppReadinessMessage)
	if m.Positive() {
		t.Fatal("audio_ready=false must not be positive")
	}
	for name, raw := range map[string]string{
		"zero epoch":      `{"v":1,"type":"app.readiness","epoch":0,"visible":true,"audio_ready":true,"mic_state":"mic_off"}`,
		"missing visible": `{"v":1,"type":"app.readiness","epoch":1,"audio_ready":true,"mic_state":"mic_off"}`,
		"missing audio":   `{"v":1,"type":"app.readiness","epoch":1,"visible":true,"mic_state":"mic_off"}`,
		"missing mic":     `{"v":1,"type":"app.readiness","epoch":1,"visible":true,"audio_ready":true}`,
		"bad mic":         `{"v":1,"type":"app.readiness","epoch":1,"visible":true,"audio_ready":true,"mic_state":"loud"}`,
		"unknown field":   `{"v":1,"type":"app.readiness","epoch":1,"visible":true,"audio_ready":true,"mic_state":"mic_off","presence":"active"}`,
	} {
		if _, err := UnmarshalMessage([]byte(raw)); err == nil {
			t.Errorf("%s: expected decode error", name)
		}
	}
}

func readinessSession(t *testing.T, now *time.Time, offer bool) *Session {
	t.Helper()
	s := NewSession(nil, nil, SessionConfig{SessionID: "vs_ready", UserID: "u1", Clock: func() time.Time { return *now }})
	s.SetExtSubprotocol(true)
	s.SetProactiveAllowed(true)
	caps := []string{CapabilityProactive}
	if offer {
		caps = append(caps, CapabilityAppReadinessV1)
	}
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), Capabilities: caps, Visible: true, AudioReady: true,
	})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	if got := ready.HasCapability(CapabilityAppReadinessV1); got != offer {
		t.Fatalf("ready grants app_readiness_v1 = %v, want %v", got, offer)
	}
	return s
}

func readinessMsg(epoch uint64, visible, audio bool, mic MicState) AppReadinessMessage {
	return AppReadinessMessage{V: ProtocolVersion, Type: TypeAppReadiness, Epoch: epoch, Visible: &visible, AudioReady: &audio, MicState: mic}
}

func TestHandleAppReadiness_NeverTouchesIdleClock(t *testing.T) {
	now := time.Now()
	s := readinessSession(t, &now, true)
	before := s.ProactiveForegroundSnapshot().LastActivity
	now = now.Add(10 * time.Second)
	if err := s.HandleAppReadiness(readinessMsg(s.Epoch(), true, true, MicStateOff)); err != nil {
		t.Fatal(err)
	}
	snap := s.ProactiveForegroundSnapshot()
	if !snap.LastActivity.Equal(before) {
		t.Fatalf("lastActivity moved: %v -> %v", before, snap.LastActivity)
	}
	if !snap.LastReadiness.Equal(now) || !snap.ReadinessRequired {
		t.Fatalf("readiness not stamped: %+v", snap)
	}
}

func TestHandleAppReadiness_StaleEpochAndNotNegotiated(t *testing.T) {
	now := time.Now()
	s := readinessSession(t, &now, true)
	if err := s.HandleAppReadiness(readinessMsg(s.Epoch()+1, true, true, MicStateOff)); err == nil {
		t.Fatal("future/stale epoch must be refused")
	}
	if !s.ProactiveForegroundSnapshot().LastReadiness.IsZero() {
		t.Fatal("refused epoch must not stamp readiness")
	}
	legacy := readinessSession(t, &now, false)
	if err := legacy.HandleAppReadiness(readinessMsg(legacy.Epoch(), true, true, MicStateOff)); err != ErrAppReadinessNotNegotiated {
		t.Fatalf("err = %v, want ErrAppReadinessNotNegotiated", err)
	}
	if legacy.ProactiveForegroundSnapshot().ReadinessRequired {
		t.Fatal("legacy session must keep LastActivity freshness")
	}
}

func TestHandleAppReadiness_IneligibleSignalsDoNotRenew(t *testing.T) {
	now := time.Now()
	s := readinessSession(t, &now, true)
	for _, m := range []AppReadinessMessage{
		readinessMsg(s.Epoch(), false, true, MicStateOff),
		readinessMsg(s.Epoch(), true, false, MicStateOff),
		readinessMsg(s.Epoch(), true, true, MicStateSending),
	} {
		now = now.Add(time.Second)
		if err := s.HandleAppReadiness(m); err != nil {
			t.Fatal(err)
		}
		if !s.ProactiveForegroundSnapshot().LastReadiness.IsZero() {
			t.Fatalf("%+v must not leave a readiness receipt", m)
		}
	}
}

func TestAppReadinessMessage_OptionalSeqAndAck(t *testing.T) {
	withSeq := `{"v":1,"type":"app.readiness","epoch":3,"seq":7,"visible":true,"audio_ready":true,"mic_state":"mic_off"}`
	msg, err := UnmarshalMessage([]byte(withSeq))
	if err != nil {
		t.Fatalf("decode app.readiness with seq: %v", err)
	}
	r := msg.(AppReadinessMessage)
	if r.Seq != 7 || !r.Positive() {
		t.Fatalf("unexpected decoded readiness: %+v", r)
	}

	ackRaw := `{"v":1,"type":"app.readiness.ack","epoch":3,"seq":7,"ready":true}`
	ackMsg, err := UnmarshalMessage([]byte(ackRaw))
	if err != nil {
		t.Fatalf("decode app.readiness.ack: %v", err)
	}
	ack := ackMsg.(AppReadinessAckMessage)
	if ack.Epoch != 3 || ack.Seq != 7 || !ack.Ready {
		t.Fatalf("unexpected decoded ack: %+v", ack)
	}

	for name, raw := range map[string]string{
		"zero epoch":    `{"v":1,"type":"app.readiness.ack","epoch":0,"seq":1,"ready":true}`,
		"zero seq":      `{"v":1,"type":"app.readiness.ack","epoch":1,"seq":0,"ready":true}`,
		"unknown field": `{"v":1,"type":"app.readiness.ack","epoch":1,"seq":1,"ready":true,"extra":1}`,
	} {
		if _, err := UnmarshalMessage([]byte(raw)); err == nil {
			t.Errorf("%s: expected decode error", name)
		}
	}
}
