// Copyright 2027 Google LLC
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

package desktops

import (
	"errors"
	"sync"
)

// ErrWatchBudget reports that a byte budget declined a reservation.
var ErrWatchBudget = errors.New("desktop watch: byte budget exceeded")

// WatchByteBudget is an injected byte ledger for Watch frame storage
// (ptone/scion#13143). Reserve is all-or-nothing and never blocks on I/O;
// Release returns exactly what an earlier successful Reserve took.
// Implementations must be safe for concurrent use.
//
// It counts only the framer's owning frame allocations, not transport
// buffers, scratch, or process memory.
type WatchByteBudget interface {
	Reserve(n uint64) bool
	Release(n uint64)
}

// WatchByteLedger is a WatchByteBudget with a caller-supplied limit. There is
// no default limit: a zero limit admits nothing.
type WatchByteLedger struct {
	mu    sync.Mutex
	limit uint64
	used  uint64
}

// NewWatchByteLedger returns an empty ledger bounded by limit bytes.
func NewWatchByteLedger(limit uint64) *WatchByteLedger {
	return &WatchByteLedger{limit: limit}
}

// Reserve charges n bytes, or charges nothing and returns false if that would
// exceed the limit.
func (l *WatchByteLedger) Reserve(n uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > l.limit-l.used {
		return false
	}
	l.used += n
	return true
}

// Release returns n reserved bytes. Releasing more than is reserved is a
// programming error and panics rather than silently widening the budget.
func (l *WatchByteLedger) Release(n uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > l.used {
		panic("desktop watch: byte ledger released more than reserved")
	}
	l.used -= n
}

// Used returns the bytes currently reserved.
func (l *WatchByteLedger) Used() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.used
}

// watchBudgets charges the per-desktop and Hub-wide ledgers together.
type watchBudgets struct {
	desktop WatchByteBudget
	hub     WatchByteBudget
}

// reserve charges n bytes to both ledgers or to neither.
func (b watchBudgets) reserve(n uint64) bool {
	if !b.desktop.Reserve(n) {
		return false
	}
	if !b.hub.Reserve(n) {
		b.desktop.Release(n)
		return false
	}
	return true
}

func (b watchBudgets) release(n uint64) {
	b.hub.Release(n)
	b.desktop.Release(n)
}
