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

package entadapter

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var _ store.ReactionWriter = (*CompositeStore)(nil)

const (
	// sqliteReactionTimeLayout matches webchat.sqliteStarTimeLayout: fixed-width
	// UTC timestamp so SQLite lexical ordering equals chronological order.
	sqliteReactionTimeLayout = "2006-01-02T15:04:05.000000000Z"
)

// ApplyReaction atomically adds or removes a reaction on a live message in a
// native conversation, bumps the per-message reaction revision, mints one
// TypeReaction history row with conversation_seq (without touching
// last_activity_at or archived_at), and records the webchat_reaction_event
// link — all in one Ent transaction (ptone/scion#1039, design §3.3).
//
// On an idempotent no-op (adding an existing reaction or removing an absent
// one), the transaction is rolled back without bumping rev or minting a row,
// and Changed is false.
func (c *CompositeStore) ApplyReaction(ctx context.Context, in store.ApplyReactionInput) (store.ReactionChange, error) {
	if in.MessageID == "" || in.ConversationID == "" || in.Emoji == "" ||
		in.Actor.Kind == "" || in.Actor.ID == "" || in.Actor.Ref == "" ||
		(in.Op != store.ReactionOpAdd && in.Op != store.ReactionOpRemove) {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrInvalidInput)
	}

	targetUUID, err := uuid.Parse(in.MessageID)
	if err != nil {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
	}
	convUUID, err := uuid.Parse(in.ConversationID)
	if err != nil {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
	}

	now := in.Now.UTC().Truncate(time.Microsecond)
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}

	tx, err := c.client.Tx(ctx)
	if err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: begin tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	drv := tx.Client().Driver()
	isPG := drv.Dialect() == dialect.Postgres
	rebind := func(q string) string {
		if !isPG {
			return q
		}
		var b strings.Builder
		n := 0
		for _, r := range q {
			if r == '?' {
				n++
				fmt.Fprintf(&b, "$%d", n)
				continue
			}
			b.WriteRune(r)
		}
		return b.String()
	}

	// Step 1: Lock target message row (FOR UPDATE on Postgres) and validate
	// existence, conversation/channel match, liveness, surface, and type.
	// On SQLite, this read-then-write sequence inside the transaction is
	// serialized with concurrent soft-deletes because the SQLite pool is
	// single-writer (MaxOpenConns(1)).
	msgQuery := `SELECT type, conversation_id, COALESCE(channel, '') FROM messages WHERE id = ?`
	if isPG {
		msgQuery = `SELECT type, conversation_id::text, COALESCE(channel, '') FROM messages WHERE id = $1::uuid FOR UPDATE`
	}
	var (
		msgType    string
		msgConvID  sql.NullString
		msgChannel string
	)
	found, err := querySingleRow(ctx, drv, msgQuery, []any{targetUUID}, func(rows *entsql.Rows) error {
		return rows.Scan(&msgType, &msgConvID, &msgChannel)
	})
	if err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: lock target message: %w", err))
	}
	if !found || !msgConvID.Valid || !strings.EqualFold(msgConvID.String, convUUID.String()) {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
	}
	if in.Channel != "" && msgChannel != in.Channel {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
	}

	// Check conversation liveness and native surface.
	convQuery := `SELECT surface, deleted_at FROM conversations WHERE id = ?`
	if isPG {
		convQuery = `SELECT surface, deleted_at FROM conversations WHERE id = $1::uuid`
	}
	var (
		surface       string
		convDeletedAt sql.NullTime
		convDelRaw    sql.NullString
	)
	convFound, err := querySingleRow(ctx, drv, convQuery, []any{convUUID}, func(rows *entsql.Rows) error {
		if isPG {
			return rows.Scan(&surface, &convDeletedAt)
		}
		return rows.Scan(&surface, &convDelRaw)
	})
	if err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: check conversation: %w", err))
	}
	if !convFound {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
	}
	if (isPG && convDeletedAt.Valid) || (!isPG && convDelRaw.Valid && convDelRaw.String != "") {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
	}

	// Check message soft-delete in webchat_message_ext.
	var extDeleted int
	extFound, err := querySingleRow(ctx, drv,
		rebind(`SELECT 1 FROM webchat_message_ext WHERE message_id = ? AND deleted_at IS NOT NULL`),
		[]any{targetUUID.String()},
		func(rows *entsql.Rows) error { return rows.Scan(&extDeleted) },
	)
	if err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: check message ext: %w", err))
	}
	if extFound {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
	}

	// Check topic liveness when a non-DM topic key is supplied.
	if in.ConversationKey != "" && !strings.HasPrefix(in.ConversationKey, "dm:") {
		var topicAlive int
		topicFound, err := querySingleRow(ctx, drv,
			rebind(`SELECT 1 FROM webchat_topic WHERE id = ? AND deleted_at IS NULL`),
			[]any{in.ConversationKey},
			func(rows *entsql.Rows) error { return rows.Scan(&topicAlive) },
		)
		if err != nil {
			return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: check topic: %w", err))
		}
		if !topicFound {
			return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrNotFound)
		}
	}

	// Non-native surface check (after liveness so deleted/missing collapses to 404).
	if surface != "native" {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrReactionUnsupportedSurface)
	}

	// Reaction/notice rows cannot themselves be reacted to.
	if msgType == messages.TypeReaction || msgType == messages.TypeReactionNotice {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: %w", store.ErrReactionInvalidTarget)
	}

	// Step 2: Apply reaction mutation.
	targetIDStr := targetUUID.String()
	convIDStr := convUUID.String()
	var sourceArg any
	if in.Source != "" {
		sourceArg = in.Source
	}
	var res sql.Result
	switch in.Op {
	case store.ReactionOpAdd:
		var projectArg any
		if in.ProjectID != "" {
			projectArg = in.ProjectID
		}
		var reactedAtArg any = now.Format(sqliteReactionTimeLayout)
		if isPG {
			reactedAtArg = now
		}
		insQuery := rebind(`
INSERT INTO webchat_message_reaction
    (message_id, emoji, actor_kind, actor_id, actor_ref, conversation_key, conversation_id, project_id, reacted_at, source)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (message_id, emoji, actor_kind, actor_id) DO NOTHING`)
		err = drv.Exec(ctx, insQuery, []any{
			targetIDStr, in.Emoji, in.Actor.Kind, in.Actor.ID, in.Actor.Ref,
			in.ConversationKey, convIDStr, projectArg, reactedAtArg, sourceArg,
		}, &res)
	case store.ReactionOpRemove:
		delQuery := rebind(`
DELETE FROM webchat_message_reaction
 WHERE message_id = ? AND emoji = ? AND actor_kind = ? AND actor_id = ?`)
		err = drv.Exec(ctx, delQuery, []any{
			targetIDStr, in.Emoji, in.Actor.Kind, in.Actor.ID,
		}, &res)
	}
	if err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: mutate: %w", err))
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return store.ReactionChange{}, fmt.Errorf("apply reaction: rows affected: %w", err)
	}

	if affected == 0 {
		// Idempotent no-op: read current rev and summary, roll back, mint nothing.
		rev, err := readReactionRevTx(ctx, drv, rebind, targetIDStr)
		if err != nil {
			return store.ReactionChange{}, markTransient(err)
		}
		summary, err := readReactionSummaryTx(ctx, drv, isPG, rebind, targetIDStr, rev, in.Actor.Kind, in.Actor.ID)
		if err != nil {
			return store.ReactionChange{}, markTransient(err)
		}
		return store.ReactionChange{
			Changed: false,
			Rev:     rev,
			Summary: summary,
		}, nil
	}

	// Step 3: Bump per-message monotonic revision.
	var newRev int64
	revFound, err := querySingleRow(ctx, drv, rebind(`
INSERT INTO webchat_message_reaction_rev (message_id, rev) VALUES (?, 1)
ON CONFLICT (message_id) DO UPDATE SET rev = webchat_message_reaction_rev.rev + 1
RETURNING rev`), []any{targetIDStr}, func(rows *entsql.Rows) error {
		return rows.Scan(&newRev)
	})
	if err != nil || !revFound {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: bump rev: %w", err))
	}

	// Step 4: Mint TypeReaction history row in the same tx with
	// SkipConversationActivity so conversation_seq is allocated without
	// advancing last_activity_at or clearing archived_at.
	historyID := uuid.NewString()
	historyBody := in.HistoryMsgBody
	if historyBody == "" {
		if in.Op == store.ReactionOpAdd {
			historyBody = fmt.Sprintf("%s reacted %s", in.Actor.Ref, in.Emoji)
		} else {
			historyBody = fmt.Sprintf("%s removed %s", in.Actor.Ref, in.Emoji)
		}
	}
	historyRecipient := "conversation:" + convIDStr
	if in.ConversationKey != "" {
		if strings.HasPrefix(in.ConversationKey, "dm:") {
			historyRecipient = in.ConversationKey
		} else {
			historyRecipient = "thread:" + in.ConversationKey
		}
	}
	historyProjectID := in.ProjectID
	if historyProjectID == "" {
		historyProjectID = uuid.Nil.String()
	}
	historyMsg := &store.Message{
		ID:                       historyID,
		ProjectID:                historyProjectID,
		Sender:                   in.Actor.Ref,
		SenderID:                 in.Actor.ID,
		Recipient:                historyRecipient,
		Msg:                      historyBody,
		Type:                     messages.TypeReaction,
		DispatchState:            store.MessageDispatchNoRecipient,
		Channel:                  "web",
		ConversationID:           convIDStr,
		SkipConversationActivity: true,
		CreatedAt:                now,
	}
	txStore := c.newTxStore(tx)
	if err := txStore.CreateMessage(ctx, historyMsg); err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: create history message: %w", err))
	}

	// Step 5 & 6: Insert webchat_reaction_event link for the history row, then
	// mint one TypeReactionNotice row (DispatchState=pending,
	// SkipConversationActivity=true) and matching webchat_reaction_event link
	// per unthrottled notice recipient (design §3.3 & §3.9).
	var evRes sql.Result
	evQuery := rebind(`
INSERT INTO webchat_reaction_event
    (message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id, source)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err := drv.Exec(ctx, evQuery, []any{
		historyMsg.ID, historyMsg.ID, targetIDStr, in.Emoji, string(in.Op), in.Actor.Kind, in.Actor.ID, sourceArg,
	}, &evRes); err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: insert reaction event: %w", err))
	}

	var (
		noticeRows          []*store.Message
		throttledRecipients []string
	)
	if len(in.NoticeRecipients) > 0 {
		throttleLimit := in.FlapThrottleLimit
		if throttleLimit <= 0 {
			throttleLimit = store.DefaultReactionFlapThrottleLimit
		}
		throttleWindow := in.FlapThrottleWindow
		if throttleWindow <= 0 {
			throttleWindow = store.DefaultReactionFlapThrottleWindow
		}
		windowStart := now.Add(-throttleWindow)
		throttleQuery := `
SELECT COUNT(*)
  FROM webchat_reaction_event e
  JOIN messages m ON m.id = e.message_id
 WHERE e.actor_kind = ?
   AND e.actor_id = ?
   AND e.target_message_id = ?
   AND m.type = ?
   AND m.recipient_id = ?
   AND m.created >= ?`
		if isPG {
			throttleQuery = `
SELECT COUNT(*)
  FROM webchat_reaction_event e
  JOIN messages m ON m.id = e.message_id::uuid
 WHERE e.actor_kind = $1
   AND e.actor_id = $2
   AND e.target_message_id = $3
   AND m.type = $4
   AND m.recipient_id = $5
   AND m.created >= $6`
		}
		seenRecip := make(map[string]struct{}, len(in.NoticeRecipients))
		for _, rec := range in.NoticeRecipients {
			if rec.AgentID == "" || rec.Recipient == "" {
				continue
			}
			if _, dup := seenRecip[rec.AgentID]; dup {
				continue
			}
			seenRecip[rec.AgentID] = struct{}{}

			var recentCount int
			if _, err := querySingleRow(ctx, drv, throttleQuery, []any{
				in.Actor.Kind, in.Actor.ID, targetIDStr, messages.TypeReactionNotice, rec.AgentID, timeArg(drv.Dialect(), windowStart),
			}, func(rows *entsql.Rows) error {
				return rows.Scan(&recentCount)
			}); err != nil {
				return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: check flap throttle: %w", err))
			}
			if recentCount >= throttleLimit {
				throttledRecipients = append(throttledRecipients, rec.AgentID)
				continue
			}

			noticeBody := rec.Body
			if noticeBody == "" {
				noticeBody = historyBody
			}
			noticeMsg := &store.Message{
				ID:                       uuid.NewString(),
				ProjectID:                historyProjectID,
				Sender:                   in.Actor.Ref,
				SenderID:                 in.Actor.ID,
				Recipient:                rec.Recipient,
				RecipientID:              rec.AgentID,
				AgentID:                  rec.AgentID,
				Msg:                      noticeBody,
				Type:                     messages.TypeReactionNotice,
				DispatchState:            store.MessageDispatchPending,
				Channel:                  "web",
				ConversationID:           convIDStr,
				SkipConversationActivity: true,
				CreatedAt:                now,
			}
			if err := txStore.CreateMessage(ctx, noticeMsg); err != nil {
				return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: create notice message: %w", err))
			}
			if err := drv.Exec(ctx, evQuery, []any{
				noticeMsg.ID, historyMsg.ID, targetIDStr, in.Emoji, string(in.Op), in.Actor.Kind, in.Actor.ID, sourceArg,
			}, &evRes); err != nil {
				return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: insert notice reaction event: %w", err))
			}
			noticeRows = append(noticeRows, noticeMsg)
		}
	}

	// Read committed-view summary inside the tx.
	summary, err := readReactionSummaryTx(ctx, drv, isPG, rebind, targetIDStr, newRev, in.Actor.Kind, in.Actor.ID)
	if err != nil {
		return store.ReactionChange{}, markTransient(err)
	}

	if err := tx.Commit(); err != nil {
		return store.ReactionChange{}, markTransient(fmt.Errorf("apply reaction: commit: %w", err))
	}

	// Wake conversation watch subscribers after commit (best-effort; never
	// publishes a webchat SSE chat.message.* event). Only the history row is
	// announced: notice rows are excluded from watch feeds.
	if c.MessageStore.publisher != nil {
		_ = c.MessageStore.publisher.PublishUserMessage(ctx, historyMsg)
	}

	return store.ReactionChange{
		Changed:             true,
		Rev:                 newRev,
		HistoryMessageID:    historyMsg.ID,
		HistoryRow:          historyMsg,
		NoticeRows:          noticeRows,
		ThrottledRecipients: throttledRecipients,
		Summary:             summary,
	}, nil
}

func querySingleRow(ctx context.Context, drv dialect.Driver, query string, args []any, scan func(*entsql.Rows) error) (bool, error) {
	var rows entsql.Rows
	if err := drv.Query(ctx, query, args, &rows); err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return false, rows.Err()
	}
	if err := scan(&rows); err != nil {
		return false, err
	}
	return true, rows.Err()
}

func readReactionRevTx(ctx context.Context, drv dialect.Driver, rebind func(string) string, messageID string) (int64, error) {
	var rev int64
	found, err := querySingleRow(ctx, drv,
		rebind(`SELECT rev FROM webchat_message_reaction_rev WHERE message_id = ?`),
		[]any{messageID},
		func(rows *entsql.Rows) error { return rows.Scan(&rev) },
	)
	if err != nil {
		return 0, fmt.Errorf("apply reaction: read rev: %w", err)
	}
	if !found {
		return 0, nil
	}
	return rev, nil
}

func readReactionSummaryTx(ctx context.Context, drv dialect.Driver, isPG bool, rebind func(string) string, messageID string, rev int64, viewerKind, viewerID string) (store.MessageReactions, error) {
	var rows entsql.Rows
	err := drv.Query(ctx, rebind(`
SELECT emoji, actor_kind, actor_id, actor_ref, reacted_at, COALESCE(source, '')
  FROM webchat_message_reaction
 WHERE message_id = ?
 ORDER BY reacted_at ASC, emoji ASC, actor_kind ASC, actor_id ASC`), []any{messageID}, &rows)
	if err != nil {
		return store.MessageReactions{}, fmt.Errorf("apply reaction: read summary: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var raw []store.ReactionRow
	for rows.Next() {
		var (
			emoji, kind, actorID, actorRef, source string
			reactedAt                              time.Time
		)
		if isPG {
			if err := rows.Scan(&emoji, &kind, &actorID, &actorRef, &reactedAt, &source); err != nil {
				return store.MessageReactions{}, fmt.Errorf("apply reaction: scan summary: %w", err)
			}
			reactedAt = reactedAt.UTC().Truncate(time.Microsecond)
		} else {
			var rawTime string
			if err := rows.Scan(&emoji, &kind, &actorID, &actorRef, &rawTime, &source); err != nil {
				return store.MessageReactions{}, fmt.Errorf("apply reaction: scan summary: %w", err)
			}
			t, parseErr := time.Parse(sqliteReactionTimeLayout, rawTime)
			if parseErr != nil {
				t, parseErr = time.Parse(time.RFC3339Nano, rawTime)
				if parseErr != nil {
					return store.MessageReactions{}, fmt.Errorf("apply reaction: parse reacted_at %q: %w", rawTime, parseErr)
				}
			}
			reactedAt = t.UTC().Truncate(time.Microsecond)
		}
		raw = append(raw, store.ReactionRow{
			MessageID: messageID,
			Emoji:     emoji,
			ActorKind: kind,
			ActorID:   actorID,
			ActorRef:  actorRef,
			Source:    source,
			ReactedAt: reactedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return store.MessageReactions{}, fmt.Errorf("apply reaction: summary rows: %w", err)
	}

	return store.BuildReactionSummary(messageID, raw, rev, store.ReactionSummaryActorCap, viewerKind, viewerID, nil), nil
}
