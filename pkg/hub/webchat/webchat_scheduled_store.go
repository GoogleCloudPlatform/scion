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

package webchat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Scheduled chat messages (ptone/scion#3666): a message a user wrote in web
// chat and asked the hub to send later. The pending text lives only in
// webchat_scheduled_message, never in messages, so history, search, unread
// state and agents cannot see it before it is sent. At fire time the hub
// sends it through sendChatMessage as an ordinary message from the user.

// Status values of a scheduled chat message.
const (
	ScheduledMessagePending   = "pending"
	ScheduledMessageSending   = "sending"
	ScheduledMessageSent      = "sent"
	ScheduledMessageCancelled = "cancelled"
	ScheduledMessageFailed    = "failed"
)

// Failure reasons recorded on a failed scheduled chat message.
const (
	ScheduledFailureNoAccess         = "no_access"
	ScheduledFailureConversationGone = "conversation_gone"
	ScheduledFailureSenderInactive   = "sender_inactive"
	ScheduledFailureRecipientGone    = "recipient_gone"
	ScheduledFailureMissed           = "missed"
	ScheduledFailureInterrupted      = "interrupted"
	ScheduledFailureDeliveryError    = "delivery_error"
	ScheduledFailureWakeRefused      = "wake_refused"
	ScheduledFailureWakeFailed       = "wake_failed"
)

// ScheduledChatMessage is one row of webchat_scheduled_message.
type ScheduledChatMessage struct {
	ID              string
	SenderUserID    string
	ConversationKey string
	// ProjectID is the topic's project when the message was scheduled, or
	// an agent DM's agent's project; empty for user DMs. It is kept for
	// cleanup and filtering only and is never used to decide access: the
	// fire path checks the conversation again.
	ProjectID      string
	Content        string
	ReplyToID      string
	IdempotencyKey string
	FireAt         time.Time
	Wake           bool
	Status         string
	FailureReason  string
	MessageID      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ClaimedAt      *time.Time
}

// ScheduledMessageStore persists scheduled chat messages. Both webchat
// store dialects implement it; obtain it with ScheduledMessageStoreFrom.
//
// Every per-message read and mutation that a user can reach takes the
// sender's user ID and matches it, so one user can never see or change
// another user's row. The sweeper methods (ListDue, Claim, Release,
// MarkSent, MarkFailed) are hub-internal.
type ScheduledMessageStore interface {
	// CreateScheduledMessage inserts m, which must be pending. If the
	// sender already has a row with m.IdempotencyKey, that row is returned
	// unchanged with existed=true.
	CreateScheduledMessage(ctx context.Context, m *ScheduledChatMessage) (row *ScheduledChatMessage, existed bool, err error)
	// GetScheduledMessage returns the sender's row with the given ID, or
	// nil when there is none.
	GetScheduledMessage(ctx context.Context, senderUserID, id string) (*ScheduledChatMessage, error)
	// GetScheduledMessageByIdempotencyKey returns the sender's row created
	// with the given idempotency key, or nil when there is none.
	GetScheduledMessageByIdempotencyKey(ctx context.Context, senderUserID, idempotencyKey string) (*ScheduledChatMessage, error)
	// CountActiveScheduledMessages returns how many of the sender's rows are
	// pending or sending, across all conversations.
	CountActiveScheduledMessages(ctx context.Context, senderUserID string) (int, error)
	// ListScheduledMessages returns the sender's pending, sending and
	// failed rows in the conversation, ordered by fire time.
	ListScheduledMessages(ctx context.Context, senderUserID, conversationKey string) ([]ScheduledChatMessage, error)
	// CancelScheduledMessage moves the sender's row from pending to
	// cancelled. It reports false when the row is not pending (or not
	// the sender's).
	CancelScheduledMessage(ctx context.Context, senderUserID, id string, now time.Time) (bool, error)

	// ListDueScheduledMessages returns, for up to limit senders, each
	// sender's oldest pending row whose fire time is at or before now,
	// oldest first. One row per sender keeps a sender with many due rows
	// from filling the list; the sweeper fetches that sender's next row
	// with NextDueScheduledMessage.
	ListDueScheduledMessages(ctx context.Context, now time.Time, limit int) ([]ScheduledChatMessage, error)
	// NextDueScheduledMessage returns the sender's oldest pending row whose
	// fire time is at or before now, or nil when there is none.
	NextDueScheduledMessage(ctx context.Context, senderUserID string, now time.Time) (*ScheduledChatMessage, error)
	// ClaimScheduledMessage moves a row from pending to sending. Exactly
	// one concurrent caller gets true; only that caller may deliver it.
	ClaimScheduledMessage(ctx context.Context, id string, now time.Time) (bool, error)
	// The final writes of a claimed row (release, sent, failed) are fenced
	// by the claim: claimedAt is the time passed to ClaimScheduledMessage,
	// and the write applies only while the row is still sending under that
	// claim. Each reports whether it applied; false means the row changed
	// since (marked interrupted, deleted, or claimed again).

	// ReleaseScheduledMessage moves a claimed row back from sending to
	// pending. Only valid before delivery has started.
	ReleaseScheduledMessage(ctx context.Context, id string, claimedAt, now time.Time) (bool, error)
	// MarkScheduledMessageSent moves a claimed row to sent, recording the
	// ID of the delivered message.
	MarkScheduledMessageSent(ctx context.Context, id, messageID string, claimedAt, now time.Time) (bool, error)
	// MarkScheduledMessageFailed moves a claimed row to failed with reason.
	MarkScheduledMessageFailed(ctx context.Context, id, reason string, claimedAt, now time.Time) (bool, error)

	// SendNowScheduledMessage moves the sender's row from failed with
	// reason missed, interrupted or wake_failed back to pending, due at
	// fireAt. It reports false when the row is not in that state (or not the
	// sender's). Only the sender's explicit request calls it; the hub never
	// returns a row to pending on its own once delivery has started.
	SendNowScheduledMessage(ctx context.Context, senderUserID, id string, fireAt, now time.Time) (bool, error)
	// DismissScheduledMessage moves the sender's failed row to cancelled,
	// so it is no longer listed. It reports false when the row is not
	// failed (or not the sender's).
	DismissScheduledMessage(ctx context.Context, senderUserID, id string, now time.Time) (bool, error)

	// ListStuckScheduledMessages returns up to limit rows that have been
	// sending since before claimedBefore, oldest claim first.
	ListStuckScheduledMessages(ctx context.Context, claimedBefore time.Time, limit int) ([]ScheduledChatMessage, error)
	// MarkScheduledMessageInterrupted moves a row that is still sending
	// under the claim made at claimedAt to failed with reason interrupted.
	// It reports false when the row has changed since (finalized, or
	// claimed again).
	MarkScheduledMessageInterrupted(ctx context.Context, id string, claimedAt, now time.Time) (bool, error)
	// PurgeScheduledMessages deletes sent and cancelled rows last updated
	// before finalBefore and failed rows last updated before failedBefore,
	// and returns how many it deleted. Pending and sending rows are kept.
	PurgeScheduledMessages(ctx context.Context, finalBefore, failedBefore time.Time) (int64, error)
	// DeleteScheduledMessagesForConversation deletes every row of the
	// conversation, whatever its status (the conversation was deleted).
	DeleteScheduledMessagesForConversation(ctx context.Context, conversationKey string) (int64, error)
	// DeleteScheduledMessagesForSender deletes every row of the sender,
	// whatever its status (the user was deleted).
	DeleteScheduledMessagesForSender(ctx context.Context, senderUserID string) (int64, error)
}

// ScheduledMessageStoreFrom returns the scheduled-message store behind a
// webchat store, or nil when it has none (test doubles).
func ScheduledMessageStoreFrom(wcs WebChatStore) ScheduledMessageStore {
	if sms, ok := wcs.(ScheduledMessageStore); ok {
		return sms
	}
	return nil
}

// ScheduledMessageTableMigration names the webchat_migrations row that
// records the creation of webchat_scheduled_message.
const ScheduledMessageTableMigration = "scheduled_message_table"

// ScheduledMessageWakeMigration names the webchat_migrations row that
// records adding the wake column to webchat_scheduled_message.
const ScheduledMessageWakeMigration = "scheduled_message_wake_column"

// ---------------------------------------------------------------------------
// SQLite implementation
// ---------------------------------------------------------------------------

// SqliteScheduledTime formats a time in the canonical webchat TEXT form
// (UTC RFC 3339 with trimmed fractional seconds), like the other webchat_*
// tables.
//
// Fire times are stored rounded up to the whole second (see
// scheduledFireTime), and the SQLite due query compares them against "now"
// rounded down to the whole second, so both sides have no fractional part
// and compare correctly as strings. A message is never due before its
// fire time; it can be due up to one second after it (then picked up by the
// next sweep tick).
func SqliteScheduledTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// scheduledFireTime is the stored form of a fire time: UTC, rounded up to
// the whole second.
func scheduledFireTime(t time.Time) time.Time {
	t = t.UTC()
	whole := t.Truncate(time.Second)
	if whole.Before(t) {
		whole = whole.Add(time.Second)
	}
	return whole
}

const sqliteScheduledMessageDDL = `
CREATE TABLE IF NOT EXISTS webchat_scheduled_message (
    id               TEXT PRIMARY KEY,
    sender_user_id   TEXT NOT NULL,
    conversation_key TEXT NOT NULL,
    project_id       TEXT,
    content          TEXT NOT NULL,
    reply_to_id      TEXT,
    idempotency_key  TEXT NOT NULL,
    fire_at          TEXT NOT NULL,
    wake             BOOLEAN NOT NULL DEFAULT false,
    status           TEXT NOT NULL,
    failure_reason   TEXT,
    message_id       TEXT,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL,
    claimed_at       TEXT
);

CREATE INDEX IF NOT EXISTS idx_webchat_scheduled_message_status_fire
    ON webchat_scheduled_message (status, fire_at);

CREATE INDEX IF NOT EXISTS idx_webchat_scheduled_message_sender_conversation
    ON webchat_scheduled_message (sender_user_id, conversation_key);

CREATE INDEX IF NOT EXISTS idx_webchat_scheduled_message_sender_status
    ON webchat_scheduled_message (sender_user_id, status);

CREATE INDEX IF NOT EXISTS idx_webchat_scheduled_message_conversation
    ON webchat_scheduled_message (conversation_key);

CREATE UNIQUE INDEX IF NOT EXISTS idx_webchat_scheduled_message_idempotency
    ON webchat_scheduled_message (sender_user_id, idempotency_key);
`

// initScheduledMessages creates webchat_scheduled_message (idempotent), adds
// the wake column on existing databases, and records both in
// webchat_migrations.
func (s *SqliteWebChatStore) initScheduledMessages() error {
	if _, err := s.db.Exec(sqliteScheduledMessageDDL); err != nil {
		return fmt.Errorf("webchat store: create scheduled message table: %w", err)
	}
	done, err := s.migrationCompleted(ScheduledMessageTableMigration)
	if err != nil {
		return fmt.Errorf("webchat store: scheduled message migration: %w", err)
	}
	if !done {
		if err := s.markMigrationCompleted(ScheduledMessageTableMigration); err != nil {
			return fmt.Errorf("webchat store: record scheduled message migration: %w", err)
		}
	}
	wakeDone, err := s.migrationCompleted(ScheduledMessageWakeMigration)
	if err != nil {
		return fmt.Errorf("webchat store: scheduled message wake migration: %w", err)
	}
	if wakeDone {
		return nil
	}
	if _, err := s.db.Exec(`ALTER TABLE webchat_scheduled_message ADD COLUMN wake BOOLEAN NOT NULL DEFAULT false`); err != nil {
		// Fresh databases already created the column in sqliteScheduledMessageDDL.
		if !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("webchat store: add scheduled message wake column: %w", err)
		}
	}
	if err := s.markMigrationCompleted(ScheduledMessageWakeMigration); err != nil {
		return fmt.Errorf("webchat store: record scheduled message wake migration: %w", err)
	}
	return nil
}

const sqliteScheduledColumns = `id, sender_user_id, conversation_key, COALESCE(project_id, ''), content,
       COALESCE(reply_to_id, ''), idempotency_key, fire_at, status, COALESCE(failure_reason, ''),
       COALESCE(message_id, ''), created_at, updated_at, claimed_at, wake`

func scanSQLiteScheduled(row interface{ Scan(...any) error }) (*ScheduledChatMessage, error) {
	var m ScheduledChatMessage
	var fireAt, createdAt, updatedAt string
	var claimedAt sql.NullString
	if err := row.Scan(&m.ID, &m.SenderUserID, &m.ConversationKey, &m.ProjectID, &m.Content,
		&m.ReplyToID, &m.IdempotencyKey, &fireAt, &m.Status, &m.FailureReason,
		&m.MessageID, &createdAt, &updatedAt, &claimedAt, &m.Wake); err != nil {
		return nil, err
	}
	m.FireAt = parseSQLiteTime(fireAt)
	m.CreatedAt = parseSQLiteTime(createdAt)
	m.UpdatedAt = parseSQLiteTime(updatedAt)
	if claimedAt.Valid && claimedAt.String != "" {
		t := parseSQLiteTime(claimedAt.String)
		m.ClaimedAt = &t
	}
	return &m, nil
}

func (s *SqliteWebChatStore) CreateScheduledMessage(ctx context.Context, m *ScheduledChatMessage) (*ScheduledChatMessage, bool, error) {
	const query = `
INSERT INTO webchat_scheduled_message
    (id, sender_user_id, conversation_key, project_id, content, reply_to_id, idempotency_key,
     fire_at, wake, status, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (sender_user_id, idempotency_key) DO NOTHING
`
	res, err := s.db.ExecContext(ctx, query, m.ID, m.SenderUserID, m.ConversationKey, NullableString(m.ProjectID),
		m.Content, NullableString(m.ReplyToID), m.IdempotencyKey, SqliteScheduledTime(scheduledFireTime(m.FireAt)),
		m.Wake, m.Status, SqliteScheduledTime(m.CreatedAt), SqliteScheduledTime(m.UpdatedAt))
	if err != nil {
		return nil, false, fmt.Errorf("webchat store: create scheduled message: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("webchat store: create scheduled message: %w", err)
	}
	existed := n == 0
	row, err := scanSQLiteScheduled(s.db.QueryRowContext(ctx,
		`SELECT `+sqliteScheduledColumns+` FROM webchat_scheduled_message WHERE sender_user_id = ? AND idempotency_key = ?`,
		m.SenderUserID, m.IdempotencyKey))
	if err != nil {
		return nil, false, fmt.Errorf("webchat store: read scheduled message: %w", err)
	}
	return row, existed, nil
}

func (s *SqliteWebChatStore) GetScheduledMessage(ctx context.Context, senderUserID, id string) (*ScheduledChatMessage, error) {
	row, err := scanSQLiteScheduled(s.db.QueryRowContext(ctx,
		`SELECT `+sqliteScheduledColumns+` FROM webchat_scheduled_message WHERE id = ? AND sender_user_id = ?`,
		id, senderUserID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("webchat store: get scheduled message: %w", err)
	}
	return row, nil
}

func (s *SqliteWebChatStore) GetScheduledMessageByIdempotencyKey(ctx context.Context, senderUserID, idempotencyKey string) (*ScheduledChatMessage, error) {
	row, err := scanSQLiteScheduled(s.db.QueryRowContext(ctx,
		`SELECT `+sqliteScheduledColumns+` FROM webchat_scheduled_message WHERE sender_user_id = ? AND idempotency_key = ?`,
		senderUserID, idempotencyKey))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("webchat store: get scheduled message by idempotency key: %w", err)
	}
	return row, nil
}

func (s *SqliteWebChatStore) CountActiveScheduledMessages(ctx context.Context, senderUserID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM webchat_scheduled_message WHERE sender_user_id = ? AND status IN (?, ?)`,
		senderUserID, ScheduledMessagePending, ScheduledMessageSending).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("webchat store: count scheduled messages: %w", err)
	}
	return n, nil
}

func (s *SqliteWebChatStore) ListScheduledMessages(ctx context.Context, senderUserID, conversationKey string) ([]ScheduledChatMessage, error) {
	// Sent and cancelled rows are not listed; failed rows stay until the
	// user dismisses them or PurgeScheduledMessages removes them.
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sqliteScheduledColumns+` FROM webchat_scheduled_message
		  WHERE sender_user_id = ? AND conversation_key = ? AND status IN (?, ?, ?)
		  ORDER BY fire_at, created_at, id`,
		senderUserID, conversationKey, ScheduledMessagePending, ScheduledMessageSending, ScheduledMessageFailed)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list scheduled messages: %w", err)
	}
	return collectSQLiteScheduled(rows)
}

func collectSQLiteScheduled(rows *sql.Rows) ([]ScheduledChatMessage, error) {
	defer func() { _ = rows.Close() }()
	out := []ScheduledChatMessage{}
	for rows.Next() {
		m, err := scanSQLiteScheduled(rows)
		if err != nil {
			return nil, fmt.Errorf("webchat store: scan scheduled message: %w", err)
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: scan scheduled messages: %w", err)
	}
	return out, nil
}

func (s *SqliteWebChatStore) CancelScheduledMessage(ctx context.Context, senderUserID, id string, now time.Time) (bool, error) {
	return execOneRow("cancel scheduled message")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message SET status = ?, updated_at = ?
		  WHERE id = ? AND sender_user_id = ? AND status = ?`,
		ScheduledMessageCancelled, SqliteScheduledTime(now), id, senderUserID, ScheduledMessagePending))
}

func (s *SqliteWebChatStore) ListDueScheduledMessages(ctx context.Context, now time.Time, limit int) ([]ScheduledChatMessage, error) {
	// Window functions need SQLite 3.25+; both bundled drivers are newer.
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sqliteScheduledColumns+` FROM (
		    SELECT *, ROW_NUMBER() OVER (PARTITION BY sender_user_id ORDER BY fire_at, id) AS sender_rank
		      FROM webchat_scheduled_message
		     WHERE status = ? AND fire_at <= ?
		  ) AS due
		  WHERE sender_rank = 1
		  ORDER BY fire_at, id LIMIT ?`,
		ScheduledMessagePending, SqliteScheduledTime(now.UTC().Truncate(time.Second)), limit)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list due scheduled messages: %w", err)
	}
	return collectSQLiteScheduled(rows)
}

func (s *SqliteWebChatStore) NextDueScheduledMessage(ctx context.Context, senderUserID string, now time.Time) (*ScheduledChatMessage, error) {
	row, err := scanSQLiteScheduled(s.db.QueryRowContext(ctx,
		`SELECT `+sqliteScheduledColumns+` FROM webchat_scheduled_message
		  WHERE sender_user_id = ? AND status = ? AND fire_at <= ?
		  ORDER BY fire_at, id LIMIT 1`,
		senderUserID, ScheduledMessagePending, SqliteScheduledTime(now.UTC().Truncate(time.Second))))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("webchat store: next due scheduled message: %w", err)
	}
	return row, nil
}

func (s *SqliteWebChatStore) ClaimScheduledMessage(ctx context.Context, id string, now time.Time) (bool, error) {
	ts := SqliteScheduledTime(now)
	return execOneRow("claim scheduled message")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message SET status = ?, claimed_at = ?, updated_at = ?
		  WHERE id = ? AND status = ?`,
		ScheduledMessageSending, ts, ts, id, ScheduledMessagePending))
}

func (s *SqliteWebChatStore) ReleaseScheduledMessage(ctx context.Context, id string, claimedAt, now time.Time) (bool, error) {
	return execOneRow("release scheduled message")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message SET status = ?, claimed_at = NULL, updated_at = ?
		  WHERE id = ? AND status = ? AND claimed_at = ?`,
		ScheduledMessagePending, SqliteScheduledTime(now), id, ScheduledMessageSending, SqliteScheduledTime(claimedAt)))
}

func (s *SqliteWebChatStore) MarkScheduledMessageSent(ctx context.Context, id, messageID string, claimedAt, now time.Time) (bool, error) {
	return execOneRow("mark scheduled message sent")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message SET status = ?, message_id = ?, updated_at = ?
		  WHERE id = ? AND status = ? AND claimed_at = ?`,
		ScheduledMessageSent, messageID, SqliteScheduledTime(now), id, ScheduledMessageSending, SqliteScheduledTime(claimedAt)))
}

func (s *SqliteWebChatStore) MarkScheduledMessageFailed(ctx context.Context, id, reason string, claimedAt, now time.Time) (bool, error) {
	return execOneRow("mark scheduled message failed")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message SET status = ?, failure_reason = ?, updated_at = ?
		  WHERE id = ? AND status = ? AND claimed_at = ?`,
		ScheduledMessageFailed, reason, SqliteScheduledTime(now), id, ScheduledMessageSending, SqliteScheduledTime(claimedAt)))
}

func (s *SqliteWebChatStore) SendNowScheduledMessage(ctx context.Context, senderUserID, id string, fireAt, now time.Time) (bool, error) {
	return execOneRow("send now scheduled message")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message
		    SET status = ?, fire_at = ?, failure_reason = NULL, message_id = NULL, claimed_at = NULL, updated_at = ?
		  WHERE id = ? AND sender_user_id = ? AND status = ? AND failure_reason IN (?, ?, ?)`,
		ScheduledMessagePending, SqliteScheduledTime(scheduledFireTime(fireAt)), SqliteScheduledTime(now),
		id, senderUserID, ScheduledMessageFailed, ScheduledFailureMissed, ScheduledFailureInterrupted, ScheduledFailureWakeFailed))
}

func (s *SqliteWebChatStore) DismissScheduledMessage(ctx context.Context, senderUserID, id string, now time.Time) (bool, error) {
	return execOneRow("dismiss scheduled message")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message SET status = ?, updated_at = ?
		  WHERE id = ? AND sender_user_id = ? AND status = ?`,
		ScheduledMessageCancelled, SqliteScheduledTime(now), id, senderUserID, ScheduledMessageFailed))
}

func (s *SqliteWebChatStore) ListStuckScheduledMessages(ctx context.Context, claimedBefore time.Time, limit int) ([]ScheduledChatMessage, error) {
	// claimed_at keeps its fractional seconds, so it does not compare
	// correctly as text; the few sending rows are filtered here instead.
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sqliteScheduledColumns+` FROM webchat_scheduled_message WHERE status = ?`,
		ScheduledMessageSending)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list stuck scheduled messages: %w", err)
	}
	all, err := collectSQLiteScheduled(rows)
	if err != nil {
		return nil, err
	}
	return stuckScheduledMessages(all, claimedBefore, limit), nil
}

// stuckScheduledMessages returns up to limit of rows claimed before
// claimedBefore, oldest claim first.
func stuckScheduledMessages(rows []ScheduledChatMessage, claimedBefore time.Time, limit int) []ScheduledChatMessage {
	out := make([]ScheduledChatMessage, 0, len(rows))
	for _, m := range rows {
		if m.ClaimedAt != nil && m.ClaimedAt.Before(claimedBefore) {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ClaimedAt.Before(*out[j].ClaimedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *SqliteWebChatStore) MarkScheduledMessageInterrupted(ctx context.Context, id string, claimedAt, now time.Time) (bool, error) {
	return execOneRow("mark scheduled message interrupted")(s.db.ExecContext(ctx,
		`UPDATE webchat_scheduled_message SET status = ?, failure_reason = ?, updated_at = ?
		  WHERE id = ? AND status = ? AND claimed_at = ?`,
		ScheduledMessageFailed, ScheduledFailureInterrupted, SqliteScheduledTime(now),
		id, ScheduledMessageSending, SqliteScheduledTime(claimedAt)))
}

func (s *SqliteWebChatStore) PurgeScheduledMessages(ctx context.Context, finalBefore, failedBefore time.Time) (int64, error) {
	// The cutoffs are whole seconds, so a row updated within the second
	// after a cutoff may go too; retention is measured in days.
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM webchat_scheduled_message
		  WHERE (status IN (?, ?) AND updated_at < ?) OR (status = ? AND updated_at < ?)`,
		ScheduledMessageSent, ScheduledMessageCancelled, SqliteScheduledTime(finalBefore.UTC().Truncate(time.Second)),
		ScheduledMessageFailed, SqliteScheduledTime(failedBefore.UTC().Truncate(time.Second)))
	return scheduledRowsAffected(res, err, "purge scheduled messages")
}

func (s *SqliteWebChatStore) DeleteScheduledMessagesForConversation(ctx context.Context, conversationKey string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM webchat_scheduled_message WHERE conversation_key = ?`, conversationKey)
	return scheduledRowsAffected(res, err, "delete scheduled messages of conversation")
}

func (s *SqliteWebChatStore) DeleteScheduledMessagesForSender(ctx context.Context, senderUserID string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM webchat_scheduled_message WHERE sender_user_id = ?`, senderUserID)
	return scheduledRowsAffected(res, err, "delete scheduled messages of sender")
}

// scheduledRowsAffected returns the row count of a DELETE.
func scheduledRowsAffected(res sql.Result, err error, what string) (int64, error) {
	if err != nil {
		return 0, fmt.Errorf("webchat store: %s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("webchat store: %s: %w", what, err)
	}
	return n, nil
}

// execOneRow returns a check that an UPDATE for operation op affected
// exactly one row; errors name the operation.
func execOneRow(op string) func(sql.Result, error) (bool, error) {
	return func(res sql.Result, err error) (bool, error) {
		if err != nil {
			return false, fmt.Errorf("webchat store: %s: %w", op, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("webchat store: %s: %w", op, err)
		}
		return n == 1, nil
	}
}
