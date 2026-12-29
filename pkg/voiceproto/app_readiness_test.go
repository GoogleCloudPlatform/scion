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

func TestHandleAppReadiness_AckCapabilityMatrix(t *testing.T) {
	now := time.Now()
	newSess := func(caps ...string) (*Session, SessionReadyMessage) {
		s := NewSession(nil, nil, SessionConfig{SessionID: "vs_ack_mat", UserID: "u1", Clock: func() time.Time { return now }})
		s.SetExtSubprotocol(true)
		s.SetProactiveAllowed(true)
		ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
			Audio: DefaultAudioFormat(), Capabilities: caps, Visible: true, AudioReady: true,
		})
		if err != nil {
			t.Fatalf("hello(%v): %v", caps, err)
		}
		return s, ready
	}

	// Old Web / New Hub: app_readiness_v1 without app_readiness_ack_v1.
	sOld, rOld := newSess(CapabilityProactive, CapabilityAppReadinessV1)
	if rOld.HasCapability(CapabilityAppReadinessAckV1) || sOld.AppReadinessAckNegotiated() {
		t.Fatal("app_readiness_ack_v1 must not be granted without client offer")
	}
	if err := sOld.HandleAppReadiness(readinessMsg(sOld.Epoch(), true, true, MicStateOff)); err != nil {
		t.Fatalf("unsequenced readiness on old web must succeed: %v", err)
	}
	seqMsg := readinessMsg(sOld.Epoch(), true, true, MicStateOff)
	seqMsg.Seq = 1
	if err := sOld.HandleAppReadiness(seqMsg); err != ErrAppReadinessAckNotNegotiated {
		t.Fatalf("sequenced readiness without ack cap: err = %v, want ErrAppReadinessAckNotNegotiated", err)
	}

	// Ack capability offered without base app_readiness_v1: must NOT be granted.
	sNoBase, rNoBase := newSess(CapabilityProactive, CapabilityAppReadinessAckV1)
	if rNoBase.HasCapability(CapabilityAppReadinessAckV1) || sNoBase.AppReadinessAckNegotiated() {
		t.Fatal("app_readiness_ack_v1 must require base app_readiness_v1")
	}

	// Both New: both granted, seq > 0 succeeds.
	sNew, rNew := newSess(CapabilityProactive, CapabilityAppReadinessV1, CapabilityAppReadinessAckV1)
	if !rNew.HasCapability(CapabilityAppReadinessAckV1) || !sNew.AppReadinessAckNegotiated() {
		t.Fatal("both new must grant app_readiness_ack_v1")
	}
	seqNew := readinessMsg(sNew.Epoch(), true, true, MicStateOff)
	seqNew.Seq = 1
	if err := sNew.HandleAppReadiness(seqNew); err != nil {
		t.Fatalf("sequenced readiness with ack cap: %v", err)
	}

	// Reconnect losing grant: disconnect clears grant; next hello without ack cap keeps it false.
	sNew.Disconnect()
	if sNew.AppReadinessAckNegotiated() {
		t.Fatal("disconnect must clear AppReadinessAckNegotiated")
	}
	sNew.BeginTransportConnect()
	rDrop, err := sNew.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_ack_mat", ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), Capabilities: []string{CapabilityProactive, CapabilityAppReadinessV1},
		Visible: true, AudioReady: true,
	})
	if err != nil {
		t.Fatalf("reconnect hello: %v", err)
	}
	if rDrop.HasCapability(CapabilityAppReadinessAckV1) || sNew.AppReadinessAckNegotiated() {
		t.Fatal("reconnect without app_readiness_ack_v1 must not retain grant")
	}
	seqDrop := readinessMsg(sNew.Epoch(), true, true, MicStateOff)
	seqDrop.Seq = 2
	if err := sNew.HandleAppReadiness(seqDrop); err != ErrAppReadinessAckNotNegotiated {
		t.Fatalf("seq after grant loss: err = %v, want ErrAppReadinessAckNotNegotiated", err)
	}
}
