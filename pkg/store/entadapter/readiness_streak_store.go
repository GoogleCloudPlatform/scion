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
	"errors"
	"time"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentreadinessstreak"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	notReadyDedupWindow        = 10 * time.Second
	maxReadinessStreakRunID    = 128
	maxReadinessStreakReason   = 48
	maxReadinessStreakDetail   = 512
	readinessStreakMaxAttempts = 5
)

// RecordNotReady implements store.MessageHoldStore.
func (s *BrokerDispatchStore) RecordNotReady(ctx context.Context, agentID, runID, reason, detail string, now time.Time) (store.ReadinessStreak, error) {
	if agentID == "" {
		return store.ReadinessStreak{}, store.ErrInvalidInput
	}
	runID = truncateUTF8Bytes(runID, maxReadinessStreakRunID)
	reason = truncateUTF8Bytes(reason, maxReadinessStreakReason)
	detail = truncateUTF8Bytes(detail, maxReadinessStreakDetail)

	maxAttempts := readinessStreakMaxAttempts
	if s.inTx {
		maxAttempts = 1
	}

	var result store.ReadinessStreak
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lastErr = s.withHoldTx(ctx, func(c *ent.Client, txNow time.Time) error {
			ts := now
			if ts.IsZero() {
				ts = txNow
			}
			ts = ts.UTC().Truncate(time.Microsecond)

			q := c.AgentReadinessStreak.Query().Where(agentreadinessstreak.IDEQ(agentID))
			if c.Driver().Dialect() == dialect.Postgres {
				q = q.ForUpdate()
			}
			row, err := q.Only(ctx)
			if err != nil {
				if !ent.IsNotFound(err) {
					return mapError(err)
				}
				if err := c.AgentReadinessStreak.Create().
					SetID(agentID).
					SetRunID(runID).
					SetConsecutive(1).
					SetFirstFailureAt(ts).
					SetLastFailureAt(ts).
					SetLastReason(reason).
					SetLastDetail(detail).
					Exec(ctx); err != nil {
					return mapError(err)
				}
				result = store.ReadinessStreak{
					AgentID:        agentID,
					RunID:          runID,
					LastReason:     reason,
					LastDetail:     detail,
					Consecutive:    1,
					FirstFailureAt: ts,
					LastFailureAt:  ts,
				}
				return nil
			}

			next := store.ReadinessStreak{
				AgentID:        agentID,
				RunID:          row.RunID,
				LastReason:     reason,
				LastDetail:     detail,
				Consecutive:    row.Consecutive,
				FirstFailureAt: row.FirstFailureAt.UTC(),
				LastFailureAt:  row.LastFailureAt.UTC(),
			}
			switch {
			case row.RunID != runID:
				next.RunID = runID
				next.Consecutive = 1
				next.FirstFailureAt = ts
				next.LastFailureAt = ts
			case ts.Sub(row.LastFailureAt) < notReadyDedupWindow:
				// Within dedup window: no increment; preserve existing non-empty
				// diagnostics when a duplicate report carries empty fields.
				if reason == "" {
					next.LastReason = row.LastReason
				}
				if detail == "" {
					next.LastDetail = row.LastDetail
				}
			default:
				next.Consecutive = row.Consecutive + 1
				next.LastFailureAt = ts
			}

			if err := c.AgentReadinessStreak.UpdateOneID(agentID).
				SetRunID(next.RunID).
				SetConsecutive(next.Consecutive).
				SetFirstFailureAt(next.FirstFailureAt).
				SetLastFailureAt(next.LastFailureAt).
				SetLastReason(next.LastReason).
				SetLastDetail(next.LastDetail).
				Exec(ctx); err != nil {
				return mapError(err)
			}
			result = next
			return nil
		})
		if lastErr == nil {
			return result, nil
		}
		if !errors.Is(lastErr, store.ErrAlreadyExists) {
			return store.ReadinessStreak{}, lastErr
		}
	}
	return store.ReadinessStreak{}, lastErr
}

// ResetReadinessStreak implements store.MessageHoldStore.
func (s *BrokerDispatchStore) ResetReadinessStreak(ctx context.Context, agentID string) error {
	if agentID == "" {
		return nil
	}
	_, err := s.client.AgentReadinessStreak.Delete().
		Where(agentreadinessstreak.IDEQ(agentID)).
		Exec(ctx)
	return mapError(err)
}

// GetReadinessStreak implements store.MessageHoldStore.
func (s *BrokerDispatchStore) GetReadinessStreak(ctx context.Context, agentID string) (*store.ReadinessStreak, error) {
	if agentID == "" {
		return nil, nil
	}
	row, err := s.client.AgentReadinessStreak.Get(ctx, agentID)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, mapError(err)
	}
	return &store.ReadinessStreak{
		AgentID:        row.ID,
		RunID:          row.RunID,
		LastReason:     row.LastReason,
		LastDetail:     row.LastDetail,
		Consecutive:    row.Consecutive,
		FirstFailureAt: row.FirstFailureAt.UTC(),
		LastFailureAt:  row.LastFailureAt.UTC(),
	}, nil
}

// ListReadinessStreaks implements store.MessageHoldStore.
func (s *BrokerDispatchStore) ListReadinessStreaks(ctx context.Context, minConsecutive, limit int) ([]store.ReadinessStreak, error) {
	if limit <= 0 {
		return []store.ReadinessStreak{}, nil
	}
	if minConsecutive < 1 {
		minConsecutive = 1
	}
	rows, err := s.client.AgentReadinessStreak.Query().
		Where(agentreadinessstreak.ConsecutiveGTE(minConsecutive)).
		Order(
			ent.Desc(agentreadinessstreak.FieldLastFailureAt),
			ent.Asc(agentreadinessstreak.FieldID),
		).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.ReadinessStreak, 0, len(rows))
	for _, row := range rows {
		out = append(out, store.ReadinessStreak{
			AgentID:        row.ID,
			RunID:          row.RunID,
			LastReason:     row.LastReason,
			LastDetail:     row.LastDetail,
			Consecutive:    row.Consecutive,
			FirstFailureAt: row.FirstFailureAt.UTC(),
			LastFailureAt:  row.LastFailureAt.UTC(),
		})
	}
	return out, nil
}
