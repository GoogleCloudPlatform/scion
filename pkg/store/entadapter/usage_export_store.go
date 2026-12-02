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
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usageevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// GetUsageAnalyticsExportState implements store.UsageAnalyticsExportStore.GetUsageAnalyticsExportState.
func (s *UsageLedgerStore) GetUsageAnalyticsExportState(ctx context.Context) (*store.UsageAnalyticsExportState, error) {
	row, err := s.client.HubSetting.Query().
		Where(hubsetting.SectionEQ(store.UsageAnalyticsExportStateSection)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return &store.UsageAnalyticsExportState{}, nil
		}
		return nil, mapError(err)
	}
	var st store.UsageAnalyticsExportState
	if err := json.Unmarshal(row.Value, &st); err != nil {
		return nil, fmt.Errorf("parse usage analytics export state: %w", err)
	}
	if st.Cursor != nil {
		st.Cursor.ReceivedAt = st.Cursor.ReceivedAt.UTC()
	}
	if st.LastExportAt != nil {
		t := st.LastExportAt.UTC()
		st.LastExportAt = &t
	}
	return &st, nil
}

// SaveUsageAnalyticsExportState implements store.UsageAnalyticsExportStore.SaveUsageAnalyticsExportState.
func (s *UsageLedgerStore) SaveUsageAnalyticsExportState(ctx context.Context, state *store.UsageAnalyticsExportState) error {
	if state == nil {
		return fmt.Errorf("%w: usage analytics export state is required", store.ErrInvalidInput)
	}
	normalized := *state
	if state.Cursor != nil {
		curCopy := *state.Cursor
		// Preserve full timestamp precision for Cursor.ReceivedAt so exact
		// (received_at, event_id) tie-breaking matches stored rows on both
		// SQLite (nanoseconds) and PostgreSQL (microseconds).
		curCopy.ReceivedAt = curCopy.ReceivedAt.UTC()
		normalized.Cursor = &curCopy
	}
	if state.LastExportAt != nil {
		t := state.LastExportAt.UTC().Truncate(time.Microsecond)
		normalized.LastExportAt = &t
	}
	payload, err := json.Marshal(&normalized)
	if err != nil {
		return fmt.Errorf("marshal usage analytics export state: %w", err)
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
	if err := drv.Exec(ctx, q, []any{uuid.New(), store.UsageAnalyticsExportStateSection, string(payload), now, now}, &res); err != nil {
		return mapError(err)
	}
	return nil
}

// ListUsageEventsForExport implements store.UsageAnalyticsExportStore.ListUsageEventsForExport.
func (s *UsageLedgerStore) ListUsageEventsForExport(ctx context.Context, after *store.UsageExportCursor, receivedBefore time.Time, limit int) ([]*store.UsageEvent, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("%w: limit must be positive, got %d", store.ErrInvalidInput, limit)
	}
	q := s.client.UsageEvent.Query().
		Where(usageevent.ReceivedAtLTE(receivedBefore.UTC()))
	if after != nil {
		afterTS := after.ReceivedAt.UTC()
		if after.EventID != "" {
			// Include the redundant sargable lower bound received_at >= afterTS
			// so PostgreSQL can seek directly into the (received_at, event_id)
			// index instead of scanning from the oldest retained row.
			q = q.Where(
				usageevent.ReceivedAtGTE(afterTS),
				usageevent.Or(
					usageevent.ReceivedAtGT(afterTS),
					usageevent.And(
						usageevent.ReceivedAtEQ(afterTS),
						usageevent.EventIDGT(after.EventID),
					),
				),
			)
		} else {
			q = q.Where(usageevent.ReceivedAtGT(afterTS))
		}
	}
	rows, err := q.
		Order(usageevent.ByReceivedAt(entsql.OrderAsc()), usageevent.ByEventID(entsql.OrderAsc())).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.UsageEvent, len(rows))
	for i, row := range rows {
		out[i] = entUsageEventToStore(row)
	}
	return out, nil
}

// OldestUnexportedUsageEventReceivedAt implements store.UsageAnalyticsExportStore.OldestUnexportedUsageEventReceivedAt.
func (s *UsageLedgerStore) OldestUnexportedUsageEventReceivedAt(ctx context.Context, after *store.UsageExportCursor) (*time.Time, error) {
	q := s.client.UsageEvent.Query()
	if after != nil {
		afterTS := after.ReceivedAt.UTC()
		if after.EventID != "" {
			// Include the redundant sargable lower bound received_at >= afterTS
			// so PostgreSQL can seek directly into the (received_at, event_id)
			// index instead of scanning from the oldest retained row.
			q = q.Where(
				usageevent.ReceivedAtGTE(afterTS),
				usageevent.Or(
					usageevent.ReceivedAtGT(afterTS),
					usageevent.And(
						usageevent.ReceivedAtEQ(afterTS),
						usageevent.EventIDGT(after.EventID),
					),
				),
			)
		} else {
			q = q.Where(usageevent.ReceivedAtGT(afterTS))
		}
	}
	rows, err := q.
		Order(usageevent.ByReceivedAt(entsql.OrderAsc()), usageevent.ByEventID(entsql.OrderAsc())).
		Limit(1).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	ts := rows[0].ReceivedAt.UTC()
	return &ts, nil
}

func entUsageEventToStore(row *ent.UsageEvent) *store.UsageEvent {
	ev := &store.UsageEvent{
		ID:                   row.ID.String(),
		HubID:                row.HubID,
		EventID:              row.EventID,
		RunID:                row.RunID,
		ProjectID:            row.ProjectID,
		AgentID:              row.AgentID,
		BillingUserID:        row.BillingUserID,
		BrokerID:             row.BrokerID,
		Harness:              row.Harness,
		Model:                row.Model,
		ModelSource:          row.ModelSource,
		UsageSource:          row.UsageSource,
		SourceKind:           row.SourceKind,
		SourceIdentity:       row.SourceIdentity,
		NativeRequestID:      row.NativeRequestID,
		SessionIDHash:        row.SessionIDHash,
		Status:               row.Status,
		Calls:                row.Calls,
		Input:                row.Input,
		Output:               row.Output,
		CacheRead:            row.CacheRead,
		CacheWrite:           row.CacheWrite,
		CacheWrite1h:         row.CacheWrite1h,
		Reasoning:            row.Reasoning,
		TokenStatus:          row.TokenStatus,
		ReportedCostMicros:   row.ReportedCostMicros,
		ReportedCostCurrency: row.ReportedCostCurrency,
		ReportedCostSource:   row.ReportedCostSource,
		EventTS:              row.EventTs.UTC(),
		ReceivedAt:           row.ReceivedAt.UTC(),
		ProducerEpoch:        row.ProducerEpoch,
		ProducerSeq:          row.ProducerSeq,
		Anomalous:            row.Anomalous,
		RelocatedFromHubID:   row.RelocatedFromHubID,
		InputDerivation:      row.InputDerivation,
		IdentityAmbiguous:    row.IdentityAmbiguous,
		SourceOccurrence:     row.SourceOccurrence,
		SourceEventID:        row.SourceEventID,
	}
	if len(row.MalformedFields) > 0 {
		ev.MalformedFields = append([]string(nil), row.MalformedFields...)
	}
	if len(row.ChargedGroupIds) > 0 {
		ev.ChargedGroupIDs = append([]string(nil), row.ChargedGroupIds...)
	}
	return ev
}
