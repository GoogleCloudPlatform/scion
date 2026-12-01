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

package runtimebroker

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func extractEnvelopeJSON(t *testing.T, text string) map[string]any {
	t.Helper()
	const begin = "---BEGIN SCION MESSAGE---\n"
	const end = "\n---END SCION MESSAGE---"
	start := strings.Index(text, begin)
	if start < 0 {
		t.Fatalf("missing begin delimiter in %q", text)
	}
	rest := text[start+len(begin):]
	stop := strings.Index(rest, end)
	if stop < 0 {
		t.Fatalf("missing end delimiter in %q", text)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(rest[:stop]), &raw); err != nil {
		t.Fatalf("unmarshal envelope JSON: %v\nraw: %s", err, rest[:stop])
	}
	return raw
}

// TestSendMessage_LegacyFormatForDeliveryCarriesMessageID verifies that when
// the broker falls back to messages.FormatForDelivery (no hub-rendered
// delivery_text), req.MessageID is propagated into the delivered envelope JSON
// as "message_id" without mutating wire JSON handling for StoredMessageID.
func TestSendMessage_LegacyFormatForDeliveryCarriesMessageID(t *testing.T) {
	const msgID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	t.Run("with_message_id", func(t *testing.T) {
		mgr := &recordingMessageManager{mockManager: &mockManager{}}
		srv := newTestServerWithManager(t, mgr)

		body := `{"message_id":"` + msgID + `","structured_message":{"version":1,"timestamp":"2026-12-01T10:00:00Z","sender":"user:a","recipient":"agent:test-agent","msg":"legacy fallback","type":"instruction"}}`
		w := postRawBrokerMessage(t, srv, body)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
		if n, _ := mgr.calls(); n != 1 {
			t.Fatalf("delivered %d messages, want 1", n)
		}
		delivered := mgr.messages[0]
		env := extractEnvelopeJSON(t, delivered)
		if got := env["message_id"]; got != msgID {
			t.Fatalf("envelope message_id = %v, want %q\nfull: %s", got, msgID, delivered)
		}
	})

	t.Run("without_message_id_omits_key", func(t *testing.T) {
		mgr := &recordingMessageManager{mockManager: &mockManager{}}
		srv := newTestServerWithManager(t, mgr)

		body := `{"structured_message":{"version":1,"timestamp":"2026-12-01T10:00:00Z","sender":"user:a","recipient":"agent:test-agent","msg":"no id","type":"instruction"}}`
		w := postRawBrokerMessage(t, srv, body)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
		if n, _ := mgr.calls(); n != 1 {
			t.Fatalf("delivered %d messages, want 1", n)
		}
		env := extractEnvelopeJSON(t, mgr.messages[0])
		if _, exists := env["message_id"]; exists {
			t.Fatalf("expected message_id omitted when req.MessageID is empty, got %v", env["message_id"])
		}
	})
}
