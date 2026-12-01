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

package store

import (
	"context"
	"errors"
	"time"
)

// ReactionOp identifies a reaction write operation.
type ReactionOp string

const (
	ReactionOpAdd    ReactionOp = "add"
	ReactionOpRemove ReactionOp = "remove"
)

// Sentinel errors returned by ReactionWriter.ApplyReaction.
var (
	// ErrReactionInvalidTarget reports that the target message is itself a
	// hub-minted reaction or reaction-notice row (HTTP 400 invalid_target).
	ErrReactionInvalidTarget = errors.New("reaction target is a reaction message")

	// ErrReactionUnsupportedSurface reports that the target message belongs
	// to a non-native conversation (HTTP 409 unsupported_surface).
	ErrReactionUnsupportedSurface = errors.New("reactions are only supported on native conversations")
)

// ReactionActor identifies the principal adding or removing a reaction.
type ReactionActor struct {
	Kind string // "user" | "agent"
	ID   string // user UUID or agent UUID
	Ref  string // display snapshot, e.g. "user:alice@example.com"
}

// ApplyReactionInput describes one atomic reaction add or remove.
type ApplyReactionInput struct {
	Op              ReactionOp
	MessageID       string // target message UUID
	ConversationID  string // expected conversation UUID
	ConversationKey string // "dm:..." or topic UUID (empty when unknown for group convs)
	ProjectID       string // empty for cross-project DMs
	Channel         string // optional channel constraint (empty matches any)
	Emoji           string // canonical glyph from allowlist
	EmojiName       string // shortcode name from allowlist
	Actor           ReactionActor
	HistoryMsgBody  string    // human-readable body for TypeReaction history row (no target content)
	Now             time.Time // optional timestamp; defaults to UTC now truncated to microsecond
}

// ReactionChange is the outcome of ApplyReaction.
type ReactionChange struct {
	Changed          bool
	Rev              int64
	HistoryMessageID string
	HistoryRow       *Message
	Summary          MessageReactions
}

// ReactionWriter persists atomic reaction mutations (state + rev + history row
// + event link) in one transaction with conversation_seq allocation.
// Implemented by entadapter.CompositeStore.
type ReactionWriter interface {
	ApplyReaction(ctx context.Context, in ApplyReactionInput) (ReactionChange, error)
}
