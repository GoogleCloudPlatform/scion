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

package tablesweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStore struct {
	saCalls   []purgeCall
	resCalls  []purgeCall
	smCalls   []purgeCall
	edgeCalls []purgeCall

	saFn   func(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	resFn  func(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	smFn   func(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	edgeFn func(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
}

type purgeCall struct {
	cutoff    time.Time
	batchSize int
}

func (f *fakeStore) PurgeInactiveAgentServiceAccountAssignments(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	f.saCalls = append(f.saCalls, purgeCall{cutoff: cutoff, batchSize: batchSize})
	if f.saFn != nil {
		return f.saFn(ctx, cutoff, batchSize)
	}
	return 0, nil
}

func (f *fakeStore) PurgeReleasedUsageReservations(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	f.resCalls = append(f.resCalls, purgeCall{cutoff: cutoff, batchSize: batchSize})
	if f.resFn != nil {
		return f.resFn(ctx, cutoff, batchSize)
	}
	return 0, nil
}

func (f *fakeStore) PurgeConvertedAgentSessionMetrics(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	f.smCalls = append(f.smCalls, purgeCall{cutoff: cutoff, batchSize: batchSize})
	if f.smFn != nil {
		return f.smFn(ctx, cutoff, batchSize)
	}
	return 0, nil
}

func (f *fakeStore) PurgeInactiveDelegationEdges(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	f.edgeCalls = append(f.edgeCalls, purgeCall{cutoff: cutoff, batchSize: batchSize})
	if f.edgeFn != nil {
		return f.edgeFn(ctx, cutoff, batchSize)
	}
	return 0, nil
}

func TestRunTick_BoundedDrainingAndCutoffs(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	saBatches := []int64{10, 10, 3} // stops after partial batch 3
	saIdx := 0
	fs := &fakeStore{
		saFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			n := saBatches[saIdx]
			saIdx++
			return n, nil
		},
		resFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			// Always returns full batch; must cap at MaxBatchesPerTick = 4.
			return 10, nil
		},
		smFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			return 5, nil
		},
		edgeFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			return 2, nil
		},
	}

	res := RunTick(context.Background(), fs, now, Config{
		BatchSize:         10,
		MaxBatchesPerTick: 4,
		SessionMetricsRetentionDays: func() int {
			return 90
		},
	})

	assert.Equal(t, 0, res.Errors)
	assert.Equal(t, int64(23), res.SAAssignmentsDeleted)
	assert.Equal(t, int64(40), res.UsageReservationsDeleted)
	assert.Equal(t, int64(5), res.SessionMetricsDeleted)
	assert.Equal(t, int64(2), res.DelegationEdgesDeleted)
	assert.Equal(t, int64(70), res.TotalDeleted())

	require.Len(t, fs.saCalls, 3)
	assert.Equal(t, now.Add(-DefaultSAAssignmentRetention), fs.saCalls[0].cutoff)
	assert.Equal(t, 10, fs.saCalls[0].batchSize)

	require.Len(t, fs.resCalls, 4, "must stop at MaxBatchesPerTick")
	assert.Equal(t, now.Add(-DefaultUsageReservationRetention), fs.resCalls[0].cutoff)

	require.Len(t, fs.smCalls, 1)
	assert.Equal(t, now.AddDate(0, 0, -90), fs.smCalls[0].cutoff)

	require.Len(t, fs.edgeCalls, 1)
	assert.Equal(t, now.Add(-DefaultDelegationEdgeRetention), fs.edgeCalls[0].cutoff)
}

func TestRunTick_UnlimitedSessionMetricsSkipped(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	fs := &fakeStore{}

	res := RunTick(context.Background(), fs, now, Config{
		SessionMetricsRetentionDays: func() int { return 0 },
	})

	assert.Equal(t, 0, res.Errors)
	assert.Empty(t, fs.smCalls, "session metrics purge must be skipped when retention days == 0")
	assert.Len(t, fs.saCalls, 1)
	assert.Len(t, fs.resCalls, 1)
	assert.Len(t, fs.edgeCalls, 1)
}

func TestRunTick_ErrorIsolation(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	fs := &fakeStore{
		saFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			return 0, errors.New("sa boom")
		},
		resFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			return 4, nil
		},
		smFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			return 0, errors.New("sm boom")
		},
		edgeFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			return 7, nil
		},
	}

	res := RunTick(context.Background(), fs, now, Config{})

	assert.Equal(t, 2, res.Errors)
	assert.Equal(t, int64(4), res.UsageReservationsDeleted)
	assert.Equal(t, int64(7), res.DelegationEdgesDeleted)
}

func TestNewHandler_InvokesClockAndStore(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	fs := &fakeStore{
		resFn: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			return 1, nil
		},
	}
	handler := NewHandler(fs, func() time.Time { return now }, Config{})
	handler(context.Background())

	require.Len(t, fs.resCalls, 1)
	assert.Equal(t, now.Add(-DefaultUsageReservationRetention), fs.resCalls[0].cutoff)
}
