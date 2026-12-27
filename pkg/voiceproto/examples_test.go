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
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFrozenJSONExamplesRoundTripAndCoverage(t *testing.T) {
	entries, err := os.ReadDir("examples")
	if err != nil {
		t.Fatalf("read examples dir: %v", err)
	}

	seenTypes := make(map[MessageType]int)
	seenOutcomes := make(map[ToolOutcome]bool)
	seenDispositions := make(map[InputDisposition]bool)
	seenCardActions := make(map[CardActionKind]bool)
	seenToolResultActionID := false
	jsonCount := 0

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		jsonCount++
		path := filepath.Join("examples", entry.Name())
		t.Run(entry.Name(), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}

			msg, err := UnmarshalMessage(raw)
			if err != nil {
				t.Fatalf("UnmarshalMessage(%s) failed: %v", entry.Name(), err)
			}
			if msg.Version() != ProtocolVersion {
				t.Fatalf("version = %d, want %d", msg.Version(), ProtocolVersion)
			}

			// Re-marshal and compare canonical decoded JSON maps to verify lossless round-trip.
			reencoded, err := MarshalMessage(msg)
			if err != nil {
				t.Fatalf("MarshalMessage(%s) failed: %v", entry.Name(), err)
			}

			var origMap, roundTripMap map[string]any
			if err := json.Unmarshal(raw, &origMap); err != nil {
				t.Fatalf("unmarshal orig JSON: %v", err)
			}
			if err := json.Unmarshal(reencoded, &roundTripMap); err != nil {
				t.Fatalf("unmarshal round-trip JSON: %v", err)
			}
			// Remove empty omitted slices if orig had explicit empty slice (e.g. superseded_ids: []).
			normalizeEmptySlices(origMap)
			normalizeEmptySlices(roundTripMap)
			if !reflect.DeepEqual(origMap, roundTripMap) {
				t.Fatalf("round-trip mismatch for %s:\norig: %#v\ngot:  %#v", entry.Name(), origMap, roundTripMap)
			}

			// Verify second decode yields equal Go struct.
			msg2, err := UnmarshalMessage(reencoded)
			if err != nil {
				t.Fatalf("second UnmarshalMessage(%s) failed: %v", entry.Name(), err)
			}
			if !reflect.DeepEqual(msg, msg2) {
				t.Fatalf("struct round-trip mismatch:\nwant: %#v\ngot:  %#v", msg, msg2)
			}

			// Verify provider tool_call_id never appears in client-facing examples.
			if _, leaked := origMap["tool_call_id"]; leaked {
				t.Fatalf("example %s leaks provider-internal tool_call_id", entry.Name())
			}

			seenTypes[msg.MessageType()]++
			switch m := msg.(type) {
			case ToolResultMessage:
				seenOutcomes[m.Outcome] = true
				if m.ActionID != "" {
					seenToolResultActionID = true
				}
				if m.Outcome == ToolOutcomeAmbiguous && m.MessageID != "" {
					t.Fatalf("ambiguous example must have empty message_id, got %q", m.MessageID)
				}
			case CardActionMessage:
				seenCardActions[m.Action] = true
			case InputEndMessage:
				seenDispositions[m.Disposition] = true
			}
		})
	}

	if jsonCount < 20 {
		t.Fatalf("expected at least 20 frozen JSON examples, found %d", jsonCount)
	}

	requiredTypes := []MessageType{
		TypeSessionHello,
		TypeSessionReady,
		TypeInputStart,
		TypeInputEnd,
		TypePlaybackAck,
		TypeCardAction,
		TypeDraftAction,
		TypeActivityUpdate,
		TypeAppReadiness,
		TypeSessionCancel,
		TypeSessionClose,
		TypeToolResult,
		TypeReplyCard,
		TypeDraftUpdate,
		TypePlaybackStart,
		TypePlaybackEnd,
		TypeCaptionUpdate,
		TypeSessionError,
		TypeAnswerSource,
		TypeMemoryStatus,
		TypeMemoryProposal,
		TypeMemoryInvalidated,
	}
	for _, mt := range requiredTypes {
		if seenTypes[mt] == 0 {
			t.Errorf("missing frozen JSON example for message type %q", mt)
		}
	}

	for _, outcome := range []ToolOutcome{
		ToolOutcomeAccepted,
		ToolOutcomeAmbiguous,
		ToolOutcomeDenied,
		ToolOutcomeUnknown,
	} {
		if !seenOutcomes[outcome] {
			t.Errorf("missing frozen JSON example for tool.result outcome %q", outcome)
		}
	}

	for _, disp := range []InputDisposition{InputDispositionCommit, InputDispositionDiscard} {
		if !seenDispositions[disp] {
			t.Errorf("missing frozen JSON example for input.end disposition %q", disp)
		}
	}

	if !seenCardActions[CardActionAskUpdate] {
		t.Errorf("missing frozen JSON example for card.action %q", CardActionAskUpdate)
	}
	if !seenToolResultActionID {
		t.Errorf("missing frozen JSON example for tool.result with action_id echo")
	}
}

func normalizeEmptySlices(m map[string]any) {
	for k, v := range m {
		switch tv := v.(type) {
		case []any:
			if len(tv) == 0 {
				delete(m, k)
			}
		case map[string]any:
			normalizeEmptySlices(tv)
		}
	}
}
