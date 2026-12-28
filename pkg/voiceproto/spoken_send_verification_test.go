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
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// reporterlessProvider hides the optional VerifiedSpeechInputReporter.
type reporterlessProvider struct{ Provider }

func readyFor(t *testing.T, prov Provider, facts *catalog.SessionFacts, caps []string) SessionReadyMessage {
	t.Helper()
	auth := &fakeTripleAuthority{t: spoken.Triple{Mode: spoken.ModeOn, PrefRev: 1, PolicyRev: 1}}
	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{
		SessionID:     "vs_ssv_0001",
		UserID:        "user-ssv",
		SpokenConfirm: &SpokenConfirmConfig{Authority: auth},
		CatalogFacts:  facts,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		Capabilities: caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return ready
}

func TestSessionReadySpokenSendVerification(t *testing.T) {
	spokenCap := []string{CapabilitySpokenConfirmV1}
	tests := []struct {
		name  string
		prov  Provider
		facts *catalog.SessionFacts
		caps  []string
		want  *bool
	}{
		{"reporter false", &scriptedSpokenProvider{verified: false}, nil, spokenCap, ptrBool(false)},
		{"reporter true", &scriptedSpokenProvider{verified: true}, nil, spokenCap, ptrBool(true)},
		{"no source is unknown", reporterlessProvider{&scriptedSpokenProvider{}}, nil, spokenCap, nil},
		{"catalog false beats reporter true", &scriptedSpokenProvider{verified: true}, &catalog.SessionFacts{ProviderHasVerifiedSpeechInput: false}, spokenCap, ptrBool(false)},
		{"catalog true", reporterlessProvider{&scriptedSpokenProvider{}}, &catalog.SessionFacts{ProviderHasVerifiedSpeechInput: true}, spokenCap, ptrBool(true)},
		{"old client without spoken_confirm_v1", &scriptedSpokenProvider{verified: false}, nil, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ready := readyFor(t, tc.prov, tc.facts, tc.caps)
			switch {
			case tc.want == nil && ready.SpokenSendVerification != nil:
				t.Fatalf("got %v, want nil", *ready.SpokenSendVerification)
			case tc.want != nil && (ready.SpokenSendVerification == nil || *ready.SpokenSendVerification != *tc.want):
				t.Fatalf("got %v, want %v", ready.SpokenSendVerification, *tc.want)
			}
			raw, err := json.Marshal(ready)
			if err != nil {
				t.Fatal(err)
			}
			has := strings.Contains(string(raw), `"spoken_send_verification"`)
			if has != (tc.want != nil) {
				t.Fatalf("wire presence = %v, want %v: %s", has, tc.want != nil, raw)
			}
			if tc.want != nil && !strings.Contains(string(raw), `"spoken_send_verification":`+map[bool]string{true: "true", false: "false"}[*tc.want]) {
				t.Fatalf("wire value mismatch: %s", raw)
			}
		})
	}
}

func TestSessionReadySpokenSendVerificationBothModesAndDedupe(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		h := newSpokenHarness(t, false, mode)
		ready, err := h.sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
			Capabilities: []string{CapabilitySpokenConfirmV1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if ready.SpokenSendVerification == nil || *ready.SpokenSendVerification {
			t.Fatalf("mode %s: want explicit false, got %v", mode, ready.SpokenSendVerification)
		}
		if got := h.sent(); got != 0 {
			t.Fatalf("mode %s: dispatches = %d, want 0", mode, got)
		}
	}
}

func ptrBool(b bool) *bool { return &b }
