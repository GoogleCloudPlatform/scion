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

package runtime

import (
	"context"
	"errors"
)

// ErrNotSuspended is returned (wrapped) by Suspender.Resume when the entry is
// not suspended; callers then fall back to Run.
var ErrNotSuspended = errors.New("runtime entry is not suspended")

// ErrSuspendTargetGone is returned (wrapped) by Suspender.Suspend when the
// target entry disappeared before or during checkpointing and the runtime
// reports absence via error rather than nil; callers treat only this sentinel
// (and ErrRunMismatch) as an idempotent stop-like absence rather than
// substring-matching error messages.
var ErrSuspendTargetGone = errors.New("suspend target no longer exists")

// Suspender is an optional capability: the runtime can checkpoint an entry
// (memory and durable /workspace) and release its compute, leaving it
// resumable. A runtime without it keeps today's stop semantics.
type Suspender interface {
	// SuspendSupported reports whether this instance, as configured,
	// suspends natively.
	SuspendSupported() bool
	// Suspend checkpoints ref and frees its worker. Idempotent on an
	// already-suspended entry.
	Suspend(ctx context.Context, ref RunRef) error
	// Resume restores a suspended ref to running and returns after it is
	// serving.
	Resume(ctx context.Context, ref RunRef) error
}

// AsSuspender returns rt as a Suspender when it implements it and
// SuspendSupported() is true.
func AsSuspender(rt Runtime) (Suspender, bool) {
	if rt == nil {
		return nil, false
	}
	s, ok := rt.(Suspender)
	if !ok || !s.SuspendSupported() {
		return nil, false
	}
	return s, true
}
