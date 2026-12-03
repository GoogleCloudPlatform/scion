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
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// StreamUsageEvents is the canonical stream name for Hub usage_events exports.
const StreamUsageEvents = "usage_events"

// UsageExportRecordFromStore converts a store.UsageEvent row into the canonical
// UsageExportRecordV1 wire shape (Contract C2).
func UsageExportRecordFromStore(ev *store.UsageEvent) telemetrycontract.UsageExportRecordV1 {
	rec := telemetrycontract.UsageExportRecordV1{
		SchemaVersion:        telemetrycontract.UsageExportSchemaVersionV1,
		HubID:                ev.HubID,
		EventID:              ev.EventID,
		RunID:                ev.RunID,
		ProjectID:            ev.ProjectID,
		AgentID:              ev.AgentID,
		BillingUserID:        ev.BillingUserID,
		BrokerID:             ev.BrokerID,
		Harness:              ev.Harness,
		Model:                ev.Model,
		ModelSource:          ev.ModelSource,
		UsageSource:          ev.UsageSource,
		SourceKind:           ev.SourceKind,
		SourceIdentity:       ev.SourceIdentity,
		NativeRequestID:      ev.NativeRequestID,
		SessionIDHash:        ev.SessionIDHash,
		Status:               ev.Status,
		Calls:                ev.Calls,
		Input:                ev.Input,
		Output:               ev.Output,
		CacheRead:            ev.CacheRead,
		CacheWrite:           ev.CacheWrite,
		CacheWrite1h:         ev.CacheWrite1h,
		Reasoning:            ev.Reasoning,
		TokenStatus:          ev.TokenStatus,
		MalformedFields:      ev.MalformedFields,
		ReportedCostMicros:   ev.ReportedCostMicros,
		ReportedCostCurrency: ev.ReportedCostCurrency,
		ReportedCostSource:   ev.ReportedCostSource,
		EventTS:              ev.EventTS.UTC().Format(time.RFC3339Nano),
		ReceivedAt:           ev.ReceivedAt.UTC().Format(time.RFC3339Nano),
		ProducerEpoch:        ev.ProducerEpoch,
		ProducerSeq:          ev.ProducerSeq,
		Anomalous:            ev.Anomalous,
		ChargedGroupIDs:      ev.ChargedGroupIDs,
		RelocatedFromHubID:   ev.RelocatedFromHubID,
		InputDerivation:      ev.InputDerivation,
		IdentityAmbiguous:    ev.IdentityAmbiguous,
		SourceOccurrence:     ev.SourceOccurrence,
		SourceEventID:        ev.SourceEventID,
		SourceSchemaVersion:  ev.SourceSchemaVersion,
	}
	return rec.Normalize()
}

// UsageEventsStream exports committed usage_events rows ordered by
// (received_at, event_id) with commit-order lag safety and a durable cursor in
// hub_settings. It also implements hub.UsageExportCursorProvider.
type UsageEventsStream struct {
	store store.UsageAnalyticsExportStore
}

// NewUsageEventsStream constructs a UsageEventsStream backed by st.
func NewUsageEventsStream(st store.UsageAnalyticsExportStore) *UsageEventsStream {
	return &UsageEventsStream{store: st}
}

// Name implements Stream.
func (s *UsageEventsStream) Name() string {
	return StreamUsageEvents
}

// LastExportAt implements LastExportTimeProvider.
func (s *UsageEventsStream) LastExportAt(ctx context.Context) (*time.Time, error) {
	st, err := s.store.GetUsageAnalyticsExportState(ctx)
	if err != nil {
		return nil, err
	}
	return st.LastExportAt, nil
}

// UsageExportCursor returns the durable export watermark for usage_events,
// satisfying hub.UsageExportCursorProvider. Returns (nil, nil) until the first
// batch has been exported (causing UsageRetentionSweeper to fail closed while
// the guard is active).
func (s *UsageEventsStream) UsageExportCursor(ctx context.Context) (*store.UsageExportCursor, error) {
	st, err := s.store.GetUsageAnalyticsExportState(ctx)
	if err != nil {
		return nil, err
	}
	if st == nil || st.Cursor == nil {
		return nil, nil
	}
	cur := *st.Cursor
	cur.ReceivedAt = cur.ReceivedAt.UTC()
	return &cur, nil
}

// NextBatch implements Stream.
func (s *UsageEventsStream) NextBatch(ctx context.Context, now time.Time, cfg Config) (Batch, error) {
	st, err := s.store.GetUsageAnalyticsExportState(ctx)
	if err != nil {
		return Batch{}, fmt.Errorf("load usage export state: %w", err)
	}
	receivedBefore := now.UTC().Add(-cfg.LagWindow)
	events, err := s.store.ListUsageEventsForExport(ctx, st.Cursor, receivedBefore, cfg.BatchSize)
	if err != nil {
		return Batch{}, fmt.Errorf("list usage_events for export: %w", err)
	}
	if len(events) == 0 {
		return Batch{}, nil
	}

	rows := make([][]byte, len(events))
	for i, ev := range events {
		line, err := UsageExportRecordFromStore(ev).MarshalNDJSONLine()
		if err != nil {
			return Batch{}, fmt.Errorf("marshal usage_event %s: %w", ev.EventID, err)
		}
		rows[i] = line
	}

	last := events[len(events)-1]
	nextCursor := &store.UsageExportCursor{
		ReceivedAt: last.ReceivedAt.UTC(),
		EventID:    last.EventID,
		HubID:      last.HubID,
	}

	return Batch{
		Rows: rows,
		Ack: func(ctx context.Context, res WriteResult) error {
			writtenAt := res.WrittenAt.UTC()
			return s.store.SaveUsageAnalyticsExportState(ctx, &store.UsageAnalyticsExportState{
				Cursor:        nextCursor,
				LastExportAt:  &writtenAt,
				LastObjectKey: res.ObjectPath,
			})
		},
	}, nil
}

// UnexportedLag implements Stream.
func (s *UsageEventsStream) UnexportedLag(ctx context.Context, now time.Time) (time.Duration, error) {
	st, err := s.store.GetUsageAnalyticsExportState(ctx)
	if err != nil {
		return 0, err
	}
	oldest, err := s.store.OldestUnexportedUsageEventReceivedAt(ctx, st.Cursor)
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
