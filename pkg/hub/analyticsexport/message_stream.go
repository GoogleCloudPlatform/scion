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

const maxMessageOverlapPages = 1000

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
// First-export snapshot semantics: each committed row is exported once as a
// snapshot at export time (mutable fields such as fanout_copy or
// conversation_id may change later). On first enablement (when no cursor exists
// in hub_settings), it initializes an ID-less cursor at DBNow() so enabling on
// a mature Hub starts strictly forward-only without dumping historical bursts.
//
// Forward paging always queries strictly after the durable (created, id) cursor
// so seen rows in the 5-minute overlap lookback window can never stall forward
// progress or end catch-up prematurely. After a restart or replica handoff,
// the existing durable cursor is pinned in pendingOverlapAnchor so its 5-minute
// overlap window is always scanned and never abandoned even if forward rows
// fill BatchSize on the first tick. Late commits older than the 5-minute
// overlap lookback bound are reconciled authoritatively via Hub-vs-BigQuery
// source count checks rather than per-process heuristics.
type MessageEventsStream struct {
	store          store.MessageAnalyticsExportStore
	hubID          string
	producerBuild  string
	lookbackWindow time.Duration
	clock          func(context.Context) (time.Time, error)
	logger         *slog.Logger

	mu                   sync.Mutex
	hasSeenInProcess     bool
	pendingOverlapAnchor *store.MessageExportCursor
	lastAckedCursor      *store.MessageExportCursor
	seenLookback         map[string]time.Time
}

var (
	_ Stream                      = (*MessageEventsStream)(nil)
	_ LastExportTimeProvider      = (*MessageEventsStream)(nil)
	_ MessageExportCursorProvider = (*MessageEventsStream)(nil)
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

// OldestUnexportedMessageCreatedAt implements MessageExportCursorProvider.
// When no cursor has been persisted yet — or when the persisted state row
// cannot be loaded/parsed — it falls back to querying with cursor = nil so
// retention guards and health checks still enforce the 7d max-hold bound.
func (s *MessageEventsStream) OldestUnexportedMessageCreatedAt(ctx context.Context) (*time.Time, error) {
	if s.store == nil {
		return nil, errors.New("message_events stream: store is nil")
	}
	var cur *store.MessageExportCursor
	if st, err := s.store.GetMessageAnalyticsExportState(ctx); err == nil && st != nil {
		cur = st.Cursor
	}
	return s.store.OldestUnexportedMessageCreatedAt(ctx, cur)
}

// CountUnexportedMessagesBefore implements MessageExportCursorProvider.
// Falls back to cursor = nil if the persisted state row cannot be loaded/parsed.
func (s *MessageEventsStream) CountUnexportedMessagesBefore(ctx context.Context, createdBefore time.Time) (int64, error) {
	if s.store == nil {
		return 0, errors.New("message_events stream: store is nil")
	}
	var cur *store.MessageExportCursor
	if st, err := s.store.GetMessageAnalyticsExportState(ctx); err == nil && st != nil {
		cur = st.Cursor
	}
	return s.store.CountUnexportedMessagesBefore(ctx, cur, createdBefore)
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

	// First enablement: initialize cursor strictly forward-only at DBNow()
	// (not epoch) so enabling on a mature Hub does not dump historical bursts.
	if st == nil || st.Cursor == nil {
		initNow := now.UTC()
		if s.clock != nil {
			if t, clockErr := s.clock(ctx); clockErr == nil {
				initNow = t.UTC()
			}
		}
		initCur := &store.MessageExportCursor{CreatedAt: initNow}
		if err := s.store.SaveMessageAnalyticsExportState(ctx, &store.MessageAnalyticsExportState{
			Cursor:          initCur,
			InitialCursorAt: &initNow,
		}); err != nil {
			return Batch{}, fmt.Errorf("initialize message export cursor: %w", err)
		}
		s.mu.Lock()
		s.hasSeenInProcess = true
		s.pendingOverlapAnchor = nil
		s.lastAckedCursor = &store.MessageExportCursor{CreatedAt: initNow}
		s.mu.Unlock()
		s.logger.Info("analytics export: initialized message_events forward-only cursor",
			"stream", StreamMessageEvents,
			"cursor_ts", initNow.UTC().Format(time.RFC3339Nano),
		)
		return Batch{}, nil
	}

	// Detect external cursor movement (e.g. another replica held the singleton
	// lock and advanced the cursor) or fresh process startup.
	s.syncInProcessBaseline(st.Cursor)

	createdBefore := now.UTC().Add(-cfg.LagWindow)

	// Phase 1: forward pass strictly after the durable (created, id) cursor.
	// Seen rows from the overlap window never consume forward page capacity.
	forwardRows, err := s.store.ListMessagesForExport(ctx, st.Cursor, createdBefore, cfg.BatchSize)
	if err != nil {
		return Batch{}, fmt.Errorf("list messages for export: %w", err)
	}

	combined := make([]*store.MessageExportRow, 0, cfg.BatchSize)
	forwardIDs := make(map[string]struct{}, len(forwardRows))
	for _, r := range forwardRows {
		combined = append(combined, r)
		forwardIDs[r.ID] = struct{}{}
	}

	// Phase 2: separate keyset-paginated overlap lookback pass for late commits
	// within [anchor.CreatedAt - 5m, anchor.CreatedAt].
	//
	// If a restart/external-takeover anchor is pending (pendingOverlapAnchor != nil),
	// scan that pinned anchor's window so it is never abandoned even if forward
	// rows moved st.Cursor >5m ahead on an earlier tick. Otherwise scan st.Cursor's
	// window whenever st.Cursor.ID != "" and remaining batch space exists.
	var clearedPendingAnchor bool
	if s.lookbackWindow > 0 && len(combined) < cfg.BatchSize {
		s.mu.Lock()
		pendingAnchor := s.pendingOverlapAnchor
		s.mu.Unlock()

		var overlapAnchor *store.MessageExportCursor
		scanningPending := false
		if pendingAnchor != nil && pendingAnchor.ID != "" {
			overlapAnchor = pendingAnchor
			scanningPending = true
		} else if st.Cursor.ID != "" {
			overlapAnchor = st.Cursor
		}

		if overlapAnchor != nil {
			overlapRows, exhausted, scanErr := s.scanOverlapWindow(
				ctx,
				overlapAnchor,
				st.InitialCursorAt,
				createdBefore,
				cfg.BatchSize,
				cfg.BatchSize-len(combined),
				forwardIDs,
			)
			if scanErr != nil {
				return Batch{}, fmt.Errorf("scan message export overlap window: %w", scanErr)
			}
			combined = append(combined, overlapRows...)
			if scanningPending && exhausted {
				clearedPendingAnchor = true
			}
		}
	}

	if len(combined) == 0 {
		if clearedPendingAnchor {
			s.mu.Lock()
			s.pendingOverlapAnchor = nil
			s.hasSeenInProcess = true
			s.mu.Unlock()
		}
		return Batch{}, nil
	}

	encoded := make([][]byte, 0, len(combined))
	for _, row := range combined {
		rec := MessageExportRecordFromRow(s.hubID, s.producerBuild, row)
		line, err := rec.MarshalNDJSONLine()
		if err != nil {
			return Batch{}, fmt.Errorf("marshal message_event %s: %w", row.ID, err)
		}
		encoded = append(encoded, line)
	}

	// High-water cursor advances monotonically (never moves backward on a
	// late-committed overlap row).
	nextCursor := &store.MessageExportCursor{
		CreatedAt: st.Cursor.CreatedAt.UTC(),
		ID:        st.Cursor.ID,
	}
	for _, row := range combined {
		if messageCursorAfter(row.CreatedAt.UTC(), row.ID, nextCursor) {
			nextCursor = &store.MessageExportCursor{
				CreatedAt: row.CreatedAt.UTC(),
				ID:        row.ID,
			}
		}
	}

	initialCursorAt := st.InitialCursorAt
	return Batch{
		Rows: encoded,
		Ack: func(ackCtx context.Context, res WriteResult) error {
			writtenAt := res.WrittenAt.UTC()
			if err := s.store.SaveMessageAnalyticsExportState(ackCtx, &store.MessageAnalyticsExportState{
				Cursor:          nextCursor,
				InitialCursorAt: initialCursorAt,
				LastExportAt:    &writtenAt,
				LastObjectKey:   res.ObjectPath,
			}); err != nil {
				return err
			}
			s.recordExportedRows(combined, nextCursor, clearedPendingAnchor)
			return nil
		},
	}, nil
}

// syncInProcessBaseline checks whether this stream instance is starting fresh
// on an existing durable cursor or whether another replica advanced the durable
// cursor externally, pinning pendingOverlapAnchor so the 5m overlap window is
// always scanned.
func (s *MessageEventsStream) syncInProcessBaseline(cur *store.MessageExportCursor) {
	s.mu.Lock()
	defer s.mu.Unlock()

	curTS := cur.CreatedAt.UTC()
	if s.lastAckedCursor == nil {
		s.lastAckedCursor = &store.MessageExportCursor{CreatedAt: curTS, ID: cur.ID}
		if cur.ID != "" && s.pendingOverlapAnchor == nil {
			s.pendingOverlapAnchor = &store.MessageExportCursor{CreatedAt: curTS, ID: cur.ID}
		}
		return
	}

	if !s.lastAckedCursor.CreatedAt.Equal(curTS) || s.lastAckedCursor.ID != cur.ID {
		s.lastAckedCursor = &store.MessageExportCursor{CreatedAt: curTS, ID: cur.ID}
		if cur.ID != "" {
			s.pendingOverlapAnchor = &store.MessageExportCursor{CreatedAt: curTS, ID: cur.ID}
		}
	}
}

// scanOverlapWindow walks [anchor.CreatedAt - lookbackWindow, anchor.CreatedAt]
// using its own keyset cursor so seen rows never stall progress or hide late
// commits beyond page 1 of the window. Returns (unseenRows, exhausted, err).
func (s *MessageEventsStream) scanOverlapWindow(
	ctx context.Context,
	anchor *store.MessageExportCursor,
	initialCursorAt *time.Time,
	createdBefore time.Time,
	pageSize int,
	remaining int,
	forwardIDs map[string]struct{},
) ([]*store.MessageExportRow, bool, error) {
	if remaining <= 0 || pageSize <= 0 {
		return nil, false, nil
	}
	windowStart := anchor.CreatedAt.UTC().Add(-s.lookbackWindow)
	strictAfterFloor := false
	if initialCursorAt != nil && windowStart.Before(initialCursorAt.UTC()) {
		windowStart = initialCursorAt.UTC()
		strictAfterFloor = true
	}
	windowEnd := anchor.CreatedAt.UTC()
	if createdBefore.Before(windowEnd) {
		windowEnd = createdBefore.UTC()
	}
	if windowEnd.Before(windowStart) {
		return nil, true, nil
	}

	scanAfter := &store.MessageExportCursor{CreatedAt: windowStart.Add(-time.Nanosecond)}
	if strictAfterFloor {
		scanAfter = &store.MessageExportCursor{CreatedAt: windowStart}
	}
	var unseen []*store.MessageExportRow
	exhausted := false
	for page := 0; page < maxMessageOverlapPages; page++ {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		rows, err := s.store.ListMessagesForExport(ctx, scanAfter, windowEnd, pageSize)
		if err != nil {
			return nil, false, err
		}
		if len(rows) == 0 {
			exhausted = true
			break
		}
		hitLimit := false
		s.mu.Lock()
		for _, r := range rows {
			// Skip rows past anchor (they belong to forward paging).
			if messageCursorAfter(r.CreatedAt.UTC(), r.ID, anchor) {
				continue
			}
			if _, inFwd := forwardIDs[r.ID]; inFwd {
				continue
			}
			if _, seen := s.seenLookback[r.ID]; seen {
				continue
			}
			unseen = append(unseen, r)
			if len(unseen) >= remaining {
				hitLimit = true
				break
			}
		}
		s.mu.Unlock()
		if hitLimit {
			break
		}
		last := rows[len(rows)-1]
		scanAfter = &store.MessageExportCursor{CreatedAt: last.CreatedAt.UTC(), ID: last.ID}
		if len(rows) < pageSize {
			exhausted = true
			break
		}
	}
	return unseen, exhausted, nil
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

func (s *MessageEventsStream) recordExportedRows(rows []*store.MessageExportRow, nextCursor *store.MessageExportCursor, clearedPendingAnchor bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clearedPendingAnchor {
		s.pendingOverlapAnchor = nil
		s.hasSeenInProcess = true
	} else if s.pendingOverlapAnchor == nil {
		s.hasSeenInProcess = true
	}
	s.lastAckedCursor = &store.MessageExportCursor{
		CreatedAt: nextCursor.CreatedAt.UTC(),
		ID:        nextCursor.ID,
	}
	if s.seenLookback == nil {
		s.seenLookback = make(map[string]time.Time)
	}
	for _, r := range rows {
		s.seenLookback[r.ID] = r.CreatedAt.UTC()
	}
	highWater := nextCursor.CreatedAt.UTC()
	evictBefore := highWater.Add(-s.lookbackWindow - time.Minute)
	if s.pendingOverlapAnchor != nil {
		if anchorFloor := s.pendingOverlapAnchor.CreatedAt.UTC().Add(-s.lookbackWindow - time.Minute); anchorFloor.Before(evictBefore) {
			evictBefore = anchorFloor
		}
	}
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
