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

package trajectoryretention

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStore struct {
	segResults  []int64
	harvResults []int64
	segErr      error
	harvErr     error

	segCalls  int
	harvCalls int
	callOrder []string
	cutoffs   []time.Time
	batchArgs []int
}

func (f *fakeStore) SweepTrajectorySegmentsBatch(_ context.Context, cutoff time.Time, batchSize int) (int64, error) {
	f.segCalls++
	f.callOrder = append(f.callOrder, "segments")
	f.cutoffs = append(f.cutoffs, cutoff)
	f.batchArgs = append(f.batchArgs, batchSize)
	if f.segErr != nil {
		return 0, f.segErr
	}
	if f.segCalls <= len(f.segResults) {
		return f.segResults[f.segCalls-1], nil
	}
	return 0, nil
}

func (f *fakeStore) SweepTrajectoryHarvestsBatch(_ context.Context, cutoff time.Time, batchSize int) (int64, error) {
	f.harvCalls++
	f.callOrder = append(f.callOrder, "harvests")
	f.cutoffs = append(f.cutoffs, cutoff)
	f.batchArgs = append(f.batchArgs, batchSize)
	if f.harvErr != nil {
		return 0, f.harvErr
	}
	if f.harvCalls <= len(f.harvResults) {
		return f.harvResults[f.harvCalls-1], nil
	}
	return 0, nil
}

func TestSweeper_RunTick_SegmentsBeforeHarvestsAndCutoff(t *testing.T) {
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	fs := &fakeStore{
		segResults:  []int64{10, 4},
		harvResults: []int64{3},
	}
	sw := NewSweeper(fs,
		WithNow(func() time.Time { return now }),
		WithRetentionWindow(30*24*time.Hour),
		WithBatchSize(10),
		WithMaxBatchesPerTick(5),
		WithBatchYield(0),
	)

	stats := sw.RunTick(context.Background())
	require.NoError(t, stats.SegmentErr)
	require.NoError(t, stats.HarvestErr)
	assert.Equal(t, now.Add(-30*24*time.Hour), stats.Cutoff)
	assert.Equal(t, int64(14), stats.SegmentsDeleted)
	assert.Equal(t, 2, stats.SegmentBatches)
	assert.True(t, stats.SegmentsDrained)
	assert.Equal(t, int64(3), stats.HarvestsDeleted)
	assert.Equal(t, 1, stats.HarvestBatches)
	assert.True(t, stats.HarvestsDrained)
	assert.Equal(t, []string{"segments", "segments", "harvests"}, fs.callOrder)
	for _, b := range fs.batchArgs {
		assert.Equal(t, 10, b)
	}
	for _, c := range fs.cutoffs {
		assert.Equal(t, now.Add(-30*24*time.Hour), c)
	}
}

func TestSweeper_RunTick_MaxBatchesPerTickBoundsWork(t *testing.T) {
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	fs := &fakeStore{
		segResults:  []int64{5, 5, 5},
		harvResults: []int64{5, 5, 5},
	}
	sw := NewSweeper(fs,
		WithNow(func() time.Time { return now }),
		WithBatchSize(5),
		WithMaxBatchesPerTick(2),
		WithBatchYield(0),
	)

	stats := sw.RunTick(context.Background())
	assert.Equal(t, int64(10), stats.SegmentsDeleted)
	assert.Equal(t, 2, stats.SegmentBatches)
	assert.False(t, stats.SegmentsDrained)
	assert.Equal(t, int64(10), stats.HarvestsDeleted)
	assert.Equal(t, 2, stats.HarvestBatches)
	assert.False(t, stats.HarvestsDrained)
}

func TestSweeper_RunTick_DisabledWhenRetentionNonPositive(t *testing.T) {
	fs := &fakeStore{}
	sw := NewSweeper(fs, WithRetentionWindow(0))
	stats := sw.RunTick(context.Background())
	assert.Zero(t, fs.segCalls)
	assert.Zero(t, fs.harvCalls)
	assert.Zero(t, stats.SegmentsDeleted)
	assert.Zero(t, stats.HarvestsDeleted)
}

func TestSweeper_RunTick_SegmentErrorStillSweepsHarvests(t *testing.T) {
	boom := errors.New("db hiccup")
	fs := &fakeStore{
		segErr:      boom,
		harvResults: []int64{2},
	}
	sw := NewSweeper(fs, WithBatchSize(10), WithBatchYield(0))

	stats := sw.RunTick(context.Background())
	assert.ErrorIs(t, stats.SegmentErr, boom)
	assert.NoError(t, stats.HarvestErr)
	assert.Equal(t, int64(2), stats.HarvestsDeleted)
	assert.True(t, stats.HarvestsDrained)
}
