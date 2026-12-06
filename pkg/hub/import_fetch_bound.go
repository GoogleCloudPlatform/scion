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
	"errors"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// DefaultImportFetchMaxConcurrent is the default hub-wide cap on concurrent
	// remote import fetches (ptone/scion#8787). Each hosted fetch can use up to
	// ~64 MiB download memory and ~320 MiB staging disk, so a small hub-wide
	// cap keeps parallel imports from exhausting Hub resources.
	DefaultImportFetchMaxConcurrent = 4

	// MaxImportFetchMaxConcurrent is the upper bound on
	// server.hub.import_fetch_max_concurrent. Values above this ceiling are
	// clamped so a misconfiguration cannot effectively disable the bound.
	MaxImportFetchMaxConcurrent = 64

	// importFetchBusyRetryAfterSeconds is the default Retry-After value (in
	// seconds) returned when all hub-wide remote import fetch slots are busy.
	importFetchBusyRetryAfterSeconds = 5

	// ErrCodeImportFetchBusy is the machine-readable error code returned when
	// the hub-wide concurrent remote import fetch limit is saturated.
	ErrCodeImportFetchBusy = "import_fetch_busy"
)

// importFetchBusyError is returned when all hub-wide remote import fetch slots
// are occupied. Its message is fixed text and never leaks internal limits,
// URLs, or credentials.
type importFetchBusyError struct {
	RetryAfter time.Duration
}

func (e *importFetchBusyError) Error() string {
	return "too many remote imports are currently in progress; retry later"
}

// importFetchGate bounds concurrent remote import fetches hub-wide using a
// non-blocking semaphore. A caller that cannot obtain a slot immediately gets
// an *importFetchBusyError so a burst cannot build an unbounded backlog.
type importFetchGate struct {
	slots chan struct{}
}

func newImportFetchGate(capacity int) *importFetchGate {
	if capacity < 1 {
		capacity = DefaultImportFetchMaxConcurrent
	} else if capacity > MaxImportFetchMaxConcurrent {
		capacity = MaxImportFetchMaxConcurrent
	}
	return &importFetchGate{
		slots: make(chan struct{}, capacity),
	}
}

// tryAcquire attempts to take a hub-wide remote import fetch slot without
// blocking. If ctx is already done, no slot is acquired and ctx.Err() is
// returned. On success, the returned release func must be called (typically via
// defer) and is idempotent.
func (g *importFetchGate) tryAcquire(ctx context.Context) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case g.slots <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-g.slots
			})
		}, nil
	default:
		return nil, &importFetchBusyError{
			RetryAfter: time.Duration(importFetchBusyRetryAfterSeconds) * time.Second,
		}
	}
}

// importFetchGateFor returns the hub's remote import fetch gate, initialized
// lazily from s.config.ImportFetchMaxConcurrent (defaulting to
// DefaultImportFetchMaxConcurrent when <= 0).
func (s *Server) importFetchGateFor() *importFetchGate {
	s.importFetchGateOnce.Do(func() {
		s.importFetchGate = newImportFetchGate(s.config.ImportFetchMaxConcurrent)
	})
	return s.importFetchGate
}

func importFetchBusyRetryAfterSecs(d time.Duration) int64 {
	secs := int64(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = importFetchBusyRetryAfterSeconds
	}
	return secs
}

// writeImportBusyError writes a 429 import_fetch_busy response with Retry-After
// and returns true when err wraps an *importFetchBusyError.
func writeImportBusyError(w http.ResponseWriter, err error) bool {
	var ibe *importFetchBusyError
	if !errors.As(err, &ibe) {
		return false
	}
	secs := importFetchBusyRetryAfterSecs(ibe.RetryAfter)
	w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
	writeError(w, http.StatusTooManyRequests, ErrCodeImportFetchBusy, ibe.Error(), nil)
	return true
}
