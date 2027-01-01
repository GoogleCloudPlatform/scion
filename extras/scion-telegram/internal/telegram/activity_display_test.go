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

// canonicalWebStateGlyphs pins the canonical agent phase and activity glyphs
// defined in web/src/shared/agent-state-display-core.ts (PHASE_DISPLAY and
// ACTIVITY_DISPLAY). Update this table alongside the web table when canonical
// glyphs change so Telegram stays in lockstep.
var canonicalWebStateGlyphs = map[string]string{
	// Phases (PHASE_DISPLAY)
	"created":      "🆕",
	"provisioning": "📦",
	"cloning":      "📥",
	"starting":     "🚀",
	"running":      "▶️",
	"stopping":     "🛑",
	"stopped":      "⏹️",
	"suspended":    "⏸️",
	"error":        "❌",

	// Activities (ACTIVITY_DISPLAY)
	"initializing":      "🔌",
	"working":           "🔄",
	"thinking":          "💭",
	"executing":         "⚙️",
	"waiting_for_input": "💬",
	"blocked":           "🕓",
	"idle":              "💤",
	"completed":         "✅",
	"limits_exceeded":   "🚫",
	"harness_error":     "⚠️",
	"quota_exhausted":   "🪫",
	"degenerate_output": "🔁",
	"stalled":           "⏳",
	"offline":           "📡",
}

func TestTelegramGlyphTables_MatchCanonicalWebTable(t *testing.T) {
	for state, want := range canonicalWebStateGlyphs {
		gotState, ok := stateEmoji[state]
		if !ok {
			t.Errorf("stateEmoji missing canonical state %q (want %q)", state, want)
		} else if gotState != want {
			t.Errorf("stateEmoji[%q] = %q, want %q", state, gotState, want)
		}

		if gotActivity := activityEmoji(state); gotActivity != want {
			t.Errorf("activityEmoji(%q) = %q, want %q", state, gotActivity, want)
		}
		if gotUpper := activityEmoji(strings.ToUpper(state)); gotUpper != want {
			t.Errorf("activityEmoji(%q) = %q, want %q", strings.ToUpper(state), gotUpper, want)
		}
	}

	for state := range stateEmoji {
		if _, ok := canonicalWebStateGlyphs[state]; !ok {
			t.Errorf("stateEmoji contains non-canonical state %q", state)
		}
	}

	if got := activityEmoji(""); got != "▶️" {
		t.Errorf("activityEmoji(\"\") = %q, want fallback ▶️", got)
	}
	if got := activityEmoji("unknown_state"); got != "▶️" {
		t.Errorf("activityEmoji(\"unknown_state\") = %q, want fallback ▶️", got)
	}
}

func TestStateLabel_CoversAllStateEmoji(t *testing.T) {
	for status, emoji := range stateEmoji {
		label, ok := stateLabel[status]
		if !ok || label == "" {
			t.Errorf("stateLabel missing entry for stateEmoji key %q", status)
			continue
		}
		if strings.Contains(label, "_") {
			t.Errorf("stateLabel[%q] = %q contains underscore", status, label)
		}

		card := FormatStateChangeCard(&messages.StructuredMessage{
			Version: messages.Version,
			Sender:  "agent:worker",
			Status:  status,
			Msg:     "status update",
		}, "worker")
		wantHeader := "<b>" + emoji + " worker — " + label + "</b>"
		if !strings.Contains(card, wantHeader) {
			t.Errorf("FormatStateChangeCard(%q) = %q, want header %q", status, card, wantHeader)
		}
	}

	for status := range stateLabel {
		if _, ok := stateEmoji[status]; !ok {
			t.Errorf("stateLabel contains key %q not present in stateEmoji", status)
		}
	}
}

func TestStateLabel_ExpectedLabels(t *testing.T) {
	wantLabels := map[string]string{
		// Phases
		"created":      "Created",
		"provisioning": "Provisioning",
		"cloning":      "Cloning",
		"starting":     "Starting",
		"running":      "Running",
		"stopping":     "Stopping",
		"stopped":      "Stopped",
		"suspended":    "Suspended",
		"error":        "Error",

		// Activities
		"initializing":      "Starting",
		"working":           "Working",
		"thinking":          "Thinking",
		"executing":         "Executing",
		"waiting_for_input": "Waiting for input",
		"blocked":           "Blocked",
		"idle":              "Idle",
		"completed":         "Completed",
		"limits_exceeded":   "Limits exceeded",
		"harness_error":     "Harness error",
		"quota_exhausted":   "Quota exhausted",
		"degenerate_output": "Degenerate output",
		"stalled":           "Stalled",
		"offline":           "Offline",
	}

	for status, want := range wantLabels {
		if got := stateLabel[status]; got != want {
			t.Errorf("stateLabel[%q] = %q, want %q", status, got, want)
		}
		card := FormatStateChangeCard(&messages.StructuredMessage{
			Version: messages.Version,
			Sender:  "agent:worker",
			Status:  status,
			Msg:     "update",
		}, "worker")
		wantHeader := "<b>" + stateEmoji[status] + " worker — " + want + "</b>"
		if !strings.Contains(card, wantHeader) {
			t.Errorf("FormatStateChangeCard(%q) = %q, want header %q", status, card, wantHeader)
		}
	}
}
