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

// GetUsageCloudLoggingForwarderState implements
// store.UsageCloudLoggingForwarderStore.GetUsageCloudLoggingForwarderState.
func (s *UsageLedgerStore) GetUsageCloudLoggingForwarderState(ctx context.Context) (*store.UsageCloudLoggingForwarderState, error) {
	row, err := s.client.HubSetting.Query().
		Where(hubsetting.SectionEQ(store.UsageCloudLoggingForwarderStateSection)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return &store.UsageCloudLoggingForwarderState{}, nil
		}
		return nil, mapError(err)
	}
	var st store.UsageCloudLoggingForwarderState
	if err := json.Unmarshal(row.Value, &st); err != nil {
		return nil, fmt.Errorf("parse usage cloud logging forwarder state: %w", err)
	}
	if st.Cursor != nil {
		st.Cursor.ReceivedAt = st.Cursor.ReceivedAt.UTC()
	}
	if st.LastForwardedAt != nil {
		t := st.LastForwardedAt.UTC()
		st.LastForwardedAt = &t
	}
	return &st, nil
}

// SaveUsageCloudLoggingForwarderState implements
// store.UsageCloudLoggingForwarderStore.SaveUsageCloudLoggingForwarderState.
func (s *UsageLedgerStore) SaveUsageCloudLoggingForwarderState(ctx context.Context, state *store.UsageCloudLoggingForwarderState) error {
	if state == nil {
		return fmt.Errorf("%w: usage cloud logging forwarder state is required", store.ErrInvalidInput)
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
	if state.LastForwardedAt != nil {
		t := state.LastForwardedAt.UTC().Truncate(time.Microsecond)
		normalized.LastForwardedAt = &t
	}
	payload, err := json.Marshal(&normalized)
	if err != nil {
		return fmt.Errorf("marshal usage cloud logging forwarder state: %w", err)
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
	if err := drv.Exec(ctx, q, []any{uuid.New(), store.UsageCloudLoggingForwarderStateSection, string(payload), now, now}, &res); err != nil {
		return mapError(err)
	}
	return nil
}

func applyUsageEventAfterCursor(q *ent.UsageEventQuery, after *store.UsageExportCursor) *ent.UsageEventQuery {
	if after == nil {
		return q
	}
	afterTS := after.ReceivedAt.UTC()
	if after.EventID != "" {
		// Include the redundant sargable lower bound received_at >= afterTS
		// so PostgreSQL can seek directly into the (received_at, event_id)
		// index instead of scanning from the oldest retained row.
		if after.HubID != "" {
			return q.Where(
				usageevent.ReceivedAtGTE(afterTS),
				usageevent.Or(
					usageevent.ReceivedAtGT(afterTS),
					usageevent.And(
						usageevent.ReceivedAtEQ(afterTS),
						usageevent.EventIDGT(after.EventID),
					),
					usageevent.And(
						usageevent.ReceivedAtEQ(afterTS),
						usageevent.EventIDEQ(after.EventID),
						usageevent.HubIDGT(after.HubID),
					),
				),
			)
		}
		return q.Where(
			usageevent.ReceivedAtGTE(afterTS),
			usageevent.Or(
				usageevent.ReceivedAtGT(afterTS),
				usageevent.And(
					usageevent.ReceivedAtEQ(afterTS),
					usageevent.EventIDGT(after.EventID),
				),
			),
		)
	}
	return q.Where(usageevent.ReceivedAtGT(afterTS))
}

// TrimUsageEventsBeforeAge implements
// store.UsageCloudLoggingForwarderStore.TrimUsageEventsBeforeAge.
//
// The count and the cursor lookup run as separate statements outside a
// transaction, so rows committed in between (inside the commit-order lag
// window) can make the reported skipped count slightly off. Only the trimmed
// metric and log are affected; the cursor is always a real row boundary, so
// no row is ever skipped without being counted as trimmed or forwarded later.
func (s *UsageLedgerStore) TrimUsageEventsBeforeAge(ctx context.Context, after *store.UsageExportCursor, ageCutoff time.Time) (*store.UsageExportCursor, int64, error) {
	cutoff := ageCutoff.UTC()
	base := applyUsageEventAfterCursor(
		s.client.UsageEvent.Query().Where(usageevent.ReceivedAtLT(cutoff)),
		after,
	)
	count, err := base.Clone().Count(ctx)
	if err != nil {
		return nil, 0, mapError(err)
	}
	if count == 0 {
		return nil, 0, nil
	}
	rows, err := base.
		Order(
			usageevent.ByReceivedAt(entsql.OrderDesc()),
			usageevent.ByEventID(entsql.OrderDesc()),
			usageevent.ByHubID(entsql.OrderDesc()),
		).
		Limit(1).
		All(ctx)
	if err != nil {
		return nil, 0, mapError(err)
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}
	return &store.UsageExportCursor{
		ReceivedAt: rows[0].ReceivedAt.UTC(),
		EventID:    rows[0].EventID,
		HubID:      rows[0].HubID,
	}, int64(count), nil
}

// TrimUsageEventsExcessRows implements
// store.UsageCloudLoggingForwarderStore.TrimUsageEventsExcessRows.
//
// The count and the cursor lookup run as separate statements outside a
// transaction, so rows committed in between (inside the commit-order lag
// window) can make the reported skipped count slightly off. Only the trimmed
// metric and log are affected; the cursor is always a real row boundary, so
// no row is ever skipped without being counted as trimmed or forwarded later.
func (s *UsageLedgerStore) TrimUsageEventsExcessRows(ctx context.Context, after *store.UsageExportCursor, receivedBefore time.Time, maxBacklogRows int) (*store.UsageExportCursor, int64, error) {
	if maxBacklogRows <= 0 {
		return nil, 0, fmt.Errorf("%w: maxBacklogRows must be positive, got %d", store.ErrInvalidInput, maxBacklogRows)
	}
	base := applyUsageEventAfterCursor(
		s.client.UsageEvent.Query().Where(usageevent.ReceivedAtLTE(receivedBefore.UTC())),
		after,
	)
	count, err := base.Clone().Count(ctx)
	if err != nil {
		return nil, 0, mapError(err)
	}
	if count <= maxBacklogRows {
		return nil, 0, nil
	}
	excess := count - maxBacklogRows
	rows, err := base.
		Order(
			usageevent.ByReceivedAt(entsql.OrderAsc()),
			usageevent.ByEventID(entsql.OrderAsc()),
			usageevent.ByHubID(entsql.OrderAsc()),
		).
		Offset(excess - 1).
		Limit(1).
		All(ctx)
	if err != nil {
		return nil, 0, mapError(err)
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}
	return &store.UsageExportCursor{
		ReceivedAt: rows[0].ReceivedAt.UTC(),
		EventID:    rows[0].EventID,
		HubID:      rows[0].HubID,
	}, int64(excess), nil
}
