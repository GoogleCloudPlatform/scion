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
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestCapabilityProactiveCatchupRecapV1_TokenBounds(t *testing.T) {
	if CapabilityProactiveCatchupRecapV1 != "proactive_catchup_recap_v1" {
		t.Fatalf("token = %q, want %q", CapabilityProactiveCatchupRecapV1, "proactive_catchup_recap_v1")
	}
	if len(CapabilityProactiveCatchupRecapV1) != 26 || len(CapabilityProactiveCatchupRecapV1) > MaxCapabilityLen {
		t.Fatalf("token length = %d, want 26 <= %d", len(CapabilityProactiveCatchupRecapV1), MaxCapabilityLen)
	}
}

func TestProactiveCatchupRecapV1_NegotiationMatrix(t *testing.T) {
	cases := []struct {
		name             string
		extSubprotocol   bool
		proactiveAllowed bool
		helloCaps        []string
		wantGranted      bool
	}{
		{
			name:             "old_client_without_token",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{CapabilityContinuity, CapabilityProactive, CapabilityAppReadinessV1},
			wantGranted:      false,
		},
		{
			name:             "token_without_v1ext",
			extSubprotocol:   false,
			proactiveAllowed: true,
			helloCaps:        []string{CapabilityProactive, "proactive_catchup_recap_v1"},
			wantGranted:      false,
		},
		{
			name:             "token_without_proactive_in_hello",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{CapabilityContinuity, "proactive_catchup_recap_v1"},
			wantGranted:      false,
		},
		{
			name:             "token_without_hub_proactive_allowed",
			extSubprotocol:   true,
			proactiveAllowed: false,
			helloCaps:        []string{CapabilityProactive, "proactive_catchup_recap_v1"},
			wantGranted:      false,
		},
		{
			name:             "new_client_all_prerequisites",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{CapabilityContinuity, CapabilityProactive, "proactive_catchup_recap_v1"},
			wantGranted:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSession(NewSimProvider(), NewSimDispatcher(nil), SessionConfig{SessionID: "vs_recap_cap_" + tc.name})
			s.SetExtSubprotocol(tc.extSubprotocol)
			s.SetProactiveAllowed(tc.proactiveAllowed)

			ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
				V:            ProtocolVersion,
				Type:         TypeSessionHello,
				ClientKind:   ClientKindWeb,
				Audio:        DefaultAudioFormat(),
				Capabilities: tc.helloCaps,
				Visible:      true,
				AudioReady:   true,
			})
			if err != nil {
				t.Fatalf("HandleHello failed: %v", err)
			}

			if got := slices.Contains(ready.Capabilities, "proactive_catchup_recap_v1"); got != tc.wantGranted {
				t.Fatalf("session.ready.capabilities contains proactive_catchup_recap_v1 = %v, want %v (caps=%v)", got, tc.wantGranted, ready.Capabilities)
			}
			if got := s.ProactiveCatchupRecapNegotiated(); got != tc.wantGranted {
				t.Fatalf("ProactiveCatchupRecapNegotiated() = %v, want %v", got, tc.wantGranted)
			}
			if got := s.ProactiveForegroundSnapshot().ProactiveCatchupRecapGranted; got != tc.wantGranted {
				t.Fatalf("ProactiveForegroundSnapshot().ProactiveCatchupRecapGranted = %v, want %v", got, tc.wantGranted)
			}
			if !tc.extSubprotocol && len(ready.Capabilities) != 0 {
				t.Fatalf("non-ext subprotocol must not emit session.ready.capabilities, got %v", ready.Capabilities)
			}
		})
	}
}

func TestProactiveCatchupRecapV1_RenegotiatedOnReconnectAndRevokedOnGrantLoss(t *testing.T) {
	ctx := context.Background()
	s := NewSession(NewSimProvider(), NewSimDispatcher(nil), SessionConfig{SessionID: "vs_recap_cap_reconnect"})
	s.SetExtSubprotocol(true)
	s.SetProactiveAllowed(true)

	// Initial connect with all prerequisites -> granted.
	ready1, err := s.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive, "proactive_catchup_recap_v1"},
		Visible:      true,
		AudioReady:   true,
	})
	if err != nil {
		t.Fatalf("initial HandleHello failed: %v", err)
	}
	if !slices.Contains(ready1.Capabilities, "proactive_catchup_recap_v1") || !s.ProactiveCatchupRecapNegotiated() {
		t.Fatalf("expected initial grant, ready.Capabilities=%v", ready1.Capabilities)
	}

	// Disconnect clears the grant immediately (no sticky grant while disconnected).
	s.Disconnect()
	if s.ProactiveCatchupRecapNegotiated() {
		t.Fatal("ProactiveCatchupRecapNegotiated() must be false after Disconnect")
	}
	if s.ProactiveForegroundSnapshot().ProactiveCatchupRecapGranted {
		t.Fatal("ProactiveCatchupRecapGranted must be false after Disconnect")
	}

	// Resume without token -> revoked immediately.
	ready2, err := s.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive},
		Visible:      true,
		AudioReady:   true,
	})
	if err != nil {
		t.Fatalf("reconnect HandleHello without token failed: %v", err)
	}
	if ready2.Epoch <= ready1.Epoch {
		t.Fatalf("expected monotonic epoch, got %d <= %d", ready2.Epoch, ready1.Epoch)
	}
	if slices.Contains(ready2.Capabilities, "proactive_catchup_recap_v1") || s.ProactiveCatchupRecapNegotiated() {
		t.Fatalf("expected grant revoked on reconnect omitting token, ready.Capabilities=%v", ready2.Capabilities)
	}

	// Re-grant on a subsequent reconnect with all prerequisites.
	ready3, err := s.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive, "proactive_catchup_recap_v1"},
		Visible:      true,
		AudioReady:   true,
	})
	if err != nil {
		t.Fatalf("re-grant HandleHello failed: %v", err)
	}
	if !slices.Contains(ready3.Capabilities, "proactive_catchup_recap_v1") || !s.ProactiveCatchupRecapNegotiated() {
		t.Fatalf("expected re-grant, ready.Capabilities=%v", ready3.Capabilities)
	}

	// Live takeover dropping SubprotocolV1Ext -> revoked immediately.
	s.SetExtSubprotocol(false)
	ready4, err := s.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive, "proactive_catchup_recap_v1"},
	})
	if err != nil {
		t.Fatalf("non-ext takeover HandleHello failed: %v", err)
	}
	if len(ready4.Capabilities) != 0 || s.ProactiveCatchupRecapNegotiated() {
		t.Fatalf("expected grant revoked when V1Ext dropped, ready.Capabilities=%v", ready4.Capabilities)
	}

	// Re-enable ext, grant again, then drop proactive on takeover -> revoked.
	s.SetExtSubprotocol(true)
	_, err = s.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive, "proactive_catchup_recap_v1"},
	})
	if err != nil || !s.ProactiveCatchupRecapNegotiated() {
		t.Fatalf("expected re-grant before proactive drop, err=%v", err)
	}
	ready5, err := s.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{"proactive_catchup_recap_v1"},
	})
	if err != nil {
		t.Fatalf("takeover without proactive failed: %v", err)
	}
	if slices.Contains(ready5.Capabilities, "proactive_catchup_recap_v1") || s.ProactiveCatchupRecapNegotiated() {
		t.Fatalf("expected grant revoked when proactive dropped, ready.Capabilities=%v", ready5.Capabilities)
	}
}

func TestProactiveCatchupRecapV1_ZeroNewBooleansOnSessionReady(t *testing.T) {
	// Struct-level invariant: SessionReadyMessage must not declare any top-level
	// proactive_catchup_recap boolean or field; negotiation rides solely in Capabilities.
	rt := reflect.TypeOf(SessionReadyMessage{})
	for i := range rt.NumField() {
		f := rt.Field(i)
		name := strings.ToLower(f.Name)
		tag := strings.ToLower(f.Tag.Get("json"))
		if strings.Contains(name, "proactivecatchuprecap") || strings.Contains(tag, "proactive_catchup_recap") {
			t.Fatalf("SessionReadyMessage must not define top-level proactive_catchup_recap field: %s (json:%q)", f.Name, f.Tag.Get("json"))
		}
	}

	// Wire-level invariant: marshaling session.ready with the capability granted
	// emits it only inside the capabilities array, with zero new top-level keys.
	s := NewSession(NewSimProvider(), NewSimDispatcher(nil), SessionConfig{SessionID: "vs_recap_cap_wire"})
	s.SetExtSubprotocol(true)
	s.SetProactiveAllowed(true)
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive, "proactive_catchup_recap_v1"},
		Visible:      true,
		AudioReady:   true,
	})
	if err != nil {
		t.Fatalf("HandleHello failed: %v", err)
	}
	raw, err := json.Marshal(ready)
	if err != nil {
		t.Fatalf("json.Marshal(ready) failed: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("json.Unmarshal(ready) failed: %v", err)
	}
	for k := range obj {
		if strings.Contains(strings.ToLower(k), "proactive_catchup_recap") {
			t.Fatalf("unexpected top-level key %q on session.ready: %s", k, string(raw))
		}
	}
	capsAny, ok := obj["capabilities"].([]any)
	if !ok {
		t.Fatalf("session.ready.capabilities missing or not array: %s", string(raw))
	}
	found := false
	for _, c := range capsAny {
		if s, ok := c.(string); ok && s == "proactive_catchup_recap_v1" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("proactive_catchup_recap_v1 not echoed in session.ready.capabilities: %s", string(raw))
	}
}
