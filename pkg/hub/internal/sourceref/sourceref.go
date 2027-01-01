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

// Package sourceref defines the canonical wire types and permalink builders for
// Hub-authorized cross-conversation source references on Live replies and
// proactive updates (ptone/scion#13359).
package sourceref

import (
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// KindThread identifies a native project space thread source conversation.
	KindThread = "thread"
	// KindDM identifies a native direct message source conversation.
	KindDM = "dm"

	// MaxExcerptRunes is the maximum Unicode rune length of a freshly computed
	// source message excerpt when authorized.
	MaxExcerptRunes = 160
)

// View is the camelCase JSON representation of a Hub-authorized cross-conversation
// source reference, used on /api/v1/delegate/* and /api/v1/voice/source-ref/{liveMessageId}.
type View struct {
	ConversationID   string    `json:"conversationId"`
	MessageID        string    `json:"messageId"`
	ConversationKind string    `json:"conversationKind"`
	ConversationKey  string    `json:"conversationKey"`
	ProjectID        string    `json:"projectId,omitempty"`
	ProjectSlug      string    `json:"projectSlug,omitempty"`
	ConversationName string    `json:"conversationName"`
	SenderName       string    `json:"senderName"`
	CreatedAt        time.Time `json:"createdAt"`
	Permalink        string    `json:"permalink"`
	Excerpt          string    `json:"excerpt,omitempty"`
}

// SnakeView is the snake_case JSON representation of a Hub-authorized
// cross-conversation source reference, used on /api/v1/voice/updates.
type SnakeView struct {
	ConversationID   string `json:"conversation_id"`
	MessageID        string `json:"message_id"`
	ConversationKind string `json:"conversation_kind"`
	ConversationKey  string `json:"conversation_key"`
	ProjectID        string `json:"project_id,omitempty"`
	ProjectSlug      string `json:"project_slug,omitempty"`
	ConversationName string `json:"conversation_name"`
	SenderName       string `json:"sender_name"`
	CreatedAt        string `json:"created_at"`
	Permalink        string `json:"permalink"`
	Excerpt          string `json:"excerpt,omitempty"`
}

// ToSnake converts a View into its snake_case wire representation.
func (v *View) ToSnake() *SnakeView {
	if v == nil {
		return nil
	}
	return &SnakeView{
		ConversationID:   v.ConversationID,
		MessageID:        v.MessageID,
		ConversationKind: v.ConversationKind,
		ConversationKey:  v.ConversationKey,
		ProjectID:        v.ProjectID,
		ProjectSlug:      v.ProjectSlug,
		ConversationName: v.ConversationName,
		SenderName:       v.SenderName,
		CreatedAt:        v.CreatedAt.UTC().Format(time.RFC3339),
		Permalink:        v.Permalink,
		Excerpt:          v.Excerpt,
	}
}

// ThreadWebPath returns the relative web chat route for a project thread.
func ThreadWebPath(projectID, conversationKey string) string {
	return "/chat/space/" + url.PathEscape(projectID) + "/thread/" + url.PathEscape(conversationKey)
}

// ThreadPermalink returns the relative, same-origin deep link to a thread message.
func ThreadPermalink(projectID, conversationKey, messageID string) string {
	return ThreadWebPath(projectID, conversationKey) + "#msg-" + url.PathEscape(messageID)
}

// DMWebPath returns the relative web chat route for a DM conversation key,
// encoding ':' as %3A to match JavaScript's encodeURIComponent.
func DMWebPath(conversationKey string) string {
	return "/chat/dm/" + strings.ReplaceAll(url.PathEscape(conversationKey), ":", "%3A")
}

// DMPermalink returns the relative, same-origin deep link to a DM message.
func DMPermalink(conversationKey, messageID string) string {
	return DMWebPath(conversationKey) + "#msg-" + url.PathEscape(messageID)
}

// BuildExcerpt returns a freshly computed plain-text excerpt of at most
// MaxExcerptRunes Unicode code points from content (whitespace-collapsed).
// An empty text (e.g. an attachment-only message) returns "Attachment".
func BuildExcerpt(content string) string {
	collapsed := strings.Join(strings.Fields(content), " ")
	if collapsed == "" {
		return "Attachment"
	}
	if utf8.RuneCountInString(collapsed) <= MaxExcerptRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	return strings.TrimRight(string(runes[:MaxExcerptRunes-1]), " ") + "…"
}
