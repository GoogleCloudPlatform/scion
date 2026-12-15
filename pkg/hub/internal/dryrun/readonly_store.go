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

// Package dryrun provides read-only facades that make dry-run simulation
// side-effect-free by construction (test-events-and-simulate-design §9).
package dryrun

//go:generate go run ../../../../hack/genreadonlystore -reads readonly_reads.txt -out readonly_store_gen.go

import (
	"errors"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ErrReadOnly is returned by every mutating, locking, or transaction-writing
// method on ReadOnlyStore.
var ErrReadOnly = errors.New("dryrun: store write forbidden in read-only mode")

// ReadOnlyStore wraps a store.Store without embedding it, delegating only
// allow-listed read methods and failing closed with ErrReadOnly on every
// mutating, locking, or transactional method. Close is a no-op so callers
// cannot shut down the underlying live store.
type ReadOnlyStore struct {
	inner store.Store
}

var _ store.Store = (*ReadOnlyStore)(nil)

// NewReadOnlyStore wraps inner in a ReadOnlyStore. If inner is already a
// *ReadOnlyStore it is returned directly; if inner is nil, NewReadOnlyStore
// returns nil.
func NewReadOnlyStore(inner store.Store) *ReadOnlyStore {
	if inner == nil {
		return nil
	}
	if ro, ok := inner.(*ReadOnlyStore); ok {
		return ro
	}
	return &ReadOnlyStore{inner: inner}
}
