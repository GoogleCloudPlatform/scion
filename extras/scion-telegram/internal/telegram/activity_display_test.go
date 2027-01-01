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

package telegram

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// The initializing activity is displayed as starting with the canonical plug glyph.
func TestActivityDisplay_Initializing(t *testing.T) {
	if got := activityEmoji("initializing"); got != "🔌" {
		t.Errorf("activityEmoji(initializing) = %q, want plug (🔌)", got)
	}
	if got := stateLabel["initializing"]; got != "Starting" {
		t.Errorf("stateLabel[initializing] = %q, want Starting", got)
	}
	if got := stateEmoji["initializing"]; got != "🔌" {
		t.Errorf("stateEmoji[initializing] = %q, want plug (🔌)", got)
	}
}

func TestActivityDisplay_Stopping(t *testing.T) {
	if got := stateEmoji["stopping"]; got != "🛑" {
		t.Errorf("stateEmoji[stopping] = %q, want stop sign (🛑)", got)
	}
	if got := stateLabel["stopping"]; got != "Stopping" {
		t.Errorf("stateLabel[stopping] = %q, want Stopping", got)
	}
	card := FormatStateChangeCard(&messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:worker",
		Status:  "stopping",
		Msg:     "Shutting down",
	}, "worker")
	if !strings.Contains(card, "<b>🛑 worker — Stopping</b>") {
		t.Errorf("FormatStateChangeCard(stopping) = %q, want header with 🛑", card)
	}
}

func TestActivityDisplay_QuotaExhausted(t *testing.T) {
	if got := activityEmoji("quota_exhausted"); got != "🪫" {
		t.Errorf("activityEmoji(quota_exhausted) = %q, want low battery (🪫)", got)
	}
	if got := stateEmoji["quota_exhausted"]; got != "🪫" {
		t.Errorf("stateEmoji[quota_exhausted] = %q, want low battery (🪫)", got)
	}
	if got := stateLabel["quota_exhausted"]; got != "Quota exhausted" {
		t.Errorf("stateLabel[quota_exhausted] = %q, want Quota exhausted", got)
	}
	card := FormatStateChangeCard(&messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:worker",
		Status:  "quota_exhausted",
		Msg:     "HTTP 429 quota exceeded",
	}, "worker")
	if !strings.Contains(card, "<b>🪫 worker — Quota exhausted</b>") {
		t.Errorf("FormatStateChangeCard(quota_exhausted) = %q, want header with 🪫", card)
	}
}

// Mirrors the web canonical state glyph guard: every mapped state in the Go
// table has a non-empty unique glyph and never uses the Scion brand sprout.
func TestStateEmoji_UniqueAndNoBrandSprout(t *testing.T) {
	seen := make(map[string]string, len(stateEmoji))
	for state, glyph := range stateEmoji {
		if glyph == "" {
			t.Errorf("stateEmoji[%q] is empty", state)
		}
		if glyph == "🌱" {
			t.Errorf("stateEmoji[%q] must not use the Scion brand sprout (🌱)", state)
		}
		if prev, dup := seen[glyph]; dup {
			t.Errorf("duplicate stateEmoji glyph %q shared by %q and %q", glyph, prev, state)
		}
		seen[glyph] = state
	}
}
