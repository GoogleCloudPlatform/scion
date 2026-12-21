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
	"sort"
	"time"
)

// ReactionSummaryActorCap is the maximum number of actors included per emoji
// in summary views (PUT/DELETE responses, history lists, and SSE payloads);
// detail views pass actorCap <= 0 to include all actors.
const ReactionSummaryActorCap = 10

// ReactionOp identifies a reaction write operation.
type ReactionOp string

const (
	ReactionOpAdd    ReactionOp = "add"
	ReactionOpRemove ReactionOp = "remove"

	// DefaultReactionFlapThrottleLimit is the maximum number of reaction
	// notices minted per (reactor, target, recipient) within
	// DefaultReactionFlapThrottleWindow (design §3.9).
	DefaultReactionFlapThrottleLimit  = 6
	DefaultReactionFlapThrottleWindow = 10 * time.Minute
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

// ReactionNoticeRecipient identifies one agent that should receive a
// hub-minted TypeReactionNotice row when ApplyReaction succeeds (design §3.9).
type ReactionNoticeRecipient struct {
	AgentID   string // recipient agent UUID (sets RecipientID and AgentID)
	Recipient string // canonical recipient ref, e.g. "agent:<slug>"
	Body      string // stored fallback notice body (contains no target content)
}

// ApplyReactionInput describes one atomic reaction add or remove.
type ApplyReactionInput struct {
	Op                 ReactionOp
	MessageID          string // target message UUID
	ConversationID     string // expected conversation UUID
	ConversationKey    string // "dm:..." or topic UUID (empty when unknown for group convs)
	ProjectID          string // empty for cross-project DMs
	Channel            string // optional channel constraint (empty matches any)
	Emoji              string // canonical glyph from allowlist
	EmojiName          string // shortcode name from allowlist
	Actor              ReactionActor
	Source             string                    // optional hub-internal provenance (e.g. "trigger:<trigger_id>"); written on insert only, never set by HTTP API
	HistoryMsgBody     string                    // human-readable body for TypeReaction history row (no target content)
	NoticeRecipients   []ReactionNoticeRecipient // optional per-recipient notices to mint in step 5
	FlapThrottleLimit  int                       // max notices per (actor, target, recipient) per window; defaults to DefaultReactionFlapThrottleLimit
	FlapThrottleWindow time.Duration             // sliding window for flap throttle; defaults to DefaultReactionFlapThrottleWindow
	Now                time.Time                 // optional timestamp; defaults to UTC now truncated to microsecond
}

// ReactionChange is the outcome of ApplyReaction.
type ReactionChange struct {
	Changed             bool
	Rev                 int64
	HistoryMessageID    string
	HistoryRow          *Message
	NoticeRows          []*Message // newly minted TypeReactionNotice rows (DispatchState=pending)
	ThrottledRecipients []string   // agent IDs skipped by the flap throttle
	Summary             MessageReactions
}

// ReactionWriter persists atomic reaction mutations (state + rev + history row
// + event link) in one transaction with conversation_seq allocation.
// Implemented by entadapter.CompositeStore.
type ReactionWriter interface {
	ApplyReaction(ctx context.Context, in ApplyReactionInput) (ReactionChange, error)
}

// ReactionRow is a single stored reaction row used to build MessageReactions
// summaries across both the transactional write path and batch read paths.
type ReactionRow struct {
	MessageID string
	Emoji     string
	ActorKind string
	ActorID   string
	ActorRef  string
	Source    string
	ReactedAt time.Time
}

// BuildReactionSummaries groups raw reaction rows by message and emoji,
// ordering emoji groups by earliest ReactedAt ascending (tie-broken by emoji
// glyph ascending) and actors within each group by ReactedAt ascending
// (tie-broken by ActorKind ascending, then ActorID ascending).
//
// When viewerKind and viewerID are non-empty, Mine is computed across all
// actors before applying actorCap. If actorCap > 0, each group's Actors slice
// is capped at actorCap while Count remains the full actor total. If emojiName
// is non-nil, it resolves the shortcode Name for each emoji.
//
// Every message ID present in revs appears in the returned map (with an empty
// non-nil Items slice when all reactions were removed), while messages absent
// from both rows and revs are omitted.
func BuildReactionSummaries(
	rows []ReactionRow,
	revs map[string]int64,
	actorCap int,
	viewerKind, viewerID string,
	emojiName func(string) string,
) map[string]MessageReactions {
	type emojiBucket struct {
		emoji   string
		firstAt time.Time
		mine    bool
		actors  []ReactionActorView
	}
	byMsg := make(map[string]map[string]*emojiBucket)
	for _, r := range rows {
		m := byMsg[r.MessageID]
		if m == nil {
			m = make(map[string]*emojiBucket)
			byMsg[r.MessageID] = m
		}
		b := m[r.Emoji]
		if b == nil {
			b = &emojiBucket{
				emoji:   r.Emoji,
				firstAt: r.ReactedAt,
			}
			m[r.Emoji] = b
		} else if r.ReactedAt.Before(b.firstAt) {
			b.firstAt = r.ReactedAt
		}
		if viewerKind != "" && viewerID != "" && r.ActorKind == viewerKind && r.ActorID == viewerID {
			b.mine = true
		}
		b.actors = append(b.actors, ReactionActorView{
			Kind:      r.ActorKind,
			ID:        r.ActorID,
			Name:      r.ActorRef,
			ReactedAt: r.ReactedAt,
			Source:    r.Source,
		})
	}

	out := make(map[string]MessageReactions, len(byMsg))
	for msgID, buckets := range byMsg {
		ordered := make([]*emojiBucket, 0, len(buckets))
		for _, b := range buckets {
			sort.Slice(b.actors, func(i, j int) bool {
				if !b.actors[i].ReactedAt.Equal(b.actors[j].ReactedAt) {
					return b.actors[i].ReactedAt.Before(b.actors[j].ReactedAt)
				}
				if b.actors[i].Kind != b.actors[j].Kind {
					return b.actors[i].Kind < b.actors[j].Kind
				}
				return b.actors[i].ID < b.actors[j].ID
			})
			ordered = append(ordered, b)
		}
		sort.Slice(ordered, func(i, j int) bool {
			if !ordered[i].firstAt.Equal(ordered[j].firstAt) {
				return ordered[i].firstAt.Before(ordered[j].firstAt)
			}
			return ordered[i].emoji < ordered[j].emoji
		})

		items := make([]ReactionSummary, 0, len(ordered))
		for _, b := range ordered {
			total := len(b.actors)
			actors := b.actors
			if actorCap > 0 && len(actors) > actorCap {
				actors = actors[:actorCap]
			}
			var name string
			if emojiName != nil {
				name = emojiName(b.emoji)
			}
			items = append(items, ReactionSummary{
				Emoji:  b.emoji,
				Name:   name,
				Count:  total,
				Mine:   b.mine,
				Actors: actors,
			})
		}
		out[msgID] = MessageReactions{
			Rev:   revs[msgID],
			Items: items,
		}
	}

	// Include any requested message that has a reaction rev entry even when
	// all reactions have been removed, so clients holding a stale lower rev
	// converge to an empty list.
	for msgID, rev := range revs {
		if _, exists := out[msgID]; !exists {
			out[msgID] = MessageReactions{
				Rev:   rev,
				Items: []ReactionSummary{},
			}
		}
	}
	return out
}

// BuildReactionSummary builds the MessageReactions summary for a single message.
func BuildReactionSummary(
	messageID string,
	rows []ReactionRow,
	rev int64,
	actorCap int,
	viewerKind, viewerID string,
	emojiName func(string) string,
) MessageReactions {
	summaries := BuildReactionSummaries(rows, map[string]int64{messageID: rev}, actorCap, viewerKind, viewerID, emojiName)
	if res, ok := summaries[messageID]; ok {
		return res
	}
	return MessageReactions{Rev: rev, Items: []ReactionSummary{}}
}

// WithoutMine returns a copy of m with Mine cleared on every item so the
// summary can be broadcast to all SSE viewers without leaking caller-specific
// Mine state (design §3.5).
func (m MessageReactions) WithoutMine() MessageReactions {
	items := make([]ReactionSummary, len(m.Items))
	for i, it := range m.Items {
		it.Mine = false
		items[i] = it
	}
	return MessageReactions{
		Rev:   m.Rev,
		Items: items,
	}
}
