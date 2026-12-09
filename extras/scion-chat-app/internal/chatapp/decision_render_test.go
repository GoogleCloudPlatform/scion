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

package chatapp

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/extras/scion-chat-app/internal/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func TestGChat_DecisionFallbackAndMarkdownRendering(t *testing.T) {
	st := newTestStore(t)
	if err := st.SetUserMapping(&state.UserMapping{
		PlatformUserID: "12345",
		Platform:       "googlechat",
		HubUserID:      "hub-user-1",
		HubUserEmail:   "alice@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("SetUserMapping: %v", err)
	}
	if err := st.SetSpaceLink(&state.SpaceLink{
		SpaceID:     "spaces/AAQAx",
		Platform:    "googlechat",
		ProjectID:   "project-abc",
		ProjectSlug: "my-project",
		LinkedBy:    "test",
	}); err != nil {
		t.Fatalf("SetSpaceLink: %v", err)
	}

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

	deliver := func(t *testing.T, msgType, body string) string {
		t.Helper()
		fm := &fakeMessenger{}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		relay := NewNotificationRelay(st, fm, log)
		broker := NewBrokerServer(relay.HandleBrokerMessage, log)
		if err := broker.Configure(map[string]string{"plugin_name": "googlechat"}); err != nil {
			t.Fatalf("Configure: %v", err)
		}
		err := broker.Publish(context.Background(), "scion.project.project-abc.user.hub-user-1.messages", &messages.StructuredMessage{
			Version:     messages.Version,
			Sender:      "agent:release-bot",
			Recipient:   "user:alice@example.com",
			RecipientID: "hub-user-1",
			Msg:         body,
			Type:        msgType,
			Conversation: &messages.Conversation{
				Surface: "native",
				Kind:    "direct",
			},
		})
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}
		if len(fm.messages) != 1 || fm.messages[0].Card == nil {
			t.Fatalf("expected 1 card message, got %d", len(fm.messages))
		}
		return fm.messages[0].Card.Sections[0].Widgets[0].Content
	}

	t.Run("single decision prompt", func(t *testing.T) {
		got := deliver(t, messages.TypeDecisionPrompt, singleBody)
		want := "CI is green. Check <b>release_notes</b> and input-needed.\n\n" +
			"<b>1 decision needed</b>\n\n" +
			"<b>ship_now.</b> Where should we deploy first? (@\u200beveryone &lt;\u200b!channel&gt;)\n" +
			"  1) Staging_env: Reuse input-needed flow <i>(recommended)</i>\n" +
			"  2) Canary\n" +
			"  - Custom: Specify target — <i>your own answer, in words</i>\n\n" +
			"<i>Answer in Scion: https://scion.example/projects/my-project/decisions/ship_now, or reply here and the agent will record your answer.</i>"
		if got != want {
			t.Errorf("single decision render mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
		for _, bad := range []string{"**", `\_`, "_(recommended)_", "@everyone", "<!channel>"} {
			if strings.Contains(got, bad) {
				t.Errorf("rendered body still contains %q:\n%s", bad, got)
			}
		}
	})

	t.Run("3-decision set prompt", func(t *testing.T) {
		got := deliver(t, messages.TypeDecisionPrompt, setBody)
		want := "Three rollout choices needed before release.\n\n" +
			"<b>3 decisions needed. Answer all of them together.</b>\n\n" +
			"<b>ship_now.</b> Deploy target?\n" +
			"  1) Staging <i>(recommended)</i>\n" +
			"  2) Canary\n\n" +
			"<b>use-new.</b> Run migrations?\n" +
			"  a) Yes\n" +
			"  b) No\n\n" +
			"<b>D3.</b> Notify channel?\n" +
			"  yes) Post summary\n" +
			"  no) Silent\n\n" +
			"<i>Answer all in Scion: https://scion.example/projects/my-project/decisions, or reply here with one line per decision (for example ship_now: 1 and use-new: a) and the agent will record your answers.</i>"
		if got != want {
			t.Errorf("3-decision render mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
		for _, bad := range []string{"**", `\_`, "_(recommended)_", "`"} {
			if strings.Contains(got, bad) {
				t.Errorf("rendered body still contains %q:\n%s", bad, got)
			}
		}
	})

	t.Run("ordinary agent markdown preserves user mention pill", func(t *testing.T) {
		got := deliver(t, messages.TypeInstruction, "Hi alice@example.com, **build_ok** and see [logs](https://ci.example/1).")
		want := `Hi <users/12345>, <b>build_ok</b> and see <a href="https://ci.example/1">logs</a>.`
		if got != want {
			t.Errorf("agent markdown mismatch:\ngot:  %q\nwant: %q", got, want)
		}
	})
}
