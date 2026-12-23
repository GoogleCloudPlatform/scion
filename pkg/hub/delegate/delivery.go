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

package delegate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DeliverReplyInput carries the verified inputs for containerless durable
// delivery of an agent reply to a user's personal delegate.
type DeliverReplyInput struct {
	DelegateID     string
	ConversationID string
	Message        *store.Message
	SenderAgent    *store.Agent
	MaxPending     int
}

// ErrDeliveryDenied indicates live owner standing, experiment enablement, or
// target access failed closed at delivery time.
var ErrDeliveryDenied = errors.New("delegate reply delivery denied")

// DeliverReply resolves the owning user strictly from Hub storage, rechecks
// experiment enablement, owner standing, and live target access, persists the
// durable pending reply row BEFORE notifying any active session, records
// distinct audit attribution, and publishes a content-free wake-up signal
// strictly to the owning user's delegate subject (zero Runtime Broker or
// container dispatch).
func (h *Handlers) DeliverReply(ctx context.Context, in DeliverReplyInput) (*store.DelegatePendingReply, error) {
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		return nil, fmt.Errorf("%w: voice mode experiment disabled", ErrDeliveryDenied)
	}
	if in.Message == nil || in.SenderAgent == nil || in.DelegateID == "" || in.ConversationID == "" {
		return nil, fmt.Errorf("%w: incomplete delivery input", store.ErrInvalidInput)
	}

	st := h.deps.Store()
	del, err := st.GetPersonalDelegate(ctx, in.DelegateID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: delegate not found", ErrDeliveryDenied)
		}
		return nil, err
	}

	// Recheck live owner standing and target access strictly from Hub state.
	owner, ok, reason := h.CheckOwnerStandingForAgent(ctx, del.OwnerUserID, in.SenderAgent)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrDeliveryDenied, reason)
	}

	maxPending := in.MaxPending
	if maxPending <= 0 {
		maxPending = store.DefaultMaxDelegatePendingReplies
	}

	// Persist message, addressee, and pending reply identity atomically in a
	// single transaction BEFORE notifying any active session so a denied or
	// queue-full reply never leaves orphaned rows in messages.
	reply := &store.DelegatePendingReply{
		DelegateID:      del.ID,
		OwnerUserID:     owner.ID,
		ConversationID:  in.ConversationID,
		MessageID:       in.Message.ID,
		SenderAgentID:   in.SenderAgent.ID,
		SenderAgentSlug: in.SenderAgent.Slug,
		ProjectID:       in.SenderAgent.ProjectID,
		CreatedAt:       time.Now().UTC(),
	}
	txStart := time.Now()
	if err := st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.CreateMessage(ctx, in.Message); err != nil {
			return err
		}
		if err := tx.AddAddressee(ctx, &store.MessageAddressee{
			MessageID:     in.Message.ID,
			PrincipalKind: PrincipalKind,
			PrincipalID:   del.ID,
			Via:           "direct",
			DeliveryState: "pending",
		}); err != nil {
			return err
		}
		return tx.EnqueueDelegateReply(ctx, reply, maxPending)
	}); err != nil {
		return nil, err
	}
	txDurMs := max(time.Since(txStart).Milliseconds(), 0)
	slog.Default().Info("voice.reply.durable_created",
		"schema_version", 1,
		"source", "hub",
		"component", "voice.delegate",
		"ts_utc", time.Now().UTC().Format(time.RFC3339Nano),
		"user_id", owner.ID,
		"stage", "reply.durable_created",
		"outcome", "ok",
		"stage_duration_state", "ok",
		"stage_duration_ms", txDurMs,
	)

	// Record distinct audit attribution (owning user + delegate principal +
	// replying agent).
	h.deps.RecordAudit(ctx, owner.ID, del.ID, "delegate.reply.deliver", "message", in.Message.ID, map[string]any{
		"reply_id":        reply.ID,
		"conversation_id": in.ConversationID,
		"sender_agent_id": in.SenderAgent.ID,
		"project_id":      in.SenderAgent.ProjectID,
		"owner_user_id":   owner.ID,
	})

	// Notify only the owning user's delegate event subject (content-free wake).
	h.deps.PublishReplyWake(owner.ID, ReplyWakeEvent{
		ReplyID:         reply.ID,
		DelegateID:      del.ID,
		ConversationID:  in.ConversationID,
		MessageID:       in.Message.ID,
		SenderAgentID:   in.SenderAgent.ID,
		SenderAgentSlug: in.SenderAgent.Slug,
	})

	return reply, nil
}
