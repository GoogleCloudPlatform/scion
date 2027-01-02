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
	"encoding/json"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubsetting"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/message"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	_ store.MessageAnalyticsExportStore = (*MessageStore)(nil)
	_ store.MessageAnalyticsExportStore = (*CompositeStore)(nil)
)

// GetMessageAnalyticsExportState implements store.MessageAnalyticsExportStore.
func (s *MessageStore) GetMessageAnalyticsExportState(ctx context.Context) (*store.MessageAnalyticsExportState, error) {
	row, err := s.client.HubSetting.Query().
		Where(hubsetting.SectionEQ(store.MessageAnalyticsExportStateSection)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return &store.MessageAnalyticsExportState{}, nil
		}
		return nil, mapError(err)
	}
	var st store.MessageAnalyticsExportState
	if err := json.Unmarshal(row.Value, &st); err != nil {
		return nil, fmt.Errorf("parse message analytics export state: %w", err)
	}
	if st.Cursor != nil {
		st.Cursor.CreatedAt = st.Cursor.CreatedAt.UTC()
	}
	if st.InitialCursorAt != nil {
		t := st.InitialCursorAt.UTC()
		st.InitialCursorAt = &t
	}
	if st.LastExportAt != nil {
		t := st.LastExportAt.UTC()
		st.LastExportAt = &t
	}
	return &st, nil
}

// SaveMessageAnalyticsExportState implements store.MessageAnalyticsExportStore.
func (s *MessageStore) SaveMessageAnalyticsExportState(ctx context.Context, state *store.MessageAnalyticsExportState) error {
	if state == nil {
		return fmt.Errorf("%w: message analytics export state is required", store.ErrInvalidInput)
	}
	normalized := *state
	if state.Cursor != nil {
		curCopy := *state.Cursor
		curCopy.CreatedAt = curCopy.CreatedAt.UTC()
		normalized.Cursor = &curCopy
	}
	if state.InitialCursorAt != nil {
		t := state.InitialCursorAt.UTC()
		normalized.InitialCursorAt = &t
	}
	if state.LastExportAt != nil {
		t := state.LastExportAt.UTC().Truncate(time.Microsecond)
		normalized.LastExportAt = &t
	}
	payload, err := json.Marshal(&normalized)
	if err != nil {
		return fmt.Errorf("marshal message analytics export state: %w", err)
	}
	drv := s.client.Driver()
	dialectName := drv.Dialect()
	valParam := "?"
	if dialectName == dialect.Postgres {
		valParam = "CAST(? AS jsonb)"
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	q := usageRebindSQL(dialectName, fmt.Sprintf(`
INSERT INTO hub_settings (id, section, value, revision, updated_by, origin, create_time, update_time)
VALUES (?, ?, %s, 1, 'seed', 'seeded', ?, ?)
ON CONFLICT (section) DO UPDATE SET
	value = EXCLUDED.value,
	revision = hub_settings.revision + 1,
	update_time = EXCLUDED.update_time`, valParam))
	var res sql.Result
	if err := drv.Exec(ctx, q, []any{uuid.New(), store.MessageAnalyticsExportStateSection, string(payload), now, now}, &res); err != nil {
		return mapError(err)
	}
	return nil
}

// hasWebchatMessageExtTable reports whether the optional webchat_message_ext
// table exists in the current database schema.
func (s *MessageStore) hasWebchatMessageExtTable(ctx context.Context) (bool, error) {
	drv := s.client.Driver()
	isPG := drv.Dialect() == dialect.Postgres
	var q string
	if isPG {
		q = `SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'webchat_message_ext' LIMIT 1`
	} else {
		q = `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'webchat_message_ext' LIMIT 1`
	}
	rows := &entsql.Rows{}
	if err := drv.Query(ctx, q, []any{}, rows); err != nil {
		return false, mapError(err)
	}
	defer func() { _ = rows.Close() }()
	found := rows.Next()
	if err := rows.Err(); err != nil {
		return false, mapError(err)
	}
	return found, nil
}

// ListMessagesForExport implements store.MessageAnalyticsExportStore.
//
// It projects ONLY allowlisted metadata columns and computes UTF-8 msg_bytes
// and automated/delegated origin flags in SQL so message bodies and delegate
// addresses (on_behalf_of) are never loaded into Go memory.
func (s *MessageStore) ListMessagesForExport(
	ctx context.Context,
	after *store.MessageExportCursor,
	createdBefore time.Time,
	limit int,
) ([]*store.MessageExportRow, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("%w: limit must be positive, got %d", store.ErrInvalidInput, limit)
	}

	hasExt, err := s.hasWebchatMessageExtTable(ctx)
	if err != nil {
		return nil, err
	}

	drv := s.client.Driver()
	dialectName := drv.Dialect()
	isPG := dialectName == dialect.Postgres

	msgBytesExpr := `COALESCE(length(CAST(m.msg AS BLOB)), 0)`
	replyExpr := `m.reply_to_message_id`
	joinClause := ``
	if isPG {
		msgBytesExpr = `COALESCE(octet_length(m.msg), 0)`
		replyExpr = `m.reply_to_message_id::text`
		if hasExt {
			replyExpr = `COALESCE(m.reply_to_message_id::text, NULLIF(wme.reply_to_id, ''))`
			joinClause = ` LEFT JOIN webchat_message_ext wme ON wme.message_id = m.id::text`
		}
	} else if hasExt {
		replyExpr = `COALESCE(NULLIF(m.reply_to_message_id, ''), NULLIF(wme.reply_to_id, ''))`
		joinClause = ` LEFT JOIN webchat_message_ext wme ON wme.message_id = m.id`
	}

	idExpr := `m.id`
	projectIDExpr := `m.project_id`
	convIDExpr := `m.conversation_id`
	fanoutPrimaryExpr := `m.fanout_primary_id`
	sourceConvExpr := `m.source_conversation_id`
	sourceMsgExpr := `m.source_message_id`
	senderProjExpr := `m.sender_project_id`
	recipProjExpr := `m.recipient_project_id`
	if isPG {
		idExpr = `m.id::text`
		projectIDExpr = `m.project_id::text`
		convIDExpr = `m.conversation_id::text`
		fanoutPrimaryExpr = `m.fanout_primary_id::text`
		sourceConvExpr = `m.source_conversation_id::text`
		sourceMsgExpr = `m.source_message_id::text`
		senderProjExpr = `m.sender_project_id::text`
		recipProjExpr = `m.recipient_project_id::text`
	}

	query := fmt.Sprintf(`
SELECT
	%s,
	%s,
	%s,
	m.conversation_seq,
	m.created,
	m.sender,
	COALESCE(m.sender_id, ''),
	m.recipient,
	COALESCE(m.recipient_id, ''),
	COALESCE(m.agent_id, ''),
	m.type,
	COALESCE(m.channel, ''),
	m.urgent,
	m.broadcasted,
	m.chat_v2_origin,
	m.fanout_copy,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	CASE WHEN m.scheduled_event_id IS NOT NULL AND m.scheduled_event_id <> '' THEN 1 ELSE 0 END,
	CASE WHEN m.trigger_fire_id IS NOT NULL AND m.trigger_fire_id <> '' THEN 1 ELSE 0 END,
	CASE WHEN (m.delegation_grant_id IS NOT NULL AND m.delegation_grant_id <> '') OR (m.on_behalf_of IS NOT NULL AND m.on_behalf_of <> '') THEN 1 ELSE 0 END,
	%s
FROM messages m%s
WHERE m.created <= ?`,
		idExpr,
		projectIDExpr,
		convIDExpr,
		fanoutPrimaryExpr,
		replyExpr,
		sourceConvExpr,
		sourceMsgExpr,
		senderProjExpr,
		recipProjExpr,
		msgBytesExpr,
		joinClause,
	)

	args := []any{createdBefore.UTC()}
	if after != nil {
		ts := after.CreatedAt.UTC()
		if after.ID == "" {
			query += ` AND m.created > ?`
			args = append(args, ts)
		} else if isPG {
			if parsedID, parseErr := uuid.Parse(after.ID); parseErr == nil {
				query += ` AND m.created >= ? AND (m.created > ? OR m.id > ?)`
				args = append(args, ts, ts, parsedID)
			} else {
				query += ` AND m.created >= ? AND (m.created > ? OR m.id::text > ?)`
				args = append(args, ts, ts, after.ID)
			}
		} else {
			query += ` AND m.created >= ? AND (m.created > ? OR m.id > ?)`
			args = append(args, ts, ts, after.ID)
		}
	}
	query += ` ORDER BY m.created ASC, m.id ASC LIMIT ?`
	args = append(args, limit)

	rows := &entsql.Rows{}
	if err := drv.Query(ctx, usageRebindSQL(dialectName, query), args, rows); err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]*store.MessageExportRow, 0, min(limit, 64))
	for rows.Next() {
		var (
			r                                     store.MessageExportRow
			convID, fanoutPrimary, replyTo        sql.NullString
			sourceConv, sourceMsg                 sql.NullString
			senderProj, recipProj                 sql.NullString
			convSeq                               sql.NullInt64
			isScheduled, isTriggered, isDelegated int
		)
		if err := rows.Scan(
			&r.ID,
			&r.ProjectID,
			&convID,
			&convSeq,
			&r.CreatedAt,
			&r.Sender,
			&r.SenderID,
			&r.Recipient,
			&r.RecipientID,
			&r.AgentID,
			&r.Type,
			&r.Channel,
			&r.Urgent,
			&r.Broadcasted,
			&r.ChatV2Origin,
			&r.FanoutCopy,
			&fanoutPrimary,
			&replyTo,
			&sourceConv,
			&sourceMsg,
			&senderProj,
			&recipProj,
			&isScheduled,
			&isTriggered,
			&isDelegated,
			&r.MsgBytes,
		); err != nil {
			return nil, fmt.Errorf("scan message export row: %w", err)
		}
		r.CreatedAt = r.CreatedAt.UTC()
		r.ConversationID = nullStringPtr(convID)
		if convSeq.Valid {
			v := convSeq.Int64
			r.ConversationSeq = &v
		}
		r.FanoutPrimaryID = nullStringPtr(fanoutPrimary)
		r.ReplyToMessageID = nullStringPtr(replyTo)
		r.SourceConversationID = nullStringPtr(sourceConv)
		r.SourceMessageID = nullStringPtr(sourceMsg)
		r.SenderProjectID = nullStringPtr(senderProj)
		r.RecipientProjectID = nullStringPtr(recipProj)
		r.IsScheduled = isScheduled != 0
		r.IsTriggered = isTriggered != 0
		r.IsDelegated = isDelegated != 0
		out = append(out, &r)
	}
	if err := rows.Err(); err != nil {
		return nil, mapError(err)
	}
	return out, nil
}

// OldestUnexportedMessageCreatedAt implements store.MessageAnalyticsExportStore.
// It projects only the `created` column so message bodies and delegate addresses
// are never loaded into Go memory.
func (s *MessageStore) OldestUnexportedMessageCreatedAt(ctx context.Context, after *store.MessageExportCursor) (*time.Time, error) {
	q := applyMessageAfterCursor(s.client.Message.Query(), after)
	var rows []struct {
		Created time.Time `sql:"created"`
	}
	err := q.
		Order(
			message.ByCreated(entsql.OrderAsc()),
			message.ByID(entsql.OrderAsc()),
		).
		Limit(1).
		Select(message.FieldCreated).
		Scan(ctx, &rows)
	if err != nil {
		return nil, mapError(err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	ts := rows[0].Created.UTC()
	return &ts, nil
}

// CountUnexportedMessagesBefore implements store.MessageAnalyticsExportStore.
func (s *MessageStore) CountUnexportedMessagesBefore(ctx context.Context, after *store.MessageExportCursor, createdBefore time.Time) (int64, error) {
	q := applyMessageAfterCursor(
		s.client.Message.Query().Where(message.CreatedLT(createdBefore.UTC())),
		after,
	)
	n, err := q.Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return int64(n), nil
}

// CountMessagesCreatedInWindow implements store.MessageAnalyticsExportStore.
func (s *MessageStore) CountMessagesCreatedInWindow(ctx context.Context, startInclusive, endExclusive time.Time) (int64, error) {
	n, err := s.client.Message.Query().
		Where(
			message.CreatedGTE(startInclusive.UTC()),
			message.CreatedLT(endExclusive.UTC()),
		).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return int64(n), nil
}

func applyMessageAfterCursor(q *ent.MessageQuery, after *store.MessageExportCursor) *ent.MessageQuery {
	if after == nil {
		return q
	}
	ts := after.CreatedAt.UTC()
	if after.ID == "" {
		return q.Where(message.CreatedGT(ts))
	}
	if parsedID, err := uuid.Parse(after.ID); err == nil {
		return q.Where(
			message.Or(
				message.CreatedGT(ts),
				message.And(message.CreatedEQ(ts), message.IDGT(parsedID)),
			),
		)
	}
	return q.Where(message.CreatedGT(ts))
}

func nullStringPtr(ns sql.NullString) *string {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	v := ns.String
	return &v
}
