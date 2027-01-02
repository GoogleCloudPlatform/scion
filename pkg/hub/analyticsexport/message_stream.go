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

package analyticsexport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// StreamMessageEvents is the canonical stream name for Hub message_events
// analytics exports.
const StreamMessageEvents = "message_events"

// DefaultMessageExportMaxHold bounds how long message retention sweeps may
// hold back expired messages behind a stalled MessageExportCursor before DB
// hygiene takes precedence.
const DefaultMessageExportMaxHold = 7 * 24 * time.Hour

// DefaultMessageLookbackWindow is the overlap lookback behind cursor.CreatedAt
// used by MessageEventsStream to capture transactions that commit slightly out
// of order or with an explicit CreatedAt behind the high-water cursor.
const DefaultMessageLookbackWindow = 5 * time.Minute

// MessageStreamOption configures a MessageEventsStream.
type MessageStreamOption func(*MessageEventsStream)

// WithMessageProducerBuild overrides the producer_build stamped on exported
// MessageExportRecordV1 rows (defaults to telemetrycontract.ProducerBuild()).
func WithMessageProducerBuild(build string) MessageStreamOption {
	return func(s *MessageEventsStream) {
		if build != "" {
			s.producerBuild = build
		}
	}
}

// WithMessageClock overrides the clock used for first-enablement forward-only
// cursor initialization (typically store.DBNow).
func WithMessageClock(fn func(context.Context) (time.Time, error)) MessageStreamOption {
	return func(s *MessageEventsStream) {
		if fn != nil {
			s.clock = fn
		}
	}
}

// WithMessageLogger sets the structured logger used by MessageEventsStream.
func WithMessageLogger(l *slog.Logger) MessageStreamOption {
	return func(s *MessageEventsStream) {
		if l != nil {
			s.logger = l
		}
	}
}

// MessageExportRecordFromRow projects a store.MessageExportRow into the
// allowlisted MessageExportRecordV1 wire shape, enforcing strict typed ID
// validation and closed-enum projection.
func MessageExportRecordFromRow(hubID, producerBuild string, row *store.MessageExportRow) telemetrycontract.MessageExportRecordV1 {
	if producerBuild == "" {
		producerBuild = telemetrycontract.ProducerBuild()
	}

	var idRedacted bool
	msgID, red := telemetrycontract.SanitizeUUID(row.ID)
	if red {
		idRedacted = true
	}
	projID, red := telemetrycontract.SanitizeUUID(row.ProjectID)
	if red {
		idRedacted = true
	}

	senderKind := telemetrycontract.ParsePrincipalKind(row.Sender)
	recipientKind := telemetrycontract.ParsePrincipalKind(row.Recipient)
	msgType := telemetrycontract.SanitizeMessageType(row.Type)

	rec := telemetrycontract.MessageExportRecordV1{
		SchemaVersion:        telemetrycontract.MessageExportSchemaVersionV1,
		ProducerBuild:        producerBuild,
		HubID:                hubID,
		MessageID:            msgID,
		ProjectID:            projID,
		ConversationID:       sanitizeUUIDPtr(row.ConversationID, &idRedacted),
		ConversationSeq:      row.ConversationSeq,
		EventTS:              row.CreatedAt.UTC().Format(time.RFC3339Nano),
		SenderKind:           senderKind,
		SenderID:             sanitizePrincipalIDPtr(row.SenderID, &idRedacted),
		RecipientKind:        recipientKind,
		RecipientID:          sanitizePrincipalIDPtr(row.RecipientID, &idRedacted),
		AgentID:              sanitizeUUIDStringPtr(row.AgentID, &idRedacted),
		IDRedacted:           idRedacted,
		MsgType:              msgType,
		Channel:              telemetrycontract.SanitizeChannel(row.Channel),
		IsBookkeeping:        telemetrycontract.IsBookkeepingMessage(msgType, recipientKind),
		Urgent:               row.Urgent,
		Broadcasted:          row.Broadcasted,
		ChatV2Origin:         row.ChatV2Origin,
		FanoutCopy:           row.FanoutCopy,
		FanoutPrimaryID:      sanitizeUUIDPtr(row.FanoutPrimaryID, &idRedacted),
		ReplyToMessageID:     sanitizeUUIDPtr(row.ReplyToMessageID, &idRedacted),
		SourceConversationID: sanitizeUUIDPtr(row.SourceConversationID, &idRedacted),
		SourceMessageID:      sanitizeUUIDPtr(row.SourceMessageID, &idRedacted),
		SenderProjectID:      sanitizeUUIDPtr(row.SenderProjectID, &idRedacted),
		RecipientProjectID:   sanitizeUUIDPtr(row.RecipientProjectID, &idRedacted),
		IsScheduled:          row.IsScheduled,
		IsTriggered:          row.IsTriggered,
		IsDelegated:          row.IsDelegated,
		MsgBytes:             row.MsgBytes,
	}
	return rec.Normalize()
}

func sanitizeUUIDPtr(in *string, redacted *bool) *string {
	if in == nil || *in == "" {
		return nil
	}
	val, red := telemetrycontract.SanitizeUUID(*in)
	if red {
		*redacted = true
		return nil
	}
	if val == "" {
		return nil
	}
	return &val
}

func sanitizePrincipalIDPtr(in string, redacted *bool) *string {
	if in == "" {
		return nil
	}
	val, red := telemetrycontract.SanitizePrincipalID(in)
	if red {
		*redacted = true
		return nil
	}
	if val == "" {
		return nil
	}
	return &val
}

func sanitizeUUIDStringPtr(in string, redacted *bool) *string {
	if in == "" {
		return nil
	}
	val, red := telemetrycontract.SanitizeUUID(in)
	if red {
		*redacted = true
		return nil
	}
	if val == "" {
		return nil
	}
	return &val
}

// MessageEventsStream exports allowlisted metadata from committed messages rows
// ordered by (created ASC, id ASC) with commit-order lag safety and a durable
// cursor in hub_settings (analytics_export_message_events_state).
//
// On first enablement (when no cursor exists in hub_settings), it initializes
// the cursor to DBNow() so enabling on a mature Hub starts forward-only without
// dumping historical bursts.
type MessageEventsStream struct {
	store          store.MessageAnalyticsExportStore
	hubID          string
	producerBuild  string
	lookbackWindow time.Duration
	clock          func(context.Context) (time.Time, error)
	logger         *slog.Logger

	mu           sync.Mutex
	seenLookback map[string]time.Time
}

var (
	_ Stream                 = (*MessageEventsStream)(nil)
	_ LastExportTimeProvider = (*MessageEventsStream)(nil)
)

// NewMessageEventsStream constructs a MessageEventsStream backed by st.
func NewMessageEventsStream(st store.MessageAnalyticsExportStore, hubID string, opts ...MessageStreamOption) *MessageEventsStream {
	s := &MessageEventsStream{
		store:          st,
		hubID:          hubID,
		producerBuild:  telemetrycontract.ProducerBuild(),
		lookbackWindow: DefaultMessageLookbackWindow,
		logger:         slog.Default(),
		seenLookback:   make(map[string]time.Time),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Name implements Stream.
func (s *MessageEventsStream) Name() string {
	return StreamMessageEvents
}

// LastExportAt implements LastExportTimeProvider.
func (s *MessageEventsStream) LastExportAt(ctx context.Context) (*time.Time, error) {
	if s.store == nil {
		return nil, errors.New("message_events stream: store is nil")
	}
	st, err := s.store.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		return nil, err
	}
	return st.LastExportAt, nil
}

// MessageExportCursor returns the durable export watermark for message_events.
// Returns (nil, nil) until the stream's initial cursor has been persisted.
func (s *MessageEventsStream) MessageExportCursor(ctx context.Context) (*store.MessageExportCursor, error) {
	if s.store == nil {
		return nil, errors.New("message_events stream: store is nil")
	}
	st, err := s.store.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		return nil, err
	}
	if st == nil || st.Cursor == nil {
		return nil, nil
	}
	cur := *st.Cursor
	cur.CreatedAt = cur.CreatedAt.UTC()
	return &cur, nil
}

// NextBatch implements Stream.
func (s *MessageEventsStream) NextBatch(ctx context.Context, now time.Time, cfg Config) (Batch, error) {
	if s.store == nil {
		return Batch{}, errors.New("message_events stream: store is nil")
	}
	st, err := s.store.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		return Batch{}, fmt.Errorf("load message export state: %w", err)
	}

	// First enablement: initialize cursor forward-only at DBNow() (not epoch)
	// so enabling on a mature Hub does not dump months of historical messages.
	if st == nil || st.Cursor == nil {
		initNow := now.UTC()
		if s.clock != nil {
			if t, clockErr := s.clock(ctx); clockErr == nil {
				initNow = t.UTC()
			}
		}
		if err := s.store.SaveMessageAnalyticsExportState(ctx, &store.MessageAnalyticsExportState{
			Cursor: &store.MessageExportCursor{
				CreatedAt: initNow,
			},
		}); err != nil {
			return Batch{}, fmt.Errorf("initialize message export cursor: %w", err)
		}
		s.logger.Info("analytics export: initialized message_events forward-only cursor",
			"stream", StreamMessageEvents,
			"cursor_ts", initNow.Format(time.RFC3339Nano),
		)
		return Batch{}, nil
	}

	createdBefore := now.UTC().Add(-cfg.LagWindow)
	queryAfter := st.Cursor
	if s.lookbackWindow > 0 {
		queryAfter = &store.MessageExportCursor{
			CreatedAt: st.Cursor.CreatedAt.UTC().Add(-s.lookbackWindow),
		}
	}
	rows, err := s.store.ListMessagesForExport(ctx, queryAfter, createdBefore, cfg.BatchSize)
	if err != nil {
		return Batch{}, fmt.Errorf("list messages for export: %w", err)
	}
	if len(rows) == 0 {
		return Batch{}, nil
	}

	// Filter out rows already exported within the overlap lookback window in
	// this process so steady-state ticks never loop on overlap rows, while
	// capturing any late-committed rows whose CreatedAt fell behind the
	// high-water cursor within lookbackWindow.
	filtered := make([]*store.MessageExportRow, 0, len(rows))
	s.mu.Lock()
	for _, row := range rows {
		if _, seen := s.seenLookback[row.ID]; seen {
			continue
		}
		filtered = append(filtered, row)
	}
	s.mu.Unlock()
	if len(filtered) == 0 {
		return Batch{}, nil
	}

	encoded := make([][]byte, 0, len(filtered))
	exportedRows := make([]*store.MessageExportRow, 0, len(filtered))
	for _, row := range filtered {
		rec := MessageExportRecordFromRow(s.hubID, s.producerBuild, row)
		line, err := rec.MarshalNDJSONLine()
		if err != nil {
			return Batch{}, fmt.Errorf("marshal message_event %s: %w", row.ID, err)
		}
		encoded = append(encoded, line)
		exportedRows = append(exportedRows, row)
	}

	// High-water cursor advances monotonically (never moves backward on a
	// late-committed row).
	nextCursor := &store.MessageExportCursor{
		CreatedAt: st.Cursor.CreatedAt.UTC(),
		ID:        st.Cursor.ID,
	}
	for _, row := range exportedRows {
		if messageCursorAfter(row.CreatedAt.UTC(), row.ID, nextCursor) {
			nextCursor = &store.MessageExportCursor{
				CreatedAt: row.CreatedAt.UTC(),
				ID:        row.ID,
			}
		}
	}

	return Batch{
		Rows: encoded,
		Ack: func(ackCtx context.Context, res WriteResult) error {
			writtenAt := res.WrittenAt.UTC()
			if err := s.store.SaveMessageAnalyticsExportState(ackCtx, &store.MessageAnalyticsExportState{
				Cursor:        nextCursor,
				LastExportAt:  &writtenAt,
				LastObjectKey: res.ObjectPath,
			}); err != nil {
				return err
			}
			s.recordExportedLookback(exportedRows, nextCursor.CreatedAt)
			return nil
		},
	}, nil
}

func messageCursorAfter(ts time.Time, id string, cur *store.MessageExportCursor) bool {
	if cur == nil {
		return true
	}
	curTS := cur.CreatedAt.UTC()
	if ts.After(curTS) {
		return true
	}
	if ts.Equal(curTS) {
		return cur.ID == "" || id > cur.ID
	}
	return false
}

func (s *MessageEventsStream) recordExportedLookback(rows []*store.MessageExportRow, highWater time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenLookback == nil {
		s.seenLookback = make(map[string]time.Time)
	}
	for _, r := range rows {
		s.seenLookback[r.ID] = r.CreatedAt.UTC()
	}
	evictBefore := highWater.UTC().Add(-s.lookbackWindow - time.Minute)
	for id, ts := range s.seenLookback {
		if ts.Before(evictBefore) {
			delete(s.seenLookback, id)
		}
	}
}

// UnexportedLag implements Stream.
func (s *MessageEventsStream) UnexportedLag(ctx context.Context, now time.Time) (time.Duration, error) {
	if s.store == nil {
		return 0, errors.New("message_events stream: store is nil")
	}
	st, err := s.store.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		return 0, err
	}
	if st == nil || st.Cursor == nil {
		return 0, nil
	}
	oldest, err := s.store.OldestUnexportedMessageCreatedAt(ctx, st.Cursor)
	if err != nil {
		return 0, err
	}
	if oldest == nil {
		return 0, nil
	}
	lag := now.UTC().Sub(oldest.UTC())
	if lag < 0 {
		return 0, nil
	}
	return lag, nil
}
