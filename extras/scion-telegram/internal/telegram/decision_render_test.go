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

func TestTelegram_DecisionFallbackAndMarkdownRendering(t *testing.T) {
	singleBody, _ := messages.RenderDecisionFallback(
		"CI is green. Check **release_notes** and `input-needed`.",
		[]messages.Decision{
			{
				Key:             "ship_now",
				Question:        "Where should we deploy first? (@everyone <!channel>)",
				DefaultChoiceID: "1",
				Choices: []messages.Choice{
					{ID: "1", Label: "Staging_env", Description: "Reuse `input-needed` flow"},
					{ID: "2", Label: "Canary"},
				},
				Other: &messages.OtherOption{Label: "Custom", Description: "Specify target"},
			},
		},
		"https://scion.example/projects/my-project/decisions/ship_now",
	)

	setBody, _ := messages.RenderDecisionFallback(
		"Three rollout choices needed before release.",
		[]messages.Decision{
			{
				Key:             "ship_now",
				Question:        "Deploy target?",
				DefaultChoiceID: "1",
				Choices:         []messages.Choice{{ID: "1", Label: "Staging"}, {ID: "2", Label: "Canary"}},
			},
			{
				Key:      "use-new",
				Question: "Run migrations?",
				Choices:  []messages.Choice{{ID: "a", Label: "Yes"}, {ID: "b", Label: "No"}},
			},
			{
				Key:      "D3",
				Question: "Notify channel?",
				Choices:  []messages.Choice{{ID: "yes", Label: "Post summary"}, {ID: "no", Label: "Silent"}},
			},
		},
		"https://scion.example/projects/my-project/decisions",
	)

	t.Run("single decision prompt via FormatMessage and FormatMessageV2", func(t *testing.T) {
		msg := &messages.StructuredMessage{
			Version:   messages.Version,
			Sender:    "agent:release-bot",
			Recipient: "user:alice",
			Type:      messages.TypeDecisionPrompt,
			Msg:       singleBody,
		}
		want := "🤖 release-bot\n\n" +
			"CI is green. Check release_notes and input-needed.\n\n" +
			"1 decision needed\n\n" +
			"ship_now. Where should we deploy first? (@\u200beveryone <\u200b!channel>)\n" +
			"  1) Staging_env: Reuse input-needed flow (recommended)\n" +
			"  2) Canary\n" +
			"  - Custom: Specify target — your own answer, in words\n\n" +
			"Answer in Scion: https://scion.example/projects/my-project/decisions/ship_now, or reply here and the agent will record your answer."

		for name, got := range map[string]string{
			"FormatMessage":   FormatMessage(msg),
			"FormatMessageV2": FormatMessageV2(msg, "release-bot"),
		} {
			if got != want {
				t.Errorf("%s single decision mismatch:\ngot:\n%s\n\nwant:\n%s", name, got, want)
			}
			for _, bad := range []string{"**", `\_`, "_(recommended)_", "*your own answer", "`", "@everyone", "<!channel>"} {
				if strings.Contains(got, bad) {
					t.Errorf("%s still contains %q:\n%s", name, bad, got)
				}
			}
		}
	})

	t.Run("3-decision set prompt via FormatMessageV2", func(t *testing.T) {
		msg := &messages.StructuredMessage{
			Version:   messages.Version,
			Sender:    "agent:release-bot",
			Recipient: "user:alice",
			Type:      messages.TypeDecisionPrompt,
			Msg:       setBody,
		}
		got := FormatMessageV2(msg, "release-bot")
		want := "🤖 release-bot\n\n" +
			"Three rollout choices needed before release.\n\n" +
			"3 decisions needed. Answer all of them together.\n\n" +
			"ship_now. Deploy target?\n" +
			"  1) Staging (recommended)\n" +
			"  2) Canary\n\n" +
			"use-new. Run migrations?\n" +
			"  a) Yes\n" +
			"  b) No\n\n" +
			"D3. Notify channel?\n" +
			"  yes) Post summary\n" +
			"  no) Silent\n\n" +
			"Answer all in Scion: https://scion.example/projects/my-project/decisions, or reply here with one line per decision (for example ship_now: 1 and use-new: a) and the agent will record your answers."
		if got != want {
			t.Errorf("3-decision mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
		for _, bad := range []string{"**", `\_`, "_(recommended)_", "`"} {
			if strings.Contains(got, bad) {
				t.Errorf("3-decision output still contains %q:\n%s", bad, got)
			}
		}
	})

	t.Run("ordinary agent markdown stripped cleanly on plain text", func(t *testing.T) {
		msg := &messages.StructuredMessage{
			Version: messages.Version,
			Sender:  "agent:release-bot",
			Type:    messages.TypeInstruction,
			Msg:     "## Summary\nDeployed **api_v2** with *zero* errors; see [logs](https://ci.example/1).",
		}
		got := FormatMessageV2(msg, "release-bot")
		want := "🤖 release-bot\n\nSummary\nDeployed api_v2 with zero errors; see logs (https://ci.example/1)."
		if got != want {
			t.Errorf("agent markdown mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
	})
}
