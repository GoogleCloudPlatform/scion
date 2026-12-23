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
	"testing"
)

func TestSynthesisPurposeProactiveUpdateIsFreshRemoteWork(t *testing.T) {
	if SynthesisPurposeProactiveUpdate != "proactive_update" {
		t.Fatalf("SynthesisPurposeProactiveUpdate = %q, want proactive_update", SynthesisPurposeProactiveUpdate)
	}
	if !SynthesisPurposeProactiveUpdate.IsFreshRemoteWork() {
		t.Fatal("SynthesisPurposeProactiveUpdate.IsFreshRemoteWork() = false, want true")
	}
}

func TestProactiveProtocolRoundTrip(t *testing.T) {
	vis := true
	aud := true
	hes := true
	act := ActivityUpdateMessage{
		V:              ProtocolVersion,
		Type:           TypeActivityUpdate,
		Epoch:          1,
		Presence:       PresenceActive,
		Visible:        &vis,
		AudioReady:     &aud,
		UserHesitating: &hes,
	}
	if !act.HasExtFields() {
		t.Fatal("expected HasExtFields() == true")
	}
	raw, err := MarshalMessage(act)
	if err != nil {
		t.Fatalf("MarshalMessage(activity.update): %v", err)
	}
	dec, err := UnmarshalMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalMessage(activity.update): %v", err)
	}
	gotAct, ok := dec.(ActivityUpdateMessage)
	if !ok || gotAct.Visible == nil || !*gotAct.Visible || gotAct.AudioReady == nil || !*gotAct.AudioReady || gotAct.UserHesitating == nil || !*gotAct.UserHesitating {
		t.Fatalf("unexpected decoded activity.update: %+v", dec)
	}

	card := ProactiveCardMessage{
		V:              ProtocolVersion,
		Type:           TypeProactiveCard,
		Epoch:          1,
		UpdateID:       "upd_1",
		CursorSeq:      7,
		Revision:       1,
		Sender:         "build",
		Project:        "atlas",
		Category:       "blocker",
		Topic:          "release-block",
		TopicRevision:  1,
		TopicState:     "open",
		DeliveryStatus: "pending",
		AttemptState:   "none",
		Summary:        "Release blocked on failing test.",
		CreatedAt:      "2026-12-23T20:00:00Z",
	}
	cardRaw, err := MarshalMessage(card)
	if err != nil {
		t.Fatalf("MarshalMessage(proactive.card): %v", err)
	}
	if _, err := UnmarshalMessage(cardRaw); err != nil {
		t.Fatalf("UnmarshalMessage(proactive.card): %v", err)
	}

	digest := ProactiveDigestMessage{
		V:            ProtocolVersion,
		Type:         TypeProactiveDigest,
		Epoch:        1,
		DigestID:     "dig_1",
		UpdateIDs:    []string{"upd_1", "upd_2"},
		UpdateCount:  2,
		ProjectCount: 1,
		Prompt:       "You have 2 updates from 1 project. Want the highlights?",
	}
	digRaw, err := MarshalMessage(digest)
	if err != nil {
		t.Fatalf("MarshalMessage(proactive.digest): %v", err)
	}
	if _, err := UnmarshalMessage(digRaw); err != nil {
		t.Fatalf("UnmarshalMessage(proactive.digest): %v", err)
	}

	accOn := true
	devAllow := true
	devMuted := false
	pending := 2
	ready := SessionReadyMessage{
		V:                          ProtocolVersion,
		Type:                       TypeSessionReady,
		SessionID:                  "vs_1",
		Epoch:                      1,
		Audio:                      DefaultAudioFormat(),
		CreditWindowFrames:         DefaultCreditWindowFrames,
		IdleTimeoutMs:              DefaultIdleTimeoutMs,
		Capabilities:               []string{CapabilityContinuity, CapabilityProactive},
		ProactiveAccountEnabled:    &accOn,
		ProactiveDeliveryMode:      "spoken_when_eligible",
		DeviceAnnouncementsAllowed: &devAllow,
		DeviceMuted:                &devMuted,
		ProactivePendingCount:      &pending,
	}
	readyRaw, err := MarshalMessage(ready)
	if err != nil {
		t.Fatalf("MarshalMessage(session.ready): %v", err)
	}
	if _, err := UnmarshalMessage(readyRaw); err != nil {
		t.Fatalf("UnmarshalMessage(session.ready): %v", err)
	}
}
