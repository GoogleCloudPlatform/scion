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
	"sync/atomic"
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

const (
	messageLateCommitBucketSize = 5 * time.Minute
	maxMessageOverlapPages      = 1000
	maxTrackedLateCommitBuckets = 24 // 2 hours of 5m buckets
)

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
// progress or end catch-up prematurely. When the forward pass returns fewer
// than BatchSize rows, a separate keyset-paginated overlap pass scans
// [cursor.CreatedAt - 5m, cursor.CreatedAt] for late-committed rows.
type MessageEventsStream struct {
	store          store.MessageAnalyticsExportStore
	hubID          string
	producerBuild  string
	lookbackWindow time.Duration
	clock          func(context.Context) (time.Time, error)
	logger         *slog.Logger

	mu               sync.Mutex
	hasSeenInProcess bool
	seenLookback     map[string]time.Time
	bucketExported   map[int64]int64
	bucketChecked    map[int64]int64
	lateCommitsTotal atomic.Int64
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
		bucketExported: make(map[int64]int64),
		bucketChecked:  make(map[int64]int64),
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

// LateCommitsTotal returns the cumulative count of late-committed messages
// detected in buckets older than the 5-minute overlap lookback window.
func (s *MessageEventsStream) LateCommitsTotal() int64 {
	return s.lateCommitsTotal.Load()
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
// When no cursor has been persisted yet, it returns the oldest message in the
// messages table so retention guards and health checks still enforce the 7d
// max-hold bound even if storage or exporter setup is broken.
func (s *MessageEventsStream) OldestUnexportedMessageCreatedAt(ctx context.Context) (*time.Time, error) {
	if s.store == nil {
		return nil, errors.New("message_events stream: store is nil")
	}
	st, err := s.store.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		return nil, err
	}
	var cur *store.MessageExportCursor
	if st != nil {
		cur = st.Cursor
	}
	return s.store.OldestUnexportedMessageCreatedAt(ctx, cur)
}

// CountUnexportedMessagesBefore implements MessageExportCursorProvider.
func (s *MessageEventsStream) CountUnexportedMessagesBefore(ctx context.Context, createdBefore time.Time) (int64, error) {
	if s.store == nil {
		return 0, errors.New("message_events stream: store is nil")
	}
	st, err := s.store.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		return 0, err
	}
	var cur *store.MessageExportCursor
	if st != nil {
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
		if err := s.store.SaveMessageAnalyticsExportState(ctx, &store.MessageAnalyticsExportState{
			Cursor: &store.MessageExportCursor{
				CreatedAt: initNow,
			},
			InitialCursorAt: &initNow,
		}); err != nil {
			return Batch{}, fmt.Errorf("initialize message export cursor: %w", err)
		}
		s.logger.Info("analytics export: initialized message_events forward-only cursor",
			"stream", StreamMessageEvents,
			"cursor_ts", initNow.UTC().Format(time.RFC3339Nano),
		)
		return Batch{}, nil
	}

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
	// within [cursor.CreatedAt - 5m, cursor.CreatedAt]. Never runs on the
	// initial ID-less DBNow() cursor (preserving strict forward-only start) and
	// never runs when forwardRows already filled cfg.BatchSize (keeping catch-up
	// mode intact).
	ranOverlap := false
	if st.Cursor.ID != "" && s.lookbackWindow > 0 && len(combined) < cfg.BatchSize {
		s.mu.Lock()
		inProc := s.hasSeenInProcess
		s.mu.Unlock()
		shouldScanOverlap := inProc || st.LastOverlapCursorID != st.Cursor.ID
		if shouldScanOverlap {
			overlapRows, scanErr := s.scanOverlapWindow(ctx, st.Cursor, st.InitialCursorAt, createdBefore, cfg.BatchSize, cfg.BatchSize-len(combined), forwardIDs)
			if scanErr != nil {
				return Batch{}, fmt.Errorf("scan message export overlap window: %w", scanErr)
			}
			combined = append(combined, overlapRows...)
			ranOverlap = true
		}
	}

	// Reconcile any aged 5-minute buckets older than the overlap window to
	// detect and log rare late commits outside the 5m lookback.
	reconcileRef := st.Cursor.CreatedAt.UTC()
	if createdBefore.After(reconcileRef) {
		reconcileRef = createdBefore
	}
	s.reconcileAgedBuckets(ctx, reconcileRef)

	if len(combined) == 0 {
		if ranOverlap && st.LastOverlapCursorID != st.Cursor.ID {
			stCopy := *st
			stCopy.LastOverlapCursorID = st.Cursor.ID
			_ = s.store.SaveMessageAnalyticsExportState(ctx, &stCopy)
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

	lastOverlapID := st.LastOverlapCursorID
	if ranOverlap || nextCursor.ID != st.Cursor.ID {
		lastOverlapID = nextCursor.ID
	}

	initialCursorAt := st.InitialCursorAt
	return Batch{
		Rows: encoded,
		Ack: func(ackCtx context.Context, res WriteResult) error {
			writtenAt := res.WrittenAt.UTC()
			if err := s.store.SaveMessageAnalyticsExportState(ackCtx, &store.MessageAnalyticsExportState{
				Cursor:              nextCursor,
				InitialCursorAt:     initialCursorAt,
				LastExportAt:        &writtenAt,
				LastObjectKey:       res.ObjectPath,
				LastOverlapCursorID: lastOverlapID,
			}); err != nil {
				return err
			}
			s.recordExportedRows(combined, nextCursor.CreatedAt)
			return nil
		},
	}, nil
}

// scanOverlapWindow walks [cursor.CreatedAt - lookbackWindow, cursor.CreatedAt]
// using its own keyset cursor so seen rows never stall progress or hide late
// commits beyond page 1 of the window.
func (s *MessageEventsStream) scanOverlapWindow(
	ctx context.Context,
	cursor *store.MessageExportCursor,
	initialCursorAt *time.Time,
	createdBefore time.Time,
	pageSize int,
	remaining int,
	forwardIDs map[string]struct{},
) ([]*store.MessageExportRow, error) {
	if remaining <= 0 || pageSize <= 0 {
		return nil, nil
	}
	windowStart := cursor.CreatedAt.UTC().Add(-s.lookbackWindow)
	strictAfterFloor := false
	if initialCursorAt != nil && windowStart.Before(initialCursorAt.UTC()) {
		windowStart = initialCursorAt.UTC()
		strictAfterFloor = true
	}
	windowEnd := cursor.CreatedAt.UTC()
	if createdBefore.Before(windowEnd) {
		windowEnd = createdBefore.UTC()
	}
	if windowEnd.Before(windowStart) {
		return nil, nil
	}

	scanAfter := &store.MessageExportCursor{CreatedAt: windowStart.Add(-time.Nanosecond)}
	if strictAfterFloor {
		scanAfter = &store.MessageExportCursor{CreatedAt: windowStart}
	}
	var unseen []*store.MessageExportRow
	for page := 0; page < maxMessageOverlapPages && len(unseen) < remaining; page++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		rows, err := s.store.ListMessagesForExport(ctx, scanAfter, windowEnd, pageSize)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		s.mu.Lock()
		for _, r := range rows {
			// Stop if we passed the high-water cursor (rows after cursor belong
			// to the forward pass, not the overlap window).
			if messageCursorAfter(r.CreatedAt.UTC(), r.ID, cursor) {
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
				break
			}
		}
		s.mu.Unlock()
		last := rows[len(rows)-1]
		scanAfter = &store.MessageExportCursor{CreatedAt: last.CreatedAt.UTC(), ID: last.ID}
		if len(rows) < pageSize {
			break
		}
	}
	return unseen, nil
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

func (s *MessageEventsStream) recordExportedRows(rows []*store.MessageExportRow, highWater time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasSeenInProcess = true
	if s.seenLookback == nil {
		s.seenLookback = make(map[string]time.Time)
	}
	if s.bucketExported == nil {
		s.bucketExported = make(map[int64]int64)
	}
	for _, r := range rows {
		ts := r.CreatedAt.UTC()
		if _, already := s.seenLookback[r.ID]; !already {
			bKey := ts.Truncate(messageLateCommitBucketSize).Unix()
			s.bucketExported[bKey]++
		}
		s.seenLookback[r.ID] = ts
	}
	evictBefore := highWater.UTC().Add(-s.lookbackWindow - time.Minute)
	for id, ts := range s.seenLookback {
		if ts.Before(evictBefore) {
			delete(s.seenLookback, id)
		}
	}
	// Keep at most maxTrackedLateCommitBuckets recent 5m buckets.
	cutoffBucket := highWater.UTC().Add(-time.Duration(maxTrackedLateCommitBuckets) * messageLateCommitBucketSize).Truncate(messageLateCommitBucketSize).Unix()
	for bKey := range s.bucketExported {
		if bKey < cutoffBucket {
			delete(s.bucketExported, bKey)
			delete(s.bucketChecked, bKey)
		}
	}
}

// reconcileAgedBuckets checks 5-minute buckets that have aged older than the
// overlap lookback window against the DB row count for that bucket. Any
// excess rows represent late commits older than the lookback window, which are
// counted and logged via structured WARN.
func (s *MessageEventsStream) reconcileAgedBuckets(ctx context.Context, refTS time.Time) {
	if s.lookbackWindow <= 0 {
		return
	}
	agedCutoff := refTS.UTC().Add(-s.lookbackWindow)

	type bucketCheck struct {
		key      int64
		start    time.Time
		end      time.Time
		expected int64
		reported int64
	}
	var toCheck []bucketCheck
	s.mu.Lock()
	for bKey, expCount := range s.bucketExported {
		bStart := time.Unix(bKey, 0).UTC()
		bEnd := bStart.Add(messageLateCommitBucketSize)
		if !bEnd.After(agedCutoff) {
			toCheck = append(toCheck, bucketCheck{
				key:      bKey,
				start:    bStart,
				end:      bEnd,
				expected: expCount,
				reported: s.bucketChecked[bKey],
			})
		}
	}
	s.mu.Unlock()

	for _, bc := range toCheck {
		dbCount, err := s.store.CountMessagesCreatedInWindow(ctx, bc.start, bc.end)
		if err != nil {
			continue
		}
		excess := dbCount - bc.expected
		if excess > bc.reported {
			delta := excess - bc.reported
			total := s.lateCommitsTotal.Add(delta)
			s.mu.Lock()
			if s.bucketChecked == nil {
				s.bucketChecked = make(map[int64]int64)
			}
			s.bucketChecked[bc.key] = excess
			s.mu.Unlock()
			s.logger.Warn("analytics export: detected late-committed messages older than lookback window",
				"stream", StreamMessageEvents,
				"bucket_start", bc.start.UTC().Format(time.RFC3339),
				"bucket_end", bc.end.UTC().Format(time.RFC3339),
				"late_commits", delta,
				"late_commits_total", total,
			)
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
