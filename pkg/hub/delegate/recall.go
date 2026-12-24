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
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const (
	// recallReplyScanLimit bounds the rows scanned per resolved agent.
	recallReplyScanLimit = 30
	// recallCandidateScanLimit bounds the recent-history scan used to label
	// routing candidates when the model named no agent.
	recallCandidateScanLimit = 30
	maxRecallKnownNames      = 200
)

// ReadRecall builds the facts for one voice recall query from durable records.
// It is strictly read-only: it never marks a reply presented or acknowledged,
// never dispatches, and never retries delivery. Every record is re-authorized
// for the live caller on every read, and an unauthorized, deleted or missing
// agent is indistinguishable from one with no records.
//
// Order: experiments and live caller standing first; then the same resolver
// the send path uses; then per-agent authorization (the HTTP interactions
// path's AuthorizeCallerToAgent), owner/delegate/conversation/project
// isolation per row, and the fail-closed parent link check.
func (h *Handlers) ReadRecall(ctx context.Context, caller principal.Identity, q recall.Query) (recall.Facts, error) {
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		return recall.Facts{}, ErrExperimentDisabled
	}
	user, err := h.verifyActiveCaller(ctx, caller)
	if err != nil {
		return recall.Facts{}, err
	}
	if n := len(q.Requests); n < 1 || n > recall.MaxFactRequests {
		return recall.Facts{}, ErrInvalidSendInput
	}
	for _, fr := range q.Requests {
		// The Inbox is read by the Hub voice seam as the human caller; it is
		// never answered from, or mixed into, a delegate-area read.
		if err := fr.Validate(); err != nil || fr.Kind == recall.KindInbox {
			return recall.Facts{}, ErrInvalidSendInput
		}
	}

	now := time.Now().UTC()
	if q.SourceRef != nil {
		return h.readRecallSourceRef(ctx, caller, user, q.SourceRef, now)
	}
	out := recall.Facts{Status: recall.StatusEmpty, AsOf: now}
	st := h.deps.Store()

	var (
		hasProjects    bool
		hasAgentStatus bool
		hasHistoryKind bool
		projectLimit   int
		agentReqs      []recall.FactRequest
	)
	for _, fr := range q.Requests {
		if fr.Kind == recall.KindProjects {
			hasProjects = true
			if fr.Limit > projectLimit {
				projectLimit = fr.Limit
			}
			continue
		}
		if fr.Kind == recall.KindAgentStatus {
			hasAgentStatus = true
		} else {
			hasHistoryKind = true
		}
		agentReqs = append(agentReqs, fr)
	}

	if hasProjects {
		summary, err := h.readProjectSummary(ctx, caller, projectLimit)
		if err != nil {
			return recall.Facts{}, err
		}
		out.Projects = summary
	}

	if len(agentReqs) == 0 {
		if out.Projects != nil {
			out.Status = recall.StatusOK
			out.Bound()
		}
		return out, nil
	}

	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			del = nil
			if !hasAgentStatus {
				if out.Projects != nil {
					out.Status = recall.StatusOK
					out.Bound()
				}
				return out, nil
			}
		} else {
			return recall.Facts{}, err
		}
	}

	authorized, err := h.ListAuthorizedAgents(ctx, caller)
	if err != nil {
		return recall.Facts{}, err
	}
	out.KnownNames = knownNames(authorized)
	byID := make(map[string]AuthorizedAgent, len(authorized))
	projSlugByID := make(map[string]string, len(authorized))
	for _, a := range authorized {
		byID[a.Agent.ID] = a
		projSlugByID[a.Agent.ProjectID] = a.ProjectSlug
	}
	lookupProjectSlug := func(projectID string) string { return projSlugByID[projectID] }

	since := now.Add(-store.DefaultDelegateSettledReplyRetention)
	type seenKey struct {
		kind    recall.Kind
		agentID string
	}
	seenAgents := map[seenKey]bool{}
	var ambiguous, needsTarget []recall.Candidate
	refSeq := 0

	for _, fr := range agentReqs {
		var targets []AuthorizedAgent
		if strings.TrimSpace(fr.TargetHint) == "" {
			var cands []recall.Candidate
			switch fr.Kind {
			case recall.KindSent:
				cands, err = h.recentSentCandidates(ctx, del, byID, since)
			case recall.KindAgentStatus:
				cands = agentStatusCandidates(authorized)
				err = nil
			default:
				if del != nil {
					cands, err = h.recentReplyCandidates(ctx, del, byID, since)
				} else {
					err = nil
				}
			}
			if err != nil {
				return recall.Facts{}, err
			}
			needsTarget = append(needsTarget, cands...)
			continue
		}
		// Same strict voice resolver as the send path.
		res := resolveAmong(authorized, fr.TargetHint, fr.ProjectHint, ResolveOptions{Voice: true})
		switch {
		case res.Denied:
			continue // same result as "no records": no enumeration
		case res.Ambiguous, res.Target == nil:
			// A substring-only match is never authoritative (it cannot
			// auto-send), so recall asks for clarification instead of reading.
			for _, c := range res.Candidates {
				ambiguous = append(ambiguous, recall.Candidate{Agent: c.Agent.Slug, Project: c.ProjectSlug})
			}
			continue
		default:
			targets = []AuthorizedAgent{*res.Target}
		}
		for _, target := range targets {
			sk := seenKey{kind: fr.Kind, agentID: target.Agent.ID}
			if seenAgents[sk] {
				continue
			}
			seenAgents[sk] = true
			var facts []recall.Fact
			limit := fr.Limit
			if q.Exact && (fr.Kind == recall.KindReplies || fr.Kind == recall.KindSent) && limit < recall.MaxFactLimit {
				// On unfocused exact reads, scan up to MaxFactLimit recent
				// records so topic filtering or multi-reply ambiguity detection
				// never silently returns the newest unrelated reply when the
				// model passed limit=1.
				limit = recall.MaxFactLimit
			}
			switch fr.Kind {
			case recall.KindSent:
				facts, err = h.recallSentFor(ctx, caller, del, target, since, limit)
			case recall.KindAgentStatus:
				facts, err = h.recallLifecycleFor(ctx, caller, target, now)
			default:
				if del != nil {
					facts, err = h.recallRepliesFor(ctx, del, target, lookupProjectSlug, since, now, limit)
				} else {
					err = nil
				}
			}
			if err != nil {
				// A failed lookup is not an empty result: the session reports
				// the read as unavailable instead of a verified "nothing".
				return recall.Facts{}, err
			}
			if q.Exact && (fr.Kind == recall.KindReplies || fr.Kind == recall.KindSent) {
				matched, isAmbiguous := resolveExactCandidateFacts(facts, q.TopicTerms)
				if isAmbiguous {
					ambiguous = append(ambiguous, recall.Candidate{Agent: target.Agent.Slug, Project: target.ProjectSlug})
					continue
				}
				facts = matched
			}
			for _, f := range facts {
				refSeq++
				f.Ref = "f" + strconv.Itoa(refSeq)
				out.Facts = append(out.Facts, f)
			}
		}
	}

	switch {
	case len(out.Facts) > 0 || out.Projects != nil:
		sortFactsNewestFirst(out.Facts)
		out.Status = recall.StatusOK
		out.Bound()
	case len(ambiguous) > 0:
		out.Status = recall.StatusAmbiguous
		out.Candidates = capCandidates(ambiguous)
	case len(needsTarget) > 0:
		out.Status = recall.StatusNeedsTarget
		out.Candidates = capCandidates(needsTarget)
	default:
		if hasHistoryKind {
			out.Notes = []string{recall.WindowLimitedNote}
		}
	}
	return out, nil
}

// readProjectSummary computes the caller's complete authorized non-template
// project count (including zero-agent projects) and a bounded name list using
// the same "project.list" scope resolution and store query as GET /api/v1/projects.
func (h *Handlers) readProjectSummary(ctx context.Context, caller principal.Identity, nameLimit int) (*recall.ProjectSummary, error) {
	if nameLimit <= 0 || nameLimit > recall.MaxProjectNames {
		nameLimit = recall.MaxProjectNames
	}
	scope, err := h.deps.ResolveProjectListScope(ctx, caller)
	if err != nil {
		return nil, fmt.Errorf("recall: resolve project list scope: %w", err)
	}
	if scope.None {
		return &recall.ProjectSummary{
			TotalCount: 0,
			Names:      []string{},
			Truncated:  false,
		}, nil
	}
	isTemplate := false
	filter := store.ProjectFilter{
		IsTemplate: &isTemplate,
	}
	if !scope.All {
		if scope.AuthorizedIDs == nil {
			filter.AuthorizedProjectIDs = []string{}
		} else {
			filter.AuthorizedProjectIDs = append([]string(nil), scope.AuthorizedIDs...)
		}
	}
	if len(scope.ExcludedProjectIDs) > 0 {
		filter.ExcludedProjectIDs = append([]string(nil), scope.ExcludedProjectIDs...)
	}
	res, err := h.deps.Store().ListProjectSummaries(ctx, filter, store.ListOptions{Limit: nameLimit})
	if err != nil {
		return nil, fmt.Errorf("recall: list projects: %w", err)
	}
	if res == nil || res.TotalCount < 0 || res.TotalCount < len(res.Items) {
		return nil, errors.New("recall: incomplete project summary")
	}
	names := make([]string, 0, len(res.Items))
	for _, p := range res.Items {
		if len(names) >= nameLimit {
			break
		}
		label := strings.TrimSpace(p.Name)
		if label == "" {
			label = strings.TrimSpace(p.Slug)
		}
		label, _ = recall.SanitizeQuoted(label, recall.MaxProjectNameLen)
		if label != "" {
			names = append(names, label)
		}
	}
	return &recall.ProjectSummary{
		TotalCount: res.TotalCount,
		Names:      names,
		Truncated:  res.TotalCount > len(names),
	}, nil
}

// recallRepliesFor reads one authorized agent's replies in every state.
func (h *Handlers) recallRepliesFor(ctx context.Context, del *store.PersonalDelegate, target AuthorizedAgent, lookupProjectSlug func(string) string, since, now time.Time, limit int) ([]recall.Fact, error) {
	st := h.deps.Store()
	rows, err := st.ListDelegateRepliesForRecall(ctx, del.ID, target.Agent.ID, since, recallReplyScanLimit)
	if err != nil {
		return nil, fmt.Errorf("recall: list replies: %w", err)
	}
	var facts []recall.Fact
	for _, rep := range rows {
		if len(facts) >= limit {
			break
		}
		if rep.OwnerUserID != del.OwnerUserID || rep.DelegateID != del.ID || rep.SenderAgentID != target.Agent.ID {
			continue
		}
		msg, mErr := st.GetMessage(ctx, rep.MessageID)
		if mErr != nil && !errors.Is(mErr, store.ErrNotFound) {
			return nil, fmt.Errorf("recall: read message: %w", mErr)
		}
		if mErr != nil || msg == nil || msg.ID != rep.MessageID {
			continue
		}
		// Isolation fails closed: a message without project or conversation
		// evidence is never shown. DeliverReply requires both, and the
		// producer (agent message handler) always sets them.
		if rep.ConversationID == "" || msg.ConversationID != rep.ConversationID {
			continue
		}
		if msg.ProjectID == "" || msg.ProjectID != target.Agent.ProjectID {
			continue
		}
		text, truncated := recall.SanitizeQuoted(msg.Msg, recall.MaxQuotedTextBytes)
		if text == "" {
			continue
		}
		recorded := msg.CreatedAt.UTC()
		if recorded.IsZero() {
			recorded = rep.CreatedAt.UTC()
		}
		_, verified := h.ResolveAuthorizedParent(ctx, del, target.Agent, rep, msg, lookupProjectSlug)
		speaker := target.Agent.Slug
		if speaker == "" {
			speaker = rep.SenderAgentSlug
		}
		facts = append(facts, recall.Fact{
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
			AgentID:           target.Agent.ID,
			TargetFingerprint: TargetFingerprint(target),
		})
	}
	return facts, nil
}

// heardState maps a durable reply row to what the user heard. A pending or
// presented row past the pending TTL is expired unheard even before the lazy
// sweep marks it revoked. Access changes are never recorded in this table.
// First completion is preserved even after voice_history_cleared_at is set.
func heardState(rep store.DelegatePendingReply, now time.Time) recall.HeardState {
	if rep.EffectiveFirstCompletedAt() != nil {
		return recall.HeardPlayed
	}
	switch rep.State {
	case store.DelegateReplyStateAcknowledged:
		switch rep.AckReason {
		case store.DelegateReplyAckReasonCompleted:
			return recall.HeardPlayed
		case store.DelegateReplyAckReasonDismissed:
			return recall.HeardDismissed
		}
		return recall.HeardUnheard
	case store.DelegateReplyStateRevoked:
		return recall.HeardExpiredUnheard
	}
	if rep.CreatedAt.Before(now.Add(-store.DefaultDelegatePendingReplyTTL)) {
		return recall.HeardExpiredUnheard
	}
	return recall.HeardUnheard
}

// recentReplyCandidates labels, newest first, the authorized agents the user
// recently heard from, for an unscoped question. Labels only: no content.
func (h *Handlers) recentReplyCandidates(ctx context.Context, del *store.PersonalDelegate, byID map[string]AuthorizedAgent, since time.Time) ([]recall.Candidate, error) {
	rows, err := h.deps.Store().ListDelegateRepliesForRecall(ctx, del.ID, "", since, recallCandidateScanLimit)
	if err != nil {
		return nil, fmt.Errorf("recall: list candidates: %w", err)
	}
	seen := map[string]bool{}
	var out []recall.Candidate
	for _, rep := range rows {
		a, ok := byID[rep.SenderAgentID]
		if !ok || seen[a.Agent.ID] || rep.OwnerUserID != del.OwnerUserID {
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

func capCandidates(c []recall.Candidate) []recall.Candidate {
	seen := map[recall.Candidate]bool{}
	var out []recall.Candidate
	for _, x := range c {
		if seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
		if len(out) == recall.MaxCandidates {
			break
		}
	}
	return out
}

func sortFactsNewestFirst(f []recall.Fact) {
	for i := 1; i < len(f); i++ {
		for j := i; j > 0 && factSortTime(f[j]).After(factSortTime(f[j-1])); j-- {
			f[j], f[j-1] = f[j-1], f[j]
		}
	}
}

func knownNames(authorized []AuthorizedAgent) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || seen[s] || len(out) >= maxRecallKnownNames {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, a := range authorized {
		add(a.Agent.Slug)
		add(a.Agent.Name)
		add(a.ProjectSlug)
		add(a.ProjectName)
	}
	return out
}
