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
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Provider-neutral skip reasons and header storage limits for triggerSourceEventSink.
const (
	sourceEventSkipReasonQueueFull    = "queue_full"
	sourceEventSkipReasonInvalidEvent = "invalid_event"

	maxTriggerSourceStoredUserAgentBytes = 512
	maxTriggerSourceStoredHeaderBytes    = 256
)

var (
	errSourceDuplicateDelivery       = errors.New("duplicate source webhook delivery")
	errSourceProjectQueueFull        = errors.New("source trigger event queue full for project")
	errSourceMissingPendingCounterTx = errors.New("transaction store does not implement DurableQueuePendingCounter")
)

// triggerSourceEventSink implements source.EventSink for app-shaped webhook
// sources: per-target quota locking, delivery and body-SHA-256 deduplication,
// pending queue cap enforcement, trigger_events persistence + durablequeue
// enqueue in one transaction, and post-commit wake. It persists ev.SourceKind
// from RouteDeps.Kind as the single source of truth.
type triggerSourceEventSink struct {
	srv *Server
	now func() time.Time
}

var _ source.EventSink = (*triggerSourceEventSink)(nil)

func (sink *triggerSourceEventSink) EnqueueForTargets(ctx context.Context, ev source.Event, bodySHA256 string, targets []source.Target) ([]source.TargetResult, error) {
	if sink == nil || sink.srv == nil || sink.srv.store == nil {
		return nil, source.ErrUnavailable
	}
	queue := sink.srv.TriggerEventQueue()
	if queue == nil {
		return nil, source.ErrUnavailable
	}

	sourceKind := ev.SourceKind
	if sourceKind == "" {
		return nil, errors.New("source event sink: missing event source kind")
	}
	storedHeaders := sanitizeTriggerSourceHeaders(ev.Headers)
	projectedPayload := string(ev.Payload)
	receivedAt := ev.ReceivedAt
	if receivedAt.IsZero() {
		if sink.now != nil {
			receivedAt = sink.now().UTC()
		} else {
			receivedAt = time.Now().UTC()
		}
	}

	var (
		results      []source.TargetResult
		queuedEvents []store.TriggerEvent
		anyQueued    bool
	)

	// Structurally guarantee post-commit wake and PostEnqueueHook execution for
	// every target whose transaction committed, even when a later target hits an
	// early-return error path. Runs outside any transaction.
	defer func() {
		if !anyQueued {
			return
		}
		queue.Wake(trigger.EventQueueKind)
		if reg, ok := LookupTriggerSourceHub(sourceKind); ok && reg.PostEnqueueHook != nil {
			for i := range queuedEvents {
				runPostEnqueueHook(ctx, reg, sink.srv, sourceKind, ev.DeliveryID, &queuedEvents[i])
			}
		}
	}()

	for i := range targets {
		tgt := &targets[i]
		dedupKey := ""
		if ev.DedupKey != "" && tgt.ProjectID != "" {
			dedupKey = ev.DedupKey + "/" + tgt.ProjectID
		}
		storeEv := store.TriggerEvent{
			ID:           uuid.NewString(),
			ProjectID:    tgt.ProjectID,
			SourceKind:   sourceKind,
			SourceID:     ev.SourceID,
			Type:         ev.Type,
			Subject:      ev.Subject,
			DedupKey:     dedupKey,
			BodySHA256:   bodySHA256,
			OccurredAt:   ev.OccurredAt,
			ReceivedAt:   receivedAt,
			Attributes:   maps.Clone(ev.Attributes),
			Lists:        copyTriggerStringListMap(ev.Lists),
			Headers:      maps.Clone(storedHeaders),
			Payload:      projectedPayload,
			PayloadBytes: ev.PayloadBytes,
			Status:       store.TriggerEventStatusPending,
			CreatedAt:    receivedAt,
		}

		var dupEventID string
		txErr := sink.srv.store.WithTx(ctx, func(tx store.Store) error {
			if lErr := tx.LockTriggerQuota(ctx, tgt.ProjectID); lErr != nil {
				return lErr
			}
			existing, gErr := tx.GetTriggerEventByDedupKey(ctx, sourceKind, ev.SourceID, storeEv.DedupKey)
			if gErr == nil && existing != nil {
				dupEventID = existing.ID
				return errSourceDuplicateDelivery
			}
			if gErr != nil && !errors.Is(gErr, store.ErrNotFound) {
				return gErr
			}

			existingByBody, bErr := tx.GetTriggerEventByBodySHA256(ctx, tgt.ProjectID, sourceKind, storeEv.BodySHA256)
			if bErr == nil && existingByBody != nil {
				dupEventID = existingByBody.ID
				return errSourceDuplicateDelivery
			}
			if bErr != nil && !errors.Is(bErr, store.ErrNotFound) {
				return bErr
			}

			txCounter, ok := tx.(store.DurableQueuePendingCounter)
			if !ok {
				return errSourceMissingPendingCounterTx
			}
			pending, cErr := txCounter.CountDurableQueuePending(ctx, trigger.EventQueueKind, tgt.ProjectID)
			if cErr != nil {
				return cErr
			}
			if pending >= trigger.MaxPendingEventsPerProject {
				return errSourceProjectQueueFull
			}

			_, enqErr := trigger.EnqueueEvent(ctx, tx, tx, queue, &storeEv)
			return enqErr
		})

		if txErr == nil {
			anyQueued = true
			queuedEvents = append(queuedEvents, storeEv)
			results = append(results, source.TargetResult{
				ProjectID: tgt.ProjectID,
				EventID:   storeEv.ID,
				Status:    source.TargetStatusQueued,
			})
			continue
		}

		if errors.Is(txErr, errSourceProjectQueueFull) {
			results = append(results, source.TargetResult{
				ProjectID: tgt.ProjectID,
				Status:    source.TargetStatusSkipped,
				Reason:    sourceEventSkipReasonQueueFull,
			})
			continue
		}

		if errors.Is(txErr, store.ErrInvalidInput) {
			slog.Warn("Skipping source trigger event rejected by store validation",
				"source_kind", sourceKind,
				"project_id", tgt.ProjectID,
				"source_id", ev.SourceID,
				"delivery_id", ev.DeliveryID,
				"reason", sourceEventSkipReasonInvalidEvent,
			)
			results = append(results, source.TargetResult{
				ProjectID: tgt.ProjectID,
				Status:    source.TargetStatusSkipped,
				Reason:    sourceEventSkipReasonInvalidEvent,
			})
			continue
		}

		if errors.Is(txErr, errSourceDuplicateDelivery) ||
			(!errors.Is(txErr, durablequeue.ErrDuplicate) && errors.Is(txErr, store.ErrAlreadyExists)) {
			if dupEventID == "" {
				existing, gErr := sink.srv.store.GetTriggerEventByDedupKey(ctx, sourceKind, ev.SourceID, storeEv.DedupKey)
				if errors.Is(gErr, store.ErrNotFound) && storeEv.BodySHA256 != "" {
					existing, gErr = sink.srv.store.GetTriggerEventByBodySHA256(ctx, tgt.ProjectID, sourceKind, storeEv.BodySHA256)
				}
				if gErr != nil || existing == nil {
					slog.Error("Failed to resolve source trigger event after unique conflict",
						"source_kind", sourceKind,
						"project_id", tgt.ProjectID,
						"source_id", ev.SourceID,
						"delivery_id", ev.DeliveryID,
						"error", txErr,
						"lookup_error", gErr,
					)
					return results, txErr
				}
				dupEventID = existing.ID
			}
			results = append(results, source.TargetResult{
				ProjectID: tgt.ProjectID,
				EventID:   dupEventID,
				Status:    source.TargetStatusDuplicate,
			})
			continue
		}

		slog.Error("Failed to persist source trigger event",
			"source_kind", sourceKind,
			"project_id", tgt.ProjectID,
			"source_id", ev.SourceID,
			"delivery_id", ev.DeliveryID,
			"error", txErr,
		)
		return results, txErr
	}

	return results, nil
}

// runPostEnqueueHook invokes reg.PostEnqueueHook for a single committed target
// event, recovering any panic so a misbehaving hook cannot fail the webhook
// response or skip hooks for other committed targets. Only the panic type and
// event identifiers are logged (never the raw panic value, attributes, or body).
func runPostEnqueueHook(
	ctx context.Context,
	reg TriggerSourceHubRegistration,
	srv *Server,
	sourceKind, deliveryID string,
	ev *store.TriggerEvent,
) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Trigger source post-enqueue hook panicked",
				"source_kind", sourceKind,
				"project_id", ev.ProjectID,
				"event_id", ev.ID,
				"delivery_id", deliveryID,
				"panic_type", fmt.Sprintf("%T", r),
			)
		}
	}()
	reg.PostEnqueueHook(ctx, srv, ev)
}

// sanitizeTriggerSourceHeaders strips NUL bytes / invalid UTF-8 and truncates
// stored webhook delivery headers to bounded byte lengths.
func sanitizeTriggerSourceHeaders(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		maxBytes := maxTriggerSourceStoredHeaderBytes
		if strings.EqualFold(k, "User-Agent") {
			maxBytes = maxTriggerSourceStoredUserAgentBytes
		}
		out[k] = sanitizeTriggerSourceHeaderValue(v, maxBytes)
	}
	return out
}

func sanitizeTriggerSourceHeaderValue(val string, maxBytes int) string {
	val = strings.ToValidUTF8(val, "")
	val = strings.ReplaceAll(val, "\x00", "")
	if len(val) <= maxBytes {
		return val
	}
	for maxBytes > 0 && !utf8.RuneStart(val[maxBytes]) {
		maxBytes--
	}
	return val[:maxBytes]
}
