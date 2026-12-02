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

package hub

import (
	"context"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
)

// Lifecycle cleanup of message reactions and message-recipient records when a
// conversation, user, or project is deleted (ptone/scion#1039, design §3.3.1
// rows #3–#5 & §3.9). Mirrors chat_star_upkeep.go: best-effort post-commit
// cleanup on a bounded context so a cancelled request does not skip it.
// Remaining rows of deleted conversations are purged by chat retention Phase B
// when enabled; if user-delete cleanup fails for reactions on live messages,
// those rows remain until the target message is soft-deleted or purged by
// Phase A retention (which is off by default).

// messageReactionStore returns the reaction capability of the chat store, or nil.
func (s *Server) messageReactionStore() webchat.MessageReactionStore {
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		return nil
	}
	return messageReactionStoreFrom(wcs)
}

// deleteMessageReactionsOfConversation deletes reaction state, rev, event, and
// recipient rows of a deleted conversation. Best effort.
func (s *Server) deleteMessageReactionsOfConversation(ctx context.Context, conversationKey string) {
	s.deleteMessageReactionsOf(ctx, "conversation", conversationKey, webchat.MessageReactionStore.DeleteMessageReactionsOfConversation)
}

// deleteMessageReactionsOfUser deletes current reactions authored by a deleted
// user (actor_kind='user' only). Reaction event rows follow the lifetime of
// their history messages and are kept. Best effort.
func (s *Server) deleteMessageReactionsOfUser(ctx context.Context, userID string) {
	s.deleteMessageReactionsOf(ctx, "user", userID, webchat.MessageReactionStore.DeleteMessageReactionsOfUser)
}

// deleteMessageReactionsOfProject deletes reaction state, rev, event, and
// recipient rows stored under a deleted project. Best effort.
func (s *Server) deleteMessageReactionsOfProject(ctx context.Context, projectID string) {
	s.deleteMessageReactionsOf(ctx, "project", projectID, webchat.MessageReactionStore.DeleteMessageReactionsOfProject)
}

func (s *Server) deleteMessageReactionsOf(ctx context.Context, what, id string,
	del func(webchat.MessageReactionStore, context.Context, string) (int64, error)) {
	reactions := s.messageReactionStore()
	if reactions == nil || id == "" {
		return
	}
	ctx, cancel := finalizeContext(ctx)
	defer cancel()
	n, err := del(reactions, ctx, id)
	if err != nil {
		slog.Warn("chat reactions: deleting reactions of a deleted "+what+" failed", what+"_id", id, "error", err)
		return
	}
	if n > 0 {
		slog.Info("chat reactions: deleted reactions of a deleted "+what, what+"_id", id, "count", n)
	}
}
