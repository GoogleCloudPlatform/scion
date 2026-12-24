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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// readRecallSourceRef reads strictly the single durable source record named by
// ref (populated by the Session's focus ledger for an exact-read follow-up).
//
// Security and isolation invariants:
//   - Strictly read-only: zero writes, zero acks, zero dispatches.
//   - Re-authorizes ownership (del.OwnerUserID == user.ID), live agent standing
//     (GetAgent, DeletedAt.IsZero(), AuthorizeCallerToAgent), conversation and
//     project isolation, and parent verification (ResolveAuthorizedParent).
//   - Never falls back to a newer card or any other message ID: if the exact
//     referenced record is missing, expired, or unauthorized, returns
//     StatusEmpty (indistinguishable from not found; no enumeration).
func (h *Handlers) readRecallSourceRef(
	ctx context.Context,
	caller principal.Identity,
	user *store.User,
	ref *recall.SourceRef,
	now time.Time,
) (recall.Facts, error) {
	if err := ref.Validate(); err != nil {
		return recall.Facts{}, ErrInvalidSendInput
	}
	out := recall.Facts{Status: recall.StatusEmpty, AsOf: now}
	st := h.deps.Store()

	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return out, nil
		}
		return recall.Facts{}, err
	}
	if del == nil || del.OwnerUserID != user.ID {
		return out, nil
	}

	authorized, err := h.ListAuthorizedAgents(ctx, caller)
	if err != nil {
		return recall.Facts{}, err
	}
	out.KnownNames = knownNames(authorized)

	since := now.Add(-store.DefaultDelegateSettledReplyRetention)
	agentID := strings.TrimSpace(ref.AgentID)
	if agentID == "" && (ref.Kind == "" || ref.Kind == recall.FactReply) {
		// Durable focus hint by message_id alone (e.g. restored/history card
		// after page reload): look up the owner's own reply row to discover
		// SenderAgentID, then run the identical fail-closed authorization and
		// isolation pipeline below.
		rows, lErr := st.ListDelegateRepliesForRecall(ctx, del.ID, "", since, recallReplyScanLimit)
		if lErr != nil {
			return recall.Facts{}, fmt.Errorf("recall: list replies for focus: %w", lErr)
		}
		for _, rep := range rows {
			if rep.MessageID == ref.MessageID && rep.OwnerUserID == del.OwnerUserID && rep.DelegateID == del.ID {
				agentID = rep.SenderAgentID
				break
			}
		}
		if agentID == "" {
			return out, nil
		}
	}

	var target *AuthorizedAgent
	projSlugByID := make(map[string]string, len(authorized))
	for i := range authorized {
		a := authorized[i]
		projSlugByID[a.Agent.ProjectID] = a.ProjectSlug
		if a.Agent.ID == agentID {
			cp := a
			target = &cp
		}
	}
	if target == nil {
		return out, nil
	}

	// Live agent re-authorization (matching HandleListInteractions / recallSentFor).
	ag, err := st.GetAgent(ctx, target.Agent.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return out, nil
		}
		return recall.Facts{}, fmt.Errorf("recall: read agent: %w", err)
	}
	if ag == nil || !ag.DeletedAt.IsZero() {
		return out, nil
	}
	allowed, _ := h.deps.AuthorizeCallerToAgent(ctx, caller, ag)
	if !allowed {
		return out, nil
	}

	lookupProjectSlug := func(projectID string) string { return projSlugByID[projectID] }

	kind := ref.Kind
	if kind == "" {
		kind = recall.FactReply
	}

	switch kind {
	case recall.FactSent:
		fact, found, err := h.recallExactSentByID(ctx, del, *target, ag, ref.MessageID, since)
		if err != nil {
			return recall.Facts{}, err
		}
		if !found {
			return out, nil
		}
		fact.Ref = "f1"
		out.Status = recall.StatusOK
		out.Facts = []recall.Fact{fact}
		out.Bound()
		return out, nil
	default:
		fact, found, err := h.recallExactReplyByID(ctx, del, *target, ag, ref.MessageID, lookupProjectSlug, since, now)
		if err != nil {
			return recall.Facts{}, err
		}
		if !found {
			return out, nil
		}
		fact.Ref = "f1"
		out.Status = recall.StatusOK
		out.Facts = []recall.Fact{fact}
		out.Bound()
		return out, nil
	}
}

func (h *Handlers) recallExactReplyByID(
	ctx context.Context,
	del *store.PersonalDelegate,
	target AuthorizedAgent,
	ag *store.Agent,
	messageID string,
	lookupProjectSlug func(string) string,
	since, now time.Time,
) (recall.Fact, bool, error) {
	st := h.deps.Store()
	rows, err := st.ListDelegateRepliesForRecall(ctx, del.ID, ag.ID, since, recallReplyScanLimit)
	if err != nil {
		return recall.Fact{}, false, fmt.Errorf("recall: list replies: %w", err)
	}
	for _, rep := range rows {
		if rep.MessageID != messageID {
			continue
		}
		if rep.OwnerUserID != del.OwnerUserID || rep.DelegateID != del.ID || rep.SenderAgentID != ag.ID {
			return recall.Fact{}, false, nil
		}
		msg, mErr := st.GetMessage(ctx, rep.MessageID)
		if mErr != nil && !errors.Is(mErr, store.ErrNotFound) {
			return recall.Fact{}, false, fmt.Errorf("recall: read message: %w", mErr)
		}
		if mErr != nil || msg == nil || msg.ID != rep.MessageID {
			return recall.Fact{}, false, nil
		}
		if msg.SenderID != ag.ID {
			return recall.Fact{}, false, nil
		}
		if rep.ConversationID == "" || msg.ConversationID != rep.ConversationID {
			return recall.Fact{}, false, nil
		}
		if msg.ProjectID == "" || msg.ProjectID != ag.ProjectID {
			return recall.Fact{}, false, nil
		}
		text, truncated := recall.SanitizeQuoted(msg.Msg, recall.MaxQuotedTextBytes)
		if text == "" {
			return recall.Fact{}, false, nil
		}
		recorded := msg.CreatedAt.UTC()
		if recorded.IsZero() {
			recorded = rep.CreatedAt.UTC()
		}
		_, verified := h.ResolveAuthorizedParent(ctx, del, ag, rep, msg, lookupProjectSlug)
		speaker := ag.Slug
		if speaker == "" {
			speaker = rep.SenderAgentSlug
		}
		return recall.Fact{
			Kind:              recall.FactReply,
			Speaker:           speaker,
			Project:           target.ProjectSlug,
			RecordedAt:        recorded,
			QuotedText:        text,
			Truncated:         truncated,
			Mentions:          recall.ExtractMentions(text),
			Heard:             heardState(rep, now),
			Verified:          verified,
			MessageID:         msg.ID,
			AgentID:           ag.ID,
			TargetFingerprint: TargetFingerprint(target),
		}, true, nil
	}
	return recall.Fact{}, false, nil
}

func (h *Handlers) recallExactSentByID(
	ctx context.Context,
	del *store.PersonalDelegate,
	target AuthorizedAgent,
	ag *store.Agent,
	messageID string,
	since time.Time,
) (recall.Fact, bool, error) {
	st := h.deps.Store()
	msg, err := st.GetMessage(ctx, messageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return recall.Fact{}, false, nil
		}
		return recall.Fact{}, false, fmt.Errorf("recall: read sent message: %w", err)
	}
	if msg == nil || msg.ID != messageID {
		return recall.Fact{}, false, nil
	}
	senderPrincipal := PrincipalKind + ":" + del.ID
	if msg.SenderID != del.ID || msg.Sender != senderPrincipal {
		return recall.Fact{}, false, nil
	}
	if msg.RecipientID != ag.ID {
		return recall.Fact{}, false, nil
	}
	if msg.ConversationID == "" || msg.ProjectID == "" || msg.ProjectID != ag.ProjectID {
		return recall.Fact{}, false, nil
	}
	if msg.CreatedAt.Before(since) {
		return recall.Fact{}, false, nil
	}
	text, truncated := recall.SanitizeQuoted(msg.Msg, recall.MaxQuotedTextBytes)
	if text == "" {
		return recall.Fact{}, false, nil
	}
	recorded := msg.CreatedAt.UTC()
	if msg.DispatchedAt != nil && !msg.DispatchedAt.IsZero() {
		recorded = msg.DispatchedAt.UTC()
	}
	recipient := strings.TrimSpace(ag.Slug)
	if recipient == "" {
		recipient = target.Agent.Slug
	}
	return recall.Fact{
		Kind:              recall.FactSent,
		Speaker:           "you",
		Recipient:         recipient,
		Project:           target.ProjectSlug,
		RecordedAt:        recorded,
		QuotedText:        text,
		Truncated:         truncated,
		Mentions:          recall.ExtractMentions(text),
		Delivery:          recallDeliveryState(*msg),
		MessageID:         msg.ID,
		AgentID:           ag.ID,
		TargetFingerprint: TargetFingerprint(target),
	}, true, nil
}

// resolveExactCandidateFacts selects the single reply/sent fact matching an
// unfocused exact read. When topicTerms are provided, only facts matching at
// least one term are eligible (0 matches => nil/empty, never silently the
// newest unrelated reply). When multiple eligible facts remain, isAmbiguous is
// true so the caller clarifies instead of guessing.
func resolveExactCandidateFacts(facts []recall.Fact, topicTerms []string) (matched []recall.Fact, isAmbiguous bool) {
	if len(facts) == 0 {
		return nil, false
	}
	candidates := facts
	if len(topicTerms) > 0 {
		candidates = nil
		for _, f := range facts {
			if recall.FactMatchesTopic(f, topicTerms) {
				candidates = append(candidates, f)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, false
	}
	if len(candidates) > 1 {
		return nil, true
	}
	return candidates, false
}
