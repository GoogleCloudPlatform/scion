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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/extras/scion-chat-app/internal/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// TestHandleBrokerMessage_UserTopicAcceptance verifies that a user-targeted
// message is delivered on the canonical scion.project.* topic — the shape
// published by the hub — and that a scion.grove.*-prefixed topic delivers
// nothing, since it is not a project topic. A nil-error assertion alone
// would pass even if a delivery were silently dropped or an undelivered
// case were silently delivered, so each case asserts the exact delivery
// count.
func TestHandleBrokerMessage_UserTopicAcceptance(t *testing.T) {
	tests := []struct {
		name           string
		topic          string
		wantDeliveries int
	}{
		{"canonical", "scion.project.project-abc.user.hub-user-1.messages", 1},
		{"legacy prefix rejected", "scion.grove.project-abc.user.hub-user-1.messages", 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)

			if err := store.SetUserMapping(&state.UserMapping{
				PlatformUserID: "users/12345",
				Platform:       "googlechat",
				HubUserID:      "hub-user-1",
				HubUserEmail:   "test@example.com",
				RegisteredBy:   "auto",
			}); err != nil {
				t.Fatalf("setting user mapping: %v", err)
			}

			if err := store.SetSpaceLink(&state.SpaceLink{
				SpaceID:     "spaces/AAQAx",
				Platform:    "googlechat",
				ProjectID:   "project-abc",
				ProjectSlug: "my-project",
				LinkedBy:    "test",
			}); err != nil {
				t.Fatalf("setting space link: %v", err)
			}

			fm := &fakeMessenger{}
			log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
			relay := NewNotificationRelay(store, fm, log)

			msg := &messages.StructuredMessage{
				Sender:      "agent:test-agent",
				RecipientID: "hub-user-1",
				Msg:         "hello from agent",
				Type:        messages.TypeInstruction,
			}

			err := relay.HandleBrokerMessage(context.Background(), tc.topic, msg)
			if err != nil {
				t.Fatalf("expected nil error for topic %q, got: %v", tc.topic, err)
			}
			if len(fm.messages) != tc.wantDeliveries {
				t.Fatalf("topic %q: got %d deliveries, want %d", tc.topic, len(fm.messages), tc.wantDeliveries)
			}
		})
	}
}

// TestHandleBrokerMessage_IgnoredTopics verifies that unrecognized or
// malformed topics produce a nil error rather than being treated as a
// processing failure.
func TestHandleBrokerMessage_IgnoredTopics(t *testing.T) {
	log := slog.Default()
	relay := NewNotificationRelay(nil, nil, log)
	msg := &messages.StructuredMessage{Msg: "test"}

	topics := []string{
		"x",
		"scion.global.broadcast",
		"user.user-456.message", // old unprefixed format
	}

	for _, topic := range topics {
		t.Run(topic, func(t *testing.T) {
			err := relay.HandleBrokerMessage(context.Background(), topic, msg)
			if err != nil {
				t.Errorf("expected nil error for ignored topic %q, got: %v", topic, err)
			}
		})
	}
}

// fakeMessenger records SendMessage and SendCard calls for test assertions.
type fakeMessenger struct {
	messages []SendMessageRequest
}

func (f *fakeMessenger) SendMessage(_ context.Context, req SendMessageRequest) (string, error) {
	f.messages = append(f.messages, req)
	return "msg-1", nil
}

func (f *fakeMessenger) SendCard(_ context.Context, spaceID string, card Card) (string, error) {
	f.messages = append(f.messages, SendMessageRequest{SpaceID: spaceID, Card: &card})
	return "msg-1", nil
}
func (f *fakeMessenger) UpdateMessage(context.Context, string, SendMessageRequest) error { return nil }
func (f *fakeMessenger) OpenDialog(context.Context, string, Dialog) error                { return nil }
func (f *fakeMessenger) UpdateDialog(context.Context, string, Dialog) error              { return nil }
func (f *fakeMessenger) GetUser(context.Context, string) (*ChatUser, error)              { return nil, nil }
func (f *fakeMessenger) SetAgentIdentity(context.Context, AgentIdentity) error           { return nil }
func (f *fakeMessenger) UploadMedia(_ context.Context, _, _ string, _ io.Reader) (string, error) {
	return "uploaded-ref", nil
}

// newTestStore creates an ephemeral SQLite store in a temp directory.
func newTestStore(t *testing.T) *state.Store {
	t.Helper()
	dir := t.TempDir()
	s, err := state.New(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("creating test store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// TestHandleUserMessage_NoSubscriptionRequired verifies that a direct message
// from an agent to a user is delivered even when the user has zero subscriptions.
func TestHandleUserMessage_NoSubscriptionRequired(t *testing.T) {
	store := newTestStore(t)

	// Seed a user mapping and a space link but NO subscriptions.
	if err := store.SetUserMapping(&state.UserMapping{
		PlatformUserID: "users/12345",
		Platform:       "googlechat",
		HubUserID:      "hub-user-1",
		HubUserEmail:   "test@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("setting user mapping: %v", err)
	}

	if err := store.SetSpaceLink(&state.SpaceLink{
		SpaceID:     "spaces/AAQAx",
		Platform:    "googlechat",
		ProjectID:   "project-abc",
		ProjectSlug: "my-project",
		LinkedBy:    "test",
	}); err != nil {
		t.Fatalf("setting space link: %v", err)
	}

	fm := &fakeMessenger{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	relay := NewNotificationRelay(store, fm, log)

	msg := &messages.StructuredMessage{
		Sender:      "agent:simon",
		RecipientID: "hub-user-1",
		Msg:         "Here is the answer to your question.",
		Type:        messages.TypeInstruction,
	}

	err := relay.HandleBrokerMessage(context.Background(),
		"scion.project.project-abc.user.hub-user-1.messages", msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fm.messages) == 0 {
		t.Fatal("expected at least one message to be sent, got none — direct messages must not require subscriptions")
	}

	got := fm.messages[0]
	if got.SpaceID != "spaces/AAQAx" {
		t.Errorf("message sent to wrong space: got %q, want %q", got.SpaceID, "spaces/AAQAx")
	}
	if got.Card == nil {
		t.Fatal("expected a card in the message")
	}
	wantTitle := "\U0001F916 simon"
	if got.Card.Header.Title != wantTitle {
		t.Errorf("card title = %q, want %q", got.Card.Header.Title, wantTitle)
	}

	// @mentions should be in the text body, not inside the card
	if got.Text != "<users/12345>" {
		t.Errorf("text body = %q, want @mention %q", got.Text, "<users/12345>")
	}

	// Card should have no action buttons
	if len(got.Card.Actions) != 0 {
		t.Errorf("expected no card actions, got %d", len(got.Card.Actions))
	}
}

// TestHandleUserMessage_RoutesNonInstructionToNotification verifies that
// state-change and input-needed messages on the user topic are rendered as
// notification cards (via handleAgentNotification) rather than as direct
// agent response cards. Only explicit instruction messages should use the
// direct-message card format.
func TestHandleUserMessage_RoutesNonInstructionToNotification(t *testing.T) {
	store := newTestStore(t)

	if err := store.SetUserMapping(&state.UserMapping{
		PlatformUserID: "users/12345",
		Platform:       "googlechat",
		HubUserID:      "hub-user-1",
		HubUserEmail:   "test@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("setting user mapping: %v", err)
	}

	if err := store.SetSpaceLink(&state.SpaceLink{
		SpaceID:     "spaces/AAQAx",
		Platform:    "googlechat",
		ProjectID:   "project-abc",
		ProjectSlug: "my-project",
		LinkedBy:    "test",
	}); err != nil {
		t.Fatalf("setting space link: %v", err)
	}

	fm := &fakeMessenger{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	relay := NewNotificationRelay(store, fm, log)

	for _, tc := range []struct {
		name    string
		msgType string
	}{
		{"state-change", messages.TypeStateChange},
		{"input-needed", messages.TypeInputNeeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fm.messages = nil
			msg := &messages.StructuredMessage{
				Sender:      "agent:simon",
				RecipientID: "hub-user-1",
				Msg:         "agent COMPLETED its task",
				Type:        tc.msgType,
			}

			err := relay.HandleBrokerMessage(context.Background(),
				"scion.project.project-abc.user.hub-user-1.messages", msg)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(fm.messages) == 0 {
				t.Fatal("expected a notification card to be sent")
			}

			got := fm.messages[0]
			if got.SpaceID != "spaces/AAQAx" {
				t.Errorf("message sent to wrong space: got %q, want %q", got.SpaceID, "spaces/AAQAx")
			}
			if got.Card == nil {
				t.Fatal("expected a card in the message")
			}
			// Notification cards include a subtitle with the activity status,
			// unlike direct-message cards which only have the agent name.
			if got.Card.Header.Subtitle == "" {
				t.Error("expected notification card to have a subtitle with activity status")
			}
		})
	}
}

// The retired assistant-reply mirror carries one user's turn text. An older
// hub may still forward it; it must not reach any space or user.
func TestHandleUserMessage_DiscardsRetiredAssistantReply(t *testing.T) {
	store := newTestStore(t)
	if err := store.SetUserMapping(&state.UserMapping{
		PlatformUserID: "users/12345",
		Platform:       "googlechat",
		HubUserID:      "hub-user-1",
		HubUserEmail:   "test@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("setting user mapping: %v", err)
	}
	if err := store.SetSpaceLink(&state.SpaceLink{
		SpaceID:     "spaces/AAQAx",
		Platform:    "googlechat",
		ProjectID:   "project-abc",
		ProjectSlug: "my-project",
		LinkedBy:    "test",
	}); err != nil {
		t.Fatalf("setting space link: %v", err)
	}

	fm := &fakeMessenger{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	relay := NewNotificationRelay(store, fm, log)

	msg := &messages.StructuredMessage{
		Sender:      "agent:simon",
		RecipientID: "hub-user-1",
		Msg:         "private end-of-turn text",
		Type:        messages.TypeAssistantReply,
	}
	if err := relay.HandleBrokerMessage(context.Background(),
		"scion.project.project-abc.user.hub-user-1.messages", msg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fm.messages) != 0 {
		t.Fatalf("assistant-reply must be discarded, got %d message(s) sent (first to %q)",
			len(fm.messages), fm.messages[0].SpaceID)
	}
}

func TestExtractActivity_UsesStatusField(t *testing.T) {
	tests := []struct {
		name    string
		msg     *messages.StructuredMessage
		wantAct string
	}{
		{
			name:    "status field takes precedence over content",
			msg:     &messages.StructuredMessage{Msg: "agent COMPLETED something", Status: "ERROR"},
			wantAct: "ERROR",
		},
		{
			name:    "status field normalized to uppercase",
			msg:     &messages.StructuredMessage{Msg: "some message", Status: "stalled"},
			wantAct: "STALLED",
		},
		{
			name:    "falls back to content matching when status empty",
			msg:     &messages.StructuredMessage{Msg: "agent has COMPLETED"},
			wantAct: "COMPLETED",
		},
		{
			name:    "falls back to type when no content match",
			msg:     &messages.StructuredMessage{Msg: "some generic message", Type: messages.TypeInputNeeded},
			wantAct: "WAITING_FOR_INPUT",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractActivity(tc.msg)
			if got != tc.wantAct {
				t.Errorf("extractActivity() = %q, want %q", got, tc.wantAct)
			}
		})
	}
}

// --- resolveOutboundMentions tests ---

func TestResolveOutboundMentions(t *testing.T) {
	store := newTestStore(t)

	// Seed user mappings for known emails.
	// PlatformUserID is the raw ID; resolveOutboundMentions wraps it as <users/ID>.
	if err := store.SetUserMapping(&state.UserMapping{
		PlatformUserID: "ALICE123",
		Platform:       "googlechat",
		HubUserID:      "hub-alice",
		HubUserEmail:   "alice@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("setting user mapping: %v", err)
	}
	if err := store.SetUserMapping(&state.UserMapping{
		PlatformUserID: "BOB456",
		Platform:       "googlechat",
		HubUserID:      "hub-bob",
		HubUserEmail:   "bob@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("setting user mapping: %v", err)
	}

	log := slog.Default()
	relay := NewNotificationRelay(store, nil, log)

	tests := []struct {
		name string
		text string
		want string
	}{
		{
			name: "empty string",
			text: "",
			want: "",
		},
		{
			name: "no emails in text",
			text: "just a normal message with no emails",
			want: "just a normal message with no emails",
		},
		{
			name: "mapped email replaced",
			text: "Hey alice@example.com can you review?",
			want: "Hey <users/ALICE123> can you review?",
		},
		{
			name: "unmapped email left as-is",
			text: "Hey unknown@nowhere.org can you review?",
			want: "Hey unknown@nowhere.org can you review?",
		},
		{
			name: "multiple emails in one message",
			text: "CC alice@example.com and bob@example.com for this",
			want: "CC <users/ALICE123> and <users/BOB456> for this",
		},
		{
			name: "mixed mapped and unmapped emails",
			text: "alice@example.com and nobody@other.com",
			want: "<users/ALICE123> and nobody@other.com",
		},
		{
			name: "user: prefix stripped and resolved",
			text: "message to user:alice@example.com about the build",
			want: "message to <users/ALICE123> about the build",
		},
		{
			name: "email inside URL path skipped (preceded by /)",
			text: "see https://example.com/alice@example.com/profile",
			want: "see https://example.com/alice@example.com/profile",
		},
		{
			name: "email inside URL skipped (preceded by :)",
			text: "check mailto:alice@example.com for details",
			want: "check mailto:alice@example.com for details",
		},
		{
			name: "email followed by slash skipped",
			text: "the path alice@example.com/ is a directory",
			want: "the path alice@example.com/ is a directory",
		},
		{
			name: "email at start of string resolved",
			text: "alice@example.com is the lead",
			want: "<users/ALICE123> is the lead",
		},
		{
			name: "email at end of string resolved",
			text: "send it to alice@example.com",
			want: "send it to <users/ALICE123>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := relay.resolveOutboundMentions(tc.text)
			if got != tc.want {
				t.Errorf("resolveOutboundMentions(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

// --- handleFilteredMessage / observe mode tests ---

func TestHandleFilteredMessage_AgentToAgent(t *testing.T) {
	store := newTestStore(t)

	msg := &messages.StructuredMessage{
		Sender:    "agent:deploy-agent",
		Recipient: "agent:review-agent",
		Msg:       "I finished the deploy.",
		Type:      messages.TypeInstruction,
	}

	tests := []struct {
		name             string
		showAgentToAgent bool
		wantMessages     int
	}{
		{
			name:             "ShowAgentToAgent false filters out message",
			showAgentToAgent: false,
			wantMessages:     0,
		},
		{
			name:             "ShowAgentToAgent true passes message through",
			showAgentToAgent: true,
			wantMessages:     1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.SetSpaceLink(&state.SpaceLink{
				SpaceID:          "spaces/observe-test",
				Platform:         "googlechat",
				ProjectID:        "proj-1",
				ProjectSlug:      "my-project",
				LinkedBy:         "test",
				ShowAgentToAgent: tc.showAgentToAgent,
				ShowStateChanges: true,
			}); err != nil {
				t.Fatalf("setting space link: %v", err)
			}

			fm := &fakeMessenger{}
			log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
			relay := NewNotificationRelay(store, fm, log)

			err := relay.handleFilteredMessage(context.Background(), "proj-1", msg, true, false)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(fm.messages) != tc.wantMessages {
				t.Errorf("expected %d messages, got %d", tc.wantMessages, len(fm.messages))
			}

			if tc.wantMessages > 0 {
				got := fm.messages[0]
				if got.Card == nil {
					t.Fatal("expected a card in the observed message")
				}
				if !strings.Contains(got.Card.Header.Subtitle, "observe mode") {
					t.Errorf("expected observe mode subtitle, got %q", got.Card.Header.Subtitle)
				}
			}
		})
	}
}

func TestHandleFilteredMessage_StateChange(t *testing.T) {
	store := newTestStore(t)

	msg := &messages.StructuredMessage{
		Sender: "agent:deploy-agent",
		Msg:    "Agent status changed to COMPLETED",
		Type:   messages.TypeStateChange,
		Status: "completed",
	}

	tests := []struct {
		name             string
		showStateChanges bool
		wantMessages     int
	}{
		{
			name:             "ShowStateChanges false filters out message",
			showStateChanges: false,
			wantMessages:     0,
		},
		{
			name:             "ShowStateChanges true passes message through",
			showStateChanges: true,
			wantMessages:     1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.SetSpaceLink(&state.SpaceLink{
				SpaceID:          "spaces/state-test",
				Platform:         "googlechat",
				ProjectID:        "proj-2",
				ProjectSlug:      "my-project",
				LinkedBy:         "test",
				ShowAgentToAgent: false,
				ShowStateChanges: tc.showStateChanges,
			}); err != nil {
				t.Fatalf("setting space link: %v", err)
			}

			fm := &fakeMessenger{}
			log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
			relay := NewNotificationRelay(store, fm, log)

			err := relay.handleFilteredMessage(context.Background(), "proj-2", msg, false, true)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(fm.messages) != tc.wantMessages {
				t.Errorf("expected %d messages, got %d", tc.wantMessages, len(fm.messages))
			}
		})
	}
}

func TestHandleBrokerMessage_UserTargetedAlwaysPassesThrough(t *testing.T) {
	store := newTestStore(t)

	// Set up a space with observe mode and state changes both disabled.
	if err := store.SetUserMapping(&state.UserMapping{
		PlatformUserID: "users/999",
		Platform:       "googlechat",
		HubUserID:      "hub-user-9",
		HubUserEmail:   "user9@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("setting user mapping: %v", err)
	}
	if err := store.SetSpaceLink(&state.SpaceLink{
		SpaceID:          "spaces/all-off",
		Platform:         "googlechat",
		ProjectID:        "proj-3",
		ProjectSlug:      "my-project",
		LinkedBy:         "test",
		ShowAgentToAgent: false,
		ShowStateChanges: false,
	}); err != nil {
		t.Fatalf("setting space link: %v", err)
	}

	fm := &fakeMessenger{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	relay := NewNotificationRelay(store, fm, log)

	msg := &messages.StructuredMessage{
		Sender:      "agent:test-agent",
		RecipientID: "hub-user-9",
		Msg:         "Here is your answer.",
		Type:        messages.TypeInstruction,
	}

	// User-targeted topic should always pass through regardless of filter settings.
	err := relay.HandleBrokerMessage(context.Background(),
		"scion.project.proj-3.user.hub-user-9.messages", msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fm.messages) == 0 {
		t.Fatal("user-targeted message must always pass through, regardless of observe/state settings")
	}
}

func TestHandleFilteredMessage_UnlinkedProjectDropped(t *testing.T) {
	store := newTestStore(t)

	// Space is linked to proj-A, but message is for proj-B.
	if err := store.SetSpaceLink(&state.SpaceLink{
		SpaceID:          "spaces/linked-a",
		Platform:         "googlechat",
		ProjectID:        "proj-A",
		ProjectSlug:      "project-a",
		LinkedBy:         "test",
		ShowAgentToAgent: true,
		ShowStateChanges: true,
	}); err != nil {
		t.Fatalf("setting space link: %v", err)
	}

	fm := &fakeMessenger{}
	log := slog.Default()
	relay := NewNotificationRelay(store, fm, log)

	msg := &messages.StructuredMessage{
		Sender:    "agent:deploy",
		Recipient: "agent:review",
		Msg:       "hello",
	}

	// Send for proj-B — no space is linked to it.
	err := relay.handleFilteredMessage(context.Background(), "proj-B", msg, true, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fm.messages) != 0 {
		t.Errorf("expected no messages for unlinked project, got %d", len(fm.messages))
	}
}

func TestNotificationStyle_WaitingForInputHeader(t *testing.T) {
	header, style := notificationStyle("WAITING_FOR_INPUT")
	if header != "Waiting on Parent" {
		t.Errorf("header = %q, want %q", header, "Waiting on Parent")
	}
	if style.icon != "\u231b" {
		t.Errorf("icon = %q, want %q", style.icon, "\u231b")
	}
}

// TestHandleUserMessage_DecisionPromptDeliveredAsAgentDM verifies ptone/scion#7794:
// decision-prompt messages (single and 3-decision set, rendered via
// messages.RenderDecisionFallback) are delivered through the hub-to-chat path
// like agent DMs (direct-message card format, @mention of the recipient, and
// thread routing) rather than broadcast as "INFO" notifications.
func TestHandleUserMessage_DecisionPromptDeliveredAsAgentDM(t *testing.T) {
	store := newTestStore(t)

	if err := store.SetUserMapping(&state.UserMapping{
		PlatformUserID: "users/12345",
		Platform:       "googlechat",
		HubUserID:      "hub-user-1",
		HubUserEmail:   "alice@example.com",
		RegisteredBy:   "auto",
	}); err != nil {
		t.Fatalf("setting user mapping: %v", err)
	}

	if err := store.SetSpaceLink(&state.SpaceLink{
		SpaceID:     "spaces/AAQAx",
		Platform:    "googlechat",
		ProjectID:   "project-abc",
		ProjectSlug: "my-project",
		LinkedBy:    "test",
	}); err != nil {
		t.Fatalf("setting space link: %v", err)
	}

	singleDecision := []messages.Decision{
		{
			Key:             "D234",
			Question:        "Where should we deploy first?",
			DefaultChoiceID: "1",
			Choices: []messages.Choice{
				{ID: "1", Label: "Staging", Description: "Runs full integration suite"},
				{ID: "2", Label: "Canary", Description: "5% production traffic"},
			},
		},
	}
	threeDecisions := []messages.Decision{
		{
			Key:             "D1",
			Question:        "Deploy target?",
			DefaultChoiceID: "1",
			Choices: []messages.Choice{
				{ID: "1", Label: "Staging"},
				{ID: "2", Label: "Canary"},
			},
		},
		{
			Key:      "D2",
			Question: "Run database migrations before rollout?",
			Choices: []messages.Choice{
				{ID: "a", Label: "Yes"},
				{ID: "b", Label: "No"},
			},
		},
		{
			Key:      "D3",
			Question: "Notify release channel?",
			Choices: []messages.Choice{
				{ID: "yes", Label: "Post summary"},
				{ID: "no", Label: "Silent"},
			},
		},
	}

	singleBody, _ := messages.RenderDecisionFallback(
		"CI is green. Ready to ship.",
		singleDecision,
		"https://scion.example/projects/my-project/decisions/D234",
	)
	setBody, _ := messages.RenderDecisionFallback(
		"Three rollout choices needed before release.",
		threeDecisions,
		"https://scion.example/projects/my-project/decisions",
	)

	tests := []struct {
		name         string
		body         string
		conv         *messages.Conversation
		wantThreadID string
		wantContains []string
	}{
		{
			name: "single decision DM unthreaded",
			body: singleBody,
			conv: &messages.Conversation{
				Surface: "native",
				Kind:    "direct",
			},
			wantThreadID: "",
			wantContains: []string{"<b>1 decision needed</b>", "<b>D234.</b>", "Staging", "Canary", "<i>(recommended)</i>"},
		},
		{
			name: "3-decision set in gchat thread",
			body: setBody,
			conv: &messages.Conversation{
				Surface:     "gchat",
				Kind:        "group",
				ExternalRef: "spaces/AAQAx/threads/t-decisions-set",
				ParentRef:   "spaces/AAQAx",
			},
			wantThreadID: "spaces/AAQAx/threads/t-decisions-set",
			wantContains: []string{"<b>3 decisions needed. Answer all of them together.</b>", "<b>D1.</b>", "<b>D2.</b>", "<b>D3.</b>"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fm := &fakeMessenger{}
			log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
			relay := NewNotificationRelay(store, fm, log)
			broker := NewBrokerServer(relay.HandleBrokerMessage, log)
			if err := broker.Configure(map[string]string{"plugin_name": "googlechat"}); err != nil {
				t.Fatalf("Configure: %v", err)
			}

			msg := &messages.StructuredMessage{
				Version:      messages.Version,
				Sender:       "agent:release-bot",
				Recipient:    "user:alice@example.com",
				RecipientID:  "hub-user-1",
				Msg:          tc.body,
				Type:         messages.TypeDecisionPrompt,
				Conversation: tc.conv,
			}

			err := broker.Publish(context.Background(),
				"scion.project.project-abc.user.hub-user-1.messages", msg)
			if err != nil {
				t.Fatalf("Publish: %v", err)
			}

			if len(fm.messages) != 1 {
				t.Fatalf("got %d delivered messages, want 1", len(fm.messages))
			}

			got := fm.messages[0]
			if got.SpaceID != "spaces/AAQAx" {
				t.Errorf("SpaceID = %q, want %q", got.SpaceID, "spaces/AAQAx")
			}
			if got.ThreadID != tc.wantThreadID {
				t.Errorf("ThreadID = %q, want %q", got.ThreadID, tc.wantThreadID)
			}
			if got.Text != "<users/12345>" {
				t.Errorf("Text = %q, want @mention %q", got.Text, "<users/12345>")
			}
			if got.Card == nil {
				t.Fatal("expected a Card in the delivered message")
			}
			if got.Card.Header.Title != "\U0001F916 release-bot" {
				t.Errorf("Card.Header.Title = %q, want %q", got.Card.Header.Title, "\U0001F916 release-bot")
			}
			if got.Card.Header.Subtitle != "" {
				t.Errorf("Card.Header.Subtitle = %q, want empty (DM card, not INFO notification)", got.Card.Header.Subtitle)
			}
			if len(got.Card.Actions) != 0 {
				t.Errorf("expected no notification action buttons, got %d", len(got.Card.Actions))
			}
			if len(got.Card.Sections) == 0 || len(got.Card.Sections[0].Widgets) == 0 {
				t.Fatal("expected card section widget with rendered decision body")
			}
			content := got.Card.Sections[0].Widgets[0].Content
			for _, sub := range tc.wantContains {
				if !strings.Contains(content, sub) {
					t.Errorf("card body missing %q:\n%s", sub, content)
				}
			}
			t.Logf("transcript [%s]: space=%s thread=%q text=%q title=%q\n%s",
				tc.name, got.SpaceID, got.ThreadID, got.Text, got.Card.Header.Title, content)
		})
	}
}

// TestHandleUserMessage_ThreadConversationRelayed verifies ptone/scion#7795:
// thread/group conversation messages (with empty RecipientID or non-user
// thread:/conv: recipients) are relayed to the mapped space and thread rather
// than silently dropped, for both instruction and decision-prompt messages.
func TestHandleUserMessage_ThreadConversationRelayed(t *testing.T) {
	store := newTestStore(t)

	// Link two spaces to the same project so we verify mapped-space targeting
	// vs project-wide fallback for native threads.
	for _, spaceID := range []string{"spaces/AAQAx", "spaces/BBQBz"} {
		if err := store.SetSpaceLink(&state.SpaceLink{
			SpaceID:     spaceID,
			Platform:    "googlechat",
			ProjectID:   "project-abc",
			ProjectSlug: "my-project",
			LinkedBy:    "test",
		}); err != nil {
			t.Fatalf("setting space link %s: %v", spaceID, err)
		}
	}

	decisionBody, _ := messages.RenderDecisionFallback(
		"Need a team call on caching.",
		[]messages.Decision{
			{
				Key:      "D99",
				Question: "Which cache backend?",
				Choices: []messages.Choice{
					{ID: "1", Label: "Redis"},
					{ID: "2", Label: "In-memory"},
				},
			},
		},
		"",
	)

	tests := []struct {
		name          string
		topic         string
		msg           *messages.StructuredMessage
		wantSpaces    []string
		wantThreadID  string
		wantThreadKey string
	}{
		{
			name:  "thread-addressed instruction with empty RecipientID routes to mapped space and thread",
			topic: "scion.project.project-abc.user.thread-1.messages",
			msg: &messages.StructuredMessage{
				Version:        messages.Version,
				Sender:         "agent:coder",
				Recipient:      "thread:spaces/AAQAx/threads/t-group-1",
				RecipientID:    "",
				Msg:            "Build succeeded in thread.",
				Type:           messages.TypeInstruction,
				ConversationID: "conv-gchat-1",
				Conversation: &messages.Conversation{
					Surface:     "gchat",
					Kind:        "group",
					ExternalRef: "spaces/AAQAx/threads/t-group-1",
					ParentRef:   "spaces/AAQAx",
				},
			},
			wantSpaces:   []string{"spaces/AAQAx"},
			wantThreadID: "spaces/AAQAx/threads/t-group-1",
		},
		{
			name:  "thread-addressed decision-prompt with empty RecipientID routes to mapped space and thread",
			topic: "scion.project.project-abc.user.thread-2.messages",
			msg: &messages.StructuredMessage{
				Version:        messages.Version,
				Sender:         "agent:coder",
				Recipient:      "thread:spaces/AAQAx/threads/t-group-2",
				RecipientID:    "",
				Msg:            decisionBody,
				Type:           messages.TypeDecisionPrompt,
				ConversationID: "conv-gchat-2",
				Conversation: &messages.Conversation{
					Surface:     "gchat",
					Kind:        "group",
					ExternalRef: "spaces/AAQAx/threads/t-group-2",
					ParentRef:   "spaces/AAQAx",
				},
			},
			wantSpaces:   []string{"spaces/AAQAx"},
			wantThreadID: "spaces/AAQAx/threads/t-group-2",
		},
		{
			name:  "hub-populated thread RecipientID routes to mapped space without user mapping",
			topic: "scion.project.project-abc.user.conv-gchat-3.messages",
			msg: &messages.StructuredMessage{
				Version:        messages.Version,
				Sender:         "agent:coder",
				Recipient:      "thread:spaces/AAQAx/threads/t-group-3",
				RecipientID:    "spaces/AAQAx/threads/t-group-3",
				Msg:            "Hub-populated thread recipient message.",
				Type:           messages.TypeInstruction,
				ConversationID: "conv-gchat-3",
				Conversation: &messages.Conversation{
					Surface:     "gchat",
					Kind:        "group",
					ExternalRef: "spaces/AAQAx/threads/t-group-3",
					ParentRef:   "spaces/AAQAx",
				},
			},
			wantSpaces:   []string{"spaces/AAQAx"},
			wantThreadID: "spaces/AAQAx/threads/t-group-3",
		},
		{
			name:  "native conv:<uuid> group thread relays to project linked spaces with ThreadKey",
			topic: "scion.project.project-abc.user.conv-uuid-1.messages",
			msg: &messages.StructuredMessage{
				Version:        messages.Version,
				Sender:         "agent:coder",
				Recipient:      "conv:conv-uuid-1",
				RecipientID:    "",
				Msg:            "Update in native project conversation.",
				Type:           messages.TypeInstruction,
				ConversationID: "conv-uuid-1",
				Conversation: &messages.Conversation{
					Surface: "native",
					Kind:    "group",
				},
			},
			wantSpaces:    []string{"spaces/AAQAx", "spaces/BBQBz"},
			wantThreadKey: "conv-uuid-1",
		},
		{
			name:  "native #topic thread relays to project linked spaces with ThreadKey",
			topic: "scion.project.project-abc.user.deploy-topic.messages",
			msg: &messages.StructuredMessage{
				Version:        messages.Version,
				Sender:         "agent:coder",
				Recipient:      "thread:deploy-topic",
				RecipientID:    "",
				Msg:            decisionBody,
				Type:           messages.TypeDecisionPrompt,
				ConversationID: "conv-topic-1",
				Conversation: &messages.Conversation{
					Surface: "native",
					Kind:    "group",
				},
			},
			wantSpaces:    []string{"spaces/AAQAx", "spaces/BBQBz"},
			wantThreadKey: "conv-topic-1",
		},
		{
			name:  "thread for unlinked space is not delivered to other linked spaces",
			topic: "scion.project.project-abc.user.thread-unlinked.messages",
			msg: &messages.StructuredMessage{
				Version:        messages.Version,
				Sender:         "agent:coder",
				Recipient:      "thread:spaces/UNLINKED/threads/t-1",
				RecipientID:    "",
				Msg:            "Should not leak to other spaces.",
				Type:           messages.TypeInstruction,
				ConversationID: "conv-unlinked",
				Conversation: &messages.Conversation{
					Surface:     "gchat",
					Kind:        "group",
					ExternalRef: "spaces/UNLINKED/threads/t-1",
					ParentRef:   "spaces/UNLINKED",
				},
			},
			wantSpaces: nil,
		},
		{
			name:  "empty RecipientID with no thread or conversation is dropped",
			topic: "scion.project.project-abc.user.unknown.messages",
			msg: &messages.StructuredMessage{
				Version:     messages.Version,
				Sender:      "agent:coder",
				RecipientID: "",
				Msg:         "Unaddressed message.",
				Type:        messages.TypeInstruction,
			},
			wantSpaces: nil,
		},
		{
			name:  "unmapped direct user DM is still dropped",
			topic: "scion.project.project-abc.user.hub-user-unmapped.messages",
			msg: &messages.StructuredMessage{
				Version:        messages.Version,
				Sender:         "agent:coder",
				Recipient:      "user:bob@example.com",
				RecipientID:    "hub-user-unmapped",
				Msg:            "Private DM to unmapped user.",
				Type:           messages.TypeDecisionPrompt,
				ConversationID: "conv-dm-unmapped",
				Conversation: &messages.Conversation{
					Surface: "native",
					Kind:    "direct",
				},
			},
			wantSpaces: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fm := &fakeMessenger{}
			log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
			relay := NewNotificationRelay(store, fm, log)
			broker := NewBrokerServer(relay.HandleBrokerMessage, log)
			if err := broker.Configure(map[string]string{"plugin_name": "googlechat"}); err != nil {
				t.Fatalf("Configure: %v", err)
			}

			if err := broker.Publish(context.Background(), tc.topic, tc.msg); err != nil {
				t.Fatalf("Publish: %v", err)
			}

			if len(fm.messages) != len(tc.wantSpaces) {
				t.Fatalf("got %d delivered messages, want %d (messages: %+v)", len(fm.messages), len(tc.wantSpaces), fm.messages)
			}

			gotSpaces := make(map[string]bool, len(fm.messages))
			for _, got := range fm.messages {
				gotSpaces[got.SpaceID] = true
				if got.ThreadID != tc.wantThreadID {
					t.Errorf("space %s: ThreadID = %q, want %q", got.SpaceID, got.ThreadID, tc.wantThreadID)
				}
				if got.ThreadKey != tc.wantThreadKey {
					t.Errorf("space %s: ThreadKey = %q, want %q", got.SpaceID, got.ThreadKey, tc.wantThreadKey)
				}
				if got.Text != "" {
					t.Errorf("space %s: expected empty Text (no direct recipient mention), got %q", got.SpaceID, got.Text)
				}
				if got.Card == nil {
					t.Fatalf("space %s: expected Card", got.SpaceID)
				}
				if got.Card.Header.Title != "\U0001F916 coder" {
					t.Errorf("space %s: Card.Header.Title = %q, want %q", got.SpaceID, got.Card.Header.Title, "\U0001F916 coder")
				}
				if got.Card.Header.Subtitle != "" {
					t.Errorf("space %s: Card.Header.Subtitle = %q, want empty", got.SpaceID, got.Card.Header.Subtitle)
				}
			}
			for _, wantSpace := range tc.wantSpaces {
				if !gotSpaces[wantSpace] {
					t.Errorf("expected delivery to space %q, got spaces %v", wantSpace, gotSpaces)
				}
			}
		})
	}
}

// TestHandleUserMessage_OversizeAttachmentFollowsThreadTarget verifies that
// oversize-attachment error cards follow the same space and thread targeting
// as the message they belong to: in a two-space project, a thread-bound message
// posts its error card only to the mapped space and thread, and an unlinked
// thread space emits no error card to unrelated linked spaces.
func TestHandleUserMessage_OversizeAttachmentFollowsThreadTarget(t *testing.T) {
	home := useLocalSharedDirs(t)
	writeTestFile(t, filepath.Join(localSharedDir(home, "scratchpad"), "huge.bin"), MaxAttachmentSize+1)

	store := newTestStore(t)
	for _, spaceID := range []string{"spaces/AAQAx", "spaces/BBQBz"} {
		if err := store.SetSpaceLink(&state.SpaceLink{
			SpaceID:     spaceID,
			Platform:    "googlechat",
			ProjectID:   sharedDirTestProjectID,
			ProjectSlug: "my-project",
			LinkedBy:    "test",
		}); err != nil {
			t.Fatalf("setting space link %s: %v", spaceID, err)
		}
	}

	t.Run("mapped thread space receives error card in same space and thread only", func(t *testing.T) {
		fm := &fakeMessenger{}
		log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
		relay := NewNotificationRelay(store, fm, log)
		broker := NewBrokerServer(relay.HandleBrokerMessage, log)
		if err := broker.Configure(map[string]string{"plugin_name": "googlechat"}); err != nil {
			t.Fatalf("Configure: %v", err)
		}

		msg := &messages.StructuredMessage{
			Version:        messages.Version,
			Sender:         "agent:coder",
			Recipient:      "thread:spaces/AAQAx/threads/t-oversize",
			RecipientID:    "",
			Msg:            "Attached report.",
			Type:           messages.TypeInstruction,
			Attachments:    []string{"/scion-volumes/scratchpad/huge.bin"},
			ConversationID: "conv-oversize-1",
			Conversation: &messages.Conversation{
				Surface:     "gchat",
				Kind:        "group",
				ExternalRef: "spaces/AAQAx/threads/t-oversize",
				ParentRef:   "spaces/AAQAx",
			},
		}

		topic := "scion.project." + sharedDirTestProjectID + ".user.thread-oversize.messages"
		if err := broker.Publish(context.Background(), topic, msg); err != nil {
			t.Fatalf("Publish: %v", err)
		}

		// Expect 2 sends to spaces/AAQAx in thread t-oversize: the oversize error card and the message card.
		if len(fm.messages) != 2 {
			t.Fatalf("got %d sends, want 2 (oversize error card + message card); sends=%+v", len(fm.messages), fm.messages)
		}
		var sawErrorCard, sawAgentCard bool
		for _, got := range fm.messages {
			if got.SpaceID != "spaces/AAQAx" {
				t.Errorf("SpaceID = %q, want %q (must not leak to other linked spaces)", got.SpaceID, "spaces/AAQAx")
			}
			if got.ThreadID != "spaces/AAQAx/threads/t-oversize" {
				t.Errorf("ThreadID = %q, want %q", got.ThreadID, "spaces/AAQAx/threads/t-oversize")
			}
			if got.Card == nil {
				t.Fatal("expected Card")
			}
			if strings.Contains(got.Card.Header.Title, "Attachment Too Large") {
				sawErrorCard = true
			}
			if got.Card.Header.Title == "\U0001F916 coder" {
				sawAgentCard = true
			}
		}
		if !sawErrorCard {
			t.Error("expected oversize attachment error card in mapped space and thread")
		}
		if !sawAgentCard {
			t.Error("expected agent message card in mapped space and thread")
		}
	})

	t.Run("unlinked thread space emits no oversize error card to other linked spaces", func(t *testing.T) {
		fm := &fakeMessenger{}
		log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
		relay := NewNotificationRelay(store, fm, log)
		broker := NewBrokerServer(relay.HandleBrokerMessage, log)
		if err := broker.Configure(map[string]string{"plugin_name": "googlechat"}); err != nil {
			t.Fatalf("Configure: %v", err)
		}

		msg := &messages.StructuredMessage{
			Version:        messages.Version,
			Sender:         "agent:coder",
			Recipient:      "thread:spaces/UNLINKED/threads/t-oversize",
			RecipientID:    "",
			Msg:            "Attached report.",
			Type:           messages.TypeInstruction,
			Attachments:    []string{"/scion-volumes/scratchpad/huge.bin"},
			ConversationID: "conv-oversize-unlinked",
			Conversation: &messages.Conversation{
				Surface:     "gchat",
				Kind:        "group",
				ExternalRef: "spaces/UNLINKED/threads/t-oversize",
				ParentRef:   "spaces/UNLINKED",
			},
		}

		topic := "scion.project." + sharedDirTestProjectID + ".user.thread-oversize-unlinked.messages"
		if err := broker.Publish(context.Background(), topic, msg); err != nil {
			t.Fatalf("Publish: %v", err)
		}

		if len(fm.messages) != 0 {
			t.Fatalf("got %d sends for unlinked space, want 0; sends=%+v", len(fm.messages), fm.messages)
		}
	})
}

// TestHandleBrokerMessage_NilUserMessage verifies that a direct
// HandleBrokerMessage call on a user topic with a nil StructuredMessage
// returns nil without panicking or sending anything.
func TestHandleBrokerMessage_NilUserMessage(t *testing.T) {
	fm := &fakeMessenger{}
	relay := NewNotificationRelay(newTestStore(t), fm, slog.New(slog.DiscardHandler))

	if err := relay.HandleBrokerMessage(context.Background(),
		"scion.project.project-abc.user.hub-user-1.messages", nil); err != nil {
		t.Fatalf("expected nil error for nil message, got: %v", err)
	}
	if len(fm.messages) != 0 {
		t.Fatalf("expected 0 messages for nil message, got %d", len(fm.messages))
	}
}

func TestRenderObservedMessage_UTF8Truncation(t *testing.T) {
	relay := NewNotificationRelay(newTestStore(t), &fakeMessenger{}, slog.New(slog.DiscardHandler))

	t.Run("multi-byte character straddling byte 500", func(t *testing.T) {
		body := strings.Repeat("a", 499) + "🚀" + strings.Repeat("b", 10) // 510 runes, 513 bytes
		card := relay.renderObservedMessage(&messages.StructuredMessage{
			Sender:    "agent:sender",
			Recipient: "agent:receiver",
			Msg:       body,
		})
		if len(card.Sections) != 1 || len(card.Sections[0].Widgets) != 1 {
			t.Fatalf("unexpected card structure: %+v", card)
		}
		got := card.Sections[0].Widgets[0].Content
		if !utf8.ValidString(got) {
			t.Fatalf("rendered body contains invalid UTF-8: %q", got)
		}
		wantPrefix := strings.Repeat("a", 499) + "🚀"
		if !strings.HasPrefix(got, wantPrefix) {
			t.Errorf("expected prefix ending with intact emoji, got tail %q", got[len(got)-40:])
		}
		if !strings.Contains(got, "[10 chars truncated]") {
			t.Errorf("expected rune truncation count [10 chars truncated], got %q", got[len(got)-40:])
		}
	})

	t.Run("under 500 runes over 500 bytes is not truncated", func(t *testing.T) {
		body := strings.Repeat("日", 250) // 250 runes, 750 bytes
		card := relay.renderObservedMessage(&messages.StructuredMessage{
			Sender:    "agent:sender",
			Recipient: "agent:receiver",
			Msg:       body,
		})
		got := card.Sections[0].Widgets[0].Content
		if !utf8.ValidString(got) {
			t.Fatalf("rendered body contains invalid UTF-8")
		}
		if strings.Contains(got, "chars truncated") {
			t.Errorf("expected no truncation for 250-rune string, got %q", got)
		}
		if got != body {
			t.Errorf("expected exact body preserved, got len %d vs want %d", len(got), len(body))
		}
	})
}
