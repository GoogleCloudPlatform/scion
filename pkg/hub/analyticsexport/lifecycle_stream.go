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

package analyticsexport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// StreamLifecycleEvents is the canonical stream name for Hub lifecycle_events
// analytics exports.
const StreamLifecycleEvents = "lifecycle_events"

// Default lease, retry, and trim parameters for LifecycleEventsStream.
const (
	DefaultLifecycleLeaseDuration    = DefaultDurableQueueLeaseDuration
	DefaultLifecycleMaxAge           = DefaultDurableQueueMaxAge
	DefaultLifecycleMaxRows          = DefaultDurableQueueMaxRows
	DefaultLifecycleMaxPermanent     = DefaultDurableQueueMaxPermanent
	DefaultLifecycleRetryBackoffBase = DefaultDurableQueueRetryBackoffBase
	DefaultLifecycleRetryBackoffMax  = DefaultDurableQueueRetryBackoffMax
)

// LifecycleStreamOption configures a LifecycleEventsStream.
type LifecycleStreamOption func(*LifecycleEventsStream)

// WithLifecycleLeaseOwner sets the lease owner identity used when claiming
// durable_queue_items rows (defaults to a random per-stream UUID).
func WithLifecycleLeaseOwner(owner string) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueLeaseOwner(owner)(s.DurableQueueStream)
	}
}

// WithLifecycleLeaseDuration sets the lease duration for claimed items.
func WithLifecycleLeaseDuration(d time.Duration) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueLeaseDuration(d)(s.DurableQueueStream)
	}
}

// WithLifecycleMaxAge sets the maximum item age before trim drops unexported items.
func WithLifecycleMaxAge(d time.Duration) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueMaxAge(d)(s.DurableQueueStream)
	}
}

// WithLifecycleMaxRows sets the maximum queue depth before trim drops overflow items.
func WithLifecycleMaxRows(n int) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueMaxRows(n)(s.DurableQueueStream)
	}
}

// WithLifecycleMaxPermanent sets the permanent-failure poison threshold.
func WithLifecycleMaxPermanent(n int) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueMaxPermanent(n)(s.DurableQueueStream)
	}
}

// WithLifecycleRetryBackoff sets the exponential retry backoff base and cap
// applied when releasing a batch after a transient export failure.
func WithLifecycleRetryBackoff(base, max time.Duration) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueRetryBackoff(base, max)(s.DurableQueueStream)
	}
}

// WithLifecycleMetrics attaches the shared analytics export metrics so
// LifecycleEventsStream records queue depth, poison failures, and trim drops.
func WithLifecycleMetrics(m *Metrics) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueMetrics(m)(s.DurableQueueStream)
	}
}

// WithLifecycleLogger sets the structured logger used by LifecycleEventsStream.
func WithLifecycleLogger(l *slog.Logger) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueLogger(l)(s.DurableQueueStream)
	}
}

// WithLifecycleClock sets the clock used at each batch claim to compute
// leaseUntil and retry backoff (typically store.DBNow), so a slow preceding
// stream during catch-up never leaves the lifecycle batch with an already-
// expired lease. When nil, NextBatch falls back to the tick's now timestamp.
func WithLifecycleClock(fn func(context.Context) (time.Time, error)) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		WithDurableQueueClock(fn)(s.DurableQueueStream)
	}
}

// LifecycleEventsStream exports serialized telemetrycontract.LifecycleEvent
// payloads from durable_queue_items (kind analytics.lifecycle_export) verbatim
// as gzipped NDJSON objects with ack-after-write, poison isolation, and
// bounded queue trimming.
type LifecycleEventsStream struct {
	*DurableQueueStream
}

var (
	_ Stream     = (*LifecycleEventsStream)(nil)
	_ Maintainer = (*LifecycleEventsStream)(nil)
)

// NewLifecycleEventsStream constructs a LifecycleEventsStream backed by st.
func NewLifecycleEventsStream(st store.DurableQueueStore, opts ...LifecycleStreamOption) *LifecycleEventsStream {
	dq := NewDurableQueueStream(
		st,
		StreamLifecycleEvents,
		store.DurableQueueKindAnalyticsLifecycleExport,
		WithDurableQueueLeaseOwner("analytics-lifecycle-export:"+uuid.NewString()),
		WithDurableQueueValidator(validateLifecyclePayload),
	)
	s := &LifecycleEventsStream{DurableQueueStream: dq}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// lifecycleEnvelopeCheck validates only envelope-level JSON structure.
// It deliberately does NOT validate transition against any closed enum so
// additive transitions emitted by newer replicas (e.g. activity_changed) pass
// through verbatim without failing export.
type lifecycleEnvelopeCheck struct {
	SchemaVersion int    `json:"schema_version"`
	EventType     string `json:"event_type"`
	EventID       string `json:"event_id"`
}

func validateLifecyclePayload(payload []byte) error {
	if err := ValidateJSONObjectPayload(payload); err != nil {
		return err
	}
	var env lifecycleEnvelopeCheck
	if err := json.Unmarshal(bytes.TrimSpace(payload), &env); err != nil {
		return fmt.Errorf("payload envelope invalid: %w", err)
	}
	if env.SchemaVersion < 1 || env.EventType == "" || env.EventID == "" {
		return errors.New("payload missing required envelope fields (schema_version, event_type, event_id)")
	}
	return nil
}
