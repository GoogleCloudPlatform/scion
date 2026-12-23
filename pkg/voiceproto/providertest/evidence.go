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

package providertest

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// EvidenceMode scripts how a mock upstream provider emits input-transcription
// evidence relative to the tool proposal / response lifecycle (design §6.2).
type EvidenceMode string

const (
	// EvidenceBeforeTool emits final input transcription before the tool call /
	// response.done.
	EvidenceBeforeTool EvidenceMode = "before_tool"
	// EvidenceAfterToolInDeadline emits final input transcription after the tool
	// call / response.done, within the configured wait deadline.
	EvidenceAfterToolInDeadline EvidenceMode = "after_tool_in_deadline"
	// EvidenceAfterDeadline emits final input transcription only after the wait
	// deadline expires.
	EvidenceAfterDeadline EvidenceMode = "after_deadline"
	// EvidenceNever emits no input transcription events at all.
	EvidenceNever EvidenceMode = "never"
	// EvidencePartialOnly emits only non-final partial/delta transcription (no
	// finished/completed event).
	EvidencePartialOnly EvidenceMode = "partial_only"
	// EvidenceWrongItem emits transcription tagged with a mismatched item_id.
	EvidenceWrongItem EvidenceMode = "wrong_item"
	// EvidenceAfterCancel emits transcription only after the turn is canceled.
	EvidenceAfterCancel EvidenceMode = "after_cancel"
	// EvidenceConflicting emits two distinct final transcriptions for the same
	// turn/item.
	EvidenceConflicting EvidenceMode = "conflicting"
)

// EvidenceScript controls mock provider input-transcription emission in offline
// adapter loopback, conformance, and Hub integration tests (design §6.2).
type EvidenceScript struct {
	// Text is the final transcription text emitted when the mode produces one.
	Text string
	// PartialText is optional non-final delta/partial text emitted before final
	// (or alone for EvidencePartialOnly). When empty in PartialOnly mode, Text
	// is used as the partial chunk.
	PartialText string
	// ConflictText is the second conflicting final text emitted in
	// EvidenceConflicting mode.
	ConflictText string
	// Mode selects the timing / fault pattern for emission.
	Mode EvidenceMode
	// ItemID is the committed buffer item identifier (OpenAI); defaults to an
	// auto-generated per-turn ID when empty.
	ItemID string
	// WrongItemID overrides the mismatched item_id used in EvidenceWrongItem
	// mode (defaults to "item_wrong_turn").
	WrongItemID string
	// Delay is the artificial delay after tool call / response.done for
	// EvidenceAfterToolInDeadline and EvidenceAfterDeadline.
	Delay time.Duration
}

// PromptCapture records provider setup/session.update instructions and user
// text parts observed by a mock upstream so tests can assert prompt hygiene
// (design §3.4, §6.2): no recent/last-agent phrasing and no canary agent name
// outside the directory listing section.
type PromptCapture struct {
	mu                 sync.Mutex
	systemInstructions []string
	userParts          []string
}

// RecordSystemInstruction stores a captured setup / session.update instruction.
func (c *PromptCapture) RecordSystemInstruction(inst string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.systemInstructions = append(c.systemInstructions, inst)
}

// RecordUserPart stores a captured user-turn text part.
func (c *PromptCapture) RecordUserPart(text string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userParts = append(c.userParts, text)
}

// SystemInstructions returns a copy of all captured system instructions.
func (c *PromptCapture) SystemInstructions() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.systemInstructions...)
}

// UserParts returns a copy of all captured user-turn text parts.
func (c *PromptCapture) UserParts() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.userParts...)
}

// AssertPromptHygiene verifies design §3.4 / §6.2 invariants on captured
// prompts:
//  1. No recent/last-agent phrasing in system instructions.
//  2. The canary agent name appears ONLY inside the "Directory: ..." line of
//     system instructions, never elsewhere in instructions or in any user part.
func (c *PromptCapture) AssertPromptHygiene(t *testing.T, canary string) {
	t.Helper()
	if c == nil {
		t.Fatal("PromptCapture is nil")
	}
	insts := c.SystemInstructions()
	if len(insts) == 0 {
		t.Fatal("expected at least one captured system instruction")
	}
	lowerCanary := strings.ToLower(strings.TrimSpace(canary))
	forbiddenPhrases := []string{"recent agent", "last agent", "most recent recipient", "previously messaged"}
	for idx, inst := range insts {
		lower := strings.ToLower(inst)
		for _, phrase := range forbiddenPhrases {
			if strings.Contains(lower, phrase) {
				t.Errorf("system instruction[%d] contains forbidden recent/last-agent phrasing %q", idx, phrase)
			}
		}
		if lowerCanary == "" {
			continue
		}
		// Strip the Directory: [...] line and assert the canary does not appear
		// anywhere else in the system instruction.
		for _, line := range strings.Split(inst, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "Directory:") {
				continue
			}
			if strings.Contains(strings.ToLower(line), lowerCanary) {
				t.Errorf("system instruction[%d] leaked canary %q outside Directory line: %q", idx, canary, line)
			}
		}
	}
	if lowerCanary != "" {
		for idx, part := range c.UserParts() {
			if strings.Contains(strings.ToLower(part), lowerCanary) {
				t.Errorf("user part[%d] leaked canary %q", idx, canary)
			}
		}
	}
}
