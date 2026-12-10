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

package hub

import (
	"context"
	"sync"
	"time"
)

// startupStorageWorkStopGrace bounds how long shutdown waits for background
// startup and storage-migration notice goroutines to exit after cancelling
// their contexts.
var startupStorageWorkStopGrace = 5 * time.Second

// startupWorkTracker admits, cancels, and joins background startup and storage
// maintenance goroutines on Server.Shutdown / CleanupBackgroundResources
// (ptone/scion#11573).
//
// Unlike brokerWorkTracker (which waits for grace before cancelling),
// startupWorkTracker cancels every admitted context immediately when stop
// begins so cooperative passes abort promptly, then waits up to
// min(ctx deadline, grace) for them to exit before the store closes. The zero
// value is ready to use.
type startupWorkTracker struct {
	mu      sync.Mutex
	closed  bool
	running int
	wg      sync.WaitGroup
	nextID  uint64
	cancels map[uint64]context.CancelFunc
}

// goTracked admits fn on a new goroutine with a context derived from parent
// that is cancelled both when parent is cancelled and when stop is called. It
// returns false without starting fn once stop has closed admission.
func (t *startupWorkTracker) goTracked(parent context.Context, fn func(ctx context.Context)) bool {
	if parent == nil {
		parent = context.Background()
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return false
	}
	runCtx, cancel := context.WithCancel(parent)
	if t.cancels == nil {
		t.cancels = make(map[uint64]context.CancelFunc)
	}
	t.nextID++
	id := t.nextID
	t.cancels[id] = cancel
	t.wg.Add(1)
	t.running++
	t.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			t.mu.Lock()
			delete(t.cancels, id)
			t.running--
			t.mu.Unlock()
			t.wg.Done()
		}()
		fn(runCtx)
	}()
	return true
}

// stop closes admission for new work, cancels all currently admitted contexts,
// and waits for running goroutines to exit, bounded by ctx and grace. It
// returns the number of goroutines still running when it returned (0 when all
// were joined). Safe to call more than once or without any prior goTracked
// calls.
func (t *startupWorkTracker) stop(ctx context.Context, grace time.Duration) int {
	if ctx == nil {
		ctx = context.Background()
	}
	t.mu.Lock()
	t.closed = true
	cancels := make([]context.CancelFunc, 0, len(t.cancels))
	for _, cancel := range t.cancels {
		cancels = append(cancels, cancel)
	}
	t.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	joined := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(joined)
	}()

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-joined:
		return 0
	case <-ctx.Done():
	case <-timer.C:
	}
	t.mu.Lock()
	remaining := t.running
	t.mu.Unlock()
	return remaining
}
