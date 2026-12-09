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

package discord

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func TestDiscord_DecisionFallbackRendering(t *testing.T) {
	singleBody, _ := messages.RenderDecisionFallback(
		"CI is green. Check **release_notes** and `input-needed`.",
		[]messages.Decision{
			{
				Key:             "ship_now",
				Question:        "Where should we deploy first? (@everyone <@12345>)",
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

	t.Run("single decision prompt preserves native Discord CommonMark and mention neutralization", func(t *testing.T) {
		msg := &messages.StructuredMessage{
			Version:   messages.Version,
			Sender:    "agent:release-bot",
			Recipient: "user:alice",
			Type:      messages.TypeDecisionPrompt,
			Msg:       singleBody,
		}
		got := FormatMessage(msg, "release-bot", "")
		want := "**release-bot**\n" + singleBody
		if got != want {
			t.Errorf("single decision mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
		for _, liveMention := range []string{"@everyone", "<@12345>"} {
			if strings.Contains(got, liveMention) {
				t.Errorf("Discord output leaked live mention %q:\n%s", liveMention, got)
			}
		}
	})

	t.Run("3-decision set prompt preserves native Discord CommonMark", func(t *testing.T) {
		msg := &messages.StructuredMessage{
			Version:   messages.Version,
			Sender:    "agent:release-bot",
			Recipient: "user:alice",
			Type:      messages.TypeDecisionPrompt,
			Msg:       setBody,
		}
		got := FormatMessage(msg, "release-bot", "")
		want := "**release-bot**\n" + setBody
		if got != want {
			t.Errorf("3-decision mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
	})
}
