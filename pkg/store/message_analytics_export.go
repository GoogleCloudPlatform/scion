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
	"time"
)

// MessageAnalyticsExportStateSection is the hub_settings section key storing
// the durable export cursor and metadata for MessageEventsStream.
const MessageAnalyticsExportStateSection = "analytics_export_message_events_state"

// MessageExportCursor is the analytics export watermark for the messages table.
// Rows are ordered by (created ASC, id ASC). When ID is empty (for example on
// first-enablement forward-only cursor initialization at DBNow()), all rows
// with created <= CreatedAt are treated as at or before the cursor.
type MessageExportCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id,omitempty"`
}

// MessageAnalyticsExportState holds durable state for the Hub analytics
// exporter's message_events stream (stored in hub_settings under
// MessageAnalyticsExportStateSection).
type MessageAnalyticsExportState struct {
	Cursor              *MessageExportCursor `json:"cursor,omitempty"`
	InitialCursorAt     *time.Time           `json:"initial_cursor_at,omitempty"`
	LastExportAt        *time.Time           `json:"last_export_at,omitempty"`
	LastObjectKey       string               `json:"last_object_key,omitempty"`
	LastOverlapCursorID string               `json:"last_overlap_cursor_id,omitempty"`
}

// MessageExportRow carries the allowlisted metadata projection of one committed
// messages row (joined with webchat_message_ext for legacy reply_to_id
// fallback). Raw message bodies (msg) and delegate addresses (on_behalf_of) are
// never loaded into this struct; only UTF-8 byte length and boolean origin
// flags are projected from SQL.
type MessageExportRow struct {
	ID                   string
	ProjectID            string
	ConversationID       *string
	ConversationSeq      *int64
	CreatedAt            time.Time
	Sender               string
	SenderID             string
	Recipient            string
	RecipientID          string
	AgentID              string
	Type                 string
	Channel              string
	Urgent               bool
	Broadcasted          bool
	ChatV2Origin         bool
	FanoutCopy           bool
	FanoutPrimaryID      *string
	ReplyToMessageID     *string
	SourceConversationID *string
	SourceMessageID      *string
	SenderProjectID      *string
	RecipientProjectID   *string
	IsScheduled          bool
	IsTriggered          bool
	IsDelegated          bool
	MsgBytes             int64
}

// MessageAnalyticsExportStore defines durable cursor state and commit-order-safe
// paging queries for exporting message_events metadata to object storage.
type MessageAnalyticsExportStore interface {
	// GetMessageAnalyticsExportState loads the persisted message_events export
	// state from hub_settings. Returns a zero-value state (not an error) when
	// no row exists yet.
	GetMessageAnalyticsExportState(ctx context.Context) (*MessageAnalyticsExportState, error)

	// SaveMessageAnalyticsExportState persists the message_events export state
	// in hub_settings.
	SaveMessageAnalyticsExportState(ctx context.Context, state *MessageAnalyticsExportState) error

	// ListMessagesForExport returns up to limit message metadata rows ordered by
	// (created ASC, id ASC) strictly after `after` (when non-nil) and with
	// created <= createdBefore (commit-order safety lag window).
	ListMessagesForExport(ctx context.Context, after *MessageExportCursor, createdBefore time.Time, limit int) ([]*MessageExportRow, error)

	// OldestUnexportedMessageCreatedAt returns the created timestamp of the
	// oldest messages row strictly after `after` (ignoring the lag window), or
	// (nil, nil) when no unexported rows exist.
	OldestUnexportedMessageCreatedAt(ctx context.Context, after *MessageExportCursor) (*time.Time, error)

	// CountUnexportedMessagesBefore returns the number of messages strictly
	// after `after` (or all messages when `after` is nil) whose created
	// timestamp is strictly before `createdBefore`.
	CountUnexportedMessagesBefore(ctx context.Context, after *MessageExportCursor, createdBefore time.Time) (int64, error)

	// CountMessagesCreatedInWindow returns the number of messages with
	// startInclusive <= created < endExclusive. Used for lightweight
	// reconciliation of late commits older than the overlap lookback window.
	CountMessagesCreatedInWindow(ctx context.Context, startInclusive, endExclusive time.Time) (int64, error)
}
