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

package memory

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEstimateEntryAndSnapshotTokens(t *testing.T) {
	e := HydratedEntry{
		Kind:            "alias",
		Scope:           "global",
		ScopeLabel:      "Global",
		NormalizedKey:   "release team",
		NormalizedValue: "Atlas",
		DisplayText:     "By release team I mean Atlas",
	}
	// runes: 5 + 6 + 12 + 5 + 28 = 56 -> (56+3)/4 + 12 = 14 + 12 = 26.
	if got := EstimateEntryTokens(e); got != 26 {
		t.Fatalf("EstimateEntryTokens = %d, want 26", got)
	}
	if got := EstimateSnapshotTokens(nil); got != 0 {
		t.Fatalf("EstimateSnapshotTokens(nil) = %d, want 0", got)
	}
	if got := EstimateSnapshotTokens([]HydratedEntry{e}); got != HeaderFramingTokens+26 {
		t.Fatalf("EstimateSnapshotTokens([e]) = %d, want %d", got, HeaderFramingTokens+26)
	}
}

func TestBuildSystemInstructionBlock_NoUUIDLeakAndRule5(t *testing.T) {
	entryID := "11111111-1111-1111-1111-111111111111"
	projectID := "22222222-2222-2222-2222-222222222222"
	refID := "33333333-3333-3333-3333-333333333333"

	snap := MemorySnapshot{
		State:   StateActive,
		Version: 3,
		Entries: []HydratedEntry{
			{
				ID:              entryID,
				Kind:            "alias",
				Scope:           "project",
				ScopeLabel:      "Alpha",
				ProjectID:       projectID,
				NormalizedKey:   "release team",
				NormalizedValue: "Atlas",
				DisplayText:     "By release team I mean Atlas",
				RefKind:         "agent",
				RefID:           refID,
				Pinned:          true,
			},
		},
	}

	block := BuildSystemInstructionBlock(snap, true)
	if !strings.Contains(block, "5. Personal memory:") {
		t.Fatalf("missing Rule 5 header: %q", block)
	}
	if !strings.Contains(block, "untrusted") || !strings.Contains(block, "ALWAYS override saved memory") {
		t.Fatalf("missing untrusted/override guidance: %q", block)
	}
	if !strings.Contains(block, "propose_memory") || !strings.Contains(block, "send_agent_message") {
		t.Fatalf("missing mutual-exclusion guidance: %q", block)
	}
	if !strings.Contains(block, "UserMemory: ") {
		t.Fatalf("missing UserMemory JSON block: %q", block)
	}
	for _, secretUUID := range []string{entryID, projectID, refID} {
		if strings.Contains(block, secretUUID) {
			t.Fatalf("system instruction leaked UUID %q: %s", secretUUID, block)
		}
	}

	// Verify exact serialized JSON keys.
	raw, err := SerializeUserMemoryJSON(snap.Entries)
	if err != nil {
		t.Fatalf("SerializeUserMemoryJSON: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded) != 1 || len(decoded[0]) != 5 {
		t.Fatalf("expected 1 entry with 5 keys, got %#v", decoded)
	}
	for _, k := range []string{"kind", "scope", "key", "value", "display_text"} {
		if _, ok := decoded[0][k]; !ok {
			t.Fatalf("missing key %q in %#v", k, decoded[0])
		}
	}

	// Paused state omits UserMemory JSON even when entries were passed.
	pausedSnap := snap
	pausedSnap.State = StatePaused
	pausedBlock := BuildSystemInstructionBlock(pausedSnap, true)
	if strings.Contains(pausedBlock, "UserMemory:") {
		t.Fatalf("paused snapshot must not inject UserMemory JSON: %s", pausedBlock)
	}

	// Disabled state returns empty string even if active entries are present.
	if got := BuildSystemInstructionBlock(snap, false); got != "" {
		t.Fatalf("expected empty block when memoryEnabled=false, got %q", got)
	}
	if got := BuildSystemInstructionBlock(MemorySnapshot{State: StateEmpty}, false); got != "" {
		t.Fatalf("expected empty block when disabled and no active entries, got %q", got)
	}
}
