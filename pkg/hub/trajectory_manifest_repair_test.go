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

//go:build !no_sqlite

package hub

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trajectoryretention"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type trajRepairSharedLock struct {
	mu   sync.Mutex
	held map[store.AdvisoryLockKey]bool
	keys []store.AdvisoryLockKey
}

func (l *trajRepairSharedLock) try(key store.AdvisoryLockKey) (bool, func() error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keys = append(l.keys, key)
	if l.held[key] {
		return false, func() error { return nil }
	}
	l.held[key] = true
	return true, func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.held, key)
		return nil
	}
}

func TestTrajectoryManifestRepair_SingletonOneReplicaPerTick(t *testing.T) {
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)

	lock := &trajRepairSharedLock{held: map[store.AdvisoryLockKey]bool{}}
	var runs atomic.Int32
	entered := make(chan struct{}, 1)
	block := make(chan struct{})

	storeA := &hubstorefakes.HookStore{
		OnTryAdvisoryLock: func(_ context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
			ok, release := lock.try(key)
			return ok, release, nil
		},
		OnListTrajectorySegmentsForManifestRepair: func(_ context.Context, _ string, _ int) ([]*store.TrajectorySegment, error) {
			runs.Add(1)
			entered <- struct{}{}
			<-block
			return nil, nil
		},
	}
	storeB := &hubstorefakes.HookStore{
		OnTryAdvisoryLock: func(_ context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
			ok, release := lock.try(key)
			return ok, release, nil
		},
		OnListTrajectorySegmentsForManifestRepair: func(_ context.Context, _ string, _ int) ([]*store.TrajectorySegment, error) {
			runs.Add(1)
			return nil, nil
		},
	}

	srvA := &Server{store: storeA, storage: localStor}
	srvB := &Server{store: storeB, storage: localStor}

	schedA := NewScheduler(storeA, slog.New(slog.DiscardHandler))
	schedB := NewScheduler(storeB, slog.New(slog.DiscardHandler))
	srvA.registerTrajectoryManifestRepair(schedA)
	srvB.registerTrajectoryManifestRepair(schedB)

	require.Len(t, schedA.recurring, 1)
	require.Len(t, schedB.recurring, 1)
	assert.Equal(t, trajectoryManifestRepairJobName, schedA.recurring[0].Name)
	assert.True(t, schedA.recurring[0].Singleton, "trajectory-manifest-repair must be registered via RegisterRecurringSingleton")
	assert.Equal(t, 10, schedA.recurring[0].Interval)

	ctx := context.Background()
	aDone := make(chan struct{})
	go func() {
		defer close(aDone)
		schedA.recurring[0].Fn(ctx)
	}()

	<-entered
	// Replica B fires while A holds LockTrajectoryManifestRepair -> skipped.
	schedB.recurring[0].Fn(ctx)
	assert.Equal(t, int32(1), runs.Load(), "second scheduler must skip while first holds lock")

	close(block)
	<-aDone

	// Next tick after release: B acquires the lock and runs.
	schedB.recurring[0].Fn(ctx)
	assert.Equal(t, int32(2), runs.Load(), "second scheduler should run once lock is released")

	lock.mu.Lock()
	keys := append([]store.AdvisoryLockKey(nil), lock.keys...)
	lock.mu.Unlock()
	require.NotEmpty(t, keys)
	for _, k := range keys {
		assert.Equal(t, store.LockTrajectoryManifestRepair, k)
	}
}

type trajRetentionHookStore struct {
	*hubstorefakes.HookStore
	onSweepSegments func(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	onSweepHarvests func(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
}

func (s *trajRetentionHookStore) SweepTrajectorySegmentsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	if s.onSweepSegments != nil {
		return s.onSweepSegments(ctx, cutoff, batchSize)
	}
	return 0, nil
}

func (s *trajRetentionHookStore) SweepTrajectoryHarvestsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	if s.onSweepHarvests != nil {
		return s.onSweepHarvests(ctx, cutoff, batchSize)
	}
	return 0, nil
}

func TestTrajectoryRetention_SingletonOneReplicaPerTick(t *testing.T) {
	lock := &trajRepairSharedLock{held: map[store.AdvisoryLockKey]bool{}}
	var runs atomic.Int32
	entered := make(chan struct{}, 1)
	block := make(chan struct{})

	storeA := &trajRetentionHookStore{
		HookStore: &hubstorefakes.HookStore{
			OnTryAdvisoryLock: func(_ context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
				ok, release := lock.try(key)
				return ok, release, nil
			},
		},
		onSweepSegments: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			runs.Add(1)
			entered <- struct{}{}
			<-block
			return 0, nil
		},
	}
	storeB := &trajRetentionHookStore{
		HookStore: &hubstorefakes.HookStore{
			OnTryAdvisoryLock: func(_ context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
				ok, release := lock.try(key)
				return ok, release, nil
			},
		},
		onSweepSegments: func(_ context.Context, _ time.Time, _ int) (int64, error) {
			runs.Add(1)
			return 0, nil
		},
	}

	schedA := NewScheduler(storeA, slog.New(slog.DiscardHandler))
	schedB := NewScheduler(storeB, slog.New(slog.DiscardHandler))
	registerTrajectoryRetention(schedA, storeA, time.Now)
	registerTrajectoryRetention(schedB, storeB, time.Now)

	require.Len(t, schedA.recurring, 1)
	require.Len(t, schedB.recurring, 1)
	assert.Equal(t, trajectoryRetentionJobName, schedA.recurring[0].Name)
	assert.True(t, schedA.recurring[0].Singleton, "trajectory-retention must be registered via RegisterRecurringSingleton")
	assert.Equal(t, trajectoryretention.DefaultIntervalMinutes, schedA.recurring[0].Interval)

	ctx := context.Background()
	aDone := make(chan struct{})
	go func() {
		defer close(aDone)
		schedA.recurring[0].Fn(ctx)
	}()

	<-entered
	schedB.recurring[0].Fn(ctx)
	assert.Equal(t, int32(1), runs.Load(), "second scheduler must skip while first holds lock")

	close(block)
	<-aDone

	schedB.recurring[0].Fn(ctx)
	assert.Equal(t, int32(2), runs.Load(), "second scheduler should run once lock is released")

	lock.mu.Lock()
	keys := append([]store.AdvisoryLockKey(nil), lock.keys...)
	lock.mu.Unlock()
	require.NotEmpty(t, keys)
	for _, k := range keys {
		assert.Equal(t, store.LockTrajectoryRetention, k)
	}
}
