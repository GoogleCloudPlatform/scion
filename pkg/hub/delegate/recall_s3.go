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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// recallSentFor reads bounded outbound messages sent by del to one authorized
// agent across all dispatch states (sent, failed, pending, unknown_no_receipt).
// Strictly read-only: outbound body exposure is limited to the owning delegate,
// and the recipient agent is re-authorized live before any message is returned.
func (h *Handlers) recallSentFor(
	ctx context.Context,
	caller principal.Identity,
	del *store.PersonalDelegate,
	target AuthorizedAgent,
	since time.Time,
	limit int,
) ([]recall.Fact, error) {
	if del == nil {
		return nil, nil
	}
	st := h.deps.Store()

	// Re-authorize the target agent live (matching HandleListInteractions).
	ag, err := st.GetAgent(ctx, target.Agent.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("recall: read agent: %w", err)
	}
	if ag == nil || !ag.DeletedAt.IsZero() {
		return nil, nil
	}
	allowed, _ := h.deps.AuthorizeCallerToAgent(ctx, caller, ag)
	if !allowed {
		return nil, nil
	}

	senderPrincipal := PrincipalKind + ":" + del.ID
	var facts []recall.Fact
	cursor := ""
	for page := 0; page < maxDelegateHistoryDispatchScanPages && len(facts) < limit; page++ {
		res, listErr := st.ListMessages(ctx, store.MessageFilter{
			SenderID:    del.ID,
			Sender:      senderPrincipal,
			RecipientID: ag.ID,
			After:       since,
		}, store.ListOptions{
			Limit:          delegateHistoryDispatchPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if listErr != nil {
			return nil, fmt.Errorf("recall: list sent messages: %w", listErr)
		}
		for _, msg := range res.Items {
			if len(facts) >= limit {
				break
			}
			// Fail-closed isolation: outbound body exposure is strictly limited
			// to the owning delegate, the resolved authorized recipient, a
			// non-empty conversation thread, and the agent's own project.
			if msg.SenderID != del.ID || msg.Sender != senderPrincipal {
				continue
			}
			if msg.RecipientID != ag.ID {
				continue
			}
			if msg.ConversationID == "" {
				continue
			}
			if msg.ProjectID == "" || msg.ProjectID != ag.ProjectID {
				continue
			}
			if msg.CreatedAt.Before(since) {
				continue
			}
			text, truncated := recall.SanitizeQuoted(msg.Msg, recall.MaxQuotedTextBytes)
			if text == "" {
				continue
			}
			recorded := msg.CreatedAt.UTC()
			if msg.DispatchedAt != nil && !msg.DispatchedAt.IsZero() {
				recorded = msg.DispatchedAt.UTC()
			}
			recipient := ag.Slug
			if recipient == "" {
				recipient = strings.TrimPrefix(msg.Recipient, "agent:")
			}
			facts = append(facts, recall.Fact{
				Kind:       recall.FactSent,
				Speaker:    "you",
				Recipient:  recipient,
				Project:    target.ProjectSlug,
				RecordedAt: recorded,
				QuotedText: text,
				Truncated:  truncated,
				Mentions:   recall.ExtractMentions(text),
				Delivery:   recallDeliveryState(msg),
				MessageID:  msg.ID,
				AgentID:    ag.ID,
			})
		}
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}
	return facts, nil
}

// recallDeliveryState maps a stored outbound delegate message's dispatch state
// to the recall delivery vocabulary using store.DeriveMessageDeliveryStatus.
func recallDeliveryState(msg store.Message) recall.DeliveryState {
	switch store.DeriveMessageDeliveryStatus(msg.Type, msg.DispatchState) {
	case store.DeliveryStatusDelivered:
		return recall.DeliverySent
	case store.DeliveryStatusAccepted:
		if msg.DispatchState == store.MessageDispatchDispatched {
			return recall.DeliverySent
		}
		return recall.DeliveryPending
	case store.DeliveryStatusDeferred:
		return recall.DeliveryPending
	case store.DeliveryStatusFailed:
		return recall.DeliveryFailed
	case store.DeliveryStatusUnconfirmed:
		return recall.DeliveryUnknownNoReceipt
	default:
		return recall.DeliveryUnknownNoReceipt
	}
}

// recallLifecycleFor projects read-only Hub lifecycle state for one authorized
// agent via a single GetAgent call (no hub-wide ListAgents scan). Unauthorized,
// deleted, or missing agents return nil so their existence is never leaked.
func (h *Handlers) recallLifecycleFor(
	ctx context.Context,
	caller principal.Identity,
	target AuthorizedAgent,
	now time.Time,
) ([]recall.Fact, error) {
	ag, err := h.deps.Store().GetAgent(ctx, target.Agent.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("recall: read agent status: %w", err)
	}
	if ag == nil || !ag.DeletedAt.IsZero() {
		return nil, nil
	}
	allowed, _ := h.deps.AuthorizeCallerToAgent(ctx, caller, ag)
	if !allowed {
		return nil, nil
	}

	phase := strings.TrimSpace(store.EffectiveRestingPhase(ag))
	if phase == "" || !state.Phase(phase).IsValid() {
		phase = "unknown"
	}
	activity := strings.TrimSpace(ag.Activity)
	if activity != "" && !state.Activity(activity).IsValid() {
		activity = ""
	}
	observedAt := ag.LastSeen.UTC()
	stale := strings.EqualFold(activity, string(state.ActivityOffline)) ||
		strings.EqualFold(activity, string(state.ActivityStalled)) ||
		observedAt.IsZero() ||
		now.Sub(observedAt) > recall.DefaultLifecycleStaleAfter

	note := "Hub lifecycle only; this says nothing about whether any report or task is finished"
	if strings.EqualFold(activity, string(state.ActivityCompleted)) {
		note = "marked completed in the Hub; this says nothing about whether any report or task is finished"
	}

	speaker := ag.Slug
	if speaker == "" {
		speaker = target.Agent.Slug
	}
	return []recall.Fact{{
		Kind:       recall.FactLifecycle,
		Speaker:    speaker,
		Project:    target.ProjectSlug,
		RecordedAt: observedAt,
		Lifecycle: &recall.Lifecycle{
			Phase:      phase,
			Activity:   activity,
			ObservedAt: observedAt,
			Stale:      stale,
			Note:       note,
		},
		AgentID: ag.ID,
	}}, nil
}

// recentSentCandidates labels, newest first, the authorized agents the caller's
// delegate recently messaged, for an unscoped sent-message question. Labels
// only: no content.
func (h *Handlers) recentSentCandidates(
	ctx context.Context,
	del *store.PersonalDelegate,
	byID map[string]AuthorizedAgent,
	since time.Time,
) ([]recall.Candidate, error) {
	if del == nil {
		return nil, nil
	}
	senderPrincipal := PrincipalKind + ":" + del.ID
	res, err := h.deps.Store().ListMessages(ctx, store.MessageFilter{
		SenderID: del.ID,
		Sender:   senderPrincipal,
		After:    since,
	}, store.ListOptions{
		Limit:          recallCandidateScanLimit,
		SkipTotalCount: true,
	})
	if err != nil {
		return nil, fmt.Errorf("recall: list sent candidates: %w", err)
	}
	seen := map[string]bool{}
	var out []recall.Candidate
	for _, msg := range res.Items {
		if msg.SenderID != del.ID || msg.Sender != senderPrincipal || msg.CreatedAt.Before(since) {
			continue
		}
		if msg.ConversationID == "" || msg.ProjectID == "" {
			continue
		}
		a, ok := byID[msg.RecipientID]
		if !ok || seen[a.Agent.ID] || msg.ProjectID != a.Agent.ProjectID {
			continue
		}
		seen[a.Agent.ID] = true
		out = append(out, recall.Candidate{Agent: a.Agent.Slug, Project: a.ProjectSlug})
		if len(out) == recall.MaxCandidates {
			break
		}
	}
	return out, nil
}

// agentStatusCandidates returns up to MaxCandidates authorized agent labels
// when an agent_status question did not name an agent.
func agentStatusCandidates(authorized []AuthorizedAgent) []recall.Candidate {
	var out []recall.Candidate
	for _, a := range authorized {
		out = append(out, recall.Candidate{Agent: a.Agent.Slug, Project: a.ProjectSlug})
		if len(out) == recall.MaxCandidates {
			break
		}
	}
	return out
}

func factSortTime(f recall.Fact) time.Time {
	if !f.RecordedAt.IsZero() {
		return f.RecordedAt
	}
	if f.Lifecycle != nil {
		return f.Lifecycle.ObservedAt
	}
	return time.Time{}
}
